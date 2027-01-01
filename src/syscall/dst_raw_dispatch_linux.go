// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package syscall

import (
	"internal/goarch"
	"unsafe"
)

// Split-safe raw-boundary dispatch.
//
// The named Linux wrappers (syscall.Read, .Fdatasync, .Flock, .Madvise, …)
// already route a virtual descriptor or a simulated mapping to the file backend.
// But `golang.org/x/sys/unix` — which real database code uses for
// Fdatasync/Madvise/ClockGettime — does not call those wrappers: its asm enters
// the generic trampolines directly. So `unix.Fdatasync(fd)` is
// `syscall.Syscall(SYS_FDATASYNC, fd, 0, 0)`, a different path through the
// interception boundary, which used to refuse an operation the model implements.
// This file makes the two paths one operation.
//
// TWO CONSTRAINTS SHAPE EVERY LINE BELOW, and both are about stack growth.
//
// (1) Syscall and Syscall6 are //go:uintptrkeepalive //go:nosplit, and the
// comment on them says why: "stack copying does not account for
// uintptrkeepalive, so the stack must not grow" — a uintptr argument that is a
// converted pointer is NOT adjusted when the stack moves. So a call that can
// grow the stack must never precede a FALL-THROUGH to the kernel: the address
// the trampoline then passes would be stale. dstRawDispatch is therefore nosplit
// itself, and decides "not mine" (handled=false) with cheap register tests only,
// before any call that can allocate or lock. Once it decides an operation IS the
// simulation's, it never falls through — it returns the backend's result or
// refuses. The uintptr→pointer conversions happen here, in nosplit code, so the
// splittable helpers receive REAL pointers, which a stack copy does adjust.
//
// (2) The helpers call into the os backend, which allocates and takes locks:
// they can grow the stack. That is fine before entersyscall (the goroutine has a
// P) and fatal after it. Syscall and Syscall6 fence BEFORE entersyscall, so they
// dispatch. RawSyscall and RawSyscall6 do not — Syscall reaches RawSyscall6
// after entersyscall, and RawSyscall may run post-fork with no P at all — so
// they keep refusing the virtual-fd range outright. A virtual fd handed to a raw
// trampoline still meets the fence; that is the documented shape.
//
// Anything outside the dispatched set — an unmodeled operation, a host fd, an
// address that is not a simulated mapping — falls through to the fence.

// dstRawDispatch answers whether a raw syscall is the simulation's, and if so
// performs it. handled=false means "not mine, proceed to the kernel", and is
// reached only through tests that cannot grow the stack. It must stay nosplit
// for that guarantee to hold.
//
// //go:nocheckptr because a mapping operation's address arrives as a bare
// uintptr and must be turned back into the Go pointer it was: the trampoline's
// //go:uintptrkeepalive is what makes that provenance valid (the caller's
// pointer is alive across this call), and checkptr cannot see it. The
// conversion is the sanctioned uintptr→unsafe.Pointer(4) pattern, as in
// exec_linux.go's own dispatch of caller-supplied addresses.
//
//go:nosplit
//go:nocheckptr
func dstRawDispatch(trap, a1, a2, a3, a4, a5, a6 uintptr) (r1 uintptr, err Errno, handled bool) {
	if trap == ^uintptr(0) {
		return 0, 0, false
	}
	if r1, err, handled := dstRawNbDispatch(trap, a1, a2); handled {
		return r1, err, true
	}
	if trap == SYS_MOUNT {
		var srcp, tgtp, fsp, datap *byte
		if a1 != 0 {
			srcp = (*byte)(unsafe.Pointer(a1))
		}
		if a2 != 0 {
			tgtp = (*byte)(unsafe.Pointer(a2))
		}
		if a3 != 0 {
			fsp = (*byte)(unsafe.Pointer(a3))
		}
		if a5 != 0 {
			datap = (*byte)(unsafe.Pointer(a5))
		}
		return dstRawMount(srcp, tgtp, fsp, a4, datap)
	}
	if trap == SYS_UMOUNT2 || trap == dstSysUmount {
		flags := 0
		if trap == SYS_UMOUNT2 {
			flags = int(int32(a2))
			if flags&^0xf != 0 {
				return 0, EINVAL, true
			}
		}
		if a1 == 0 {
			return 0, EFAULT, true
		}
		return dstRawUmount2(trap, (*byte)(unsafe.Pointer(a1)), flags)
	}
	if trap == dstSysMknod {
		var pathp *byte
		if a1 != 0 {
			pathp = (*byte)(unsafe.Pointer(a1))
		}
		return dstRawMknodat(trap, _AT_FDCWD, true, false, pathp, uint32(a2), uint64(a3))
	}
	if trap == SYS_MKNODAT {
		dirfd, inVirtRange := dstVirtFDArg(a1)
		useCwd := dirfd == _AT_FDCWD
		var pathp *byte
		if a2 != 0 {
			pathp = (*byte)(unsafe.Pointer(a2))
		}
		return dstRawMknodat(trap, dirfd, useCwd, inVirtRange, pathp, uint32(a3), uint64(a4))
	}
	if trap == dstSysOpen {
		var pathp *byte
		if a1 != 0 {
			pathp = (*byte)(unsafe.Pointer(a1))
		}
		return dstRawOpenat(trap, _AT_FDCWD, true, false, pathp, int(int32(a2)), uint32(a3))
	}
	if trap == dstSysCreat {
		var pathp *byte
		if a1 != 0 {
			pathp = (*byte)(unsafe.Pointer(a1))
		}
		return dstRawOpenat(trap, _AT_FDCWD, true, false, pathp, O_CREAT|O_WRONLY|O_TRUNC, uint32(a2))
	}
	if trap == SYS_OPENAT {
		dirfd, inVirtRange := dstVirtFDArg(a1)
		useCwd := dirfd == _AT_FDCWD
		var pathp *byte
		if a2 != 0 {
			pathp = (*byte)(unsafe.Pointer(a2))
		}
		return dstRawOpenat(trap, dirfd, useCwd, inVirtRange, pathp, int(int32(a3)), uint32(a4))
	}
	if trap == dstSysOpenat2 {
		if a4 < 24 {
			return 0, EINVAL, true
		}
		if a4 > 4096 {
			return 0, E2BIG, true
		}
		if a3 == 0 {
			return 0, EFAULT, true
		}
		dirfd, inVirtRange := dstVirtFDArg(a1)
		useCwd := dirfd == _AT_FDCWD
		var pathp *byte
		if a2 != 0 {
			pathp = (*byte)(unsafe.Pointer(a2))
		}
		howSlice := unsafe.Slice((*byte)(unsafe.Pointer(a3)), int(a4))
		return dstRawOpenat2(dirfd, useCwd, inVirtRange, pathp, howSlice)
	}
	if trap == SYS_DUP {
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawDup(fd)
	}
	if trap == dstSysDup2 {
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawDup2(trap, fd, int(int32(a2)))
	}
	if trap == SYS_DUP3 {
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		return dstRawDup3(fd, int(int32(a2)), int(int32(a3)))
	}
	switch trap {
	case SYS_SETXATTR, SYS_LSETXATTR:
		flags := int(int32(a5))
		if flags&^0x3 != 0 {
			return 0, EINVAL, true
		}
		if a2 == 0 {
			return 0, EFAULT, true
		}
		var pathp, valp *byte
		if a1 != 0 {
			pathp = (*byte)(unsafe.Pointer(a1))
		}
		if a3 != 0 {
			valp = (*byte)(unsafe.Pointer(a3))
		}
		return dstRawSetxattr(trap, pathp, (*byte)(unsafe.Pointer(a2)), valp, a4, flags, trap == SYS_LSETXATTR)
	case SYS_FSETXATTR:
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		flags := int(int32(a5))
		if flags&^0x3 != 0 {
			return 0, EINVAL, true
		}
		if a2 == 0 {
			return 0, EFAULT, true
		}
		var valp *byte
		if a3 != 0 {
			valp = (*byte)(unsafe.Pointer(a3))
		}
		return dstRawFsetxattr(fd, (*byte)(unsafe.Pointer(a2)), valp, a4, flags)
	case SYS_GETXATTR, SYS_LGETXATTR:
		if a2 == 0 {
			return 0, EFAULT, true
		}
		var pathp, valp *byte
		if a1 != 0 {
			pathp = (*byte)(unsafe.Pointer(a1))
		}
		if a3 != 0 {
			valp = (*byte)(unsafe.Pointer(a3))
		}
		return dstRawGetxattr(trap, pathp, (*byte)(unsafe.Pointer(a2)), valp, a4, trap == SYS_LGETXATTR)
	case SYS_FGETXATTR:
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		if a2 == 0 {
			return 0, EFAULT, true
		}
		var valp *byte
		if a3 != 0 {
			valp = (*byte)(unsafe.Pointer(a3))
		}
		return dstRawFgetxattr(fd, (*byte)(unsafe.Pointer(a2)), valp, a4)
	case SYS_LISTXATTR, SYS_LLISTXATTR:
		if a1 == 0 {
			return 0, EFAULT, true
		}
		var listp *byte
		if a2 != 0 {
			listp = (*byte)(unsafe.Pointer(a2))
		}
		return dstRawListxattr(trap, (*byte)(unsafe.Pointer(a1)), listp, a3, trap == SYS_LLISTXATTR)
	case SYS_FLISTXATTR:
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		var listp *byte
		if a2 != 0 {
			listp = (*byte)(unsafe.Pointer(a2))
		}
		return dstRawFlistxattr(fd, listp, a3)
	case SYS_REMOVEXATTR, SYS_LREMOVEXATTR:
		if a2 == 0 {
			return 0, EFAULT, true
		}
		var pathp *byte
		if a1 != 0 {
			pathp = (*byte)(unsafe.Pointer(a1))
		}
		return dstRawRemovexattr(trap, pathp, (*byte)(unsafe.Pointer(a2)), trap == SYS_LREMOVEXATTR)
	case SYS_FREMOVEXATTR:
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		if a2 == 0 {
			return 0, EFAULT, true
		}
		return dstRawFremovexattr(fd, (*byte)(unsafe.Pointer(a2)))
	}
	if trap == dstSysRenameat2 {
		// renameat2(olddirfd, oldpath, newdirfd, newpath, flags): only the
		// AT_FDCWD-relative form is the simulation's — a dirfd-relative form
		// names a virtual directory fd the model does not resolve renames
		// relative to; the fence decides those. The path
		// pointers convert here, in nosplit code, so the splittable helper
		// receives real pointers a stack copy adjusts.
		if int(int32(a1)) != _AT_FDCWD || int(int32(a3)) != _AT_FDCWD || a2 == 0 || a4 == 0 {
			return 0, 0, false
		}
		return dstRawRenameat2((*byte)(unsafe.Pointer(a2)), (*byte)(unsafe.Pointer(a4)), a5)
	}
	if trap == SYS_FUTEX {
		// futex(uaddr, op, val, timeout, uaddr2, val3): only the SHARED
		// FUTEX_WAIT / FUTEX_WAKE forms are the simulation's — PRIVATE and
		// every other op fall through to the fence. A nil address names no
		// mapping (the fence decides); the timespec pointer converts here,
		// in nosplit code, like every dispatched pointer.
		op := int(a2)
		if (op != 0 && op != 1) || a1 == 0 {
			return 0, 0, false
		}
		var ts *Timespec
		if a4 != 0 {
			ts = (*Timespec)(unsafe.Pointer(a4))
		}
		return dstRawFutex((*uint32)(unsafe.Pointer(a1)), op, uint32(a3), ts)
	}
	if trap == dstSysSetsockopt || trap == dstSysGetsockopt {
		// setsockopt(fd, level, optname, optval, optlen) /
		// getsockopt(fd, level, optname, optval, *optlen): only a virtual
		// SOCKET descriptor is the simulation's — a host fd falls through to
		// the fence. The pointer conversions happen here, in nosplit code, so
		// the splittable helpers receive real pointers a stack copy adjusts.
		if a1 < dstVirtualSockFDBase || a1 >= dstVirtualSockFDBase+dstVirtualSockFDCount {
			return 0, 0, false
		}
		return dstRawSockopt(trap == dstSysSetsockopt, a1, a2, a3, a4, a5)
	}
	if trap == dstSysStatfs {
		bufp := a2
		if goarch.PtrSize == 4 {
			if a2 != unsafe.Sizeof(Statfs_t{}) {
				return 0, EINVAL, true
			}
			bufp = a3
		}
		if a1 == 0 {
			return 0, EFAULT, true
		}
		var buf *Statfs_t
		if bufp != 0 {
			buf = (*Statfs_t)(unsafe.Pointer(bufp))
		}
		return dstRawStatfs((*byte)(unsafe.Pointer(a1)), buf)
	}
	if trap == dstSysFstatfs {
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		bufp := a2
		if goarch.PtrSize == 4 {
			if a2 != unsafe.Sizeof(Statfs_t{}) {
				return 0, EINVAL, true
			}
			bufp = a3
		}
		var buf *Statfs_t
		if bufp != 0 {
			buf = (*Statfs_t)(unsafe.Pointer(bufp))
		}
		return dstRawFstatfs(fd, buf)
	}
	if trap == SYS_FCNTL || trap == fcntl64Syscall {
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false
		}
		cmd := int(int32(a2))
		if cmd == dstFcntlOFDGetlk || cmd == dstFcntlOFDSetlk || cmd == dstFcntlOFDSetlkw {
			// F_OFD_GETLK/F_OFD_SETLK/F_OFD_SETLKW dispatch through fcntl64Syscall
			// (SYS_FCNTL on 64-bit Linux, SYS_FCNTL64 on 32-bit Linux).
			if trap != fcntl64Syscall {
				return 0, 0, false
			}
			var lk *Flock_t
			if a3 != 0 {
				lk = (*Flock_t)(unsafe.Pointer(a3))
			}
			return dstRawOFDFlock(fd, cmd, lk)
		}
		switch cmd {
		case F_DUPFD, F_DUPFD_CLOEXEC, F_GETFD, F_SETFD, F_GETFL, F_SETFL:
			return dstRawFcntl(trap, fd, cmd, int(int32(a3)))
		}
		return 0, 0, false
	}
	switch trap {
	case SYS_WRITE:
		// Ungranted bubble writes to standard output/error (fd 1/2) route to
		// the per-run off-heap stdio buffer rather than escaping to the host
		// stream or tripping the fence. Granted capability I/O has already
		// bypassed dstRawDispatch via dstHostIOActive() in Syscall/Syscall6.
		if a1 != 1 && a1 != 2 {
			return 0, 0, false
		}
		if a3 == 0 {
			return 0, 0, true
		}
		if int(a3) < 0 || a2 == 0 {
			return 0, EFAULT, true
		}
		data := unsafe.Slice((*byte)(unsafe.Pointer(a2)), int(a3))
		return dstRawStdioWrite(int(a1), data)
	case SYS_MADVISE, SYS_MPROTECT, SYS_MUNMAP:
		// A zero-length range names no mapping, so neither its address nor the
		// operation can establish simulated ownership. Match the named wrappers:
		// every empty mapping operation is EINVAL.
		if a2 == 0 {
			return 0, EINVAL, true
		}
		// A length that cannot be a Go slice is not a simulated mapping, and
		// unsafe.Slice would panic on it rather than refuse cleanly.
		if a1 == 0 || int(a2) < 0 {
			return 0, 0, false
		}
		// Convert here, in nosplit code: from now on the runtime sees a real
		// pointer and adjusts it if the stack moves under the helper.
		data := unsafe.Slice((*byte)(unsafe.Pointer(a1)), int(a2))
		return dstRawMapping(trap, data, a3)
	case SYS_FSYNC, SYS_FDATASYNC, SYS_FLOCK, SYS_CLOSE:
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false // a host descriptor: the fence decides
		}
		return dstRawFD(trap, fd, uintptr(int32(a2)))
	case SYS_FALLOCATE:
		// fallocate(fd, mode, offset, len) — the preallocation call WAL-shaped
		// stores reach through unix.Fallocate. The trampoline shapes differ by
		// word size: 64-bit arches pass (fd, mode, off, len); 32-bit split off
		// and len into lo/hi register pairs (x/sys and the named wrapper agree).
		// Register tests and arithmetic only — nosplit-safe — before the
		// splittable helper.
		fd, ok := dstVirtFDArg(a1)
		if !ok {
			return 0, 0, false // a host descriptor: the fence decides
		}
		var off, length int64
		if goarch.PtrSize == 8 {
			off, length = int64(a3), int64(a4)
		} else {
			off = int64(uint64(a3) | uint64(a4)<<32)
			length = int64(uint64(a5) | uint64(a6)<<32)
		}
		return dstRawFallocate(fd, int(int32(a2)), off, length)
	}
	// Everything else on a virtual fd — read/write/pread/pwrite/lseek/fstat —
	// stays fenced at the raw boundary. Their argument shapes are not uniform
	// across the trampolines (offsets ride the 6-argument form; fstat's buffer
	// layout is arch-specific), and a SUT reaches them through os.File, whose
	// named wrappers already dispatch.
	return 0, 0, false
}

// dstRawSockopt performs a sockopt on a virtual socket descriptor. Like
// dstRawFD it never falls through: the number lies in the reserved range, so
// the operation is the simulation's whatever the hook answers (no registered
// hook — net not linked — meets the fence). Argument shapes follow the
// kernel: optlen is a value for setsockopt and a pointer for getsockopt
// (socklen_t, uint32 on linux); a NULL optval with a nonzero length is
// EFAULT, a negative or absurd length EINVAL (the kernel caps sockopt
// copies), before any pointer is dereferenced. The uintptr→pointer
// conversions ride the trampoline's uintptrkeepalive exactly as
// dstRawMapping's do.
//
//go:nosplit
//go:nocheckptr
func dstRawSockopt(set bool, a1, a2, a3, a4, a5 uintptr) (r1 uintptr, err Errno, handled bool) {
	const maxOptLen = 1 << 20 // far above any real option; a larger len is not a sockopt
	fd, level, opt := int(a1), int(a2), int(a3)
	if set {
		n := int(a5)
		if n < 0 || n > maxOptLen {
			return 0, EINVAL, true
		}
		if a4 == 0 && n > 0 {
			return 0, EFAULT, true
		}
		var val []byte
		if n > 0 {
			val = unsafe.Slice((*byte)(unsafe.Pointer(a4)), n)
		}
		return dstRawSetsockopt(fd, level, opt, val)
	}
	if a5 == 0 {
		return 0, EFAULT, true
	}
	lenp := (*uint32)(unsafe.Pointer(a5))
	n := int(int32(*lenp))
	if n < 0 || n > maxOptLen {
		return 0, EINVAL, true
	}
	if a4 == 0 && n > 0 {
		return 0, EFAULT, true
	}
	var val []byte
	if n > 0 {
		val = unsafe.Slice((*byte)(unsafe.Pointer(a4)), n)
	}
	return dstRawGetsockopt(fd, level, opt, val, lenp)
}

//go:noinline
func dstRawSetsockopt(fd, level, opt int, val []byte) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTrySetsockopt(fd, level, opt, val); ok {
		return 0, e, true
	}
	dstSyscallRefuse(dstSysSetsockopt)
	return 0, 0, true
}

//go:noinline
func dstRawGetsockopt(fd, level, opt int, val []byte, lenp *uint32) (r1 uintptr, err Errno, handled bool) {
	n, e, ok := dstTryGetsockopt(fd, level, opt, val)
	if !ok {
		dstSyscallRefuse(dstSysGetsockopt)
		return 0, 0, true
	}
	if e == 0 {
		*lenp = uint32(n)
	}
	return 0, e, true
}

// dstSysSetsockopt / dstSysGetsockopt are setsockopt(2)/getsockopt(2)'s
// numbers for the running architecture, the dstSysRenameat2 pattern. 386
// has no direct numbers (the socketcall era); its multiplexed path is
// dispatched at the fenced socketcall wrapper instead, and the sentinel
// here matches no trap.
var dstSysSetsockopt, dstSysGetsockopt = func() (uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 54, 55
	case "386":
		return ^uintptr(0), ^uintptr(0)
	case "arm":
		return 294, 295
	case "arm64", "riscv64":
		return 208, 209
	case "ppc64", "ppc64le":
		return 339, 340
	case "s390x":
		return 366, 365
	}
	panic("dst: sockopt numbers unknown for " + goarch.GOARCH)
}()

// dstSysStatfs / dstSysFstatfs are statfs(2)/fstatfs(2)'s numbers on 64-bit
// Linux arches and statfs64(2)/fstatfs64(2)'s numbers on 32-bit arches — the
// exact traps both syscall.Statfs/Fstatfs and golang.org/x/sys/unix.Statfs/Fstatfs
// enter Syscall with.
var dstSysStatfs, dstSysFstatfs = func() (uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 137, 138
	case "386":
		return 268, 269
	case "arm":
		return 266, 267
	case "arm64", "riscv64":
		return 43, 44
	case "ppc64", "ppc64le", "s390x":
		return 99, 100
	}
	panic("dst: statfs numbers unknown for " + goarch.GOARCH)
}()

//go:noinline
func dstRawStatfs(p *byte, buf *Statfs_t) (r1 uintptr, err Errno, handled bool) {
	path, ok := dstCString(p)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	if e, ok := dstTryStatfs(path, buf); ok {
		return 0, e, true
	}
	dstSyscallRefuse(dstSysStatfs)
	return 0, 0, true
}

//go:noinline
func dstRawFstatfs(fd int, buf *Statfs_t) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTryFstatfs(fd, buf); ok {
		return 0, e, true
	}
	dstSyscallRefuse(dstSysFstatfs)
	return 0, 0, true
}

const (
	dstFcntlOFDGetlk  = 36
	dstFcntlOFDSetlk  = 37
	dstFcntlOFDSetlkw = 38
)

//go:noinline
func dstRawOFDFlock(fd int, cmd int, lk *Flock_t) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTryOFDFlock(fd, cmd, lk); ok {
		return 0, e, true
	}
	dstSyscallRefuse(fcntl64Syscall)
	return 0, 0, true
}

// dstRawMapping performs a mapping operation the simulation owns. It never
// reports handled=false: a bubble goroutine's madvise/mprotect/munmap on a range
// that is NOT a simulated mapping names host memory, which the boundary refuses,
// so refusing here issues exactly the
// fence's refusal — and issuing it here rather than falling through preserves
// the "no splittable call before a fall-through" rule.
//
//go:noinline
func dstRawMapping(trap uintptr, data []byte, a3 uintptr) (r1 uintptr, err Errno, handled bool) {
	switch trap {
	case SYS_MADVISE:
		if e, ok := dstTryMadvise(data, int(a3)); ok {
			return 0, e, true
		}
	case SYS_MPROTECT:
		if e, ok := dstTryMprotect(data, int(a3)); ok {
			return 0, e, true
		}
	case SYS_MUNMAP:
		if e, ok := dstTryMunmap(data); ok {
			return 0, e, true
		}
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

// dstRawFD performs an operation on a virtual descriptor. Like dstRawMapping it
// never falls through: the number lies in the reserved range, so it is the
// simulation's whatever the hook answers (an unknown number answers EBADF).
//
//go:noinline
func dstRawFD(trap uintptr, fd int, a2 uintptr) (r1 uintptr, err Errno, handled bool) {
	switch trap {
	case SYS_FSYNC:
		if e, ok := dstTryFsync(fd); ok {
			return 0, e, true
		}
	case SYS_FDATASYNC:
		if e, ok := dstTryFdatasync(fd); ok {
			return 0, e, true
		}
	case SYS_FLOCK:
		if e, ok := dstTryFlock(fd, int(a2)); ok {
			return 0, e, true
		}
	case SYS_CLOSE:
		if e, ok := dstTryClose(fd); ok {
			return 0, e, true
		}
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

// dstRawFallocate performs a preallocation on a virtual descriptor. Like
// dstRawFD it never falls through: the number lies in the reserved range, so
// the operation is the simulation's whatever the hook answers.
//
//go:noinline
func dstRawFallocate(fd int, mode int, off, length int64) (r1 uintptr, err Errno, handled bool) {
	if e, ok := dstTryFallocate(fd, mode, off, length); ok {
		return 0, e, true
	}
	dstSyscallRefuse(SYS_FALLOCATE)
	return 0, 0, true
}

// dstRawRenameat2 performs an AT_FDCWD renameat2 the simulation owns. Like
// dstRawMapping it never falls through: the fence would refuse the operation
// anyway, and refusing here preserves the no-splittable-call-before-fall-
// through rule. The flags allowlist lives in the os backend (0 and
// RENAME_NOREPLACE modeled; RENAME_EXCHANGE / RENAME_WHITEOUT answer EINVAL,
// the kernel's own shape for a filesystem without the capability).
//
//go:noinline
func dstRawRenameat2(old, new *byte, flags uintptr) (r1 uintptr, err Errno, handled bool) {
	oldpath, ok := dstCString(old)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	newpath, ok := dstCString(new)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	if e, ok := dstTryRenameat2(oldpath, newpath, int(flags)); ok {
		return 0, e, true
	}
	dstSyscallRefuse(dstSysRenameat2)
	return 0, 0, true
}

// dstCString reads a NUL-terminated C string into a Go string, bounded the
// way the kernel's getname bounds a path copy: no NUL within PATH_MAX (4096)
// answers ok=false (the caller's ENAMETOOLONG), never an unbounded walk into
// unmapped memory a real kernel would refuse with a recoverable errno.
// Splittable — callers hold real pointers, adjusted on stack growth.
func dstCString(p *byte) (string, bool) {
	const pathMax = 4096
	n := 0
	for ; n < pathMax; n++ {
		if *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) == 0 {
			return string(unsafe.Slice(p, n)), true
		}
	}
	return "", false
}

// dstSysRenameat2 is renameat2(2)'s number for the running architecture. The
// frozen zsysnum tables predate the syscall (Linux 3.15) on several arches,
// so the dst dispatch carries it for the dst-supported set. Arches outside
// the set cannot build -tags dst at all (compile-time refusal), so the
// switch is total.
var dstSysRenameat2 = func() uintptr {
	switch goarch.GOARCH {
	case "amd64":
		return 316
	case "386":
		return 353
	case "arm":
		return 382
	case "arm64", "riscv64":
		return 276
	case "ppc64", "ppc64le":
		return 357
	case "s390x":
		return 347
	}
	panic("dst: renameat2 number unknown for " + goarch.GOARCH)
}()

// dstRawFutex performs a shared FUTEX_WAIT/FUTEX_WAKE the simulation owns.
// Like the other noinline helpers it never falls through after the arm has
// claimed the operation — an address outside the caller's simulated
// mappings, or a hook miss, issues the fence's refusal here. A WAIT's
// relative timespec converts to bubble-clock nanoseconds; malformed
// timespecs answer EINVAL, as futex(2) does.
//
//go:noinline
func dstRawFutex(addr *uint32, op int, val uint32, ts *Timespec) (r1 uintptr, err Errno, handled bool) {
	var timeoutNs int64
	hasTimeout := false
	if op == 0 && ts != nil {
		sec, nsec := int64(ts.Sec), int64(ts.Nsec)
		if sec < 0 || nsec < 0 || nsec >= 1e9 {
			return 0, EINVAL, true
		}
		const maxSec = int64(1) << 33 // caps well under int64 ns overflow
		if sec > maxSec {
			sec = maxSec
		}
		timeoutNs = sec*1e9 + nsec
		hasTimeout = true
	}
	if n, e, ok := dstTryFutex(addr, op, val, timeoutNs, hasTimeout); ok {
		return uintptr(n), e, true
	}
	dstSyscallRefuse(SYS_FUTEX)
	return 0, 0, true
}

// dstSysUmount is the legacy 1-argument umount(2) syscall number on Linux
// architectures that define it alongside umount2(2), and ^uintptr(0) on newer
// architectures (amd64, arm64, riscv64) that omit it.
var dstSysUmount = func() uintptr {
	switch goarch.GOARCH {
	case "amd64", "arm64", "riscv64":
		return ^uintptr(0)
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 22
	}
	panic("dst: umount number unknown for " + goarch.GOARCH)
}()

// dstMountOptionsString reads a mount(2) data buffer bounded the way Linux
// copy_mount_options + generic_parse_monolithic bounds monolithic option pages:
// scanning up to PAGE_SIZE-1 (4095) bytes and stopping at the first NUL byte or
// clamping at 4095 (matching ((char *)data)[PAGE_SIZE - 1] = 0).
func dstMountOptionsString(p *byte) string {
	const optMax = 4095
	n := 0
	for ; n < optMax; n++ {
		if *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) == 0 {
			break
		}
	}
	return string(unsafe.Slice(p, n))
}

//go:noinline
func dstRawMount(src, tgt, fstype *byte, flags uintptr, data *byte) (r1 uintptr, err Errno, handled bool) {
	// Linux SYSCALL_DEFINE5(mount) copies fstype and dev_name via
	// strndup_user(..., PATH_MAX) (returning EINVAL when >= PATH_MAX without
	// NUL) and options via copy_mount_options (PAGE_SIZE copy clamped at
	// PAGE_SIZE-1 by generic_parse_monolithic, ignored by MS_BIND) before
	// do_mount resolves dir_name (EFAULT on NULL, ENAMETOOLONG when >= PATH_MAX
	// without NUL).
	var fsStr string
	if fstype != nil {
		var ok bool
		fsStr, ok = dstCString(fstype)
		if !ok {
			return 0, EINVAL, true
		}
	}
	var srcStr string
	if src != nil {
		var ok bool
		srcStr, ok = dstCString(src)
		if !ok {
			return 0, EINVAL, true
		}
	}
	if tgt == nil {
		return 0, EFAULT, true
	}
	target, ok := dstCString(tgt)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	var dataStr string
	if data != nil {
		dataStr = dstMountOptionsString(data)
	}
	if e, ok := dstTryMount(srcStr, src != nil, target, fsStr, fstype != nil, flags, dataStr); ok {
		return 0, e, true
	}
	dstSyscallRefuse(SYS_MOUNT)
	return 0, 0, true
}

//go:noinline
func dstRawUmount2(trap uintptr, tgt *byte, flags int) (r1 uintptr, err Errno, handled bool) {
	target, ok := dstCString(tgt)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	if e, ok := dstTryUmount2(target, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

const (
	dstXattrNameMax = 255
	dstXattrSizeMax = 65536
)

var dstSysMknod = func() uintptr {
	switch goarch.GOARCH {
	case "amd64":
		return 133
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 14
	case "arm64", "riscv64":
		return ^uintptr(0)
	}
	panic("dst: mknod number unknown for " + goarch.GOARCH)
}()

func dstXattrName(p *byte) (string, Errno) {
	for n := 0; n <= dstXattrNameMax; n++ {
		if *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) == 0 {
			if n == 0 {
				return "", ERANGE
			}
			return string(unsafe.Slice(p, n)), 0
		}
	}
	return "", ERANGE
}

func dstCopyXattrOut(out []byte, dstp *byte, size uintptr) (uintptr, Errno, bool) {
	if size > dstXattrSizeMax {
		size = dstXattrSizeMax
	}
	n := uintptr(len(out))
	if size == 0 {
		return n, 0, true
	}
	if n > size {
		if size == dstXattrSizeMax {
			return 0, E2BIG, true
		}
		return 0, ERANGE, true
	}
	if n == 0 {
		return 0, 0, true
	}
	if dstp == nil {
		return 0, EFAULT, true
	}
	copy(unsafe.Slice(dstp, int(n)), out)
	return n, 0, true
}

//go:noinline
func dstRawSetxattr(trap uintptr, pathp, namep, valp *byte, size uintptr, flags int, nofollow bool) (r1 uintptr, err Errno, handled bool) {
	name, errno := dstXattrName(namep)
	if errno != 0 {
		return 0, errno, true
	}
	if size > dstXattrSizeMax {
		return 0, E2BIG, true
	}
	var val []byte
	if size > 0 {
		if valp == nil {
			return 0, EFAULT, true
		}
		val = make([]byte, int(size))
		copy(val, unsafe.Slice(valp, int(size)))
	}
	if pathp == nil {
		return 0, EFAULT, true
	}
	path, ok := dstCString(pathp)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	if e, ok := dstTrySetxattr(path, name, val, flags, nofollow); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFsetxattr(fd int, namep, valp *byte, size uintptr, flags int) (r1 uintptr, err Errno, handled bool) {
	name, errno := dstXattrName(namep)
	if errno != 0 {
		return 0, errno, true
	}
	if size > dstXattrSizeMax {
		return 0, E2BIG, true
	}
	var val []byte
	if size > 0 {
		if valp == nil {
			return 0, EFAULT, true
		}
		val = make([]byte, int(size))
		copy(val, unsafe.Slice(valp, int(size)))
	}
	if e, ok := dstTryFsetxattr(fd, name, val, flags); ok {
		return 0, e, true
	}
	dstSyscallRefuse(SYS_FSETXATTR)
	return 0, 0, true
}

//go:noinline
func dstRawGetxattr(trap uintptr, pathp, namep, valp *byte, size uintptr, nofollow bool) (r1 uintptr, err Errno, handled bool) {
	name, errno := dstXattrName(namep)
	if errno != 0 {
		return 0, errno, true
	}
	if pathp == nil {
		return 0, EFAULT, true
	}
	path, ok := dstCString(pathp)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	out, e, ok := dstTryGetxattr(path, name, nofollow)
	if !ok {
		dstSyscallRefuse(trap)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return dstCopyXattrOut(out, valp, size)
}

//go:noinline
func dstRawFgetxattr(fd int, namep, valp *byte, size uintptr) (r1 uintptr, err Errno, handled bool) {
	name, errno := dstXattrName(namep)
	if errno != 0 {
		return 0, errno, true
	}
	out, e, ok := dstTryFgetxattr(fd, name)
	if !ok {
		dstSyscallRefuse(SYS_FGETXATTR)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return dstCopyXattrOut(out, valp, size)
}

//go:noinline
func dstRawListxattr(trap uintptr, pathp, listp *byte, size uintptr, nofollow bool) (r1 uintptr, err Errno, handled bool) {
	path, ok := dstCString(pathp)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	out, e, ok := dstTryListxattr(path, nofollow)
	if !ok {
		dstSyscallRefuse(trap)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return dstCopyXattrOut(out, listp, size)
}

//go:noinline
func dstRawFlistxattr(fd int, listp *byte, size uintptr) (r1 uintptr, err Errno, handled bool) {
	out, e, ok := dstTryFlistxattr(fd)
	if !ok {
		dstSyscallRefuse(SYS_FLISTXATTR)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return dstCopyXattrOut(out, listp, size)
}

//go:noinline
func dstRawRemovexattr(trap uintptr, pathp, namep *byte, nofollow bool) (r1 uintptr, err Errno, handled bool) {
	name, errno := dstXattrName(namep)
	if errno != 0 {
		return 0, errno, true
	}
	if pathp == nil {
		return 0, EFAULT, true
	}
	path, ok := dstCString(pathp)
	if !ok {
		return 0, ENAMETOOLONG, true
	}
	if e, ok := dstTryRemovexattr(path, name, nofollow); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

//go:noinline
func dstRawFremovexattr(fd int, namep *byte) (r1 uintptr, err Errno, handled bool) {
	name, errno := dstXattrName(namep)
	if errno != 0 {
		return 0, errno, true
	}
	if e, ok := dstTryFremovexattr(fd, name); ok {
		return 0, e, true
	}
	dstSyscallRefuse(SYS_FREMOVEXATTR)
	return 0, 0, true
}

//go:noinline
func dstRawMknodat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, mode uint32, dev uint64) (r1 uintptr, err Errno, handled bool) {
	// Linux do_mknodat runs may_mknod(mode) ahead of getname (EFAULT /
	// ENAMETOOLONG) and dirfd resolution (EBADF / fence).
	switch mode & S_IFMT {
	case 0, S_IFREG, S_IFCHR, S_IFBLK, S_IFIFO, S_IFSOCK:
	case S_IFDIR:
		return 0, EPERM, true
	default:
		return 0, EINVAL, true
	}
	var path string
	var pathErr Errno
	if pathp == nil {
		pathErr = EFAULT
	} else {
		var ok bool
		path, ok = dstCString(pathp)
		if !ok {
			pathErr = ENAMETOOLONG
		}
	}
	if e, ok := dstTryMknodat(dirfd, useCwd, inVirtRange, path, pathErr, mode, dev); ok {
		return 0, e, true
	}
	dstSyscallRefuse(trap)
	return 0, 0, true
}

const dstSysOpenat2 = 437

var dstSysOpen, dstSysCreat, dstSysDup2 = func() (uintptr, uintptr, uintptr) {
	switch goarch.GOARCH {
	case "amd64":
		return 2, 85, 33
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 5, 8, 63
	case "arm64", "riscv64":
		return ^uintptr(0), ^uintptr(0), ^uintptr(0)
	}
	panic("dst: open/creat/dup2 numbers unknown for " + goarch.GOARCH)
}()

//go:noinline
func dstRawOpenat(trap uintptr, dirfd int, useCwd, inVirtRange bool, pathp *byte, flags int, mode uint32) (r1 uintptr, err Errno, handled bool) {
	var path string
	var pathErr Errno
	if pathp == nil {
		pathErr = EFAULT
	} else {
		var ok bool
		path, ok = dstCString(pathp)
		if !ok {
			pathErr = ENAMETOOLONG
		}
	}
	fd, e, ok := dstTryOpenat(dirfd, useCwd, inVirtRange, path, pathErr, flags, mode)
	if !ok {
		dstSyscallRefuse(trap)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(fd), 0, true
}

//go:noinline
func dstRawOpenat2(dirfd int, useCwd, inVirtRange bool, pathp *byte, howSlice []byte) (r1 uintptr, err Errno, handled bool) {
	for i := 24; i < len(howSlice); i++ {
		if howSlice[i] != 0 {
			return 0, E2BIG, true
		}
	}
	var how struct {
		flags   uint64
		mode    uint64
		resolve uint64
	}
	copy((*[24]byte)(unsafe.Pointer(&how))[:], howSlice[:24])
	var path string
	var pathErr Errno
	if pathp == nil {
		pathErr = EFAULT
	} else {
		var ok bool
		path, ok = dstCString(pathp)
		if !ok {
			pathErr = ENAMETOOLONG
		}
	}
	fd, e, ok := dstTryOpenat2(dirfd, useCwd, inVirtRange, path, pathErr, how.flags, how.mode, how.resolve)
	if !ok {
		dstSyscallRefuse(dstSysOpenat2)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(fd), 0, true
}

//go:noinline
func dstRawDup(oldfd int) (r1 uintptr, err Errno, handled bool) {
	fd, e, ok := dstTryDup(oldfd)
	if !ok {
		dstSyscallRefuse(SYS_DUP)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(fd), 0, true
}

//go:noinline
func dstRawDup2(trap uintptr, oldfd, newfd int) (r1 uintptr, err Errno, handled bool) {
	fd, e, ok := dstTryDup2(oldfd, newfd)
	if !ok {
		dstSyscallRefuse(trap)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(fd), 0, true
}

//go:noinline
func dstRawDup3(oldfd, newfd, flags int) (r1 uintptr, err Errno, handled bool) {
	fd, e, ok := dstTryDup3(oldfd, newfd, flags)
	if !ok {
		dstSyscallRefuse(SYS_DUP3)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(fd), 0, true
}

//go:noinline
func dstRawFcntl(trap uintptr, fd, cmd, arg int) (r1 uintptr, err Errno, handled bool) {
	val, e, ok := dstTryFcntl(fd, cmd, arg)
	if !ok {
		dstSyscallRefuse(trap)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	return uintptr(val), 0, true
}

//go:linkname dstBubbleStdioAppend runtime.dstBubbleStdioAppend
func dstBubbleStdioAppend(fd int, p []byte) int

func dstTryStdioWrite(fd int, p []byte) (int, bool) {
	if (fd != 1 && fd != 2) || dstHostIOActive() {
		return 0, false
	}
	return dstBubbleStdioAppend(fd, p), true
}

//go:noinline
func dstRawStdioWrite(fd int, data []byte) (r1 uintptr, err Errno, handled bool) {
	return uintptr(dstBubbleStdioAppend(fd, data)), 0, true
}

var dstSysPipe = func() uintptr {
	switch goarch.GOARCH {
	case "amd64":
		return 22
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 42
	case "arm64", "riscv64":
		return ^uintptr(0)
	}
	panic("dst: pipe number unknown for " + goarch.GOARCH)
}()

// dstRawNbDispatch handles non-blocking descriptor-minting traps (PIPE and
// PIPE2) that std/syscall and golang.org/x/sys/unix invoke via RawSyscall and
// RawSyscall6 as well as Syscall and Syscall6. Reached only on live bubble
// goroutines holding a P (dstFenceActive && !dstHostIOActive), it converts a1
// to a typed Go pointer in nosplit code before entering the noinline helper so
// RawSyscall6 keeps zero runtime.morestack on its entry frame.
//
//go:nosplit
//go:nocheckptr
//go:norace
func dstRawNbDispatch(trap, a1, a2 uintptr) (r1 uintptr, err Errno, handled bool) {
	if trap != SYS_PIPE2 && (dstSysPipe == ^uintptr(0) || trap != dstSysPipe) {
		return 0, 0, false
	}
	flags := 0
	if trap == SYS_PIPE2 {
		flags = int(int32(a2))
		const pipe2Known = O_CLOEXEC | O_NONBLOCK | O_DIRECT | O_EXCL
		if flags&^pipe2Known != 0 {
			return 0, EINVAL, true
		}
		if flags&(O_DIRECT|O_EXCL) != 0 {
			return 0, 0, false
		}
	}
	if a1 == 0 {
		return 0, EFAULT, true
	}
	p := (*[2]_C_int)(unsafe.Pointer(a1))
	return dstRawPipe(trap, p, flags)
}

//go:noinline
func dstRawPipe(trap uintptr, p *[2]_C_int, flags int) (r1 uintptr, err Errno, handled bool) {
	rfd, wfd, e, ok := dstTryPipe2(flags)
	if !ok {
		dstSyscallRefuse(trap)
		return 0, 0, true
	}
	if e != 0 {
		return 0, e, true
	}
	p[0] = _C_int(rfd)
	p[1] = _C_int(wfd)
	return 0, 0, true
}
