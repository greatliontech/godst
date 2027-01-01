// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package simulation provides deterministic simulation testing: a mode in
// which goroutine scheduling, virtual time, modeled OS and network state, and
// runtime randomness behave as a reproducible function of a uint64 seed so
// concurrent and distributed Go code replays identically across runs.
//
// Inside a simulation run, the following are deterministic functions of the
// seed and the program's logical execution: runnable goroutine scheduling
// order, select poll order, value-keyed map iteration order, math/rand and
// math/rand/v2 top-level functions, hash/maphash, crypto/rand, synctest
// virtual-clock timers and per-host clock skew or drift, simulated host and
// process identity across os.Getpid, os.Getppid, os.Hostname, os.Getuid,
// os.Getgid, os.Geteuid, os.Getegid, os/user.Current, runtime.NumCPU, and
// /proc, in-memory TCP and UDP networking, and the per-host VFS covering os,
// os.Root, owner permissions, Chown, symlinks, mounts, xattrs, virtual file
// descriptors, raw virtual-FD data/vectored/directory I/O and fadvise64, *at
// metadata and namespace syscalls, pipes, named FIFOs, mmap, advisory locks,
// and shared futex. Real
// wall-clock time, explicitly inherited host-file I/O, unmodeled network
// families, subprocess execution, os/signal, and cgo are not determinized and
// are either fenced or granted explicitly via InheritFile.
//
// The determinism boundary is Run and Test themselves: virtualization applies
// only inside an active simulation bubble. Nondeterminism captured before a
// simulation starts, such as reading time.Now, initializing maps or RNGs, or
// caching os.Getpid in a package init function, sits outside same-seed replay.
// Construct state inside the simulation body instead.
//
// Simulation runs execute single-threaded to expose logical concurrency and
// distributed-systems faults including ordering bugs, atomicity violations,
// deadlocks, lost wakeups, stale reads, network partitions, and torn crash
// recovery. Hardware weak-memory races remain the domain of Go's race
// detector, which tracks happens-before rather than physical timing: running
// under -tags dst -race checks every simulated interleaving for data races and
// enables memory-access-granularity preemption for Explore and ExploreTest.
//
// # Determinism guarantees and boundaries
//
//   - Logical determinism: goroutine scheduling order, select poll order,
//     value-keyed map iteration order, math/rand, math/rand/v2, hash/maphash,
//     crypto/rand, virtual timer ordering, simulated host/process identity,
//     modeled network and VFS outcomes, and computed program values are a
//     reproducible function of the seed, including under -race. Per-goroutine
//     seeded RNG trees and single-threaded scheduling remain invariant under
//     race instrumentation.
//   - GC discovery: the GC cycle count, the set of unreachable objects whose
//     finalizers, cleanups, or weak pointers are discovered, and the cycle
//     that discovers them are deterministic, including under -race, because GC
//     triggers fire on per-object allocated bytes rather than span layout.
//     Finalizers and cleanups are ownership-scoped: only callbacks registered
//     by simulation goroutines during the run execute inside the bubble, sorted
//     by registration order. Callbacks registered outside the simulation are
//     deferred to ordinary runtime workers after Run returns.
//
// Byte-level runtime.MemStats fields such as HeapAlloc, HeapInuse,
// HeapReleased, HeapIdle, Sys, and per-subsystem *Sys counters reflect
// allocator span layout and scavenging and are not replay-identical, nor is
// NumGC driven by an ambient GOMEMLIMIT environment variable. Size simulated
// memory behavior via NumGC and Options.MemoryLimit instead.
//
// # Build constraint
//
// Run, RunWith, Test, TestWith, World, WorldTest, Explore, ExploreWith,
// ExploreTest, and Replay require building with -tags dst, which fixes the
// process-global map hash seed at startup. They panic if invoked in a binary
// built without -tags dst.
package simulation

import (
	"internal/godebug"
	"internal/goexperiment"
	"internal/synctest"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Strategy selects how RunWith explores goroutine interleavings. All strategies
// are sound because they reorder only simultaneously runnable goroutines, and
// all are deterministic functions of the seed. They differ only in which
// interleavings they prioritize.
type Strategy int

const (
	// Random explores a uniformly random sound interleaving per seed. Sweeping
	// seeds samples the interleaving space. Random is the default strategy used
	// by Run.
	Random Strategy = iota
	// PCT implements Probabilistic Concurrency Testing. It assigns random
	// goroutine priorities with a bounded number of priority-change points,
	// giving a higher per-seed probability than uniform random choice of
	// exposing deep concurrency bugs that require several ordering constraints.
	PCT
)

const maxStrategyParam = 1<<31 - 1

// runtime strategy kinds matching runtime/dst.go constants dstSchedRandom,
// dstSchedPCT, and dstSchedScheduled.
const (
	kindRandom uint8 = iota
	kindPCT
	kindScheduled // follow an explicit schedule prefix for Explore
)

// Options configures RunWith and TestWith. The zero Options is equivalent to
// Run or Test (Random).
type Options struct {
	// Strategy is the interleaving-exploration strategy (default Random).
	Strategy Strategy
	// Depth is the PCT target bug depth d, controlling the number of
	// priority-change points used when Strategy == PCT. Ignored for other
	// strategies. Values <= 0 select the default of 3, and positive values must
	// be at most 16. Higher d targets deeper bugs while lowering per-seed hit
	// probability for shallow bugs.
	Depth int
	// Steps is the PCT estimate of scheduling decisions in a simulation, used
	// to place priority-change points uniformly in [1, Steps] when
	// Strategy == PCT. Ignored for other strategies. Values <= 0 select the
	// default of 1000, and positive values must fit in int32.
	Steps int

	// Hostname and PID configure the root simulated process identity. Within a
	// simulation, os.Hostname and os.Getpid return deterministic values instead
	// of real host values that vary across machines and runs. Run, RunWith,
	// Test, and TestWith default them to "sim" and 1.
	//
	// Hostname sets os.Hostname() on the unnamed root host, whereas each named
	// Host defaults to its declared name unless overridden by
	// HostConfig.Hostname. PID sets the root pid, and each Process invocation
	// allocates a fresh deterministic pid. Custom PID values <= 0 select the
	// default, and values overflowing int32 panic. When PIDMax is 0, exhausting
	// the int32 pid space while allocating Process pids panics rather than
	// wrapping.
	//
	// Other process-identity queries return fixed deterministic constants
	// inside a simulation: os.Getppid is 1, os.Getuid/Geteuid and
	// os.Getgid/Getegid are 7777, os.Getgroups is [7777], and os/user.Current
	// reports user "sim" with uid/gid 7777 and home "/home/sim". The os/user
	// lookup functions resolve against a minimal database containing only that
	// user and group without reading host user databases. crypto/rand draws
	// from the calling goroutine's deterministic RNG inside a simulation and
	// uses the real OS entropy source outside a simulation. FIPS 140 mode is
	// refused at entry because its process-global DRBG bypasses per-goroutine
	// seeding.
	Hostname string
	PID      int

	// PIDMax models the Linux kernel's pid_max for Process pid allocation,
	// defaulting to 0 for unbounded monotonic allocation. A positive PIDMax
	// scans forward from the last allocated pid, wraps into [2, PIDMax] with
	// pid 1 reserved as init/ppid, and skips live pids on that (host, boot) just
	// like Linux alloc_pid. A small PIDMax combined with process churn makes
	// pid reuse deterministic so /proc/<pid>/stat starttime checks can be
	// tested directly. PIDMax must exceed the root pid and fit in int32, and
	// negative or overflowing values panic. If every pid in [2, PIDMax] is
	// simultaneously live on a host, Process panics like a fork EAGAIN error.
	PIDMax int

	// NumCPU sets the default simulated runtime.NumCPU() within a simulation,
	// used by every host that leaves HostConfig.NumCPU <= 0. Values <= 0 select
	// the default of 8, while positive values are reported directly. GOMAXPROCS
	// stays pinned to 1 for determinism, while reporting NumCPU independently
	// lets worker pools and sharded data structures size real concurrency
	// reproducibly across machines.
	NumCPU int

	// MemoryLimit, when positive, sets a deterministic bubble-local heap growth
	// budget in bytes that triggers stop-the-world GC to keep the run's own
	// heap growth bounded. Unlike GOMEMLIMIT, whose total-RSS semantics depend
	// on parked background scavenging and prior process history, MemoryLimit
	// measures only in-bubble heap growth. Zero leaves GC bounded by GOGC.
	MemoryLimit int64

	// Network configures simulated TCP and UDP link latency, jitter, bandwidth,
	// datagram faults, send-buffer backpressure, and retransmission timeouts.
	// The zero value provides instant lossless delivery with a 1 MiB TCP send
	// buffer and 2-minute retransmission horizon.
	Network NetworkConfig

	// CrashTear makes CrashHost model power loss at page-cache granularity
	// rather than discarding all unsynced state uniformly. When false (the
	// default), CrashHost restores the exact fsync-committed durable image.
	// When true, each dirty 4 KiB page independently lands, vanishes, or tears
	// at a byte boundary, each unsynced directory entry independently lands or
	// vanishes, and unsynced file size updates independently land or vanish.
	// Every decision draws from the run's isolated fault RNG so torn crashes
	// replay deterministically per seed.
	//
	// Because page-cache writeback flushes current page contents, a torn crash
	// never resurrects stale overwritten bytes within a dirty page.
	CrashTear bool

	// WedgeDecisionLimit bounds the wedge detector's quiescence arm: if the
	// bubble makes this many scheduler decisions without reaching durable
	// quiescence, the runtime fails with a fatal error naming the runnable
	// goroutines instead of spinning forever. Virtual time cannot advance while
	// any bubble goroutine remains runnable in a busy-poll, Gosched/select
	// spin, or mutex ping-pong loop, and synctest deadlock detection only sees
	// states where every goroutine is durably blocked. Zero selects the default
	// of 1<<26 decisions, and negative values disable this check. Enabling or
	// resizing it never perturbs healthy schedules.
	WedgeDecisionLimit int64

	// WedgeWallLimit bounds the wedge detector's wall-clock arm: if one bubble
	// goroutine runs for this much wall-clock time without making a single
	// scheduler decision, as in a call-free spin loop (`for !flag.Load() {}`)
	// under GOMAXPROCS=1 with async preemption disabled, the runtime monitor
	// thread fails with a fatal error naming the goroutine. Healthy runs make
	// scheduler decisions within microseconds, so non-wedged schedules never
	// observe this monitor. Zero selects the default of 60s, and negative
	// values disable it. Goroutines blocked in an InheritFile capability
	// syscall are exempt.
	WedgeWallLimit time.Duration
}

// LinkConfig configures one-way delivery latency, jitter, per-flow bandwidth,
// and UDP datagram packet-fault policies on simulated cross-host network links.
// It is used both for the run-wide baseline (Options.Network.CrossHost) and for
// dynamic per-link overrides (ConfigureLink and ConfigureLinkOneWay).
//
// Zero numeric fields disable delay, jitter, bandwidth throttling, packet loss,
// and packet duplication, while PacketReorder false preserves in-order arrival.
// Negative Latency, Jitter, or Bandwidth, a positive Jitter where
// Latency + (Jitter - 1) overflows time.Duration, or PacketLoss or
// PacketDuplicate outside [0, 1] (including NaN) panics before mutating any
// simulation or link state.
type LinkConfig struct {
	// Latency is the base one-way delivery delay in universe base virtual
	// time. Same-host and loopback connections are always instant.
	Latency time.Duration

	// Jitter, when positive, is the maximum extra per-segment or per-datagram
	// delivery delay: each unit propagates for Latency plus a value drawn from
	// [0, Jitter) by the dedicated fault RNG, isolated from goroutine
	// scheduling.
	Jitter time.Duration

	// Bandwidth, when positive, sets the store-and-forward transmit rate in
	// bytes per second for each connection or sender-to-target flow direction:
	// a payload of S bytes occupies the link for S/Bandwidth before Latency and
	// Jitter apply.
	Bandwidth int64

	// PacketLoss, when positive, sets the independent per-datagram drop
	// probability in [0, 1] on cross-host UDP links. Ignored for TCP streams
	// because TCP retransmits lost segments in order. Values 0 and 1 consume no
	// fault-RNG draws, while NaN or values outside [0, 1] panic
	// state-neutrally.
	PacketLoss float64

	// PacketDuplicate, when positive, sets the independent per-datagram
	// duplication probability in [0, 1] on cross-host UDP links for non-dropped
	// datagrams, with each duplicate drawing independent jitter. Ignored for
	// TCP streams. Values 0 and 1 consume no fault-RNG draws, while NaN or
	// values outside [0, 1] panic state-neutrally.
	PacketDuplicate float64

	// PacketReorder, when true, permits cross-host UDP datagrams with smaller
	// jitter draws or sent after a dynamic latency reduction to overtake
	// earlier in-flight datagrams on the same directed link. When false (the
	// default), cross-host UDP delivery timestamps are clamped monotonically
	// per sender-to-target flow so jitter varies arrival spacing without
	// reordering. Ignored for TCP streams, which always deliver FIFO.
	PacketReorder bool
}

// NetworkConfig configures the simulated network for a run.
type NetworkConfig struct {
	// CrossHost is the baseline LinkConfig applied to every simulated cross-host
	// TCP and UDP direction unless overridden by ConfigureLink or
	// ConfigureLinkOneWay. Same-host and loopback traffic is always instant and
	// lossless. The zero value gives instant, jitter-free, unlimited cross-host
	// delivery.
	//
	// Link delays are measured in universe base virtual time: per-host clock
	// skew (HostConfig.Clock) shifts what time.Now reads on a host without
	// altering wire propagation, so hosts with skewed wall clocks still observe
	// identical link latency.
	CrossHost LinkConfig

	// SendBuffer sets the per-direction TCP send-buffer capacity in bytes on
	// every connection. A Write blocks once this many bytes have been written
	// without yet being delivered to and read by the peer, resuming as the link
	// drains so writers feel backpressure against slow or partitioned peers.
	// Zero selects the 1 MiB default, and negative values make the send buffer
	// unbounded so writes never block on buffer capacity.
	SendBuffer int

	// RetransmitTimeout sets the virtual-time horizon after which undelivered
	// TCP traffic fails with ETIMEDOUT, modeling Linux TCP retransmission
	// exhaustion. This covers bytes held behind a partition or crashed host,
	// deadline-less Dials across a blackhole cut or to a powered-off host, and
	// Dials whose SYN drops on a full accept backlog. Zero selects the 2-minute
	// default, and negative values disable the retransmission horizon so
	// blocked writes and dials wait until their own deadlines.
	RetransmitTimeout time.Duration
}

// default simulated process identity (see Options.Hostname/PID/NumCPU).
const (
	defaultHostname = "sim"
	defaultPID      = 1
	defaultNumCPU   = 8
	maxPID          = 1<<31 - 1
)

// runActive protects the process-global DST knobs that Run mutates. DST state is
// not nestable: seed, scheduler strategy, simulated identity, memory limit,
// async-preempt, and GOMAXPROCS are all process-wide for the duration of a run.
var runActive atomic.Bool

// callerGate orders caller-position guards withBubbleFaultCaller,
// withBubbleDeclCaller, and withBubbleInspectCaller against runActive flips.
// An inactive caller holds the read lock across its check and no-op transition
// so an activation flip cannot interleave mid-call. An admitted active bubble
// caller validates on a fast path without acquiring callerGate because bubble
// liveness excludes deactivation until the bubble returns and crash-marked
// waiters never resume. Foreign callers during an active run panic before
// mutating state. Process exit validates its admitted run and epoch from the
// live bubble before taking teardown locks, ensuring no crash-descheduled
// goroutine holds reader state needed by deactivation.
var callerGate sync.RWMutex

// fips140Mode is latched at startup, mirroring crypto/internal/fips140's own
// init-time read of GODEBUG so a later Setenv after package initialization
// cannot desynchronize the two checks.
var fips140Mode = func() bool {
	switch godebug.New("#fips140").Value() {
	case "on", "only", "debug":
		return true
	}
	return false
}()

// buildModeRefusals lists startup/build modes whose runtime paths bypass the
// simulation's deterministic controls and must be refused before publishing
// any run state.
var buildModeRefusals = [...]struct {
	active bool
	reason string
}{
	{
		// FIPS mode keeps a process-global SP 800-90A DRBG that mixes
		// deterministic bytes only as additional input while seeding from
		// monotonic clock jitter, making crypto/rand nondeterministic.
		active: fips140Mode,
		reason: "is unsupported in FIPS 140 mode (GODEBUG fips140=on)",
	},
	{
		// User arenas reserve objects directly from arena chunks, bypassing
		// both the per-object DST heap trigger and per-process allocation
		// accounting.
		active: goexperiment.Arenas,
		reason: "is unsupported with GOEXPERIMENT=arenas (arena allocations bypass deterministic heap and process accounting)",
	},
}

func enterSimulation(api, buildPanic string) {
	if !dstBuilt() {
		panic(buildPanic)
	}
	for _, r := range buildModeRefusals {
		if r.active {
			panic("testing/simulation: " + api + " " + r.reason)
		}
	}
	// GOEXPERIMENT=sizespecializedmalloc (the Go 1.27 default) is admitted: in
	// a -tags dst build cmd/go passes -d=dstbuild=1 so ssagen suppresses
	// size-specialized malloc emission and routes every heap allocation through
	// mallocgc's deterministic heap trigger. If a manual per-package -gcflags
	// override bypasses -d=dstbuild=1, runtime's mallocStub throws on the first
	// specialized allocation during an active run.
	if synctest.IsInBubble() {
		panic("testing/simulation: " + api + " called from within a synctest bubble")
	}
	// Check runActive before touching callerGate so a doomed nested or
	// concurrent entry panics immediately without parking mid-run bubble
	// readers behind a pending RWMutex writer. When runActive reads false, the
	// write lock excludes in-flight inactive callers across the activation CAS.
	if runActive.Load() {
		panic("testing/simulation: " + api + " called while another simulation operation is active")
	}
	callerGate.Lock()
	ok := runActive.CompareAndSwap(false, true)
	callerGate.Unlock()
	if !ok {
		panic("testing/simulation: " + api + " called while another simulation operation is active")
	}
}

func leaveSimulation() {
	callerGate.Lock()
	runActive.Store(false)
	callerGate.Unlock()
}

// Run executes f inside a deterministic simulation seeded by seed: with the
// same seed, goroutine scheduling and runtime randomness observed within f
// replay identically.
//
// Run enforces determinism preconditions for the duration of the call and
// restores them afterward. It pins GOMAXPROCS to 1 and disables asynchronous
// preemption so goroutines switch only at deterministic cooperative points.
// Garbage collection stays enabled in deterministic stop-the-world mode with
// synchronous sweep and a parked background scavenger, triggered by per-object
// allocated bytes so GC cycles, weak-pointer clearing, and finalizer or cleanup
// discovery depend solely on the seed. Within Run, time is virtual under
// testing/synctest semantics and advances only when every live goroutine in the
// bubble is durably blocked.
//
// Before returning, Run drains two quiet sync.Pool generations while the bubble
// is still active so bubble-stamped objects such as channels never leak into a
// later Run and any finalizers or cleanups freed by pool eviction execute
// inside the bubble.
//
// Run, RunWith, Test, TestWith, World, WorldTest, Explore, ExploreWith,
// ExploreTest, and Replay are process-global operations: they must not overlap
// in one process and must not be called from inside a synctest bubble. Any
// rejected nested, concurrent, or untagged call panics with zero side effects
// before publishing options. Calls to runtime.GOMAXPROCS or
// runtime.SetDefaultGOMAXPROCS inside the run are ignored while active, and
// container-aware auto GOMAXPROCS mode is restored on return if it was active
// beforehand.
//
// If f exits via runtime.Goexit, such as t.Fatal on an outer *testing.T, Run
// restores simulation state and re-propagates runtime.Goexit on the caller.
//
// A finalizer or cleanup that panics crashes the process under Run and is
// recorded as a Failure under Explore. Calling runtime.Goexit inside a
// finalizer or cleanup terminates the bubble's callback drain goroutine and
// deterministically discards remaining callbacks for that run.
//
// If a bubble goroutine stays perpetually runnable so virtual time can never
// advance, the wedge detector fails with a fatal runtime error naming the
// runnable goroutines: busy-polls and Gosched/select/mutex spin loops fail
// after Options.WedgeDecisionLimit decisions without durable quiescence, and
// call-free spin loops (`for !flag.Load() {}`) fail after
// Options.WedgeWallLimit of wall time. Foreign goroutines outside the bubble
// are scheduled around the simulation and cannot starve it.
func Run(seed uint64, f func()) {
	RunWith(seed, Options{}, f)
}

// Test runs f inside a deterministic simulation seeded by seed, passing f a
// bubble-scoped *testing.T like [testing/synctest.Test]. It is equivalent to
// TestWith(t, seed, Options{}, f).
func Test(t *testing.T, seed uint64, f func(*testing.T)) {
	TestWith(t, seed, Options{}, f)
}

// RunWith is Run with explicit Options such as Strategy PCT, NetworkConfig,
// CrashTear, or MemoryLimit, preserving per-seed determinism and replay.
// Unknown Strategy values, PCT Depth above 16, or overflowing PCT Steps panic
// before mutating state. The zero Options is equivalent to Run, with the same
// process-global non-overlap rules.
//
// Example exploring depth-3 schedules over a seed sweep:
//
//	opts := simulation.Options{Strategy: simulation.PCT, Depth: 3}
//	for seed := range uint64(100000) {
//		simulation.RunWith(seed+1, opts, runWorkload)
//	}
func RunWith(seed uint64, opts Options, f func()) {
	kind, depth, steps, hostname, pid, numcpu, pidmax := runOptions("RunWith", opts)
	latencyNs, jitterNs, bandwidth, loss, duplicate, reorder, sendBuf, retransNs := resolveNetConfig("RunWith", opts.Network)
	run(seed, kind, depth, steps, hostname, pid, numcpu, pidmax, opts.MemoryLimit, latencyNs, jitterNs, bandwidth, loss, duplicate, reorder, sendBuf, retransNs, opts.CrashTear, opts.WedgeDecisionLimit, opts.WedgeWallLimit.Nanoseconds(), nil, f)
}

// TestWith is Test with explicit RunWith-style options. The *testing.T passed to
// f has the same synctest properties as the one passed by [testing/synctest.Test]:
// cleanup functions and t.Context run inside the bubble, and T.Run, T.Parallel,
// and T.Deadline must not be called.
func TestWith(t *testing.T, seed uint64, opts Options, f func(*testing.T)) {
	kind, depth, steps, hostname, pid, numcpu, pidmax := runOptions("TestWith", opts)
	latencyNs, jitterNs, bandwidth, loss, duplicate, reorder, sendBuf, retransNs := resolveNetConfig("TestWith", opts.Network)
	if testingSimulationCleanupStarted(t) {
		// Reject on the caller goroutine, before the bubble exists: the
		// equivalent check inside the bubble would panic on the bubble main
		// goroutine, where it cannot be recovered by the caller.
		panic("testing/simulation: TestWith called during t.Cleanup")
	}
	enterSimulation("TestWith", "testing/simulation: TestWith requires building with -tags dst (for a reproducible map hash key)")
	defer leaveSimulation()
	var finished, ok bool
	defer func() {
		diag := formatRunDiagnostics(seed)
		if diag == "" {
			return
		}
		if !finished || !ok || t.Failed() {
			t.Log("\n" + diag)
			return
		}
		t.Cleanup(func() {
			if t.Failed() {
				t.Log("\n" + diag)
			}
		})
	}()
	setCrashTear(opts.CrashTear) // admitted: publish the run's crash policy
	dstSetWedgeLimits(opts.WedgeDecisionLimit, opts.WedgeWallLimit.Nanoseconds())
	runLocked(seed, kind, depth, steps, hostname, pid, numcpu, pidmax, opts.MemoryLimit, latencyNs, jitterNs, bandwidth, loss, duplicate, reorder, sendBuf, retransNs, nil, true, func() {
		ok = testingSimulationTest(t, f)
	})
	finished = true
	if !ok {
		t.FailNow()
	}
}

// runOptions validates and resolves opts into run parameters without mutating
// any process-global state. A rejected nested, concurrent, or untagged entry
// must leave active global policies untouched, so Run, TestWith, ExploreWith,
// and Replay publish resolved settings only after enterSimulation admits the
// run.
func runOptions(api string, opts Options) (kind uint8, depth, steps int32, hostname string, pid, numcpu, pidmax int) {
	kind = kindRandom
	switch opts.Strategy {
	case Random:
	case PCT:
		kind = kindPCT
		depth, steps = 3, 1000 // defaults
		if opts.Depth > 0 {
			if opts.Depth > 16 {
				panic("testing/simulation: " + api + " PCT Depth exceeds maximum 16")
			}
			depth = int32(opts.Depth)
		}
		if opts.Steps > 0 {
			if opts.Steps > maxStrategyParam {
				panic("testing/simulation: " + api + " PCT Steps overflows runtime strategy field")
			}
			steps = int32(opts.Steps)
		}
	default:
		panic("testing/simulation: " + api + " unknown Strategy")
	}
	hostname = opts.Hostname
	if hostname == "" {
		hostname = defaultHostname
	}
	pid = opts.PID
	if pid <= 0 {
		// <= 0, not == 0, mirroring NumCPU below: a negative PID must not surface as
		// os.Getpid() < 0, an identity no real process can observe. Both 0 and
		// negative mean "use the default".
		pid = defaultPID
	} else if pid > maxPID {
		panic("testing/simulation: " + api + " Options.PID overflows OS pid field")
	}
	numcpu = opts.NumCPU
	if numcpu <= 0 {
		// <= 0, not == 0: a negative NumCPU must not fall through to the real
		// host count under runtime's dstSimNumCPU > 0 check and leak host CPU
		// counts into the run. Both 0 and negative select the default.
		numcpu = defaultNumCPU
	}
	pidmax = opts.PIDMax
	switch {
	case pidmax < 0:
		// Unlike PID/NumCPU, a negative PIDMax panics rather than selecting the
		// default: 0 already means "unbounded", so a negative can only be a bug.
		panic("testing/simulation: " + api + " Options.PIDMax must be positive (0 = unbounded)")
	case pidmax == 0:
	case pidmax <= pid:
		panic("testing/simulation: " + api + " Options.PIDMax must exceed the root pid (a machine's own pid is inside its pid space)")
	case pidmax > maxPID:
		panic("testing/simulation: " + api + " Options.PIDMax overflows OS pid field")
	}
	return kind, depth, steps, hostname, pid, numcpu, pidmax
}

func validateLinkConfig(api string, cfg LinkConfig) (latencyNs, jitterNs, bandwidth int64, loss, duplicate float64, reorder bool) {
	if cfg.Latency < 0 {
		panic("testing/simulation: " + api + " LinkConfig.Latency must be non-negative")
	}
	if cfg.Jitter < 0 {
		panic("testing/simulation: " + api + " LinkConfig.Jitter must be non-negative")
	}
	if cfg.Bandwidth < 0 {
		panic("testing/simulation: " + api + " LinkConfig.Bandwidth must be non-negative")
	}
	if !(cfg.PacketLoss >= 0 && cfg.PacketLoss <= 1) {
		panic("testing/simulation: " + api + " LinkConfig.PacketLoss must be in [0, 1]")
	}
	if !(cfg.PacketDuplicate >= 0 && cfg.PacketDuplicate <= 1) {
		panic("testing/simulation: " + api + " LinkConfig.PacketDuplicate must be in [0, 1]")
	}
	latencyNs = cfg.Latency.Nanoseconds()
	jitterNs = cfg.Jitter.Nanoseconds()
	bandwidth = cfg.Bandwidth
	loss = cfg.PacketLoss
	duplicate = cfg.PacketDuplicate
	reorder = cfg.PacketReorder
	if jitterNs > 0 && latencyNs > math.MaxInt64-(jitterNs-1) {
		panic("testing/simulation: " + api + " LinkConfig latency plus jitter overflows time.Duration")
	}
	return latencyNs, jitterNs, bandwidth, loss, duplicate, reorder
}

// resolveNetConfig validates n.CrossHost and applies SendBuffer and
// RetransmitTimeout defaults for the runtime globals. A sendBuf of 0 represents
// unbounded capacity, where field 0 defaults to 1 MiB and negative values
// select 0. A retransNs of 0 disables the horizon, where field 0 defaults to 2
// minutes and negative values select 0.
func resolveNetConfig(api string, n NetworkConfig) (latencyNs, jitterNs, bandwidth int64, loss, duplicate float64, reorder bool, sendBuf, retransNs int64) {
	latencyNs, jitterNs, bandwidth, loss, duplicate, reorder = validateLinkConfig(api+" Options.Network.CrossHost", n.CrossHost)
	switch {
	case n.SendBuffer == 0:
		sendBuf = 1 << 20 // default 1 MiB
	case n.SendBuffer < 0:
		sendBuf = 0 // unbounded
	default:
		sendBuf = int64(n.SendBuffer)
	}
	switch {
	case n.RetransmitTimeout == 0:
		retransNs = (2 * time.Minute).Nanoseconds() // default 2 minutes
	case n.RetransmitTimeout < 0:
		retransNs = 0 // disabled
	default:
		retransNs = n.RetransmitTimeout.Nanoseconds()
	}
	return
}

// run sets the determinism preconditions, activates simulation state, and runs
// f in a synctest bubble, restoring everything on return including on panic.
// When kind is kindScheduled, prefix carries the explicit decision sequence
// followed by Explore and Replay, and is nil for Random and PCT.
func run(seed uint64, kind uint8, depth, steps int32, hostname string, pid, numcpu, pidmax int, memLimit, netLatencyNs, netJitterNs, netBandwidthBps int64, netLoss, netDup float64, netReorder bool, netSendBuf, netRetransNs int64, crashTear bool, wedgeDecisions, wedgeWallNs int64, prefix []uint64, f func()) {
	enterSimulation("Run", "testing/simulation: Run requires building with -tags dst (for a reproducible map hash key)")
	defer leaveSimulation()
	// Publish the admitted run's crash-tear and wedge settings explicitly.
	// Every admitted entry point sets both after enterSimulation so no run
	// inherits a prior run's settings and rejected entries never touch active
	// state.
	setCrashTear(crashTear)
	dstSetWedgeLimits(wedgeDecisions, wedgeWallNs)
	runLocked(seed, kind, depth, steps, hostname, pid, numcpu, pidmax, memLimit, netLatencyNs, netJitterNs, netBandwidthBps, netLoss, netDup, netReorder, netSendBuf, netRetransNs, prefix, true, f)
}

var dstEnvRunEdgeHook func(activating bool)

// runLocked runs one simulation after enterSimulation has reserved the
// process-global simulation state.
func runLocked(seed uint64, kind uint8, depth, steps int32, hostname string, pid, numcpu, pidmax int, memLimit, netLatencyNs, netJitterNs, netBandwidthBps int64, netLoss, netDup float64, netReorder bool, netSendBuf, netRetransNs int64, prefix []uint64, propagateGoexit bool, f func()) {
	// Pinning GOMAXPROCS(1) sets the runtime's custom-GOMAXPROCS flag so the
	// container-aware sysmon updater cannot resize P count mid-run. Record
	// whether auto mode was active beforehand so teardown can restore it.
	autoProcs := dstGOMAXPROCSAuto()
	oldProcs := runtime.GOMAXPROCS(1)
	oldPreempt := dstSetAsyncPreemptOff(true)
	dstSetSchedStrategy(kind, depth, steps)
	if kind == kindScheduled {
		dstSetSchedule(prefix)
	}
	if dstEnvRunEdgeHook != nil {
		dstEnvRunEdgeHook(true)
	}
	func() {
		dstEnvDispatchLock()
		defer dstEnvDispatchUnlock()
		dstEnvRunActivate()
		dstSetSimEnv(hostname, pid, numcpu, pidmax) // before dstActivate: published to the bubble by the activation store
		dstSetMemLimit(memLimit)
		dstSetNetCrossHostLatency(netLatencyNs)
		dstSetNetCrossHostJitter(netJitterNs)
		dstSetNetCrossHostBandwidth(netBandwidthBps)
		dstSetNetCrossHostPacketFaults(netLoss, netDup, netReorder)
		dstSetNetSendBuffer(netSendBuf)
		dstSetNetRetransmitTimeout(netRetransNs)
		dstActivate(seed)
	}()
	defer func() {
		if dstEnvRunEdgeHook != nil {
			dstEnvRunEdgeHook(false)
		}
		func() {
			dstEnvDispatchLock()
			defer dstEnvDispatchUnlock()
			dstDeactivate()
			dstSetSchedStrategy(kindRandom, 0, 0) // reset for the next run
			dstClearSimEnv()
			dstEnvRunDeactivate()
		}()
		dstSetMemLimit(0)
		dstSetNetCrossHostLatency(0)
		dstSetNetCrossHostJitter(0)
		dstSetNetCrossHostBandwidth(0)
		dstSetNetCrossHostPacketFaults(0, 0, false)
		dstSetNetSendBuffer(0)
		dstSetNetRetransmitTimeout(0)
		// The bubble has exited and the run is deactivated: release filesystem
		// host residue such as page-cache memfds and mapping reservations, and
		// sweep collected out-of-line netFD rows in host context.
		dstFSRunTeardown()
		dstNetRunTeardown()
		dstSetAsyncPreemptOff(oldPreempt)
		if autoProcs {
			runtime.SetDefaultGOMAXPROCS()
		} else {
			runtime.GOMAXPROCS(oldProcs)
		}
	}()
	// GOMAXPROCS(1) above and dstActivate are not one atomic step: a foreign
	// GOMAXPROCS call that passed its pre-activation check could land its STW
	// during the preparation GCs before dstActivate. After dstActivate the
	// runtime drops foreign GOMAXPROCS updates under STW, so verifying
	// GOMAXPROCS(0) == 1 here closes the entry window loudly.
	if runtime.GOMAXPROCS(0) != 1 {
		panic("testing/simulation: GOMAXPROCS changed during simulation entry")
	}
	// Reset Host and Process name-to-id interning before starting the bubble so
	// id assignment is a deterministic function of in-bubble declaration order.
	nodeRegReset()
	if propagateGoexit {
		returned := false
		synctest.Run(func() {
			f()
			returned = true
		})
		if !returned {
			runtime.Goexit()
		}
	} else {
		synctest.Run(f)
	}
}
