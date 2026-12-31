// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

import (
	"slices"
	"strconv"
	"time"
	"unsafe"
)

// cloneKernelString copies s into kernel-owned memory while the caller holds a
// kernelMutex with TSan suppression active under -race, so user-space readers
// such as os.Hostname and failure diagnostics never read caller-owned buffers
// like strings.Builder without a TSan happens-before edge.
func cloneKernelString(s string) string {
	if len(s) == 0 {
		return ""
	}
	b := make([]byte, len(s))
	copy(b, s)
	return unsafe.String(&b[0], len(b))
}

// Host and Process declare the distributed model's two identity layers within a
// simulation: a Host is a machine owning a VFS tree, mount table, and network
// identity shared by the processes on it, and a Process is the unit of
// crash/restart, virtual FD table, and OS resource isolation. They stamp the
// running goroutine's host and process identity (g.dstHost and g.dstProc),
// which newproc1 inherits to every child goroutine spawned inside the body.
// Per-host VFS, network, and clock tables and per-process pid, virtual FD, and
// memory accounting key off these integer ids, while this file owns string-to-id
// interning for fault and declaration APIs. Unstamped goroutines run on host 0
// and process 0, collapsing a plain Run with no Host or Process declarations to
// a single host and process.

// dstHostIdentMu serializes dstSetHostIdent, which publishes a host's identity
// into a copy-on-write table that concurrent Host declarations would otherwise
// race to copy. Table reads in os.Hostname and runtime.NumCPU remain lock-free
// atomic loads of the published table.
var dstHostIdentMu kernelMutex

func setHostIdent(host uint32, hostname string, numcpu int) {
	dstHostIdentMu.Lock()
	dstSetHostIdent(host, cloneKernelString(hostname), numcpu)
	dstHostIdentMu.Unlock()
}

// HostConfig configures a host declared with HostWith, specifying its simulated
// wall/drift clock, os.Hostname, and runtime.NumCPU. The zero HostConfig leaves
// the host's clock synchronized with the universe base clock, sets its hostname
// to its declared name, and uses the run's default NumCPU.
type HostConfig struct {
	// Clock sets the host's wall clock relative to the universe base virtual
	// clock. The zero value stays synchronized with no skew or drift. Construct
	// one with Skew, BoundedSkew, Drift, or BoundedDrift.
	Clock ClockConfig

	// Hostname sets os.Hostname() on this host. When empty, os.Hostname()
	// defaults to the host's declared name so distinct nodes report distinct
	// hostnames automatically.
	Hostname string

	// NumCPU sets runtime.NumCPU() on this host. Positive values are reported
	// directly, and values <= 0 select Options.NumCPU (default 8). GOMAXPROCS
	// stays 1 for determinism regardless.
	NumCPU int
}

// driftPPBBase is the parts-per-billion scale of a clock rate:
// rate = 1 + ppb/1e9. A host's drift must keep the rate strictly positive
// (ppb > -driftPPBBase) and at most 2 (ppb <= maxDriftPPB) so integer rate
// arithmetic in the runtime never overflows. Realistic crystal drift is a few
// parts per million, well within this range.
const (
	driftPPBBase = 1_000_000_000 // 1e9
	maxDriftPPB  = driftPPBBase  // rate in (0, 2]
)

// ClockConfig describes a host's clock relative to the universe base virtual
// clock via a static wall offset (skew) and/or a crystal rate departure
// (drift). Skew shifts only what time.Now reads on the host. Drift (rate != 1)
// scales both wall-clock progression and relative timer or ticker intervals on
// the host, modeling a fast or slow oscillator. Construct a ClockConfig with
// Skew, BoundedSkew, Drift, or BoundedDrift, and compose skew with drift via
// Skew(d).WithDrift(ppb) or Skew(d).WithBoundedDrift(maxPPB). The zero value is
// an in-sync clock. Mid-run NTP jumps and crystal rate changes can be injected
// dynamically via StepClock and DriftClock.
type ClockConfig struct {
	seeded      bool          // false selects fixed offset, true seeds within [-bound, +bound]
	offset      time.Duration // static wall offset when !seeded
	bound       time.Duration // seeded offset bound when seeded
	driftPPB    int64         // rate departure in ppb when !driftSeeded (0 = rate 1)
	driftSeeded bool          // true seeds rate departure within [-driftBound, +driftBound]
	driftBound  int64         // seeded rate bound in ppb when driftSeeded
}

// Skew returns a ClockConfig that places the host's wall clock a fixed offset
// ahead of (offset > 0) or behind (offset < 0) the universe base clock. The
// offset shifts time.Now readings on the host without altering relative timer
// durations.
func Skew(offset time.Duration) ClockConfig {
	return ClockConfig{offset: offset}
}

// BoundedSkew returns a ClockConfig whose offset is drawn deterministically
// from the run seed within [-bound, +bound] independently per host. The drawn
// offset remains stable across host restarts within a run and varies across
// seeds so seed sweeps explore bounded clock disagreement across nodes. A
// non-positive bound produces zero skew.
func BoundedSkew(bound time.Duration) ClockConfig {
	return ClockConfig{seeded: true, bound: bound}
}

// Drift returns a ClockConfig whose clock runs at rate 1 + ppb/1e9, departing
// by ppb parts-per-billion from base virtual time. Positive ppb runs fast (1e9
// is a 2x clock) and negative ppb runs slow. A drifting host's time.Now and
// time.Since advance at rate r, and its relative timers across Sleep, After,
// NewTimer, NewTicker, and context deadlines fire after d/r of base virtual
// time. ppb must be in (-1e9, 1e9], keeping the rate in (0, 2], and Drift
// panics otherwise.
func Drift(ppb int64) ClockConfig {
	return ClockConfig{}.WithDrift(ppb)
}

// WithDrift returns a copy of c with its clock rate set to a departure of ppb
// parts-per-billion so skew and drift compose: Skew(d).WithDrift(ppb) offsets
// wall time by d and runs at rate 1 + ppb/1e9. Panics if ppb is outside
// (-1e9, 1e9].
func (c ClockConfig) WithDrift(ppb int64) ClockConfig {
	if ppb <= -driftPPBBase || ppb > maxDriftPPB {
		panic("testing/simulation: Drift ppb out of range (-1e9, 1e9]; rate must be in (0, 2]")
	}
	c.driftPPB = ppb
	c.driftSeeded = false
	return c
}

// BoundedDrift returns a ClockConfig whose clock rate departure is drawn
// deterministically from the run seed within [-maxPPB, +maxPPB]
// parts-per-billion independently per host. The drawn rate remains stable
// across host restarts within a run and varies across seeds. maxPPB must be in
// [0, 1e9) so every drawn rate stays in (0, 2), and BoundedDrift panics
// otherwise. A zero maxPPB produces no drift. Compose with skew via
// Skew(d).WithBoundedDrift(maxPPB).
func BoundedDrift(maxPPB int64) ClockConfig {
	return ClockConfig{}.WithBoundedDrift(maxPPB)
}

// WithBoundedDrift returns a copy of c with a seeded rate departure bounded by
// [-maxPPB, +maxPPB] so skew and seeded drift compose. Panics if maxPPB is
// outside [0, 1e9).
func (c ClockConfig) WithBoundedDrift(maxPPB int64) ClockConfig {
	if maxPPB < 0 || maxPPB >= driftPPBBase {
		panic("testing/simulation: BoundedDrift maxPPB out of range [0, 1e9); every drawn rate must stay in (0, 2)")
	}
	c.driftBound = maxPPB
	c.driftSeeded = true
	return c
}

// offsetNanos resolves the configured clock to a concrete wall offset in
// nanoseconds for hostid. Seeded offsets hash the run seed with hostid in the
// runtime without advancing any RNG stream.
func (c ClockConfig) offsetNanos(hostid uint32) int64 {
	if c.seeded {
		return dstHostSeededClockOffset(hostid, int64(c.bound))
	}
	return int64(c.offset)
}

// driftPPBForHost resolves the configured clock rate to a concrete ppb for
// hostid. Seeded rates hash the run seed with hostid in the runtime without
// advancing any RNG stream so bounded drift stays stable across restarts.
func (c ClockConfig) driftPPBForHost(hostid uint32) int64 {
	if c.driftSeeded {
		return dstHostSeededDriftPPB(hostid, c.driftBound)
	}
	return c.driftPPB
}

type procKey struct {
	host uint32
	name string
}

type hostBootKey struct {
	host uint32
	boot uint64
}

type pidnsKey struct {
	host uint32
	boot uint64
	name string
}

type procInstance struct {
	proc uint32
	host uint32
	pid  int32
	slot uint32
}

// nodeReg interns Host and Process names to the integer ids carried on each
// goroutine. It is reset before each run by nodeRegReset so id assignment is a
// deterministic function of declaration order under the run's seeded schedule,
// and guarded by a kernelMutex for concurrent in-bubble declarations. Host
// names are run-global while process names are scoped per (host, name):
// CrashHost("x") targets machine "x" and CrashProcess("x", "p") targets process
// "p" on machine "x" (or "" for the unnamed root host).
var nodeReg struct {
	mu       kernelMutex
	hosts    map[string]uint32
	procs    map[procKey]uint32
	nextHost uint32
	nextProc uint32
	nextSlot uint32
	// down tracks powered-off hosts set by CrashHost and cleared on a Host
	// re-declaration. Owned here rather than in net so host boot semantics
	// (boot count, boot_id, and uptime origin) work in binaries that never link
	// net, while net maintains its own down state for dial blackholing.
	down map[uint32]bool
	// pidns interns ProcessConfig.PIDNamespace names to namespace ids (the
	// /proc/self/ns/pid inode) per (host, boot) in first-use order starting at
	// 2, with 1 reserved for each host boot's root namespace.
	pidns     map[pidnsKey]uint32
	pidnsNext map[hostBootKey]uint32
}

var activeProcs struct {
	mu     kernelMutex
	byProc map[uint32][]procInstance
	bySlot map[uint32]procInstance
}

// procTeardownMu serializes process liveness transitions and resource teardown
// across normal process exit, CrashProcess, CrashHost, mapping-fault teardown,
// and new Process admission. Each Process invocation allocates a fresh
// monotonic slot (g.dstProcSlot) for its virtual FD table and OS/net/env
// resources while sharing the logical proc id (g.dstProc) for cumulative memory
// accounting. Under memory-access-granularity preemption, goroutines can yield
// between instrumented user accesses, making this kernelMutex necessary to keep
// admission and teardown atomic.
var procTeardownMu kernelMutex
var mappingFaultTeardownRuns uint64

func init() { dstSetMappingFaultTeardownHook(mappingFaultProcessTeardown) }

func mappingFaultProcessTeardown(slot uint32, pid int32) {
	if pid <= 0 || slot == 0 {
		return
	}
	procTeardownMu.Lock()
	defer procTeardownMu.Unlock()
	inst, ok := activeProcPopSlot(slot)
	if !ok {
		return
	}
	mappingFaultTeardownRuns++
	dstRecordCausalEvent(causalProcExit, 2, inst.host, 0, inst.proc, inst.pid, 0, 0, 0, "")
	dstCrashProcessPid(inst.host, inst.slot, inst.pid)
	dstProcessTeardown(inst.slot)
	dstNetPartitionOp(partOpCrashProcConns, inst.slot, 0)
	dstNetPartitionOp(partOpCloseProcListeners, inst.slot, 0)
}

func nodeRegReset() {
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	nodeReg.hosts = make(map[string]uint32)
	nodeReg.procs = make(map[procKey]uint32)
	nodeReg.nextHost = 0
	nodeReg.nextProc = 0
	nodeReg.nextSlot = 0
	nodeReg.down = make(map[uint32]bool)
	nodeReg.pidns = make(map[pidnsKey]uint32)
	nodeReg.pidnsNext = make(map[hostBootKey]uint32)
	activeProcs.mu.Lock()
	activeProcs.byProc = make(map[uint32][]procInstance)
	activeProcs.bySlot = make(map[uint32]procInstance)
	activeProcs.mu.Unlock()
}

// markHostDown records powered-off host state in nodeReg.down and reports
// whether the host transitioned from up to down. It tolerates a nil map so a
// crash fault called before the first run's nodeRegReset remains a safe no-op.
func markHostDown(host uint32) bool {
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	if nodeReg.down == nil {
		nodeReg.down = make(map[uint32]bool)
	}
	wasUp := !nodeReg.down[host]
	nodeReg.down[host] = true
	return wasUp
}

// nodeNames resolves numeric runtime host and process IDs back to their
// declared names for post-run failure diagnostics. ID 0 is the unnamed root
// scope ("", "").
func nodeNames(host, proc uint32) (hostName, procName string) {
	if host == 0 && proc == 0 {
		return "", ""
	}
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	if host != 0 {
		for name, id := range nodeReg.hosts {
			if id == host {
				hostName = name
				break
			}
		}
	}
	if proc != 0 {
		for k, id := range nodeReg.procs {
			if id == proc {
				procName = k.name
				break
			}
		}
	}
	return hostName, procName
}

func activeProcAdd(inst procInstance) {
	activeProcs.mu.Lock()
	if activeProcs.byProc == nil {
		activeProcs.byProc = make(map[uint32][]procInstance)
	}
	if activeProcs.bySlot == nil {
		activeProcs.bySlot = make(map[uint32]procInstance)
	}
	activeProcs.byProc[inst.proc] = append(activeProcs.byProc[inst.proc], inst)
	if inst.slot > 0 {
		activeProcs.bySlot[inst.slot] = inst
	}
	activeProcs.mu.Unlock()
}

func activeProcPopSlot(slot uint32) (procInstance, bool) {
	activeProcs.mu.Lock()
	defer activeProcs.mu.Unlock()
	inst, ok := activeProcs.bySlot[slot]
	if !ok {
		return procInstance{}, false
	}
	delete(activeProcs.bySlot, slot)
	insts := activeProcs.byProc[inst.proc]
	for i, cur := range insts {
		if cur.slot == slot {
			insts = append(insts[:i], insts[i+1:]...)
			break
		}
	}
	if len(insts) == 0 {
		delete(activeProcs.byProc, inst.proc)
	} else {
		activeProcs.byProc[inst.proc] = insts
	}
	return inst, true
}

func activeProcInstances(proc uint32) []procInstance {
	activeProcs.mu.Lock()
	defer activeProcs.mu.Unlock()
	return append([]procInstance(nil), activeProcs.byProc[proc]...)
}

func activeProcSlotsForReset(host, proc uint32) []uint32 {
	activeProcs.mu.Lock()
	insts := activeProcs.byProc[proc]
	slots := make([]uint32, len(insts))
	for i, inst := range insts {
		slots[i] = inst.slot
	}
	dstRecordCausalEvent(causalResetProcessConns, 0, host, 0, proc, 0, int64(len(slots)), 0, 0, "")
	activeProcs.mu.Unlock()
	return slots
}

func activeProcPopAll(proc uint32) []procInstance {
	activeProcs.mu.Lock()
	defer activeProcs.mu.Unlock()
	insts := activeProcs.byProc[proc]
	if len(insts) == 0 {
		return nil
	}
	delete(activeProcs.byProc, proc)
	for _, inst := range insts {
		delete(activeProcs.bySlot, inst.slot)
	}
	return insts
}

// activeProcInstancesOnHost returns the live process invocations running on
// host, sorted deterministically by (proc, pid) so CrashHost validates and
// tears down victims in a reproducible order.
func activeProcInstancesOnHost(host uint32) []procInstance {
	activeProcs.mu.Lock()
	var victims []procInstance
	for _, insts := range activeProcs.byProc {
		if len(insts) > 0 && insts[0].host == host {
			victims = append(victims, insts...)
		}
	}
	activeProcs.mu.Unlock()
	slices.SortFunc(victims, func(a, b procInstance) int {
		if a.proc != b.proc {
			if a.proc < b.proc {
				return -1
			}
			return 1
		}
		if a.pid < b.pid {
			return -1
		}
		if a.pid > b.pid {
			return 1
		}
		return 0
	})
	return victims
}

func activeProcPopHost(host uint32) []procInstance {
	victims := activeProcInstancesOnHost(host)
	if len(victims) == 0 {
		return nil
	}
	activeProcs.mu.Lock()
	for _, inst := range victims {
		delete(activeProcs.bySlot, inst.slot)
		delete(activeProcs.byProc, inst.proc)
	}
	activeProcs.mu.Unlock()
	return victims
}

func init() { dstSetHostDeclaredHook(hostDeclared) }

// hostDeclared reports whether id names a declared host of the current run:
// host 0 (the root) always exists, and declared ids are allocated
// contiguously from 1, so the declared set is exactly [0, nextHost]. Queried by
// net through the runtime relay for the unowned-address dial blackhole.
func hostDeclared(id uint32) bool {
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	return id <= nodeReg.nextHost
}

// admitProcAndSlot atomically ensures the logical (host, name) process counter
// and allocates a fresh per-invocation resource slot. Every refusal check runs
// before nodeReg is mutated so a rejected Process admission stays state-neutral.
func admitProcAndSlot(host uint32, name string) (proc, slot uint32) {
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	if nodeReg.procs == nil {
		nodeReg.procs = make(map[procKey]uint32)
	}
	key := procKey{host: host, name: name}
	proc, exists := nodeReg.procs[key]
	if !exists {
		proc = nodeReg.nextProc + 1
	}
	if nodeReg.nextSlot == ^uint32(0) {
		panic("testing/simulation: process slot table exhausted")
	}
	dstProcAllocEnsure(proc)
	if !exists {
		nodeReg.nextProc = proc
		nodeReg.procs[procKey{host: host, name: cloneKernelString(name)}] = proc
	}
	nodeReg.nextSlot++
	slot = nodeReg.nextSlot
	return proc, slot
}

// Host runs f as the named host with the zero HostConfig: clock synchronized
// with the universe base clock, os.Hostname equal to name, and runtime.NumCPU
// equal to the run default. Equivalent to HostWith(name, HostConfig{}, f).
func Host(name string, f func()) {
	hostWith("Host", name, HostConfig{}, f)
}

// HostWith runs f as the named host with config. Goroutines started by f and
// their descendants inherit host name, sharing its VFS, mount table, network
// stack, and clock (config.Clock), and any Process declared inside f runs on
// this host. HostWith stamps the calling goroutine's host identity for the
// duration of f and restores the prior host scope on return, so long-lived
// child goroutines spawned inside f retain the host identity after HostWith
// returns.
//
// Hosts and processes may be declared at setup or dynamically mid-run to model
// nodes joining or rebooting. Re-declaring a powered-off host boots it, whereas
// re-declaring an already-up host leaves running processes, mounts, sockets,
// and files intact and updates its clock configuration. Seeded clocks
// (BoundedSkew and BoundedDrift) derive deterministically from (seed, host) so
// reboots preserve the host's assigned skew and drift unless overridden.
//
// Calling Host or HostWith outside an active simulation simply runs f after
// verifying that name is non-empty. During an active run, Host and HostWith
// must be called from a scheduled bubble goroutine and panic if invoked from a
// foreign goroutine.
func HostWith(name string, config HostConfig, f func()) {
	hostWith("HostWith", name, config, f)
}

func hostWith(api, name string, config HostConfig, f func()) {
	var oldH, oldP uint32
	stamped := false
	defer func() {
		if stamped {
			dstPopHostScope(oldH, oldP)
		}
	}()
	declare := func() {
		if name == "" {
			panic("testing/simulation: " + api + " name must be non-empty")
		}
		if !runActive.Load() {
			return
		}
		var hid uint32
		var booted bool
		func() {
			nodeReg.mu.Lock()
			defer nodeReg.mu.Unlock()
			var exists bool
			hid, exists = nodeReg.hosts[name]
			if !exists {
				hid = nodeReg.nextHost + 1
			}
			offset := config.Clock.offsetNanos(hid)
			ppb := config.Clock.driftPPBForHost(hid)
			hostname := config.Hostname
			if hostname == "" {
				hostname = name
			}
			hostname = cloneKernelString(hostname)
			if !dstReestablishHostClock(hid, offset, ppb) {
				panic("testing/simulation: " + api + " clock skew takes the wall clock before the epoch (no real kernel accepts a pre-epoch wall clock)")
			}
			if !exists {
				if nodeReg.hosts == nil {
					nodeReg.hosts = make(map[string]uint32)
				}
				nodeReg.nextHost = hid
				nodeReg.hosts[cloneKernelString(name)] = hid
			}
			// Boot the machine only on the powered-off-to-up transition: its first
			// declaration or its first re-declaration after CrashHost. Re-declaring
			// an already-up host updates its clock without booting so live
			// processes, boot_id, and uptime origin stay intact. This runs after
			// dstReestablishHostClock so a rejected pre-epoch clock leaves host
			// state untouched.
			if !exists || nodeReg.down[hid] {
				delete(nodeReg.down, hid)
				dstBootHost(hid)
				booted = true
			}
			setHostIdent(hid, hostname, config.NumCPU)
			if booted {
				dstRecordCausalEvent(causalHostBoot, 0, hid, 0, 0, 0, offset, ppb, int64(dstCurrentHostBootCount(hid)), hostname)
			} else {
				dstRecordCausalEvent(causalHostClockRedecl, 0, hid, 0, 0, 0, offset, ppb, 0, hostname)
			}
			_, curProc := dstCurrentNode()
			oldH, oldP = dstPushHostScope(hid, curProc)
			stamped = true
		}()
		// Clock validation succeeded before identity and caller stamping. If
		// booted, initialize the host's durable disk and mount tree and bring its
		// network stack up so new dials reach its kernel, returning ECONNREFUSED
		// until a listener binds, and blackholed dials wake to retry.
		if booted && runActive.Load() {
			bootHostDisk(hid)
		}
		if runActive.Load() {
			dstNetPartitionOp(partOpHostUp, hid, 0)
		}
	}
	withBubbleDeclCaller(api, declare)
	f()
}

// withBubbleCaller enforces caller-position rules for fault, declaration, and
// inspection APIs before touching victim tables or run state. During an active
// run, calling from a goroutine outside the simulation's own synctest bubble
// would mutate run state at an unseeded wall-clock instant, so it panics
// immediately. Outside a run, inactive callers hold callerGate.RLock across op
// so activation cannot interleave mid-transition. Admitted active bubble
// callers run op directly under bubble liveness, keeping user callbacks and
// self-crash parking outside op.
func withBubbleCaller(api, guidance string, yield bool, op func()) {
	panicOutOfBubble := func() {
		panic("testing/simulation: " + api + " called during an active run from outside the run's bubble; " + guidance + " from a goroutine the simulation schedules (the run body or a goroutine started inside it)")
	}
	runInBubble := func() {
		if yield {
			dstYieldPoint()
		}
		op()
	}
	if runActive.Load() {
		if !dstInSimBubble() {
			panicOutOfBubble()
		}
		runInBubble()
		return
	}
	callerGate.RLock()
	if runActive.Load() {
		callerGate.RUnlock()
		if dstInSimBubble() {
			runInBubble()
			return
		}
		panicOutOfBubble()
	}
	defer callerGate.RUnlock()
	op()
}

func withBubbleFaultCaller(api string, op func()) {
	withBubbleCaller(api, "inject faults", true, op)
}

// withBubbleDeclCaller guards declaration APIs (Host and Process) with the same
// caller-position check as fault APIs before touching intern tables. A mid-run
// Host reboot or Process start from a foreign goroutine outside the run's
// bubble panics so unseeded wall-clock timing can never enter a simulation.
// op covers the full declaration or admission state transition, while the user
// body f and Process exit teardown execute outside op.
func withBubbleDeclCaller(api string, op func()) {
	withBubbleCaller(api, "declare topology", false, op)
}

// withBubbleInspectCaller guards inspection APIs (HostIP and HostFS) so active
// runs reject foreign non-bubble callers while inactive calls hold callerGate
// across lookup and handle construction.
func withBubbleInspectCaller(api string, op func()) {
	withBubbleCaller(api, "inspect hosts", false, op)
}

// lookupHost resolves an already-declared host name for a fault or inspection
// API, panicking during an active run if no Host or HostWith declaration has
// established name so typo'd victims never silently no-op. Outside a run it
// returns 0 for unknown names so fault calls remain no-ops, while returning the
// prior run's id for pure-identity queries and fencing HostFS handles by run
// epoch.
func lookupHost(name string) uint32 {
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	if id, ok := nodeReg.hosts[name]; ok {
		return id
	}
	if runActive.Load() {
		panic("testing/simulation: unknown host " + strconv.Quote(name) + " (no Host declaration; fault victims must name a declared host)")
	}
	return 0
}

// internPIDNS interns a ProcessConfig.PIDNamespace name on the target host's
// current boot. Empty name selects the host boot's root namespace (id 1), while
// non-empty names receive deterministic ids (2, 3, ...) in first-use order
// scoped per (host, boot) so distinct machines and post-CrashHost reboots never
// share namespace inodes while same-boot restarts naming the same namespace
// share it.
func internPIDNS(host uint32, name string) uint32 {
	if name == "" {
		return 1
	}
	key := pidnsKey{
		host: host,
		boot: dstCurrentHostBootCount(host),
		name: name,
	}
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	if nodeReg.pidns == nil {
		nodeReg.pidns = make(map[pidnsKey]uint32)
	}
	if nodeReg.pidnsNext == nil {
		nodeReg.pidnsNext = make(map[hostBootKey]uint32)
	}
	if id, ok := nodeReg.pidns[key]; ok {
		return id
	}
	hb := hostBootKey{host: key.host, boot: key.boot}
	nodeReg.pidnsNext[hb]++
	id := 1 + nodeReg.pidnsNext[hb]
	key.name = cloneKernelString(key.name)
	nodeReg.pidns[key] = id
	return id
}

// lookupProc resolves an already-declared process name on host (0 for the
// unnamed root host) for process-targeting fault APIs (CrashProcess,
// ResetProcessConns).
func lookupProc(host uint32, name string) uint32 {
	nodeReg.mu.Lock()
	defer nodeReg.mu.Unlock()
	if id, ok := nodeReg.procs[procKey{host: host, name: name}]; ok {
		return id
	}
	if runActive.Load() {
		panic("testing/simulation: unknown process " + strconv.Quote(name) + " (no Process declaration; fault victims must name a declared process)")
	}
	return 0
}

func crashProcess(hostName, name string) {
	var hid uint32
	if hostName != "" {
		hid = lookupHost(hostName)
		if hid == 0 {
			return
		}
	}
	proc := lookupProc(hid, name)
	if proc == 0 {
		return
	}
	procTeardownMu.Lock()
	defer procTeardownMu.Unlock()
	insts := activeProcInstances(proc)
	if len(insts) == 0 {
		if runActive.Load() {
			panic("testing/simulation: process " + strconv.Quote(name) + " is not live")
		}
		return
	}
	if !runActive.Load() {
		return
	}
	for _, inst := range insts {
		if dstPidOwnsBubbleMain(inst.slot, inst.pid) {
			panic("testing/simulation: CrashProcess would kill the run's main goroutine — declare a crashable process on its own goroutine (go Process(name, f))")
		}
	}
	insts = activeProcPopAll(proc)
	dstRecordCausalEvent(causalCrashProc, 0, hid, 0, proc, insts[0].pid, int64(len(insts)), 0, 0, "")
	// Follow kernel teardown order: stop threads first so victim goroutines
	// cannot observe half-closed resources, then close the process's virtual FD
	// slots, *os.File handles, mappings, listeners, and sockets.
	for _, inst := range insts {
		dstCrashProcessPid(inst.host, inst.slot, inst.pid)
	}
	for _, inst := range insts {
		dstProcessTeardown(inst.slot)
		dstNetPartitionOp(partOpCrashProcConns, inst.slot, 0)
		dstNetPartitionOp(partOpCloseProcListeners, inst.slot, 0)
	}
}

// CrashProcess kills the named process on host (`kill -9` semantics). Pass
// host == "" to target a process declared on the unnamed root host. Every
// goroutine belonging to live invocations of proc on host is descheduled
// permanently without running defers. Its pids become dead so `Kill(pid, 0)`
// returns ESRCH and `/proc/<pid>/...` entries disappear, its `*os.File`
// handles and per-process virtual FD slots close, shared open file
// descriptions and their `flock`/OFD locks release when no peer process holds
// another reference, and shared mappings unregister while their underlying
// page-cache bytes remain intact. Because the host kernel survives, active TCP
// connections owned by the victim emit TCP RST unless blackholed or already
// cleanly closed before the crash, so peers drain delivered bytes and then read
// ECONNRESET. Connected UDP peers targeting closed ports observe ECONNREFUSED,
// and listeners close. The host VFS, ephemeral mounts, and unsynced page-cache
// writes survive untouched.
//
// If the calling goroutine belongs to the victim process, CrashProcess never
// returns. A subsequent Process call with the same name on that host starts a
// fresh pid and resource slot against the surviving host state. CrashProcess
// panics during a run on an undeclared host, an undeclared or non-live process
// name, or a process whose goroutine set includes the run's main driver
// goroutine. Launch crashable processes via `go Process(name, f)`. Outside a
// run, CrashProcess is a no-op.
func CrashProcess(host, proc string) {
	withBubbleFaultCaller("CrashProcess", func() { crashProcess(host, proc) })
	if dstSelfCrashed() {
		dstParkCrashedSelf()
	}
}

// crashHost implements CrashHost before parking a self-crashing caller, so
// procTeardownMu is always released before parking.
func crashHost(name string) {
	host := lookupHost(name)
	if host == 0 || !runActive.Load() {
		return
	}
	// Refuse before tearing anything down if the target machine owns the run's
	// main driver goroutine, including root-process goroutines inside Host.
	if dstHostOwnsBubbleMain(host) {
		panic("testing/simulation: CrashHost would destroy the machine the run's main goroutine runs on — declare crashable hosts and processes on their own goroutines (go Process(name, f) inside Host)")
	}
	procTeardownMu.Lock()
	// Use defer so any refusal panic below releases procTeardownMu cleanly.
	defer procTeardownMu.Unlock()
	victims := activeProcInstancesOnHost(host)
	for _, inst := range victims {
		if dstPidOwnsBubbleMain(inst.slot, inst.pid) {
			panic("testing/simulation: CrashHost would kill the run's main goroutine — declare a crashable process on its own goroutine (go Process(name, f))")
		}
	}
	// Stop every goroutine belonging to the dying machine, combining:
	//   - every goroutine of any Process declared on the host (slot-keyed),
	//     even if momentarily executing inside a nested Host scope.
	//   - every root-process goroutine whose active or inherited Host scope
	//     includes this host, without killing the driver's root pid on other
	//     hosts.
	victims = activeProcPopHost(host)
	for _, inst := range victims {
		dstCrashProcessPid(inst.host, inst.slot, inst.pid)
		dstProcessStateTeardown(inst.slot)
	}
	dstMarkHostGoroutinesCrashed(host)
	// Tear down all kernel state on the machine: every open file description,
	// descriptor table, advisory lock, mapping (without writeback), ephemeral
	// mount, socket, and listener.
	closeHostFiles(host)
	// Mark the machine powered off before closing listeners so incoming dials
	// blackhole immediately with zero ECONNREFUSED window until a subsequent
	// Host or HostWith declaration reboots the machine.
	wasUp := markHostDown(host)
	if wasUp {
		var tearFlag uint8
		if crashTearEnabled() {
			tearFlag = 1
		}
		dstRecordCausalEvent(causalCrashHost, tearFlag, host, 0, 0, 0, int64(len(victims)), 0, 0, "")
	}
	dstNetPartitionOp(partOpHostDown, host, 0)
	dstNetPartitionOp(partOpResetHost, host, 0)
	dstNetPartitionOp(partOpCloseHostListeners, host, 0)
	// Restore the root disk from its durable platter image while preserving
	// hardware-level disk faults (FailWriteback, LimitDisk, SlowDisk).
	restoreHostDisk(host)
}

// CrashHost powers off the named host abruptly, modeling power loss or kernel
// panic. Every process and host-scoped goroutine on the machine is descheduled
// permanently without running defers. Because a powered-off machine emits no
// packets, active TCP connections with an endpoint on the host go silent:
// surviving peers drain already-delivered bytes, while in-flight bytes and UDP
// datagrams vanish and TCP peers detect host death through RetransmitTimeout
// (`ETIMEDOUT`), keepalive probes (~150s default), or `RST` (`ECONNRESET`) once
// the host reboots and receives further traffic. Connections already cleanly
// closed by the victim before power loss still deliver `io.EOF` to their peers.
// All listeners and UDP sockets close, and new TCP dials to the powered-off
// host blackhole until a subsequent Host or HostWith call reboots it.
//
// All volatile kernel state on the host vanishes: open file descriptions,
// locks, mappings, and ephemeral `tmpfs` or bind mounts reset, and the root
// filesystem reverts to its `fsync`-committed durable image covering file data
// synced via `File.Sync` and directory entries synced via parent-dir `Sync`,
// or to a seeded page/entry tear subset when Options.CrashTear is enabled.
//
// Reboot the host by calling Host or HostWith with the same name and starting
// fresh Process invocations inside it. Other hosts are unaffected. CrashHost
// panics during a run on an undeclared host name or a host owning the run's
// main driver goroutine, and is a no-op outside a run.
func CrashHost(name string) {
	withBubbleFaultCaller("CrashHost", func() { crashHost(name) })
	if dstSelfCrashed() {
		dstParkCrashedSelf()
	}
}

// Process runs f as the named process, the unit of crash/restart and OS
// resource isolation. A Process declared inside a Host or HostWith body runs on
// that host, while a Process outside any Host runs on the unnamed root host
// without creating an implicit named host. Pass host == "" to target root-host
// processes in CrashProcess and ResetProcessConns. Process names are scoped per (host, name),
// so multiple hosts may run processes with the same name concurrently.
//
// Each invocation receives a fresh pid (`os.Getpid`) and a fresh per-invocation
// OS resource slot owning `*os.File` handles, per-process virtual FD slots in
// `[2^30, 2^30+2^20)`, `mmap` mappings, working directory, environment
// variables, TCP listeners and sockets, UDP sockets, and GC callbacks, while
// sharing the logical `(host, name)` counter for cumulative memory accounting
// across restarts.
//
// When f returns or unwinds via panic, the process exits: live child goroutines
// spawned inside f are stopped, its `*os.File` handles and virtual FD slots
// close, underlying shared open file descriptions and `flock`/OFD locks release
// once no peer process holds another reference, and shared mappings unregister
// while keeping page-cache contents. Its listeners and UDP sockets close, and
// its active TCP sockets close with Linux `close(2)` semantics, sending `RST`
// when unread bytes remain in the receive buffer and `FIN` otherwise. Calling
// Process again with the same name on that host starts a fresh pid and resource
// slot sharing only host-level VFS, mount, and network state.
//
// An empty process name always panics. During an active run, Process must be
// called from a scheduled bubble goroutine and panics on foreign callers.
// Process uses the host boot's root PID namespace, while ProcessWith supports
// per-invocation ProcessConfig options.
func Process(name string, f func()) {
	processWith("Process", name, ProcessConfig{}, f)
}

// ProcessConfig configures one Process invocation. The zero ProcessConfig gives
// Process's default behavior.
type ProcessConfig struct {
	// PIDNamespace places the invocation in the named sibling PID namespace on
	// the current host boot. Names intern per (host, boot) so co-pod containers
	// or restarted processes naming the same namespace on the same host boot
	// share PID visibility, while distinct hosts and post-CrashHost reboots get
	// distinct namespaces. Empty selects the host boot's root namespace. Across
	// distinct namespaces (or distinct hosts), Kill(pid, 0) returns ESRCH and
	// /proc/<pid>/... entries return os.ErrNotExist.
	PIDNamespace string
}

// ProcessWith is Process with explicit per-invocation configuration.
func ProcessWith(name string, config ProcessConfig, f func()) {
	processWith("ProcessWith", name, config, f)
}

func processWith(api, name string, config ProcessConfig, f func()) {
	var declaredActive bool
	var declaredEpoch uint64
	var host, proc, slot uint32
	var oldH, oldP, oldSlot uint32
	var simPid, oldPid int32
	withBubbleDeclCaller(api, func() {
		if name == "" {
			panic("testing/simulation: " + api + " name must be non-empty")
		}
		declaredActive = runActive.Load()
		if !declaredActive {
			return
		}
		declaredEpoch = dstNetEpoch()
		// Admission is one transaction with teardown and competing starts.
		procTeardownMu.Lock()
		defer procTeardownMu.Unlock()
		host, _ = dstCurrentNode()
		dstCheckPidAvailable()
		proc, slot = admitProcAndSlot(host, name)
		ns := internPIDNS(host, config.PIDNamespace)
		oldH, oldP = dstSetNode(host, proc)
		oldSlot = dstSetProcSlot(slot)
		simPid = dstAllocPid()
		oldPid = dstSetProcessPid(simPid)
		activeProcAdd(procInstance{proc: proc, host: host, pid: simPid, slot: slot})
		// After dstSetNode: registration stamps the process's starttime from the
		// target host's uptime clock via the admitting goroutine's host identity.
		dstRegisterPid(simPid, ns)
		dstRecordCausalEvent(causalProcStart, 0, host, 0, proc, simPid, 0, 0, 0, config.PIDNamespace)
	})
	// Registered FIRST so it runs LAST, after the exit-teardown defer below has
	// completed and released procTeardownMu. If the enclosing invocation died
	// while this nested Process body ran, restoring oldPid/oldSlot would hand a
	// dead process a running goroutine, so park forever instead, including
	// during panic unwind.
	defer func() {
		if runActive.Load() && oldSlot > 0 && !dstSlotAliveSim(oldSlot) {
			dstParkCrashedSelf()
		}
	}()
	defer func() {
		// Teardown belongs to the run admitted under callerGate. A pre-run
		// Process body may span activation, and its stale proc/PID identity must
		// never apply to that new run.
		valid := declaredActive && runActive.Load() && dstNetEpoch() == declaredEpoch
		if valid && dstProcessHasResources(slot) {
			// Yield at user depth while still carrying simPid when this exiting
			// invocation owns open kernel resources so DPOR has a scheduling
			// boundary before kernel-owned exit teardown without adding steps to
			// resource-clean exits.
			dstYieldPoint()
		}
		// Restore caller identity BEFORE acquiring procTeardownMu so a
		// concurrent crash of this logical process cannot mark the exiting
		// caller goroutine while it waits.
		dstSetProcessPid(oldPid)
		dstSetProcSlot(oldSlot)
		dstSetNode(oldH, oldP)
		if !valid {
			return
		}
		// Atomically pop this invocation's instance under procTeardownMu: if a
		// concurrent CrashProcess, CrashHost, or mapping fault already claimed
		// and tore down slot while this goroutine waited for procTeardownMu,
		// activeProcPopSlot returns false and exit does nothing.
		procTeardownMu.Lock()
		defer procTeardownMu.Unlock()
		inst, ok := activeProcPopSlot(slot)
		if !ok {
			return
		}
		var exitFlags uint8
		if dstCallerDeferPanicking() {
			exitFlags = 1
		}
		dstRecordCausalEvent(causalProcExit, exitFlags, inst.host, 0, inst.proc, inst.pid, 0, 0, 0, "")
		dstStopProcessThreads(inst.host, inst.slot, inst.pid)
		dstProcessTeardown(inst.slot)
		dstNetPartitionOp(partOpCloseProcConns, inst.slot, 0)
		dstNetPartitionOp(partOpCloseProcListeners, inst.slot, 0)
		dstUnregisterPid(inst.host, inst.pid)
	}()
	f()
}
