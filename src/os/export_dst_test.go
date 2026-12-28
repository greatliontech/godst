// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import "unsafe"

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

// DSTProcChownOutsideBubblePrecondition exercises dstProcChownAbs's
// stage-independent live-PID totality guard outside an active simulation run.
func DSTProcChownOutsideBubblePrecondition() error {
	return dstProcChownAbs("/proc/self/ns/pid", -1, -1, true, false)
}

// DSTSMaxBytes exposes the modeled s_maxbytes for the white-box tests.
func DSTSMaxBytes() int64 { return dstSMaxBytes }

// DSTErrUnsupportedFS exposes the fenced-operation sentinel for errors.Is
// assertions in package os_test without .Error() substring matching.
var DSTErrUnsupportedFS = dstErrUnsupportedFS

// DSTNameiEmptyUnconfinedPrecondition invokes dstNameiLocked("", ...) and
// dstProcStatDataAbs outside a bubble directly to exercise their
// stage-independent totality guards.
func DSTNameiEmptyUnconfinedPrecondition() (nameiErr error, procErrno uint) {
	d := &dstFSDisk{root: &dstFSNode{isDir: true}}
	d.rootDentry = &dstFSDentry{node: d.root, name: "/"}
	_, nameiErr = dstNameiLocked("", dstNameiReq{disk: d, startDentry: d.rootDentry})
	_, _, errno := dstProcStatDataAbs(dstProcBootIDPath)
	return nameiErr, uint(errno)
}
