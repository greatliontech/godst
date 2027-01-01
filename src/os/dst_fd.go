// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"cmp"
	"errors"
	"internal/poll"
	isync "internal/sync"
	"io"
	"runtime"
	"slices"
	"syscall"
	"time"
	"unsafe" // go:linkname + coarse sync
)

const dstVirtualFDBase = 1 << 30
const dstVirtualFDCount = 1 << 20

// dstKernelOLargefile is the architecture's Linux kernel O_LARGEFILE flag bit
// reported by F_GETFL on non-O_PATH descriptors (0x8000 on amd64/386/riscv64/
// s390x, 0x10000 on ppc64/ppc64le, 0x20000 on arm/arm64).
const dstKernelOLargefile = (syscall.O_DIRECTORY/0x10000)*0x8000 +
	(1-syscall.O_DIRECTORY/0x10000)*((syscall.MCL_CURRENT/0x2000)*0x10000+(1-syscall.MCL_CURRENT/0x2000)*0x20000)

var dstErrWaitUnsupported = errors.New("waiting for unsupported file type")

//go:linkname dstHostLivePIDs runtime.dstHostLivePIDs
func dstHostLivePIDs(host uint32) []int

//go:linkname dstSetReadHook syscall.dstSetReadHook
func dstSetReadHook(func(fd int, p []byte) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetWriteHook syscall.dstSetWriteHook
func dstSetWriteHook(func(fd int, p []byte) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetPreadHook syscall.dstSetPreadHook
func dstSetPreadHook(func(fd int, p []byte, offset int64) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetPwriteHook syscall.dstSetPwriteHook
func dstSetPwriteHook(func(fd int, p []byte, offset int64) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetCloseHook syscall.dstSetCloseHook
func dstSetCloseHook(func(fd int) (err syscall.Errno, handled bool))

//go:linkname dstSetFstatHook syscall.dstSetFstatHook
func dstSetFstatHook(func(fd int, stat *syscall.Stat_t) (err syscall.Errno, handled bool))

//go:linkname dstSetStatfsHook syscall.dstSetStatfsHook
func dstSetStatfsHook(func(path string, buf *syscall.Statfs_t) (err syscall.Errno, handled bool))

//go:linkname dstSetFstatfsHook syscall.dstSetFstatfsHook
func dstSetFstatfsHook(func(fd int, buf *syscall.Statfs_t) (err syscall.Errno, handled bool))

//go:linkname dstSetSeekHook syscall.dstSetSeekHook
func dstSetSeekHook(func(fd int, offset int64, whence int) (off int64, err syscall.Errno, handled bool))

//go:linkname dstSetFsyncHook syscall.dstSetFsyncHook
func dstSetFsyncHook(func(fd int) (err syscall.Errno, handled bool))

//go:linkname dstSetFdatasyncHook syscall.dstSetFdatasyncHook
func dstSetFdatasyncHook(func(fd int) (err syscall.Errno, handled bool))

//go:linkname dstSetFlockHook syscall.dstSetFlockHook
func dstSetFlockHook(func(fd int, how int) (err syscall.Errno, handled bool))

//go:linkname dstSetOFDFlockHook syscall.dstSetOFDFlockHook
func dstSetOFDFlockHook(func(fd int, cmd int, lk *syscall.Flock_t) (err syscall.Errno, handled bool))

//go:linkname dstSetRenameat2Hook syscall.dstSetRenameat2Hook
func dstSetRenameat2Hook(func(olddirfd int, oldUseCwd, oldInVirtRange bool, oldpath string, oldPathErr syscall.Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr syscall.Errno, flags uint32) (err syscall.Errno, handled bool))

//go:linkname dstSetFallocateHook syscall.dstSetFallocateHook
func dstSetFallocateHook(func(fd int, mode int, off, length int64) (err syscall.Errno, handled bool))

//go:linkname dstSetFutexHook syscall.dstSetFutexHook
func dstSetFutexHook(func(addr *uint32, op int, val uint32, timeoutNs int64, hasTimeout bool) (ret int, err syscall.Errno, handled bool))

//go:linkname dstSetMountHook syscall.dstSetMountHook
func dstSetMountHook(func(source string, hasSrc bool, target string, fstype string, hasFS bool, flags uintptr, data string) (err syscall.Errno, handled bool))

//go:linkname dstSetUmount2Hook syscall.dstSetUmount2Hook
func dstSetUmount2Hook(func(target string, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetSetxattrHook syscall.dstSetSetxattrHook
func dstSetSetxattrHook(func(path, name string, val []byte, flags int, nofollow bool) (err syscall.Errno, handled bool))

//go:linkname dstSetFsetxattrHook syscall.dstSetFsetxattrHook
func dstSetFsetxattrHook(func(fd int, name string, val []byte, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetGetxattrHook syscall.dstSetGetxattrHook
func dstSetGetxattrHook(func(path, name string, nofollow bool) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetFgetxattrHook syscall.dstSetFgetxattrHook
func dstSetFgetxattrHook(func(fd int, name string) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetListxattrHook syscall.dstSetListxattrHook
func dstSetListxattrHook(func(path string, nofollow bool) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetFlistxattrHook syscall.dstSetFlistxattrHook
func dstSetFlistxattrHook(func(fd int) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetRemovexattrHook syscall.dstSetRemovexattrHook
func dstSetRemovexattrHook(func(path, name string, nofollow bool) (err syscall.Errno, handled bool))

//go:linkname dstSetFremovexattrHook syscall.dstSetFremovexattrHook
func dstSetFremovexattrHook(func(fd int, name string) (err syscall.Errno, handled bool))

//go:linkname dstSetMknodatHook syscall.dstSetMknodatHook
func dstSetMknodatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32, dev uint64) (err syscall.Errno, handled bool))

//go:linkname dstSetOpenatHook syscall.dstSetOpenatHook
func dstSetOpenatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags int, mode uint32) (fd int, err syscall.Errno, handled bool))

//go:linkname dstSetOpenat2Hook syscall.dstSetOpenat2Hook
func dstSetOpenat2Hook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags, mode, resolve uint64) (fd int, err syscall.Errno, handled bool))

//go:linkname dstSetDupHook syscall.dstSetDupHook
func dstSetDupHook(func(oldfd int) (fd int, err syscall.Errno, handled bool))

//go:linkname dstSetDup2Hook syscall.dstSetDup2Hook
func dstSetDup2Hook(func(oldfd, newfd int) (fd int, err syscall.Errno, handled bool))

//go:linkname dstSetDup3Hook syscall.dstSetDup3Hook
func dstSetDup3Hook(func(oldfd, newfd, flags int) (fd int, err syscall.Errno, handled bool))

//go:linkname dstSetFcntlHook syscall.dstSetFcntlHook
func dstSetFcntlHook(func(fd, cmd, arg int) (val int, err syscall.Errno, handled bool))

//go:linkname dstSetPipe2Hook syscall.dstSetPipe2Hook
func dstSetPipe2Hook(func(flags int) (rfd, wfd int, err syscall.Errno, handled bool))

//go:linkname dstSetFstatatHook syscall.dstSetFstatatHook
func dstSetFstatatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, stat *syscall.Stat_t, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetStatxHook syscall.dstSetStatxHook
func dstSetStatxHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags int, mask uint32, buf *[256]byte) (err syscall.Errno, handled bool))

//go:linkname dstSetFaccessatHook syscall.dstSetFaccessatHook
func dstSetFaccessatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetChdirHook syscall.dstSetChdirHook
func dstSetChdirHook(func(path string, pathErr syscall.Errno) (err syscall.Errno, handled bool))

//go:linkname dstSetFchdirHook syscall.dstSetFchdirHook
func dstSetFchdirHook(func(fd int) (err syscall.Errno, handled bool))

//go:linkname dstSetGetcwdHook syscall.dstSetGetcwdHook
func dstSetGetcwdHook(func(out []byte, hasBuf bool, reqSize uintptr) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetFchmodatHook syscall.dstSetFchmodatHook
func dstSetFchmodatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetFchmodHook syscall.dstSetFchmodHook
func dstSetFchmodHook(func(fd int, mode uint32) (err syscall.Errno, handled bool))

//go:linkname dstSetUtimensatHook syscall.dstSetUtimensatHook
func dstSetUtimensatHook(func(dirfd int, useCwd, inVirtRange, pathIsNull bool, path string, pathErr syscall.Errno, hasTimes bool, sec0, nsec0, sec1, nsec1 int64, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetFchownatHook syscall.dstSetFchownatHook
func dstSetFchownatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, uid, gid, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetFchownHook syscall.dstSetFchownHook
func dstSetFchownHook(func(fd, uid, gid int) (err syscall.Errno, handled bool))

//go:linkname dstSetLinkatHook syscall.dstSetLinkatHook
func dstSetLinkatHook(func(olddirfd int, oldUseCwd, oldInVirtRange bool, oldpath string, oldPathErr syscall.Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr syscall.Errno, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetSymlinkatHook syscall.dstSetSymlinkatHook
func dstSetSymlinkatHook(func(oldpath string, oldPathErr syscall.Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr syscall.Errno) (err syscall.Errno, handled bool))

//go:linkname dstSetReadlinkatHook syscall.dstSetReadlinkatHook
func dstSetReadlinkatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, out []byte, hasBuf bool, reqMax int) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetUnlinkatHook syscall.dstSetUnlinkatHook
func dstSetUnlinkatHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetMkdiratHook syscall.dstSetMkdiratHook
func dstSetMkdiratHook(func(dirfd int, useCwd, inVirtRange bool, path string, pathErr syscall.Errno, mode uint32) (err syscall.Errno, handled bool))

func init() {
	dstSetReadHook(dstFDRead)
	dstSetWriteHook(dstFDWrite)
	dstSetPreadHook(dstFDPread)
	dstSetPwriteHook(dstFDPwrite)
	dstSetCloseHook(dstFDClose)
	dstSetFstatHook(dstFDFstat)
	dstSetStatfsHook(dstStatfs)
	dstSetFstatfsHook(dstFDFstatfs)
	dstSetSeekHook(dstFDSeek)
	dstSetFsyncHook(dstFDFsync)
	dstSetFdatasyncHook(dstFDFdatasync)
	dstSetFlockHook(dstFDFlock)
	dstSetOFDFlockHook(dstFDOFDFlock)
	dstSetRenameat2Hook(dstSysRenameat2)
	dstSetFallocateHook(dstFDFallocate)
	dstSetFutexHook(dstFutexOp)
	dstSetMountHook(dstSysMount)
	dstSetUmount2Hook(dstSysUmount2)
	dstSetSetxattrHook(dstSetxattr)
	dstSetFsetxattrHook(dstFsetxattr)
	dstSetGetxattrHook(dstGetxattr)
	dstSetFgetxattrHook(dstFgetxattr)
	dstSetListxattrHook(dstListxattr)
	dstSetFlistxattrHook(dstFlistxattr)
	dstSetRemovexattrHook(dstRemovexattr)
	dstSetFremovexattrHook(dstFremovexattr)
	dstSetMknodatHook(dstSysMknodat)
	dstSetOpenatHook(dstSysOpenat)
	dstSetOpenat2Hook(dstSysOpenat2)
	dstSetDupHook(dstSysDup)
	dstSetDup2Hook(dstSysDup2)
	dstSetDup3Hook(dstSysDup3)
	dstSetFcntlHook(dstSysFcntl)
	dstSetPipe2Hook(dstSysPipe2)
	dstSetFstatatHook(dstSysFstatat)
	dstSetStatxHook(dstSysStatx)
	dstSetFaccessatHook(dstSysFaccessat)
	dstSetChdirHook(dstSysChdir)
	dstSetFchdirHook(dstSysFchdir)
	dstSetGetcwdHook(dstSysGetcwd)
	dstSetFchmodatHook(dstSysFchmodat)
	dstSetFchmodHook(dstSysFchmod)
	dstSetUtimensatHook(dstSysUtimensat)
	dstSetFchownatHook(dstSysFchownat)
	dstSetFchownHook(dstSysFchown)
	dstSetLinkatHook(dstSysLinkat)
	dstSetSymlinkatHook(dstSysSymlinkat)
	dstSetReadlinkatHook(dstSysReadlinkat)
	dstSetUnlinkatHook(dstSysUnlinkat)
	dstSetMkdiratHook(dstSysMkdirat)
}

type dstFDEntry struct {
	backend dstOpenDesc
	epoch   uint64
	host    uint32
	proc    uint32
}

type dstFDSlot struct {
	desc     dstOpenDesc
	cloexec  bool
	bound    []*dstFileState
	auxOwner *dstFileState
	reserved bool
}

type dstRawPin struct {
	state *dstFileState
	count int
}

type dstProcFDTable struct {
	pid        int
	slots      map[int]*dstFDSlot
	lowestFree int
	rawPins    []dstRawPin
}

func (t *dstProcFDTable) empty() bool {
	return len(t.slots) == 0 && len(t.rawPins) == 0
}

type dstFDSlotKey struct {
	host uint32
	proc uint32
	fd   int
}

// dstFDRegistry is the per-(epoch, host, proc) virtual file descriptor table.
// dstFDRegistry.mu is a leaf lock: callers never acquire d.mu, dstFS.mu,
// dstMMapRegistry.mu, or dstOpenFiles.mu while holding dstFDRegistry.mu.
var dstFDRegistry struct {
	mu         isync.KernelMutex
	epoch      uint64
	procs      map[dstFDKey]*dstProcFDTable
	closedSync map[dstFDSlotKey]*uint64
}

func dstFDCurrentEpochLocked() bool {
	return dstFDRegistry.procs != nil && dstFDRegistry.epoch == dstFSEpoch()
}

func dstFDRollLocked() {
	if e := dstFSEpoch(); e != dstFDRegistry.epoch || dstFDRegistry.procs == nil {
		dstFDRegistry.epoch = e
		dstFDRegistry.procs = make(map[dstFDKey]*dstProcFDTable)
		dstFDRegistry.closedSync = nil
	}
}

func dstReleaseSlotCloseSyncLocked(host, proc uint32, fd int) {
	if !dstFSActive() || !dstFDCurrentEpochLocked() {
		return
	}
	sk := dstFDSlotKey{host: host, proc: proc, fd: fd}
	if dstFDRegistry.closedSync == nil {
		dstFDRegistry.closedSync = make(map[dstFDSlotKey]*uint64)
	}
	sp := dstFDRegistry.closedSync[sk]
	if sp == nil {
		sp = new(uint64)
		dstFDRegistry.closedSync[sk] = sp
	}
	dstKernelRaceReleaseMerge(unsafe.Pointer(sp))
}

func dstAcquireAllProcCloseSyncLocked(host, proc uint32) {
	if !dstFSActive() || !dstFDCurrentEpochLocked() || dstFDRegistry.closedSync == nil {
		return
	}
	for sk, sp := range dstFDRegistry.closedSync {
		if sk.host == host && sk.proc == proc && sp != nil {
			dstKernelRaceAcquire(unsafe.Pointer(sp))
		}
	}
}

func dstProcFDTableLocked(key dstFDKey, create bool) *dstProcFDTable {
	tbl := dstFDRegistry.procs[key]
	if tbl == nil && create {
		pid, _ := dstSimGetpid()
		tbl = &dstProcFDTable{
			pid:        pid,
			slots:      make(map[int]*dstFDSlot),
			lowestFree: dstVirtualFDBase,
		}
		dstFDRegistry.procs[key] = tbl
	}
	return tbl
}

func dstAddProcRawPinLocked(key dstFDKey, state *dstFileState) {
	dstFDRollLocked()
	tbl := dstProcFDTableLocked(key, true)
	state.rawRefs++
	for i := range tbl.rawPins {
		if tbl.rawPins[i].state == state {
			tbl.rawPins[i].count++
			return
		}
	}
	tbl.rawPins = append(tbl.rawPins, dstRawPin{state: state, count: 1})
}

func dstDropProcRawPinLocked(key dstFDKey, state *dstFileState) {
	if state.rawRefs > 0 {
		state.rawRefs--
	}
	tbl := dstFDRegistry.procs[key]
	if tbl == nil {
		return
	}
	for i := range tbl.rawPins {
		if tbl.rawPins[i].state == state {
			tbl.rawPins[i].count--
			if tbl.rawPins[i].count <= 0 {
				tbl.rawPins = slices.Delete(tbl.rawPins, i, i+1)
				if tbl.empty() {
					delete(dstFDRegistry.procs, key)
				}
			}
			return
		}
	}
}

func dstAllocSlotLocked(tbl *dstProcFDTable, minFD int, slot *dstFDSlot) (int, syscall.Errno) {
	start := max(minFD, dstVirtualFDBase)
	if start <= tbl.lowestFree {
		start = tbl.lowestFree
	}
	const limit = dstVirtualFDBase + dstVirtualFDCount
	for fd := start; fd < limit; fd++ {
		if tbl.slots[fd] == nil {
			tbl.slots[fd] = slot
			if start == tbl.lowestFree {
				tbl.lowestFree = fd + 1
			}
			return fd, 0
		}
	}
	return -1, syscall.EMFILE
}

func dstDescAddOpenRefLocked(desc dstOpenDesc) {
	switch b := desc.(type) {
	case *dstFile:
		b.openRefs++
	case *dstPipeEnd:
		b.openRefs++
	case *dstProcFile:
		b.openRefs++
		if b.fdDirProc != 0 {
			dstNoteSlotObserved(b.fdDirProc)
		}
	}
}

func dstDescDropOpenRefLocked(desc dstOpenDesc) bool {
	switch b := desc.(type) {
	case *dstFile:
		b.openRefs--
		return b.openRefs == 0
	case *dstPipeEnd:
		b.openRefs--
		return b.openRefs == 0
	default:
		pf := desc.(*dstProcFile)
		pf.openRefs--
		return pf.openRefs == 0
	}
}

func dstDescOpenRefsLocked(desc dstOpenDesc) int {
	switch b := desc.(type) {
	case *dstFile:
		return b.openRefs
	case *dstPipeEnd:
		return b.openRefs
	default:
		return desc.(*dstProcFile).openRefs
	}
}

func dstDescIsOPath(desc dstOpenDesc) bool {
	switch b := desc.(type) {
	case *dstFile:
		return b.opath
	case *dstPipeEnd:
		return b.opath
	default:
		return desc.(*dstProcFile).opath
	}
}

// dstProcFDFull reports whether the calling process's existing virtual FD table
// has exhausted [dstVirtualFDBase, dstVirtualFDBase+dstVirtualFDCount) without
// allocating a table or map when none exists yet.
func dstProcFDFull() bool {
	host, proc := dstFSCurrentNode()
	if dstFSActive() {
		dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), false)
	}
	epoch := dstFSEpoch()
	dstFDRegistry.mu.Lock()
	defer dstFDRegistry.mu.Unlock()
	if dstFDRegistry.procs == nil || dstFDRegistry.epoch != epoch {
		return false
	}
	tbl := dstFDRegistry.procs[dstFDKey{epoch: epoch, host: host, proc: proc}]
	if tbl == nil {
		return false
	}
	const limit = dstVirtualFDBase + dstVirtualFDCount
	for fd := max(tbl.lowestFree, dstVirtualFDBase); fd < limit; fd++ {
		if tbl.slots[fd] == nil {
			return false
		}
	}
	return true
}

// dstReserveProcFD reserves the lowest free virtual FD slot in the calling
// process's FD table before an open mutates VFS state.
func dstReserveProcFD(cloexec bool) (int, syscall.Errno) {
	host, proc := dstFSCurrentNode()
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	dstFDRollLocked()
	tbl := dstProcFDTableLocked(key, true)
	vfd, errno := dstAllocSlotLocked(tbl, dstVirtualFDBase, &dstFDSlot{cloexec: cloexec, reserved: true})
	dstFDRegistry.mu.Unlock()
	if errno != 0 {
		dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), false)
		return -1, errno
	}
	dstCoarseRecord(dstCoarseFDIDFor(host, proc, vfd), true)
	dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
	return vfd, 0
}

func dstBindReservedProcFD(vfd int, desc dstOpenDesc) {
	host, proc := dstFSCurrentNode()
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	if dstFDCurrentEpochLocked() {
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			if slot := tbl.slots[vfd]; slot != nil && slot.reserved {
				slot.desc = desc
			}
		}
	}
	dstFDRegistry.mu.Unlock()
}

func dstAbortReservedProcFD(vfd int) {
	host, proc := dstFSCurrentNode()
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	var aborted bool
	var boundDesc dstOpenDesc
	dstFDRegistry.mu.Lock()
	if dstFDCurrentEpochLocked() {
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			if slot := tbl.slots[vfd]; slot != nil && slot.reserved {
				boundDesc = slot.desc
				delete(tbl.slots, vfd)
				aborted = true
				if vfd < tbl.lowestFree {
					tbl.lowestFree = vfd
				}
				if tbl.empty() {
					delete(dstFDRegistry.procs, key)
				}
			}
		}
	}
	dstFDRegistry.mu.Unlock()
	if aborted && dstFSActive() {
		dstCoarseRecord(dstCoarseFDIDFor(host, proc, vfd), true)
		dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
	}
	if boundDesc != nil {
		dstFinalizeDescClose(boundDesc)
	}
}

func dstCommitReservedDesc(vfd int, desc dstOpenDesc, state *dstFileState) {
	host, proc := dstFSCurrentNode()
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	dstFDRollLocked()
	tbl := dstProcFDTableLocked(key, true)
	slot := tbl.slots[vfd]
	slot.desc = desc
	slot.reserved = false
	if state != nil {
		slot.bound = append(slot.bound, state)
	}
	dstDescAddOpenRefLocked(desc)
	dstFDRegistry.mu.Unlock()
	dstCoarseRecord(dstCoarseFDIDFor(host, proc, vfd), true)
	dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
}

type dstClosedFDOp struct {
	host uint32
	proc uint32
	fd   int
	desc dstOpenDesc
}

func (s *dstFileState) invalidLocked(active bool, epoch uint64) bool {
	return s.closeCalled || s.rawInvalidated || !active || s.epoch == 0 || s.epoch != epoch
}

func (s *dstFileState) hasPendingTeardownLocked() bool {
	if _, isBad := s.backend.(*dstBadFDFile); isBad {
		return s.closeCalled && !s.badFinalized
	}
	return s.primaryFD >= dstVirtualFDBase || len(s.auxFDs) > 0
}

func dstDrainStateAuxFDsLocked(state *dstFileState, ops *[]dstClosedFDOp, finalizes *[]dstOpenDesc) {
	if len(state.auxFDs) == 0 {
		return
	}
	type auxPair struct {
		proc uint32
		fd   int
	}
	pairs := make([]auxPair, 0, len(state.auxFDs))
	for p, fd := range state.auxFDs {
		pairs = append(pairs, auxPair{proc: p, fd: fd})
	}
	state.auxFDs = nil
	slices.SortFunc(pairs, func(a, b auxPair) int {
		return cmp.Compare(a.proc, b.proc)
	})
	for _, ap := range pairs {
		key := dstFDKey{epoch: state.epoch, host: state.openerHost, proc: ap.proc}
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			if slot := tbl.slots[ap.fd]; slot != nil && !slot.reserved && slot.auxOwner == state {
				dstCloseSlotAndCollectLocked(state.openerHost, ap.proc, tbl, ap.fd, false, false, ops, finalizes)
				if tbl.empty() {
					delete(dstFDRegistry.procs, key)
				}
			}
		}
	}
}

func dstDrainStateTeardownLocked(state *dstFileState, ops *[]dstClosedFDOp, finalizes *[]dstOpenDesc) {
	active := dstFSActive()
	curEpoch := dstFSEpoch()
	if bad, isBad := state.backend.(*dstBadFDFile); isBad {
		if !state.badFinalized {
			state.badFinalized = true
			if active && state.epoch == curEpoch {
				dstKernelRaceReleaseMerge(unsafe.Pointer(&state.closeSync))
			}
			if finalizes != nil {
				*finalizes = append(*finalizes, bad)
			}
		}
		return
	}
	if active && state.epoch == curEpoch {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&state.closeSync))
	}
	if state.primaryFD >= dstVirtualFDBase {
		fd := state.primaryFD
		state.primaryFD = -1
		key := dstFDKey{epoch: state.epoch, host: state.openerHost, proc: state.openerProc}
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			if slot := tbl.slots[fd]; slot != nil && !slot.reserved && slot.desc == state.backend && slices.Contains(slot.bound, state) {
				dstCloseSlotAndCollectLocked(state.openerHost, state.openerProc, tbl, fd, true, false, ops, finalizes)
				if tbl.empty() {
					delete(dstFDRegistry.procs, key)
				}
			}
		}
	}
	dstDrainStateAuxFDsLocked(state, ops, finalizes)
}

func dstCloseSlotAndCollectLocked(host, proc uint32, tbl *dstProcFDTable, fd int, invalidateBound, clearAux bool, ops *[]dstClosedFDOp, finalizes *[]dstOpenDesc) bool {
	slot := tbl.slots[fd]
	if slot == nil || slot.reserved || slot.desc == nil {
		return false
	}
	delete(tbl.slots, fd)
	dstReleaseSlotCloseSyncLocked(host, proc, fd)
	if fd < tbl.lowestFree {
		tbl.lowestFree = fd
	}
	if slot.auxOwner != nil && slot.auxOwner.auxFDs != nil && slot.auxOwner.auxFDs[proc] == fd {
		delete(slot.auxOwner.auxFDs, proc)
	}
	if ops != nil {
		*ops = append(*ops, dstClosedFDOp{host: host, proc: proc, fd: fd, desc: slot.desc})
	}
	if dstDescDropOpenRefLocked(slot.desc) && finalizes != nil {
		*finalizes = append(*finalizes, slot.desc)
	}
	if invalidateBound {
		active := dstFSActive()
		curEpoch := dstFSEpoch()
		for _, st := range slot.bound {
			if st.primaryFD == fd {
				st.primaryFD = -1
			}
			if !st.rawInvalidated {
				st.rawInvalidated = true
				if active && st.epoch == curEpoch {
					dstKernelRaceReleaseMerge(unsafe.Pointer(&st.closeSync))
				}
			}
			if clearAux {
				st.auxFDs = nil
			} else if st.rawRefs == 0 && len(st.auxFDs) > 0 {
				dstDrainStateAuxFDsLocked(st, ops, finalizes)
			}
		}
	}
	return true
}

func dstCloseOpenDesc(desc dstOpenDesc) error {
	switch b := desc.(type) {
	case *dstFile:
		return b.closeFile()
	case *dstProcFile:
		return b.closeFile()
	case *dstBadFDFile:
		b.forceClose()
		return nil
	case *dstPipeEnd:
		return b.closeFile()
	default:
		return b.(*dstInheritedFile).closeFile()
	}
}

func dstFinalizeDescClose(desc dstOpenDesc) {
	if bad, isBad := desc.(*dstBadFDFile); isBad {
		dstUnregisterOpenFile(bad)
		return
	}
	_ = dstCloseOpenDesc(desc)
	if dstDropClosedNode(desc) {
		dstUnregisterOpenFile(desc)
	}
}

func dstFinishClosedFDOps(ops []dstClosedFDOp, finalizes []dstOpenDesc) {
	for _, op := range ops {
		dstCoarseRecord(dstCoarseFDIDFor(op.host, op.proc, op.fd), true)
		dstCoarseRecord(dstCoarseProcFDTableIDFor(op.host, op.proc), true)
		if op.desc != nil {
			dstPreCloseStep(op.desc, true)
			if pe, ok := op.desc.(*dstPipeEnd); ok && !slices.Contains(finalizes, op.desc) {
				pe.wakeHandleClose()
			}
		}
	}
	for _, desc := range finalizes {
		dstFinalizeDescClose(desc)
	}
}

func (s *dstFileState) closedErr() error {
	if s == nil {
		return nil
	}
	active := dstFSActive()
	epoch := dstFSEpoch()
	dstFDRegistry.mu.Lock()
	closed := s.invalidLocked(active, epoch)
	if (s.closeCalled || s.rawInvalidated) && active && s.epoch == epoch {
		dstKernelRaceAcquire(unsafe.Pointer(&s.closeSync))
	}
	dstFDRegistry.mu.Unlock()
	if closed {
		return poll.ErrFileClosing
	}
	return nil
}

func (s *dstFileState) pipeHandleErr() error {
	if s == nil {
		return nil
	}
	active := dstFSActive()
	epoch := dstFSEpoch()
	dstFDRegistry.mu.Lock()
	closed := s.closeCalled || s.rawInvalidated
	if closed && active && s.epoch == epoch {
		dstKernelRaceAcquire(unsafe.Pointer(&s.closeSync))
	}
	stale := !closed && (!active || s.epoch == 0 || s.epoch != epoch)
	dstFDRegistry.mu.Unlock()
	if closed {
		return poll.ErrFileClosing
	}
	if stale {
		return dstErrUnsupportedFS
	}
	return nil
}

func dstResolveStateFDLocked(state *dstFileState, host, proc uint32) (fd int, minted bool, errno syscall.Errno) {
	active := dstFSActive()
	epoch := dstFSEpoch()
	if state.invalidLocked(active, epoch) {
		if (state.closeCalled || state.rawInvalidated) && active && state.epoch == epoch {
			dstKernelRaceAcquire(unsafe.Pointer(&state.closeSync))
		}
		return -1, false, syscall.EBADF
	}
	if host != state.openerHost {
		return -1, false, syscall.EBADF
	}
	dstFDRollLocked()
	if proc == state.openerProc {
		vfd := state.primaryFD
		if vfd < dstVirtualFDBase {
			return -1, false, syscall.EBADF
		}
		key := dstFDKey{epoch: state.epoch, host: host, proc: proc}
		tbl := dstFDRegistry.procs[key]
		if tbl == nil {
			return -1, false, syscall.EBADF
		}
		slot := tbl.slots[vfd]
		if slot == nil || slot.reserved || slot.desc != state.backend {
			return -1, false, syscall.EBADF
		}
		return vfd, false, 0
	}
	key := dstFDKey{epoch: state.epoch, host: host, proc: proc}
	if vfd, ok := state.auxFDs[proc]; ok {
		return vfd, false, 0
	}
	tbl := dstProcFDTableLocked(key, true)
	vfd, allocErr := dstAllocSlotLocked(tbl, dstVirtualFDBase, &dstFDSlot{
		desc:     state.backend,
		cloexec:  true,
		auxOwner: state,
	})
	if allocErr != 0 {
		return -1, false, allocErr
	}
	if state.auxFDs == nil {
		state.auxFDs = make(map[uint32]int)
	}
	state.auxFDs[proc] = vfd
	dstDescAddOpenRefLocked(state.backend)
	return vfd, true, 0
}

func dstFD(file *file) int {
	state := dstFileStateOf(file)
	if state == nil {
		panic("os: Fd on a simulated file: " + dstErrUnsupportedFS.Error())
	}
	active := dstFSActive()
	epoch := dstFSEpoch()
	switch b := state.backend.(type) {
	case *dstFile:
		if active && state.epoch == epoch {
			dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		}
	case *dstProcFile:
		if active && state.epoch == epoch {
			dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		}
	case *dstPipeEnd:
		if active && state.epoch == epoch {
			dstCoarseDep(uintptr(unsafe.Pointer(b)), false)
		}
	case *dstBadFDFile:
		if active && state.epoch == epoch {
			dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		}
		host, _ := dstFSCurrentNode()
		dstFDRegistry.mu.Lock()
		closed := state.invalidLocked(active, epoch) || host != state.openerHost
		if (state.closeCalled || state.rawInvalidated) && active && state.epoch == epoch {
			dstKernelRaceAcquire(unsafe.Pointer(&state.closeSync))
		}
		dstFDRegistry.mu.Unlock()
		runtime.KeepAlive(file)
		if closed {
			return -1
		}
		return b.fd
	default:
		panic("os: Fd on a simulated file: " + dstErrUnsupportedFS.Error())
	}

	host, proc := dstFSCurrentNode()
	dstFDRegistry.mu.Lock()
	vfd, minted, errno := dstResolveStateFDLocked(state, host, proc)
	var clearNB bool
	if errno == 0 && state.clearNonblockOnFd {
		state.clearNonblockOnFd = false
		clearNB = true
	}
	dstFDRegistry.mu.Unlock()
	if errno != 0 {
		if errno == syscall.EMFILE && active {
			dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), false)
		}
		runtime.KeepAlive(file)
		return -1
	}
	if clearNB {
		if pe, ok := state.backend.(*dstPipeEnd); ok {
			pe.p.mu.Lock()
			pe.nonblock = false
			pe.p.mu.Unlock()
			if active && state.epoch == epoch {
				dstCoarseRecord(uintptr(unsafe.Pointer(pe)), true)
			}
		}
	}
	dstCoarseRecord(dstCoarseFDIDFor(host, proc, vfd), minted)
	if minted {
		dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
	}
	runtime.KeepAlive(file)
	return vfd
}

func dstHasProcFDs(proc uint32) bool {
	dstFDRegistry.mu.Lock()
	defer dstFDRegistry.mu.Unlock()
	if !dstFDCurrentEpochLocked() {
		return false
	}
	for key, tbl := range dstFDRegistry.procs {
		if key.proc != proc || tbl == nil {
			continue
		}
		if len(tbl.rawPins) > 0 {
			return true
		}
		for _, slot := range tbl.slots {
			if slot == nil {
				continue
			}
			if slot.reserved {
				return true
			}
			if slot.desc == nil {
				continue
			}
			if slot.auxOwner == nil || dstDescOpenRefsLocked(slot.desc) <= 1 {
				return true
			}
		}
	}
	return false
}

// dstReleaseProcFDs closes all virtual FD slots and active RawConn pins owned
// by proc in deterministic order, finalizing only descriptions whose last open
// reference across all processes just dropped.
func dstReleaseProcFDs(proc uint32) {
	type taskRef struct {
		host uint32
		pid  int
	}
	var ops []dstClosedFDOp
	var finalizes []dstOpenDesc
	var tasks []taskRef
	addTask := func(host uint32, pid int) {
		if pid <= 0 {
			return
		}
		for i := range tasks {
			if tasks[i].host == host && tasks[i].pid == pid {
				return
			}
		}
		tasks = append(tasks, taskRef{host: host, pid: pid})
	}

	dstFDRegistry.mu.Lock()
	if dstFDCurrentEpochLocked() {
		var keys []dstFDKey
		for key := range dstFDRegistry.procs {
			if key.proc == proc {
				keys = append(keys, key)
			}
		}
		slices.SortFunc(keys, func(a, b dstFDKey) int {
			return cmp.Compare(a.host, b.host)
		})
		for _, key := range keys {
			tbl := dstFDRegistry.procs[key]
			if tbl == nil {
				continue
			}
			addTask(key.host, tbl.pid)
			fds := make([]int, 0, len(tbl.slots))
			for fd := range tbl.slots {
				fds = append(fds, fd)
			}
			slices.Sort(fds)
			for _, fd := range fds {
				if slot := tbl.slots[fd]; slot != nil && slot.reserved {
					bound := slot.desc
					delete(tbl.slots, fd)
					ops = append(ops, dstClosedFDOp{host: key.host, proc: proc, fd: fd, desc: bound})
					if bound != nil {
						finalizes = append(finalizes, bound)
					}
					continue
				}
				dstCloseSlotAndCollectLocked(key.host, proc, tbl, fd, true, false, &ops, &finalizes)
			}
			pins := tbl.rawPins
			tbl.rawPins = nil
			delete(dstFDRegistry.procs, key)
			for _, pin := range pins {
				st := pin.state
				st.rawRefs -= pin.count
				if st.rawRefs <= 0 {
					st.rawRefs = 0
					if st.closeCalled || st.rawInvalidated {
						dstDrainStateTeardownLocked(st, &ops, &finalizes)
					}
				}
			}
		}
	}
	dstFDRegistry.mu.Unlock()

	slices.SortFunc(tasks, func(a, b taskRef) int {
		if c := cmp.Compare(a.host, b.host); c != 0 {
			return c
		}
		return cmp.Compare(a.pid, b.pid)
	})
	for _, tr := range tasks {
		dstCoarseRecord(dstCoarseProcTaskFDIDFor(tr.host, tr.pid), true)
	}
	dstFinishClosedFDOps(ops, finalizes)
}

// dstReleaseHostFDs tears down all virtual FD tables and RawConn pins belonging
// to host on CrashHost power loss. dstCloseHostFiles force-closes the host's
// open descriptions separately in deterministic openSeq order.
func dstReleaseHostFDs(host uint32) {
	type taskRef struct {
		host uint32
		pid  int
	}
	var ops []dstClosedFDOp
	var tasks []taskRef
	addTask := func(h uint32, pid int) {
		if pid <= 0 {
			return
		}
		for i := range tasks {
			if tasks[i].host == h && tasks[i].pid == pid {
				return
			}
		}
		tasks = append(tasks, taskRef{host: h, pid: pid})
	}
	for _, pid := range dstHostLivePIDs(host) {
		addTask(host, pid)
	}

	dstFDRegistry.mu.Lock()
	if dstFDCurrentEpochLocked() {
		var keys []dstFDKey
		for key := range dstFDRegistry.procs {
			if key.host == host {
				keys = append(keys, key)
			}
		}
		slices.SortFunc(keys, func(a, b dstFDKey) int {
			return cmp.Compare(a.proc, b.proc)
		})
		for _, key := range keys {
			tbl := dstFDRegistry.procs[key]
			if tbl == nil {
				continue
			}
			addTask(key.host, tbl.pid)
			fds := make([]int, 0, len(tbl.slots))
			for fd := range tbl.slots {
				fds = append(fds, fd)
			}
			slices.Sort(fds)
			for _, fd := range fds {
				if slot := tbl.slots[fd]; slot != nil && slot.reserved {
					delete(tbl.slots, fd)
					ops = append(ops, dstClosedFDOp{host: key.host, proc: key.proc, fd: fd})
					continue
				}
				dstCloseSlotAndCollectLocked(key.host, key.proc, tbl, fd, true, true, &ops, nil)
			}
			for _, pin := range tbl.rawPins {
				pin.state.rawRefs -= pin.count
				if pin.state.rawRefs < 0 {
					pin.state.rawRefs = 0
				}
				pin.state.rawInvalidated = true
			}
			tbl.rawPins = nil
			delete(dstFDRegistry.procs, key)
		}
	}
	dstFDRegistry.mu.Unlock()

	slices.SortFunc(tasks, func(a, b taskRef) int {
		if c := cmp.Compare(a.host, b.host); c != 0 {
			return c
		}
		return cmp.Compare(a.pid, b.pid)
	})
	for _, tr := range tasks {
		dstCoarseRecord(dstCoarseProcTaskFDIDFor(tr.host, tr.pid), true)
	}
	for _, op := range ops {
		dstCoarseRecord(dstCoarseFDIDFor(op.host, op.proc, op.fd), true)
		dstCoarseRecord(dstCoarseProcFDTableIDFor(op.host, op.proc), true)
	}
}

func dstDropClosedNode(backend dstOpenDesc) bool {
	switch b := backend.(type) {
	case *dstFile:
		return b.releaseResources(false)
	case *dstPipeEnd:
		return b.releaseResources(false)
	case *dstProcFile:
		b.dropClosedMount()
	}
	return true
}

func dstDropClosedNodeForce(backend dstOpenDesc) {
	switch b := backend.(type) {
	case *dstFile:
		b.releaseResources(true)
	case *dstPipeEnd:
		b.releaseResources(true)
	case *dstProcFile:
		b.dropClosedMount()
	}
}

func dstAcquireSlotCloseSyncLocked(host, proc uint32, fd int) {
	if !dstFSActive() || !dstFDCurrentEpochLocked() || dstFDRegistry.closedSync == nil {
		return
	}
	if sp := dstFDRegistry.closedSync[dstFDSlotKey{host: host, proc: proc, fd: fd}]; sp != nil {
		dstKernelRaceAcquire(unsafe.Pointer(sp))
	}
}

func dstFDInVirtualRange(fd int) bool {
	return fd >= dstVirtualFDBase && fd < dstVirtualFDBase+dstVirtualFDCount
}

func dstFDLookupProcSlot(host, proc uint32, fd int, acquireCloseRace bool) (dstOpenDesc, bool) {
	curHost, curProc := dstFSCurrentNode()
	sameProc := curHost == host && curProc == proc
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	var desc dstOpenDesc
	if dstFDCurrentEpochLocked() {
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			if slot := tbl.slots[fd]; slot != nil && !slot.reserved && slot.desc != nil && (sameProc || slot.auxOwner == nil) {
				desc = slot.desc
			}
		}
		if desc == nil && sameProc && acquireCloseRace {
			dstAcquireSlotCloseSyncLocked(host, proc, fd)
		}
	}
	dstFDRegistry.mu.Unlock()
	return desc, desc != nil
}

type dstProcFDInfo struct {
	fd   int
	desc dstOpenDesc
}

func dstFDListProc(host, proc uint32) []dstProcFDInfo {
	curHost, curProc := dstFSCurrentNode()
	sameProc := curHost == host && curProc == proc
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	var out []dstProcFDInfo
	if dstFDCurrentEpochLocked() {
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			out = make([]dstProcFDInfo, 0, len(tbl.slots))
			for fd, slot := range tbl.slots {
				if slot != nil && !slot.reserved && slot.desc != nil && (sameProc || slot.auxOwner == nil) {
					out = append(out, dstProcFDInfo{fd: fd, desc: slot.desc})
				}
			}
		}
		if sameProc {
			dstAcquireAllProcCloseSyncLocked(host, proc)
		}
	}
	dstFDRegistry.mu.Unlock()
	slices.SortFunc(out, func(a, b dstProcFDInfo) int {
		return cmp.Compare(a.fd, b.fd)
	})
	return out
}

func dstFDLookupCurrentMode(fd int, allowOPath bool) (dstFDEntry, syscall.Errno) {
	host, proc := dstFSCurrentNode()
	epoch := dstFSEpoch()
	key := dstFDKey{epoch: epoch, host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	var desc dstOpenDesc
	if dstFDCurrentEpochLocked() {
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			if slot := tbl.slots[fd]; slot != nil && !slot.reserved && slot.desc != nil {
				desc = slot.desc
			}
		}
		if desc == nil {
			dstAcquireSlotCloseSyncLocked(host, proc, fd)
		}
	}
	dstFDRegistry.mu.Unlock()
	if desc == nil {
		return dstFDEntry{}, syscall.EBADF
	}
	if !allowOPath && dstDescIsOPath(desc) {
		return dstFDEntry{}, syscall.EBADF
	}
	return dstFDEntry{backend: desc, epoch: epoch, host: host, proc: proc}, 0
}

func dstFDLookupCurrent(fd int) (dstFDEntry, bool) {
	entry, errno := dstFDLookupCurrentMode(fd, true)
	return entry, errno == 0
}

// dstFDLookupMode yields on dstCoarseFDID(fd) before reading dstFDRegistry so
// concurrent open/dup, Close(), and virtual-FD operations explore all
// reachable orderings regardless of goroutine spawn order. When allowOPath is
// false (Linux fdget vs fdget_raw), O_PATH descriptors return EBADF.
func dstFDLookupMode(fd int, allowOPath bool) (entry dstFDEntry, handled bool, errno syscall.Errno) {
	if fd < 0 {
		if !dstFSActive() {
			return dstFDEntry{}, false, 0
		}
		return dstFDEntry{}, true, syscall.EBADF
	}
	if !dstFDInVirtualRange(fd) {
		return dstFDEntry{}, false, 0
	}
	if !dstFSActive() {
		return dstFDEntry{}, true, syscall.EBADF
	}
	dstCoarseDep(dstCoarseFDID(fd), false)
	entry, errno = dstFDLookupCurrentMode(fd, allowOPath)
	return entry, true, errno
}

func dstFDLookup(fd int) (entry dstFDEntry, handled bool, errno syscall.Errno) {
	return dstFDLookupMode(fd, false)
}

// ---------------------------------------------------------------------------
// In-bubble os.NewFile(uintptr(fd), name) & *dstBadFDFile.

var _ dstFileBackend = (*dstBadFDFile)(nil)

type dstBadFDFile struct {
	fd    int
	epoch uint64
	state *dstFileState
}

func (b *dstBadFDFile) coarseDep(write bool) {
	if dstFSActive() {
		dstCoarseDep(uintptr(unsafe.Pointer(b)), write)
	}
}

func (b *dstBadFDFile) check(write bool) error {
	b.coarseDep(write)
	return b.state.closedErr()
}

func (b *dstBadFDFile) closeFile() error {
	b.coarseDep(true)
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	err, finalized := dstCloseBadFDState(b.state)
	if finalized {
		dstUnregisterOpenFile(b)
	}
	return err
}

func (b *dstBadFDFile) forceClose() {
	state := b.state
	active := dstFSActive()
	epoch := dstFSEpoch()
	dstFDRegistry.mu.Lock()
	state.rawInvalidated = true
	if !state.badFinalized && state.rawRefs == 0 {
		state.badFinalized = true
	}
	if active && state.epoch == epoch {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&state.closeSync))
	}
	dstFDRegistry.mu.Unlock()
}

func (b *dstBadFDFile) read(p []byte) (int, error) {
	if err := b.check(true); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	return 0, syscall.EBADF
}

func (b *dstBadFDFile) pread(_ []byte, _ int64) (int, error) {
	if err := b.check(false); err != nil {
		return 0, err
	}
	return 0, syscall.EBADF
}

func (b *dstBadFDFile) write(_ []byte) (int, error) {
	if err := b.check(true); err != nil {
		return 0, err
	}
	return 0, syscall.EBADF
}

func (b *dstBadFDFile) pwrite(_ []byte, _ int64) (int, error) {
	if err := b.check(false); err != nil {
		return 0, err
	}
	return 0, syscall.EBADF
}

func (b *dstBadFDFile) seek(_ int64, _ int) (int64, error) {
	if err := b.check(true); err != nil {
		return 0, err
	}
	return 0, syscall.EBADF
}

func (b *dstBadFDFile) truncate(size int64) error {
	if err := b.check(false); err != nil {
		return err
	}
	if size < 0 {
		return syscall.EINVAL
	}
	return syscall.EBADF
}

func (b *dstBadFDFile) sync() error {
	if err := b.check(false); err != nil {
		return err
	}
	return syscall.EBADF
}

func (b *dstBadFDFile) chdirHandle() error {
	if err := b.check(false); err != nil {
		return err
	}
	return syscall.EBADF
}

func (b *dstBadFDFile) stat() (FileInfo, error) {
	if err := b.check(false); err != nil {
		return nil, err
	}
	return nil, syscall.EBADF
}

func (b *dstBadFDFile) readdir(_ int, _ readdirMode, _ bool) ([]string, []DirEntry, []FileInfo, error) {
	if err := b.check(true); err != nil {
		return nil, nil, nil, err
	}
	return nil, nil, nil, syscall.EBADF
}

func (b *dstBadFDFile) chmodHandle(_ FileMode) error {
	if err := b.check(false); err != nil {
		return err
	}
	return syscall.EBADF
}

func (b *dstBadFDFile) chownHandle(_, _ int) error {
	if err := b.check(false); err != nil {
		return err
	}
	return syscall.EBADF
}

func (b *dstBadFDFile) setDeadline(_, _ bool, _ time.Time) error {
	if err := b.check(false); err != nil {
		return err
	}
	return poll.ErrNoDeadline
}

func dstCloseBadFDState(state *dstFileState) (err error, finalized bool) {
	active := dstFSActive()
	epoch := dstFSEpoch()
	dstFDRegistry.mu.Lock()
	defer dstFDRegistry.mu.Unlock()
	if state.closeCalled || state.rawInvalidated {
		if active && state.epoch == epoch {
			dstKernelRaceAcquire(unsafe.Pointer(&state.closeSync))
		}
		return ErrClosed, false
	}
	state.closeCalled = true
	if !active || state.epoch == 0 || state.epoch != epoch {
		state.badFinalized = true
		return nil, true
	}
	if state.rawRefs > 0 {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&state.closeSync))
		return nil, false
	}
	state.badFinalized = true
	dstKernelRaceReleaseMerge(unsafe.Pointer(&state.closeSync))
	return syscall.EBADF, true
}

func dstDescIsAppend(desc dstOpenDesc) bool {
	switch b := desc.(type) {
	case *dstFile:
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		b.mu.Lock()
		app := b.app
		b.mu.Unlock()
		return app
	case *dstPipeEnd:
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		b.p.mu.Lock()
		app := b.app
		b.p.mu.Unlock()
		return app
	default:
		pf := desc.(*dstProcFile)
		dstCoarseRecord(uintptr(unsafe.Pointer(pf)), false)
		pf.mu.Lock()
		app := pf.app
		pf.mu.Unlock()
		return app
	}
}

func dstNewFileFromFD(fdi int, name string) (*File, bool) {
	if !dstFenceActive() || dstHostIOActive() {
		return nil, false
	}
	if dstFSActive() && dstFDInVirtualRange(fdi) {
		dstCoarseDep(dstCoarseFDID(fdi), false)
	}
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	name = dstCloneKernelString(name)
	epoch := dstFSEpoch()
	host, proc := dstFSCurrentNode()

	if dstFSActive() && dstFDInVirtualRange(fdi) {
		key := dstFDKey{epoch: epoch, host: host, proc: proc}
		var adopted dstOpenDesc
		var wasAux bool
		var state *dstFileState
		f := &File{&file{name: name}}
		dstFDRegistry.mu.Lock()
		if dstFDCurrentEpochLocked() {
			if tbl := dstFDRegistry.procs[key]; tbl != nil {
				if slot := tbl.slots[fdi]; slot != nil && !slot.reserved && slot.desc != nil {
					adopted = slot.desc
					if slot.auxOwner != nil {
						wasAux = true
						if slot.auxOwner.auxFDs != nil && slot.auxOwner.auxFDs[proc] == fdi {
							delete(slot.auxOwner.auxFDs, proc)
						}
						slot.auxOwner = nil
					}
					state = dstRegisterFileState(f.file, dstFileState{
						backend:    adopted,
						epoch:      epoch,
						openerHost: host,
						openerProc: proc,
						primaryFD:  fdi,
					})
					slot.bound = append(slot.bound, state)
				}
			}
			if adopted == nil {
				dstAcquireSlotCloseSyncLocked(host, proc, fdi)
			}
		}
		dstFDRegistry.mu.Unlock()
		if adopted != nil {
			if wasAux {
				dstCoarseRecord(dstCoarseFDIDFor(host, proc, fdi), true)
				dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
			}
			if pe, ok := adopted.(*dstPipeEnd); ok {
				pe.p.mu.Lock()
				pollable := !pe.opath && pe.nonblock
				pe.p.mu.Unlock()
				if pollable {
					state.pollable = true
				}
			}
			f.appendMode = dstDescIsAppend(adopted)
			return f, true
		}
	}

	bad := &dstBadFDFile{fd: fdi, epoch: epoch}
	if dstFSActive() {
		dstRegisterOpenFile(bad, host, proc)
	}
	f := &File{&file{name: name}}
	bad.state = dstRegisterFileState(f.file, dstFileState{
		backend:    bad,
		epoch:      epoch,
		openerHost: host,
		openerProc: proc,
		primaryFD:  -1,
	})
	return f, true
}

// ---------------------------------------------------------------------------
// (*os.File).SyscallConn() & dstRawConn.

type dstRawConn struct {
	file *File
}

func dstSyscallConn(f *File) (syscall.RawConn, bool, error) {
	state := dstFileStateOf(f.file)
	if state == nil {
		if dstFenceActive() {
			return nil, true, f.wrapErr("syscallconn", dstErrUnsupportedFS)
		}
		return nil, false, nil
	}
	switch state.backend.(type) {
	case *dstFile, *dstProcFile, *dstBadFDFile:
		return &dstRawConn{file: f}, true, nil
	case *dstPipeEnd:
		if state.pipeHandleErr() == dstErrUnsupportedFS {
			return nil, true, f.wrapErr("syscallconn", dstErrUnsupportedFS)
		}
		return &dstRawConn{file: f}, true, nil
	default:
		return nil, true, f.wrapErr("syscallconn", dstErrUnsupportedFS)
	}
}

func dstPinRawConn(file *file) (uintptr, error) {
	state := dstFileStateOf(file)
	if state == nil {
		return 0, poll.ErrFileClosing
	}
	var isPipe bool
	switch b := state.backend.(type) {
	case *dstFile:
		b.coarseHandleOnly(false)
	case *dstProcFile:
		b.coarseDep(false)
	case *dstPipeEnd:
		isPipe = true
		if dstFSActive() && dstInSimBubble() {
			dstCoarseDep(uintptr(unsafe.Pointer(b)), false)
		}
	case *dstBadFDFile:
		b.coarseDep(false)
	default:
		return 0, poll.ErrFileClosing
	}

	host, proc := dstFSCurrentNode()
	dstFDRegistry.mu.Lock()
	active := dstFSActive()
	epoch := dstFSEpoch()
	if state.invalidLocked(active, epoch) {
		closed := state.closeCalled || state.rawInvalidated
		if closed && active && state.epoch == epoch {
			dstKernelRaceAcquire(unsafe.Pointer(&state.closeSync))
		}
		dstFDRegistry.mu.Unlock()
		runtime.KeepAlive(file)
		if isPipe && !closed {
			return 0, dstErrUnsupportedFS
		}
		return 0, poll.ErrFileClosing
	}
	key := dstFDKey{epoch: epoch, host: host, proc: proc}
	if bad, ok := state.backend.(*dstBadFDFile); ok {
		if host != state.openerHost {
			dstFDRegistry.mu.Unlock()
			runtime.KeepAlive(file)
			return 0, poll.ErrFileClosing
		}
		dstAddProcRawPinLocked(key, state)
		rawFD := uintptr(bad.fd)
		dstFDRegistry.mu.Unlock()
		runtime.KeepAlive(file)
		return rawFD, nil
	}
	vfd, minted, errno := dstResolveStateFDLocked(state, host, proc)
	if errno != 0 {
		dstFDRegistry.mu.Unlock()
		runtime.KeepAlive(file)
		if errno == syscall.EMFILE {
			if active {
				dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), false)
			}
			return 0, errno
		}
		return 0, poll.ErrFileClosing
	}
	dstAddProcRawPinLocked(key, state)
	dstFDRegistry.mu.Unlock()
	if dstFSActive() {
		dstCoarseRecord(dstCoarseFDIDFor(host, proc, vfd), minted)
		if minted {
			dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
		}
	}
	runtime.KeepAlive(file)
	return uintptr(vfd), nil
}

func dstUnpinRawConn(file *file) {
	state := dstFileStateOf(file)
	if state == nil {
		return
	}
	dstFDRegistry.mu.Lock()
	needCloseYield := dstFSActive() && state.epoch == dstFSEpoch() &&
		state.rawRefs == 1 && (state.closeCalled || state.rawInvalidated) &&
		state.hasPendingTeardownLocked()
	dstFDRegistry.mu.Unlock()
	if needCloseYield {
		if bad, isBad := state.backend.(*dstBadFDFile); isBad {
			bad.coarseDep(true)
		} else {
			dstPreCloseStep(state.backend, false)
		}
	}

	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	host, proc := dstFSCurrentNode()
	var ops []dstClosedFDOp
	var finalizes []dstOpenDesc
	dstFDRegistry.mu.Lock()
	if dstFSActive() && state.epoch == dstFSEpoch() && dstFDCurrentEpochLocked() {
		dstDropProcRawPinLocked(dstFDKey{epoch: state.epoch, host: host, proc: proc}, state)
	} else if state.rawRefs > 0 {
		state.rawRefs--
	}
	if state.rawRefs == 0 && (state.closeCalled || state.rawInvalidated) {
		dstDrainStateTeardownLocked(state, &ops, &finalizes)
	}
	dstFDRegistry.mu.Unlock()

	dstFinishClosedFDOps(ops, finalizes)
	runtime.KeepAlive(file)
}

func (c *dstRawConn) Control(fn func(uintptr)) error {
	rawFD, err := dstPinRawConn(c.file.file)
	if err != nil {
		return err
	}
	defer dstUnpinRawConn(c.file.file)
	fn(rawFD)
	runtime.KeepAlive(c.file)
	return nil
}

func (c *dstRawConn) rw(fn func(uintptr) bool, read bool) error {
	rawFD, err := dstPinRawConn(c.file.file)
	if err != nil {
		return err
	}
	defer dstUnpinRawConn(c.file.file)
	state := dstFileStateOf(c.file.file)
	if state != nil && state.pollable {
		if pe, ok := state.backend.(*dstPipeEnd); ok {
			for {
				ioGen, prepErr := pe.rawPrepareForState(state, read)
				if prepErr != nil {
					runtime.KeepAlive(c.file)
					return prepErr
				}
				if fn(rawFD) {
					runtime.KeepAlive(c.file)
					return nil
				}
				if waitErr := pe.rawWaitIOGenForState(state, read, ioGen); waitErr != nil {
					runtime.KeepAlive(c.file)
					return waitErr
				}
			}
		}
	}
	ok := fn(rawFD)
	runtime.KeepAlive(c.file)
	if ok {
		return nil
	}
	return dstErrWaitUnsupported
}

func (c *dstRawConn) Read(fn func(uintptr) bool) error {
	return c.rw(fn, true)
}

func (c *dstRawConn) Write(fn func(uintptr) bool) error {
	return c.rw(fn, false)
}

// ---------------------------------------------------------------------------
// DUP / DUP2 / DUP3 and FCNTL on virtual FDs.

func dstDupMinFD(oldfd, minFD int, cloexec bool) (int, syscall.Errno, bool) {
	if oldfd < 0 {
		return -1, syscall.EBADF, true
	}
	dstCoarseDep(dstCoarseFDID(oldfd), false)
	dstKernelSectionEnter()
	defer dstKernelSectionExit()

	host, proc := dstFSCurrentNode()
	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	var tbl *dstProcFDTable
	var oldSlot *dstFDSlot
	if dstFDCurrentEpochLocked() {
		tbl = dstFDRegistry.procs[key]
		if tbl != nil {
			oldSlot = tbl.slots[oldfd]
		}
	}
	if oldSlot == nil || oldSlot.reserved || oldSlot.desc == nil {
		dstAcquireSlotCloseSyncLocked(host, proc, oldfd)
		dstFDRegistry.mu.Unlock()
		return -1, syscall.EBADF, true
	}
	if minFD < 0 || minFD >= dstVirtualFDBase+dstVirtualFDCount {
		dstFDRegistry.mu.Unlock()
		return -1, syscall.EINVAL, true
	}
	newfd, errno := dstAllocSlotLocked(tbl, minFD, &dstFDSlot{
		desc:    oldSlot.desc,
		cloexec: cloexec,
	})
	if errno != 0 {
		dstFDRegistry.mu.Unlock()
		dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), false)
		return -1, errno, true
	}
	dstDescAddOpenRefLocked(oldSlot.desc)
	dstFDRegistry.mu.Unlock()
	dstCoarseRecord(dstCoarseFDID(newfd), true)
	dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
	return newfd, 0, true
}

func dstSysDup(oldfd int) (int, syscall.Errno, bool) {
	return dstDupMinFD(oldfd, dstVirtualFDBase, false)
}

func dstDupToTarget(oldfd, newfd int, cloexec, isDup3 bool) (int, syscall.Errno, bool) {
	if oldfd < 0 || newfd < 0 || newfd >= dstVirtualFDBase+dstVirtualFDCount {
		return -1, syscall.EBADF, true
	}
	if newfd < dstVirtualFDBase {
		return 0, 0, false
	}
	dstCoarseDep(dstCoarseFDID(oldfd), false)
	host, proc := dstFSCurrentNode()
	if newfd != oldfd {
		dstCoarseRecord(dstCoarseFDID(newfd), true)
		dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), true)
	}
	dstKernelSectionEnter()
	defer dstKernelSectionExit()

	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	var ops []dstClosedFDOp
	var finalizes []dstOpenDesc

	dstFDRegistry.mu.Lock()
	var tbl *dstProcFDTable
	var oldSlot *dstFDSlot
	if dstFDCurrentEpochLocked() {
		tbl = dstFDRegistry.procs[key]
		if tbl != nil {
			oldSlot = tbl.slots[oldfd]
		}
	}
	if oldSlot == nil || oldSlot.reserved || oldSlot.desc == nil {
		dstAcquireSlotCloseSyncLocked(host, proc, oldfd)
		dstFDRegistry.mu.Unlock()
		return -1, syscall.EBADF, true
	}
	if !isDup3 && oldfd == newfd {
		dstFDRegistry.mu.Unlock()
		return newfd, 0, true
	}
	if prev := tbl.slots[newfd]; prev != nil {
		if prev.reserved {
			dstFDRegistry.mu.Unlock()
			return -1, syscall.EBUSY, true
		}
		dstCloseSlotAndCollectLocked(host, proc, tbl, newfd, true, false, &ops, &finalizes)
	}
	tbl.slots[newfd] = &dstFDSlot{
		desc:    oldSlot.desc,
		cloexec: cloexec,
	}
	if newfd == tbl.lowestFree {
		tbl.lowestFree = newfd + 1
	}
	dstDescAddOpenRefLocked(oldSlot.desc)
	dstFDRegistry.mu.Unlock()

	dstFinishClosedFDOps(ops, finalizes)
	return newfd, 0, true
}

func dstSysDup2(oldfd, newfd int) (int, syscall.Errno, bool) {
	return dstDupToTarget(oldfd, newfd, false, false)
}

func dstSysDup3(oldfd, newfd, flags int) (int, syscall.Errno, bool) {
	if flags&^syscall.O_CLOEXEC != 0 {
		return -1, syscall.EINVAL, true
	}
	if oldfd == newfd {
		return -1, syscall.EINVAL, true
	}
	return dstDupToTarget(oldfd, newfd, flags&syscall.O_CLOEXEC != 0, true)
}

func dstDescGetStatusFlags(desc dstOpenDesc) int {
	const keptMask = 0x3 | syscall.O_DIRECTORY | syscall.O_NOFOLLOW | syscall.O_SYNC | syscall.O_DSYNC | dstKernelOSync | dstKernelOLargefile
	if b, ok := desc.(*dstFile); ok {
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		b.mu.Lock()
		opath := b.opath
		openFlags := b.openFlags
		app := b.app
		nonblock := b.nonblock
		noatime := b.noatime
		direct := b.direct
		b.mu.Unlock()
		if opath {
			return dstOPath | (openFlags & (syscall.O_DIRECTORY | syscall.O_NOFOLLOW))
		}
		fl := openFlags & keptMask
		if app {
			fl |= syscall.O_APPEND
		}
		if nonblock {
			fl |= syscall.O_NONBLOCK
		}
		if noatime {
			fl |= syscall.O_NOATIME
		}
		if direct {
			fl |= syscall.O_DIRECT
		}
		return fl
	}
	if b, ok := desc.(*dstPipeEnd); ok {
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		b.p.mu.Lock()
		opath := b.opath
		openFlags := b.openFlags
		app := b.app
		nonblock := b.nonblock
		noatime := b.noatime
		b.p.mu.Unlock()
		if opath {
			return dstOPath | (openFlags & (syscall.O_DIRECTORY | syscall.O_NOFOLLOW))
		}
		fl := openFlags & keptMask
		if app {
			fl |= syscall.O_APPEND
		}
		if nonblock {
			fl |= syscall.O_NONBLOCK
		}
		if noatime {
			fl |= syscall.O_NOATIME
		}
		return fl
	}
	b := desc.(*dstProcFile)
	dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
	b.mu.Lock()
	opath := b.opath
	openFlags := b.openFlags
	app := b.app
	nonblock := b.nonblock
	noatime := b.noatime
	b.mu.Unlock()
	if opath {
		return dstOPath | (openFlags & (syscall.O_DIRECTORY | syscall.O_NOFOLLOW))
	}
	fl := openFlags & keptMask
	if app {
		fl |= syscall.O_APPEND
	}
	if nonblock {
		fl |= syscall.O_NONBLOCK
	}
	if noatime {
		fl |= syscall.O_NOATIME
	}
	return fl
}

func dstDescSetStatusFlags(desc dstOpenDesc, arg int) (syscall.Errno, bool) {
	if arg&syscall.O_ASYNC != 0 {
		return 0, false
	}
	app := arg&syscall.O_APPEND != 0
	nonblock := arg&syscall.O_NONBLOCK != 0
	noatime := arg&syscall.O_NOATIME != 0
	direct := arg&syscall.O_DIRECT != 0
	if b, ok := desc.(*dstFile); ok {
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), true)
		if err := b.enter(); err != nil {
			return dstFDErr(err), true
		}
		defer b.leave()
		if direct && !b.node.isRegular() {
			return syscall.EINVAL, true
		}
		b.app = app
		b.nonblock = nonblock
		b.noatime = noatime
		b.direct = direct
		return 0, true
	}
	if b, ok := desc.(*dstPipeEnd); ok {
		dstCoarseRecord(uintptr(unsafe.Pointer(b)), true)
		if err := b.enter(); err != nil {
			return dstFDErr(err), true
		}
		defer b.p.mu.Unlock()
		if cerr := b.checkMountConnectedLocked(); cerr != 0 {
			return cerr, true
		}
		if direct {
			return syscall.EINVAL, true
		}
		b.app = app
		b.nonblock = nonblock
		b.noatime = noatime
		return 0, true
	}
	b := desc.(*dstProcFile)
	dstCoarseRecord(uintptr(unsafe.Pointer(b)), true)
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.liveLocked() {
		b.acquireCloseSyncLocked()
		return syscall.EBADF, true
	}
	if noatime && !b.noatime && b.ownerUID != dstSimUID {
		return syscall.EPERM, true
	}
	if direct {
		return syscall.EINVAL, true
	}
	b.app = app
	b.nonblock = nonblock
	b.noatime = noatime
	return 0, true
}

func dstSysFcntl(fd, cmd, arg int) (int, syscall.Errno, bool) {
	if fd < 0 {
		return -1, syscall.EBADF, true
	}
	switch cmd {
	case syscall.F_DUPFD:
		return dstDupMinFD(fd, arg, false)
	case syscall.F_DUPFD_CLOEXEC:
		return dstDupMinFD(fd, arg, true)
	case syscall.F_GETFD:
		dstCoarseDep(dstCoarseFDID(fd), false)
		host, proc := dstFSCurrentNode()
		key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
		dstFDRegistry.mu.Lock()
		var cloexec, ok bool
		if dstFDCurrentEpochLocked() {
			if tbl := dstFDRegistry.procs[key]; tbl != nil {
				if slot := tbl.slots[fd]; slot != nil && !slot.reserved && slot.desc != nil {
					ok = true
					cloexec = slot.cloexec
				}
			}
			if !ok {
				dstAcquireSlotCloseSyncLocked(host, proc, fd)
			}
		}
		dstFDRegistry.mu.Unlock()
		if !ok {
			return -1, syscall.EBADF, true
		}
		if cloexec {
			return syscall.FD_CLOEXEC, 0, true
		}
		return 0, 0, true
	case syscall.F_SETFD:
		dstCoarseDep(dstCoarseFDID(fd), true)
		host, proc := dstFSCurrentNode()
		key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
		dstFDRegistry.mu.Lock()
		var ok bool
		if dstFDCurrentEpochLocked() {
			if tbl := dstFDRegistry.procs[key]; tbl != nil {
				if slot := tbl.slots[fd]; slot != nil && !slot.reserved && slot.desc != nil {
					ok = true
					slot.cloexec = arg&syscall.FD_CLOEXEC != 0
				}
			}
			if !ok {
				dstAcquireSlotCloseSyncLocked(host, proc, fd)
			}
		}
		dstFDRegistry.mu.Unlock()
		if !ok {
			return -1, syscall.EBADF, true
		}
		return 0, 0, true
	case syscall.F_GETFL:
		entry, handled, errno := dstFDLookupMode(fd, true)
		if !handled || errno != 0 {
			return -1, errno, handled
		}
		return dstDescGetStatusFlags(entry.backend), 0, true
	default:
		entry, handled, errno := dstFDLookupMode(fd, false)
		if !handled || errno != 0 {
			return -1, errno, handled
		}
		setErr, setOK := dstDescSetStatusFlags(entry.backend, arg)
		if !setOK {
			return 0, 0, false
		}
		if setErr != 0 {
			return -1, setErr, true
		}
		return 0, 0, true
	}
}

// ---------------------------------------------------------------------------
// Virtual-FD I/O, sync, close, fallocate, and renameat2 hooks.

func dstFDErr(err error) syscall.Errno {
	if err == nil || errors.Is(err, io.EOF) {
		return 0
	}
	if errors.Is(err, poll.ErrFileClosing) {
		return syscall.EBADF
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return syscall.EIO
}

func dstFDCountResult(n int, err error) (int, syscall.Errno, bool) {
	if n > 0 {
		return n, 0, true
	}
	if errno := dstFDErr(err); errno != 0 {
		return -1, errno, true
	}
	return n, 0, true
}

func dstFDZeroRead(entry dstFDEntry, op uint8) syscall.Errno {
	switch b := entry.backend.(type) {
	case *dstFile:
		b.coarseRecordAfterDep(false, false)
		b.diskDelay()
		if err := b.enter(); err != nil {
			return dstFDErr(err)
		}
		defer b.leave()
		if !b.rd {
			return syscall.EBADF
		}
		if b.node.isDir {
			return syscall.EISDIR
		}
		if b.node.isDevice() {
			return 0
		}
		if err := b.diskEIOOp(op); err != nil {
			return dstFDErr(err)
		}
		return 0
	case *dstPipeEnd:
		if op == dstFSOpPread {
			return syscall.ESPIPE
		}
		return b.zeroIO(false)
	default:
		_, err := entry.backend.(*dstProcFile).readForState(nil, nil, true)
		return dstFDErr(err)
	}
}

func dstFDZeroWrite(entry dstFDEntry, op uint8) syscall.Errno {
	switch b := entry.backend.(type) {
	case *dstFile:
		b.coarseRecordAfterDep(false, false)
		b.diskDelay()
		if err := b.enter(); err != nil {
			return dstFDErr(err)
		}
		defer b.leave()
		if !b.wr {
			return syscall.EBADF
		}
		if b.node.isDevice() {
			return 0
		}
		if err := b.diskEIOOp(op); err != nil {
			return dstFDErr(err)
		}
		return 0
	case *dstPipeEnd:
		if op == dstFSOpPwrite {
			return syscall.ESPIPE
		}
		return b.zeroIO(true)
	default:
		_, err := entry.backend.(*dstProcFile).writeForState(nil, true)
		return dstFDErr(err)
	}
}

func dstFDRead(fd int, p []byte) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if len(p) == 0 {
		if errno := dstFDZeroRead(entry, dstFSOpRead); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		read, err := b.readForState(nil, p, true)
		return dstFDCountResult(read, err)
	case *dstPipeEnd:
		read, err := b.readForState(nil, p, true)
		return dstFDCountResult(read, err)
	default:
		read, err := entry.backend.(*dstProcFile).readForState(nil, p, true)
		return dstFDCountResult(read, err)
	}
}

func dstFDWrite(fd int, p []byte) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if len(p) == 0 {
		if errno := dstFDZeroWrite(entry, dstFSOpWrite); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		written, err := b.writeForState(nil, p, false, true)
		return dstFDCountResult(written, err)
	case *dstPipeEnd:
		written, err := b.writeForState(nil, p, true)
		return dstFDCountResult(written, err)
	default:
		written, err := entry.backend.(*dstProcFile).writeForState(nil, true)
		return dstFDCountResult(written, err)
	}
}

func dstFDPread(fd int, p []byte, off int64) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookupMode(fd, true)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if off < 0 {
		return -1, syscall.EINVAL, true
	}
	if dstDescIsOPath(entry.backend) {
		return -1, syscall.EBADF, true
	}
	if len(p) == 0 {
		if errno := dstFDZeroRead(entry, dstFSOpPread); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		read, err := b.preadForState(nil, p, off, true)
		return dstFDCountResult(read, err)
	case *dstPipeEnd:
		read, err := b.preadForState(nil, off, true)
		return dstFDCountResult(read, err)
	default:
		read, err := entry.backend.(*dstProcFile).preadForState(nil, p, off, true)
		return dstFDCountResult(read, err)
	}
}

func dstFDPwrite(fd int, p []byte, off int64) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookupMode(fd, true)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if off < 0 {
		return -1, syscall.EINVAL, true
	}
	if dstDescIsOPath(entry.backend) {
		return -1, syscall.EBADF, true
	}
	if len(p) == 0 {
		if errno := dstFDZeroWrite(entry, dstFSOpPwrite); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		written, err := b.pwriteForState(nil, p, off, true)
		return dstFDCountResult(written, err)
	case *dstPipeEnd:
		written, err := b.pwriteForState(nil, off, true)
		return dstFDCountResult(written, err)
	default:
		written, err := entry.backend.(*dstProcFile).pwriteForState(nil, off, true)
		return dstFDCountResult(written, err)
	}
}

func dstFDSeek(fd int, off int64, whence int) (int64, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	var newOff int64
	var err error
	switch b := entry.backend.(type) {
	case *dstFile:
		newOff, err = b.seekForState(nil, off, whence, true)
	case *dstPipeEnd:
		newOff, err = b.seekForState(nil, true)
	default:
		newOff, err = entry.backend.(*dstProcFile).seekForState(nil, off, whence, true)
	}
	if errno := dstFDErr(err); errno != 0 {
		return -1, errno, true
	}
	return newOff, 0, true
}

func dstFDFsync(fd int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		return dstFDErr(b.syncForState(nil, true)), true
	case *dstPipeEnd:
		return dstFDErr(b.syncForState(nil, true)), true
	default:
		return dstFDErr(entry.backend.(*dstProcFile).syncForState(nil, true)), true
	}
}

func dstFDFdatasync(fd int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		return dstFDErr(b.datasyncOp(true)), true
	case *dstPipeEnd:
		return dstFDErr(b.syncForState(nil, true)), true
	default:
		return dstFDErr(entry.backend.(*dstProcFile).syncForState(nil, true)), true
	}
}

func dstFDClose(fd int) (syscall.Errno, bool) {
	if !dstFDInVirtualRange(fd) {
		return 0, false
	}
	if !dstFSActive() {
		return syscall.EBADF, true
	}
	host, proc := dstFSCurrentNode()
	dstCoarseDep(dstCoarseFDID(fd), true)
	dstCoarseRecord(dstCoarseProcFDTableIDFor(host, proc), false)
	dstKernelSectionEnter()
	defer dstKernelSectionExit()

	key := dstFDKey{epoch: dstFSEpoch(), host: host, proc: proc}
	var ops []dstClosedFDOp
	var finalizes []dstOpenDesc
	var ok bool

	dstFDRegistry.mu.Lock()
	if dstFDCurrentEpochLocked() {
		if tbl := dstFDRegistry.procs[key]; tbl != nil {
			ok = dstCloseSlotAndCollectLocked(host, proc, tbl, fd, true, false, &ops, &finalizes)
			if tbl.empty() {
				delete(dstFDRegistry.procs, key)
			}
		}
		if !ok {
			dstAcquireSlotCloseSyncLocked(host, proc, fd)
		}
	}
	dstFDRegistry.mu.Unlock()
	if !ok {
		return syscall.EBADF, true
	}
	dstFinishClosedFDOps(ops, finalizes)
	return 0, true
}

// dstFDFallocate backs the SYS_FALLOCATE dispatch for unix.Fallocate and
// syscall.Fallocate through the raw syscall trampolines.
func dstFDFallocate(fd int, mode int, off, length int64) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		return dstFDErr(b.fallocateOp(mode, off, length, true)), true
	case *dstPipeEnd:
		b.coarseStateStep(nil, false, true)
		if err := b.enter(); err != nil {
			return dstFDErr(err), true
		}
		defer b.p.mu.Unlock()
		if cerr := b.checkMountConnectedLocked(); cerr != 0 {
			return cerr, true
		}
		if off < 0 || length <= 0 {
			return syscall.EINVAL, true
		}
		if mode&^dstFallocSupportedMask != 0 {
			return syscall.EOPNOTSUPP, true
		}
		if !b.canWrite {
			return syscall.EBADF, true
		}
		return syscall.ESPIPE, true
	default:
		if off < 0 || length <= 0 {
			return syscall.EINVAL, true
		}
		if mode&^dstFallocSupportedMask != 0 {
			return syscall.EOPNOTSUPP, true
		}
		return syscall.EBADF, true
	}
}
