// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package determinism holds the same-seed determinism sweep for the
// deterministic simulation: within a run, the schedule and every seeded
// observable must behave as a pure function of the seed. The package
// carries no library code: everything lives in -tags dst Linux test
// files run by the `test:determinism` Taskfile leg and with `-race`
// enabled.
//
// Method: one representative in-bubble program exercises multiple hosts
// with skewed clocks, co-located processes, the in-memory network under
// cross-host latency, the simulated filesystem with fsync and rename
// durability points, timers and tickers on the virtual clock, channel
// and select races, value-keyed map iteration, math/rand and
// crypto/rand draws, and a contended mutex. It records a transcript of
// both its values and its scheduling order, and the sweep pins that
// transcript byte-identical:
//
//   - across repeated runs in one process over a seed sweep.
//   - across PROCESSES by re-executing the test binary with the seed in
//     the environment. Every child gets its own heap and mmap layout, so
//     value-keyed map iteration equality across children probes ASLR
//     independence.
//   - under environmental perturbation where child processes run with a
//     changed TZ, LC_ALL/LANG, working directory, and GOMAXPROCS, none
//     of which may affect any decision inside a run.
//   - under the race detector (`-tags dst -race`), verifying that race
//     instrumentation never shifts the seeded schedule.
//
// The map hash key needs no GODEBUG perturbation axis: under -tags dst
// the key is a fixed position-independent constant identical across
// builds and processes by construction, while untagged builds keep
// upstream Go's per-process random key.
//
// The package also carries the schedule-DIVERSITY suite, verifying that
// different seeds explore genuinely different schedules rather than
// re-testing one interleaving repeatedly. It drives the runtime's
// default-off seeded-decision trace (`dstTraceState` in `runtime/dst.go`),
// which records each seeded schedule-bearing decision's site,
// candidate-set size, and chosen index. The suite verifies two
// invariants: enabling the trace leaves the schedule byte-identical
// (observation neutrality), and seed entropy reaches every seeded
// choice site across scheduler picks, select poll order, and fake-timer
// tie-breaks with a distinct-schedule floor across the sweep. The
// default sweep width of 32 seeds can be widened by setting
// DST_DIVERSITY_SEEDS=<n> in the environment before any simulation
// starts.
//
// Deliberate coverage bounds: pointer-keyed map iteration order and
// other address-derived observables depend on caller key discipline and
// sit outside the sweep. Deadline waits and EAGAIN parks on a pollable
// (source-nonblocking) inherited capability ride host readiness and are
// excluded while armed, whereas programs that never park a pollable
// capability retain full same-seed determinism. Foreign non-bubble
// goroutines are scheduled around the simulation without consuming
// simulation RNG, so their wall-timed wakes shift only when harness
// work runs, never which simulation decision comes next. Likewise, a
// wall-blocked granted raw write delays the run in wall time only.
//
// Pre-run-minted entropy is also excluded: values drawn before a run
// starts and captured for in-run use, such as init-time map group
// placement, init-time maphash.MakeSeed or math/rand values, or a
// pre-run-populated sync.Map, carry host startup randomness. Always
// mint state inside the run.
package determinism
