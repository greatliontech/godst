# Declarative fault orchestration and seeded fault exploration (`Options.Faults`, `Options.FaultPolicy`, `Failure.Faults`)

**Lands:** pending feature in the `godst` fault-orchestration L4 track. Follows
chunks 18 through 20 in [virtual-process-signals.md](virtual-process-signals.md)
and [l3-gray-and-resource-faults.md](l3-gray-and-resource-faults.md) so the
declarative `Fault` and `FaultPolicy` surface covers the complete L3 and signal
fault vocabulary.

## Context

`godst` has landed the L0–L2 distributed substrate and most L3 fault axes:
static/inline configurations (`Options.Network.CrossHost` jitter/throttle/UDP
packet faults, `Options.CrashTear`, `HostConfig.Clock` skew/drift, inline
`Sometimes`) alongside imperative mid-run controls (`Partition`,
`ConfigureLink`, `Reset*`, `FailDisk`, `LimitDisk`, `SlowDisk`, `StepClock`,
`DriftClock`, `CrashProcess`, `CrashHost`), backed by the stream-isolated
per-bubble fault RNG (`dstFaultRand`) and Level-2 access-granularity DPOR
(`Explore`, `ExploreWith`, `ExploreTest`, `Replay`).

Today, targeted and timed mid-run fault scenarios remain strictly imperative:
test bodies must hardcode fault calls at fixed script points, while
`ExploreWith` searches only goroutine interleavings (`Schedule` and
`AccessForces`). Consumers therefore have no unified way to declare mid-run
fault schedules as data, explore fault combinations alongside schedules, or
capture a discovered fault scenario as a replayable declarative configuration.

## Scope

1. **Declarative fault specification (`Options.Faults []Fault`) across `RunWith`/`TestWith`/`World`/`WorldTest`/`ExploreWith`/`ExploreTest`:**
   - Represent each fault as a concrete `{Kind, Victim, Activation}` record
     spanning all L3 and signal axes (network partition/reset/link-policy/stream-short-read,
     disk `EIO`/writeback/ENOSPC/latency+jitter/bit-rot/cache-eviction, clock
     step/drift, process/host crash, virtual process signals `SignalProcess`,
     allocation-budget `OOM`, scheduling `Straggle*`, and virtual-time
     `PauseProcess`/`PauseHost`) without changing the targeting or replay
     contract (`DST-FAULT-NONFORECLOSE`).
   - Support deterministic activation schedules: immediate, after a virtual
     duration, bounded between two virtual times, or on the *N*th matching seam
     event.
   - Preserve fail-loud victim validation: because `Host` and `Process` may be
     declared dynamically mid-run after `nodeRegReset()`, validate victims at
     activation time (`lookupHost`/`lookupProc`) and perform end-of-run
     reconciliation against the run's declared hosts and processes **on
     clean/passing run completions only** — catching typo'd victims on unfired
     delayed or event-triggered faults without ever masking an earlier SUT
     error, panic, deadlock, or test failure that terminated before a valid
     mid-run `Host`/`Process` declaration ran.
2. **Group and zone targeting convenience surface:**
   - Add an optional `Zone string` label to `HostConfig` alongside group/zone
     targeting helpers (for example, splitting host groups or `Zone(...)` pairs)
     that compile to the existing per-host-pair and per-process fault records
     over the full mesh (`DST-FAULT-VICTIM`).
3. **Seeded fault exploration (`Options.FaultPolicy`):**
   - Allow callers to declare enabled fault kinds, eligible victims, and a
     per-run fault budget (maximum concurrent and total injections), usable
     across `RunWith`/`TestWith`/`World`/`WorldTest` and
     `ExploreWith`/`ExploreTest`.
   - Draw concrete injections from the stream-isolated `dstFaultRand` RNG so
     fault choices replay deterministically from the seed and never perturb the
     scheduling RNG stream (`DST-FAULT-REPLAY`), while keeping every injected
     fault anchored to a real degree of freedom (`DST-FAULT-SOUND`).
   - Apply **per-scenario `Swarm` fault-kind masking**: before drawing concrete
     injections for a scenario, draw a non-empty enabled subset bitmask over the
     policy's configured fault kinds from `dstFaultRand` (generalizing
     `Sometimes`'s 50% site-enablement gate across fault axes), preventing
     high-frequency continuous faults (link jitter, packet loss, disk latency)
     from firing on ~100% of scenarios and masking bugs that require clean fast
     delivery combined with discrete crash, clock, or pause faults.
   - Integrate fault exploration as the third exploration dimension in
     `ExploreWith`/`ExploreTest` alongside interleaving schedules and DPOR
     access forces, adding an explicit multi-scenario fault-sweep budget on
     `ExploreOptions` (distinct from `FaultPolicy`'s per-run cap), reporting
     incomplete coverage honestly via `ExploreResult.BudgetHit`, and downgrading
     `ExploreResult.Exhausted` to `false` whenever policy sampling does not
     exhaust the fault space.
4. **Unified replay format (`Failure.Faults []Fault`) and `Options` comparability:**
   - Record the concrete `Faults []Fault` active during a failing run on
     `Failure`, establishing a single source of truth so `Failure.Options` and
     `Failure.Faults` never collide: capture strips both `Faults` and
     `FaultPolicy` from `Failure.Options`, and `Replay(seed, failure, sut)`
     fails loud (panics) if either `Failure.Options.Faults` or
     `Failure.Options.FaultPolicy` is non-empty, treating top-level
     `Failure.Faults` (including an empty slice after shrinking) as
     authoritative alongside `Schedule`, `AccessForces`, and the remaining
     `Failure.Options` fields.
   - Update `formatExploreReport` (`src/testing/simulation/world.go`) to render
     `Faults: []simulation.Fault{...}` as a top-level field on the emitted
     `simulation.Failure{...}` inside `simulation.Replay(...)` (using the same
     `[]simulation.Fault` literal syntax reusable in `Options.Faults` for
     `RunWith`/`TestWith`/`World`/`WorldTest`) and replace the struct-equality
     check `f.Options != (Options{})` — adding slice fields (`Faults []Fault`,
     and any slice/map-bearing `FaultPolicy`) makes `Options` and
     `ExploreOptions` non-comparable in Go, which must be explicitly audited
     and documented as a type-level comparability change.
   - Supply `Failure.Faults` as the structured input to
     [failure shrinking](failure-shrinking.md).
5. **Campaign non-vacuity reachability (`Reached` / `RequireReached` / `RequireCoverage`) and observation-neutral `WitnessLog`:**
   - Add `simulation.Reached(label string)` (panicking on `label == ""` in all
     build modes and acting as a zero-alloc, `0`-RNG, TSan/DPOR-neutral no-op
     outside active simulation bubbles, mirroring `Sometimes`) backed by an
     off-heap per-run milestone hit ledger, paired with upfront declarative
     reachability gates (`RequireReached(label)` / `RequireCoverage(label, pct)`)
     on `ExploreOptions` / multi-seed campaign helpers that fail loud with the
     sorted milestone histogram when aggressive `FaultPolicy` budgets vacuously
     prevent recovery or protocol states from ever being reached.
   - Provide a crash-safe, observation-neutral `WitnessLog` in
     `testing/simulation` guarded by `internal/sync.KernelMutex`
     (`dstKernelSectionEnter` / TSan-ignored and uninterruptible across
     `CrashProcess`, `CrashHost`, and `OOM`), automatically stamping
     `(baseVirtualTime, host, proc, pid)` onto recorded entries so multi-process
     linearizability and post-crash durability test oracles never forge cross-host
     TSan happens-before edges, perturb `DPOR` equivalence classes, or wedge when
     a simulated process crashes mid-record.

## References

- [../dst/faults.md](../dst/faults.md) — "Targeting (the convenience fault API over the mesh)", "The fault model: policies at existing seams", "The control surface: declarative faults + seeded exploration", and "Build order (bottoms-up — the substrate first, faults last)" ("L4 — orchestration").
- [../dst/design.md](../dst/design.md) — "Pending features" ("Fault orchestration").
- [../dst/exploration.md](../dst/exploration.md) — `Explore` / `Replay` / `Failure` contract and seeded diversity framing.
