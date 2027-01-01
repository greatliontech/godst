// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"cmp"
	"internal/filepathlite"
	"internal/poll"
	"internal/stringslite"
	isync "internal/sync"
	"io"
	"io/fs"
	"path"
	"slices"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe" // go:linkname + coarse-dependency node identities
)

// Under deterministic simulation testing (testing/simulation), the filesystem
// is virtualized to a per-bubble in-memory tree: the exported os surface stops
// touching the host and operates on simulated nodes, reset per run by the run
// epoch (the same mechanism as the net registry). The tree starts EMPTY — the
// host filesystem is never visible under a run; a host path is machine state
// and reading it would make runs machine-dependent. All operations execute
// synchronously on the calling goroutine, so determinism rides the schedule:
// no new scheduler choices, no new RNG. Authoritative model and the durability
// contract: docs/dst/design.md "In-memory deterministic filesystem".
//
// Exported operations not yet modeled are FENCED while a run is active — they
// fail with a deterministic "unsupported under deterministic simulation"
// *PathError/*LinkError instead of leaking to the host (the host-isolation
// invariant). Later increments replace fences with implementations.

//go:linkname dstFSActive runtime.dstActive
func dstFSActive() bool

// The generic per-run epoch; the symbol predates this feature (the net
// registry named it), and both registries key off the same counter.
//
//go:linkname dstFSEpoch runtime.dstNetEpoch
func dstFSEpoch() uint64

// dstFS is the process-global simulated filesystem. The tree is per HOST: each
// host (testing/simulation.Host) owns its own root, so co-located processes share a
// filesystem while different hosts are isolated — process A on host hA cannot
// observe or mutate host hB's files except over the simulated network
// (DST-NODE-ISOLATION). The working directory is per PROCESS: a path into the
// process's host tree, so one process's Chdir does not move another's even on the
// same host. Both maps are keyed by the run epoch (reset in dstFSRoll) so a new run
// starts fresh even without a teardown; the run's HOST residue (page-cache memfds
// and the mapping region) is additionally released eagerly at run end
// (dstFSRunTeardown). The default host/process (id 0 — a program
// that declares neither) is one host, one process, identical to a plain run. All
// node state is guarded by mu; per-handle state by the handle's own mutex, acquired
// before mu where both are needed.
var dstFS struct {
	mu      isync.KernelMutex
	epoch   uint64
	disks   map[uint32]*dstFSDisk // host id -> the host's in-memory tree
	cwds    map[[2]uint32]dstPath // (host id, process id) -> that process's working directory (mnt, dentry)
	nextIno uint64                // last synthetic inode number handed out (dstFSAllocIno)
	// backed lists every regular node of the run — each is born with a page
	// cache — so the run's end can close their descriptors and take back the
	// mapping region in one stroke (dstNodeReleaseRunLocked).
	backed []*dstFSNode
	// procPins indexes open descriptions holding active in-flight blocking-lock
	// fdget pins (pinOpenLocked) by process slot so exit/crash checks and
	// teardown run in O(1) when unpinned without scanning other hosts' open
	// files or allocating on the SUT heap.
	procPins map[uint32][]dstLockableDesc
}

type dstLockableDesc interface {
	dstOpenDesc
	openSeqVal() uint64
	coarseLockDep(writeLockTable bool)
	coarseLockWakeDep(writeLockTable bool)
	enterLock() (flock *dstFlockState, ofd *dstOFDState, canRead, canWrite bool, seekCur, seekEnd int64, err error)
	leaveLock()
	pinOpenLocked(proc uint32)
	unpinOpen(proc uint32)
	releaseProcPin(proc uint32)
	flockClosedInRun() bool
	enterClosedLock() (flock *dstFlockState, ofd *dstOFDState, errno syscall.Errno)
	storePendingLocksLocked(setFlock, hasFlock, setOFD, hasOFD bool)
}

// dstFSModeMask is the modeled metadata mode-bit set: the permission bits
// plus the bits Chmod can set (setuid/setgid/sticky). Which bits a given
// CREATE surface accepts is upstream's contract, enforced at the public API
// before any backend dispatch (Root's create operations accept 0o777 only);
// this mask is what the tree stores and Chmod changes; dstFSNewNode
// applies it, so no creation path can differ.
const dstFSModeMask = ModePerm | ModeSetuid | ModeSetgid | ModeSticky

const (
	dstSimUID     uint32 = 7777
	dstSimGID     uint32 = 7777
	dstNoChangeID uint32 = ^uint32(0)

	dstPermRead  FileMode = 0o400
	dstPermWrite FileMode = 0o200
	dstPermExec  FileMode = 0o100
)

var dstOpenFiles struct {
	mu    isync.KernelMutex
	epoch uint64
	files map[dstOpenDesc]dstOpenFileEntry
	seq   uint64 // per-run registration counter (see dstOpenFileEntry.seq)
}

type dstOpenFileEntry struct {
	// host and proc attribute the open file description to its owning machine
	// and process. A process crash closes a PROCESS's files; a host crash
	// closes a HOST's — different sets, because a Host body with no Process
	// declaration runs as the root process (proc 0), which every host shares.
	// Keying host teardown by proc would close a sibling host's files
	// (DST-FAULT-VICTIM).
	host uint32
	proc uint32
	// seq stamps each registration in open order — a pure function of the
	// schedule — so teardown closes a victim's files in that order, never the
	// pointer-keyed map's iteration order (run-varying even under the fixed
	// -tags dst hash key: addresses aren't reproducible). Close order is
	// observable: each close's flock release can wake blocked waiters, so a
	// varying order would fork the schedule (DST-FAULT-REPLAY).
	seq uint64
}

func dstOpenFilesRollLocked() {
	if e := dstFSEpoch(); e != dstOpenFiles.epoch || dstOpenFiles.files == nil {
		dstOpenFiles.epoch = e
		dstOpenFiles.files = make(map[dstOpenDesc]dstOpenFileEntry)
		dstOpenFiles.seq = 0
	}
}

func dstRegisterOpenFile(d dstOpenDesc, host, proc uint32) uint64 {
	dstOpenFiles.mu.Lock()
	dstOpenFilesRollLocked()
	dstOpenFiles.seq++
	seq := dstOpenFiles.seq
	dstOpenFiles.files[d] = dstOpenFileEntry{host: host, proc: proc, seq: seq}
	dstOpenFiles.mu.Unlock()
	return seq
}

func dstUnregisterOpenFile(d dstOpenDesc) {
	dstOpenFiles.mu.Lock()
	if dstOpenFiles.files != nil && dstOpenFiles.epoch == dstFSEpoch() {
		delete(dstOpenFiles.files, d)
	}
	dstOpenFiles.mu.Unlock()
}

func dstIsFDTableBackend(b dstOpenDesc) bool {
	switch b.(type) {
	case *dstFile, *dstProcFile, *dstPipeEnd:
		return true
	}
	return false
}

func dstRemoveProcPinLocked(proc uint32, d dstLockableDesc) {
	list := dstFS.procPins[proc]
	for i, f := range list {
		if f == d {
			list = slices.Delete(list, i, i+1)
			if len(list) == 0 {
				delete(dstFS.procPins, proc)
			} else {
				dstFS.procPins[proc] = list
			}
			return
		}
	}
}

func dstHasProcOpenPins(proc uint32) bool {
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	if dstFS.disks == nil || dstFS.epoch != dstFSEpoch() {
		return false
	}
	return len(dstFS.procPins[proc]) > 0
}

func dstReleaseProcOpenPins(proc uint32) {
	var stackBuf [8]dstLockableDesc
	dstFS.mu.Lock()
	if dstFS.disks == nil || dstFS.epoch != dstFSEpoch() || len(dstFS.procPins[proc]) == 0 {
		dstFS.mu.Unlock()
		return
	}
	src := dstFS.procPins[proc]
	var files []dstLockableDesc
	if len(src) <= len(stackBuf) {
		files = append(stackBuf[:0], src...)
	} else {
		files = slices.Clone(src)
	}
	delete(dstFS.procPins, proc)
	dstFS.mu.Unlock()

	slices.SortFunc(files, func(a, b dstLockableDesc) int { return cmp.Compare(a.openSeqVal(), b.openSeqVal()) })
	for _, d := range files {
		d.releaseProcPin(proc)
	}
}

func dstHasOpenProcFiles(proc uint32) bool {
	dstOpenFiles.mu.Lock()
	defer dstOpenFiles.mu.Unlock()
	if dstOpenFiles.files == nil || dstOpenFiles.epoch != dstFSEpoch() {
		return false
	}
	for b, entry := range dstOpenFiles.files {
		if !dstIsFDTableBackend(b) && entry.proc == proc {
			return true
		}
	}
	return false
}

// dstCloseProcFiles closes non-FD-table handles (pipes, inherited capabilities)
// and os.Roots owned by proc. Virtual-FD slots and shared open descriptions are
// closed by dstReleaseProcFDs.
func dstCloseProcFiles(proc uint32) {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	dstCloseOpenFiles(func(b dstOpenDesc, e dstOpenFileEntry) bool {
		return !dstIsFDTableBackend(b) && e.proc == proc
	})
	dstCloseProcRoots(proc)
}

// dstCloseHostFiles tears down every virtual FD table and force-closes every
// open file description and os.Root on a HOST (host crash: the kernel that held
// the open file descriptions is gone).
func dstCloseHostFiles(host uint32) {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	dstReleaseHostFDs(host)
	dstCloseOpenFiles(func(_ dstOpenDesc, e dstOpenFileEntry) bool { return e.host == host })
	dstCloseHostRoots(host)
}

func dstCloseOpenFiles(match func(dstOpenDesc, dstOpenFileEntry) bool) {
	dstOpenFiles.mu.Lock()
	if dstOpenFiles.files == nil || dstOpenFiles.epoch != dstFSEpoch() {
		dstOpenFiles.mu.Unlock()
		return
	}
	type victim struct {
		b   dstOpenDesc
		seq uint64
	}
	var victims []victim
	for b, entry := range dstOpenFiles.files {
		if match(b, entry) {
			victims = append(victims, victim{b: b, seq: entry.seq})
			delete(dstOpenFiles.files, b)
		}
	}
	dstOpenFiles.mu.Unlock()
	// Registration (open) order, never the pointer-keyed map's iteration order
	// — see dstOpenFileEntry.seq.
	slices.SortFunc(victims, func(a, b victim) int { return cmp.Compare(a.seq, b.seq) })
	for _, v := range victims {
		dstf := v.b
		if dstf == nil {
			continue
		}
		dstPreCloseDep(dstf)
		_ = dstCloseOpenDesc(dstf)
		dstDropClosedNodeForce(dstf)
	}
}

func dstPreCloseDep(backend dstOpenDesc) {
	dstPreCloseStep(backend, false)
}

func dstPreCloseStep(backend dstOpenDesc, afterDep bool) {
	switch b := backend.(type) {
	case *dstFile:
		b.coarseHandleStep(true, afterDep)
	case *dstProcFile:
		b.coarseStep(true, afterDep)
	case *dstBadFDFile:
		b.coarseDep(true)
	case *dstPipeEnd:
		b.coarseCloseStep(afterDep)
	}
}

func dstCloseVirtualFDState(state *dstFileState) error {
	dstPreCloseStep(state.backend, false)
	if dstFSActive() && dstInSimBubble() {
		dstCoarseRecord(uintptr(unsafe.Pointer(&state.closeSync)), true)
	}
	dstKernelSectionEnter()
	defer dstKernelSectionExit()

	active := dstFSActive()
	curEpoch := dstFSEpoch()
	var ops []dstClosedFDOp
	var finalizes []dstOpenDesc

	dstFDRegistry.mu.Lock()
	if state.closeCalled || state.rawInvalidated {
		if active && state.epoch == curEpoch {
			dstKernelRaceAcquire(unsafe.Pointer(&state.closeSync))
		}
		dstFDRegistry.mu.Unlock()
		return ErrClosed
	}
	state.closeCalled = true
	if !active || state.epoch == 0 || state.epoch != curEpoch {
		state.primaryFD = -1
		state.auxFDs = nil
		dstFDRegistry.mu.Unlock()
		return nil
	}
	dstFDRollLocked()
	if state.rawRefs > 0 {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&state.closeSync))
		dstFDRegistry.mu.Unlock()
		if pe, ok := state.backend.(*dstPipeEnd); ok {
			pe.wakeHandleClose()
		}
		return nil
	}
	dstDrainStateTeardownLocked(state, &ops, &finalizes)
	dstFDRegistry.mu.Unlock()

	dstFinishClosedFDOps(ops, finalizes)
	return nil
}

func dstCloseFile(file *file) (bool, error) {
	state := dstFileStateOf(file)
	if state == nil {
		return false, nil
	}
	switch b := state.backend.(type) {
	case *dstInheritedFile:
		if err := b.closeFile(); err != nil {
			return true, &PathError{Op: "close", Path: file.name, Err: ErrClosed}
		}
		dstUnregisterOpenFile(b)
		return true, nil
	case *dstBadFDFile:
		if err := b.closeFile(); err != nil {
			return true, &PathError{Op: "close", Path: file.name, Err: err}
		}
		return true, nil
	default:
		if err := dstCloseVirtualFDState(state); err != nil {
			return true, &PathError{Op: "close", Path: file.name, Err: ErrClosed}
		}
		return true, nil
	}
}

// dstFSDisk is one host's tree (its filesystem). The durability state lives on the
// nodes; a host's disk is what a host (power-loss) crash later restores.
//
// Disk faults are policy on the disk itself (one source of truth, reset with the
// disk when the run epoch rolls — no separate teardown): eio fails the whole disk's
// I/O with EIO, and eioFiles fails just the listed nodes (a bad sector on one
// file); wbFail fails only writeback — every sync EIOs (data syncs dropping their
// dirty pages, the fsyncgate model) while reads and writes keep succeeding, since
// the page cache serves them without touching the failing medium (and this model
// never evicts). A node, not a path, is the per-file key, so a faulted file stays faulted
// across a rename and a removed-but-open handle keeps failing — the physical
// bad-block semantics. capped/capacity model a full disk: writes or fallocate
// calls whose newly allocated 4 KB blocks would exceed capacity/4096, and creates
// on an already-full disk, fail with ENOSPC. The space in use is summed on demand
// from the live tree (residentPagesLocked), not tracked incrementally, so a delete
// or truncate-down frees blocks for the next write with no accounting threaded
// through every mutation — and never a false ENOSPC a budget-that-ignores-frees
// would produce. latency models a slow disk: a per-op delay (nanoseconds) the
// calling goroutine sleeps before each disk-touching op. It
// is atomic, not under dstFS.mu, because the delay is read and slept on BEFORE the op
// takes the tree lock — sleeping while holding dstFS.mu would freeze every host's
// filesystem, not just the slow one. (eio/capacity are read inside the op under the
// lock; only latency needs the lock-free read.) Set through the runtime relay (see
// dst_disk_fault.go).
type dstFSDisk struct {
	host        uint32
	root        *dstFSNode
	rootDentry  *dstFSDentry
	rootSB      *dstSuperblock
	rootMnt     *dstVFSMount
	procMnt     *dstVFSMount
	nsMnt       *dstVFSMount
	pipeMntID   int
	procMPNode  *dstFSNode
	mounts      []*dstVFSMount
	nextMountID int
	nextSubDev  uint32
	down        bool                // powered-off state between CrashHost and the next Host boot
	eio         bool                // host-disk EIO: every read/write/sync on this disk fails EIO
	eioFiles    map[*dstFSNode]bool // per-file EIO: just these nodes fail (a bad sector)
	wbFail      bool                // writeback EIO: syncs fail (data syncs drop dirty pages); cache-served reads/writes succeed
	capped      atomic.Bool         // whether a capacity (full-disk / ENOSPC) limit is set
	capacity    int64               // max total allocated regular-file bytes (capacity/4096 4 KB blocks) when capped
	latency     atomic.Int64        // slow-disk: per-op delay in nanoseconds (0 = none)
}

// dstDiskSlow gates the per-op latency delay: true once any host's disk has a latency
// set this run, so the no-fault path is a single atomic load with no lock. Reset when
// the run epoch rolls (dstFSRoll).
var dstDiskSlow atomic.Bool

//go:linkname dstFSCurrentNode runtime.dstCurrentSlot
func dstFSCurrentNode() (host, proc uint32)

//go:linkname dstRecordCausalEvent runtime.dstRecordCausalEvent
func dstRecordCausalEvent(kind, flags uint8, hostA, hostB, proc uint32, pid int32, arg0, arg1, arg2 int64, str string)

//go:linkname dstRecordCausalCaller runtime.dstRecordCausalCaller
func dstRecordCausalCaller(kind, flags uint8, hostB uint32, arg0, arg1, arg2 int64, str string)

// Causal event kind codes and FS op codes — must match runtime and testing/simulation.
const (
	dstCausalCorruptFile     uint8 = 31
	dstCausalFSEIO           uint8 = 50
	dstCausalFSFsyncgateDrop uint8 = 51
	dstCausalFSENOSPC        uint8 = 52
)

const (
	dstFSOpRead      uint8 = 1
	dstFSOpPread     uint8 = 2
	dstFSOpWrite     uint8 = 3
	dstFSOpPwrite    uint8 = 4
	dstFSOpFsync     uint8 = 5
	dstFSOpFdatasync uint8 = 6
	dstFSOpFallocate uint8 = 7
	dstFSOpMmap      uint8 = 8
	dstFSOpCreate    uint8 = 9
	dstFSOpMkdir     uint8 = 10
	dstFSOpSymlink   uint8 = 11
	dstFSOpMknod     uint8 = 12
)

//go:linkname dstSMaxBytesOS runtime.dstSMaxBytesOS
func dstSMaxBytesOS() int64

// dstSMaxBytes is the modeled s_maxbytes: no file's size may pass it, and
// every size-growth site — truncate, fallocate, the write clip — answers
// EFBIG at it, as the vfs does. Before it existed, huge growth ran into the
// page-cache mapping reserve and died with a runtime fatal no real kernel
// produces. On arches whose mapping region is off the runtime reports 0,
// which means no modeled bound — 1<<62 keeps every check site unconditional
// while refusing nothing a 32-bit address space could represent anyway.
var dstSMaxBytes = func() int64 {
	if v := dstSMaxBytesOS(); v > 0 {
		return v
	}
	return 1 << 62
}()

// dstFSRoll resets the per-run filesystem state when the run epoch advances. Caller
// holds dstFS.mu. Per-host trees are created lazily (dstFSDiskHere), so Roll only
// clears the maps.
func dstFSRoll() {
	if e := dstFSEpoch(); e != dstFS.epoch || dstFS.disks == nil {
		// The run that is ending owns page caches and their mappings. Drop them
		// before the nodes go: a mapping outliving its run would leave the
		// runtime's fault registry claiming addresses no simulated file owns.
		dstNodeReleaseRunLocked()
		dstFS.epoch = e
		dstFS.disks = make(map[uint32]*dstFSDisk)
		dstFS.cwds = make(map[[2]uint32]dstPath)
		dstFS.procPins = nil
		dstFS.nextIno = 1
		// New run: no host is slow until a SlowDisk fault re-arms the gate (the
		// per-disk latency resets with the disks above).
		dstDiskSlow.Store(false)
	}
}

// dstFSRunTeardown releases a completed run's filesystem residue eagerly:
// every page cache's host memfd closes and the mapping region is taken back
// when the run ends, not at the next run's first filesystem operation. A run
// must leave the host descriptor table as it found it — the lazy roll alone
// left the last run's memfds open for the rest of the process (or until
// another run's first filesystem op), a host-isolation leak the fd census in
// TestDSTPipeBasic pins. Clearing the maps to nil (rather than to fresh maps)
// makes dstFSRoll re-initialize on the next run's first operation exactly as
// it does on an epoch advance.
//
// Called by testing/simulation at run teardown, after the bubble has exited
// (no simulated operation is in flight; a leaked handle's later use is fenced
// by the epoch checks, and a leaked mapping's later touch faults into the
// reset region's named-abort path, both as the leak contract records).
//
//go:linkname dstFSRunTeardown
func dstFSRunTeardown() {
	// The one sweep point for the out-of-line state tables: host
	// context, bubble dead, so weak.Value's potential GC park is an
	// ordinary wait (dst_filestate.go). Before the early return —
	// rows from a filesystem-free run's pipes still deserve the sweep.
	dstStateTablesSweep()
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstNodeReleaseRunLocked()
	if dstFS.disks == nil {
		return // the run made no filesystem use, or was already torn down
	}
	dstFS.disks = nil
	dstFS.cwds = nil
	dstFS.procPins = nil
	dstDiskSlow.Store(false)
}

// dstFSNewNode allocates a node with its inode number and its metadata durable
// image already at the birth values. Metadata durability is an INODE property,
// and an inode reaches the disk with the mode and timestamp it was created
// with: once the parent directory's fsync makes the NAME durable, a crash
// recovers a file with its creation mode — not mode 0. (Later chmod/utimes
// still move only current state; the image advances on the node's own sync,
// per the durability contract's monotonicity invariant.) Content and entry
// images stay empty: no bytes and no children were ever committed.
//
// Every node-creation site goes through here, so the rule cannot be forgotten
// at one of them. typ carries the type bits a call site chooses (ModeDir,
// device bits; only ModeType bits survive), perm the caller-supplied mode,
// of which only dstFSModeMask survives — the split means a user perm cannot
// type a node, a call site cannot smuggle metadata through typ, and no
// creation path can skip the mask. Caller holds dstFS.mu.
func dstFSNewNode(disk *dstFSDisk, typ, perm FileMode) *dstFSNode {
	return dstFSNewNodeWithSB(disk, disk.rootSB, typ, perm)
}

func dstFSNewNodeWithSB(disk *dstFSDisk, sb *dstSuperblock, typ, perm FileMode) *dstFSNode {
	now := time.Now()
	mode := typ&ModeType | perm&dstFSModeMask
	node := &dstFSNode{
		isDir:         typ&ModeDir != 0,
		disk:          disk,
		sb:            sb,
		nlink:         1,
		ino:           dstFSAllocIno(),
		uid:           dstSimUID,
		gid:           dstSimGID,
		mode:          mode,
		modTime:       now,
		syncedUid:     dstSimUID,
		syncedGid:     dstSimGID,
		syncedMode:    mode,
		syncedModTime: now,
	}
	switch {
	case node.isDir:
		node.entries = make(map[string]*dstFSNode)
	case node.isRegular():
		// A regular file's bytes live in its page cache from birth (see
		// dst_pagecache_linux.go); both create paths hold dstFS.mu.
		dstNodeBackLocked(node)
	}
	if sb != nil && sb.isTmpfs {
		sb.tmpfsNodes = append(sb.tmpfsNodes, node)
	}
	return node
}

func dstFSNewSymlinkNode(disk *dstFSDisk, sb *dstSuperblock, target string) *dstFSNode {
	node := dstFSNewNodeWithSB(disk, sb, ModeSymlink, ModePerm)
	node.symlinkTarget = dstCloneKernelString(target)
	return node
}

// dstFSAllocIno returns the next synthetic inode number — a per-run monotonic
// counter shared by every host disk (st_dev separates hosts, so cross-host
// uniqueness is free and harmless). Allocation order rides the schedule, so
// inode numbers are a deterministic function of the seed. Caller holds dstFS.mu.
func dstFSAllocIno() uint64 {
	dstFS.nextIno++
	return dstFS.nextIno
}

// dstFSDiskHere returns the calling goroutine's host disk, creating it (with the
// pre-seeded /tmp) on first touch. Caller holds dstFS.mu.
func dstFSDiskHere() *dstFSDisk {
	host, _ := dstFSCurrentNode()
	d := dstFS.disks[host]
	if d == nil {
		d = newDstFSDisk(host)
		dstFS.disks[host] = d
	}
	return d
}

// newDstFSDisk builds a fresh host tree: an empty root containing /tmp (mode
// 1777), so TempDir-based CreateTemp/MkdirTemp work unmodified, and /dev with
// the null character device (the spec's initial-tree clause). Every host gets
// its own /tmp and /dev/null; os.TempDir reports the fixed path "/tmp" during
// a run.
func newDstFSDisk(host uint32) *dstFSDisk {
	disk := &dstFSDisk{host: host}
	root := dstFSNewNode(disk, ModeDir, 0o755)
	root.durableRefs = 1 // the root inode is permanently anchored on the platter
	root.dirLinks = 1
	root.attachEntryLocked("tmp", dstFSNewNode(disk, ModeDir, ModeSticky|0o777))
	dev := dstFSNewNode(disk, ModeDir, 0o755)
	dev.attachEntryLocked("null", dstFSNewNode(disk, ModeDevice|ModeCharDevice, 0o666))
	root.attachEntryLocked("dev", dev)
	disk.root = root
	disk.rootDentry = &dstFSDentry{node: root, name: "/"}
	disk.initMountsLocked()
	// The mkfs image is part of the durable image: a filesystem is born with
	// its initial tree ON THE PLATTER, so a host crash preserves root, /tmp,
	// and /dev/null. Without this commit the tree is born unsynced and the
	// first crash erases "tmp" — unrecoverable short of fsyncing "/", which no
	// POSIX-disciplined program does for a pre-existing directory, so
	// fsync-disciplined state under the one directory the spec guarantees
	// exists would vanish (a false-positive generator for every
	// crash-recovery SUT) — and "dev", whose loss would make post-reboot
	// /dev/null opens fail with an ENOENT no real reboot produces.
	root.commitLocked()
	root.entries["tmp"].commitLocked()
	dev.commitLocked()
	dev.entries["null"].commitLocked()
	return disk
}

// dstFSDentry is a directory path edge (Linux struct dentry) binding a parent
// dentry and entry name to a directory inode. Separating dentries from inodes
// preserves per-alias parent chains (".." and Getwd) and per-alias unlink
// survival when crash recovery retains both old and new aliases of a renamed
// directory (design.md, durability contract).
type dstFSDentry struct {
	node     *dstFSNode
	parent   *dstFSDentry            // nil on disk.rootDentry; retained across unlink for ".."
	name     string                  // "/" on disk.rootDentry
	children map[string]*dstFSDentry // live child directory dentries
	unlinked bool                    // true once this specific alias edge is unlinked
}

// dstCloneKernelString copies a caller-supplied string into kernel-owned
// backing memory. Must be called inside a KernelMutex / dstKernelSectionEnter
// region (__tsan_thread_ignore_begin under -race) so the copy neither reads
// nor writes user-tracked TSan shadow state: subsequent readers in other
// goroutines or post-CrashHost reboots (e.g. Readdir, Stat, Getwd) then never
// alias the original caller's user-space string buffer.
func dstCloneKernelString(s string) string {
	if len(s) == 0 {
		return ""
	}
	b := make([]byte, len(s))
	copy(b, s)
	return unsafe.String(&b[0], len(b))
}

func (d *dstFSDentry) childLocked(name string, child *dstFSNode) *dstFSDentry {
	if c := d.children[name]; c != nil && c.node == child && !c.unlinked {
		return c
	}
	name = dstCloneKernelString(name)
	c := &dstFSDentry{
		node:   child,
		parent: d,
		name:   name,
	}
	if d.children == nil {
		d.children = make(map[string]*dstFSDentry)
	}
	d.children[name] = c
	child.dentries = append(child.dentries, c)
	return c
}

func (d *dstFSDentry) isDeadLocked() bool {
	if d == nil || d.node.unlinked {
		return true
	}
	root := d.node.sb.rootDentry
	for p := d; p != root; p = p.parent {
		if p == nil || p.unlinked || p.parent == nil || p.parent.node.entries[p.name] != p.node {
			return true
		}
	}
	return false
}

// attachEntryLocked links child into parent under name, tracking live directory
// parent-edge counts (dirLinks) so unlinking one alias of a crash-recovered
// dual-alias directory leaves the surviving alias live. Caller holds dstFS.mu.
func (parent *dstFSNode) attachEntryLocked(name string, child *dstFSNode) {
	name = dstCloneKernelString(name)
	prev := parent.entries[name]
	parent.entries[name] = child
	if child.isDir && prev != child {
		child.dirLinks++
	}
}

// dstFSCwdHere returns the calling process's working directory (mnt, dentry)
// (default (disk.rootMnt, disk.rootDentry)); dstFSSetCwdHere sets it and updates
// per-mount cwdRefs. Keyed by (host, process) so co-located processes and root
// bodies across hosts maintain independent cwds (DST-NODE-ISOLATION). Caller
// holds dstFS.mu.
func dstFSCwdHere() dstPath {
	disk := dstFSDiskHere()
	host, proc := dstFSCurrentNode()
	if c, ok := dstFS.cwds[[2]uint32{host, proc}]; ok && c.dentry != nil && c.dentry.node.disk == disk {
		return c
	}
	return dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}
}

func dstFSSetCwdHere(cwd dstPath) {
	host, proc := dstFSCurrentNode()
	key := [2]uint32{host, proc}
	prev, hadPrev := dstFS.cwds[key]
	if cwd.dentry != nil && cwd.dentry.node != nil {
		cwd.dentry.node.openFiles++
	}
	cwd.mnt.addCwdRefLocked()
	dstFS.cwds[key] = cwd
	if hadPrev {
		prev.mnt.dropCwdRefLocked()
		if prev.dentry != nil && prev.dentry.node != nil && prev.dentry.node.openFiles > 0 {
			prev.dentry.node.openFiles--
			dstNodeNotifyPinDropLocked(prev.dentry.node)
		}
	}
}

func dstFSCwdHasMountRefForProc(proc uint32) bool {
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	if dstFS.disks == nil || dstFS.epoch != dstFSEpoch() {
		return false
	}
	for key, cwd := range dstFS.cwds {
		if key[1] == proc && cwd.mnt != nil && (cwd.mnt.parent != nil || cwd.mnt.detached) {
			return true
		}
	}
	return false
}

func (node *dstFSNode) isTmpfsLiveLocked() bool {
	if node.isDir {
		return node.dirLinks > 0 || node.openFiles > 0 || node.mountRefs > 0
	}
	return node.nlink > 0 || node.openFiles > 0 || node.liveMaps > 0 || node.mountRefs > 0
}

func dstNodeNotifyPinDropLocked(node *dstFSNode) {
	if node == nil {
		return
	}
	if node.sb != nil && node.sb.isTmpfs && !node.isTmpfsLiveLocked() {
		dstCoarseRecord(uintptr(unsafe.Pointer(node.sb)), true)
	}
	dstNodeMaybeReleaseLocked(node)
}

func (node *dstFSNode) isEphemeralSB() bool {
	return node != nil && node.sb != nil && (node.sb.isTmpfs || node.sb.backend != nil)
}

// isDevice reports whether the node is a character device (the pre-seeded
// /dev/null — the only device the tree mints). The kind rides the mode's type
// bits, which chmod preserves (chmodLocked), so there is no second field to
// disagree with the mode. A device node stores nothing: data, synced, and pc
// stay nil for its whole life, and the disk fault machinery (latency, EIO,
// capacity) never applies — a real /dev/null does not live on the disk.
func (node *dstFSNode) isRegular() bool {
	return node.mode&ModeType == 0
}

func (node *dstFSNode) isSymlink() bool {
	return node.mode&ModeSymlink != 0
}

func (node *dstFSNode) isDevice() bool {
	return node.mode&ModeCharDevice != 0
}

func (node *dstFSNode) isNamedPipe() bool {
	return node.mode&ModeNamedPipe != 0
}

func (node *dstFSNode) isSocket() bool {
	return node.mode&ModeSocket != 0
}

func (node *dstFSNode) hasDiskWritePermTarget() bool {
	return node.isRegular() || node.isDir || node.isSymlink()
}

func (node *dstFSNode) hasPermLocked(want FileMode) syscall.Errno {
	if want&dstPermWrite != 0 && node.hasDiskWritePermTarget() && node.sb != nil && node.sb.readonly {
		return syscall.EROFS
	}
	if node.mode&want != want {
		return syscall.EACCES
	}
	return 0
}

func (node *dstFSNode) checkPermLocked(want FileMode) syscall.Errno {
	if want&dstPermWrite != 0 && node.hasDiskWritePermTarget() && node.sb != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(node.sb)), false)
	}
	dstCoarseNodeRecord(node, false)
	return node.hasPermLocked(want)
}

func dstCheckChownCred(ownerUID uint32, uid, gid int) syscall.Errno {
	u, g := uint32(uid), uint32(gid)
	if u == dstNoChangeID && g == dstNoChangeID {
		return 0
	}
	if ownerUID != dstSimUID {
		return syscall.EPERM
	}
	if (u != dstNoChangeID && u != dstSimUID) || (g != dstNoChangeID && g != dstSimGID) {
		return syscall.EPERM
	}
	return 0
}

func dstDropChownPrivBits(mode FileMode) FileMode {
	drop := ModeSetuid
	if mode&0o010 != 0 {
		drop |= ModeSetgid
	}
	return mode &^ drop
}

// dstFSNode is one node of the simulated tree. Content lives on the node and
// names are references (directory entries), so an open handle keeps a removed
// file's content alive — the POSIX unlinked-but-open contract.
//
// The durability representation is carried from day one (the spec's
// durability contract): data is the current content every observer sees;
// synced is the durable image a future simulated crash restores. Mutations
// touch only data; Sync replaces synced with a copy of data. In the base
// (no-fault) model the distinction is invisible — crash never fires — but the
// write path maintaining it is what lets the fault feature add policies
// without new representation. syncedEntries is the directory-side durable
// image (entry durability is the parent directory's property, POSIX-style);
// the durability increment wires its commit points.
type dstFSNode struct {
	isDir bool
	disk  *dstFSDisk
	sb    *dstSuperblock

	// ino is the node's synthetic inode number, allocated at creation from the
	// per-run counter (dstFSAllocIno) — schedule-deterministic, never reused
	// within a run. It is the file-identity half of fstat(2)'s (st_dev, st_ino)
	// pair (st_dev derives from the host id), which inode-keyed SUTs (the
	// SQLite/LMDB per-file lock-dedup pattern) require to distinguish files. It
	// rides the node: stable across rename and while unlinked-but-open.
	ino uint64

	// nlink is a regular file's hard-link count: 1 at creation, +1 per
	// link(2), -1 per dirent removal (Remove, RemoveAll subtree, a rename
	// replacing the target). Rename itself moves a dirent and leaves it
	// unchanged. Restored from the durable entry sets on a host crash (one
	// per durable parent edge). Directories do not use it (their fixed
	// Nlink synthesis is recorded in the spec).
	nlink int

	// durableRefs counts syncedEntries edges referencing this node across its
	// disk's directories; openFiles and liveMaps count open file descriptions
	// and live SUT mappings on regular files. Together with nlink they govern
	// dstNodeMaybeReleaseLocked (INV-NODE-BACKING, INV-DURABLE-REACH).
	durableRefs int
	openFiles   int
	liveMaps    int
	mountRefs   int

	// unlinked marks a directory removed from the namespace (Remove/RemoveAll,
	// or replaced by Rename). The kernel fails entry CREATION in an rmdir'd
	// directory with ENOENT even through a still-open handle (a Root captured
	// before the removal); lookups need no flag — an unlinked dir is empty.
	unlinked bool

	// Regular file state. data aliases the node's page cache (dstNodeCache)
	// and MUST NOT be appended to: an append that reallocated would move the
	// bytes out of the page cache, and the system under test's mappings would
	// stop seeing them. dstNodeSetSizeLocked is the only way to change its
	// length. blocks tracks allocated 4 KB pages (holes from truncate-grow stay
	// unallocated until written, preallocated via fallocate, or dirtied through
	// a writable mmap); synced is a sparse COW 4 KB page image.
	data            []byte
	blocks          []dstBlockSpan
	synced          dstDurableImage
	pc              *dstNodeCache
	everMappedWrite atomic.Bool

	// wbDroppedPages / wbRedirtied encode the fsyncgate mark in O(redirtied)
	// space rather than O(file_pages) so multi-hundred-GiB sparse files stay
	// O(1) on failed writeback: every page index pg < wbDroppedPages not in
	// wbRedirtied was marked CLEAN without writing back when a data sync failed
	// with EIO (Linux >= 4.13). A write redirties touched pages (inserting into
	// wbRedirtied); a later successful sync commits everything except still-
	// dropped pages, which keep their platter bytes. Reset on host crash.
	wbDroppedPages int64
	wbRedirtied    map[int64]struct{}
	// wbSnap captures a sparse COW snapshot of node.data at the failed writeback
	// (or when a dropped file first gains a writable shared mapping) so stores
	// through MAP_SHARED PROT_WRITE mappings redirty touched 4 KB pages even
	// though CPU stores bypass writeAtLocked.
	wbSnap    dstDurableImage
	wbHasSnap bool

	// rot is the silent-corruption mark (the CorruptFile fault): XOR masks
	// keyed by byte offset into the durable image — bit rot sitting on the
	// platter. The page cache masks it (data is never touched; live reads
	// keep returning the written bytes, and the model never evicts), so it
	// surfaces where a real machine discovers latent corruption: when the
	// platter is next read, at host-crash restore, where the masks fold into
	// the restored content and clear. Writeback heals it sector by sector: a
	// successful sync clears the masks of every page whose committed bytes
	// CHANGED (content diff is the dirty proxy — a byte-identical rewrite
	// does not clear, a recorded bound equivalent to the harness re-injecting
	// after the write), while pages the sync did not rewrite — untouched
	// pages, and fsyncgate-dropped pages — keep their rot, as a real disk
	// keeps rot under blocks writeback never rewrites. Nil = no rot pending.
	rot map[int64]byte

	// Symbolic link target bytes (immutable from creation; non-empty, < 4096 B).
	symlinkTarget string

	// Named FIFO live stream state, lazily created and cleared on CrashHost.
	fifo *dstPipe

	// Directory state.
	entries       map[string]*dstFSNode
	syncedEntries map[string]*dstFSNode
	dirLinks      int            // live parent-directory edges (1 normally; >1 if crash recovery retained aliases)
	dentries      []*dstFSDentry // live materialized dentries referencing this directory inode

	uid     uint32
	gid     uint32
	mode    FileMode
	modTime time.Time
	xattrs  map[string][]byte

	// Durable metadata image, advanced only by sync (with the content
	// image); a future simulated crash restores these alongside synced.
	syncedUid     uint32
	syncedGid     uint32
	syncedMode    FileMode
	syncedModTime time.Time
	syncedXattrs  map[string][]byte

	// Advisory lock state (BSD flock and Linux open-file-description byte-range
	// locks). Both are host file-node state, not durable file content, and the
	// two families do not conflict with each other.
	flock dstFlockState
	ofd   dstOFDState

	// Scoped per-node race-detector synchronization word: dataSync orders
	// writes/truncates before reads of this node's file data without forging
	// cross-file or universe-global happens-before edges.
	dataSync uint64
}

type dstFlockState struct {
	holders  map[dstOpenDesc]bool // true means exclusive, false means shared
	wait     chan struct{}
	raceSync uint64
}

type dstOFDLock struct {
	owner     dstOpenDesc
	ownerSeq  uint64 // deterministic open-order stamp for F_OFD_GETLK conflict scans
	start     int64  // inclusive byte offset (>= 0)
	end       int64  // inclusive byte offset (>= start, <= 1<<63 - 1)
	exclusive bool   // true = F_WRLCK, false = F_RDLCK
}

type dstOFDState struct {
	locks    []dstOFDLock // sorted by (ownerSeq, start); non-overlapping per owner
	wait     chan struct{}
	raceSync uint64
}

// dstErrUnsupportedFS is the inner error of every fenced operation; the same
// message shape as the net feature's gates.
var dstErrUnsupportedFS = newUnsupportedFSError()

func newUnsupportedFSError() error { return &dstUnsupportedFSError{} }

type dstUnsupportedFSError struct{}

func (*dstUnsupportedFSError) Error() string {
	return "filesystem operation unsupported under deterministic simulation"
}

func dstValidateSymlinkTarget(oldname string) syscall.Errno {
	if oldname == "" {
		return syscall.ENOENT
	}
	if len(oldname) >= dstPathMax {
		return syscall.ENAMETOOLONG
	}
	return 0
}

// dstFSResolve resolves name against the calling host's tree root and the calling
// process's working directory by a COMPONENT-WISE PHYSICAL walk — the way the kernel
// walks a path, not a lexical `path.Clean`. Every intermediate component must exist
// and be a directory (ENOENT / ENOTDIR), `..` is evaluated against the tree during
// the walk (never erased lexically first — so `/missing/../x` is ENOENT, not a
// silent success on `/x`), and a trailing slash asserts the final component is a
// directory (`open("/regularfile/")` is ENOTDIR). Returns the parent directory node,
// the base name, and the target node (nil if absent). Caller holds dstFS.mu. Errors
// are bare errnos; callers wrap.
func dstFSResolve(name string) (parent *dstFSNode, base string, node *dstFSNode, errno error) {
	res, errno := dstFSNameiHereLocked(name, true)
	return res.parentNode, res.base, res.node, errno
}

func dstFSNameiHereLocked(name string, assertFinalSlash bool) (dstNameiRes, error) {
	var flags dstLookupFlags
	if assertFinalSlash {
		flags |= dstLookupAssertFinalSlash
	}
	return dstFSNameiHereFlagsLocked(name, flags)
}

func dstFSNameiHereFlagsLocked(name string, flags dstLookupFlags) (dstNameiRes, error) {
	if name == "" {
		return dstNameiRes{}, syscall.ENOENT
	}
	disk := dstFSDiskHere()
	start := dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}
	if name[0] != '/' {
		start = dstFSCwdHere()
	}
	return dstNameiLocked(name, dstNameiReq{
		disk:        disk,
		start:       start,
		maxSymlinks: dstMaxSymlinks,
		flags:       flags,
	})
}

func dstMkdirResLocked(disk *dstFSDisk, causalName string, res dstNameiRes, perm FileMode) syscall.Errno {
	if res.procAbs != "" {
		if res.procEntry == nil {
			return syscall.ENOENT
		}
		return syscall.EEXIST
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	if !res.lastNorm || node != nil {
		return syscall.EEXIST
	}
	if errno := res.parentMnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	sb := disk.rootSB
	if res.parentMnt != nil && res.parentMnt.sb != nil {
		sb = res.parentMnt.sb
	}
	sb.recordCapDepLocked(false)
	if parentDentry.isDeadLocked() {
		return syscall.ENOENT
	}
	if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return errno
	}
	if sb.diskFullForCreate(0) {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpMkdir, 0, 0, 0, 0, causalName)
		return syscall.ENOSPC
	}
	parent := parentDentry.node
	parent.attachEntryLocked(base, dstFSNewNodeWithSB(disk, sb, ModeDir, perm))
	parent.touchModTimeLocked()
	return 0
}

// dstMkdir implements Mkdir on the simulated tree.
func dstMkdir(name string, perm FileMode) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep(name, true)
	dstDiskDelayPathFlags(name, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &PathError{Op: "mkdir", Path: name, Err: e} }
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if mErr := dstMkdirResLocked(dstFSDiskHere(), name, res, perm); mErr != 0 {
		return wrap(mErr)
	}
	return true, nil
}

func dstFSUnlinkEntryLocked(parent *dstFSNode, base string, child *dstFSNode) {
	if parent.sb != nil {
		parent.sb.recordCapDepLocked(true)
	}
	delete(parent.entries, base)
	if len(child.dentries) > 0 {
		keep := child.dentries[:0]
		for _, d := range child.dentries {
			if !d.unlinked && d.parent != nil && d.parent.node == parent && d.name == base {
				d.unlinked = true
				if d.parent.children[base] == d {
					delete(d.parent.children, base)
				}
				continue
			}
			if !d.unlinked {
				keep = append(keep, d)
			}
		}
		clear(child.dentries[len(keep):])
		child.dentries = keep
	}
	if !child.isDir {
		dstFSDropLink(child)
		return
	}
	if child.dirLinks > 0 {
		child.dirLinks--
	}
	if child.dirLinks == 0 {
		dstFSMarkUnlinked(child)
	}
}

func dstFSMoveEntryLocked(oldParentDentry *dstFSDentry, oldBase string, oldNode *dstFSNode, newParentDentry *dstFSDentry, newBase string, newNode *dstFSNode) {
	if newNode != nil {
		dstFSUnlinkEntryLocked(newParentDentry.node, newBase, newNode)
	}
	newBase = dstCloneKernelString(newBase)
	oldParent := oldParentDentry.node
	newParent := newParentDentry.node
	delete(oldParent.entries, oldBase)
	newParent.entries[newBase] = oldNode
	if len(oldNode.dentries) > 0 {
		for _, d := range oldNode.dentries {
			if d.unlinked || d.parent == nil || d.parent.node != oldParent || d.name != oldBase {
				continue
			}
			if d.parent.children[oldBase] == d {
				delete(d.parent.children, oldBase)
			}
			targetParent := newParentDentry
			preserveSiblingParent := oldParent == newParent && d.parent != oldParentDentry
			if preserveSiblingParent {
				targetParent = d.parent
			}
			wasPrimary := d.parent == oldParentDentry || preserveSiblingParent
			d.parent = targetParent
			d.name = newBase
			if targetParent.children == nil {
				targetParent.children = make(map[string]*dstFSDentry)
			}
			if wasPrimary || targetParent.children[newBase] == nil {
				targetParent.children[newBase] = d
			}
		}
	}
}

// dstFSMarkUnlinked marks a directory inode whose last parent link was removed
// from the namespace — and every directory under it — so entry creation and
// readdir through a still-open handle fail ENOENT as the kernel's do in an
// rmdir'd directory. Unlinked-but-open file CONTENT is untouched: it lives on
// the node, and open handles keep it per the POSIX contract. Caller holds dstFS.mu.
func dstFSMarkUnlinked(node *dstFSNode) {
	if !node.isDir || node.unlinked {
		return
	}
	node.unlinked = true
	for _, d := range node.dentries {
		d.unlinked = true
		if d.parent != nil && d.parent.children[d.name] == d {
			delete(d.parent.children, d.name)
		}
	}
	node.dentries = nil
	if node.durableRefs == 0 {
		node.dropSyncedEntriesLocked()
	}
}

func (dir *dstFSNode) dropSyncedEntriesLocked() {
	if len(dir.syncedEntries) == 0 {
		dir.syncedEntries = nil
		return
	}
	old := dir.syncedEntries
	dir.syncedEntries = nil
	for _, child := range old {
		dstNodeDropDurableRefLocked(child)
	}
}

func dstNodeAddDurableRefLocked(node *dstFSNode) {
	if node == nil || (!node.isDir && !node.isRegular()) {
		return
	}
	node.durableRefs++
}

func dstNodeDropDurableRefLocked(node *dstFSNode) {
	if node == nil || (!node.isDir && !node.isRegular()) || node.durableRefs <= 0 {
		return
	}
	node.durableRefs--
	if node.isDir {
		if node.unlinked && node.durableRefs == 0 {
			node.dropSyncedEntriesLocked()
		}
		return
	}
	dstNodeMaybeReleaseLocked(node)
}

func (node *dstFSNode) touchModTimeAtLocked(now time.Time) {
	node.modTime = now
	dstCoarseNodeRecord(node, true)
}

func (node *dstFSNode) touchModTimeLocked() {
	node.touchModTimeAtLocked(time.Now())
}

func (node *dstFSNode) addLinkLocked() {
	node.nlink++
	dstCoarseNodeRecord(node, true)
}

// dstFSDropLink accounts one dirent's removal against a regular file's
// hard-link count. Every path that deletes a file's dirent (Remove, a
// RemoveAll subtree clear, a rename replacing its target) routes one
// call here; the node's content lives on while other links — or open
// handles — remain, exactly the POSIX contract. Caller holds dstFS.mu.
func dstFSDropLink(node *dstFSNode) {
	if !node.isDir && node.nlink > 0 {
		node.nlink--
		dstCoarseNodeRecord(node, true)
		dstNodeNotifyPinDropLocked(node)
	}
}

func dstUnlinkatResLocked(rawPath string, res dstNameiRes, removeDir bool) syscall.Errno {
	if !res.lastNorm {
		if !removeDir {
			return syscall.EISDIR
		}
		switch path.Base(rawPath) {
		case ".":
			return syscall.EINVAL
		case "..":
			return syscall.ENOTEMPTY
		default:
			return syscall.EBUSY
		}
	}
	if errno := res.dirMnt().checkWriteLocked(); errno != 0 {
		return errno
	}
	if res.procAbs != "" {
		if res.procEntry == nil {
			return syscall.ENOENT
		}
		if !removeDir && res.trailingSlash && !res.procEntry.mode.IsDir() {
			return syscall.ENOTDIR
		}
		if res.parentProcEntry != nil {
			if errno := dstProcCheckEntryPerm(*res.parentProcEntry, dstAccessWrite|dstAccessExec); errno != 0 {
				return errno
			}
		}
		if removeDir {
			return syscall.ENOTDIR
		}
		return syscall.EPERM
	}
	parent, base, node := res.parentNode, res.base, res.node
	if node == nil {
		return syscall.ENOENT
	}
	if !removeDir {
		if res.trailingSlash {
			if node.isDir {
				return syscall.EISDIR
			}
			return syscall.ENOTDIR
		}
		if errno := parent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
			return errno
		}
		if node.isDir {
			return syscall.EISDIR
		}
		if res.isMountpoint {
			return syscall.EBUSY
		}
		dstFSUnlinkEntryLocked(parent, base, node)
		parent.touchModTimeLocked()
		return 0
	}
	if errno := parent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return errno
	}
	if !node.isDir {
		return syscall.ENOTDIR
	}
	if res.isMountpoint {
		return syscall.EBUSY
	}
	if len(node.entries) > 0 {
		return syscall.ENOTEMPTY
	}
	dstFSUnlinkEntryLocked(parent, base, node)
	parent.touchModTimeLocked()
	return 0
}

// dstRemove implements Remove across files, symlinks, and empty directories.
// Open handles retain the unlinked node until closed.
func dstRemove(name string) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep(name, true)
	dstDiskDelayPathFlags(name, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &PathError{Op: "remove", Path: name, Err: e} }
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	e := dstUnlinkatResLocked(name, res, false)
	if e == 0 {
		return true, nil
	}
	e1 := dstUnlinkatResLocked(name, res, true)
	if e1 == 0 {
		return true, nil
	}
	if e1 != syscall.ENOTDIR {
		e = e1
	}
	return wrap(e)
}

func dstSortedEntryNamesMapLocked(entries map[string]*dstFSNode) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// dstRemoveAllFromLocked mirrors removeAllFrom(parentFd, base) in
// removeall_at.go directly on the simulated tree under dstFS.mu so both
// os.RemoveAll and (*os.Root).RemoveAll enforce Linux directory DAC, mount
// crossing, EROFS/EBUSY, and partial-removal semantics in a single atomic
// scheduling step.
func dstRemoveAllFromLocked(parentPath dstPath, base string) error {
	parentMnt, parentDentry := parentPath.mnt, parentPath.dentry
	parent := parentDentry.node
	if errno := parentMnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	if errno := parent.checkPermLocked(dstPermExec); errno != 0 {
		return errno
	}
	child := parent.entries[base]
	mounted := parentMnt.topChildAtLocked(parentDentry, base)
	isProcMP := mounted != nil && mounted.sb.isProc
	if child == nil && !isProcMP {
		return nil
	}
	crossMP := mounted != nil && !mounted.sb.isProc
	localMP := parent.disk.isLocalMountpointLocked(parentDentry, base)
	var uErr error
	if errno := parent.checkPermLocked(dstPermWrite); errno != 0 {
		uErr = errno
	} else if isProcMP || child.isDir {
		uErr = syscall.EISDIR
	} else if localMP {
		return syscall.EBUSY
	} else {
		dstFSUnlinkEntryLocked(parent, base, child)
		parent.touchModTimeLocked()
		return nil
	}
	if isProcMP {
		mounted.touchLookupLocked(false)
		return dstErrUnsupportedFS
	}
	var childPath dstPath
	if crossMP {
		if errno := mounted.checkConnectedLocked(false); errno != 0 {
			return errno
		}
		mounted.touchLookupLocked(false)
		if !mounted.root.node.isDir {
			return uErr
		}
		childPath = dstPath{mnt: mounted, dentry: mounted.root}
	} else {
		if !child.isDir {
			return uErr
		}
		childPath = dstPath{mnt: parentMnt, dentry: parentDentry.childLocked(base, child)}
	}
	childDir := childPath.dentry.node
	var recurseErr error
	if errno := childDir.checkPermLocked(dstPermRead); errno != 0 {
		recurseErr = errno
	} else {
		for _, name := range dstSortedEntryNamesMapLocked(childDir.entries) {
			if err := dstRemoveAllFromLocked(childPath, name); err != nil && recurseErr == nil {
				recurseErr = err
			}
		}
	}
	var unlinkErr error
	if errno := parent.checkPermLocked(dstPermWrite); errno != 0 {
		unlinkErr = errno
	} else if localMP {
		unlinkErr = syscall.EBUSY
	} else if len(child.entries) > 0 {
		unlinkErr = syscall.ENOTEMPTY
	} else {
		dstFSUnlinkEntryLocked(parent, base, child)
		parent.touchModTimeLocked()
		return nil
	}
	if recurseErr != nil {
		return recurseErr
	}
	return unlinkErr
}

func dstRemoveAllDotDirLocked(dirPath dstPath, finalErr error) error {
	dir := dirPath.dentry.node
	if errno := dir.checkPermLocked(dstPermRead); errno != 0 {
		return errno
	}
	var recurseErr error
	for _, name := range dstSortedEntryNamesMapLocked(dir.entries) {
		if err := dstRemoveAllFromLocked(dirPath, name); err != nil && recurseErr == nil {
			recurseErr = err
		}
	}
	if recurseErr != nil {
		return recurseErr
	}
	return finalErr
}

// dstRemoveAll implements RemoveAll directly on the tree under dstFS.mu,
// mirroring removeAll's endsWithDot guard, Remove fast-path, splitPath(name),
// open(parentDir, O_RDONLY), and removeAllFrom recursion while preserving a
// single scheduling step.
func dstRemoveAll(name string) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	if name == "" {
		return true, nil // RemoveAll("") is a no-op success in Go user space before any syscall
	}
	if endsWithDot(name) {
		return true, &PathError{Op: "RemoveAll", Path: name, Err: syscall.EINVAL}
	}
	dstCoarsePathDep(name, true)
	dstDiskDelayRemoveAll(name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	disk := dstFSDiskHere()
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupAssertFinalSlash|dstLookupNoTerminalMount)
	switch errno {
	case syscall.ENOENT:
		return true, nil
	case dstErrUnsupportedFS:
		return true, &PathError{Op: "removeall", Path: name, Err: errno}
	case nil:
		baseName := path.Base(name)
		if baseName == "/" {
			// Match RemoveAll("/"): refuse to destroy the root.
			return true, &PathError{Op: "removeall", Path: name, Err: syscall.EBUSY}
		}
		if baseName != "." && baseName != ".." {
			if werr := res.dirMnt().checkWriteLocked(); werr != 0 {
				return true, &PathError{Op: "removeall", Path: name, Err: werr}
			}
			if res.node == nil {
				return true, nil
			}
			if !res.isMountpoint && res.parentNode.checkPermLocked(dstPermWrite|dstPermExec) == 0 && (!res.node.isDir || len(res.node.entries) == 0) {
				dstFSUnlinkEntryLocked(res.parentNode, res.base, res.node)
				res.parentNode.touchModTimeLocked()
				return true, nil
			}
		}
	}
	parentDir, base := splitPath(name)
	pres, perr := dstFSNameiHereLocked(parentDir, true)
	if pres.anonPipe != nil {
		return true, &PathError{Op: "removeall", Path: name, Err: syscall.ENOTDIR}
	}
	if perr == syscall.ENOENT || (perr == nil && pres.node == nil) {
		return true, nil
	}
	if perr != nil {
		return true, &PathError{Op: "removeall", Path: name, Err: perr}
	}
	if pperm := pres.node.checkPermLocked(dstPermRead); pperm != 0 {
		return true, &PathError{Op: "removeall", Path: name, Err: pperm}
	}
	if stringslite.IndexByte(base, 0) >= 0 {
		return true, &PathError{Op: "removeall", Path: name, Err: syscall.EINVAL}
	}
	if !pres.node.isDir {
		return true, &PathError{Op: "removeall", Path: name, Err: syscall.ENOTDIR}
	}
	parentPath := dstPath{mnt: pres.mnt, dentry: pres.nodeDentry}
	var rmErr error
	switch base {
	case ".":
		if errno := pres.node.checkPermLocked(dstPermExec); errno != 0 {
			return true, &PathError{Op: "removeall", Path: name, Err: errno}
		}
		rmErr = dstRemoveAllDotDirLocked(parentPath, syscall.EINVAL)
	case "..":
		if errno := pres.node.checkPermLocked(dstPermExec); errno != 0 {
			return true, &PathError{Op: "removeall", Path: name, Err: errno}
		}
		dotdotPath, stepErrno := dstFollowDotDotLocked(parentPath, dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}, false, true, false)
		if stepErrno == syscall.ENOENT {
			return true, nil
		}
		if errno := dotdotPath.mnt.checkConnectedLocked(false); errno != 0 {
			return true, &PathError{Op: "removeall", Path: name, Err: errno}
		}
		dotdotPath.mnt.touchLookupLocked(false)
		rmErr = dstRemoveAllDotDirLocked(dotdotPath, syscall.ENOTEMPTY)
	default:
		rmErr = dstRemoveAllFromLocked(parentPath, base)
	}
	if rmErr != nil {
		return true, &PathError{Op: "removeall", Path: name, Err: rmErr}
	}
	return true, nil
}

func dstLinkCheckOldLocked(oldRes dstNameiRes) syscall.Errno {
	if oldRes.anonPipe == nil && oldRes.procAbs == "" && oldRes.node == nil {
		return syscall.ENOENT
	}
	return 0
}

func dstLinkResLocked(oldRes, newRes dstNameiRes) syscall.Errno {
	if newRes.procAbs != "" {
		if newRes.procEntry == nil {
			return syscall.ENOENT
		}
		return syscall.EEXIST
	}
	newParentDentry, newBase, newNode := newRes.parentDentry, newRes.base, newRes.node
	if !newRes.lastNorm || newNode != nil {
		return syscall.EEXIST
	}
	if newRes.trailingSlash {
		return syscall.ENOENT
	}
	if errno := newRes.parentMnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	if oldRes.anonPipe != nil || oldRes.procAbs != "" || oldRes.mnt != newRes.parentMnt {
		return syscall.EXDEV
	}
	if newParentDentry.isDeadLocked() {
		return syscall.ENOENT
	}
	if errno := newParentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return errno
	}
	oldNode := oldRes.node
	if oldNode.isDir {
		return syscall.EPERM
	}
	if oldNode.nlink == 0 {
		return syscall.ENOENT
	}
	newParent := newParentDentry.node
	newParent.attachEntryLocked(newBase, oldNode)
	oldNode.addLinkLocked()
	newParent.touchModTimeLocked()
	return 0
}

// dstLink implements link(2) on the tree.
func dstLink(oldname, newname string) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep2(oldname, newname, true)
	dstDiskDelayCheck(func(d *dstFSDisk) bool {
		if stringslite.IndexByte(oldname, 0) >= 0 || stringslite.IndexByte(newname, 0) >= 0 {
			return true
		}
		oldRes, oldErr, oldNonDisk := dstProbePathLocked(d, oldname, dstLookupNoFollow|dstLookupAssertFinalSlash)
		if !oldNonDisk {
			return false
		}
		if oldErr != nil || oldRes.procAbs != "" || oldRes.node == nil {
			return true
		}
		_, _, newNonDisk := dstProbePathLocked(d, newname, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
		return newNonDisk
	})
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &LinkError{Op: "link", Old: oldname, New: newname, Err: e} }
	if stringslite.IndexByte(oldname, 0) >= 0 || stringslite.IndexByte(newname, 0) >= 0 {
		return wrap(syscall.EINVAL)
	}
	if oldname == "" || newname == "" {
		return wrap(syscall.ENOENT)
	}
	oldRes, errno := dstFSNameiHereFlagsLocked(oldname, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		return wrap(errno)
	}
	if oErr := dstLinkCheckOldLocked(oldRes); oErr != 0 {
		return wrap(oErr)
	}
	newRes, errno := dstFSNameiHereFlagsLocked(newname, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if lErr := dstLinkResLocked(oldRes, newRes); lErr != 0 {
		return wrap(lErr)
	}
	return true, nil
}

func dstSymlinkResLocked(disk *dstFSDisk, oldname, causalNew string, res dstNameiRes) syscall.Errno {
	if res.procAbs != "" {
		if res.procEntry == nil {
			return syscall.ENOENT
		}
		return syscall.EEXIST
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	if !res.lastNorm || node != nil {
		return syscall.EEXIST
	}
	if res.trailingSlash {
		return syscall.ENOENT
	}
	if errno := res.parentMnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	sb := disk.rootSB
	if res.parentMnt != nil && res.parentMnt.sb != nil {
		sb = res.parentMnt.sb
	}
	needPages := int64(0)
	if sb.isTmpfs && len(oldname) > dstTmpfsInlineSymlinkMax {
		needPages = 1
	}
	sb.recordCapDepLocked(needPages > 0)
	if parentDentry.isDeadLocked() {
		return syscall.ENOENT
	}
	if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return errno
	}
	if sb.diskFullForCreate(needPages) {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpSymlink, 0, 0, 0, 0, causalNew)
		return syscall.ENOSPC
	}
	parent := parentDentry.node
	parent.attachEntryLocked(base, dstFSNewSymlinkNode(disk, sb, oldname))
	parent.touchModTimeLocked()
	return 0
}

// dstSymlink implements symlink(2) on the simulated tree.
func dstSymlink(oldname, newname string) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep(newname, true)
	dstDiskDelayPathFlags(newname, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (bool, error) {
		return true, &LinkError{Op: "symlink", Old: oldname, New: newname, Err: e}
	}
	if stringslite.IndexByte(oldname, 0) >= 0 || stringslite.IndexByte(newname, 0) >= 0 {
		return wrap(syscall.EINVAL)
	}
	if errno := dstValidateSymlinkTarget(oldname); errno != 0 {
		return wrap(errno)
	}
	res, errno := dstFSNameiHereFlagsLocked(newname, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if sErr := dstSymlinkResLocked(dstFSDiskHere(), oldname, newname, res); sErr != 0 {
		return wrap(sErr)
	}
	return true, nil
}

func dstReadlinkResLocked(res dstNameiRes, emptyPath bool) (string, syscall.Errno) {
	notSymErr := syscall.EINVAL
	if emptyPath {
		notSymErr = syscall.ENOENT
	}
	if res.anonPipe != nil {
		return "", notSymErr
	}
	if res.procAbs != "" {
		return dstProcReadlinkEntryLocked(dstFSDiskHere(), res.procEntry, notSymErr)
	}
	node := res.node
	if node == nil {
		return "", syscall.ENOENT
	}
	if !node.isSymlink() {
		return "", notSymErr
	}
	dstCoarseNodeRecord(node, false)
	return node.symlinkTarget, 0
}

// dstReadlink implements readlink(2) across VFS symbolic links and modeled
// /proc leaves.
func dstReadlink(name string) (string, bool, error) {
	if !dstFSActive() {
		return "", false, nil
	}
	dstCoarsePathDep(name, false)
	dstDiskDelayPathFlags(name, dstLookupNoFollow)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (string, bool, error) {
		return "", true, &PathError{Op: "readlink", Path: name, Err: e}
	}
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupNoDentry|dstLookupAllowProc|dstLookupReadlink)
	if errno != nil {
		return wrap(errno)
	}
	target, rErr := dstReadlinkResLocked(res, false)
	if rErr != 0 {
		return wrap(rErr)
	}
	return target, true, nil
}

// dstRename implements the rename syscall's semantics on the tree: atomic in
// the namespace, replacing a file target, requiring an empty directory target
// for a directory source, and refusing ancestor moves.
func dstRename(oldname, newname string) (handled bool, err error) {
	return dstRenameFlags(oldname, newname, false)
}

func dstRenameResLocked(oldRes, newRes dstNameiRes, noreplace bool) syscall.Errno {
	if oldRes.dirMnt() != newRes.dirMnt() {
		return syscall.EXDEV
	}
	if !oldRes.lastNorm || !newRes.lastNorm {
		return syscall.EBUSY
	}
	if errno := oldRes.dirMnt().checkWriteLocked(); errno != 0 {
		return errno
	}
	if oldRes.procAbs != "" || newRes.procAbs != "" {
		if oldRes.procEntry == nil || newRes.procEntry == nil {
			return syscall.ENOENT
		}
		if noreplace {
			return syscall.EEXIST
		}
		oldIsDir := oldRes.procEntry.mode.IsDir()
		if !oldIsDir && (oldRes.trailingSlash || newRes.trailingSlash) {
			return syscall.ENOTDIR
		}
		if oldRes.procEntry.canonicalPath == newRes.procEntry.canonicalPath {
			return 0
		}
		if oldRes.parentProcEntry != nil {
			if errno := dstProcCheckEntryPerm(*oldRes.parentProcEntry, dstAccessWrite|dstAccessExec); errno != 0 {
				return errno
			}
		}
		if newRes.parentProcEntry != nil {
			if errno := dstProcCheckEntryPerm(*newRes.parentProcEntry, dstAccessWrite|dstAccessExec); errno != 0 {
				return errno
			}
		}
		return syscall.EPERM
	}
	oldParentDentry, oldBase, oldNode, oldTrailingSlash := oldRes.parentDentry, oldRes.base, oldRes.node, oldRes.trailingSlash
	newParentDentry, newBase, newNode, newTrailingSlash := newRes.parentDentry, newRes.base, newRes.node, newRes.trailingSlash
	if oldNode == nil {
		return syscall.ENOENT
	}
	if noreplace && newNode != nil {
		return syscall.EEXIST
	}
	if newParentDentry != nil && newParentDentry.isDeadLocked() {
		return syscall.ENOENT
	}
	if !oldNode.isDir && (oldTrailingSlash || newTrailingSlash) {
		return syscall.ENOTDIR
	}
	if newNode == oldNode {
		return 0
	}
	oldParent := oldParentDentry.node
	newParent := newParentDentry.node
	if oldNode.isDir && dstNodeContains(oldNode, newParent) {
		return syscall.EINVAL
	}
	if newNode != nil && newNode.isDir && dstNodeContains(newNode, oldParent) {
		return syscall.ENOTEMPTY
	}
	if errno := oldParent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return errno
	}
	if errno := newParent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return errno
	}
	if newNode != nil {
		switch {
		case newNode.isDir && !oldNode.isDir:
			return syscall.EISDIR
		case !newNode.isDir && oldNode.isDir:
			return syscall.ENOTDIR
		}
	}
	if oldNode.isDir && oldParent != newParent {
		if errno := oldNode.checkPermLocked(dstPermWrite); errno != 0 {
			return errno
		}
	}
	if oldRes.isMountpoint || newRes.isMountpoint {
		return syscall.EBUSY
	}
	if newNode != nil && newNode.isDir && len(newNode.entries) > 0 {
		return syscall.ENOTEMPTY
	}
	dstFSMoveEntryLocked(oldParentDentry, oldBase, oldNode, newParentDentry, newBase, newNode)
	now := time.Now()
	oldParent.touchModTimeAtLocked(now)
	newParent.touchModTimeAtLocked(now)
	return 0
}

// dstRenameFlags implements rename and renameat2 RENAME_NOREPLACE on the tree.
func dstRenameFlags(oldname, newname string, noreplace bool) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep2(oldname, newname, true)
	dstDiskDelayCheck(func(d *dstFSDisk) bool {
		if stringslite.IndexByte(oldname, 0) >= 0 || stringslite.IndexByte(newname, 0) >= 0 {
			return true
		}
		const renFlags = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount
		oldRes, oldErr, oldNonDisk := dstProbePathLocked(d, oldname, renFlags)
		if !oldNonDisk {
			return false
		}
		if oldErr != nil || oldRes.procAbs != "" {
			return true
		}
		_, _, newNonDisk := dstProbePathLocked(d, newname, renFlags)
		return newNonDisk
	})
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &LinkError{Op: "rename", Old: oldname, New: newname, Err: e} }
	if stringslite.IndexByte(oldname, 0) >= 0 || stringslite.IndexByte(newname, 0) >= 0 {
		return wrap(syscall.EINVAL)
	}
	if oldname == "" || newname == "" {
		return wrap(syscall.ENOENT)
	}
	oldRes, errno := dstFSNameiHereFlagsLocked(oldname, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	newRes, errno := dstFSNameiHereFlagsLocked(newname, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if rErr := dstRenameResLocked(oldRes, newRes, noreplace); rErr != 0 {
		return wrap(rErr)
	}
	return true, nil
}

func dstNodeContains(root, node *dstFSNode) bool {
	return dstNodeContainsSeen(root, node, make(map[*dstFSNode]bool))
}

func dstNodeContainsSeen(root, node *dstFSNode, seen map[*dstFSNode]bool) bool {
	if root == node {
		return true
	}
	if !root.isDir || seen[root] {
		return false
	}
	seen[root] = true
	for _, child := range root.entries {
		if dstNodeContainsSeen(child, node, seen) {
			return true
		}
	}
	return false
}

func dstStatValResConsumeLocked(displayBase string, res dstNameiRes) (dstFileInfo, syscall.Errno) {
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		return ap.statInfoVal(displayBase), 0
	}
	defer dstFS.mu.Unlock()
	if res.procAbs != "" {
		fi, procErr := dstProcStatInfoValResLocked(displayBase, res)
		if procErr != nil {
			return dstFileInfo{}, procErr.(syscall.Errno)
		}
		return fi, 0
	}
	node := res.node
	if node == nil {
		return dstFileInfo{}, syscall.ENOENT
	}
	dstCoarseNodeRecord(node, false)
	return dstFileInfoValForNode(displayBase, node), 0
}

// dstStatName implements named Stat and Lstat on the simulated tree and
// modeled /proc leaves.
func dstStatName(op, name string) (FileInfo, bool, error) {
	if !dstFSActive() {
		return nil, false, nil
	}
	flags := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if op == "lstat" {
		flags |= dstLookupNoFollow
	}
	dstCoarsePathDep(name, false)
	dstDiskDelayPathFlags(name, flags&dstLookupNoFollow)
	dstFS.mu.Lock()
	dstFSRoll()
	res, errno := dstFSNameiHereFlagsLocked(name, flags)
	if errno != nil {
		dstFS.mu.Unlock()
		return nil, true, &PathError{Op: op, Path: name, Err: errno}
	}
	dfi, sErr := dstStatValResConsumeLocked(filepathlite.Base(name), res)
	if sErr != 0 {
		return nil, true, &PathError{Op: op, Path: name, Err: sErr}
	}
	return &dfi, true, nil
}

// dstTempDir reports the fixed simulated temp directory while a run is
// active: the host's $TMPDIR-derived string is machine state.
func dstTempDir() (string, bool) {
	if !dstFSActive() {
		return "", false
	}
	return "/tmp", true
}

// dstTruncateName implements the named Truncate (truncate(2) shapes:
// EISDIR for directories). Mutates current content only.
func dstTruncateName(name string, size int64) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep(name, true)
	dstDiskDelayPath(name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &PathError{Op: "truncate", Path: name, Err: e} }
	if name == "" {
		return wrap(syscall.ENOENT)
	}
	if size < 0 {
		return wrap(syscall.EINVAL)
	}
	res, errno := dstFSNameiHereLocked(name, true)
	if errno != nil {
		return wrap(errno)
	}
	if res.anonPipe != nil {
		return wrap(syscall.EINVAL)
	}
	node := res.node
	if node == nil {
		return wrap(syscall.ENOENT)
	}
	if node.isDir {
		return wrap(syscall.EISDIR)
	}
	if !node.isRegular() {
		// truncate(2) on a non-regular, non-directory VFS node (character
		// device, FIFO, or socket) is EINVAL ahead of DAC/EROFS checks.
		return wrap(syscall.EINVAL)
	}
	if errno := node.checkPermLocked(dstPermWrite); errno != 0 {
		return wrap(errno)
	}
	if errno := res.mnt.checkWriteLocked(); errno != 0 {
		return wrap(errno)
	}
	node.sb.recordCapDepLocked(true)
	if err := node.truncateLocked(size); err != nil {
		return wrap(err)
	}
	return true, nil
}

// truncateLocked clamps or zero-extends current content. Caller holds
// dstFS.mu. Shared by handle and named truncate. A shrink under a live
// mapping is ordinary: the cut pages trap on access from then on (the
// process dies, as under production SIGBUS) and the partial page's tail
// zeroes — ftruncate semantics, which the page cache provides directly.
func (node *dstFSNode) truncateLocked(size int64) error {
	if size > dstSMaxBytes {
		// inode_newsize_ok: growth past the filesystem's maximum file size
		// is EFBIG, never a mapping-reserve fatal.
		return syscall.EFBIG
	}
	if size < int64(len(node.data)) {
		// A shrink zeroes the kept partial page's tail (redirtying size/4096)
		// and destroys pages wholly beyond size (>= ceil(size/4096)), leaving
		// only dropped pages strictly below size/dstPageSize.
		keepPages := size / dstPageSize
		if keepPages < node.wbDroppedPages {
			node.wbDroppedPages = keepPages
			for pg := range node.wbRedirtied {
				if pg >= keepPages {
					delete(node.wbRedirtied, pg)
				}
			}
			if int64(len(node.wbRedirtied)) == node.wbDroppedPages {
				node.clearWritebackDroppedLocked()
			}
		}
		node.syncMmapBlocksLocked()
		node.blocks = dstBlocksTruncate(node.blocks, (size+dstPageSize-1)/dstPageSize)
	}
	dstNodeSetSizeLocked(node, size)
	node.modTime = time.Now()
	dstCoarseNodeRecord(node, true)
	dstKernelRaceReleaseMerge(unsafe.Pointer(&node.dataSync))
	return nil
}

// chmodLocked applies a mode change to a resolved node: permission plus the
// setuid/setgid/sticky bits, preserving the type bits. A mutation — the
// durable metadata image moves only on sync. ModTime is untouched: chmod(2)
// updates ctime only, which is not modeled.
func (node *dstFSNode) chmodLocked(mode FileMode) {
	dstCoarseNodeRecord(node, true)
	node.mode = node.mode&^dstFSModeMask | mode&dstFSModeMask
}

func dstChmodResConsumeLocked(res dstNameiRes, mode FileMode) syscall.Errno {
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		ap.chmod(mode)
		return 0
	}
	defer dstFS.mu.Unlock()
	if res.procAbs == "" && res.node == nil {
		return syscall.ENOENT
	}
	if errno := res.mnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	if res.procAbs != "" {
		if res.procEntry.kind == dstProcEntrySymlink {
			return syscall.EOPNOTSUPP
		}
		return syscall.EPERM
	}
	node := res.node
	if node.isSymlink() {
		return syscall.EOPNOTSUPP
	}
	node.chmodLocked(mode)
	return 0
}

// dstChmod implements the named Chmod.
func dstChmod(name string, mode FileMode) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep(name, true)
	dstDiskDelayPath(name)
	dstFS.mu.Lock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &PathError{Op: "chmod", Path: name, Err: e} }
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupAssertFinalSlash|dstLookupNoDentry)
	if errno != nil {
		dstFS.mu.Unlock()
		return wrap(errno)
	}
	if cErr := dstChmodResConsumeLocked(res, mode); cErr != 0 {
		return wrap(cErr)
	}
	return true, nil
}

// chmodForState implements File.Chmod and fchmod on a simulated handle.
func (d *dstFile) chmodForState(s *dstFileState, mode FileMode, afterDep bool) error {
	d.coarseStep(false, !d.opath, afterDep)
	if err := s.closedErr(); err != nil {
		return err
	}
	d.diskDelay()
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()
	if d.opath {
		return syscall.EBADF
	}
	if errno := d.mnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	d.node.chmodLocked(mode)
	return nil
}

// chownLocked validates unprivileged 7777:7777 ownership semantics and drops
// non-directory S_ISUID and group-executable S_ISGID bits.
func (node *dstFSNode) chownLocked(uid, gid int) error {
	if errno := dstCheckChownCred(node.uid, uid, gid); errno != 0 {
		return errno
	}
	dstCoarseNodeRecord(node, true)
	if u := uint32(uid); u != dstNoChangeID {
		node.uid = u
	}
	if g := uint32(gid); g != dstNoChangeID {
		node.gid = g
	}
	if !node.isDir {
		node.mode = dstDropChownPrivBits(node.mode)
	}
	return nil
}

func dstChownResConsumeLocked(res dstNameiRes, uid, gid int) syscall.Errno {
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		return ap.chown(uid, gid)
	}
	defer dstFS.mu.Unlock()
	if res.procAbs == "" && res.node == nil {
		return syscall.ENOENT
	}
	if errno := res.mnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	if res.procAbs != "" {
		if procErr := dstProcChownRes(res, uid, gid); procErr != nil {
			return procErr.(syscall.Errno)
		}
		return 0
	}
	if err := res.node.chownLocked(uid, gid); err != nil {
		return err.(syscall.Errno)
	}
	return 0
}

// dstChown implements named Chown and Lchown on the simulated tree and
// modeled /proc leaves.
func dstChown(op, name string, uid, gid int) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	flags := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if op == "lchown" {
		flags |= dstLookupNoFollow
	}
	dstCoarsePathDep(name, true)
	dstDiskDelayPathFlags(name, flags&dstLookupNoFollow)
	dstFS.mu.Lock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &PathError{Op: op, Path: name, Err: e} }
	res, errno := dstFSNameiHereFlagsLocked(name, flags)
	if errno != nil {
		dstFS.mu.Unlock()
		return wrap(errno)
	}
	if cErr := dstChownResConsumeLocked(res, uid, gid); cErr != 0 {
		return wrap(cErr)
	}
	return true, nil
}

// chownForState implements File.Chown and fchown on a simulated handle.
func (d *dstFile) chownForState(s *dstFileState, uid, gid int, afterDep bool) error {
	d.coarseStep(false, !d.opath, afterDep)
	if err := s.closedErr(); err != nil {
		return err
	}
	d.diskDelay()
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()
	if d.opath {
		return syscall.EBADF
	}
	if errno := d.mnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	return d.node.chownLocked(uid, gid)
}

// dstChtimes implements Chtimes: the zero time leaves the corresponding
// stamp unchanged (the os contract). Only modTime is modeled; atime is not
// represented (the host's relatime makes it untestable state anyway).
func dstChtimes(name string, atime, mtime time.Time) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarsePathDep(name, true)
	dstDiskDelayPath(name)
	dstFS.mu.Lock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &PathError{Op: "chtimes", Path: name, Err: e} }
	res, errno := dstFSNameiHereLocked(name, true)
	if errno != nil {
		dstFS.mu.Unlock()
		return wrap(errno)
	}
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		ap.chtimes(mtime)
		_ = atime
		return true, nil
	}
	defer dstFS.mu.Unlock()
	node := res.node
	if node == nil {
		return wrap(syscall.ENOENT)
	}
	if errno := res.mnt.checkWriteLocked(); errno != 0 {
		return wrap(errno)
	}
	dstCoarseNodeRecord(node, true)
	if !mtime.IsZero() {
		node.modTime = mtime
	}
	_ = atime
	return true, nil
}

func dstGetwdStringLocked() (string, bool) {
	disk := dstFSDiskHere()
	cwd := dstFSCwdHere()
	if cwd.dentry.isDeadLocked() {
		return "", false
	}
	return dstFormatMountPathLocked(disk, cwd)
}

func dstChdirResLocked(res dstNameiRes) (syscall.Errno, bool) {
	if res.anonPipe != nil {
		return syscall.ENOTDIR, true
	}
	if res.procAbs != "" {
		if !res.procEntry.mode.IsDir() {
			return syscall.ENOTDIR, true
		}
		return 0, false
	}
	node, nodeDentry := res.node, res.nodeDentry
	if node == nil {
		return syscall.ENOENT, true
	}
	if !node.isDir {
		return syscall.ENOTDIR, true
	}
	if errno := node.checkPermLocked(dstPermExec); errno != 0 {
		return errno, true
	}
	dstFSSetCwdHere(dstPath{mnt: res.mnt, dentry: nodeDentry})
	return 0, true
}

// dstGetwd and dstChdir manage the per-process working directory.
func dstGetwd() (string, bool, error) {
	if !dstFSActive() {
		return "", false, nil
	}
	dstCoarseDep(dstCoarseCwdID(), false)
	dstCoarseRecord(dstCoarseNamespaceID(), false)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	if p, ok := dstGetwdStringLocked(); ok {
		return p, true, nil
	}
	return "", true, NewSyscallError("getwd", syscall.ENOENT)
}

func dstChdir(dir string) (handled bool, err error) {
	if !dstFSActive() {
		return false, nil
	}
	dstCoarseDep(dstCoarseNamespaceID(), false)
	dstCoarseRecord(dstCoarseCwdID(), true)
	dstDiskDelayPath(dir)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (bool, error) { return true, &PathError{Op: "chdir", Path: dir, Err: e} }
	res, errno := dstFSNameiHereLocked(dir, true)
	if errno != nil {
		return wrap(errno)
	}
	cErr, _ := dstChdirResLocked(res)
	if cErr != 0 {
		return wrap(cErr)
	}
	return true, nil
}

// dstFile is the open-handle state for a simulated file: the node reference,
// the seek offset, and the access mode. It is the tree-file backend behind
// the os.File dst seam (dstFileBackend); the pipe (dst_pipe.go) is the
// sibling stream backend — the non-foreclosure shape recorded in the spec.
var _ dstOpenDesc = (*dstFile)(nil)

type dstFile struct {
	mu          isync.KernelMutex
	node        *dstFSNode
	dentry      *dstFSDentry   // non-nil on VFS handles (for fchdir and /proc/<pid>/fd/<n>)
	mnt         *dstVFSMount   // the vfsmount this handle was opened through
	mntWriter   bool           // true when mnt.writers / sb.writers was incremented for this handle
	openRefs    int            // live virtual-FD slots referencing this description (guarded by dstFDRegistry.mu)
	refs        int            // active fdget references held by blocking syscalls (guarded by dstFS.mu)
	procRefs    map[uint32]int // per-process breakdown of refs for killed-waiter cleanup (guarded by dstFS.mu)
	mntReleased bool           // true once open-description mount/node/lock refs have dropped (guarded by dstFS.mu)
	disk        *dstFSDisk     // the host disk this handle was opened on (for disk faults)
	path        string
	off         int64
	dirpos      int // directory read cursor (sorted-name index)
	openFlags   int
	rd, wr      bool
	app         bool
	nonblock    bool
	noatime     bool
	direct      bool
	opath       bool
	osync       bool // full O_SYNC
	odsync      bool // O_DSYNC: data and size, but not timestamps
	closed      bool
	closeSync   uint64
	// epoch is the run this handle belongs to, stamped at creation.
	// enter() refuses a handle from a dead run as it refuses a closed one:
	// the run's nodes were released with the run and their page caches are gone
	// (node.pc is nil). The virtual-fd front door has the same gate
	// (dstFDLookupMode's epoch check answers EBADF).
	epoch uint64
	// openSeq is this description's per-run creation counter (dstOpenFiles.seq),
	// ordering F_OFD_GETLK conflict scans deterministically without pointer-map
	// iteration.
	openSeq uint64
	// flockPending records advisory locks (BSD flock and/or OFD byte-range
	// locks) this description still holds after all of its descriptors closed:
	// Linux releases both families with the open file description's last
	// reference, and a shared mapping taken through the description is one, so
	// finishReleaseLocked defers the release to the last unmap.
	flockPending atomic.Pointer[dstFlockPending]
}

const (
	// dstOPath is Linux O_PATH (010000000 across all supported -tags dst Linux
	// architectures, omitted from std/syscall zerrors on amd64, 386, and arm).
	dstOPath = 0x200000
	// dstKernel__OSync and dstKernel__OTmpfile match Linux uapi across all 8
	// supported -tags dst Linux architectures (std/syscall omits __O_SYNC on
	// arm where syscall.O_SYNC == O_DSYNC == 0x1000).
	dstKernel__OSync      = 0x100000
	dstKernelOSync        = dstKernel__OSync | syscall.O_DSYNC
	dstKernel__OTmpfile   = 0x400000
	dstKernelOTmpfileMask = dstKernel__OTmpfile | syscall.O_DIRECTORY | O_CREATE
)

// dstCheckExistingOpenLocked enforces Linux do_open / may_open flag, MNT_NODEV,
// owner rwx DAC, and special-node vfs_open precedence on an already-existing
// VFS target across dstOpenFile, dstRootOpenFile, SYS_OPENAT, and SYS_OPENAT2.
// Newly O_CREATE-minted files skip may_open per Linux FMODE_CREATED.
func dstCheckExistingOpenLocked(node *dstFSNode, mnt *dstVFSMount, flag int) error {
	rawAcc := flag & 0x3
	wantReadPerm := rawAcc != O_WRONLY
	wantWritePerm := rawAcc != O_RDONLY
	fmodeWrite := rawAcc == O_WRONLY || rawAcc == O_RDWR
	if node.isDir {
		if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
			return syscall.EEXIST
		}
		if wantWritePerm || flag&(O_TRUNC|O_CREATE) != 0 {
			return syscall.EISDIR
		}
		if errno := node.checkPermLocked(dstPermRead); errno != 0 {
			return errno
		}
		return nil
	}
	if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
		return syscall.EEXIST
	}
	if flag&syscall.O_DIRECTORY != 0 {
		return syscall.ENOTDIR
	}
	if node.isSymlink() {
		return syscall.ELOOP
	}
	if node.isDevice() {
		if errno := mnt.checkDeviceOpenLocked(); errno != 0 {
			return errno
		}
	}
	if flag&O_TRUNC != 0 && node.isRegular() {
		if errno := mnt.checkWriteLocked(); errno != 0 {
			return errno
		}
	}
	var want FileMode
	if wantReadPerm {
		want |= dstPermRead
	}
	if wantWritePerm || flag&O_TRUNC != 0 {
		want |= dstPermWrite
	}
	if errno := node.checkPermLocked(want); errno != 0 {
		return errno
	}
	if fmodeWrite && node.isRegular() {
		if errno := mnt.checkWriteLocked(); errno != 0 {
			return errno
		}
	}
	if node.isSocket() {
		return syscall.ENXIO
	}
	if node.isNamedPipe() {
		if rawAcc == 0x3 {
			return syscall.EINVAL
		}
		return nil
	}
	return nil
}

func dstValidateOpenFlags(flag int) syscall.Errno {
	if flag&(O_CREATE|syscall.O_DIRECTORY) == O_CREATE|syscall.O_DIRECTORY {
		return syscall.EINVAL
	}
	if flag&dstKernel__OTmpfile != 0 {
		if flag&dstKernelOTmpfileMask != dstKernel__OTmpfile|syscall.O_DIRECTORY || flag&0x3 == O_RDONLY {
			return syscall.EINVAL
		}
	}
	return 0
}

// dstOpenFile implements OpenFile against the simulated tree while a run is
// active. handled=false outside a run (fall through to the host).
func dstOpenFile(name string, flag int, perm FileMode) (f *File, handled bool, err error) {
	if !dstFSActive() {
		return nil, false, nil
	}
	effFlag, opath := dstNormalizeOpenFlags(flag | syscall.O_LARGEFILE)
	lookupFlags := dstOpenLookupFlags(effFlag, opath)
	dstCoarsePathDep(name, !opath && effFlag&(O_CREATE|O_TRUNC) != 0)
	wrap := func(e error) (*File, bool, error) {
		return nil, true, &PathError{Op: "open", Path: name, Err: e}
	}
	if stringslite.IndexByte(name, 0) >= 0 {
		return wrap(syscall.EINVAL)
	}
	if !opath {
		if errno := dstValidateOpenFlags(effFlag); errno != 0 {
			return wrap(errno)
		}
		if effFlag&(dstKernel__OTmpfile|syscall.O_ASYNC) != 0 {
			return wrap(dstErrUnsupportedFS)
		}
	}
	if name == "" {
		if dstProcFDFull() {
			return wrap(syscall.EMFILE)
		}
		return wrap(syscall.ENOENT)
	}
	vfd, allocErr := dstReserveProcFD(true)
	if allocErr != 0 {
		return wrap(allocErr)
	}
	committed := false
	defer func() {
		if !committed {
			dstAbortReservedProcFD(vfd)
		}
	}()
	dstDiskDelayPathFlags(name, lookupFlags&(dstLookupNoFollow|dstLookupNoFollowFinalSlash))

	dstFS.mu.Lock()
	dstFSRoll()

	res, errno := dstFSNameiHereFlagsLocked(name, lookupFlags)
	if errno != nil {
		dstFS.mu.Unlock()
		return wrap(errno)
	}
	disk := dstFSDiskHere()
	d, needsPipeRendezvous, openErr := dstPrepareOpenBackendLocked(disk, name, name, res, effFlag, perm, opath, false, vfd)
	if openErr != nil {
		dstFS.mu.Unlock()
		return wrap(openErr)
	}
	out, completeErr := dstCompletePreparedOpenFile(vfd, d, needsPipeRendezvous, name, effFlag)
	if completeErr != nil {
		return wrap(completeErr)
	}
	committed = true
	return out, true, nil
}

// dstOpenDir is openDirNolog's counterpart: the target must be a directory
// (ENOTDIR for a file — the O_DIRECTORY shape), opened read-only.
func dstOpenDir(name string) (f *File, handled bool, err error) {
	return dstOpenFile(name, O_RDONLY|syscall.O_DIRECTORY, 0)
}

// dstNewFile builds an *os.File backed by a non-FD-table simulated backend
// (such as *dstPipeEnd or *dstInheritedFile).
func dstNewFile(d dstOpenDesc, name string) *File {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	name = dstCloneKernelString(name)
	host, proc := dstFSCurrentNode()
	_ = dstInitOpenBackendLocked(d, host, proc)
	f := &File{&file{name: name}}
	dstSetFileBackend(f.file, d)
	return f
}

// enter marks the start of a handle operation: it validates the handle and
// acquires the tree lock (handle lock first, then tree lock — the fixed
// order). Callers must call leave (via defer) when it returns nil.
func (d *dstFile) enter() error {
	d.mu.Lock()
	if d.closed || !dstFSActive() || d.epoch != dstFSEpoch() {
		if d.closed && dstFSActive() && d.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&d.closeSync))
		}
		d.mu.Unlock()
		return poll.ErrFileClosing
	}
	dstFS.mu.Lock()
	if errno := d.mnt.checkConnectedLocked(false); errno != 0 {
		dstFS.mu.Unlock()
		d.mu.Unlock()
		return errno
	}
	return nil
}

func (d *dstFile) leave() {
	dstFS.mu.Unlock()
	d.mu.Unlock()
}

//go:linkname dstKernelSectionEnter runtime.dstKernelSectionEnter
func dstKernelSectionEnter()

//go:linkname dstKernelSectionExit runtime.dstKernelSectionExit
func dstKernelSectionExit()

//go:linkname dstKernelRaceReleaseMerge runtime.dstKernelRaceReleaseMerge
func dstKernelRaceReleaseMerge(addr unsafe.Pointer)

//go:linkname dstKernelRaceAcquire runtime.dstKernelRaceAcquire
func dstKernelRaceAcquire(addr unsafe.Pointer)

//go:linkname dstCoarseDep runtime.dstCoarseDep
func dstCoarseDep(id uintptr, write bool)

//go:linkname dstCoarseRangeDep runtime.dstCoarseRangeDep
func dstCoarseRangeDep(addr, size uintptr, write bool)

//go:linkname dstCoarseRecord runtime.dstCoarseRecord
func dstCoarseRecord(id uintptr, write bool)

// Synthetic coarse DPOR dependency identities partition page 0 ([1, 4095]) so
// every domain stays collision-free against heap/global pointers on both 32-bit
// and 64-bit targets without allocating or locking:
//   - [1, 1024]    : per-host filesystem namespace (os)
//   - [1025, 2048] : per-host network listener/port table (net)
//   - [2049, 3072] : per-(host, proc) working directory (os)
//   - [3073, 3584] : virtual OS file descriptors (os)
//   - [3585, 4095] : simulated socket option descriptors (net)
const (
	dstCoarseFSNamespaceBase = 1
	dstCoarseFSNamespaceSpan = 1024
	dstCoarseCwdBase         = 2049
	dstCoarseCwdSpan         = 1024
	dstCoarseFDBase          = 3073
	dstCoarseFDSpan          = 512
)

func dstCoarseNamespaceForHost(host uint32) uintptr {
	return dstCoarseFSNamespaceBase + uintptr(host)%dstCoarseFSNamespaceSpan
}

func dstCoarseNamespaceID() uintptr {
	host, _ := dstFSCurrentNode()
	return dstCoarseNamespaceForHost(host)
}

func dstCoarseCwdID() uintptr {
	host, proc := dstFSCurrentNode()
	return dstCoarseCwdBase + (uintptr(host)*31+uintptr(proc))%dstCoarseCwdSpan
}

func dstCoarseFDIDFor(host, proc uint32, fd int) uintptr {
	return dstCoarseFDBase + (uintptr(host)*131+uintptr(proc)*31+uintptr(uint(fd)))%dstCoarseFDSpan
}

func dstCoarseProcFDTableIDFor(host, proc uint32) uintptr {
	return dstCoarseFDIDFor(host, proc, -1)
}

func dstCoarseProcTaskFDIDFor(host uint32, pid int) uintptr {
	return dstCoarseFDIDFor(host, uint32(pid), -2)
}

func dstCoarseFDID(fd int) uintptr {
	host, proc := dstFSCurrentNode()
	return dstCoarseFDIDFor(host, proc, fd)
}

func dstCoarseNodeRecord(node *dstFSNode, write bool) {
	if node == nil {
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(node)), write)
}

func (d *dstFile) coarseHandleStep(write, afterDep bool) {
	if !dstFSActive() {
		return
	}
	if afterDep {
		dstCoarseRecord(uintptr(unsafe.Pointer(d)), write)
		return
	}
	dstCoarseDep(uintptr(unsafe.Pointer(d)), write)
}

func (d *dstFile) coarseHandleOnly(write bool) {
	d.coarseHandleStep(write, false)
}

func (d *dstFile) recordNodeAfterDep(nodeWrite bool) {
	d.mu.Lock()
	node := d.node
	var sb *dstSuperblock
	if node != nil {
		sb = node.sb
	}
	closed := d.closed
	epochOk := d.epoch == dstFSEpoch()
	isDevice := node != nil && node.isDevice()
	d.mu.Unlock()
	if !closed && epochOk && node != nil && !isDevice {
		dstCoarseRecord(uintptr(unsafe.Pointer(node)), nodeWrite)
		sb.recordCapDepLocked(nodeWrite)
	}
}

func (d *dstFile) coarseRecordAfterDep(handleWrite, nodeWrite bool) {
	dstCoarseRecord(uintptr(unsafe.Pointer(d)), handleWrite)
	d.recordNodeAfterDep(nodeWrite)
}

func (d *dstFile) coarseStep(handleWrite, nodeWrite, afterDep bool) {
	if !dstFSActive() {
		return
	}
	if afterDep {
		d.coarseRecordAfterDep(handleWrite, nodeWrite)
		return
	}
	dstCoarseDep(uintptr(unsafe.Pointer(d)), handleWrite)
	d.recordNodeAfterDep(nodeWrite)
}

// coarseOp announces this open file handle and, when live on a non-device
// inode, its backing node and host disk in a single scheduling step
// (dstCoarseDep + dstCoarseRecord). Handle-state mutators (read/write/seek/
// readdir/close) pass handleWrite=true so concurrent cursor/close operations on
// one *os.File conflict while independent handles (d1 != d2) and concurrent
// pread calls on one handle still commute. Called BEFORE enter()/the tree lock.
func (d *dstFile) coarseOp(handleWrite, nodeWrite bool) {
	d.coarseStep(handleWrite, nodeWrite, false)
}

// dstCoarseNamespaceDep announces the calling host's NAMESPACE as a
// coarse dependency identity for a named (path) op.
func dstCoarseNamespaceDep(write bool) {
	dstCoarseDep(dstCoarseNamespaceID(), write)
}

func dstCoarsePathDep(name string, write bool) {
	dstCoarseDep(dstCoarseNamespaceID(), write)
	if len(name) > 0 && name[0] != '/' {
		dstCoarseRecord(dstCoarseCwdID(), false)
	}
}

func dstCoarsePathDep2(a, b string, write bool) {
	dstCoarseDep(dstCoarseNamespaceID(), write)
	if (len(a) > 0 && a[0] != '/') || (len(b) > 0 && b[0] != '/') {
		dstCoarseRecord(dstCoarseCwdID(), false)
	}
}

// diskDelay sleeps this handle's disk's per-op latency before a disk-touching op (a
// slow disk). It reads the latency lock-free and sleeps OUTSIDE the tree lock — the
// op takes dstFS.mu afterward — so a slow disk on one host never blocks another's
// filesystem. The gate makes the no-fault path a single atomic load. A closed handle
// is skipped — a closed fd returns EBADF without touching the disk — and so is a
// device handle (/dev/null is not on the disk): a delay on either would be one a
// real slow disk never imposes (DST-FAULT-SOUND).
func (d *dstFile) diskDelay() {
	d.diskDelayMode(false)
}

func (d *dstFile) diskDelayMode(allowOPath bool) {
	dstKernelSectionEnter()
	if !dstDiskSlow.Load() {
		dstKernelSectionExit()
		return
	}
	lat := d.disk.latency.Load()
	if lat <= 0 {
		dstKernelSectionExit()
		return
	}
	d.mu.Lock()
	skip := (!allowOPath && d.opath) || d.closed || !dstFSActive() || d.epoch != dstFSEpoch() || (d.node != nil && (d.node.isDevice() || d.node.isEphemeralSB()))
	d.mu.Unlock()
	dstKernelSectionExit()
	if !skip {
		time.Sleep(time.Duration(lat))
	}
}

func dstDiskDelayPath(name string) {
	dstDiskDelayPathFlags(name, 0)
}

func dstDiskDelayPathFlags(name string, flags dstLookupFlags) {
	dstDiskDelayCheck(func(d *dstFSDisk) bool {
		_, _, nonDisk := dstProbePathLocked(d, name, flags)
		return nonDisk
	})
}

// dstDiskDelayCheck is diskDelay for a named (path) op, which has no handle: it
// sleeps the calling host's disk latency before the op takes dstFS.mu unless
// isNonDisk(disk) proves the operation runs purely against synthetic /proc or
// RAM-backed ephemeral mounts without traversing any physical root-disk symlink
// (DST-FAULT-SOUND).
func dstDiskDelayCheck(isNonDisk func(d *dstFSDisk) bool) {
	dstKernelSectionEnter()
	if !dstDiskSlow.Load() {
		dstKernelSectionExit()
		return
	}
	dstFS.mu.Lock()
	dstFSRoll()
	host, _ := dstFSCurrentNode()
	d := dstFS.disks[host]
	var lat int64
	if d != nil {
		lat = d.latency.Load()
		if lat > 0 && isNonDisk(d) {
			lat = 0
		}
	}
	dstFS.mu.Unlock()
	dstKernelSectionExit()
	if lat > 0 {
		time.Sleep(time.Duration(lat))
	}
}

func dstProbePathLocked(disk *dstFSDisk, name string, extraFlags dstLookupFlags) (dstNameiRes, error, bool) {
	if name == "" {
		return dstNameiRes{}, syscall.ENOENT, false
	}
	start := dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}
	if name[0] != '/' {
		start = dstFSCwdHere()
	}
	req := dstNameiReq{
		disk:        disk,
		start:       start,
		maxSymlinks: dstMaxSymlinks,
		flags:       dstLookupProbe | dstLookupAllowProc | extraFlags,
	}
	res, err := dstNameiLocked(name, req)
	return res, err, dstResIsNonDisk(res, req.rootCeiling.mnt)
}

func dstResIsNonDisk(res dstNameiRes, fallbackMnt *dstVFSMount) bool {
	if res.touchedDiskSymlink {
		return false
	}
	if res.procAbs != "" || res.anonPipe != nil {
		return true
	}
	mnt := res.mnt
	if mnt == nil {
		mnt = fallbackMnt
	}
	return dstMountIsNonDisk(mnt)
}

// dstIsNonDiskLookupLocked reports whether resolving name under req touches
// only ephemeral (tmpfs / backend) or synthetic (/proc) mounts without
// traversing any physical root-disk VFS symbolic link (DST-FAULT-SOUND).
func dstIsNonDiskLookupLocked(name string, req dstNameiReq) bool {
	res, _ := dstNameiLocked(name, req)
	return dstResIsNonDisk(res, req.rootCeiling.mnt)
}

func dstMountIsNonDisk(mnt *dstVFSMount) bool {
	return mnt != nil && mnt.sb != nil && (mnt.sb.isTmpfs || mnt.sb.backend != nil || mnt.sb.isProc)
}

func dstRemoveAllReachableContainsLocked(cur, target *dstFSNode) bool {
	if cur == target {
		return true
	}
	if !cur.isDir || cur.hasPermLocked(dstPermRead|dstPermExec) != 0 {
		return false
	}
	for _, child := range cur.entries {
		if dstRemoveAllReachableContainsLocked(child, target) {
			return true
		}
	}
	return false
}

func dstSubtreeTouchesDiskLocked(mnt *dstVFSMount, subRoot *dstFSNode) bool {
	if subRoot == nil || !subRoot.isDir {
		return false
	}
	if !dstMountIsNonDisk(mnt) {
		return true
	}
	if mnt.isReadonlyLocked() {
		return false
	}
	for _, c := range mnt.children {
		if !dstRemoveAllReachableContainsLocked(subRoot, c.mountpoint.node) {
			continue
		}
		top := dstFollowMountLocked(dstPath{mnt: c, dentry: c.root})
		var topNode *dstFSNode
		if top.dentry != nil {
			topNode = top.dentry.node
		}
		if dstSubtreeTouchesDiskLocked(top.mnt, topNode) {
			return true
		}
	}
	return false
}

func dstIsNonDiskRemoveAllReqLocked(name string, baseReq dstNameiReq) bool {
	parentReq := baseReq
	parentReq.flags |= dstLookupNoTerminalMount
	pres, perr := dstNameiLocked(name, parentReq)
	if pres.touchedDiskSymlink {
		return false
	}
	if pres.procAbs != "" {
		return true
	}
	pmnt := pres.dirMnt()
	if pmnt == nil {
		pmnt = baseReq.rootCeiling.mnt
	}
	if !dstMountIsNonDisk(pmnt) {
		return false
	}
	if perr != nil || (pres.lastNorm && (pmnt.isReadonlyLocked() || pres.node == nil)) {
		return true
	}
	res, err := dstNameiLocked(name, baseReq)
	if err != nil || res.procAbs != "" || res.node == nil || !res.node.isDir {
		return true
	}
	return !dstSubtreeTouchesDiskLocked(res.mnt, res.node)
}

func dstDiskDelayRemoveAll(name string) {
	dstDiskDelayCheck(func(d *dstFSDisk) bool {
		start := dstPath{mnt: d.rootMnt, dentry: d.rootDentry}
		if name[0] != '/' {
			start = dstFSCwdHere()
		}
		return dstIsNonDiskRemoveAllReqLocked(name, dstNameiReq{
			disk:        d,
			start:       start,
			maxSymlinks: dstMaxSymlinks,
			flags:       dstLookupProbe | dstLookupAllowProc | dstLookupNoFollow | dstLookupNoFollowFinalSlash,
		})
	})
}

// diskEIO returns syscall.EIO if this handle's disk is under a host-wide EIO fault
// or this file's node is under a per-file EIO fault, else nil. Caller holds
// dstFS.mu. Checked only at the calls a real disk can fail with EIO (read / write /
// sync), never at an infallible call (seek, in-memory stat) or an ephemeral
// RAM-backed tmpfs mount — DST-FAULT-SOUND.
func (d *dstFile) diskEIOOp(op uint8) error {
	if d.node.isEphemeralSB() {
		return nil
	}
	if d.disk.eio || d.disk.eioFiles[d.node] {
		dstRecordCausalCaller(dstCausalFSEIO, op, 0, 0, 0, 0, d.path)
		return syscall.EIO
	}
	return nil
}

// syncEIOOp returns syscall.EIO if a sync of this handle must fail: any fault
// diskEIOOp reports, or the host's writeback fault (wbFail). Writeback failure
// fails ONLY here — a failing medium under a live page cache still serves
// buffered reads and writes (the cache needs no device op, and this model
// never evicts), so the read/write chokes consult diskEIOOp alone; injecting
// EIO there under wbFail would surface an error no real kernel produces at a
// cache-served call (DST-FAULT-SOUND). Caller holds dstFS.mu.
func (d *dstFile) syncEIOOp(op uint8) error {
	if d.node.isEphemeralSB() {
		return nil
	}
	if d.disk.wbFail {
		dstRecordCausalCaller(dstCausalFSEIO, op, 0, 0, 0, 0, d.path)
		return syscall.EIO
	}
	return d.diskEIOOp(op)
}

// syncMmapBlocksLocked folds non-zero pages dirtied through a PROT_WRITE
// mapping into node.blocks, skipping kernel holes via SEEK_DATA/SEEK_HOLE and
// already-recorded spans in O(extents). On Linux shmem, a read fault on a
// MAP_SHARED hole can instantiate a zeroed page in the memfd's radix tree; the
// !dstBytesAllZero check ensures reads never charge disk blocks or trigger
// ENOSPC (the only uncharged case is an mmap store of 0x00 into a hole, which
// errs in the sound <=-real direction). Caller holds dstFS.mu.
func (node *dstFSNode) syncMmapBlocksLocked() {
	if node.pc == nil || !node.everMappedWrite.Load() {
		return
	}
	size := int64(len(node.data))
	if size == 0 {
		return
	}
	for off := int64(0); off < size; {
		d, h, ok := dstPageCacheNextData(node.pc.fd, off, size)
		if !ok {
			break
		}
		p0 := d / dstPageSize
		p1 := (h + dstPageSize - 1) / dstPageSize
		for pg := p0; pg < p1; {
			if allocEnd := dstBlocksSpanEndAt(node.blocks, pg); allocEnd > pg {
				pg = allocEnd
				continue
			}
			pStart := pg * dstPageSize
			pEnd := min(pStart+dstPageSize, size)
			if !dstBytesAllZero(node.data[pStart:pEnd]) {
				node.blocks = dstBlocksAdd(node.blocks, pg, pg+1)
			}
			pg++
		}
		off = h
	}
}

func (node *dstFSNode) allocatedPagesLocked() int64 {
	if node.isSymlink() {
		if node.sb != nil && node.sb.isTmpfs && len(node.symlinkTarget) > dstTmpfsInlineSymlinkMax {
			return 1
		}
		return 0
	}
	if !node.isRegular() {
		return 0
	}
	node.syncMmapBlocksLocked()
	return dstBlocksCount(node.blocks)
}

// writeAllowed returns how many of the n bytes a write at off may store before
// EFBIG or the superblock's 4 KB block capacity (ENOSPC) binds. In-place
// overwrites of already-allocated 4 KB blocks consume zero free blocks; writes
// into sparse holes or past EOF charge 1 block per newly touched 4 KB page,
// clipping at the exact 4 KB block boundary when remaining free blocks run out
// mid-write. Caller holds dstFS.mu.
func (d *dstFile) writeAllowed(off, n int64) (int64, syscall.Errno) {
	// generic_write_checks first: a write starting at or past s_maxbytes is
	// EFBIG outright; one crossing it is clipped, and the caller's retry at
	// the boundary surfaces EFBIG — checked before the capacity clip, as
	// the vfs does, so EFBIG wins when both boundaries bind at one offset.
	if off >= dstSMaxBytes {
		return 0, syscall.EFBIG
	}
	refuse := syscall.EFBIG
	if room := dstSMaxBytes - off; n > room {
		n = room
	}
	sb := d.node.sb
	if n <= 0 || !sb.isCapped() {
		return n, refuse
	}
	d.node.syncMmapBlocksLocked()
	startPg := off / dstPageSize
	endPg := (off+n-1)/dstPageSize + 1
	need := dstBlocksUnallocatedIn(d.node.blocks, startPg, endPg)
	if need == 0 {
		return n, refuse
	}
	free := sb.freeBlocksLocked()
	if need <= free {
		return n, refuse
	}
	rem := free
	for pg := startPg; pg < endPg; {
		if allocEnd := dstBlocksSpanEndAt(d.node.blocks, pg); allocEnd > pg {
			pg = min(allocEnd, endPg)
			continue
		}
		nextAlloc := dstBlocksNextStartAfter(d.node.blocks, pg, endPg)
		holeLen := nextAlloc - pg
		if rem < holeLen {
			stopOff := (pg + rem) * dstPageSize
			if stopOff <= off {
				return 0, syscall.ENOSPC
			}
			return stopOff - off, syscall.ENOSPC
		}
		rem -= holeLen
		pg = nextAlloc
	}
	return n, refuse
}

func (d *dstFile) readForState(s *dstFileState, b []byte, afterDep bool) (n int, err error) {
	d.coarseStep(true, false, afterDep)
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	d.diskDelay()
	var kbuf []byte
	err = func() error {
		if err := d.enter(); err != nil {
			return err
		}
		defer d.leave()
		if len(b) == 0 {
			// Upstream poll.FD.Read returns (0, nil) for empty buffers before
			// the access-mode and EOF checks; mirror that order exactly.
			return nil
		}
		if d.opath || !d.rd {
			return syscall.EBADF
		}
		if d.node.isDir {
			return syscall.EISDIR
		}
		if d.node.isDevice() {
			// /dev/null: always empty — but the wrong-direction EBADF above
			// still wins, as on the host. No diskEIO: the device is not on the
			// disk.
			return io.EOF
		}
		if err := d.diskEIOOp(dstFSOpRead); err != nil {
			return err
		}
		if d.off >= int64(len(d.node.data)) {
			dstKernelRaceAcquire(unsafe.Pointer(&d.node.dataSync))
			return io.EOF
		}
		avail := min(int64(len(b)), int64(len(d.node.data))-d.off)
		kbuf = make([]byte, avail)
		copy(kbuf, d.node.data[d.off:d.off+avail])
		d.off += avail
		dstKernelRaceAcquire(unsafe.Pointer(&d.node.dataSync))
		return nil
	}()
	if len(kbuf) > 0 {
		n = copy(b, kbuf)
	}
	return n, err
}

func (d *dstFile) preadForState(s *dstFileState, b []byte, off int64, afterDep bool) (n int, err error) {
	d.coarseStep(false, false, afterDep)
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	d.diskDelay()
	var kbuf []byte
	err = func() error {
		if err := d.enter(); err != nil {
			return err
		}
		defer d.leave()
		// No empty-buffer early return (unlike read): pread is reached only from
		// File.ReadAt's `for len(b) > 0` loop, so b is never empty here.
		if d.opath || !d.rd {
			return syscall.EBADF
		}
		if d.node.isDir {
			return syscall.EISDIR
		}
		if d.node.isDevice() {
			// /dev/null: EOF at every offset (host-verified via ReadAt).
			return io.EOF
		}
		if err := d.diskEIOOp(dstFSOpPread); err != nil {
			return err
		}
		if off >= int64(len(d.node.data)) {
			dstKernelRaceAcquire(unsafe.Pointer(&d.node.dataSync))
			return io.EOF
		}
		avail := min(int64(len(b)), int64(len(d.node.data))-off)
		if avail > 0 {
			kbuf = make([]byte, avail)
			copy(kbuf, d.node.data[off:off+avail])
		}
		dstKernelRaceAcquire(unsafe.Pointer(&d.node.dataSync))
		return nil
	}()
	if len(kbuf) > 0 {
		n = copy(b, kbuf)
	}
	return n, err
}

// writePreflight checks immutable/monotonic handle gates before copying from
// the caller's slice, so closed/read-only/O_PATH handles and /dev/null never
// touch or allocate for b.
func (d *dstFile) writePreflight(n int) (done bool, written int, err error) {
	if err := d.enter(); err != nil {
		return true, 0, err
	}
	defer d.leave()
	if d.opath || !d.wr {
		return true, 0, syscall.EBADF
	}
	if d.node.isDevice() {
		// /dev/null: the write discards its bytes and reports the full
		// count. No disk coupling (EIO/ENOSPC/latency), no mtime movement,
		// no O_SYNC commit — the device stores nothing and is not on the
		// disk (all host-verified, including the unchanged mtime).
		return true, n, nil
	}
	return false, 0, nil
}

func (d *dstFile) writeForState(s *dstFileState, b []byte, combineShortErr, afterDep bool) (n int, err error) {
	d.coarseStep(true, !d.opath, afterDep)
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	d.diskDelay()
	if done, wn, preErr := d.writePreflight(len(b)); done {
		return wn, preErr
	}
	var kbuf []byte
	if len(b) > 0 {
		take := min(int64(len(b)), dstSMaxBytes)
		kbuf = make([]byte, take)
		copy(kbuf, b[:take])
	}
	if err := d.enter(); err != nil {
		return 0, err
	}
	defer d.leave()
	// The write position is a COPY of the handle offset, mirroring the
	// kernel: ksys_write hands vfs_write a copy of f_pos and stores it back
	// only for a non-negative return, so every error exit — EFBIG, EIO, a
	// fully-refused ENOSPC, a failed O_SYNC writeback — leaves d.off at its
	// exact pre-call value. For an O_APPEND handle that is wherever a prior
	// seek/read left it, NOT the end-of-file the append repositions the copy
	// to internally.
	pos := d.off
	if d.app {
		pos = int64(len(d.node.data))
	}
	if pos >= dstSMaxBytes && len(b) > 0 {
		// generic_write_checks precedes any device submission: at or past
		// the bound the answer is EFBIG even on a disk whose injected fault
		// would EIO a write that never gets submitted. The clip-binding
		// PARTIAL keeps EIO precedence — its bytes do submit.
		return 0, syscall.EFBIG
	}
	if err := d.diskEIOOp(dstFSOpWrite); err != nil {
		return 0, err
	}
	allowed, refuse := d.writeAllowed(pos, int64(len(b)))
	if allowed == 0 && len(b) > 0 {
		if refuse == syscall.ENOSPC {
			dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpWrite, 0, 0, int64(len(b)), 0, d.path)
		}
		return 0, refuse
	}
	n, werr := d.writeAtLocked(kbuf[:allowed], pos)
	if n > 0 {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&d.node.dataSync))
	}
	if werr != nil {
		return n, werr
	}
	if (d.osync || d.odsync) && n > 0 {
		if !d.node.isEphemeralSB() && d.disk.wbFail {
			// generic_write_sync fails under the writeback fault: the bytes
			// reached the page cache (the buffered write above succeeded and
			// its mutation stands) but the synchronous writeback got EIO,
			// which REPLACES the count — write(2) returns plain EIO, so the
			// caller's loop reports (0, EIO) with the data cached-but-not-
			// durable, exactly the kernel's shape. The failed write does NOT
			// advance the file offset either — d.off is stored only below,
			// on the non-negative outcomes, exactly as ksys_write stores
			// f_pos. The failed writeback drops the dirty pages (fsyncgate),
			// as in sync — file-wide, which is pessimistic relative to the
			// kernel's RANGED synchronous writeback but stays ⊆ real: the
			// background flusher is free to have attempted (and dropped)
			// every dirty page of the file during the fault window.
			d.node.markWritebackDroppedLocked()
			dstRecordCausalCaller(dstCausalFSEIO, dstFSOpWrite, 0, 0, 0, 0, d.path)
			dstRecordCausalCaller(dstCausalFSFsyncgateDrop, dstFSOpWrite, 0, 0, 0, 0, d.path)
			return 0, syscall.EIO
		}
		if d.osync {
			d.node.commitLocked()
		} else {
			d.node.commitDataLocked()
		}
	}
	// The non-negative outcomes — full success, and the partial fill whose
	// short count a real write(2) returns before the retry's ENOSPC — store
	// the advanced position back to the handle, as ksys_write does.
	d.off = pos + int64(n)
	if combineShortErr && n < len(b) {
		// The boundary bound mid-write: the remaining bytes fail with the
		// binding boundary's errno (ENOSPC for a filled disk, EFBIG at
		// s_maxbytes), reported together with the partial count in ONE call —
		// mirroring internal/poll.FD.Write's loop, which retries a short
		// kernel write and surfaces (n, err). Returning a bare short count
		// instead would let os.File.Write report io.ErrShortWrite, an error
		// identity a real regular-file write cannot produce, so the SUT's
		// errors.Is recovery would miss exactly the faulted write. Raw
		// syscall.Write (combineShortErr == false) models a single write(2),
		// returning (n, nil) without surfacing or logging ENOSPC unless a
		// follow-up call hits allowed == 0.
		if refuse == syscall.ENOSPC {
			dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpWrite, 0, int64(n), int64(len(b)), 0, d.path)
		}
		return n, refuse
	}
	return n, nil
}

func (d *dstFile) pwriteForState(s *dstFileState, b []byte, off int64, afterDep bool) (n int, err error) {
	d.coarseStep(false, !d.opath, afterDep)
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	d.diskDelay()
	if done, wn, preErr := d.writePreflight(len(b)); done {
		return wn, preErr
	}
	var kbuf []byte
	if len(b) > 0 {
		take := min(int64(len(b)), dstSMaxBytes)
		kbuf = make([]byte, take)
		copy(kbuf, b[:take])
	}
	if err := d.enter(); err != nil {
		return 0, err
	}
	defer d.leave()
	if d.app {
		// Linux pwrite(2), BUGS section: on a file opened O_APPEND, pwrite
		// APPENDS to the end of the file regardless of the offset.
		// os.File.WriteAt refuses append handles at the os layer
		// (ErrWriteAtInAppendMode), so only the raw syscall.Pwrite surface
		// reaches here with one — and it must get the kernel's shape.
		off = int64(len(d.node.data))
	}
	if off >= dstSMaxBytes && len(b) > 0 {
		// As in write: generic_write_checks' EFBIG precedes any submission,
		// so it beats an injected device EIO for the outright case.
		return 0, syscall.EFBIG
	}
	if err := d.diskEIOOp(dstFSOpPwrite); err != nil {
		return 0, err
	}
	// pwrite models a SINGLE pwrite(2): os.File.WriteAt loops over it and adds the
	// count only after the error check, so a partial fill must return (n, nil) here
	// and let the loop surface ENOSPC on the next zero-byte call — returning a
	// combined (n, ENOSPC) would make WriteAt discard the n. (The single-call Write
	// path, by contrast, needs the combined return — see write.)
	allowed, refuse := d.writeAllowed(off, int64(len(b)))
	if allowed == 0 && len(b) > 0 {
		if refuse == syscall.ENOSPC {
			dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpPwrite, 0, 0, int64(len(b)), 0, d.path)
		}
		return 0, refuse
	}
	n, werr := d.writeAtLocked(kbuf[:allowed], off)
	if n > 0 {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&d.node.dataSync))
	}
	if werr != nil {
		return n, werr
	}
	if (d.osync || d.odsync) && n > 0 {
		if !d.node.isEphemeralSB() && d.disk.wbFail {
			// generic_write_sync fails under the writeback fault, replacing
			// the count: pwrite(2) returns plain EIO with the bytes cached
			// but not durable, and the failed writeback drops the dirty
			// pages (fsyncgate) — as in write.
			d.node.markWritebackDroppedLocked()
			dstRecordCausalCaller(dstCausalFSEIO, dstFSOpPwrite, 0, 0, 0, 0, d.path)
			dstRecordCausalCaller(dstCausalFSFsyncgateDrop, dstFSOpPwrite, 0, 0, 0, 0, d.path)
			return 0, syscall.EIO
		}
		if d.osync {
			d.node.commitLocked()
		} else {
			d.node.commitDataLocked()
		}
	}
	return n, nil
}

// writeAtLocked extends-with-zeros as needed and copies b at off. Caller
// holds both locks. Mutates current content only (never the durable image).
// writeAtLocked's caller checked the offset is non-negative; the far bound is
// checked here: an offset so large the write's end overflows int64 is EFBIG on
// real Linux (the file size limit), where the overflowed arithmetic would have
// skipped the growth and indexed past the slice instead.
func (d *dstFile) writeAtLocked(b []byte, off int64) (int, error) {
	node := d.node
	if len(b) == 0 {
		// A write whose effective slice is empty — a zero-length write, or
		// one fully refused by the ENOSPC cap — has no effect at all: POSIX
		// gives a zero-length write(2) no side effects (no growth to the
		// offset, no mtime), and the refusal path must not grow the file it
		// just refused to write (zero-filling to the seek offset would also
		// count against the disk budget with no path to recover it —
		// the fault model's capacity invariant broken by its own refusal).
		return 0, nil
	}
	const maxInt64 = 1<<63 - 1
	if off > maxInt64-int64(len(b)) {
		return 0, syscall.EFBIG
	}
	if need := off + int64(len(b)); need > int64(len(node.data)) {
		dstNodeSetSizeLocked(node, need)
	}
	// A backed node's data IS the page cache, so the copy is the whole of the
	// write: every mapping of this file already sees it.
	n := copy(node.data[off:], b)
	startPg := off / dstPageSize
	endPg := (off+int64(n)-1)/dstPageSize + 1
	node.blocks = dstBlocksAdd(node.blocks, startPg, endPg)
	node.dstMarkRedirtiedLocked(off, int64(n))
	node.modTime = time.Now()
	return n, nil
}

func (d *dstFile) seekForState(s *dstFileState, offset int64, whence int, afterDep bool) (int64, error) {
	if whence == io.SeekEnd && !d.opath {
		// SEEK_END reads the shared file size (or directory entry count) —
		// the seek form whose result a peer's concurrent append/truncate/create
		// determines, while all seeks mutate this handle's cursor.
		d.coarseStep(true, false, afterDep)
	} else {
		d.coarseHandleStep(true, afterDep)
	}
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	if err := d.enter(); err != nil {
		return 0, err
	}
	defer d.leave()
	if d.opath {
		return 0, syscall.EBADF
	}
	if whence == io.SeekEnd && d.node.isDir {
		dstCoarseRecord(dstCoarseNamespaceID(), false)
	}
	if d.node.isDevice() {
		// /dev/null: lseek succeeds and the position is pinned at 0 — every
		// whence, every offset, including negative ones that would be EINVAL
		// on a regular file (host-verified: null_lseek returns 0
		// unconditionally, and the file position never moves).
		return 0, nil
	}
	var base int64
	switch whence {
	case io.SeekStart:
		base = 0
	case io.SeekCurrent:
		if d.node.isDir {
			base = int64(d.dirpos) // the telldir idiom: lseek(fd, 0, SEEK_CUR) reads the cookie
		} else {
			base = d.off
		}
	case io.SeekEnd:
		if d.node.isDir {
			base = int64(len(d.node.entries)) // the cookie space's end: the entry count
		} else {
			base = int64(len(d.node.data))
		}
	default:
		return 0, syscall.EINVAL
	}
	pos := base + offset
	if pos < 0 {
		return 0, syscall.EINVAL
	}
	if d.node.isDir {
		// lseek on a directory fd is permitted at any offset, as Linux
		// permits: the offset is an opaque readdir cookie — here the
		// sorted-name index, the deterministic listing order the spec
		// promises — and getdents resumes there (readDirLocked clamps a
		// past-end position). Rewinding to 0 restarts the listing, the
		// rewinddir shape. The stored cursor clamps to the int range so a
		// 32-bit host cannot wrap it negative; the clamp is invisible (any
		// cookie past the entry count lists nothing).
		cookie := pos
		if maxInt := int64(^uint(0) >> 1); cookie > maxInt {
			cookie = maxInt
		}
		d.dirpos = int(cookie)
		return pos, nil
	}
	d.off = pos
	return pos, nil
}

// sortedEntryNames returns the directory's entry names sorted ascending.
// Caller holds both locks. Sorted order is the deterministic listing order
// the spec promises (and matches os.ReadDir's documented sorting).
func (d *dstFile) sortedEntryNamesLocked() []string {
	return dstSortedEntryNamesMapLocked(d.node.entries)
}

// readdirForState implements the File.Readdir/ReadDir/Readdirnames funnel for
// a simulated directory handle: sorted names with a stable cursor for chunked
// (n > 0) reads; io.EOF at exhaustion for chunked mode, as the host funnel.
func (d *dstFile) readdirForState(s *dstFileState, n int, mode readdirMode, inRoot bool) (names []string, dirents []DirEntry, infos []FileInfo, err error) {
	d.coarseOp(true, false)
	if dstFSActive() && !d.opath {
		dstCoarseRecord(dstCoarseNamespaceID(), false)
	}
	if err := s.closedErr(); err != nil {
		return nil, nil, nil, err
	}
	d.diskDelay()
	if e := d.enter(); e != nil {
		return nil, nil, nil, e
	}
	defer d.leave()
	if d.opath {
		return nil, nil, nil, syscall.EBADF
	}
	if !d.node.isDir {
		return nil, nil, nil, syscall.ENOTDIR
	}
	if d.node.unlinked {
		// Linux's iterate_dir refuses a dead directory (IS_DEADDIR):
		// getdents on an rmdir'd directory is ENOENT (host-probed on
		// tmpfs and ext alike), never an empty listing.
		return nil, nil, nil, syscall.ENOENT
	}
	all := d.sortedEntryNamesLocked()
	if d.dirpos > len(all) {
		d.dirpos = len(all)
	}
	rest := all[d.dirpos:]
	if n > 0 {
		if len(rest) == 0 {
			return nil, nil, nil, io.EOF
		}
		if len(rest) > n {
			rest = rest[:n]
		}
	}
	if mode == readdirName {
		d.dirpos += len(rest)
		names = make([]string, len(rest))
		copy(names, rest)
		return names, nil, nil, nil
	}
	pathName := d.path
	if s != nil {
		pathName = s.name
	}
	if mode == readdirDirEntry && !inRoot {
		d.dirpos += len(rest)
		dirents = make([]DirEntry, 0, len(rest))
		for _, name := range rest {
			node := d.node.entries[name]
			dstCoarseNodeRecord(node, false)
			dirents = append(dirents, &unixDirent{
				parent: pathName,
				name:   name,
				typ:    node.mode.Type(),
			})
		}
		return nil, dirents, nil, nil
	}
	// (*File).Readdir (readdirFileInfo) and rooted (*File).ReadDir
	// (readdirDirEntry && inRoot) eagerly call f.lstatat(name) on each
	// yielded entry, requiring directory search permission (MAY_EXEC, 0o100)
	// and crossing any child mount stacked at name.
	if mode == readdirDirEntry {
		dirents = make([]DirEntry, 0, len(rest))
	} else {
		infos = make([]FileInfo, 0, len(rest))
	}
	for _, name := range rest {
		d.dirpos++
		if errno := d.node.checkPermLocked(dstPermExec); errno != 0 {
			return nil, dirents, infos, &PathError{Op: "fstatat", Path: pathName + "/" + name, Err: errno}
		}
		node := d.node.entries[name]
		if mounted := d.mnt.topChildAtLocked(d.dentry, name); mounted != nil {
			if mounted.sb.isProc {
				mounted.touchLookupLocked(false)
				return nil, dirents, infos, &PathError{Op: "fstatat", Path: pathName + "/" + name, Err: dstErrUnsupportedFS}
			}
			if errno := mounted.checkConnectedLocked(false); errno != 0 {
				return nil, dirents, infos, &PathError{Op: "fstatat", Path: pathName + "/" + name, Err: errno}
			}
			mounted.touchLookupLocked(false)
			node = mounted.root.node
		}
		dstCoarseNodeRecord(node, false)
		fi := dstFileInfoForNode(name, node)
		if mode == readdirDirEntry {
			dirents = append(dirents, fs.FileInfoToDirEntry(fi))
		} else {
			infos = append(infos, fi)
		}
	}
	return nil, dirents, infos, nil
}

// chdirForState implements File.Chdir and fchdir for a simulated directory handle.
func (d *dstFile) chdirForState(s *dstFileState, afterDep bool) error {
	d.coarseHandleStep(false, afterDep)
	if dstFSActive() {
		dstCoarseRecord(dstCoarseCwdID(), true)
	}
	if err := s.closedErr(); err != nil {
		return err
	}
	if e := d.enter(); e != nil {
		return e
	}
	defer d.leave()
	if d.disk != dstFSDiskHere() {
		return syscall.EBADF
	}
	if !d.node.isDir {
		return syscall.ENOTDIR
	}
	if errno := d.node.checkPermLocked(dstPermExec); errno != 0 {
		return errno
	}
	dstFSSetCwdHere(dstPath{mnt: d.mnt, dentry: d.dentry})
	return nil
}

func (d *dstFile) truncateForState(s *dstFileState, size int64) error {
	d.coarseOp(false, !d.opath)
	if err := s.closedErr(); err != nil {
		return err
	}
	d.diskDelay()
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()
	if size < 0 {
		return syscall.EINVAL
	}
	if d.opath {
		return syscall.EBADF
	}
	if !d.wr {
		return syscall.EINVAL
	}
	if d.node.isDevice() {
		// ftruncate on a character device is EINVAL (host-verified).
		return syscall.EINVAL
	}
	return d.node.truncateLocked(size)
}

// fallocate backs fallocate(2) mode 0 — preallocation, the WAL warmed-segment
// idiom (allocate the file's full span up front, write into place, fdatasync).
// Mode 0 preallocates every unallocated 4 KB page in [off, off+len), growing
// the file with zeros if off+len exceeds EOF, and checks unallocated 4 KB pages
// against the disk capacity all-or-nothing first (a real fallocate's reason to
// exist is failing ENOSPC up front rather than mid-write; it allocates nothing
// when it refuses). Already-allocated pages in [off, off+len) consume zero
// additional blocks, while sparse holes inside EOF charge 1 block per hole page
// and persist in st_blocks across sync and crash restore. The growth and block
// allocation are durable only after a sync, and the crash tear's
// intermediate-size draws apply to growth. Gate order is vfs_fallocate's
// (fs/open.c, host-probed): arguments (EINVAL); then modes OUTSIDE
// FALLOC_FL_SUPPORTED_MASK (EOPNOTSUPP — the vfs's own pre-access gate);
// then write access (EBADF — which also covers directories, never
// writable) and file type (a device answers ENODEV); then IN-mask modes
// this filesystem does not implement (EOPNOTSUPP — the capability gate,
// which on a real kernel sits with the fs op, AFTER access: a read-only fd
// with KEEP_SIZE is EBADF, not EOPNOTSUPP); then the span check (EFBIG).
// Only mode 0 is modeled.
//
// dstFallocSupportedMask is FALLOC_FL_SUPPORTED_MASK: KEEP_SIZE |
// PUNCH_HOLE | COLLAPSE_RANGE | ZERO_RANGE | INSERT_RANGE | UNSHARE_RANGE.
// Bits outside it are refused before the access checks, as the vfs does.
const dstFallocSupportedMask = 0x7B

func (d *dstFile) fallocateOp(mode int, off, length int64, afterDep bool) error {
	d.coarseStep(false, !d.opath, afterDep)
	d.diskDelay()
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()
	if d.opath {
		return syscall.EBADF
	}
	if off < 0 || length <= 0 {
		return syscall.EINVAL
	}
	if mode&^dstFallocSupportedMask != 0 {
		return syscall.EOPNOTSUPP
	}
	if !d.wr {
		return syscall.EBADF
	}
	if d.node.isDevice() {
		return syscall.ENODEV
	}
	if mode != 0 {
		return syscall.EOPNOTSUPP
	}
	newSize := off + length
	if newSize < 0 {
		// off and length are both non-negative here, so a negative sum is
		// int64 overflow: the span passes the filesystem's maximum file size.
		return syscall.EFBIG
	}
	if newSize > dstSMaxBytes {
		// vfs_fallocate checks offset+len against s_maxbytes before the
		// filesystem op — so EFBIG wins over ENOSPC when both bind.
		return syscall.EFBIG
	}
	if err := d.diskEIOOp(dstFSOpFallocate); err != nil {
		return err
	}
	d.node.syncMmapBlocksLocked()
	startPg := off / dstPageSize
	endPg := (newSize-1)/dstPageSize + 1
	need := dstBlocksUnallocatedIn(d.node.blocks, startPg, endPg)
	if sb := d.node.sb; sb.isCapped() && need > sb.freeBlocksLocked() {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpFallocate, 0, 0, length, 0, d.path)
		return syscall.ENOSPC // refused whole: a failed fallocate allocates nothing
	}
	if newSize > int64(len(d.node.data)) {
		if err := d.node.truncateLocked(newSize); err != nil {
			return err
		}
	}
	d.node.blocks = dstBlocksAdd(d.node.blocks, startPg, endPg)
	return nil
}

// sync commits the durable image (the durability contract's commit points):
// for a file, the current content and metadata; for a directory, the current
// entry set (entry durability is the parent directory's property — POSIX's
// fsync-the-file-then-fsync-the-directory model). Mutations never touch the
// durable image; on the mutation paths this is its only writer (plus
// O_SYNC's per-write commit, which routes through the same helper). The one
// other writer is the host-crash restore, which re-bases the durable image
// to the platter's post-crash state (dstRestoreNodeLocked).
func (d *dstFile) syncForState(s *dstFileState, afterDep bool) error {
	d.coarseStep(false, !d.opath, afterDep)
	if err := s.closedErr(); err != nil {
		return err
	}
	d.diskDelay()
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()
	if d.opath {
		return syscall.EBADF
	}
	if d.node.isDevice() {
		// fsync on a character device is EINVAL — devtmpfs supplies no fsync
		// op (host-verified). Nothing to commit: the device has no durable
		// image.
		return syscall.EINVAL
	}
	if err := d.syncEIOOp(dstFSOpFsync); err != nil {
		if !d.node.isDir {
			// fsyncgate: the failed writeback marks the file's dirty pages
			// clean without persisting them (see dstFSNode.wbDropped).
			// Directory entry writeback keeps the full-commit model — a
			// recorded bound: the drop is modeled for file DATA pages.
			d.node.markWritebackDroppedLocked()
			dstRecordCausalCaller(dstCausalFSFsyncgateDrop, dstFSOpFsync, 0, 0, 0, 0, d.path)
		}
		return err
	}
	d.node.commitLocked()
	return nil
}

func (d *dstFile) datasyncOp(afterDep bool) error {
	d.coarseStep(false, !d.opath, afterDep)
	d.diskDelay()
	if err := d.enter(); err != nil {
		return err
	}
	defer d.leave()
	if d.opath {
		return syscall.EBADF
	}
	if d.node.isDir {
		// fdatasync on a directory commits entry durability exactly as
		// directory fsync does (host-verified: Linux fdatasync succeeds on a
		// directory fd — the create/rename-then-fdatasync-the-directory
		// durability idiom is production-legal). Directory entry writeback
		// keeps the full-commit model on EIO, as in sync.
		if err := d.syncEIOOp(dstFSOpFdatasync); err != nil {
			return err
		}
		d.node.commitLocked()
		return nil
	}
	if d.node.isDevice() {
		// fdatasync on a character device is EINVAL, as in sync
		// (host-verified).
		return syscall.EINVAL
	}
	if err := d.syncEIOOp(dstFSOpFdatasync); err != nil {
		// fsyncgate, as in sync.
		d.node.markWritebackDroppedLocked()
		dstRecordCausalCaller(dstCausalFSFsyncgateDrop, dstFSOpFdatasync, 0, 0, 0, 0, d.path)
		return err
	}
	d.node.commitDataLocked()
	return nil
}

// commitLocked advances the node's durable image to its current state.
// Caller holds dstFS.mu.
func (node *dstFSNode) commitLocked() {
	if node.isDir {
		old := node.syncedEntries
		if node.unlinked && node.durableRefs == 0 {
			node.syncedEntries = nil
		} else {
			next := make(map[string]*dstFSNode, len(node.entries))
			for name, child := range node.entries {
				next[name] = child
				dstNodeAddDurableRefLocked(child)
			}
			node.syncedEntries = next
		}
		for _, child := range old {
			dstNodeDropDurableRefLocked(child)
		}
	} else {
		node.commitDataLocked()
	}
	node.syncedUid = node.uid
	node.syncedGid = node.gid
	node.syncedMode = node.mode
	node.syncedModTime = node.modTime
	node.syncedXattrs = dstCloneXattrs(node.xattrs)
}

// scanDataPagesLocked scans non-hole 4 KB pages of node.data via SEEK_DATA,
// skipping pages where skip != nil && skip(pg), and constructs a sparse COW
// page map reusing unchanged pages from node.synced.pages. Caller holds
// dstFS.mu and has synced mmap blocks.
func (node *dstFSNode) scanDataPagesLocked(skip func(int64) bool) map[int64]dstDurablePage {
	size := int64(len(node.data))
	if node.pc == nil || size == 0 {
		return nil
	}
	old := node.synced
	var pages map[int64]dstDurablePage
	for off := int64(0); off < size; {
		d, h, ok := dstPageCacheNextData(node.pc.fd, off, size)
		if !ok {
			break
		}
		p0 := d / dstPageSize
		p1 := (h + dstPageSize - 1) / dstPageSize
		for pg := p0; pg < p1; pg++ {
			if skip != nil && skip(pg) {
				continue
			}
			pStart := pg * dstPageSize
			pEnd := min(pStart+dstPageSize, size)
			p := dstDurablePageFromSlice(old.pages[pg], node.data[pStart:pEnd])
			if p == nil {
				continue
			}
			if pages == nil {
				pages = make(map[int64]dstDurablePage)
			}
			pages[pg] = p
		}
		off = h
	}
	return pages
}

func (node *dstFSNode) snapshotDataLocked() dstDurableImage {
	if node.pc == nil {
		return dstDurableImage{}
	}
	node.syncMmapBlocksLocked()
	size := int64(len(node.data))
	if size == 0 {
		return dstDurableImage{}
	}
	pages := node.scanDataPagesLocked(nil)
	maxPages := (size + dstPageSize - 1) / dstPageSize
	return dstDurableImage{
		size:   size,
		pages:  pages,
		blocks: dstBlocksTruncate(slices.Clone(node.blocks), maxPages),
	}
}

func (node *dstFSNode) isPageDroppedLocked(pg int64) bool {
	if pg >= node.wbDroppedPages {
		return false
	}
	if _, redirtied := node.wbRedirtied[pg]; redirtied {
		return false
	}
	if node.wbHasSnap && node.everMappedWrite.Load() {
		pStart := pg * dstPageSize
		if pStart >= int64(len(node.data)) {
			return false
		}
		n := int(min(int64(dstPageSize), int64(len(node.data))-pStart))
		cur := node.data[pStart : pStart+int64(n)]
		oldValid := int(max(0, min(int64(n), node.wbSnap.size-pStart)))
		snapPg := node.wbSnap.pages[pg]
		var unchanged bool
		if snapPg == nil {
			unchanged = dstBytesAllZero(cur)
		} else {
			unchanged = slices.Equal(cur[:oldValid], snapPg[:oldValid]) && dstBytesAllZero(cur[oldValid:])
		}
		if !unchanged {
			node.dstMarkPageRedirtiedLocked(pg)
			return false
		}
	}
	return true
}

func (node *dstFSNode) commitDataLocked() {
	if node.pc == nil {
		return
	}
	node.syncMmapBlocksLocked()
	old := node.synced
	size := int64(len(node.data))
	pages := node.scanDataPagesLocked(node.isPageDroppedLocked)
	if node.wbDroppedPages > 0 {
		for pg, oldPg := range old.pages {
			if pg*dstPageSize >= size || !node.isPageDroppedLocked(pg) {
				continue
			}
			limit := int(min(int64(dstPageSize), size-pg*dstPageSize))
			if clipped := dstDurablePageClipped(oldPg, limit); clipped != nil {
				if pages == nil {
					pages = make(map[int64]dstDurablePage)
				}
				pages[pg] = clipped
			}
		}
	}
	var blocks []dstBlockSpan
	maxPages := (size + dstPageSize - 1) / dstPageSize
	if node.wbDroppedPages == 0 {
		blocks = dstBlocksTruncate(slices.Clone(node.blocks), maxPages)
	} else {
		// Merge non-dropped current block spans with dropped durable block spans.
		for _, s := range node.blocks {
			for pg := s.start; pg < min(s.end, maxPages); {
				if !node.isPageDroppedLocked(pg) {
					end := pg + 1
					for end < min(s.end, maxPages) && !node.isPageDroppedLocked(end) {
						end++
					}
					blocks = dstBlocksAdd(blocks, pg, end)
					pg = end
				} else {
					pg++
				}
			}
		}
		for _, s := range old.blocks {
			for pg := s.start; pg < min(s.end, maxPages); pg++ {
				if node.isPageDroppedLocked(pg) {
					blocks = dstBlocksAdd(blocks, pg, pg+1)
				}
			}
		}
	}
	node.synced = dstDurableImage{
		size:   size,
		pages:  pages,
		blocks: blocks,
	}
	node.clearRotWrittenBackLocked(old)
}

// clearRotWrittenBackLocked drops the rot masks writeback just healed: a sync
// that changed a page's committed bytes rewrote that page's sectors, so rot
// under them is gone (dstFSNode.rot — the diff against the pre-commit image is
// the dirty proxy; fsyncgate-dropped pages kept their old bytes above, so
// their rot survives by the same comparison). Masks past the new image fall
// off the platter's readable surface (a shrink freed the i_size range) and are
// dropped with it. Caller holds dstFS.mu; old is the pre-commit durable image.
func (node *dstFSNode) clearRotWrittenBackLocked(old dstDurableImage) {
	if node.rot == nil {
		return
	}
	size := node.synced.size
	for off := range node.rot {
		if off >= size {
			delete(node.rot, off)
			continue
		}
		pg := off / dstPageSize
		pStart := pg * dstPageSize
		n := int(min(int64(dstPageSize), size-pStart))
		oldValid := int(max(0, min(int64(n), old.size-pStart)))
		if !dstDurablePageEqualAt(node.synced.pages[pg], n, old.pages[pg], oldValid, n) {
			delete(node.rot, off)
		}
	}
	if len(node.rot) == 0 {
		node.rot = nil
	}
}

func (node *dstFSNode) clearWritebackDroppedLocked() {
	node.wbDroppedPages = 0
	node.wbRedirtied = nil
	node.wbSnap = dstDurableImage{}
	node.wbHasSnap = false
}

func (node *dstFSNode) ensureWritebackSnapLocked() {
	if node.wbDroppedPages > 0 && !node.wbHasSnap {
		node.wbSnap = node.snapshotDataLocked()
		node.wbHasSnap = true
	}
}

// markWritebackDroppedLocked records the fsyncgate mark: every page in
// [0, ceil(len(data)/4096)) is dropped until a write or MAP_SHARED store
// redirties it. Caller holds dstFS.mu.
func (node *dstFSNode) markWritebackDroppedLocked() {
	node.syncMmapBlocksLocked()
	node.wbDroppedPages = (int64(len(node.data)) + dstPageSize - 1) / dstPageSize
	clear(node.wbRedirtied)
	if node.wbDroppedPages > 0 && node.everMappedWrite.Load() {
		node.wbSnap = node.snapshotDataLocked()
		node.wbHasSnap = true
	} else {
		node.wbSnap = dstDurableImage{}
		node.wbHasSnap = false
	}
}

func (node *dstFSNode) dstMarkPageRedirtiedLocked(pg int64) {
	if pg < 0 || pg >= node.wbDroppedPages {
		return
	}
	if node.wbRedirtied == nil {
		node.wbRedirtied = make(map[int64]struct{})
	}
	node.wbRedirtied[pg] = struct{}{}
	if int64(len(node.wbRedirtied)) == node.wbDroppedPages {
		node.clearWritebackDroppedLocked()
	}
}

// dstMarkRedirtiedLocked removes the pages [off, off+n) touch from the
// dropped set: a write event redirties them, so the next successful sync
// writes them back. Caller holds dstFS.mu.
func (node *dstFSNode) dstMarkRedirtiedLocked(off, n int64) {
	if node.wbDroppedPages == 0 || n <= 0 {
		return
	}
	p0 := off / dstPageSize
	p1 := min((off+n-1)/dstPageSize, node.wbDroppedPages-1)
	if p0 > p1 {
		return
	}
	for pg := p0; pg <= p1; pg++ {
		node.dstMarkPageRedirtiedLocked(pg)
		if node.wbDroppedPages == 0 {
			return
		}
	}
}

func dstFileInfoValForNode(name string, node *dstFSNode) dstFileInfo {
	var host uint32
	if node.disk != nil {
		host = node.disk.host
	}
	devMinor := host + 1
	if node.sb != nil && node.sb.devMinor != 0 {
		devMinor = node.sb.devMinor
	}
	size := int64(len(node.data))
	if node.isSymlink() {
		size = int64(len(node.symlinkTarget))
	}
	return dstFileInfo{
		name:     name,
		size:     size,
		mode:     node.mode,
		modTime:  node.modTime,
		isDir:    node.isDir,
		ident:    node,
		host:     host,
		devMinor: devMinor,
		hasTree:  true,
		ino:      node.ino,
		nlink:    node.nlink,
		blocks:   node.allocatedPagesLocked() * (dstPageSize / 512),
		uid:      node.uid,
		gid:      node.gid,
	}
}

func dstFileInfoForNode(name string, node *dstFSNode) *dstFileInfo {
	fi := dstFileInfoValForNode(name, node)
	return &fi
}

func (d *dstFile) statValForState(s *dstFileState, afterDep bool) (dstFileInfo, error) {
	// fstat reads shared node state (size, mtime, mode) a peer's write/chmod
	// moves — a coarse read-conflict on the node (no disk delay: fstat stays
	// an in-core read; the announce is a dependency record, not a device op).
	d.coarseStep(false, false, afterDep)
	if err := s.closedErr(); err != nil {
		return dstFileInfo{}, err
	}
	if err := d.enter(); err != nil {
		return dstFileInfo{}, err
	}
	defer d.leave()
	dstCoarseNodeRecord(d.node, false)
	var baseName string
	if s != nil {
		baseName = filepathlite.Base(s.name)
	}
	return dstFileInfoValForNode(baseName, d.node), nil
}

// setDeadline implements the deadline half of the backend seam for tree
// files: the host's regular files and directories are not pollable, so
// SetDeadline fails with the (unwrapped) ErrNoDeadline shape there, and the
// simulated tree mirrors that — including the host's precedence, where a
// closed handle reports the (also unwrapped) closed shape first. Pipes are
// the pollable case — see dst_pipe.go.
func (d *dstFile) setDeadlineForState(s *dstFileState, _, _ bool, _ time.Time) error {
	d.coarseHandleOnly(false)
	if err := s.closedErr(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || !dstFSActive() || d.epoch != dstFSEpoch() {
		if d.closed && dstFSActive() && d.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&d.closeSync))
		}
		return poll.ErrFileClosing
	}
	return poll.ErrNoDeadline
}

// closeFile closes the handle. Callers emit dstPreCloseDep first and hold an
// active kernel section across multi-table close cleanup.
func (d *dstFile) closeFile() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		if dstFSActive() && d.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&d.closeSync))
		}
		return poll.ErrFileClosing
	}
	d.closed = true
	if dstFSActive() && d.epoch == dstFSEpoch() {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&d.closeSync))
	}
	return nil
}

func (d *dstFile) openSeqVal() uint64 { return d.openSeq }

func (d *dstFile) coarseLockDep(writeLockTable bool) {
	if !dstFSActive() {
		return
	}
	d.mu.Lock()
	peekNode := d.node
	peekLive := !d.closed && d.epoch == dstFSEpoch()
	d.mu.Unlock()
	dstCoarseRecord(uintptr(unsafe.Pointer(d)), false)
	if peekLive && peekNode != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(peekNode)), writeLockTable)
	}
}

func (d *dstFile) coarseLockWakeDep(writeLockTable bool) {
	if !dstFSActive() {
		return
	}
	dstCoarseDep(uintptr(unsafe.Pointer(d)), false)
	if d.node != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(d.node)), writeLockTable)
	}
}

func (d *dstFile) enterLock() (flock *dstFlockState, ofd *dstOFDState, canRead, canWrite bool, seekCur, seekEnd int64, err error) {
	if err := d.enter(); err != nil {
		return nil, nil, false, false, 0, 0, err
	}
	node := d.node
	if node == nil {
		d.leave()
		return nil, nil, false, false, 0, 0, syscall.EBADF
	}
	cur := d.off
	if node.isDir {
		cur = int64(d.dirpos)
	}
	return &node.flock, &node.ofd, d.rd, d.wr, cur, int64(len(node.data)), nil
}

func (d *dstFile) leaveLock() { d.leave() }

func (d *dstFile) enterClosedLock() (flock *dstFlockState, ofd *dstOFDState, errno syscall.Errno) {
	dstFS.mu.Lock()
	if d.mntReleased || d.node == nil {
		dstFS.mu.Unlock()
		return nil, nil, syscall.EBADF
	}
	if cerr := d.mnt.checkConnectedLocked(false); cerr != 0 {
		dstFS.mu.Unlock()
		return nil, nil, cerr
	}
	return &d.node.flock, &d.node.ofd, 0
}

func (d *dstFile) storePendingLocksLocked(setFlock, hasFlock, setOFD, hasOFD bool) {
	dstMMapRegistry.mu.Lock()
	dstStorePendingLocksLocked(d, d.node, setFlock, hasFlock, setOFD, hasOFD)
	dstMMapRegistry.mu.Unlock()
}

// pinOpenLocked pins d across an in-flight blocking lock wait. Callers hold
// both d.mu and dstFS.mu via enter().
func (d *dstFile) pinOpenLocked(proc uint32) {
	d.refs++
	if d.procRefs == nil {
		d.procRefs = make(map[uint32]int)
	}
	if d.procRefs[proc] == 0 {
		if dstFS.procPins == nil {
			dstFS.procPins = make(map[uint32][]dstLockableDesc)
		}
		dstFS.procPins[proc] = append(dstFS.procPins[proc], d)
	}
	d.procRefs[proc]++
}

func (d *dstFile) releaseProcPin(proc uint32) {
	d.mu.Lock()
	dstFS.mu.Lock()
	n := d.procRefs[proc]
	if n <= 0 {
		dstFS.mu.Unlock()
		d.mu.Unlock()
		return
	}
	delete(d.procRefs, proc)
	if len(d.procRefs) == 0 {
		d.procRefs = nil
	}
	d.refs -= n
	if d.refs < 0 {
		d.refs = 0
	}
	if !d.closed || d.mntReleased || d.refs > 0 {
		dstFS.mu.Unlock()
		d.mu.Unlock()
		return
	}
	d.finishReleaseLocked()
	dstUnregisterOpenFile(d)
}

func (d *dstFile) unpinOpen(proc uint32) {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	d.mu.Lock()
	dstFS.mu.Lock()
	if d.procRefs[proc] > 0 {
		d.procRefs[proc]--
		if d.procRefs[proc] == 0 {
			delete(d.procRefs, proc)
			if len(d.procRefs) == 0 {
				d.procRefs = nil
			}
			dstRemoveProcPinLocked(proc, d)
		}
		d.refs--
	}
	if !d.closed || d.mntReleased || d.refs > 0 {
		dstFS.mu.Unlock()
		d.mu.Unlock()
		return
	}
	d.finishReleaseLocked()
	dstUnregisterOpenFile(d)
}

func (d *dstFile) releaseResources(force bool) bool {
	d.mu.Lock()
	dstFS.mu.Lock()
	if (!d.closed && !force) || d.mntReleased || (!force && d.refs > 0) {
		dstFS.mu.Unlock()
		d.mu.Unlock()
		return false
	}
	d.finishReleaseLocked()
	return true
}

// finishReleaseLocked drops d's open-description mount, inode, and non-mapped
// advisory-lock references, consuming both d.mu and dstFS.mu in canonical
// lock order (d.mu -> dstFS.mu -> dstMMapRegistry.mu).
func (d *dstFile) finishReleaseLocked() {
	d.mntReleased = true
	for proc := range d.procRefs {
		dstRemoveProcPinLocked(proc, d)
	}
	d.procRefs = nil
	d.refs = 0
	node := d.node
	mnt := d.mnt
	mntWriter := d.mntWriter
	epoch := d.epoch
	d.node = nil
	d.dentry = nil
	d.mnt = nil
	d.mntWriter = false
	d.mu.Unlock()

	if dstFS.disks != nil && epoch == dstFSEpoch() {
		hasFlock := node != nil && node.flock.hasOwner(d)
		hasOFD := node != nil && node.ofd.hasOwner(d)
		dstMMapRegistry.mu.Lock()
		var liveMaps int
		if dstMMapRegistry.maps != nil && dstMMapRegistry.epoch == dstFSEpoch() {
			liveMaps = dstMMapLiveThroughLocked(d)
		}
		var pending *dstFlockPending
		if liveMaps > 0 {
			if hasFlock || hasOFD {
				dstStorePendingLocksLocked(d, node, hasFlock, hasFlock, hasOFD, hasOFD)
			}
			dstMMapRegistry.mu.Unlock()
		} else {
			pending = d.flockPending.Swap(nil)
			dstMMapRegistry.mu.Unlock()
			dstFlockReleasePendingLocked(pending)
			if hasFlock || hasOFD {
				dstCoarseRecord(uintptr(unsafe.Pointer(node)), true)
				if hasFlock {
					node.flock.unlock(d)
				}
				if hasOFD {
					node.ofd.unlockOwner(d)
				}
			}
		}
		if mnt != nil {
			mnt.dropOpenRefLocked(mntWriter)
		}
		if node != nil && node.openFiles > 0 {
			node.openFiles--
			dstNodeNotifyPinDropLocked(node)
		}
	}
	dstFS.mu.Unlock()
}

// dstFileInfo is the FileInfo snapshot for simulated VFS nodes, /proc overlay
// leaves, and anonymous pipes. Sys() (dst_fd_stat_linux.go) synthesizes a
// fresh *syscall.Stat_t from the snapshot via the same helper as dstFDFstat.
type dstFileInfo struct {
	name     string
	size     int64
	mode     FileMode
	modTime  time.Time
	isDir    bool
	ident    any // identity for SameFile: *dstFSNode, or *dstPipe (both ends share it, as both host fds share one pipe inode)
	host     uint32
	devMinor uint32
	hasTree  bool
	ino      uint64
	nlink    int
	blocks   int64
	uid      uint32
	gid      uint32
}

// dstSameFile reports SameFile for simulated FileInfos. handled=false when
// neither side is simulated; a simulated/host mix is decidedly not the same
// file.
func dstSameFile(fi1, fi2 FileInfo) (same, handled bool) {
	d1, ok1 := fi1.(*dstFileInfo)
	d2, ok2 := fi2.(*dstFileInfo)
	if !ok1 && !ok2 {
		return false, false
	}
	return ok1 && ok2 && d1.ident == d2.ident && d1.ident != nil, true
}

func (fi *dstFileInfo) Name() string       { return fi.name }
func (fi *dstFileInfo) Size() int64        { return fi.size }
func (fi *dstFileInfo) Mode() FileMode     { return fi.mode }
func (fi *dstFileInfo) ModTime() time.Time { return fi.modTime }
func (fi *dstFileInfo) IsDir() bool        { return fi.isDir }
