// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package syscall

import (
	"internal/goarch"
	"unsafe"
)

const (
	dstSysFaccessat2 = 439
	dstSysFchmodat2  = 452
)

var dstSysFstatat, dstSysStat, dstSysLstat, dstSysFstat, dstSysStatx = func() (uintptr, uintptr, uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 262, 4, 6, 5, 332
	case "386":
		return 300, 195, 196, 197, 383
	case "arm":
		return 327, 195, 196, 197, 397
	case "arm64", "riscv64":
		return 79, ^uintptr(0), ^uintptr(0), 80, 291
	case "ppc64", "ppc64le":
		return 291, 106, 107, 108, 383
	case "s390x":
		return 293, 106, 107, 108, 379
	}
	panic("dst: stat numbers unknown for " + goarch.GOARCH)
}()

var dstSysAccess, dstSysChmod, dstSysUtimensat64 = func() (uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 21, 90, ^uintptr(0)
	case "386", "arm":
		return 33, 15, 412
	case "ppc64", "ppc64le", "s390x":
		return 33, 15, ^uintptr(0)
	case "arm64", "riscv64":
		return ^uintptr(0), ^uintptr(0), ^uintptr(0)
	}
	panic("dst: access/chmod/utimensat64 numbers unknown for " + goarch.GOARCH)
}()

var dstSysChown, dstSysLchown, dstSysFchown = func() (uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 92, 94, 93
	case "386", "arm", "s390x":
		return 212, 198, 207
	case "ppc64", "ppc64le":
		return 181, 16, 95
	case "arm64", "riscv64":
		return ^uintptr(0), ^uintptr(0), 55
	}
	panic("dst: chown numbers unknown for " + goarch.GOARCH)
}()

var dstSysChown16, dstSysLchown16, dstSysFchown16 = func() (uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "386", "arm":
		return 182, 16, 95
	case "amd64", "arm64", "riscv64", "ppc64", "ppc64le", "s390x":
		return ^uintptr(0), ^uintptr(0), ^uintptr(0)
	}
	panic("dst: chown16 numbers unknown for " + goarch.GOARCH)
}()

var dstSysLink, dstSysSymlink, dstSysReadlink = func() (uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 86, 88, 89
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 9, 83, 85
	case "arm64", "riscv64":
		return ^uintptr(0), ^uintptr(0), ^uintptr(0)
	}
	panic("dst: link/symlink/readlink numbers unknown for " + goarch.GOARCH)
}()

var dstSysRenameat2, dstSysRenameat, dstSysRename = func() (uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 316, 264, 82
	case "386":
		return 353, 302, 38
	case "arm":
		return 382, 329, 38
	case "arm64":
		return 276, 38, ^uintptr(0)
	case "riscv64":
		return 276, ^uintptr(0), ^uintptr(0)
	case "ppc64", "ppc64le":
		return 357, 293, 38
	case "s390x":
		return 347, 295, 38
	}
	panic("dst: rename numbers unknown for " + goarch.GOARCH)
}()

var dstSysUnlink, dstSysRmdir, dstSysMkdir = func() (uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 87, 84, 83
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 10, 40, 39
	case "arm64", "riscv64":
		return ^uintptr(0), ^uintptr(0), ^uintptr(0)
	}
	panic("dst: unlink/rmdir/mkdir numbers unknown for " + goarch.GOARCH)
}()

//go:nosplit
//go:nocheckptr
func dstBytePtr(a uintptr) *byte {
	if a == 0 {
		return nil
	}
	return (*byte)(unsafe.Pointer(a))
}

//go:nosplit
//go:nocheckptr
func dstStatPtr(a uintptr) *Stat_t {
	if a == 0 {
		return nil
	}
	return (*Stat_t)(unsafe.Pointer(a))
}

//go:nosplit
func dstDecodeUID16(arg uintptr) int {
	v := uint16(arg)
	if v == 0xffff {
		return -1
	}
	return int(v)
}

// dstRawAtDispatch handles split-safe *at and path metadata or namespace traps.
// Every uintptr-to-pointer or slice conversion happens here in nosplit code
// before entering a noinline splittable helper.
//
//go:nosplit
//go:nocheckptr
func dstRawAtDispatch(trap, a1, a2, a3, a4, a5 uintptr) (r1 uintptr, err Errno, handled bool) {
	switch trap {
	case dstSysFstatat:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawFstatat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), dstStatPtr(a3), int(int32(a4)))
	case dstSysStat:
		return dstRawFstatat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), dstStatPtr(a2), 0)
	case dstSysLstat:
		return dstRawFstatat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), dstStatPtr(a2), _AT_SYMLINK_NOFOLLOW)
	case dstSysFstat:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawFstat(trap, fd, dstStatPtr(a2))
	case dstSysStatx:
		dirfd, inVirt := dstVirtFDArg(a1)
		var bufp *[256]byte
		if a5 != 0 {
			bufp = (*[256]byte)(unsafe.Pointer(a5))
		}
		return dstRawStatx(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), int(int32(a3)), uint32(a4), bufp)
	case SYS_FACCESSAT:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawFaccessat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), uint32(a3), 0)
	case dstSysFaccessat2:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawFaccessat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), uint32(a3), int(int32(a4)))
	case dstSysAccess:
		return dstRawFaccessat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), uint32(a2), 0)
	case SYS_CHDIR:
		return dstRawChdir(trap, dstBytePtr(a1))
	case SYS_FCHDIR:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawFchdir(trap, fd)
	case SYS_GETCWD:
		hasBuf := a1 != 0
		var out []byte
		if hasBuf && a2 > 0 {
			capN := min(a2, 4096)
			out = unsafe.Slice((*byte)(unsafe.Pointer(a1)), int(capN))
		}
		return dstRawGetcwd(out, hasBuf, a2)
	case SYS_FCHMODAT:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawFchmodat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), uint32(a3), 0)
	case dstSysFchmodat2:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawFchmodat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), uint32(a3), int(int32(a4)))
	case dstSysChmod:
		return dstRawFchmodat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), uint32(a2), 0)
	case SYS_FCHMOD:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawFchmod(trap, fd, uint32(a2))
	case SYS_UTIMENSAT:
		dirfd, inVirt := dstVirtFDArg(a1)
		var tsp *[2]Timespec
		if a3 != 0 {
			tsp = (*[2]Timespec)(unsafe.Pointer(a3))
		}
		return dstRawUtimensat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), tsp, int(int32(a4)))
	case dstSysUtimensat64:
		dirfd, inVirt := dstVirtFDArg(a1)
		var tsp64 *[2][2]int64
		if a3 != 0 {
			tsp64 = (*[2][2]int64)(unsafe.Pointer(a3))
		}
		return dstRawUtimensat64(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), tsp64, int(int32(a4)))
	case SYS_FCHOWNAT:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawFchownat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), int(int32(a3)), int(int32(a4)), int(int32(a5)))
	case dstSysChown:
		return dstRawFchownat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), int(int32(a2)), int(int32(a3)), 0)
	case dstSysLchown:
		return dstRawFchownat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), int(int32(a2)), int(int32(a3)), _AT_SYMLINK_NOFOLLOW)
	case dstSysChown16:
		return dstRawFchownat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), dstDecodeUID16(a2), dstDecodeUID16(a3), 0)
	case dstSysLchown16:
		return dstRawFchownat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), dstDecodeUID16(a2), dstDecodeUID16(a3), _AT_SYMLINK_NOFOLLOW)
	case dstSysFchown:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawFchown(trap, fd, int(int32(a2)), int(int32(a3)))
	case dstSysFchown16:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawFchown(trap, fd, dstDecodeUID16(a2), dstDecodeUID16(a3))
	case SYS_LINKAT:
		oldfd, oldVirt := dstVirtFDArg(a1)
		newfd, newVirt := dstVirtFDArg(a3)
		return dstRawLinkat(trap, oldfd, oldfd == _AT_FDCWD, oldVirt, dstBytePtr(a2), newfd, newfd == _AT_FDCWD, newVirt, dstBytePtr(a4), int(int32(a5)))
	case dstSysLink:
		return dstRawLinkat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), _AT_FDCWD, true, false, dstBytePtr(a2), 0)
	case SYS_SYMLINKAT:
		newfd, newVirt := dstVirtFDArg(a2)
		return dstRawSymlinkat(trap, dstBytePtr(a1), newfd, newfd == _AT_FDCWD, newVirt, dstBytePtr(a3))
	case dstSysSymlink:
		return dstRawSymlinkat(trap, dstBytePtr(a1), _AT_FDCWD, true, false, dstBytePtr(a2))
	case SYS_READLINKAT:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawReadlinkatNosplit(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), a3, a4)
	case dstSysReadlink:
		return dstRawReadlinkatNosplit(trap, _AT_FDCWD, true, false, dstBytePtr(a1), a2, a3)
	case dstSysRenameat2:
		oldfd, oldVirt := dstVirtFDArg(a1)
		newfd, newVirt := dstVirtFDArg(a3)
		return dstRawRenameat2(trap, oldfd, oldfd == _AT_FDCWD, oldVirt, dstBytePtr(a2), newfd, newfd == _AT_FDCWD, newVirt, dstBytePtr(a4), uint32(a5))
	case dstSysRenameat:
		oldfd, oldVirt := dstVirtFDArg(a1)
		newfd, newVirt := dstVirtFDArg(a3)
		return dstRawRenameat2(trap, oldfd, oldfd == _AT_FDCWD, oldVirt, dstBytePtr(a2), newfd, newfd == _AT_FDCWD, newVirt, dstBytePtr(a4), 0)
	case dstSysRename:
		return dstRawRenameat2(trap, _AT_FDCWD, true, false, dstBytePtr(a1), _AT_FDCWD, true, false, dstBytePtr(a2), 0)
	case SYS_UNLINKAT:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawUnlinkat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), int(int32(a3)))
	case dstSysUnlink:
		return dstRawUnlinkat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), 0)
	case dstSysRmdir:
		return dstRawUnlinkat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), _AT_REMOVEDIR)
	case SYS_MKDIRAT:
		dirfd, inVirt := dstVirtFDArg(a1)
		return dstRawMkdirat(trap, dirfd, dirfd == _AT_FDCWD, inVirt, dstBytePtr(a2), uint32(a3))
	case dstSysMkdir:
		return dstRawMkdirat(trap, _AT_FDCWD, true, false, dstBytePtr(a1), uint32(a2))
	}
	return 0, 0, false
}

//go:nosplit
//go:nocheckptr
func dstRawReadlinkatNosplit(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, bufAddr, sz uintptr) (r1 uintptr, err Errno, handled bool) {
	bufsiz := int(int32(sz))
	if bufsiz <= 0 {
		return 0, EINVAL, true
	}
	hasBuf := bufAddr != 0
	clamped := min(bufsiz, 4096)
	var out []byte
	if hasBuf {
		out = unsafe.Slice((*byte)(unsafe.Pointer(bufAddr)), clamped)
	}
	return dstRawReadlinkat(trap, dirfd, useCwd, inVirtRange, pathp, out, hasBuf, clamped)
}

func dstPathArg(p *byte) (path string, pathErr Errno) {
	if p == nil {
		return "", EFAULT
	}
	s, ok := dstCString(p)
	if !ok {
		return "", ENAMETOOLONG
	}
	return s, 0
}

//go:noinline
func dstRawFstatat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, statp *Stat_t, flags int) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryFstatat(dirfd, useCwd, inVirtRange, path, pathErr, statp, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFstat(trap uintptr, fd int, statp *Stat_t) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTryFstat(fd, statp); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawStatx(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, flags int, mask uint32, bufp *[256]byte) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryStatx(dirfd, useCwd, inVirtRange, path, pathErr, flags, mask, bufp); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFaccessat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, mode uint32, flags int) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryFaccessat(dirfd, useCwd, inVirtRange, path, pathErr, mode, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawChdir(trap uintptr, pathp *byte) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryChdir(path, pathErr); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFchdir(trap uintptr, fd int) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTryFchdir(fd); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawGetcwd(out []byte, hasBuf bool, reqSize uintptr) (r1 uintptr, err Errno, handled bool) {
	n, e, ok := dstTryGetcwd(out, hasBuf, reqSize)
	if !ok {
		dstSyscallRefuse(SYS_GETCWD)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(n), 0, true
}

//go:noinline
func dstRawFchmodat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, mode uint32, flags int) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryFchmodat(dirfd, useCwd, inVirtRange, path, pathErr, mode, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFchmod(trap uintptr, fd int, mode uint32) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTryFchmod(fd, mode); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

func dstUtimensPathArg(p *byte) (pathIsNull bool, path string, pathErr Errno) {
	if p == nil {
		return true, "", 0
	}
	s, ok := dstCString(p)
	if !ok {
		return false, "", ENAMETOOLONG
	}
	return false, s, 0
}

//go:noinline
func dstRawUtimensat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, tsp *[2]Timespec, flags int) (r1 uintptr, err Errno, handled bool) {
	pathIsNull, path, pathErr := dstUtimensPathArg(pathp)
	var hasTimes bool
	var sec0, nsec0, sec1, nsec1 int64
	if tsp != nil {
		hasTimes = true
		sec0, nsec0 = int64(tsp[0].Sec), int64(tsp[0].Nsec)
		sec1, nsec1 = int64(tsp[1].Sec), int64(tsp[1].Nsec)
	}
	if e, ok := dstTryUtimensat(dirfd, useCwd, inVirtRange, pathIsNull, path, pathErr, hasTimes, sec0, nsec0, sec1, nsec1, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawUtimensat64(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, tsp64 *[2][2]int64, flags int) (r1 uintptr, err Errno, handled bool) {
	pathIsNull, path, pathErr := dstUtimensPathArg(pathp)
	var hasTimes bool
	var sec0, nsec0, sec1, nsec1 int64
	if tsp64 != nil {
		hasTimes = true
		sec0, nsec0 = tsp64[0][0], tsp64[0][1]
		sec1, nsec1 = tsp64[1][0], tsp64[1][1]
	}
	if e, ok := dstTryUtimensat(dirfd, useCwd, inVirtRange, pathIsNull, path, pathErr, hasTimes, sec0, nsec0, sec1, nsec1, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFchownat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, uid, gid, flags int) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryFchownat(dirfd, useCwd, inVirtRange, path, pathErr, uid, gid, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFchown(trap uintptr, fd, uid, gid int) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTryFchown(fd, uid, gid); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawLinkat(trap uintptr, olddirfd int, oldUseCwd, oldInVirtRange bool, oldp *byte, newdirfd int, newUseCwd, newInVirtRange bool, newp *byte, flags int) (r1 uintptr, err Errno, handled bool) {
	oldpath, oldPathErr := dstPathArg(oldp)
	newpath, newPathErr := dstPathArg(newp)
	if e, ok := dstTryLinkat(olddirfd, oldUseCwd, oldInVirtRange, oldpath, oldPathErr, newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawSymlinkat(trap uintptr, oldp *byte, newdirfd int, newUseCwd, newInVirtRange bool, newp *byte) (r1 uintptr, err Errno, handled bool) {
	oldpath, oldPathErr := dstPathArg(oldp)
	newpath, newPathErr := dstPathArg(newp)
	if e, ok := dstTrySymlinkat(oldpath, oldPathErr, newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawReadlinkat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, out []byte, hasBuf bool, reqMax int) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	n, e, ok := dstTryReadlinkat(dirfd, useCwd, inVirtRange, path, pathErr, out, hasBuf, reqMax)
	if !ok {
		dstSyscallRefuse(trap)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(n), 0, true
}

//go:noinline
func dstRawRenameat2(trap uintptr, olddirfd int, oldUseCwd, oldInVirtRange bool, oldp *byte, newdirfd int, newUseCwd, newInVirtRange bool, newp *byte, flags uint32) (r1 uintptr, err Errno, handled bool) {
	oldpath, oldPathErr := dstPathArg(oldp)
	newpath, newPathErr := dstPathArg(newp)
	if e, ok := dstTryRenameat2(olddirfd, oldUseCwd, oldInVirtRange, oldpath, oldPathErr, newdirfd, newUseCwd, newInVirtRange, newpath, newPathErr, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawUnlinkat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, flags int) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryUnlinkat(dirfd, useCwd, inVirtRange, path, pathErr, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawMkdirat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, mode uint32) (r1 uintptr, err Errno, handled bool) {
	path, pathErr := dstPathArg(pathp)
	if e, ok := dstTryMkdirat(dirfd, useCwd, inVirtRange, path, pathErr, mode); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}
