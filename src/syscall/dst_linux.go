// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package syscall

import _ "unsafe" // for go:linkname

const dstVirtualFDBase = 1 << 30
const dstVirtualFDCount = 1 << 20

// The virtual SOCKET descriptor range, disjoint from (and adjacent to) the
// virtual file range: the numbers net issues for simulated sockets so a
// Dialer.Control / ListenConfig.Control callback's raw setsockopt/getsockopt
// (the golang.org/x/sys/unix path) can be routed to the simulated option
// layer. net declares the same constants (net/dst_sockopt.go); the two
// packages share the range by construction, like os and syscall share the
// file range.
const dstVirtualSockFDBase = dstVirtualFDBase + dstVirtualFDCount
const dstVirtualSockFDCount = 1 << 20

type dstStatfsHook func(path string, buf *Statfs_t) (err Errno, handled bool)
type dstFstatfsHook func(fd int, buf *Statfs_t) (err Errno, handled bool)
type dstOFDFlockHook func(fd int, cmd int, lk *Flock_t) (err Errno, handled bool)
type dstMountHook func(source string, hasSrc bool, target string, fstype string, hasFS bool, flags uintptr, data string) (err Errno, handled bool)
type dstUmount2Hook func(target string, flags int) (err Errno, handled bool)
type dstSetxattrHook func(path, name string, val []byte, flags int, nofollow bool) (err Errno, handled bool)
type dstFsetxattrHook func(fd int, name string, val []byte, flags int) (err Errno, handled bool)
type dstGetxattrHook func(path, name string, nofollow bool) (val []byte, err Errno, handled bool)
type dstFgetxattrHook func(fd int, name string) (val []byte, err Errno, handled bool)
type dstListxattrHook func(path string, nofollow bool) (val []byte, err Errno, handled bool)
type dstFlistxattrHook func(fd int) (val []byte, err Errno, handled bool)
type dstRemovexattrHook func(path, name string, nofollow bool) (err Errno, handled bool)
type dstFremovexattrHook func(fd int, name string) (err Errno, handled bool)
type dstMknodatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32, dev uint64) (err Errno, handled bool)
type dstOpenatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags int, mode uint32) (fd int, err Errno, handled bool)
type dstOpenat2Hook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags, mode, resolve uint64) (fd int, err Errno, handled bool)
type dstDupHook func(oldfd int) (fd int, err Errno, handled bool)
type dstDup2Hook func(oldfd, newfd int) (fd int, err Errno, handled bool)
type dstDup3Hook func(oldfd, newfd, flags int) (fd int, err Errno, handled bool)
type dstFcntlHook func(fd, cmd, arg int) (val int, err Errno, handled bool)
type dstPipe2Hook func(flags int) (rfd, wfd int, err Errno, handled bool)
type dstFstatatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, stat *Stat_t, flags int) (err Errno, handled bool)
type dstStatxHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags int, mask uint32, buf *[256]byte) (err Errno, handled bool)
type dstFaccessatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32, flags int) (err Errno, handled bool)
type dstChdirHook func(path string, pathErr Errno) (err Errno, handled bool)
type dstFchdirHook func(fd int) (err Errno, handled bool)
type dstGetcwdHook func(out []byte, hasBuf bool, reqSize uintptr) (n int, err Errno, handled bool)
type dstFchmodatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32, flags int) (err Errno, handled bool)
type dstFchmodHook func(fd int, mode uint32) (err Errno, handled bool)
type dstUtimensatHook func(dirfd int, useCwd, inVirtRange, pathIsNull bool, path string, pathErr Errno, hasTimes bool, sec0, nsec0, sec1, nsec1 int64, flags int) (err Errno, handled bool)
type dstFchownatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, uid, gid, flags int) (err Errno, handled bool)
type dstFchownHook func(fd, uid, gid int) (err Errno, handled bool)
type dstLinkatHook func(olddirfd int, oldUseCwd, oldInVirtRange bool, oldpath string, oldPathErr Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr Errno, flags int) (err Errno, handled bool)
type dstSymlinkatHook func(oldpath string, oldPathErr Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr Errno) (err Errno, handled bool)
type dstReadlinkatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, out []byte, hasBuf bool, reqMax int) (n int, err Errno, handled bool)
type dstUnlinkatHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags int) (err Errno, handled bool)
type dstMkdiratHook func(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32) (err Errno, handled bool)
type dstRawScalarIOHook func(fd int, buf []byte, hasBuf, accessOk bool, reqCount uintptr, off int64, isWrite, isPos bool) (n int, err Errno, handled bool)
type dstRawVecIOHook func(fd int, iovs []Iovec, hasIovPtr bool, iovcnt int, off int64, flags int, isWrite, isPos, isV2 bool) (n int, err Errno, handled bool)
type dstGetdents64Hook func(fd int, out []byte, hasBuf bool, cnt int) (n int, err Errno, handled bool)
type dstTruncateHook func(path string, pathErr Errno, length int64) (err Errno, handled bool)
type dstFtruncateHook func(fd int, length int64) (err Errno, handled bool)
type dstFadvise64Hook func(fd int, off, length int64, advice int) (err Errno, handled bool)

var dstStatfsHookFn dstStatfsHook
var dstFstatfsHookFn dstFstatfsHook
var dstOFDFlockHookFn dstOFDFlockHook
var dstMountHookFn dstMountHook
var dstUmount2HookFn dstUmount2Hook
var dstSetxattrHookFn dstSetxattrHook
var dstFsetxattrHookFn dstFsetxattrHook
var dstGetxattrHookFn dstGetxattrHook
var dstFgetxattrHookFn dstFgetxattrHook
var dstListxattrHookFn dstListxattrHook
var dstFlistxattrHookFn dstFlistxattrHook
var dstRemovexattrHookFn dstRemovexattrHook
var dstFremovexattrHookFn dstFremovexattrHook
var dstMknodatHookFn dstMknodatHook
var dstOpenatHookFn dstOpenatHook
var dstOpenat2HookFn dstOpenat2Hook
var dstDupHookFn dstDupHook
var dstDup2HookFn dstDup2Hook
var dstDup3HookFn dstDup3Hook
var dstFcntlHookFn dstFcntlHook
var dstPipe2HookFn dstPipe2Hook
var dstFstatatHookFn dstFstatatHook
var dstStatxHookFn dstStatxHook
var dstFaccessatHookFn dstFaccessatHook
var dstChdirHookFn dstChdirHook
var dstFchdirHookFn dstFchdirHook
var dstGetcwdHookFn dstGetcwdHook
var dstFchmodatHookFn dstFchmodatHook
var dstFchmodHookFn dstFchmodHook
var dstUtimensatHookFn dstUtimensatHook
var dstFchownatHookFn dstFchownatHook
var dstFchownHookFn dstFchownHook
var dstLinkatHookFn dstLinkatHook
var dstSymlinkatHookFn dstSymlinkatHook
var dstReadlinkatHookFn dstReadlinkatHook
var dstUnlinkatHookFn dstUnlinkatHook
var dstMkdiratHookFn dstMkdiratHook
var dstRawScalarIOHookFn dstRawScalarIOHook
var dstRawVecIOHookFn dstRawVecIOHook
var dstGetdents64HookFn dstGetdents64Hook
var dstTruncateHookFn dstTruncateHook
var dstFtruncateHookFn dstFtruncateHook
var dstFadvise64HookFn dstFadvise64Hook

//go:linkname dstSetStatfsHook
func dstSetStatfsHook(fn dstStatfsHook) { dstStatfsHookFn = fn }

//go:linkname dstSetFstatfsHook
func dstSetFstatfsHook(fn dstFstatfsHook) { dstFstatfsHookFn = fn }

//go:linkname dstSetOFDFlockHook
func dstSetOFDFlockHook(fn dstOFDFlockHook) { dstOFDFlockHookFn = fn }

//go:linkname dstSetMountHook
func dstSetMountHook(fn dstMountHook) { dstMountHookFn = fn }

//go:linkname dstSetUmount2Hook
func dstSetUmount2Hook(fn dstUmount2Hook) { dstUmount2HookFn = fn }

//go:linkname dstSetSetxattrHook
func dstSetSetxattrHook(fn dstSetxattrHook) { dstSetxattrHookFn = fn }

//go:linkname dstSetFsetxattrHook
func dstSetFsetxattrHook(fn dstFsetxattrHook) { dstFsetxattrHookFn = fn }

//go:linkname dstSetGetxattrHook
func dstSetGetxattrHook(fn dstGetxattrHook) { dstGetxattrHookFn = fn }

//go:linkname dstSetFgetxattrHook
func dstSetFgetxattrHook(fn dstFgetxattrHook) { dstFgetxattrHookFn = fn }

//go:linkname dstSetListxattrHook
func dstSetListxattrHook(fn dstListxattrHook) { dstListxattrHookFn = fn }

//go:linkname dstSetFlistxattrHook
func dstSetFlistxattrHook(fn dstFlistxattrHook) { dstFlistxattrHookFn = fn }

//go:linkname dstSetRemovexattrHook
func dstSetRemovexattrHook(fn dstRemovexattrHook) { dstRemovexattrHookFn = fn }

//go:linkname dstSetFremovexattrHook
func dstSetFremovexattrHook(fn dstFremovexattrHook) { dstFremovexattrHookFn = fn }

//go:linkname dstSetMknodatHook
func dstSetMknodatHook(fn dstMknodatHook) { dstMknodatHookFn = fn }

//go:linkname dstSetOpenatHook
func dstSetOpenatHook(fn dstOpenatHook) { dstOpenatHookFn = fn }

//go:linkname dstSetOpenat2Hook
func dstSetOpenat2Hook(fn dstOpenat2Hook) { dstOpenat2HookFn = fn }

//go:linkname dstSetDupHook
func dstSetDupHook(fn dstDupHook) { dstDupHookFn = fn }

//go:linkname dstSetDup2Hook
func dstSetDup2Hook(fn dstDup2Hook) { dstDup2HookFn = fn }

//go:linkname dstSetDup3Hook
func dstSetDup3Hook(fn dstDup3Hook) { dstDup3HookFn = fn }

//go:linkname dstSetFcntlHook
func dstSetFcntlHook(fn dstFcntlHook) { dstFcntlHookFn = fn }

//go:linkname dstSetPipe2Hook
func dstSetPipe2Hook(fn dstPipe2Hook) { dstPipe2HookFn = fn }

//go:linkname dstSetFstatatHook
func dstSetFstatatHook(fn dstFstatatHook) { dstFstatatHookFn = fn }

//go:linkname dstSetStatxHook
func dstSetStatxHook(fn dstStatxHook) { dstStatxHookFn = fn }

//go:linkname dstSetFaccessatHook
func dstSetFaccessatHook(fn dstFaccessatHook) { dstFaccessatHookFn = fn }

//go:linkname dstSetChdirHook
func dstSetChdirHook(fn dstChdirHook) { dstChdirHookFn = fn }

//go:linkname dstSetFchdirHook
func dstSetFchdirHook(fn dstFchdirHook) { dstFchdirHookFn = fn }

//go:linkname dstSetGetcwdHook
func dstSetGetcwdHook(fn dstGetcwdHook) { dstGetcwdHookFn = fn }

//go:linkname dstSetFchmodatHook
func dstSetFchmodatHook(fn dstFchmodatHook) { dstFchmodatHookFn = fn }

//go:linkname dstSetFchmodHook
func dstSetFchmodHook(fn dstFchmodHook) { dstFchmodHookFn = fn }

//go:linkname dstSetUtimensatHook
func dstSetUtimensatHook(fn dstUtimensatHook) { dstUtimensatHookFn = fn }

//go:linkname dstSetFchownatHook
func dstSetFchownatHook(fn dstFchownatHook) { dstFchownatHookFn = fn }

//go:linkname dstSetFchownHook
func dstSetFchownHook(fn dstFchownHook) { dstFchownHookFn = fn }

//go:linkname dstSetLinkatHook
func dstSetLinkatHook(fn dstLinkatHook) { dstLinkatHookFn = fn }

//go:linkname dstSetSymlinkatHook
func dstSetSymlinkatHook(fn dstSymlinkatHook) { dstSymlinkatHookFn = fn }

//go:linkname dstSetReadlinkatHook
func dstSetReadlinkatHook(fn dstReadlinkatHook) { dstReadlinkatHookFn = fn }

//go:linkname dstSetUnlinkatHook
func dstSetUnlinkatHook(fn dstUnlinkatHook) { dstUnlinkatHookFn = fn }

//go:linkname dstSetMkdiratHook
func dstSetMkdiratHook(fn dstMkdiratHook) { dstMkdiratHookFn = fn }

//go:linkname dstSetRawScalarIOHook
func dstSetRawScalarIOHook(fn dstRawScalarIOHook) { dstRawScalarIOHookFn = fn }

//go:linkname dstSetRawVecIOHook
func dstSetRawVecIOHook(fn dstRawVecIOHook) { dstRawVecIOHookFn = fn }

//go:linkname dstSetGetdents64Hook
func dstSetGetdents64Hook(fn dstGetdents64Hook) { dstGetdents64HookFn = fn }

//go:linkname dstSetTruncateHook
func dstSetTruncateHook(fn dstTruncateHook) { dstTruncateHookFn = fn }

//go:linkname dstSetFtruncateHook
func dstSetFtruncateHook(fn dstFtruncateHook) { dstFtruncateHookFn = fn }

//go:linkname dstSetFadvise64Hook
func dstSetFadvise64Hook(fn dstFadvise64Hook) { dstFadvise64HookFn = fn }

func dstTryStatfs(path string, buf *Statfs_t) (err Errno, handled bool) {
	if !dstHookActive() || dstStatfsHookFn == nil {
		return 0, false
	}
	return dstStatfsHookFn(path, buf)
}

func dstTryFstatfs(fd int, buf *Statfs_t) (err Errno, handled bool) {
	if !dstHookActive() || dstFstatfsHookFn == nil {
		return 0, false
	}
	return dstFstatfsHookFn(fd, buf)
}

func dstTryOFDFlock(fd int, cmd int, lk *Flock_t) (err Errno, handled bool) {
	if !dstHookActive() || dstOFDFlockHookFn == nil {
		return 0, false
	}
	return dstOFDFlockHookFn(fd, cmd, lk)
}

func dstTryMount(source string, hasSrc bool, target string, fstype string, hasFS bool, flags uintptr, data string) (err Errno, handled bool) {
	if !dstHookActive() || dstMountHookFn == nil {
		return 0, false
	}
	return dstMountHookFn(source, hasSrc, target, fstype, hasFS, flags, data)
}

func dstTryUmount2(target string, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstUmount2HookFn == nil {
		return 0, false
	}
	return dstUmount2HookFn(target, flags)
}

func dstTrySetxattr(path, name string, val []byte, flags int, nofollow bool) (err Errno, handled bool) {
	if !dstHookActive() || dstSetxattrHookFn == nil {
		return 0, false
	}
	return dstSetxattrHookFn(path, name, val, flags, nofollow)
}

func dstTryFsetxattr(fd int, name string, val []byte, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstFsetxattrHookFn == nil {
		return 0, false
	}
	return dstFsetxattrHookFn(fd, name, val, flags)
}

func dstTryGetxattr(path, name string, nofollow bool) (val []byte, err Errno, handled bool) {
	if !dstHookActive() || dstGetxattrHookFn == nil {
		return nil, 0, false
	}
	return dstGetxattrHookFn(path, name, nofollow)
}

func dstTryFgetxattr(fd int, name string) (val []byte, err Errno, handled bool) {
	if !dstHookActive() || dstFgetxattrHookFn == nil {
		return nil, 0, false
	}
	return dstFgetxattrHookFn(fd, name)
}

func dstTryListxattr(path string, nofollow bool) (val []byte, err Errno, handled bool) {
	if !dstHookActive() || dstListxattrHookFn == nil {
		return nil, 0, false
	}
	return dstListxattrHookFn(path, nofollow)
}

func dstTryFlistxattr(fd int) (val []byte, err Errno, handled bool) {
	if !dstHookActive() || dstFlistxattrHookFn == nil {
		return nil, 0, false
	}
	return dstFlistxattrHookFn(fd)
}

func dstTryRemovexattr(path, name string, nofollow bool) (err Errno, handled bool) {
	if !dstHookActive() || dstRemovexattrHookFn == nil {
		return 0, false
	}
	return dstRemovexattrHookFn(path, name, nofollow)
}

func dstTryFremovexattr(fd int, name string) (err Errno, handled bool) {
	if !dstHookActive() || dstFremovexattrHookFn == nil {
		return 0, false
	}
	return dstFremovexattrHookFn(fd, name)
}

func dstTryMknodat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32, dev uint64) (err Errno, handled bool) {
	if !dstHookActive() || dstMknodatHookFn == nil {
		return 0, false
	}
	return dstMknodatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, mode, dev)
}

func dstTryOpenat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags int, mode uint32) (fd int, err Errno, handled bool) {
	if !dstHookActive() || dstOpenatHookFn == nil {
		return 0, 0, false
	}
	return dstOpenatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, flags, mode)
}

func dstTryOpenat2(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags, mode, resolve uint64) (fd int, err Errno, handled bool) {
	if !dstHookActive() || dstOpenat2HookFn == nil {
		return 0, 0, false
	}
	return dstOpenat2HookFn(dirfd, useCwd, inVirtRange, path, pathErr, flags, mode, resolve)
}

func dstTryDup(oldfd int) (fd int, err Errno, handled bool) {
	if !dstHookActive() || dstDupHookFn == nil {
		return 0, 0, false
	}
	return dstDupHookFn(oldfd)
}

func dstTryDup2(oldfd, newfd int) (fd int, err Errno, handled bool) {
	if !dstHookActive() || dstDup2HookFn == nil {
		return 0, 0, false
	}
	return dstDup2HookFn(oldfd, newfd)
}

func dstTryDup3(oldfd, newfd, flags int) (fd int, err Errno, handled bool) {
	if !dstHookActive() || dstDup3HookFn == nil {
		return 0, 0, false
	}
	return dstDup3HookFn(oldfd, newfd, flags)
}

func dstTryFcntl(fd, cmd, arg int) (val int, err Errno, handled bool) {
	if !dstHookActive() || dstFcntlHookFn == nil {
		return 0, 0, false
	}
	return dstFcntlHookFn(fd, cmd, arg)
}

func dstTryPipe2(flags int) (rfd, wfd int, err Errno, handled bool) {
	if !dstHookActive() || dstPipe2HookFn == nil {
		return 0, 0, 0, false
	}
	return dstPipe2HookFn(flags)
}

func dstTryFstatat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, stat *Stat_t, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstFstatatHookFn == nil {
		return 0, false
	}
	return dstFstatatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, stat, flags)
}

func dstTryStatx(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags int, mask uint32, buf *[256]byte) (err Errno, handled bool) {
	if !dstHookActive() || dstStatxHookFn == nil {
		return 0, false
	}
	return dstStatxHookFn(dirfd, useCwd, inVirtRange, path, pathErr, flags, mask, buf)
}

func dstTryFaccessat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstFaccessatHookFn == nil {
		return 0, false
	}
	return dstFaccessatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, mode, flags)
}

func dstTryChdir(path string, pathErr Errno) (err Errno, handled bool) {
	if !dstHookActive() || dstChdirHookFn == nil {
		return 0, false
	}
	return dstChdirHookFn(path, pathErr)
}

func dstTryFchdir(fd int) (err Errno, handled bool) {
	if !dstHookActive() || dstFchdirHookFn == nil {
		return 0, false
	}
	return dstFchdirHookFn(fd)
}

func dstTryGetcwd(out []byte, hasBuf bool, reqSize uintptr) (n int, err Errno, handled bool) {
	if !dstHookActive() || dstGetcwdHookFn == nil {
		return 0, 0, false
	}
	return dstGetcwdHookFn(out, hasBuf, reqSize)
}

func dstTryFchmodat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstFchmodatHookFn == nil {
		return 0, false
	}
	return dstFchmodatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, mode, flags)
}

func dstTryFchmod(fd int, mode uint32) (err Errno, handled bool) {
	if !dstHookActive() || dstFchmodHookFn == nil {
		return 0, false
	}
	return dstFchmodHookFn(fd, mode)
}

func dstTryUtimensat(dirfd int, useCwd, inVirtRange, pathIsNull bool, path string, pathErr Errno, hasTimes bool, sec0, nsec0, sec1, nsec1 int64, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstUtimensatHookFn == nil {
		return 0, false
	}
	return dstUtimensatHookFn(dirfd, useCwd, inVirtRange, pathIsNull, path, pathErr, hasTimes, sec0, nsec0, sec1, nsec1, flags)
}

func dstTryFchownat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, uid, gid, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstFchownatHookFn == nil {
		return 0, false
	}
	return dstFchownatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, uid, gid, flags)
}

func dstTryFchown(fd, uid, gid int) (err Errno, handled bool) {
	if !dstHookActive() || dstFchownHookFn == nil {
		return 0, false
	}
	return dstFchownHookFn(fd, uid, gid)
}

func dstTryLinkat(olddirfd int, oldUseCwd, oldInVirtRange bool, oldpath string, oldPathErr Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr Errno, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstLinkatHookFn == nil {
		return 0, false
	}
	return dstLinkatHookFn(olddirfd, oldUseCwd, oldInVirtRange, oldpath, oldPathErr, newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr, flags)
}

func dstTrySymlinkat(oldpath string, oldPathErr Errno, newdirfd int, newUseCwd, newInVirtRange bool, newpath string, newPathErr Errno) (err Errno, handled bool) {
	if !dstHookActive() || dstSymlinkatHookFn == nil {
		return 0, false
	}
	return dstSymlinkatHookFn(oldpath, oldPathErr, newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr)
}

func dstTryReadlinkat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, out []byte, hasBuf bool, reqMax int) (n int, err Errno, handled bool) {
	if !dstHookActive() || dstReadlinkatHookFn == nil {
		return 0, 0, false
	}
	return dstReadlinkatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, out, hasBuf, reqMax)
}

func dstTryUnlinkat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, flags int) (err Errno, handled bool) {
	if !dstHookActive() || dstUnlinkatHookFn == nil {
		return 0, false
	}
	return dstUnlinkatHookFn(dirfd, useCwd, inVirtRange, path, pathErr, flags)
}

func dstTryMkdirat(dirfd int, useCwd, inVirtRange bool, path string, pathErr Errno, mode uint32) (err Errno, handled bool) {
	if !dstHookActive() || dstMkdiratHookFn == nil {
		return 0, false
	}
	return dstMkdiratHookFn(dirfd, useCwd, inVirtRange, path, pathErr, mode)
}

func dstTryRawScalarIO(fd int, buf []byte, hasBuf, accessOk bool, reqCount uintptr, off int64, isWrite, isPos bool) (n int, err Errno, handled bool) {
	if !dstHookActive() || dstRawScalarIOHookFn == nil {
		return 0, 0, false
	}
	return dstRawScalarIOHookFn(fd, buf, hasBuf, accessOk, reqCount, off, isWrite, isPos)
}

func dstTryRawVecIO(fd int, iovs []Iovec, hasIovPtr bool, iovcnt int, off int64, flags int, isWrite, isPos, isV2 bool) (n int, err Errno, handled bool) {
	if !dstHookActive() || dstRawVecIOHookFn == nil {
		return 0, 0, false
	}
	return dstRawVecIOHookFn(fd, iovs, hasIovPtr, iovcnt, off, flags, isWrite, isPos, isV2)
}

func dstTryGetdents64(fd int, out []byte, hasBuf bool, cnt int) (n int, err Errno, handled bool) {
	if !dstHookActive() || dstGetdents64HookFn == nil {
		return 0, 0, false
	}
	return dstGetdents64HookFn(fd, out, hasBuf, cnt)
}

func dstTryTruncate(path string, pathErr Errno, length int64) (err Errno, handled bool) {
	if !dstHookActive() || dstTruncateHookFn == nil {
		return 0, false
	}
	return dstTruncateHookFn(path, pathErr, length)
}

func dstTryFtruncate(fd int, length int64) (err Errno, handled bool) {
	if !dstHookActive() || dstFtruncateHookFn == nil {
		return 0, false
	}
	return dstFtruncateHookFn(fd, length)
}

func dstTryFadvise64(fd int, off, length int64, advice int) (err Errno, handled bool) {
	if !dstHookActive() || dstFadvise64HookFn == nil {
		return 0, false
	}
	return dstFadvise64HookFn(fd, off, length, advice)
}

// dstSyscallHostClose reports whether a bubble goroutine is closing a real
// (non-virtual) fd number. Such a close must NEVER reach the real kernel: the
// harness and the simulated process share the one real fd table, so a close
// of a currently-free number races the harness assigning that number to a new
// fd (a page-cache memfd, or the runtime's own lazily-created netpoll epoll
// fd) between the fence check and the kernel dispatch — the closing M is
// already mid-flight when sysmon's syscall retake hands its P to the
// allocating goroutine. A bubble goroutine can never MINT a real fd (the
// interception boundary refuses open/socket/pipe/dup), so it owns no real fd
// to legitimately close; every real close is a daemonize-style sweep of a
// number outside its simulated namespace. Answered EBADF — exactly what a fd
// it never opened returns — closing the TOCTOU window for the whole host-fd
// space rather than re-homing one fd class. Every non-close raw operation on
// a real fd hits dstSyscallRefuse uniformly so harness-owned descriptor
// numbers (such as page-cache memfds) are indistinguishable from any other
// real fd number. Virtual-range closes via Syscall/Syscall6 dispatch through
// dstRawDispatch; a RawSyscall/RawSyscall6 close of a virtual number falls
// through to dstSyscallRefuse.
//
// dstVirtFDArg truncates a raw syscall register to the kernel's 32-bit int
// file-descriptor argument and reports whether it lies in the per-process
// simulated virtual-FD window.
//
//go:nosplit
func dstVirtFDArg(a uintptr) (fd int, ok bool) {
	fd = int(int32(a))
	return fd, fd >= dstVirtualFDBase && fd < dstVirtualFDBase+dstVirtualFDCount
}

// dstSimFDArg reports whether a 32-bit descriptor argument belongs to the
// simulated descriptor layer rather than a real non-negative host fd: either
// an in-range virtual descriptor or a negative descriptor such as -1 from a
// closed simulated *os.File.Fd(), which can never name a host descriptor and
// returns EBADF cleanly instead of panicking at the raw fence.
//
//go:nosplit
func dstSimFDArg(a uintptr) (fd int, ok bool) {
	fd, inVirt := dstVirtFDArg(a)
	return fd, fd < 0 || inVirt
}

//go:nosplit
func dstSyscallHostClose(trap, fd uintptr) bool {
	if trap != SYS_CLOSE {
		return false
	}
	_, inVirt := dstVirtFDArg(fd)
	return !inVirt
}

// dstSyscallRefuse panics with the standard unsupported-under-simulation shape,
// naming the fenced trap number so the escape is diagnosable (a raw syscall has
// no honest call site the way os.File.Fd does). It is deliberately NOT nosplit
// and NOT inlined: it is the cold refusal path, so the trampolines stay nosplit
// for the common fence-passing path, and the panic — which grows the stack —
// runs only once we have decided not to perform the syscall, where the
// trampoline's uintptr arguments are already dead. Reached only from a genuine
// bubble goroutine (never the norace post-fork child, which reads false), so
// panicking here always has a healthy stack and a P.
//
//go:noinline
func dstSyscallRefuse(trap uintptr) {
	panic("syscall: raw syscall " + dstUitoa(uint(trap)) + " unsupported under deterministic simulation")
}

// dstUitoa renders trap in decimal without pulling a formatting dependency into
// the syscall package. Cold path only.
func dstUitoa(v uint) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
