// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

// Indexed conflict detection for the offline DPOR access passes. The dependency
// relation pairs only accesses whose byte intervals overlap, so concurrent
// conflicting-pair enumeration for source-set race analysis and replay-force
// promotion, as well as dporTraceClocks conflict edges, need only each
// access's PER-ADDRESS history rather than the whole log. These indexes bucket
// the log by the 256-byte pages an interval covers, mirroring the runtime's
// live-filter page index in runtime/dst_explore.go, and consult same-page
// histories instead of scanning all prior accesses. All-pairs scans are
// quadratic in log length and take minutes on ~65k-access schedules.
//
// Both indexes are EXACT rather than approximate: the enumerated pair set, its
// processing order, and the computed clocks are identical to the all-pairs
// scans, preserving DPOR completeness and replay determinism unchanged:
//
//   - Concurrency needs no per-pair clock test. In dporClocks vector clocks an
//     access's own component equals its per-goroutine ordinal because it ticks
//     once per own access and cross-goroutine merges never raise a component
//     above its owner's tick count. For i < j in commit order, j cannot
//     happen-before i because j's tick did not exist at i's snapshot. Thus for
//     cross-goroutine i < j, concurrent(i, j) holds iff
//     ord(i) > clk[j][pidx(seq_i)]. A goroutine's accesses concurrent with j
//     form a contiguous TAIL of its history located by binary search over
//     ordinals without per-pair happens-before checks.
//
//   - dporTraceClocks conflict edges need only the LAST conflicting access per
//     goroutine: same-goroutine clock snapshots grow monotonically, so merging
//     the last conflicting access's clock is identical to merging every earlier
//     same-goroutine conflicting clock.
//
// Interval handling: an access spanning more than accIdxMaxSpan pages is held
// on a small always-consulted large list instead of being indexed under every
// page, and a QUERY spanning more than accIdxMaxQuery pages falls back to the
// exact full scan of the prior log. Wide range accesses from composite copies
// are rare, so both fallbacks stay off the hot path.

import "sort"

const (
	accIdxPageShift = 8  // 256-byte pages, as the runtime's live-filter index
	accIdxMaxSpan   = 8  // pages an access is indexed under before the large list
	accIdxMaxQuery  = 64 // pages a query walks before falling back to the full scan
)

func accIdxPages(addr, size uintptr) (start, end uintptr) {
	return addr >> accIdxPageShift, (accessRangeEnd(addr, size) - 1) >> accIdxPageShift
}

// accPairEntry is one indexed access holding its log index and its goroutine's
// per-goroutine ordinal (own vector-clock component), ascending in both within
// a history. int32 log indices are safe because access-log capacity is clamped
// to exploreBudgetClamp at half MaxInt32, leaving room for the runtime's
// 2x-sized 1-based int32 page-node pool. The default capacity is
// exploreMaxAccesses (1<<16), and ExploreOptions.MaxAccesses clamps at
// exploreBudgetClamp while MaxSteps raises only the decision budget.
type accPairEntry struct {
	log int32
	ord uint32
}

// accPairHist is one goroutine's access history on one page.
type accPairHist struct {
	seq     uint64
	entries []accPairEntry
}

// accPairPage holds the per-goroutine histories of one page in deterministic
// first-touch commit order.
type accPairPage struct {
	procs []*accPairHist
}

// accPairIndex indexes accesses for concurrent-conflicting-pair enumeration.
type accPairIndex struct {
	pages map[uintptr]*accPairPage
	large []int32 // log indices of accesses spanning > accIdxMaxSpan pages, ascending
}

func (ix *accPairIndex) add(tr exploreTrace, k int, ord uint32) {
	addr := tr.accAddr[k]
	if addr == 0 {
		return // no conflict identity, so it can never pair
	}
	start, end := accIdxPages(addr, accessSize(tr, k))
	if end-start >= accIdxMaxSpan {
		ix.large = append(ix.large, int32(k))
		return
	}
	seq := tr.accSeq[k]
	for p := start; p <= end; p++ {
		pg := ix.pages[p]
		if pg == nil {
			pg = &accPairPage{}
			ix.pages[p] = pg
		}
		var h *accPairHist
		for _, ph := range pg.procs {
			if ph.seq == seq {
				h = ph
				break
			}
		}
		if h == nil {
			h = &accPairHist{seq: seq}
			pg.procs = append(pg.procs, h)
		}
		h.entries = append(h.entries, accPairEntry{log: int32(k), ord: ord})
	}
}

// appendConcurrentConflicting appends to dst the log indices i < j that
// conflict with j (overlapping intervals, >=1 write, different goroutine) and
// are concurrent with j under clk, matching the all-pairs
// `accessConflict && dporConcurrent` filter. Results are unsorted and each
// index appears once because pairs spanning multiple shared pages are emitted
// only at their first common page.
func (ix *accPairIndex) appendConcurrentConflicting(dst []int, tr exploreTrace, clk [][]uint32, pidx map[uint64]int, j int) []int {
	jAddr := tr.accAddr[j]
	if jAddr == 0 {
		return dst
	}
	jSize := accessSize(tr, j)
	jSeq := tr.accSeq[j]
	start, end := accIdxPages(jAddr, jSize)
	if end-start >= accIdxMaxQuery {
		// A range so large that walking its pages costs more than the exact
		// full scan of the prior log: same semantics, rare.
		for i := 0; i < j; i++ {
			if accessConflict(tr, i, j) && dporConcurrent(clk, pidx, tr, i, j) {
				dst = append(dst, i)
			}
		}
		return dst
	}
	for p := start; p <= end; p++ {
		pg := ix.pages[p]
		if pg == nil {
			continue
		}
		for _, h := range pg.procs {
			if h.seq == jSeq {
				continue
			}
			bound := clk[j][pidx[h.seq]]
			// First entry with ord > bound: entries at or below bound
			// happen-before j, and the remaining slice is the concurrent tail.
			lo, hi := 0, len(h.entries)
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if h.entries[mid].ord > bound {
					hi = mid
				} else {
					lo = mid + 1
				}
			}
			for _, e := range h.entries[lo:] {
				i := int(e.log)
				if !accessConflict(tr, i, j) {
					continue
				}
				// Emit a multi-shared-page pair only at the FIRST common page
				// so each pair appears exactly once, matching the all-pairs scan.
				if fp, _ := accIdxPages(tr.accAddr[i], accessSize(tr, i)); max(fp, start) != p {
					continue
				}
				dst = append(dst, i)
			}
		}
	}
	for _, l := range ix.large {
		i := int(l)
		if !accessConflict(tr, i, j) {
			continue
		}
		pi := pidx[tr.accSeq[i]]
		if clk[j][pi] >= clk[i][pi] {
			continue // i happens-before j
		}
		dst = append(dst, i)
	}
	return dst
}

// forEachConcurrentConflictingPair streams every concurrent conflicting pair
// of access-log entries to visit in all-pairs scan order: j ascending and i
// descending within each j. clk and pidx are dporClocks sync-HB clocks for tr.
// Pairs are streamed rather than materialized because a race-dense trace has
// O(n^2) pairs while the per-j candidate buffer stays bounded by j's
// concurrency window.
func forEachConcurrentConflictingPair(tr exploreTrace, clk [][]uint32, pidx map[uint64]int, visit func(i, j int)) {
	ix := &accPairIndex{pages: map[uintptr]*accPairPage{}}
	var cand []int
	for j := range tr.accSeq {
		cand = ix.appendConcurrentConflicting(cand[:0], tr, clk, pidx, j)
		// Sort descending by i in O(w log w) to match the all-pairs scan order
		// without degrading to cubic total work on wide concurrency windows.
		// Candidate indices are unique, so sorting fixes the exact order.
		sort.Sort(sort.Reverse(sort.IntSlice(cand)))
		for _, i := range cand {
			visit(i, j)
		}
		ix.add(tr, j, clk[j][pidx[tr.accSeq[j]]])
	}
}

// accLastGroup summarizes one goroutine's accesses to one exact byte interval
// on one page: the last access of any kind and the last write, as log index+1
// (0 = none).
type accLastGroup struct {
	seq        uint64
	addr, size uintptr
	lastAny    int32
	lastWrite  int32
}

// accLastIndex indexes accesses for dporTraceClocks conflict edges, tracking
// the last read and write log indices per page and (goroutine, exact interval).
// Merging only these last indices is identical to merging every conflicting
// prior access because same-goroutine clock snapshots grow monotonically.
type accLastIndex struct {
	pages map[uintptr][]accLastGroup
	large []int32
}

func (ix *accLastIndex) add(tr exploreTrace, k int) {
	addr := tr.accAddr[k]
	if addr == 0 {
		return
	}
	size := accessSize(tr, k)
	start, end := accIdxPages(addr, size)
	if end-start >= accIdxMaxSpan {
		ix.large = append(ix.large, int32(k))
		return
	}
	seq := tr.accSeq[k]
	for p := start; p <= end; p++ {
		groups := ix.pages[p]
		gi := -1
		for i := range groups {
			if groups[i].seq == seq && groups[i].addr == addr && groups[i].size == size {
				gi = i
				break
			}
		}
		if gi < 0 {
			groups = append(groups, accLastGroup{seq: seq, addr: addr, size: size})
			gi = len(groups) - 1
		}
		groups[gi].lastAny = int32(k) + 1
		if tr.accWrite[k] {
			groups[gi].lastWrite = int32(k) + 1
		}
		ix.pages[p] = groups
	}
}

// appendConflictDominators appends to dst a set of earlier accesses
// conflicting with li whose clocks dominate every earlier conflicting access's
// clock. This consists of the per-(page, goroutine, interval) last matching
// access plus any conflicting large-list accesses, or the exact scan set for a
// very wide li. Order is deterministic, and duplicate indices from multi-page
// groups are harmless because vector-clock merge is idempotent.
func (ix *accLastIndex) appendConflictDominators(dst []int, tr exploreTrace, li int) []int {
	addr := tr.accAddr[li]
	if addr == 0 {
		return dst
	}
	size := accessSize(tr, li)
	seq := tr.accSeq[li]
	write := tr.accWrite[li]
	start, end := accIdxPages(addr, size)
	if end-start >= accIdxMaxQuery {
		for m := 0; m < li; m++ {
			if accessConflict(tr, m, li) {
				dst = append(dst, m)
			}
		}
		return dst
	}
	for p := start; p <= end; p++ {
		for _, g := range ix.pages[p] {
			if g.seq == seq || !accessOverlap(addr, size, g.addr, g.size) {
				continue
			}
			// li read: only prior writes conflict. li write: any prior access
			// does, and lastAny dominates lastWrite.
			last := g.lastWrite
			if write {
				last = g.lastAny
			}
			if last != 0 {
				dst = append(dst, int(last)-1)
			}
		}
	}
	for _, l := range ix.large {
		if m := int(l); accessConflict(tr, m, li) {
			dst = append(dst, m)
		}
	}
	return dst
}
