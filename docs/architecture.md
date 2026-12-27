# `godst` Architecture

This document explains how `godst` builds on upstream Go's `testing/synctest` bubble to turn
unmodified concurrent and distributed Go programs into a deterministic function of a `uint64` seed
without sacrificing stock-Go compilation parity. For the complete `testing/simulation` API manual
see [`docs/README.md`](README.md); for the normative contracts that govern the implementation see
[`docs/dst/`](dst/).

---

## 1. Building on `testing/synctest` (Rather Than User-Space Shims)

Deterministic simulation testing in Go traditionally tries to interpose user-space dependency
injection interfaces (`Clock`, `FS`, `Transport`) above the standard library. That approach hits a
structural wall: every library and transitive dependency must be rewritten around custom shims, yet
the Go **runtime itself** remains nondeterministic — goroutine scheduling, `select` case polling,
map iteration, `sync.Mutex` starvation switches, background GC marking and finalizers, `mmap` page
visibility, and unmodified standard-library `net`/`os` calls all bypass user-space interfaces.

Upstream Go's `testing/synctest` (`internal/synctest`) already put the right foundational primitive
directly inside the runtime:

- **The `synctest` foundation:** An isolated goroutine-group **bubble** (`g.bubble`), durable-park
  quiescence detection (`synctest.Wait`), and a `0ns`-execution virtual clock (`time.Sleep`,
  `time.Timer`, `time.Ticker`) that advances chronologically only when every goroutine in the bubble
  is durably blocked.

By design, `testing/synctest` stops at single-process virtual time: it deliberately leaves
simultaneously runnable goroutines and mutex acquisition unordered, leaves `net` and `os` on the
host kernel, and leaves garbage collection asynchronous.

`godst` builds `testing/simulation` as a sibling directly on top of that `synctest` bubble —
preserving native `time.Sleep` and `synctest.Wait()` semantics while extending the bubble across the
remaining runtime, compiler, and kernel boundaries:

1. **Deterministic scheduling & causality inside the bubble:** Seeded runnable-goroutine selection
   (`dstSchedRand`, `PCT`, and compiler-assisted `-race` memory-access `DPOR`), per-goroutine
   `g.dstrand` randomness, and contention-pure `sync.Mutex` starvation handoffs.
2. **Bubble-owned deterministic GC:** Allocation-triggered stop-the-world in-bubble collection with
   synchronous sweep and a registration-ordered finalizer/`AddCleanup` drain executing inside the
   bubble.
3. **Multi-host kernel & network virtualization:** Running `N` isolated processes across `M`
   simulated hosts (`Universe` → `Host` → `Process`) inside one `synctest` bubble over in-memory
   full-mesh TCP/UDP, 4 KiB page-cache `os`/`os.Root` filesystems, `mmap`, advisory locks, `futex`,
   per-host clock skew/drift, and `CrashHost`/`CrashTear` power-loss faults — bounded by fail-closed
   interception fences so unmodified `net`, `os`, `syscall`, `time`, `sync`, `context`, `math/rand`,
   and `crypto/rand` code can never leak out to the host OS.

### Governing Soundness & Completeness Contract

Every mechanism in `godst` is bound by two top-level rules ([`dst/design.md`](dst/design.md)):

- **Soundness (`simulated executions ⊆ real runtime + OS executions`):** The simulator never invents
  synthetic choices that violate Go or Linux ordering guarantees (such as breaking channel FIFO,
  violating a happens-before edge, or firing a timer early). Instead, `godst` hooks **only** the
  choice points where the Go runtime or OS kernel already makes an unspecified or nondeterministic
  decision. Minimality and soundness are the same property.
- **Explicit completeness boundary:** Single-threaded cooperative scheduling (`GOMAXPROCS=1` with
  async signal preemption disabled) reproduces **logical concurrency faults** (ordering bugs,
  atomicity violations, deadlocks, lost wakeups, split-brain, torn crash recovery). To reach bugs
  requiring preemption *between* blocking primitives, `-tags dst -race` instruments shared-memory
  accesses as cooperative yield points driven by **Dynamic Partial-Order Reduction (DPOR)**.
  Hardware weak-memory reorderings (torn/reordered machine reads) remain the complementary domain of
  the `-race` happens-before detector.

---

## 2. Zero-Deviation Primary Toolchain & Build-Mode Inertness

`godst` is designed to be installed as a developer's **primary daily `go` binary**, not a sidecar
fork reserved for special CI jobs. That requires strict zero-deviation guarantees when `-tags dst`
is omitted:

- **Instruction-identical untagged codegen (`INV-VANILLA`):** `TestUntaggedTextIdenticalToStock`
  (`src/testing/simulation/vanilla_text_test.go`) compiles a probe corpus with both `godst`
  (untagged) and the exact upstream base Go release toolchain on `amd64` and `arm64`, verifying
  identical `.text` symbol sets, zero `dst` symbol references, and instruction-identical function
  bodies (modulo `.rodata`/`.data` link relocations shifted solely by the `-dst.N` version suffix in
  `runtime.buildVersion`).
- **Identical type shapes & inlinability (`INV-TYPESHAPE`):** Runtime and standard-library struct
  layouts and compiler inlining budgets (`TestIntendedInlining` and `go tool dist test`) match stock
  Go in untagged builds.
- **Cache-safe custom toolchain naming:** Releases use `goX.Y.Z-dst.N` (for example,
  `go1.27.5-dst.19`), which `cmd/go`'s toolchain-version parser accepts natively under
  `GOTOOLCHAIN=local`. On `-dst.N` builds, tool `-V=full` output embeds the compiler/linker binary's
  content ID, automatically invalidating `GOCACHE` objects across toolchain rebuilds.
- **Build-mode inertness under `-tags dst`:** Even in a `-tags dst` test binary, goroutines running
  *outside* an active `simulation.Run` bubble execute normal host Linux syscalls and runtime paths
  (apart from the fixed process-wide map hash seed required for cross-process determinism). This
  property lets a single test binary execute an operation sequence against **real Linux** and then
  replay the identical sequence inside **`simulation.Run`** to diff outcomes directly.

---

## 3. System Layers & The Interception Boundary

```mermaid
flowchart TD
    API["testing/simulation & testing/synctest Test Surface (Run, TestWith, WorldTest, Host, Process, ExploreTest, Replay, Wait)"]
    SUT["Unmodified Go Program Under Test (net, os, syscall, time, sync, rand)"]
    Bubble["internal/synctest Bubble & Virtual Clock (0ns execution; chronological wake at quiescence)"]
    Sched["Runtime Determinism Core (GOMAXPROCS=1, dstSchedRand, g.dstrand tree, mutex lost-wakeup flip, STW GC & drain)"]
    Net["Simulated Full-Mesh TCP & UDP (127.0.0.1 + 10.0.0.id, LinkConfig latency/loss/reorder/partitions)"]
    FS["Simulated Host Page-Cache FS & VM (4 KiB pages, os.Root, mmap, flock/OFD, futex, CrashTear)"]
    Fence["Fail-Closed Interception Fences (cgo, os/exec, os/signal, os.Executable, raw host fds -> deterministic error or panic)"]

    API --> SUT
    API -->|"synctest.Run"| Bubble
    API -->|"go:linkname"| Sched
    SUT --> Bubble
    SUT --> Net
    SUT --> FS
    SUT --> Sched
    Bubble -->|"go:linkname"| Sched
    Net --> Sched
    FS --> Sched
    SUT -.->|"unmodeled host escape"| Fence
```

### Fail-Closed Interception Fences

A simulator that silently falls back to the host kernel on an unmodeled call produces false
confidence and irreproducible flakes. Inside a simulation bubble, every unmodeled host boundary is
**fenced** ([`dst/design.md`](dst/design.md)):

- **Fail-closed error & panic fences:** Error-returning unmodeled APIs — spawning OS subprocesses
  (`os/exec`, `os.StartProcess`, `syscall.ForkExec`/`Exec`) and `os.Executable` — return
  deterministic `"unsupported under deterministic simulation"` errors (and `SYS_CLOSE` / `Close()`
  on ungranted host file descriptors returns `syscall.EBADF` without touching the host descriptor),
  while errorless or raw trap surfaces — `cgo` (`cgocall`), `os/signal`, `(*os.File).Fd()` on
  simulated pipes or `InheritFile` capabilities, ungranted host `*os.File` I/O, and unmodeled raw
  `syscall` traps — panic loudly and deterministically.
- **Controlled stdio & explicit file capabilities:** `os.Stdin` is fenced. Ungranted writes to
  `Stdout`/`Stderr` (`fd 1`/`fd 2`) are captured off-heap per `(host, process, pid, fd)` with zero
  heap or scheduler perturbation and flushed only when a test or exploration run fails. When a test
  genuinely needs a host file handle (such as writing a trace artifact), `simulation.InheritFile`
  grants a typed `*os.File` capability scoped to the root body without exposing raw numeric fds.

---

## 4. Per-Goroutine Causality & Contention-Pure Synchronization

### Why Global or Per-`M` RNG Seeding Fails Under Load

In stock Go, `select` case polling draws from the per-OS-thread (`M`) `cheaprand` stream, and map
seeds/iterators draw from the per-`M` `chacha8` stream. Those exact same per-`M` streams are *also*
consumed by runtime internals: work stealing, goroutine tracking sequence numbers, GC pacer/mark
sampling, and heap profiling.

Seeding a global or per-`M` RNG looks deterministic on an idle laptop, **but breaks under real OS
CPU load** (empirically diverging ~1% under load and 58/60 runs under `GOMAXPROCS=4` `M`-churn
during `godst` bring-up): OS thread scheduling changes how many internal runtime draws occur and
which `M` a goroutine runs on, shifting every subsequent `select` and `map` draw.

### The `g.dstrand` Splitmix64 Tree

`godst` classifies every runtime random draw as either **application-observable** or
**runtime-internal**:

- **Application-observable draws** (`select` poll order, `maps.rand`, `math/rand` and
  `math/rand/v2` top-level functions, `hash/maphash`, `crypto/rand`, `sync.Pool`, and equal-deadline
  virtual-timer tiebreaks) route to a **per-goroutine deterministic RNG (`g.dstrand`)** structured
  as a causal tree:
  - `simulation.Run` roots the bubble main goroutine from the run seed (salted per bubble so
    individual tests reproduce identically regardless of suite execution order).
  - Every `go` statement (`newproc1`) and func-based timer registration (`time.AfterFunc`,
    `context.WithTimeout`) forks a deterministic child stream from its parent goroutine's state.
- **Runtime-internal heuristic draws** (work stealing, `trackingSeq`, `malloc`/mprof sampling,
  treap balancing tickets) stay on per-`M` streams (with `mrandinit` isolated onto `bootstrapRand`
  so creating a new `M` on a user goroutine's stack never advances `g.dstrand`).

Because a goroutine's `g.dstrand` depends solely on its own logical ancestry and operations, its
stream is completely invariant to OS thread assignment, CPU load, and foreign non-bubble goroutines
(0 divergences across 150/150 heavy-load runs and 60/60 `M`-churn runs).

### Wall-Clock-Free `sync.Mutex` Starvation Mode

Stock Go's `sync.Mutex` flips from barging mode to FIFO starvation mode when a waiter has waited
longer than **1 millisecond of real wall-clock time** (`runtime.nanotime`). Under simulation, wall
time varies with host CPU speed, causing same-seed runs to flip mutex handoff order
nondeterministically. Replacing wall time with the virtual clock does not work either when no timer
advances during pure lock contention.

`godst` determinizes mutex starvation purely on **contention depth**: inside a bubble, a waiter
flips its `sync.Mutex` into starvation mode after exceeding **64 lost wakeups** (`lostWakes > 64`)
within a single `Lock` call (`src/internal/sync`). Every simulated flip corresponds to a valid
real-world execution (`> 64` lost handoffs exceed 1 ms under some real schedule),
starvation-dependent programs retain liveness, and wall-clock time never touches the schedule.

---

## 5. Schedule Exploration, Access-Level DPOR & Deterministic GC

### From Coarse Yields (`Random`, `PCT`) to Access-Granularity `DPOR`

Pinning `GOMAXPROCS=1` and routing runnable-goroutine selection (`dstFindRunnable` /
`dstSchedSelect`) through seeded `Random` or Probabilistic Concurrency Testing (`PCT`) explores
interleavings across **coarse cooperative yield points** (channels, `select`, mutex contention, I/O,
goroutine spawn, `runtime.Gosched`).

However, an atomicity bug between two shared-memory accesses that never block in between has **zero
coarse yield points** — random seed sweeps miss it 200 times out of 200 ([`dst/exploration.md`](dst/exploration.md)).

Under `go test -tags dst -race`, `godst` closes that granularity gap:

1. **Safe-by-construction memory-access yields:** The Go compiler already inserts `-race` hooks
   (`raceread`, `racewrite`, `racereadrange`, `racewriterange`) into user and non-primitive stdlib
   code while excluding `runtime`, `internal/runtime/*`, `sync`, and `sync/atomic` via
   `NoInstrument` / `NoRaceFunc`. Yielding inside a synchronization primitive or scheduler lock is
   therefore unrepresentable by construction, and a runtime safe-point guard skips any residual
   pinned context.
2. **Stateless Source-DPOR + `-race` Oracle:** `Explore` / `ExploreTest` (`Mode: simulation.DPOR`)
   tracks happens-before vector clocks across memory accesses and synchronization objects, exploring
   only schedules that reverse conflicting concurrent accesses while TSan simultaneously flags true
   data races. Any discovered panic, assertion failure, deadlock, or data race emits a self-contained
   `simulation.Replay(...)` witness that runs in milliseconds as a permanent regression test.

### Deterministic Stop-The-World GC & Bubble-Owned Callback Drain

Leaving Go's concurrent garbage collector untouched breaks determinism in two ways: the GC pacer
computes trigger goals from wall-clock mark durations (`mgcpacer.go`), and asynchronous `fing` /
cleanup workers execute a nondeterministic number of finalizers outside any `synctest` bubble
(panicking immediately if a finalizer touches a bubble channel).

`godst` replaces both inside simulation runs ([`dst/gc.md`](dst/gc.md)):

- **Allocation-triggered STW in-bubble GC & serialized sweep:** GC triggers deterministically on
  relative bubble heap growth, runs stop-the-world, and sweeps the entire unreachable set
  synchronously (without racing background `bgsweep`) so weak-pointer clearing (`weak.Pointer`) is
  completed and every dead finalizer/cleanup special is queued before resuming.
- **Bubble-owned synchronous finalizer & `AddCleanup` drain:** Because span sweep discovers dead
  objects in heap-address-dependent layout order, `godst` stamps every callback registered via
  `runtime.SetFinalizer` or `runtime.AddCleanup` inside a bubble with a monotonic registration
  sequence plus the caller's `(run epoch, process invocation slot, host, boot, PID)` and sorts each
  drained batch by **registration sequence** on a dedicated bubble goroutine at quiescence —
  eliminating heap-address sensitivity, adopting the owner's host/process identity, supporting
  channel operations and nested allocations, cancelling cleanly on process exit or host crash/reboot,
  and deferring any foreign pre-run callbacks until after the simulation exits.

---

## 6. Distributed Worlds, Kernel Models & Differential Conformance

### `Universe` → `Host` → `Process` Isolation

Distributed systems are not single processes sharing memory — they are `N` processes across `M`
hosts where co-located processes share a disk and network stack while keeping separate address
spaces and file descriptor tables ([`dst/faults.md`](dst/faults.md)):

| Layer | Runtime / Kernel State Owned |
| --- | --- |
| **Universe** | Single deterministic scheduler (`dstSchedRand`), base virtual clock, Go heap & deterministic STW GC, root seed, inter-host virtual network fabric. |
| **Host** (`g.dstHost`) | Sparse 4 KiB page-cache filesystem tree & durable platter, hostname, routable `10.0.0.<id>` IP & loopback (`127.0.0.1`/`::1`), TCP/UDP port spaces, `NumCPU`, clock skew/drift/NTP offset, per-`(host, boot)` `boot_id`, uptime origin, and PID tables. |
| **Process Invocation** (`g.dstProc`, `g.dstProcSlot`) | Per-`(host, boot)` PID & PPID (`PIDNamespace`, `/proc/<pid>/stat`), working directory (`cwd`), open `*os.File` descriptors, `mmap` regions, `flock` & OFD locks, sockets/listeners, copy-on-write environment (`Getenv`/`Setenv`), and callback liveness. |

`Host` and `Process` declarations work both at test setup (or declaratively via `WorldTest`) and
dynamically mid-run to model cluster membership changes, rolling restarts, and node reboots.

### Modeled Network, Storage & Crash-Tear Semantics

- **Full-mesh TCP & UDP (`src/net`):** Models TCP stream buffering, send-buffer backpressure,
  half-close (`CloseRead`/`CloseWrite`), keepalive, `TCP_USER_TIMEOUT`, `SO_REUSEADDR`, and
  connection resets alongside UDP datagrams (`*net.UDPConn`, `SO_REUSEPORT` load-balancing groups,
  connected-UDP `ECONNREFUSED`), with per-link `LinkConfig` latency, jitter, bandwidth throttling,
  UDP packet drop/duplication/reordering, and symmetric, one-way, refuse (`ECONNREFUSED`), or
  whole-host (`IsolateHost`) network partitions.
- **Page-cache storage, `mmap`, locks & `CrashTear` (`src/os`, `src/syscall`):** Models `os` and
  capability-scoped `os.Root` operations over 4 KiB pages, `MAP_SHARED` file mappings,
  `MAP_PRIVATE | MAP_ANON` reservations (`PROT_NONE`, `MADV_DONTNEED`), BSD `flock`, Linux OFD
  byte-range locks, `fallocate`, `SEEK_DATA`/`SEEK_HOLE`, and shared `futex`. On `CrashHost`,
  processes die instantaneously without running `defer`s; with `Options.CrashTear`, unsynced dirty
  pages and un-`fsync`ed directory entries tear at page/byte granularity drawn from the fault RNG,
  exposing missing `f.Sync()` or parent-directory `Sync()` barriers in storage engines and WALs.

### Self-Verifying Simulator Suites

A simulator is only as trustworthy as its fidelity to real Linux and its freedom from hidden
entropy leaks. Two dedicated suites in `src/testing/simulation/` enforce both continuously:

1. **Differential Linux Conformance (`testing/simulation/conformance`):** Exploiting build-mode
   inertness, each test generates seeded operation grammars for **pipes, TCP, UDP, `os` filesystem,
   and `os.Root`**, runs them against the **real Linux kernel** outside `simulation.Run`, replays
   the identical sequence inside `simulation.Run`, and diffs normalized error identities
   (`syscall.Errno`), byte counts, and observable state. Every intentional model simplification must
   appear in a machine-checked allowlist; any unrecorded divergence *or* stale allowlist entry fails
   CI.
2. **Determinism & Schedule-Diversity Sweeps (`testing/simulation/determinism`):** Runs a full
   multi-host TCP/UDP/FS/timer/map/mutex workload across repeated in-process runs, re-executed child
   processes (probing ASLR heap/mmap address randomization), perturbed `TZ` / `LC_ALL` / `cwd` /
   `GOMAXPROCS` environments, and `-race`, requiring **byte-identical execution transcripts** —
   while an observation-neutral decision tracer simultaneously enforces a distinct-schedule floor so
   seed sweeps genuinely explore diverse interleavings.

---

## 7. Mechanical Upstream Go Tracking

`godst` lives as a standalone repository carrying upstream `golang/go`'s full commit history and
release tags ([`dst/releases.md`](dst/releases.md)). Because `godst` serves as a primary `go`
toolchain, tracking upstream Go point releases (including security fixes) is mechanical and
fail-closed:

- **Clean-tree port merges (`task port BASE=go1.N.M`):** `main` is append-only (never rebased or
  force-pushed). Moving to a new upstream release tag constructs a merge commit whose tree is built
  from the **exact new upstream tag tree plus the `godst` patch delta** — never git's three-way
  merge, which would otherwise leak backports from an older `release-branch.go1.X` into `1.X+1`.
- **Byte-exact delta survival (`task port:check` & `task port:verify`):** Mechanically verifies that
  the fork's delta path set survived unchanged (unless explicitly acknowledged via `ALLOW`) and that
  every fork-touched file upstream did *not* modify between bases remains **byte-identical** to the
  pre-port tip (unless acknowledged via `ALTERED`); `task port:check` additionally compiles `std` in
  both untagged and `-tags dst` modes (`task build:both`), while `task port:verify` re-audits any
  committed port merge purely from Git objects.
- **Intercepted-surface audit (`task port:audit`) & fail-closed freshness (`stale-base.sh`):**
  Every port audits upstream diffs across `PORT_SURFACE` for new `//go:linkname`s, generated syscall
  tables, `GODEBUG`/`GOEXPERIMENT` defaults, or raw time/entropy reads. Both `tagwatch` and the
  release workflow run `.github/scripts/stale-base.sh` (failing closed if upstream cannot be
  queried) to refuse cutting any `godst` release on a base superseded by a newer upstream point
  release.
