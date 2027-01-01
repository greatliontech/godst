// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"cmp"
	"errors"
	"internal/filepathlite"
	"internal/stringslite"
	isync "internal/sync"
	"runtime"
	"slices"
	"syscall"
	"time"
	"unsafe"
)

var dstErrNotADirectory = errors.New("not a directory")

type dstRoot struct {
	mu          isync.KernelMutex
	refs        int
	closed      bool
	closeSync   uint64
	node        *dstFSNode
	dentry      *dstFSDentry
	mnt         *dstVFSMount
	mntReleased bool
	disk        *dstFSDisk
	// epoch is the run this Root belongs to, stamped at creation.
	// dstRootEnter refuses a Root from a dead run exactly as dstFile.enter
	// refuses a dead handle: the run's nodes were released with the run
	// (their page caches are gone — node.pc is nil), and before this gate a
	// leaked *Root either nil-dereferenced them (op ordered after the next
	// run's first fs op) or silently read the prior run's un-released tree
	// (ordered before it) — run-2 observable state depending on op ordering,
	// a determinism leak. Files opened through a Root are epoch-gated by the
	// same check before dstNewFile can stamp them with the current epoch.
	epoch uint64
}

var dstOpenRoots struct {
	mu    isync.KernelMutex
	epoch uint64
	roots map[*root]dstOpenFileEntry
	// seq stamps each registration in open order, exactly as
	// dstOpenFiles.seq does for files: close ORDER at teardown is
	// observable in principle, and iterating the pointer-keyed map would
	// order victims by run-varying heap addresses — a silent schedule fork
	// the moment Root.Close gains any observable side effect. Reset with
	// the per-run roll.
	seq uint64
}

func dstOpenRootsRollLocked() {
	if e := dstFSEpoch(); e != dstOpenRoots.epoch || dstOpenRoots.roots == nil {
		dstOpenRoots.epoch = e
		dstOpenRoots.roots = make(map[*root]dstOpenFileEntry)
		dstOpenRoots.seq = 0
	}
}

func dstRegisterRoot(r *root) {
	host, proc := dstFSCurrentNode()
	dstOpenRoots.mu.Lock()
	dstOpenRootsRollLocked()
	dstOpenRoots.seq++
	dstOpenRoots.roots[r] = dstOpenFileEntry{host: host, proc: proc, seq: dstOpenRoots.seq}
	dstOpenRoots.mu.Unlock()
}

func dstUnregisterRoot(r *root) {
	dstOpenRoots.mu.Lock()
	if dstOpenRoots.roots != nil && dstOpenRoots.epoch == dstFSEpoch() {
		delete(dstOpenRoots.roots, r)
	}
	dstOpenRoots.mu.Unlock()
}

func dstHasOpenProcRoots(proc uint32) bool {
	dstOpenRoots.mu.Lock()
	defer dstOpenRoots.mu.Unlock()
	if dstOpenRoots.roots == nil || dstOpenRoots.epoch != dstFSEpoch() {
		return false
	}
	for _, entry := range dstOpenRoots.roots {
		if entry.proc == proc {
			return true
		}
	}
	return false
}

func dstCloseRoots(match func(dstOpenFileEntry) bool) {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	dstOpenRoots.mu.Lock()
	if dstOpenRoots.roots == nil || dstOpenRoots.epoch != dstFSEpoch() {
		dstOpenRoots.mu.Unlock()
		return
	}
	type victim struct {
		r   *root
		seq uint64
	}
	var victims []victim
	for r, entry := range dstOpenRoots.roots {
		if match(entry) {
			victims = append(victims, victim{r: r, seq: entry.seq})
			delete(dstOpenRoots.roots, r)
		}
	}
	dstOpenRoots.mu.Unlock()
	// Close in registration order (the same rule as dstCloseOpenFiles): the
	// map yields victims in pointer-hash order, which hashes run-varying
	// heap addresses.
	slices.SortFunc(victims, func(a, b victim) int { return cmp.Compare(a.seq, b.seq) })
	for _, v := range victims {
		dr := dstRootOf(v.r)
		if dr == nil {
			continue
		}
		dr.mu.Lock()
		wasOpen := !dr.closed
		dr.closed = true
		if wasOpen && dstFSActive() && dr.epoch == dstFSEpoch() {
			dstKernelRaceReleaseMerge(unsafe.Pointer(&dr.closeSync))
		}
		dr.mu.Unlock()
		if wasOpen && dstRootCloseHook != nil {
			dstRootCloseHook(v.r)
		}
		dstReleaseRootMount(v.r, dr)
	}
}

// dstRootCloseHook, when non-nil, observes each teardown Close in order — the
// white-box pin for the registration-order teardown (Root.Close has no other
// observable side effect today, which is exactly why the order needs a direct
// observer). Set only by the os test export; nil in production.
var dstRootCloseHook func(*root)

func dstCloseProcRoots(proc uint32) {
	dstCloseRoots(func(e dstOpenFileEntry) bool { return e.proc == proc })
}

func dstCloseHostRoots(host uint32) {
	dstCloseRoots(func(e dstOpenFileEntry) bool { return e.host == host })
}

// dstRootOf returns r's simulated root, its row index parked in
// root.fd below the -1 sentinel — row lifetime equals what the former
// struct field's was, per the dstStateTable contract in
// dst_filestate.go (which also declares dstRootStates). A free
// function, deliberately not a method — see dstBackendOf.
func dstRootOf(r *root) *dstRoot {
	idx, ok := dstStateIndex(int(r.fd))
	if !ok {
		return nil
	}
	d := dstRootStates.get(idx)
	// The object, not the derived index, anchors the row's lifetime
	// (see dstFileStateOf).
	runtime.KeepAlive(r)
	return d
}

func dstRootActive(r *Root) bool {
	return r != nil && r.root != nil && dstRootOf(r.root) != nil
}

func dstNewRoot(name string, mnt *dstVFSMount, node *dstFSNode, dentry *dstFSDentry, disk *dstFSDisk) *Root {
	r := &Root{&root{fd: -1, name: name}}
	if node != nil {
		node.openFiles++
	}
	mnt.addOpenRefLocked(false)
	r.root.fd = sysfdType(dstStateSlot(dstRootStates.register(r.root, dstRoot{
		node:   node,
		dentry: dentry,
		mnt:    mnt,
		disk:   disk,
		epoch:  dstFSEpoch(),
	})))
	dstRegisterRoot(r.root)
	return r
}

func dstRootClose(r *root, dr *dstRoot) error {
	if dstFSActive() {
		dstCoarseDep(uintptr(unsafe.Pointer(r)), true)
	}
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	dr.mu.Lock()
	wasOpen := !dr.closed
	dr.closed = true
	if wasOpen && dstFSActive() && dr.epoch == dstFSEpoch() {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&dr.closeSync))
	}
	release := wasOpen && dr.refs == 0
	dr.mu.Unlock()
	if release {
		dstReleaseRootMount(r, dr)
	}
	return nil
}

func (dr *dstRoot) decref(r *root) {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	dr.mu.Lock()
	if dr.refs <= 0 {
		dr.mu.Unlock()
		panic("bad Root refcount")
	}
	dr.refs--
	release := dr.closed && dr.refs == 0
	dr.mu.Unlock()
	if release {
		dstReleaseRootMount(r, dr)
	}
}

func dstReleaseRootMount(r *root, dr *dstRoot) {
	if dr == nil {
		return
	}
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	dstFS.mu.Lock()
	if !dr.mntReleased {
		dr.mntReleased = true
		if dstFS.disks != nil && dr.epoch == dstFSEpoch() {
			dr.mnt.dropOpenRefLocked(false)
			if dr.node != nil && dr.node.openFiles > 0 {
				dr.node.openFiles--
				dstNodeNotifyPinDropLocked(dr.node)
			}
		}
		dr.mnt = nil
		dr.node = nil
	}
	dstFS.mu.Unlock()
	dstUnregisterRoot(r)
}

func dstOpenRoot(name string) (*Root, bool, error) {
	if !dstFSActive() {
		return nil, false, nil
	}
	dstCoarsePathDep(name, false)
	dstDiskDelayPath(name)
	dstFS.mu.Lock()
	dstFSRoll()
	wrap := func(e error) (*Root, bool, error) { return nil, true, &PathError{Op: "open", Path: name, Err: e} }
	res, errno := dstFSNameiHereLocked(name, true)
	if errno != nil {
		dstFS.mu.Unlock()
		return wrap(errno)
	}
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		if ap.readMode()&dstPermRead != dstPermRead {
			return wrap(syscall.EACCES)
		}
		return wrap(dstErrNotADirectory)
	}
	defer dstFS.mu.Unlock()
	node, nodeDentry := res.node, res.nodeDentry
	if node == nil {
		return wrap(syscall.ENOENT)
	}
	if errno := node.checkPermLocked(dstPermRead); errno != 0 {
		return wrap(errno)
	}
	if !node.isDir {
		return wrap(dstErrNotADirectory)
	}
	return dstNewRoot(name, res.mnt, node, nodeDentry, dstFSDiskHere()), true, nil
}

func dstIsNonDiskRootParentLocked(name string, baseReq dstNameiReq) bool {
	parentReq := baseReq
	parentReq.flags |= dstLookupNoFollow | dstLookupNoTerminalMount
	if !dstIsNonDiskLookupLocked(name, parentReq) {
		return false
	}
	if len(name) > 0 && IsPathSeparator(name[len(name)-1]) {
		slashReq := baseReq
		slashReq.flags |= dstLookupNoFollow
		return dstIsNonDiskLookupLocked(name, slashReq)
	}
	return true
}

func dstRootDelayCheck(r *dstRoot, check func(baseReq dstNameiReq) bool) {
	dstKernelSectionEnter()
	if !dstDiskSlow.Load() || r == nil || r.disk == nil {
		dstKernelSectionExit()
		return
	}
	lat := r.disk.latency.Load()
	if lat > 0 {
		dstFS.mu.Lock()
		if dstFS.disks != nil && r.epoch == dstFSEpoch() {
			if r.mntReleased {
				lat = 0
			} else {
				ceil := dstPath{mnt: r.mnt, dentry: r.dentry}
				baseReq := dstNameiReq{
					disk:        r.disk,
					start:       ceil,
					rootCeiling: ceil,
					maxSymlinks: rootMaxSymlinks,
					flags:       dstLookupProbe | dstLookupAllowProc,
				}
				if check(baseReq) {
					lat = 0
				}
			}
		}
		dstFS.mu.Unlock()
	}
	dstKernelSectionExit()
	if lat > 0 {
		time.Sleep(time.Duration(lat))
	}
}

func dstRootDelayPath(r *dstRoot, name string) {
	dstRootDelayPathFlags(r, name, 0)
}

func dstRootDelayPathFlags(r *dstRoot, name string, flags dstLookupFlags) {
	dstRootDelayCheck(r, func(baseReq dstNameiReq) bool {
		baseReq.flags |= flags
		return dstIsNonDiskLookupLocked(name, baseReq)
	})
}

func dstRootDelayParent(r *dstRoot, name string) {
	dstRootDelayCheck(r, func(baseReq dstNameiReq) bool {
		return dstIsNonDiskRootParentLocked(name, baseReq)
	})
}

func dstRootDoInRootPreflightOKLocked(baseReq dstNameiReq, name string, allowMissingSlashed bool) bool {
	req := baseReq
	req.flags = (req.flags &^ dstLookupAllowProc) | dstLookupNoFollow | dstLookupNoTerminalMount
	res, err := dstNameiLocked(name, req)
	if err != nil {
		return false
	}
	if !res.trailingSlash {
		return true
	}
	slashReq := baseReq
	slashReq.flags = (slashReq.flags &^ dstLookupAllowProc) | dstLookupNoFollow | dstLookupAssertFinalSlash
	sres, serr := dstNameiLocked(name, slashReq)
	if serr != nil {
		return false
	}
	if sres.node == nil {
		return allowMissingSlashed
	}
	return sres.node.isDir
}

func dstRootDelayRename(r *dstRoot, oldname, newname string) {
	dstRootDelayCheck(r, func(baseReq dstNameiReq) bool {
		if !dstIsNonDiskRootParentLocked(oldname, baseReq) {
			return false
		}
		if !dstRootDoInRootPreflightOKLocked(baseReq, oldname, false) {
			return true
		}
		if !dstIsNonDiskRootParentLocked(newname, baseReq) {
			return false
		}
		if !dstRootDoInRootPreflightOKLocked(baseReq, newname, true) {
			return true
		}
		lstatReq := baseReq
		lstatReq.flags = (lstatReq.flags &^ dstLookupAllowProc) | dstLookupNoFollow | dstLookupNoFollowFinalSlash
		if len(newname) > 0 && IsPathSeparator(newname[len(newname)-1]) {
			oldRes, oldErr := dstNameiLocked(oldname, lstatReq)
			if !dstResIsNonDisk(oldRes, baseReq.rootCeiling.mnt) {
				return false
			}
			if oldErr != nil || oldRes.node == nil || !oldRes.node.isDir {
				return true
			}
		}
		newRes, newErr := dstNameiLocked(newname, lstatReq)
		if !dstResIsNonDisk(newRes, baseReq.rootCeiling.mnt) {
			return false
		}
		if newErr == nil && newRes.node != nil && newRes.node.isDir {
			return dstIsNonDiskLookupLocked(oldname, lstatReq)
		}
		return true
	})
}

func dstRootDelayRemoveAll(r *dstRoot, name string) {
	dstRootDelayCheck(r, func(baseReq dstNameiReq) bool {
		baseReq.flags |= dstLookupNoFollow
		return dstIsNonDiskRemoveAllReqLocked(name, baseReq)
	})
}

func dstRootEnter(r *Root, write bool) (*dstRoot, error) {
	dr := dstRootOf(r.root)
	if dstFSActive() {
		dstCoarseRootNamespaceDep(r, dr, write)
	}
	dr.mu.Lock()
	if dr.closed || !dstFSActive() || dr.epoch != dstFSEpoch() {
		if dr.closed && dstFSActive() && dr.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&dr.closeSync))
		}
		dr.mu.Unlock()
		return nil, ErrClosed
	}
	dr.refs++
	dr.mu.Unlock()
	return dr, nil
}

func dstCoarseRootNamespaceDep(root *Root, r *dstRoot, write bool) {
	dstCoarseNamespaceDep(write)
	if r != nil && r.disk != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(r.disk)), write && r.disk.capped.Load())
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(root.root)), false)
}

func dstRootNameiLocked(r *dstRoot, name string, flags dstLookupFlags) (dstNameiRes, error) {
	return dstRootNameiPermLocked(r, name, flags, 0)
}

func dstRootNameiPermLocked(r *dstRoot, name string, flags dstLookupFlags, createPerm FileMode) (dstNameiRes, error) {
	if r.mntReleased {
		return dstNameiRes{}, ErrClosed
	}
	ceil := dstPath{mnt: r.mnt, dentry: r.dentry}
	return dstNameiLocked(name, dstNameiReq{
		disk:        r.disk,
		start:       ceil,
		rootCeiling: ceil,
		maxSymlinks: rootMaxSymlinks,
		flags:       flags,
		createPerm:  createPerm,
	})
}

func dstRootOpenRoot(root *Root, name string) (*Root, error) {
	r, err := dstRootEnter(root, false)
	if err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayPath(r, name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupAssertFinalSlash|dstLookupAllowProc)
	if errno != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: errno}
	}
	if res.procAbs != "" {
		if !res.procEntry.mode.IsDir() {
			return nil, &PathError{Op: "open", Path: joinPath(root.Name(), name), Err: dstErrNotADirectory}
		}
		return nil, &PathError{Op: "openat", Path: name, Err: dstErrUnsupportedFS}
	}
	node, nodeDentry := res.node, res.nodeDentry
	if node == nil {
		return nil, &PathError{Op: "openat", Path: name, Err: syscall.ENOENT}
	}
	if errno := node.checkPermLocked(dstPermRead); errno != 0 {
		return nil, &PathError{Op: "openat", Path: name, Err: errno}
	}
	if !node.isDir {
		return nil, &PathError{Op: "open", Path: joinPath(root.Name(), name), Err: dstErrNotADirectory}
	}
	return dstNewRoot(joinPath(root.Name(), name), res.mnt, node, nodeDentry, r.disk), nil
}

func dstRootOpenFile(root *Root, name string, flag int, perm FileMode) (*File, error) {
	r, err := dstRootEnter(root, flag&(O_CREATE|O_TRUNC) != 0 && flag&dstOPath == 0)
	if err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	effFlag, opath := dstNormalizeOpenFlags(flag)
	effFlag |= syscall.O_NOFOLLOW
	wrap := func(e error) (*File, error) { return nil, &PathError{Op: "openat", Path: name, Err: e} }
	var flagErrno syscall.Errno
	var fenceUnsupported bool
	if !opath {
		flagErrno = dstValidateOpenFlags(flag)
		fenceUnsupported = flagErrno == 0 && effFlag&(dstKernel__OTmpfile|syscall.O_ASYNC) != 0
	}
	var partsBuf [16]string
	parts, endsInSlash, splitErr := dstSplitPathInRootJoinInto(name, nil, nil, partsBuf[:0])
	if splitErr != nil {
		return wrap(splitErr)
	}
	if parts[0] == ".." {
		return wrap(errPathEscapes)
	}
	if stringslite.IndexByte(parts[0], 0) >= 0 {
		return wrap(syscall.EINVAL)
	}
	if len(parts) == 1 && !endsInSlash {
		if flagErrno != 0 {
			return wrap(flagErrno)
		}
		if fenceUnsupported {
			return wrap(dstErrUnsupportedFS)
		}
	}
	var fdFull bool
	if len(parts) > 1 || endsInSlash {
		fdFull = dstProcFDFull()
		if len(parts) > 1 && fdFull {
			return wrap(syscall.EMFILE)
		}
	}

	terminalFail := flagErrno != 0 || fenceUnsupported || fdFull
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if terminalFail {
		lookupFlags |= dstLookupDoInRootPreflight
		if fdFull {
			lookupFlags |= dstLookupPreflightEMFILE
		}
	} else if opath {
		if flag&syscall.O_DIRECTORY == 0 || flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
			lookupFlags |= dstLookupNoFollow
		}
	} else if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
		lookupFlags |= dstLookupNoFollow
	}

	var vfd int
	committed := false
	if !terminalFail {
		var allocErr syscall.Errno
		vfd, allocErr = dstReserveProcFD(true)
		if allocErr != 0 {
			return wrap(allocErr)
		}
		defer func() {
			if !committed {
				dstAbortReservedProcFD(vfd)
			}
		}()
	}

	dstRootDelayPathFlags(r, name, lookupFlags&(dstLookupNoFollow|dstLookupDoInRootPreflight|dstLookupPreflightEMFILE))
	dstFS.mu.Lock()
	res, errno := dstRootNameiLocked(r, name, lookupFlags)
	if errno != nil {
		dstFS.mu.Unlock()
		return wrap(errno)
	}
	if terminalFail {
		defer dstFS.mu.Unlock()
		if res.trailingSlash && res.procAbs == "" && res.node == nil {
			return wrap(syscall.ENOENT)
		}
		if flagErrno != 0 {
			return wrap(flagErrno)
		}
		if fenceUnsupported {
			return wrap(dstErrUnsupportedFS)
		}
		return wrap(syscall.EMFILE)
	}
	displayPath := joinPath(root.Name(), name)
	d, needsPipeRendezvous, openErr := dstPrepareOpenBackendLocked(r.disk, displayPath, name, res, effFlag, perm, opath, true, vfd)
	if openErr != nil {
		dstFS.mu.Unlock()
		return wrap(openErr)
	}
	f, completeErr := dstCompletePreparedOpenFile(vfd, d, needsPipeRendezvous, displayPath, effFlag)
	if completeErr != nil {
		return wrap(completeErr)
	}
	committed = true
	f.inRoot = true
	return f, nil
}

func dstRootStat(root *Root, name string, lstat bool) (FileInfo, error) {
	r, err := dstRootEnter(root, false)
	if err != nil {
		return nil, &PathError{Op: "statat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	flags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if lstat {
		flags |= dstLookupNoFollow
	}
	dstRootDelayPathFlags(r, name, flags&dstLookupNoFollow)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, flags)
	if errno != nil {
		return nil, &PathError{Op: "statat", Path: name, Err: errno}
	}
	if res.procAbs != "" {
		fi, procErr := dstProcStatInfoResLocked(filepathlite.Base(name), res)
		if procErr != nil {
			return nil, &PathError{Op: "statat", Path: name, Err: procErr}
		}
		return fi, nil
	}
	node := res.node
	if node == nil {
		return nil, &PathError{Op: "statat", Path: name, Err: syscall.ENOENT}
	}
	dstCoarseNodeRecord(node, false)
	return dstFileInfoForNode(filepathlite.Base(name), node), nil
}

func dstRootReadlink(root *Root, name string) (string, error) {
	r, err := dstRootEnter(root, false)
	if err != nil {
		return "", &PathError{Op: "readlinkat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayPathFlags(r, name, dstLookupNoFollow)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupNoDentry|dstLookupAllowProc|dstLookupReadlink)
	if errno != nil {
		return "", &PathError{Op: "readlinkat", Path: name, Err: errno}
	}
	if res.procAbs != "" {
		target, procErr := dstProcReadlinkRes(res)
		if procErr != nil {
			return "", &PathError{Op: "readlinkat", Path: name, Err: procErr}
		}
		return target, nil
	}
	node := res.node
	if node == nil {
		return "", &PathError{Op: "readlinkat", Path: name, Err: syscall.ENOENT}
	}
	if !node.isSymlink() {
		return "", &PathError{Op: "readlinkat", Path: name, Err: syscall.EINVAL}
	}
	dstCoarseNodeRecord(node, false)
	return node.symlinkTarget, nil
}

func dstRootSymlink(root *Root, oldname, newname string) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &LinkError{Op: "symlinkat", Old: oldname, New: newname, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayParent(r, newname)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	wrap := func(e error) error {
		return &LinkError{Op: "symlinkat", Old: oldname, New: newname, Err: e}
	}
	res, errno := dstRootNameiLocked(r, newname, dstLookupNoFollow|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if res.trailingSlash {
		if lerr := dstRootLstatSlashLocked(res, false); lerr != 0 {
			return wrap(lerr)
		}
	}
	if stringslite.IndexByte(oldname, 0) >= 0 {
		return wrap(syscall.EINVAL)
	}
	if errno := dstValidateSymlinkTarget(oldname); errno != 0 {
		return wrap(errno)
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	if !res.lastNorm || node != nil {
		return wrap(syscall.EEXIST)
	}
	if errno := res.parentMnt.checkWriteLocked(); errno != 0 {
		return wrap(errno)
	}
	sb := r.disk.rootSB
	if res.parentMnt != nil && res.parentMnt.sb != nil {
		sb = res.parentMnt.sb
	}
	needPages := int64(0)
	if sb.isTmpfs && len(oldname) > dstTmpfsInlineSymlinkMax {
		needPages = 1
	}
	sb.recordCapDepLocked(needPages > 0)
	if parentDentry.isDeadLocked() {
		return wrap(syscall.ENOENT)
	}
	if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return wrap(errno)
	}
	if sb.diskFullForCreate(needPages) {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpSymlink, 0, 0, 0, 0, newname)
		return wrap(syscall.ENOSPC)
	}
	parent := parentDentry.node
	parent.attachEntryLocked(base, dstFSNewSymlinkNode(r.disk, sb, oldname))
	parent.touchModTimeLocked()
	return nil
}

func dstRootChmod(root *Root, name string, mode FileMode) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &PathError{Op: "chmodat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayPath(r, name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupAssertFinalSlash)
	if errno != nil {
		return &PathError{Op: "chmodat", Path: name, Err: errno}
	}
	node := res.node
	if node == nil {
		return &PathError{Op: "chmodat", Path: name, Err: syscall.ENOENT}
	}
	if errno := res.mnt.checkWriteLocked(); errno != 0 {
		return &PathError{Op: "chmodat", Path: name, Err: errno}
	}
	if node.isSymlink() {
		return &PathError{Op: "chmodat", Path: name, Err: syscall.EOPNOTSUPP}
	}
	node.chmodLocked(mode)
	return nil
}

func dstRootChown(root *Root, op, name string, uid, gid int) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &PathError{Op: op, Path: name, Err: err}
	}
	defer r.decref(root.root)
	flags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if op == "lchownat" {
		flags |= dstLookupNoFollow
	}
	dstRootDelayPathFlags(r, name, flags&dstLookupNoFollow)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, flags)
	if errno != nil {
		return &PathError{Op: op, Path: name, Err: errno}
	}
	if res.procAbs != "" {
		if procErr := dstProcChownRes(res, uid, gid); procErr != nil {
			return &PathError{Op: op, Path: name, Err: procErr}
		}
		return nil
	}
	node := res.node
	if node == nil {
		return &PathError{Op: op, Path: name, Err: syscall.ENOENT}
	}
	if errno := res.mnt.checkWriteLocked(); errno != 0 {
		return &PathError{Op: op, Path: name, Err: errno}
	}
	if err := node.chownLocked(uid, gid); err != nil {
		return &PathError{Op: op, Path: name, Err: err}
	}
	return nil
}

func dstRootChtimes(root *Root, name string, atime, mtime time.Time) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &PathError{Op: "chtimesat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayPath(r, name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupAssertFinalSlash)
	if errno != nil {
		return &PathError{Op: "chtimesat", Path: name, Err: errno}
	}
	node := res.node
	if node == nil {
		return &PathError{Op: "chtimesat", Path: name, Err: syscall.ENOENT}
	}
	if errno := res.mnt.checkWriteLocked(); errno != 0 {
		return &PathError{Op: "chtimesat", Path: name, Err: errno}
	}
	dstCoarseNodeRecord(node, true)
	if !mtime.IsZero() {
		node.modTime = mtime
	}
	_ = atime
	return nil
}

func dstRootMkdir(root *Root, name string, perm FileMode) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayPathFlags(r, name, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupNoFollowFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: errno}
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	if !res.lastNorm || node != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.EEXIST}
	}
	if errno := res.parentMnt.checkWriteLocked(); errno != 0 {
		return &PathError{Op: "mkdirat", Path: name, Err: errno}
	}
	sb := r.disk.rootSB
	if res.parentMnt != nil && res.parentMnt.sb != nil {
		sb = res.parentMnt.sb
	}
	sb.recordCapDepLocked(false)
	if parentDentry.isDeadLocked() {
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.ENOENT}
	}
	if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return &PathError{Op: "mkdirat", Path: name, Err: errno}
	}
	if sb.diskFullForCreate(0) {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpMkdir, 0, 0, 0, 0, name)
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.ENOSPC}
	}
	parent := parentDentry.node
	parent.attachEntryLocked(base, dstFSNewNodeWithSB(r.disk, sb, ModeDir, perm))
	parent.touchModTimeLocked()
	return nil
}

func dstRootMkdirAll(root *Root, name string, perm FileMode) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayCheck(r, func(baseReq dstNameiReq) bool {
		parentReq := baseReq
		parentReq.flags |= dstLookupNoFollow | dstLookupNoTerminalMount
		return dstIsNonDiskLookupLocked(name, baseReq) && dstIsNonDiskLookupLocked(name, parentReq)
	})
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	_, err = dstRootNameiPermLocked(r, name, dstLookupCreateDirs, perm)
	if err == ErrClosed {
		return &PathError{Op: "mkdirat", Path: name, Err: ErrClosed}
	}
	return err
}

func dstRootRemove(root *Root, name string) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &PathError{Op: "removeat", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayParent(r, name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupNoTerminalMount)
	if errno != nil {
		return &PathError{Op: "removeat", Path: name, Err: errno}
	}
	if res.trailingSlash {
		if lerr := dstRootLstatSlashLocked(res, false); lerr != 0 {
			return &PathError{Op: "removeat", Path: name, Err: lerr}
		}
	}
	parent, base, node := res.parentNode, res.base, res.node
	if res.finalDot {
		return &PathError{Op: "removeat", Path: name, Err: syscall.EINVAL}
	}
	if errno := res.dirMnt().checkWriteLocked(); errno != 0 {
		return &PathError{Op: "removeat", Path: name, Err: errno}
	}
	if node == nil {
		return &PathError{Op: "removeat", Path: name, Err: syscall.ENOENT}
	}
	if errno := parent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return &PathError{Op: "removeat", Path: name, Err: errno}
	}
	if res.isMountpoint {
		return &PathError{Op: "removeat", Path: name, Err: syscall.EBUSY}
	}
	if node.isDir && len(node.entries) > 0 {
		return &PathError{Op: "removeat", Path: name, Err: syscall.ENOTEMPTY}
	}
	dstFSUnlinkEntryLocked(parent, base, node)
	parent.touchModTimeLocked()
	return nil
}

func dstRootRemoveAll(root *Root, name string) error {
	for len(name) > 0 && IsPathSeparator(name[len(name)-1]) {
		name = name[:len(name)-1]
	}
	if endsWithDot(name) {
		return &PathError{Op: "RemoveAll", Path: name, Err: syscall.EINVAL}
	}
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &PathError{Op: "RemoveAll", Path: name, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayRemoveAll(r, name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupNoTerminalMount)
	if errno != nil {
		if errno == syscall.ENOENT {
			return nil
		}
		return &PathError{Op: "RemoveAll", Path: name, Err: errno}
	}
	parent, base, node := res.parentNode, res.base, res.node
	if parent == nil {
		return &PathError{Op: "RemoveAll", Path: name, Err: dstRemoveAllDotDirLocked(dstPath{mnt: res.mnt, dentry: res.nodeDentry}, syscall.EINVAL)}
	}
	if errno := res.parentMnt.checkWriteLocked(); errno != 0 {
		return &PathError{Op: "RemoveAll", Path: name, Err: errno}
	}
	if node == nil {
		return nil
	}
	if err := dstRemoveAllFromLocked(dstPath{mnt: res.parentMnt, dentry: res.parentDentry}, base); err != nil {
		return &PathError{Op: "RemoveAll", Path: name, Err: err}
	}
	return nil
}

// dstRootLstatResLocked resolves what Go's doInRoot / rootRename / rootLink
// lstatat(dirfd, base) or linkat(dirfd, base, ...) sees for a
// dstLookupNoTerminalMount lookup result: crossing any active child mount
// stacked on (parentMnt, parentDentry, base) and surfacing ENOTCONN if that
// child mount is disconnected.
func dstRootLstatResLocked(res dstNameiRes) (*dstFSNode, *dstVFSMount, syscall.Errno) {
	if res.lastNorm && res.parentMnt != nil && res.parentDentry != nil {
		if mounted := res.parentMnt.topChildAtLocked(res.parentDentry, res.base); mounted != nil && !mounted.sb.isProc {
			if errno := mounted.checkConnectedLocked(false); errno != 0 {
				return nil, mounted, errno
			}
			mounted.touchLookupLocked(false)
			return mounted.root.node, mounted, 0
		}
	}
	return res.node, res.mnt, 0
}

func dstRootLstatSlashLocked(res dstNameiRes, allowMissing bool) syscall.Errno {
	lstatNode, _, lerr := dstRootLstatResLocked(res)
	if lerr != 0 {
		return lerr
	}
	if lstatNode == nil {
		if allowMissing {
			return 0
		}
		return syscall.ENOENT
	}
	if !lstatNode.isDir {
		return syscall.ENOTDIR
	}
	return 0
}

// dstRootRename mirrors the HOST os.Root.Rename surface (Go's own openat
// walk in rootRename, not raw renameat(2)) — host-probed on ext4 and tmpfs,
// which agree on every row. The ladder, in the host's order:
//
//  1. the OLD walk, including its terminal-slash assertion (a slash on a
//     missing old final is ENOENT, on a file ENOTDIR);
//  2. the NEW walk with rename's creating-directory slash rule (a slash on
//     a missing new final is legal, on a file ENOTDIR) — so a bad new walk
//     precedes even an old terminal "." EBUSY;
//  3. a slashed NEW final requires a directory SOURCE (missing old ENOENT,
//     file old ENOTDIR);
//  4. the portable preamble: an EXISTING-DIRECTORY newname is refused
//     EEXIST when the old name resolves (missing old reports ENOENT) —
//     so dir-over-dir replacement, dir-onto-nonempty-dir (raw rename(2)'s
//     ENOTEMPTY), dir-onto-self, and file-onto-dir (raw rename(2)'s
//     EISDIR) are all EEXIST through a Root;
//  5. renameat(2) itself: cross-mount EXDEV, terminal "." EBUSY, read-only
//     mount EROFS, missing old ENOENT, same-node no-op, containment EINVAL,
//     DAC EACCES, dir-over-file ENOTDIR, and mountpoint EBUSY.
func dstRootRename(root *Root, oldname, newname string) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayRename(r, oldname, newname)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	wrap := func(e error) error { return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: e} }
	oldRes, errno := dstRootNameiLocked(r, oldname, dstLookupNoFollow|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	oldParentDentry, oldBase, oldNode, oldTrailingSlash := oldRes.parentDentry, oldRes.base, oldRes.node, oldRes.trailingSlash
	if oldTrailingSlash {
		if lerr := dstRootLstatSlashLocked(oldRes, false); lerr != 0 {
			return wrap(lerr)
		}
	}
	newRes, errno := dstRootNameiLocked(r, newname, dstLookupNoFollow|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if newRes.trailingSlash {
		if lerr := dstRootLstatSlashLocked(newRes, true); lerr != 0 {
			return wrap(lerr)
		}
	}
	newParentDentry, newBase, newNode, newTrailingSlash := newRes.parentDentry, newRes.base, newRes.node, newRes.trailingSlash
	if newTrailingSlash {
		// A slashed new final admits a missing component (the creating-
		// directory rule) but requires a directory SOURCE via modeAt/lstatat.
		lstatOld, _, lerr := dstRootLstatResLocked(oldRes)
		if lerr != 0 {
			return wrap(lerr)
		}
		if lstatOld == nil {
			return wrap(syscall.ENOENT)
		}
		if !lstatOld.isDir {
			return wrap(syscall.ENOTDIR)
		}
	}
	if lstatNew, _, lnewErr := dstRootLstatResLocked(newRes); lnewErr == 0 && lstatNew != nil && lstatNew.isDir {
		// The preamble: an existing-directory newname is EEXIST whenever
		// the old name resolves — with the host's one escape: equal names
		// referring to the same file skip the preamble and renameat
		// answers.
		lstatOld, _, loldErr := dstRootLstatResLocked(oldRes)
		if loldErr != 0 {
			return wrap(loldErr)
		}
		if lstatOld == nil {
			return wrap(syscall.ENOENT)
		}
		if lstatNew != lstatOld || dstRootRenameFinal(oldRes) == dstRootRenameFinal(newRes) {
			return wrap(syscall.EEXIST)
		}
	}
	if oldRes.dirMnt() != newRes.dirMnt() {
		return wrap(syscall.EXDEV)
	}
	if !oldRes.lastNorm || !newRes.lastNorm {
		return wrap(syscall.EBUSY)
	}
	if errno := oldRes.dirMnt().checkWriteLocked(); errno != 0 {
		return wrap(errno)
	}
	if oldNode == nil {
		return wrap(syscall.ENOENT)
	}
	if newNode == oldNode {
		return nil
	}
	if newParentDentry.isDeadLocked() {
		return wrap(syscall.ENOENT)
	}
	oldParent := oldParentDentry.node
	newParent := newParentDentry.node
	if oldNode.isDir && dstNodeContains(oldNode, newParent) {
		return wrap(syscall.EINVAL)
	}
	if errno := oldParent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return wrap(errno)
	}
	if errno := newParent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return wrap(errno)
	}
	if newNode != nil {
		switch {
		case newNode.isDir && !oldNode.isDir:
			return wrap(syscall.EISDIR)
		case !newNode.isDir && oldNode.isDir:
			return wrap(syscall.ENOTDIR)
		}
	}
	if oldNode.isDir && oldParent != newParent {
		if errno := oldNode.checkPermLocked(dstPermWrite); errno != 0 {
			return wrap(errno)
		}
	}
	if oldRes.isMountpoint || newRes.isMountpoint {
		return wrap(syscall.EBUSY)
	}
	dstFSMoveEntryLocked(oldParentDentry, oldBase, oldNode, newParentDentry, newBase, newNode)
	now := time.Now()
	oldParent.touchModTimeAtLocked(now)
	newParent.touchModTimeAtLocked(now)
	return nil
}

// dstRootRenameFinal is the final path component as the host's rename
// preamble compares it: the resolver's base (which carries the host's ".."
// restart-rewrite collapse) except that a literal terminal "." — which the
// resolver collapses onto the named directory — stays ".".
func dstRootRenameFinal(res dstNameiRes) string {
	if res.finalDot {
		return "."
	}
	return res.base
}

// dstRootLink mirrors the HOST os.Root.Link surface (Go's openat walk
// into linkat(2)).
func dstRootLink(root *Root, oldname, newname string) error {
	r, err := dstRootEnter(root, true)
	if err != nil {
		return &LinkError{Op: "linkat", Old: oldname, New: newname, Err: err}
	}
	defer r.decref(root.root)
	dstRootDelayCheck(r, func(baseReq dstNameiReq) bool {
		if !dstIsNonDiskRootParentLocked(oldname, baseReq) {
			return false
		}
		if !dstRootDoInRootPreflightOKLocked(baseReq, oldname, false) {
			return true
		}
		if !dstIsNonDiskRootParentLocked(newname, baseReq) {
			return false
		}
		if !dstRootDoInRootPreflightOKLocked(baseReq, newname, false) {
			return true
		}
		oldReq := baseReq
		oldReq.flags |= dstLookupNoFollow
		return dstIsNonDiskLookupLocked(oldname, oldReq)
	})
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	wrap := func(e error) error { return &LinkError{Op: "linkat", Old: oldname, New: newname, Err: e} }
	oldRes, errno := dstRootNameiLocked(r, oldname, dstLookupNoFollow|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if oldRes.trailingSlash {
		// doInRoot lstats a slashed final on oldname before walking newname.
		if lerr := dstRootLstatSlashLocked(oldRes, false); lerr != 0 {
			return wrap(lerr)
		}
	}
	// Both doInRoot walks complete before linkat(2) inspects an unslashed
	// final oldname, so newname's walk/escape/slashed-final errors precede
	// crossing oldname's terminal mountpoint or reporting a missing oldNode.
	newRes, errno := dstRootNameiLocked(r, newname, dstLookupNoFollow|dstLookupNoTerminalMount)
	if errno != nil {
		return wrap(errno)
	}
	if newRes.trailingSlash {
		if lerr := dstRootLstatSlashLocked(newRes, false); lerr != 0 {
			return wrap(lerr)
		}
	}
	oldNode, oldMnt, loldErr := dstRootLstatResLocked(oldRes)
	if loldErr != 0 {
		return wrap(loldErr)
	}
	newParentDentry, newBase, newNode := newRes.parentDentry, newRes.base, newRes.node
	if oldNode == nil {
		return wrap(syscall.ENOENT)
	}
	if !newRes.lastNorm || newNode != nil {
		return wrap(syscall.EEXIST)
	}
	if errno := newRes.parentMnt.checkWriteLocked(); errno != 0 {
		return wrap(errno)
	}
	if oldMnt != newRes.parentMnt {
		return wrap(syscall.EXDEV)
	}
	if newParentDentry.isDeadLocked() {
		return wrap(syscall.ENOENT)
	}
	if errno := newParentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return wrap(errno)
	}
	if oldNode.isDir {
		return wrap(syscall.EPERM)
	}
	newParent := newParentDentry.node
	newParent.attachEntryLocked(newBase, oldNode)
	oldNode.addLinkLocked()
	newParent.touchModTimeLocked()
	return nil
}
