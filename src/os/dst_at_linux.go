// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"syscall"
	"time"
	"unsafe"
)

const (
	dstAtSymlinkNoFollow = 0x100
	dstAtEaccess         = 0x200
	dstAtRemoveDir       = 0x200
	dstAtSymlinkFollow   = 0x400
	dstAtNoAutomount     = 0x800
	dstAtEmptyPath       = 0x1000
	dstAtStatxSyncType   = 0x6000
	dstStatxReservedMask = 0x80000000
	dstStatxBasicAndMnt  = 0x17ff
	dstStatxAttrMntRoot  = 0x2000
	dstRenameNoreplace   = 0x1

	dstUtimeNow  int64 = (1 << 30) - 1
	dstUtimeOmit int64 = (1 << 30) - 2

	dstAccessExec  uint32 = 0x1
	dstAccessWrite uint32 = 0x2
	dstAccessRead  uint32 = 0x4
)

type dstStatxTimestamp struct {
	sec      int64
	nsec     uint32
	reserved int32
}

type dstStatx struct {
	mask           uint32
	blksize        uint32
	attributes     uint64
	nlink          uint32
	uid            uint32
	gid            uint32
	mode           uint16
	spare0         uint16
	ino            uint64
	size           uint64
	blocks         uint64
	attributesMask uint64
	atime          dstStatxTimestamp
	btime          dstStatxTimestamp
	ctime          dstStatxTimestamp
	mtime          dstStatxTimestamp
	rdevMajor      uint32
	rdevMinor      uint32
	devMajor       uint32
	devMinor       uint32
	mntID          uint64
	dioMemAlign    uint32
	dioOffsetAlign uint32
	subvol         uint64
	atomicWriteMin uint32
	atomicWriteMax uint32
	atomicWriteSeg uint32
	dioReadAlign   uint32
	spare3         [9]uint64
}

var _ [256]byte = [unsafe.Sizeof(dstStatx{})]byte{}

// dstAtAnchor holds a looked-up virtual descriptor backend for *at operations.
type dstAtAnchor struct {
	file *dstFile
	pipe *dstPipeEnd
	proc *dstProcFile
}

type dstAtSnap struct {
	hasFD    bool
	live     bool
	file     *dstFile
	pipe     *dstPipeEnd
	proc     *dstProcFile
	mnt      *dstVFSMount
	dentry   *dstFSDentry
	node     *dstFSNode
	anonPipe *dstPipe
}

func dstIsHostDirFD(dirfd int, inVirtRange bool) bool {
	return dirfd >= 0 && !inVirtRange
}

func dstAtLookupFD(dirfd int) (dstAtAnchor, syscall.Errno) {
	if dirfd < 0 {
		return dstAtAnchor{}, syscall.EBADF
	}
	dstCoarseRecord(dstCoarseFDID(dirfd), false)
	entry, ok := dstFDLookupCurrent(dirfd)
	if !ok {
		return dstAtAnchor{}, syscall.EBADF
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		return dstAtAnchor{file: b}, 0
	case *dstPipeEnd:
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		return dstAtAnchor{pipe: b}, 0
	default:
		pf := entry.backend.(*dstProcFile)
		dstCoarseRecord(uintptr(unsafe.Pointer(pf)), false)
		return dstAtAnchor{proc: pf}, 0
	}
}

func (a dstAtAnchor) diskDelay() {
	if a.file != nil {
		a.file.diskDelayMode(true)
	} else if a.pipe != nil {
		a.pipe.diskDelay()
	}
}

func (a dstAtAnchor) snap(acquireCloseRace bool) dstAtSnap {
	if a.file != nil {
		f := a.file
		f.mu.Lock()
		live := !f.closed && dstFSActive() && f.epoch == dstFSEpoch() && f.node != nil
		if !live && acquireCloseRace && f.closed && dstFSActive() && f.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&f.closeSync))
		}
		var mnt *dstVFSMount
		var dentry *dstFSDentry
		var node *dstFSNode
		if live {
			mnt, dentry, node = f.mnt, f.dentry, f.node
		}
		f.mu.Unlock()
		return dstAtSnap{hasFD: true, live: live, file: f, mnt: mnt, dentry: dentry, node: node}
	}
	if a.pipe != nil {
		pe := a.pipe
		pe.p.mu.Lock()
		live := !pe.closed && dstFSActive() && pe.p.epoch == dstFSEpoch()
		if !live && acquireCloseRace && pe.closed && dstFSActive() && pe.p.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&pe.closeSync))
		}
		var mnt *dstVFSMount
		var dentry *dstFSDentry
		var node *dstFSNode
		var ap *dstPipe
		if live {
			if pe.p.node != nil {
				mnt, dentry, node = pe.mnt, pe.dentry, pe.p.node
			} else {
				ap = pe.p
			}
		}
		pe.p.mu.Unlock()
		return dstAtSnap{hasFD: true, live: live, pipe: pe, mnt: mnt, dentry: dentry, node: node, anonPipe: ap}
	}
	if a.proc != nil {
		pf := a.proc
		pf.mu.Lock()
		live := pf.liveLocked()
		if !live && acquireCloseRace {
			pf.acquireCloseSyncLocked()
		}
		var mnt *dstVFSMount
		if live {
			mnt = pf.mnt
		}
		pf.mu.Unlock()
		return dstAtSnap{hasFD: true, live: live, proc: pf, mnt: mnt}
	}
	return dstAtSnap{}
}

func (s dstAtSnap) toStartProbeLocked(disk *dstFSDisk, useCwd, needStart bool) (start dstPath, startProc *dstProcFile, ok bool) {
	if !needStart {
		return dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}, nil, true
	}
	if useCwd {
		return dstFSCwdHere(), nil, true
	}
	if !s.live {
		return dstPath{}, nil, false
	}
	if s.proc != nil {
		if !s.proc.isDir {
			return dstPath{}, nil, false
		}
		return dstPath{mnt: s.mnt}, s.proc, true
	}
	if s.mnt != nil && s.mnt.isDisconnectedLocked(false) != 0 {
		return dstPath{}, nil, false
	}
	if s.node == nil || !s.node.isDir {
		return dstPath{}, nil, false
	}
	return dstPath{mnt: s.mnt, dentry: s.dentry}, nil, true
}

func (s dstAtSnap) toStartLocked(disk *dstFSDisk, useCwd, needStart bool) (start dstPath, startProc *dstProcFile, errno syscall.Errno) {
	if !needStart {
		return dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}, nil, 0
	}
	if useCwd {
		return dstFSCwdHere(), nil, 0
	}
	if !s.live {
		return dstPath{}, nil, syscall.EBADF
	}
	if s.proc != nil {
		if !s.proc.isDir {
			return dstPath{}, nil, syscall.ENOTDIR
		}
		return dstPath{mnt: s.mnt}, s.proc, 0
	}
	if s.mnt != nil {
		if cerr := s.mnt.checkConnectedLocked(false); cerr != 0 {
			return dstPath{}, nil, cerr
		}
	}
	if s.node == nil || !s.node.isDir {
		return dstPath{}, nil, syscall.ENOTDIR
	}
	return dstPath{mnt: s.mnt, dentry: s.dentry}, nil, 0
}

func (s dstAtSnap) toEmptyResLocked(useCwd bool) (dstNameiRes, syscall.Errno) {
	if useCwd {
		cwd := dstFSCwdHere()
		if cerr := cwd.mnt.checkConnectedLocked(false); cerr != 0 {
			return dstNameiRes{}, cerr
		}
		cwd.mnt.touchLookupLocked(false)
		return dstNameiRes{
			base:        cwd.dentry.name,
			mnt:         cwd.mnt,
			node:        cwd.dentry.node,
			nodeDentry:  cwd.dentry,
			isMountRoot: cwd.mnt != nil && cwd.dentry == cwd.mnt.root,
		}, 0
	}
	if !s.live {
		return dstNameiRes{}, syscall.EBADF
	}
	if s.proc != nil {
		if s.mnt != nil {
			s.mnt.touchLookupLocked(false)
		}
		entry := dstProcEntryFromFile(s.proc)
		return dstNameiRes{
			mnt:         s.mnt,
			procAbs:     s.proc.canonicalPath,
			procEntry:   &entry,
			isMountRoot: s.proc.canonicalPath == "/proc",
		}, 0
	}
	if s.anonPipe != nil {
		return dstNameiRes{anonPipe: s.anonPipe}, 0
	}
	if s.mnt != nil {
		if cerr := s.mnt.checkConnectedLocked(false); cerr != 0 {
			return dstNameiRes{}, cerr
		}
		s.mnt.touchLookupLocked(false)
	}
	baseName := "/"
	if s.dentry != nil && s.dentry.name != "" {
		baseName = s.dentry.name
	}
	return dstNameiRes{
		base:        baseName,
		mnt:         s.mnt,
		node:        s.node,
		nodeDentry:  s.dentry,
		isMountRoot: s.mnt != nil && s.dentry != nil && s.dentry == s.mnt.root,
	}, 0
}

func dstAtResolveEmptyAfterDep(dirfd int, useCwd, delayDisk bool) (*dstFSDisk, dstNameiRes, bool, syscall.Errno) {
	var anc dstAtAnchor
	if useCwd {
		dstCoarseRecord(dstCoarseCwdID(), false)
	} else {
		var errno syscall.Errno
		anc, errno = dstAtLookupFD(dirfd)
		if errno != 0 {
			return nil, dstNameiRes{}, false, errno
		}
		if delayDisk {
			anc.diskDelay()
		}
	}
	dstKernelSectionEnter()
	snap := anc.snap(true)
	dstFS.mu.Lock()
	dstKernelSectionExit()
	dstFSRoll()
	disk := dstFSDiskHere()
	res, errno := snap.toEmptyResLocked(useCwd)
	if errno != 0 {
		dstFS.mu.Unlock()
		return nil, dstNameiRes{}, false, errno
	}
	return disk, res, true, 0
}

func dstAtResolvePathAfterDep(dirfd int, useCwd, needStart bool, path string, lookupFlags dstLookupFlags, resFlags uint8, skipSlowDisk bool) (*dstFSDisk, dstNameiRes, bool, syscall.Errno, bool) {
	var anc dstAtAnchor
	if needStart {
		if useCwd {
			dstCoarseRecord(dstCoarseCwdID(), false)
		} else {
			var errno syscall.Errno
			anc, errno = dstAtLookupFD(dirfd)
			if errno != 0 {
				return nil, dstNameiRes{}, false, errno, true
			}
			if anc.proc != nil && !anc.proc.isDir {
				return nil, dstNameiRes{}, false, syscall.ENOTDIR, true
			}
		}
	}
	if !skipSlowDisk && dstDiskSlow.Load() {
		var probeSnap dstAtSnap
		if needStart && !useCwd {
			dstKernelSectionEnter()
			probeSnap = anc.snap(false)
			dstKernelSectionExit()
		}
		dstDiskDelayCheck(func(d *dstFSDisk) bool {
			start, startProc, ok := probeSnap.toStartProbeLocked(d, useCwd, needStart)
			if !ok {
				return true
			}
			res, _ := dstNameiLocked(path, dstNameiReq{
				disk:        d,
				start:       start,
				startProc:   startProc,
				maxSymlinks: dstMaxSymlinks,
				flags:       dstLookupProbe | lookupFlags,
				resolve:     resFlags,
			})
			return dstResIsNonDisk(res, start.mnt)
		})
	}
	dstKernelSectionEnter()
	snap := anc.snap(true)
	dstFS.mu.Lock()
	dstKernelSectionExit()
	dstFSRoll()
	disk := dstFSDiskHere()
	start, startProc, sErr := snap.toStartLocked(disk, useCwd, needStart)
	if sErr != 0 {
		dstFS.mu.Unlock()
		return nil, dstNameiRes{}, false, sErr, true
	}
	res, err := dstNameiLocked(path, dstNameiReq{
		disk:        disk,
		start:       start,
		startProc:   startProc,
		maxSymlinks: dstMaxSymlinks,
		flags:       lookupFlags,
		resolve:     resFlags,
	})
	if err != nil {
		dstFS.mu.Unlock()
		if e, ok := err.(syscall.Errno); ok {
			return nil, dstNameiRes{}, false, e, true
		}
		return nil, dstNameiRes{}, false, 0, false
	}
	return disk, res, true, 0, true
}

// dstAtResolveSingle is the single canonical *at anchor and path resolution
// kernel shared across openat, mknodat, stat, statx, faccessat, fchmodat,
// utimensat, fchownat, readlinkat, symlinkat, unlinkat, and mkdirat. When
// locked is true, the caller owns dstFS.mu and must unlock it.
func dstAtResolveSingle(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, allowEmpty bool, lookupFlags dstLookupFlags, resFlags uint8, mutates, skipSlowDisk bool) (*dstFSDisk, dstNameiRes, bool, syscall.Errno, bool) {
	if pathErr != 0 {
		return nil, dstNameiRes{}, false, pathErr, true
	}
	if path == "" {
		if !allowEmpty {
			dstCoarseDep(dstCoarseNamespaceID(), false)
			return nil, dstNameiRes{}, false, syscall.ENOENT, true
		}
		if dstIsHostDirFD(dirfd, inVirtRange) {
			return nil, dstNameiRes{}, false, 0, false
		}
		dstCoarseDep(dstCoarseNamespaceID(), mutates)
		disk, res, locked, errno := dstAtResolveEmptyAfterDep(dirfd, useCwd, mutates && !skipSlowDisk)
		return disk, res, locked, errno, true
	}
	isAbs := path[0] == '/'
	needStart := !isAbs || resFlags&dstResolveInRoot != 0
	if !(resFlags&dstResolveBeneath != 0 && isAbs) && needStart && dstIsHostDirFD(dirfd, inVirtRange) {
		return nil, dstNameiRes{}, false, 0, false
	}
	dstCoarseDep(dstCoarseNamespaceID(), mutates)
	return dstAtResolvePathAfterDep(dirfd, useCwd, needStart, path, lookupFlags, resFlags, skipSlowDisk)
}

// dstAtResolveDual is the single canonical dual-anchor *at resolution kernel
// shared by linkat and renameat2, preserving Linux old-before-new error
// precedence while executing both lookups and the namespace mutation atomically
// under one dstFS.mu critical section.
func dstAtResolveDual(
	olddirfd int, oldUseCwd, oldInVirtRange bool, oldpath string, oldPathErr syscall.Errno, allowOldEmpty bool, oldFlags dstLookupFlags, checkOld func(dstNameiRes) syscall.Errno,
	newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr syscall.Errno, newFlags dstLookupFlags,
) (*dstFSDisk, dstNameiRes, dstNameiRes, bool, syscall.Errno, bool) {
	oldIsAbs := len(oldpath) > 0 && oldpath[0] == '/'
	oldNeedStart := oldPathErr == 0 && ((oldpath == "" && allowOldEmpty) || (oldpath != "" && !oldIsAbs))
	newIsAbs := len(newpath) > 0 && newpath[0] == '/'
	newNeedStart := newPathErr == 0 && newpath != "" && !newIsAbs
	if (oldNeedStart && dstIsHostDirFD(olddirfd, oldInVirtRange)) || (newNeedStart && dstIsHostDirFD(newdirfd, newInVirtRange)) {
		return nil, dstNameiRes{}, dstNameiRes{}, false, 0, false
	}
	if oldPathErr != 0 {
		return nil, dstNameiRes{}, dstNameiRes{}, false, oldPathErr, true
	}
	if oldpath == "" && !allowOldEmpty {
		dstCoarseDep(dstCoarseNamespaceID(), false)
		return nil, dstNameiRes{}, dstNameiRes{}, false, syscall.ENOENT, true
	}

	dstCoarseDep(dstCoarseNamespaceID(), true)
	var oldAnc, newAnc dstAtAnchor
	if oldNeedStart {
		if oldUseCwd {
			dstCoarseRecord(dstCoarseCwdID(), false)
		} else {
			var errno syscall.Errno
			oldAnc, errno = dstAtLookupFD(olddirfd)
			if errno != 0 {
				return nil, dstNameiRes{}, dstNameiRes{}, false, errno, true
			}
			if oldpath != "" && oldAnc.proc != nil && !oldAnc.proc.isDir {
				return nil, dstNameiRes{}, dstNameiRes{}, false, syscall.ENOTDIR, true
			}
		}
	}
	var newLookupErr syscall.Errno
	if newNeedStart {
		if newUseCwd {
			dstCoarseRecord(dstCoarseCwdID(), false)
		} else {
			newAnc, newLookupErr = dstAtLookupFD(newdirfd)
		}
	}

	if dstDiskSlow.Load() {
		dstKernelSectionEnter()
		oldProbe := oldAnc.snap(false)
		newProbe := newAnc.snap(false)
		dstKernelSectionExit()
		dstDiskDelayCheck(func(d *dstFSDisk) bool {
			if oldpath == "" {
				emptyRes, e := oldProbe.toEmptyResLocked(oldUseCwd)
				if e != 0 {
					return true
				}
				if !dstResIsNonDisk(emptyRes, emptyRes.mnt) {
					return false
				}
			} else {
				oStart, oProc, ok := oldProbe.toStartProbeLocked(d, oldUseCwd, oldNeedStart)
				if !ok {
					return true
				}
				oRes, oErr := dstNameiLocked(oldpath, dstNameiReq{
					disk:        d,
					start:       oStart,
					startProc:   oProc,
					maxSymlinks: dstMaxSymlinks,
					flags:       dstLookupProbe | oldFlags,
				})
				if !dstResIsNonDisk(oRes, oStart.mnt) {
					return false
				}
				if oErr != nil || (checkOld != nil && checkOld(oRes) != 0) {
					return true
				}
			}
			if newPathErr != 0 || newpath == "" || newLookupErr != 0 {
				return true
			}
			nStart, nProc, ok := newProbe.toStartProbeLocked(d, newUseCwd, newNeedStart)
			if !ok {
				return true
			}
			nRes, _ := dstNameiLocked(newpath, dstNameiReq{
				disk:        d,
				start:       nStart,
				startProc:   nProc,
				maxSymlinks: dstMaxSymlinks,
				flags:       dstLookupProbe | newFlags,
			})
			return dstResIsNonDisk(nRes, nStart.mnt)
		})
	}

	dstKernelSectionEnter()
	oldSnap := oldAnc.snap(true)
	var newSnap dstAtSnap
	if newNeedStart && !newUseCwd && newLookupErr == 0 {
		newSnap = newAnc.snap(true)
	}
	dstFS.mu.Lock()
	dstKernelSectionExit()
	dstFSRoll()
	disk := dstFSDiskHere()

	var oldRes dstNameiRes
	if oldpath == "" {
		var e syscall.Errno
		oldRes, e = oldSnap.toEmptyResLocked(oldUseCwd)
		if e != 0 {
			dstFS.mu.Unlock()
			return nil, dstNameiRes{}, dstNameiRes{}, false, e, true
		}
	} else {
		oStart, oProc, oErr := oldSnap.toStartLocked(disk, oldUseCwd, oldNeedStart)
		if oErr != 0 {
			dstFS.mu.Unlock()
			return nil, dstNameiRes{}, dstNameiRes{}, false, oErr, true
		}
		var err error
		oldRes, err = dstNameiLocked(oldpath, dstNameiReq{
			disk:        disk,
			start:       oStart,
			startProc:   oProc,
			maxSymlinks: dstMaxSymlinks,
			flags:       oldFlags,
		})
		if err != nil {
			dstFS.mu.Unlock()
			return nil, dstNameiRes{}, dstNameiRes{}, false, err.(syscall.Errno), true
		}
	}
	if checkOld != nil {
		if cErr := checkOld(oldRes); cErr != 0 {
			dstFS.mu.Unlock()
			return nil, dstNameiRes{}, dstNameiRes{}, false, cErr, true
		}
	}

	if newPathErr != 0 {
		dstFS.mu.Unlock()
		return nil, dstNameiRes{}, dstNameiRes{}, false, newPathErr, true
	}
	if newpath == "" {
		dstFS.mu.Unlock()
		return nil, dstNameiRes{}, dstNameiRes{}, false, syscall.ENOENT, true
	}
	if newLookupErr != 0 {
		dstFS.mu.Unlock()
		return nil, dstNameiRes{}, dstNameiRes{}, false, newLookupErr, true
	}
	nStart, nProc, nErr := newSnap.toStartLocked(disk, newUseCwd, newNeedStart)
	if nErr != 0 {
		dstFS.mu.Unlock()
		return nil, dstNameiRes{}, dstNameiRes{}, false, nErr, true
	}
	newRes, err := dstNameiLocked(newpath, dstNameiReq{
		disk:        disk,
		start:       nStart,
		startProc:   nProc,
		maxSymlinks: dstMaxSymlinks,
		flags:       newFlags,
	})
	if err != nil {
		dstFS.mu.Unlock()
		return nil, dstNameiRes{}, dstNameiRes{}, false, err.(syscall.Errno), true
	}
	return disk, oldRes, newRes, true, 0, true
}

// ---------------------------------------------------------------------------
// Split-safe *at and metadata/namespace trap handlers.

func dstSysFstatat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, stat *syscall.Stat_t, flags int) (syscall.Errno, bool) {
	const allowed = dstAtSymlinkNoFollow | dstAtNoAutomount | dstAtEmptyPath | dstAtStatxSyncType
	if flags&^allowed != 0 {
		return syscall.EINVAL, true
	}
	lf := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if flags&dstAtSymlinkNoFollow != 0 {
		lf |= dstLookupNoFollow
	}
	_, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, flags&dstAtEmptyPath != 0, lf, 0, false, path == "")
	if !handled || !locked {
		return errno, handled
	}
	dfi, sErr := dstStatValResConsumeLocked("", res)
	if sErr != 0 {
		return sErr, true
	}
	if stat == nil {
		return syscall.EFAULT, true
	}
	dstFillStatFromInfo(stat, &dfi)
	return 0, true
}

func dstSysStatx(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags int, mask uint32, buf *[256]byte) (syscall.Errno, bool) {
	const allowed = dstAtSymlinkNoFollow | dstAtNoAutomount | dstAtEmptyPath | dstAtStatxSyncType
	if flags&^allowed != 0 || flags&dstAtStatxSyncType == dstAtStatxSyncType || mask&dstStatxReservedMask != 0 {
		return syscall.EINVAL, true
	}
	lf := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if flags&dstAtSymlinkNoFollow != 0 {
		lf |= dstLookupNoFollow
	}
	disk, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, flags&dstAtEmptyPath != 0, lf, 0, false, path == "")
	if !handled || !locked {
		return errno, handled
	}
	isMntRoot := res.isMountRoot
	var mntID uint64
	if res.anonPipe != nil {
		mntID = uint64(disk.pipeMntID)
	} else if res.mnt != nil {
		mntID = uint64(res.mnt.id)
	}
	dfi, sErr := dstStatValResConsumeLocked("", res)
	if sErr != 0 {
		return sErr, true
	}
	if buf == nil {
		return syscall.EFAULT, true
	}
	var st syscall.Stat_t
	dstFillStatFromInfo(&st, &dfi)
	sx := dstStatx{
		mask:           dstStatxBasicAndMnt,
		blksize:        4096,
		nlink:          uint32(st.Nlink),
		uid:            dfi.uid,
		gid:            dfi.gid,
		mode:           uint16(st.Mode),
		size:           uint64(dfi.size),
		attributesMask: dstStatxAttrMntRoot,
		mntID:          mntID,
	}
	if isMntRoot {
		sx.attributes = dstStatxAttrMntRoot
	}
	if dfi.hasTree {
		sx.ino = dfi.ino
		sx.blocks = uint64(dfi.blocks)
		sx.devMajor = 0
		sx.devMinor = dfi.devMinor
	}
	if dfi.mode&ModeCharDevice != 0 {
		sx.rdevMajor = 1
		sx.rdevMinor = 3
	}
	if !dfi.modTime.IsZero() {
		ts := dstStatxTimestamp{
			sec:  dfi.modTime.Unix(),
			nsec: uint32(dfi.modTime.Nanosecond()),
		}
		sx.atime = ts
		sx.ctime = ts
		sx.mtime = ts
	}
	*buf = *(*[256]byte)(unsafe.Pointer(&sx))
	return 0, true
}

func dstCheckModeDAC(ownerUID uint32, permMode FileMode, wantRWX uint32) syscall.Errno {
	var shift uint
	if ownerUID == dstSimUID {
		shift = 6
	}
	if (uint32(permMode>>shift)&7)&wantRWX != wantRWX {
		return syscall.EACCES
	}
	return 0
}

func dstSysFaccessat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32, flags int) (syscall.Errno, bool) {
	const allowed = dstAtSymlinkNoFollow | dstAtEaccess | dstAtEmptyPath
	if flags&^allowed != 0 || mode&^7 != 0 {
		return syscall.EINVAL, true
	}
	lf := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if flags&dstAtSymlinkNoFollow != 0 {
		lf |= dstLookupNoFollow
	}
	_, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, flags&dstAtEmptyPath != 0, lf, 0, false, path == "")
	if !handled || !locked {
		return errno, handled
	}
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		if mode == 0 {
			return 0, true
		}
		return dstCheckModeDAC(dstSimUID, ap.readMode(), mode), true
	}
	defer dstFS.mu.Unlock()
	if res.procAbs != "" {
		return dstProcCheckEntryPerm(*res.procEntry, mode), true
	}
	node := res.node
	if node == nil {
		return syscall.ENOENT, true
	}
	if mode == 0 {
		dstCoarseNodeRecord(node, false)
		return 0, true
	}
	checkRO := mode&0x2 != 0 && node.hasDiskWritePermTarget()
	if checkRO {
		sb := node.sb
		if res.mnt != nil && res.mnt.sb != nil {
			sb = res.mnt.sb
		}
		if sb != nil {
			dstCoarseRecord(uintptr(unsafe.Pointer(sb)), false)
			if sb.readonly {
				return syscall.EROFS, true
			}
		}
	}
	dstCoarseNodeRecord(node, false)
	if dacErr := dstCheckModeDAC(node.uid, node.mode, mode); dacErr != 0 {
		return dacErr, true
	}
	if checkRO {
		if roErr := res.mnt.checkWriteLocked(); roErr != 0 {
			return roErr, true
		}
	}
	return 0, true
}

func dstSysChdir(path string, pathErr syscall.Errno) (syscall.Errno, bool) {
	if pathErr != 0 {
		return pathErr, true
	}
	if path == "" {
		dstCoarseDep(dstCoarseNamespaceID(), false)
		return syscall.ENOENT, true
	}
	dstCoarseDep(dstCoarseNamespaceID(), false)
	dstCoarseRecord(dstCoarseCwdID(), true)
	dstDiskDelayPath(path)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()
	res, err := dstFSNameiHereFlagsLocked(path, dstLookupAssertFinalSlash|dstLookupAllowProc)
	if err != nil {
		return err.(syscall.Errno), true
	}
	return dstChdirResLocked(res)
}

func dstSysFchdir(fd int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookupMode(fd, true)
	if !handled || errno != 0 {
		return errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		return dstFDErr(b.chdirForState(nil, true)), true
	case *dstPipeEnd:
		return dstFDErr(b.chdirForState(nil, true)), true
	default:
		err := entry.backend.(*dstProcFile).chdirForState(nil, true)
		if err == dstErrUnsupportedFS {
			return 0, false
		}
		return dstFDErr(err), true
	}
}

func dstSysGetcwd(out []byte, hasBuf bool, reqSize uintptr) (int, syscall.Errno, bool) {
	dstCoarseDep(dstCoarseCwdID(), false)
	dstCoarseRecord(dstCoarseNamespaceID(), false)
	dstFS.mu.Lock()
	dstFSRoll()
	p, ok := dstGetwdStringLocked()
	dstFS.mu.Unlock()
	if !ok {
		return -1, syscall.ENOENT, true
	}
	need := uintptr(len(p) + 1)
	if need > 4096 {
		return -1, syscall.ENAMETOOLONG, true
	}
	if reqSize < need {
		return -1, syscall.ERANGE, true
	}
	if !hasBuf {
		return -1, syscall.EFAULT, true
	}
	copy(out, p)
	out[len(p)] = 0
	return int(need), 0, true
}

func dstSysFchmodat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32, flags int) (syscall.Errno, bool) {
	const allowed = dstAtSymlinkNoFollow | dstAtEmptyPath
	if flags&^allowed != 0 {
		return syscall.EINVAL, true
	}
	lf := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if flags&dstAtSymlinkNoFollow != 0 {
		lf |= dstLookupNoFollow
	}
	_, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, flags&dstAtEmptyPath != 0, lf, 0, true, false)
	if !handled || !locked {
		return errno, handled
	}
	return dstChmodResConsumeLocked(res, dstFileModeFromPOSIX(mode)), true
}

func dstSysFchmod(fd int, mode uint32) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	fmode := dstFileModeFromPOSIX(mode)
	switch b := entry.backend.(type) {
	case *dstFile:
		return dstFDErr(b.chmodForState(nil, fmode, true)), true
	case *dstPipeEnd:
		return dstFDErr(b.chmodForState(nil, fmode, true)), true
	default:
		return dstFDErr(entry.backend.(*dstProcFile).chmodForState(nil, fmode, true)), true
	}
}

func dstValidUtimeNsec(nsec int64) bool {
	return nsec == dstUtimeNow || nsec == dstUtimeOmit || (nsec >= 0 && nsec < 1e9)
}

func dstCheckUtimesPerm(immutable bool, ownerUID uint32, permMode FileMode, hasTimes bool, nsec0, nsec1 int64) syscall.Errno {
	if immutable {
		return syscall.EPERM
	}
	if ownerUID == dstSimUID {
		return 0
	}
	bothNow := !hasTimes || (nsec0 == dstUtimeNow && nsec1 == dstUtimeNow)
	if !bothNow {
		return syscall.EPERM
	}
	return dstCheckModeDAC(ownerUID, permMode, dstAccessWrite)
}

func dstApplyNodeUtimesLocked(node *dstFSNode, hasTimes bool, sec1, nsec1 int64) {
	dstCoarseNodeRecord(node, true)
	if !hasTimes || nsec1 == dstUtimeNow {
		node.modTime = time.Now()
	} else if nsec1 != dstUtimeOmit {
		node.modTime = time.Unix(sec1, nsec1)
	}
}

func dstApplyPipeUtimes(ap *dstPipe, hasTimes bool, sec1, nsec1 int64) {
	if !hasTimes || nsec1 == dstUtimeNow {
		ap.setCtime(time.Now())
	} else if nsec1 != dstUtimeOmit {
		ap.setCtime(time.Unix(sec1, nsec1))
	}
}

func dstFutimensFD(fd int, hasTimes bool, sec0, nsec0, sec1, nsec1 int64, flags int) (syscall.Errno, bool) {
	if flags != 0 {
		return syscall.EINVAL, true
	}
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	if hasTimes && (!dstValidUtimeNsec(nsec0) || !dstValidUtimeNsec(nsec1)) {
		return syscall.EINVAL, true
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		b.coarseRecordAfterDep(false, true)
		b.diskDelay()
		if err := b.enter(); err != nil {
			return dstFDErr(err), true
		}
		defer b.leave()
		if roErr := b.mnt.checkWriteLocked(); roErr != 0 {
			return roErr, true
		}
		dstApplyNodeUtimesLocked(b.node, hasTimes, sec1, nsec1)
		return 0, true
	case *dstPipeEnd:
		b.coarseStateStep(nil, true, true)
		b.diskDelay()
		if err := b.enter(); err != nil {
			return dstFDErr(err), true
		}
		if b.p.node == nil {
			b.p.mu.Unlock()
			dstApplyPipeUtimes(b.p, hasTimes, sec1, nsec1)
			return 0, true
		}
		defer b.p.mu.Unlock()
		dstFS.mu.Lock()
		defer dstFS.mu.Unlock()
		if cErr := b.mnt.checkConnectedLocked(false); cErr != 0 {
			return cErr, true
		}
		if roErr := b.mnt.checkWriteLocked(); roErr != 0 {
			return roErr, true
		}
		dstApplyNodeUtimesLocked(b.p.node, hasTimes, sec1, nsec1)
		return 0, true
	default:
		pf := entry.backend.(*dstProcFile)
		pf.coarseStep(false, true)
		if err := pf.enter(); err != nil {
			return dstFDErr(err), true
		}
		dstFS.mu.Lock()
		uid, perm := pf.permModeLocked()
		imm := pf.immutable
		dstFS.mu.Unlock()
		pf.leave()
		return dstCheckUtimesPerm(imm, uid, perm, hasTimes, nsec0, nsec1), true
	}
}

func dstSysUtimensat(dirfd int, useCwd, inVirtRange, pathIsNull bool, path string, pathErr syscall.Errno, hasTimes bool, sec0, nsec0, sec1, nsec1 int64, flags int) (syscall.Errno, bool) {
	if pathIsNull && dstIsHostDirFD(dirfd, inVirtRange) {
		return 0, false
	}
	if !pathIsNull && pathErr == 0 && dstIsHostDirFD(dirfd, inVirtRange) {
		if (path == "" && flags&dstAtEmptyPath != 0) || (path != "" && path[0] != '/') {
			return 0, false
		}
	}
	if hasTimes && nsec0 == dstUtimeOmit && nsec1 == dstUtimeOmit {
		return 0, true
	}
	const allowed = dstAtSymlinkNoFollow | dstAtEmptyPath
	if flags&^allowed != 0 {
		return syscall.EINVAL, true
	}
	if pathIsNull {
		if useCwd {
			return syscall.EFAULT, true
		}
		return dstFutimensFD(dirfd, hasTimes, sec0, nsec0, sec1, nsec1, flags)
	}
	lf := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if flags&dstAtSymlinkNoFollow != 0 {
		lf |= dstLookupNoFollow
	}
	_, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, flags&dstAtEmptyPath != 0, lf, 0, true, false)
	if !handled || !locked {
		return errno, handled
	}
	if res.anonPipe != nil {
		ap := res.anonPipe
		dstFS.mu.Unlock()
		if hasTimes && (!dstValidUtimeNsec(nsec0) || !dstValidUtimeNsec(nsec1)) {
			return syscall.EINVAL, true
		}
		dstApplyPipeUtimes(ap, hasTimes, sec1, nsec1)
		return 0, true
	}
	defer dstFS.mu.Unlock()
	if res.procAbs == "" && res.node == nil {
		return syscall.ENOENT, true
	}
	if hasTimes && (!dstValidUtimeNsec(nsec0) || !dstValidUtimeNsec(nsec1)) {
		return syscall.EINVAL, true
	}
	if roErr := res.mnt.checkWriteLocked(); roErr != 0 {
		return roErr, true
	}
	if res.procAbs != "" {
		entry := *res.procEntry
		return dstCheckUtimesPerm(entry.immutable, entry.ownerUID, entry.permMode, hasTimes, nsec0, nsec1), true
	}
	dstApplyNodeUtimesLocked(res.node, hasTimes, sec1, nsec1)
	return 0, true
}

func dstSysFchownat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, uid, gid, flags int) (syscall.Errno, bool) {
	const allowed = dstAtSymlinkNoFollow | dstAtEmptyPath
	if flags&^allowed != 0 {
		return syscall.EINVAL, true
	}
	lf := dstLookupAssertFinalSlash | dstLookupAllowProc | dstLookupNoDentry
	if flags&dstAtSymlinkNoFollow != 0 {
		lf |= dstLookupNoFollow
	}
	_, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, flags&dstAtEmptyPath != 0, lf, 0, true, false)
	if !handled || !locked {
		return errno, handled
	}
	return dstChownResConsumeLocked(res, uid, gid), true
}

func dstSysFchown(fd, uid, gid int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		return dstFDErr(b.chownForState(nil, uid, gid, true)), true
	case *dstPipeEnd:
		return dstFDErr(b.chownForState(nil, uid, gid, true)), true
	default:
		return dstFDErr(entry.backend.(*dstProcFile).chownForState(nil, uid, gid, true)), true
	}
}

func dstSysLinkat(olddirfd int, oldUseCwd, oldInVirtRange bool, oldpath string, oldPathErr syscall.Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr syscall.Errno, flags int) (syscall.Errno, bool) {
	const allowed = dstAtSymlinkFollow | dstAtEmptyPath
	if flags&^allowed != 0 {
		return syscall.EINVAL, true
	}
	oldLF := dstLookupAllowProc | dstLookupAssertFinalSlash
	if flags&dstAtSymlinkFollow == 0 {
		oldLF |= dstLookupNoFollow
	}
	const newLF = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount | dstLookupAllowProc
	_, oldRes, newRes, locked, errno, handled := dstAtResolveDual(
		olddirfd, oldUseCwd, oldInVirtRange, oldpath, oldPathErr, flags&dstAtEmptyPath != 0, oldLF, dstLinkCheckOldLocked,
		newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr, newLF,
	)
	if !handled || !locked {
		return errno, handled
	}
	defer dstFS.mu.Unlock()
	return dstLinkResLocked(oldRes, newRes), true
}

func dstSysSymlinkat(oldpath string, oldPathErr syscall.Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr syscall.Errno) (syscall.Errno, bool) {
	if newPathErr == 0 && newpath != "" && newpath[0] != '/' && dstIsHostDirFD(newdirfd, newInVirtRange) {
		return 0, false
	}
	if oldPathErr != 0 {
		return oldPathErr, true
	}
	if vErr := dstValidateSymlinkTarget(oldpath); vErr != 0 {
		dstCoarseDep(dstCoarseNamespaceID(), false)
		return vErr, true
	}
	const newLF = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount | dstLookupAllowProc
	disk, res, locked, errno, handled := dstAtResolveSingle(newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr, false, newLF, 0, true, false)
	if !handled || !locked {
		return errno, handled
	}
	defer dstFS.mu.Unlock()
	return dstSymlinkResLocked(disk, oldpath, newpath, res), true
}

func dstSysReadlinkat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, out []byte, hasBuf bool, reqMax int) (int, syscall.Errno, bool) {
	const lf = dstLookupNoFollow | dstLookupAssertFinalSlash | dstLookupNoDentry | dstLookupAllowProc | dstLookupReadlink
	_, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, true, lf, 0, false, path == "")
	if !handled || !locked {
		return -1, errno, handled
	}
	target, rErr := dstReadlinkResLocked(res, path == "")
	dstFS.mu.Unlock()
	if rErr != 0 {
		return -1, rErr, true
	}
	if !hasBuf {
		return -1, syscall.EFAULT, true
	}
	n := min(len(target), reqMax)
	copy(out[:n], target[:n])
	return n, 0, true
}

func dstSysRenameat2(olddirfd int, oldUseCwd, oldInVirtRange bool, oldpath string, oldPathErr syscall.Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr syscall.Errno, flags uint32) (syscall.Errno, bool) {
	if flags&^dstRenameNoreplace != 0 {
		return syscall.EINVAL, true
	}
	const renLF = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount | dstLookupAllowProc
	_, oldRes, newRes, locked, errno, handled := dstAtResolveDual(
		olddirfd, oldUseCwd, oldInVirtRange, oldpath, oldPathErr, false, renLF, nil,
		newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr, renLF,
	)
	if !handled || !locked {
		return errno, handled
	}
	defer dstFS.mu.Unlock()
	return dstRenameResLocked(oldRes, newRes, flags&dstRenameNoreplace != 0), true
}

func dstSysUnlinkat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags int) (syscall.Errno, bool) {
	if flags&^dstAtRemoveDir != 0 {
		return syscall.EINVAL, true
	}
	const lf = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount | dstLookupAllowProc
	_, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, false, lf, 0, true, false)
	if !handled || !locked {
		return errno, handled
	}
	defer dstFS.mu.Unlock()
	return dstUnlinkatResLocked(path, res, flags&dstAtRemoveDir != 0), true
}

func dstSysMkdirat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32) (syscall.Errno, bool) {
	const lf = dstLookupNoFollow | dstLookupNoFollowFinalSlash | dstLookupNoTerminalMount | dstLookupAllowProc
	disk, res, locked, errno, handled := dstAtResolveSingle(dirfd, useCwd, inVirtRange, path, pathErr, false, lf, 0, true, false)
	if !handled || !locked {
		return errno, handled
	}
	defer dstFS.mu.Unlock()
	return dstMkdirResLocked(disk, path, res, dstFileModeFromPOSIX(mode)), true
}
