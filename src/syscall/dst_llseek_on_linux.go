// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux && (386 || arm)

package syscall

import (
	"internal/goarch"
	"unsafe"
)

func rawSeek(fd int, offset int64, whence int) (newoffset int64, err Errno)

//go:linkname dstLlseekErrOffset
func dstLlseekErrOffset(arch string) int64 {
	if arch == "arm" {
		return 0
	}
	return -1
}

//go:linkname seek
func seek(fd int, offset int64, whence int) (newoffset int64, err Errno) {
	if dstSimFenced {
		if r0, e1, handled := dstTrySeek(fd, offset, whence); handled {
			if e1 != 0 {
				return dstLlseekErrOffset(goarch.GOARCH), e1
			}
			return r0, 0
		}
		if dstFenceActive() {
			if dstHostIOActive() {
				var off int64
				_, _, e := RawSyscall6(SYS__LLSEEK, uintptr(fd), uintptr(offset>>32), uintptr(offset), uintptr(unsafe.Pointer(&off)), uintptr(whence), 0)
				if e != 0 {
					return dstLlseekErrOffset(goarch.GOARCH), e
				}
				return off, 0
			}
			dstSyscallRefuse(SYS__LLSEEK)
		}
	}
	return rawSeek(fd, offset, whence)
}

func Seek(fd int, offset int64, whence int) (newoffset int64, err error) {
	newoffset, errno := seek(fd, offset, whence)
	if errno != 0 {
		return 0, errno
	}
	return newoffset, nil
}
