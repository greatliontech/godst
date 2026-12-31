// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

// Deterministic simulation testing (DST) runtime support.
//
// When DST is active (dstSeed != 0), runtime randomness that is
// application-observable — select poll order, map seed and iteration order, the
// math/rand and math/rand/v2 globals, and synctest fake-timer ordering — is
// drawn from a per-goroutine stream (g.dstrand) seeded as a deterministic tree,
// rather than from the per-m cheaprand/chacha8 streams. Combined with a single P
// (GOMAXPROCS=1) and no asynchronous or time-based preemption, this makes
// goroutine scheduling and randomness a reproducible function of the seed.
//
// Untagged builds must fold every hook to stock text (design.md, "Untagged
// footprint (contract)"). Two gating shapes, chosen by the hook's placement:
// a contiguous dst-only block collapses to one dstBuild-gated call into this
// file (anchorable by TestDSTUntaggedCodeFootprint — a dropped guard shows
// as a dst-named call); dst lines interleaved with stock statements use
// `if dstBuild { … } else { <stock text> }` so the untagged fold is the
// stock text verbatim. Never a bare store or a runtime-variable guard.
//
// Inside a function stock inlines, the guard must also be cost-neutral: the
// inliner's cost visitor skips a branch only when its condition is the bare
// constant (`if dstBuild {`), and charges every other shape — `dstBuild &&
// f()`, `dstActive()` at the top, a folding stub call, or `x || dstF()` (which
// leaves a materialized boolean behind). So the whole hook, including any
// early return and its instrumentation tail, goes inside the bare-constant
// block and the stock statements stay untouched; a predicate stock writes
// inline becomes `v := stock; if dstBuild { v = v || dstF() }`. goready,
// syscall.Read/Write, and time.open are the reference shapes.
//
// The public entry point is package testing/simulation. dstActivate is also linkname'd
// by the runtime's own white-box tests, which exercise the per-g mechanism under
// GOMAXPROCS>1 M-migration that testing/simulation.Run (single-P) cannot reproduce.
// See docs/dst/design.md.

package runtime

import (
	"internal/abi"
	"internal/goarch"
	"internal/runtime/atomic"
	"internal/runtime/sys"
	"unsafe" // race annotations + go:linkname
)

// dstInternalPooledTypes caches the type descriptors of the runtime-internal pooled
// structs the DST heap trigger EXCLUDES from its per-object counter (dstHeapAlloc):
// whether one is freshly allocated or reused from its cross-run-surviving cache
// (g→gFree, sudog→sudogcache, _defer→deferpool) is a pooling artifact of pre-run
// process history, not the SUT's heap growth, so counting it would move the GC cycle
// boundary run-to-run for channel/goroutine-heavy SUTs (gc.md M4). Set once per run in
// dstActivate (before any bubble allocation), read in mallocgc's DST gate; the values
// are the same every run, and a run is single-P, so there is no race.
var dstInternalPooledTypes struct {
	g, sudog, defr *_type
}

// dstIsInternalPooledType reports whether typ is one of the pooled internal structs
// the DST heap trigger excludes (see dstInternalPooledTypes). A nil typ (untyped raw
// allocation) is a SUT allocation and counts.
func dstIsInternalPooledType(typ *_type) bool {
	return typ != nil && (typ == dstInternalPooledTypes.g ||
		typ == dstInternalPooledTypes.sudog ||
		typ == dstInternalPooledTypes.defr)
}

// dstSeed is the process DST seed: 0 means DST is off, non-zero means on and is
// the root seed. It is set at runtime by dstActivate (not at startup), read by
// the per-g routing hot paths and by sysmon.
var dstSeed atomic.Uint64

// dstGCControlLock serializes process-wide GC-control changes with simulation
// activation. A call admitted before activation must finish before the run
// snapshots its trigger state; one arriving afterward observes the active run
// and is refused.
var dstGCControlLock mutex

// dstRunEpoch is a monotonic counter bumped once per run (dstActivate), so a
// consumer can detect a new run and reset per-run in-memory state.
var dstRunEpoch atomic.Uint64

// dstCallbackSeq is a per-run registration sequence stamped on each finalizer/cleanup
// at SetFinalizer/AddCleanup by a bubble goroutine (dstNextCallbackSeq), by which the
// synchronous drain orders its queued callbacks before running them (gc.md D4). Reset
// to 0 each run in dstActivate. Discovery hands the drain a SET in heap-address-
// dependent sweep order; executing in that order would make two same-cycle callbacks
// with interacting side effects an unseeded schedule fork. Registration order is a
// pure function of the run's own activity, so it is the replay-stable execution order.
// uintptr (not uint64) so it is exactly ONE word on every arch: finalizer.dstSeq rides
// in the layout-masked finalizer array the GC scan assumes is 6 words, and a run cannot
// register 2^32 callbacks.
var dstCallbackSeq atomic.Uintptr

// dstPreparing is true during dstActivate's pre-active GC queue-detach pass.
// It suppresses ordinary async finalizer/cleanup workers while dstActive is still
// false, so process-level callbacks cannot start running and remain counted as
// pending inside the upcoming run.
var dstPreparing atomic.Bool

// dstCallbackWorkersBlocked reports whether process-global finalizer/cleanup
// workers must not dequeue more callback work. The workers may already exist (or
// already be running a pre-bubble callback) before a Run starts, so the scheduler
// wake gates are not sufficient by themselves: the worker loops also check this
// before taking another callback block.
//
//go:nosplit
func dstCallbackWorkersBlocked() bool {
	return dstActive() || (dstBuild && dstPreparing.Load())
}

// dstNetEpoch returns the current run's epoch (0 outside a run). The name
// predates the second consumer: both the net registry and the os simulated
// filesystem key their per-run state off this counter. net keys its
// simulated-network registry by it: a different epoch means a new run, so the
// registry resets — keeping listeners from one run out of the next, with no
// explicit teardown hook. Read by net via linkname.
//
//go:linkname dstNetEpoch
func dstNetEpoch() uint64 {
	if !dstActive() {
		return 0
	}
	return dstRunEpoch.Load()
}

// dstActive reports whether deterministic simulation testing is active.
//
// The dstBuild guard is load-bearing for cost, not just correctness: dstBuild is
// a constant (dst_on.go/dst_off.go), so in a non-`-tags dst` build every bare
// `if dstBuild` guard — on the rand(), scheduler, panic, finalizer, and synctest
// paths included — is stripped during Unified IR construction, and the embedded
// per-object DST structs (dstG, dstP, dstTimer, dstBubble) resolve to zero-size
// struct{} at interior positions: zero CODE and DATA footprint unless the build
// opted in (design.md, "Untagged footprint (contract)"). In a `-tags dst` build
// the guard is true and this is the runtime seed load.
// (dstSeed is never set without dstBuild anyway: simulation.Run requires the
// tag, and dstActivate is an unexported test-only linkname.)
//
// The push linkname lets net pull it to gate the simulated network at Dial/Listen.
//
//go:nosplit
//go:linkname dstActive
func dstActive() bool {
	return dstBuild && dstSeed.Load() != 0
}

// dstBuilt reports whether the program was built with -tags dst (so the map hash
// key is deterministic). testing/simulation.Run requires this.
//
//go:linkname dstBuilt
func dstBuilt() bool {
	return dstBuild
}

// dstActivate turns on DST with the given seed (0 is treated as 1) and roots the
// per-g DST tree at the calling goroutine, so goroutines it subsequently creates
// descend from this seed. A synctest bubble re-roots its own subtree from the
// seed independently (see synctestRun), so bubble randomness does not depend on
// the activation order.
//
//go:linkname dstActivate
func dstActivate(seed uint64) {
	if seed == 0 {
		seed = 1
	}
	// Record the activating goroutine: the simulation's own bubble is the one
	// created by THIS goroutine's synctest.Run call (runLocked calls it right
	// after activation). Identity, not order: dstActivate blocks in its setup
	// GCs below, so a foreign goroutine can run — and start a foreign synctest
	// bubble — between activation and the simulation's own synctest.Run. A
	// foreign bubble must NOT claim dstSimBubble: it would steal the
	// simulation's re-root/drain and demote the simulated program to RNG-free
	// infrastructure scheduling.
	dstSimRootG = getg()
	// Bump the per-run epoch so per-run in-memory state keyed by it (e.g. net's
	// simulated-network registry) resets between runs without an explicit hook:
	// a consumer that sees a new epoch discards its old state. One dstActivate per
	// simulation.Run, so one epoch per run/bubble.
	dstRunEpoch.Add(1)
	// Root the caller, then turn routing on. Correctness does not rely on the
	// atomic ordering the store provides: every goroutine that can draw under DST
	// is either created after activation (newproc1 seeds it from its parent, with
	// goroutine creation establishing happens-before) or is the caller itself,
	// rooted here; a synctest bubble re-roots its main independently. The store
	// order just avoids the caller observing dstActive with an unrooted dstrand.
	if r := dstBubbleRoot(seed); r != 0 {
		getg().dstrand = r
	} else {
		getg().dstrand = 1 // keep a seeded root nonzero (dstReadRandom's unseeded sentinel is dstrand==0)
	}
	if r := dstBugRandRoot(seed); r != 0 {
		getg().dstBugRand = r
	} else {
		getg().dstBugRand = 1
	}
	getg().dstTimerSeq = 0
	// Root the caller's host/process identity at the default (0,0); the bubble
	// main re-roots to (0,0) too (synctestRun), and Host/Process stamp subtrees
	// from there. Only bubble goroutines are attributed: a goroutine that already
	// existed before activation keeps its current (host,proc), and the white-box
	// dstActivate path (GOMAXPROCS>1, no bubble) never reads identity — mirroring
	// how it leaves the simulated process identity unset.
	getg().dstHost = 0
	getg().dstHostScope = nil
	getg().dstProc = 0
	getg().dstProcSlot = 0
	getg().dstPid = int32(dstSimPID) // root pid; dstSetSimEnv ran before activation
	getg().dstPidExitBits = 0
	dstSchedRand = dstSchedRoot(seed)
	dstSchedPrevSys = false
	dstFaultRand.Store(dstFaultRoot(seed))
	// Queue process-level finalizers/cleanups before DST is active and detach them
	// from the queues the bubble drain observes. They are not part of this run's
	// deterministic universe: running them here could block Run entry or consume
	// seeded DST state, and leaving them queued would let them run in the first
	// bubble drain. They are released back to the ordinary async pools at
	// dstDeactivate.
	dstPreparing.Store(true)
	for range 2 {
		dstGCForce()
		dstDeferPreBubbleFinq()
		dstDeferPreBubbleCleanups()
	}
	dstPreparing.Store(false)
	// Free callback chains a previous run's drain abandoned without dying (the
	// drain left parked forever inside a callback at a recorded deadlock, or a
	// Run deadlock panic was recovered). A later run's discard must never
	// splice a dead run's blocks into its own ledger.
	dstDiscardAbandonedDrainChains()
	dstResetFinqRunCounters()
	dstResetCleanupRunCounters()
	dstResetRunDiagnostics()
	dstCallbackSeq.Store(0) // per-run registration sequence for the drain's reg-order sort
	// Cache the internal pooled-struct type descriptors the heap trigger excludes,
	// BEFORE dstSeed.Store makes dstActive() true — so mallocgc's DST gate never reads a
	// nil cache (a nil would wrongly COUNT a g/sudog/_defer alloc).
	dstPooledAlloc.Store(0)
	dstPooledMarked.Store(0)
	dstPooledGBytes = dstFreshGHeapBytes()
	dstInternalPooledTypes.g = abi.TypeFor[g]()
	dstInternalPooledTypes.sudog = abi.TypeFor[sudog]()
	dstInternalPooledTypes.defr = abi.TypeFor[_defer]()
	lock(&dstGCControlLock)
	dstSeed.Store(seed)
	unlock(&dstGCControlLock)
	// Establish the per-bubble heap baseline: a full GC here (STW now that DST is
	// active) collects pre-bubble garbage so gcController.heapMarked is the
	// process *live* set, and we snapshot it as the baseline the relative heap
	// trigger subtracts out. Without the GC the baseline would include pre-bubble
	// garbage that the first in-bubble GC then frees, driving heapMarked below the
	// baseline and breaking the relative computation. See docs/dst/gc.md
	// (Tier 2, per-bubble relative trigger).
	dstGCForce()
	dstHeapBase.Store(gcController.heapMarked)
	dstFinqBase.Store(finqueued)
}

// dstSetNode stamps the calling goroutine's DST host/process identity and returns
// the previous values, so testing/simulation.Process and white-box callers can
// restore them when their body returns. The identity inherits to child goroutines
// at newproc1. Host uses dstPushHostScope so entered-Host ancestry is inherited too.
// The runtime carries integer
// ids; the string↔id interning is in testing/simulation. Reached via //go:linkname.
//
//go:linkname dstSetNode
func dstSetNode(host, proc uint32) (oldHost, oldProc uint32) {
	gp := getg()
	oldHost, oldProc = gp.dstHost, gp.dstProc
	gp.dstHost = host
	gp.dstProc = proc
	return
}

// dstHostScope is an immutable entered-Host frame. Descendants retain the
// chain they inherited even after the declaring goroutine leaves Host.
type dstHostScope struct {
	host   uint32
	boot   uint64
	parent *dstHostScope
}

func dstHostScopeBootAlive(scope *dstHostScope) bool {
	for s := scope; s != nil; s = s.parent {
		if !dstHostBootAlive(s.host, s.boot) {
			return false
		}
	}
	return true
}

// dstPushHostScope stamps an entered Host extent and returns the prior current
// identity. The frame is runtime topology metadata, so allocate it on the
// system stack rather than charging it to SUT heap and process accounting.
//
//go:linkname dstPushHostScope
func dstPushHostScope(host, proc uint32) (oldHost, oldProc uint32) {
	gp := getg()
	var scope *dstHostScope
	systemstack(func() {
		scope = new(dstHostScope)
	})
	scope.host = host
	scope.boot = dstCurrentHostBootCount(host)
	scope.parent = gp.dstHostScope
	gp.dstHostScope = scope
	oldHost, oldProc = gp.dstHost, gp.dstProc
	gp.dstHost = host
	gp.dstProc = proc
	return
}

// dstPopHostScope restores the identity and entered-Host ancestry saved by the
// matching dstPushHostScope.
//
//go:linkname dstPopHostScope
func dstPopHostScope(oldHost, oldProc uint32) {
	gp := getg()
	gp.dstHost = oldHost
	gp.dstProc = oldProc
	gp.dstHostScope = gp.dstHostScope.parent
}

// dstCurrentNode returns the calling goroutine's DST host/process identity (0,0 is
// the root/default host and process). testing/simulation.Process reads it to detect
// whether it runs inside a Host body (host != 0); white-box tests read it directly.
//
//go:linkname dstCurrentNode
func dstCurrentNode() (host, proc uint32) {
	gp := getg()
	return gp.dstHost, gp.dstProc
}

// dstSetProcSlot stamps the calling goroutine's per-invocation process resource
// and environment slot and returns the previous value. Unlike dstProc (the
// logical process id shared across restarts and overlapping invocations),
// dstProcSlot is unique per live Process invocation (0 for root goroutines),
// allocated monotonically per run and reset on run teardown. Reached via //go:linkname.
//
//go:linkname dstSetProcSlot
func dstSetProcSlot(slot uint32) (old uint32) {
	gp := getg()
	old = gp.dstProcSlot
	if old != slot {
		dstFlushProcSlotDirtyStep(gp, slot)
	}
	gp.dstProcSlot = slot
	return old
}

func dstFlushProcSlotDirtyStep(gp *g, nextSlot uint32) {
	prevSlot := gp.dstProcSlot
	bits := gp.dstPidExitBits
	gp.dstPidExitBits = 0
	if gp.dstSimG && bits&dstPidBitDirtyStep != 0 && dstActive() && dstSchedKind == dstSchedScheduled {
		if prevSlot != 0 {
			dstUpdateSlotExitFlags(prevSlot, dstSlotFlagChildPublished, 0, dstSlotFlagPidQueried)
		}
		if nextSlot != 0 && nextSlot != prevSlot {
			dstUpdateSlotExitFlags(nextSlot, dstSlotFlagChildPublished, 0, dstSlotFlagPidQueried)
		}
	}
}

// dstCurrentSlot returns the calling goroutine's DST host and per-invocation
// process resource slot (0,0 for root goroutines). OS and network resource
// registries pull this so overlapping invocations of one logical Process never
// share open files, locks, mappings, sockets, or working directories.
//
//go:linkname dstCurrentSlot
func dstCurrentSlot() (host, slot uint32) {
	gp := getg()
	return gp.dstHost, gp.dstProcSlot
}

//go:linkname dstVirtualMonotonicNow
//go:nosplit
func dstVirtualMonotonicNow() (int64, bool) {
	gp := getg()
	if gp.bubble == nil || gp.bubble != dstSimBubble {
		return 0, false
	}
	// The raw MONOTONIC/BOOTTIME family is a per-host UPTIME clock: base time
	// rebased to the calling goroutine's host's boot instant, so uptime is 0 at
	// boot and RESETS at reboot (a pre-reboot stamp reads as the new boot's
	// future — the real power-cycle relation). A host with no recorded boot
	// (host 0, or a table not yet allocated) booted at the run epoch, which is
	// the bubble base time — the same value a boot stamped at run start stores,
	// so the fallback and a t=0 declaration are indistinguishable by design.
	base := int64(synctestBaseTime)
	// The h < dstMaxSimHosts bound is unreachable (interning bounds every
	// stamped host id) but lets the compiler elide the bounds check: no
	// panicIndex on this nosplit raw-syscall path.
	if h := gp.dstHost; h != 0 && h < dstMaxSimHosts {
		if t := dstHostClock.Load(); t != nil {
			if b := t.ent[h].bootBase.Load(); b != 0 {
				base = b
			}
		}
	}
	return gp.bubble.now - base, true
}

// dstClockCopyoutG identifies the one goroutine copying a virtual clock value
// to a caller-provided address. DST runs one simulated goroutine at a time, so
// a single marker is sufficient and keeps the signal path allocation-free.
var dstClockCopyoutG atomic.Uintptr

// dstClockCopyout copies virtual clock bytes to a raw syscall address. A fault
// is converted to a recoverable panic by sigpanic only while this marker names
// the faulting goroutine, then reported to syscall as EFAULT.
//
//go:linkname dstClockCopyout
//go:nosplit
func dstClockCopyout(dst, src unsafe.Pointer, n uintptr) (ok bool) {
	gp := getg()
	g := uintptr(unsafe.Pointer(gp))
	if !dstClockCopyoutG.CompareAndSwap(0, g) {
		throw("nested DST clock copyout")
	}
	defer func() {
		dstClockCopyoutG.Store(0)
		if recover() != nil {
			ok = false
		}
	}()

	memmove(dst, src, n)
	return true
}

// dstClockCopyoutFault reports whether gp may recover the current memory fault
// as a failed virtual clock copyout.
//
//go:nosplit
func dstClockCopyoutFault(gp *g) bool {
	return dstBuild && dstClockCopyoutG.Load() == uintptr(unsafe.Pointer(gp))
}

// dstMaxSimHosts bounds the distinct hosts (Host names) a single run may declare
// for per-host clock state. Like dstMaxSimProcs it fixes the clock table's size so
// the time.Now read path never races a table growth; a run that declares more panics
// loudly (no silent drop). Generous: realistic simulations declare a handful to
// dozens of hosts (a restart reuses the name's id, so it does not consume the budget).
const dstMaxSimHosts = 4096

// dstHostClockTable is the per-run per-host clock vector, indexed by host id (slot 0
// unused: host 0 is the universe root/driver, always in sync with the base clock).
// Allocated once (dstHostClockEnsure) and never grown, so its backing array is stable
// for the run — the time.Now wall split reads it on every reading under simulation and
// a clock step/drift mutates one entry with atomic ops, so a fixed array keeps the read
// path race-free (a grow-on-demand table would race the copy against a concurrent
// read). Each entry is MUTABLE, unlike the immutable identity table dstHostIdent:
// StepClock adds to offset mid-run and DriftClock changes the rate mid-run.
// That is why the per-host clock lives here and not on g — a per-g snapshot, set at goroutine creation,
// could not be moved for a host's already-running goroutines. Keying reads by g.dstHost
// (inherited at newproc1) makes every goroutine of a host observe its host's CURRENT
// clock.
//
// A host's wall reading is wall = base + offset + drift, where the drift term
// (base − driftT0)·driftPPB/1e9 accumulates a rate departure of driftPPB parts-per-billion
// from base time, anchored at driftT0 (the base time the rate took effect). driftPPB 0
// is rate 1 (no drift): the drift term is 0 and an entry behaves as the pure skew/step
// offset, byte-identical to before drift existed.
type dstHostClockEntry struct {
	offset   atomic.Int64 // wall skew/step in ns (Skew/BoundedSkew set it, StepClock adds)
	driftPPB atomic.Int64 // clock-rate departure in parts-per-billion (0 = rate 1); rate = 1 + driftPPB/1e9
	driftT0  atomic.Int64 // base-time anchor (ns) from which the drift term accumulates

	// Per-BOOT kernel state, alongside the clock because a boot is a clock
	// event too: the uptime clocks' origin. Written only by dstBootHost (the
	// powered-off→up edge testing/simulation detects); reset with the table
	// each run.
	bootBase  atomic.Int64  // base-time instant of the host's current boot (uptime origin); 0 = never booted → run epoch
	bootCount atomic.Uint64 // boots this run; 0 = never booted → reads as boot 1
	pidNext   atomic.Int32  // per-(host, boot) pid allocator cursor; 0 = uninitialized → int32(dstSimPID)
	down      atomic.Bool   // powered-off state between CrashHost and the next dstBootHost
}

type dstHostClockTable struct {
	ent [dstMaxSimHosts]dstHostClockEntry
}

var dstHostClock atomic.Pointer[dstHostClockTable]

// dstDriftPPBBase is the parts-per-billion scale of a clock rate: rate =
// (dstDriftPPBBase + driftPPB) / dstDriftPPBBase. driftPPB 0 is rate 1, +dstDriftPPBBase
// is rate 2. driftPPB must stay > -dstDriftPPBBase so the rate stays positive — a stopped
// or reversed clock is a step, not drift (DST-CLOCK-DRIFT-MONOTONIC) — and ≤ dstMaxDriftPPB
// so the integer rate arithmetic (dstDriftAccum / dstDriftToBase) cannot overflow.
const (
	dstDriftPPBBase = 1_000_000_000   // 1e9
	dstMaxDriftPPB  = dstDriftPPBBase // rate in (0, 2]
)

// dstHostClockEnsure allocates the per-run clock table on first use and bounds the
// host id. Fixed-size, so this never grows or copies it; concurrent first uses each
// build a fresh zero table and CAS-publish, the losers discarding theirs (no copy →
// no race with the read path). Mirrors dstProcAllocEnsure. Linknamed so the bound
// test can drive the choke point directly (like dstProcAllocEnsure).
//
//go:linkname dstHostClockEnsure
func dstHostClockEnsure(host uint32) {
	if host >= dstMaxSimHosts {
		var buf [20]byte
		panic("testing/simulation: too many distinct hosts for per-host clock (limit " + string(itoa(buf[:], dstMaxSimHosts)) + ")")
	}
	if dstHostClock.Load() == nil {
		dstHostClock.CompareAndSwap(nil, new(dstHostClockTable))
	}
}

// dstDriftAccum returns the wall drift accumulated over an elapsed base interval at a
// rate departure of ppb parts-per-billion: elapsed·ppb/1e9, computed exactly in int64
// without overflow. elapsed·ppb can exceed int64 over a long run, so it is split as
// (elapsed/1e9)·ppb + (elapsed%1e9)·ppb/1e9 — each term in range for |ppb| ≤ dstMaxDriftPPB.
// elapsed < 0 (a reading before the anchor, not reachable in-spec) yields 0.
func dstDriftAccum(elapsed, ppb int64) int64 {
	if ppb == 0 || elapsed <= 0 {
		return 0
	}
	q := elapsed / dstDriftPPBBase
	r := elapsed % dstDriftPPBBase
	return q*ppb + r*ppb/dstDriftPPBBase
}

// dstMulDivClampCeil returns ⌈x·num/den⌉ exactly, overflow-safe in int64, for x ≥ 0 and
// 0 < num,den ≤ 2·dstDriftPPBBase (the rate-numerator range). x·num can exceed int64, so
// it is split as (x/den)·num + ⌈(x%den)·num/den⌉. A result that would still overflow —
// reachable only with an extreme slow target rate over a multi-century duration — is
// clamped to maxWhen, never wrapping negative. BOTH terms of the sum are checked, not
// just the high one. The clamp bounds only this product: a caller that ADDS the result
// to a base time must clamp that addition itself (dstTimerArmForDrift, dstDriftHostClock
// do), since now + maxWhen wraps.
//
// Rounding UP is the drift rounding contract (docs/dst/faults.md "Clock faults"): both
// callers convert host-perceived spans to the base spans timers wait out, and the wall
// read-back accumulates drift rounding DOWN, so ceil here composes to a host-perceived
// elapsed ≥ the requested duration — floor(ceil(d/r)·r) ≥ d — where a floor would let
// Sleep(d) observably return early in the host's own clock at non-dividing rates (the
// Soundness invariant's "timer before its deadline" false positive).
func dstMulDivClampCeil(x, num, den int64) int64 {
	if x <= 0 {
		return 0
	}
	q := x / den
	r := x % den
	if q > maxWhen/num {
		return maxWhen // q·num alone would overflow
	}
	hi := q * num
	lo := r * num / den // < num, since r < den
	if r*num%den != 0 {
		lo++ // ceil; lo ≤ num still, so the sum check below stays sufficient
	}
	if hi > maxWhen-lo {
		return maxWhen // hi + lo would overflow
	}
	return hi + lo
}

// dstMulDivClampFloor is dstMulDivClampCeil rounding DOWN: ⌊x·num/den⌋,
// clamped the same way. The overdue-timer re-anchor uses it so the anchor is
// never EARLIER than the true boundary (a floored remainder puts the anchor
// at or after the boundary, keeping every re-armed fire never-early — the
// same direction the forward remap's ceil protects).
func dstMulDivClampFloor(x, num, den int64) int64 {
	if x <= 0 {
		return 0
	}
	q := x / den
	r := x % den
	if q > maxWhen/num {
		return maxWhen // q·num alone would overflow
	}
	hi := q * num
	lo := r * num / den // < num, since r < den
	if hi > maxWhen-lo {
		return maxWhen // hi + lo would overflow
	}
	return hi + lo
}

// dstDriftRemapFloor is dstDriftRemap rounding down (see dstMulDivClampFloor
// for why the overdue re-anchor floors). Linknamed for testing.
//
//go:linkname dstDriftRemapFloor
func dstDriftRemapFloor(x, ppbOld, ppbNew int64) int64 {
	if x <= 0 || ppbOld == ppbNew {
		return x
	}
	return dstMulDivClampFloor(x, dstDriftPPBBase+ppbOld, dstDriftPPBBase+ppbNew)
}

// dstDriftToBase converts a host-perceived duration d (ns) to the base-time duration it
// occupies on a clock with rate departure ppb: ⌈d·1e9/(1e9+ppb)⌉ = ⌈d/rate⌉ (ceil — the
// rounding contract above). The divisor 1e9 + ppb is > 0 for ppb > -1e9. Linknamed for
// direct testing.
//
//go:linkname dstDriftToBase
func dstDriftToBase(d, ppb int64) int64 {
	if ppb == 0 || d <= 0 {
		return d
	}
	return dstMulDivClampCeil(d, dstDriftPPBBase, dstDriftPPBBase+ppb)
}

// dstDriftRemap converts a base-time duration that was measured under rate 1+ppbOld/1e9
// to the base-time duration the SAME host-perceived span occupies under rate 1+ppbNew/1e9:
// ⌈x·(1e9+ppbOld)/(1e9+ppbNew)⌉ (ceil — never early in host-perceived time; at most 1 ns
// late per re-map). DriftClock uses it to re-map a pending timer's remaining base time
// (and its period) when a host's rate changes mid-run. Linknamed for testing.
//
//go:linkname dstDriftRemap
func dstDriftRemap(x, ppbOld, ppbNew int64) int64 {
	if x <= 0 || ppbOld == ppbNew {
		return x
	}
	return dstMulDivClampCeil(x, dstDriftPPBBase+ppbOld, dstDriftPPBBase+ppbNew)
}

// dstSatAdd returns a + b saturated to the int64 range instead of wrapping — the
// wall-clock composition helper: an extreme skew/step offset (±centuries) plus the base
// reading, or plus accumulated drift, must degrade to the farthest representable time,
// never to a wrapped sign flip (a wall clock that jumps sign is a state no mis-set real
// clock produces).
func dstSatAdd(a, b int64) int64 {
	s := a + b
	if b > 0 && s < a {
		return int64(1<<63 - 1)
	}
	if b < 0 && s > a {
		return -1 << 63
	}
	return s
}

// dstHostWallAdjust returns the nanoseconds host's wall clock reads ahead of base time
// at base time `base`: the skew/step offset plus the accumulated drift. Host 0 and a nil
// table read 0 (in sync). A lock-free atomic load of the fixed table; on the time.Now
// wall-split path under an active simulation.
func dstHostWallAdjust(host uint32, base int64) int64 {
	if host == 0 || host >= dstMaxSimHosts {
		return 0
	}
	t := dstHostClock.Load()
	if t == nil {
		return 0
	}
	e := &t.ent[host]
	adj := e.offset.Load()
	if ppb := e.driftPPB.Load(); ppb != 0 {
		adj = dstSatAdd(adj, dstDriftAccum(base-e.driftT0.Load(), ppb))
	}
	return adj
}

// dstHostDriftPPB returns host's clock-rate departure in parts-per-billion (0 = rate 1),
// read by the timer-arm conversion (dstTimerArmForDrift). Host 0 / nil table is rate 1.
func dstHostDriftPPB(host uint32) int64 {
	if host == 0 || host >= dstMaxSimHosts {
		return 0
	}
	if t := dstHostClock.Load(); t != nil {
		return t.ent[host].driftPPB.Load()
	}
	return 0
}

// dstStepHostClock applies an instantaneous wall-clock step of delta nanoseconds to
// host's clock (testing/simulation.StepClock) — a positive delta jumps the host's
// time.Now forward, a negative delta backward (an NTP slew/correction; a backward step
// is the HLC adversary). It ADDS to the host's current offset, so successive steps
// accumulate, and shifts only the wall reading: timer deadlines and the synctest
// advance read bubble.now directly and are untouched, so relative timers (time.After,
// context deadlines) fire at the same base time regardless of a step. It affects
// exactly host's subtree (keyed by host id) and no other host (DST-FAULT-VICTIM). A
// no-op outside a run or for a zero step. Reached via //go:linkname.
//
// It reports whether the step was applied: a step that would take the host's wall
// before the epoch is REJECTED (false, nothing applied) — settimeofday rejects a
// pre-epoch wall clock, so no real machine can hold one (the wall-representability
// boundary, docs/dst/faults.md "Clock faults"); the caller panics loud. With every
// application point validated, the composed wall is non-negative by construction:
// wall(base) = base + offset + drift-accum grows at the host's strictly positive rate.
//
//go:linkname dstStepHostClock
func dstStepHostClock(host uint32, delta int64) bool {
	gp := getg()
	if gp.bubble == nil || gp.bubble != dstSimBubble {
		return true
	}
	if delta == 0 {
		dstRecordCausalEvent(dstCausalStepClock, 0, host, 0, 0, 0, 0, 0, 0, "")
		return true
	}
	dstHostClockEnsure(host)
	e := &dstHostClock.Load().ent[host]
	newOff := dstSatAdd(e.offset.Load(), delta)
	adj := newOff
	if ppb := e.driftPPB.Load(); ppb != 0 {
		adj = dstSatAdd(adj, dstDriftAccum(gp.bubble.now-e.driftT0.Load(), ppb))
	}
	if dstSatAdd(gp.bubble.now, adj) < 0 {
		return false // pre-epoch wall: reject, apply nothing
	}
	e.offset.Store(newOff)
	dstRecordCausalEvent(dstCausalStepClock, 0, host, 0, 0, 0, delta, 0, 0, "")
	return true
}

// dstFakeTimers is the per-run set of fake (synctest-bubble) timers that have been
// armed, the enumeration DriftClock re-maps on a mid-run rate change. A channel timer is
// in the bubble's heap only while a goroutine is blocked on its channel (needsAdd), so
// the heap is NOT a complete set of armed timers — a NewTimer/NewTicker held without a
// pending receive, or a ticker between ticks, is armed yet unheaped. This list is the
// complete set: every fake timer registers here at its first arm (modify), so the
// re-walk reaches heaped and unheaped timers alike. Entries are deduped by the run epoch
// stamped on the timer (t.dstReg), which also discards a timer object reused from a prior
// run. The list keeps its timers alive until the run ends (bounded per run, reset by
// epoch) — acceptable for the simulation path, where it removes the need to hook every
// timer disarm.
//
// It is an intrusive prepend stack protected with its epoch by lock: the single-P Run
// path never contends, but the white-box dstActivate
// path runs at GOMAXPROCS>1 (its documented purpose), where two goroutines in different
// synctest bubbles on different Ms could arm fake timers concurrently and race a plain
// slice append. The register path releases this lock before (*timer).modify takes the
// timer's own lock, so no nested lock-rank edge is introduced.
var dstFakeTimers struct {
	lock  mutex
	epoch atomic.Uint64
	head  atomic.Pointer[timer]
}

var dstFakeTimersRollTestEntered atomic.Pointer[uint32]
var dstFakeTimersRollTestRelease atomic.Pointer[uint32]

// dstFakeTimersRoll resets the stack at the start of a new run (epoch change).
func dstFakeTimersRoll() {
	lock(&dstFakeTimers.lock)
	dstFakeTimersRollLocked()
	unlock(&dstFakeTimers.lock)
}

func dstFakeTimersRollLocked() {
	e := dstRunEpoch.Load()
	if e != dstFakeTimers.epoch.Load() {
		if dstBuild {
			if entered := dstFakeTimersRollTestEntered.Load(); entered != nil && dstFakeTimersRollTestEntered.CompareAndSwap(entered, nil) {
				atomic.Store(entered, 1)
				for release := dstFakeTimersRollTestRelease.Load(); release != nil && atomic.Load(release) == 0; {
					procyield(10)
				}
			}
		}
		dstFakeTimers.head.Store(nil)
		dstFakeTimers.epoch.Store(e)
	}
}

// dstFakeTimersReset drops the whole stack at a Run boundary (dstSetSimEnv/
// dstClearSimEnv, both single-threaded), clearing each timer's dstFakeNext so a timer
// that outlives the run does NOT transitively pin the timers registered before it in
// the chain (a reused timer overwrites its own dstFakeNext at next registration, so
// clearing here only matters for timers not re-armed).
func dstFakeTimersReset() {
	lock(&dstFakeTimers.lock)
	defer unlock(&dstFakeTimers.lock)
	t := dstFakeTimers.head.Load()
	dstFakeTimers.head.Store(nil)
	for t != nil {
		next := t.dstFakeNext
		t.dstFakeNext = nil
		t = next
	}
}

// dstRegisterFakeTimer records a fake timer in the current run's stack on its first arm.
// Called from (*timer).modify under dstActive && t.isFake (before modify takes t's own
// lock). On the Run path, single-P cooperative scheduling serializes both the t.dstReg
// dedup and the head prepend; the only concurrency is the white-box GOMAXPROCS>1 arm
// path, where the shared epoch/list lock serializes distinct timers.
func dstRegisterFakeTimer(t *timer) {
	lock(&dstFakeTimers.lock)
	defer unlock(&dstFakeTimers.lock)
	dstFakeTimersRollLocked()
	e := dstFakeTimers.epoch.Load()
	if t.dstReg == e {
		return
	}
	t.dstReg = e
	t.dstFakeNext = dstFakeTimers.head.Load()
	dstFakeTimers.head.Store(t)
}

// dstDriftHostClock changes host's clock rate to ppb parts-per-billion mid-run
// (testing/simulation.DriftClock) — drift over a sub-window (start, change, or re-sync a
// rate), the dynamic complement of the declared Drift. Two effects at the change instant
// T = bubble.now:
//
//  1. Re-anchor the wall so it stays continuous: fold the drift accumulated so far under
//     the old rate into offset, then reset the anchor and rate. wall(T) is unchanged; for
//     base > T the wall drifts at the new rate.
//  2. Re-map host's armed fake timers: each was armed with its base when computed under
//     the OLD rate, so the remaining host-perceived time now occupies a different base
//     span — when' = T + (when−T)·r_old/r_new, period' = period·r_old/r_new. Every armed
//     fake timer (heaped or not) is in dstFakeTimers; for those this host owns and that
//     are still pending (when > T), the when/period are re-mapped IN PLACE under the
//     timer's lock, marking a heaped timer modified so the heap re-adjusts (but never
//     clearing a zombie bit — an unblocked channel timer must stay un-runnable until its
//     receiver returns). An unheaped timer simply carries its re-mapped when until it is
//     next added to the heap.
//
// No reader observes an intermediate state: DriftClock runs on one goroutine under the
// cooperative single-P DST schedule and the re-map never blocks on a timer or yields, so
// no other goroutine (and no clock read or timer fire) interleaves. A no-op outside a run
// or for no change. Reached via //go:linkname.
//
//go:linkname dstDriftHostClock
func dstDriftHostClock(host uint32, ppb int64) {
	b := getg().bubble
	if b == nil || b != dstSimBubble {
		return
	}
	if ppb <= -dstDriftPPBBase {
		ppb = -dstDriftPPBBase + 1
	} else if ppb > dstMaxDriftPPB {
		ppb = dstMaxDriftPPB
	}
	dstHostClockEnsure(host)
	dstRecordCausalEvent(dstCausalDriftClock, 0, host, 0, 0, 0, ppb, 0, 0, "")
	e := &dstHostClock.Load().ent[host]
	ppbOld := e.driftPPB.Load()
	if ppbOld == ppb {
		return
	}
	now := b.now
	// (1) Re-anchor: fold drift-so-far into offset, reset anchor + rate (wall continuous).
	// Saturating: this fold is a wall-application point like any other, and a plain Add
	// can wrap an extreme accepted offset (Skew near MaxInt64 + accumulated drift),
	// resurrecting the negative wall the representability boundary forbids. Saturation
	// keeps the wall pinned at the far end instead — the recorded stance.
	e.offset.Store(dstSatAdd(e.offset.Load(), dstDriftAccum(now-e.driftT0.Load(), ppbOld)))
	e.driftT0.Store(now)
	e.driftPPB.Store(ppb)

	// (2) Re-map this host's armed fake timers in place.
	dstRemapHostTimers(host, now, ppbOld, ppb)
}

// dstRemapHostTimers re-maps every armed fake timer of host from rate ppbOld to rate
// ppbNew at change instant now: each timer's base when was computed under the old rate,
// so the remaining host-perceived time occupies a different base span under the new —
// when' = now + (when−now)·r_old/r_new, period' = period·r_old/r_new. Every armed fake
// timer (heaped or not) is in dstFakeTimers; for those this host owns, the period is
// re-mapped IN PLACE under the timer's lock, and the when additionally for those still
// pending (when > now), marking a heaped timer modified so the heap re-adjusts (but
// never clearing a zombie bit — an unblocked channel timer must stay un-runnable until
// its receiver returns).
// An unheaped timer simply carries its re-mapped when until it is next added to the heap.
func dstRemapHostTimers(host uint32, now, ppbOld, ppbNew int64) {
	if ppbOld == ppbNew {
		return // identity re-map
	}
	dstFakeTimersRoll()
	epoch := dstFakeTimers.epoch.Load()
	// DriftClock runs only on the single-P Run path, so the stack is not being
	// prepended concurrently here; walk it directly from the atomic head. The
	// white-box GOMAXPROCS>1 arm path never calls DriftClock. Each timer is re-mapped
	// under its own lock.
	for t := dstFakeTimers.head.Load(); t != nil; t = t.dstFakeNext {
		t.lock()
		if t.dstReg == epoch && t.dstHost == host && !t.dstBase {
			// The period is re-mapped for EVERY owned timer, not only pending
			// ones: a periodic timer due exactly at the change instant
			// (when == now, unfired — channel timers fire lazily on access)
			// or overdue has its period reused by the next re-arm, so an
			// unconverted period would keep it firing at the old rate for the
			// rest of the run. An exactly-due when needs no move — firing
			// "now" is correct under any rate.
			oldPeriod := t.period
			t.period = dstDriftRemap(t.period, ppbOld, ppbNew)
			if t.when > now {
				rem := dstDriftRemap(t.when-now, ppbOld, ppbNew)
				when := int64(maxWhen)
				if rem <= maxWhen-now { // avoid now+rem overflowing int64
					when = now + rem
				}
				t.when = when
				if t.state&timerHeaped != 0 {
					// Mark the heap entry stale so timers.adjust re-positions it at the next
					// check; preserve timerZombie (do not resurrect an unblocked channel
					// timer). Mirrors (*timer).modify's heap-marking minus the zombie clear.
					t.state |= timerModified
					if min := t.ts.minWhenModified.Load(); min == 0 || when < min {
						t.astate.Store(t.state)
						t.ts.updateMinWhenModified(when)
					}
				}
			} else if t.when > 0 && t.when < now {
				// OVERDUE — reachable for a never-heaped channel timer, which
				// fires lazily on the next receive: the remap formula's
				// negative remainder. RE-ANCHOR at the last host-period
				// boundary before the change: the periodic remainder is
				// computed in the OLD regime ((now−when) mod the pre-remap
				// period, where host scaling cancels, so the boundary index
				// is exact) and floor-remapped into the new (a floored
				// remainder can only move the anchor LATER than the true
				// boundary, keeping every re-armed fire never-early; late by
				// under a nanosecond per rounding step, the forward remap's
				// contract mirrored). The re-arm catch-up
				// (next = when + period·(1+delay/period), time.go) then
				// counts whole new-regime periods from a boundary-aligned
				// anchor. Anchoring on the raw overdue span instead
				// double-rounds — ceil'd span vs ceil'd period — and an
				// exact-multiple overdue span undercounts the catch-up index,
				// duplicating a boundary's tick almost a full period early in
				// host time. A one-shot (period 0) keeps the full span: only
				// "still overdue" matters, it never re-arms.
				//
				// The when == 0 "not running" sentinel is skipped (converting
				// it would resurrect a stopped timer), and the result is
				// clamped above it: an extreme slowdown can remap the
				// remainder past the whole base epoch, and a when of exactly
				// 0 reads as that sentinel on the lazy-fire path, wedging the
				// receive into a manufactured bubble deadlock. The clamp
				// costs a one-shot phase error anchored at base 1, in a
				// regime where the host clock has effectively stopped. An
				// overdue timer is never heaped under bubble time (the heap
				// runs due timers as time advances), so no heap re-marking is
				// needed.
				if oldPeriod > 0 {
					rem := (now - t.when) % oldPeriod
					rem = dstDriftRemapFloor(rem, ppbOld, ppbNew)
					when := now - rem
					if when < 1 {
						when = 1
					}
					// The delivered timestamp must keep the ORIGINAL due
					// time (sendTime derives it from the fire-time delay,
					// now − when): the re-anchor moves when TOWARD now (the
					// last pre-change boundary is later than the original
					// due instant), shrinking that delay, so the move
					// (new − old, positive) is recorded and added back to
					// the delay at fire (unlockAndRun); only the re-arm
					// catch-up sees the converted anchor. Accumulates across
					// successive rate changes before the fire.
					t.dstWhenShift += when - t.when
					t.when = when
				}
				// A one-shot (period 0) is left untouched: it never re-arms,
				// only "still overdue" matters for its lazy fire, and an
				// unconverted when keeps its delivered timestamp exact.
			}
		}
		t.unlock()
	}
}

// dstReestablishHostClock re-establishes host's clock to the declared configuration —
// testing/simulation.Host's re-declaration (restart) semantics (docs/dst/faults.md
// "Clock faults", Host re-declaration): armed timers re-map from the surviving rate to
// the declared one, the offset is OVERWRITTEN to the declared value (discarding prior
// steps and accumulated drift — a restarted host's clock is the declared clock, not a
// continuation), and the anchor resets to now so no stale accumulation survives. The
// unconditional anchor reset is what a fold-then-overwrite composition misses: on a
// same-rate re-declare the fold's Add is discarded by the overwrite but a stale anchor
// would keep pre-re-declare drift in every subsequent wall read. A no-op outside a run.
// Reached via //go:linkname.
//
// It reports whether the clock was applied: a declared skew that would take the
// host's wall before the epoch is REJECTED (false, nothing applied — not even the
// re-map), per the wall-representability boundary (see dstStepHostClock); the caller
// panics loud.
//
//go:linkname dstReestablishHostClock
func dstReestablishHostClock(host uint32, offset, ppb int64) bool {
	b := getg().bubble
	if b == nil || b != dstSimBubble {
		return true
	}
	if ppb <= -dstDriftPPBBase {
		ppb = -dstDriftPPBBase + 1 // rate stays > 0
	} else if ppb > dstMaxDriftPPB {
		ppb = dstMaxDriftPPB
	}
	now := b.now
	if dstSatAdd(now, offset) < 0 {
		return false // pre-epoch wall: reject, apply nothing
	}
	dstHostClockEnsure(host)
	e := &dstHostClock.Load().ent[host]
	dstRemapHostTimers(host, now, e.driftPPB.Load(), ppb)
	e.offset.Store(offset)
	e.driftT0.Store(now)
	e.driftPPB.Store(ppb)
	return true
}

// dstClockOffsetNow returns the calling goroutine's host wall adjustment now (the
// nanoseconds time.Now reads ahead of the universe base clock on this host, skew plus
// accumulated drift). The simulated network reads it to convert a host-skewed wall
// reading into universe BASE time: link latency is a base-time duration, so delivery
// must be gated in base time consistently across hosts that disagree on wall time. It
// reads the host's CURRENT adjustment, so a step's wall jump (and a drifting host's
// accumulated wall) cancel against the matching reading — base = wall − adjustment stays
// base-invariant, as it must (a clock fault moves wall, not base time). Zero outside a
// bubble. Reached via //go:linkname.
//
//go:linkname dstClockOffsetNow
func dstClockOffsetNow() int64 {
	gp := getg()
	b := gp.bubble
	if b == nil || b != dstSimBubble {
		return 0
	}
	return dstHostWallAdjust(gp.dstHost, b.now)
}

// dstTimerArmForDrift converts a timer's absolute fire time `when` and repeat `period`
// from the arming host's perceived time to universe base time, for a host whose clock
// drifts (rate ≠ 1). A relative arm reaches the runtime as when = bubble.now + d and
// period = the interval, both in the host's perceived ns; on a rate-r host that duration
// occupies d/r of base time, so the timer must fire at when = now + (when−now)/r and
// repeat every period/r of base. Identity for rate 1 (driftPPB 0) and outside a bubble,
// so non-drifting timers and non-dst builds are unaffected. Called at the single timer
// choke point (*timer).modify, through which every Sleep / After / NewTimer / NewTicker /
// AfterFunc and context deadline funnels (the periodic re-arm reuses the converted
// period, so ticks stay rate-correct without re-entering modify).
func dstTimerArmForDrift(when, period int64) (int64, int64) {
	gp := getg()
	b := gp.bubble
	if b == nil || b != dstSimBubble {
		return when, period
	}
	ppb := dstHostDriftPPB(gp.dstHost)
	if ppb == 0 {
		return when, period
	}
	if now := b.now; when > now {
		// Clamp the addition, not just the conversion: dstDriftToBase clamps its
		// product to maxWhen, and now + maxWhen wraps negative (bubble base time is
		// ~9.47e17 ns). A wrapped when fails needsAdd, so the timer would silently
		// never be heaped and never fire — Sleep(math.MaxInt64) (clamped to maxWhen
		// by timeSleep) on any slow-drifting host would park its goroutine forever
		// and the run would report a deadlock neither real hardware nor the
		// un-drifted simulation exhibits. Mirrors dstDriftHostClock's re-map clamp.
		conv := dstDriftToBase(when-now, ppb)
		when = int64(maxWhen)
		if conv <= maxWhen-now {
			when = now + conv
		}
	}
	if period > 0 {
		period = dstDriftToBase(period, ppb)
	}
	return when, period
}

// dstHostSeededClockOffset returns a deterministic per-host wall-clock offset in
// [-bound, +bound] nanoseconds, a stateless function of the run seed and the host
// id (testing/simulation.BoundedSkew). It advances no RNG stream — neither a per-g
// tree (g.dstrand) nor the scheduling RNG (dstSchedRand) — so seeding a host's skew
// can neither perturb the program's interleaving nor shift any other draw, and the
// offset is stable across a host re-declaration (restart) because it depends only
// on (seed, host id). Sweeping the run seed sweeps the whole bounded
// skew-assignment space, which is how a bounded static skew is explored
// (faults.md "Per-host clock": "seeded within a bound"). A non-positive bound is no
// skew. Reached via //go:linkname.
//
//go:linkname dstHostSeededClockOffset
func dstHostSeededClockOffset(hostid uint32, bound int64) int64 {
	if bound <= 0 {
		return 0
	}
	// splitmix64 finalizer over (seed, salt, host id): stateless, advances nothing.
	x := dstSeed.Load() ^ 0xC10CC10CC10CC10C ^ (uint64(hostid) * 0x9e3779b97f4a7c15)
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	x ^= x >> 31
	// Map uniformly into [-bound, bound]. Compute the span and the centering in
	// uint64 so neither 2*bound nor the subtraction overflows int64; the signed
	// result lands in [-bound, +bound] for every bound in [1, MaxInt64] (for r <
	// bound the uint64 subtraction wraps to the correct two's-complement negative).
	span := 2*uint64(bound) + 1
	return int64(x%span - uint64(bound))
}

// dstHostSeededDriftPPB returns a deterministic per-host clock-rate departure in
// [-maxPPB, +maxPPB] parts-per-billion, a stateless function of the run seed and the
// host id (testing/simulation.BoundedDrift) — the drift analogue of
// dstHostSeededClockOffset. It uses an INDEPENDENT salt, so a host's seeded rate and
// its seeded skew (BoundedSkew) are drawn independently; and it advances no RNG stream
// — neither a per-g tree nor the scheduling RNG — so seeding a rate can neither perturb
// the interleaving nor shift any other draw, and the rate is stable across a host
// re-declaration (restart) because it depends only on (seed, host id). Sweeping the run
// seed sweeps the whole bounded rate-assignment space. The caller (BoundedDrift) bounds
// maxPPB to [0, dstDriftPPBBase) so -maxPPB > -dstDriftPPBBase and every drawn rate
// stays positive. A non-positive maxPPB is no drift. Reached via //go:linkname.
//
//go:linkname dstHostSeededDriftPPB
func dstHostSeededDriftPPB(hostid uint32, maxPPB int64) int64 {
	if maxPPB <= 0 {
		return 0
	}
	// splitmix64 finalizer over (seed, drift-salt, host id): stateless, advances nothing.
	// The salt differs from dstHostSeededClockOffset's so rate and skew draw independently.
	x := dstSeed.Load() ^ 0xD817D817D817D817 ^ (uint64(hostid) * 0x9e3779b97f4a7c15)
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	x ^= x >> 31
	// Map uniformly into [-maxPPB, maxPPB]: compute the span and centering in uint64 so
	// neither 2*maxPPB nor the subtraction overflows (maxPPB < 1e9, so the result lands
	// in range for r < maxPPB the uint64 subtraction wraps to the correct negative).
	span := 2*uint64(maxPPB) + 1
	return int64(x%span - uint64(maxPPB))
}

// dstHeapBase is the process-live heap snapshot taken at bubble entry (after a
// forced GC). The DST heap trigger (gcTrigger.test) fires on the bubble's growth
// relative to this baseline, so the process's pre-bubble heap history — which
// varies run to run — does not perturb the GC *set level* inside the bubble: the
// GC count and the total set of finalizers/weak refs discovered are a
// deterministic function of the bubble's own allocation (the contract; DST-GC-1).
//
// The trigger crossing itself is driven off per-object allocated bytes
// (dstHeapAlloc), not physical heapLive, so *which cycle* discovers a given object
// is also a deterministic function of the seed in normal AND -race builds (Phase
// 2a; see dstHeapAlloc and gc.md "How per-cycle discovery is made deterministic
// under -race"). dstHeapBase only enters the GOGC-scaled *target*
// ((heapMarked - dstHeapBase)*GOGC/100); it carries a rare sub-object residual
// (a pre-bubble transient captured at entry) that does not flip discovery and is
// the HeapAlloc/HeapInuse byte-noise class (DST-MEM-1). If a SUT drops references
// to pre-bubble objects so process-live falls below this baseline, the trigger
// degrades soundly to the heapMinimum floor (gcTrigger.test guards heapMarked >
// dstHeapBase).
var dstHeapBase atomic.Uint64

// dstFinqBase is the finqueued snapshot at bubble entry. finqueued is a
// process-cumulative counter, and the entry GC queues a run-to-run-varying number
// of pre-bubble finalizers, so only the delta from this baseline is
// bubble-deterministic.
var dstFinqBase atomic.Uint64

// dstHeapAlloc is the count of bytes allocated since the last GC, summed
// per-object at the mallocgc dispatcher under dstActive using each object's
// size-class size (elemsize). It is the deterministic, per-object analogue of
// heapLive's growth (heapLive - heapMarked) used to drive the DST heap trigger.
//
// heapLive advances *span-granularly* — gcController.update accounts a whole span
// (npages*pageSize) when it is grabbed (mcache.go), so heapLive - heapMarked jumps
// in span chunks and the allocation at which it crosses the GC trigger depends on
// the bubble's entry span-fill phase, which varies run to run. That moves *which*
// GC cycle discovers a given object (set-level totals are unaffected; per-cycle
// discovery is) — in normal builds, and worse under -race. Summing elemsize
// per-object instead advances exactly once per allocation, so the crossing lands
// at a deterministic allocation. elemsize is a deterministic function of the
// requested size (size classes are fixed) and is -race-invariant (the race
// detector uses shadow memory, not object redzones), and it is in heapMarked's
// units (the GC counts the same slot size), so the GOGC-scaled comparison below is
// exact, not merely proportional.
//
// Every DST heap-trigger crossing (gcTrigger.test) fires on this counter: the
// *floored* case (target == heapMinimum: GOGC=off, or a live set small enough that
// the GOGC target floors), the *GOGC-scaled* case (target ==
// (heapMarked - base)*GOGC/100), and the *Options.MemoryLimit* case (the bubble's
// net heap bubbleMarked + dstHeapAlloc vs the limit). The dispatcher checks the
// trigger on every allocation (not only at span grabs), so the cycle boundary lands
// at the exact per-object crossing — making per-cycle finalizer/weak discovery a
// deterministic function of the seed in normal AND -race builds, not merely the GC
// set level. (The bubbleMarked term in the GOGC-scaled and MemoryLimit targets
// carries a rare sub-object residual from the dstHeapBase process baseline; it
// cancels heapMarked's own baseline so it is build-invariant, and is the
// HeapAlloc/HeapInuse byte-noise class — sub-observable, see DST-MEM-1.)
//
// Reset to 0 at every GC (resetLive, the same point heapLive resets to
// heapMarked) and at bubble entry (synctestRun), so it measures the bubble's own
// net allocation since the last collection.
var dstHeapAlloc atomic.Uint64

type dstDisassociatedAllocProbe [1024]byte

// dstDisassociatedAllocFP allocates while the caller's live bubble pointer is
// cleared, reproducing the ownership view used inside GC disassociation paths.
// Sticky membership must keep the allocation in dstHeapAlloc.
//
//go:linkname dstDisassociatedAllocFP
func dstDisassociatedAllocFP() (before, after uint64) {
	gp := getg()
	old := gp.bubble
	defer func() { gp.bubble = old }()
	before = dstHeapAlloc.Load()
	gp.bubble = nil
	p := newobject(abi.TypeFor[dstDisassociatedAllocProbe]())
	after = dstHeapAlloc.Load()
	KeepAlive(p)
	return before, after
}

//go:linkname dstDisassociatedWaitFP
func dstDisassociatedWaitFP(entered, release *uint32) {
	gp := getg()
	old := gp.bubble
	defer func() { gp.bubble = old }()
	gp.bubble = nil
	atomic.Store(entered, 1)
	for atomic.Load(release) == 0 {
		Gosched()
	}
}

// dstPooledAlloc is the count of bytes of runtime-internal pooled structs
// allocated since activation on behalf of simulation-bubble goroutines:
// sudog/_defer by allocation type (user stack, acquireSudog/newdefer), g by
// the allgadd publication (systemstack, so only allgs-pinned g's enter — an
// allocm-created g0/gsignal also carries a bubble m.curg but can die via
// sched.freem, and counting one would break counted-implies-live; it stays
// in the recorded residual band). These bytes are excluded from the heap
// trigger counter (dstHeapAlloc, gc.md M4) because whether one is allocated
// or reused from its cross-run pool is pre-run process history — but the
// counted ones stay LIVE at every in-run mark (allgs pins its g's; sudog/
// _defer sit referenced in their caches, and clearpools leaves the central
// caches alone while a run is active), so they inflate heapMarked and,
// uncorrected, the GOGC-scaled target: a cold run that allocates 1500 g's
// carries a ~900KB larger target than a warmed rerun that reuses them,
// shifting the last cycle's boundary and its discovery tail. The trigger's
// target computation subtracts the snapshot below, so the nondeterministic
// term cancels exactly.
var dstPooledAlloc atomic.Uint64

// dstPooledGBytes is the exact bytes a fresh g contributes to heapMarked:
// the full span elemsize of its allocation. sizeof(g) has outgrown
// MinSizeForMallocHeader (512), so a fresh g is header-allocated and
// roundupsize alone returns the USER size — it subtracts the malloc header
// back out — while heapMarked counts the full elemsize: an 8-byte-per-g
// undercount, and a SILENT one (the asserted totals of
// TestDSTGCSysstackAlloc move only when a GC crossing lands inside the
// band, which the pinned shape's does not). dstFreshGHeapBytes restores
// exactness in both size regimes; TestDSTPooledGBytesExact pins it against
// the malloc arithmetic directly. Set at activation; added to
// dstPooledAlloc per allgadd of a bubble-attributed g.
var dstPooledGBytes uint64

// dstFreshGHeapBytes computes what one fresh g's allocation adds to
// heapMarked: size-class elemsize, malloc header included when the size is
// past MinSizeForMallocHeader (g is scannable, so the header regime applies
// exactly when roundupsize's !noscan branch does). Valid through the
// small-object bound (maxSmallSize - mallocHeaderSize); a g grown past 32KB
// would take malloc's large path (no inline header) and fail the
// TestDSTPooledGBytesExact pin loudly rather than drift silently.
func dstFreshGHeapBytes() uint64 {
	gsize := abi.TypeFor[g]().Size_
	rounded := uint64(roundupsize(gsize, false))
	if gsize > minSizeForMallocHeader {
		rounded += mallocHeaderSize
	}
	return rounded
}

// dstPooledMarked is dstPooledAlloc snapshotted at each mark termination
// (resetLive), i.e. the pooled bytes contained in the current heapMarked.
// The GOGC target and memory-limit crossings subtract it from
// heapMarked - dstHeapBase so both remain functions of the bubble's own SUT
// live set. Snapshotting at the same STW point that sets heapMarked keeps
// the two consistent.
var dstPooledMarked atomic.Uint64

// dstBubbleFinqFP returns the bubble-local count of finalizers queued so far
// (finqueued minus the bubble-entry baseline). It is the set-level observable
// (DST-GC-1): the GC count and the total set of discovered finalizers are
// deterministic under -race. Read at a fixed mid-run allocation it is also a
// *per-cycle* observable (how many finalizers the cycles so far discovered), which
// is deterministic too now that the trigger fires on per-object dstHeapAlloc
// (Phase 2a; TestDSTGCPerCycleDiscoveryDeterministic). Note it also counts
// pre-bubble stdlib finalizers that survive the entry GC and die in-bubble — a
// constant within one binary but build-varying, so the per-cycle test asserts
// within-build replay, not cross-build identity.
//
//go:linkname dstBubbleFinqFP
func dstBubbleFinqFP() uint64 { return finqueued - dstFinqBase.Load() }

// dstSchedRand is the per-bubble DST scheduling RNG state (splitmix64). Unlike
// the per-g streams (g.dstrand), scheduling decisions run on g0 — a system
// goroutine with no application-meaningful per-g stream — so seeded scheduling
// draws from this single dedicated stream. At GOMAXPROCS=1 the sequence of
// scheduling decisions is itself deterministic, so a single stream advanced once
// per decision is a deterministic function of the seed. It is rooted at
// activation (dstActivate) and re-rooted per synctest bubble (synctestRun), like
// the per-g tree, so a bubble's interleaving is reproducible in isolation. The
// 0x5C salt keeps it independent of the per-g root derived from the same seed.
var dstSchedRand uint64

// dstSchedRoot derives the scheduling RNG root from the DST seed, salted to be
// independent of dstBubbleRoot's per-g tree root for the same seed.
func dstSchedRoot(seed uint64) uint64 {
	return dstBubbleRoot(seed ^ 0x5C7ED000_5C7ED000)
}

// dstFaultRand is the per-bubble DST fault RNG state (splitmix64): the dedicated
// seeded stream for fault decisions (a jitter draw, later which victim / when in a
// window). Rooted at activation and re-rooted per bubble like dstSchedRand, so
// faults replay in isolation (DST-FAULT-REPLAY). Its salt makes it a stream
// INDEPENDENT of both the per-g tree and the scheduling RNG: a fault policy's draw
// count never shifts dstSchedRand's sequence, so the program's interleaving is the
// same whatever (and however often) faults draw — the stream-isolation discipline
// that keeps each policy's determinism independent of the others'. (A fault
// *changing* the execution — a longer delivery delay — is intended; only the fault
// *choices* are stream-isolated.) Unlike dstSchedRand (advanced on g0 at the
// scheduling seam, single-context), this is drawn from bubble goroutines (e.g. a
// conn's delivery push), so it is atomic: at GOMAXPROCS=1 the draws are serialized
// in the deterministic cooperative-schedule order, and the atomic supplies the
// happens-before that keeps the access -race-clean.
var dstFaultRand atomic.Uint64

// dstFaultRoot derives the fault RNG root from the DST seed, salted to be
// independent of both the per-g tree root (dstBubbleRoot) and the scheduling RNG
// root (dstSchedRoot) for the same seed.
func dstFaultRoot(seed uint64) uint64 {
	return dstBubbleRoot(seed ^ 0xFA017000_FA017000)
}

// dstFaultRandUint64 advances and returns the next fault-RNG value. Reached via
// //go:linkname from packages that inject faults (e.g. net's delivery jitter).
//
//go:linkname dstFaultRandUint64
func dstFaultRandUint64() uint64 {
	// CAS loop rather than Add: the splitmix64 increment does not fit the signed
	// delta of atomic.Uint64.Add. At GOMAXPROCS=1 with async preemption off the
	// Load→CAS window has no concurrent writer, so it succeeds first try and the
	// advance order is the deterministic cooperative-schedule order; the atomic
	// keeps it -race-clean across the per-stream locks that callers hold.
	var z uint64
	for {
		old := dstFaultRand.Load()
		z = old + 0x9e3779b97f4a7c15
		if dstFaultRand.CompareAndSwap(old, z) {
			break
		}
	}
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// dstFaultRandN returns a deterministic value in [0, n) from the fault RNG,
// advancing it; n <= 0 returns 0 WITHOUT drawing (so an inactive fault leaves the
// stream — and every later fault's draw position — untouched). Reached via
// //go:linkname.
//
//go:linkname dstFaultRandN
func dstFaultRandN(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return int64(dstFaultRandUint64() % uint64(n))
}

// dstFaultProb draws a deterministic Bernoulli decision with probability prob
// in [0, 1] from the dedicated, stream-isolated fault RNG (dstFaultRand).
// prob <= 0 returns false and prob >= 1 returns true WITHOUT drawing, so
// inactive (0) or deterministic (1) packet-fault policies leave the fault RNG
// stream untouched. Reached via //go:linkname from net's UDP datagram layer.
//
//go:linkname dstFaultProb
func dstFaultProb(prob float64) bool {
	if prob <= 0 {
		return false
	}
	if prob >= 1 {
		return true
	}
	u := float64(dstFaultRandUint64()>>11) * (1.0 / (1 << 53))
	return u < prob
}

// dstCurrentSeed returns the active simulation seed (0 outside an active run)
// without advancing any RNG stream, used for stateless deterministic hashing
// such as UDP SO_REUSEPORT 4-tuple socket selection.
//
//go:linkname dstCurrentSeed
func dstCurrentSeed() uint64 {
	return dstSeed.Load()
}

// dstSchedRandUint64 advances and returns the next scheduling-RNG value.
//
//go:nosplit
func dstSchedRandUint64() uint64 {
	dstSchedRand += 0x9e3779b97f4a7c15
	z := dstSchedRand
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	dstSchedRNGDraws++
	return z ^ (z >> 31)
}

// Per-bubble scheduling counters underpinning the system-goroutine-isolation
// invariant (see dstFindRunnable): under the Random strategy, rngDraws ==
// decisions - sysScheds — the scheduling RNG advances once per bubble-goroutine
// selection and never for a system (bubble==nil) one, so the program's
// interleaving is a pure function of the seed, independent of timing-/composition-
// varying system-goroutine activity. (Under PCT the bubble selection is priority-
// driven and draws dstSchedRand at goroutine creation, not at selection, so
// rngDraws is lower; the isolation — no system selection draws — is what matters
// and holds for both.) Reset per bubble. Read by the regression test via linkname.
var dstSchedDecisions, dstSchedSysScheds, dstSchedRNGDraws uint64

// dstSchedPrevSys records whether the previous scheduling decision picked an
// infrastructure candidate. dstFindRunnable's starvation fairness reads it: an
// infrastructure pick with a simulation candidate runnable hands the NEXT
// decision to the simulation, so a persistently-runnable foreign goroutine
// cannot starve the bubble. Pure pacing state — it decides when a simulation
// decision happens, never which goroutine it picks — so it does not need to
// replay: the simulation's decision sequence is identical however
// infrastructure picks interleave. That holds only because the sim bubble's
// drain is exempt from the alternation (dstFindRunnable's sysDrain): the
// drain is the one infra-classified goroutine with sim-visible effects, so
// pacing it would change which enabled sets the simulation's decisions see.
// Reset at activation.
var dstSchedPrevSys bool

// dstSchedOvfPuts counts puts routed to the DST order-preserving ring overflow
// (p.dstRunqOvf) this bubble. Observability for the overflow-order regression:
// the test asserts the overflow path actually fired, so the order assertion is
// not vacuously passing on a run that never overflowed.
var dstSchedOvfPuts uint64

func dstSchedStatsReset() {
	dstSchedDecisions, dstSchedSysScheds, dstSchedRNGDraws, dstSchedOvfPuts = 0, 0, 0, 0
	dstSchedSinceQuiesce = 0
	if dstSchedTraceOn {
		dstTrace = dstTraceState{}
	}
}

// Wedge diagnosis: a run whose bubble can never reach durable quiescence is
// permanently stuck in zero virtual time — the durably-blocked deadlock
// detector cannot fire (some goroutine is always runnable), the run pins P=1
// with async preemption and sysmon's retake disabled, and `go test -timeout`'s
// watchdog goroutine is starved with everything else, so without a detector
// the process wedges undiagnosed until an external kill (the hang modes
// recorded in design.md's stdio/hang-modes paragraph). Two complementary arms
// diagnose it loudly, both observation-only on healthy runs (no RNG draws, no
// allocation, no new scheduler choices — enabling them cannot perturb a
// schedule they observe):
//
//   - The QUIESCENCE arm (dstFindRunnable) counts scheduler decisions since
//     the simulation bubble last reached durable quiescence
//     (dstSchedSinceQuiesce, reset by maybeWakeLocked). A busy-poll or
//     non-durable park loop (mutex ping-pong, Gosched spin) keeps making
//     decisions but never lets the bubble quiesce, so the counter grows
//     without bound; at the limit the run fails loud, naming the runnable
//     simulation goroutines. Seed-pure: the failing decision index is a
//     deterministic function of the seed.
//   - The WALL arm (dstWedgeSysmonCheck, called from sysmon's loop) covers
//     the decision-FREE wedge the quiescence arm structurally cannot see: a
//     CALL-FREE spin loop (`for !flag.Load() {}`) never re-enters the
//     scheduler, so no in-schedule counter can advance. sysmon still runs on
//     its own M; when it observes the SAME simulation goroutine running with
//     ZERO scheduler decisions for the whole wall window, the run is wedged
//     and it throws, naming the goroutine. The wall bound is wall-clock by
//     necessity (there is no seeded event to count), but it fires only on a
//     run that made no scheduler decision at all for the entire window — a
//     state a healthy run leaves within microseconds — so no non-wedged
//     run's schedule can observe it. A goroutine inside a granted
//     inherited-file capability syscall (g.dstHostIO) is exempt: a blocked
//     capability write is a recorded LEGAL wall delay (design.md, the stdio
//     stance), indistinguishable from the same-process-consumer wedge, so
//     that sibling mode deliberately stays outside the detector.
//
// The detector cannot semantically distinguish "progress": a legitimate
// program may make tens of millions of decisions between quiescences, or
// compute call-free for a long stretch. The default bounds are therefore
// generous, and the failure message says what was observed and names the
// knob (testing/simulation Options.WedgeDecisionLimit / WedgeWallLimit).
const (
	dstWedgeDecisionsDefault = 1 << 26        // scheduler decisions since the last durable quiescence
	dstWedgeWallDefaultNs    = 60_000_000_000 // 60s of wall time with zero scheduler decisions
)

// Per-run wedge bounds, set by testing/simulation at every admitted run entry
// (the setCrashTear discipline): 0 selects the default, negative disables the
// arm. Read by the single-P scheduler and (racily, observation-only) by sysmon.
var dstWedgeDecisionLimit int64
var dstWedgeWallLimitNs int64

//go:linkname dstSetWedgeLimits
func dstSetWedgeLimits(decisions, wallNs int64) {
	dstWedgeDecisionLimit = decisions
	dstWedgeWallLimitNs = wallNs
}

// dstSchedSinceQuiesce counts scheduler decisions since the simulation bubble
// last reached durable quiescence. Incremented in dstFindRunnable (single-P,
// serialized), reset by maybeWakeLocked when the sim bubble durably quiesces
// and at bubble start (dstSchedStatsReset). Read racily by sysmon's wall arm,
// which tolerates stale values (they only delay or reset its window).
var dstSchedSinceQuiesce uint64

// dstWedgeDecisionBound resolves the quiescence arm's limit: the configured
// per-run value, the default when unset, 0 when disabled.
func dstWedgeDecisionBound() uint64 {
	switch lim := dstWedgeDecisionLimit; {
	case lim < 0:
		return 0
	case lim == 0:
		return dstWedgeDecisionsDefault
	default:
		return uint64(lim)
	}
}

// dstWedgeResolvedBoundsFP reports the wedge detector's RESOLVED per-run
// bounds — decisions and wall nanoseconds, 0 = that arm disabled — so a
// white-box pin can assert the Options resolution (0 selects the default,
// negative disables) without waiting out a disabled detector. Via //go:linkname.
//
//go:linkname dstWedgeResolvedBoundsFP
func dstWedgeResolvedBoundsFP() (decisions uint64, wallNs int64) {
	return dstWedgeDecisionBound(), dstWedgeWallBound()
}

// dstWedgeWallBound resolves the wall arm's limit: the configured per-run
// value, the default when unset, 0 when disabled. The one resolution both
// sysmon and the white-box FP read.
func dstWedgeWallBound() int64 {
	switch wall := dstWedgeWallLimitNs; {
	case wall < 0:
		return 0
	case wall == 0:
		return dstWedgeWallDefaultNs
	default:
		return wall
	}
}

// dstWedgeMon is sysmon's wall-arm observation window: the simulation
// goroutine it has watched running decision-free and since when. sysmon-only
// state (one writer).
var dstWedgeMon struct {
	gp       guintptr // observed goroutine; guintptr, not *g: sysmon runs without a P, where write barriers are prohibited (gs are never freed, and allgs keeps the referent alive)
	goid     uint64
	dec      uint64
	since    int64
	lastTick int64
}

// dstWedgeSysmonCheck is sysmon's spin-wedge watchdog (the wall arm above).
// Called on every sysmon cycle while DST is active; all reads are racy
// observations (sysmon runs without the scheduler's locks), so any mismatch
// or transient state just resets the window — the throw requires the same
// simulation goroutine observed running, with the decision counter frozen,
// across every tick of the whole window, plus a locked confirm of the
// counter, so a torn racy read can only delay detection, never fire it.
func dstWedgeSysmonCheck(now int64) {
	limit := dstWedgeWallBound()
	if limit == 0 || !dstActive() || dstSimBubble == nil {
		dstWedgeMon.gp = 0
		return
	}
	// The run pins GOMAXPROCS=1 (dstSimBubble is only set under simulation.Run),
	// so the run's sole P is allp[0].
	lock(&allpLock)
	var pp *p
	if len(allp) > 0 {
		pp = allp[0]
	}
	unlock(&allpLock)
	if pp == nil || atomic.Load(&pp.status) != _Prunning {
		dstWedgeMon.gp = 0
		return
	}
	mp := pp.m.ptr()
	if mp == nil {
		dstWedgeMon.gp = 0
		return
	}
	gp := mp.curg
	if gp == nil || !gp.dstSimG || gp.dstHostIO || readgstatus(gp)&^_Gscan != _Grunning {
		dstWedgeMon.gp = 0
		return
	}
	goid := gp.goid
	dec := dstSchedSinceQuiesce + dstSchedDecisions // any movement in either resets the window
	// A large gap between sysmon ticks means the whole PROCESS was stopped —
	// SIGSTOP, a debugger attach, a hypervisor pause — not that the goroutine
	// spun: CLOCK_MONOTONIC keeps advancing across such stops, so counting the
	// gap would fire the detector on a healthy run someone paused. Restart the
	// window instead; a real wedge keeps the P busy, sysmon awake (≤10ms
	// ticks), and re-accumulates the whole window from live observations.
	lastTick := dstWedgeMon.lastTick
	dstWedgeMon.lastTick = now
	if dstWedgeMon.gp.ptr() != gp || dstWedgeMon.goid != goid || dstWedgeMon.dec != dec ||
		lastTick == 0 || now-lastTick > 1_000_000_000 {
		dstWedgeMon.gp.set(gp)
		dstWedgeMon.goid = goid
		dstWedgeMon.dec = dec
		dstWedgeMon.since = now
		return
	}
	if now-dstWedgeMon.since < limit {
		return
	}
	// Locked confirm: the racy per-tick reads agreed all window; re-read the
	// counters under sched.lock so a torn read cannot have masked progress.
	lock(&sched.lock)
	confirmed := dstSchedSinceQuiesce+dstSchedDecisions == dec
	unlock(&sched.lock)
	if !confirmed || mp.curg != gp || !dstActive() {
		dstWedgeMon.gp = 0
		return
	}
	printlock()
	print("DST-WEDGE: simulation goroutine ", goid, " has been running for ",
		(now-dstWedgeMon.since)/1_000_000, " ms without a single scheduler decision.\n")
	print("The run pins GOMAXPROCS=1 and disables preemption, so a bubble goroutine that neither blocks,\n")
	print("yields, nor calls into the scheduler — a call-free spin loop such as `for !flag.Load() {}` —\n")
	print("wedges the whole process: no other goroutine can ever run and virtual time cannot advance.\n")
	print("Production Go completes such loops via async preemption; under the simulation they are a hang\n")
	print("(design.md, hang modes). If this goroutine is legitimate long call-free computation, raise\n")
	print("testing/simulation Options.WedgeWallLimit.\n\n")
	goroutineheader(gp)
	print("\tstack unavailable: the goroutine is running preemption-free on another thread\n")
	if f := findfunc(gp.startpc); f.valid() {
		print("\tstarted at: ", funcname(f), "\n")
	}
	printcreatedby(gp)
	printunlock()
	throw("DST-WEDGE: bubble goroutine perpetually runnable (call-free spin)")
}

// DST seeded-decision trace: a default-off, observation-only diagnostic that
// quantifies how much of the seed's entropy reaches each seeded
// schedule-bearing choice site (the design.md control-surface rows), per run.
// It records, per decision: the site, the candidate-set size, and the chosen
// index — folded into fixed-size histograms and a per-site running FNV-1a
// hash of the decision stream (the scheduler site's hash is a whole-run
// schedule fingerprint; two runs with equal fingerprints made the same
// scheduling decisions). Recording draws no RNG value, allocates nothing, and
// takes no lock, so enabling it cannot perturb the schedule it observes —
// pinned by the determinism package's trace-neutrality test. Off by default;
// the only cost when off is one global-bool branch at sites that are already
// DST-gated (untagged builds fold the whole path away with dstActive). Enabled
// via the white-box dstSchedTraceSetFP linkname, before a run; state resets at
// bubble start (dstSchedStatsReset), so a run's readout never mixes with a
// prior run's. Coverage bound: the scheduler site records the seeded Random
// and PCT selections only — the Scheduled (exploration replay) strategy's
// picks are prefix-driven, not seeded, and are not recorded; the select and
// timer sites record under every strategy.
const (
	dstTraceSiteSched  = 0 // dstSchedSelect: which simulation candidate proceeds
	dstTraceSiteSelect = 1 // select poll-order shuffle: per-case insertion draw
	dstTraceSiteTimer  = 2 // fake-timer same-deadline tie-break key
	dstTraceNumSites   = 3

	// dstTraceMaxN caps the histogram axes: candidate-set sizes and chosen
	// indices at or above the cap share the top bucket. The timer site draws a
	// 32-bit tie-break KEY, not an index; it is recorded with n=dstTraceMaxN
	// and the key's low three bits as an 8-bucket uniformity histogram.
	dstTraceMaxN = 8

	// Scheduler-site prefix fingerprints are snapshotted at decision counts
	// 1<<0 .. 1<<(dstTracePrefixK-1): distinct-prefix counts across a seed
	// sweep measure how early schedules diverge.
	dstTracePrefixK = 21
)

var dstSchedTraceOn bool

type dstTraceState struct {
	hash [dstTraceNumSites]uint64
	// xorIdent is the order-INDEPENDENT fold (xor of idents) per site: two
	// runs whose per-goroutine draw multisets are identical have equal
	// xorIdent even when the schedule interleaves the draws differently, so
	// a cross-seed sweep can detect a choice site whose seeded stream is
	// frozen (seed-invariant) behind schedule-order noise that still varies
	// the order-dependent hash.
	xorIdent [dstTraceNumSites]uint64
	prefix   [dstTracePrefixK]uint64
	ndec     [dstTraceNumSites]uint64
	forced   [dstTraceNumSites]uint64 // decisions with candidate-set size <= 1 (no freedom)
	multi    [dstTraceNumSites]uint64 // decisions with candidate-set size >= 2
	count    [dstTraceNumSites][dstTraceMaxN + 1][dstTraceMaxN]uint64
}

var dstTrace dstTraceState

// dstTraceRecord folds one seeded decision into the trace. ident is a stable
// identity for the choice (the chosen goroutine's creation sequence at the
// scheduler site; the raw draw elsewhere) hashed alongside (n, chosen). Pure
// arithmetic on package globals: no allocation, no locks, no RNG draws —
// serialized by the single-P DST regime like the counters above.
//
//go:nosplit
func dstTraceRecord(site int, n, chosen uint32, ident uint64) {
	const prime = 0x100000001b3
	h := dstTrace.hash[site]
	h = (h ^ uint64(n)) * prime
	h = (h ^ uint64(chosen)) * prime
	h = (h ^ ident) * prime
	dstTrace.hash[site] = h
	dstTrace.xorIdent[site] ^= ident
	dstTrace.ndec[site]++
	if n <= 1 {
		dstTrace.forced[site]++
	} else {
		dstTrace.multi[site]++
	}
	nb := n
	if nb > dstTraceMaxN {
		nb = dstTraceMaxN
	}
	cb := chosen
	if cb >= dstTraceMaxN {
		cb = dstTraceMaxN - 1
	}
	dstTrace.count[site][nb][cb]++
	if site == dstTraceSiteSched {
		if d := dstTrace.ndec[site]; d&(d-1) == 0 {
			k := 0
			for uint64(1)<<k < d {
				k++
			}
			if k < dstTracePrefixK {
				dstTrace.prefix[k] = h
			}
		}
	}
}

// dstSchedTraceSetFP enables or disables the seeded-decision trace. Set it
// before simulation.Run; per-run state resets at bubble start. White-box
// diagnostic surface (testing/simulation/determinism), via //go:linkname.
//
//go:linkname dstSchedTraceSetFP
func dstSchedTraceSetFP(on bool) { dstSchedTraceOn = on }

// dstSchedTraceSummaryFP reads a site's per-run totals. Via //go:linkname.
//
//go:linkname dstSchedTraceSummaryFP
func dstSchedTraceSummaryFP(site int) (hash, xorIdent, ndec, forced, multi uint64) {
	if site < 0 || site >= dstTraceNumSites {
		return 0, 0, 0, 0, 0
	}
	return dstTrace.hash[site], dstTrace.xorIdent[site], dstTrace.ndec[site], dstTrace.forced[site], dstTrace.multi[site]
}

// dstSchedTracePrefixFP reads the scheduler-site fingerprint after 1<<k
// decisions (0 if the run made fewer). Via //go:linkname.
//
//go:linkname dstSchedTracePrefixFP
func dstSchedTracePrefixFP(k int) uint64 {
	if k < 0 || k >= dstTracePrefixK {
		return 0
	}
	return dstTrace.prefix[k]
}

// dstSchedTraceCountFP reads one histogram cell: decisions at site with
// candidate-set-size bucket n choosing index bucket chosen. Via //go:linkname.
//
//go:linkname dstSchedTraceCountFP
func dstSchedTraceCountFP(site, n, chosen int) uint64 {
	if site < 0 || site >= dstTraceNumSites || n < 0 || n > dstTraceMaxN || chosen < 0 || chosen >= dstTraceMaxN {
		return 0
	}
	return dstTrace.count[site][n][chosen]
}

//go:linkname dstSchedOvfPutsFP
func dstSchedOvfPutsFP() uint64 { return dstSchedOvfPuts }

// dstSimMainPrioFP returns the active simulation bubble's main goroutine PCT priority
// (0 if none / not PCT). A test asserts it is nonzero under PCT — bubble.main is created
// before the bubble is claimed, so it must still be assigned a priority. Via //go:linkname.
//
//go:linkname dstSimMainPrioFP
func dstSimMainPrioFP() int64 {
	if dstSimBubble != nil && dstSimBubble.main != nil {
		return dstSimBubble.main.dstPrio
	}
	return 0
}

//go:linkname dstSchedStatsFP
func dstSchedStatsFP() (decisions, sysScheds, rngDraws uint64) {
	return dstSchedDecisions, dstSchedSysScheds, dstSchedRNGDraws
}

// dstSchedRandPeekFP reads the scheduling RNG state without advancing it, so a
// test can assert that fault-RNG draws leave the scheduling stream untouched
// (stream isolation — DST-FAULT-REPLAY). Reached via //go:linkname.
//
//go:linkname dstSchedRandPeekFP
func dstSchedRandPeekFP() uint64 { return dstSchedRand }

// dstSchedRandn returns a deterministic value in [0,n) from the scheduling RNG,
// advancing it. Used by the random strategy at the unified scheduling choice
// point (dstFindRunnable) to pick which runnable goroutine proceeds next.
//
//go:nosplit
func dstSchedRandn(n uint32) uint32 {
	return uint32((uint64(uint32(dstSchedRandUint64())) * uint64(n)) >> 32)
}

// Scheduling strategy under DST. The unified seam (dstFindRunnable) consults the
// active strategy to choose which runnable goroutine proceeds next. Random is the
// default (Seq 5a); PCT (Seq 5b) is the priority-based directed search. The kind
// and parameters are set once per dst.Run via dstSetSchedStrategy (before the
// bubble starts) and are constant for the run; the per-bubble *state* (PCT step
// counter, change points, goroutine priorities) re-roots per bubble in
// synctestRun, like dstSchedRand, so a run reproduces in isolation.
const (
	dstSchedRandom uint8 = iota
	dstSchedPCT
	dstSchedScheduled // follow an explicit schedule prefix (exhaustive / DPOR exploration); see dst_explore.go
)

var (
	dstSchedKind uint8 // dstSchedRandom | dstSchedPCT
	dstPCTDepth  int32 // PCT bug depth d (>=1)
	dstPCTSteps  int32 // PCT step-count estimate K (change points fall in [1,K])
)

// dstSetSchedStrategy selects the scheduling strategy for the next dst.Run. Called
// by testing/simulation.RunWith before activation; Run (no options) leaves the default
// random strategy.
//
//go:linkname dstSetSchedStrategy
func dstSetSchedStrategy(kind uint8, depth, steps int32) {
	dstSchedKind = kind
	dstPCTDepth = depth
	dstPCTSteps = steps
}

// dstPCTMaxDepth bounds the change-point arrays so PCT state is fixed-size (no
// allocation that could perturb GC). Public validation rejects larger depths;
// the runtime throws if an internal caller violates that bound.
const dstPCTMaxDepth = 16

// dstPCT is the per-bubble PCT scheduler state. Priorities live per goroutine
// (g.dstPrio); this holds the global step counter and the d-1 change points.
type dstPCTState struct {
	step      uint32                 // scheduling decisions taken so far this bubble
	nchange   int32                  // number of active change points (d-1)
	changeAt  [dstPCTMaxDepth]uint32 // step indices at which a deprioritization fires
	changeLow [dstPCTMaxDepth]int64  // the low priority assigned at each change point
	applied   [dstPCTMaxDepth]bool   // whether each change point has fired
}

var dstPCT dstPCTState

// dstPCTBase is the floor for randomly-assigned goroutine base priorities, kept
// well above the change-point low band (1..d-1) so any deprioritized goroutine
// sorts below every not-yet-deprioritized one.
const dstPCTBase = 1 << 20

// dstSchedRootPCT re-roots the PCT state for a new bubble: it (re)assigns the
// d-1 change points to random steps in [1,K] with descending low priorities, and
// resets the step counter. Called from synctestRun under dstActive when PCT is
// the active strategy, after dstSchedRand is rooted.
func dstSchedRootPCT() {
	d := dstPCTDepth
	if d < 1 {
		d = 1
	}
	if d > dstPCTMaxDepth {
		throw("dst: PCT depth exceeds runtime capacity")
	}
	k := dstPCTSteps
	if k < 1 {
		k = 1
	}
	dstPCT = dstPCTState{nchange: d - 1}
	for i := int32(0); i < d-1; i++ {
		// A change point at a random step in [1,K]; low priority i+1 (in 1..d-1,
		// all below dstPCTBase). Distinctness of steps is not required for the
		// probabilistic guarantee.
		dstPCT.changeAt[i] = 1 + dstSchedRandn(uint32(k))
		dstPCT.changeLow[i] = int64(i + 1)
	}
}

// dstPCTAssignPrio gives a freshly created goroutine a random base priority in
// [dstPCTBase, dstPCTBase+2^31), inducing a random total order (ties broken by
// goid). Drawn from the scheduling RNG (not the per-g stream): priority is a
// scheduling property, and the creation order is deterministic, so the draw
// sequence is deterministic. Called from newproc1 under DST when PCT is active.
func dstPCTAssignPrio(newg *g) {
	newg.dstPrio = dstPCTBase + int64(dstSchedRandUint64()&0x7fffffff)
}

// Simulated process identity. Under DST the testing/simulation package fixes
// os.Getpid and os.Hostname to deterministic values, closing the determinism
// hole a SUT that reads pid/hostname (for node IDs, temp names, pid-seeded RNGs)
// would otherwise have: the real machine's pid/hostname vary per run and per host.
//
// Identity splits by ownership (docs/dst/faults.md "Per-process identity"):
// hostname and NumCPU are per-HOST, pid is per-PROCESS. These globals hold the
// run-wide *defaults* — set by dstSetSimEnv *before* dstActivate from
// testing/simulation Options: dstSimHostname is host 0's hostname, dstSimNumCPU the
// default NumCPU, dstSimPID the root (host-0/proc-0 driver) pid and the base of the
// per-process pid counter. Per-host overrides live in dstHostIdent (keyed by
// g.dstHost); the per-process pid lives on g.dstPid. dstSimEnvSet is false on the
// white-box dstActivate path (no public Run), so the real identity is returned
// there. The remaining identity (ppid, uid/gid, the current user) is fixed to the
// deterministic constants below, which testing/simulation documents.
var (
	dstSimPID      int
	dstSimHostname string
	dstSimNumCPU   int // default simulated runtime.NumCPU(); 0 leaves NumCPU real
	dstSimEnvSet   bool
)

// dstHostIdentity is a host's simulated identity: its os.Hostname and
// runtime.NumCPU (0 = use the run default dstSimNumCPU). Per-host so co-located
// processes share a hostname/NumCPU while different hosts can differ.
type dstHostIdentity struct {
	hostname string
	numcpu   int
	set      bool
}

// dstHostIdentTable is the per-host identity vector, indexed by host id (slot 0 is
// unused — host 0 uses the run defaults). It is immutable once published: Host
// installs a new copy via a CAS on dstHostIdent, so reads (os.Hostname,
// runtime.NumCPU) are lock-free atomic loads with no per-g string storage and no
// runtime lock. The string lives in this one process-global table, not on every g.
type dstHostIdentTable struct {
	ent []dstHostIdentity
}

// dstHostIdent publishes the current per-host identity table. nil between runs and
// until the first Host declares identity. Reset to nil at dstSetSimEnv.
var dstHostIdent atomic.Pointer[dstHostIdentTable]

// dstSimPidNext is host 0's per-process pid allocator cursor; declared hosts
// (host > 0) carry their own per-(host, boot) cursor in dstHostClockEntry.pidNext.
// Reset to the root pid (dstSimPID) at dstSetSimEnv, so the first Process on each
// host boot gets root pid + 1.
var dstSimPidNext atomic.Int32

// dstPidKey uniquely names a kernel-visible pid on one simulated machine.
type dstPidKey struct {
	host uint32
	pid  int32
}

// dstPidLive is the simulated pid registry: presence = live, consulted by
// syscall.Kill(pid, 0) and the /proc surface. The root pid is live on every
// host for the run; Process pids are live on their owning host for the dynamic
// extent of their body. Each entry carries the INCARNATION's identity — its
// owning (host, boot), unique invocation slot, procfs starttime, and pid
// namespace — so a reused pid (Options.PIDMax or host reboot) serves its new
// process's identity, never its predecessor's. The maps are copy-on-write:
// readers get an immutable snapshot and writers publish a new table.
type dstPidLiveTable struct {
	live   map[dstPidKey]dstPidEntry
	bySlot map[uint32]dstPidKey
}

// dstPidEntry is one live incarnation's kernel-visible identity.
type dstPidEntry struct {
	host  uint32 // owning simulated host id (0 = root/default host)
	boot  uint64 // owning host's boot count when this process incarnation started
	slot  uint32 // unique Process invocation slot (0 = root pid)
	start uint64 // procfs field-22 starttime: USER_HZ (100) ticks since the OWNING host's boot, at process start
	ns    uint32 // pid-namespace id (dstRootPidNS = the root namespace)
}

var dstPidLive atomic.Pointer[dstPidLiveTable]

const (
	dstMaxSimPID = 1<<31 - 1
	// dstRootPidNS is the root pid namespace's inode identity, the namespace
	// every process is in unless ProcessWith names another. Namespaces are
	// SIBLINGS partitioning kill/procfs visibility over one global pid space
	// (design.md, pid namespaces).
	dstRootPidNS = 1
	// dstPidWrapFloor is where a bounded allocation wraps to: pid 1 is the
	// simulated init/ppid, so the allocatable space is [2, PIDMax] — the
	// kernel's RESERVED_PIDS floor collapsed to the one reserved identity the
	// simulation models.
	dstPidWrapFloor = 2
	// dstUserHZTickNS converts host uptime to procfs starttime ticks: USER_HZ
	// is 100 on Linux, one tick per 10ms.
	dstUserHZTickNS = 10_000_000
)

// dstSimPidMax is Options.PIDMax: 0 = unbounded monotonic allocation (panic at
// pid-field exhaustion), > 0 = kernel pid_max semantics (wrap into
// [dstPidWrapFloor, PIDMax], skip live pids). Set with the rest of the env.
var dstSimPidMax atomic.Int32

// Fixed simulated identity returned during a run for the parts testing/simulation
// does not make configurable. Deterministic constants so a SUT that derives state
// from them (file modes, default config/data dirs, uid-keyed maps) replays
// identically. uid/gid are a single int source of truth — os/user formats the
// string forms it reports via strconv.Itoa, so os.Getuid and os/user.Current
// cannot disagree. uid/gid are a distinctive value (not the ubiquitous 1000) so
// the simulated identity is observably an override rather than coinciding with a
// host's first interactive user.
const (
	dstSimPPID     = 1
	dstSimUID      = 7777
	dstSimGID      = 7777
	dstSimUsername = "sim"
	dstSimUserName = "sim" // full ("GECOS") name
	dstSimHomeDir  = "/home/sim"
)

var dstEnvDispatchGate atomic.Uint32

// dstSetSimEnv records the simulated process identity for the next run. Called by
// testing/simulation.run before dstActivate; cleared by dstClearSimEnv on return.
//
//go:linkname dstSetSimEnv
func dstSetSimEnv(hostname string, pid, numcpu, pidmax int) {
	dstSimHostname = hostname
	dstSimPID = pid
	dstSimNumCPU = numcpu
	dstSimEnvSet = true
	// Fresh per-host table; pid counter based at the root pid so the first process
	// gets root pid + 1; fresh per-process allocation table. All reset here (start of
	// run) rather than at clear so a re-run starts clean even if a prior run's defer
	// was skipped.
	dstHostIdent.Store(nil)
	dstSimPidNext.Store(int32(pid))
	dstSimPidMax.Store(int32(pidmax))
	dstPidLiveReset(int32(pid))
	dstProcAlloc.Store(nil)
	dstHostClock.Store(nil)
	dstFakeTimersReset()
}

// dstClearSimEnv stops simulating process identity (run end).
//
//go:linkname dstClearSimEnv
func dstClearSimEnv() {
	dstSimEnvSet = false
	dstSimHostname = ""
	dstSimPID = 0
	dstSimNumCPU = 0
	dstHostIdent.Store(nil)
	dstSimPidNext.Store(0)
	dstSimPidMax.Store(0)
	dstPidLiveReset(0)
	dstProcAlloc.Store(nil)
	dstHostClock.Store(nil)
	dstFakeTimersReset()
}

// dstPidLivePublishRace and dstPidLiveLoadRace bracket every publish/load of
// dstPidLive for the race detector: the table pointer moves through
// runtime-internal atomics, which carry no TSan happens-before annotation,
// while map operations inside the table do fire race hooks.
func dstPidLivePublishRace() {
	if raceenabled {
		if gp := getg(); gp == gp.m.curg && gp.racectx != 0 {
			racereleasemerge(unsafe.Pointer(&dstPidLive))
		}
	}
}

func dstPidLiveLoadRace() {
	if raceenabled {
		if gp := getg(); gp == gp.m.curg && gp.racectx != 0 {
			raceacquire(unsafe.Pointer(&dstPidLive))
		}
	}
}

const (
	dstSlotFlagObserved       uint8 = 1 << 0
	dstSlotFlagPidQueried     uint8 = 1 << 1
	dstSlotFlagChildPublished uint8 = 1 << 2

	dstPidBitDirtyStep uint8 = 1 << 0
)

type dstSlotExitEntry struct {
	slot  uint32
	flags uint8
}

// dstObservedSlots tracks per-invocation slot PID observation and export state
// for pre-exit scheduling yields. Overflow beyond buf uses off-heap sysAlloc
// storage (ext stored as uintptr with zero Go pointers) so updates under leaf
// dstObservedSlots.lock never enter mallocgc, never violate runtime lock
// ordering, and never perturb bubble GC heap accounting.
var dstObservedSlots struct {
	lock     mutex
	epoch    uint64
	count    int
	ext      uintptr
	extCap   int
	childPub atomic.Uint32
	buf      [64]dstSlotExitEntry
}

//go:nosplit
func dstObservedSlotsSliceLocked() []dstSlotExitEntry {
	if dstObservedSlots.ext != 0 {
		return unsafe.Slice((*dstSlotExitEntry)(unsafe.Pointer(dstObservedSlots.ext)), dstObservedSlots.extCap)
	}
	return dstObservedSlots.buf[:]
}

//go:nosplit
func dstUpdateSlotExitFlags(slot uint32, addFlags, clearFlags uint8, requireExistingMask uint8) {
	epoch := dstRunEpoch.Load()
	lock(&dstObservedSlots.lock)
	if dstObservedSlots.epoch != epoch {
		dstObservedSlots.epoch = epoch
		dstObservedSlots.count = 0
		dstObservedSlots.childPub.Store(0)
	}
	entries := dstObservedSlotsSliceLocked()
	for i := 0; i < dstObservedSlots.count; i++ {
		if entries[i].slot == slot {
			if requireExistingMask != 0 && entries[i].flags&requireExistingMask == 0 {
				unlock(&dstObservedSlots.lock)
				return
			}
			prev := entries[i].flags
			next := (prev &^ clearFlags) | addFlags
			entries[i].flags = next
			if prev&dstSlotFlagChildPublished == 0 && next&dstSlotFlagChildPublished != 0 {
				dstObservedSlots.childPub.Add(1)
			} else if prev&dstSlotFlagChildPublished != 0 && next&dstSlotFlagChildPublished == 0 {
				dstObservedSlots.childPub.Add(-1)
			}
			unlock(&dstObservedSlots.lock)
			return
		}
	}
	if addFlags == 0 || requireExistingMask != 0 {
		unlock(&dstObservedSlots.lock)
		return
	}
	if dstObservedSlots.count == len(entries) {
		newCap := max(len(entries)*4, 256)
		elemSize := unsafe.Sizeof(dstSlotExitEntry{})
		p := sysAlloc(uintptr(newCap)*elemSize, &memstats.other_sys, "dst slot exit table")
		if p == nil {
			unlock(&dstObservedSlots.lock)
			throw("dst: slot exit table allocation failed")
		}
		memmove(p, unsafe.Pointer(&entries[0]), uintptr(dstObservedSlots.count)*elemSize)
		if dstObservedSlots.ext != 0 {
			sysFree(unsafe.Pointer(dstObservedSlots.ext), uintptr(dstObservedSlots.extCap)*elemSize, &memstats.other_sys)
		}
		dstObservedSlots.ext = uintptr(p)
		dstObservedSlots.extCap = newCap
		entries = unsafe.Slice((*dstSlotExitEntry)(p), newCap)
	}
	entries[dstObservedSlots.count] = dstSlotExitEntry{slot: slot, flags: addFlags}
	dstObservedSlots.count++
	if addFlags&dstSlotFlagChildPublished != 0 {
		dstObservedSlots.childPub.Add(1)
	}
	unlock(&dstObservedSlots.lock)
}

func dstCoarsePidID(host uint32, pid int32) uintptr {
	return 3073 + (uintptr(host)*131+uintptr(uint32(pid))*31+^uintptr(1))%512
}

// dstNoteSlotObserved records that a peer goroutine outside slot observed
// slot's PID or task-scoped /proc state during the current run, so normal
// Process exit executes a pre-teardown scheduling yield before unregistering
// slot's PID.
//
//go:linkname dstNoteSlotObserved
func dstNoteSlotObserved(slot uint32) {
	if slot == 0 || !dstSimIdentityActive() {
		return
	}
	if getg().dstProcSlot == slot {
		dstNoteSelfPidQueried()
		return
	}
	dstUpdateSlotExitFlags(slot, dstSlotFlagObserved, 0, 0)
}

func dstClearSlotObserved(slot uint32) {
	if slot == 0 {
		return
	}
	epoch := dstRunEpoch.Load()
	lock(&dstObservedSlots.lock)
	if dstObservedSlots.epoch != epoch {
		unlock(&dstObservedSlots.lock)
		return
	}
	entries := dstObservedSlotsSliceLocked()
	for i := 0; i < dstObservedSlots.count; i++ {
		if entries[i].slot == slot {
			if entries[i].flags&dstSlotFlagChildPublished != 0 {
				dstObservedSlots.childPub.Add(-1)
			}
			last := dstObservedSlots.count - 1
			entries[i] = entries[last]
			entries[last] = dstSlotExitEntry{}
			dstObservedSlots.count = last
			break
		}
	}
	unlock(&dstObservedSlots.lock)
}

func dstSlotNeedsExitYield(slot uint32, dirtyStep bool) bool {
	if slot == 0 || !dstActive() {
		return false
	}
	epoch := dstRunEpoch.Load()
	lock(&dstObservedSlots.lock)
	if dstObservedSlots.epoch != epoch {
		unlock(&dstObservedSlots.lock)
		return false
	}
	entries := dstObservedSlotsSliceLocked()
	var flags uint8
	for i := 0; i < dstObservedSlots.count; i++ {
		if entries[i].slot == slot {
			flags = entries[i].flags
			break
		}
	}
	unlock(&dstObservedSlots.lock)
	if flags&dstSlotFlagObserved != 0 {
		return true
	}
	return flags&dstSlotFlagPidQueried != 0 && (dirtyStep || flags&dstSlotFlagChildPublished != 0)
}

func dstPidLiveReset(root int32) {
	lock(&dstObservedSlots.lock)
	dstObservedSlots.epoch = 0
	dstObservedSlots.count = 0
	dstObservedSlots.childPub.Store(0)
	unlock(&dstObservedSlots.lock)
	dstPidLivePublishRace()
	if root > 0 {
		// The root process is in the root namespace and started at its
		// machine's boot: starttime 0 — the run body's machine boots at the
		// run epoch (the uptime clocks' origin).
		dstPidLive.Store(&dstPidLiveTable{
			live: map[dstPidKey]dstPidEntry{
				{host: 0, pid: root}: {host: 0, boot: 1, slot: 0, start: 0, ns: dstRootPidNS},
			},
		})
	} else {
		dstPidLive.Store(nil)
	}
}

// dstSetHostIdent records host's simulated hostname and NumCPU (numcpu 0 = use the
// run default), called by testing/simulation.Host. It publishes a new immutable
// table via a CAS loop, so concurrent Host declarations on different hosts cannot
// lose an update and readers stay lock-free. Reached via //go:linkname.
//
//go:linkname dstSetHostIdent
func dstSetHostIdent(host uint32, hostname string, numcpu int) {
	for {
		old := dstHostIdent.Load()
		n := int(host) + 1
		if old != nil && len(old.ent) > n {
			n = len(old.ent)
		}
		ent := make([]dstHostIdentity, n)
		if old != nil {
			copy(ent, old.ent)
		}
		ent[host] = dstHostIdentity{hostname: hostname, numcpu: numcpu, set: true}
		if dstHostIdent.CompareAndSwap(old, &dstHostIdentTable{ent: ent}) {
			return
		}
	}
}

// dstHostIdentFor returns host's recorded identity (host 0 and any host that never
// declared identity report not-found, so callers fall back to the run defaults). A
// lock-free atomic load of the immutable published table.
func dstHostIdentFor(host uint32) (dstHostIdentity, bool) {
	if host == 0 {
		return dstHostIdentity{}, false
	}
	t := dstHostIdent.Load()
	if t != nil && int(host) < len(t.ent) && t.ent[host].set {
		return t.ent[host], true
	}
	return dstHostIdentity{}, false
}

// dstBootHost records that host BOOTED now: its boot count bumps and its
// uptime-clock origin (raw CLOCK_MONOTONIC/CLOCK_BOOTTIME) resets to the
// current base instant. Called by testing/simulation on
// the powered-off→up edge only — a host's first declaration in the run, or its
// first Host re-declaration after CrashHost; a clock-only re-declaration of a
// live machine must NOT reach here (boot identity changing under a live process
// is a state no kernel shows). Host 0 (the driver's machine) boots implicitly
// at the run epoch and never re-boots. A no-op outside a bubble, matching the
// clock-establishment path. Reached via //go:linkname.
//
//go:linkname dstBootHost
func dstBootHost(host uint32) {
	gp := getg()
	if host == 0 || gp.bubble == nil || gp.bubble != dstSimBubble {
		return
	}
	dstHostClockEnsure(host)
	e := &dstHostClock.Load().ent[host]
	e.down.Store(false)
	e.bootCount.Add(1)
	e.bootBase.Store(gp.bubble.now)
	e.pidNext.Store(int32(dstSimPID))
}

func dstHostBootAlive(host uint32, boot uint64) bool {
	if host == 0 {
		return true
	}
	if host >= dstMaxSimHosts {
		return false
	}
	if t := dstHostClock.Load(); t != nil && t.ent[host].down.Load() {
		return false
	}
	return dstCurrentHostBootCount(host) == boot
}

// dstCurrentHostBootCount returns host's current boot count (1 for host 0 or a
// host before its first recorded boot). Reached via //go:linkname from
// testing/simulation so per-host kernel namespaces reset across reboots.
//
//go:linkname dstCurrentHostBootCount
func dstCurrentHostBootCount(host uint32) uint64 {
	if host != 0 && host < dstMaxSimHosts {
		if t := dstHostClock.Load(); t != nil {
			if c := t.ent[host].bootCount.Load(); c != 0 {
				return c
			}
		}
	}
	return 1
}

// dstHostBootIdent returns the raw material for the calling goroutine's host's
// per-boot identity (/proc/sys/kernel/random/boot_id): 128 deterministic bits
// derived from (run seed, host, boot count), plus the host and boot count for
// per-(host, boot) file identity. Constant within a boot, different per host,
// per boot, and per seed. A deterministic mix, not cryptographic randomness —
// the entropy seam is crypto/rand's. ok=false outside an active DST run.
// Reached from os's synthetic /proc support by //go:linkname.
//
//go:linkname dstHostBootIdent
func dstHostBootIdent() (hi, lo uint64, host uint32, boot uint64, ok bool) {
	seed := dstSeed.Load()
	gp := getg()
	if seed == 0 || gp.bubble == nil || gp.bubble != dstSimBubble {
		return 0, 0, 0, 0, false
	}
	host = gp.dstHost
	boot = dstCurrentHostBootCount(host)
	// Domain-separated splitmix64 chain: the constant keeps this derivation
	// disjoint from the goroutine-randomness tree rooted at the same seed.
	x := dstSplitmix64(seed ^ 0x626f6f745f696421) // "boot_id!"
	x = dstSplitmix64(x ^ uint64(host))
	x = dstSplitmix64(x ^ boot)
	hi = dstSplitmix64(x)
	lo = dstSplitmix64(x ^ 0x9e3779b97f4a7c15)
	return hi, lo, host, boot, true
}

// dstSplitmix64 is the finalizer of Steele et al.'s splitmix64: a bijective
// 64-bit mixer with full avalanche, used for deterministic identity derivation
// (not for the scheduling/randomness streams, which have their own generator).
func dstSplitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// dstPidNextForHost returns the calling host's per-(host, boot) pid allocator
// cursor, lazily seeding declared hosts from dstSimPID if not yet booted.
func dstPidNextForHost(host uint32) *atomic.Int32 {
	if host == 0 {
		return &dstSimPidNext
	}
	dstHostClockEnsure(host)
	p := &dstHostClock.Load().ent[host].pidNext
	if p.Load() == 0 && dstSimPID > 0 {
		p.CompareAndSwap(0, int32(dstSimPID))
	}
	return p
}

// dstAllocPid returns the next per-process pid on the calling goroutine's
// simulated host and current boot (deterministic: the Process call order is a
// function of the seed). Reached via //go:linkname.
//
//go:linkname dstAllocPid
func dstAllocPid() int32 {
	host := getg().dstHost
	boot := dstCurrentHostBootCount(host)
	nextPtr := dstPidNextForHost(host)
	max := dstSimPidMax.Load()
	if max == 0 {
		// Unbounded: monotonic per (host, boot), never reused within a boot,
		// panic at pid-field exhaustion.
		for {
			old := nextPtr.Load()
			if old == dstMaxSimPID {
				panic("testing/simulation: simulated pid allocation overflows OS pid field")
			}
			if nextPtr.CompareAndSwap(old, old+1) {
				return old + 1
			}
		}
	}
	// Bounded (Options.PIDMax): alloc_pid semantics per (host, boot) — scan
	// forward from this host boot's last allocation, wrap into
	// [dstPidWrapFloor, max], skip live pids on this (host, boot) (including
	// the host's root/init pid dstSimPID). The one caller (Process admission)
	// holds procTeardownMu, which also covers every registry mutation, so a
	// single snapshot is a consistent view.
	t := dstPidLive.Load()
	if t != nil {
		dstPidLiveLoadRace()
	}
	root := int32(dstSimPID)
	span := max - dstPidWrapFloor + 1
	cand := nextPtr.Load()
	for i := int32(0); i < span; i++ {
		cand++
		if cand > max || cand < dstPidWrapFloor {
			cand = dstPidWrapFloor
		}
		if t == nil {
			break // no registry: identity-off white-box run, first candidate is free
		}
		if root > 0 && cand == root {
			continue
		}
		if e, ok := t.live[dstPidKey{host: host, pid: cand}]; !ok || e.boot != boot {
			nextPtr.Store(cand)
			return cand
		}
	}
	if t == nil {
		nextPtr.Store(cand)
		return cand
	}
	// Every pid in [dstPidWrapFloor, max] is live on this host: the kernel
	// answers fork with EAGAIN here; Process has no error return, so fail loud.
	panic("testing/simulation: every pid in [2, PIDMax] is live (the kernel's fork EAGAIN); raise Options.PIDMax or let processes exit")
}

//go:linkname dstCheckPidAvailable
func dstCheckPidAvailable() {
	host := getg().dstHost
	boot := dstCurrentHostBootCount(host)
	nextPtr := dstPidNextForHost(host)
	max := dstSimPidMax.Load()
	if max == 0 {
		if nextPtr.Load() == dstMaxSimPID {
			panic("testing/simulation: simulated pid allocation overflows OS pid field")
		}
		return
	}
	// Bounded: refuse HERE, before the admission mutates anything — a failed
	// fork leaves the parent unchanged, so the refusal must precede the node
	// stamp and every intern (the same state-neutrality the unbounded
	// pre-check gives). The caller holds procTeardownMu, which covers every
	// registry mutation, so a free pid found here is still free when
	// dstAllocPid scans (its own panic is an unreachable backstop).
	t := dstPidLive.Load()
	if t == nil {
		return
	}
	dstPidLiveLoadRace()
	inRange := int32(0)
	root := int32(dstSimPID)
	if root >= dstPidWrapFloor && root <= max {
		inRange++
	}
	for k, e := range t.live {
		if k.host == host && e.boot == boot && k.pid != root && k.pid >= dstPidWrapFloor && k.pid <= max {
			inRange++
		}
	}
	if inRange >= max-dstPidWrapFloor+1 {
		// Every pid in [dstPidWrapFloor, max] is live on this host: the kernel
		// answers fork with EAGAIN here; Process has no error return, so fail loud.
		panic("testing/simulation: every pid in [2, PIDMax] is live (the kernel's fork EAGAIN); raise Options.PIDMax or let processes exit")
	}
}

// dstRegisterPid marks a simulated pid live on the admitting goroutine's host,
// recording its incarnation's identity: owning (host, boot), unique invocation
// slot, pid namespace, and procfs starttime — the host's current uptime in
// USER_HZ ticks (the caller is the admitting Process goroutine, already stamped
// with the target host and slot). Reached from testing/simulation.Process by
// //go:linkname.
//
//go:linkname dstRegisterPid
func dstRegisterPid(pid int32, ns uint32) {
	if pid <= 0 {
		return
	}
	if ns == 0 {
		ns = dstRootPidNS
	}
	gp := getg()
	gp.dstPidExitBits = 0
	host := gp.dstHost
	e := dstPidEntry{
		host: host,
		boot: dstCurrentHostBootCount(host),
		slot: gp.dstProcSlot,
		ns:   ns,
	}
	if up, ok := dstVirtualMonotonicNow(); ok && up > 0 {
		e.start = uint64(up) / dstUserHZTickNS
	}
	dstPidLiveMutate(dstPidKey{host: host, pid: pid}, &e)
}

// dstUnregisterPid marks a simulated pid dead on host: its registry entry —
// starttime, slot, and namespace included — vanishes with it, as a real /proc
// entry does. Reached from testing/simulation's exit and crash teardown by
// //go:linkname.
//
//go:linkname dstUnregisterPid
func dstUnregisterPid(host uint32, pid int32) {
	if pid <= 0 {
		return
	}
	dstPidLiveMutate(dstPidKey{host: host, pid: pid}, nil)
}

// dstPidLiveMutate publishes a new registry table with key set to *e (or
// removed, e nil) via the copy-on-write CAS loop.
func dstPidLiveMutate(key dstPidKey, e *dstPidEntry) {
	for {
		old := dstPidLive.Load()
		if old == nil {
			return
		}
		dstPidLiveLoadRace()
		cur, had := old.live[key]
		if had == (e != nil) && (e == nil || cur == *e) {
			return
		}
		nextLive := make(map[dstPidKey]dstPidEntry, len(old.live)+1)
		for k, pe := range old.live {
			nextLive[k] = pe
		}
		nextBySlot := make(map[uint32]dstPidKey, len(old.bySlot)+1)
		for s, k := range old.bySlot {
			nextBySlot[s] = k
		}
		if had && cur.slot != 0 {
			delete(nextBySlot, cur.slot)
		}
		if e != nil {
			nextLive[key] = *e
			if e.slot != 0 {
				nextBySlot[e.slot] = key
			}
		} else {
			delete(nextLive, key)
		}
		dstPidLivePublishRace()
		if dstPidLive.CompareAndSwap(old, &dstPidLiveTable{live: nextLive, bySlot: nextBySlot}) {
			if e == nil && had && cur.slot != 0 {
				dstClearSlotObserved(cur.slot)
			}
			if key.pid > 0 {
				dstCoarseRecord(dstCoarsePidID(key.host, key.pid), true)
			}
			return
		}
	}
}

// dstPidLookup returns (host, pid)'s live registry entry.
func dstPidLookup(host uint32, pid int32) (dstPidEntry, bool) {
	if pid <= 0 || !dstSimEnvSet {
		return dstPidEntry{}, false
	}
	t := dstPidLive.Load()
	if t == nil {
		return dstPidEntry{}, false
	}
	dstPidLiveLoadRace()
	e, ok := t.live[dstPidKey{host: host, pid: pid}]
	return e, ok
}

// dstPidLookupBySlot returns slot's live (key, entry) in the registry.
func dstPidLookupBySlot(slot uint32) (dstPidKey, dstPidEntry, bool) {
	if slot == 0 || !dstSimEnvSet {
		return dstPidKey{}, dstPidEntry{}, false
	}
	t := dstPidLive.Load()
	if t == nil {
		return dstPidKey{}, dstPidEntry{}, false
	}
	dstPidLiveLoadRace()
	key, ok := t.bySlot[slot]
	if !ok {
		return dstPidKey{}, dstPidEntry{}, false
	}
	e, ok := t.live[key]
	return key, e, ok
}

//go:linkname dstHostLivePIDs
func dstHostLivePIDs(host uint32) []int {
	if !dstSimEnvSet {
		return nil
	}
	t := dstPidLive.Load()
	if t == nil {
		return nil
	}
	dstPidLiveLoadRace()
	var out []int
	for k := range t.live {
		if k.host == host && k.pid > 0 {
			out = append(out, int(k.pid))
		}
	}
	return out
}

// dstPidAlive reports whether (host, pid) is live in the current simulated pid
// registry — INTERNAL harness liveness (teardown, callback ownership, restart
// admission), deliberately NOT namespace-filtered: a process dies for the
// harness regardless of who could see it through kill. The ns-scoped probe is
// dstPidKillAlive.
//
//go:linkname dstPidAlive
func dstPidAlive(host uint32, pid int32) bool {
	if pid > 0 && dstSimEnvSet && pid == int32(dstSimPID) {
		return true
	}
	e, ok := dstPidLookup(host, pid)
	return ok && e.boot == dstCurrentHostBootCount(host)
}

// dstSlotAlive reports whether Process invocation slot is still live in the
// current run's pid registry, unaffected by pid reuse on the same host or
// identical numerical pids on other hosts.
//
//go:linkname dstSlotAlive
func dstSlotAlive(slot uint32) bool {
	_, _, ok := dstPidLookupBySlot(slot)
	return ok
}

// dstCallerPidNS returns the calling goroutine's pid namespace on its current
// host: its Process invocation's namespace when running on its owning host
// boot, or the host's root namespace otherwise.
func dstCallerPidNS() uint32 {
	gp := getg()
	if gp.dstPid <= 0 || gp.dstProcSlot == 0 {
		return dstRootPidNS
	}
	callerHost := gp.dstHost
	if e, ok := dstPidLookup(callerHost, gp.dstPid); ok &&
		e.slot == gp.dstProcSlot && e.boot == dstCurrentHostBootCount(callerHost) {
		return e.ns
	}
	return dstRootPidNS
}

// dstSimIdentityActive reports whether the calling goroutine belongs to the
// active simulation's bubble with simulated process identity enabled.
// Non-bubble goroutines (test harness, background runtime workers, or foreign
// synctest bubbles) read false and retain real host identity and environment.
func dstSimIdentityActive() bool {
	return dstSimEnvSet && dstFenceActive()
}

// dstPidVisibleToCaller resolves pid from the calling bubble goroutine's
// simulated machine, current boot, and PID namespace. Every host's root/init
// process (dstSimPID) is live at starttime 0 in that host's root namespace;
// Process pids are visible only on their owning (host, boot) and namespace.
func dstPidVisibleToCaller(pid int32, observe bool) (dstPidEntry, bool) {
	if pid <= 0 || !dstSimIdentityActive() {
		return dstPidEntry{}, false
	}
	callerHost := getg().dstHost
	callerBoot := dstCurrentHostBootCount(callerHost)
	callerNS := dstCallerPidNS()
	if pid == int32(dstSimPID) {
		if callerNS != dstRootPidNS {
			return dstPidEntry{}, false
		}
		return dstPidEntry{
			host:  callerHost,
			boot:  callerBoot,
			start: 0,
			ns:    dstRootPidNS,
		}, true
	}
	e, ok := dstPidLookup(callerHost, pid)
	if !ok || e.host != callerHost || e.boot != callerBoot || e.ns != callerNS {
		return dstPidEntry{}, false
	}
	if observe && e.slot != 0 {
		dstNoteSlotObserved(e.slot)
	}
	return e, true
}

// dstPidKillAlive is the kill(pid, 0) probe: live AND visible from the
// caller's host, boot, and pid namespace. Namespaces are siblings partitioning
// visibility (design.md, pid namespaces), and simulated machines have disjoint
// kernel pid tables, so a live pid on another host or in another namespace
// answers dead — ESRCH. Reached from syscall.Kill's DST hook by //go:linkname.
//
//go:linkname dstPidKillAlive
func dstPidKillAlive(pid int32) bool {
	if pid > 0 && dstSimIdentityActive() {
		dstCoarseDep(dstCoarsePidID(getg().dstHost, pid), false)
	}
	_, ok := dstPidVisibleToCaller(pid, true)
	return ok
}

// dstTaskPidNS reports the pid-namespace identity of a resolved simulated task
// incarnation (slot != 0 for Process invocations, slot == 0 for the host's root
// process dstSimPID). Reached from os's synthetic /proc/<pid>/ns/pid support by
// //go:linkname.
//
//go:linkname dstTaskPidNS
func dstTaskPidNS(host uint32, pid int32, slot uint32, observe bool) (ns uint32, ok bool) {
	if pid <= 0 || !dstSimIdentityActive() {
		return 0, false
	}
	if slot != 0 {
		key, e, found := dstPidLookupBySlot(slot)
		if !found || key.host != host || e.boot != dstCurrentHostBootCount(host) {
			return 0, false
		}
		if observe {
			dstNoteSlotObserved(slot)
		}
		return e.ns, true
	}
	if !dstPidAlive(host, pid) {
		return 0, false
	}
	return dstRootPidNS, true
}

func dstCallbackOwnerHost(st dstCallbackStamp) (uint32, bool) {
	if st.slot == 0 && st.pid == 0 {
		if st.host == 0 {
			return 0, true
		}
		if st.epoch != dstRunEpoch.Load() {
			return 0, false
		}
		return st.host, dstHostBootAlive(st.host, st.boot)
	}
	if st.epoch != dstRunEpoch.Load() {
		return 0, false
	}
	if st.slot != 0 {
		key, _, ok := dstPidLookupBySlot(st.slot)
		return key.host, ok
	}
	return st.host, dstPidAlive(st.host, st.pid)
}

//go:linkname dstCallbacksPendingFP
func dstCallbacksPendingFP() bool {
	return finPending() || cleanupPending()
}

// dstPidStarttime reports the procfs field-22 starttime and per-run incarnation
// slot for a live simulated pid VISIBLE from the caller's host, boot, and pid
// namespace: the incarnation's recorded start instant in USER_HZ ticks since
// its host's boot and its unique slot (0 for the host's root pid). Completed
// pids have no procfs entry, and cross-host or cross-namespace pids are
// invisible. Reached from os's synthetic /proc support by //go:linkname.
//
//go:linkname dstPidStarttime
func dstPidStarttime(pid int32, observe bool) (start uint64, slot uint32, ok bool) {
	e, ok := dstPidVisibleToCaller(pid, observe)
	if !ok {
		return 0, 0, false
	}
	return e.start, e.slot, true
}

// dstCrashProcessPid marks one process invocation dead and removes its goroutine
// subtree from synctest liveness accounting. The logical process id (dstProc) is
// stable across restarts, so crash scheduling keys by the per-invocation slot
// and (host, pid): a restarted process or a process on another host with the
// same numerical pid is never suppressed with the victim.
// Reached from testing/simulation's process-teardown path by //go:linkname.
//
//go:linkname dstCrashProcessPid
func dstCrashProcessPid(host, slot uint32, pid int32) {
	if pid <= 0 {
		return
	}
	dstUnregisterPid(host, pid)
	dstMarkProcessGoroutines(host, slot, pid, false)
}

//go:linkname dstStopProcessThreads
func dstStopProcessThreads(host, slot uint32, pid int32) {
	if pid > 0 {
		dstMarkProcessGoroutines(host, slot, pid, true)
	}
}

// dstSelfCrashed reports whether the CALLING goroutine belongs to a crashed
// process invocation (the crash mark flipped its pid negative). A self-crash
// — the OOM shape: the victim's own goroutine triggers the fault — leaves the
// caller running past the mark; it must park forever instead of returning
// (dstParkCrashedSelf). Reached from testing/simulation.Crash by //go:linkname.
//
//go:linkname dstSelfCrashed
func dstSelfCrashed() bool {
	return getg().dstPid < 0
}

// dstParkCrashedSelf parks the calling goroutine forever: it belongs to a
// crashed (or exited) simulated process invocation, whose threads never run
// again — and never unwind (a killed process runs no defers; the caller
// forfeits its own by parking here). The scheduler never selects a crashed
// goroutine (dstFindRunnable drops them; the chan, sema, and sync.Cond
// notify-list dequeues skip them), so the park is permanent by construction.
// The same dequeue filters are what retire dstDeactivate's leftover parked
// members: an abandoned run's members carry this identical mark (negative
// pid), so every path that could resurrect a parked goroutine — scheduler
// selection or a wait-queue wake — keys on dstPid < 0 and refuses.
//
// The caller may or may not already carry the crash mark: a self-crash was
// marked by dstMarkProcessGoroutinesCrashed (which also settled its bubble
// accounting), while a goroutine that ESCAPED the mark inside a nested
// Process body still carries a positive pid. Mark and de-count the latter
// here, mirroring the mark path exactly — otherwise the bubble counts a
// goroutine that can never run again as running, and the run never completes.
// Reached from testing/simulation by //go:linkname.
//
//go:linkname dstParkCrashedSelf
func dstParkCrashedSelf() {
	gp := getg()
	if gp.dstPid > 0 {
		gp.dstPid = -gp.dstPid
		dstUncountCrashedRunningG(gp)
	}
	gopark(nil, nil, waitReasonDSTProcessCrashed, traceBlockForever, 1)
	throw("dst: a crashed process's goroutine resumed")
}

// dstUncountCrashedRunningG removes a just-marked, currently-RUNNING goroutine
// from its bubble's liveness accounting — the mark-then-uncount sequence
// dstMarkProcessGoroutinesCrashed performs in bulk, here for a single g. The
// mark is a PRECONDITION, asserted rather than assumed: an unmarked goroutine
// is one changegstatus still counts and the scheduler and wait-queue filters
// (dstFindRunnable, the chan and sema dequeues) still treat as live, so
// uncounting it silently would desynchronize the bubble's ledger from the set
// of goroutines that can actually run.
func dstUncountCrashedRunningG(gp *g) {
	if gp.dstPid >= 0 {
		throw("dst: uncounting a goroutine that carries no crash mark")
	}
	bubble := gp.bubble
	if bubble == nil {
		return
	}
	// The caller is running, so it counted in both totals.
	lock(&bubble.mu)
	bubble.total--
	bubble.running--
	if bubble.total < 0 {
		fatal("total < 0")
	}
	if bubble.running < 0 {
		fatal("running < 0")
	}
	wake := bubble.maybeWakeLocked()
	unlock(&bubble.mu)
	if wake != nil {
		goready(wake, 0)
	}
}

func dstSynctestRunningStatus(gp *g, status uint32) bool {
	if status == _Gdead || status == _Gdeadextra {
		return false
	}
	if status == _Gwaiting && (gp.waitreason.isIdleInSynctest() || dstDurableMutexWait(gp)) {
		return false
	}
	return true
}

// dstCrashKillsBubbleMain reports whether pid's goroutine set includes the
// bubble's main goroutine — the one running the simulation body. Killing it
// leaves the universe with no driver: the body's remaining statements (a
// test's assertions among them) never run and the bubble never completes, so
// the crash must be refused BEFORE any goroutine is marked, not diagnosed as a
// hang afterwards. It happens when a Process body runs directly on the run's
// own goroutine (`Run(f)` calling `Process(name, …)` inline) and that process
// is crashed; declaring such a process on a child goroutine
// (`go Process(name, …)`) models a crashable process faithfully.
func dstCrashKillsBubbleMain(bubble *synctestBubble, slot uint32, pid int32) bool {
	main := bubble.main
	if main == nil {
		return false
	}
	if slot > 0 {
		return main.dstProcSlot == slot
	}
	return main.dstPid == pid || main.dstPid == -pid
}

// dstPidOwnsBubbleMain reports whether a Process invocation's goroutine set
// contains the run's main goroutine. Callers pre-scan every victim with it and
// refuse BEFORE any teardown, so a multi-victim fault (a host crash) cannot
// tear part of the universe down and only then panic. The mark path keeps its
// own check as a backstop. Reached from testing/simulation by //go:linkname.
//
//go:linkname dstPidOwnsBubbleMain
func dstPidOwnsBubbleMain(slot uint32, pid int32) bool {
	bubble := dstSimBubble
	return bubble != nil && dstCrashKillsBubbleMain(bubble, slot, pid)
}

// dstHostOwnsBubbleMain reports whether the run's main goroutine belongs to host
// through its current identity or inherited entered-Host ancestry.
// Crashing that host would destroy the machine the simulation driver runs on —
// its filesystem, locks, and sockets would go while the driver kept running, a
// state no power loss produces. Reached from testing/simulation by //go:linkname.
//
//go:linkname dstHostOwnsBubbleMain
func dstHostOwnsBubbleMain(host uint32) bool {
	bubble := dstSimBubble
	return bubble != nil && bubble.main != nil && dstGoroutineBelongsToHost(bubble.main, host)
}

func dstGoroutineBelongsToHost(gp *g, host uint32) bool {
	if gp.dstHost == host {
		return true
	}
	for scope := gp.dstHostScope; scope != nil; scope = scope.parent {
		if scope.host == host {
			return true
		}
	}
	return false
}

// dstMarkHostGoroutinesCrashed deschedules permanently every goroutine belonging
// to host through its current identity or entered-Host ancestry — the machine
// lost power, so every thread on it stops, whichever
// process it belonged to. That includes the ROOT process's goroutines running a
// Host body: they are threads on the dead machine, even though the root process
// itself lives on (its pid stays live; it has goroutines on other hosts). The
// pid-keyed kill cannot express this — a host is not a process — so the host
// crash marks by host. Reached from testing/simulation.CrashHost by //go:linkname.
//
//go:linkname dstMarkHostGoroutinesCrashed
func dstMarkHostGoroutinesCrashed(host uint32) {
	bubble := dstSimBubble
	if bubble == nil {
		return
	}
	if bubble.main != nil && dstGoroutineBelongsToHost(bubble.main, host) {
		panic("testing/simulation: CrashHost would kill the run's main goroutine")
	}
	if host != 0 && host < dstMaxSimHosts {
		dstHostClockEnsure(host)
		dstHostClock.Load().ent[host].down.Store(true)
	}
	var total, running int
	var waiterCrashed bool
	var drainCrashed bool
	forEachG(func(gp *g) {
		if !gp.dstSimG || !dstGoroutineBelongsToHost(gp, host) || gp.dstPid < 0 {
			return
		}
		status := readgstatus(gp) &^ _Gscan
		gp.dstPid = -gp.dstPid
		gp.dstHostScope = nil
		if gp.dstPid == 0 {
			// A goroutine that never carried a pid still must never run again;
			// the scheduler filter keys on dstPid < 0, so give it the sentinel
			// the root pid can never take (pids are positive).
			gp.dstPid = -1
		}
		if gp == bubble.waiter {
			waiterCrashed = true
		}
		if gp == bubble.gcDrain {
			drainCrashed = true
		}
		if status == _Gdead || status == _Gdeadextra {
			return
		}
		total++
		if dstSynctestRunningStatus(gp, status) {
			running++
		}
	})
	if total == 0 && !waiterCrashed && !drainCrashed {
		return
	}
	lock(&bubble.mu)
	if waiterCrashed {
		bubble.waiter = nil // see dstMarkProcessGoroutinesCrashed
	}
	if drainCrashed {
		bubble.gcDrain = nil
		bubble.gcDrainDied = true
	}
	bubble.total -= total
	bubble.running -= running
	if bubble.total < 0 {
		fatal("total < 0")
	}
	if bubble.running < 0 {
		fatal("running < 0")
	}
	wake := bubble.maybeWakeLocked()
	unlock(&bubble.mu)
	if wake != nil {
		goready(wake, 0)
	}
}

func dstMarkProcessGoroutines(owningHost, slot uint32, pid int32, recordExitKills bool) {
	bubble := dstSimBubble
	if bubble == nil {
		return
	}
	if dstCrashKillsBubbleMain(bubble, slot, pid) {
		panic("testing/simulation: CrashProcess would kill the run's main goroutine — declare a crashable process on its own goroutine (go Process(name, f))")
	}
	var total, running int
	var waiterCrashed bool
	var drainCrashed bool
	var killed [dstMaxKilledPerProcessExit]dstKilledG
	var killedCount int
	var killedTotal int
	exitHost := owningHost
	var exitProc uint32
	forEachG(func(gp *g) {
		if !gp.dstSimG || gp.dstPid < 0 {
			return
		}
		if slot > 0 {
			if gp.dstProcSlot != slot {
				return
			}
		} else if gp.dstPid != pid {
			return
		}
		status := readgstatus(gp) &^ _Gscan
		host, proc := gp.dstHost, gp.dstProc
		seq := gp.dstSeq
		gopc := gp.gopc
		startpc := gp.startpc
		wr := gp.waitreason
		if gp.dstPid > 0 {
			gp.dstPid = -gp.dstPid
		} else {
			gp.dstPid = -1
		}
		gp.dstHostScope = nil
		if gp == bubble.waiter {
			waiterCrashed = true
		}
		if gp == bubble.gcDrain {
			drainCrashed = true
		}
		if status == _Gdead || status == _Gdeadextra {
			return
		}
		total++
		if dstSynctestRunningStatus(gp, status) {
			running++
		}
		if recordExitKills && gp != bubble.gcDrain {
			if killedTotal == 0 {
				if slot == 0 {
					exitHost = host
				}
				exitProc = proc
			}
			killedTotal++
			entry := dstKilledG{
				seq:        seq,
				gopc:       gopc,
				startpc:    startpc,
				status:     status,
				waitReason: uint8(wr),
			}
			dstInsertKilledG(&killed, &killedCount, entry)
		}
	})
	if total == 0 && !waiterCrashed && !drainCrashed {
		return
	}
	lock(&bubble.mu)
	if waiterCrashed {
		// The victim was blocked in synctest.Wait. maybeWakeLocked would hand
		// the wake to it and bump bubble.active, but the scheduler drops
		// crashed goroutines (dstFindRunnable), so nothing would ever decrement
		// active again and the bubble could never idle. A crashed waiter is not
		// waiting for anything: clear it, and let the wake fall to the root.
		bubble.waiter = nil
	}
	if drainCrashed {
		bubble.gcDrain = nil
		bubble.gcDrainDied = true
	}
	bubble.total -= total
	bubble.running -= running
	if bubble.total < 0 {
		fatal("total < 0")
	}
	if bubble.running < 0 {
		fatal("running < 0")
	}
	wake := bubble.maybeWakeLocked()
	unlock(&bubble.mu)
	if recordExitKills && killedTotal > 0 {
		dstRecordProcessExitKills(exitHost, exitProc, pid, killed[:killedCount], killedTotal)
	}
	if wake != nil {
		goready(wake, 0)
	}
}

// dstSetProcessPid stamps the calling goroutine's pid and returns the previous
// value, so testing/simulation.Process can restore it when its body returns. The
// pid inherits to child goroutines at newproc1 (the labeled subtree), so the whole
// process subtree reports one pid. Reached via //go:linkname.
//
//go:linkname dstSetProcessPid
func dstSetProcessPid(pid int32) (old int32) {
	gp := getg()
	old = gp.dstPid
	gp.dstPid = pid
	return
}

// Per-process allocation accounting (docs/dst/faults.md "Memory accounting"): each
// heap allocation by a process's goroutine adds its size-class size (elemsize) to
// the process's counter at the mallocgc hook (malloc.go), attributed to the
// allocating goroutine's process id (g.dstProc). It is allocation *flow*, not
// RSS/live-set — deterministic and -race-invariant (elemsize is, and the program's
// allocations are a function of the seed), the metric the L3 OOM fault thresholds.
//
// The table is a FIXED-size counter vector, allocated once per run and never grown.
// Fixed by design: a grow-on-demand (copy-on-write) table would mutate its shape
// while the hot path reads it on every allocation — a data race between the copy
// and concurrent declarations/reads. A stable backing array makes that race
// unrepresentable: the hot path indexes the array and does a single atomic add, and
// declarations only flip an already-present counter. Keyed by g.dstProc (the
// interned process id), so a logical process accumulates across a restart —
// faults.md attributes by dstProc; per-instance reset, if the OOM fault wants it, is
// a later increment over this seam.

// dstMaxSimProcs bounds the distinct processes (Process names) a single run may
// declare for allocation accounting. It fixes the counter table's size so the hot
// path never races a table growth; a run that declares more panics loudly (no
// silent drop), as net's routable-IP space does past its host bound. Generous:
// realistic simulations declare a handful to dozens of processes (a restart reuses
// the name's id, so restarts do not consume the budget).
const dstMaxSimProcs = 4096

// dstProcAllocTable is the per-run per-process allocation counters, indexed by
// process id (slot 0 unused: proc 0 is the un-budgeted root). Allocated once
// (dstProcAllocEnsure) and never grown, so its backing array is stable for the run.
type dstProcAllocTable struct {
	ctr [dstMaxSimProcs]atomic.Int64
}

var dstProcAlloc atomic.Pointer[dstProcAllocTable]

// dstProcAllocEnsure allocates the per-run counter table on the first Process
// declaration and bounds the process id. The table is fixed-size, so this never
// grows or copies it; concurrent first declarations each build a fresh zero table
// and CAS-publish, the losers discarding theirs (no copy → no race). Called by
// testing/simulation.Process before the process body runs. Reached via //go:linkname.
//
//go:linkname dstProcAllocEnsure
func dstProcAllocEnsure(procid uint32) {
	if procid == 0 {
		return
	}
	if procid >= dstMaxSimProcs {
		var buf [20]byte
		panic("testing/simulation: too many distinct processes for per-process allocation accounting (limit " + string(itoa(buf[:], dstMaxSimProcs)) + ")")
	}
	if dstProcAlloc.Load() == nil {
		// First Process of the run allocates the table once. This is a normal
		// in-bubble allocation (it flows through the mallocgc hook and is attributed
		// to the declaring goroutine's process, usually the root), deterministic
		// because the first Process is at a seed-deterministic point. Concurrent
		// first declarations each build a fresh zero table; the CAS losers discard
		// theirs — no copy, so no race with the hot path.
		dstProcAlloc.CompareAndSwap(nil, new(dstProcAllocTable))
	}
}

// dstProcAllocAdd attributes nbytes to process procid's counter (no-op for proc 0 or
// before the table exists). Called from the mallocgc hook under the simulation-bubble
// gate. nosplit: it runs on the allocation path; the procid < dstMaxSimProcs guard
// lets the compiler elide the array bounds check (no panicIndex on the nosplit path).
// The over-bound case cannot occur with a live table — dstProcAllocEnsure is the
// single choke point every Process passes and it panics on an over-bound id, so the
// guard here exists only to license bounds-check elision, not as a second check.
//
//go:nosplit
func dstProcAllocAdd(procid uint32, nbytes int64) {
	if procid == 0 || procid >= dstMaxSimProcs {
		return
	}
	if t := dstProcAlloc.Load(); t != nil {
		t.ctr[procid].Add(nbytes)
	}
}

// dstProcAllocBytes returns the bytes process procid has allocated this run (0 if
// none recorded). Read by tests and the OOM fault. Reached via //go:linkname.
//
//go:linkname dstProcAllocBytes
func dstProcAllocBytes(procid uint32) int64 {
	if procid == 0 || procid >= dstMaxSimProcs {
		return 0
	}
	if t := dstProcAlloc.Load(); t != nil {
		return t.ctr[procid].Load()
	}
	return 0
}

// The accessors below are read by os.Getpid/Getppid/Getuid/.../os.Hostname and
// os/user.Current (via linkname) to return the simulated identity during a run;
// the bool reports whether process identity is being simulated. runtime.NumCPU
// reads the per-host identity directly (same package).
//
// dstNoteSelfPidQueried records that the calling simulated Process discovered
// its own PID via /proc/self or /proc/thread-self while holding kernel VFS
// locks, mirroring dstSimGetpid()'s user-depth PID-query tracking without
// firing on internal runtime/FD-table dstSimGetpid() calls.
//
//go:linkname dstNoteSelfPidQueried
func dstNoteSelfPidQueried() {
	if !dstSimIdentityActive() || dstSchedKind != dstSchedScheduled {
		return
	}
	if gp := getg(); gp.dstSimG && gp.dstProcSlot != 0 {
		gp.dstPidExitBits |= dstPidBitDirtyStep
		dstUpdateSlotExitFlags(gp.dstProcSlot, dstSlotFlagPidQueried, 0, 0)
	}
}

// dstSimGetpid returns the calling goroutine's per-process pid (g.dstPid, stamped
// by Process and inherited by its subtree; the root pid for proc 0).
//
//go:linkname dstSimGetpid
func dstSimGetpid() (int, bool) {
	if !dstSimIdentityActive() {
		return 0, false
	}
	gp := getg()
	pid := int(gp.dstPid)
	if pid <= 0 {
		pid = dstSimPID
	}
	if dstSchedKind == dstSchedScheduled && gp.dstSimG && gp.dstProcSlot != 0 && gp.dstKernelDepth == 0 {
		gp.dstPidExitBits |= dstPidBitDirtyStep
		dstUpdateSlotExitFlags(gp.dstProcSlot, dstSlotFlagPidQueried, 0, 0)
	}
	return pid, true
}

// dstSimGethostname returns the calling goroutine's host hostname: its per-host
// override if the host declared one, else the run default (host 0 / unconfigured).
//
//go:linkname dstSimGethostname
func dstSimGethostname() (string, bool) {
	if !dstSimIdentityActive() {
		return "", false
	}
	// A declared host (set) reports its recorded hostname; only host 0 / an
	// undeclared host (dstHostIdentFor returns false) falls back to the run default.
	// "declared" is the single source of truth (id.set), so an explicitly-empty
	// hostname is not silently re-routed to the default.
	if id, ok := dstHostIdentFor(getg().dstHost); ok {
		return id.hostname, true
	}
	return dstSimHostname, true
}

//go:linkname dstSimGetppid
func dstSimGetppid() (int, bool) { return dstSimPPID, dstSimIdentityActive() }

//go:linkname dstSimGetuid
func dstSimGetuid() (int, bool) { return dstSimUID, dstSimIdentityActive() }

//go:linkname dstSimGetgid
func dstSimGetgid() (int, bool) { return dstSimGID, dstSimIdentityActive() }

// Effective uid/gid equal the simulated uid/gid (euid==uid, gid==egid, as in a
// non-setuid process).
//
//go:linkname dstSimGeteuid
func dstSimGeteuid() (int, bool) { return dstSimUID, dstSimIdentityActive() }

//go:linkname dstSimGetegid
func dstSimGetegid() (int, bool) { return dstSimGID, dstSimIdentityActive() }

// dstSimEnvKey returns the calling bubble goroutine's simulated (host, slot)
// environment key and whether the simulation's bubble environment is active.
// The syscall package pulls it to key its per-(host, process-invocation)
// copy-on-write environment view so multi-host root goroutines (slot 0) and
// overlapping Process invocations never share environment mutations, and
// non-bubble goroutines retain real host environment access.
//
//go:linkname dstSimEnvKey
func dstSimEnvKey() (host, slot uint32, ok bool) {
	if !dstSimIdentityActive() {
		return 0, 0, false
	}
	gp := getg()
	return gp.dstHost, gp.dstProcSlot, true
}

//go:linkname dstEnvDispatchLock
func dstEnvDispatchLock() {
	dstKernelEnter()
	for !dstEnvDispatchGate.CompareAndSwap(0, 1) {
		dstKernelExit()
		Gosched()
		dstKernelEnter()
	}
}

//go:linkname dstEnvDispatchUnlock
func dstEnvDispatchUnlock() {
	dstEnvDispatchGate.Store(0)
	dstKernelExit()
}

// dstSimUser is read by os/user.Current to return the simulated current user. It
// returns uid/gid as ints from the single source of truth; os/user formats them.
//
//go:linkname dstSimUser
func dstSimUser() (uid, gid int, username, name, home string, ok bool) {
	if !dstSimIdentityActive() {
		return 0, 0, "", "", "", false
	}
	return dstSimUID, dstSimGID, dstSimUsername, dstSimUserName, dstSimHomeDir, true
}

// dstMemLimit is the per-run deterministic bubble-local heap-growth budget
// (testing/simulation Options.MemoryLimit; 0 = no limit). Unlike GOMEMLIMIT —
// whose total-RSS semantics are not bubble-local and so not deterministic under
// DST (the scavenger is parked and total mapped memory carries process history) —
// this bounds the bubble's *own* heap growth (heapLive - dstHeapBase), which is
// deterministic, so the GC count under a memory limit is reproducible. Set before
// dstActivate, read by the heap trigger (gcTrigger.test).
var dstMemLimit int64

// dstSetMemLimit records the per-run bubble-local memory budget. Called by
// testing/simulation.run before dstActivate; reset to 0 on return.
//
//go:linkname dstSetMemLimit
func dstSetMemLimit(limit int64) { dstMemLimit = limit }

// dstNetCrossHostLatency is the per-run base (always-on) one-way latency in
// nanoseconds applied to every cross-host simulated TCP connection unless
// overridden for a direction via ConfigureLink/ConfigureLinkOneWay; 0 (the
// default, and same-host/loopback always) means instant delivery — byte-identical
// to a connection with no latency machinery. Set once before the bubble starts
// (from Options.Network.CrossHost.Latency) and reset to 0 after the run, exactly
// like dstMemLimit, so it is read-only for the run's duration and safe for the
// simulated network's bubble goroutines to read without synchronization.
var dstNetCrossHostLatency int64

// dstSetNetCrossHostLatency sets the per-run cross-host base latency. Reached via
// //go:linkname from testing/simulation's run envelope.
//
//go:linkname dstSetNetCrossHostLatency
func dstSetNetCrossHostLatency(ns int64) { dstNetCrossHostLatency = ns }

// dstNetCrossHostLatencyNs reports the per-run cross-host base latency. Reached
// via //go:linkname from net (which has no import of runtime).
//
//go:linkname dstNetCrossHostLatencyNs
func dstNetCrossHostLatencyNs() int64 { return dstNetCrossHostLatency }

// dstNetCrossHostJitter is the per-run max delivery jitter in nanoseconds for
// cross-host connections: each segment's delivery is delayed by the base latency
// plus a value drawn from [0, dstNetCrossHostJitter) from the fault RNG. 0 (the
// default, and same-host always) means no jitter. Set once before the bubble and
// reset after, like dstNetCrossHostLatency.
var dstNetCrossHostJitter int64

// dstSetNetCrossHostJitter sets the per-run cross-host jitter. Reached via
// //go:linkname from testing/simulation's run envelope.
//
//go:linkname dstSetNetCrossHostJitter
func dstSetNetCrossHostJitter(ns int64) { dstNetCrossHostJitter = ns }

// dstNetCrossHostJitterNs reports the per-run cross-host jitter. Reached via
// //go:linkname from net.
//
//go:linkname dstNetCrossHostJitterNs
func dstNetCrossHostJitterNs() int64 { return dstNetCrossHostJitter }

// dstNetCrossHostBandwidth is the per-run bandwidth limit in bytes per second for
// each cross-host connection direction: the link transmits one segment after
// another at this rate (a segment of S bytes occupies the link S/bandwidth before
// it propagates), so a receiver gets bytes no faster than the rate. 0 (the
// default, and same-host always) means unlimited. Set once before the bubble and
// reset after, like the latency/jitter globals.
var dstNetCrossHostBandwidth int64

// dstSetNetCrossHostBandwidth sets the per-run cross-host bandwidth limit. Reached
// via //go:linkname from testing/simulation's run envelope.
//
//go:linkname dstSetNetCrossHostBandwidth
func dstSetNetCrossHostBandwidth(bytesPerSec int64) { dstNetCrossHostBandwidth = bytesPerSec }

// dstNetCrossHostBandwidthBps reports the per-run cross-host bandwidth limit.
// Reached via //go:linkname from net.
//
//go:linkname dstNetCrossHostBandwidthBps
func dstNetCrossHostBandwidthBps() int64 { return dstNetCrossHostBandwidth }

// Cross-host UDP datagram packet-fault baseline (Options.Network.CrossHost).
var (
	dstNetCrossHostLoss      float64
	dstNetCrossHostDuplicate float64
	dstNetCrossHostReorder   bool
)

//go:linkname dstSetNetCrossHostPacketFaults
func dstSetNetCrossHostPacketFaults(loss, duplicate float64, reorder bool) {
	dstNetCrossHostLoss = loss
	dstNetCrossHostDuplicate = duplicate
	dstNetCrossHostReorder = reorder
}

//go:linkname dstNetCrossHostPacketFaults
func dstNetCrossHostPacketFaults() (loss, duplicate float64, reorder bool) {
	return dstNetCrossHostLoss, dstNetCrossHostDuplicate, dstNetCrossHostReorder
}

// dstNetSendBuffer is the per-run per-direction send-buffer capacity in bytes: a Write
// blocks once this many written-but-undelivered bytes are outstanding (backpressure).
// 0 means unbounded (writes never block; SendBuffer<0). dstNetRetransmitNs is the
// virtual-time horizon after which an undeliverable write/dial fails ETIMEDOUT; 0 means
// no horizon. Both resolved (defaults applied) by testing/simulation before the bubble
// and reset after, like the latency/jitter/bandwidth globals.
var (
	dstNetSendBuffer   int64
	dstNetRetransmitNs int64
)

//go:linkname dstSetNetSendBuffer
func dstSetNetSendBuffer(bytes int64) { dstNetSendBuffer = bytes }

//go:linkname dstNetSendBufferBytes
func dstNetSendBufferBytes() int64 { return dstNetSendBuffer }

//go:linkname dstSetNetRetransmitTimeout
func dstSetNetRetransmitTimeout(ns int64) { dstNetRetransmitNs = ns }

//go:linkname dstNetRetransmitTimeoutNs
func dstNetRetransmitTimeoutNs() int64 { return dstNetRetransmitNs }

// dstNetPartitionHook is net's handler for partition targeting (Partition / Heal /
// Isolate / HealHost), registered by net at init when built with -tags dst. The
// partition state and its blocked-reader wakeups live in net (next to the conns
// and with sync/chan available); runtime is only the always-linked rendezvous, so
// testing/simulation can drive partitioning without a fragile simulation->net
// linkname (net is not in a simulation binary unless the SUT uses it). The op
// codes are net's contract (see net/dst_partition.go), mirrored by the caller in
// testing/simulation; b is ignored for the host-level ops. A nil hook (net not
// linked) makes the call a no-op — a partition with no network to cut.
var dstNetPartitionHook func(op, a, b uint32)

// dstSetNetPartitionHook registers net's partition handler. Reached via
// //go:linkname from net's init.
//
//go:linkname dstSetNetPartitionHook
func dstSetNetPartitionHook(fn func(op, a, b uint32)) { dstNetPartitionHook = fn }

// dstNetPartitionOp invokes net's partition handler (no-op if net is not linked).
// Reached via //go:linkname from testing/simulation's targeting API.
//
//go:linkname dstNetPartitionOp
func dstNetPartitionOp(op, a, b uint32) {
	switch op {
	case 1: // partOpPartition
		dstRecordCausalEvent(dstCausalPartition, 0, a, b, 0, 0, 0, 0, 0, "")
	case 2: // partOpHeal
		dstRecordCausalEvent(dstCausalHealLink, 0, a, b, 0, 0, 0, 0, 0, "")
	case 3: // partOpIsolate
		dstRecordCausalEvent(dstCausalIsolateHost, 0, a, 0, 0, 0, 0, 0, 0, "")
	case 4: // partOpHealHost
		dstRecordCausalEvent(dstCausalUnisolateHost, 0, a, 0, 0, 0, 0, 0, 0, "")
	case 5: // partOpResetPair
		dstRecordCausalEvent(dstCausalResetLinkConns, 0, a, b, 0, 0, 0, 0, 0, "")
	case 7: // partOpPartitionOneWay
		dstRecordCausalEvent(dstCausalPartitionOneWay, 0, a, b, 0, 0, 0, 0, 0, "")
	case 8: // partOpPartitionRefuse
		dstRecordCausalEvent(dstCausalPartitionRefuse, 0, a, b, 0, 0, 0, 0, 0, "")
	}
	if dstNetPartitionHook != nil {
		dstNetPartitionHook(op, a, b)
	}
}

// dstNetLinkConfigHook is net's handler for per-link latency/jitter/bandwidth
// and UDP packet-fault overrides (ConfigureLink / ConfigureLinkOneWay /
// UnconfigureLink), registered by net at init when built with -tags dst. A nil
// hook (net not linked) makes the call a no-op.
var dstNetLinkConfigHook func(op, a, b uint32, latencyNs, jitterNs, bandwidthBps int64, loss, duplicate float64, reorder bool)

// dstSetNetLinkConfigHook registers net's link-policy handler. Reached via
// //go:linkname from net's init.
//
//go:linkname dstSetNetLinkConfigHook
func dstSetNetLinkConfigHook(fn func(op, a, b uint32, latencyNs, jitterNs, bandwidthBps int64, loss, duplicate float64, reorder bool)) {
	dstNetLinkConfigHook = fn
}

func dstPutUint64LE(b []byte, v uint64) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
	b[4] = byte(v >> 32)
	b[5] = byte(v >> 40)
	b[6] = byte(v >> 48)
	b[7] = byte(v >> 56)
}

// dstNetLinkConfigOp invokes net's link-policy handler (no-op if net is not linked).
// Reached via //go:linkname from testing/simulation's link configuration API.
//
//go:linkname dstNetLinkConfigOp
func dstNetLinkConfigOp(op, a, b uint32, latencyNs, jitterNs, bandwidthBps int64, loss, duplicate float64, reorder bool) {
	var flags uint8
	if reorder {
		flags |= 1
	}
	lossBits := *(*uint64)(unsafe.Pointer(&loss))
	dupBits := *(*uint64)(unsafe.Pointer(&duplicate))
	if loss != 0 {
		flags |= 2
	}
	if duplicate != 0 {
		flags |= 4
	}
	var payload [16]byte
	var str string
	if flags&(2|4) != 0 {
		dstPutUint64LE(payload[0:8], lossBits)
		dstPutUint64LE(payload[8:16], dupBits)
		str = unsafe.String(&payload[0], len(payload))
	}
	switch op {
	case 1: // linkOpSetBoth
		dstRecordCausalEvent(dstCausalConfigureLink, flags, a, b, 0, 0, latencyNs, jitterNs, bandwidthBps, str)
	case 2: // linkOpSetOneWay
		dstRecordCausalEvent(dstCausalConfigureLinkOneWay, flags, a, b, 0, 0, latencyNs, jitterNs, bandwidthBps, str)
	case 3: // linkOpClearBoth
		dstRecordCausalEvent(dstCausalUnconfigureLink, 0, a, b, 0, 0, 0, 0, 0, "")
	}
	if dstNetLinkConfigHook != nil {
		dstNetLinkConfigHook(op, a, b, latencyNs, jitterNs, bandwidthBps, loss, duplicate, reorder)
	}
}

// dstNetRunTeardownHook sweeps collected out-of-line simulated netFD rows in
// host context after a simulation bubble exits (registered by net's init).
var dstNetRunTeardownHook func()

//go:linkname dstSetNetRunTeardownHook
func dstSetNetRunTeardownHook(fn func()) { dstNetRunTeardownHook = fn }

//go:linkname dstNetRunTeardown
func dstNetRunTeardown() {
	if dstNetRunTeardownHook != nil {
		dstNetRunTeardownHook()
	}
}

// dstNetHostDeadHook is net's dead-host query: whether host is powered off
// (CrashHost'd, not yet rebooted by a Host re-declaration). Nil when net is
// not linked — then no dial exists to observe the mark, and the query reports
// alive.
var dstNetHostDeadHook func(host uint32) bool

// dstSetNetHostDeadHook registers net's dead-host query. Reached via
// //go:linkname from net's init.
//
//go:linkname dstSetNetHostDeadHook
func dstSetNetHostDeadHook(fn func(host uint32) bool) { dstNetHostDeadHook = fn }

// dstNetHostDead invokes net's dead-host query (false if net is not linked).
// Reached via //go:linkname from testing/simulation's Process guard.
//
//go:linkname dstNetHostDead
func dstNetHostDead(host uint32) bool {
	return dstNetHostDeadHook != nil && dstNetHostDeadHook(host)
}

// dstProcessTeardownHook is os's handler for all process-owned state and resources.
// dstProcessStateTeardownHook is the logical cwd/environment subset used by host
// power loss, which must not run process-exit resource cleanup. Runtime is
// the dependency-free relay so testing/simulation can drive process death without
// importing os.
var dstProcessTeardownHook func(proc uint32)
var dstProcessStateTeardownHook func(proc uint32)
var dstMappingFaultTeardownHook func(slot uint32, pid int32)

// dstSetProcessTeardownHook registers os's process resource teardown handler.
// Reached via //go:linkname from os's init.
//
//go:linkname dstSetProcessTeardownHook
func dstSetProcessTeardownHook(fn func(proc uint32)) { dstProcessTeardownHook = fn }

//go:linkname dstSetProcessStateTeardownHook
func dstSetProcessStateTeardownHook(fn func(proc uint32)) { dstProcessStateTeardownHook = fn }

var dstProcessHasResourcesHook func(proc uint32) bool
var dstNetHasProcResourcesHook func(proc uint32) bool

//go:linkname dstSetProcessHasResourcesHook
func dstSetProcessHasResourcesHook(fn func(proc uint32) bool) { dstProcessHasResourcesHook = fn }

//go:linkname dstSetNetHasProcResourcesHook
func dstSetNetHasProcResourcesHook(fn func(proc uint32) bool) { dstNetHasProcResourcesHook = fn }

func dstProcHasLiveSiblingGoroutines(proc uint32) bool {
	bubble := dstSimBubble
	if proc == 0 || bubble == nil {
		return false
	}
	cur := getg()
	found := false
	forEachG(func(gp *g) {
		if found || gp == cur || gp == bubble.gcDrain || !gp.dstSimG || gp.dstPid < 0 || gp.dstProcSlot != proc {
			return
		}
		status := readgstatus(gp) &^ _Gscan
		if status != _Gdead && status != _Gdeadextra {
			found = true
		}
	})
	return found
}

// dstProcessHasResources reports whether proc currently owns live sibling
// threads, externally observed PID/task state, or open kernel resources
// (files, roots, flocks, sockets, or listeners) whose normal-exit teardown can
// conflict with surviving peers.
//
//go:linkname dstProcessHasResources
func dstProcessHasResources(proc uint32) bool {
	gp := getg()
	dirtyStep := gp.dstProcSlot == proc && gp.dstPidExitBits&dstPidBitDirtyStep != 0
	if dstProcHasLiveSiblingGoroutines(proc) || dstSlotNeedsExitYield(proc, dirtyStep) {
		return true
	}
	if dstProcessHasResourcesHook != nil && dstProcessHasResourcesHook(proc) {
		return true
	}
	if dstNetHasProcResourcesHook != nil && dstNetHasProcResourcesHook(proc) {
		return true
	}
	return false
}

// dstProcessTeardown invokes os's resource teardown handler. Reached via
// //go:linkname from testing/simulation's process-teardown path.
//
//go:linkname dstProcessTeardown
func dstProcessTeardown(proc uint32) {
	if dstProcessTeardownHook != nil {
		dstProcessTeardownHook(proc)
	}
}

//go:linkname dstProcessStateTeardown
func dstProcessStateTeardown(proc uint32) {
	if dstProcessStateTeardownHook != nil {
		dstProcessStateTeardownHook(proc)
	}
}

//go:linkname dstSetMappingFaultTeardownHook
func dstSetMappingFaultTeardownHook(fn func(slot uint32, pid int32)) {
	dstMappingFaultTeardownHook = fn
}

func dstMappingFaultTeardown(slot uint32, pid int32) bool {
	if dstMappingFaultTeardownHook == nil {
		return false
	}
	dstMappingFaultTeardownHook(slot, pid)
	return true
}

// dstDiskFaultHook is os's disk-fault handler, registered from os's init via the
// same passthrough shape as the net hook above (os, unlike net, is always linked,
// but the indirection keeps runtime free of an os dependency and lets the off-build
// leave it nil). The op codes are os's contract (see os/dst_disk_fault.go),
// mirrored by the caller in testing/simulation; host is the victim host id, arg an
// op-specific scalar (a capacity / a latency, for the later disk-fault chunks), and
// path the per-file target (empty for host-level ops). A nil hook makes the call a
// no-op.
var dstDiskFaultHook func(op, host uint32, arg int64, path string)

// dstSetDiskFaultHook registers os's disk-fault handler. Reached via //go:linkname
// from os's init.
//
//go:linkname dstSetDiskFaultHook
func dstSetDiskFaultHook(fn func(op, host uint32, arg int64, path string)) { dstDiskFaultHook = fn }

// dstDiskFaultOp invokes os's disk-fault handler. Reached via //go:linkname from
// testing/simulation's targeting API.
//
//go:linkname dstDiskFaultOp
func dstDiskFaultOp(op, host uint32, arg int64, path string) {
	switch op {
	case 1: // diskOpFailDisk
		dstRecordCausalEvent(dstCausalFailDisk, 0, host, 0, 0, 0, 0, 0, 0, "")
	case 2: // diskOpHealDisk
		dstRecordCausalEvent(dstCausalHealDisk, 0, host, 0, 0, 0, 0, 0, 0, "")
	case 3: // diskOpFailFile
		dstRecordCausalEvent(dstCausalFailFile, 0, host, 0, 0, 0, 0, 0, 0, path)
	case 4: // diskOpHealFile
		dstRecordCausalEvent(dstCausalHealFile, 0, host, 0, 0, 0, 0, 0, 0, path)
	case 5: // diskOpLimit
		dstRecordCausalEvent(dstCausalLimitDisk, 0, host, 0, 0, 0, arg, 0, 0, "")
	case 6: // diskOpUnlimit
		dstRecordCausalEvent(dstCausalUnlimitDisk, 0, host, 0, 0, 0, 0, 0, 0, "")
	case 7: // diskOpSlow
		dstRecordCausalEvent(dstCausalSlowDisk, 0, host, 0, 0, 0, arg, 0, 0, "")
	case 9: // diskOpFailWriteback
		dstRecordCausalEvent(dstCausalFailWriteback, 0, host, 0, 0, 0, 0, 0, 0, "")
	case 10: // diskOpHealWriteback
		dstRecordCausalEvent(dstCausalHealWriteback, 0, host, 0, 0, 0, 0, 0, 0, "")
	case 11: // diskOpUnslow
		dstRecordCausalEvent(dstCausalUnslowDisk, 0, host, 0, 0, 0, 0, 0, 0, "")
	}
	if dstDiskFaultHook != nil {
		dstDiskFaultHook(op, host, arg, path)
	}
}

// dstDeactivate turns DST off. Used by testing/simulation.Run to restore normal
// behavior after a run.
//
//go:linkname dstDeactivate
func dstDeactivate() {
	dstSeed.Store(0)
	// Clear the activating goroutine's per-g root. It is the one seeded
	// goroutine that survives the run AND can still execute: bubble goroutines
	// exit with the run (gdestroy zeroes dstrand), and the seeded-but-parked
	// goroutines a recovered deadlock abandons are permanently unwakeable
	// (dstDiscardAbandonedDrainChains), so they can never reach a draw site.
	// A stale nonzero root here would pass dstReadRandom's
	// membership gate during a LATER run started by another goroutine, handing
	// this goroutine — and, via newproc1, its new children — deterministic
	// bytes derived from the PREVIOUS run's seed (INV-CRYPTO: the seeded tree
	// is the active run's own). dstDeactivate runs on the activating goroutine
	// (runLocked's defer), so this is a self-write.
	getg().dstrand = 0
	getg().dstBugRand = 0
	getg().dstTimerSeq = 0
	dstSimRootG = nil
	dstSimBubble = nil
	// Clear the simulation identity of every PARKED member goroutine the run
	// leaves behind. A run that aborts — a recovered bubble-deadlock panic, or
	// a panicking body unwound through synctest.Run — abandons durably parked
	// members that can never wake (their bubble is dead), still carrying
	// dstSimG plus this run's host/pid stamps. Host and process ids are
	// interned per run (nodeRegReset), so a LATER run reuses the same numeric
	// ids: its CrashHost/Crash fault mark would match the stale identity and
	// subtract the previous run's goroutines from the CURRENT bubble's
	// liveness ledger, driving total negative when the current run's own
	// goroutines exit ("fatal error: total < 0", reproduced by
	// TestDSTNetSameHostWriteWriteDeadlocks followed by
	// TestDSTNetSYNACKObservesHostCrash in one process). Marking them exactly
	// as a crash mark leaves its victims (negative pid, no host scope, not a
	// sim member) retires the identity for every consumer at once: fault
	// marks, scheduler classification, the wait-queue dequeue filters (chan,
	// sema, and the sync.Cond notify list — a later run signaling a shared
	// Cond must skip a leftover, not wake it into the dead bubble), and the
	// bubble ledger's changegstatus
	// guard. Only parked goroutines are touched: a member still runnable at a
	// panic-path deactivation keeps today's behavior (it is handed to the
	// normal scheduler below), and running goroutines — the caller — are the
	// caller's own state.
	forEachG(func(gp *g) {
		if gp == getg() || !gp.dstSimG {
			return
		}
		if status := readgstatus(gp) &^ _Gscan; status != _Gwaiting {
			return
		}
		gp.dstSimG = false
		gp.dstHostScope = nil
		if gp.dstPid > 0 {
			gp.dstPid = -gp.dstPid
		} else if gp.dstPid == 0 {
			// Never carried a pid: give it the sentinel no live pid takes,
			// as the host-crash mark does, so pid-keyed filters all see a
			// permanently descheduled goroutine.
			gp.dstPid = -1
		}
	})
	// Hand any goroutines still in the DST ring-overflow queue (foreign
	// goroutines can legitimately be runnable at run end) back to the normal
	// scheduler, which does not look at p.dstRunqOvf. The store above already
	// turned the put-side gate off, and at GOMAXPROCS=1 the single P belongs to
	// the M running this code, so no put can race the flush.
	dstFlushRunqOvf()
	dstReleaseDeferredFinq()
	dstReleaseDeferredCleanups()
	dstWakeBlockedCleanupWorkers()
}

// dstFlushRunqOvf moves every P's DST overflow queue to the global run queue.
// See dstDeactivate. All Ps, not just the caller's: the run executes at one
// pinned P, but a foreign GOMAXPROCS call racing run entry can procresize
// mid-run (the setters' dstActive gates are check-then-act; the re-checks
// under their STWs close the public window, but a pin-less white-box run has
// no entry verify), after which the entries' P need not be the deactivator's;
// flushing
// every P bounds that race's damage to the run that suffered it instead of
// stranding goroutines forever.
func dstFlushRunqOvf() {
	lock(&sched.lock)
	for _, pp := range allp {
		if pp == nil || pp.dstRunqOvf.empty() {
			continue
		}
		var q gQueue
		q = pp.dstRunqOvf
		pp.dstRunqOvf = gQueue{}
		globrunqputbatch(&q)
	}
	unlock(&sched.lock)
}

// dstSimBubble is the active simulation's own synctest bubble: the goroutines
// the seeded scheduler treats as the simulated program. Goroutines outside any
// bubble — and goroutines of a FOREIGN bubble (a plain synctest bubble live
// concurrently with the simulation) — are scheduled RNG-free as infrastructure
// (see firstSystemG): letting a foreign bubble consume seed draws would make
// the simulation's schedule depend on unrelated process activity, breaking
// reproduction in isolation. dstSimRootG is the goroutine that ran dstActivate; only a
// synctest bubble created BY that goroutine claims dstSimBubble (identity, not
// creation order — dstActivate's setup GCs block, so foreign bubbles can be
// created in between). Written by the simulation's own goroutine and read by
// the single-P scheduler; cooperative scheduling serializes access.
var (
	dstSimBubble *synctestBubble
	dstSimRootG  *g
)

// dstDurableMutexWait reports whether gp's wait, though not durable under
// plain synctest semantics, is durable under whole-world DST: a sync.Mutex /
// sync.RWMutex wait inside the simulation bubble. Under DST every goroutine
// that can unlock the mutex is inside the same bubble (cross-boundary mutex
// sharing is out of model — the crash soundness boundary's discipline), so a
// mutex waiter cannot be woken by anything the deterministic scheduler does
// not control: the wait is durable, virtual time may advance across it, and
// a SUT that sleeps (a SlowDisk delay, a batching window) while holding a
// lock its peers contend progresses exactly as on real hardware — where the
// non-durable classification instead froze virtual time and wedged the
// bubble. Foreign (plain synctest) bubbles keep the upstream non-durable
// semantics: their mutexes may legitimately be held by goroutines outside
// the bubble.
//
//go:nosplit
func dstDurableMutexWait(gp *g) bool {
	return dstBuild && gp.bubble != nil && gp.bubble == dstSimBubble && gp.waitreason.isMutexWait()
}

// dstCallbackEpoch returns the ownership stamp recorded on a finalizer/cleanup
// special at registration (SetFinalizer/AddCleanup): the current run epoch if
// the registering goroutine belongs to the active simulation's bubble, else 0.
// Queue-time routing (queuefinalizer, cleanupQueue.enqueue) compares the stamp
// against the then-current epoch: only a callback registered by THIS run's
// bubble goroutines is the run's own work and may run on the bubble drain;
// anything else — registered before the run, by a goroutine outside any bubble,
// by a FOREIGN synctest bubble, or by a previous run — is process-level work
// and is deferred past dstDeactivate exactly like the pre-bubble queues. The
// run's drained set is then a pure function of the run's own activity
// (reproducible in isolation); a foreign callback can never advance the drain
// goroutine's per-g RNG stream mid-run. May run on the system stack (uses
// m.curg). Folds to a constant 0 in non-dst builds.
func dstCallbackEpoch() uint64 {
	if !dstActive() {
		return 0
	}
	if gp := getg().m.curg; gp != nil && gp.bubble != nil && gp.bubble == dstSimBubble {
		return dstRunEpoch.Load()
	}
	return 0
}

// dstNextCallbackSeq returns the next per-run registration sequence for a finalizer or
// cleanup being registered by THIS run's bubble — the sibling of dstCallbackEpoch: same
// ownership gate, but a strictly increasing per-registration value the drain sorts by.
// Returns 0 for a foreign/pre-bubble registration (it is deferred, never drained, so
// its seq is unused); the run's own seqs start at 1 (dstActivate resets the counter).
func dstNextCallbackSeq() uintptr {
	if !dstActive() {
		return 0
	}
	if gp := getg().m.curg; gp != nil && gp.bubble != nil && gp.bubble == dstSimBubble {
		return dstCallbackSeq.Add(1)
	}
	return 0
}

// dstFenceActive reports whether the calling goroutine is a bubble goroutine of
// the active simulation — the predicate for the interception-boundary fences
// (raw syscalls, process spawn, signals, cgo; see design.md "The interception
// boundary"). It is true only while a run is active AND the goroutine executing
// right now belongs to the run's bubble. Everything else reads false and keeps
// full host access: the harness goroutines around the run, a foreign bubble, and
// — critically — two contexts that must never be fenced:
//
//   - A post-fork exec child. syscall.forkExec is fenced at entry, so only a
//     non-bubble goroutine ever reaches THAT fork; the child inherits that
//     goroutine's g, whose bubble is nil, so its post-fork RawSyscalls (execve,
//     dup3, close — asm and unfenced-by-construction paths aside) read false.
//     forkExec is not the only fork site — os.checkPidfd's checkClonePidfd
//     forks a CLONE_VFORK|CLONE_VM probe child whose exit_group is a fenced
//     trampoline; os keeps that probe off bubble goroutines entirely (a bubble
//     never runs the process-global pidfd sync.Once — see os/pidfd_linux.go
//     pidfdWorks), so no bubble g ever reaches it.
//   - A signal handler. getg() there is gsignal, whose bubble is nil, so the
//     runtime's own signal-context RawSyscalls are never fenced. This is why the
//     predicate reads getg() directly, not getg().m.curg (which would resolve to
//     the interrupted bubble goroutine and mis-fence the signal machinery).
//
// nosplit + alloc-free + lock-free (reads getg() and two globals only) so the
// nosplit/uintptrkeepalive raw-syscall trampolines may call it without growing
// their stack, and so it is safe from the norace post-fork child. Folds to
// constant false in non-dst builds (dstActive folds via dstBuild).
//
// The push linkname lets the syscall package pull it to fence the trampolines
// and process spawn.
//
//go:nosplit
//go:linkname dstFenceActive
func dstFenceActive() bool {
	if !dstActive() {
		return false
	}
	gp := getg()
	return gp.bubble != nil && gp.bubble == dstSimBubble
}

// dstHostDeclaredHook reports whether a simulated host id has been declared
// this run (via Host or HostWith). Registered by
// testing/simulation's init (which owns the name→id intern registry) and
// queried by net through dstHostDeclared: a dial to a routable address NO
// declared host owns must blackhole — nothing answers a SYN to an unowned
// address — rather than refuse, and net cannot import testing/simulation
// (the same always-linked-runtime relay pattern as the partition hook).
var dstHostDeclaredHook func(host uint32) bool

//go:linkname dstSetHostDeclaredHook
func dstSetHostDeclaredHook(fn func(host uint32) bool) {
	dstHostDeclaredHook = fn
}

// dstHostDeclared reports whether host is a declared simulated host. With no
// hook registered (no testing/simulation in the binary — the white-box
// activation path), every host reads declared, preserving the pre-hook
// behavior. Reached from net via //go:linkname.
//
//go:linkname dstHostDeclared
func dstHostDeclared(host uint32) bool {
	if fn := dstHostDeclaredHook; fn != nil {
		return fn(host)
	}
	return true
}

//go:linkname dstSetHostIO
func dstSetHostIO(active bool) (old bool) {
	gp := getg()
	old = gp.dstHostIO
	gp.dstHostIO = active
	return old
}

//go:nosplit
//go:linkname dstHostIOActive
func dstHostIOActive() bool {
	return dstBuild && getg().dstHostIO
}

// dstInSimBubble reports whether the calling goroutine belongs to the ACTIVE
// simulation's bubble — not merely any synctest bubble: a FOREIGN bubble
// running concurrently with a simulation is a distinct scheduling domain, and
// a fault injected from it lands at foreign-bubble timing the seed does not
// control. Reached via //go:linkname from testing/simulation's fault-caller
// guard.
//
//go:linkname dstInSimBubble
func dstInSimBubble() bool {
	gp := getg()
	return gp.bubble != nil && gp.bubble == dstSimBubble
}

// dstRefuseForeignForcedGC panics when a user-forced GC cycle is requested
// during an active simulation run from a goroutine outside the run's bubble.
// A foreign forced cycle would mark the bubble's heap — discovering its
// finalizers and weak pointers — and zero its allocation-trigger counter at a
// wall-clock instant the seed does not control; refuse loudly, like foreign
// fault injection (testing/simulation's caller-position guard). A bubble
// goroutine's runtime.GC() is sanctioned: it runs at that call's
// deterministic point in the schedule.
//
// The guard keys on dstSimEnvSet, which testing/simulation publishes before
// the activation seed store and clears after deactivation. That covers the
// whole run INCLUDING the activation stretch between the seed store and the
// bubble's creation — a foreign cycle landing there would move
// gcController.heapMarked after the dstHeapBase baseline snapshot, silently
// shifting every later trigger crossing — and exempts the white-box
// dstActivate mode (runtime tests; no simulated process env, no bubble),
// which drives its deferral protocol through runtime.GC. Callers: GC and
// goroutineLeakGC (before it arms the process-global leak-detection flag);
// debug.FreeOSMemory funnels through GC, and sysmon's forcegc is neutralized
// separately.
func dstRefuseForeignForcedGC() {
	if dstForeignForcedGC() {
		dstPanicForeignForcedGC()
	}
}

func dstForeignForcedGC() bool {
	return dstBuild && dstActive() && dstSimEnvSet && !dstInSimBubble()
}

func dstPanicForeignForcedGC() {
	panic("runtime: GC forced during an active simulation from outside the run's bubble")
}

// dstCgoRefuse panics with the interception-boundary unsupported shape for a
// bubble goroutine calling into cgo (a real C call is wall-clock, host-visible
// work no seed controls; see design.md). It is deliberately NOT nosplit and NOT
// inlined: the cold refusal path, so cgocall's nosplit fast path is unaffected
// and the panic — which grows the stack — runs only after the decision to refuse.
// Reached only from a genuine bubble goroutine (dstFenceActive gated it), which
// always has a healthy stack and a P.
//
// The panic can grow the stack (morestack), which copies cgocall's frame. On
// linux — the only platform DST supports (design.md sources table) — cgocall
// carries only typed cgo pointer args, so the copy is safe. On the platforms
// where cgocall also backs raw syscalls (Windows/solaris/illumos) its frame may
// hold untyped syscall args that must not be adjusted; DST is not active there,
// so this path is unreachable — but if DST ever targets them, this refuse-path
// stack growth must be revisited.
//
//go:noinline
func dstCgoRefuse() {
	panic("runtime: cgo call unsupported under deterministic simulation")
}

// dstBubbleMainRoot derives bubble.main's per-bubble re-root from the seed,
// salted to be independent of dstBubbleRoot's activation root for the same
// seed. Without the salt, bubble.main replays the run caller's draw sequence —
// whose first two draws seeded bubble.main (overwritten) and bubble.gcDrain —
// so the second goroutine the SUT spawns would get a per-g stream
// bit-identical to the finalizer drain's (identical map seeds, math/rand and
// crypto/rand outputs).
func dstBubbleMainRoot(seed uint64) uint64 {
	return dstBubbleRoot(seed ^ 0xB1BB1E00_B1BB1E00)
}

// dstBugRandRoot and dstBugRandMainRoot derive the dedicated two-root per-g
// inline fault-point RNG roots (g.dstBugRand) for bubble.root/bubble.gcDrain
// and bubble.main respectively, salted disjointly from both each other and
// dstrand so Sometimes evaluations stay stream-isolated across both SUT
// goroutines and finalizer/cleanup callbacks.
func dstBugRandRoot(seed uint64) uint64 {
	return dstBubbleRoot(seed ^ 0x4255475f_524f4f54)
}

func dstBugRandMainRoot(seed uint64) uint64 {
	return dstBubbleRoot(seed ^ 0x4255475f_4d41494e)
}

func dstFnv1a64(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	return h
}

func dstSometimesSiteEnabled(seed, nameHash uint64) bool {
	x := dstSplitmix64(seed ^ 0x64737462_75676721 ^ (nameHash * 0x9e3779b97f4a7c15))
	x = dstSplitmix64(x ^ nameHash)
	return x&1 == 1
}

// dstSometimes evaluates a named FoundationDB-style inline fault point for the
// calling bubble goroutine without perturbing dstrand, dstSchedRand,
// dstFaultRand, heap accounting, or Level-2 DPOR / race synchronization state.
// Outside the active simulation bubble (including pre-run/post-run SetFinalizer
// and AddCleanup workers, foreign goroutines, and foreign synctest bubbles), it
// returns false with zero side effects, matching modeled stdlib SUT surfaces.
// Reached from testing/simulation.Sometimes via //go:linkname after argument
// validation.
//
//go:linkname dstSometimes
func dstSometimes(name string, prob float64) bool {
	gp := getg()
	b := gp.bubble
	if b == nil || b != dstSimBubble || !dstActive() {
		return false
	}
	if prob == 0 {
		return false
	}
	nameHash := dstFnv1a64(name)
	if prob == 1 {
		dstRecordSometimesHit(b, name, nameHash)
		return true
	}
	if !dstSometimesSiteEnabled(dstSeed.Load(), nameHash) {
		return false
	}
	if gp.dstBugRand == 0 {
		gp.dstBugRand = dstBugRandRoot(dstSeed.Load() ^ dstEnsureSeq(gp))
		if gp.dstBugRand == 0 {
			gp.dstBugRand = 1
		}
	}
	u := float64(dstBugRandUint64(gp)>>11) * (1.0 / (1 << 53))
	if u < prob {
		dstRecordSometimesHit(b, name, nameHash)
		return true
	}
	return false
}

// dstSetAsyncPreemptOff sets debug.asyncpreemptoff and returns its previous
// value, so testing/simulation.Run can disable asynchronous (signal-based) preemption
// for the duration of a run and restore it afterward. Disabling it (together
// with the sysmon gates, which key on dstActive) leaves preemption only at
// deterministic cooperative points.
//
//go:linkname dstSetAsyncPreemptOff
func dstSetAsyncPreemptOff(off bool) (old bool) {
	old = debug.asyncpreemptoff != 0
	if off {
		debug.asyncpreemptoff = 1
	} else {
		debug.asyncpreemptoff = 0
	}
	return old
}

// dstGdestroy clears the DST per-g state on goroutine exit and unhooks a
// dying GC-callback drain. Called from gdestroy under dstBuild only, before
// gdestroy clears gp.bubble (the drain unhook reads it).
func dstGdestroy(gp *g) {
	dstFlushProcSlotDirtyStep(gp, 0)
	if bubble := gp.bubble; bubble != nil && bubble.gcDrain == gp {
		// The DST GC-callback drain is dying. On the clean path the driver set
		// gcDrainExit and waits for this death. Any other death (a callback
		// panic recorded by Explore, or a callback calling runtime.Goexit) must
		// clear the driver's reference — a later wake would goready a dead g —
		// and mark the death so teardown discards queued callbacks instead of
		// leaking them to bubble-less async workers (DST-FIN-1/DST-CLEANUP-1).
		lock(&bubble.mu)
		if bubble.gcDrain == gp {
			bubble.gcDrain = nil
			if !bubble.gcDrainExit {
				bubble.gcDrainDied = true
			}
		}
		unlock(&bubble.mu)
	}
	// Zero all per-g DST state so a recycled g cannot carry a prior run's
	// identity, RNG stream, or scheduled-strategy index into a goroutine
	// created BETWEEN runs (newproc1 only re-stamps dstG while a run is
	// active; the unseeded-crypto gate keys on dstrand == 0 and stable-index
	// assignment keys on dstSeq == 0).
	gp.dstG = dstG{}
}

// The DST ownership stamps of finalizer specials and queued finalizer
// records live OUT OF LINE, in dst-owned side structures, so that
// specialfinalizer and the finalizer record keep upstream's exact layout in
// BOTH build modes: the structs' identity across modes is the vanilla
// gate's premise, and keeping them at stock size returns the untagged
// finalizer path — fixalloc width, finq block entry count, finptrmask
// construction — to stock text.
//
// Two structures, two lifetimes:
//
//   - dstSpecialStampTable: special -> stamps (both *specialfinalizer and
//     *specialCleanup — one table, one lock, one lifecycle rule), from
//     registration (SetFinalizer/AddCleanup) to the special's free.
//     Guarded by mheap_.speciallock.
//     Entries exist only for in-run registrations (zero stamps are
//     represented by absence), so host-side SetFinalizer outside a run
//     costs one empty lookup. fixalloc reuses special addresses, so entry
//     lifetime must be a subset of special lifetime: every free path
//     deletes, and insert THROWS on finding a live entry — a missed delete
//     is caught at the next insert on that address, not silently reserved.
//
//   - dstFinSlabs: per-finBlock parallel stamp arrays, slab[i] pairing with
//     block.fin[i]. Blocks are persistentalloc'd once and recycled forever
//     (allfin), so a slab attaches when its block is born (under finlock)
//     and lives as long; entries are overwritten as the block refills,
//     exactly as the embedded fields were. The pairing invariant is kept by
//     writing slab[i] only at the sites that write fin[i].
type dstCallbackStamp struct {
	seq   uintptr
	epoch uint64
	boot  uint64
	host  uint32
	proc  uint32
	slot  uint32
	pid   int32
}

type dstSpecialStampEntry struct {
	_    sys.NotInHeap
	sp   unsafe.Pointer // *specialfinalizer or *specialCleanup
	st   dstCallbackStamp
	next *dstSpecialStampEntry
}

// dstSpecialStampBuckets is the table's initial bucket count. The table
// GROWS (rehashing under speciallock, ×4 once live registrations would
// push mean chain length past four), so lookups stay O(1) at any
// registration volume: the earlier fixed-size table's recorded linear
// bound past ~thousands of live in-run registrations measured as a
// first-order cost in cleanup-heavy simulations (a per-object
// AddCleanup workload holds every not-yet-collected registration live
// at once).
const dstSpecialStampBuckets = 256

var (
	dstSpecialStampSlots unsafe.Pointer // persistentalloc'd bucket array; guarded by mheap_.speciallock
	dstSpecialStampMask  uintptr        // bucket count - 1 (power of two); guarded by mheap_.speciallock
	dstSpecialStampCount uintptr        // live entries; guarded by mheap_.speciallock
	dstSpecialStampAlloc fixalloc       // entry pool; guarded by mheap_.speciallock
	dstSpecialStampInit  bool
)

func dstSpecialStampBucketPtr(slots unsafe.Pointer, i uintptr) **dstSpecialStampEntry {
	return (**dstSpecialStampEntry)(unsafe.Pointer(uintptr(slots) + i*goarch.PtrSize))
}

func dstSpecialStampBucket(sp unsafe.Pointer, mask uintptr) uintptr {
	h := uintptr(sp)
	h ^= h >> 9 // specials are fixalloc-spaced; mix the low structure out
	return (h >> 4) & mask
}

// dstSpecialStampInsertLocked records sp's ownership stamps. Caller holds
// mheap_.speciallock. A live entry for sp means a free path missed its
// delete and a recycled address would inherit a dead run's stamps — a
// determinism corruption, thrown loudly instead.
func dstSpecialStampInsertLocked(sp unsafe.Pointer, st dstCallbackStamp) {
	if !dstSpecialStampInit {
		dstSpecialStampAlloc.init(unsafe.Sizeof(dstSpecialStampEntry{}), nil, nil, &memstats.other_sys)
		dstSpecialStampSlots = persistentalloc(dstSpecialStampBuckets*goarch.PtrSize, goarch.PtrSize, &memstats.other_sys)
		dstSpecialStampMask = dstSpecialStampBuckets - 1
		dstSpecialStampInit = true
	}
	if dstSpecialStampCount >= (dstSpecialStampMask+1)*4 {
		newMask := (dstSpecialStampMask+1)*4 - 1
		newSlots := persistentalloc((newMask+1)*goarch.PtrSize, goarch.PtrSize, &memstats.other_sys)
		for i := uintptr(0); i <= dstSpecialStampMask; i++ {
			e := *dstSpecialStampBucketPtr(dstSpecialStampSlots, i)
			for e != nil {
				next := e.next
				nb := dstSpecialStampBucket(e.sp, newMask)
				slot := dstSpecialStampBucketPtr(newSlots, nb)
				e.next = *slot
				*slot = e
				e = next
			}
		}
		// The old bucket array stays persistentalloc'd — the runtime's
		// usual growth residue, bounded by a third of the final table.
		dstSpecialStampSlots = newSlots
		dstSpecialStampMask = newMask
	}
	b := dstSpecialStampBucket(sp, dstSpecialStampMask)
	slot := dstSpecialStampBucketPtr(dstSpecialStampSlots, b)
	for e := *slot; e != nil; e = e.next {
		if e.sp == sp {
			throw("dstSpecialStampInsertLocked: live entry for a fresh special — a free path missed its delete")
		}
	}
	e := (*dstSpecialStampEntry)(dstSpecialStampAlloc.alloc())
	e.sp = sp
	e.st = st
	e.next = *slot
	*slot = e
	dstSpecialStampCount++
}

// dstSpecialStampTakeLocked removes and returns sp's stamps; absence means
// the registration was not in-run (zero stamps). Caller holds
// mheap_.speciallock.
func dstSpecialStampTakeLocked(sp unsafe.Pointer) dstCallbackStamp {
	if !dstSpecialStampInit {
		return dstCallbackStamp{}
	}
	b := dstSpecialStampBucket(sp, dstSpecialStampMask)
	for p := dstSpecialStampBucketPtr(dstSpecialStampSlots, b); *p != nil; p = &(*p).next {
		e := *p
		if e.sp == sp {
			st := e.st
			*p = e.next
			e.sp = nil
			e.next = nil
			dstSpecialStampAlloc.free(unsafe.Pointer(e))
			dstSpecialStampCount--
			return st
		}
	}
	return dstCallbackStamp{}
}

// dstTestSpecialStampCount reports the number of live special-stamp table
// entries. Test-only linkname: anti-vacuity teeth for the lifecycle tests —
// a test that believes it exercised in-run stamping can assert the table
// actually held entries.
//
//go:linkname dstTestSpecialStampCount
func dstTestSpecialStampCount() int {
	lock(&mheap_.speciallock)
	n := 0
	if dstSpecialStampInit {
		for i := uintptr(0); i <= dstSpecialStampMask; i++ {
			for e := *dstSpecialStampBucketPtr(dstSpecialStampSlots, i); e != nil; e = e.next {
				n++
			}
		}
	}
	unlock(&mheap_.speciallock)
	return n
}

// dstCallbackStampAtRegistration computes the stamps for a registration
// happening now: run epoch, per-run registration sequence, owning process
// invocation. Zero outside a run.
func dstCallbackStampAtRegistration() dstCallbackStamp {
	epoch := dstCallbackEpoch()
	if epoch == 0 {
		return dstCallbackStamp{}
	}
	st := dstCallbackStamp{
		seq:   dstNextCallbackSeq(), // the drain sorts its batch by registration order
		epoch: epoch,
	}
	if gp := getg().m.curg; gp != nil && gp.dstPid > 0 {
		if gp.dstProc != 0 {
			st.host = gp.dstHost
			st.boot = dstCurrentHostBootCount(gp.dstHost)
			st.proc = gp.dstProc
			st.slot = gp.dstProcSlot
			st.pid = gp.dstPid
		} else if gp.dstHost != 0 {
			st.host = gp.dstHost
			st.boot = dstCurrentHostBootCount(gp.dstHost)
		}
	}
	return st
}

// dstFinWithStamp pairs a queued finalizer entry with its slab stamps for
// the drain's sort batch: entries and stamps permute together.
type dstFinWithStamp struct {
	fin finalizer
	st  dstCallbackStamp
}

// dstFinSlab is a finBlock's parallel stamp array: st[i] pairs with
// block.fin[i]. Attached when the block is persistentalloc'd (finlock
// held) and CAS-published like the cleanup twin: writers hold finlock,
// but the drain-side readers (runFinqBlocks, the sort) run WITHOUT it,
// so the head is an atomic pointer. Each slab costs
// len(finBlock.fin)×sizeof(stamp) of persistent memory per block —
// tagged-only, never freed, the out-of-line price of the stock records.
type dstFinSlab struct {
	_     sys.NotInHeap
	block *finBlock
	next  *dstFinSlab
	st    [len(finBlock{}.fin)]dstCallbackStamp
}

var dstFinSlabHead atomic.UnsafePointer

// dstFinSlabMemo caches queuefinalizer's last (block, slab) pair —
// finlock-guarded like every access to it; validated by pointer equality,
// which is decisive because blocks are never freed: an address denotes one
// block for the life of the process, so a stale entry either matches (same
// block, same once-attached slab) or is refreshed.
var dstFinSlabMemo struct {
	block *finBlock
	st    *[len(finBlock{}.fin)]dstCallbackStamp
}

// dstFinSlabAttachLocked pairs a freshly allocated block with its slab.
// Caller holds finlock (block birth is finlock-serialized); the CAS keeps
// the lock-free readers sound.
func dstFinSlabAttachLocked(b *finBlock) {
	s := (*dstFinSlab)(persistentalloc(unsafe.Sizeof(dstFinSlab{}), goarch.PtrSize, &memstats.other_sys))
	s.block = b
	for {
		head := (*dstFinSlab)(dstFinSlabHead.Load())
		s.next = head
		if dstFinSlabHead.CompareAndSwap(unsafe.Pointer(head), unsafe.Pointer(s)) {
			return
		}
	}
}

// dstFinSlabFor returns the stamp array paired with b. Every block is
// paired at birth, so a miss is a broken invariant.
func dstFinSlabFor(b *finBlock) *[len(finBlock{}.fin)]dstCallbackStamp {
	for s := (*dstFinSlab)(dstFinSlabHead.Load()); s != nil; s = s.next {
		if s.block == b {
			return &s.st
		}
	}
	throw("dstFinSlabFor: block has no stamp slab")
	return nil
}

// dstCleanupSlab is the cleanup twin of dstFinSlab: a cleanupBlock's
// parallel stamp array, st[i] pairing with block.cleanups[i]. Unlike
// finBlocks, cleanupBlocks are born under NO shared lock (concurrent
// sweepers persistentalloc and CAS them onto the queue's all-list), so the
// slab list is CAS-published the same way: the attach happens before the
// block is pushed anywhere a consumer can see it, and the CAS pair gives
// the consumer the happens-before edge to the slab node.
type dstCleanupSlab struct {
	_     sys.NotInHeap
	block *cleanupBlock
	next  *dstCleanupSlab
	st    [len(cleanupBlock{}.cleanups)]dstCallbackStamp
}

var dstCleanupSlabHead atomic.UnsafePointer

// The slab index makes dstCleanupSlabFor O(1). The CAS list stays the
// authoritative attach structure (push callable from concurrent
// sweepers); the index is a lock-free-read open-addressing table over
// it — atomic slots, entries never deleted (cleanup blocks are never
// freed), growth republishes a superset built from the list, and a
// probe that reaches an empty slot falls back to the list walk (an
// entry attached but not yet indexed, or a read racing a growth).
// Without it every per-block lookup the deferred-enqueue and drain
// paths make walked the whole list — O(blocks) per lookup, O(blocks²)
// per drain — a first-order cost in cleanup-heavy simulations.
var (
	dstCleanupSlabIndexLock mutex
	dstCleanupSlabIndex     atomic.UnsafePointer // *dstCleanupSlabIndexTable
	dstCleanupSlabCount     uintptr              // guarded by dstCleanupSlabIndexLock
)

// dstCleanupSlabIndexTable is a persistentalloc'd header followed inline
// by mask+1 atomic slab-pointer slots; load stays at or below half so a
// probe always terminates at an empty slot.
type dstCleanupSlabIndexTable struct {
	_    sys.NotInHeap
	mask uintptr
}

func dstCleanupSlabIndexSlot(t *dstCleanupSlabIndexTable, i uintptr) *atomic.UnsafePointer {
	return (*atomic.UnsafePointer)(unsafe.Pointer(uintptr(unsafe.Pointer(t)) + unsafe.Sizeof(dstCleanupSlabIndexTable{}) + i*goarch.PtrSize))
}

func dstCleanupSlabHash(b *cleanupBlock, mask uintptr) uintptr {
	h := uintptr(unsafe.Pointer(b))
	h ^= h >> 17
	h ^= h >> 7
	return h & mask
}

// dstCleanupSlabIndexInsert probes s's block into t. Caller holds
// dstCleanupSlabIndexLock; concurrent lock-free readers see each slot
// either empty or fully published.
func dstCleanupSlabIndexInsert(t *dstCleanupSlabIndexTable, s *dstCleanupSlab) {
	for i := dstCleanupSlabHash(s.block, t.mask); ; i = (i + 1) & t.mask {
		slot := dstCleanupSlabIndexSlot(t, i)
		if slot.Load() == nil {
			slot.Store(unsafe.Pointer(s))
			return
		}
	}
}

// dstCleanupSlabAttach pairs a freshly allocated cleanup block with its
// slab (CAS push; callable from concurrent sweepers) and indexes it.
func dstCleanupSlabAttach(b *cleanupBlock) {
	s := (*dstCleanupSlab)(persistentalloc(unsafe.Sizeof(dstCleanupSlab{}), goarch.PtrSize, &memstats.other_sys))
	s.block = b
	for {
		head := (*dstCleanupSlab)(dstCleanupSlabHead.Load())
		s.next = head
		if dstCleanupSlabHead.CompareAndSwap(unsafe.Pointer(head), unsafe.Pointer(s)) {
			break
		}
	}
	lock(&dstCleanupSlabIndexLock)
	dstCleanupSlabCount++
	t := (*dstCleanupSlabIndexTable)(dstCleanupSlabIndex.Load())
	if t == nil || dstCleanupSlabCount*2 > t.mask+1 {
		size := uintptr(512)
		if t != nil {
			size = (t.mask + 1) * 4
		}
		nt := (*dstCleanupSlabIndexTable)(persistentalloc(unsafe.Sizeof(dstCleanupSlabIndexTable{})+size*goarch.PtrSize, goarch.PtrSize, &memstats.other_sys))
		nt.mask = size - 1
		// Rebuild from the authoritative list — s is already pushed, so
		// the new table indexes it too; the old table stays
		// persistentalloc'd, the runtime's usual growth residue.
		for w := (*dstCleanupSlab)(dstCleanupSlabHead.Load()); w != nil; w = w.next {
			dstCleanupSlabIndexInsert(nt, w)
		}
		dstCleanupSlabIndex.Store(unsafe.Pointer(nt))
	} else {
		dstCleanupSlabIndexInsert(t, s)
	}
	unlock(&dstCleanupSlabIndexLock)
}

// dstCleanupSlabFor returns the stamp array paired with b. Every block is
// paired at birth, so a miss in both the index and the list is a broken
// invariant.
func dstCleanupSlabFor(b *cleanupBlock) *[len(cleanupBlock{}.cleanups)]dstCallbackStamp {
	if t := (*dstCleanupSlabIndexTable)(dstCleanupSlabIndex.Load()); t != nil {
		for i := dstCleanupSlabHash(b, t.mask); ; i = (i + 1) & t.mask {
			p := dstCleanupSlabIndexSlot(t, i).Load()
			if p == nil {
				break
			}
			if s := (*dstCleanupSlab)(p); s.block == b {
				return &s.st
			}
		}
	}
	for s := (*dstCleanupSlab)(dstCleanupSlabHead.Load()); s != nil; s = s.next {
		if s.block == b {
			return &s.st
		}
	}
	throw("dstCleanupSlabFor: block has no stamp slab")
	return nil
}

// dstCleanupSlabMove moves n stamp rows from b's slab [bStart, bStart+n)
// to a's slab at aStart, zeroing the source rows — cleanupBlock.take's
// dst side: entries and their rows relocate together, in both take arms.
func dstCleanupSlabMove(a *cleanupBlock, aStart uint32, b *cleanupBlock, bStart, n uint32) {
	as, bs := dstCleanupSlabFor(a), dstCleanupSlabFor(b)
	copy(as[aStart:aStart+n], bs[bStart:bStart+n])
	for i := bStart; i < bStart+n; i++ {
		bs[i] = dstCallbackStamp{}
	}
}

// dstCleanupWithStamp pairs a queued cleanup with its slab stamps for the
// drain's sort batch: entries and stamps permute together.
type dstCleanupWithStamp struct {
	c  cleanupFn
	st dstCallbackStamp
}

// dstStageSpecialStamps stages a special's ownership stamps (taken from
// the stamp table, deleting the entry — the special is about to be freed)
// on the current P for the stock-signature queue call that immediately
// follows in freeSpecial (queuefinalizer for finalizer specials,
// cleanupQueue.enqueue for cleanup specials). The P cannot change before
// the take: freeSpecial runs only inside mspan.sweep, which asserts
// preemption is off at its head. A missing P or an occupied stage is a
// broken invariant, not a case to tolerate.
func dstStageSpecialStamps(sp unsafe.Pointer) {
	pp := getg().m.p.ptr()
	if pp == nil {
		throw("dstStageSpecialStamps: no P")
	}
	if pp.dstSpecialStaged {
		throw("dstStageSpecialStamps: stage already occupied")
	}
	lock(&mheap_.speciallock)
	st := dstSpecialStampTakeLocked(sp)
	unlock(&mheap_.speciallock)
	pp.dstSpecialStamp = st
	pp.dstSpecialStaged = true
}

// dstTakeStagedSpecialStamps is the queue side of the staging
// (queuefinalizer and cleanupQueue.enqueue): returns the staged ownership
// stamps and clears the stage.
func dstTakeStagedSpecialStamps() dstCallbackStamp {
	pp := getg().m.p.ptr()
	if pp == nil || !pp.dstSpecialStaged {
		throw("dstTakeStagedSpecialStamps: nothing staged")
	}
	st := pp.dstSpecialStamp
	pp.dstSpecialStamp = dstCallbackStamp{}
	pp.dstSpecialStaged = false
	return st
}

// dstTestPushMaxProcs hands the GOMAXPROCS auto-update helper an update with
// the given target, the same push sysmon performs, so a test can pin that the
// helper refuses to resize while a simulation is active (the run owns
// GOMAXPROCS). Returns false without pushing if the helper is not idle or not
// started. Test-only linkname.
//
//go:linkname dstTestPushMaxProcs
func dstTestPushMaxProcs(procs int32) bool {
	if !updateMaxProcsG.idle.Load() {
		return false
	}
	lock(&updateMaxProcsG.lock)
	if !updateMaxProcsG.idle.Load() {
		unlock(&updateMaxProcsG.lock)
		return false
	}
	updateMaxProcsG.procs = procs
	updateMaxProcsG.idle.Store(false)
	var list gList
	list.push(updateMaxProcsG.g)
	injectglist(&list)
	unlock(&updateMaxProcsG.lock)
	return true
}

// dstTestMaxProcsHelperIdle reports whether the auto-update helper has
// finished its cycle and re-parked — the reachability observable for a test
// that pushed it an update (a sampled GOMAXPROCS proves nothing until the
// helper has actually run). Test-only linkname.
//
//go:linkname dstTestMaxProcsHelperIdle
func dstTestMaxProcsHelperIdle() bool {
	return updateMaxProcsG.idle.Load()
}

// --- Off-heap per-run diagnostics (process-exit killed goroutines & modeled stdio) ---
//
// Both diagnostic ledgers live off the Go heap (sysAlloc) and guard mutations
// with a runtime mutex rather than sync.Mutex, so recording a killed goroutine
// on Process exit or writing to modeled fd 1/2 inside a bubble allocates 0
// heap bytes (no perturbation to dstHeapAlloc / Options.MemoryLimit / NumGC)
// and emits 0 Level-2 DPOR or race-detector synchronization edges. Formatting
// and PC symbolization happen after the bubble exits, only when a test or
// explored schedule fails.

const (
	dstMaxKilledPerProcessExit = 16
	dstMaxExitKillEvents       = 256
	dstStdioBufCap             = 256 << 10
	dstStdioMaxChunks          = 4096
	dstMaxSometimesSites       = 256
	dstSometimesNameCap        = 128
	dstMaxCausalEvents         = 256
	dstCausalStrCap            = 128
)

// Causal event kind codes — mirrored by testing/simulation, net, and os.
const (
	dstCausalHostBoot             uint8 = 1
	dstCausalHostClockRedecl      uint8 = 2
	dstCausalProcStart            uint8 = 3
	dstCausalProcExit             uint8 = 4
	dstCausalCrashHost            uint8 = 5
	dstCausalCrashProc            uint8 = 6
	dstCausalPartition            uint8 = 10
	dstCausalPartitionOneWay      uint8 = 11
	dstCausalPartitionRefuse      uint8 = 12
	dstCausalHealLink             uint8 = 13
	dstCausalIsolateHost          uint8 = 14
	dstCausalUnisolateHost        uint8 = 15
	dstCausalConfigureLink        uint8 = 16
	dstCausalConfigureLinkOneWay  uint8 = 17
	dstCausalUnconfigureLink      uint8 = 18
	dstCausalResetLinkConns       uint8 = 19
	dstCausalResetProcessConns    uint8 = 20
	dstCausalFailDisk             uint8 = 21
	dstCausalHealDisk             uint8 = 22
	dstCausalFailWriteback        uint8 = 23
	dstCausalHealWriteback        uint8 = 24
	dstCausalFailFile             uint8 = 25
	dstCausalHealFile             uint8 = 26
	dstCausalLimitDisk            uint8 = 27
	dstCausalUnlimitDisk          uint8 = 28
	dstCausalSlowDisk             uint8 = 29
	dstCausalUnslowDisk           uint8 = 30
	dstCausalCorruptFile          uint8 = 31
	dstCausalStepClock            uint8 = 32
	dstCausalDriftClock           uint8 = 33
	dstCausalNetListen            uint8 = 40
	dstCausalNetListenerClose     uint8 = 41
	dstCausalNetDialEstablished   uint8 = 42
	dstCausalNetDialRefused       uint8 = 43
	dstCausalNetDialTimeout       uint8 = 44
	dstCausalNetRetransmitTimeout uint8 = 45
	dstCausalNetKeepaliveTimeout  uint8 = 46
	dstCausalNetRSTDelivered      uint8 = 47
	dstCausalFSEIO                uint8 = 50
	dstCausalFSFsyncgateDrop      uint8 = 51
	dstCausalFSENOSPC             uint8 = 52
	dstCausalUDPBind              uint8 = 60
	dstCausalUDPClose             uint8 = 61
	dstCausalUDPRefused           uint8 = 62
	dstCausalUDPDrop              uint8 = 63
)

type dstKilledG struct {
	seq        uint64
	gopc       uintptr
	startpc    uintptr
	status     uint32
	waitReason uint8
}

type dstExitKillEvent struct {
	_      sys.NotInHeap
	host   uint32
	proc   uint32
	pid    int32
	total  uint32
	count  uint32
	killed [dstMaxKilledPerProcessExit]dstKilledG
}

type dstStdioChunk struct {
	_    sys.NotInHeap
	host uint32
	proc uint32
	pid  int32
	fd   uint8
	off  uint32
	len  uint32
}

type dstStdioArena struct {
	_   sys.NotInHeap
	buf [dstStdioBufCap]byte
}

type dstSometimesSite struct {
	_          sys.NotInHeap
	nameHash   uint64
	nameLen    int
	hitCount   uint64
	firstAtNs  int64
	namePrefix [dstSometimesNameCap]byte
}

type dstCausalEvent struct {
	_      sys.NotInHeap
	seq    uint64
	atNs   int64
	arg0   int64
	arg1   int64
	arg2   int64
	hostA  uint32
	hostB  uint32
	proc   uint32
	pid    int32
	strLen int
	kind   uint8
	flags  uint8
	str    [dstCausalStrCap]byte
}

var dstDiagLock mutex

var dstRunDiag struct {
	killEvents        *[dstMaxExitKillEvents]dstExitKillEvent
	nkillEvents       uint32
	droppedKills      uint32
	stdioChunks       *[dstStdioMaxChunks]dstStdioChunk
	nstdioChunks      uint32
	stdioBuf          *dstStdioArena
	stdioUsed         uint32
	stdioTruncated    uint64
	sometimesSites    *[dstMaxSometimesSites]dstSometimesSite
	nsometimesSites   uint32
	sometimesOverflow uint64
	causalEvents      *[dstMaxCausalEvents]dstCausalEvent
	totalCausalEvents uint64
	causalSuppress    uint32
}

func dstResetRunDiagnostics() {
	lock(&dstDiagLock)
	dstRunDiag.nkillEvents = 0
	dstRunDiag.droppedKills = 0
	dstRunDiag.nstdioChunks = 0
	dstRunDiag.stdioUsed = 0
	dstRunDiag.stdioTruncated = 0
	dstRunDiag.nsometimesSites = 0
	dstRunDiag.sometimesOverflow = 0
	dstRunDiag.totalCausalEvents = 0
	dstRunDiag.causalSuppress = 0
	unlock(&dstDiagLock)
}

// dstCausalSuppressEnter temporarily suppresses causal-event recording during
// harness end-of-world teardown (Ctl.End) so post-script cleanup does not
// append synthetic CrashHost entries after a failure has already occurred.
//
//go:linkname dstCausalSuppressEnter
func dstCausalSuppressEnter() {
	lock(&dstDiagLock)
	dstRunDiag.causalSuppress++
	unlock(&dstDiagLock)
}

//go:linkname dstCausalSuppressExit
func dstCausalSuppressExit() {
	lock(&dstDiagLock)
	if dstRunDiag.causalSuppress > 0 {
		dstRunDiag.causalSuppress--
	}
	unlock(&dstDiagLock)
}

// dstCurrentDiagIdentity returns the calling goroutine's simulated (host,
// logical proc, positive pid) identity for failure-only diagnostic attribution.
//
//go:linkname dstCurrentDiagIdentity
func dstCurrentDiagIdentity() (host, proc uint32, pid int32) {
	gp := getg()
	pid = gp.dstPid
	if pid < 0 {
		pid = -pid
	}
	return gp.dstHost, gp.dstProc, pid
}

// dstRecordCausalEvent records one state transition into the active simulation
// bubble's off-heap 256-slot circular ring buffer. Performing 0 Go heap
// allocations, 0 RNG draws, and 0 TSan / Level-2 DPOR synchronization edges, it
// is strictly observation-neutral.
//
//go:linkname dstRecordCausalEvent
func dstRecordCausalEvent(kind, flags uint8, hostA, hostB, proc uint32, pid int32, arg0, arg1, arg2 int64, str string) {
	gp := getg()
	b := gp.bubble
	if b == nil || b != dstSimBubble || !dstActive() {
		return
	}
	relNs := b.now - int64(synctestBaseTime)
	prefixLen := min(len(str), dstCausalStrCap)
	lock(&dstDiagLock)
	if dstRunDiag.causalSuppress > 0 {
		unlock(&dstDiagLock)
		return
	}
	if dstRunDiag.causalEvents == nil {
		dstRunDiag.causalEvents = (*[dstMaxCausalEvents]dstCausalEvent)(
			sysAlloc(unsafe.Sizeof(*dstRunDiag.causalEvents), &memstats.other_sys, "dst causal diagnostics"))
		if dstRunDiag.causalEvents == nil {
			unlock(&dstDiagLock)
			throw("dst: causal diagnostics allocation failed")
		}
	}
	slot := dstRunDiag.totalCausalEvents % dstMaxCausalEvents
	dstRunDiag.totalCausalEvents++
	ev := &dstRunDiag.causalEvents[slot]
	ev.seq = dstRunDiag.totalCausalEvents
	ev.atNs = relNs
	ev.arg0 = arg0
	ev.arg1 = arg1
	ev.arg2 = arg2
	ev.hostA = hostA
	ev.hostB = hostB
	ev.proc = proc
	ev.pid = pid
	ev.strLen = len(str)
	ev.kind = kind
	ev.flags = flags
	if prefixLen > 0 {
		memmove(unsafe.Pointer(&ev.str[0]), unsafe.Pointer(unsafe.StringData(str)), uintptr(prefixLen))
	}
	unlock(&dstDiagLock)
}

// dstRecordCausalCaller stamps hostA, logical proc, and positive pid from the
// calling goroutine's simulated identity and records the causal event.
//
//go:linkname dstRecordCausalCaller
func dstRecordCausalCaller(kind, flags uint8, hostB uint32, arg0, arg1, arg2 int64, str string) {
	gp := getg()
	pid := gp.dstPid
	if pid < 0 {
		pid = -pid
	}
	dstRecordCausalEvent(kind, flags, gp.dstHost, hostB, gp.dstProc, pid, arg0, arg1, arg2, str)
}

// dstCallerDeferPanicking reports whether the calling deferred function was
// invoked directly by an unrecovered gopanic unwind (using gorecover's exact
// stack-frame predicate, without recovering the panic or perturbing stack
// traces).
//
//go:noinline
//go:linkname dstCallerDeferPanicking
func dstCallerDeferPanicking() bool {
	gp := getg()
	p := gp._panic
	if p == nil || p.goexit || p.recovered {
		return false
	}
	unwinding := false
	systemstack(func() {
		var u unwinder
		u.init(gp, 0)
		u.next() // skip systemstack_switch
		u.next() // skip dstCallerDeferPanicking
		nonWrapperFrames := 0
	loop:
		for ; u.valid(); u.next() {
			for iu, f := newInlineUnwinder(u.frame.fn, u.symPC()); f.valid(); f = iu.next(f) {
				sf := iu.srcFunc(f)
				switch sf.funcID {
				case abi.FuncIDWrapper:
					continue
				case abi.FuncID_gopanic:
					if u.frame.sp == uintptr(p.startSP) && nonWrapperFrames > 0 {
						unwinding = true
					}
					break loop
				default:
					nonWrapperFrames++
					if nonWrapperFrames > 1 {
						break loop
					}
				}
			}
		}
	})
	return unwinding
}

func dstBytesEqualString(a []byte, s string) bool {
	if len(a) != len(s) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if a[i] != s[i] {
			return false
		}
	}
	return true
}

func dstRecordSometimesHit(b *synctestBubble, name string, nameHash uint64) {
	relNs := b.now - int64(synctestBaseTime)
	prefixLen := min(len(name), dstSometimesNameCap)
	lock(&dstDiagLock)
	if dstRunDiag.sometimesSites == nil {
		dstRunDiag.sometimesSites = (*[dstMaxSometimesSites]dstSometimesSite)(
			sysAlloc(unsafe.Sizeof(*dstRunDiag.sometimesSites), &memstats.other_sys, "dst sometimes diagnostics"))
		if dstRunDiag.sometimesSites == nil {
			unlock(&dstDiagLock)
			throw("dst: sometimes diagnostics allocation failed")
		}
	}
	for i := uint32(0); i < dstRunDiag.nsometimesSites; i++ {
		ent := &dstRunDiag.sometimesSites[i]
		if ent.nameHash == nameHash && ent.nameLen == len(name) &&
			dstBytesEqualString(ent.namePrefix[:prefixLen], name[:prefixLen]) {
			ent.hitCount++
			unlock(&dstDiagLock)
			return
		}
	}
	if dstRunDiag.nsometimesSites >= dstMaxSometimesSites {
		dstRunDiag.sometimesOverflow++
		unlock(&dstDiagLock)
		return
	}
	ent := &dstRunDiag.sometimesSites[dstRunDiag.nsometimesSites]
	dstRunDiag.nsometimesSites++
	ent.nameHash = nameHash
	ent.nameLen = len(name)
	ent.hitCount = 1
	ent.firstAtNs = relNs
	if prefixLen > 0 {
		memmove(unsafe.Pointer(&ent.namePrefix[0]), unsafe.Pointer(unsafe.StringData(name)), uintptr(prefixLen))
	}
	unlock(&dstDiagLock)
}

// dstInsertKilledG maintains the dstMaxKilledPerProcessExit lowest-seq live
// goroutines in ascending canonical dstSeq order without heap allocation.
func dstInsertKilledG(buf *[dstMaxKilledPerProcessExit]dstKilledG, n *int, entry dstKilledG) {
	pos := *n
	for pos > 0 && entry.seq < buf[pos-1].seq {
		pos--
	}
	if *n < dstMaxKilledPerProcessExit {
		for j := *n; j > pos; j-- {
			buf[j] = buf[j-1]
		}
		buf[pos] = entry
		*n++
		return
	}
	if pos >= dstMaxKilledPerProcessExit {
		return
	}
	for j := dstMaxKilledPerProcessExit - 1; j > pos; j-- {
		buf[j] = buf[j-1]
	}
	buf[pos] = entry
}

func dstRecordProcessExitKills(host, proc uint32, pid int32, killed []dstKilledG, total int) {
	lock(&dstDiagLock)
	if dstRunDiag.killEvents == nil {
		dstRunDiag.killEvents = (*[dstMaxExitKillEvents]dstExitKillEvent)(
			sysAlloc(unsafe.Sizeof(*dstRunDiag.killEvents), &memstats.other_sys, "dst kill diagnostics"))
		if dstRunDiag.killEvents == nil {
			unlock(&dstDiagLock)
			throw("dst: kill diagnostics allocation failed")
		}
	}
	if dstRunDiag.nkillEvents >= dstMaxExitKillEvents {
		dstRunDiag.droppedKills++
		unlock(&dstDiagLock)
		return
	}
	ev := &dstRunDiag.killEvents[dstRunDiag.nkillEvents]
	dstRunDiag.nkillEvents++
	ev.host = host
	ev.proc = proc
	ev.pid = pid
	ev.total = uint32(total)
	ev.count = uint32(len(killed))
	for i, g := range killed {
		ev.killed[i] = g
	}
	unlock(&dstDiagLock)
}

// dstBubbleStdioAppend appends an ungranted bubble write to fd 1 or fd 2 into
// the run's off-heap per-process stdio arena and returns len(p).
//
//go:linkname dstBubbleStdioAppend
func dstBubbleStdioAppend(fd int, p []byte) int {
	if len(p) == 0 {
		return 0
	}
	if raceenabled {
		racereadrangepc(unsafe.Pointer(&p[0]), uintptr(len(p)), sys.GetCallerPC(), abi.FuncPCABIInternal(dstBubbleStdioAppend))
	}
	if msanenabled {
		msanread(unsafe.Pointer(&p[0]), uintptr(len(p)))
	}
	if asanenabled {
		asanread(unsafe.Pointer(&p[0]), uintptr(len(p)))
	}
	gp := getg()
	host, proc, pid := gp.dstHost, gp.dstProc, gp.dstPid
	if pid < 0 {
		pid = -pid
	}
	lock(&dstDiagLock)
	if dstRunDiag.stdioBuf == nil {
		dstRunDiag.stdioBuf = (*dstStdioArena)(
			sysAlloc(unsafe.Sizeof(*dstRunDiag.stdioBuf), &memstats.other_sys, "dst stdio buffer"))
		dstRunDiag.stdioChunks = (*[dstStdioMaxChunks]dstStdioChunk)(
			sysAlloc(unsafe.Sizeof(*dstRunDiag.stdioChunks), &memstats.other_sys, "dst stdio chunks"))
		if dstRunDiag.stdioBuf == nil || dstRunDiag.stdioChunks == nil {
			unlock(&dstDiagLock)
			throw("dst: stdio diagnostics allocation failed")
		}
	}
	avail := int(dstStdioBufCap - dstRunDiag.stdioUsed)
	take := len(p)
	if take > avail {
		take = avail
	}
	if take > 0 {
		coalesced := false
		if dstRunDiag.nstdioChunks > 0 {
			last := &dstRunDiag.stdioChunks[dstRunDiag.nstdioChunks-1]
			if last.host == host && last.proc == proc && last.pid == pid &&
				last.fd == uint8(fd) && last.off+last.len == dstRunDiag.stdioUsed {
				last.len += uint32(take)
				coalesced = true
			}
		}
		if !coalesced {
			if dstRunDiag.nstdioChunks >= dstStdioMaxChunks {
				take = 0
			} else {
				ch := &dstRunDiag.stdioChunks[dstRunDiag.nstdioChunks]
				dstRunDiag.nstdioChunks++
				ch.host = host
				ch.proc = proc
				ch.pid = pid
				ch.fd = uint8(fd)
				ch.off = dstRunDiag.stdioUsed
				ch.len = uint32(take)
			}
		}
		if take > 0 {
			memmove(unsafe.Pointer(&dstRunDiag.stdioBuf.buf[dstRunDiag.stdioUsed]), unsafe.Pointer(&p[0]), uintptr(take))
			dstRunDiag.stdioUsed += uint32(take)
		}
	}
	if take < len(p) {
		dstRunDiag.stdioTruncated += uint64(len(p) - take)
	}
	unlock(&dstDiagLock)
	return len(p)
}

// dstSnapshotRunDiagnostics copies out the current run's off-heap causal
// timeline, killed-goroutine, stdio, and activated Sometimes fault-site
// diagnostic records after the bubble has exited.
//
//go:linkname dstSnapshotRunDiagnostics
func dstSnapshotRunDiagnostics() (
	killMeta [][5]uint64,
	killSeqs []uint64,
	killGoPCs []uintptr,
	killStartPCs []uintptr,
	killStates []string,
	droppedKillEvents uint32,
	stdioMeta [][6]uint64,
	stdioData []byte,
	stdioTruncated uint64,
	sometimesNames []string,
	sometimesMeta [][3]uint64,
	sometimesOverflow uint64,
	causalMeta [][9]uint64,
	causalStrs []string,
	causalOmitted uint64,
) {
	lock(&dstDiagLock)
	nk := int(dstRunDiag.nkillEvents)
	totalGs := 0
	for i := 0; i < nk; i++ {
		totalGs += int(dstRunDiag.killEvents[i].count)
	}
	nc := int(dstRunDiag.nstdioChunks)
	nbytes := int(dstRunDiag.stdioUsed)
	ns := int(dstRunDiag.nsometimesSites)
	nev := int(min(dstRunDiag.totalCausalEvents, uint64(dstMaxCausalEvents)))
	unlock(&dstDiagLock)

	if nk > 0 {
		killMeta = make([][5]uint64, nk)
		killSeqs = make([]uint64, 0, totalGs)
		killGoPCs = make([]uintptr, 0, totalGs)
		killStartPCs = make([]uintptr, 0, totalGs)
		killStates = make([]string, 0, totalGs)
	}
	if nc > 0 {
		stdioMeta = make([][6]uint64, nc)
	}
	if nbytes > 0 {
		stdioData = make([]byte, nbytes)
	}
	var sometimesArena []byte
	if ns > 0 {
		sometimesNames = make([]string, ns)
		sometimesMeta = make([][3]uint64, ns)
		sometimesArena = make([]byte, ns*dstSometimesNameCap)
	}
	var causalArena []byte
	if nev > 0 {
		causalMeta = make([][9]uint64, nev)
		causalStrs = make([]string, nev)
		causalArena = make([]byte, nev*dstCausalStrCap)
	}

	lock(&dstDiagLock)
	droppedKillEvents = dstRunDiag.droppedKills
	stdioTruncated = dstRunDiag.stdioTruncated
	sometimesOverflow = dstRunDiag.sometimesOverflow
	nk = min(nk, int(dstRunDiag.nkillEvents))
	killMeta = killMeta[:nk]
	for i := 0; i < nk; i++ {
		ev := &dstRunDiag.killEvents[i]
		startIdx := uint64(len(killSeqs))
		cnt := ev.count
		if rem := cap(killSeqs) - len(killSeqs); int(cnt) > rem {
			cnt = uint32(rem)
		}
		for j := uint32(0); j < cnt; j++ {
			g := ev.killed[j]
			killSeqs = append(killSeqs, g.seq)
			killGoPCs = append(killGoPCs, g.gopc)
			killStartPCs = append(killStartPCs, g.startpc)
			state := "runnable"
			if g.status == _Gwaiting {
				if s := waitReason(g.waitReason).String(); s != "" {
					state = s
				} else {
					state = "waiting"
				}
			}
			killStates = append(killStates, state)
		}
		killMeta[i] = [5]uint64{
			uint64(ev.host),
			uint64(ev.proc),
			uint64(uint32(ev.pid)),
			uint64(ev.total),
			startIdx | (uint64(cnt) << 32),
		}
	}
	nc = min(nc, int(dstRunDiag.nstdioChunks))
	stdioMeta = stdioMeta[:nc]
	for i := 0; i < nc; i++ {
		ch := &dstRunDiag.stdioChunks[i]
		stdioMeta[i] = [6]uint64{
			uint64(ch.host),
			uint64(ch.proc),
			uint64(uint32(ch.pid)),
			uint64(ch.fd),
			uint64(ch.off),
			uint64(ch.len),
		}
	}
	nbytes = min(nbytes, int(dstRunDiag.stdioUsed))
	stdioData = stdioData[:nbytes]
	if nbytes > 0 {
		copy(stdioData, dstRunDiag.stdioBuf.buf[:nbytes])
	}
	ns = min(ns, int(dstRunDiag.nsometimesSites))
	sometimesNames = sometimesNames[:ns]
	sometimesMeta = sometimesMeta[:ns]
	for i := 0; i < ns; i++ {
		ent := &dstRunDiag.sometimesSites[i]
		prefixLen := min(ent.nameLen, dstSometimesNameCap)
		off := i * dstSometimesNameCap
		if prefixLen > 0 {
			copy(sometimesArena[off:off+prefixLen], ent.namePrefix[:prefixLen])
		}
		sometimesMeta[i] = [3]uint64{
			ent.hitCount,
			uint64(ent.firstAtNs),
			uint64(ent.nameLen),
		}
	}
	totalEv := dstRunDiag.totalCausalEvents
	availEv := int(min(totalEv, uint64(dstMaxCausalEvents)))
	nev = min(nev, availEv)
	causalMeta = causalMeta[:nev]
	causalStrs = causalStrs[:nev]
	if totalEv > uint64(nev) {
		causalOmitted = totalEv - uint64(nev)
	}
	startSlot := 0
	if totalEv > uint64(nev) {
		startSlot = int((totalEv - uint64(nev)) % dstMaxCausalEvents)
	}
	for i := 0; i < nev; i++ {
		slot := (startSlot + i) % dstMaxCausalEvents
		ev := &dstRunDiag.causalEvents[slot]
		prefixLen := min(ev.strLen, dstCausalStrCap)
		off := i * dstCausalStrCap
		if prefixLen > 0 {
			copy(causalArena[off:off+prefixLen], ev.str[:prefixLen])
		}
		causalMeta[i] = [9]uint64{
			ev.seq,
			uint64(ev.atNs),
			uint64(ev.kind) | (uint64(ev.flags) << 8),
			uint64(ev.hostA) | (uint64(ev.hostB) << 32),
			uint64(ev.proc) | (uint64(uint32(ev.pid)) << 32),
			uint64(ev.arg0),
			uint64(ev.arg1),
			uint64(ev.arg2),
			uint64(ev.strLen),
		}
	}
	unlock(&dstDiagLock)
	for i := 0; i < ns; i++ {
		prefixLen := min(int(sometimesMeta[i][2]), dstSometimesNameCap)
		if prefixLen > 0 {
			sometimesNames[i] = unsafe.String(&sometimesArena[i*dstSometimesNameCap], prefixLen)
		}
	}
	for i := 0; i < nev; i++ {
		prefixLen := min(int(causalMeta[i][8]), dstCausalStrCap)
		if prefixLen > 0 {
			causalStrs[i] = unsafe.String(&causalArena[i*dstCausalStrCap], prefixLen)
		}
	}
	return
}
