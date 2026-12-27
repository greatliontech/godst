# Failure shrinking for fault sets and schedules (`Explore` / `Replay` minimization)

**Lands:** pending feature — `godst` fault-orchestration L4 track (follows
[declarative-faults-and-policy-exploration.md](declarative-faults-and-policy-exploration.md),
which introduces the structured `Failure.Faults []Fault` representation).

## Context

When `ExploreWith` / `ExploreTest` (and future `Options.FaultPolicy` sweeps)
surfaces a failing execution, the recorded `Failure` can carry a long schedule
prefix, numerous DPOR `AccessForces`, and multiple injected faults. Replaying
that raw `Failure` reproduces the bug, but diagnosing the root cause is much
harder when unrelated faults, wide partition windows, or non-essential
interleaving constraints remain in the counterexample.

This minimization must live inside `testing/simulation` rather than in an
external property-based testing library:
- Shrinking runtime failures operates directly over structured runtime artifacts
  (`Failure.Faults`, `Failure.Schedule`, `Failure.AccessForces`) using an
  internal abort-tolerant simulation runner, whereas external bitstream
  shrinkers cannot inspect DPOR access forces or fault records and cannot
  productively minimize an opaque schedule seed.
- Keeping runtime fault and schedule minimization in `testing/simulation` leaves
  all zero-dependency `-tags dst` suites self-contained while remaining
  orthogonal to external property-based tests that generate and shrink domain
  workloads.

## Scope

1. **Abort-tolerant internal shrink runner and failure-equivalence predicate:**
   - Evaluate shrink candidates through an internal structured runner (an
     abort-tolerant variant of `runOnceResultLocked` returning structured `err`,
     `panic`, `deadlock`, `raceCount`, `foreignSched`, and `aborted` fields
     without panicking on `tr.aborted`, `Panic`, or `Deadlock`), reserving
     public `Replay` to verify and reproduce the final minimized `Failure`.
     Public `Replay` panics on `Panic`, `Deadlock`, and prefix-divergence
     aborts and does not expose `foreignSched`, making it unsuitable as the
     inner shrink-trial evaluator.
   - Preserve the original failure class (`Failure.Err`, `Failure.Panic`,
     `Failure.Deadlock`, or `Failure.Race`) during minimization so shrinking
     never silently drifts onto an unrelated failure mode: run a 1-trial
     pre-shrink reproducibility check, reject `ForeignSched`-tainted candidates,
     pin `Panic` failures by panicking site/type (`verdictKey`) so setup panics
     never replace deep protocol panics (while tolerating dynamic timestamps,
     ports, or PIDs in error strings, with an optional caller equivalence
     predicate for `Err`), and defer `formatRunDiagnosticsBody()` symbolization
     until the single final post-shrink verification pass.
   - Handle `-race` limitations soundly without relying on an unavailable TSan
     deduplication-reset hook (Go links prebuilt LLVM TSan `.syso` objects
     exposing only `__tsan_report_count`) or on the existing untagged DPOR
     access log (which commingles plain memory accesses with non-race
     sync/atomic/coarse dependencies and diverges from TSan on CAS release HB,
     `runtime/map.go` checks, and `//go:nosplit` functions): process-wide TSan
     deduplication causes both false negatives (hiding the original race on
     shrink retries) and false positives / race-identity drift
     (`r.raceCount > 0` carries no race identity, so triggering a *different*
     previously unseen race would falsely accept a shrink). Replay-stable
     `Race` shrinking therefore requires either subprocess isolation or an
     explicit documented refusal/boundary skipping shrinking for `Race`
     failures.
2. **Three-stage slice reduction (`shrinkSliceLen`), hierarchical comparator, and memoized fixpoint loop:**
   - Drive slice deletions over `Failure.Faults`, `Failure.AccessForces`, and
     `Failure.Schedule[:k]` suffix trimming through one 3-stage reduction kernel:
     (a) empty/`minL` probe, (b) $O(\log N)$ prefix binary search preserving `lo`
     across acceptances, and (c) Zeller `ddmin` chunk deletion halving chunk size
     down to `1` without resetting `lo`.
   - Simplify surviving fault records along sound per-kind axes (narrowing
     group/zone victims to the minimal failing host/pair, binary-searching
     activation delays/windows, pause durations, and `OOM` budgets, and clearing
     unused `LinkConfig` fields) without violating `DST-FAULT-SOUND`.
   - Order candidates under a strict well-founded lexicographic tuple comparator
     `(len(Faults), sum(faultComplexity), len(AccessForces), len(Schedule), canonOrder)`
     backed by a visited-candidate digest cache (cache hits consume `0` trial
     budget) and an `acceptedIncumbents` digest set making cycles unrepresentable:
     deleting or simplifying a `Fault` or `AccessForce` that triggers `tr.aborted`
     and adopts a longer re-recorded `tr.procs` strictly improves Tiers 1–3, after
     which subsequent suffix-trim passes shrink `len(Schedule)` back down without
     oscillation.
3. **Schedule prefix alignment, two-step `tr.aborted` re-recording, and access-force relaxation:**
   - Account for `Failure.Schedule` being a positional, contiguous step-0
     decision prefix (`dstSchedulePrefix[dstScheduleStep]`), not step-indexed
     overrides: suffix trimming (`Schedule[:k]`) cleanly falls back to
     `dstStickyDefaultIdx` past `k`, whereas interior slice deletion shifts step
     indices illegally and dropping/simplifying `Faults`, dropping
     `AccessForces`, or relaxing pointwise schedule choices toward
     `dstStickyDefaultIdx` can shift enabled sets and set `tr.aborted` (falling
     back to `dstLowestSeqIdx` below `len(prefix)`). Any shrink candidate that
     sets `tr.aborted` must reject immediately if `tr.traceTruncated` or
     `tr.foreignSched`, and otherwise **re-execute once with `prefix = tr.procs`**
     to confirm `aborted == false` and failure equivalence before committing
     `tr.procs` as the incumbent `Schedule`.
   - Preserve exact replay determinism (`DST-L2-2` for `(seed, schedule)` and
     `DST-FAULT-REPLAY` for fault configurations) and reject `ForeignSched`-
     tainted shrink candidates rather than accepting churn-dependent reductions.
4. **Deterministic trial-count budgets and honest shrink rendering:**
   - Bound shrink work primarily by deterministic distinct evaluated trial count
     (`MaxShrinkTrials`, visited-cache hits excluded, with any optional wall-clock
     cap strictly secondary) so shrink outputs reproduce identically across fast
     workstations and slow `-race` CI runners, reporting explicitly whether
     minimization converged or hit its budget — never silently returning a
     partially shrunk failure as minimal.
   - Emit the minimized `Failure` through `ExploreTest` as a top-level
     `Faults: []simulation.Fault{...}` field on the `simulation.Failure{...}`
     literal passed to `simulation.Replay(...)` (using the same
     `[]simulation.Fault` syntax reusable in `Options.Faults`).

## References

- [../dst/faults.md](../dst/faults.md) — "The control surface: declarative faults + seeded exploration" and "Build order (bottoms-up — the substrate first, faults last)" ("L4 — orchestration").
- [../dst/exploration.md](../dst/exploration.md) — Level-2 DPOR `Explore` / `Replay` contract and `DST-L2-2`.
- [../dst/design.md](../dst/design.md) — "Pending features" ("Fault orchestration").
- [declarative-faults-and-policy-exploration.md](declarative-faults-and-policy-exploration.md) — structured `Options.Faults`, `Options.FaultPolicy`, and `Failure.Faults` substrate.
