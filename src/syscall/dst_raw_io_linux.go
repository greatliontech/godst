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
	dstMaxRWCount       uintptr = 0x7ffff000
	dstUioMaxIov        int     = 1024
	dstGetdentsMaxSlice int     = 1 << 20
)

const (
	dstArchAmd64 uint8 = iota
	dstArch386
	dstArchArm
	dstArchArm64
	dstArchRiscv64
	dstArchPpc64
	dstArchPpc64le
	dstArchS390x
)

//go:linkname dstArchCode
func dstArchCode(arch string) uint8 {
	switch arch {
	case "amd64":
		return dstArchAmd64
	case "386":
		return dstArch386
	case "arm":
		return dstArchArm
	case "arm64":
		return dstArchArm64
	case "riscv64":
		return dstArchRiscv64
	case "ppc64":
		return dstArchPpc64
	case "ppc64le":
		return dstArchPpc64le
	default:
		return dstArchS390x
	}
}

var dstCurrentArch = dstArchCode(goarch.GOARCH)

//go:linkname dstRawIOTrapsForArch
func dstRawIOTrapsForArch(arch uint8) (preadv2, pwritev2, llseek, truncate64, ftruncate64, fadvise64, fadvise64_64, armFadvise64_64 uintptr) {
	const none = ^uintptr(0)
	switch arch {
	case dstArchAmd64:
		return 327, 328, none, none, none, 221, none, none
	case dstArch386:
		return 378, 379, 140, 193, 194, 250, 272, none
	case dstArchArm:
		return 392, 393, 140, 193, 194, none, none, 270
	case dstArchArm64, dstArchRiscv64:
		return 286, 287, none, none, none, 223, none, none
	case dstArchPpc64, dstArchPpc64le:
		return 380, 381, 140, none, none, 233, none, none
	default:
		return 376, 377, none, none, none, 253, none, none
	}
}

var (
	dstSysPreadv2,
	dstSysPwritev2,
	dstSysLlseek,
	dstSysTruncate64,
	dstSysFtruncate64,
	dstSysFadvise64,
	dstSysFadvise64_64,
	dstSysArmFadvise64_64 = dstRawIOTrapsForArch(dstCurrentArch)
)

//go:linkname dstDecodePread64Off
//go:nosplit
func dstDecodePread64Off(arch uint8, ptrSize int, a4, a5, a6 uintptr) int64 {
	if ptrSize == 8 {
		return int64(a4)
	}
	if arch == dstArchArm {
		return int64(uint64(uint32(a5)) | uint64(uint32(a6))<<32)
	}
	return int64(uint64(uint32(a4)) | uint64(uint32(a5))<<32)
}

//go:linkname dstDecodePosHiLo
//go:nosplit
func dstDecodePosHiLo(ptrSize int, a4, a5 uintptr) int64 {
	if ptrSize == 8 {
		return int64(a4)
	}
	return int64(uint64(uint32(a4)) | uint64(uint32(a5))<<32)
}

//go:linkname dstDecodeLseekOff
//go:nosplit
func dstDecodeLseekOff(ptrSize int, a2 uintptr) int64 {
	if ptrSize == 8 {
		return int64(a2)
	}
	return int64(int32(a2))
}

//go:linkname dstDecodeLlseekOff
//go:nosplit
func dstDecodeLlseekOff(a2, a3 uintptr) int64 {
	return int64(uint64(uint32(a2))<<32 | uint64(uint32(a3)))
}

//go:linkname dstDecodeTruncateOff
//go:nosplit
func dstDecodeTruncateOff(ptrSize int, a2 uintptr) int64 {
	if ptrSize == 8 {
		return int64(a2)
	}
	return int64(int32(a2))
}

//go:linkname dstDecodeTruncate64Off
//go:nosplit
func dstDecodeTruncate64Off(arch uint8, a2, a3, a4 uintptr) int64 {
	if arch == dstArchArm {
		return int64(uint64(uint32(a3)) | uint64(uint32(a4))<<32)
	}
	return int64(uint64(uint32(a2)) | uint64(uint32(a3))<<32)
}

//go:linkname dstDecodeFadvise64
//go:nosplit
func dstDecodeFadvise64(arch uint8, ptrSize int, is64_64 bool, a2, a3, a4, a5, a6 uintptr) (off, length int64, advice int) {
	if arch == dstArchArm {
		advice = int(int32(a2))
		off = int64(uint64(uint32(a3)) | uint64(uint32(a4))<<32)
		length = int64(uint64(uint32(a5)) | uint64(uint32(a6))<<32)
		return off, length, advice
	}
	if ptrSize == 8 {
		return int64(a2), int64(a3), int(int32(a4))
	}
	off = int64(uint64(uint32(a2)) | uint64(uint32(a3))<<32)
	if is64_64 {
		length = int64(uint64(uint32(a4)) | uint64(uint32(a5))<<32)
		advice = int(int32(a6))
		return off, length, advice
	}
	length = int64(uint32(a4))
	advice = int(int32(a5))
	return off, length, advice
}

//go:linkname dstLseekResultFitsArch
func dstLseekResultFitsArch(ptrSize int, newOff int64) bool {
	return ptrSize == 8 || newOff == int64(int32(newOff))
}

// dstRawIODispatch handles split-safe raw virtual-FD data, vectored, directory,
// seek, size, and page-cache advice traps. Every uintptr-to-pointer or slice
// conversion runs here in nosplit code before entering a noinline helper.
//
//go:nosplit
//go:nocheckptr
func dstRawIODispatch(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1 uintptr, err Errno, handled bool) {
	switch trap {
	case SYS_WRITE:
		// Ungranted bubble writes to standard output or standard error (fd 1/2)
		// route to the per-run off-heap stdio buffer rather than escaping to the
		// host stream or tripping the raw fence.
		rawFD := int(int32(a1))
		if rawFD == 1 || rawFD == 2 {
			if a3 == 0 {
				return 0, 0, true
			}
			if (goarch.PtrSize == 8 && int64(a3) < 0) || a2 == 0 || a3 > ^uintptr(0)-a2 {
				return 0, EFAULT, true
			}
			data := unsafe.Slice((*byte)(unsafe.Pointer(a2)), int(min(a3, dstMaxRWCount)))
			return dstRawStdioWrite(rawFD, data)
		}
		return dstRawScalarIONosplit(trap, a1, a2, a3, 0, true, false)
	case SYS_READ:
		return dstRawScalarIONosplit(trap, a1, a2, a3, 0, false, false)
	case SYS_PREAD64, SYS_PWRITE64:
		off := dstDecodePread64Off(dstCurrentArch, goarch.PtrSize, a4, a5, a6)
		return dstRawScalarIONosplit(trap, a1, a2, a3, off, trap == SYS_PWRITE64, true)
	case SYS_READV, SYS_WRITEV:
		return dstRawVecIONosplit(trap, a1, a2, a3, 0, 0, trap == SYS_WRITEV, false, false)
	case SYS_PREADV, SYS_PWRITEV:
		off := dstDecodePosHiLo(goarch.PtrSize, a4, a5)
		return dstRawVecIONosplit(trap, a1, a2, a3, off, 0, trap == SYS_PWRITEV, true, false)
	case dstSysPreadv2, dstSysPwritev2:
		off := dstDecodePosHiLo(goarch.PtrSize, a4, a5)
		return dstRawVecIONosplit(trap, a1, a2, a3, off, int(int32(a6)), trap == dstSysPwritev2, true, true)
	case SYS_GETDENTS64:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		cnt := int(int32(a3))
		hasBuf := a2 != 0
		var out []byte
		if hasBuf && cnt > 0 {
			clamped := min(cnt, dstGetdentsMaxSlice)
			if uintptr(clamped) <= ^uintptr(0)-a2 {
				out = unsafe.Slice((*byte)(unsafe.Pointer(a2)), clamped)
			} else {
				hasBuf = false
			}
		}
		return dstRawGetdents64(fd, out, hasBuf, cnt)
	case SYS_LSEEK:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawLseek(fd, dstDecodeLseekOff(goarch.PtrSize, a2), int(uint32(a3)))
	case dstSysLlseek:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		var resPtr *int64
		if a4 != 0 {
			resPtr = (*int64)(unsafe.Pointer(a4))
		}
		return dstRawLlseek(fd, dstDecodeLlseekOff(a2, a3), resPtr, int(uint32(a5)))
	case SYS_TRUNCATE:
		return dstRawTruncate(dstBytePtr(a1), dstDecodeTruncateOff(goarch.PtrSize, a2))
	case dstSysTruncate64:
		return dstRawTruncate(dstBytePtr(a1), dstDecodeTruncate64Off(dstCurrentArch, a2, a3, a4))
	case SYS_FTRUNCATE:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawFtruncate(fd, dstDecodeTruncateOff(goarch.PtrSize, a2))
	case dstSysFtruncate64:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawFtruncate(fd, dstDecodeTruncate64Off(dstCurrentArch, a2, a3, a4))
	case dstSysFadvise64, dstSysFadvise64_64, dstSysArmFadvise64_64:
		fd, ok := dstSimFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		off, length, advice := dstDecodeFadvise64(dstCurrentArch, goarch.PtrSize, trap == dstSysFadvise64_64, a2, a3, a4, a5, a6)
		return dstRawFadvise64(fd, off, length, advice)
	}
	return 0, 0, false
}

//go:nosplit
//go:nocheckptr
func dstRawScalarIONosplit(trap, fdArg, bufAddr, reqCount uintptr, off int64, isWrite, isPos bool) (r1 uintptr, err Errno, handled bool) {
	fd, ok := dstSimFDArg(fdArg)
	if !ok {
		return 0, 0, false
	}
	hasBuf := bufAddr != 0
	accessOk := (goarch.PtrSize == 4 || int64(reqCount) >= 0) && (!hasBuf || reqCount <= ^uintptr(0)-bufAddr)
	var buf []byte
	if hasBuf && accessOk && reqCount > 0 {
		buf = unsafe.Slice((*byte)(unsafe.Pointer(bufAddr)), int(min(reqCount, dstMaxRWCount)))
	}
	return dstRawScalarIO(fd, buf, hasBuf, accessOk, reqCount, off, isWrite, isPos)
}

//go:nosplit
//go:nocheckptr
func dstRawVecIONosplit(trap, fdArg, iovAddr, iovcntArg uintptr, off int64, flags int, isWrite, isPos, isV2 bool) (r1 uintptr, err Errno, handled bool) {
	fd, ok := dstSimFDArg(fdArg)
	if !ok {
		return 0, 0, false
	}
	iovcnt := int(int32(iovcntArg))
	hasIovPtr := iovAddr != 0
	var iovs []Iovec
	if hasIovPtr && iovcnt > 0 && iovcnt <= dstUioMaxIov {
		iovBytes := uintptr(iovcnt) * unsafe.Sizeof(Iovec{})
		if iovBytes <= ^uintptr(0)-iovAddr {
			iovs = unsafe.Slice((*Iovec)(unsafe.Pointer(iovAddr)), iovcnt)
		} else {
			hasIovPtr = false
		}
	}
	return dstRawVecIO(fd, iovs, hasIovPtr, iovcnt, off, flags, isWrite, isPos, isV2)
}

//go:noinline
func dstRawScalarIO(fd int, buf []byte, hasBuf, accessOk bool, reqCount uintptr, off int64, isWrite, isPos bool) (r1 uintptr, err Errno, handled bool) {
	n, e, ok := dstTryRawScalarIO(fd, buf, hasBuf, accessOk, reqCount, off, isWrite, isPos)
	if !ok || e != 0 {
		return 0, e, ok
	}
	return uintptr(n), 0, true
}

//go:noinline
func dstRawVecIO(fd int, iovs []Iovec, hasIovPtr bool, iovcnt int, off int64, flags int, isWrite, isPos, isV2 bool) (r1 uintptr, err Errno, handled bool) {
	n, e, ok := dstTryRawVecIO(fd, iovs, hasIovPtr, iovcnt, off, flags, isWrite, isPos, isV2)
	if !ok || e != 0 {
		return 0, e, ok
	}
	return uintptr(n), 0, true
}

//go:noinline
func dstRawGetdents64(fd int, out []byte, hasBuf bool, cnt int) (r1 uintptr, err Errno, handled bool) {
	n, e, ok := dstTryGetdents64(fd, out, hasBuf, cnt)
	if !ok || e != 0 {
		return 0, e, ok
	}
	return uintptr(n), 0, true
}

//go:noinline
func dstRawLseek(fd int, off int64, whence int) (r1 uintptr, err Errno, handled bool) {
	newOff, e, ok := dstTrySeek(fd, off, whence)
	if !ok || e != 0 {
		return 0, e, ok
	}
	if !dstLseekResultFitsArch(goarch.PtrSize, newOff) {
		return 0, EOVERFLOW, true
	}
	return uintptr(newOff), 0, true
}

//go:noinline
func dstRawLlseek(fd int, off int64, resPtr *int64, whence int) (r1 uintptr, err Errno, handled bool) {
	newOff, e, ok := dstTrySeek(fd, off, whence)
	if !ok || e != 0 {
		return 0, e, ok
	}
	if resPtr == nil {
		return 0, EFAULT, true
	}
	*resPtr = newOff
	return 0, 0, true
}

//go:noinline
func dstRawTruncate(pathp *byte, length int64) (r1 uintptr, err Errno, handled bool) {
	var path string
	var pathErr Errno
	if length >= 0 {
		path, pathErr = dstPathArg(pathp)
	}
	e, ok := dstTryTruncate(path, pathErr, length)
	return 0, e, ok
}

//go:noinline
func dstRawFtruncate(fd int, length int64) (r1 uintptr, err Errno, handled bool) {
	e, ok := dstTryFtruncate(fd, length)
	return 0, e, ok
}

//go:noinline
func dstRawFadvise64(fd int, off, length int64, advice int) (r1 uintptr, err Errno, handled bool) {
	e, ok := dstTryFadvise64(fd, off, length, advice)
	return 0, e, ok
}
