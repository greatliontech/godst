// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"syscall"
	"unsafe"
)

// DSTFSNodeState is the white-box inspector for the durability-monotonicity
// invariant: it reports a simulated node's current vs durable state so tests
// can assert that mutations never advance the durable image and that sync
// alone does. Test-only; the fault feature's crash restoration is the
// eventual production reader of the durable image.
func DSTFSNodeState(name string) (cur, synced string, curEntries, syncedEntries []string, mode, syncedMode FileMode, ok bool) {
	cur, synced, curEntries, syncedEntries, mode, syncedMode, _, _, ok = dstFSNodeStateFull(name)
	return
}

// DSTFSNodeTimes exposes the modTime pair for the metadata-monotonicity pins.
func DSTFSNodeTimes(name string) (modTime, syncedModTime int64, ok bool) {
	_, _, _, _, _, _, mt, smt, ok := dstFSNodeStateFull(name)
	return mt, smt, ok
}

// DSTFSNodeOwner reports a simulated node's live and durable (uid, gid) pairs.
func DSTFSNodeOwner(name string) (uid, gid, syncedUid, syncedGid uint32, ok bool) {
	if !dstFSActive() {
		return 0, 0, 0, 0, false
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupBypassDAC|dstLookupNoDentry)
	if errno != nil || res.node == nil {
		return 0, 0, 0, 0, false
	}
	return res.node.uid, res.node.gid, res.node.syncedUid, res.node.syncedGid, true
}

func dstFSNodeStateFull(name string) (cur, synced string, curEntries, syncedEntries []string, mode, syncedMode FileMode, modTime, syncedModTime int64, ok bool) {
	if !dstFSActive() {
		return "", "", nil, nil, 0, 0, 0, 0, false
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupBypassDAC|dstLookupNoDentry)
	if errno != nil || res.node == nil {
		return "", "", nil, nil, 0, 0, 0, 0, false
	}
	node := res.node
	return string(node.data), string(node.synced.bytes()),
		dstSortedEntryNamesMapLocked(node.entries), dstSortedEntryNamesMapLocked(node.syncedEntries),
		node.mode, node.syncedMode,
		node.modTime.UnixNano(), node.syncedModTime.UnixNano(), true
}

// DSTFSNodeSparseStats reports a regular file's logical and durable sizes,
// allocated 4 KB block count, and durable non-zero 4 KB page count without
// densifying sparse holes.
func DSTFSNodeSparseStats(name string) (size, syncedSize, allocatedPages, syncedNonZeroPages int64, ok bool) {
	if !dstFSActive() {
		return 0, 0, 0, 0, false
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	_, _, node, errno := dstFSResolve(name)
	if errno != nil || node == nil || !node.isRegular() {
		return 0, 0, 0, 0, false
	}
	return int64(len(node.data)), node.synced.size, node.allocatedPagesLocked(), int64(len(node.synced.pages)), true
}

// DSTFSNodeDurablePagePtr returns the identity of pg's immutable durable page
// buffer (0 if pg is a hole) so white-box tests can pin COW page sharing.
func DSTFSNodeDurablePagePtr(name string, pg int64) (uintptr, bool) {
	if !dstFSActive() {
		return 0, false
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	_, _, node, errno := dstFSResolve(name)
	if errno != nil || node == nil || !node.isRegular() {
		return 0, false
	}
	p := node.synced.pages[pg]
	if p == nil {
		return 0, true
	}
	return uintptr(unsafe.Pointer(p)), true
}

// DSTBackedNodeCount reports the number of regular file nodes currently
// holding a live memfd and internal page-cache view in dstFS.backed.
func DSTBackedNodeCount() int {
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	return len(dstFS.backed)
}

// DSTRawRename drives the internal renameat(2) ladder (dstRename) directly —
// the kernel semantics beneath both portable preambles. The os.Rename and
// os.Root.Rename surfaces refuse every existing-directory newname (EEXIST)
// before reaching it, so the ladder's dir-over-empty-dir replacement arm is
// surface-unreachable; tests use this hook to pin the internal arm (a
// replaced directory node leaves the namespace like a Remove).
func DSTRawRename(oldname, newname string) error {
	handled, err := dstRename(oldname, newname)
	if !handled {
		return ErrInvalid
	}
	return err
}

// DSTSetRootCloseObserver installs (or clears, with nil) the teardown-order
// observer for dstCloseRoots: fn receives each victim Root's captured name in
// close order. White-box pin support for the registration-order teardown.
func DSTSetRootCloseObserver(fn func(name string)) {
	if fn == nil {
		dstRootCloseHook = nil
		return
	}
	dstRootCloseHook = func(r *root) { fn(r.name) }
}

// DSTSMaxBytes exposes the modeled s_maxbytes for the white-box tests.
func DSTSMaxBytes() int64 { return dstSMaxBytes }

// DSTErrUnsupportedFS exposes the fenced-operation sentinel for errors.Is
// assertions in package os_test without .Error() substring matching.
var DSTErrUnsupportedFS = dstErrUnsupportedFS

// DSTErrPathEscapes exposes os.Root's confinement refusal sentinel for
// errors.Is assertions in package os_test without .Error() substring matching.
var DSTErrPathEscapes = errPathEscapes

// DSTErrWaitUnsupported exposes non-pollable RawConn.Read/Write's wait sentinel
// for errors.Is assertions in package os_test.
var DSTErrWaitUnsupported = dstErrWaitUnsupported

// DSTNameiEmptyUnconfinedPrecondition invokes dstNameiLocked("", ...) directly
// to exercise its standalone unconfined empty-path guard.
func DSTNameiEmptyUnconfinedPrecondition() error {
	d := newDstFSDisk(0)
	_, err := dstNameiLocked("", dstNameiReq{disk: d, start: dstPath{mnt: d.rootMnt, dentry: d.rootDentry}})
	return err
}

// DSTSetCurrentProcLowestFreeFD adjusts the calling simulated process's
// virtual-FD table lowestFree scan cursor so white-box tests can exercise
// EMFILE ordering without allocating 2^20 open descriptors.
func DSTSetCurrentProcLowestFreeFD(lowest int) (prev int) {
	host, proc := dstFSCurrentNode()
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	defer dstFDRegistry.mu.Unlock()
	dstFDRollLocked()
	tbl := dstProcFDTableLocked(key, true)
	prev = tbl.lowestFree
	tbl.lowestFree = lowest
	return prev
}

// DSTNodeDentryCount returns len(node.dentries) for the VFS node at name, or
// -1 if absent.
func DSTNodeDentryCount(name string) int {
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, errno := dstFSNameiHereLocked(name, false)
	if errno != nil || res.node == nil {
		return -1
	}
	return len(res.node.dentries)
}

// DSTCurrentProcHasResources reports whether the calling simulated process slot
// currently holds exit-teardown kernel resources (dstHasProcResources).
func DSTCurrentProcHasResources() bool {
	_, proc := dstFSCurrentNode()
	return dstHasProcResources(proc)
}

// DSTTestMountBackendHooks configures a synthetic dstMountBackend superblock
// attached at target inside the calling process's simulated host mount tree so
// white-box tests can exercise the backend seam (superOptions, statfs,
// busyRefs, disconnected ENOTCONN vs LOOKUP_MOUNTPOINT SYS_UMOUNT2, onUnmount,
// and onFinalDrain) before /dev/fuse lands.
type DSTTestMountBackendHooks struct {
	FSType              string
	Source              string
	Magic               int64
	DisconnectOnUnmount bool
	SuperOptions        func() string
	Statfs              func() (bsize, blocks, bfree, bavail, files, ffree uint64, errno syscall.Errno)
	BusyRefs            func() int
	Disconnected        func() bool
	OnUnmount           func(lazy bool)
	OnFinalDrain        func()
}

type dstTestMountBackendAdapter struct {
	h            DSTTestMountBackendHooks
	disconnected bool
}

func (a *dstTestMountBackendAdapter) superOptionsLocked() string {
	if a.h.SuperOptions != nil {
		return a.h.SuperOptions()
	}
	return ""
}

func (a *dstTestMountBackendAdapter) statfsLocked() (bsize, blocks, bfree, bavail, files, ffree uint64, errno syscall.Errno) {
	if a.h.Statfs != nil {
		return a.h.Statfs()
	}
	return dstPageSize, 1024, 512, 512, 256, 128, 0
}

func (a *dstTestMountBackendAdapter) busyRefsLocked() int {
	if a.h.BusyRefs != nil {
		return a.h.BusyRefs()
	}
	return 0
}

func (a *dstTestMountBackendAdapter) disconnectedLocked() bool {
	if a.disconnected {
		return true
	}
	if a.h.Disconnected != nil {
		return a.h.Disconnected()
	}
	return false
}

func (a *dstTestMountBackendAdapter) onUnmountLocked(lazy bool) {
	if a.h.DisconnectOnUnmount {
		a.disconnected = true
	}
	if a.h.OnUnmount != nil {
		a.h.OnUnmount(lazy)
	}
}

func (a *dstTestMountBackendAdapter) onFinalDrainLocked() {
	if a.h.OnFinalDrain != nil {
		a.h.OnFinalDrain()
	}
}

// DSTAttachTestBackendMount attaches a fresh superblock backed by hooks at an
// existing directory target in the current bubble host's mount namespace.
func DSTAttachTestBackendMount(target string, hooks DSTTestMountBackendHooks) error {
	if !dstFSActive() {
		return ErrInvalid
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	disk := dstFSDiskHere()
	res, errno := dstFSNameiHereFlagsLocked(target, dstLookupAssertFinalSlash)
	if errno != nil {
		return errno
	}
	if res.node == nil {
		return syscall.ENOENT
	}
	dstDentry := res.nodeDentry
	if dstDentry == nil && res.parentDentry != nil {
		dstDentry = res.parentDentry.childLocked(res.base, res.node)
	}
	targetPath := dstFollowMountLocked(dstPath{mnt: res.mnt, dentry: dstDentry})
	if targetPath.mnt == nil || targetPath.mnt.detached || targetPath.dentry == nil || targetPath.dentry.isDeadLocked() {
		return syscall.ENOENT
	}
	if !targetPath.dentry.node.isDir {
		return syscall.ENOTDIR
	}
	fstype := hooks.FSType
	if fstype == "" {
		fstype = "fuse.test"
	}
	src := hooks.Source
	if src == "" {
		src = "testbackend"
	}
	magic := hooks.Magic
	if magic == 0 {
		magic = 0x65735546 // FUSE_SUPER_MAGIC
	}
	sb := &dstSuperblock{
		disk:     disk,
		fstype:   dstCloneKernelString(fstype),
		devMajor: 0,
		devMinor: disk.allocSubDevMinorLocked(),
		magic:    magic,
		backend:  &dstTestMountBackendAdapter{h: hooks},
	}
	rootNode := dstFSNewNodeWithSB(disk, sb, ModeDir, 0o755)
	rootNode.durableRefs = 1
	rootNode.dirLinks = 1
	sb.root = rootNode
	sb.rootDentry = &dstFSDentry{node: rootNode, name: "/"}
	dstNewVFSMountLocked(disk, sb, sb.rootDentry, targetPath.mnt, targetPath.dentry, "", dstCloneKernelString(src), dstMntNosuid|dstMntNodev|dstMntRelatime)
	return nil
}

// DSTFSNodeXattrs reports fresh snapshots of a simulated VFS node's live and
// durable extended-attribute maps for white-box durability-monotonicity and
// zero-aliasing assertions.
func DSTFSNodeXattrs(name string) (cur, synced map[string]string, ok bool) {
	if !dstFSActive() {
		return nil, nil, false
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupBypassDAC|dstLookupNoDentry)
	if errno != nil || res.node == nil {
		return nil, nil, false
	}
	cur = make(map[string]string, len(res.node.xattrs))
	for k, v := range res.node.xattrs {
		cur[k] = string(v)
	}
	synced = make(map[string]string, len(res.node.syncedXattrs))
	for k, v := range res.node.syncedXattrs {
		synced[k] = string(v)
	}
	return cur, synced, true
}

// DSTFSNodePendingRotCount reports the count of pending platter bit-rot offsets
// on a regular file node so tests can verify clean FADV_DONTNEED reload and
// rewrite healing transitions.
func DSTFSNodePendingRotCount(name string) (int, bool) {
	if !dstFSActive() {
		return 0, false
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, errno := dstFSNameiHereFlagsLocked(name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupBypassDAC|dstLookupNoDentry)
	if errno != nil || res.node == nil || !res.node.isRegular() {
		return 0, false
	}
	return len(res.node.rot), true
}
