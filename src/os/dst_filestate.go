// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	rtatomic "internal/runtime/atomic"
	isync "internal/sync"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"
	"weak"
)

// The DST per-object state tables hold os.file's simulated backing and
// virtual-fd map (and, in dst_root.go, os.root's simulated root) OUT OF
// LINE, so both types keep upstream's exact shape in every build mode
// (design.md, "Untagged footprint (contract)", the type-shape clause).
// The row index rides the object's existing descriptor slot — a value,
// never a field: dstNewFile and dstNewRoot already park the sentinel -1
// in pfd.Sysfd and root.fd (a simulated object has no host descriptor),
// and every index encodes below it as -2-idx, still negative, so every
// not-yet-gated path that would have failed EBADF on -1 fails EBADF
// identically. The lookup is one field load and compare (host objects:
// nothing else) plus a spine load and two dependent loads (simulated
// objects) — the out-of-line price on the simulation's per-operation
// path, measured against the in-record field by the SimFile benchmarks
// beside the suite.
//
// Row lifetime equals what the fields' was, exactly: a row is created
// before the object escapes its constructor, survives Close (a closed
// simulated handle still answers through its backend, so
// read-after-close stays production-shaped, and a leaked handle from a
// dead run keeps its backend so the dead-run gates refuse it by name
// instead of the handle decaying into a host EBADF), and is reclaimed
// only after the OBJECT is collected: each row carries a weak backref
// to its object, and the sweep releases exactly the rows whose backref
// died. No callback rides the run-scoped cleanup/finalizer channel —
// that channel discards a dead simulated process's callbacks by
// design, which would leak every row (and its pinned backend graph)
// a simulated process registered. The sweep runs at RUN TEARDOWN only
// (dstFSRunTeardown — host context, after the bubble has exited):
// weak.Value can park its goroutine on an in-flight GC's mark
// termination, which inside a bubble would be a wait on a
// nondeterministic event under the table mutex, so no in-bubble path
// (register, the epoch roll) ever sweeps. The recorded bound: in-run
// growth is at most the run's registrations — negligible beyond the
// run's own footprint, since a row is two words plus state whose
// backend graph the run's tree pins until teardown regardless — and a
// row is reclaimed at the first teardown after its object's
// collection, so growth across runs comes only from objects still
// referenced or not yet collected.
//
// Free-list index reuse is sound because a row is released only when
// its object has been COLLECTED — no reachable object can carry the
// slot — and every in-flight operation pins its object across the
// derived-index window (runtime.KeepAlive at the accessors and across
// dstFD): a derived index alone must never outlive its object's
// liveness, or a recycled slot would read another object's row.
//
// Storage is an immutable spine of fixed chunks: the spine grows
// copy-on-write under the mutex and chunks never move, so a reader
// needs no lock — an atomic spine load, a chunk index, an atomic cell
// load. Writers (register, sweep) serialize on the mutex.
const dstStateChunk = 512

type dstStateRow[T any, S any] struct {
	obj   weak.Pointer[T]
	state S
}

type dstStateChunkArr[T any, S any] [dstStateChunk]atomic.Pointer[dstStateRow[T, S]]

type dstStateTable[T any, S any] struct {
	mu    isync.KernelMutex
	spine atomic.Pointer[[]*dstStateChunkArr[T, S]]
	next  int
	free  []int
}

// register stores state in a fresh row backref'd to obj and returns the
// row's index.
func (t *dstStateTable[T, S]) register(obj *T, state S) int {
	row := &dstStateRow[T, S]{obj: weak.Make(obj), state: state}
	t.mu.Lock()
	var idx int
	if n := len(t.free); n > 0 {
		idx = t.free[n-1]
		t.free = t.free[:n-1]
	} else {
		idx = t.next
		t.next++
		if spine := t.spine.Load(); spine == nil || idx/dstStateChunk >= len(*spine) {
			var old []*dstStateChunkArr[T, S]
			if spine != nil {
				old = *spine
			}
			grown := make([]*dstStateChunkArr[T, S], len(old)+1)
			copy(grown, old)
			grown[len(old)] = new(dstStateChunkArr[T, S])
			t.spine.Store(&grown)
		}
	}
	(*t.spine.Load())[idx/dstStateChunk][idx%dstStateChunk].Store(row)
	t.mu.Unlock()
	return idx
}

// get returns the state at idx, or nil for a released row or an index
// the table never issued.
func (t *dstStateTable[T, S]) get(idx int) *S {
	spine := t.spine.Load()
	if spine == nil || idx < 0 || idx/dstStateChunk >= len(*spine) {
		return nil
	}
	row := (*spine)[idx/dstStateChunk][idx%dstStateChunk].Load()
	if row == nil {
		return nil
	}
	return &row.state
}

// sweep releases every row whose object has been collected. Host
// context only: weak.Value can park on an in-flight GC (see the
// package comment above).
func (t *dstStateTable[T, S]) sweep() {
	t.mu.Lock()
	t.sweepLocked()
	t.mu.Unlock()
}

func (t *dstStateTable[T, S]) sweepLocked() {
	spine := t.spine.Load()
	if spine == nil {
		return
	}
	for idx := 0; idx < t.next; idx++ {
		cell := &(*spine)[idx/dstStateChunk][idx%dstStateChunk]
		row := cell.Load()
		if row == nil || row.obj.Value() != nil {
			continue
		}
		cell.Store(nil)
		t.free = append(t.free, idx)
	}
}

// dstStateIndex converts between a descriptor-slot value and a table
// index: simulated objects park -2-idx below the -1 sentinel.
func dstStateIndex(slot int) (int, bool) {
	if slot > -2 {
		return 0, false
	}
	return -2 - slot, true
}

func dstStateSlot(idx int) int { return -2 - idx }

// dstOpenDesc is a simulated open description stored inside dstFileState and
// per-process virtual FD slots (*dstFile, *dstProcFile, *dstBadFDFile, or a
// non-FD-table dstFileBackend). Handle-scoped operations dispatch through
// dstFileState, keeping shared open descriptions free of unreachable shims.
type dstOpenDesc any

type dstFileState struct {
	backend           dstOpenDesc
	name              string
	epoch             uint64
	openerHost        uint32
	openerProc        uint32
	primaryFD         int            // -1 when non-virtual-FD or unbound, guarded by dstFDRegistry.mu
	auxFDs            map[uint32]int // cross-proc Fd() slots on openerHost, guarded by dstFDRegistry.mu
	closeCalled       bool           // (*os.File).Close() called, guarded by dstFDRegistry.mu
	rawInvalidated    bool           // primaryFD closed or overwritten via raw FD or teardown, guarded by dstFDRegistry.mu
	badFinalized      bool           // deferred *dstBadFDFile close Sync emitted, guarded by dstFDRegistry.mu
	rawRefs           int            // active RawConn callbacks across all procs, guarded by dstFDRegistry.mu
	pollable          bool           // handle registered with virtual poller for deadlines and EAGAIN waits
	clearNonblockOnFd bool           // (*os.File).Fd() clears O_NONBLOCK on shared open description, guarded by dstFDRegistry.mu
	rd                time.Time      // per-handle read deadline, guarded by pe.p.mu for *dstPipeEnd
	wd                time.Time      // per-handle write deadline, guarded by pe.p.mu for *dstPipeEnd
	closeSync         uint64         // guarded by dstFDRegistry.mu
}

var _ dstFileBackend = (*dstFileState)(nil)

var dstFileStates dstStateTable[file, dstFileState]

// dstRootStates is the root twin (dst_root.go); declared here so the
// teardown sweep below covers every platform this file builds on.
var dstRootStates dstStateTable[root, dstRoot]

// dstStateTablesSweep reclaims every collected object's row, files and
// roots alike. Called by dstFSRunTeardown — host context, bubble dead.
func dstStateTablesSweep() {
	dstFileStates.sweep()
	dstRootStates.sweep()
}

// dstFileStateStats reports the file table's high-water index and
// free-list length. Test-only linkname: anti-vacuity teeth for the
// teardown-sweep test in testing/simulation.
//
//go:linkname dstFileStateStats
func dstFileStateStats() (next, free int) {
	dstFileStates.mu.Lock()
	defer dstFileStates.mu.Unlock()
	return dstFileStates.next, len(dstFileStates.free)
}

// dstSysfd atomically loads f.pfd.Sysfd via internal/runtime/atomic so
// pre-fdmu DST interception checks on host *File handles never race with
// internal/poll.(*FD).destroy clearing Sysfd to -1 during a concurrent Close,
// without adding DPOR sync/atomic decision points or spurious TSan acquire
// edges (preserving stdio Explore neutrality).
func dstSysfd(f *file) int {
	return int(rtatomic.Loaduintptr((*uintptr)(unsafe.Pointer(&f.pfd.Sysfd))))
}

func dstRegisterFileState(f *file, st dstFileState) *dstFileState {
	if st.name == "" && f != nil {
		st.name = f.name
	}
	idx := dstFileStates.register(f, st)
	rtatomic.Storeuintptr((*uintptr)(unsafe.Pointer(&f.pfd.Sysfd)), uintptr(dstStateSlot(idx)))
	return dstFileStates.get(idx)
}

// dstSetFileBackend attaches a simulated backing to a newly built
// file; dstNewFile calls it before the *File escapes. The row index
// lands in pfd.Sysfd, below the -1 sentinel.
func dstSetFileBackend(f *file, b dstOpenDesc) {
	host, proc := dstFSCurrentNode()
	dstRegisterFileState(f, dstFileState{
		backend:    b,
		epoch:      dstFSEpoch(),
		openerHost: host,
		openerProc: proc,
		primaryFD:  -1,
	})
}

func dstFileStateOf(f *file) *dstFileState {
	idx, ok := dstStateIndex(dstSysfd(f))
	if !ok {
		return nil
	}
	s := dstFileStates.get(idx)
	// The object, not the derived index, is the row's lifetime anchor:
	// keep it reachable past the lookup so the row cannot be swept and
	// its slot recycled mid-derivation.
	runtime.KeepAlive(f)
	return s
}

// dstBackendOf is a free function, deliberately not a method: a method
// on file would enter the type's — and, promoted, os.File's — declared
// method set, exactly the analyzer-observable shape change the
// type-shape clause forbids (design.md, INV-TYPESHAPE).
//
// Returning *dstFileState enforces per-handle (*os.File) closure ahead
// of the underlying shared open description so closing one *os.File
// makes that handle return ErrClosed even when a dup'd virtual FD or
// second os.NewFile handle keeps the shared open description live.
func dstBackendOf(f *file) dstFileBackend {
	if s := dstFileStateOf(f); s != nil {
		return s
	}
	return nil
}

func (s *dstFileState) closeCaller() error {
	if gate, ok := s.backend.(interface{ closeCaller() error }); ok {
		return gate.closeCaller()
	}
	return nil
}

func (s *dstFileState) read(b []byte) (int, error) {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.readForState(s, b, false)
	case *dstProcFile:
		return d.readForState(s, b, false)
	case *dstPipeEnd:
		return d.readForState(s, b, false)
	default:
		return s.backend.(dstFileBackend).read(b)
	}
}

func (s *dstFileState) pread(b []byte, off int64) (int, error) {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.preadForState(s, b, off, false)
	case *dstProcFile:
		return d.preadForState(s, b, off, false)
	case *dstPipeEnd:
		return d.preadForState(s, off, false)
	default:
		return s.backend.(dstFileBackend).pread(b, off)
	}
}

func (s *dstFileState) write(b []byte) (int, error) {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.writeForState(s, b, true, false)
	case *dstProcFile:
		return d.writeForState(s, false)
	case *dstPipeEnd:
		return d.writeForState(s, b, false)
	default:
		return s.backend.(dstFileBackend).write(b)
	}
}

func (s *dstFileState) pwrite(b []byte, off int64) (int, error) {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.pwriteForState(s, b, off, false)
	case *dstProcFile:
		return d.pwriteForState(s, off, false)
	case *dstPipeEnd:
		return d.pwriteForState(s, off, false)
	default:
		return s.backend.(dstFileBackend).pwrite(b, off)
	}
}

func (s *dstFileState) seek(offset int64, whence int) (int64, error) {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.seekForState(s, offset, whence, false)
	case *dstProcFile:
		return d.seekForState(s, offset, whence, false)
	case *dstPipeEnd:
		return d.seekForState(s, false)
	default:
		return s.backend.(dstFileBackend).seek(offset, whence)
	}
}

func (s *dstFileState) truncate(size int64) error {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.truncateForState(s, size)
	case *dstProcFile:
		return d.truncateForState(s, size)
	case *dstPipeEnd:
		return d.truncateForState(s, size)
	default:
		return s.backend.(dstFileBackend).truncate(size)
	}
}

func (s *dstFileState) sync() error {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.syncForState(s, false)
	case *dstProcFile:
		return d.syncForState(s, false)
	case *dstPipeEnd:
		return d.syncForState(s, false)
	default:
		return s.backend.(dstFileBackend).sync()
	}
}

func (s *dstFileState) chdirHandle() error {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.chdirForState(s, false)
	case *dstProcFile:
		return d.chdirForState(s, false)
	case *dstPipeEnd:
		return d.chdirForState(s, false)
	default:
		return s.backend.(dstFileBackend).chdirHandle()
	}
}

func (s *dstFileState) stat() (FileInfo, error) {
	var fi dstFileInfo
	var err error
	switch d := s.backend.(type) {
	case *dstFile:
		fi, err = d.statValForState(s, false)
	case *dstProcFile:
		fi, err = d.statValForState(s, false)
	case *dstPipeEnd:
		fi, err = d.statValForState(s, false)
	default:
		return s.backend.(dstFileBackend).stat()
	}
	if err != nil {
		return nil, err
	}
	return &fi, nil
}

func (s *dstFileState) readdir(n int, mode readdirMode, inRoot bool) ([]string, []DirEntry, []FileInfo, error) {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.readdirForState(s, n, mode, inRoot)
	case *dstProcFile:
		return d.readdirForState(s, n, mode, inRoot)
	case *dstPipeEnd:
		return d.readdirForState(s)
	default:
		return s.backend.(dstFileBackend).readdir(n, mode, inRoot)
	}
}

func (s *dstFileState) chmodHandle(mode FileMode) error {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.chmodForState(s, mode, false)
	case *dstProcFile:
		return d.chmodForState(s, mode, false)
	case *dstPipeEnd:
		return d.chmodForState(s, mode, false)
	default:
		return s.backend.(dstFileBackend).chmodHandle(mode)
	}
}

func (s *dstFileState) chownHandle(uid, gid int) error {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.chownForState(s, uid, gid, false)
	case *dstProcFile:
		return d.chownForState(s, uid, gid, false)
	case *dstPipeEnd:
		return d.chownForState(s, uid, gid, false)
	default:
		return s.backend.(dstFileBackend).chownHandle(uid, gid)
	}
}

func (s *dstFileState) setDeadline(rd, wd bool, t time.Time) error {
	switch d := s.backend.(type) {
	case *dstFile:
		return d.setDeadlineForState(s, rd, wd, t)
	case *dstProcFile:
		return d.setDeadlineForState(s, rd, wd, t)
	case *dstPipeEnd:
		return d.setDeadlineForState(s, rd, wd, t)
	default:
		return s.backend.(dstFileBackend).setDeadline(rd, wd, t)
	}
}
