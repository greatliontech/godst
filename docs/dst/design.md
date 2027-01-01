# Deterministic Simulation Testing (DST) for Go

Status: **working**. This is the design contract for a fork of the Go toolchain that adds
**deterministic simulation testing** to the runtime. Built with `-tags dst` and driven through the
`testing/simulation` public API, a program's goroutine scheduling, runtime randomness, time, garbage
collection, and process identity become a reproducible function of a seed. It is a general-purpose
facility — any Go program can use it; it is not tied to any particular application. godst is
**upstream Go plus DST patches**, not a divergent fork: an untagged (non-`-tags dst`) build is the
upstream toolchain and serves as a consumer's primary `go` (the contract is "Untagged footprint
(contract)" below). Code conforms to this doc, not the reverse.

## The problem

A concurrent Go program is hard to test deterministically because the **runtime itself** injects
nondeterminism into "what happens next": the goroutine schedule, `select` poll order, map iteration
order, `math/rand`/`crypto/rand`, GC timing, and wall-clock time all vary run to run. So a
concurrency bug that reproduces one run in a thousand is nearly impossible to debug, and a green test
proves little about the interleavings it did *not* happen to hit.

DST removes that. Inside `testing/simulation.Run(seed, f)`, every source above is a deterministic
function of `seed`: the same seed replays the same execution — every goroutine interleaving, every
random value, every GC cycle — so a failure found once is reproducible forever, and sweeping seeds
explores the interleaving space systematically (optionally PCT-directed; see Seq 5).

It builds on `testing/synctest`, which virtualizes time and provides the goroutine-group "bubble",
and adds the piece synctest deliberately does not: **ordering of runnable goroutines** (synctest's own
docs note it does not order runnable goroutines or mutex acquisition). Without that, determinism on a
concurrent path requires structuring the program so exactly one goroutine is runnable per step — a
fragile discipline that does not survive real concurrency. DST moves that ordering from program
discipline to **runtime enforcement**, so determinism holds with *many* runnable goroutines.

What DST does **not** virtualize: unsupported network kinds, cgo, raw syscalls, processes, and
signals — each **fenced** (a loud, deterministic refusal for bubble goroutines; see "The
interception boundary") rather than silently reaching the host — and, deliberately, the standard
streams explicitly granted through an inherited-file capability; see "Deterministic pipes and the
stdio stance"). TCP `net.Dial`/`net.Listen` and UDP `net.ListenPacket`/`ListenUDP`/`DialUDP`/`Dial("udp*", ...)` are modeled by the in-memory deterministic
network below, the filesystem by the in-memory deterministic filesystem, and `os.Pipe` by the
in-memory deterministic pipe (all per-bubble, all reset by the run epoch); what remains is modeled
in-memory by the program under test or avoided. The remaining pending fault axes are OOM kill and
scheduling (straggler) — see the Roadmap.

## The core idea (why the minimum is small)

Inside a `synctest` bubble, with `GOMAXPROCS=1`, `asyncpreemptoff=1`, and I/O modeled in-memory, the
*only* remaining nondeterminism in "which goroutine runs next" is:

1. `select` poll order — `select.go` (`cheaprandn`).
2. map iteration order — per-map seed + iterator offsets (`internal/runtime/maps`, via `maps.rand`).
3. sysmon's wall-clock-driven `retake`/`preemptone` (10ms, `proc.go:6672` `forcePreemptNS`) and
   time-driven `forcegc`.

**Make (1)+(2) per-goroutine deterministic; neutralize (3).** Then the bubble is a deterministic
function of the seed *even with many runnable goroutines*. The local run queue at `GOMAXPROCS=1` is
already FIFO and deterministic given deterministic enqueue order — and enqueue order is deterministic
once select and map order are seeded and async/sysmon perturbation is gone.

**Why per-goroutine, not "seed the global RNG" (corrects an earlier cut).** select draws from the
per-m `cheaprand` stream and maps from the per-m `chacha8` stream. Those streams are *also* consumed
by runtime internals — work stealing (`proc.go:3845`), per-goroutine tracking
(`newg.trackingSeq = cheaprand()`, `proc.go:5408`) — and are *per-m*. So merely seeding the global
RNG (Seq 1a) makes select/map order reproducible only in a fully controlled run: under real OS load
the number of those internal draws, which m a goroutine lands on, and load-dependent helper-goroutine
creation all vary, shifting the application's select/map stream (measured: ~1% divergence under CPU
load; one churn run diverged 58/60). The fix is a **per-goroutine deterministic RNG** (`g.dstrand`,
splitmix64) seeded as a **deterministic tree**: the root from the DST seed (via the `testing/simulation`
API — see Enablement below; each `synctest` bubble re-roots independently),
each child from its parent at `newproc1` (and each func-based bubble timer at `(*timer).modify`, so
`time.AfterFunc` and `context.WithTimeout` callbacks spawned from `g0` inherit deterministic per-g RNG
and host/process liveness). select poll order and `maps.rand` draw from this per-g
stream under DST, so a goroutine's select/map order is a function of its own logical history only —
immune to m assignment, scheduler draws, and load (measured: 0 divergences, 150/150 under heavy load,
and 60/60 under GOMAXPROCS=4 M-churn). See `rand.go` `dstrandUint64`.

**Audit of the per-m RNG surface (which draws are routed per-g).** An audit of every `cheaprand`/
`rand` consumer classifies each as application-observable (must be per-g) or runtime-internal
(left per-m — its load-dependent draw count is semantically irrelevant, and routing it per-g would
*re-merge* load-dependent draws into a goroutine's stream). Routed **per-g**: select poll order
(`select.go`), map seed + iteration (`maps.rand` → `rand`), the `math/rand` and `math/rand/v2`
globals and `sync.Pool` (all linkname'd through `runtime.rand`/`runtime.randn`), and the fake-timer
ordering tiebreak for synctest-bubble timers with equal wake time (`time.go`). Left **per-m**
(runtime-internal heuristics): work stealing, `trackingSeq`, GC pacer/mark, mprof/malloc sampling,
itab and symtab cache eviction, `sema` treap ticket (the ticket only balances the treap; wake order
among same-address waiters is upstream queue policy — FIFO for first-time waiters, requeue-to-front
for re-waiters (`queueLifo`) — and is unaffected by the per-m draw), and `lock_spinbit` mutex
anti-starvation (runtime `lock2`, not `sync.Mutex`). Exempted
specially: `mrandinit` seeds a new m from `bootstrapRand` under DST rather than `rand`, because it can
run on a *user* goroutine's stack (`ready → wakep → newm`) and would otherwise advance that
goroutine's per-g stream by a load-dependent amount.

`randomizeScheduler` (`proc.go:7515`, today `const = raceenabled`) is the Go team's own
"perturb every scheduling decision" hook; it already sits at `runqput`/`runqputslow`/`runqputbatch`
(`proc.go:7534/7585/7623`). The change turns it from a compile-time chaos const into a runtime,
seeded, *controllable* policy — and routes `select` through the same seeded source.

## Enablement: the `testing/simulation` API (the control surface)

DST is enabled and seeded through a **public API**, not GODEBUG. The original `GODEBUG=dstseed`
knob has been **removed**.

The public API lives at **`testing/simulation`**, a sibling of the `testing/synctest` it builds on:
the user surface is a thin wrapper over `runtime`, `internal/synctest`, and the `testing` package's
synctest child-`T` bridge, while the determinism *mechanism* lives in `runtime` and is reached via
`//go:linkname`. This mirrors how `testing/synctest` is the public face of an `internal/synctest`
mechanism — the public name is a testing construct, not a `runtime` sub-package.

- **`simulation.Run(seed uint64, f func())`** is the entry point. It **enforces the determinism
  preconditions itself** — they are not user knobs that can be forgotten: it sets `GOMAXPROCS(1)`,
  disables async preemption, activates DST + seeds, runs `f` in a `synctest` bubble (re-rooted from
  the seed), and restores everything on return (including on panic) — including container-aware
  GOMAXPROCS *auto mode* when the process was in it (the pin sets the manual flag, which is what
  blocks the sysmon auto-updater for the run; the runtime's update-helper goroutine re-parks rather
  than exits when it observes the pin, so an update pushed just before run entry cannot permanently
  kill automatic updates — `TestUpdateMaxProcsHelperSurvivesCustomBail`). The pin is also closed
  against a foreign `GOMAXPROCS`/`SetDefaultGOMAXPROCS` call racing run entry: the setters re-check
  `dstActive` under their stop-the-world and drop the update, and `Run` verifies the pin held after
  activation, panicking loud rather than running a silently nondeterministic simulation
  (`TestDSTGOMAXPROCSDelayedSTWDropped`, `TestDSTGOMAXPROCSEntryRace`). `Run` is bubble-scoped: each
  call is an independent, order-immune deterministic universe (the per-g tree re-roots per bubble in
  `synctestRun` via `dstBubbleMainRoot`, salted relative to the activation root so the bubble main does
  not replay the run caller's draw sequence), so a failing test reproduces identically in isolation.
- **`simulation.Test(t *testing.T, seed uint64, f func(*testing.T))`** is the `testing`-oriented
  entry point. It has the same deterministic envelope as `Run`, and gives `f` a bubble-scoped child
  `*testing.T` with these control semantics: `t.Fatal`/`FailNow` aborts the caller, `t.Cleanup` and
  `t.Context` run inside the bubble, testing durations are finalized outside the bubble, and calling
  it during `t.Cleanup` panics naming the simulation API. One deliberate difference from
  `testing/synctest.Test`: a `FailNow` on an ANCESTOR `T` from inside the simulation aborts the
  whole subtest chain (the `runtime.Goexit` is re-issued to `Test`'s caller, like nested `t.Run`),
  where `synctest.Test` lets the root test continue past its `t.Run`
  (`TestTestWithChainAbortPropagates` pins the choice). `TestWith` is the `Options`-taking form,
  matching `RunWith`.
- **Runtime core** (`runtime/dst.go`): `dstSeed atomic.Uint64` (0 = off) is the live flag the hot
  paths and sysmon read; `dstActive()` is the hot-path check; `dstActivate(seed)` roots the caller's
  per-g stream then sets the flag; `dstSetAsyncPreemptOff`, `dstDeactivate`, `dstBuilt` support `Run`.
  These are reached from `testing/simulation` (and white-box tests) via `//go:linkname`.
- **`dstActivate` is also used directly by white-box runtime tests** (via `$DSTSEED`), so they can
  exercise the per-g mechanism under `GOMAXPROCS>1` M-migration that `Run` (single-P) cannot
  reproduce. This is the only non-`Run` entry and is not a user surface. Because this path runs at
  `GOMAXPROCS>1`, every DST runtime structure reachable while it is active must be safe under real
  parallelism — "in-bubble single-P cooperative access" is a `Run`-only precondition no shared DST
  list may assume (concretely: the armed-fake-timer registration list, `dstFakeTimers`, serializes
  epoch rollover and intrusive-list publication in one short critical section, not an append-racy slice).

### Deterministic process identity (`Options.Hostname` / `Options.PID` / `Options.NumCPU`)

The process identity a SUT can observe returns the **real** machine's values, which vary per run and
per host — a determinism hole for any program that derives identity or seeds from them (node IDs, temp
paths, the `pid`-seeded RNGs some libraries use; pool/shard counts sized by `runtime.NumCPU`; uid-keyed
file modes). So under a run the simulation fixes the whole
surface when DST is active: `os.Getpid`/`Getppid`/`Hostname`, `os.Getuid`/`Getgid`/`Geteuid`/`Getegid`,
`os/user.Current`, and `runtime.NumCPU` (`os/dst.go` and `os/user/dst.go` bridge to `runtime` via
`//go:linkname`; `runtime.NumCPU` reads the runtime state directly; the runtime holds the per-run
values, set by `testing/simulation.run` *before* `dstActivate` so the activation's atomic store
publishes them to the bubble, and cleared on return).

Four values are configurable — `Hostname`, `PID` (defaults `"sim"`, `1`), `NumCPU` (default `8`,
reported independently of the forced `GOMAXPROCS=1` so a SUT that sizes work by `NumCPU` still creates
real concurrency for the schedule to explore), and `PIDMax` (default unbounded). A positive
`Options.NumCPU` or `HostConfig.NumCPU` is
reported exactly; a non-positive value selects the applicable default. The positive range is the target
architecture's `int` range. A custom positive `PID` must fit in the OS pid field
(`int32`); non-positive values select the default, oversized values panic rather than wrapping. With
`PIDMax` unset (0), pid allocation is monotonic per `(host, boot)` and a run that exhausts the finite pid field while
allocating `Process` pids panics instead of reusing or wrapping. A positive `PIDMax` models each simulated machine's
kernel `pid_max`: on each `(host, boot)`, allocation scans forward from that boot's last allocated pid, WRAPS into `[2, PIDMax]`
(pid 1 is the simulated init/ppid), and skips live pids on that `(host, boot)` — `alloc_pid`'s behavior — so **pid reuse**
becomes constructible in-simulation: a small `PIDMax` plus process churn deterministically hands a
dead process's pid to a new one (the same-pid-new-start-time hazard start-time discrimination exists
for), and a host reboot (`CrashHost` followed by `Host`) resets that machine's pid table to a fresh boot starting at `PID + 1` (the cross-boot collision hazard `/proc/sys/kernel/random/boot_id` exists to catch). `PIDMax` must exceed the root pid (a real machine's own pid is inside its pid space); a run in
which every pid in `[2, PIDMax]` is simultaneously live on the target host refuses the `Process` loud and
state-neutrally, BEFORE the admission stamps or interns anything — the kernel answers fork with
`EAGAIN` and a failed fork leaves the parent unchanged; `Process` has no error return to carry it.
`ExploreWith` embeds `Options` (and `Failure.Options` carries them into `Replay`), so systematic exploration and replay honor `PIDMax` and the other identity
options identically to `RunWith` and `TestWith`. The rest are fixed deterministic constants documented on `Options`: `ppid=1`,
`uid=gid=euid=egid=7777` (a distinctive value, not the ubiquitous 1000, so the simulated identity is
observably an override), current user `sim` (uid/gid `7777`, home `/home/sim`).
`Run`, `RunWith`, `Test`, `TestWith`, `Explore`, `ExploreWith`, and `Replay` fix the identity, so every simulation entry point is reproducible here. This
and the crypto/rand seam below are the only places the fork patches packages other than
`runtime`/`testing/simulation`, and they are unavoidable: the SUT calls `os.*`/`crypto/rand` directly.
The white-box `dstActivate` path leaves identity unset (real values), as it is not a user surface.

`syscall.Kill(pid, 0)` is the liveness probe over that simulated identity. For goroutines inside the simulation bubble (`dstFenceActive`), it consults only
the caller's `(host, boot)` simulated pid registry: the root/init pid (`Options.PID`) is live in the root namespace on every host boot, each `simulation.Process` pid is live on its owning `(host, boot)`
for that process body's dynamic extent, and completed, cross-host, pre-reboot, or unknown pids return `ESRCH`. The probe is
namespace-scoped: a live pid whose process is in a DIFFERENT pid namespace on that host than the caller answers
`ESRCH` too — sibling-container visibility (see the pid-namespace paragraph below); internal harness
liveness (crash/exit teardown, callback ownership) keys on the unique per-invocation `slot` and `(host, pid)` without namespace filtering. `Kill(0, 0)` and
`Kill(-1, 0)` succeed (the caller's own group and self always exist on Linux); other negative pids name
process groups the simulation does not model — unknown, so `ESRCH`. A bubble goroutine never probes a real host
process; non-bubble harness goroutines retain real host `Kill` access mid-run, per the interception boundary, while non-zero signals from bubble goroutines remain
fenced until a signal-delivery model is settled.
Generic raw `SYS_KILL` remains fenced like other unsupported raw syscalls.

The simulated filesystem also owns the procfs identity surface needed for pid-liveness recovery:
`/proc/<pid>/stat` and `/proc/self/stat` are generated for simulated pids live and visible on the calling goroutine's `(host, boot)` and pid namespace, with a real field-22
**starttime**: the instant the process started, in USER_HZ (100) ticks since its host's boot,
recorded at `Process` admission from the host's uptime clock — coherent with `CLOCK_BOOTTIME` reads,
reset in meaning by a reboot (a post-reboot process has a small starttime again, the same cross-boot
collision hazard a real machine has, which the boot-epoch discriminator exists to catch), and carried
per-incarnation, so a REUSED pid (`Options.PIDMax` or reboot) serves its new process's starttime — the
pid-reuse discriminator clients parse `/proc` for. Two processes started within one 10 ms tick share
a starttime, the host's own resolution caveat. Completed, unknown, cross-host, pre-reboot, cross-namespace, host, or
unrepresentable pids are
not visible, and a zero-padded pid is not a procfs name (Linux's `name_to_int` rejects leading zeros).
`/proc/self/stat` and `/proc/<own-pid>/stat` are one file to `SameFile` within one `(host, boot, pid)` incarnation (and distinct across hosts and across reboots); a
trailing slash on a proc leaf is `ENOTDIR` (the filesystem section's trailing-slash clause).

**Pid namespaces (sibling-container model, enforced).** `/proc/self/ns/pid` readlink returns the
caller's namespace identity `pid:[<inode>]` — `pid:[1]` for the root namespace every process on a host boot is in by
default. `simulation.ProcessWith(name, ProcessConfig{PIDNamespace: "ns-name"}, f)` places that
invocation in a NAMED pid namespace on its `(host, boot)`: names intern per `(host, boot)` to deterministic inodes (`2, 3, …` in first-use
order on that machine boot), the same name on the same host boot is the same namespace (containers sharing a pod's pid namespace; a process restart on the same boot
naming the same namespace keeps it — the pause-container shape — while a host reboot starts a fresh `nsfs` table), and the empty name is the host's root
namespace. Namespaces are modeled as SIBLINGS partitioning visibility over each `(host, boot)`'s pid space:
cross-namespace (or cross-host), `kill(pid, 0)` answers `ESRCH` and `/proc/<pid>/stat` does not exist — exactly what
two peer containers or separate machines see of each other. Deliberately NOT modeled (recorded limits, no client needs
them): namespace hierarchy (an init-namespace parent observing children under translated pid
numerals) and per-namespace pid numbering on one host (two sibling namespaces on the same host each having their own pid 7) — within one `(host, boot)` pids remain
one per-machine kernel space, so on a single host boot a numeral names at most one live process, and same-host
same-numeral-unrelated-process shapes arise through pid REUSE (`PIDMax`) or host reboot (`CrashHost`), while distinct hosts maintain independent pid spaces.
Unsupported `/proc` paths stay deterministic simulated results (unsupported or not-exist), never host
passthrough.

**Per-boot host identity (`/proc/sys/kernel/random/boot_id`) and the uptime clocks (enforced).** A
machine's kernel also carries per-**boot** state, and the procfs surface serves its identity leaf:
`/proc/sys/kernel/random/boot_id` is a UUID constant within one boot, shared by every process on the
machine, regenerated by the kernel at every boot — the discriminator a client stamps into shared
state to detect that a reboot invalidated coordination state established under the previous boot
(cross-boot epoch invalidation). Under a run the leaf serves a UUID derived deterministically from
(run seed, host, boot count): constant across re-reads and across co-located processes, and
distinct per (host, boot, seed) by 122-bit deterministic derivation — 6 of the 128 bits carry the
UUID version/variant, so distinctness is overwhelming-probability, not structurally guaranteed,
exactly as for a real kernel's random boot_id. A machine **boots** at its first `Host` declaration in the run
and at its first `Host` re-declaration after `CrashHost` powered
it off; a `Host` re-declaration of a machine that is UP re-establishes its clock but does **not**
reboot it — its processes survive that declaration, and a boot_id changing under a live process is a
state no kernel shows. The value has the RFC 4122 version-4 shape a real boot_id has (a
deterministic mix of the seed, not cryptographic randomness — the entropy seam remains
`crypto/rand`'s). The leaf is read-only (open for write is `EACCES`), stats size 0 / mode `0444`
like Linux procfs, answers `ENOTDIR` under a trailing slash, and as a regular file returns `EINVAL`
on `readlink` along with every other non-symlink `/proc` entry. By contrast, `/proc/mounts`,
`/proc/self`, `/proc/thread-self`, `/proc/<pid>/ns/pid`, and `/proc/<pid>/fd/<vfd>` are modeled
`/proc` symlinks. Its `SameFile`
identity is per (host, boot): each boot mounts a fresh procfs instance, and two machines never share
one. The never-declared root host (host 0, the driver's machine) boots when the run starts and is
never powered off, so its boot_id is the seed's boot-1 value for the whole run.

Boot state also anchors the **uptime clocks**: raw `clock_gettime(CLOCK_MONOTONIC)` and
`clock_gettime(CLOCK_BOOTTIME)` (the interception boundary's selected clock family) read the virtual
base clock REBASED to the calling goroutine's host's boot instant — a machine's uptime is 0 at boot,
advances with virtual time, and RESETS at reboot, so a stamp taken before a power cycle compares as
"in the future" of a reading taken after it, exactly the relation a real reboot produces (the hazard
cross-boot epoch invalidation exists to catch). Wall skew/step/drift never move these clocks —
neither is settable on Linux. `CLOCK_BOOTTIME` still coincides with `CLOCK_MONOTONIC`: the two
diverge only across suspend, which the simulation does not model, so equality is the faithful
collapse and one boot origin resets both (the settled no-suspend-model decision, unchanged by the
per-boot origin). The root host's boot instant is the run epoch, so the run body's own uptime starts
at 0. Go-internal monotonic readings (`time.Now`'s hidden monotonic, timers) stay on the un-rebased
base clock: no absolute value of that clock is program-observable — only differences are — and the
observable absolute uptime (the raw clock family; no procfs uptime surface is modeled) is
host-rebased, so the split is observationally coherent. The machine's powered-off truth that gates booting is owned by
`testing/simulation` itself (not the net layer), so boot semantics — and the refusal to restart a
`Process` on a powered-off machine — hold identically in binaries that never link `net`.

The group and user-database surface is simulated to match: `os.Getgroups` is exactly `[7777]`, and
the `os/user` lookup functions resolve against a minimal database containing exactly the simulated
user and its group — `Lookup("sim")`/`LookupId("7777")`/`LookupGroup("sim")`/`LookupGroupId("7777")`
return the simulated records, `User.GroupIds` of the simulated user is `["7777"]` (any other `*User`
resolves to just its primary gid, as the osusergo path does for a user with no group-file
memberships), and anything else is the deterministic production unknown-error identity rather than a
host-database read
(`TestDSTIdentityGroups`).

**Environment surface (enforced).** The
process environment is per-**process** state on a real machine, so under a run it is per-simulated-
process-invocation state here: for bubble goroutines (`dstSimIdentityActive`), `os.Getenv`/`LookupEnv`/`Environ`/`Setenv`/`Unsetenv`/`Clearenv` operate on a
per-`(host, slot)` copy-on-write view (`g.dstHost`, `g.dstProcSlot`), initialized from the host environment snapshot taken at `Run` entry. Writes are
isolated — a `Setenv` in one `Process` invocation (or by a root goroutine inside one `Host` body, `slot == 0`) is never observable from another `Process` invocation, overlapping same-name sibling, or another `Host` (env must not
be a back-channel two real machines or processes never had; this is the environment leg of DST-NODE-ISOLATION).
A `Process` invocation's view is discarded on normal exit, explicit `CrashProcess`, or `CrashHost` (which also resets that host's `(host, 0)` root view); a same-name restart or rebooted host copies the
run-entry host baseline again, never its predecessor's `Setenv`, `Unsetenv`, or `Clearenv` mutations.
Reads of *unmodified* variables return the run-entry host baseline values: those are machine state, exactly like data read
through an explicitly granted host-file capability — deterministic per machine, and cross-machine
reproducibility of a SUT that branches on them is program discipline. Note
`os.UserHomeDir` (host `$HOME`) and `user.Current().HomeDir` (`/home/sim`) can therefore disagree
in-run; acquire identity through `os/user` for coherence. `os.TempDir` stays fixed at the simulated
`/tmp` (see the filesystem section). Both simulated
identity and the simulated environment gate on **bubble membership** (`dstSimIdentityActive` = `dstSimEnvSet && dstFenceActive()`):
a goroutine outside the simulation's bubble (test harness goroutines, background runtime workers, or a foreign `synctest` bubble) retains real host identity and real host environment access during a run and cannot perturb any simulated `(host, slot)` view.
Environment dispatch is atomic with run activation and deactivation: each API operation holds one
runtime gate from host-versus-simulated selection through its read or mutation, while publishing or
clearing the simulated environment takes the same gate. An operation therefore belongs wholly to the
host or to one run epoch; it cannot choose one world and complete in the other.
This is a deliberate gating distinction: identity and environment gate on `dstSimIdentityActive()` (set only by
`testing/simulation` runs for their own bubble), whereas the RNG/scheduling/crypto-rand seams are gated on `dstActive()` (set
by `dstActivate` too). So a white-box run sees seeded RNG, scheduling, and crypto/rand but the *real*
host identity — harmless, because the white-box runtime tests exercise the per-g mechanism under
`GOMAXPROCS>1` and never read identity. `uid`/`gid`/`ppid` are fixed (not configurable like
hostname/pid/NumCPU) by deliberate choice — no SUT has needed per-run variation, and the surface stays
lean; they are single constants in `runtime/dst.go` if that changes.

The interface identity surface is virtualized: `net.Interfaces`/`net.InterfaceAddrs` under a run
return a fixed synthetic set consistent with the in-memory network's addressing — a loopback `lo`
and an `eth0` bearing the host's routable IP (`10.0.0.<host>`) and a deterministic per-host MAC —
never the real machine's NICs (`net/dst.go` `dstInterfaces`; enforced by `TestDSTNetInterfaces`
under DST-IDENTITY-SOUND, faults.md).

### Deterministic crypto/rand (the entropy seam)

`crypto/rand` (UUIDs, TLS nonces, tokens, key material) reads OS entropy, a determinism hole one might
expect to handle *app-side* (each program injecting its own crypto seam). That assumes `crypto/rand` is
not runtime-seedable.
It is: in the standard configuration every `crypto/rand` read funnels through the single chokepoint
`crypto/internal/sysrand.Read` (the non-FIPS `drbg.Read` is just `sysrand.Read(b)`), so one hook there
makes *all* of `crypto/rand` a reproducible function of the seed for free — exactly as the runtime RNG
seed already covers `math/rand[/v2]`. `crypto/internal/sysrand/dst.go` bridges to the runtime's
active-and-seeded per-g stream. Admitted run goroutines receive deterministic bytes; every other
caller receives OS entropy, including during an active run and on legacy `/dev/urandom` fallback
platforms. After one-time entropy-source initialization, both paths preserve the allocation-free
`crypto/rand.Read` behavior. Production crypto/rand and process-startup entropy are untouched:
`dstActive()` is false outside a run, and `dstSeed` is only set by `simulation.Run`, which requires
`-tags dst`. This holds under `-race`
(the per-g RNG drives it). Boundary: only the **standard** configuration is deterministic — FIPS mode
keeps a process-global SP 800-90A DRBG whose counter the seam does not control (it consumes the
seam's deterministic bytes only as additional input), and BoringCrypto uses its own generator.
BoringCrypto needs a special build DST does not use, but FIPS mode is one `GODEBUG=fips140=on` away
in any build — so it is **enforced, not just documented**: `enterSimulation` panics when FIPS mode is
latched, rather than letting `crypto/rand` go silently nondeterministic inside a run
(`TestRunRejectsFIPSMode`).

**Invariants enforced by the identity/crypto seams:**

- **INV-CRYPTO** (security-critical): `crypto/rand` returns OS cryptographic entropy in every reachable
  state *except* on a **seeded goroutine inside an active run** — a goroutine of the simulation's own
  tree, whose per-g stream was rooted from the seed — where it returns the deterministic per-seed
  stream. It is never predictable outside a run, never in a non-`-tags dst` build, **and never merely
  because a run happens to be active elsewhere in the process**: a goroutine whose per-g stream was
  not seeded by the active run (created before activation, outside the bubble, or a survivor of a
  PRIOR run — the caller's root is cleared at deactivation) reads real OS entropy even while a
  run is live — the alternative, filling from an unseeded zero-rooted stream, would hand every such
  goroutine the same fixed, seed-independent bytes (the exact "predictable outside a run" violation
  this invariant forbids), and a stale prior-run root would hand its goroutine bytes derived from
  the previous run's seed. Enforced by `TestDSTCryptoRandDeterministic` (deterministic + seed-varying
  inside a run, exact full-word/tail encoding, empty-read stream neutrality, and two reads *outside*
  a run differing) and structurally by the `dstActive()` +
  seeded-per-g gate (`dstSeed` is never set on any production path: its only setters are
  `simulation.Run`, which panics without `-tags dst`, and the unexported `dstActivate` linkname used
  solely by the runtime's own white-box tests). The unseeded-goroutine leg is enforced by
  the active-and-seeded gate together with the **stability of the `gp.dstrand == 0` sentinel**:
  no draw site (`runtime.rand`, select poll order, the fake-timer tie-break) advances an unseeded
  goroutine's stream, and `newproc1` extends the seeded tree only through seeded parents — so a
  pre-run goroutine that spawns, draws math/rand, selects, or adds a fake timer during a run stays
  outside the deterministic stream, and so do its descendants; the one seeded goroutine that
  survives a run and can still execute (its caller — bubble goroutines exit with the run, and the
  goroutines a recovered in-run deadlock abandons stay permanently parked, never reaching a draw
  site) has its root cleared at deactivation, so `g.dstrand != 0` holds only within the run that
  seeded it. Pinned by
  `TestDSTCryptoUnseededGoroutine` (a goroutine created before activation reads real,
  cross-process-varying entropy while a run is live), `TestDSTCryptoUnseededVectors` (each seeding
  vector — spawn, math/rand draw, select, fake-timer add — plus the spawned child, all still real
  entropy), `TestDSTCryptoPriorRunCaller` (a completed run's caller reads real entropy during a
  later run started by another goroutine), and `TestDSTCryptoSeededChildAfterDeactivate` (a
  white-box seeded child surviving deactivation returns to OS entropy despite its nonzero stream root).
- **INV-IDENTITY**: within a run, every identity read (`pid`/`ppid`/`hostname`/`uid`/`gid`/`euid`/`egid`/
  `NumCPU`/`os/user.Current`) is a fixed function of the run config, and is restored to the real value
  outside the run. Enforced by `TestDSTProcessIdentity` and `TestDSTIdentityExtra` (the latter also
  asserts the whole surface is restored after the run). The simulated `os/user.Current` is returned
  **uncached** (before `sync.Once`), so the real-user cache is never contaminated and stays valid for
  outside-run use; `uid`/`gid` have a single int source of truth (`os/user` formats the string form),
  so `os.Getuid` and `os/user.Current` cannot disagree.

### In-memory deterministic network (the first I/O feature)

This is a **contract change**: real network I/O moves from "out of scope, the program models it
in-memory" to **owned by the fork**, so unmodified networked code is reproducible under DST without
being rewired through an injected transport.

Under a run, TCP `net.Dial`/`net.Listen` stop touching the OS and run on an in-process **address
registry**: `Listen` registers a simulated listener; `Dial` looks it up and hands the dialer end of a new
connection back while pushing the server end onto the listener's accept queue. **Every** connection —
cross-host, same-host, and loopback alike — is **wire-backed** (`net/dst_wire.go`: a buffered,
synctest-durable transport; deadlines on the fake clock) wrapped with the simulated local/remote
`*net.TCPAddr`; a same-host wire simply has zero link latency. One transport shape
everywhere is load-bearing for soundness: a rendezvous pipe (writes blocking until the peer reads) would deadlock
two co-located processes that each write before reading — an execution real TCP, whose send buffer
is never zero, cannot produce (the Soundness invariant's false-positive class).

**Transport model (contract).** The byte-stream, no-lost-wakeup, flow-control,
retransmission-horizon, and connect-cost legs are landed; the FIN/RST leg and the
no-declared-host connect timeout land with a follow-on (both marked below). The wire
models a TCP socket pair, not a message queue:

Network delay and datagram-fault configuration (`LinkConfig{Latency, Jitter, Bandwidth, PacketLoss, PacketDuplicate, PacketReorder}` on both run-level
`Options.Network.CrossHost` and dynamic per-link `ConfigureLink` / `ConfigureLinkOneWay`; see
[faults.md](./faults.md)) is validated before publishing
or mutating state (`TestDSTLinkConfigValidationStateNeutral`): `0` disables latency, jitter, bandwidth, packet loss, or packet duplication on that policy (`false` disables packet reorder), while negative `Latency`,
`Jitter`, or `Bandwidth`, `Jitter > 0` where `Latency + (Jitter - 1)` cannot fit in `time.Duration`,
or `PacketLoss` / `PacketDuplicate` outside `[0, 1]` (including `NaN`)
panics state-neutrally (`UnconfigureLink` restores the `Options.Network.CrossHost` baseline). Runtime
delay arithmetic that also depends on
the current base clock or a write's size saturates at the latest representable virtual-time deadline;
it never wraps a positive delay into an earlier delivery.

- **Byte stream, not messages.** The receive side is a byte buffer: one `Read` returns delivered
  contiguous bytes, up to the buffer's length — reads **coalesce across write
  boundaries** exactly as TCP does. Write-boundary framing is *not* a guarantee the harness gives
  (real TCP does not give it; preserving it would let a SUT that assumes 1-write-per-read pass under
  simulation and fail in production). The inverse is not promised either: a `Read` MAY return fewer
  bytes than are delivered (a future read-boundary exploration axis splits reads deliberately), so
  "all delivered bytes in one read" is not a contract a SUT may grow against.
- **No lost wakeups.** Blocked readers and writers are woken whenever their condition can progress:
  a delivery that leaves further deliverable bytes behind (or a drain that leaves buffer space) while
  another waiter is still blocked re-signals until no waiter can progress — concurrent readers on one
  conn (legal: `net.Conn` is documented concurrency-safe) never strand a goroutine blocked while its
  data sits delivered — a hang no real kernel (which wakes readers while data remains) can produce.
  *Which* eligible waiter proceeds first is the deterministic
  scheduler's choice, as everywhere.
- **Bounded send buffer / backpressure.** Each connection direction has a fixed send-buffer
  capacity (`Options.Network.SendBuffer`, default 1 MiB): a write fills it and **blocks durably**
  when full, resuming as the link drains it. Writes never succeed unboundedly into a partition.
  Same-host and loopback connections carry the SAME bound — loopback TCP has finite socket buffers
  too, so two co-located peers that each write past them before reading deadlock in production, and
  the simulation reproduces that as a loud bubble deadlock instead of masking it in an unbounded
  sim-only buffer (`TestDSTNetSameHostWriteWriteDeadlocks`, `TestDSTNetSameHostBackpressure`).
- **Retransmission horizon.** Bytes that stay undeliverable because the link is **partitioned**
  error the connection with `ETIMEDOUT` after a fixed virtual horizon (`Options.Network.RetransmitTimeout`,
  default 2 minutes of bubble time — kernel-shaped: ~15 retries), on the blocked or subsequent
  operation (`TestDSTNetWriteHorizonTimesOut`, `TestDSTNetDialPartitionHorizonTimesOut`). The
  `ETIMEDOUT` is the kernel's **one-shot `sk_err`**, exactly like a reset's `ECONNRESET`
  (host-probed via a TCP_USER_TIMEOUT zero-window death: tcp_write_err pends `sk_err = ETIMEDOUT`
  and tcp_done closes the socket): the FIRST failing op — read or write, after any receive-queue
  drain — consumes it, every later read returns `io.EOF` and every later write `EPIPE`, the
  CLOSED-socket identities (`TestDSTNetHorizonOneShotReadFirst`,
  `TestDSTNetHorizonOneShotWriteFirst`; a dial's `ETIMEDOUT` establishes no connection, so there is
  nothing to latch). This holds
  for ANY undeliverable bytes, not only a blocked buffer-full write: a small write into a cut link
  returns immediately (TCP's async send — the bytes buffer), but the conn is dead at the horizon and
  the next operation fails (`TestDSTNetSmallWriteHorizonKillsConn`); a blocked read holding dying
  outbound bytes fails at the horizon instead of hanging (`TestDSTNetWriteThenReadHorizonTimesOut`,
  and for bytes already in flight when the cut lands,
  `TestDSTNetInFlightBytesCutThenReadTimesOut`). The window anchors when the undeliverable bytes are
  first observed (never earlier than the real first retransmission — errs toward later timeouts, the
  sound direction); a heal that delivers the bytes disarms it (`TestDSTNetHorizonHealDisarms`). A
  killed end still drains data the network already delivered before surfacing the error, as
  tcp_recvmsg reports pending data first (`TestDSTNetHorizonDeathDrainsDeliveredData`). The death is
  **terminal in both directions** — tcp_done destroys the socket's kernel state. The killed end's
  receive direction freezes at the death instant exactly as an injected RST does: a segment or FIN
  that had not arrived by then meets a CLOSED socket and is never queued, so a later heal delivers
  nothing and the killed end's reads drain only pre-death arrivals before the pended `ETIMEDOUT`
  (`TestDSTNetHorizonDeathHealNoResurrection`). Its still-undelivered outbound bytes die too —
  nothing retransmits them after tcp_done — so a heal never flushes them to the peer. A peer segment
  that then meets the dead socket over a live link is answered with an RST: the send succeeds
  locally, and subsequent ops carry the one-shot `ECONNRESET`
  (`TestDSTNetHorizonDeathHealPeerNoResurrection`) — the RST lands with the same zero-round-trip
  timing simplification the refuse-mode connect records (detected at the push, not after a wire
  round trip). Under a cut of the peer→dead direction the segment never reaches the socket, and the
  peer's own retransmissions of the destroyed (never-to-be-ACKed) bytes exhaust at ITS horizon
  (`TestDSTNetPeerOfHorizonDeadEndStillTimesOutUnderCut`). A peer already PARKED in a blocked read
  or write when the death lands is **re-probed**: the death and every partition change wake the
  parked operation, which re-evaluates against the counterpart stream's frozen state, and over a
  link live in BOTH directions the segment production keeps sending — a blocked writer's
  zero-window probes against the full send buffer, a blocked reader's retransmissions of its
  destroyed, never-to-be-ACKed bytes — meets the CLOSED socket and the answered RST fails the
  blocked operation with the same one-shot `ECONNRESET`, at the wake (the zero-round-trip collapse
  above) (`TestDSTNetBlockedWriterDeadPeerProbeResets`;
  `TestDSTNetBlockedReaderDeadPeerHealInDisarmWindowResets` — the heal that lands after the death
  but before the peer's own watchdog check, which then disarms, so only the probe carries the
  failure). A parked reader with NOTHING outstanding toward the dead socket stays parked —
  production has no segment in flight to elicit an RST there either
  (`TestDSTNetBlockedReaderDeadPeerNothingOutstandingStaysParked`). One peer shape carries no
  failure signal, erring ⊆-real (a missed real failure, never a false one): a cut of only the
  RETURN (dead→peer) direction swallows the RST — the recorded flow-level ACK-starvation limit
  (faults.md, Partition) — for parked operations exactly as at the push seam
  (`TestDSTNetBlockedWriterDeadPeerReturnOnlyCutNoRST`). A
  deadline-less write or dial into a permanent partition therefore fails in bounded virtual time, as
  it does on a real kernel — it never succeeds-and-forgets. The horizon is **partition-gated**: a
  full send buffer behind a **live** peer that has merely stopped reading is TCP *zero-window
  persist*, not retransmit exhaustion — the write blocks (backpressure) with **no** horizon and
  resumes when the peer drains (`TestDSTNetWritePersistsWithoutPartition`). Firing `ETIMEDOUT` on
  live-peer backpressure would be a sim-only failure a live peer cannot produce — the false-positive
  class Soundness forbids. The horizon has one further trigger, on the CONNECT path: a dial whose
  SYN a full accept backlog drops (`tcp_abort_on_overflow=0`) retransmits and fails `ETIMEDOUT` at
  the horizon unless a slot frees first (`TestDSTNetBacklogFullDialTimesOut`) — kernel-real exhaustion against a
  live listener, so the partition gate above scopes the ESTABLISHED-connection write path, not
  connect. A **heal resets** the horizon window (the timer restarts on the next cut),
  approximating "the retransmit timer resets on ACK progress" — exact only when the heal is long
  enough to deliver a byte; a sub-latency partition *flap* resets it with no real progress, so the
  sim keeps a conn alive a real stack's RTO would eventually kill. That errs toward *fewer* ETIMEDOUTs
  (a false negative — never a false-positive bug report), the soundness-safe direction; exact
  ACK-progress tracking is a deferred refinement. (Timer note: the horizon window is a base-time
  delta, skew-invariant, but the timer fires on the sender's host clock, so under a `DriftClock` rate
  change "2 minutes of base time" shifts slightly — faithful to a real retransmit timer, which runs
  on the sender's own clock.)
- **Socket options & keepalive.** Every simulated socket — dialing, listening, and each end of an
  established connection — carries per-socket option state reachable exactly as in production: the
  Go-level configuration (`Dialer.KeepAlive`/`KeepAliveConfig`, the `ListenConfig` twins, with
  production's own resolution — plain `Dial` enables keepalive at Go's 15s/15s/9 defaults;
  `KeepAlive: -1` disables the Go layer without clearing what a callback enabled), and raw
  `setsockopt`/`getsockopt` on the socket's **virtual descriptor** — the fd a `Dialer.Control` /
  `ControlContext` / `ListenConfig.Control` callback receives (production's invocation contract:
  resolved family network, target address, before connect/bind; a callback error aborts the
  dial/listen) and the one `SyscallConn` hands out after establishment (`dstConn` implements
  `syscall.Conn`; raw Read/Write are refused). The raw syscalls ride the interception boundary's
  virtual-fd dispatch — including the `golang.org/x/sys/unix` path, whose trampolines jump to
  `syscall.Syscall6`, and the socketcall multiplex on 386/s390x — so a callback's writes are fully
  observed, deterministic, with kernel errno shapes. The modeled set is `SO_REUSEADDR`, `SO_KEEPALIVE`,
  `TCP_NODELAY` (`TCP_NODELAY=1`, Go's TCP default; disabling it with `TCP_NODELAY=0` is refused `ENOPROTOOPT` because Nagle coalescing is not modeled),
  `TCP_KEEPIDLE`, `TCP_KEEPINTVL`, `TCP_KEEPCNT`, and `TCP_USER_TIMEOUT` (defaults are the
  simulated kernel's deterministic constants: `TCP_NODELAY=1`, keepalive 7200s/75s/9, the Linux sysctl defaults); an option
  outside it fails `ENOPROTOOPT` — the fence philosophy at option granularity, nothing silently
  stored whose behavior the model does not provide. Accepted connections inherit the listener's
  option state (accept(2) inheritance, tcp(7)). `*dstConn` also implements TCP half-close
  (`CloseWrite() error` and `CloseRead() error`, modeling `shutdown(SHUT_WR)` — sending FIN while
  keeping reads open — and `shutdown(SHUT_RD)`), satisfying structural half-close assertions in
  `io.Copy`, `net/http`, and RPC transports. The semantics wire into the death machinery:
  `TCP_USER_TIMEOUT` overrides the retransmission horizon per socket (including the connect path's
  SYN retransmissions, and bounding a ZERO-WINDOW stall against a live peer — the one per-socket
  exception to persist-forever, `tcp_probe_timer`'s user-timeout arm); these data-path deaths keep
  the horizon model's fixed-instant collapse — the conn dies at exactly the configured bound rather
  than at the next retransmit/probe-grid fire, the same recorded abstraction as the base horizon's
  fixed window. **Keepalive** gives an IDLE connection (nothing outstanding — with data in flight
  the retransmit horizon governs, as production's keepalive timer is not armed while the retransmit
  timer is) the production death the pre-model base missed, and here the probe grid IS modeled, so
  the law is `tcp_keepalive_timer`'s own per-fire algorithm, grid-exact: the first probe fires when
  the idle time expires from the last activity (or at the episode's first observation, if later —
  the errs-later anchor), probes repeat every interval, each fire observes whether a probe is
  answerable (a cut in either direction, or the peer's host dead, starves it — and a heal between
  fires is seen within one interval, resetting the counter as the answered probe would), and the
  kill check runs BEFORE a fire's probe would be sent: with `TCP_USER_TIMEOUT` set, kill when the
  time since last activity has reached it and at least one probe is out (the user timeout replaces
  the count check, tcp(7)); without it, kill when the probes out have reached the count — the same
  one-shot `ETIMEDOUT` sk_err ladder as retransmission exhaustion. The prober is **op-armed and
  episode-bounded** (armed by a blocked operation observing the unanswerable state; at most
  count+1 fires per episode, then death or disarm), never a free-running timer: a standing
  per-conn probe chain would advance the bubble's clock forever and destroy quiescence-based
  deadlock detection. One recorded ⊆-real limit follows (a missed real fault, never a false
  failure): a connection NO operation observes during a cut-then-heal window misses the death a
  free-running prober would have delivered. A probe meeting a REBOOTED peer host meets its fresh
  kernel's RST (the one-shot `ECONNRESET`), and a DEAD host answers nothing — the crash-as-silence
  contract (faults.md, Crash / restart faults). Conformance: `net/dst_keepalive_test.go`
  (invocation contract, observability, inheritance, resolution, the death laws and their ladders,
  replay-exactness) and `net/dst_crash_silence_test.go` (the dead-host and reboot arms).
- **Connect cost.** Establishing a cross-host connection completes after one round trip of the
  link (SYN + SYN-ACK: two one-way traversals, each paying the link's base latency + a jitter draw;
  throttle exempts the zero-payload control segments) — both legs are context-interruptible (a connect deadline shorter than the RTT fails
  mid-handshake) and abort if either endpoint is
  reset or torn down before the handshake finishes. Only once the SYN-ACK leg completes (`ESTABLISHED`) is the server endpoint enqueued onto the listener's accept backlog (or handed to a waiting `Accept`), matching real TCP where `accept(2)` never returns a `SYN_RECV` child before handshake completion (`TestDSTNetConnectPaysRTT`). Same-host connects are
  instant. Both endpoints become lifecycle-owned before handshake completion/backlog enqueue,
  so process or host teardown cannot miss a queued or already accepted connection. A dial across a
  **partition** blackholes: it blocks until the link heals, the
  context/deadline expires, or the retransmit horizon fires `ETIMEDOUT`
  (`TestDSTNetDialPartitionHorizonTimesOut`) — so a deadline-less dial into a permanent cut fails in
  bounded virtual time rather than hanging. A dial to a **declared** host with no listener on the
  port is `ECONNREFUSED` (a live kernel answers with RST); one recorded timing simplification: this
  refusal returns immediately rather than after the SYN's ½-RTT traversal, so a connect deadline
  shorter than ½ RTT that would *time out* before the RST in production instead observes
  `ECONNREFUSED` here (a narrow adversarial-deadline case; recorded, not hidden). Refusal requires
  that live kernel: a dial to a **crashed** declared host (powered off, not yet rebooted by a Host
  re-declaration) blackholes exactly like a partition — the SYN is dropped, the dial blocks until
  the context/deadline expires, the retransmit horizon fires `ETIMEDOUT`, or the machine reboots
  and its kernel answers again (`ECONNREFUSED` until a listener is up, then connect)
  (`TestDSTCrashHostDialBlackholes`). The same holds for a dial already mid-handshake when the
  power fails — it re-enters the blackhole wait instead of surfacing the dead listener's teardown
  as a refusal (`TestDSTCrashHostMidHandshakeDialTimesOut`). The machine-off mark is distinct from a network cut: an
  `UnisolateHost` cannot make a powered-off machine reachable, and a reboot does not heal an injected
  isolation. A dial to an address **no declared host owns** blackholes the same way and fails
  `ETIMEDOUT` (nothing answers a SYN to an unowned address; an RST needs a live kernel) — the
  peer-down/unreachable split — until a `Host` declaration boots a
  machine at the address, which relays host-up and wakes parked dials exactly as a reboot does
  (`ECONNREFUSED` until a listener is up, then connect). net learns the declared-host set through a
  runtime query hook to testing/simulation's intern registry (the partition-hook pattern); the case
  is reachable only via a hand-constructed literal `10.x` IP, since `HostIP` panics on an undeclared
  host (`TestDSTNetUnownedAddressDialTimesOut`, `TestDSTNetUnownedAddressDialDeadline`,
  `TestDSTNetUnownedAddressLateDeclaration`).
- **Peer close FIN read semantics — landed; post-FIN write/reset semantics pending.** Reads after a peer's
  graceful close drain buffered data, then `io.EOF` (landed). FIN is a delayed control event: its
  arrival starts at `max(now, linkFreeAt)` without advancing `linkFreeAt` (`TestDSTNetLinkConfigMidStreamFIFOUnthrottleAndFINHorizon`) and pays the configured one-way base latency plus one deterministic jitter draw, and a shorter
  read deadline fires first; partitions hold a not-yet-arrived FIN like data. The intended write side: the **first
  write after the peer's full close succeeds locally** (the FIN closed the peer's send direction; the
  write is accepted into the send buffer and elicits the peer's RST); the reset then errors
  **subsequent** operations — matching the RST round trip of a real stack, rather
  than failing the first write instantly (which no kernel does). **Today the first write after a peer
  close fails instantly with `ECONNRESET`** (the wire rejects a write whose peer end is gone); the
  succeed-then-RST round trip is the follow-on's work. **Post-reset op identity is the kernel's
  one-shot `sk_err`** (host-probed ladder): the FIRST failing op on a reset connection — read or
  write, after any receive-queue drain — consumes the pending error and reports `ECONNRESET`;
  every later read returns `io.EOF` and every later write `EPIPE` (Go suppresses `SIGPIPE` on
  sockets, so `EPIPE` is the returned errno), the CLOSED-socket identities. Retransmit-exhaustion
  death pends the SAME one-shot with `ETIMEDOUT` (the Retransmission-horizon bullet); `sk_err` is
  one per-socket field, so whichever teardown pends first owns the single consumption (an RST
  arriving after the horizon already killed the end does not flip the identity, and vice versa). An RST that arrives
  after the peer's FIN was already delivered (production `CLOSE_WAIT`) pends `EPIPE`, not
  `ECONNRESET` (`tcp_reset`'s `CLOSE_WAIT` arm) — and since an `EPIPE` consumption is
  indistinguishable from the post-consumption identities, that arm reads EOF and writes `EPIPE`
  throughout, with no `ECONNRESET` ever reported (host-probed). The instant-fail first write after
  a peer's graceful close mints the same one-shot: its `ECONNRESET` is the recorded divergence
  above, and its follow-up writes carry the kernel's post-reset `EPIPE` — matching the host from
  the second write on, once the first write's elicited RST has reached the host socket.

`DialContext` keeps the public context contract (nil panics,
canceled/deadline contexts error), `Dialer.LocalAddr` chooses the simulated local TCP address when set —
checked against live local bindings on a **2-tuple** (local addr:port) basis, as the real path refuses:
Go binds an explicit `LocalAddr` without `SO_REUSEADDR`, so `bind(2)` fails `EADDRINUSE` on a local
collision even when the destinations differ (a per-4-tuple rule here would admit sim-only successes).
A concrete source IP must belong to the dialing host (its loopback range or routable address), otherwise
the bind fails `EADDRNOTAVAIL`. A valid explicit tuple is reserved before partition, handshake, or backlog
waiting begins; concurrent dials and listeners observe that reservation, and every failed connect releases
it before returning.
An explicit port with no source IP retains bind(2)'s wildcard identity: it conflicts with every
same-family pending, live, or TIME_WAIT binding at that host and port even though a successful
connection reports the route-selected concrete source address.
Conns and listeners share ONE port space per host, in both directions: a dial's local bind — explicit
or ephemeral — conflicts with a live listener at the port (exact or wildcard, same family:
`TestDSTNetDialLocalBindListenerPortEADDRINUSE`, `TestDSTNetEphemeralDialSkipsListenerPort`), and a
new listener conflicts with a live DIALER-end conn's local 2-tuple (specific and wildcard listens,
and the `:0` allocator skips such ports: `TestDSTNetListenConnPortEADDRINUSE`). ACCEPTED server ends
inherit the listener's `SO_REUSEADDR`, so a server restarted while its old connections drain re-binds
its port (`TestDSTNetRelistenWithAcceptedConns`) — among CONN ends, only sockets lacking
`SO_REUSEADDR` (dialer ends) block a listener, exactly the kernel's rule (live listeners block each
other regardless, as two LISTEN sockets always conflict). **TIME_WAIT is modeled**: an ACTIVE
FIN-close of a conn end — dialer or accepted alike — holds its local 2-tuple for 60 seconds of
universe base time (Linux's fixed `TCP_TIMEWAIT_LEN`, the kernel's 2·MSL; base time because a
TCP timer is kernel machinery gated like wire delivery, not the host's possibly-drifted wall
clock). The hold is visible ONLY to the `bind(2)`-without-`SO_REUSEADDR` surface — an
explicit-`LocalAddr` dial of a held tuple fails `EADDRINUSE` until the hold expires
(`TestDSTNetDialerTimeWaitEADDRINUSE`, accepted-end hold
`TestDSTNetAcceptedEndTimeWaitEADDRINUSE`). The EPHEMERAL allocator deliberately ignores holds
(`TestDSTNetEphemeralChurnOutlivesTimeWait` — a dial/close churn loop crossing the whole port
span in zero simulated time keeps dialing): production's connect-time selection is 4-tuple-aware
and reuses a TIME_WAIT port toward any other destination (and toward the SAME destination on
loopback, `tcp_tw_reuse`'s default scope), so a held-port skip would manufacture sim-only
`EADDRNOTAVAIL` churn failures production's selection does not produce. The recorded collapse runs
the other way: an ephemeral dial may receive a port whose tuple production could still refuse
toward the identical destination with `tcp_tw_reuse` unavailable — a corner the SUT cannot
steer, since which ephemeral port a dial receives is sim-defined anyway. Listeners bind over
holds, `SO_REUSEADDR` over TIME_WAIT (`TestDSTNetListenerBindsOverTimeWait`), and accepts never
consult the bind probe, so a live listener keeps accepting on a port whose dead conns are still
held. No hold for the ends production sends to CLOSED directly: the RST shapes (unread-inbound
close `TestDSTNetRSTCloseSkipsTimeWait`, resets, retransmit-exhaustion deaths) and the PASSIVE
closer (`TestDSTNetPassiveCloseSkipsTimeWait`). The reset exemption carries the crash fault's
recorded RST collapse with it: a crashed PROCESS's conns reset, so their tuples hold nothing,
where a production `kill -9` has the kernel FIN clean sockets into TIME_WAIT — the same
already-recorded collapse, observed here through the bind probe. A HOST crash purges the
host's holds outright — TIME_WAIT is kernel socket-table state and dies with power, so a
rebooted host re-binds immediately (`TestDSTNetHostCrashClearsTimeWait`); a process crash
leaves the kernel and its holds alive. The peer's close INSTANT, not its FIN's delivery,
decides active vs passive — the same collapse the close-vs-arrival RST arm records. The first
closer always holds; two closes that interleave before either transport closes BOTH hold —
production's simultaneous-close shape, where each end sent its FIN before receiving the peer's
and both enter TIME_WAIT (`TestDSTNetSimultaneousCloseBothHold` pins the window's discriminant:
a peer mid-Close — committed but transport still open — does not demote our close to
passive). `:0` listeners receive deterministic nonzero ports, wrapping within
[10000, 65535] and reclaiming closed ports on the next pass — a long-lived run listens and closes
indefinitely (`TestDSTNetListenPortAllocatorWrapsAndReclaims`), and a fully live range fails
`EADDRINUSE`, bind(2)'s exhaustion identity, carrying the requested address
(`TestDSTNetListenPortExhaustionEADDRINUSE`); dialer ephemeral ports allocate deterministically
and stay within the valid port range [40000, 65535], wrapping and skipping live local bindings rather
than minting impossible port numbers, listener lookup uses canonical simulated IPs
(`localhost` maps to loopback), a plain-`"tcp"` wildcard listener is dual-stack (it reports the IPv6
wildcard address and accepts dials of both families, conflicting with either family's listeners on the
port; `"0.0.0.0"` and `tcp4`/`tcp6` stay single-family, and a single-family wildcard listen reports
the family wildcard form — `0.0.0.0:p` / `[::]:p`, dialable back to the listener — not the loopback it
maps to internally), and error identity is production-shaped
throughout `errors.Is`: refused connects are `ECONNREFUSED` and duplicate listens `EADDRINUSE`; every
operation on a locally closed connection or listener (including a second `Close`) is `net.ErrClosed`;
reads from a gracefully closed peer drain buffered data then return `io.EOF`; FIN/EOF is persistent
state, so every concurrently blocked reader wakes to consume data or observe EOF without another event — but a `Close()` of an
end whose receive queue holds UNREAD data answers with RST instead of FIN (the kernel's close(2)
conditional; bytes still in flight toward the closer count as queued for that decision — the
recorded collapse: the sim RSTs immediately, one of the two orderings the real close-vs-arrival
race produces, `TestDSTNetCloseBeforeDeliveryStillResets`). The RST's RECEIVER still drains bytes
already delivered to it — and bytes the closer wrote before closing, which travel ahead of the RST
on the in-order link — before its first failing read reports `ECONNRESET` (the one-shot `sk_err`;
later reads `io.EOF`), exactly as tcp_recvmsg reports pending
data before the socket error (host-probed; the same drain rule the retransmit-horizon death
follows; `TestDSTNetCloseWithUnreadDataResetsPeer`, `TestDSTNetCloseAfterDrainingFINs`) — writes after a peer's
close follow the FIN/RST shape above (today: first write `ECONNRESET`, later writes `EPIPE`), and a
reset connection carries the one-shot `sk_err` identity (first failing op `ECONNRESET`, then reads
`io.EOF` and writes `EPIPE` — see the FIN/RST paragraph); deadline failures are `*net.OpError` wrapping
`os.ErrDeadlineExceeded` (a timeout `net.Error`) on the connection's network and addresses, driven by
the bubble's virtual clock. A FULL accept backlog (128 pending connections) drops the dial's SYN, as
`tcp_abort_on_overflow=0` does: the dial blocks (the retransmitted SYNs), connects if a slot frees
within the retransmit horizon, and otherwise fails `ETIMEDOUT` — a deadline-less dial into a
saturated listener fails in bounded virtual time, never a permanent sim-only hang
(`TestDSTNetBacklogFullDialTimesOut`; the horizon arms after the SYN traversal, so the bound is
½RTT + horizon — never earlier than a kernel's connect()-anchored timer). The backlog park is
**partition-gated** like the front-door blackhole wait: while either handshake direction is cut,
the retransmitted SYN cannot reach the listener, so an Accept freeing a slot during the cut
completes OTHER dials, never this one — the parked dial waits for heal bounded by the same horizon
(`ETIMEDOUT` under a permanent cut, completion on heal-before-horizon, both one-way orientations:
`TestDSTNetBacklogParkPartitionTimesOut`, `TestDSTNetBacklogParkPartitionHealCompletes`), and a
refuse-mode cut answers the retransmitted SYN with the SYN_SENT `ECONNREFUSED`. The **SYN-ACK leg**
gates on its own (returning) direction at completion: a cut of listener→dialer active when the
acknowledgment would arrive holds connect(2) — the server's SYN-ACK retransmits into the void —
until heal or `ETIMEDOUT` at a horizon anchored at the first cut observation on that leg
(`TestDSTNetSYNACKPartitionTimesOut`, `TestDSTNetSYNACKPartitionHealCompletes`), while a cut of
only the FORWARD direction landing after the SYN traversed does not hold the dialer — connect(2)
completes on receiving the SYN-ACK; the lost final ACK is the server child's failure surface
(`TestDSTNetSYNACKForwardCutStillCompletes`). A gate that fails the dial (`ETIMEDOUT`, refuse, or
a reset observed at heal — the heal path re-checks the same deciding observers as the zero-latency
arm, `TestDSTNetSYNACKHealObservesReset`) resets the half-open connection before it ever reaches the
listener's accept queue (`Accept` receives only `ESTABLISHED` children after `SYN-ACK` delivery). Closing a listener
resets the connections still in its accept backlog (production's RST), so a dialer that already
succeeded observes `ECONNRESET` (the one-shot, on its first failing op) instead of blocking durably
forever, and `Accept` after `Close`
always fails with `net.ErrClosed` — including an `Accept` already blocked in its select when
`Close` runs: the overlap linearizes to close-first (the pending
accept unblocks with `net.ErrClosed` and its would-be connection is reset with the backlog, as
production unblocks pending accepts on close). The nettrace
`ConnectStart`/`ConnectDone` callbacks fire around a simulated dial, so `httptrace`-instrumented
clients observe connects as in production. The seam is the exported
`Dial`/`DialContext`/`ListenConfig.Listen` (the `os.Getpid` altitude), gated on `dstInSimBubble()` so
non-bubble goroutines keep real host networking and untagged builds compile it out; in-bubble
protocol-number lookups use a deterministic built-in table rather than reading host `/etc/protocols`.

**Determinism is free.** Connection/accept/delivery order is just the goroutine schedule, which is
already deterministic — no new seed, no new RNG. The registry is keyed by a per-run epoch (`dstNetEpoch`,
bumped in `dstActivate`) so it resets between runs with no teardown hook. Enforced by `TestDSTNet`
(a two-node exchange replays byte-identically across processes; the per-run reset lets a second run
re-Listen the same address). Connections and listeners are stateful capabilities of their creation
epoch: stale reads, writes, accepts, and deadline changes fail as closed without touching transport or
current-run state. Address accessors retain creation-time metadata, while stale `Close` performs only
wrapper-local idempotent cleanup. This is the reliable, in-order **base** on which network faults layer
later as policies on the same registry+conns — and because the TCP base is reliable, in-order TCP, the
sound TCP faults are **flow-granular** (latency, partition/blackhole, connection reset, throttle), while
the **simulated UDP datagram network** below models message-granular datagrams and packet-granular link
faults (`PacketLoss`, `PacketDuplicate`, `PacketReorder`). See [faults.md](./faults.md).

**Simulated UDP datagram network (`udp`, `udp4`, `udp6` — landed).** Alongside TCP, `net.ListenPacket`,
`(*net.ListenConfig).ListenPacket`, `net.ListenUDP`, `net.Dial("udp*", ...)`, `(*net.Dialer).DialContext`,
`net.DialUDP`, and `(*net.Dialer).DialUDP` run over per-host in-memory UDP port tables completely
independent of each host's TCP port table (`:53/udp` and `:53/tcp` coexist on one host), returning real
`*net.UDPConn` handles whose per-socket state attaches out of line via `dstUDPStateTable`
(`fd.pfd.Sysfd = -2 - idx`, swept in host context at `dstNetRunTeardown`; `INV-VANILLA` and `INV-TYPESHAPE`
preserved with zero added fields or methods on `netFD`, `UDPConn`, `conn`, or `rawConn`, and untagged
zero-allocation `ReadFromUDPAddrPort` / `WriteToUDPAddrPort` intact):
- **Port binding, dual-stack, `SO_REUSEADDR`, & `SO_REUSEPORT`:** Ephemeral port allocation is deterministic
  per host (`[10000, 65535]` for unconnected `:0` binds, failing `EADDRINUSE` on exhaustion; `[40000, 65535]`
  for connected dials, failing `EADDRNOTAVAIL` on exhaustion). Plain `"udp"` wildcard listens (`""`, `":0"`,
  `"0.0.0.0:0"`) create dual-stack `AF_INET6` sockets (`[::]:port`, receiving IPv4 senders as `::ffff:a.b.c.d`
  on `ReadFromUDPAddrPort` matching Linux `SockaddrInet6`), `"udp4"` creates `AF_INET` sockets, and `"udp6"`
  creates `IPV6_V6ONLY` `AF_INET6` sockets (refusing IPv4 targets with `ENETUNREACH`). Unlike TCP `listenStream`,
  UDP `listenDatagram` defaults `SO_REUSEADDR=0`; setting `SO_REUSEADDR=1` on both sockets allows wildcard +
  specific-IP coexistence on one port, while setting `SOL_SOCKET, SO_REUSEPORT` (`0xf` on all supported Linux
  architectures, refused `ENOPROTOOPT` on TCP sockets) via `ListenConfig.Control` / `Dialer.Control` on all
  overlapping UDP sockets forms a deterministic multi-socket load-balancing group routed by a stateless
  run-seed-salted 4-tuple hash `(seed, dstHost, srcIP, srcPort, dstIP, dstPort)` advancing zero RNG streams.
  Incoming datagram lookup ranks connected 4-tuple > exact local IP > wildcard.
- **Datagram framing, receive buffers (`SO_RCVBUF`), & deadlines:** Exact datagram boundaries are preserved
  (writes never coalesce; `0`-byte datagrams deliver `n = 0, err = nil`, never `io.EOF`; payloads above
  `65507` bytes on IPv4 or `65527` bytes on IPv6 fail `EMSGSIZE`; short read buffers truncate excess bytes
  per POSIX `recvmsg`, and `ReadMsgUDP*` with `len(oob) == 0` sets `syscall.MSG_TRUNC` while non-empty `oob`
  and `ListenMulticastUDP` remain fenced). Each UDP socket maintains a bounded kernel receive queue
  (default `256 KiB` = `262144` bytes; `SetReadBuffer` / `SO_RCVBUF` doubles the requested value per Linux
  `__sock_set_rcvbuf` and clamps `sk_rcvbuf` to `[2304, 16 MiB]`, returned directly by `getsockopt`;
  `SetWriteBuffer` / `SO_SNDBUF` follows the same rule on UDP virtual descriptors), charging `max(len(payload), 1)`
  at delivery maturation and dropping excess arriving datagrams without backpressuring the sender. Blocked
  reads wait on `dstNewBaseTimer` for packet/refusal maturation and a socket-host `time.Timer` for read
  deadlines (zero `AfterFunc` goroutines).
- **Cross-host delivery, mid-flight cuts, connected-UDP `ECONNREFUSED`, & lifecycle:** Same-host/loopback
  datagrams deliver instantly (`0ns`). Cross-host datagrams traverse the target host's deterministic in-flight
  min-heap (paying `Bandwidth` serialization + `Latency` + `Jitter`, subject to `PacketLoss`, `PacketDuplicate`,
  and `PacketReorder`). `Partition`, `PartitionOneWay`, `IsolateHost`, and `CrashHost` mature datagrams with
  `deliverAt <= now` and permanently drop datagrams caught mid-flight (`deliverAt > now`, as UDP never
  retransmits). Sending from a **connected** UDP socket to an unbound port on a live declared host (or across
  a non-blackhole `PartitionRefuse` link) succeeds on `Write` and pends a transient one-shot
  `sk_err = syscall.ECONNREFUSED` (after round-trip propagation if neither leg is blackholed or lost), surfaced
  on the next `Read` or `Write` while leaving the UDP socket open for subsequent traffic; blackholed,
  isolated, powered-off, or undeclared hosts drop silently. Every UDP socket is attributed to `(host, procSlot)`
  so process exit, `CrashProcess`, and `CrashHost` close owned UDP sockets deterministically.

**Caveat (fidelity).** TCP `Dial` returns the `net.Conn` *interface* (plus `CloseWrite() error` and
`CloseRead() error` half-close methods matching standard structural TCP half-close interfaces); code
that type-asserts the concrete `*net.TCPConn` (`SetNoDelay` method) will not get one (whereas UDP
entry points return concrete `*net.UDPConn`) — though
conns, listeners, and UDP sockets implement `syscall.Conn` (`TCP_NODELAY` defaults to `1` on TCP, matching Go's
`*net.TCPConn` default; `SO_REUSEADDR` and keepalive options are modeled on TCP, and `SO_REUSEADDR`, `SO_REUSEPORT`,
`SO_RCVBUF`, and `SO_SNDBUF` on UDP), and
`Dialer.Control`, `Dialer.ControlContext`, `ListenConfig.Control`, and explicit keepalive
configuration are MODELED (the socket-option layer and keepalive death law — see "Socket options &
keepalive" in the transport model): callbacks run against a virtual socket descriptor whose sockopts
land in per-socket option state, the modeled set carries full semantics, and an
option outside the modeled set fails `ENOPROTOOPT` rather than being silently ignored — the same
fail-loud contract at option granularity. Explicit MPTCP enable/use still fails (multipath needs path
semantics the single-link wire does not have); explicitly disabling MPTCP is accepted because the base
model is ordinary TCP. Arbitrary DNS resolution, service-name ports, multicast/OOB UDP, Unix sockets, and `net.Interfaces` (landed: synthetic `lo` + `eth0`) have explicit boundaries: `"localhost"` resolves deterministically to loopback (`127.0.0.1` / `::1`) across `Dial`, `Listen`, `ListenPacket`, `LookupHost`, `LookupIP`, `LookupNetIP`, `ResolveTCPAddr`, and `ResolveUDPAddr`, while arbitrary DNS names and
service-name port lookups fail under DST rather than touching the host resolver, and literal-IP,
numeric-port, and pre-I/O validation fast paths keep their normal no-I/O behavior. Unsupported networks
at the intercepted `Dial`/`Listen`/`ListenPacket` seams fail under DST rather than being modeled as TCP-like streams or
falling through to the real OS: a known-but-unmodeled network (Unix, IP) carries the same
"unsupported under deterministic simulation" shape as the typed-API gates, while a genuinely unknown
network string keeps `UnknownNetworkError` identity. `net.FileConn`/`FileListener`/`FilePacketConn`
and `(*UDPConn).File` are likewise rejected fast under a run — an inherited or duplicated fd is a host socket, the one
conn/listener-producing surface the typed gates did not cover. FIPS/Boring-style configs are out of
scope as elsewhere.

### In-memory deterministic filesystem (the second I/O feature)

Like the network: a **contract change** — real filesystem I/O moves from "out of scope" to **owned
by the fork**, so unmodified file-using code is reproducible under DST. Under a run, the exported
`os` surface (`OpenFile` and the named-path operations, plus the `*os.File` methods) stops touching
the OS and operates on a per-bubble **in-memory tree**, reset per run by the same per-run-epoch
mechanism as the network registry. All operations execute synchronously on the calling goroutine —
no new scheduler choices, no new RNG (the Soundness invariant's "take over, never add" principle);
determinism rides the schedule exactly as it does for the network.

**The tree starts empty — except `/tmp` and `/dev/null`.** A run observes a root `/` containing an
empty `/tmp` directory (mode `1777`) and a `/dev` directory (mode `0755`) holding the null device:
the host filesystem is NEVER visible (no passthrough, no testdata reads —
a host path is machine state, and reading it would make runs machine-dependent), and `os.TempDir()`
reports the fixed simulated `/tmp` during a run rather than the host's `$TMPDIR`-derived string
(itself machine state), so `CreateTemp`/`MkdirTemp` work unmodified and deterministically — their
random names draw from the seeded runtime stream. A program needing other fixture files creates
them inside the run. **The mkfs image is part of the durable image**: the initial tree (root,
`/tmp`, and `/dev/null`) is on the platter from birth, so a host crash preserves it and
fsync-disciplined state
under `/tmp` — fsync(file) then fsync(`/tmp`), with no fsync of `/` — survives byte-exactly
(`TestDSTCrashHostPreservesMkfsImage`, torn variant included; `TestDSTDevNullSurvivesHostCrash`,
torn variant included, for the device); a tree born unsynced would erase
`/tmp` at the first crash, recoverable only by fsyncing `/` — which no POSIX-disciplined program
does for a pre-existing directory.
Paths resolve against a per-process working directory (initially `/`; normal exit, explicit process
crash, or host crash discards
it, so a same-name restart begins at `/`). **Resolution is component-wise (physical), as the kernel walks:** every intermediate
component must exist and be a directory — `/missing/../tmp` is `ENOENT` (the walk reaches `missing`
first), `/file/../other` and `/file/sub` are `ENOTDIR`, and a trailing slash asserts directory-ness
(`open("/regularfile/")` is `ENOTDIR`; `open("/new/", O_CREATE)` is `EISDIR` — a trailing slash cannot
mint a regular file). `..` is evaluated against the tree during the walk, never
erased lexically first — a purely lexical `path.Clean` would make sim-only successes out of path
bugs a real kernel rejects. (`..` at the root stays at the root, as POSIX resolves it.) The working
directory is walked before operation-specific terminal `.`/`..` restrictions are applied: removal
and rename report an earlier missing or non-directory intermediate first. Rename orders its checks
as rename(2) does — both parent walks (old, then new), then either terminal's `.`/`..` `EBUSY`,
then the missing-old-final `ENOENT`, then the trailing-slash source-type check — so a
destination-walk `ENOTDIR` precedes a missing source's `ENOENT`. Trailing slashes in a rename are
checked against the SOURCE's type, not asserted per path: a trailing slash on either the oldpath
or the newpath final is `ENOTDIR` only when the source is NOT a directory (fs/namei.c
do_renameat2's "unless the source is a directory trailing slashes give -ENOTDIR"), so
`rename("dir", "missing/")` succeeds while `rename("file", "missing/")`, `rename("file", "file2/")`,
and `rename("file/", "x")` are `ENOTDIR`, and `rename("missing", "existingfile/")` is `ENOENT`
(the old final's existence check precedes the slash rule). All host-probed, ext4 and tmpfs
agreeing; note the portable `os.Rename` preamble Lstats an existing-directory newname first and
reports the OLDNAME error — `EEXIST` when the old name resolves — before any of this reaches the
tree, on host and simulation alike.
The working directory is a directory DENTRY reference (the kernel's `fs->pwd` `(vfsmount, dentry)` pair):
renaming a directory updates its dentry's parent/name so `Getwd()` and relative path resolution follow it,
`(*os.File).Chdir()` on any open directory handle (including one opened via `os.Root`) sets `cwd` to the
handle's opened dentry (distinguishing dual-linked directory aliases recovered after an unsynced rename),
and unlinking that dentry (`Remove`/`RemoveAll` or rename-over) marks it dead — `Getwd()` and entry creation
(`open` with `O_CREATE`, `mkdir`, `link`, `rename`-into) fail `ENOENT` (never teleporting into a directory
later created at the old path, while leaving any surviving sibling alias dentry of the inode live), and
metadata reads of `"."` plus walking `".."` up the retained parent chain keep working as on Linux. A
`DirEntry` from a listing carries its listing-time `Info` snapshot rather than re-statting lazily
as the host does. Directory listings (`os.ReadDir`, `File.ReadDir`/`Readdir`/`Readdirnames`, including
chunked `n > 0` reads against a stable cursor) are **sorted by name** — deterministic, and
consistent with `os.ReadDir`'s documented sorting. Mod times come from the bubble's fake clock.
Permission bits and `(uid, gid)` ownership are stored, durably tracked across `CrashHost`, reported
by `Fstat`/`Lstat` and `os.FileInfo.Sys()` (`*syscall.Stat_t`), and enforced by Linux owner `rwx`
discretionary access control across `MAY_EXEC` traversal, `MAY_WRITE|MAY_EXEC` directory mutation,
`MAY_READ`/`MAY_WRITE` open and truncate, and open-description handle flags. User VFS nodes and
mkfs `/`, `/tmp`, `/dev`, and `/dev/null` carry `7777:7777`, while root-owned `/proc` and `nsfs`
entries carry `0:0`. `os.Chown`, `os.Lchown`, `(*os.File).Chown`, `(*os.Root).Chown`, and
`(*os.Root).Lchown` accept `-1` or `7777`, clearing `S_ISUID` and group-executable `S_ISGID` on
non-directories per Linux `chown_common`, and return `EPERM` for foreign IDs. **umask is not modeled**: created files and directories store the
requested mode verbatim within the modeled metadata set (permissions plus
setuid/setgid/sticky) — `os.Create` yields `0666` where a default-umask Linux yields `0644` —
because a simulated umask would be one more machine-state input for no determinism gain; a SUT
asserting host-masked modes is asserting machine state. Any other bit in a create perm (type
bits, `ModeAppend`, …) is ignored exactly as the host's mode conversion ignores it. Enforced:
`TestDSTFSCreateIgnoresUnmodeledModeBits`. Mode bits beyond the permission bits that
`Chmod` can set (`setuid`/`setgid`/`sticky`) are preserved wherever creation accepts them — the
named creators (`os.OpenFile`, `os.Mkdir`, `os.MkdirAll`) store them verbatim, exactly as `Chmod`
preserves them. Which bits a create surface *accepts* is upstream's contract, including upstream's
create-narrower-than-`Chmod` asymmetry on `os.Root`: every rooted create surface
(`Root.OpenFile`, and `Root.Create`/`Root.WriteFile` through it, `Root.Mkdir`, `Root.MkdirAll`)
refuses bits beyond `0o777` with upstream's `"unsupported file mode"` refusal, in-sim and on the
host alike, while `Root.Chmod` sets the special bits afterward — a bit accepted at create and a
bit set by `Chmod` are indistinguishable in current and durable metadata. Enforced:
`TestRootCreateRejectsSpecialModeBits` (host), `TestDSTRootCreateRejectsSpecialModeBits`
(in-sim), `TestDSTFSSpecialModeBitsDurableAcrossCrash` (durability). Error identity is
production-shaped throughout `errors.Is`: `*PathError`/
`*LinkError` wrapping `syscall.ENOENT`/`EEXIST`/`ENOTDIR`/`EISDIR`/`ENOTEMPTY`/`EBADF`/`EINVAL`,
`os.ErrClosed` on use-after-close, exactly as the host would shape them — including `EISDIR` for
`O_TRUNC` on a directory regardless of access mode (an open real kernels reject may not mutate
simulated state, not even a mtime), and `os.Remove` of a non-empty directory surfacing rmdir's
`ENOTEMPTY` (`EINVAL` is reserved for `"."`, as on the host). One recorded shape divergence:
`RemoveAll` under a run is a single atomic subtree unlink on the tree (the portable
implementation's openat-family recursion never reaches the gated funnels), so its failures carry
`*PathError` Op `"removeall"` where the host surfaces the failing step's name (`unlinkat`,
`openat`, …); the wrapped errno identity is preserved (the terminal-`"."` refusal keeps the
host's `Op: "RemoveAll"`, `EINVAL`). POSIX namespace
semantics hold where databases depend on them: an open file removed from the namespace
(`Remove`, or replaced by `Rename`) keeps its content readable and writable through the open
handle until close — content lives on the node, names are references.

**Durability contract (spec tier — governs the fault feature; settled here so the write path
cannot foreclose it).** Every mutation — file write, truncate, create, remove, rename, metadata
change — enters the tree as **unsynced**. `File.Sync` and Linux virtual-fd `syscall.Fsync` commit a
regular file's content and size durably; Linux virtual-fd `syscall.Fdatasync` is a distinct modeled
regular-file barrier, and currently commits the same content-and-size durable image (a file's mode and
mtime stay unsynced — those are `Fsync`'s). A file's *name*
becoming durable is a property of its **parent directory** (POSIX: data durability and entry durability
are separate — fsync the file, fsync the directory), committed by syncing an open handle on the
directory (`File.Sync`, Linux virtual-fd `syscall.Fsync`, or Linux virtual-fd `syscall.Fdatasync` —
host-verified: Linux `fdatasync` succeeds on a directory fd and commits its entries exactly as `fsync`
does, so the create/rename-then-fdatasync-the-directory durability idiom works under simulation as in
production). `Rename` is atomic in the namespace
(observers see old or new, never neither/both); its durability rides the parent directories' sync state
like any other entry change. Crash recovery may retain old and new aliases for one renamed inode, but
rename containment is checked by node reachability, so no alias spelling can move a directory into itself
and create a cycle. A simulated **host crash** (`CrashHost`, power loss) restores exactly the durable image:
synced state survives byte-exactly; unsynced data and entries are lost — including an unsynced
REMOVAL, which the crash undoes, since the removal itself was never on the disk. The restore
**commits the restored image as the new durable image** — it is, by definition, what the platter
holds after the reboot — so a second crash with zero intervening writes changes nothing, torn or
untorn (`TestDSTCrashHostSecondCrashIsNoop`); a restore that left the durable image at its
pre-crash state would let the next crash revert platter bytes with nothing having written, a state
no real crash ordering can produce. (A process crash
tears nothing: the kernel survives it, so its page cache does.) The default policy loses everything unsynced; `Options.CrashTear`
instead explores the outcomes the contract permits — each dirty page of a file lands, does not, or tears
at a byte boundary, and each unsynced name change lands or does not, all drawn from the fault RNG and
replay-exact. The tear is page-structured for soundness, not convenience: a page carries the current
bytes of every byte in it, so no crash can persist an older write's bytes for a byte a newer write
covered (see faults.md, the disk Crash axis). No atomicity of
individual `Write` calls is promised beyond what was synced. Metadata durability is an inode property:
a node reaches the disk with the mode and mtime it was created with, so a file whose parent directory was
synced recovers with its creation mode even if the file itself was never synced (a later unsynced `Chmod`
reverts, like any unsynced change). Disk FAULTS are properties of the media, not of the kernel: a bad
sector, a full disk, and a slow device all survive a host crash. The base (no-fault) model is the collapse of this contract where crash never
fires: everything survives, and `Sync` is *not* a no-op — it moves the synced/unsynced boundary,
which the representation carries from day one (per-node durable image + pending state). The fault
feature later adds crash/EIO/ENOSPC/latency as **policies over this representation**, never new
representation — same layering as network faults over the registry. The monotonicity half is
ENFORCED (promoted from spec tier when the durable-image mechanism landed): `TestDSTFSDurabilityMonotonicity`
asserts over a test-only node inspector (current vs durable content, sorted entry-name sets,
metadata image) that content writes, truncate, O_TRUNC, and entry create/remove/rename leave the
durable image untouched — including that the image is a copy, never an alias of live state — and
that on the MUTATION paths sync alone advances it (the one other writer is the host-crash restore,
which re-bases the durable image to the platter's post-crash state — see the crash contract above). `O_SYNC` commits per WRITE through the same single commit point,
but only for a write that WROTE (`n > 0`, matching Linux's `generic_write_sync`): a zero-length
write, or one the ENOSPC cap fully refused, commits nothing (a partial write still commits its `n`
bytes) — so the pending unsynced data stays out of the durable image and a crash can lose it as hardware
would. Linux `O_DSYNC` uses the same `n > 0` rule but commits only file data and size; mtime remains
unsynced and rolls back on crash (`TestDSTFODSyncCommitsDataWithoutMetadata`).
On Linux architectures where `O_SYNC` aliases `O_DSYNC`, the sole exposed flag value has data-sync
semantics; a distinct full-sync request is not representable by that platform's API.
This keeps the crash-tear surface honest (`TestDSTDiskOSyncZeroWriteDoesNotCommit` asserts the
durable image directly — the loss a crash then exposes is unconditional, where a tear restore only
MAY drop the pages).
ftruncate is deliberately not covered (POSIX synchronized I/O is for writes — committing on
truncate would grant durability real disks do not, hiding exactly the bug class DST exists to
catch). The metadata-CHANGE operations (Chmod/Chtimes, named Truncate) are implemented with the same
contract — they mutate current state only; `TestDSTFSMetadata` pins that post-sync Chmod, Chtimes,
and named Truncate all leave the durable image untouched, and that Chmod does not move mtime
(chmod(2) updates only ctime, which is not modeled). One deliberate shape on `os.Chtimes` and
`(*os.Root).Chtimes`: `Chtimes` on a missing path is ENOENT even with both times zero — Linux's
utimensat both-OMIT-succeeds quirk is not reproduced in `os.Chtimes`, whereas raw `utimensat` and
`utimensat_time64` reproduce `[UTIME_OMIT, UTIME_OMIT]` immediate `0` return directly.

**The file handle is a backend with a virtual fd.** `os.File` gains a dst backing chosen when the
File is created: the tree-file backend here, and the pipe feature's `os.Pipe` landed exactly there
— a stream-shaped second implementation of the same seam (`dstFileBackend`), a backend rather than
a retrofit, validating the Non-foreclosure invariant this paragraph recorded for that slot when the
seam was built. A tree file or directory's `Fd()` returns a **virtual descriptor** owned by the
calling simulated process (`GOOS=linux` is the sole `-tags dst` operating system; see "Platform
scope" below). A virtual descriptor is only meaningful to the DST
syscall boundary: selected split-safe Linux `syscall` package wrappers dispatch it back to the file backend,
and every unsupported operation on it is refused or returns a deterministic kernel-shaped error. Virtual
descriptors live in a **reserved number range** (`[2^30, 2^30+2^20)`) owned outright by the simulation.
Named wrappers and modeled `Syscall`/`Syscall6` virtual-FD traps answer `EBADF` for any unissued or
closed number in that range, while unmodeled raw traps and `RawSyscall`/`RawSyscall6` refuse the
range outright so no in-range number can ever reach the host kernel. Virtual-fd `Fstat` carries a
synthetic file identity: `st_dev` derives from the owning host's id and `st_ino` is a per-node inode
assigned at creation from a schedule-deterministic counter — stable across rename and while
unlinked-but-open — so `(st_dev, st_ino)`-keyed SUTs (the SQLite/LMDB per-file lock-dedup pattern)
distinguish files; directories report `Nlink` 2 (per-subdirectory increments are not modeled), regular
files carry their live hard-link count and report `st_blocks` as `8` 512-byte sectors per allocated
4 KB page (`0` on sparse holes). Proc-overlay and `nsfs` descriptors carry no tree node and report
zero `(st_dev, st_ino)` in `Fstat` and `os.FileInfo.Sys()`, while `os.SameFile` distinguishes
`/proc` and `nsfs` targets via deterministic per-incarnation identity tags and `Statfs`/`Fstatfs`
reports `PROC_SUPER_MAGIC` (`0x9fa0`) or `NSFS_MAGIC` (`0x6e736673`). A virtual fd never allocates or names a
host descriptor, and the raw-syscall fence still catches host-resource minting and unsupported
syscalls before they can reach the host. The **raw boundary dispatches a settled subset**: a SUT that
reaches the kernel through `golang.org/x/sys/unix` gets the same modeled behavior for `fsync` and
`fdatasync`, advisory locking via `flock` and `fcntl` `F_OFD_GETLK`/`F_OFD_SETLK`/`F_OFD_SETLKW`,
file open and descriptor duplication via `openat`, `open`, `creat`, `openat2` supporting `O_PATH`
and `RESOLVE_NO_SYMLINKS` / `RESOLVE_NO_MAGICLINKS` / `RESOLVE_NO_XDEV` / `RESOLVE_BENEATH` /
`RESOLVE_IN_ROOT`, `dup`, `dup2`, `dup3`, `fcntl` `F_DUPFD` / `F_DUPFD_CLOEXEC` / `F_GETFL` /
`F_SETFL` / `F_GETFD` / `F_SETFD`, and `close`. It also dispatches `mount` for `tmpfs`, `MS_BIND`/`MS_REC`, and
`MS_REMOUNT`, refcounted `umount2` with `MNT_DETACH`/`MNT_EXPIRE`/`UMOUNT_NOFOLLOW`/`MNT_FORCE`,
all 12 `*xattr` traps across `set*`, `get*`, `list*`, and `remove*`, `mknod` and `mknodat` creating
`S_IFIFO`, `S_IFSOCK`, and regular files while returning `EPERM` on character and block devices,
`statfs` and `fstatfs` across `EXT4_SUPER_MAGIC`, `TMPFS_MAGIC`, `PROC_SUPER_MAGIC`,
`NSFS_MAGIC`, and `PIPEFS_MAGIC` (`0x50495045`), `pipe` and `pipe2` (`O_CLOEXEC`, `O_NONBLOCK`),
64-bit and 32-bit `*stat*` (`newfstatat`/`fstatat64`, `stat`/`stat64`, `lstat`/`lstat64`,
`fstat`/`fstat64`, and `statx` reporting `stx_mnt_id` and `STATX_ATTR_MOUNT_ROOT`, while keeping
legacy 32-bit 64-byte old-`stat` traps refused), `faccessat`/`faccessat2`/`access`,
`chdir`/`fchdir`/`getcwd`, `fchmodat`/`fchmodat2`/`chmod`/`fchmod`,
`utimensat`/`utimensat_time64`, `fchownat`/`chown*`/`lchown*`/`fchown*` (including 32-bit `uid16`
traps), `linkat`/`link`, `symlinkat`/`symlink`, `readlinkat`/`readlink`,
`renameat2`/`renameat`/`rename`, `unlinkat`/`unlink`/`rmdir`, `mkdirat`/`mkdir`,
`read`/`write`/`pread64`/`pwrite64`, `readv`/`writev`/`preadv`/`pwritev`/`preadv2`/`pwritev2`,
`getdents64`, `lseek`/`_llseek`, `truncate`/`ftruncate`/`truncate64`/`ftruncate64`,
`fadvise64`/`fadvise64_64`/`arm_fadvise64_64`, `madvise`, `mprotect`, `munmap`, `fallocate`, and
shared `futex`.
`fallocate` dispatches mode 0:
it preallocates every unallocated 4 KB page in `[offset, offset+len)` and grows the file with zeros
when `offset+len` exceeds EOF, checked all-or-nothing against the disk's free 4 KB blocks up front
(failing `ENOSPC` before any write or size change is the call's reason to exist; already-allocated
pages in the span consume zero additional blocks), durable only after a sync like any file mutation;
every other mode — `KEEP_SIZE`, `PUNCH_HOLE`, `ZERO_RANGE` — answers `EOPNOTSUPP`, the kernel's
shape for a filesystem without the capability, so degradation ladders see the errno they were
written against. The 32-bit trampoline shape (off/len as lo/hi register pairs) is decoded per-arch
at the dispatch.

**s_maxbytes and sparse storage.** The modeled filesystem carries a maximum file size (an eighth of
the page-cache mapping region — 128 GiB on the wide arches), and every size-growth site answers
`EFBIG` at it as the vfs does: truncate growth (`inode_newsize_ok`), a fallocate span (checked
before the filesystem op, so `EFBIG` wins over the capacity's `ENOSPC` when both bind), and the
write path (`generic_write_checks`: a write starting at or past the bound is `EFBIG` outright; one
crossing it is clipped and the retry surfaces the partial count with `EFBIG` in one call — the
`ENOSPC` partial-fill shape with the boundary's errno). Before the bound, a single file's huge
growth ran into the mapping reserve and died with a runtime fatal no real kernel produces; the
bound closes that single-file class. Near-limit sparse files stay cheap across every lifecycle
stage: the page cache is a sparse memfd (`SEEK_DATA`/`SEEK_HOLE` skips unbacked holes), the durable
image is a sparse copy-on-write 4 KB page map (syncing or crash-restoring a 100 GiB sparse file
never densifies holes, unchanged 4 KB platter pages share immutable buffers across commits, and
failed-writeback fsyncgate tracking is `O(redirtied)` rather than `O(file_pages)`), and internal
page-cache views are reclaimed back to the mapping region's free list both on view doubling and
when a regular file loses its last live link, durable parent entry, open handle, and live SUT
mapping (closing its host `memfd` at the same instant). Only SUT mappings retain unmapped/crashed
tombstones in the `2^40`-byte region so stale-slice touches preserve deterministic fault/abort
diagnostics, leaving simultaneously live views plus SUT mappings/tombstones as the remaining
aggregate region ceiling. `renameat2`, `renameat`, and `rename` resolve both `AT_FDCWD` and virtual
directory descriptors (including `O_PATH` directory FDs, while real host directory FDs meet the raw
fence) and route to the modeled rename: flags `0` and `RENAME_NOREPLACE` are modeled — `RENAME_NOREPLACE` refuses ANY positive
target with `EEXIST`, including the same-node case, ahead of the same-file no-op (the kernel's
lookup order) — while `RENAME_EXCHANGE`/`RENAME_WHITEOUT` (and unknown bits) answer `EINVAL`, the
kernel's own shape for a filesystem without the capability, so a caller's degradation ladder sees
the errno it was written against.
`SYS_FUTEX` dispatches the SHARED `FUTEX_WAIT`/`FUTEX_WAKE` pair on `MAP_SHARED` file pages — the
cross-process wait primitive a database parks notification waiters on. The futex word is ordinary
shared page-cache memory; the model supplies what the kernel supplies: a wait-queue keyed by the
word's cross-mapping identity (file node, byte offset — the FUTEX_SHARED key), with the value
check and the enqueue atomic against a wake's dequeue (the hash-bucket lock), so a peer's
store-then-wake between a waiter's load and its park is never lost. Wakes are FIFO in park order —
deterministic under the seed; a WAIT's relative timespec runs on the bubble's virtual clock
(`ETIMEDOUT`, with a wake racing the timeout resolving to woken); a mismatched value answers
`EAGAIN`; an unaligned word `EINVAL`; a crashed process's parked waiters leave the queue at
teardown (kernel exit semantics — a later `FUTEX_WAKE(1)` never spends its wake on a dead waiter).
A word on an
unbacked page (a reservation window past EOF, a hole a truncate cut) answers `EFAULT` from WAIT and
WAKE alike, host-probed — page-granular, like the kernel's
reachability. The value check reads the word through the harness page-cache view under the tree
lock — a SUT `mprotect(PROT_NONE)` on its own view does not affect the wait (a recorded divergence:
the kernel would answer `EFAULT`), a racing truncate is serialized out, and no load under the queue
lock can ever fault, so a fault can never wedge it. `FUTEX_WAKE`
with `val <= 0` still wakes one waiter (the kernel wakes before it checks the count; host-probed
for zero and negative). A HOST crash drops the dead machine's waiters outright — a reboot destroys
the kernel's in-memory queues even though the durable file node, the queue key, survives the
restore. `FUTEX_PRIVATE_FLAG` forms, every other futex op, and an address outside the calling
process's simulated mappings meet the fence.
"Split-safe" is the constraint that fixes the set: the dispatch allocates and takes locks, so it can grow
the stack, which is fatal once a trampoline has called `entersyscall` (no P) — `Syscall`/`Syscall6` fence
BEFORE that and therefore dispatch, while `RawSyscall`/`RawSyscall6` (reached post-`entersyscall`, and
post-fork with no P) still refuse, except the narrow in-bubble `//sysnb` `PIPE`/`PIPE2` traps.
Split-safe raw virtual-FD data, vectored, directory, seek, size, and page-cache advice traps dispatch
across all 8 64-bit and 32-bit Linux architectures via per-arch `dstSys*` trap tables and `//go:nosplit`
pointer/slice bounds conversions before entering `//go:noinline` helpers. Every caller buffer,
`Iovec`, `linux_dirent64`, and `_llseek` result access runs outside `KernelMutex` and kernel sections so
`-tags dst -race` tracks user buffer races accurately. Dispatched traps cover `READ` and `WRITE`
with ungranted `fd 1`/`2` bubble stdio capture preserved, `PREAD64` and `PWRITE64` with `386` vs `arm`
EABI register alignment, `off < 0` `EINVAL` ahead of `fdget`, and `ESPIPE` on pipes/FIFOs and `/proc`
`seq_file` `PWRITE*`, `READV`/`WRITEV`, `PREADV`/`PWRITEV`, and `PREADV2`/`PWRITEV2` with `pos_from_hilo`
decoding, `off == -1` stream mode, `RWF_HIPRI`, `RWF_SYNC`/`RWF_DSYNC` `fsyncgate` `EIO` drop,
`RWF_NOWAIT`, `RWF_APPEND`/`RWF_NOAPPEND`, `RWF_DONTCACHE`, `RWF_NOSIGNAL`, atomic multi-`iov` VFS
transfers, and mid-vector `NULL` `Base` partial transfers, `GETDENTS64` packing native-endian
`linux_dirent64` records with `d_type` over a unified `0 = "."`, `1 = ".."`, `2+i = child[i]` cursor
shared with `(*os.File).Readdir*` and `Seek` while resolving `".."` `parent_ino` and child `(d_ino, d_type)`
within the open handle's superblock `dentry` tree and keeping legacy `SYS_GETDENTS` fenced, `LSEEK` and
32-bit `_LLSEEK` plus `386`/`arm` `syscall.seek` virtual-FD routing covering `SEEK_SET`/`SEEK_CUR`/`SEEK_END`
and `SEEK_DATA`/`SEEK_HOLE` with 32-bit `SYS_LSEEK` `EOVERFLOW` after updating `f_pos`, `TRUNCATE`/`FTRUNCATE`
and 32-bit `TRUNCATE64`/`FTRUNCATE64` with `arm` EABI padding, and `FADVISE64`/`FADVISE64_64`/`ARM_FADVISE64_64`
honoring `s390x` `DONTNEED=6, NOREUSE=7` and reloading clean synced `CorruptFile` pages on `FADV_DONTNEED`.
A raw operation on a HOST fd, on a non-mapping address, or outside this set meets the fence exactly as before. The virtual fd
table in `[2^30, 2^30+2^20)` carries per-slot `FD_CLOEXEC` per process and is separated from
multi-process-refcounted open descriptions `*dstFile`, `*dstProcFile`, and `*dstPipeEnd` owning
`(vfsmount, dentry)`, the shared cursor or stream end, `O_APPEND`/`O_NONBLOCK` status flags, the
`vfsmount` pin, and `flock`/OFD lock ownership. In-bubble `os.NewFile` adopts live caller-owned
virtual FDs onto the shared description (marking adopted `*dstPipeEnd` handles pollable iff
`!opath && nonblock` at adoption) and returns a simulated `EBADF` `*os.File` for unowned or
non-virtual `fd >= 0` without touching host `fcntl` or finalizers, while `(*os.File).SyscallConn()`
pins handle liveness across `Control`/`Read`/`Write` callbacks on virtual-FD-backed VFS, `/proc`,
pipe, and FIFO handles without clearing `O_NONBLOCK`, and returns `poll.ErrFileClosing` once closed.
`/proc/self/fd` and `/proc/<pid>/fd` expose live per-process descriptors via directory listings,
`readlink` (`"pipe:[<ino>]"` on anonymous pipes, VFS path appending `" (deleted)"` when unlinked on
tree files and named FIFOs), and `namei` magic-link traversal across reopen, directory walks, and
path-following metadata/xattr calls. `Fd()` on a closed or leaked post-run simulated
file, `/proc`, pipe, or FIFO handle reports `^uintptr(0)` (`-1`); negative 32-bit descriptors (`fd < 0`, and `dirfd < 0 && dirfd != AT_FDCWD`, which can never name a non-negative host descriptor) return `EBADF` on modeled raw FD and `*at` operations just like a closed virtual FD slot, whereas non-negative descriptors outside `[2^30, 2^30+2^20)` meet the raw boundary's fence. Process teardown on crash or normal exit drops
only that process's virtual FD slots and `*os.File` handles while descriptions still referenced by peer
processes stay live until their last FD slot, `*os.File`, in-flight `fdget` pin, and `MAP_SHARED`
mapping close, whereas `CrashHost` tears down all open descriptions and ephemeral mounts on the host.

Linux virtual fds support BSD-style `syscall.Flock` on regular tree files, directories, `/dev/null`,
anonymous pipes, and named FIFOs. Supported
operations are `LOCK_EX`, `LOCK_SH`, `LOCK_UN`, and `LOCK_NB`. Locks are scoped to the simulated host and
underlying inode or pipe stream, owned by the shared open description, and released when the description's last
reference drops across all processes and `MAP_SHARED` mappings. An incompatible
nonblocking lock returns `EWOULDBLOCK`; an incompatible blocking lock waits until the lock becomes
compatible. Lock **conversions** follow Linux's remove-then-try semantics (`fs/locks.c`): the holder's
existing lock of the other type is dropped before the conflict scan, so a successful conversion is atomic
and a FAILED nonblocking conversion has lost the old lock — `EWOULDBLOCK` leaves the caller holding
nothing (retaining it would keep executions no real kernel produces). Exit- and crash-time release are
part of process resource teardown in the fault contract.

Linux virtual fds also support open-file-description (OFD) byte-range advisory locks via `fcntl`
(`F_OFD_GETLK`, `F_OFD_SETLK`, `F_OFD_SETLKW` — through both `syscall.FcntlFlock` and
`golang.org/x/sys/unix.FcntlFlock`, which share `SYS_FCNTL` on 64-bit Linux and `SYS_FCNTL64` on 32-bit
Linux) on regular tree files, directories, `/dev/null`, anonymous pipes, and named FIFOs. Following Linux's `fs/locks.c`: `l_pid` must
be `0` (`EINVAL` otherwise); `F_OFD_SETLK`/`F_OFD_SETLKW` require a readable description for `F_RDLCK`
and a writable description for `F_WRLCK` (`EBADF` otherwise; `F_UNLCK` and `F_OFD_GETLK` require neither);
byte ranges resolve `SEEK_SET`/`SEEK_CUR`/`SEEK_END` with kernel `EINVAL`/`EOVERFLOW` bounds, `l_len == 0`
covering `[start, ∞)` and `l_len < 0` covering `[start+l_len, start)`. Locks are owned by the shared open
description (`dstLockableDesc` across `*dstFile` and `*dstPipeEnd`) and live in an independent table from BSD `flock` (the two lock families never
conflict). Locks held by the same description never conflict with themselves — overlapping requests split,
convert, coalesce adjacent equal-type ranges, or unlock atomically — while conflicting locks held by any
other description (even within the same process via a separate `OpenFile`) answer `EAGAIN` (`F_OFD_SETLK`),
wait without deadlock detection (`F_OFD_SETLKW`, retaining any existing lock held by the caller across a
failed or blocked conversion, unlike BSD `flock`), or report the first conflicting range with `l_whence =
SEEK_SET` and `l_pid = -1` (`F_OFD_GETLK`, with `l_type = F_UNLCK` querying locks held by the *same*
description per Linux `>= 6.6` `posix_test_locks_conflict`, and setting `l_type = F_UNLCK` preserving other
fields when no range matches).
Like BSD `flock`, OFD locks release when the open file description drops its last reference (`close`, last
`MAP_SHARED` `munmap`, process exit/crash, or host crash). `fcntl` also dispatches virtual-FD
`F_DUPFD`, `F_DUPFD_CLOEXEC`, `F_GETFD`, `F_SETFD`, `F_GETFL`, and `F_SETFL`, while process-scoped
POSIX `F_GETLK`/`F_SETLK`/`F_SETLKW` and all other `fcntl` commands remain fenced.

Linux virtual fds support shared file mappings for database page readers and lock-file coordination.
**A regular file's bytes are its page cache**: a memfd the harness owns (no simulated descriptor ever
names it), whose length is the file's length, written and read by every modeled operation through one
private view. `syscall.Mmap(fd, offset, length, prot, MAP_SHARED)` on a regular tree file returns a real
`MAP_SHARED` mapping of that memfd: distinct calls return **distinct views of the same pages** — as on
real Linux — so co-located processes mapping the same file range observe each other's writes, a `write(2)`
is visible through every mapping, and a store through a writable mapping is visible to `read(2)`, because
they are the same pages, not because a ledger copies them. Overlapping and bridging windows, and windows
mapped before a file grew, all cohere the same way; `sync/atomic` operations on shared mapped bytes are
genuine shared-memory atomics. `PROT_NONE` and `PROT_READ` require a readable fd and `PROT_READ|PROT_WRITE` a read/write
fd; protection is **hardware**, per view: a store through a read-only mapping or any access through a `PROT_NONE` mapping faults. Private anonymous mappings — `syscall.Mmap(fd, offset, length, prot, MAP_PRIVATE|MAP_ANON)` (with optional `MAP_NORESERVE`; `fd` and any 4096-aligned `offset` are ignored, matching Linux `ksys_mmap_pgoff`, while non-4096-aligned offsets answer `EINVAL`) — carve deterministic zero-filled private pages from the same canonical region with `PROT_NONE`, `PROT_READ`, or `PROT_READ|PROT_WRITE` and always carry `VM_MAYWRITE` (`Mprotect` may transition freely between `PROT_NONE`, `PROT_READ`, and `PROT_READ|PROT_WRITE`), consuming zero simulated disk quota (`LimitDisk`) and remaining fenced for shared `SYS_FUTEX`. A fault inside a
mapping — a store through a read-only view, or an access to a page the file does not have — is the
simulated process's death: unswallowable (checked ahead of `recover`'s reach, `debug.SetPanicOnFault`
included), killing exactly the touching process while peers and the harness run on, as production SIGBUS
does. Mapping-fault death runs the same exactly-once lifecycle as explicit process crash: all invocation
threads die, files/fds/flocks/mappings/connections/listeners close, and cwd/environment state is discarded
before a same-name restart. **Mapping addresses are a pure function of the schedule**: every mapping is carved `MAP_FIXED` from
a canonical reserved region at bump-allocated offsets, reset at the run boundary, so one seed yields one
address within a process and across invocations — the address is observable (the SUT holds the slice), so
replay-exactness owns it; region exhaustion is therefore also deterministic and reports `ENOMEM`.
**Host capability floor — and its true scope**: the page-cache backing is universal (every regular
file's bytes live in a memfd from birth) and anonymous private mappings carve from the same region, so a 64-bit host with 4096-divisible pages and address
space for the canonical region is a requirement of the simulated FILESYSTEM and VM as a whole: on a 32-bit host, a coarser-than-4096-page host (e.g. 16K-page Apple-silicon VMs),
or a VA-39 host whose address space cannot hold the region (e.g. default Raspberry Pi OS), the FIRST
regular-file creation (`os.Create`) or anonymous `Mmap` throws loudly and deterministically. The mapping
lifetime is independent of the descriptor lifetime: closing the fd does not unmap it; `Munmap` unregisters
exactly the mapping passed to it — and a later touch of the unmapped range is the toucher's own death,
as production SIGSEGV delivers it. The run epoch resets any residue, closing every page cache and
taking back the region in one stroke. A mapping whose owning process exited or crashed, or whose
machine died, is gone with its owner: touching it is a loud, NAMED harness abort — a deliberate divergence, since production
would deliver the toucher its own SIGSEGV; a mapping reached after its owner's death means a slice
crossed a process boundary (outside the model — see below), and naming that beats laundering it as one
more process death. Never a silent read, and never an "unexpected fault address" that reads as a
harness bug. Attempts to create file-backed private mappings (`MAP_PRIVATE` without `MAP_ANON`), shared anonymous mappings (`MAP_SHARED|MAP_ANON`), write-only (`PROT_WRITE` without `PROT_READ`) or executable protections, map without the
required fd access mode, or unmap only a subrange fail deterministically. Offsets validate against a
**fixed simulated page size of 4096** — never the host's page geometry, which is machine state (every
16K-aligned offset is also 4K-aligned, so host-derived offsets stay valid; the host MMU enforces at its
own page size, which the 4096 floor guarantees is never coarser). **A mapping may be a reservation**:
mapping past EOF is ordinary, an access to a page wholly past EOF is the simulated process's death, and
growing the file makes the grown pages readable through every existing reservation with no remapping —
the shape a database maps its data file with. The file's last partial page behaves as the kernel's page
cache does: its untouched tail reads zeros, a write to the tail through a writable mapping is visible to
every mapping, and if the file grows over it the tail bytes become file content — tmpfs semantics, one
real Linux behavior, but one POSIX leaves unspecified (a disk filesystem may zero the tail on writeback),
so portable code must not rely on tail-write survival; the bytes are in any case as undurable as every
unsynced write. **Truncating a file under a live mapping is ordinary ftruncate semantics**: the call
succeeds whatever mappings exist; the cut pages trap on later access (the process dies, as under
production SIGBUS), the partial page's tail zeroes, and bytes a shrink dropped never resurface through a
re-growth. The mapping region is also the model's capability ceiling: a file size or mapping set the
region cannot hold (2^40 bytes on the wide architectures, per-run, views and reservations together) is a
loud deterministic refusal — a harness limit stated here so it is never mistaken for a modeled errno.
Empty `Mprotect`, `Madvise`, and `Munmap` ranges return `EINVAL` through both named wrappers and
raw-ABI `Syscall`/`Syscall6`: an empty range names no mapping, so its address cannot establish
simulated ownership. `RawSyscall`/`RawSyscall6` retain the boundary's no-P refusal rule.
`Mprotect` and `Madvise` on a non-empty subrange whose file or mapping offset is not 4096-aligned are `EINVAL`
(the deterministic analog of the kernel's page-aligned-address requirement).
`Mprotect` may set `PROT_NONE`, `PROT_READ`, or `PROT_READ|PROT_WRITE` subject to the mapping's `VM_MAYWRITE` —
on file mappings `VM_MAYWRITE` follows the fd's access mode at map time, not the map-time prot, so an `O_RDWR`-backed read-only or `PROT_NONE`
mapping may upgrade to `PROT_READ|PROT_WRITE`, an
`O_RDONLY`-backed mapping may never gain write (`TestDSTFSVirtualFDMmapReadOnlyShared`), and `MAP_PRIVATE|MAP_ANON` mappings always carry `VM_MAYWRITE` (`PROT_NONE` is always permitted); protections
outside `PROT_NONE` / `PROT_READ` / `PROT_READ|PROT_WRITE` are unmodeled and refused `EACCES` as at map time.
Process teardown unmaps the victim process's mappings — no write-back exists or is needed, since the
bytes were the page cache's all along, visible to survivors and to a restart; a HOST crash instead
rewinds the page cache to the durable image (exit and crash move no durability boundary). `Madvise`
accepts the page-cache hints used by database readers (`MADV_NORMAL`, `MADV_RANDOM`,
`MADV_SEQUENTIAL`, `MADV_WILLNEED`, `MADV_POPULATE_READ`, `MADV_HUGEPAGE`, `MADV_COLD`) plus `MADV_DONTNEED`: on a `MAP_SHARED` file mapping `MADV_DONTNEED` is a non-destructive reclaim hint (dirty and synced page-cache bytes remain intact, matching Linux), whereas on a `MAP_PRIVATE|MAP_ANON` mapping `MADV_DONTNEED` zaps the 4096-rounded page range in the hardware mapping regardless of current `PROT_NONE`/`PROT_READ`/`PROT_READ|PROT_WRITE` protection so subsequent reads observe zeros; unsupported
advice values fail deterministically. Mapping slices are process-owned
capabilities, not an IPC channel: passing one to another simulated process is outside the model, while
file writes by any process on the same simulated host update mappings through the shared page cache.

`os.OpenRoot` and rooted `Root` operations are modeled over the same tree. Opening a root captures
the directory node identity, so a `Root` keeps addressing that node across namespace renames rather
than re-resolving the path string passed to `OpenRoot`. A captured node REMOVED from the namespace
(`Remove`/`RemoveAll`, or replaced by `Rename`) is an rmdir'd directory: entry creation in it —
create, mkdir, rename-into — fails `ENOENT` through the still-open `Root`, as openat(2) answers on
the host; metadata reads (stat) of the node itself keep working, while directory LISTINGS of a
removed directory answer `ENOENT` through any open handle — the kernel's dead-directory refusal
(`iterate_dir`'s `IS_DEADDIR`; host-probed: getdents on an rmdir'd directory is `ENOENT` on tmpfs
and ext alike, never an empty listing). Root-relative paths are walked component-wise
from that captured node; absolute paths and `..` walks above the opened root fail instead of resolving
against the process cwd, the tree root, or the host filesystem. Rooted file, directory, metadata,
removal, and rename operations preserve the same path, metadata, durability, and no-host-passthrough
contracts as the named `os` surface. Rooted **rename** follows the host `os.Root.Rename` ladder —
Go's own openat walk, NOT raw renameat(2) (host-probed through `os.Root.Rename`, ext4 and tmpfs
agreeing on every row): the old walk asserts its terminal slash first (missing-old-final `ENOENT`,
file `ENOTDIR`), then the new walk applies rename's creating-directory slash rule (a slashed
missing new final is legal, a slashed file `ENOTDIR` — so a bad NEW walk precedes even a terminal
`"."`'s `EBUSY`), then a slashed new final requires a directory source (`ENOENT`/`ENOTDIR` by the
old's state), then the portable existing-directory-newname preamble refuses `EEXIST` whenever the
old name resolves (missing old is `ENOENT`) — so dir-over-dir, dir-onto-nonempty-dir,
dir-onto-self, and file-onto-dir are all `EEXIST` through a Root where raw rename(2) would say
`ENOTEMPTY`, no-op, or `EISDIR` — with the preamble's one escape: equal final components naming
the same node fall through to renameat, so the SAME directory reached with a literal-dot final on
exactly one side (`Rename("de", "de/.")`) is `EBUSY`, not `EEXIST` (the finals are compared after
the `..` restart rewrite, so `"sub/inside/.."` and `"sub"` agree and stay `EEXIST`) — and only
then renameat(2)'s own ladder runs (terminal-`"."` `EBUSY`, missing-old `ENOENT`, same-file-node
no-op, containment `EINVAL`, dir-over-file `ENOTDIR`). This differs from the UN-rooted ordering above (there `rename("missing",
"existingfile/")` is `ENOENT`; through a Root the new walk's slash check answers `ENOTDIR` first).
Rooted **`MkdirAll`** follows the host's component walk — openat(O_DIRECTORY) for every
component before the last, mkdirat for the last — so an existing non-directory is `EEXIST` as the
TARGET (mkdirat finds the dentry before any trailing-slash assertion: `MkdirAll("file")` and
`MkdirAll("file/")` alike) and `ENOTDIR` as an ANCESTOR (`MkdirAll("file/a")`), and the error names
the failing component (`Op` `openat`/`mkdirat`; `Path` that component's CLEANED root-relative path —
`.` dropped, `..` resolved, repeated and trailing slashes gone, so `MkdirAll("a/x/../b/f")` names
`a/b/f` — while an escape names the whole path as given) — where un-rooted `os.MkdirAll` stats its
target first and answers `ENOTDIR` for an existing file named without a trailing slash (with one,
the stat fails and mkdir's `EEXIST` answers) (host-probed both ways; enforced by
`TestDSTRootMkdirConformsToHost`, which runs one table on the host and in the simulation).
A simulated `Root` is an owned open capability: normal process exit, process crash, and host crash close
every Root created by that process or kernel. Retained values then fail every rooted operation with
`ErrClosed`, exactly like an explicitly closed Root; a reboot never revives the directory capability.

**Hard links** are modeled: `os.Link` creates a second dirent for the same node — `SameFile`
identity (node identity, not number comparison), shared bytes through every name and mapping, a
live `st_nlink` (1 at creation, per-dirent decrements from Remove/RemoveAll/rename-over, 0 visible
through an unlinked-but-open fd), and content surviving until the last link and handle go. Error
order is the kernel's, host-probed on tmpfs: the old walk first (a missing old answers ENOENT even
with a slashed new), a slashed regular-file old ENOTDIR, ANY directory old — ".", "..", the root —
EPERM; then the new walk's errors; a positive new EEXIST (beating the slash rule); a slashed
MISSING new ENOENT. Cross-`vfsmount` hard links and renames return `EXDEV` (including across bind
mounts), and removing or renaming an active mountpoint returns `EBUSY`. Durability is per-dirent like
every namespace edge: each link lands durably at its parent's fsync, an unsynced link dies with the
page cache, an unsynced removal resurrects, and the reboot's link count is exactly the number of
durable dirents reaching the node, so linked names share one inode across power loss. Both `os.Link`
and `(*os.Root).Link` as well as split-safe raw `SYS_LINK` and `SYS_LINKAT` (`AT_SYMLINK_FOLLOW` and
`AT_EMPTY_PATH` across `AT_FDCWD` and virtual `dirfd`s) are modeled.

**Symbolic links (`S_IFLNK`), VFS mounts, xattrs, and special metadata nodes (`S_IFIFO`, `S_IFSOCK`)**
are modeled over the unified physical component-wise `namei` kernel: `os.Symlink`, `os.Readlink`,
`(*os.Root).Symlink`, and `(*os.Root).Readlink` store verbatim non-empty targets of `1..4095` bytes
with `ModeSymlink|0o777` and parent-`Sync` dirent durability across `CrashHost` and `Options.CrashTear`,
enforcing `40`-hop `ELOOP` unrooted traversal, `8`-hop `ELOOP` and strict `os.Root` confinement against
absolute or `..` escape, trailing-slash directory traversal, `O_NOFOLLOW` `ELOOP`, and `O_CREAT|O_EXCL`
`EEXIST` on dangling symlinks. Per-`(host, boot)` `(vfsmount, dentry)` mount trees expose `/proc/mounts`,
`/proc/{self,<pid>}/mounts`, `/proc/{self,<pid>}/mountinfo`, and `/proc/{self,<pid>}/ns/pid`. Extended
attributes commit to `syncedXattrs` on `File.Sync`/`fsync` while remaining untouched by `fdatasync` and
`O_DSYNC` under unprivileged `uid=7777` Linux `xattr_permission` rules. `mknod` and `mknodat` create
`S_IFIFO` and `S_IFSOCK` metadata nodes without `memfd` page caches, with non-`O_PATH` `S_IFSOCK` opens
returning `ENXIO` and non-`O_PATH` `S_IFIFO` opens attaching to a per-inode host-local `dstPipe` stream
implementing POSIX reader/writer open rendezvous, `O_WRONLY|O_NONBLOCK` `ENXIO` when no active reader exists,
`O_RDWR` non-blocking open, buffer retention while any reader or writer remains open, and `CrashHost` stream
reset while synced `S_IFIFO` dirents survive.

Unsupported file-locking and process surfaces remain fenced until modeled so unmodeled operations never
reach the host: within the `os` file and namespace API (`os/exec` remains fenced), every handle-producing or namespace-touching entry point is either
implemented in-sim or fails with the unsupported shape while a run is active
(`os.Pipe` is simulated). On Linux, a host-backed `File`
carries no authority inside a run unless `simulation.InheritFile` explicitly grants
the root simulation body a capability. `Host` and `Process` bodies cannot grant host files: that would
create a cross-node channel outside the simulated filesystem and network. The capability owns a hidden duplicate of the granted open-file description,
so closing the source does not revoke it and the grant extends that description's lifetime until the
capability closes. Numeric real fds, including the source and the hidden duplicate, are never authority:
`Fd` and `SyscallConn` are unavailable on the capability even though virtual-FD-backed simulated VFS,
`/proc`, pipe, and FIFO handles support both methods, `SyscallConn` and deadline mutation are fenced
on ungranted host files, and raw real-fd operations are fenced. A `Root`
opened before the run remains unsupported: every rooted operation (including `Close`) fails with the
unsupported filesystem error before mutating host `Root` state. Admission holds the source `File`'s operation reference
across duplication, so an ordinary concurrent `File.Close` cannot retarget the grant; code that mutates
the source descriptor behind the `File` through foreign assembly or cgo is outside the same API trust
boundary as every other externally-corrupted `os.File`. Symmetrically, a simulated `File` (tree or `/proc` overlay), `Root`, or `HostFS` leaked OUT of
its run is refused like a closed handle
(carrying the run epoch, with `Fd()` returning `^uintptr(0)` on leaked simulated files, `/proc` handles, pipes, and FIFOs without minting descriptors; the run's nodes are released with the run) — deterministic and
host-isolated, the same discipline applied in reverse, and never a read of a prior run's tree nor a
dereference of its released page caches (`TestDSTRootLeakedAcrossRuns`). An
operation pairing a simulated handle with an inherited-file capability behaves as its two halves: the
simulated side goes through the gated funnels and the capability side does the explicitly granted host
I/O (`io.Copy` takes the generic loop because the zero-copy fast paths bail whenever either side is
simulated).

The inherited capability supports the typed operations represented by the file-backend seam: reads,
writes, positional reads/writes, seek, stat, sync, truncate, chmod, directory reads, deadlines,
and close. Other `os.File` methods retain the simulated-file unsupported behavior. The capability is
Linux-only until another operating system enforces the same no-numeric-authority boundary.
**Determinism scope of the pollable arm (settled).** `InheritFile` preserves the source
descriptor's `O_NONBLOCK`, so a nonblocking source becomes a POLLER-registered capability whose
parked operations (a read against an empty pipe under a `SetDeadline`, an EAGAIN-park) wake off
host timers and netpoll readiness — WALL instants by that mode's nature, not seeded schedule
events. The pollable arm is supported, and its determinism boundary is explicit and
one-directional: **same-seed transcript equality is NOT guaranteed while a pollable capability
deadline (or EAGAIN-park) is armed** — the wake re-enters the seeded scheduler at a
wall-time-dependent boundary, so the downstream pick order can differ across same-seed runs
(probe-demonstrated on the deadline arm). Programs that never park a pollable capability keep the
full same-seed guarantee: BLOCKING-mode capability I/O dispatches raw and scheduler-invisible
(the serialization contract below — a granted write blocks in the syscall, never parks on the
poller), and a pollable capability used without deadlines while data is available never parks.
Capability reads/writes remain outbound, host-directed I/O either way — the exclusion is about
WHEN the seeded schedule resumes, never about a value fed back into it. Making pollable wakes
re-enter at seeded boundaries would be a virtual-poller integration; the recorded exclusion is
the settled contract until such a mechanism is ever designed. (Recorded also in the determinism
package's coverage bounds, `testing/simulation/determinism/doc.go`.)

### Deterministic pipes and the stdio stance (the third I/O feature)

`os.Pipe` (alongside `syscall.Pipe`, `syscall.Pipe2`, and named VFS `S_IFIFO` opens) under a run is
**owned by the fork**: `os.Pipe` returns a pair of Files backed by one in-memory byte stream — the
stream-shaped implementation of the `dstFileBackend` and shared open-description seams — and never
allocates a host descriptor (enforced by a `/proc/self/fd` census across a run). Both anonymous pipes
and named FIFOs enroll `*dstPipeEnd` in the per-process `[2^30, 2^30+2^20)` virtual FD table across
`(*os.File).Fd()` (clearing `O_NONBLOCK` on handles opened without caller `O_NONBLOCK`, matching stock
Go), `(*os.File).SyscallConn()`, `os.NewFile`, `DUP*`, `fcntl`, `Flock`, `F_OFD_*LK`, and
`/proc/self/fd/<vfd>` (`"pipe:[<ino>]"` on anonymous pipes with synthetic `pipefs` `st_dev` and
`PIPEFS_MAGIC` `0x50495045` vs. VFS path and backing superblock `Statfs_t` on named FIFOs); zero-copy
fast paths bail, `net.FileConn` rejects, and `os/exec` remains fenced at its own entry point.
Determinism rides the schedule as everywhere else; blocking operations wait on channels created
inside the bubble, so a blocked pipe read or write is **synctest-durably blocked** — the bubble
clock advances over it and deadlock detection stays sound.

The model is the Linux anonymous pipe, host-probed: capacity 64 KiB (a write blocks at a full
buffer until a read frees space). **The simulated buffer is a byte-exact 64 KiB ring; the
kernel's is a ring of 16 page slots** (a partially-read head page's remainder is unwritable, and
appending merges only into the last-written page's tail), so under fragmentation the host can
admit less than the byte count suggests (each stranded partial page — a partially-read head, a
merge-overflow spill, an interrupted write's tail — wastes its remainder, so the slack is
page-granular and bounded only by the 16-slot ring): the partial count of a deadline- or
close-interrupted oversize write may run HIGHER in simulation by that fragmentation slack, never
lower — the simulation admits at least what the kernel would, so a sim-blocked write is
host-blocked too (never a false positive; the slack is a recorded false-negative window, and
exact mirroring would couple the model to kernel-version-dependent merge semantics). The
conformance harness allowlists exactly this one-directional window (`pipe-ring-byte-exact`).
Writes of at most `PIPE_BUF` (4096) bytes are **atomic** —
concurrent small writes never interleave, the guarantee logging and record-framing patterns
depend on — while larger writes chunk and may interleave with other writers, exactly as POSIX
allows. Error identity is production-shaped throughout `errors.Is`, in the host's *probed
precedence*: a closed own end beats everything (`ErrClosed`, including an end closed while
blocked — close wakes its blocked operations); an **expired deadline beats both buffered data
and the wrong-direction check** (an expired write deadline on the read end yields
`ErrDeadlineExceeded`, not `EBADF`); then the wrong direction is `EBADF`, a reader-less write
`EPIPE` (with the partial count when a blocked oversize write had already transferred bytes — no
write atomicity beyond `PIPE_BUF` is promised), and a writer-less empty read is `io.EOF`.
Zero-length operations short-circuit to `(0, nil)` at the host's probed point in each ladder —
reads right after the closed check (so an expired deadline or the wrong direction still reads
`(0, nil)`), writes only after the closed/deadline/direction checks and ahead of `EPIPE` (so
`Write(nil)` on the read end is `EBADF`, with an expired write deadline `ErrDeadlineExceeded`,
but with only the peer closed `(0, nil)`). A closed handle's `SetDeadline` is the host's bare
"use of closed file" on every backend. `Seek`,
`ReadAt`/`WriteAt` are `ESPIPE`; `Truncate` and `Sync` are `EINVAL` — a pipe has no durable image
and sits deliberately outside the filesystem durability contract; `Readdir`/`Chdir` are
`ENOTDIR`; `Chmod` works (host fchmod does) and shows in `Stat`. `Stat` reports
`ModeNamedPipe|0600`, size 0 regardless of buffered bytes, the bubble-clock creation time, and
`SameFile(rfi, wfi) == true` — both ends are one pipe inode, which the shared-identity
representation gives for free. Deadlines (`SetDeadline` family — pipes are pollable on the host,
so these work in production) ride the bubble's fake clock exactly as the simulated network's do;
tree files and directories keep the host's regular-file shape, bare `ErrNoDeadline`. One stance
*tighter* than the tree's: a pipe end **leaked out of its run is fenced** (the unsupported shape)
rather than meaninglessly operable — its blocking machinery is the dead bubble's channels —
except `Close`, which always works (defers and finalizers run anywhere), and `Fd`, which returns `^uintptr(0)` (`-1`). The *concurrent* dual of
that temporal stance is likewise program discipline: a run-created pipe shared with a goroutine
**outside the bubble while the run is live** (one started before `simulation.Run`) is out of the
model, and synctest makes it loudly fatal — the out-of-bubble operation lands on the bubble's
channels — rather than silently nondeterministic. Enforced by the
`TestDSTPipe*` suite in `src/os/dst_pipe_test.go` (identity pins, durable-blocking and deadline
exactness, PIPE_BUF atomicity under concurrency, fd census, leak fences, same-seed transcript
equality).

**Stdio is not implicitly inherited to the host.** `os.Stdin` remains fenced inside a run (reading the
host terminal is an unseeded input escape). Ungranted bubble writes to standard output and standard error
(`os.Stdout`/`os.Stderr`, `syscall.Write(1|2, …)`, and `syscall.Syscall(SYS_WRITE, 1|2, …)`) are modeled
as an off-heap (`sysAlloc`), runtime-lock-guarded per-run diagnostic buffer attributed by
`(host, process, pid, fd)`: writes allocate `0` Go heap bytes (perturbing neither `Options.MemoryLimit`
nor the deterministic GC trigger) and emit `0` Level-2 DPOR or race-detector synchronization edges, stay
completely silent on passing runs (even under `go test -v`), and render automatically through `t.Log` /
`ExploreTest` failure reports whenever a test or explored schedule fails (`TestDiagnostics*`). Raw
P-less trampolines (`syscall.RawSyscall(SYS_WRITE, …)`) remain fenced. Code that deliberately needs live
host stdio calls `simulation.InheritFile` inside the run and uses or installs the returned capability;
in-run programmatic capture assigns `os.Stdout`/`os.Stderr` to simulated files (`os.Pipe`, simulated
regular files), whose backend takes precedence over the default `fd 1`/`fd 2` capture. Capability writes are
outbound, schedule-ordered side effects that feed no nondeterminism back into the run.

**Failure-only causal event timeline and active fault-site diagnostics.** Alongside the
off-heap `stdout`/`stderr` buffer and process-exit goroutine-kill ledger ([faults.md](./faults.md)),
each simulation run maintains two additional observation-neutral, off-heap (`sysAlloc`,
`sys.NotInHeap`), `dstDiagLock`-guarded diagnostic structures:
1. **Causal event ring buffer (`256` slots + monotonic `totalEvents` sequence counter) (enforced):** Records
   high-signal state transitions in universe base virtual time (`bubble.now - baseOrigin`) without
   recording steady-state per-`Read`/`Write` segment or file traffic (`TestDiagnosticsCausalTimeline*`):
   - *Topology & lifecycle:* `Host` / `HostWith` boot and live clock re-declaration, `Process` /
     `ProcessWith` start (`pid`, `PIDNamespace`) and normal/panic/mapping-fault exit, `CrashHost` (including
     `CrashTear`), and `CrashProcess`.
   - *Injected faults & policies:* `Partition`, `PartitionOneWay`, `PartitionRefuse`, `HealLink`,
     `IsolateHost`, `UnisolateHost`, `ConfigureLink`, `ConfigureLinkOneWay`, `UnconfigureLink`,
     `ResetLinkConns`, `ResetProcessConns`, `FailDisk`, `HealDisk`, `FailWriteback`, `HealWriteback`, `FailFile`,
     `HealFile`, `LimitDisk`, `UnlimitDisk`, `SlowDisk`, `UnslowDisk`, `CorruptFile` (when a durable
     4 KiB block bit flips), `StepClock`, and `DriftClock`.
   - *TCP & UDP lifecycle & fault transitions (`net`):* TCP `Listen`, `Listener.Close`, `Dial` established /
     refused / timed out, established-socket retransmission-horizon `ETIMEDOUT`, keepalive
     `ETIMEDOUT`, and `RST` delivery; UDP `Bind`, `Close`, connected-socket `ECONNREFUSED` delivery,
     and deduplicated per-`(srcHost, dstHost, reason)` / per-socket faulted datagram drop summaries
     (`partition`, `packet-loss`, `recv-buffer-full`).
   - *Filesystem fault hits (`os`):* `EIO` returned on read/write/sync, `fsyncgate` dirty-page
     writeback drop, and `ENOSPC` short-write or refusal.
2. **Activated `Sometimes` fault-site table (`256` distinct site slots + overflow counter) (enforced):** Records
   every named `simulation.Sometimes` site that returned `true` during the run — deduplicating on
   `(nameHash uint64, nameLen int, namePrefix[:min(nameLen, 128)])` and marking truncated names on
   render when `nameLen > 128`, plus counting overflow activations beyond `256` distinct sites — along with its total hit count and its first-fired relative virtual
   timestamp ([faults.md](./faults.md), "Inline fault-point activation (`Sometimes`)", `TestDiagnosticsSometimesActiveSitesOnFailure`).

Producers pass only scalar event codes, integer IDs/arguments, and raw string/path byte slices copied
via bounded `memmove` into fixed inline byte arrays (marking truncated strings if they exceed the slot
width) — performing `0` Go heap allocations, `0` `fmt` formatting calls during the run, `0` RNG draws,
and `0` TSan / Level-2 DPOR synchronization edges, so same-seed schedules, deterministic GC triggers,
`Options.MemoryLimit`, per-process allocation counters, and `Explore` traces are strictly unchanged.
Passing runs emit nothing (even under `go test -v`). Whenever `Test`, `TestWith`, `WorldTest`, or
`ExploreTest` fails (assertion failure, non-nil SUT `error`, `-race` report, unrecovered SUT panic, or
`synctest` bubble deadlock), `testing/simulation` formats the chronological causal timeline (noting
`totalEvents - 256` omitted earlier events on wrap) and activated `Sometimes` sites together with
killed goroutines and captured `stdout`/`stderr`.
An inherited capability is **node-scoped to the root simulation body** that holds the grant: operated
from a `Host` or `Process` body it refuses with a distinguishable node-scoped error naming the relay
idiom — never the closed-file shape, because the capability is not closed and a closed-shape refusal
misdirects diagnosis toward close bugs while an error-swallowing log pipeline silently drops every
record a cluster node emits. Two real machines cannot share an open file description, so cross-node
use is the cross-node-channel escape the grant contract forbids, with no production error to mimic.
Cross-node output (a cluster node's logging) is relayed in-model — over the simulated network or a
shared channel — to the root body, which owns the capability (`TestDSTInheritFileRunOwnership`).
The grant is also **run-scoped in time**: a capability operated after its run, during a LATER run,
or from a goroutine outside the run's bubble refuses with a typed **stale-run** error — the
node-scoped refusal's temporal sibling, never the closed shape, because the capability is NOT
closed (its hidden duplicate stays open) and a closed-file identity would misdirect diagnosis
toward close bugs — while `Close` works in every TEMPORAL state (post-run, later run) to release
the duplicate (the pipe's temporal stance). The concurrent arm is spatial, not temporal: a
goroutine outside the bubble of the LIVE granting run gets the same typed refusal for ops, but its
`Close` keeps the unsupported-shape refusal — the run's schedule is sovereign, and an
outside-schedule host close would race it (`TestDSTInheritFileOutsideBubbleRefusal`). A capability
the program actually closed reports `os.ErrClosed`
(`TestDSTInheritFileStaleRunRefusal`).
The SUT fence does not apply to the **testing framework's own output stream**: the `-v` chatty
printer (and the benchmark `b.Log` output branch) is framework-owned host plumbing, constructed
from the pre-run host stdout before any run exists, and under `-v` its writes (t.Log routing,
status lines) execute on bubble goroutines. An in-bubble framework write goes out through a raw
descriptor captured at printer construction, as granted RAW write syscalls through the same scoped
host-I/O path as capability writes — outbound and schedule-ordered, serializing the bubble for
their duration exactly as a capability write does, and scheduler-INVISIBLE: the raw form opens no
entersyscall window, so no wall-timed host event (a host M reclaiming the shared P through its own
exitsyscall, a pending stop-the-world claiming `_Psyscall` Ps) can force the returning bubble
goroutine through a wall-clock-dependent reschedule. Two constraints keep the seeded schedule
sovereign: the bubble path never blocks on state a host goroutine can hold across wall-clock work
(not the printer's host-side name mutex, not the poll layer's fd mutex — a bubble goroutine parked
on a host-held lock would wake at a wall-clock-dependent point in the schedule), and its execution
profile is a function of bubble-deterministic state only — which is why every in-bubble log line
carries an UNCONDITIONAL `=== NAME` attribution header in the same write as its payload: the
stream's "current test" context is shared with concurrent host writers, so any header decision
either reads host-coupled state (the bytes and allocations feeding the deterministic GC trigger
would then vary with host activity) or goes stale the moment a host line lands, misattributing the
bubble line; a constant decision is deterministic by construction and always self-attributing.
Atomicity is chunk-bounded: each emitted chunk (header included) stays within PIPE_BUF (4096
bytes, the POSIX pipe-write atomicity bound), split at line boundaries, so concurrent host lines
interleave only at chunk boundaries where the next chunk re-identifies itself — only a single line
longer than the budget can tear mid-line. The cosmetic costs are exactly these: one redundant
header line per in-bubble log write, and — the untouched host leg tracking only its own writes — a
host-parallel test's lines that follow a bubble write may read under the bubble test's context in
name-tracking parsers until the host next changes name; test results themselves ride
name-carrying status lines and are never misattributed. In-bubble framework writes REQUIRE the
captured descriptor: a printer whose stream is not a file — unreachable under any real `go test`
wiring — refuses with the fence's loud unsupported-panic shape rather than silently falling back
to the host-lock path. So `-v` streams from inside a run without perturbing the schedule:
same-seed transcripts are byte-identical with `-v` on, with `-v` off, and under `-v` with a
host-parallel test hammering the shared printer. The grant is enacted only around these unexported
framework writes, which SUT code cannot reach — their inputs are strings the framework formatted
before the grant opens — so an ungranted SUT write to `os.Stdout`/`os.Stderr` under `-v` stays captured
inside the bubble stdio buffer rather than reaching the host stream, while `os.Stdin` reads and
`RawSyscall` writes remain fenced. Enforced by the `TestVerbose*` suite in
`src/testing/simulation/verbose_linux_test.go` (in-bubble streaming, the SUT-fence pin, the
benchmark arm, the header-adjacency attribution pin under host-parallel contention, and the three
same-seed transcript-equality pins — `-v` solo, `-v` on-vs-off, and `-v` under contention — whose
shared program crosses the deterministic GC trigger repeatedly, so an alloc-coupling regression
shifts them).
The blocked case is covered too: a host write that blocks (a full pipe, a slow terminal) delays
the run in *wall* time but cannot reorder it, because a granted capability syscall dispatches
**raw and scheduler-invisible** (no `entersyscall`, so no `_Psyscall` window): the syscall holds
the P for its duration, and no wall-timed host event — a host M's `exitsyscall` fast path
reclaiming the shared P, a pending stop-the-world claiming `_Psyscall` Ps, or sysmon's 10 ms
syscall-handoff window — can force the returning bubble goroutine through a wall-clock-dependent
reschedule. Sysmon's **syscall-handoff retake stays gated under an active run** exactly as its
preemption retake is (`retake`, `proc.go`), load-bearing for FOREIGN goroutines only: a host
goroutine's real syscall under an active run would otherwise hand the P off iff the syscall
outlasted sysmon's window, a wall-clock-dependent schedule fork.
A capability's real syscall thus *serializes* the bubble for its duration: one legal execution,
deterministic. The dual failure mode is recorded plainly: a goroutine blocked **reading** an inherited
capability is syscall-blocked, not durably blocked — the bubble can neither advance fake time over it
nor declare deadlock, so the run hangs until the read returns. Reading the real terminal under a
run is therefore an explicit capability choice, not an accidental numeric-fd escape. A third hang
mode shares the shape: a bubble that can never reach durable quiescence because some goroutine
stays perpetually runnable — a CALL-FREE spin loop (no preemption point — e.g.
`for !flag.Load() {}`), or a non-durable park loop (a Gosched/select busy-poll; mutex parks left
this class when in-bubble mutex waits became durable, below)
— wedges the run, because the run pins P=1, disables async preemption, and gates sysmon's retake,
and the durably-blocked deadlock detector needs EVERY goroutine durably blocked. Production Go
completes the call-free form (async preemption keeps peers running) and merely livelocks the
busy-poll form; under DST both are permanent (virtual time can never advance). **Durable in-bubble mutex waits.** Under whole-world DST a `sync.Mutex` / `sync.RWMutex` wait
inside the simulation bubble is a DURABLE block (`dstDurableMutexWait`, consulted beside
`isIdleInSynctest` at every accounting site): every goroutine that can unlock the mutex is inside
the bubble (cross-boundary mutex sharing is out of model — the crash soundness boundary's
discipline), so the deterministic scheduler controls every possible waker and virtual time may
advance across the wait. This is what lets a SUT sleep — a SlowDisk delay, a batching window —
while holding a lock its peers contend and still progress, exactly as on real hardware; under the
upstream classification that shape froze virtual time and wedged. Two consequences: a genuine
lock inversion is now a loud bubble-deadlock abort rather than an invisible wedge, and FOREIGN
(plain synctest) bubbles keep the upstream non-durable semantics — their mutexes may legitimately
be held by goroutines outside the bubble (`TestDSTForeignBubbleMutexStaysNonDurable` pins the
boundary; the sleep-under-lock, RWMutex-family, SlowDisk-composition, deadlock-abort, and replay
arms pin the rest — all mutation-tested).

The remaining wedge mode is
**diagnosed, not merely recorded**: the wedge detector fails the run with a loud typed fatal error
(`DST-WEDGE`) naming the guilty goroutine(s), instead of wedging until an external kill. Two arms,
both observation-only on healthy runs (they ride the existing decision path — no RNG draw, no new
scheduler choice; same-seed transcripts are byte-identical with the detector armed or disabled,
`TestWedgeDetectorObservationNeutral`): the **quiescence arm** counts scheduler decisions since the
bubble's last durable quiescence and fails at a bound — seed-pure, since the failing decision index
is a function of the seed — printing every runnable simulation goroutine's stack
(`TestDSTWedgeParkLoop`); the **wall arm** covers the decision-free call-free spin, which
structurally no in-schedule counter can see (the spinner never re-enters the scheduler): sysmon,
still running on its own M, throws when the SAME simulation goroutine has run with ZERO scheduler
decisions for a full wall window, naming the goroutine by id, entry function, and creation site
(`TestDSTWedgeSpinCallFree`). The wall bound is wall-clock by necessity, but it fires only on a run
that made no scheduler decision at all for the entire window — a state a healthy run leaves within
microseconds — so no non-wedged run's schedule can observe it; and the window accumulates only from
LIVE monitor observations (a gap between monitor ticks longer than a second — the whole process
stopped by SIGSTOP, a debugger, or a hypervisor pause, across which CLOCK_MONOTONIC keeps advancing —
restarts the window rather than counting the stop against the run). The detector cannot semantically
distinguish a wedge from legitimate long computation, so both bounds are generous by default
(2²⁶ decisions; 60 s) and configurable per run (`Options.WedgeDecisionLimit`,
`Options.WedgeWallLimit`; negative disables an arm), and the failure text says what was observed
and names the knob. One sibling wedge stays deliberately OUTSIDE the detector: a granted capability
WRITE blocked in its raw syscall whose unblocking consumer is a goroutine in the same process
(probe-verified: `anon_pipe_write` on the main thread, all peers futex-parked, SIGQUIT dead) is
indistinguishable from the LEGAL blocked capability write above — the "delays the run in wall time
but cannot reorder it" contract holds only when the unblocker is out-of-process, but a detector kill
would be a false positive on every in-spec slow out-of-process consumer, so goroutines inside the
scoped capability dispatch (`g.dstHostIO`) are exempt and that wedge remains program discipline
(feed a capability's consumer from outside the process, or relay in-model).
Completing the audit of the remaining OS-backed I/O surface: `io.Pipe` is pure memory;
`ReadFile`/`WriteFile`/`CreateTemp`/`MkdirTemp` ride the simulated `OpenFile`; `Hostname` and
`Getpid` are Options-pinned; env APIs operate on the per-process simulated environment (see the
identity section); `os.Executable` is **fenced** under a run (it reads `/proc/self/exe` — a host
path that names nothing in the simulated namespace); processes and signals are fenced (see the
interception boundary below).
**`os.DevNull` is modeled** — the node-kind increment the original gap note reserved: every host
tree is born with `/dev/null`, a character-device node behind the same `dstFile` seam, with the
real Linux null device's host-probed ladder. Reads are `io.EOF` at every offset (behind the
wrong-direction `EBADF`); writes and positional writes discard and report the full count; the file
position is pinned at 0 — `Seek` returns `(0, nil)` for every whence and offset, including negative
targets a regular file would refuse `EINVAL`; truncate (by handle or name) and `Sync`/fdatasync are
`EINVAL`; `Stat` reports `ModeDevice|ModeCharDevice|0666`, size 0, an mtime writes never move, and
one inode for every name and handle; the raw virtual-fd fstat carries `S_IFCHR` with the fixed
`(1, 3)` st_rdev; mmap is `ENODEV`; deadlines keep the non-pollable `ErrNoDeadline` shape; flock
and OFD locks work; `O_TRUNC` on open is ignored as the kernel ignores it for non-regular files. The device
stores nothing and is not on the disk: disk faults (EIO, capacity, latency) never apply to device
I/O, and the device is part of the mkfs durable image, so a host crash reboots with it intact.
Removing it is an ordinary namespace operation — a subsequent `O_CREAT` mints a plain regular file
at the path, exactly as on a real system after `rm /dev/null`. Enforced by the `TestDSTDevNull*`
suite in `src/os/dst_devnull_linux_test.go`. Other device files stay unmodeled (`ENOENT`), and the
main host consumer of `/dev/null` (process spawning) remains fenced at the process boundary.

### The interception boundary (raw syscalls, processes, signals, cgo)

The `os`/`net`/time/rand seams cover the surface a SUT reaches through the standard library's
portable API. The floor below them — the `syscall` package, and everything that calls through it,
including `golang.org/x/sys/unix` (its wrappers invoke `syscall.Syscall*`) — cannot be *simulated*
(it is the raw kernel ABI), so it is **fenced**: the filesystem section's rule that "'not yet
modeled' never means 'reaches the host'" applies to the whole boundary, not just the `os`
namespace. Without the fence, a dependency calling `syscall.Open` or `unix.Getrandom` mid-run does
real host I/O and reads real entropy silently — same seed, different run, no error — which
falsifies host isolation as an *enforced* invariant. Every fence below fires only for **bubble goroutines while a run is
active** — non-bubble goroutines keep full host access, so the harness around the run is untouched.

**Platform scope** (`GOOS` and `GOARCH`). Because host isolation is an *enforced* invariant —
pre-run `*os.File` and stdio fencing, virtual descriptors, raw-trampoline and socketcall fences,
`golang.org/x/sys/unix` interception, the memfd page cache, futexes, and `InheritFile` all depend on
the Linux syscall floor — `-tags dst` builds are supported **only on `GOOS=linux`**, and every
non-Linux operating system is **refused at compile time** (`runtime/dst_os_unsupported.go`; pinned by
`test:cross`'s negative build probes across all eight non-Linux cross targets). Within `GOOS=linux`,
the dst runtime carries arch arms only for architectures whose raw-entry surface the fence table
below covers: amd64 (the verified primary target) and the seven architectures sharing the generic
trampoline surface — arm64, riscv64, ppc64/ppc64le, s390x, and the 32-bit 386/arm (fenced in full;
the page cache additionally refuses 32-bit hosts at first use). loong64 and the MIPS family carry
arch-private raw entries the fork does not claim (loong64's Fstat dispatches a direct `statx`;
linux/mips exports an additional ninth-argument `Syscall9` trampoline) whose fences would be
verifiable only on emulated targets, so a `-tags dst` build is **refused at compile time** on those
Linux architectures as well (`runtime/dst_arch_unsupported.go`; pinned by `test:cross`'s negative
build probes across all five). Untagged builds remain valid upstream ports everywhere. The fences:

- **Resource-minting `syscall` entry points** such as `Socket`/`Socketpair`,
  host-backed `Mmap`, and `ForkExec`/`Exec` fail with the standard "unsupported under deterministic
  simulation" shape, while simulated `Open`/`Openat`/`Creat`, `Pipe`/`Pipe2`, and virtual-FD
  `Dup`/`Dup2`/`Dup3` mint descriptors inside the per-process `[2^30, 2^30+2^20)` virtual FD table
  without touching the host kernel.
  A minted host resource is a simulation escape, so refusing unmodeled host-minting calls is mandatory. On the socketcall architectures (386, s390x) the socket-family wrappers dispatch
  through the dedicated `socketcall`/`rawsocketcall` entries rather than the fenced trampolines, so
  those entries carry the same fence (same predicate and refusal shape as the raw `SYS_SOCKETCALL`
  trap; one chokepoint covers every socket-family wrapper). The socket family of
  `golang.org/x/sys/unix` enters through the same fenced entries on 386 — its assembly jumps to
  `syscall.socketcall` by linkname, a path the trampoline choke point never sees there. Pinned by
  `TestDSTSyscallFence`'s `syscall.Socket` and `syscall.Bind` wrapper probes and by
  `TestDSTSocketcallEntryFenced` (the linkname entry x/sys resolves to refuses in-bubble; the pull
  linkname also turns dropping the export into a build failure). On non-bubble fallthrough, these
  entries preserve the raw-syscall pointer-lifetime contract: pointer-derived `uintptr` arguments
  remain live and the caller stack cannot move before kernel dispatch, including through the entry
  symbols used by external assembly callers.
- **The generic trampolines** `Syscall`/`Syscall6`/`RawSyscall`/`RawSyscall6` are fenced the same
  way, and this is the choke point that catches `golang.org/x/sys/unix`. A numeric real fd is never a
  capability: read/write/close, lseek, pread64/pwrite64, fstat, fcntl, and every other operation are
  refused before host dispatch. Explicit inherited-file capabilities perform their host operations
  through a scoped trusted path and never expose their hidden descriptor. This is an API boundary,
  not an adversarial machine-code sandbox: a dependency that executes a syscall instruction in its
  own assembly (rather than entering the standard `syscall` symbols, as ordinary `x/sys/unix`
  wrappers do) is outside the model like cgo and unsafe host-memory access.
  `ioctl` is refused entirely: request numbers are interpreted by the target device, so no numeric
  request can prove read-only, non-minting behavior for an arbitrary inherited handle. Terminal
  probing therefore requires a modeled terminal capability rather than host passthrough. The reserved virtual-fd number range never reaches
  the host from this raw boundary: `Syscall`/`Syscall6` dispatch the modeled raw subset covering
  `fsync`, `fdatasync`, `flock`, `fcntl` `F_OFD_GETLK` / `F_OFD_SETLK` / `F_OFD_SETLKW` / `F_DUPFD` /
  `F_DUPFD_CLOEXEC` / `F_GETFD` / `F_SETFD` / `F_GETFL` / `F_SETFL`, `openat` / `open` / `creat` /
  `openat2`, `pipe` / `pipe2`, `dup` / `dup2` / `dup3`, `close`, `mount`, `umount` / `umount2`, the 12 `*xattr` traps,
  `mknod` / `mknodat`, `statfs`, `fstatfs`, `*stat*` / `statx`, `faccessat` / `faccessat2` / `access`,
  `chdir` / `fchdir` / `getcwd`, `fchmodat` / `fchmodat2` / `chmod` / `fchmod`,
  `utimensat` / `utimensat_time64`, `fchownat` / `chown*` / `lchown*` / `fchown*`,
  `linkat` / `link`, `symlinkat` / `symlink`, `readlinkat` / `readlink`,
  `renameat2` / `renameat` / `rename`, `unlinkat` / `unlink` / `rmdir`, `mkdirat` / `mkdir`,
  `read` / `write` / `pread64` / `pwrite64`, `readv` / `writev` / `preadv` / `pwritev` / `preadv2` /
  `pwritev2`, `getdents64`, `lseek` / `_llseek`, `truncate` / `ftruncate` / `truncate64` /
  `ftruncate64`, `fadvise64` / `fadvise64_64` / `arm_fadvise64_64`,
  `madvise`, `mprotect`, `munmap`, `fallocate`, `futex`, and virtual-socket `setsockopt` / `getsockopt` for `golang.org/x/sys/unix`.
  Unissued or closed `[2^30, 2^30+2^20)` descriptors passed to those modeled `Syscall`/`Syscall6`
  traps return `EBADF`, while every unmodeled raw trap on an in-range number is refused outright,
  issued or not. `RawSyscall`/`RawSyscall6` refuse the
  range entirely, except for selected `//sysnb` traps handled before host entry without
  introducing a `runtime.morestack` prologue on `RawSyscall6` (`clock_gettime` and `pipe`/`pipe2`,
  where `dstRawNbDispatch` validates `pipe2` flags ahead of `NULL` `EFAULT`, fails closed on
  unmodeled `O_DIRECT`/`O_EXCL`, and converts `a1` to `*[2]_C_int` in `//go:nosplit` code before
  calling `//go:noinline` `dstRawPipe`); selected split-safe named
  Linux wrappers (`syscall.Read`/`Write`/`Close`/`Seek`/`Pread`/`Pwrite`/`Fstat`/`Statfs`/`Fstatfs`, virtual-fd
  `Fsync`/`Fdatasync`, plus the supported `Mmap`/`Munmap`/`Mprotect`/`Madvise` mapping operations)
  dispatch them to the simulated backend. The harness's own page-cache descriptors (the memfds
  backing simulated files) are **invisible in the simulated fd namespace**: a bubble goroutine's
  close naming **any** real (non-virtual) fd number — memfd or otherwise — answers `EBADF` at the
  trampolines (`dstSyscallHostClose`) and is **never dispatched to the kernel**, while every
  non-`SYS_CLOSE` raw real-fd call hits `dstSyscallRefuse` uniformly (never returning `EBADF`
  selectively on harness memfds, which would leak host-process fd allocation history to bubble code;
  `TestDSTMemfdFDIsolation`). Refusing close dispatch outright protects both live memfds and fds that
  do not exist yet — the fence
  check and the kernel entry are not atomic across Ms, so a dispatched close of a then-free
  number races the harness assigning that number to a newborn host fd (a page-cache memfd, or
  the runtime's lazily-created netpoll epoll fd) and can land after the assignment, killing the
  newborn. Refusing every other numeric real-fd operation removes the same
  check-to-dispatch alias window for reads, writes, seeks, stats, and fcntl: no admitted operation can
  straddle creation of a newborn harness descriptor. `EBADF` for close is sound
  because a bubble goroutine can never *mint* a real host fd: unmodeled host-fd minting such as
  host `socket` is refused, and modeled `open*`/`pipe*`/`dup*` mint only virtual FDs in
  `[2^30, 2^30+2^20)`,
  so it owns no real fd to legitimately close: every bubble close of a real number is the
  daemonize-sweep shape, and `EBADF` is exactly what production gives that sweep. The
  knowingly-accepted divergence: a bubble close of a real pre-run handle reports `EBADF` where
  production reports success, and the handle stays open — so a
  non-bubble peer waiting on that handle's closure (an EOF on a harness pipe whose write end the
  bubble "closed") waits forever, and a write-then-close integrity idiom sees the `EBADF` — a
  host-table mutation the bubble is not allowed to make, in exchange for closing the
  creation-race window (`TestDSTHostFDCloseRefused`). Raw Linux `clock_gettime` for `CLOCK_MONOTONIC` and
  `CLOCK_BOOTTIME` is also selected and split-safe — at the 32-bit-time trap on every arch AND the
  time64 trap (`clock_gettime64`, `__kernel_timespec`) on the 32-bit arches that have one: it
  returns the DST virtual base clock rebased to the calling goroutine's host's boot instant (the
  uptime semantics of the identity section's per-boot host state), and
  boottime coincides with monotonic time until a suspend model exists. Native and time64 output
  ranges retain kernel copyout semantics once the value is representable: an invalid, read-only,
  partial, or wrapping range returns `EFAULT` rather than becoming a Go panic, fatal fault, or
  simulated-process death; native time32 retains `EOVERFLOW` precedence for unrepresentable
  seconds. Valid unaligned ranges receive the virtual value, and any bytes written before a partial
  copy faults come from that virtual value rather than a host clock.
  Anything outside the family is fenced, deliberately erring loud.
- **All-thread syscalls**: `AllThreadsSyscall` and `AllThreadsSyscall6` are fenced at entry for a
  bubble goroutine, before cgo selection or runtime all-thread dispatch. Applying a syscall to every
  host thread is process-wide host mutation, not a simulatable raw-kernel operation; non-bubble
  harness callers remain untouched while a run is active.
- **Processes**: `os/exec` and `os.StartProcess` are fenced with the same shape (a real child is
  wall-clock, host-visible work no seed controls). Before the fence, a spawn failed only
  *accidentally* (an `Fd()` panic when stdio is simulated, or — before `/dev/null` was modeled — a
  misleading simulated-FS `ENOENT` on the stdin open); the fence makes the refusal designed and
  nameable.
- **Signals**: the `os/signal` operations that touch the process's signal machinery from a bubble
  goroutine are fenced — `Notify`/`NotifyContext` (subscribe: a real signal delivery is an
  outside-bubble event on a wall clock; today it crashes the bubble only *if* a signal happens to
  arrive — the fence makes the refusal deterministic instead of luck), and `Ignore`/`Reset`/`Stop`
  (which mutate the process-global signal *disposition* via `rt_sigaction` — `Ignore`/`Reset`
  unconditionally, even with no subscribers — so a bubble's `Ignore(SIGINT)` would set the whole
  host process, harness included, to ignore the signal: a bubble effect leaking into host state),
  plus `Ignored` (which reads mutable host-process signal disposition that would vary with external
  test-process state; non-bubble goroutines call `Ignored` normally).
- **cgo**: fenced at the call, not the build — `cgocall` from a bubble goroutine while a run is
  active panics with the unsupported shape (mirroring the FIPS gate's enforced-not-documented
  stance). Gating on `iscgo` at run entry would be too coarse: a binary may *link* cgo it never
  calls in-run.

What this fence deliberately does **not** cover, recorded as program discipline (the ⛔ rows of
the sources table): reads of host machine state through APIs that mint nothing (`runtime`
introspection — `NumGoroutine` counts process-wide goroutines including the harness,
`runtime/metrics` and `ReadMemStats` carry wall-time- and history-dependent fields,
`runtime.Stack(all=true)` dumps non-bubble goroutines), and address-derived observables —
including **iteration order of a pointer-keyed map** (`map[*T]V`, `map[unsafe.Pointer]V`,
`unique.Handle` keys): the fixed `-tags dst` hash key makes the *function* deterministic but the
*addresses* are process-history-dependent, so pointer-keyed iteration order is the `%p` class of
nondeterminism even under a fixed seed. DST's own substrate contains no observable pointer-keyed
iteration (the reset registry iterates in registration order — see faults.md); a SUT's is its own.

One raw-syscall path is deliberately outside the fence: the `syscall` package's `rawSyscallNoError`
(a fifth, asm-implemented raw entry that bypasses the four generic trampolines) backs
`Getpid`/`Getuid`/`Geteuid`/`Getgid`/`Getppid`/`Gettid`/`Getegid` and `Umask`. The identity reads are the same
program-discipline stance as the ⛔ rows — `os.Getpid` and friends are intercepted to the simulated
identity, but a *direct* `syscall.Getpid` reads the host value; that is a host-state read that mints
nothing. `syscall.Umask` is the one *mutation* in this set: called directly from a bubble it changes
the process-global umask (nothing simulated observes it, but a later host file create would). It is
left to program discipline for the same reason the reads are — the fence's choke point is the four
generic trampolines (which catch `golang.org/x/sys/unix`, whose asm never routes through the
unexported `rawSyscallNoError`) plus the resource-minting wrappers, not this asm path. A SUT that
needs process identity or umask under a run uses the `os` API, which is modeled or fenced. The one
OTHER asm entry that bypasses the trampolines — linux/amd64's vDSO `gettimeofday`, backing
`syscall.Gettimeofday`/`syscall.Time` — is NOT left to program discipline: unlike the identity
reads it returns host WALL time, a nondeterministic value, so its named wrappers carry the fence
(the same loud refusal an in-bubble `CLOCK_REALTIME` read gets; every other dst arch already
routes these through the fenced `RawSyscall` wrapper). Enforced: `TestDSTGettimeofdayFence`.

### Enforcing test configurations

**Untagged footprint (contract).** An untagged (non-`-tags dst`) build is the upstream toolchain,
and untagged use — including as a consumer's primary `go` — is first-class. Both the CODE and DATA
footprints are literally zero-deviation from stock: every DST hook in untagged files sits behind a
bare compile-time constant guard (`if dstBuild` or `if dstBuild && raceenabled`) so Unified IR
construction strips the branch before inlining-cost calculation, export-data emission, or SSA
lowering, and all per-object DST fields live either in embedded tag-switched structs (`dstG` on `g`,
`dstP` on `p`, `dstTimer` on `timer`, `dstBubble` on `synctestBubble` — each `struct{}` at a
non-trailing position under `!dst`, contributing `0 B`) or in out-of-line side tables under
`-tags dst`. Symbol-level instruction identity over whole linked programs catches both live residue
inside a symbol and inlining or register-allocation drift across callers mechanically.

- **INV-VANILLA**: for a probe corpus of programs built untagged — same GOOS/GOARCH,
  GOEXPERIMENT, and build flags — once by godst and once by the upstream base release toolchain
  (its published distribution, or an equivalent local build of the base tag: upstream toolchain
  builds are reproducible), the linked binaries have the exact same text symbol set (zero fork-only
  symbols, zero stock-only symbols), zero references to any `dst`-named symbol on raw disassembled
  instructions, and byte/instruction-identical bodies for every text symbol modulo `.rodata`/`.data`
  link-address relocations (shifted solely by the `-dst.N` suffix in `runtime.buildVersion`). Zero
  allowlist entries, zero register-rename slack, and zero struct-offset or immediate masking are
  admitted. The corpus is pinned by a coverage property, not by enumeration: the transitive import
  closure of the corpus programs covers every upstream-present std package the dst delta modifies
  (checked against the live git delta from the base tag in `VERSION` when git is available, with an
  embedded package list kept in step). godst-only std packages (the `testing/simulation` tree) are
  outside the corpus property: they enter a consumer's binary only if imported, and untagged they
  are inert by the build-constraint panic (`TestDSTRunRequiresBuildTag`). Enforced on `amd64` and
  `arm64` by `TestUntaggedTextIdenticalToStock` (`testing/simulation/vanilla_text_test.go`) in the
  `test:inert-diff` Taskfile leg, plus the named symbol probes in `TestDSTUntaggedCodeFootprint` and
  the zero-overhead `G`/`Sudog` size assertions in `runtime`'s `TestSizeof`.

The toolchain's own binaries are outside INV-VANILLA's subject: `cmd/compile` and `cmd/go` carry
the DST support code unconditionally (the `-tags dst` of the *target* build, not of the toolchain
build, selects it), gated so that untagged compilations produce identical emitted text to stock.
Build action IDs deliberately differ from stock's: tool IDs derive from the fork's `-dst.` version
string plus the tool binary's content ID (see the build-cache discipline below), keeping godst's
cache entries disjoint from both a stock toolchain's and an older build of the same checkout on the
same machine. The identical-output claim is bound by INV-VANILLA itself (`TestUntaggedTextIdenticalToStock`
compiles the corpus with godst's `cmd/go` and `cmd/compile`).

Under `-tags dst`, per-object DST state is organized to keep unsafe-critical GC layouts stock while
keeping hot simulation state in-record where needed:
- `g`, `p`, `timer`, and `synctestBubble` embed `dstG`, `dstP`, `dstTimer`, and `dstBubble`
  (`dst_on.go` under `dst`, `struct{}` in `dst_off.go` under `!dst`).
- `specialfinalizer`, `specialCleanup`, the queued `finalizer` record, and `cleanupFn` keep
  upstream's exact layout in BOTH build modes: their DST ownership stamps live out of line in
  dst-owned side structures (one `speciallock`-guarded table for both special kinds from
  registration to sweep, and per-block parallel stamp slabs — CAS-published for lock-free readers on
  both queues, entry-relocation covered in `cleanupBlock.take` — from queue to execution; documented
  in `runtime/dst.go`), keeping both block entry counts and `finptrmask`/`cleanupBlockPtrMask`
  untouched.
- Outside `runtime`, `os.file`'s simulated backing and virtual-fd map, `os`'s unexported `root`'s
  DST root pointer, `net.netFD`'s simulated UDP socket state, and `testing.chattyPrinter`'s host-stream fd live out of line (`dstStateTable`
  in `os/dst_filestate.go` and `net/dst_udp.go`, `dstChattyEntries` in `testing/dst_hostio.go`), so user-importable
  packages carry zero fork-added struct fields in either build mode. Each `dstStateTable` row
  carries a weak backref to its object and is reclaimed at run teardown (`dstFSRunTeardown` / `dstNetRunTeardown`, host
  context after bubble exit) once its object is collected, while `runtime.KeepAlive` pins the object
  across every derived-index window.
- In `cmd/compile/internal/types2` and `go/types`, `(*Checker).isComplete` guards its `Named.fromRHS`
  read under `-tags dst` (`dst_fromrhs.go` / `dst_fromrhs_on.go`) against concurrent `unpack` writes
  (`TestIsCompleteRacesUnpack` in `test:dst-race`), while untagged builds compile upstream's exact
  expression (`dst_fromrhs_off.go`).

**Type-shape parity (contract).** Declared type shapes are a consumer-observable surface the
text gate cannot see: static analyzers walk them and reflect traverses them, in every build
mode — a fork-added field in a user-visible std type changes what those consumers observe even
where the untagged text is stock.

- **INV-TYPESHAPE**: every type declared in an upstream-present, user-importable standard
  package keeps upstream's exact shape — field set, field ORDER, embeddedness, struct tags,
  alias target, ordered type parameters and constraints, named-type underlying,
  complete interface method set, and both concrete value and
  pointer method sets (promotions included) — in BOTH build modes, with ZERO exceptions; DST
  per-object state attaches out of line. Fork-only type declarations are outside the clause, and
  `runtime`'s internals (`g`, `p`, `timer`, `synctestBubble`) are runtime-internal and unreachable
  by user `go/types` or `reflect` inspection. The gate's package list is cross-checked against
  the live dst delta so it cannot drift below the clause. Enforced:
  `TestUntaggedTypeShapesIdenticalToStock` (`testing/simulation/vanilla_typeshape_test.go`) —
  a `go/types` shape inventory of the dst-modified user-importable packages, resolved from
  the fork's and the upstream base's GOROOT sources under both tag sets and compared
  line-exact with zero admitted exceptions, in the `test:inert-diff` leg beside the text gate.

The DST contract tests are dead in a stock `-short`/untagged run. The enforcing configurations are
the tasks in `Taskfile.yml` at the repo root (the A2-25 runner choice); each task name below is the
authoritative statement of its leg, and the command in the Taskfile is its definition:

- **`test:untagged`** (`go test -count=1 -short runtime` and `go test -count=1 -short go/build`,
  untagged): DST hooks are inert; also
  enforces that `runtime/testdata/testprog` stays cgo-free — a cgo-pulling import there (net,
  os/user — DST fixtures needing those live in `testprognet`) disables the runtime's deadlock
  detection and hangs the crash tests loudly. `go/build`'s `TestDependencies` is the standard
  library's import-policy gate (which package may import which, over every build-tagged file):
  the fork adds imports to std packages, and a violation otherwise surfaces only in the heavy
  `inert-std` leg.
- **`test:dst`** (`go test -tags dst -count=1 -timeout 60m runtime testing testing/internal/testdeps testing/simulation crypto/rand net os syscall os/exec os/signal`,
  non-`-short`): the
  802-program sweep, the race-oracle and auto-instrumentation tests — which build their own
  `-race` testprogs — and the build-mode inertness test all skip under `-short`. The untagged
  build-constraint panic is covered by `TestDSTRunRequiresBuildTag`, which builds its own untagged
  testprog. `syscall`/`os/exec`/`os/signal` are in the list because the interception-boundary
  fences land there; the leg exercises their standard suites under `-tags dst` to enforce that the
  fences are inert for non-bubble goroutines (a fence firing outside a run would break these).
  `crypto/rand` enforces that the tagged outside-run entropy path remains allocation-free.
  `testing` and `testing/internal/testdeps` carry the tagged framework-stream and lock-free bubble
  test-log writer pins (`dst_chatty_test.go`, `testing/internal/testdeps/dst_testlog_test.go` — the
  in-bubble test-log write bypasses the host `bufio.Mutex` via an atomic descriptor snapshot plus a
  single-line raw runtime `write1` on both host and bubble paths, latching any host write error for `StopTestLog()`), which build only
  under `-tags dst` (paired with the `testlog-contended` same-seed leg in `testing/simulation/determinism`).
- **`test:dst-race`** (`go test -tags dst -race -count=1 -timeout 60m testing/simulation testing/simulation/determinism`): the dst-race
  sync-hook encodings, plus the determinism sweep under instrumentation (race instrumentation must
  not shift the seeded schedule). The suite is `-race`-clean: every SUT that runs under `-race` is race-free —
  intentionally racy SUTs are either subprocess testprogs or skip-gated to the non-race leg via
  `dstRaceEnabledFP` — so a TSan report in this leg is a real finding; the skip gates are
  load-bearing for this invariant.
- **`test:determinism`** (`go test -tags dst -count=1 -timeout 20m testing/simulation/determinism`,
  Linux): the same-seed determinism sweep — one representative composed program (hosts, processes,
  network under latency, filesystem durability points, virtual timers, channel/select races,
  value-keyed map iteration, math/rand and crypto/rand, a contended mutex) pinned byte-identical
  across repeated in-process runs over a seed sweep, across child-process re-executions of the same
  seed (which is also the address-layout perturbation probe: every child has a fresh heap and mmap
  layout), and under environmental perturbation in the children — TZ, LC_ALL/LANG, working
  directory, GOMAXPROCS. The map hash key needs no perturbation axis of its own: under `-tags dst`
  it is a fixed constant derived position-independently (see "Map hash key requires `-tags dst`").
  The package also pins that in-bubble `sync.Mutex` starvation switching never reads the wall
  clock (`TestMutexStarvationHandoffDeterministic`) — there, whether a waiter's wait crossed the
  1ms starvation threshold decided lock handoff order, a machine-speed- and load-dependent
  same-seed schedule fork; in-bubble the flip is the waiter's deterministic lost-wakeup count
  (see the `sync.Mutex` row under "Nondeterminism sources"), pinned live by
  `TestMutexStarvationHandoffLiveness` (a starvation-dependent SUT terminates in-sim) and stable by
  `TestMutexStarvationHandoffCountDeterministic`. The leg also carries the schedule-diversity suite
  (determinism's complement: different seeds must explore genuinely different schedules), driving
  the runtime's default-off seeded-decision trace; it pins trace observation-neutrality and that
  seed entropy reaches every seeded choice site (measured record: exploration.md, "Measured
  seeded-path diversity"). The diversity sweep is bounded by default (32 seeds);
  `DST_DIVERSITY_SEEDS=<n>` widens it. Recorded coverage bounds live in the package's doc.go.
- **`test:conformance`** (`go test -tags dst -count=1 -timeout 30m testing/simulation/conformance`,
  Linux): the differential host-vs-sim conformance harness — seeded op-grammar sequences over the
  modeled pipe, named FIFO, TCP, UDP, filesystem, and `os.Root` surfaces, executed against real Linux primitives outside a run
  (build-mode inertness) and inside `simulation.Run`, with normalized outcomes diffed. Its
  allowlist is machine-checked spec: every entry is one divergence THIS document records as
  deliberate, with a citation; an unallowlisted divergence fails the leg with the op sequence as
  reproducer, and an applicable entry that never fires fails as stale (the spec outran the list).
  The default sweep is bounded (4 seeds per domain); `DST_CONFORMANCE_SEEDS=<n>` widens it. Scope
  bounds are recorded in the package's doc.go (crash/durability and fault injection have no host
  leg; they stay with the fork's own suites). Crash-tear visibility in particular is structurally
  outside the harness — a differential leg requires a host counterpart for every op, and host
  power-loss cannot be injected — so the sim-side tear model remains pinned by its unit suites,
  not by this leg.
- **`test:testdir`** (`go test cmd/internal/testdir`, untagged, own TMPDIR outside GOROOT):
  the top-level `test/` suite — codegen, fixedbugs, errorcheck — over the fork's toolchain;
  per-PR and in the matrix.
- **`test:cmd`** (`go test -short cmd/go cmd/go/internal/work` plus `go test cmd/compile/... cmd/link/...`, untagged,
  own TMPDIR — cmd/go's script tests refuse a work dir inside GOROOT): the cmd suites over the
  fork's cmd/compile and cmd/go changes; per-PR and in the matrix. Only cmd/go and cmd/go/internal/work run `-short`, a
  recorded coverage bound: its slow half (the `tooSlow` skips) and the scripts needing live
  network or remote VCS are dropped. cmd/compile and cmd/link run in full — short mode would
  drop the compiler tests this fork is most exposed to, `TestIntendedInlining` above all, which
  pins the std inlinability surface across untagged compilations.
- **`test:dist`** (`go tool dist test -k`, untagged, own TMPDIR outside GOROOT — the harness
  includes cmd/go's script tests): upstream's release-validation harness over the fork's
  toolchain — the full short-mode dist registration (644 entries on linux/amd64), including the
  pieces no package-list leg reaches: the build-variant suites (`os/user:osusergo`,
  `net/http:nethttpomithttp2`, `crypto/...:purego` and the gofips140 corpus pins,
  `encoding/json/...:nojsonv2`), the cgo internal suites, the linking-mode matrix
  (internal/external, pie/exe, nolibgcc), the race-detector section, and the API checks. Std
  tests run in dist's default short mode — the same bound upstream's default builders run; the
  longtest axis (`GO_TEST_SHORT=0`, which also registers the gcstoptheworld/gccheckmark and
  maymorestack variants) is not claimed. `-k` keeps a red run reporting every red test (the
  exit code still fails). Nightly in the matrix on both amd64 and arm64 runners; not per-PR
  (wall time). Environment-red tests are excluded by explicit `-run` name with a citation;
  none are excluded.
- **`test:api`** (`go test cmd/api -check`, untagged): the exported-API gate — upstream's
  `api/go1.N.txt` corpus plus `api/go1-godst.txt`, godst's own exported std surface (the
  `testing/simulation` package; this document is the behavioral contract, the api file the
  compatibility surface). An unlisted addition or a removed listed symbol fails; additions
  land in the file deliberately, reviewed like any change set. `cmd/api` evaluates both
  untagged contexts and 16 paired `-tags dst` Linux contexts across all eight supported Linux
  architectures (`386`, `amd64`, `arm`, `arm64`, `ppc64`, `ppc64le`, `riscv64`, `s390x`, with
  and without cgo), pinning the uniform `testing/simulation` surface in `api/go1-godst.txt`
  and enforcing exact export and signature parity across untagged and `-tags dst` builds (`dst_api_test.go`, `TestAPISurfaceUniformOutsideRun`).
  In the `test` aggregate, per-PR in ci.yml, and in the matrix.
- **`test:inert-diff`** (`TestUntaggedTextIdenticalToStock` + `TestUntaggedTypeShapesIdenticalToStock`,
  `-tags dst`, non-short): the INV-VANILLA and INV-TYPESHAPE differential gates — the probe corpus
  built untagged by this toolchain and by the upstream base toolchain (from `DST_STOCK_GOROOT` or
  the host go), whole-binary text compared for exact symbol-level instruction identity modulo
  `.rodata`/`.data` link-address relocations, plus zero-exception declared type-shape identity across
  both build modes. Per-PR in ci.yml (amd64) and in the nightly matrix on both amd64 and arm64
  runners; the text gate compares the native architecture (or `DST_VANILLA_GOARCH`) with relocation
  canonicalization for both amd64 and arm64.
- **`test:inert-std`** (`go test -count=1 -short std`, untagged): build-mode inertness across all
  of std. Heavy; runs separately from the `test` aggregate, which runs the six fast legs
  sequentially and fail-fast. Per-PR in ci.yml and in the nightly matrix.
- **`test:cross`** (`CGO_ENABLED=0 go build std` untagged across all fifteen supported cross
  targets, `CGO_ENABLED=0 go build -tags dst std` plus `go vet -unsafeptr=false -tags dst` over the
  DST-hooked packages across the seven fenced Linux cross architectures, and `-tags dst` refusal
  probes across excluded architectures and operating systems): ordinary standard-library builds remain valid
  upstream ports on every platform this document claims — the seven fenced Linux cross architectures
  (`linux/386`, `arm`, `arm64`, `riscv64`, `ppc64`, `ppc64le`, `s390x`), `darwin/amd64`,
  `darwin/arm64`, `freebsd/amd64`, `openbsd/amd64`, `js/wasm`, `wasip1/wasm`, `windows/amd64`, and
  `plan9/amd64` (fifteen targets). Tagged (`-tags dst`) standard-library builds and DST test-package
  typechecking (`go vet -unsafeptr=false -tags dst`, matching `go test`'s vet profile over low-level
  syscall/mmap pointer arithmetic) are enforced across all seven fenced Linux cross architectures
  (see "The interception boundary", Platform scope). The leg also carries the compile-time refusal
  probes: a `-tags dst` build of `std` for each excluded Linux architecture (`loong64` and the four
  MIPS ports; `runtime/dst_arch_unsupported.go`) and each non-Linux cross target (`darwin/amd64`,
  `darwin/arm64`, `freebsd/amd64`, `openbsd/amd64`, `js/wasm`, `wasip1/wasm`, `windows/amd64`, and
  `plan9/amd64`; `runtime/dst_os_unsupported.go`) must pass `std` package-graph loading and fail
  with the intended sentinel message — a probe that fails because the build succeeded, because
  package loading aborted before `runtime`, or because the sentinel message is missing is a scope
  regression. It runs separately from the `test` aggregate.

Operational rules for running these configurations honestly: never let a pipeline eat the exit
code (`go test ... | tail -1` reports the pipe's status, not the test's — this masked real failures
twice; the Taskfile must stay pipeline-free, so each leg's `go test` exit code is the task's exit
code), and after ANY `cmd/compile` change reinstall the compiler (`task compiler` or `./make.bash`).
Tool IDs on `-dst.` toolchains combine the `goX.Y.Z-dst.N` version string, any enabled `X:...`
experiments, and the tool binary's normalized `contentID` (`objabi` appends `buildID=` to `-V=full`
on `-dst.` builds and `cmd/go/internal/work` normalizes `buildID=<contentID>` so stage-2 and
stage-3 bootstrap compilers agree on `checkNotStale`): distinct checkouts cannot cross-poison the
shared `~/.cache/go-build`, and reinstalling `cmd/compile` inside a checkout invalidates stale
cached objects automatically without `go clean -cache` (`TestParseToolID`,
`TestDSTCompilerVFullHasBuildID`, `TestScript/build_dst_toolid_cache`). All legs gate green; a red
leg is a regression against this section.
One environmental failure mode masquerades as a build regression: the `std` leg's parallel build
trees plus accumulated per-test temp dirs can fill a tmpfs `/tmp` mid-leg ("disk quota exceeded"
or "no space left on device" from compile/link/cgo). The Taskfile closes this by construction —
every command except the cmd and dist legs pins `TMPDIR` to the gitignored on-disk `.tmp/` at
the repo root (freely deletable between runs; the cmd and dist legs mktemp a per-run tree
outside the repo instead, because cmd/go refuses a work dir inside GOROOT — the reason is
recorded in their bullets); a FAIL of that shape can still appear in a bare `go test` run
outside the tasks.
A second environmental dependency: the non-`-short` net suite includes external-DNS tests
(`TestLookupDotsWithRemoteSource` et al.) that require a recursive resolver returning real
answers; a filtering/captive upstream (observed: quad9 echoing the arpa name for 8.8.8.8 reverse
lookup) fails them with no fork involvement — confirm on the base branch or another network, then
re-run with `-skip` for the affected lookup tests, before reading a net FAIL as real.

### Map hash key requires `-tags dst` (a startup constraint the API cannot cover)

Map *iteration order* depends on the process-global hash key (`aeshash`/`memhash`), set at **startup**
in `internal/runtime/maps.AlgInit` from OS entropy for hash-flooding protection. It cannot be re-seeded
at runtime without corrupting maps created before activation (including runtime/stdlib-internal ones
the bubble then touches). So a deterministic map order needs a **build-time** signal: under **`-tags
dst`** `AlgInit` derives the key from a fixed constant, position-independently (next paragraph), and
`randinit` seeds the global generator from a fixed constant (`dstFixedSeed`) so every other startup
draw — heap-base randomization, the per-m generators — is fixed too. Map order is still
*seed-varied* via the per-g `m.seed`; only this one global key is fixed. `simulation.Run` **panics if
the binary was not built with `-tags dst`**, so the constraint can't be silently violated. A
`-tags dst` binary has a fixed hash key for all maps (hash-flooding exposure) — acceptable for a test
build, and absent from normal builds. Upstream's `TestMemHashGlobalSeed` asserts the opposite
(per-process seed uniqueness), so it skip-gates on `runtime.DSTBuild`; the untagged legs still
enforce it for normal builds.

**The hash key is derived position-independently, so map order is *build*-invariant too.** Fixing the
global RNG *seed* (`dstFixedSeed`) would not be sufficient: upstream's `AlgInit` fills the hash key
(`hashkey`, and `aeskeysched` on an AES machine) from `bootstrapRand`, which draws from that
fixed-seeded stream at whatever *position* `AlgInit` has reached — and the number of startup draws
preceding it varies with **binary composition** and **`-race`/`-msan` instrumentation**. So a
`bootstrapRand`-derived key is only fixed *per build*: a different build shifts the key (measured: a
`-race` build's `aeskeysched` is the normal build's shifted by exactly one word — `race[i]==normal[i-1]`
across the first 6 key words), and a `≥16`-element
(multi-group) map then iterates in a different order, because keys land in different groups via
`hash & mask` (single-group maps `≤8` place keys in insertion order, so they are invariant regardless).
This is the same defect class as the system-goroutine scheduling leak — a composition/instrumentation-
varying draw count shifting a seeded stream. So under `-tags dst` the key is instead derived from a
**fixed constant** (`internal/runtime/maps` `dstFixedHashKey`, a salted splitmix64 mirroring
`dstFixedSeed`; both the AES key schedule and the fallback key, since `AlgInit` fills both),
position-independently, so the key — and thus map iteration order — is identical across builds and
import sets, not merely fixed per build. Per-map seed variation (`m.seed`) is untouched; only this one
process-global key is fixed. The per-g streams (`g.dstrand`, `dstSchedRand`) are immune already: they
re-root from the DST seed at `dstActivate`/bubble entry, not from the startup global stream. Enforced
by `TestDSTMapHashKeyBuildInvariant` (a normal-`dst` and a `-race`-`dst` build iterate a 48-element map
identically; reverting the key to `bootstrapRand` makes them diverge).

**Recorded replay boundary — the hash FUNCTION, not just the key.** The key is build-invariant, but
which hash function consumes it is CPU-feature-selected at startup (`aeshash` behind AES-NI — and
since Go 1.27 the VAES intrinsics variant behind AVX as well — the generic `memhash` fallback
otherwise), and the variants produce different — each stable — multi-group
(>8-element) map orders for the same key (probe-verified: `GODEBUG=cpu.aes=off` vs default diverge;
cross-architecture replay diverges likewise), and the derivation itself belongs to the toolchain
release (the go1.27 port changed which arrays are fixed-salt derived). Same-machine,
same-`GODEBUG`, same-toolchain replay is unaffected;
replaying a seed across machines with different CPU features (or across `GODEBUG=cpu.*` settings)
does not reproduce multi-group map iteration order — a recorded boundary of the replay contract,
not a same-seed escape.

**Recorded boundary — pre-run-minted entropy is not seed-pure.** Draws made BEFORE a run
(package `init`, `TestMain` outside `Run`) go through the fixed-seeded startup streams at whatever
stream POSITION pre-run scheduling (GC, sysmon) has advanced them to — so any pre-run-minted value
CAPTURED for in-run use is host-random, not a function of the DST seed (probe-demonstrated: a
package-level map populated at init and ranged in-run produced two distinct same-seed iteration
orders at ~8%; init-time `maphash.MakeSeed`, init-time `math/rand` values, and a pre-run-populated
`sync.Map` shift together — the escape is per-map group-placement seeds and captured values; in-run
map ITERATOR offsets draw from the per-g stream and are pure even over pre-run maps). The consumer
rule is **mint inside the run**: create registry maps, `maphash` seeds, and random values within the
`Run` body (or lazily on first in-run use), never at init. One adjacent knob is recorded rather than
rejected: `GODEBUG=randautoseed=0` collapses v1 `math/rand` top-level values to seed-INDEPENDENT
constants — reproducible, false-negative-direction only. The runtime rework making pre-run entropy
seed-pure (position-independent pre-run draws) is not built; this boundary is the settled contract
until it is, and the determinism sweep deliberately carries no pre-run-state axis meanwhile
(`testing/simulation/determinism/doc.go`, coverage bounds).

## Top-tier contract (governing invariants)

### Soundness invariant (kind=entailed)

> property: the set of executions the harness can produce ⊆ the set the real runtime+OS can produce.
> Every injectable choice corresponds to a real degree of freedom at that point.
>
> violation: the harness reports a failure (split-brain, lost commit, deadlock, IO-recovery bug)
> reachable *only* because it injected a choice the real system never had — e.g. reordering two
> operations a happens-before edge causally orders, delivering a channel value out of FIFO order,
> firing a timer before its deadline, returning an error from an infallible call. Strongest
> counterexample: every documented ordering guarantee still holds yet the harness produced an
> impossible state. The result is a false positive that erodes trust in the harness.

Sound *by construction* if the control surface hooks only where the runtime already makes an
unspecified/RNG-driven choice (below): by the time a goroutine is runnable, the primitive that woke
it (channel FIFO, mutex handoff, happens-before) has already applied its ordering guarantee.

### Completeness caveat (state plainly — do not oversell)

`GOMAXPROCS=1` + `asyncpreemptoff` is **sound but not complete**. It explores a *subset* of real
interleavings: it cannot reproduce a data race requiring two goroutines to physically execute the
same instant, nor preemption at an arbitrary instruction. It finds **logical** concurrency bugs
(ordering, atomicity-of-logic, deadlock, lost wakeup, stale read, split-brain) — **not** physical
memory races (torn/reordered/stale reads under a weak memory model). Those remain the job of `-race`.
The simulation and `-race` are complementary. Completeness in the *interleaving* dimension (Gap A) is
*increased* additively by injecting cooperative preemption points — at function entries (PCT-style, Seq
5) and, fully, at memory-access granularity pruned by DPOR (see exploration.md, **Level 2**), still deterministically.
The physical-memory-model dimension (Gap B) is a different mechanism and stays with `-race`.

### Non-foreclosure invariant

> property: the control seam expresses the controllable surface as "which runnable goroutine proceeds
> next" + "what wakes when the bubble is quiescent" (`synctest.go:132` `maybeWakeLocked`), routed
> through the existing waiting→runnable choke points: `goready` (`proc.go:486`), `injectglist`
> (`proc.go:4053`), `netpollready` (`netpoll.go:494`).
>
> violation: a lower-tier mechanism that a later axis (transparent I/O interception, an advanced
> exploration strategy) cannot feed without a different *shape*, forcing a throwaway retrofit.

## The control surface = the existing nondeterminism points (sound ≡ minimal)

| Choice point | File:line | Today | Under DST |
|---|---|---|---|
| Order among runnable Gs | `proc.go` `runqget`/`findRunnable` | FIFO local (deterministic at P=1) | seeded; optionally strategy-driven |
| `select` among ready cases | `select.go:191` | uniform random, entropy-seeded | seeded; strategy can force a *ready* case |
| `runnext`/batch shuffles | `proc.go:7534/7585/7623` | off unless `-race` | seeded policy |
| Quiescent-wake decision | `synctest.go:132` | next timer / root | next timer / simulated event / fault |
| select+map RNG source | `select.go`, `maps.rand` | per-M stream (shared w/ scheduler) | per-g deterministic tree (`g.dstrand`) seeded from the knob |

**Principle:** never *add* scheduler choices; *take over* the choices it already makes
nondeterministically. Minimality and soundness are the same property.

## Nondeterminism sources and who owns them

What the fork makes deterministic under DST, what is pending, and what a program under test still owns.

Status: ✅ owned by the fork · ⏳ pending feature (see Roadmap) · ⛔ out of scope (the program models it).

| Source | Mechanism | Status |
|---|---|---|
| Goroutine scheduling order | per-g RNG tree + single-P + sysmon neutralized + the get-side selection hook (Seq 5); system (non-bubble) goroutines isolated from the seeded RNG | ✅ |
| `select` poll order | per-g `g.dstrand` | ✅ |
| map iteration order (value-keyed) | per-g `g.dstrand` (`maps.rand`) + fixed process hash key (`-tags dst`) — for maps CREATED in-run; a map created PRE-run drew its group-placement seed at a scheduling-dependent stream position, so ranging it in-run is host-random (mint inside the run — see "Recorded boundary — pre-run-minted entropy"); in-run iterator offsets are per-g-pure even over pre-run maps; multi-group order is additionally CPU-feature-bound cross-machine (the hash-FUNCTION boundary); pointer-keyed maps are ⛔ — see the last row | ✅ |
| `math/rand`, `math/rand/v2` (top-level funcs) | `//go:linkname`'d to `runtime.rand` → per-g stream — for draws made IN-run; an init-time draw captured for in-run use is pre-run entropy (host-random, recorded boundary) | ✅ |
| `crypto/rand` | `crypto/internal/sysrand.Read` seam → per-g stream | ✅ |
| `hash/maphash` (`MakeSeed`, `Hash`'s lazy seed) | draws through `runtime.rand` → per-g stream when minted IN-run; an init-time `MakeSeed` captured for in-run use is pre-run entropy (host-random, recorded boundary — mint inside the run) | ✅ |
| time, timers, tickers | `testing/synctest` fake clock | ✅ |
| `sync.Mutex` starvation-mode switch (wall-timed handoff-order flip at 1ms of waiter wait) | in-bubble the flip is measured on the waiter's own LOST-WAKEUP count, a pure function of the seeded schedule: a bubbled waiter that returns from semacquire without acquiring more than 64 times within one Lock call flips its mutex to starvation mode (`internal/sync` `lockSlow` + `dst_mutex_on.go`; the wall clock stays out of the schedule — its value was a demonstrated same-seed escape — and the fake clock was rejected when this landed because mutex waits were then non-durable (fake time never passed mid-wait, so a fake-clock flip could deterministically never fire, livelocking a starvation-dependent SUT undetectably); mutex waits have since become durable, which removes that impossibility but not the choice: the lost-wakeup count stays the seed-pure trigger, independent of any clock). Sound in both directions: production flips after ANY wait >1ms, and N lost handoffs take >1ms of wall in some real execution, so a flipped in-sim execution is production-producible and an unflipped one is production below the threshold — the flip POINT differs from any given production run (starvation mode engages by contention depth, not elapsed wall), never the reachable behavior set. Liveness restored: a starvation-handoff-dependent SUT terminates in-sim (`TestMutexStarvationHandoffLiveness`); the wall clock stays out (`TestMutexStarvationHandoffDeterministic`); the count is same-seed stable (`TestMutexStarvationHandoffCountDeterministic`); programs whose waiters never cross the threshold are byte-identical to the prior barging-only determinization (the branch reads only waiter-local state). | ✅ |
| GC (count, finalizer/weak set, memory bound) | STW in-bubble GC + per-bubble relative trigger | ✅ |
| process identity (pid/ppid/hostname/uid/gid/NumCPU/user) | `os`/`os/user` seams + sim-env | ✅ |
| network I/O | in-memory deterministic `net` (TCP `Dial`/`Listen`/`Conn` and UDP `ListenPacket`/`ListenUDP`/`DialUDP`/`*UDPConn`, per-host TCP & UDP port registries) | ✅ |
| filesystem / disk I/O | in-memory deterministic filesystem (os surface, per-bubble tree) | ✅ |
| pipes (`os.Pipe`) | in-memory deterministic pipe (stream backend behind the `os.File` seam) | ✅ |
| standard streams (stdio) | `os.Stdin` fenced; ungranted `fd 1`/`fd 2` writes (`os.Stdout`/`os.Stderr`, `syscall.Write`, `Syscall(SYS_WRITE)`) captured off-heap per `(host, proc, pid, fd)` with zero heap/schedule perturbation and emitted only on test/explore failure (`RawSyscall` stays fenced); explicit live host stdio granted via `simulation.InheritFile` (node-scoped to the root body); swap package vars to simulated files for in-run capture; granted capability syscalls dispatch raw (scheduler-invisible, the P held) so a blocked capability write serializes, never reorders — sysmon's syscall retake stays run-gated for foreign goroutines; the testing framework's `-v` stream rides its own framework-stream grant | ✅ |
| environment (`os.Getenv`/`Setenv`/`Environ`) | per-`(host, invocation slot)` COW env view (isolation enforced across hosts, reboots, and overlapping invocations; non-bubble goroutines read/mutate real host env; unmodified initial reads inherit host env) | ✅ |
| faults: net (latency/jitter/throttle/partition/reset), disk (EIO/ENOSPC/latency), clock (skew/step/drift) | policies at the existing seams over the Host/Process victim contract (see [faults.md](./faults.md)) | ✅ |
| faults: crash tear (torn/lost unsynced writes and names on power loss) | page-granular durable/current selection drawn from the fault RNG (`Options.CrashTear`) | ✅ |
| faults: process crash + restart | slot- and `(host, pid)`-keyed goroutine death + per-invocation slot resource teardown (see [faults.md](./faults.md)) | ✅ |
| faults: host crash (power loss) + reboot | host-keyed goroutine and kernel-state death + durable-image restore (see [faults.md](./faults.md)) | ✅ |
| faults: seeded clock drift (`Drift`/`BoundedDrift` declared, `DriftClock` mid-run) | per-host rate over the base clock (see [faults.md](./faults.md)) | ✅ |
| faults: OOM kill, scheduling (straggler) | fault-orchestration layer (see [faults.md](./faults.md)) | ⏳ |
| raw `syscall` / `golang.org/x/sys` | fenced for bubble goroutines: numeric real fds carry no authority; explicit inherited-file capabilities are typed `os.File` values with no raw descriptor surface; close of a real fd is answered `EBADF`, never dispatched | ✅ |
| processes (`os/exec`, `os.StartProcess`, `syscall.ForkExec`/`Exec`) | fenced (loud "unsupported under deterministic simulation") | ✅ |
| signals (`os/signal.Notify`/`NotifyContext`/`Ignore`/`Reset`/`Stop`/`Ignored`) | fenced for bubble goroutines (subscribe + host-disposition mutation/read) | ✅ |
| `os.Executable` | fenced (a host path naming nothing in the simulated namespace) | ✅ |
| cgo | fenced at `cgocall` for bubble goroutines (a binary may link cgo it never calls in-run) | ✅ |
| runtime introspection (`NumGoroutine`, `runtime/metrics`, `ReadMemStats`, `Stack(all)`) | process-wide, history/wall-time-dependent readings (see "The interception boundary") | ⛔ (program discipline) |
| raw pointer addresses (ASLR, `%p`, `uintptr`, **pointer-keyed map iteration order**) | — | ⛔ (program discipline) |

**Library randomness — seeded for free or needs a seam?** A dependency's randomness is covered with no
patch iff it bottoms out in the `math/rand`/`math/rand/v2` **top-level** functions (`//go:linkname`'d to
`runtime.rand`), `hash/maphash`, or `crypto/rand` (routed through the `sysrand.Read` seam) — all draw
from the per-g stream — AND the draw happens **inside the run**: a value the dependency mints at
package init and caches for later use is pre-run entropy, host-random however it bottoms out (the
recorded pre-run boundary above; the fix is minting inside the run or reseeding the cached state from
an in-run draw). It needs its own seam if it holds a *private* `rand.New`/`NewSource`/`NewPCG`
instance (or installs a non-default `crypto/rand.Reader`), which the runtime seed cannot reach. Find
those with:
`git grep -nE 'rand\.New\(|rand\.NewSource|rand\.NewPCG' -- '*.go' ':!*_test.go'`, then reseed the
instance from a seeded source or inject it.

## Scope (full / final form)

A DST run executes an arbitrary Go program inside one `synctest` bubble as a deterministic function of
a seed. A distributed system under test — N nodes, their storage, their transport — runs as N goroutine
trees in the *same* bubble, all driven by the one seed. The axes:

- **Scheduling** — runtime-enforced deterministic ordering of all runnable goroutines from the seed;
  optional strategy-driven control (random → PCT → exhaustive) at the same hook; cooperative
  preemption-point injection for completeness.
- **Time** — one fake clock (synctest); all timers and tickers driven from it.
- **Random** — seeded everywhere the runtime owns it (select/map/`math/rand`/`crypto/rand`); a library
  holding a private RNG instance reseeds from a seeded source.
- **Network / Disk / I/O** — in-memory and deterministic (landed), with sound faults: on the
  reliable TCP base, flow-granular latency (= a fake timer), partition/blackhole, connection reset,
  throttle; on the UDP datagram transport, packet-granular loss, duplication, and reorder (`LinkConfig`);
  EIO/ENOSPC/disk latency (landed); torn and lost unsynced writes on host crash (landed:
  page-granular subset + byte-granular tear, `Options.CrashTear`).
- **Faults** — net, disk, clock skew/step/drift, process crash+restart, and host crash+reboot axes
  landed; OOM kill and *scheduling* faults (straggler) pending — each anchored to a real degree of
  freedom, so sound (see [faults.md](./faults.md)).
- Driven by a seed; replay-exact; failures shrinkable; invariants checked by the program's own
  assertions.

## Companion design documents

The mechanism designs live in companion docs under `docs/dst/`, each
governed by the top-tier contract in this file (read this contract first — Spec-first). This file is
the canonical spec; the companions are lower-tier designs that collapse from it.

- **[exploration.md](./exploration.md)** — the scheduling/exploration axis: Seq 5 seeded interleaving
  diversity + strategies, and Level 2 access-granularity DPOR.
- **[gc.md](./gc.md)** — deterministic GC for DST (full scope; the landed state is Tier 2).
- **[faults.md](./faults.md)** — the distributed model (Universe / Host / Process) and fault
  orchestration (the fault AXES are landed except OOM kill and the straggler; the declarative
  Options.Faults / seeded FaultPolicy layer and failure shrinking remain pending — see Pending
  features; designed upfront, built bottoms-up).

## Roadmap

The runtime substrate and the **I/O surface** are **landed**: the per-g RNG + scheduling (Seq 1,
Seq 5), the `testing/simulation` API, and — beyond the original sequence — deterministic process
identity, crypto/rand, GC, memory bounding, a hardening pass, the in-memory filesystem and network,
and the **interception boundary** (raw syscalls, processes, signals, `os.Executable`, cgo, and the
per-process environment), and the fault axes over them (net, disk, clock, process crash + restart, host
crash + reboot, crash tear) — each documented in its own section. The remaining work is the
**fault-orchestration** layer's remaining axes and its declarative surface (OOM kill, scheduling
stragglers — the one ⏳ row of the source table, see [faults.md](./faults.md)). Each step respects the fixed seams, so
later steps add, never rewrite.

> Note: Seq 1a/1b originally enabled DST via `GODEBUG=dstseed`; that was pivoted to the public
> `testing/simulation` API (see Enablement). The per-g mechanism is unchanged. The bullets below record
> what each increment built.

### Landed

- **Seq 1a — Runtime RNG seeding (go fork). LANDED.** `GODEBUG=dstseed=<int32>` deterministically
  seeds the global chacha8 RNG (`rand.go` `randinit`), so the `math/rand[/v2]` globals (linkname'd to
  `runtime.rand`) and the global hash seed become a reproducible function of the seed. Companion
  knobs: `GOMAXPROCS=1`, `GODEBUG=asyncpreemptoff=1`. Test: `TestDSTDeterministicSelect`
  (same seed → identical, different seed → different), mutation-verified. *Superseded for select/map
  ordering by the per-g tree (1b) — see "Why per-goroutine" above.*
- **Seq 1b — Sysmon neutralization + per-g select/map RNG (go fork). LANDED.** Two parts under
  `dstseed`:
  (i) Gate sysmon's time-based `retake`/`preemptone` (`proc.go` `forcePreemptNS`) and time-triggered
  `forcegc`, so wall-clock-driven preemption/GC can't perturb a multi-goroutine interleaving. Test:
  `TestDSTSysmonNoPreempt` (a watcher can only observe a burst mid-flight if it was preempted),
  mutation-verified on the `preemptone` gate. The `forcegc` gate is correct-by-inspection but not
  unit-tested (it fires on a multi-minute wall-clock timer — impractical to unit-test).
  (ii) Per-g deterministic RNG tree (`g.dstrand`) driving select poll order and `maps.rand`, so
  select/map order is immune to m assignment and runtime-internal draws. Tests:
  `TestDSTSelectChurn` (identical across runs under GOMAXPROCS=4 M-churn — the test that distinguishes
  per-g from per-m: per-g 0 divergences, per-m ~58/60), `TestDSTDeterministicMap` (same seed →
  identical map order, different seed → different).
  `randomizeScheduler`-as-seeded-var (interleaving *diversity*) is not part of 1b — it is Seq 5 (5a),
  which landed later.

- **Seq 5 — Scheduling control + sound scheduling faults. LANDED (5a/5b).** See exploration.md ("Seq 5
  design") for the validated seam and framing (the residual it addresses is seed-*invariance*, i.e. one explored
  interleaving — not nondeterminism). **5a** seeded interleaving diversity (get-side selection at the
  `findRunnable` seam from a per-bubble scheduling RNG; default strategy = seeded-random); **5b** the
  strategy hook at the same choice point (random → PCT, exposed via `RunWith(seed, Options, f)`). **5c** sound
  scheduling faults (delay/deprioritize a runnable G) folds into the fault-orchestration feature below.
  Turns reproducibility into *directed* exploration. The seeded path's decision distribution is
  MEASURED, not assumed (exploration.md, "Measured seeded-path diversity"): per-site choice entropy
  at the uniform bound, 256/256 distinct schedules over a 256-seed sweep on both a composed program
  and an election-timeout resonance shape, no degenerate hot spot, and the alternation pacing
  funnel-free; the consumer-facing-default question (Random vs a PCT tier) is recorded there with
  the numbers and stays a consumer/user ruling.

- **System-goroutine isolation (scheduling robustness). LANDED.** The seeded scheduling RNG
  (`dstSchedRand`) advances only for selections among the *simulation bubble's* goroutines;
  runtime-infrastructure goroutines (`g.bubble == nil`) AND goroutines of any FOREIGN synctest bubble
  (a plain bubble live concurrently with the simulation — `g.bubble != dstSimBubble`) are scheduled by
  a fixed RNG-free policy (`dstFindRunnable` prefers them in candidate order). Infrastructure-first is
  **bounded**: after an infrastructure pick, a runnable simulation candidate gets the next decision,
  selected over the sim-only subset in stable simulation creation-index order, so physical
  local/global/runnext placement and the hand-off change only when decisions happen,
  never which goroutine one picks. **Disabled-goroutine visibility:** during a deterministic-GC
  `schedEnableUser(false)` window (the in-bubble STW GC's mark phase), user goroutines are invisible
  to candidate selection — a scheduling decision selects only among goroutines the scheduler can
  actually run, so an in-window decision neither selects a disabled goroutine (displacing it without
  progress) nor burns an alternation slot on one (which starved any foreign user goroutine whose
  runnable moments phase-locked with the per-quiescence GC windows). The window boundaries are
  deterministic — the bubble GC is — so the visibility filter is too, and same-seed transcripts that
  cross a GC stay seed-pure. **Exception: the simulation's own drain.** Under the scheduled
  strategies the bubble's finalizer/cleanup drain is infra-classified but has sim-visible effects
  (user callbacks), so it is exempt from the alternation in both directions: it outranks every other
  infrastructure candidate, and its pick neither owes the simulation the next slot nor can be
  displaced by the hand-off — the drain runs at the same logical points, uninterrupted between its
  yields, as in a foreign-free execution (its scheduling is not an interleaving degree of freedom
  the scheduler models). The root driver and transient GC-internal execution are transparent by the
  same rule, so they consume neither Random draws nor PCT steps. A persistently-runnable foreign goroutine (a user Gosched loop, a
  spinning foreign bubble) gets at most every other non-drain slot and cannot starve the bubble —
  the livelock an unconditional infrastructure-first policy would produce, undiagnosable because the
  bubble stays runnable and the durably-blocked deadlock detection never fires. Under the scheduled
  (exploration) strategy the same subset rule keeps foreign candidates out of recorded schedules and
  DPOR enabled sets, and foreign presence at a simulation decision is REPORTED
  (`ExploreResult.ForeignSched`, downgrading `Exhausted`): for the pinned workload classes —
  including the GC/finalizer class that used to diverge — recorded traces are byte-identical with
  and without churn in BOTH build modes — simulation membership is a sticky per-goroutine property
  (`g.dstSimG`), so a simulation goroutine parked inside GC-assist paths that transiently nil
  `gp.bubble` never becomes churn-displaceable infrastructure; consecutive singleton no-choice yields
  are coalesced after their first attributed transition; enabled sets are ordered by stable goroutine
  index rather than run-queue position; and the synctest root driver plus transient GC-disassociated
  execution are scheduled transparently. These rules remove the physical-order inputs that used to
  shrink `-race` coverage under churn and report foreign work where none ran. The downgrade stays conservative (foreign turns inside a
  simulation-idle fake-time-advance window can move a later decision across timer-wake publication and produce the explicit `DST-L2-2` prefix-divergence panic) — coverage under churn is best-effort and says
  so, never a silent cap. Enforced by `TestDSTSchedForeignSpinner` (run completes under a spinner;
  fingerprints with/without the spinner identical, random and PCT), `TestExploreForeignSpinner`
  (exploration completes with identical coverage and byte-identical recorded traces under spinners,
  churn reported), `TestExploreForeignGCWorkloadInsensitive` (the GC/finalizer workload class:
  churn-equal coverage and traces in both modes, exhaustion claimable foreign-free),
  `TestExploreForeignPriorRootSpinner` (membership does not leak across runs through the root),
  `TestExploreForeignSpinnerDrainCallback` (a mid-callback drain yield is neither
  displaced by foreign entries nor interrupted by the hand-off) and
  `TestExploreForeignSchedReported` (churn reported and exhaustion downgraded, including under
  `-race`). The simulation claims
  its bubble by activating-goroutine identity (`dstSimRootG`), so a foreign `synctest.Run` — even one
  started between activation and the simulation's own bubble — can neither steal the re-root/drain
  nor consume seed draws; candidate removal is order-preserving so foreign entries cannot permute the
  simulation candidates' relative order, and so is local-ring **overflow**: when the runnable set
  exceeds the ring (256), puts divert to an order-preserving FIFO ring extension (`p.dstRunqOvf`,
  enumerated between the ring and `runnext`, flushed to the global runq at deactivation) instead of
  `runqputslow`'s rotation of the ring head to the global tail — whose spill boundary foreign ring
  occupancy would otherwise shift, permuting which simulation candidates spill and where they
  re-enter the enumeration; and only
  simulation-bubble allocations advance the
  deterministic GC trigger. Mid-run finalizer/cleanup **registrations** are isolated by ownership:
  each finalizer/cleanup special carries the registering goroutine's run-epoch stamp
  (`dstCallbackEpoch`), and queue-time routing defers any callback not registered by THIS run's
  bubble goroutines past deactivation with the pre-bubble queues — so the drain executes exactly the
  run's own callbacks and a foreign callback can never advance the drain's per-g RNG stream (the
  drained set is a pure function of the run's own activity). Enforced by `TestDSTForeignBubbleIsolation`, `TestDSTBubbleStreamIsolation`,
  `TestDSTNonBubbleAllocTrigger`, `TestDSTRunqOverflowOrder` and `TestDSTForeignCallbackDeferred` in addition to the invariant below. Without this, how often infrastructure goroutines need scheduling — which is
  timing- and binary-composition-dependent — would consume a varying number of RNG draws and shift the
  program's interleaving (a rare nondeterminism a heavy `import` like `net` exposed). Invariant:
  `rngDraws == decisions − sysScheds`, enforced by `TestDSTSchedSystemIsolation`.

- **Network (in-memory deterministic `net`). LANDED (first I/O feature).** Under DST, `net.Dial`/`Listen`
  run on an in-process address registry instead of the OS: `Dial` ↔ `Accept` hand each other a
  wire-backed connection pair (buffered byte-stream transport, synctest-durable, deadlines on the fake
  clock — see the transport-model contract in the "In-memory deterministic network" section) wrapped
  with simulated addresses, so unmodified networked code is reproducible without modeling the network
  itself. Determinism rides the scheduler (no new seed plumbing); the registry is keyed by a per-run
  epoch so it resets between runs. The reliable, in-order base for network faults. See the "In-memory
  deterministic network" section above; tested by `TestDSTNet`. Caveat: `net.Conn` with `CloseWrite`/`CloseRead` half-close and `syscall.Conn` sockopts (`TCP_NODELAY=1`, `SO_REUSEADDR`, keepalive) — code type-asserting concrete
  `*net.TCPConn` does not get one (whereas UDP entry points return concrete `*net.UDPConn` with `SO_REUSEADDR`/`SO_REUSEPORT`/`SO_RCVBUF`/`SO_SNDBUF`). Arbitrary DNS/service-name ports/Unix are
  follow-ons (`net.Interfaces` is landed — the synthetic `lo`+`eth0` set, UDP `ListenPacket`/`ListenUDP`/`DialUDP` is landed, and `"localhost"` resolves deterministically to loopback); arbitrary DNS and service-name
  lookups fail under DST rather than touching host resolver state.

- **Disk (in-memory deterministic filesystem). LANDED (second I/O feature).** Under DST the exported
  `os` surface operates on a per-bubble in-memory tree (empty root + a pre-seeded `/tmp` and
  `/dev/null`; fixed `os.TempDir`), reset by the run epoch: the full file-handle surface, the namespace ops with sorted
  deterministic listings and a per-bubble path-model cwd, unlinked-but-open POSIX semantics, named
  metadata ops, and the durability representation with its enforced monotonicity invariant (the
  synced/unsynced split crash faults will tear along). Everything not modeled is fenced — host
  isolation is an enforced invariant, not a convention. See the "In-memory deterministic filesystem"
  section above. Modeled surfaces include Linux owner `rwx` DAC and `uid=7777, gid=7777` `Chown*`, populated
  `*syscall.Stat_t` from `FileInfo.Sys()`, symbolic links across `os` and confined `os.Root`,
  `(vfsmount, dentry)` mount trees with `SYS_MOUNT`, `SYS_UMOUNT2`, `/proc/self/mounts`, and
  `mountinfo`, extended attributes (`*xattr`), `mknod`/`mknodat` (`S_IFIFO` with FIFO stream I/O,
  `S_IFSOCK`), per-process virtual FD tables with multi-process shared open descriptions across VFS,
  `/proc`, anonymous pipes (`os.Pipe`, `syscall.Pipe`, `syscall.Pipe2`), and named FIFOs,
  `OPENAT`/`OPENAT2`/`O_PATH`, `os.NewFile`, `(*os.File).SyscallConn()`, `DUP*`/`fcntl`,
  `/proc/self/fd`, raw virtual-FD data and vectored I/O (`read*`, `write*`, `pread*`, `pwrite*`,
  `getdents64`, `lseek`/`_llseek`, `*truncate*`, and `fadvise64*` reloading clean synced
  `CorruptFile` pages on `FADV_DONTNEED`), split-safe virtual-`dirfd` `*at` and path
  metadata/namespace traps (`*stat*`/`statx`, `faccessat*`/`access`, `chdir`/`fchdir`/`getcwd`,
  `fchmodat*`/`chmod`/`fchmod`, `utimensat*`, `fchownat*`/`*chown*`, `link*`, `symlink*`,
  `readlink*`, `rename*`, `unlink*`/`rmdir`, and `mkdir*`), and `syscall.Flock` + OFD locks.

- **I/O (deterministic pipes + the stdio stance). LANDED (third I/O feature).** `os.Pipe` under DST
  is an in-memory stream behind the `os.File` backend seam the disk feature built — Linux anonymous
  pipe semantics host-probed end to end (64 KiB capacity, PIPE_BUF atomicity under contention, the
  full error-precedence ladders, fake-clock deadlines, partial counts, SameFile across the pair),
  synctest-durable blocking, no host descriptor ever. Stdio is settled as NOT implicitly inherited
  (programs explicitly grant a host file — node-scoped to the root simulation body — or swap the
  package streams in-run for capture; the testing framework's own `-v` stream carries its
  framework-stream grant), and the remaining OS-backed I/O surface is audited closed — `/dev/null`
  is modeled (the host-probed null-device ladder behind the tree seam; see the stdio-stance
  section). See the "Deterministic pipes and
  the stdio stance" section above; tested by the `TestDSTPipe*` family and the cross-process
  `TestDSTPipeReplay`. Caveats: a pipe end leaked out of its run is fenced (except `Close` and `Fd`);
  `os/exec` remains its own roadmap item.

- **Level 2 — access-granularity interleaving + DPOR. LANDED.** The `-race` access hooks double as DST
  scheduling decision points (`-tags dst -race` builds), explored systematically via source-DPOR (sleep
  sets + weak-initial backtracks) with the HB race detector as deterministic oracle, exposed as
  `Explore`/`ExploreWith`/`Replay`. `sync/atomic` operations (free and typed APIs) and `len(ch)`
  observations are recorded decision transitions too — the former Completeness-boundary exclusions are
  closed (`TestDSTExploreAtomicAutoInstrument`; the sweep's atomic families). Increments D1–D5 implemented and validated (see
  exploration.md, "Level 2"; enforcement: the 802-program sweep `TestDSTExploreSweep`, `TestDSTExploreComplete`,
  the race-oracle and replay tests, and build-mode inertness `TestDSTAccessYieldBuildModeInert`).

### Pending features

With the three I/O axes landed (network, disk, pipes), the remaining work is the fault-orchestration
layer's open axes and a set of net-model increments. Most fault axes are landed (see the source
table); the open work is the OOM and scheduling faults and the declarative orchestration layer.

- **Net-model increments** (each recorded inline where it bites — never silent — and tracked here):
  - **FIN/RST first-write shape.** The first write after a peer's FULL close today fails instantly
    `ECONNRESET` (a recorded divergence, allowlisted in conformance); the production shape is
    accept-into-the-send-buffer — the FIN closed only the peer's send direction — with the elicited
    RST erroring a SUBSEQUENT op after its round trip (the `CLOSE_WAIT` arm: later writes `EPIPE`,
    reads drain then `io.EOF`, no `ECONNRESET`). Wants delayed-RST delivery machinery on the wire
    (the same fake-clock policy shape as FIN delivery). See the FIN/RST paragraph above for the
    landed read side and the recorded divergence.
  - **Sim-DNS.** Dial-by-hostname: a minimal `hostname → routable IP` lookup over the declared-host
    assignment (faults.md, per-host address space) — a relay from net to testing/simulation's
    intern registry, like the declared-host query hook (`"localhost"` already resolves
    deterministically to loopback). Until it lands, arbitrary DNS-by-name stays fenced;
    its error identities (NXDOMAIN shape, resolver API scope) are the increment's design work.

- **Fault orchestration** — compose scheduling, network, disk, clock, OOM, and crash/restart faults under
  one seed, with replay and failure shrinking. Each fault is anchored to a real degree of freedom (sound);
  all axes share one *victim-designation* contract — the **Host/Process** model (FS/network shared at the
  host, memory isolated at the process). **Contract settled** in [faults.md](./faults.md) (every axis +
  the shared contract designed up front, so no axis forecloses
  another); implementation is **bottoms-up** — the Host/Process substrate first, faults last (see "Build
  order"). The net (including dynamic per-link `LinkConfig` via `ConfigureLink` / `ConfigureLinkOneWay` /
  `UnconfigureLink`), disk, clock, **process-crash/restart**, **host-crash/reboot**, **crash-tear**, and
  inline **`Sometimes`** fault-point activation axes — together with the off-heap failure-only causal
  event timeline and active-site diagnostics — are landed and replay-exact; what remains beyond that is the OOM (allocation-triggered)
  and scheduling (straggler) axes, and the L4 layer itself: the declarative `Options.Faults` set, a
  seeded `Options.FaultPolicy` as an `Explore` dimension, and failure shrinking.
Ordering: the landed runtime substrate was the precondition for all; the I/O features (network ✅ →
disk ✅ → pipes ✅) each brought a class of real I/O into the bubble; fault orchestration layers
exploration power on top now that there is something to fault. Level 2 extends the scheduling axis
itself and depends only on the landed Seq-5 seam + `-race`.

## Decisions (settled)

- **Control surface: a public `testing/simulation` API** (not GODEBUG, not internal). `GODEBUG=dstseed` is
  removed. Seq 5 (strategy/faults) extends this same public API (`RunWith(seed, Options, f)`).
- **Bubble-scoped**: the per-g seed/control re-roots per `synctest` bubble (order-immune
  reproduction). Process-level enablers (`GOMAXPROCS=1`, async/sysmon preemption off) are enforced by
  `simulation.Run` for the duration of a call.
- **Map hash key via `-tags dst`** (see Enablement) — the one precondition the runtime API cannot
  cover, enforced by a `simulation.Run` panic.

## Open questions

- **GC under DST** is its own design problem with a full scope of its own — see
  [gc.md](./gc.md). Current state (Tier 2, landed): GC stays enabled in-run with the
  deterministic per-object trigger, STW mark + synchronous sweep, and the bubble-scoped finalizer &
  cleanup drain; the cross-Run `sync.Pool` reap is folded into the in-bubble run-end fixpoint. The
  full scope and tiers are written up so the depth of fix is a deliberate choice, not a default.
- **Upstreamability**: whether the runtime knobs are kept as a fork patch or shaped to be proposable
  upstream (the `randomizeScheduler`-as-knob framing is the most upstream-friendly).
