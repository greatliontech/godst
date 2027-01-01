// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"syscall"
	"unsafe"
)

const dstResolveCached uint8 = 0x20

func dstNormalizeOpenFlags(flag int) (effFlag int, opath bool) {
	if flag&dstOPath != 0 {
		return flag & (dstOPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC), true
	}
	if flag&dstKernel__OSync != 0 {
		flag |= syscall.O_DSYNC
	}
	if unsafe.Sizeof(uintptr(0)) == 8 {
		flag |= dstKernelOLargefile
	}
	return flag, false
}

func dstOpenLookupFlags(effFlag int, opath bool) dstLookupFlags {
	lf := dstLookupAllowProc
	if !opath && effFlag&O_CREATE != 0 {
		lf |= dstLookupNoFollowFinalSlash
		if effFlag&(O_EXCL|syscall.O_NOFOLLOW) != 0 {
			lf |= dstLookupNoFollow
		}
		return lf
	}
	lf |= dstLookupAssertFinalSlash
	if effFlag&syscall.O_NOFOLLOW != 0 {
		lf |= dstLookupNoFollow
	}
	return lf
}

func dstMaterializeOpenDentryLocked(res dstNameiRes, node *dstFSNode) *dstFSDentry {
	if res.nodeDentry != nil {
		return res.nodeDentry
	}
	return res.parentDentry.childLocked(res.base, node)
}

// dstPrepareOpenBackendLocked is the single canonical open-backend constructor
// shared across os.OpenFile, (*os.Root).OpenFile, SYS_OPENAT, and SYS_OPENAT2.
// For non-O_PATH named VFS S_IFIFO nodes and non-O_PATH /proc/self/fd/<pipe>
// reopens, it initializes and binds the *dstPipeEnd onto reserved slot vfd
// under dstFS.mu and reports needsPipeRendezvous=true so the caller can drop
// dstFS.mu before entering dstFinishPipeOpen. Caller holds dstFS.mu.
func dstPrepareOpenBackendLocked(disk *dstFSDisk, displayPath, causalName string, res dstNameiRes, effFlag int, perm FileMode, opath, inRoot bool, vfd int) (dstOpenDesc, bool, error) {
	if res.procAbs != "" {
		pf, procErr := dstProcBuildOpenBackendLocked(disk, displayPath, res, effFlag, inRoot)
		if procErr != nil {
			return nil, false, procErr
		}
		return pf, false, nil
	}

	if res.anonPipe != nil {
		if opath {
			if effFlag&syscall.O_DIRECTORY != 0 {
				return nil, false, syscall.ENOTDIR
			}
			return &dstPipeEnd{
				p:         res.anonPipe,
				opath:     true,
				openFlags: effFlag & (dstOPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW),
			}, false, nil
		}
		if effFlag&syscall.O_DIRECTORY != 0 {
			return nil, false, syscall.ENOTDIR
		}
		rawAcc := effFlag & 0x3
		pe := &dstPipeEnd{
			p:         res.anonPipe,
			canRead:   rawAcc == O_RDONLY || rawAcc == O_RDWR,
			canWrite:  rawAcc == O_WRONLY || rawAcc == O_RDWR,
			openFlags: effFlag,
			app:       effFlag&O_APPEND != 0,
			nonblock:  effFlag&syscall.O_NONBLOCK != 0,
			noatime:   effFlag&syscall.O_NOATIME != 0,
		}
		dstKernelSectionEnter()
		host, proc := dstFSCurrentNode()
		_ = dstInitOpenBackendLocked(pe, host, proc)
		dstBindReservedProcFD(vfd, pe)
		dstKernelSectionExit()
		return pe, true, nil
	}

	if opath {
		node := res.node
		if node == nil {
			return nil, false, syscall.ENOENT
		}
		if effFlag&syscall.O_DIRECTORY != 0 && !node.isDir {
			return nil, false, syscall.ENOTDIR
		}
		nodeDentry := dstMaterializeOpenDentryLocked(res, node)
		return &dstFile{
			node:      node,
			dentry:    nodeDentry,
			mnt:       res.mnt,
			disk:      disk,
			path:      displayPath,
			opath:     true,
			openFlags: effFlag & (dstOPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW),
		}, false, nil
	}

	if !inRoot && effFlag&O_CREATE != 0 && res.lastNorm && res.trailingSlash {
		return nil, false, syscall.EISDIR
	}
	parentDentry, base, node := res.parentDentry, res.base, res.node
	targetMnt := res.mnt
	if node != nil {
		if openErr := dstCheckExistingOpenLocked(node, targetMnt, effFlag); openErr != nil {
			return nil, false, openErr
		}
	} else {
		if effFlag&O_CREATE == 0 || (inRoot && res.trailingSlash) {
			return nil, false, syscall.ENOENT
		}
		if errno := res.parentMnt.checkWriteLocked(); errno != 0 {
			return nil, false, errno
		}
		targetMnt = res.parentMnt
		sb := disk.rootSB
		if targetMnt != nil && targetMnt.sb != nil {
			sb = targetMnt.sb
		}
		sb.recordCapDepLocked(false)
		if parentDentry.isDeadLocked() {
			return nil, false, syscall.ENOENT
		}
		if errno := parentDentry.node.checkPermLocked(dstPermWrite | dstPermExec); errno != 0 {
			return nil, false, errno
		}
		if sb.diskFullForCreate(0) {
			dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpCreate, 0, 0, 0, 0, causalName)
			return nil, false, syscall.ENOSPC
		}
		node = dstFSNewNodeWithSB(disk, sb, 0, perm)
		parent := parentDentry.node
		parent.attachEntryLocked(base, node)
		parent.touchModTimeLocked()
	}

	if effFlag&syscall.O_DIRECT != 0 && !node.isRegular() {
		return nil, false, syscall.EINVAL
	}

	if node.isNamedPipe() {
		if node.fifo == nil {
			var host uint32
			if disk != nil {
				host = disk.host
			}
			node.fifo = &dstPipe{
				epoch: dstFSEpoch(),
				host:  host,
				node:  node,
				gen:   make(chan struct{}),
			}
		}
		nodeDentry := dstMaterializeOpenDentryLocked(res, node)
		rawAcc := effFlag & 0x3
		pe := &dstPipeEnd{
			p:         node.fifo,
			mnt:       targetMnt,
			dentry:    nodeDentry,
			canRead:   rawAcc == O_RDONLY || rawAcc == O_RDWR,
			canWrite:  rawAcc == O_WRONLY || rawAcc == O_RDWR,
			openFlags: effFlag,
			app:       effFlag&O_APPEND != 0,
			nonblock:  effFlag&syscall.O_NONBLOCK != 0,
			noatime:   effFlag&syscall.O_NOATIME != 0,
		}
		dstKernelSectionEnter()
		host, proc := dstFSCurrentNode()
		_ = dstInitOpenBackendLocked(pe, host, proc)
		dstBindReservedProcFD(vfd, pe)
		dstKernelSectionExit()
		return pe, true, nil
	}

	if effFlag&O_TRUNC != 0 && node.isRegular() {
		node.sb.recordCapDepLocked(true)
		_ = node.truncateLocked(0)
	}

	nodeDentry := dstMaterializeOpenDentryLocked(res, node)
	rawAcc := effFlag & 0x3
	fmodeRead := rawAcc == O_RDONLY || rawAcc == O_RDWR
	fmodeWrite := rawAcc == O_WRONLY || rawAcc == O_RDWR
	osync, odsync := dstSyncModes(effFlag)
	return &dstFile{
		node:      node,
		dentry:    nodeDentry,
		mnt:       targetMnt,
		disk:      disk,
		path:      displayPath,
		rd:        fmodeRead,
		wr:        fmodeWrite,
		app:       effFlag&O_APPEND != 0,
		nonblock:  effFlag&syscall.O_NONBLOCK != 0,
		noatime:   effFlag&syscall.O_NOATIME != 0,
		direct:    effFlag&syscall.O_DIRECT != 0,
		osync:     osync,
		odsync:    odsync,
		openFlags: effFlag,
	}, false, nil
}

// dstCompletePreparedOpenFile finishes an os.OpenFile or (*os.Root).OpenFile
// call after dstPrepareOpenBackendLocked succeeds, consuming dstFS.mu before
// any blocking FIFO rendezvous and matching stock Go newFile(kindOpenFile).
func dstCompletePreparedOpenFile(vfd int, desc dstOpenDesc, needsPipeRendezvous bool, displayPath string, effFlag int) (*File, error) {
	if !needsPipeRendezvous {
		f := dstCommitOpenFileLocked(vfd, desc, displayPath)
		dstFS.mu.Unlock()
		return f, nil
	}
	dstFS.mu.Unlock()
	pe := desc.(*dstPipeEnd)
	if err := dstFinishPipeOpen(pe, effFlag); err != nil {
		return nil, err
	}
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	clearNB := effFlag&syscall.O_NONBLOCK == 0
	if clearNB {
		pe.p.mu.Lock()
		pe.nonblock = true
		pe.p.mu.Unlock()
	}
	name := dstCloneKernelString(displayPath)
	host, proc := dstFSCurrentNode()
	f := &File{&file{name: name}}
	state := dstRegisterFileState(f.file, dstFileState{
		backend:           pe,
		name:              name,
		epoch:             pe.p.epoch,
		openerHost:        host,
		openerProc:        proc,
		primaryFD:         vfd,
		pollable:          true,
		clearNonblockOnFd: clearNB,
	})
	dstCommitReservedDesc(vfd, pe, state)
	return f, nil
}

// dstInitOpenBackendLocked attaches epoch, cloned kernel strings, inode/mount
// open references, and per-run open-file registry tracking to d. Caller holds
// dstFS.mu (for VFS/proc handles) and an active kernel section.
func dstInitOpenBackendLocked(d dstOpenDesc, host, proc uint32) uint64 {
	epoch := dstFSEpoch()
	switch b := d.(type) {
	case *dstFile:
		b.epoch = epoch
		b.path = dstCloneKernelString(b.path)
		if b.node != nil {
			b.node.openFiles++
			if b.node.isRegular() {
				b.mntWriter = b.wr
			}
		}
		b.mnt.addOpenRefLocked(b.mntWriter)
	case *dstPipeEnd:
		if b.p.node != nil {
			b.p.node.openFiles++
		}
		if b.mnt != nil {
			b.mnt.addOpenRefLocked(false)
		}
	case *dstProcFile:
		b.epoch = epoch
		b.name = dstCloneKernelString(b.name)
		b.mnt.addOpenRefLocked(false)
	}
	seq := dstRegisterOpenFile(d, host, proc)
	switch b := d.(type) {
	case *dstFile:
		b.openSeq = seq
	case *dstPipeEnd:
		b.openSeq = seq
	}
	return epoch
}

func dstCommitOpenFileLocked(vfd int, d dstOpenDesc, name string) *File {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	name = dstCloneKernelString(name)
	host, proc := dstFSCurrentNode()
	epoch := dstInitOpenBackendLocked(d, host, proc)
	f := &File{&file{name: name}}
	state := dstRegisterFileState(f.file, dstFileState{
		backend:    d,
		epoch:      epoch,
		openerHost: host,
		openerProc: proc,
		primaryFD:  vfd,
	})
	dstCommitReservedDesc(vfd, d, state)
	return f
}

func dstCommitOpenFDLocked(vfd int, d dstOpenDesc) {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	host, proc := dstFSCurrentNode()
	_ = dstInitOpenBackendLocked(d, host, proc)
	dstCommitReservedDesc(vfd, d, nil)
}

func dstValidateOpenat2How(flags, mode, resolve uint64) (rawFlag int, perm FileMode, resFlags uint8, errno syscall.Errno) {
	const allowedFlags = uint64(0x3 |
		syscall.O_CREAT |
		syscall.O_EXCL |
		syscall.O_NOCTTY |
		syscall.O_TRUNC |
		syscall.O_APPEND |
		syscall.O_NONBLOCK |
		syscall.O_DSYNC |
		syscall.O_SYNC |
		syscall.O_ASYNC |
		syscall.O_DIRECT |
		syscall.O_NOATIME |
		syscall.O_DIRECTORY |
		syscall.O_NOFOLLOW |
		syscall.O_CLOEXEC |
		syscall.O_LARGEFILE |
		dstOPath |
		dstKernelOSync |
		dstKernel__OTmpfile |
		dstKernelOLargefile)

	if flags&^allowedFlags != 0 {
		return 0, 0, 0, syscall.EINVAL
	}
	if resolve&^0x3f != 0 {
		return 0, 0, 0, syscall.EINVAL
	}
	r := uint8(resolve)
	if r&(dstResolveBeneath|dstResolveInRoot) == (dstResolveBeneath | dstResolveInRoot) {
		return 0, 0, 0, syscall.EINVAL
	}
	if flags&dstOPath != 0 {
		if flags&^uint64(dstOPath|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC) != 0 || mode != 0 {
			return 0, 0, 0, syscall.EINVAL
		}
	} else if flags&dstKernel__OTmpfile != 0 {
		if flags&uint64(dstKernelOTmpfileMask) != uint64(dstKernel__OTmpfile|syscall.O_DIRECTORY) ||
			flags&0x3 == uint64(O_RDONLY) || mode > 0o7777 {
			return 0, 0, 0, syscall.EINVAL
		}
	} else if flags&syscall.O_CREAT != 0 {
		if flags&syscall.O_DIRECTORY != 0 || mode > 0o7777 {
			return 0, 0, 0, syscall.EINVAL
		}
	} else if mode != 0 {
		return 0, 0, 0, syscall.EINVAL
	}
	if r&dstResolveCached != 0 && flags&(syscall.O_CREAT|syscall.O_TRUNC|dstKernel__OTmpfile) != 0 {
		return 0, 0, 0, syscall.EAGAIN
	}
	return int(flags), dstFileModeFromPOSIX(uint32(mode)), r, 0
}

func dstDoSysOpenat(dirfd int, useCwd, inVirtRange bool, path string, rawFlag int, perm FileMode, resFlags uint8) (int, syscall.Errno, bool) {
	effFlag, opath := dstNormalizeOpenFlags(rawFlag)
	if (!opath && effFlag&(dstKernel__OTmpfile|syscall.O_ASYNC) != 0) || resFlags&dstResolveCached != 0 {
		return 0, 0, false
	}
	isAbs := len(path) > 0 && path[0] == '/'
	needStart := !isAbs || resFlags&dstResolveInRoot != 0
	if path != "" && !(resFlags&dstResolveBeneath != 0 && isAbs) && needStart && !useCwd && !inVirtRange {
		return 0, 0, false
	}
	useDirFD := needStart && !useCwd
	cloexec := rawFlag&syscall.O_CLOEXEC != 0

	mutates := !opath && effFlag&(O_CREATE|O_TRUNC) != 0
	dstCoarseDep(dstCoarseNamespaceID(), mutates)

	if path == "" {
		if dstProcFDFull() {
			return -1, syscall.EMFILE, true
		}
		return -1, syscall.ENOENT, true
	}

	vfd, allocErr := dstReserveProcFD(cloexec)
	if allocErr != 0 {
		return -1, allocErr, true
	}
	committed := false
	defer func() {
		if !committed {
			dstAbortReservedProcFD(vfd)
		}
	}()

	if resFlags&dstResolveBeneath != 0 && isAbs {
		return -1, syscall.EXDEV, true
	}

	var dirFile *dstFile
	var dirProc *dstProcFile
	if needStart {
		if useCwd {
			dstCoarseRecord(dstCoarseCwdID(), false)
		} else {
			dstCoarseRecord(dstCoarseFDID(dirfd), false)
			entry, ok := dstFDLookupCurrent(dirfd)
			if !ok {
				return -1, syscall.EBADF, true
			}
			switch b := entry.backend.(type) {
			case *dstProcFile:
				dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
				if !b.isDir {
					return -1, syscall.ENOTDIR, true
				}
				dirProc = b
			case *dstPipeEnd:
				dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
				b.p.mu.Lock()
				cerr := b.checkMountConnectedLocked()
				b.p.mu.Unlock()
				if cerr != 0 {
					return -1, cerr, true
				}
				return -1, syscall.ENOTDIR, true
			default:
				dirFile = entry.backend.(*dstFile)
				dstCoarseRecord(uintptr(unsafe.Pointer(dirFile)), false)
			}
		}
	}

	lookupFlags := dstOpenLookupFlags(effFlag, opath)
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
			if needStart {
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
				flags:       dstLookupProbe | lookupFlags,
				resolve:     resFlags,
			})
			return dstResIsNonDisk(res, start.mnt)
		})
	}

	disk, start, startProc, locked, ferr := dstLockDirFDStart(dirFile, dirProc, useDirFD, isAbs && !needStart)
	if !locked {
		return -1, ferr, true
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
		return -1, err.(syscall.Errno), true
	}

	backend, needsPipeRendezvous, openErr := dstPrepareOpenBackendLocked(disk, path, path, res, effFlag, perm, opath, false, vfd)
	if openErr != nil {
		dstFS.mu.Unlock()
		if errno, ok := openErr.(syscall.Errno); ok {
			return -1, errno, true
		}
		return 0, 0, false
	}

	if !needsPipeRendezvous {
		dstCommitOpenFDLocked(vfd, backend)
		dstFS.mu.Unlock()
		committed = true
		return vfd, 0, true
	}

	dstFS.mu.Unlock()
	pe := backend.(*dstPipeEnd)
	if rErr := dstFinishPipeOpen(pe, effFlag); rErr != nil {
		return -1, dstFDErr(rErr), true
	}
	dstKernelSectionEnter()
	dstCommitReservedDesc(vfd, pe, nil)
	dstKernelSectionExit()
	committed = true
	return vfd, 0, true
}

func dstSysOpenat(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags int, mode uint32) (int, syscall.Errno, bool) {
	if flags&dstOPath == 0 {
		if errno := dstValidateOpenFlags(flags); errno != 0 {
			dstCoarseDep(dstCoarseNamespaceID(), false)
			return -1, errno, true
		}
	}
	if pathErr != 0 {
		return -1, pathErr, true
	}
	return dstDoSysOpenat(dirfd, useCwd, inVirtRange, path, flags, dstFileModeFromPOSIX(mode), 0)
}

func dstSysOpenat2(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags, mode, resolve uint64) (int, syscall.Errno, bool) {
	rawFlag, perm, resFlags, errno := dstValidateOpenat2How(flags, mode, resolve)
	if errno != 0 {
		return -1, errno, true
	}
	if pathErr != 0 {
		return -1, pathErr, true
	}
	return dstDoSysOpenat(dirfd, useCwd, inVirtRange, path, rawFlag, perm, resFlags)
}
