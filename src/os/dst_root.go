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
	node   *dstFSNode
	dentry *dstFSDentry
	disk   *dstFSDisk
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
	if dstFSActive() {
		dstCoarseDep(uintptr(unsafe.Pointer(r)), true)
	}
	dstOpenRoots.mu.Lock()
	dstOpenRootsRollLocked()
	delete(dstOpenRoots.roots, r)
	dstOpenRoots.mu.Unlock()
}

func dstHasOpenProcRoots(proc uint32) bool {
	dstOpenRoots.mu.Lock()
	defer dstOpenRoots.mu.Unlock()
	dstOpenRootsRollLocked()
	for _, entry := range dstOpenRoots.roots {
		if entry.proc == proc {
			return true
		}
	}
	return false
}

func dstCloseRoots(match func(dstOpenFileEntry) bool) {
	dstOpenRoots.mu.Lock()
	dstOpenRootsRollLocked()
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
		if dstRootCloseHook != nil {
			dstRootCloseHook(v.r)
		}
		_ = v.r.Close()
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

func dstNewRoot(name string, node *dstFSNode, dentry *dstFSDentry, disk *dstFSDisk) *Root {
	r := &Root{&root{fd: -1, name: name}}
	r.root.fd = sysfdType(dstStateSlot(dstRootStates.register(r.root, dstRoot{node: node, dentry: dentry, disk: disk, epoch: dstFSEpoch()})))
	dstRegisterRoot(r.root)
	return r
}

func dstOpenRoot(name string) (*Root, bool, error) {
	if !dstFSActive() {
		return nil, false, nil
	}
	dstCoarsePathDep(name, false)
	dstDiskDelayPath(name)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	wrap := func(e error) (*Root, bool, error) { return nil, true, &PathError{Op: "open", Path: name, Err: e} }
	res, errno := dstFSNameiHereLocked(name, true)
	if errno != nil {
		return wrap(errno)
	}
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
	return dstNewRoot(name, node, nodeDentry, dstFSDiskHere()), true, nil
}

func dstRootDelay(r *dstRoot) {
	dstKernelSectionEnter()
	if !dstDiskSlow.Load() {
		dstKernelSectionExit()
		return
	}
	lat := r.disk.latency.Load()
	dstKernelSectionExit()
	if lat > 0 {
		time.Sleep(time.Duration(lat))
	}
}

func dstRootEnter(r *Root) (*dstRoot, error) {
	if err := r.root.incref(); err != nil {
		if dstFSActive() {
			dstCoarseDep(uintptr(unsafe.Pointer(r.root)), false)
		}
		return nil, err
	}
	dst := dstRootOf(r.root)
	if !dstFSActive() || dst.epoch != dstFSEpoch() {
		// A Root from a dead run: refused like a closed handle, the identity
		// a closed Root and a leaked *File both surface (the File's
		// ErrFileClosing is converted by wrapErr; the Root path has no such
		// converter, so ErrClosed is returned directly). See dstRoot.epoch.
		r.root.decref()
		if dstFSActive() {
			dstCoarseDep(uintptr(unsafe.Pointer(r.root)), false)
		}
		return nil, ErrClosed
	}
	return dst, nil
}

func dstCoarseRootNamespaceDep(root *Root, r *dstRoot, write bool) {
	dstCoarseNamespaceDep(write)
	if r != nil && r.disk != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(r.disk)), write && r.disk.capped.Load())
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(root.root)), false)
}

func dstRootNameiLocked(r *dstRoot, name string, flags dstLookupFlags) (dstNameiRes, error) {
	return dstNameiLocked(name, dstNameiReq{
		disk:        r.disk,
		startDentry: r.dentry,
		rootCeiling: r.dentry,
		maxSymlinks: rootMaxSymlinks,
		flags:       flags,
	})
}

func dstRootOpenRoot(root *Root, name string) (*Root, error) {
	r, err := dstRootEnter(root)
	if err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, false)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupAssertFinalSlash)
	if errno != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: errno}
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
	return dstNewRoot(joinPath(root.Name(), name), node, nodeDentry, r.disk), nil
}

func dstRootOpenFile(root *Root, name string, flag int, perm FileMode) (*File, error) {
	r, err := dstRootEnter(root)
	if err != nil {
		return nil, &PathError{Op: "openat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, flag&(O_CREATE|O_TRUNC) != 0)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	wrap := func(e error) (*File, error) { return nil, &PathError{Op: "openat", Path: name, Err: e} }
	flagErrno := dstValidateOpenFlags(flag)
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if flagErrno != 0 {
		lookupFlags |= dstLookupDoInRootPreflight
	} else if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
		lookupFlags |= dstLookupNoFollow
	}
	res, errno := dstRootNameiLocked(r, name, lookupFlags)
	if errno != nil {
		return wrap(errno)
	}
	if flagErrno != 0 {
		if res.trailingSlash {
			if res.procAbs != "" {
				_, _, procErrno := dstProcStatDataAbs(res.procAbs)
				return wrap(procErrno)
			}
			if res.node == nil {
				return wrap(syscall.ENOENT)
			}
		}
		return wrap(flagErrno)
	}
	if res.procAbs != "" {
		f, procErr := dstProcOpenAbsFileLocked(joinPath(root.Name(), name), res.procAbs, flag, true, res.lastNorm)
		if procErr != nil {
			return wrap(procErr)
		}
		f.inRoot = true
		return f, nil
	}
	parentDentry, base, node, nodeDentry, trailingSlash := res.parentDentry, res.base, res.node, res.nodeDentry, res.trailingSlash
	accWrite := flag&(O_WRONLY|O_RDWR) != 0
	if node != nil {
		if errno := dstCheckExistingOpenLocked(node, flag); errno != 0 {
			return wrap(errno)
		}
	} else {
		if flag&O_CREATE == 0 {
			return wrap(syscall.ENOENT)
		}
		if trailingSlash {
			// The ROOTED create through a trailing slash is ENOENT, not the
			// plain path's EISDIR: openat2(2) (os.Root's resolver) rejects
			// the slash-asserted missing final component before open(2)'s
			// EISDIR arm is reached (host-probed: Root.OpenFile("missing/",
			// O_CREATE|O_WRONLY) is "no such file or directory").
			return wrap(syscall.ENOENT)
		}
		if parentDentry.isDeadLocked(r.disk.rootDentry) {
			// Creation in an rmdir'd directory (addressed through the captured
			// Root dentry) is ENOENT, as openat(2) answers on the host.
			return wrap(syscall.ENOENT)
		}
		if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
			return wrap(errno)
		}
		if r.disk.diskFullForCreate() {
			dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpCreate, 0, 0, 0, 0, name)
			return wrap(syscall.ENOSPC)
		}
		node = dstFSNewNode(r.disk, 0, perm)
		parent := parentDentry.node
		parent.attachEntryLocked(base, node)
		parent.touchModTimeLocked()
	}
	if flag&O_TRUNC != 0 && node.isRegular() {
		// Same rule as the plain-path open: Linux truncates even for
		// O_RDONLY|O_TRUNC, but on a character device the kernel ignores
		// O_TRUNC (handle_truncate runs for regular files only,
		// host-verified error-free) — and the device node has no pagecache
		// to truncate.
		if err := node.truncateLocked(0); err != nil {
			return wrap(err)
		}
	}
	osync, odsync := dstSyncModes(flag)
	d := &dstFile{
		node:   node,
		dentry: nodeDentry,
		disk:   r.disk,
		path:   joinPath(root.Name(), name),
		rd:     flag&O_WRONLY == 0,
		wr:     accWrite,
		app:    flag&O_APPEND != 0,
		osync:  osync,
		odsync: odsync,
	}
	f := dstNewFile(d, d.path)
	f.inRoot = true
	return f, nil
}

func dstRootStat(root *Root, name string, lstat bool) (FileInfo, error) {
	r, err := dstRootEnter(root)
	if err != nil {
		return nil, &PathError{Op: "statat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, false)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	flags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if lstat {
		flags |= dstLookupNoFollow
	}
	res, errno := dstRootNameiLocked(r, name, flags)
	if errno != nil {
		return nil, &PathError{Op: "statat", Path: name, Err: errno}
	}
	if res.procAbs != "" {
		fi, procErr := dstProcStatInfoAbsLocked(filepathlite.Base(name), res.procAbs)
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
	r, err := dstRootEnter(root)
	if err != nil {
		return "", &PathError{Op: "readlinkat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, false)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupAssertFinalSlash|dstLookupNoDentry|dstLookupAllowProc)
	if errno != nil {
		return "", &PathError{Op: "readlinkat", Path: name, Err: errno}
	}
	if res.procAbs != "" {
		target, procErr := dstProcReadlinkAbs(res.procAbs)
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
	r, err := dstRootEnter(root)
	if err != nil {
		return &LinkError{Op: "symlinkat", Old: oldname, New: newname, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	wrap := func(e error) error {
		return &LinkError{Op: "symlinkat", Old: oldname, New: newname, Err: e}
	}
	res, errno := dstRootNameiLocked(r, newname, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		return wrap(errno)
	}
	if res.trailingSlash && res.node == nil {
		return wrap(syscall.ENOENT)
	}
	if stringslite.IndexByte(oldname, 0) >= 0 {
		return wrap(syscall.EINVAL)
	}
	if errno := dstValidateSymlinkTarget(oldname); errno != 0 {
		return wrap(errno)
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	if node != nil {
		return wrap(syscall.EEXIST)
	}
	if parentDentry.isDeadLocked(r.disk.rootDentry) {
		return wrap(syscall.ENOENT)
	}
	if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return wrap(errno)
	}
	if r.disk.diskFullForCreate() {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpSymlink, 0, 0, 0, 0, newname)
		return wrap(syscall.ENOSPC)
	}
	parent := parentDentry.node
	parent.attachEntryLocked(base, dstFSNewSymlinkNode(r.disk, oldname))
	parent.touchModTimeLocked()
	return nil
}

func dstRootChmod(root *Root, name string, mode FileMode) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &PathError{Op: "chmodat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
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
	node.chmodLocked(mode)
	return nil
}

func dstRootChown(root *Root, op, name string, uid, gid int) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &PathError{Op: op, Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	flags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if op == "lchownat" {
		flags |= dstLookupNoFollow
	}
	res, errno := dstRootNameiLocked(r, name, flags)
	if errno != nil {
		return &PathError{Op: op, Path: name, Err: errno}
	}
	if res.procAbs != "" {
		if procErr := dstProcChownAbs(res.procAbs, uid, gid, op == "lchownat", true); procErr != nil {
			return &PathError{Op: op, Path: name, Err: procErr}
		}
		return nil
	}
	node := res.node
	if node == nil {
		return &PathError{Op: op, Path: name, Err: syscall.ENOENT}
	}
	if err := node.chownLocked(uid, gid); err != nil {
		return &PathError{Op: op, Path: name, Err: err}
	}
	return nil
}

func dstRootChtimes(root *Root, name string, atime, mtime time.Time) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &PathError{Op: "chtimesat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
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
	dstCoarseNodeRecord(node, true)
	if !mtime.IsZero() {
		node.modTime = mtime
	}
	_ = atime
	return nil
}

func dstRootMkdir(root *Root, name string, perm FileMode) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	// mkdirat(2) via rootMkdir (doInRootNoHandleTerminalSlash on Linux) never
	// follows a final symlink even when slashed, reporting any positive dentry
	// as EEXIST ahead of trailing-slash assertions.
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupNoFollowFinalSlash)
	if errno != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: errno}
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	if node != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.EEXIST}
	}
	if parentDentry.isDeadLocked(r.disk.rootDentry) {
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.ENOENT}
	}
	if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return &PathError{Op: "mkdirat", Path: name, Err: errno}
	}
	if r.disk.diskFullForCreate() {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpMkdir, 0, 0, 0, 0, name)
		return &PathError{Op: "mkdirat", Path: name, Err: syscall.ENOSPC}
	}
	parent := parentDentry.node
	parent.attachEntryLocked(base, dstFSNewNode(r.disk, ModeDir, perm))
	parent.touchModTimeLocked()
	return nil
}

func dstRootMkdirAll(root *Root, name string, perm FileMode) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &PathError{Op: "mkdirat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	_, err = dstNameiLocked(name, dstNameiReq{
		disk:        r.disk,
		startDentry: r.dentry,
		rootCeiling: r.dentry,
		maxSymlinks: rootMaxSymlinks,
		flags:       dstLookupCreateDirs,
		createPerm:  perm,
	})
	return err
}

func dstRootRemove(root *Root, name string) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &PathError{Op: "removeat", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		return &PathError{Op: "removeat", Path: name, Err: errno}
	}
	parent, base, node := res.parentNode, res.base, res.node
	if res.finalDot {
		return &PathError{Op: "removeat", Path: name, Err: syscall.EINVAL}
	}
	if node == nil {
		return &PathError{Op: "removeat", Path: name, Err: syscall.ENOENT}
	}
	if errno := parent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return &PathError{Op: "removeat", Path: name, Err: errno}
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
	r, err := dstRootEnter(root)
	if err != nil {
		return &PathError{Op: "RemoveAll", Path: name, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	res, errno := dstRootNameiLocked(r, name, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		if errno == syscall.ENOENT {
			return nil
		}
		return &PathError{Op: "RemoveAll", Path: name, Err: errno}
	}
	parent, base, node := res.parentNode, res.base, res.node
	if node == nil {
		return nil
	}
	if parent == nil {
		// A path such as "d/.." passes endsWithDot and resolves to the root
		// itself (base == "."): host doInRoot calls removeAllFrom(rootfd, "."),
		// which recursively removes entries inside the root (subject to DAC)
		// and then fails unlinkat(rootfd, ".", AT_REMOVEDIR) with EINVAL.
		return &PathError{Op: "RemoveAll", Path: name, Err: dstRemoveAllDotDirLocked(node, syscall.EINVAL)}
	}
	if err := dstRemoveAllFromLocked(parent, base); err != nil {
		return &PathError{Op: "RemoveAll", Path: name, Err: err}
	}
	return nil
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
//  5. renameat(2) itself: terminal "." EBUSY, missing old ENOENT,
//     same-node no-op, containment EINVAL, dir-over-file ENOTDIR.
func dstRootRename(root *Root, oldname, newname string) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	oldRes, errno := dstRootNameiLocked(r, oldname, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: errno}
	}
	oldParentDentry, oldBase, oldNode, oldTrailingSlash := oldRes.parentDentry, oldRes.base, oldRes.node, oldRes.trailingSlash
	if oldTrailingSlash && oldNode == nil {
		// The old walk lstats a slashed final: a missing source surfaces
		// there, before the new path is looked at.
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.ENOENT}
	}
	newRes, errno := dstRootNameiLocked(r, newname, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: errno}
	}
	newParentDentry, newBase, newNode, newTrailingSlash := newRes.parentDentry, newRes.base, newRes.node, newRes.trailingSlash
	if newTrailingSlash {
		// A slashed new final admits a missing component (the creating-
		// directory rule) but requires a directory SOURCE.
		if oldNode == nil {
			return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.ENOENT}
		}
		if !oldNode.isDir {
			return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.ENOTDIR}
		}
	}
	if newNode != nil && newNode.isDir {
		// The preamble: an existing-directory newname is EEXIST whenever
		// the old name resolves — with the host's one escape: equal names
		// referring to the same file skip the preamble and renameat
		// answers. The host compares the two FINAL components (after its
		// ".." restart rewrite, before any "." collapse), so the same
		// directory node reached with a literal-dot final on exactly one
		// side has DIFFERING finals, escapes the preamble, and renameat
		// refuses the dot EBUSY (host-probed: Rename("de","de/.") and
		// Rename("de/.","de") are EBUSY while Rename("de","de") and
		// Rename("de/.","de/.") are EEXIST). Distinct directory nodes
		// never share a final-agnostic identity (no hardlinked dirs), so
		// the escape fires only on same-node-differing-final shapes.
		if oldNode == nil {
			return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.ENOENT}
		}
		if newNode != oldNode || dstRootRenameFinal(oldRes) == dstRootRenameFinal(newRes) {
			return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.EEXIST}
		}
		// Same node, differing finals: fall through to renameat's ladder —
		// the terminal-dot arm below answers EBUSY (one side must carry
		// the dot for the finals to differ).
	}
	if oldRes.finalDot || newRes.finalDot {
		// renameat(2)'s terminal-"." refusal. A new-side "." always names
		// an existing directory, so the preamble above answers it first;
		// the arm is kept for both sides as renameat itself has it.
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.EBUSY}
	}
	if oldNode == nil {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.ENOENT}
	}
	if newNode == oldNode {
		return nil
	}
	if newParentDentry.isDeadLocked(r.disk.rootDentry) {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.ENOENT}
	}
	// newParentDentry is never nil here: only a root-resolving newname yields a
	// nil parent, and the root is a directory the preamble above always
	// answers (EEXIST, ENOENT, or the same-node escape into the dot arm).
	oldParent := oldParentDentry.node
	newParent := newParentDentry.node
	if oldNode.isDir && dstNodeContains(oldNode, newParent) {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.EINVAL}
	}
	if errno := oldParent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: errno}
	}
	if errno := newParent.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: errno}
	}
	if newNode != nil && oldNode.isDir {
		// newNode is a file here (directory targets were EEXIST above).
		return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: syscall.ENOTDIR}
	}
	if oldNode.isDir && oldParent != newParent {
		if errno := oldNode.checkPermLocked(dstPermWrite); errno != 0 {
			return &LinkError{Op: "renameat", Old: oldname, New: newname, Err: errno}
		}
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
// into linkat(2)) — host-probed on tmpfs: the shared rows match plain
// link(2) — old walk-class errors first (missing old ENOENT even with
// an existing new, slashed file old ENOTDIR), a positive new EEXIST
// beating the dir-old EPERM, a slashed MISSING new ENOENT, EPERM last
// — with ONE rooted divergence: a slashed EXISTING regular-file new
// answers ENOTDIR (the rooted walk asserts the slash against the
// final's type), where plain link(2) answers EEXIST.
func dstRootLink(root *Root, oldname, newname string) error {
	r, err := dstRootEnter(root)
	if err != nil {
		return &LinkError{Op: "linkat", Old: oldname, New: newname, Err: err}
	}
	defer root.root.decref()
	dstCoarseRootNamespaceDep(root, r, true)
	dstRootDelay(r)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	wrap := func(e error) error { return &LinkError{Op: "linkat", Old: oldname, New: newname, Err: e} }
	oldRes, errno := dstRootNameiLocked(r, oldname, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		return wrap(errno)
	}
	oldNode, oldTrailingSlash := oldRes.node, oldRes.trailingSlash
	if oldTrailingSlash && oldNode == nil {
		// doInRoot lstats a slashed final on oldname before walking newname.
		return wrap(syscall.ENOENT)
	}
	// Both doInRoot walks complete before linkat(2) inspects an unslashed
	// final oldname, so newname's walk/escape/slashed-final errors precede a
	// missing unslashed oldNode.
	newRes, errno := dstRootNameiLocked(r, newname, dstLookupNoFollow|dstLookupAssertFinalSlash)
	if errno != nil {
		return wrap(errno)
	}
	newParentDentry, newBase, newNode, newTrailingSlash := newRes.parentDentry, newRes.base, newRes.node, newRes.trailingSlash
	if newTrailingSlash && newNode == nil {
		return wrap(syscall.ENOENT)
	}
	if oldNode == nil {
		return wrap(syscall.ENOENT)
	}
	if newNode != nil {
		return wrap(syscall.EEXIST)
	}
	if newParentDentry.isDeadLocked(r.disk.rootDentry) {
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
