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
func dstXattrCheckAccess(isRegOrDir, isProc, immutable bool, ownerUID uint32, mode FileMode, wantWrite bool, name string) syscall.Errno {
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

func dstProcCheckAncestors(trimmed string) syscall.Errno {
	for i := len("/proc") + 1; i < len(trimmed); i++ {
		if trimmed[i] != '/' {
			continue
		}
		prefix := trimmed[:i]
		if dstProcLeafExists(prefix) {
			return syscall.ENOTDIR
		}
		if !dstProcDirExists(prefix) {
			return syscall.ENOENT
		}
	}
	return 0
}

func dstProcXattrTarget(procAbs string, nofollow bool) (isRegOrDir, immutable bool, ownerUID uint32, mode FileMode, errno syscall.Errno) {
	trimmed := procAbs
	for len(trimmed) > 0 && trimmed[len(trimmed)-1] == '/' {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if errno := dstProcCheckAncestors(trimmed); errno != 0 {
		return false, false, 0, 0, errno
	}
	trailingSlash := len(trimmed) != len(procAbs)

	if trimmed == "/proc/mounts" {
		// nofollow without trailing slash stops at the root-owned procfs symlink.
		return false, false, 0, ModeSymlink | ModePerm, 0
	}
	if trimmed == "/proc/self" || trimmed == "/proc/thread-self" {
		if nofollow && !trailingSlash {
			return false, false, dstSimUID, ModeSymlink | ModePerm, 0
		}
		// Followed /proc/self resolves to /proc/<pid>, which carries S_IMMUTABLE on Linux.
		return true, true, dstSimUID, ModeDir | 0o555, 0
	}
	if trimmed == "/proc/self/ns/pid" {
		if trailingSlash {
			return false, false, 0, 0, syscall.ENOTDIR
		}
		if nofollow {
			return false, false, dstSimUID, ModeSymlink | ModePerm, 0
		}
		// Magic link target is an immutable root-owned S_IFREG|0444 nsfs inode.
		return true, true, 0, 0o444, 0
	}
	if dstProcDirExists(trimmed) {
		const prefix = "/proc/"
		if stringslite.HasPrefix(trimmed, prefix) {
			rest := trimmed[len(prefix):]
			if rest != "" && stringslite.IndexByte(rest, '/') < 0 {
				return true, true, dstSimUID, ModeDir | 0o555, 0
			}
		}
		return true, false, 0, ModeDir | 0o555, 0
	}
	if dstProcLeafExists(trimmed) {
		if trailingSlash {
			return false, false, 0, 0, syscall.ENOTDIR
		}
		owner, _ := dstProcLeafOwner(trimmed)
		return true, false, owner, 0o444, 0
	}
	return false, false, 0, 0, syscall.ENOENT
}

func dstNodeSetxattrLocked(node *dstFSNode, mnt *dstVFSMount, name string, val []byte, flags int) syscall.Errno {
	if errno := mnt.checkWriteLocked(); errno != 0 {
		return errno
	}
	dstCoarseNodeRecord(node, false)
	isRegOrDir := node.isRegular() || node.isDir
	if errno := dstXattrCheckAccess(isRegOrDir, false, false, node.uid, node.mode, true, name); errno != 0 {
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
	if errno := dstXattrCheckAccess(isRegOrDir, false, false, node.uid, node.mode, false, name); errno != 0 {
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
	if errno := dstXattrCheckAccess(isRegOrDir, false, false, node.uid, node.mode, true, name); errno != 0 {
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

func dstEnterXattrFD(fd int, nodeWrite bool) (f *dstFile, procUID uint32, isProc bool, errno syscall.Errno, handled bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return nil, 0, false, errno, handled
	}
	if tf, ok := entry.backend.(*dstFile); ok {
		tf.coarseRecordAfterDep(false, nodeWrite)
		tf.diskDelay()
		if err := tf.enter(); err != nil {
			return nil, 0, false, dstFDErr(err), true
		}
		return tf, 0, false, 0, true
	}
	pf := entry.backend.(*dstProcFile)
	dstCoarseRecord(uintptr(unsafe.Pointer(pf)), false)
	pf.mu.Lock()
	uid := pf.ownerUID
	pf.mu.Unlock()
	return nil, uid, true, 0, true
}

func dstSetxattr(path, name string, val []byte, flags int, nofollow bool) (syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if nofollow {
		lookupFlags |= dstLookupNoFollow
	}
	dstCoarsePathDep(path, true)
	dstDiskDelayPathFlags(path, lookupFlags&dstLookupNoFollow)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, err := dstFSNameiHereFlagsLocked(path, lookupFlags)
	if err != nil {
		return err.(syscall.Errno), true
	}
	if res.procAbs != "" {
		isRegOrDir, imm, uid, mode, errno := dstProcXattrTarget(res.procAbs, nofollow && !res.finalDot)
		if errno != 0 {
			return errno, true
		}
		return dstXattrCheckAccess(isRegOrDir, true, imm, uid, mode, true, name), true
	}
	if res.node == nil {
		return syscall.ENOENT, true
	}
	return dstNodeSetxattrLocked(res.node, res.mnt, name, val, flags), true
}

func dstFsetxattr(fd int, name string, val []byte, flags int) (syscall.Errno, bool) {
	f, procUID, isProc, errno, handled := dstEnterXattrFD(fd, true)
	if !handled || errno != 0 {
		return errno, handled
	}
	if isProc {
		return dstXattrCheckAccess(true, true, false, procUID, 0o444, true, name), true
	}
	defer f.leave()
	return dstNodeSetxattrLocked(f.node, f.mnt, name, val, flags), true
}

func dstGetxattr(path, name string, nofollow bool) ([]byte, syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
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
	if res.procAbs != "" {
		isRegOrDir, imm, uid, mode, errno := dstProcXattrTarget(res.procAbs, nofollow && !res.finalDot)
		if errno != 0 {
			return nil, errno, true
		}
		return nil, dstXattrCheckAccess(isRegOrDir, true, imm, uid, mode, false, name), true
	}
	if res.node == nil {
		return nil, syscall.ENOENT, true
	}
	val, errno := dstNodeGetxattrLocked(res.node, name)
	return val, errno, true
}

func dstFgetxattr(fd int, name string) ([]byte, syscall.Errno, bool) {
	f, procUID, isProc, errno, handled := dstEnterXattrFD(fd, false)
	if !handled || errno != 0 {
		return nil, errno, handled
	}
	if isProc {
		return nil, dstXattrCheckAccess(true, true, false, procUID, 0o444, false, name), true
	}
	defer f.leave()
	val, xerr := dstNodeGetxattrLocked(f.node, name)
	return val, xerr, true
}

func dstListxattr(path string, nofollow bool) ([]byte, syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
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
	if res.procAbs != "" {
		if _, _, _, _, errno := dstProcXattrTarget(res.procAbs, nofollow && !res.finalDot); errno != 0 {
			return nil, errno, true
		}
		return nil, 0, true
	}
	if res.node == nil {
		return nil, syscall.ENOENT, true
	}
	return dstNodeListxattrLocked(res.node), 0, true
}

func dstFlistxattr(fd int) ([]byte, syscall.Errno, bool) {
	f, _, isProc, errno, handled := dstEnterXattrFD(fd, false)
	if !handled || errno != 0 {
		return nil, errno, handled
	}
	if isProc {
		return nil, 0, true
	}
	defer f.leave()
	return dstNodeListxattrLocked(f.node), 0, true
}

func dstRemovexattr(path, name string, nofollow bool) (syscall.Errno, bool) {
	lookupFlags := dstLookupAssertFinalSlash | dstLookupAllowProc
	if nofollow {
		lookupFlags |= dstLookupNoFollow
	}
	dstCoarsePathDep(path, true)
	dstDiskDelayPathFlags(path, lookupFlags&dstLookupNoFollow)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, err := dstFSNameiHereFlagsLocked(path, lookupFlags)
	if err != nil {
		return err.(syscall.Errno), true
	}
	if res.procAbs != "" {
		isRegOrDir, imm, uid, mode, errno := dstProcXattrTarget(res.procAbs, nofollow && !res.finalDot)
		if errno != 0 {
			return errno, true
		}
		return dstXattrCheckAccess(isRegOrDir, true, imm, uid, mode, true, name), true
	}
	if res.node == nil {
		return syscall.ENOENT, true
	}
	return dstNodeRemovexattrLocked(res.node, res.mnt, name), true
}

func dstFremovexattr(fd int, name string) (syscall.Errno, bool) {
	f, procUID, isProc, errno, handled := dstEnterXattrFD(fd, true)
	if !handled || errno != 0 {
		return errno, handled
	}
	if isProc {
		return dstXattrCheckAccess(true, true, false, procUID, 0o444, true, name), true
	}
	defer f.leave()
	return dstNodeRemovexattrLocked(f.node, f.mnt, name), true
}

// dstProbeMknodEntryStart snapshots an already-looked-up virtual dirfd handle's
// starting (vfsmount, dentry) for SlowDisk preflight outside dstFS.mu without
// recording DPOR dependencies or yielding.
func dstProbeMknodEntryStart(tf *dstFile) (dstPath, bool) {
	tf.mu.Lock()
	defer tf.mu.Unlock()
	if tf.closed || !dstFSActive() || tf.epoch != dstFSEpoch() || tf.node == nil || !tf.node.isDir {
		return dstPath{}, false
	}
	return dstPath{mnt: tf.mnt, dentry: tf.dentry}, true
}

// dstLockMknodStart validates an already-looked-up virtual dirfd handle (when
// !isAbs && !useCwd) after any SlowDisk sleep and acquires dstFS.mu in
// canonical lock order (f.mu -> dstFS.mu). When locked is true, the caller owns
// dstFS.mu and must unlock it.
func dstLockMknodStart(tf *dstFile, useCwd, isAbs bool) (disk *dstFSDisk, start dstPath, locked bool, errno syscall.Errno) {
	if isAbs || useCwd {
		dstFS.mu.Lock()
		dstFSRoll()
		disk = dstFSDiskHere()
		start = dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}
		if !isAbs {
			start = dstFSCwdHere()
		}
		return disk, start, true, 0
	}
	tf.mu.Lock()
	if tf.closed || !dstFSActive() || tf.epoch != dstFSEpoch() || tf.node == nil {
		if tf.closed && dstFSActive() && tf.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&tf.closeSync))
		}
		tf.mu.Unlock()
		return nil, dstPath{}, false, syscall.EBADF
	}
	dstFS.mu.Lock()
	dstFSRoll()
	if errno := tf.mnt.checkConnectedLocked(false); errno != 0 {
		dstFS.mu.Unlock()
		tf.mu.Unlock()
		return nil, dstPath{}, false, errno
	}
	if !tf.node.isDir {
		dstFS.mu.Unlock()
		tf.mu.Unlock()
		return nil, dstPath{}, false, syscall.ENOTDIR
	}
	disk = dstFSDiskHere()
	start = dstPath{mnt: tf.mnt, dentry: tf.dentry}
	tf.mu.Unlock()
	return disk, start, true, 0
}

// dstSysMknodat implements split-safe SYS_MKNOD and SYS_MKNODAT inside a
// simulation bubble across AT_FDCWD and virtual directory descriptors.
func dstSysMknodat(dirfd int, useCwd bool, path string, mode uint32, dev uint64) (syscall.Errno, bool) {
	_ = dev
	if path == "" {
		dstCoarseDep(dstCoarseNamespaceID(), false)
		return syscall.ENOENT, true
	}
	isAbs := path[0] == '/'
	dstCoarseDep(dstCoarseNamespaceID(), true)
	var dirFile *dstFile
	if !isAbs {
		if useCwd {
			dstCoarseRecord(dstCoarseCwdID(), false)
		} else {
			dstCoarseRecord(dstCoarseFDID(dirfd), false)
			entry, ok := dstFDLookupCurrent(dirfd)
			if !ok {
				return syscall.EBADF, true
			}
			if pf, isProc := entry.backend.(*dstProcFile); isProc {
				dstCoarseRecord(uintptr(unsafe.Pointer(pf)), false)
				return syscall.ENOTDIR, true
			}
			dirFile = entry.backend.(*dstFile)
			dstCoarseRecord(uintptr(unsafe.Pointer(dirFile)), false)
		}
	}

	const mknodLookupFlags = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount | dstLookupAllowProc
	if dstDiskSlow.Load() {
		var dirStart dstPath
		var dirStartOK bool
		if !isAbs && !useCwd {
			dstKernelSectionEnter()
			dirStart, dirStartOK = dstProbeMknodEntryStart(dirFile)
			dstKernelSectionExit()
		}
		dstDiskDelayCheck(func(d *dstFSDisk) bool {
			start := dstPath{mnt: d.rootMnt, dentry: d.rootDentry}
			if !isAbs {
				if useCwd {
					start = dstFSCwdHere()
				} else {
					if !dirStartOK || dirStart.mnt.isDisconnectedLocked(false) != 0 {
						return true
					}
					start = dirStart
				}
			}
			res, _ := dstNameiLocked(path, dstNameiReq{
				disk:        d,
				start:       start,
				maxSymlinks: dstMaxSymlinks,
				flags:       dstLookupProbe | mknodLookupFlags,
			})
			return dstResIsNonDisk(res, start.mnt)
		})
	}

	disk, start, locked, ferr := dstLockMknodStart(dirFile, useCwd, isAbs)
	if !locked {
		return ferr, true
	}
	defer dstFS.mu.Unlock()

	res, err := dstNameiLocked(path, dstNameiReq{
		disk:        disk,
		start:       start,
		maxSymlinks: dstMaxSymlinks,
		flags:       mknodLookupFlags,
	})
	if err != nil {
		return err.(syscall.Errno), true
	}
	if res.procAbs != "" {
		trimmed := res.procAbs
		for len(trimmed) > 0 && trimmed[len(trimmed)-1] == '/' {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if errno := dstProcCheckAncestors(trimmed); errno != 0 {
			return errno, true
		}
		if dstProcDirExists(trimmed) || dstProcLeafExists(trimmed) {
			return syscall.EEXIST, true
		}
		return syscall.ENOENT, true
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
