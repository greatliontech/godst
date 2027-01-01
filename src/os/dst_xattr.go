// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"internal/stringslite"
	"slices"
	"syscall"
	"unsafe"
)

// Extended attributes (xattrs) and special VFS metadata nodes (SYS_MKNOD /
// SYS_MKNODAT for S_IFIFO, S_IFSOCK, and S_IFREG) over the simulated per-host
// tree.

const (
	dstXattrCreate  = 0x1
	dstXattrReplace = 0x2
)

func dstCloneXattrs(src map[string][]byte) map[string][]byte {
	if len(src) == 0 {
		return nil
	}
	out := make(map[string][]byte, len(src))
	for k, v := range src {
		b := make([]byte, len(v))
		copy(b, v)
		out[k] = b
	}
	return out
}

// dstXattrCheckAccess enforces Linux fs/xattr.c xattr_permission followed by
// xattr_resolve_name for unprivileged simulated callers (uid=7777, gid=7777,
// zero capabilities). Callers have already verified mount/superblock EROFS via
// mnt.checkWriteLocked() on mutating operations.
func dstXattrCheckAccess(isRegOrDir, isProc, immutable, deadProcTask bool, ownerUID uint32, mode FileMode, wantWrite bool, name string) syscall.Errno {
	if wantWrite && immutable {
		return syscall.EPERM
	}
	switch {
	case stringslite.HasPrefix(name, "security."):
		if wantWrite {
			return syscall.EPERM
		}
		if isProc {
			return syscall.EOPNOTSUPP
		}
		if name == "security." {
			return syscall.EINVAL
		}
		return syscall.ENODATA
	case stringslite.HasPrefix(name, "system."):
		return syscall.EOPNOTSUPP
	case stringslite.HasPrefix(name, "trusted."):
		if wantWrite {
			return syscall.EPERM
		}
		return syscall.ENODATA
	case stringslite.HasPrefix(name, "user."):
		if !isRegOrDir {
			if wantWrite {
				return syscall.EPERM
			}
			return syscall.ENODATA
		}
	}
	if deadProcTask {
		return syscall.ESRCH
	}
	var wantPerm FileMode
	if wantWrite {
		if ownerUID == dstSimUID {
			wantPerm = dstPermWrite
		} else {
			wantPerm = 0o002
		}
	} else {
		if ownerUID == dstSimUID {
			wantPerm = dstPermRead
		} else {
			wantPerm = 0o004
		}
	}
	if mode&wantPerm != wantPerm {
		return syscall.EACCES
	}
	if isProc {
		return syscall.EOPNOTSUPP
	}
	if name == "user." {
		return syscall.EINVAL
	}
	if !stringslite.HasPrefix(name, "user.") {
		return syscall.EOPNOTSUPP
	}
	return 0
}

func dstProcXattrTargetRes(res dstNameiRes, checkTaskPerm bool) (isRegOrDir, immutable, deadProcTask bool, ownerUID uint32, mode FileMode) {
	entry := *res.procEntry
	deadTask := checkTaskPerm && entry.kind == dstProcEntryTaskDir && !dstProcObserveTaskAlive(entry.fdDirHost, entry.fdDirPID, entry.fdDirProc)
	return entry.kind != dstProcEntrySymlink, entry.immutable, deadTask, entry.ownerUID, entry.permMode
}

func dstNodeSetxattrLocked(node *dstFSNode, mnt *dstVFSMount, name string, val []byte, flags int) syscall.Errno {
	if errno := mnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	dstCoarseNodeRecord(node, false)
	isRegOrDir := node.isRegular() || node.isDir
	if errno := dstXattrCheckAccess(isRegOrDir, false, false, false, node.uid, node.mode, true, name); errno != 0 {
		return errno
	}
	dstCoarseNodeRecord(node, true)
	_, exists := node.xattrs[name]
	if flags&dstXattrReplace != 0 && !exists {
		return syscall.ENODATA
	}
	if flags&dstXattrCreate != 0 && exists {
		return syscall.EEXIST
	}
	if node.xattrs == nil {
		node.xattrs = make(map[string][]byte)
	}
	valCopy := make([]byte, len(val))
	copy(valCopy, val)
	name = dstCloneKernelString(name)
	node.xattrs[name] = valCopy
	return 0
}

func dstNodeGetxattrLocked(node *dstFSNode, name string) ([]byte, syscall.Errno) {
	dstCoarseNodeRecord(node, false)
	isRegOrDir := node.isRegular() || node.isDir
	if errno := dstXattrCheckAccess(isRegOrDir, false, false, false, node.uid, node.mode, false, name); errno != 0 {
		return nil, errno
	}
	val, exists := node.xattrs[name]
	if !exists {
		return nil, syscall.ENODATA
	}
	out := make([]byte, len(val))
	copy(out, val)
	return out, 0
}

func dstNodeListxattrLocked(node *dstFSNode) []byte {
	dstCoarseNodeRecord(node, false)
	if len(node.xattrs) == 0 {
		return nil
	}
	keys := make([]string, 0, len(node.xattrs))
	total := 0
	for k := range node.xattrs {
		keys = append(keys, k)
		total += len(k) + 1
	}
	slices.Sort(keys)
	out := make([]byte, 0, total)
	for _, k := range keys {
		out = append(out, k...)
		out = append(out, 0)
	}
	return out
}

func dstNodeRemovexattrLocked(node *dstFSNode, mnt *dstVFSMount, name string) syscall.Errno {
	if errno := mnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	dstCoarseNodeRecord(node, false)
	isRegOrDir := node.isRegular() || node.isDir
	if errno := dstXattrCheckAccess(isRegOrDir, false, false, false, node.uid, node.mode, true, name); errno != 0 {
		return errno
	}
	dstCoarseNodeRecord(node, true)
	if _, exists := node.xattrs[name]; !exists {
		return syscall.ENODATA
	}
	delete(node.xattrs, name)
	if len(node.xattrs) == 0 {
		node.xattrs = nil
	}
	return 0
}

func dstEnterXattrFD(fd int, nodeWrite bool) (node *dstFSNode, mnt *dstVFSMount, leave func(), procUID uint32, procMode FileMode, isRegOrDir, isPseudo bool, errno syscall.Errno, handled bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return nil, nil, nil, 0, 0, false, false, errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		b.coarseRecordAfterDep(false, nodeWrite)
		b.diskDelay()
		if err := b.enter(); err != nil {
			return nil, nil, nil, 0, 0, false, false, dstFDErr(err), true
		}
		return b.node, b.mnt, b.leave, 0, 0, false, false, 0, true
	case *dstPipeEnd:
		b.coarseStateStep(nil, false, true)
		if b.p.node == nil {
			if err := b.enter(); err != nil {
				return nil, nil, nil, 0, 0, false, false, dstFDErr(err), true
			}
			dstKernelRaceAcquire(unsafe.Pointer(&b.p.metaSync))
			mode := b.p.mode
			b.p.mu.Unlock()
			return nil, nil, nil, dstSimUID, mode, false, true, 0, true
		}
		if dstFSActive() {
			dstCoarseNodeRecord(b.p.node, nodeWrite)
		}
		b.diskDelay()
		if err := b.enter(); err != nil {
			return nil, nil, nil, 0, 0, false, false, dstFDErr(err), true
		}
		dstFS.mu.Lock()
		if cerr := b.mnt.checkConnectedLocked(false); cerr != 0 {
			dstFS.mu.Unlock()
			b.p.mu.Unlock()
			return nil, nil, nil, 0, 0, false, false, cerr, true
		}
		return b.p.node, b.mnt, func() {
			dstFS.mu.Unlock()
			b.p.mu.Unlock()
		}, 0, 0, false, false, 0, true
	default:
		pf := entry.backend.(*dstProcFile)
		pf.coarseStep(false, true)
		pf.mu.Lock()
		if !pf.liveLocked() {
			pf.acquireCloseSyncLocked()
			pf.mu.Unlock()
			return nil, nil, nil, 0, 0, false, false, syscall.EBADF, true
		}
		uid, mode := pf.permModeLocked()
		pf.mu.Unlock()
		return nil, nil, nil, uid, mode, true, true, 0, true
	}
}

func dstAnonPipeXattrAccess(ap *dstPipe, wantWrite bool, name string) syscall.Errno {
	return dstXattrCheckAccess(false, true, false, false, dstSimUID, ap.readMode(), wantWrite, name)
}

func dstSetxattr(path, name string, val []byte, flags int, nofollow bool) (syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if nofollow {
		lookupFlags |= dstLookupNoFollow
	}
	dstCoarsePathDep(path, true)
	dstDiskDelayPathFlags(path, lookupFlags&dstLookupNoFollow)
	dstFS.mu.Lock()
	dstFSRoll()
	res, err := dstFSNameiHereFlagsLocked(path, lookupFlags)
	if err != nil {
		dstFS.mu.Unlock()
		return err.(syscall.Errno), true
	}
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		return dstAnonPipeXattrAccess(ap, true, name), true
	}
	defer dstFS.mu.Unlock()
	if res.procAbs != "" {
		isRegOrDir, imm, deadTask, uid, mode := dstProcXattrTargetRes(res, false)
		return dstXattrCheckAccess(isRegOrDir, true, imm, deadTask, uid, mode, true, name), true
	}
	if res.node == nil {
		return syscall.ENOENT, true
	}
	return dstNodeSetxattrLocked(res.node, res.mnt, name, val, flags), true
}

func dstFsetxattr(fd int, name string, val []byte, flags int) (syscall.Errno, bool) {
	node, mnt, leave, procUID, procMode, isRegOrDir, isPseudo, errno, handled := dstEnterXattrFD(fd, true)
	if !handled || errno != 0 {
		return errno, handled
	}
	if isPseudo {
		return dstXattrCheckAccess(isRegOrDir, true, false, false, procUID, procMode, true, name), true
	}
	defer leave()
	return dstNodeSetxattrLocked(node, mnt, name, val, flags), true
}

func dstGetxattr(path, name string, nofollow bool) ([]byte, syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if nofollow {
		lookupFlags |= dstLookupNoFollow
	}
	dstCoarsePathDep(path, false)
	dstDiskDelayPathFlags(path, lookupFlags&dstLookupNoFollow)
	dstFS.mu.Lock()
	dstFSRoll()
	res, err := dstFSNameiHereFlagsLocked(path, lookupFlags)
	if err != nil {
		dstFS.mu.Unlock()
		return nil, err.(syscall.Errno), true
	}
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		return nil, dstAnonPipeXattrAccess(ap, false, name), true
	}
	defer dstFS.mu.Unlock()
	if res.procAbs != "" {
		checkPerm := !stringslite.HasPrefix(name, "security.") && !stringslite.HasPrefix(name, "system.") && !stringslite.HasPrefix(name, "trusted.")
		isRegOrDir, imm, deadTask, uid, mode := dstProcXattrTargetRes(res, checkPerm)
		return nil, dstXattrCheckAccess(isRegOrDir, true, imm, deadTask, uid, mode, false, name), true
	}
	if res.node == nil {
		return nil, syscall.ENOENT, true
	}
	val, errno := dstNodeGetxattrLocked(res.node, name)
	return val, errno, true
}

func dstFgetxattr(fd int, name string) ([]byte, syscall.Errno, bool) {
	node, _, leave, procUID, procMode, isRegOrDir, isPseudo, errno, handled := dstEnterXattrFD(fd, false)
	if !handled || errno != 0 {
		return nil, errno, handled
	}
	if isPseudo {
		return nil, dstXattrCheckAccess(isRegOrDir, true, false, false, procUID, procMode, false, name), true
	}
	defer leave()
	val, xerr := dstNodeGetxattrLocked(node, name)
	return val, xerr, true
}

func dstListxattr(path string, nofollow bool) ([]byte, syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if nofollow {
		lookupFlags |= dstLookupNoFollow
	}
	dstCoarsePathDep(path, false)
	dstDiskDelayPathFlags(path, lookupFlags&dstLookupNoFollow)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, err := dstFSNameiHereFlagsLocked(path, lookupFlags)
	if err != nil {
		return nil, err.(syscall.Errno), true
	}
	if res.procAbs != "" || res.anonPipe != nil {
		return nil, 0, true
	}
	if res.node == nil {
		return nil, syscall.ENOENT, true
	}
	return dstNodeListxattrLocked(res.node), 0, true
}

func dstFlistxattr(fd int) ([]byte, syscall.Errno, bool) {
	node, _, leave, _, _, _, isPseudo, errno, handled := dstEnterXattrFD(fd, false)
	if !handled || errno != 0 {
		return nil, errno, handled
	}
	if isPseudo {
		return nil, 0, true
	}
	defer leave()
	return dstNodeListxattrLocked(node), 0, true
}

func dstRemovexattr(path, name string, nofollow bool) (syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if nofollow {
		lookupFlags |= dstLookupNoFollow
	}
	dstCoarsePathDep(path, true)
	dstDiskDelayPathFlags(path, lookupFlags&dstLookupNoFollow)
	dstFS.mu.Lock()
	dstFSRoll()
	res, err := dstFSNameiHereFlagsLocked(path, lookupFlags)
	if err != nil {
		dstFS.mu.Unlock()
		return err.(syscall.Errno), true
	}
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		return dstAnonPipeXattrAccess(ap, true, name), true
	}
	defer dstFS.mu.Unlock()
	if res.procAbs != "" {
		isRegOrDir, imm, deadTask, uid, mode := dstProcXattrTargetRes(res, false)
		return dstXattrCheckAccess(isRegOrDir, true, imm, deadTask, uid, mode, true, name), true
	}
	if res.node == nil {
		return syscall.ENOENT, true
	}
	return dstNodeRemovexattrLocked(res.node, res.mnt, name), true
}

func dstFremovexattr(fd int, name string) (syscall.Errno, bool) {
	node, mnt, leave, procUID, procMode, isRegOrDir, isPseudo, errno, handled := dstEnterXattrFD(fd, true)
	if !handled || errno != 0 {
		return errno, handled
	}
	if isPseudo {
		return dstXattrCheckAccess(isRegOrDir, true, false, false, procUID, procMode, true, name), true
	}
	defer leave()
	return dstNodeRemovexattrLocked(node, mnt, name), true
}

// dstProbeDirFDStart snapshots an already-looked-up virtual dirfd handle's
// starting (vfsmount, dentry) or /proc directory handle for SlowDisk preflight
// outside dstFS.mu without recording DPOR dependencies or yielding.
func dstProbeDirFDStart(dirFile *dstFile, dirProc *dstProcFile) (start dstPath, startProc *dstProcFile, ok bool) {
	if dirProc != nil {
		dirProc.mu.Lock()
		defer dirProc.mu.Unlock()
		if !dirProc.liveLocked() || !dirProc.isDir {
			return dstPath{}, nil, false
		}
		return dstPath{mnt: dirProc.mnt}, dirProc, true
	}
	dirFile.mu.Lock()
	defer dirFile.mu.Unlock()
	if dirFile.closed || !dstFSActive() || dirFile.epoch != dstFSEpoch() || dirFile.node == nil || !dirFile.node.isDir {
		return dstPath{}, nil, false
	}
	return dstPath{mnt: dirFile.mnt, dentry: dirFile.dentry}, nil, true
}

// dstLockDirFDStart validates an already-looked-up virtual dirfd handle (when
// useDirFD is true) after any SlowDisk sleep and acquires dstFS.mu in canonical
// lock order (f.mu -> dstFS.mu). When locked is true, the caller owns dstFS.mu
// and must unlock it.
func dstLockDirFDStart(dirFile *dstFile, dirProc *dstProcFile, useDirFD, isAbs bool) (disk *dstFSDisk, start dstPath, startProc *dstProcFile, locked bool, errno syscall.Errno) {
	if !useDirFD {
		dstFS.mu.Lock()
		dstFSRoll()
		disk = dstFSDiskHere()
		start = dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}
		if !isAbs {
			start = dstFSCwdHere()
		}
		return disk, start, nil, true, 0
	}
	if dirProc != nil {
		dirProc.mu.Lock()
		if !dirProc.liveLocked() {
			dirProc.acquireCloseSyncLocked()
			dirProc.mu.Unlock()
			return nil, dstPath{}, nil, false, syscall.EBADF
		}
		dstFS.mu.Lock()
		dstFSRoll()
		disk = dstFSDiskHere()
		mnt := dirProc.mnt
		dirProc.mu.Unlock()
		return disk, dstPath{mnt: mnt}, dirProc, true, 0
	}
	dirFile.mu.Lock()
	if dirFile.closed || !dstFSActive() || dirFile.epoch != dstFSEpoch() || dirFile.node == nil {
		if dirFile.closed && dstFSActive() && dirFile.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&dirFile.closeSync))
		}
		dirFile.mu.Unlock()
		return nil, dstPath{}, nil, false, syscall.EBADF
	}
	dstFS.mu.Lock()
	dstFSRoll()
	if errno := dirFile.mnt.checkConnectedLocked(false); errno != 0 {
		dstFS.mu.Unlock()
		dirFile.mu.Unlock()
		return nil, dstPath{}, nil, false, errno
	}
	if !dirFile.node.isDir {
		dstFS.mu.Unlock()
		dirFile.mu.Unlock()
		return nil, dstPath{}, nil, false, syscall.ENOTDIR
	}
	disk = dstFSDiskHere()
	start = dstPath{mnt: dirFile.mnt, dentry: dirFile.dentry}
	dirFile.mu.Unlock()
	return disk, start, nil, true, 0
}

// dstSysMknodat implements split-safe SYS_MKNOD and SYS_MKNODAT inside a
// simulation bubble across AT_FDCWD and virtual directory descriptors
// (including O_PATH directory descriptors).
func dstSysMknodat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32, dev uint64) (syscall.Errno, bool) {
	_ = dev
	if pathErr != 0 {
		return pathErr, true
	}
	if path == "" {
		dstCoarseDep(dstCoarseNamespaceID(), false)
		return syscall.ENOENT, true
	}
	isAbs := path[0] == '/'
	if !isAbs && !useCwd && !inVirtRange {
		return 0, false
	}
	useDirFD := !isAbs && !useCwd
	dstCoarseDep(dstCoarseNamespaceID(), true)
	var dirFile *dstFile
	var dirProc *dstProcFile
	if !isAbs {
		if useCwd {
			dstCoarseRecord(dstCoarseCwdID(), false)
		} else {
			dstCoarseRecord(dstCoarseFDID(dirfd), false)
			entry, ok := dstFDLookupCurrent(dirfd)
			if !ok {
				return syscall.EBADF, true
			}
			switch b := entry.backend.(type) {
			case *dstProcFile:
				dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
				if !b.isDir {
					return syscall.ENOTDIR, true
				}
				dirProc = b
			case *dstPipeEnd:
				dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
				b.p.mu.Lock()
				cerr := b.checkMountConnectedLocked()
				b.p.mu.Unlock()
				if cerr != 0 {
					return cerr, true
				}
				return syscall.ENOTDIR, true
			default:
				dirFile = entry.backend.(*dstFile)
				dstCoarseRecord(uintptr(unsafe.Pointer(dirFile)), false)
			}
		}
	}

	const mknodLookupFlags = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount | dstLookupAllowProc
	if dstDiskSlow.Load() {
		var dirStart dstPath
		var dirStartProc *dstProcFile
		var dirStartOK bool
		if useDirFD {
			dstKernelSectionEnter()
			dirStart, dirStartProc, dirStartOK = dstProbeDirFDStart(dirFile, dirProc)
			dstKernelSectionExit()
		}
		dstDiskDelayCheck(func(d *dstFSDisk) bool {
			start := dstPath{mnt: d.rootMnt, dentry: d.rootDentry}
			var startProc *dstProcFile
			if !isAbs {
				if useCwd {
					start = dstFSCwdHere()
				} else {
					if !dirStartOK {
						return true
					}
					if dirStartProc != nil {
						start = dirStart
						startProc = dirStartProc
					} else {
						if dirStart.mnt.isDisconnectedLocked(false) != 0 {
							return true
						}
						start = dirStart
					}
				}
			}
			res, _ := dstNameiLocked(path, dstNameiReq{
				disk:        d,
				start:       start,
				startProc:   startProc,
				maxSymlinks: dstMaxSymlinks,
				flags:       dstLookupProbe | mknodLookupFlags,
			})
			return dstResIsNonDisk(res, start.mnt)
		})
	}

	disk, start, startProc, locked, ferr := dstLockDirFDStart(dirFile, dirProc, useDirFD, isAbs)
	if !locked {
		return ferr, true
	}
	defer dstFS.mu.Unlock()

	res, err := dstNameiLocked(path, dstNameiReq{
		disk:        disk,
		start:       start,
		startProc:   startProc,
		maxSymlinks: dstMaxSymlinks,
		flags:       mknodLookupFlags,
	})
	if err != nil {
		return err.(syscall.Errno), true
	}
	if res.procAbs != "" {
		if res.procEntry == nil {
			return syscall.ENOENT, true
		}
		return syscall.EEXIST, true
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	if !res.lastNorm || node != nil {
		return syscall.EEXIST, true
	}
	if res.trailingSlash {
		return syscall.ENOENT, true
	}
	if errno := res.parentMnt.checkWriteLocked(); errno != 0 {
		return errno, true
	}
	if parentDentry.isDeadLocked() {
		return syscall.ENOENT, true
	}
	if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
		return errno, true
	}

	var typ FileMode
	switch mode & syscall.S_IFMT {
	case syscall.S_IFCHR, syscall.S_IFBLK:
		return syscall.EPERM, true
	case syscall.S_IFIFO:
		typ = ModeNamedPipe
	case syscall.S_IFSOCK:
		typ = ModeSocket
	case 0, syscall.S_IFREG:
		typ = 0
	}

	sb := disk.rootSB
	if res.parentMnt != nil && res.parentMnt.sb != nil {
		sb = res.parentMnt.sb
	}
	sb.recordCapDepLocked(false)
	if sb.diskFullForCreate(0) {
		dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpMknod, 0, 0, 0, 0, path)
		return syscall.ENOSPC, true
	}

	parent := parentDentry.node
	parent.attachEntryLocked(base, dstFSNewNodeWithSB(disk, sb, typ, dstFileModeFromPOSIX(mode)))
	parent.touchModTimeLocked()
	return 0, true
}
