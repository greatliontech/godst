// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

// Access-granularity systematic interleaving exploration. Explore drives
// repeated bubble re-executions of a SUT, each following an explicit
// scheduling-decision prefix via the scheduled strategy in
// runtime/dst_explore.go, and enumerates sound interleavings exhaustively or
// pruned by DPOR. The runtime acts as a pure schedule follower and trace
// recorder while the exploration search runs offline here between runs.

// ExploreMode selects the interleaving-exploration algorithm.
type ExploreMode int

const (
	// Exhaustive enumerates every distinct sound interleaving by brute force
	// over the scheduling-decision tree. It is complete and exponential in
	// choice depth, serving as the reference baseline that DPOR matches.
	Exhaustive ExploreMode = iota
	// DPOR implements dynamic partial-order reduction, exploring one
	// interleaving per Mazurkiewicz equivalence class and pruning equivalent
	// reorderings to expose the same bugs as Exhaustive with far fewer runs.
	DPOR
)

// AccessForce identifies one auto-instrumented access hook that must yield during
// replay. It is part of a Failure's replay token for races discovered while the
// shared-address filter is still promoting inline accesses. The PC key is relative to
// the containing function, not an absolute code address, so it survives fresh-process
// replay of the same binary.
type AccessForce struct {
	// Seq is the accessing goroutine's stable per-bubble index.
	Seq uint64
	// Count is that goroutine's hook ordinal.
	Count uint64
	// PCKey is a stable key for the hook call site: function name hash plus PC offset.
	PCKey uintptr
}

// Failure records an interleaving under which the SUT reported a bug.
type Failure struct {
	// Schedule is the decision prefix of stable per-bubble goroutine indices
	// (dstSeq rather than goid) chosen in decision order.
	Schedule []uint64
	// AccessForces are the forced access-yield watchpoints active when this failure was
	// observed. Replaying a race first found before promotion convergence requires these
	// in addition to Schedule, because TSan dedups race reports process-wide.
	AccessForces []AccessForce
	// Err is non-empty iff sut returned a non-nil assertion error while
	// executing this schedule.
	Err string
	// Race is true iff the -race detector reported a NEW data race during this
	// schedule's run. False means the failure is a SUT assertion (Err != ""), a
	// SUT panic (Panic != ""), or a synctest deadlock (Deadlock != ""). In a
	// non-race build Race is always false. Because TSan deduplicates reports by
	// signature, each distinct race yields one Race failure on the first
	// schedule that exhibits it.
	Race bool
	// Panic is non-empty iff the SUT panicked while executing this schedule, including
	// from a SUT-created child goroutine or finalizer/cleanup callback. The Schedule
	// and AccessForces replay the same interleaving, and Replay panics again for panic
	// failures.
	Panic string
	// Deadlock is non-empty iff the schedule ended with a synctest deadlock. Replay
	// panics with the same deadlock marker for deadlock failures.
	Deadlock string
	// ForeignSched is true iff foreign non-simulation goroutines were scheduled
	// during the run that exhibited this failure, mirroring
	// ExploreResult.ForeignSched per failure. Replay of such a failure is
	// best-effort: simulation membership is sticky, yet foreign work during
	// idle time-advance windows can shift progress. A prefix divergence aborts
	// loudly, whereas a shift that leaves every prefix entry enabled can run a
	// different interleaving and report Failed() == false.
	ForeignSched bool
	// Options records the simulation environment, network, memory, wedge, and
	// CrashTear configuration under which this failure was discovered so Replay
	// restores identical execution parameters.
	Options Options
	// MaxSteps, MaxAccesses, and MaxEdges record the ExploreOptions trace
	// budgets under which this failure was discovered so Replay initializes the
	// runtime's live shared-address filter and trace tables to matching
	// capacities, avoiding filter-overflow yield divergence during Replay.
	MaxSteps    int
	MaxAccesses int
	MaxEdges    int

	diagnostics string
}

// ReplayResult reports the outcome of a single Replay execution.
type ReplayResult struct {
	// Err is the error returned by sut, or nil if sut succeeded.
	Err error
	// Raced is true iff the -race detector reported a new data race during
	// this replay.
	Raced bool
}

// Failed reports whether the replay exhibited an assertion failure or a data race.
func (r ReplayResult) Failed() bool {
	return r.Err != nil || r.Raced
}

// ExploreResult reports an Explore run.
type ExploreResult struct {
	// Schedules is the number of interleavings actually explored.
	Schedules int
	// Failures lists every explored interleaving that exhibited a bug where the
	// SUT returned a non-nil error (Failure.Err), panicked (Failure.Panic),
	// deadlocked (Failure.Deadlock), or triggered a new -race report
	// (Failure.Race), each carrying its replay metadata.
	Failures []Failure
	// Exhausted is true iff the pruned interleaving space was fully covered. It
	// is false when BudgetHit, Overflow, ForeignSched, or Uninstrumented
	// truncated or downgraded coverage.
	Exhausted bool
	// Overflow is true iff some run exceeded the per-bubble trace, edge, or
	// access-log capacity, leaving coverage incomplete.
	Overflow bool
	// ForeignSched is true iff foreign non-simulation goroutines such as a
	// pre-existing background ticker or spinner were scheduled during some
	// explored run. Foreign candidates never enter recorded schedules or
	// enabled sets, yet foreign work during idle time-advance windows can shift
	// progress, so Exhausted is conservatively downgraded to false.
	ForeignSched bool
	// UnattributedRaces counts process-global race reports observed during runs
	// in which foreign work was scheduled. They are not replayable SUT failures.
	UnattributedRaces int
	// Footprint reports the largest per-run trace demands observed across the
	// exploration so callers can compare peak consumption against effective
	// MaxSteps, MaxAccesses, and MaxEdges capacities. Peaks from truncated runs
	// still count and represent lower bounds when Overflow or BudgetHit is set.
	Footprint ExploreFootprint
	// BudgetHit is true iff exploration stopped at a caller-supplied MaxSchedules or
	// MaxSteps budget. Coverage is then incomplete and Exhausted is false.
	BudgetHit bool
	// Uninstrumented is true iff a DPOR exploration built without -tags dst -race
	// could not observe outcome-relevant dependencies: either zero memory or
	// sync dependency events fired across a schedule tree with multi-goroutine
	// choices, or a simulation goroutine parked on a sync.Mutex or sync.RWMutex
	// without manual sync announcements. Because unobserved dependencies are
	// indistinguishable from true independence, Exhausted is downgraded to
	// false. Genuinely sequential SUTs with at most one runnable candidate at
	// every decision keep Exhausted == true, and Exhaustive mode is unaffected.
	// Build with -tags dst -race for full memory-access and mutex DPOR
	// visibility.
	Uninstrumented bool
}

// ExploreOptions configures ExploreWith. It embeds Options so explored
// schedules and their Replay runs carry the same simulated identity, PIDMax,
// MemoryLimit, NetworkConfig, CrashTear, and wedge bounds as RunWith and
// TestWith. Embedded Strategy, Depth, and Steps fields are validated and
// ignored because Explore drives scheduling systematically. The zero value runs
// Exhaustive exploration with default Options, default trace capacities, and no
// schedule cap.
type ExploreOptions struct {
	Options
	// Mode selects the exploration algorithm: Exhaustive or DPOR. The zero value is
	// Exhaustive, matching Explore's explicit mode argument.
	Mode ExploreMode
	// MaxSchedules, if > 0, stops after exploring this many schedules and reports
	// BudgetHit unless the interleaving space is exhausted exactly at that boundary.
	MaxSchedules int
	// MaxSteps, if > 0, bounds the scheduling decisions recorded in any one run.
	// Hitting it reports BudgetHit rather than silently treating the truncated trace
	// as exhausted.
	MaxSteps int
	// MaxAccesses, when positive, overrides the per-bubble access-log capacity
	// (default 1<<16). MaxSteps does not raise this limit because access volume
	// scales with memory traffic rather than decision count, and consensus or
	// storage SUTs can exceed 1<<16 accesses well within the decision budget.
	// Exceeding MaxAccesses sets ExploreResult.Overflow.
	MaxAccesses int
	// MaxEdges, when positive, overrides the per-bubble happens-before sync-edge
	// capacity (default 1<<16) on the same terms as MaxAccesses.
	MaxEdges int
}

// ExploreFootprint records the largest per-run trace demand observed across an
// exploration on each independent capacity axis.
type ExploreFootprint struct {
	// PeakDecisions is the longest recorded decision trace (MaxSteps).
	PeakDecisions int
	// PeakEnabledTotal is the largest per-run total of enabled-set entries.
	PeakEnabledTotal int
	// PeakEdges is the largest per-run happens-before edge count (MaxEdges).
	PeakEdges int
	// PeakAccesses is the largest per-run access-log length (MaxAccesses).
	PeakAccesses int
}

func (f *ExploreFootprint) fold(tr *exploreTrace) {
	enabled := 0
	for _, e := range tr.enabled {
		enabled += len(e)
	}
	f.PeakDecisions = max(f.PeakDecisions, len(tr.procs))
	f.PeakEnabledTotal = max(f.PeakEnabledTotal, enabled)
	f.PeakEdges = max(f.PeakEdges, len(tr.edgeFrom))
	f.PeakAccesses = max(f.PeakAccesses, len(tr.accSeq))
}

// foldPeaks merges another footprint's peaks axis by axis across passes.
func (f *ExploreFootprint) foldPeaks(o ExploreFootprint) {
	f.PeakDecisions = max(f.PeakDecisions, o.PeakDecisions)
	f.PeakEnabledTotal = max(f.PeakEnabledTotal, o.PeakEnabledTotal)
	f.PeakEdges = max(f.PeakEdges, o.PeakEdges)
	f.PeakAccesses = max(f.PeakAccesses, o.PeakAccesses)
}

// exploreBudgetClamp bounds every caller-raised trace capacity. MaxInt32 would
// overflow because the runtime's shared-address page-node pool allocates twice
// maxAccesses entries chained by 1-based int32 indices, and the int32 HB
// ordinal advances at both edge and sync-event records up to twice maxEdges per
// bubble. Clamping at half MaxInt32 keeps every derived index within int32.
const exploreBudgetClamp = 1<<30 - 1

type exploreRunParams struct {
	hostname       string
	pid            int
	numcpu         int
	pidmax         int
	memLimit       int64
	latencyNs      int64
	jitterNs       int64
	bandwidth      int64
	loss           float64
	duplicate      float64
	reorder        bool
	sendBuf        int64
	retransNs      int64
	crashTear      bool
	wedgeDecisions int64
	wedgeWallNs    int64
}

func resolveExploreRunParams(api string, opts Options) exploreRunParams {
	_, _, _, hostname, pid, numcpu, pidmax := runOptions(api, opts)
	latencyNs, jitterNs, bandwidth, loss, duplicate, reorder, sendBuf, retransNs := resolveNetConfig(api, opts.Network)
	return exploreRunParams{
		hostname:       hostname,
		pid:            pid,
		numcpu:         numcpu,
		pidmax:         pidmax,
		memLimit:       opts.MemoryLimit,
		latencyNs:      latencyNs,
		jitterNs:       jitterNs,
		bandwidth:      bandwidth,
		loss:           loss,
		duplicate:      duplicate,
		reorder:        reorder,
		sendBuf:        sendBuf,
		retransNs:      retransNs,
		crashTear:      opts.CrashTear,
		wedgeDecisions: opts.WedgeDecisionLimit,
		wedgeWallNs:    opts.WedgeWallLimit.Nanoseconds(),
	}
}

type exploreConfig struct {
	opts            Options
	params          exploreRunParams
	maxDecisions    int
	maxEnabledTotal int
	maxEdges        int
	maxAccesses     int
	maxSchedules    int
	maxSteps        int
}

// Per-bubble trace budget. An over-budget run sets ExploreResult.Overflow and the
// space is reported not-exhausted, rather than silently capping coverage.
const (
	exploreMaxDecisions    = 1 << 14
	exploreMaxEnabledTotal = 1 << 18
	exploreMaxEdges        = 1 << 16
	exploreMaxAccesses     = 1 << 16
)

func defaultExploreConfig() exploreConfig {
	return exploreConfig{
		params:          resolveExploreRunParams("Run", Options{}),
		maxDecisions:    exploreMaxDecisions,
		maxEnabledTotal: exploreMaxEnabledTotal,
		maxEdges:        exploreMaxEdges,
		maxAccesses:     exploreMaxAccesses,
	}
}

func exploreConfigFromOptions(opts ExploreOptions) exploreConfig {
	return exploreConfigForAPI("ExploreWith", opts)
}

func exploreConfigForAPI(api string, opts ExploreOptions) exploreConfig {
	cfg := defaultExploreConfig()
	cfg.opts = opts.Options
	cfg.params = resolveExploreRunParams(api, opts.Options)
	cfg.maxSchedules = opts.MaxSchedules
	cfg.maxSteps = opts.MaxSteps
	if opts.MaxSteps > 0 {
		cfg.maxDecisions = opts.MaxSteps
		// Keep generous enabled-set headroom for ordinary fan-out. Any
		// pathological fan-out exceeding this capacity sets Overflow rather than
		// BudgetHit so internal truncation stays distinct from MaxSteps.
		cfg.maxEnabledTotal = opts.MaxSteps * 64
		if cfg.maxEnabledTotal < opts.MaxSteps {
			cfg.maxEnabledTotal = opts.MaxSteps
		}
		// Runtime decision-step and enabled-offset fields are int32, so derived
		// capacities clamp at exploreBudgetClamp too.
		cfg.maxDecisions = min(cfg.maxDecisions, exploreBudgetClamp)
		cfg.maxEnabledTotal = min(cfg.maxEnabledTotal, exploreBudgetClamp)
	}
	if opts.MaxAccesses > 0 {
		cfg.maxAccesses = min(opts.MaxAccesses, exploreBudgetClamp)
	}
	if opts.MaxEdges > 0 {
		cfg.maxEdges = min(opts.MaxEdges, exploreBudgetClamp)
	}
	return cfg
}

// Explore systematically explores the sound interleavings of sut under seed.
// sut returns a non-nil error iff the current interleaving failed an assertion,
// and Explore records every failing, panicking, deadlocking, or racing
// schedule. The seed fixes application randomness (select, map iteration,
// math/rand, and crypto/rand) while Explore drives goroutine scheduling
// systematically. Requires building with -tags dst, plus -race to enable the
// happens-before race oracle and memory-access yield hooks. Explore is a
// process-global simulation operation that must not overlap any other
// simulation run or execute inside an existing synctest bubble.
//
// Exhaustive enumerates the whole decision tree, whereas DPOR explores one
// interleaving per Mazurkiewicz equivalence class to find the same bugs with
// far fewer runs.
//
// Boundary: exploration branches on recorded transitions covering memory
// accesses, channel/mutex/RWMutex decisions, static sync/atomic calls across
// package functions and typed atomic methods, and len(ch) reads, whereas
// cap(ch) is immutable after make. Atomic calls reached through uninstrumented
// runtime or norace packages without inlining, dynamic dispatch via interface
// calls, method values like f := x.Load, or func-valued atomic pointers,
// //go:nosplit callers, or embedded-promotion wrappers record no transition and
// may under-explore even when Exhausted reports true.
func Explore(seed uint64, mode ExploreMode, sut func() error) ExploreResult {
	return ExploreWith(seed, ExploreOptions{Mode: mode}, sut)
}

// ExploreWith is Explore with caller-supplied exploration budgets and Options.
// Budgeted runs report BudgetHit and never report Exhausted for truncated coverage.
// It has the same process-global non-overlap restriction as Explore.
func ExploreWith(seed uint64, opts ExploreOptions, sut func() error) ExploreResult {
	if opts.Mode != Exhaustive && opts.Mode != DPOR {
		panic("testing/simulation: ExploreWith unknown ExploreMode")
	}
	cfg := exploreConfigForAPI("ExploreWith", opts)
	enterSimulation("Explore", "testing/simulation: Explore requires building with -tags dst")
	defer leaveSimulation()
	setCrashTear(cfg.params.crashTear)
	dstSetWedgeLimits(cfg.params.wedgeDecisions, cfg.params.wedgeWallNs)
	dstExploreInit(cfg.maxDecisions, cfg.maxEnabledTotal, cfg.maxEdges, cfg.maxAccesses)
	var res ExploreResult
	if opts.Mode == DPOR {
		res = dporExplore(seed, sut, cfg)
	} else {
		res = exhaustiveExplore(seed, sut, cfg)
	}
	for i := range res.Failures {
		res.Failures[i].Options = opts.Options
		res.Failures[i].MaxSteps = opts.MaxSteps
		res.Failures[i].MaxAccesses = opts.MaxAccesses
		res.Failures[i].MaxEdges = opts.MaxEdges
	}
	return res
}

// Replay executes sut once under failure's recorded schedule, Options, trace
// capacities, and access-force set. It returns sut's error verdict and whether
// the race detector reported a new data race during this replay. Because TSan
// deduplicates race reports per process by signature, run Replay in a fresh
// process when reproducing a race that already fired in the current process.
// Replay is a process-global simulation operation and must not overlap any
// other simulation operation in one process.
//
// ReplayResult.Raced reports whether the race detector fired during the replay
// without comparing race signatures, so running Replay in a fresh process
// ensures TSan deduplication cannot mask the target race.
func Replay(seed uint64, failure Failure, sut func() error) ReplayResult {
	cfg := exploreConfigForAPI("Replay", ExploreOptions{
		Options:     failure.Options,
		MaxSteps:    failure.MaxSteps,
		MaxAccesses: failure.MaxAccesses,
		MaxEdges:    failure.MaxEdges,
	})
	enterSimulation("Replay", "testing/simulation: Replay requires building with -tags dst")
	defer leaveSimulation()
	setCrashTear(cfg.params.crashTear)
	dstSetWedgeLimits(cfg.params.wedgeDecisions, cfg.params.wedgeWallNs)
	dstExploreInit(cfg.maxDecisions, cfg.maxEnabledTotal, cfg.maxEdges, cfg.maxAccesses)
	r := runOnceResultLocked(seed, failure.Schedule, accessForceMap(failure.AccessForces), sut, cfg, failure.ForeignSched)
	if r.panic != "" {
		panic(r.panic)
	}
	if r.deadlock != "" {
		panic(r.deadlock)
	}
	return ReplayResult{Err: r.err, Raced: r.raceCount > 0}
}

// exploreTrace is one scheduled run's recorded decision trace copied out of the
// runtime's per-bubble buffers before the next run overwrites them.
type exploreTrace struct {
	procs   []uint64   // chosen goroutine dstSeq per decision
	enabled [][]uint64 // enabled goroutine dstSeq set per decision
	// abortStep and panicStep (-1 when unset) record the decision step of a
	// prefix abort and of the first runtime-recorded SUT panic so an abort
	// before the panic step is caught as a replay-determinism failure rather
	// than excused as panic truncation.
	abortStep int32
	panicStep int32
	// syncEventOverflow records whether the offline sync-event log dropped
	// events, causing source-backtracking to fall back to sound all-enabled
	// backtracking over this trace.
	syncEventOverflow bool
	// traceTruncated records whether the decision trace itself stopped
	// recording at the step budget or enabled-set capacity so no child prefix
	// is expanded beyond the truncation point. Edge and access-log overflows
	// degrade coverage without truncating the decision trace.
	traceTruncated bool
	// Access log recording every instrumented access in execution order,
	// decoupled from the decision trace because single-owner filtered accesses
	// record without yielding. DPOR builds its dependency and happens-before
	// relations from this log: accStep[k] is the dstScheduleStep under which
	// procs[s-1] performed the access after decision s-1, accAddr and accSize
	// define the byte interval, and accPC plus accCount identify a filtered
	// hook call so promoteAccessForces can force a yield on replay when needed.
	accSeq   []uint64
	accAddr  []uintptr
	accSize  []uintptr
	accPC    []uintptr
	accCount []uint64
	accWrite []bool
	accStep  []int
	// Happens-before edges from goready and goroutine creation where edgeFrom
	// happens-before edgeTo's resumption. edgeStep records dstScheduleStep and
	// edgeAcc records the access-log length at the edge so same-step edges are
	// ordered accurately against inline filtered accesses.
	edgeFrom  []uint64
	edgeTo    []uint64
	edgeStep  []int
	edgeAcc   []int
	edgeOrder []int
	// Sync events record release and acquire operations on synchronization
	// objects such as mutex unlock/lock and buffered channel slot send/receive,
	// tracked via object vector clocks so an acquire observes the release-time
	// clock rather than later accesses by the releasing goroutine.
	syncKind     []uint8
	syncID       []uintptr
	syncAux      []uintptr
	syncSeq      []uint64
	syncStep     []int
	syncAcc      []int
	syncOrd      []int
	aborted      bool // prefix named a non-enabled goroutine
	overflow     bool // run exceeded trace, edge, or access-log capacity
	budgetHit    bool // run hit caller-supplied MaxSteps
	foreignSched bool // foreign non-simulation goroutines ran during this schedule
}

type accessForce struct {
	seq   uint64
	count uint64
	pc    uintptr
}

func accessForceMap(forces []AccessForce) map[accessForce]bool {
	m := make(map[accessForce]bool, len(forces))
	for _, f := range forces {
		m[accessForce{seq: f.Seq, count: f.Count, pc: f.PCKey}] = true
	}
	return m
}

func accessForceLess(a, b AccessForce) bool {
	if a.Seq != b.Seq {
		return a.Seq < b.Seq
	}
	if a.Count != b.Count {
		return a.Count < b.Count
	}
	return a.PCKey < b.PCKey
}

func cloneAccessForces(forces map[accessForce]bool) []AccessForce {
	out := make([]AccessForce, 0, len(forces))
	for f := range forces {
		out = append(out, AccessForce{Seq: f.seq, Count: f.count, PCKey: f.pc})
	}
	for i := 1; i < len(out); i++ {
		v := out[i]
		j := i
		for j > 0 && accessForceLess(v, out[j-1]) {
			out[j] = out[j-1]
			j--
		}
		out[j] = v
	}
	return out
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	if s := err.Error(); s != "" {
		return s
	}
	return "<non-nil error>"
}

func newFailure(prefix []uint64, errMsg string, raced bool, panicMsg, deadlockMsg string, forces map[accessForce]bool, opts Options) Failure {
	return Failure{
		Schedule:     clonePrefix(prefix),
		AccessForces: cloneAccessForces(forces),
		Err:          errMsg,
		Race:         raced,
		Panic:        panicMsg,
		Deadlock:     deadlockMsg,
		Options:      opts,
	}
}

func installAccessForces(forces map[accessForce]bool) {
	if len(forces) == 0 {
		dstSetAccessForce(nil, nil, nil)
		return
	}
	seq := make([]uint64, 0, len(forces))
	count := make([]uint64, 0, len(forces))
	pc := make([]uintptr, 0, len(forces))
	for f := range forces {
		seq = append(seq, f.seq)
		count = append(count, f.count)
		pc = append(pc, f.pc)
	}
	dstSetAccessForce(seq, count, pc)
}

// runOnce executes sut once under the scheduled strategy following prefix with
// forces installed and copies out the recorded trace. err is sut's verdict and
// raced reports whether the -race detector observed at least one new data race
// during the run (always false without -race). Retained for white-box unit
// tests while Explore calls runOnceResultLocked directly.
func runOnce(seed uint64, prefix []uint64, forces map[accessForce]bool, sut func() error) (err error, raced bool, tr exploreTrace) {
	r := runOnceResult(seed, prefix, forces, sut, defaultExploreConfig())
	if r.panic != "" {
		panic(r.panic)
	}
	if r.deadlock != "" {
		panic(r.deadlock)
	}
	return r.err, r.raceCount > 0, r.tr
}

type runResult struct {
	err       error
	raceCount int
	panic     string
	deadlock  string
	tr        exploreTrace
}

func panicString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		if x == "" {
			return "empty panic"
		}
		return x
	case error:
		if x.Error() == "" {
			return "empty panic"
		}
		return x.Error()
	default:
		return "non-string panic"
	}
}

func runOnceResult(seed uint64, prefix []uint64, forces map[accessForce]bool, sut func() error, cfg exploreConfig) (out runResult) {
	enterSimulation("Run", "testing/simulation: Run requires building with -tags dst (for a reproducible map hash key)")
	defer leaveSimulation()
	setCrashTear(cfg.params.crashTear)
	dstSetWedgeLimits(cfg.params.wedgeDecisions, cfg.params.wedgeWallNs)
	return runOnceResultLocked(seed, prefix, forces, sut, cfg, false)
}

func runOnceResultLocked(seed uint64, prefix []uint64, forces map[accessForce]bool, sut func() error, cfg exploreConfig, originForeign bool) (out runResult) {
	racesBefore := dstRaceErrors()
	installAccessForces(forces)
	var runErr error
	defer func() {
		out.err = runErr
		out.raceCount = dstRaceErrors() - racesBefore
		if out.raceCount < 0 {
			out.raceCount = 0
		}
		out.tr = copyExploreTrace(cfg.maxSteps > 0)
		if out.panic == "" {
			if v, ok := dstExplorePanicFP(); ok {
				out.panic = panicString(v)
			}
		}
		out.deadlock = dstExploreDeadlockFP()
		// A recorded SUT panic kills the panicking goroutine so later prefix
		// entries naming it are legitimately unavailable at or after panicStep,
		// whereas a prefix abort BEFORE panicStep indicates genuine replay
		// divergence that a later panic must not mask. A recovered root-goroutine
		// panic with panicStep < 0 has no runtime step and remains excused.
		if out.tr.aborted {
			excused := out.panic != "" &&
				(out.tr.panicStep < 0 || out.tr.abortStep < 0 || out.tr.abortStep >= out.tr.panicStep)
			if !excused {
				panic(prefixDivergenceMessageForRun(originForeign, out.tr.foreignSched))
			}
		}
	}()
	p := cfg.params
	runLocked(seed, kindScheduled, 0, 0, p.hostname, p.pid, p.numcpu, p.pidmax, p.memLimit, p.latencyNs, p.jitterNs, p.bandwidth, p.loss, p.duplicate, p.reorder, p.sendBuf, p.retransNs, prefix, false, func() {
		defer func() {
			if v := recover(); v != nil && out.panic == "" {
				if pv, ok := dstExplorePanicFP(); ok {
					out.panic = panicString(pv)
				} else {
					out.panic = panicString(v)
				}
			}
		}()
		runErr = sut()
	})
	return out
}

func prefixDivergenceMessage(foreign bool) string {
	if foreign {
		return "testing/simulation: incomplete exploration: foreign work occupied a simulation-idle time-advance window; schedule prefix diverged on replay — DST-L2-2"
	}
	return "testing/simulation: internal error: schedule prefix diverged on replay (a goroutine in the prefix was not enabled at its decision) — DST-L2-2 violation"
}

func prefixDivergenceMessageForRun(originForeign, replayForeign bool) string {
	return prefixDivergenceMessage(originForeign || replayForeign)
}

func copyExploreTrace(stepBudget bool) (tr exploreTrace) {
	traceOverflow := dstTraceOverflowFP()
	enabOverflow := dstTraceEnabOverflowFP()
	// MaxSteps owns only the decision-count limit: an enabled-set fan-out
	// capacity overflow sets Overflow rather than BudgetHit so internal
	// fan-out truncation is reported distinctly from caller MaxSteps.
	tr.budgetHit = stepBudget && traceOverflow && !enabOverflow
	tr.traceTruncated = traceOverflow
	tr.syncEventOverflow = dstSyncEventOverflowFP()
	tr.overflow = (traceOverflow && !tr.budgetHit) || dstEdgeOverflowFP() || tr.syncEventOverflow
	tr.aborted = dstScheduleAbortedFP()
	tr.abortStep = dstScheduleAbortStepFP()
	tr.panicStep = dstExplorePanicStepFP()
	if tr.aborted {
		// The prefix named a goroutine that was not enabled at its decision,
		// indicating replay divergence from the run that produced the prefix.
		// runOnceResultLocked panics on unexcused aborts after copying tr.
	}
	tr.overflow = tr.overflow || dstAccLogOverflowFP()
	tr.foreignSched = dstSchedForeignSeenFP()
	n := dstTraceLenFP()
	tr.procs = make([]uint64, n)
	tr.enabled = make([][]uint64, n)
	for i := 0; i < n; i++ {
		tr.procs[i] = dstTraceChosenFP(i)
		tr.enabled[i] = append([]uint64(nil), dstTraceEnabledFP(i)...) // copy: aliases runtime buffer
	}
	a := dstAccLogLenFP()
	tr.accSeq = make([]uint64, a)
	tr.accAddr = make([]uintptr, a)
	tr.accSize = make([]uintptr, a)
	tr.accPC = make([]uintptr, a)
	tr.accCount = make([]uint64, a)
	tr.accWrite = make([]bool, a)
	tr.accStep = make([]int, a)
	for i := 0; i < a; i++ {
		tr.accSeq[i], tr.accAddr[i], tr.accSize[i], tr.accPC[i], tr.accCount[i], tr.accWrite[i], tr.accStep[i] = dstAccLogAtFP(i)
	}
	m := dstEdgeLenFP()
	tr.edgeFrom = make([]uint64, m)
	tr.edgeTo = make([]uint64, m)
	tr.edgeStep = make([]int, m)
	tr.edgeAcc = make([]int, m)
	tr.edgeOrder = make([]int, m)
	for i := 0; i < m; i++ {
		tr.edgeFrom[i], tr.edgeTo[i], tr.edgeStep[i], tr.edgeAcc[i] = dstEdgeAtFP(i)
		tr.edgeOrder[i] = dstEdgeOrderFP(i)
	}
	s := dstSyncEventLenFP()
	tr.syncKind = make([]uint8, s)
	tr.syncID = make([]uintptr, s)
	tr.syncAux = make([]uintptr, s)
	tr.syncSeq = make([]uint64, s)
	tr.syncStep = make([]int, s)
	tr.syncAcc = make([]int, s)
	tr.syncOrd = make([]int, s)
	for i := 0; i < s; i++ {
		tr.syncKind[i], tr.syncID[i], tr.syncAux[i], tr.syncSeq[i], tr.syncStep[i], tr.syncAcc[i], tr.syncOrd[i] = dstSyncEventAtFP(i)
	}
	return
}

// exhaustiveExplore enumerates every distinct interleaving by DFS over the
// scheduling-decision tree: each run reveals its decisions, and every not-taken
// enabled goroutine at every free decision is queued as a child prefix.
func exhaustiveExplore(seed uint64, sut func() error, cfg exploreConfig) ExploreResult {
	forces := map[accessForce]bool{}
	var carriedRace []Failure
	totalSchedules := 0
	foreignSeen := false
	unattributedRaces := 0
	var passPeaks ExploreFootprint
	for {
		passCfg, ok := explorePassConfig(cfg, totalSchedules)
		if !ok {
			return exploreBudgetResult(totalSchedules, carriedRace, foreignSeen, unattributedRaces, passPeaks)
		}
		res, grew := exhaustiveExplorePass(seed, sut, forces, passCfg)
		mergeExplorePass(&res, &totalSchedules, &foreignSeen, &unattributedRaces, &passPeaks)
		// Churn is cross-pass state: coverage in the FINAL pass is built on
		// forces promoted (and race failures carried) from earlier passes, so
		// churn during any pass taints the whole result even if the foreign
		// goroutine exited before the last pass.
		if foreignSeen {
			res.Exhausted = false
		}
		if !grew {
			if len(carriedRace) != 0 {
				res.Failures = append(carriedRace, res.Failures...)
			}
			return res
		}
		if cfg.maxSchedules > 0 && totalSchedules >= cfg.maxSchedules {
			res.BudgetHit = true
			res.Exhausted = false
			if len(carriedRace) != 0 {
				res.Failures = append(carriedRace, res.Failures...)
			}
			return res
		}
		// Assertion failures from an obsolete force set are not replayable under the next
		// pass. Race failures are process-global TSan reports and may be deduped before the
		// converged pass, so keep the first observing replay token.
		for _, f := range res.Failures {
			if f.Race {
				carriedRace = append(carriedRace, f)
			}
		}
	}
}

func mergeExplorePass(res *ExploreResult, totalSchedules *int, foreignSeen *bool, unattributedRaces *int, fp *ExploreFootprint) {
	*totalSchedules += res.Schedules
	res.Schedules = *totalSchedules
	*foreignSeen = *foreignSeen || res.ForeignSched
	res.ForeignSched = *foreignSeen
	*unattributedRaces += res.UnattributedRaces
	res.UnattributedRaces = *unattributedRaces
	fp.foldPeaks(res.Footprint)
	res.Footprint = *fp
}

func exploreBudgetResult(schedules int, failures []Failure, foreign bool, unattributedRaces int, fp ExploreFootprint) ExploreResult {
	return ExploreResult{Schedules: schedules, Failures: failures, BudgetHit: true, ForeignSched: foreign, UnattributedRaces: unattributedRaces, Footprint: fp}
}

// checkReplayPrefix verifies prefix replay determinism across the replayed
// decisions: each frame's recorded decision and enabled set must match tr over
// the decisions that actually executed before any panic truncation.
func checkReplayPrefix(stack []*dporFrame, tr exploreTrace) {
	n := len(stack)
	if len(tr.procs) < n {
		n = len(tr.procs)
	}
	for d := 0; d < n; d++ {
		if tr.procs[d] != stack[d].proc || !equalSeqSets(tr.enabled[d], stack[d].enabled) {
			panic("testing/simulation: internal error: replay diverged from the recorded prefix " +
				"(decision or enabled set changed at a followed step) — DST-L2-2 violation (nondeterministic SUT?)")
		}
	}
}

// checkReplayEnabled verifies prefix replay determinism when parent enabled
// sets are carried explicitly in queued exploration passes: every followed
// decision and enabled set up through the forced branch must match parentEnabled.
func checkReplayEnabled(prefix []uint64, parentEnabled [][]uint64, tr exploreTrace) {
	n := len(parentEnabled)
	if len(tr.procs) < n {
		n = len(tr.procs)
	}
	for d := 0; d < n; d++ {
		if (d < len(prefix) && tr.procs[d] != prefix[d]) || !equalSeqSets(tr.enabled[d], parentEnabled[d]) {
			panic("testing/simulation: internal error: replay diverged from the recorded prefix " +
				"(decision or enabled set changed at a followed step) — DST-L2-2 violation (nondeterministic SUT?)")
		}
	}
}

func equalSeqSets(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func explorePassConfig(cfg exploreConfig, schedules int) (exploreConfig, bool) {
	if cfg.maxSchedules <= 0 {
		return cfg, true
	}
	remaining := cfg.maxSchedules - schedules
	if remaining <= 0 {
		return cfg, false
	}
	cfg.maxSchedules = remaining
	return cfg, true
}

func exhaustiveExplorePass(seed uint64, sut func() error, forces map[accessForce]bool, cfg exploreConfig) (ExploreResult, bool) {
	var res ExploreResult
	visited := map[string]bool{}
	// Each queued prefix carries the parent trace's enabled sets over its
	// length so replay cross-checks catch any SUT divergence that happens to
	// leave the chosen sequence ids enabled.
	type queued struct {
		prefix        []uint64
		parentEnabled [][]uint64
		originForeign bool
	}
	stack := []queued{{}}
	for len(stack) > 0 {
		if cfg.maxSchedules > 0 && res.Schedules >= cfg.maxSchedules {
			res.BudgetHit = true
			break
		}
		q := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if k := encodePrefix(q.prefix); visited[k] {
			continue
		} else {
			visited[k] = true
		}
		prefix := q.prefix
		r := runOnceResultLocked(seed, prefix, forces, sut, cfg, q.originForeign)
		tr := r.tr
		checkReplayEnabled(prefix, q.parentEnabled, tr)
		res.Schedules++
		res.Footprint.fold(&tr)
		if tr.budgetHit {
			res.BudgetHit = true
		}
		if tr.overflow {
			res.Overflow = true
		}
		if tr.foreignSched {
			res.ForeignSched = true
		}
		appendRunFailures(&res, prefix, forces, r, cfg.opts)
		if tr.traceTruncated {
			// The decision trace stopped recording at MaxSteps or fan-out
			// capacity, so later decisions are unrecorded and coverage is
			// already marked incomplete. Skip child expansion past truncation.
			continue
		}
		if promoteAccessForces(tr, forces) {
			return res, true
		}
		for i := len(prefix); i < len(tr.procs); i++ {
			for _, g := range tr.enabled[i] {
				if g == tr.procs[i] {
					continue
				}
				child := make([]uint64, i+1)
				copy(child, tr.procs[:i])
				child[i] = g
				stack = append(stack, queued{child, tr.enabled[:i+1], tr.foreignSched})
			}
		}
	}
	res.Exhausted = !res.Overflow && !res.BudgetHit && !res.ForeignSched
	return res, false
}

func appendRunFailures(res *ExploreResult, prefix []uint64, forces map[accessForce]bool, r runResult, opts Options) {
	start := len(res.Failures)
	defer func() {
		if len(res.Failures) == start {
			return
		}
		diag := formatRunDiagnosticsBody()
		for i := start; i < len(res.Failures); i++ {
			// Stamp foreign-goroutine churn onto Failure.ForeignSched when
			// foreign work ran during the failing schedule.
			if r.tr.foreignSched {
				res.Failures[i].ForeignSched = true
			}
			res.Failures[i].diagnostics = diag
		}
	}()
	if r.err != nil {
		res.Failures = append(res.Failures, newFailure(prefix, errString(r.err), false, "", "", forces, opts))
	}
	if r.tr.foreignSched {
		res.UnattributedRaces += r.raceCount
	} else {
		for i := 0; i < r.raceCount; i++ {
			res.Failures = append(res.Failures, newFailure(prefix, "", true, "", "", forces, opts))
		}
	}
	if r.panic != "" {
		res.Failures = append(res.Failures, newFailure(prefix, "", false, r.panic, "", forces, opts))
	}
	if r.deadlock != "" {
		res.Failures = append(res.Failures, newFailure(prefix, "", false, "", r.deadlock, forces, opts))
	}
}

func accessHasPriorConflictingInInterval(tr exploreTrace, conflicting []bool, k int) bool {
	for i := k - 1; i >= 0 && tr.accStep[i] == tr.accStep[k]; i-- {
		if tr.accSeq[i] == tr.accSeq[k] && conflicting[i] {
			return true
		}
	}
	return false
}

func accessNeedsReplayBoundary(tr exploreTrace, conflicting []bool, k int) bool {
	return tr.accStep[k] == 0 || accessHasPriorConflictingInInterval(tr, conflicting, k)
}

func accessSize(tr exploreTrace, k int) uintptr {
	if k < len(tr.accSize) && tr.accSize[k] != 0 {
		return tr.accSize[k]
	}
	return 1
}

func accessRangeEnd(addr, size uintptr) uintptr {
	if size == 0 {
		size = 1
	}
	end := addr + size
	if end < addr {
		return ^uintptr(0)
	}
	return end
}

func accessOverlap(addr, size, otherAddr, otherSize uintptr) bool {
	if addr == 0 || otherAddr == 0 {
		return false
	}
	end := accessRangeEnd(addr, size)
	otherEnd := accessRangeEnd(otherAddr, otherSize)
	return addr < otherEnd && otherAddr < end
}

func accessConflict(tr exploreTrace, i, j int) bool {
	return accessOverlap(tr.accAddr[i], accessSize(tr, i), tr.accAddr[j], accessSize(tr, j)) &&
		(tr.accWrite[i] || tr.accWrite[j]) && tr.accSeq[i] != tr.accSeq[j]
}

// promoteAccessForces closes the gap a live prior-conflict filter cannot see: a
// filtered access that was safe with respect to prior accesses may later prove to need
// a boundary inside its inline interval. When the completed trace demonstrates that,
// promote the exact hook call to a forced yield and restart the exploration pass.
func promoteAccessForces(tr exploreTrace, forces map[accessForce]bool) bool {
	if tr.overflow || tr.budgetHit {
		return false
	}
	clk, pidx := dporClocks(tr)
	conflicting := make([]bool, len(tr.accSeq))
	forEachConcurrentConflictingPair(tr, clk, pidx, func(i, j int) {
		conflicting[i] = true
		conflicting[j] = true
	})
	grew := false
	for k := range tr.accSeq {
		if tr.accCount[k] == 0 || !conflicting[k] || !accessNeedsReplayBoundary(tr, conflicting, k) {
			continue
		}
		f := accessForce{seq: tr.accSeq[k], count: tr.accCount[k], pc: tr.accPC[k]}
		if !forces[f] {
			forces[f] = true
			grew = true
		}
	}
	return grew
}

// dporTrans is one access's sleep-set pruning identity, holding its run-local
// byte interval (addr == 0 means no conflict identity) and write flag.
type dporTrans struct {
	addr  uintptr
	size  uintptr
	write bool
}

// indepTrans reports the conservative independence relation used for sleep-set
// pruning across stateless re-executions. Because heap addresses can shift
// across sibling runs after explorer allocations, any nonzero access involving
// a write is treated as dependent on every other nonzero access, while
// read-read pairs and addr == 0 transitions commute.
func indepTrans(a, b dporTrans) bool {
	return a.addr == 0 || b.addr == 0 || !(a.write || b.write)
}

// indepSets reports whether two interval access sets commute with zero
// pairwise conflicts. Under shared-address filtering one decision interval can
// contain several single-owner accesses before the conflicting access that
// yielded. Waking a sleeper on any possible pair conflict is conservative: it
// can wake extra sleepers without ever dropping a Mazurkiewicz equivalence
// class.
func indepSets(a, b []dporTrans) bool {
	for _, x := range a {
		for _, y := range b {
			if !indepTrans(x, y) {
				return false
			}
		}
	}
	return true
}

// dporFrame represents one decision on the DPOR DFS stack. Its transition is
// the set of access-log entries with accStep == decisionIndex + 1 performed by
// proc during that interval.
type dporFrame struct {
	proc          uint64                 // goroutine currently chosen at this decision
	enabled       []uint64               // enabled goroutines in deterministic order
	backtrack     map[uint64]bool        // source-set goroutines to explore here
	done          map[uint64]bool        // goroutines already explored here
	doneTrans     map[uint64][]dporTrans // explored goroutines' interval access sets
	sleep         map[uint64][]dporTrans // asleep goroutines whose exploration is redundant here
	originForeign bool                   // introducing trace observed foreign goroutine scheduling
}

// dporExplore implements iterative stateless source-DPOR with sleep sets
// (Abdulla et al., POPL 2014), exploring at most one interleaving per
// Mazurkiewicz equivalence class. Two transitions are dependent iff different
// goroutines touch overlapping nonzero byte intervals or the same
// synchronization object identity with at least one write. Each run
// re-executes from the start following the stack's chosen prefix.
//
// Two cooperating mechanisms prune redundant schedules:
//
//   - Sleep sets: each child frame inherits its parent's asleep and
//     already-explored goroutines filtered by independence (indepSets) against
//     the parent's chosen interval. Independent goroutines stay asleep and are
//     skipped, while dependent ones wake.
//
//   - Source sets (weak-initial backtracking): when a run reveals a concurrent
//     dependent pair (e_i, e_j) with i < j, adding e_j's goroutine directly to
//     backtrack(i) could fail if that goroutine is asleep at i. Source-DPOR
//     instead adds a weak-initial of the race witness via addSourceBacktrack:
//     a goroutine enabled at decision i that can run first and lead to e_j
//     before e_i without being sleep-blocked.
//
// Sleep independence is coarser than per-run conflict detection because raw
// heap addresses can vary across re-executions, whereas per-run race detection
// uses exact byte intervals and happens-before vector clocks (dporConcurrent).
// Transitions with addr == 0 such as goroutine spawn, WaitGroup wakeups, and
// gcDrain carry no direct conflict identity and commute with other transitions.
//
// Under -race auto-instrumentation, filtered intervals and replay-promoted
// accesses can narrow minimal source sets around goroutine creation prefixes,
// so race-enabled DPOR uses conservative all-enabled backtracking at conflict
// anchors in shallowest-anchor-first order with sleep sets disabled, while
// non-race sweeps run full source-DPOR with sleep sets.
func dporExplore(seed uint64, sut func() error, cfg exploreConfig) ExploreResult {
	// Check dependency visibility in builds without -tags dst -race:
	//  1. If zero memory or sync dependency events fired across a schedule tree
	//     containing at least one multi-goroutine decision, DPOR had no
	//     visibility into concurrent operations and marks Uninstrumented.
	//     Purely sequential SUTs with no multi-candidate choices remain
	//     exhausted.
	//  2. If a simulation goroutine parked on a sync.Mutex or sync.RWMutex
	//     without manual dstSyncAcquire announcements, mutex ordering edges
	//     emitted only under -tags dst -race were invisible, so DPOR marks
	//     Uninstrumented and downgrades Exhausted.
	accessEventsAtStart := dstLevel2EventsFP()
	choicesAtStart := dstMultiChoicePointsFP()
	blindAtStart := dstSyncBlindBlocksFP()
	announcesAtStart := dstSyncAnnouncesFP()
	res := dporExploreRun(seed, sut, cfg)
	if !dstRaceEnabledFP() {
		zeroEvents := dstLevel2EventsFP() == accessEventsAtStart &&
			dstMultiChoicePointsFP() != choicesAtStart
		// Mark mutex-blind only when no manual dstSyncAcquire announcements ran.
		mutexBlind := dstSyncBlindBlocksFP() != blindAtStart &&
			dstSyncAnnouncesFP() == announcesAtStart
		if zeroEvents || mutexBlind {
			res.Uninstrumented = true
			res.Exhausted = false
		}
	}
	return res
}

func dporExploreRun(seed uint64, sut func() error, cfg exploreConfig) ExploreResult {
	forces := map[accessForce]bool{}
	var carriedRace []Failure
	totalSchedules := 0
	foreignSeen := false
	unattributedRaces := 0
	var passPeaks ExploreFootprint
	for {
		passCfg, ok := explorePassConfig(cfg, totalSchedules)
		if !ok {
			return exploreBudgetResult(totalSchedules, carriedRace, foreignSeen, unattributedRaces, passPeaks)
		}
		res, grew := dporExplorePass(seed, sut, forces, passCfg)
		mergeExplorePass(&res, &totalSchedules, &foreignSeen, &unattributedRaces, &passPeaks)
		// See exhaustiveExplore: churn in any pass taints the whole result.
		if foreignSeen {
			res.Exhausted = false
		}
		if !grew {
			if len(carriedRace) != 0 {
				res.Failures = append(carriedRace, res.Failures...)
			}
			return res
		}
		if cfg.maxSchedules > 0 && totalSchedules >= cfg.maxSchedules {
			res.BudgetHit = true
			res.Exhausted = false
			if len(carriedRace) != 0 {
				res.Failures = append(carriedRace, res.Failures...)
			}
			return res
		}
		// Assertion failures from an obsolete force set are not replayable under the next
		// pass. Race failures are process-global TSan reports and may be deduped before the
		// converged pass, so keep the first observing replay token.
		for _, f := range res.Failures {
			if f.Race {
				carriedRace = append(carriedRace, f)
			}
		}
	}
}

func dporExplorePass(seed uint64, sut func() error, forces map[accessForce]bool, cfg exploreConfig) (ExploreResult, bool) {
	if dstRaceEnabledFP() {
		// Under -race, conservative all-enabled backtracking disables sleep
		// sets, so exploration order can prioritize shallowest conflict anchors
		// first rather than deepest-first DFS. Under a finite MaxSchedules
		// budget, shallowest-anchor-first reaches single- and few-reversal
		// equivalence classes early instead of spending the entire budget in
		// one deep reversal tail, while covering the same space unbudgeted.
		return dporExploreQueuedPass(seed, sut, forces, cfg)
	}
	// Non-race builds run sleep-set source-DPOR DFS, verified equivalent to
	// Exhaustive by the exploration test sweep.
	const raceEnabled = false
	const useSleep = true
	var res ExploreResult
	var stack []*dporFrame
	for {
		if cfg.maxSchedules > 0 && res.Schedules >= cfg.maxSchedules {
			res.BudgetHit = true
			break
		}
		prefix := make([]uint64, len(stack))
		for i, fr := range stack {
			prefix[i] = fr.proc
		}
		originForeign := false
		for _, fr := range stack {
			originForeign = originForeign || fr.originForeign
		}
		r := runOnceResultLocked(seed, prefix, forces, sut, cfg, originForeign)
		tr := r.tr
		res.Schedules++
		res.Footprint.fold(&tr)
		if tr.budgetHit {
			res.BudgetHit = true
		}
		if tr.overflow {
			res.Overflow = true
		}
		if tr.foreignSched {
			res.ForeignSched = true
		}
		appendRunFailures(&res, prefix, forces, r, cfg.opts)
		if promoteAccessForces(tr, forces) {
			return res, true
		}
		// runOnceResultLocked panics when a replayed prefix names a goroutine
		// that is no longer enabled. Cross-checking against stack frames also
		// catches divergences where the SUT behaved differently while leaving
		// the chosen sequence ids enabled.
		checkReplayPrefix(stack, tr)
		n := len(tr.procs)
		// Collect each decision d's interval access set from entries with
		// accStep == d+1 performed by procs[d]. Under shared-address filtering
		// an interval can hold several single-owner accesses plus the yielding
		// access.
		intervalSet := make([][]dporTrans, n)
		for k := range tr.accSeq {
			if d := tr.accStep[k] - 1; d >= 0 && d < n {
				intervalSet[d] = append(intervalSet[d], dporTrans{addr: tr.accAddr[k], size: accessSize(tr, k), write: tr.accWrite[k]})
			}
		}
		// Extend the stack with newly revealed decisions, propagating each
		// parent frame's asleep and already-explored goroutines filtered by
		// indepSets against the parent's chosen interval. When traceTruncated
		// is set, do not extend new frames past the recorded stack, while
		// continuing to drain pending backtracks on existing earlier frames.
		if tr.traceTruncated {
			n = len(stack)
		}
		for d := len(stack); d < n; d++ {
			sleep := map[uint64][]dporTrans{}
			if useSleep && d > 0 {
				par := stack[d-1]
				pt := intervalSet[d-1]
				for q, qt := range par.sleep {
					if indepSets(qt, pt) {
						sleep[q] = qt
					}
				}
				for q, qt := range par.doneTrans {
					if indepSets(qt, pt) {
						sleep[q] = qt
					}
				}
			}
			stack = append(stack, &dporFrame{
				proc:          tr.procs[d],
				enabled:       tr.enabled[d],
				backtrack:     map[uint64]bool{tr.procs[d]: true},
				done:          map[uint64]bool{},
				doneTrans:     map[uint64][]dporTrans{},
				sleep:         sleep,
				originForeign: tr.foreignSched,
			})
		}
		// Source-set race analysis over the access log: for every concurrent
		// dependent pair (i, j) with i < j, add a weak-initial of the race
		// witness to the backtrack set at decision accStep[i]-1 so running it
		// reaches j before i. Reorderability uses sync happens-before
		// (dporClocks), while weak-initial calculation uses trace
		// happens-before (dporTraceClocks) so conflicting accesses are ordered
		// and independent accesses never become spurious weak-initials.
		clk, pidx := dporClocks(tr)
		traceClk, tracePidx := dporTraceClocks(tr)
		forEachConcurrentConflictingPair(tr, clk, pidx, func(i, j int) {
			// Guard d < len(stack) because truncated traces do not extend the stack.
			if d := tr.accStep[i] - 1; d >= 0 && d < n && d < len(stack) {
				if raceEnabled || tr.syncEventOverflow {
					// Fall back to all-enabled backtracking when sync-event
					// overflow leaves weak-initial ordering incomplete,
					// preserving soundness while reporting Exhausted == false.
					for _, g := range tr.enabled[d] {
						stack[d].backtrack[g] = true
					}
				} else {
					addSourceBacktrack(stack[d], tr.enabled[d], tr, traceClk, tracePidx, i, j)
				}
			}
		})
		// Backtrack to the deepest decision with an unexplored non-asleep
		// backtrack candidate in deterministic enabled order, popping finished
		// frames and recording each completed choice's interval access set in
		// doneTrans for sibling sleep-set propagation.
		picked := false
		for len(stack) > 0 {
			d := len(stack) - 1
			top := stack[d]
			top.done[top.proc] = true
			if d >= len(intervalSet) {
				// A replayed prefix shorter than already-explored stack frames
				// indicates SUT nondeterminism or replay state corruption.
				panic("testing/simulation: internal error: DPOR stack deeper than the replayed trace — DST-L2-2 violation (nondeterministic SUT?)")
			}
			top.doneTrans[top.proc] = intervalSet[d]
			for _, g := range top.enabled {
				if top.backtrack[g] && !top.done[g] {
					if _, asleep := top.sleep[g]; useSleep && asleep {
						continue
					}
					dporSelectBacktrack(top, g, tr.foreignSched)
					picked = true
					break
				}
			}
			if picked {
				break
			}
			stack = stack[:len(stack)-1]
		}
		if !picked {
			break
		}
	}
	res.Exhausted = !res.Overflow && !res.BudgetHit && !res.ForeignSched
	return res, false
}

func dporSelectBacktrack(frame *dporFrame, proc uint64, originForeign bool) {
	frame.proc = proc
	frame.originForeign = originForeign
}

// dporExploreQueuedPass implements the race-enabled DPOR walk: at every
// concurrent conflicting pair's anchor decision, every non-chosen enabled
// goroutine is queued as a child prefix and explored shallowest-anchor-first
// with prefix deduplication. Unbudgeted, this covers the same conflict-anchored
// all-enabled expansion as DFS while harvesting recorded anchors from truncated
// traces. Under a finite MaxSchedules budget, shallow anchors run first so
// single- and few-reversal bugs surface before deep outcome-equivalent tails.
// Sleep sets are not used on the race-instrumented path.
func dporExploreQueuedPass(seed uint64, sut func() error, forces map[accessForce]bool, cfg exploreConfig) (ExploreResult, bool) {
	var res ExploreResult
	type queued struct {
		prefix        []uint64
		parentEnabled [][]uint64
		originForeign bool
	}
	// seen deduplicates prefixes so re-derived conflict anchors never run twice.
	seen := map[string]bool{}
	var buckets [][]queued // buckets[d] holds pending children flipping at decision d
	push := func(d int, q queued) {
		k := encodePrefix(q.prefix)
		if seen[k] {
			return
		}
		seen[k] = true
		for len(buckets) <= d {
			buckets = append(buckets, nil)
		}
		buckets[d] = append(buckets[d], q)
	}
	push(0, queued{})
	for {
		var q queued
		found := false
		for d := 0; d < len(buckets); d++ {
			if len(buckets[d]) > 0 {
				q = buckets[d][0]
				buckets[d] = buckets[d][1:]
				found = true
				break
			}
		}
		if !found {
			break
		}
		if cfg.maxSchedules > 0 && res.Schedules >= cfg.maxSchedules {
			res.BudgetHit = true
			break
		}
		r := runOnceResultLocked(seed, q.prefix, forces, sut, cfg, q.originForeign)
		tr := r.tr
		// Cross-check followed decisions and enabled sets against parentEnabled.
		checkReplayEnabled(q.prefix, q.parentEnabled, tr)
		res.Schedules++
		res.Footprint.fold(&tr)
		if tr.budgetHit {
			res.BudgetHit = true
		}
		if tr.overflow {
			res.Overflow = true
		}
		if tr.foreignSched {
			res.ForeignSched = true
		}
		appendRunFailures(&res, q.prefix, forces, r, cfg.opts)
		if promoteAccessForces(tr, forces) {
			return res, true
		}
		// Harvest conflict anchors across the recorded prefix even when
		// traceTruncated is set, while BudgetHit or Overflow already keeps
		// Exhausted == false.
		clk, pidx := dporClocks(tr)
		n := len(tr.procs)
		forEachConcurrentConflictingPair(tr, clk, pidx, func(i, j int) {
			d := tr.accStep[i] - 1
			if d < 0 || d >= n {
				return
			}
			for _, g := range tr.enabled[d] {
				if g == tr.procs[d] {
					continue
				}
				child := make([]uint64, d+1)
				copy(child, tr.procs[:d])
				child[d] = g
				push(d, queued{child, tr.enabled[:d+1], tr.foreignSched})
			}
		})
	}
	res.Exhausted = !res.Overflow && !res.BudgetHit && !res.ForeignSched
	return res, false
}

// dporHB reports whether access-log entry a happens-before entry b under clk:
// b's vector clock has observed a's goroutine at or past a's tick.
func dporHB(clk [][]uint32, pidx map[uint64]int, tr exploreTrace, a, b int) bool {
	pa := pidx[tr.accSeq[a]]
	return clk[b][pa] >= clk[a][pa]
}

// addSourceBacktrack adds a weak-initial of the race witness for the concurrent
// dependent access-log pair (i, j) with i < j to fr.backtrack at decision
// accStep[i]-1 so the reversed ordering survives sleep-set pruning.
//
// The witness comprises log entries after i up through j that e_i does not
// trace-happen-before, always including j. A goroutine p is a weak-initial of
// the witness iff its first witness entry has no earlier witness entry
// happening-before it, meaning p can run first at the anchor decision and lead
// toward e_j before e_i without being sleep-blocked.
//
// If fr.backtrack already contains an enabled weak-initial, source-set
// minimality adds nothing. When no weak-initial is enabled at the decision,
// every path to e_j is blocked behind an access that trace-happens-after e_i,
// so the reversed ordering is unreachable from this state and no backtrack is
// added.
func addSourceBacktrack(fr *dporFrame, enabled []uint64, tr exploreTrace, clk [][]uint32, pidx map[uint64]int, i, j int) {
	// Witness entries: k in (i, j], with k == j or e_i not happening-before e_k.
	var witness []int
	for k := i + 1; k <= j; k++ {
		if k == j || !dporHB(clk, pidx, tr, i, k) {
			witness = append(witness, k)
		}
	}
	// Weak-initials: goroutines whose first witness entry has no earlier
	// witness entry happening-before it.
	wi := map[uint64]bool{}
	seenProc := map[uint64]bool{}
	for idx, k := range witness {
		p := tr.accSeq[k]
		if seenProc[p] {
			continue
		}
		seenProc[p] = true
		minimal := true
		for _, m := range witness[:idx] {
			if dporHB(clk, pidx, tr, m, k) {
				minimal = false
				break
			}
		}
		if minimal {
			wi[p] = true
		}
	}
	// If an enabled weak-initial is already in backtrack, this reversal is covered.
	for _, g := range enabled {
		if wi[g] && fr.backtrack[g] {
			return
		}
	}
	// Add the lowest-dstSeq enabled weak-initial.
	have, best := false, uint64(0)
	for _, g := range enabled {
		if wi[g] && (!have || g < best) {
			have, best = true, g
		}
	}
	if have {
		fr.backtrack[best] = true
		return
	}
	// No weak-initial is enabled, so the reversed order is unreachable from
	// this state and needs no backtrack entry.
}

const (
	hbEventReady = iota + 1
	hbEventSyncRelease
	hbEventSyncAcquire
)

const (
	syncEventRelease = 1
	syncEventAcquire = 2
)

type hbEvent struct {
	kind      uint8
	order     int
	step, acc int
	from, to  uint64
	seq       uint64
	obj       syncObjectKey
}

type syncObjectKey struct {
	id  uintptr
	aux uintptr
}

func edgeOrderAt(tr exploreTrace, i int) int {
	if i < len(tr.edgeOrder) {
		return tr.edgeOrder[i]
	}
	return i
}

func syncOrderAt(tr exploreTrace, i int) int {
	if i < len(tr.syncOrd) {
		return tr.syncOrd[i]
	}
	return len(tr.edgeFrom) + i
}

func syncObjectAt(tr exploreTrace, i int) syncObjectKey {
	obj := syncObjectKey{id: tr.syncID[i]}
	if i < len(tr.syncAux) {
		obj.aux = tr.syncAux[i]
	}
	return obj
}

func orderedHBEvents(tr exploreTrace) []hbEvent {
	out := make([]hbEvent, 0, len(tr.edgeFrom)+len(tr.syncKind))
	e, s := 0, 0
	for e < len(tr.edgeFrom) || s < len(tr.syncKind) {
		if s >= len(tr.syncKind) || (e < len(tr.edgeFrom) && edgeOrderAt(tr, e) <= syncOrderAt(tr, s)) {
			out = append(out, hbEvent{kind: hbEventReady, order: edgeOrderAt(tr, e), step: tr.edgeStep[e], acc: tr.edgeAcc[e], from: tr.edgeFrom[e], to: tr.edgeTo[e]})
			e++
			continue
		}
		kind := uint8(hbEventSyncAcquire)
		if tr.syncKind[s] == syncEventRelease {
			kind = hbEventSyncRelease
		}
		out = append(out, hbEvent{kind: kind, order: syncOrderAt(tr, s), step: tr.syncStep[s], acc: tr.syncAcc[s], seq: tr.syncSeq[s], obj: syncObjectAt(tr, s)})
		s++
	}
	return out
}

func maxHBStep(tr exploreTrace) int {
	maxStep := 0
	for _, s := range tr.accStep {
		if s > maxStep {
			maxStep = s
		}
	}
	for _, s := range tr.edgeStep {
		if s > maxStep {
			maxStep = s
		}
	}
	for _, s := range tr.syncStep {
		if s > maxStep {
			maxStep = s
		}
	}
	return maxStep
}

// dporClocks computes a sync happens-before vector clock per access-log entry
// from program order, goready/create edges, and sync release/acquire events so
// dporConcurrent can test causal ordering. clk[k] snapshots access k's
// goroutine clock right after k's program-order tick, and pidx maps dstSeq to
// vector-clock positions.
//
// Entries are processed in execution order grouped by non-decreasing accStep:
// within step s, each HB event's recorded access-log length places it before
// the first access at or past that length so wake edges do not order later
// same-step parent accesses before the readied goroutine. Steps with zero
// accesses still apply their HB events, and step 0 accesses are included so
// promoteAccessForces sees conflicts before decision 0.
func dporClocks(tr exploreTrace) (clk [][]uint32, pidx map[uint64]int) {
	pidx = make(map[uint64]int)
	addProc := func(p uint64) {
		if _, ok := pidx[p]; !ok {
			pidx[p] = len(pidx)
		}
	}
	for _, p := range tr.accSeq {
		addProc(p)
	}
	for i := range tr.edgeFrom {
		addProc(tr.edgeFrom[i])
		addProc(tr.edgeTo[i])
	}
	for _, p := range tr.syncSeq {
		addProc(p)
	}
	P := len(pidx)
	cur := make([][]uint32, P)
	for i := range cur {
		cur[i] = make([]uint32, P)
	}
	mergeInto := func(dst, src []uint32) {
		for k := 0; k < P; k++ {
			if src[k] > dst[k] {
				dst[k] = src[k]
			}
		}
	}
	events := orderedHBEvents(tr)
	eventIdx := 0
	objClk := map[syncObjectKey][]uint32{}
	objectClock := func(obj syncObjectKey) []uint32 {
		clk := objClk[obj]
		if clk == nil {
			clk = make([]uint32, P)
			objClk[obj] = clk
		}
		return clk
	}
	applyEvents := func(step, accLimit int) {
		for eventIdx < len(events) && (events[eventIdx].step < step || events[eventIdx].step == step && events[eventIdx].acc <= accLimit) {
			ev := events[eventIdx]
			switch ev.kind {
			case hbEventReady:
				mergeInto(cur[pidx[ev.to]], cur[pidx[ev.from]])
			case hbEventSyncRelease:
				mergeInto(objectClock(ev.obj), cur[pidx[ev.seq]])
			case hbEventSyncAcquire:
				mergeInto(cur[pidx[ev.seq]], objectClock(ev.obj))
			}
			eventIdx++
		}
	}
	maxStep := maxHBStep(tr)
	nLog := len(tr.accSeq)
	clk = make([][]uint32, nLog)
	li := 0
	for s := 0; s <= maxStep; s++ {
		applyEvents(s, li)
		for li < nLog && tr.accStep[li] == s {
			applyEvents(s, li)
			pi := pidx[tr.accSeq[li]]
			cur[pi][pi]++
			clk[li] = append([]uint32(nil), cur[pi]...)
			li++
			applyEvents(s, li)
		}
		applyEvents(s, li)
	}
	return clk, pidx
}

// dporTraceClocks computes trace happens-before vector clocks over access-log
// entries, forming the Mazurkiewicz partial order from program order, sync HB
// events, and conflict edges in trace order. Unlike dporClocks, it also orders
// every pair of conflicting accesses touching overlapping nonzero byte
// intervals with at least one write by log order because the later access
// causally depends on the earlier one in this execution. Source-DPOR
// weak-initial calculation uses this relation so independent accesses never
// become spurious weak-initials, while dporConcurrent uses dporClocks to test
// sync reorderability.
func dporTraceClocks(tr exploreTrace) (clk [][]uint32, pidx map[uint64]int) {
	pidx = make(map[uint64]int)
	addProc := func(p uint64) {
		if _, ok := pidx[p]; !ok {
			pidx[p] = len(pidx)
		}
	}
	for _, p := range tr.accSeq {
		addProc(p)
	}
	for i := range tr.edgeFrom {
		addProc(tr.edgeFrom[i])
		addProc(tr.edgeTo[i])
	}
	for _, p := range tr.syncSeq {
		addProc(p)
	}
	P := len(pidx)
	cur := make([][]uint32, P)
	for i := range cur {
		cur[i] = make([]uint32, P)
	}
	mergeInto := func(dst, src []uint32) {
		for k := 0; k < P; k++ {
			if src[k] > dst[k] {
				dst[k] = src[k]
			}
		}
	}
	events := orderedHBEvents(tr)
	eventIdx := 0
	objClk := map[syncObjectKey][]uint32{}
	objectClock := func(obj syncObjectKey) []uint32 {
		clk := objClk[obj]
		if clk == nil {
			clk = make([]uint32, P)
			objClk[obj] = clk
		}
		return clk
	}
	applyEvents := func(step, accLimit int) {
		for eventIdx < len(events) && (events[eventIdx].step < step || events[eventIdx].step == step && events[eventIdx].acc <= accLimit) {
			ev := events[eventIdx]
			switch ev.kind {
			case hbEventReady:
				mergeInto(cur[pidx[ev.to]], cur[pidx[ev.from]])
			case hbEventSyncRelease:
				mergeInto(objectClock(ev.obj), cur[pidx[ev.seq]])
			case hbEventSyncAcquire:
				mergeInto(cur[pidx[ev.seq]], objectClock(ev.obj))
			}
			eventIdx++
		}
	}
	maxStep := maxHBStep(tr)
	nLog := len(tr.accSeq)
	clk = make([][]uint32, nLog)
	ix := &accLastIndex{pages: map[uintptr][]accLastGroup{}}
	var doms []int
	li := 0
	for s := 0; s <= maxStep; s++ {
		applyEvents(s, li)
		for li < nLog && tr.accStep[li] == s {
			applyEvents(s, li)
			pi := pidx[tr.accSeq[li]]
			// Conflict edges: a later access to an overlapping interval with at
			// least one write depends on every earlier conflicting access.
			// Merging the per-goroutine last conflicting access dominates all
			// earlier same-goroutine snapshots.
			doms = ix.appendConflictDominators(doms[:0], tr, li)
			for _, m := range doms {
				mergeInto(cur[pi], clk[m])
			}
			cur[pi][pi]++
			clk[li] = append([]uint32(nil), cur[pi]...)
			ix.add(tr, li)
			li++
			applyEvents(s, li)
		}
		applyEvents(s, li)
	}
	return clk, pidx
}

// dporConcurrent reports whether access-log entries i and j from distinct
// goroutines are concurrent, meaning neither sync-happens-before the other
// under clk.
func dporConcurrent(clk [][]uint32, pidx map[uint64]int, tr exploreTrace, i, j int) bool {
	pi := pidx[tr.accSeq[i]]
	pj := pidx[tr.accSeq[j]]
	iBeforeJ := clk[j][pi] >= clk[i][pi]
	jBeforeI := clk[i][pj] >= clk[j][pj]
	return !iBeforeJ && !jBeforeI
}

// encodePrefix packs a decision prefix into a string key for visited sets using
// 8 little-endian bytes per dstSeq without importing fmt.
func encodePrefix(p []uint64) string {
	b := make([]byte, len(p)*8)
	for i, v := range p {
		for j := 0; j < 8; j++ {
			b[i*8+j] = byte(v >> (8 * j))
		}
	}
	return string(b)
}

func clonePrefix(p []uint64) []uint64 {
	c := make([]uint64, len(p))
	copy(c, p)
	return c
}
