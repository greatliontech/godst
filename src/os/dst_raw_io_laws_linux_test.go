// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"testing/simulation"
	"unsafe"
)

const (
	rawSeekData = 3
	rawSeekHole = 4

	rawRWFHipri     = 0x001
	rawRWFDsync     = 0x002
	rawRWFSync      = 0x004
	rawRWFNowait    = 0x008
	rawRWFAppend    = 0x010
	rawRWFNoappend  = 0x020
	rawRWFAtomic    = 0x040
	rawRWFDontcache = 0x080
	rawRWFNosignal  = 0x100
	rawRWFUnknown   = 0x8000
)

type rawDirent64 struct {
	Ino  uint64
	Off  int64
	Type uint8
	Name string
}

//go:linkname linkArchCode syscall.dstArchCode
func linkArchCode(arch string) uint8

//go:linkname linkRawIOTrapsForArch syscall.dstRawIOTrapsForArch
func linkRawIOTrapsForArch(arch uint8) (preadv2, pwritev2, llseek, truncate64, ftruncate64, fadvise64, fadvise64_64, armFadvise64_64 uintptr)

//go:linkname linkDecodePread64Off syscall.dstDecodePread64Off
func linkDecodePread64Off(arch uint8, ptrSize int, a4, a5, a6 uintptr) int64

//go:linkname linkDecodePosHiLo syscall.dstDecodePosHiLo
func linkDecodePosHiLo(ptrSize int, a4, a5 uintptr) int64

//go:linkname linkDecodeLseekOff syscall.dstDecodeLseekOff
func linkDecodeLseekOff(ptrSize int, a2 uintptr) int64

//go:linkname linkDecodeLlseekOff syscall.dstDecodeLlseekOff
func linkDecodeLlseekOff(a2, a3 uintptr) int64

//go:linkname linkDecodeTruncateOff syscall.dstDecodeTruncateOff
func linkDecodeTruncateOff(ptrSize int, a2 uintptr) int64

//go:linkname linkDecodeTruncate64Off syscall.dstDecodeTruncate64Off
func linkDecodeTruncate64Off(arch uint8, a2, a3, a4 uintptr) int64

//go:linkname linkDecodeFadvise64 syscall.dstDecodeFadvise64
func linkDecodeFadvise64(arch uint8, ptrSize int, is64_64 bool, a2, a3, a4, a5, a6 uintptr) (off, length int64, advice int)

//go:linkname linkLseekResultFitsArch syscall.dstLseekResultFitsArch
func linkLseekResultFitsArch(ptrSize int, newOff int64) bool

//go:linkname linkValidateFadviseAdvice os.dstValidateFadviseAdvice
func linkValidateFadviseAdvice(arch string, advice int) (isDontNeed, ok bool)

//go:linkname linkPutNativeDirent64Header os.dstPutNativeDirent64Header
func linkPutNativeDirent64Header(rec []byte, bigEndian bool, ino uint64, off int64, reclen uint16)

func rawIOTrapsCurrent() (preadv2, pwritev2, llseek, truncate64, ftruncate64, fadvise64, fadvise64_64, armFadvise64_64 uintptr) {
	return linkRawIOTrapsForArch(linkArchCode(runtime.GOARCH))
}

func rawFadviseConsts() (dontNeed, noReuse, invalid int) {
	if runtime.GOARCH == "s390x" {
		return 6, 7, 4
	}
	return 4, 5, 6
}

func rawMakeIovec(b []byte) syscall.Iovec {
	var iv syscall.Iovec
	if len(b) > 0 {
		iv.Base = &b[0]
		iv.SetLen(len(b))
	}
	return iv
}

func rawIovsPtr(iovs []syscall.Iovec) uintptr {
	if len(iovs) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&iovs[0]))
}

func rawPosHiLo(off int64) (lo, hi uintptr) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		return uintptr(off), 0
	}
	return uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off) >> 32))
}

func rawReadCall(fd int, addr, count uintptr) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_READ, uintptr(fd), addr, count)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawWriteCall(fd int, addr, count uintptr) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_WRITE, uintptr(fd), addr, count)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawPread64Call(fd int, addr, count uintptr, off int64) (int, error) {
	var r1 uintptr
	var e syscall.Errno
	switch {
	case unsafe.Sizeof(uintptr(0)) == 8:
		r1, _, e = syscall.Syscall6(syscall.SYS_PREAD64, uintptr(fd), addr, count, uintptr(off), 0, 0)
	case runtime.GOARCH == "arm":
		r1, _, e = syscall.Syscall6(syscall.SYS_PREAD64, uintptr(fd), addr, count, 0, uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)))
	default:
		r1, _, e = syscall.Syscall6(syscall.SYS_PREAD64, uintptr(fd), addr, count, uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)), 0)
	}
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawPwrite64Call(fd int, addr, count uintptr, off int64) (int, error) {
	var r1 uintptr
	var e syscall.Errno
	switch {
	case unsafe.Sizeof(uintptr(0)) == 8:
		r1, _, e = syscall.Syscall6(syscall.SYS_PWRITE64, uintptr(fd), addr, count, uintptr(off), 0, 0)
	case runtime.GOARCH == "arm":
		r1, _, e = syscall.Syscall6(syscall.SYS_PWRITE64, uintptr(fd), addr, count, 0, uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)))
	default:
		r1, _, e = syscall.Syscall6(syscall.SYS_PWRITE64, uintptr(fd), addr, count, uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)), 0)
	}
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawReadvCall(fd int, iovAddr uintptr, iovcnt int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_READV, uintptr(fd), iovAddr, uintptr(iovcnt))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawWritevCall(fd int, iovAddr uintptr, iovcnt int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_WRITEV, uintptr(fd), iovAddr, uintptr(iovcnt))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawPreadvCall(fd int, iovAddr uintptr, iovcnt int, off int64) (int, error) {
	lo, hi := rawPosHiLo(off)
	r1, _, e := syscall.Syscall6(syscall.SYS_PREADV, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawPwritevCall(fd int, iovAddr uintptr, iovcnt int, off int64) (int, error) {
	lo, hi := rawPosHiLo(off)
	r1, _, e := syscall.Syscall6(syscall.SYS_PWRITEV, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawPreadv2Call(fd int, iovAddr uintptr, iovcnt int, off int64, flags int) (int, error) {
	trap, _, _, _, _, _, _, _ := rawIOTrapsCurrent()
	lo, hi := rawPosHiLo(off)
	r1, _, e := syscall.Syscall6(trap, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, uintptr(flags))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawPwritev2Call(fd int, iovAddr uintptr, iovcnt int, off int64, flags int) (int, error) {
	_, trap, _, _, _, _, _, _ := rawIOTrapsCurrent()
	lo, hi := rawPosHiLo(off)
	r1, _, e := syscall.Syscall6(trap, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, uintptr(flags))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawGetdents64Call(fd int, addr uintptr, count int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_GETDENTS64, uintptr(fd), addr, uintptr(count))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawParseDirents64(buf []byte) ([]rawDirent64, bool) {
	var out []rawDirent64
	for len(buf) > 0 {
		if len(buf) < 19 {
			return nil, false
		}
		ino := binary.NativeEndian.Uint64(buf[0:8])
		off := int64(binary.NativeEndian.Uint64(buf[8:16]))
		reclen := int(binary.NativeEndian.Uint16(buf[16:18]))
		dtype := buf[18]
		if reclen < 24 || reclen&7 != 0 || reclen > len(buf) {
			return nil, false
		}
		rawName := buf[19:reclen]
		nul := bytes.IndexByte(rawName, 0)
		if nul <= 0 {
			return nil, false
		}
		out = append(out, rawDirent64{
			Ino:  ino,
			Off:  off,
			Type: dtype,
			Name: string(rawName[:nul]),
		})
		buf = buf[reclen:]
	}
	return out, true
}

func rawLseekCall(fd int, off int64, whence int) (int64, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_LSEEK, uintptr(fd), uintptr(off), uintptr(whence))
	if e != 0 {
		return -1, e
	}
	if unsafe.Sizeof(uintptr(0)) == 4 {
		return int64(int32(r1)), nil
	}
	return int64(r1), nil
}

func rawTruncateCall(pathp *byte, length int64) error {
	_, _, _, trunc64, _, _, _, _ := rawIOTrapsCurrent()
	var e syscall.Errno
	switch {
	case unsafe.Sizeof(uintptr(0)) == 8:
		_, _, e = syscall.Syscall(syscall.SYS_TRUNCATE, uintptr(unsafe.Pointer(pathp)), uintptr(length), 0)
	case runtime.GOARCH == "arm":
		_, _, e = syscall.Syscall6(trunc64, uintptr(unsafe.Pointer(pathp)), 0, uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)), 0, 0)
	default:
		_, _, e = syscall.Syscall(trunc64, uintptr(unsafe.Pointer(pathp)), uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)))
	}
	runtime.KeepAlive(pathp)
	return atErrno(e)
}

func rawFtruncateCall(fd int, length int64) error {
	_, _, _, _, ftrunc64, _, _, _ := rawIOTrapsCurrent()
	var e syscall.Errno
	switch {
	case unsafe.Sizeof(uintptr(0)) == 8:
		_, _, e = syscall.Syscall(syscall.SYS_FTRUNCATE, uintptr(fd), uintptr(length), 0)
	case runtime.GOARCH == "arm":
		_, _, e = syscall.Syscall6(ftrunc64, uintptr(fd), 0, uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)), 0, 0)
	default:
		_, _, e = syscall.Syscall(ftrunc64, uintptr(fd), uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)))
	}
	return atErrno(e)
}

func rawFadvise64Call(fd int, off, length int64, advice int) error {
	_, _, _, _, _, fadv, fadv64, armFadv := rawIOTrapsCurrent()
	var e syscall.Errno
	switch {
	case unsafe.Sizeof(uintptr(0)) == 8:
		_, _, e = syscall.Syscall6(fadv, uintptr(fd), uintptr(off), uintptr(length), uintptr(advice), 0, 0)
	case runtime.GOARCH == "arm":
		_, _, e = syscall.Syscall6(armFadv, uintptr(fd), uintptr(advice), uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)), uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)))
	default:
		_, _, e = syscall.Syscall6(fadv64, uintptr(fd), uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)), uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)), uintptr(advice))
	}
	return atErrno(e)
}

func TestDSTRawIOArchTrapTableAndDecoderLaws(t *testing.T) {
	const none = ^uintptr(0)
	type archRow struct {
		name  string
		code  uint8
		traps [8]uintptr
	}
	table := []archRow{
		{"amd64", 0, [8]uintptr{327, 328, none, none, none, 221, none, none}},
		{"386", 1, [8]uintptr{378, 379, 140, 193, 194, 250, 272, none}},
		{"arm", 2, [8]uintptr{392, 393, 140, 193, 194, none, none, 270}},
		{"arm64", 3, [8]uintptr{286, 287, none, none, none, 223, none, none}},
		{"riscv64", 4, [8]uintptr{286, 287, none, none, none, 223, none, none}},
		{"ppc64", 5, [8]uintptr{380, 381, 140, none, none, 233, none, none}},
		{"ppc64le", 6, [8]uintptr{380, 381, 140, none, none, 233, none, none}},
		{"s390x", 7, [8]uintptr{376, 377, none, none, none, 253, none, none}},
	}
	for _, tc := range table {
		if gotCode := linkArchCode(tc.name); gotCode != tc.code {
			t.Fatalf("archCode(%s) = %d, want %d", tc.name, gotCode, tc.code)
		}
		p2, pw2, ll, t64, ft64, fa, fa64, armFa := linkRawIOTrapsForArch(tc.code)
		got := [8]uintptr{p2, pw2, ll, t64, ft64, fa, fa64, armFa}
		if got != tc.traps {
			t.Fatalf("traps(%s) = %v, want %v", tc.name, got, tc.traps)
		}
	}

	// Register decoding laws across 64-bit, 386, and arm EABI even-register padding.
	if got := linkDecodePread64Off(0, 8, 0x12345678, 0xdeadbeef, 0xcafebabe); got != 0x12345678 {
		t.Fatalf("64-bit pread64 off = %#x", got)
	}
	if got := linkDecodePread64Off(1, 4, 0x89abcdef, 0x01234567, 0x99999999); got != 0x0123456789abcdef {
		t.Fatalf("386 pread64 off = %#x", got)
	}
	if got := linkDecodePread64Off(2, 4, 0xdeadbeef, 0x89abcdef, 0x01234567); got != 0x0123456789abcdef {
		t.Fatalf("arm EABI pread64 off = %#x", got)
	}

	// pos_from_hilo ignores a5 on 64-bit (x/sys/unix passes (^0, 0) for -1) and combines (a4, a5) without padding on 32-bit.
	if unsafe.Sizeof(uintptr(0)) == 8 {
		var negOne64 uintptr
		negOne64 = ^negOne64
		if got := linkDecodePosHiLo(8, negOne64, 0); got != -1 {
			t.Fatalf("64-bit pos_from_hilo(^0, 0) = %d, want -1", got)
		}
	} else {
		if got := linkDecodePosHiLo(8, 0x12345678, 0xdeadbeef); got != 0x12345678 {
			t.Fatalf("64-bit pos_from_hilo(0x12345678, junk) = %#x", got)
		}
	}
	if got := linkDecodePosHiLo(4, 0xffffffff, 0xffffffff); got != -1 {
		t.Fatalf("32-bit pos_from_hilo(^0, ^0) = %d, want -1", got)
	}
	if got := linkDecodePosHiLo(4, 0x40000010, 0x00000002); got != 0x240000010 {
		t.Fatalf("32-bit pos_from_hilo(0x40000010, 2) = %#x", got)
	}

	if got := linkDecodeLseekOff(8, 0x70000000); got != 0x70000000 {
		t.Fatalf("64-bit lseek off = %#x", got)
	}
	if got := linkDecodeLseekOff(4, 0x80000000); got != -0x80000000 {
		t.Fatalf("32-bit lseek off(0x80000000) = %d, want -2147483648", got)
	}
	if got := linkDecodeLlseekOff(0x00000003, 0x80000040); got != 0x380000040 {
		t.Fatalf("_llseek off = %#x", got)
	}
	if !linkLseekResultFitsArch(8, 1<<40) || !linkLseekResultFitsArch(4, 0x7fffffff) || linkLseekResultFitsArch(4, 0x80000000) {
		t.Fatal("dstLseekResultFitsArch boundary violation")
	}

	if got := linkDecodeTruncateOff(8, 0x1000); got != 0x1000 {
		t.Fatalf("64-bit truncate off = %#x", got)
	}
	if got := linkDecodeTruncateOff(4, 0xffffffff); got != -1 {
		t.Fatalf("32-bit truncate off = %d, want -1", got)
	}
	if got := linkDecodeTruncate64Off(1, 0x80000000, 0x00000001, 0xdead); got != 0x180000000 {
		t.Fatalf("386 truncate64 off = %#x", got)
	}
	if got := linkDecodeTruncate64Off(2, 0xdead, 0x80000000, 0x00000001); got != 0x180000000 {
		t.Fatalf("arm EABI truncate64 off = %#x", got)
	}

	// FADVISE64 decoders across 64-bit, 386 5-arg unsigned size_t, 386 6-arg loff_t, and arm 6-arg reordered advice.
	if off, ln, adv := linkDecodeFadvise64(0, 8, false, 0x1000, 0x2000, 4, 0, 0); off != 0x1000 || ln != 0x2000 || adv != 4 {
		t.Fatalf("64-bit fadvise64 = (%#x, %#x, %d)", off, ln, adv)
	}
	if off, ln, adv := linkDecodeFadvise64(1, 4, false, 0x100, 0x2, 0x80000000, 4, 0); off != 0x200000100 || ln != 0x80000000 || adv != 4 {
		t.Fatalf("386 5-arg fadvise64 unsigned size_t = (%#x, %#x, %d)", off, ln, adv)
	}
	if off, ln, adv := linkDecodeFadvise64(1, 4, true, 0x100, 0x2, 0xffffffff, 0xffffffff, 5); off != 0x200000100 || ln != -1 || adv != 5 {
		t.Fatalf("386 6-arg fadvise64_64 = (%#x, %d, %d)", off, ln, adv)
	}
	if off, ln, adv := linkDecodeFadvise64(2, 4, true, 4, 0x100, 0x2, 0x300, 0x4); off != 0x200000100 || ln != 0x400000300 || adv != 4 {
		t.Fatalf("arm 6-arg arm_fadvise64_64 = (%#x, %#x, %d)", off, ln, adv)
	}

	// s390x vs standard Linux POSIX_FADV_* constants.
	if dn, ok := linkValidateFadviseAdvice("amd64", 4); !ok || !dn {
		t.Fatalf("amd64 DONTNEED=4 -> (%v, %v)", dn, ok)
	}
	if dn, ok := linkValidateFadviseAdvice("amd64", 5); !ok || dn {
		t.Fatalf("amd64 NOREUSE=5 -> (%v, %v)", dn, ok)
	}
	if _, ok := linkValidateFadviseAdvice("amd64", 6); ok {
		t.Fatal("amd64 advice=6 unexpectedly accepted")
	}
	if _, ok := linkValidateFadviseAdvice("s390x", 4); ok {
		t.Fatal("s390x advice=4 unexpectedly accepted")
	}
	if dn, ok := linkValidateFadviseAdvice("s390x", 6); !ok || !dn {
		t.Fatalf("s390x DONTNEED=6 -> (%v, %v)", dn, ok)
	}
	if dn, ok := linkValidateFadviseAdvice("s390x", 7); !ok || dn {
		t.Fatalf("s390x NOREUSE=7 -> (%v, %v)", dn, ok)
	}
	if _, ok := linkValidateFadviseAdvice("s390x", 8); ok {
		t.Fatal("s390x advice=8 unexpectedly accepted")
	}

	// Little-endian and big-endian alignment-safe linux_dirent64 header encoding laws.
	var unaligned [33]byte
	leSlice := unaligned[1:25]
	linkPutNativeDirent64Header(leSlice, false, 0x0102030405060708, 0x1122334455667788, 24)
	if binary.LittleEndian.Uint64(leSlice[0:8]) != 0x0102030405060708 ||
		int64(binary.LittleEndian.Uint64(leSlice[8:16])) != 0x1122334455667788 ||
		binary.LittleEndian.Uint16(leSlice[16:18]) != 24 {
		t.Fatalf("LE dirent64 header mismatch: %x", leSlice[:18])
	}
	beSlice := unaligned[3:27]
	linkPutNativeDirent64Header(beSlice, true, 0x0102030405060708, 0x1122334455667788, 24)
	if binary.BigEndian.Uint64(beSlice[0:8]) != 0x0102030405060708 ||
		int64(binary.BigEndian.Uint64(beSlice[8:16])) != 0x1122334455667788 ||
		binary.BigEndian.Uint16(beSlice[16:18]) != 24 {
		t.Fatalf("BE dirent64 header mismatch: %x", beSlice[:18])
	}
}

func verifyRawIODataSeekTruncateEquivalence(t *testing.T) {
	t.Helper()
	// Three identical regular files mutated respectively via os.File, syscall.*,
	// and raw traps must converge to identical bytes, sparse blocks, and cursors.
	paths := [3]string{"/tmp/law_os", "/tmp/law_sys", "/tmp/law_raw"}
	var files [3]*os.File
	var fds [3]int
	for i, p := range paths {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		files[i] = f
		fds[i] = int(f.Fd())
	}

	// 1. Stream write ("alpha-beta").
	if _, err := files[0].Write([]byte("alpha-beta")); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Write(fds[1], []byte("alpha-beta")); err != nil {
		t.Fatal(err)
	}
	s0, s1 := []byte("alpha"), []byte("-beta")
	wIovs := []syscall.Iovec{rawMakeIovec(s0), rawMakeIovec(s1)}
	if nw, err := rawWritevCall(fds[2], rawIovsPtr(wIovs), 2); err != nil || nw != 10 {
		t.Fatalf("rawWritev = (%d, %v)", nw, err)
	}
	runtime.KeepAlive(s0)
	runtime.KeepAlive(s1)

	// 2. Positional overwrite at offset 6 ("GAMMA") leaving f_pos == 10.
	if _, err := files[0].WriteAt([]byte("GAMMA"), 6); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Pwrite(fds[1], []byte("GAMMA"), 6); err != nil {
		t.Fatal(err)
	}
	g0, g1 := []byte("GA"), []byte("MMA")
	pwIovs := []syscall.Iovec{rawMakeIovec(g0), rawMakeIovec(g1)}
	if nw, err := rawPwritev2Call(fds[2], rawIovsPtr(pwIovs), 2, 6, 0); err != nil || nw != 5 {
		t.Fatalf("rawPwritev2 = (%d, %v)", nw, err)
	}
	runtime.KeepAlive(g0)
	runtime.KeepAlive(g1)

	// 3. Sparse grow via Truncate(16384) + write at 12288 ("TAIL") + SEEK_DATA/SEEK_HOLE equivalence.
	if err := files[0].Truncate(16384); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Ftruncate(fds[1], 16384); err != nil {
		t.Fatal(err)
	}
	if err := rawTruncateCall(mustCStr(paths[2]), 16384); err != nil {
		t.Fatalf("rawTruncate = %v", err)
	}

	tail := []byte("TAIL")
	if _, err := files[0].WriteAt(tail, 12288); err != nil {
		t.Fatal(err)
	}
	if _, err := syscall.Pwrite(fds[1], tail, 12288); err != nil {
		t.Fatal(err)
	}
	if nw, err := rawPwrite64Call(fds[2], uintptr(unsafe.Pointer(&tail[0])), uintptr(len(tail)), 12288); err != nil || nw != 4 {
		t.Fatalf("rawPwrite64 = (%d, %v)", nw, err)
	}
	runtime.KeepAlive(tail)

	for _, probeOff := range []int64{0, 4096, 8192, 12288, 16380} {
		for _, wh := range []int{rawSeekData, rawSeekHole} {
			p0, e0 := files[0].Seek(probeOff, wh)
			p1, e1 := syscall.Seek(fds[1], probeOff, wh)
			p2, e2 := rawLseekCall(fds[2], probeOff, wh)
			if (e0 != nil) != (e1 != nil) || (e1 != nil) != (e2 != nil) {
				t.Fatalf("seek(off=%d, wh=%d) err mismatch: %v / %v / %v", probeOff, wh, e0, e1, e2)
			}
			if e0 == nil && (p0 != p1 || p1 != p2) {
				t.Fatalf("seek(off=%d, wh=%d) pos mismatch: %d / %d / %d", probeOff, wh, p0, p1, p2)
			}
		}
	}

	dontNeed, _, _ := rawFadviseConsts()
	for i := range 3 {
		if err := rawFadvise64Call(fds[i], 0, 0, dontNeed); err != nil {
			t.Fatalf("fadvise64(%d) = %v", i, err)
		}
	}

	// Verify byte-for-byte and sparse-page identity across all three surfaces.
	b0, _ := os.ReadFile(paths[0])
	b1, _ := os.ReadFile(paths[1])
	var rA, rB [8192]byte
	rIovs := []syscall.Iovec{rawMakeIovec(rA[:]), rawMakeIovec(rB[:])}
	nRaw, err := rawPreadvCall(fds[2], rawIovsPtr(rIovs), 2, 0)
	runtime.KeepAlive(&rA)
	runtime.KeepAlive(&rB)
	if err != nil || nRaw != 16384 {
		t.Fatalf("rawPreadv full = (%d, %v)", nRaw, err)
	}
	b2 := append(append([]byte(nil), rA[:]...), rB[:]...)
	if !bytes.Equal(b0, b1) || !bytes.Equal(b1, b2) {
		t.Fatal("cross-API file content diverged")
	}
	sz0, _, alloc0, _, _ := os.DSTFSNodeSparseStats(paths[0])
	sz1, _, alloc1, _, _ := os.DSTFSNodeSparseStats(paths[1])
	sz2, _, alloc2, _, _ := os.DSTFSNodeSparseStats(paths[2])
	if sz0 != 16384 || sz1 != 16384 || sz2 != 16384 || alloc0 != 2 || alloc1 != 2 || alloc2 != 2 {
		t.Fatalf("sparse stats diverged: (%d,%d) / (%d,%d) / (%d,%d)", sz0, alloc0, sz1, alloc1, sz2, alloc2)
	}
}

func verifyRawIOGetdentsEquivalence(t *testing.T) {
	t.Helper()
	const dpath = "/tmp/law_dir"
	if err := os.MkdirAll(dpath+"/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dpath+"/a", []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", dpath+"/sym"); err != nil {
		t.Fatal(err)
	}

	osEntries, err := os.ReadDir(dpath)
	if err != nil {
		t.Fatal(err)
	}
	var wantNames []string
	for _, de := range osEntries {
		wantNames = append(wantNames, de.Name())
	}

	df, err := os.OpenFile(dpath, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer df.Close()
	dfd := int(df.Fd())

	var buf [512]byte
	n, err := rawGetdents64Call(dfd, uintptr(unsafe.Pointer(&buf[0])), len(buf))
	runtime.KeepAlive(&buf)
	if err != nil {
		t.Fatalf("rawGetdents64 = %v", err)
	}
	recs, ok := rawParseDirents64(buf[:n])
	if !ok || len(recs) != 2+len(wantNames) {
		t.Fatalf("parsed dirents = (%v, %+v), want 2+%d", ok, recs, len(wantNames))
	}
	if recs[0].Name != "." || recs[0].Off != 1 || recs[1].Name != ".." || recs[1].Off != 2 {
		t.Fatalf("dot entries = %+v / %+v", recs[0], recs[1])
	}
	var gotChildren []string
	for i, r := range recs[2:] {
		if r.Off != int64(3+i) {
			t.Fatalf("child[%d] Off = %d, want %d", i, r.Off, 3+i)
		}
		gotChildren = append(gotChildren, r.Name)
	}
	if !slices.Equal(gotChildren, wantNames) {
		t.Fatalf("getdents64 children = %v, want %v", gotChildren, wantNames)
	}

	// Sub-mount boundary law (Linux fs/dcache.c parent_ino): GETDENTS64 stays
	// strictly inside the open handle's superblock dentry tree, so ".." at a
	// sub-mount root equals "." of that sub-mount root (never ascending
	// vfsmount), while GETDENTS64 on the parent directory reports the covered
	// mountpoint's underlying superblock d_ino.
	var coveredSt syscall.Stat_t
	if err := syscall.Lstat(dpath+"/sub", &coveredSt); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mount("tmpfs", dpath+"/sub", "tmpfs", 0, ""); err != nil {
		t.Fatal(err)
	}
	defer syscall.Unmount(dpath+"/sub", 0)

	subF, err := os.OpenFile(dpath+"/sub", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer subF.Close()
	nSub, err := rawGetdents64Call(int(subF.Fd()), uintptr(unsafe.Pointer(&buf[0])), len(buf))
	runtime.KeepAlive(&buf)
	if err != nil {
		t.Fatal(err)
	}
	subRecs, ok := rawParseDirents64(buf[:nSub])
	if !ok || len(subRecs) < 2 || subRecs[0].Name != "." || subRecs[1].Name != ".." || subRecs[1].Ino != subRecs[0].Ino || subRecs[1].Ino == recs[0].Ino {
		t.Fatalf("sub-mount root getdents64 dot/dotdot = %+v (parent dir ino=%d)", subRecs, recs[0].Ino)
	}

	if _, err := rawLseekCall(dfd, 0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	nParentAfter, err := rawGetdents64Call(dfd, uintptr(unsafe.Pointer(&buf[0])), len(buf))
	runtime.KeepAlive(&buf)
	if err != nil {
		t.Fatal(err)
	}
	parentRecsAfter, ok := rawParseDirents64(buf[:nParentAfter])
	if !ok {
		t.Fatal("failed to parse parent dirents over mounted child")
	}
	foundCovered := false
	for _, r := range parentRecsAfter {
		if r.Name == "sub" {
			foundCovered = true
			if r.Ino != coveredSt.Ino {
				t.Fatalf("parent getdents64 covered child ino = %d, want underlying %d (mounted root=%d)", r.Ino, coveredSt.Ino, subRecs[0].Ino)
			}
		}
	}
	if !foundCovered {
		t.Fatal("missing sub entry in parent getdents64")
	}
}

func TestDSTRawIOCrossAPIEquivalenceLaws(t *testing.T) {
	simulation.Run(21, func() {
		simulation.Host("h", func() {
			verifyRawIODataSeekTruncateEquivalence(t)
			verifyRawIOGetdentsEquivalence(t)
		})
	})
}

func recurseRawIOStackGrowth(regFD, dirFD int, regPath string, depth int) error {
	var pad [192]byte
	pad[0] = byte(depth)
	pad[len(pad)-1] = byte(depth ^ 0x5a)
	preadv2Trap, pwritev2Trap, _, trunc64Trap, _, _, _, _ := rawIOTrapsCurrent()

	switch depth % 7 {
	case 0:
		b := [4]byte{'s', 't', 'k', byte('0' + depth%10)}
		var e syscall.Errno
		if unsafe.Sizeof(uintptr(0)) == 8 {
			_, _, e = syscall.Syscall6(syscall.SYS_PWRITE64, uintptr(regFD), uintptr(unsafe.Pointer(&b[0])), 4, 4, 0, 0)
		} else if runtime.GOARCH == "arm" {
			_, _, e = syscall.Syscall6(syscall.SYS_PWRITE64, uintptr(regFD), uintptr(unsafe.Pointer(&b[0])), 4, 0, 4, 0)
		} else {
			_, _, e = syscall.Syscall6(syscall.SYS_PWRITE64, uintptr(regFD), uintptr(unsafe.Pointer(&b[0])), 4, 4, 0, 0)
		}
		if e != 0 {
			return e
		}
	case 1:
		var b [4]byte
		var r1 uintptr
		var e syscall.Errno
		if unsafe.Sizeof(uintptr(0)) == 8 {
			r1, _, e = syscall.Syscall6(syscall.SYS_PREAD64, uintptr(regFD), uintptr(unsafe.Pointer(&b[0])), 4, 4, 0, 0)
		} else if runtime.GOARCH == "arm" {
			r1, _, e = syscall.Syscall6(syscall.SYS_PREAD64, uintptr(regFD), uintptr(unsafe.Pointer(&b[0])), 4, 0, 4, 0)
		} else {
			r1, _, e = syscall.Syscall6(syscall.SYS_PREAD64, uintptr(regFD), uintptr(unsafe.Pointer(&b[0])), 4, 4, 0, 0)
		}
		if e != 0 || r1 != 4 {
			return fmt.Errorf("pread64 depth %d: n=%d err=%v", depth, r1, e)
		}
	case 2:
		// 12-segment (>8 fast-path crossover) stack-allocated iovecs and stack buffers.
		var wbufs [12][2]byte
		var iovs [12]syscall.Iovec
		for i := range 12 {
			wbufs[i] = [2]byte{byte('a' + i), byte('0' + depth%10)}
			iovs[i].Base = &wbufs[i][0]
			iovs[i].SetLen(2)
		}
		lo, hi := rawPosHiLo(0)
		r1, _, e := syscall.Syscall6(pwritev2Trap, uintptr(regFD), uintptr(unsafe.Pointer(&iovs[0])), 12, lo, hi, 0)
		if e != 0 || r1 != 24 {
			return fmt.Errorf("12-seg pwritev2 depth %d: n=%d err=%v", depth, r1, e)
		}
	case 3:
		var rbufs [12][2]byte
		var iovs [12]syscall.Iovec
		for i := range 12 {
			iovs[i].Base = &rbufs[i][0]
			iovs[i].SetLen(2)
		}
		lo, hi := rawPosHiLo(0)
		r1, _, e := syscall.Syscall6(preadv2Trap, uintptr(regFD), uintptr(unsafe.Pointer(&iovs[0])), 12, lo, hi, rawRWFHipri)
		if e != 0 || r1 != 24 {
			return fmt.Errorf("12-seg preadv2 depth %d: n=%d err=%v", depth, r1, e)
		}
	case 4:
		if _, err := rawLseekCall(dirFD, 0, io.SeekStart); err != nil {
			return err
		}
		var gbuf [128]byte
		r1, _, e := syscall.Syscall(syscall.SYS_GETDENTS64, uintptr(dirFD), uintptr(unsafe.Pointer(&gbuf[0])), uintptr(len(gbuf)))
		if e != 0 || r1 == 0 {
			return fmt.Errorf("getdents64 depth %d: n=%d err=%v", depth, r1, e)
		}
	case 5:
		var cPath [32]byte
		copy(cPath[:], regPath)
		var e syscall.Errno
		if unsafe.Sizeof(uintptr(0)) == 8 {
			_, _, e = syscall.Syscall(syscall.SYS_TRUNCATE, uintptr(unsafe.Pointer(&cPath[0])), 24, 0)
		} else if runtime.GOARCH == "arm" {
			_, _, e = syscall.Syscall6(trunc64Trap, uintptr(unsafe.Pointer(&cPath[0])), 0, 24, 0, 0, 0)
		} else {
			_, _, e = syscall.Syscall(trunc64Trap, uintptr(unsafe.Pointer(&cPath[0])), 24, 0)
		}
		if e != 0 {
			return e
		}
	default:
		dontNeed, _, _ := rawFadviseConsts()
		if err := rawFadvise64Call(regFD, 0, 0, dontNeed); err != nil {
			return err
		}
	}
	if pad[0] != byte(depth) || pad[len(pad)-1] != byte(depth^0x5a) {
		return fmt.Errorf("stack frame corrupted at depth %d", depth)
	}
	if depth <= 1 {
		return nil
	}
	return recurseRawIOStackGrowth(regFD, dirFD, regPath, depth-1)
}

func TestDSTRawIOStackGrowth512Frames(t *testing.T) {
	simulation.Run(22, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/rawstk", 0o755); err != nil {
				t.Fatal(err)
			}
			const regPath = "/tmp/rawstk/f"
			f, err := os.OpenFile(regPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := f.Write([]byte("0123456789abcdef01234567")); err != nil {
				t.Fatal(err)
			}
			df, err := os.OpenFile("/tmp/rawstk", os.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer df.Close()

			// 1. Fresh 2 KiB goroutine stack executing >8-segment (12-iov) stack-allocated
			// vectored transfers across regular files, /proc, and blocking pipes (forcing
			// runtime.morestack -> copystack mid-syscall while iov.Base points to the stack).
			preadv2Trap, pwritev2Trap, _, _, _, _, _, _ := rawIOTrapsCurrent()
			pStat, err := os.Open("/proc/self/stat")
			if err != nil {
				t.Fatal(err)
			}
			defer pStat.Close()
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer pr.Close()
			defer pw.Close()

			freshErr := make(chan error, 1)
			pipeReadReady := make(chan struct{})
			go func() {
				<-pipeReadReady
				var wSegs [12][3]byte
				var wIovs [12]syscall.Iovec
				for i := range 12 {
					wSegs[i] = [3]byte{byte('A' + i), byte('a' + i), '!'}
					wIovs[i].Base = &wSegs[i][0]
					wIovs[i].SetLen(3)
				}
				_, _, _ = syscall.Syscall(syscall.SYS_WRITEV, pw.Fd(), uintptr(unsafe.Pointer(&wIovs[0])), 12)
			}()
			go func() {
				var fileWrite [12][3]byte
				var fileRead [12][3]byte
				var procRead [12][2]byte
				var pipeRead [12][3]byte
				var wIovs, rIovs, pIovs, pipeIovs [12]syscall.Iovec
				for i := range 12 {
					fileWrite[i] = [3]byte{byte('K' + i), byte('0' + i%10), '#'}
					wIovs[i].Base = &fileWrite[i][0]
					wIovs[i].SetLen(3)
					rIovs[i].Base = &fileRead[i][0]
					rIovs[i].SetLen(3)
					pIovs[i].Base = &procRead[i][0]
					pIovs[i].SetLen(2)
					pipeIovs[i].Base = &pipeRead[i][0]
					pipeIovs[i].SetLen(3)
				}
				lo, hi := rawPosHiLo(0)
				if r1, _, e := syscall.Syscall6(pwritev2Trap, f.Fd(), uintptr(unsafe.Pointer(&wIovs[0])), 12, lo, hi, 0); e != 0 || r1 != 36 {
					freshErr <- fmt.Errorf("fresh 2KiB pwritev2: (%d, %v)", r1, e)
					return
				}
				if r1, _, e := syscall.Syscall6(preadv2Trap, f.Fd(), uintptr(unsafe.Pointer(&rIovs[0])), 12, lo, hi, 0); e != 0 || r1 != 36 {
					freshErr <- fmt.Errorf("fresh 2KiB preadv2: (%d, %v)", r1, e)
					return
				}
				if fileRead != fileWrite {
					freshErr <- fmt.Errorf("fresh 2KiB stack buffer mismatch after copystack: got %v want %v", fileRead, fileWrite)
					return
				}
				if r1, _, e := syscall.Syscall6(syscall.SYS_PREADV, pStat.Fd(), uintptr(unsafe.Pointer(&pIovs[0])), 12, lo, hi, 0); e != 0 || r1 == 0 {
					freshErr <- fmt.Errorf("fresh 2KiB proc preadv: (%d, %v)", r1, e)
					return
				}
				close(pipeReadReady)
				if r1, _, e := syscall.Syscall(syscall.SYS_READV, pr.Fd(), uintptr(unsafe.Pointer(&pipeIovs[0])), 12); e != 0 || r1 != 36 {
					freshErr <- fmt.Errorf("fresh 2KiB blocking pipe readv: (%d, %v)", r1, e)
					return
				}
				for i := range 12 {
					want := [3]byte{byte('A' + i), byte('a' + i), '!'}
					if pipeRead[i] != want {
						freshErr <- fmt.Errorf("fresh 2KiB pipe seg %d = %v, want %v", i, pipeRead[i], want)
						return
					}
				}
				freshErr <- nil
			}()
			if ferr := <-freshErr; ferr != nil {
				t.Fatal(ferr)
			}

			// 2. 512-frame recursive stack growth across all raw data, 12-iov vectored, directory, truncate, and fadvise traps.
			if err := recurseRawIOStackGrowth(int(f.Fd()), int(df.Fd()), regPath, 512); err != nil {
				t.Fatalf("512-frame recursive raw I/O stack growth failed: %v", err)
			}
		})
	})
}

func TestDSTRawIO32Bit(t *testing.T) {
	// Uses memfd-free descriptors covering /dev/null, VFS directories, FIFOs,
	// anonymous pipes, and /proc files so every 32-bit trap and 64-bit register
	// pair runs live on GOARCH=386 as well as 64-bit Linux binaries.
	simulation.Run(23, func() {
		simulation.Host("h", func() {
			_, _, llseekTrap, trunc64Trap, ftrunc64Trap, fadvTrap, fadv64Trap, _ := rawIOTrapsCurrent()

			if err := rawMkdiratCall(testATFdCwd, mustCStr("/tmp/raw32"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := rawMkdiratCall(testATFdCwd, mustCStr("/tmp/raw32/sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			dirF, err := os.OpenFile("/tmp/raw32", os.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer dirF.Close()
			dirFD := int(dirF.Fd())
			if err := rawMknodAt(dirFD, mustCStr("fifo"), syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}

			devNull, err := os.OpenFile("/dev/null", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer devNull.Close()
			nullFD := int(devNull.Fd())

			// 1. syscall.Seek > 4 GiB, SYS__LLSEEK, and 32-bit SYS_LSEEK EOVERFLOW on a directory FD.
			if nullPos, err := syscall.Seek(nullFD, 12345, io.SeekStart); err != nil || nullPos != 0 {
				t.Fatalf("syscall.Seek(/dev/null) = (%d, %v), want (0, nil)", nullPos, err)
			}
			const farOff int64 = 0x1_4000_0020
			gotSeek, err := syscall.Seek(dirFD, farOff, io.SeekStart)
			if err != nil || gotSeek != farOff {
				t.Fatalf("syscall.Seek(dirFD, >4GiB) = (%#x, %v), want %#x", gotSeek, err, farOff)
			}
			if llseekTrap != ^uintptr(0) {
				var llRes int64
				r1, _, e := syscall.Syscall6(llseekTrap, uintptr(dirFD), 2, 0x10000008, uintptr(unsafe.Pointer(&llRes)), io.SeekStart, 0)
				if e != 0 || r1 != 0 || llRes != 0x2_1000_0008 {
					t.Fatalf("SYS__LLSEEK(>8GiB) = (r1=%d, res=%#x, e=%v)", r1, llRes, e)
				}
				negFD := -1
				if _, _, eBad := syscall.Syscall6(llseekTrap, uintptr(negFD), 0, 0, uintptr(unsafe.Pointer(&llRes)), io.SeekStart, 0); eBad != syscall.EBADF {
					t.Fatalf("SYS__LLSEEK(-1) = %v, want EBADF", eBad)
				}
				assertRawFencePanic(t, "SYS__LLSEEK(hostFD=3)", func() {
					_, _, _ = syscall.Syscall6(llseekTrap, 3, 0, 0, uintptr(unsafe.Pointer(&llRes)), io.SeekStart, 0)
				})
				// NULL result pointer returns EFAULT after updating f_pos.
				_, _, eNull := syscall.Syscall6(llseekTrap, uintptr(dirFD), 0, 0x55, 0, io.SeekStart, 0)
				if eNull != syscall.EFAULT {
					t.Fatalf("SYS__LLSEEK(NULL res) = %v, want EFAULT", eNull)
				}
				_, _, eCur := syscall.Syscall6(llseekTrap, uintptr(dirFD), 0, 0, uintptr(unsafe.Pointer(&llRes)), io.SeekCurrent, 0)
				if eCur != 0 || llRes != 0x55 {
					t.Fatalf("SYS__LLSEEK after EFAULT left f_pos = (%#x, %v), want 0x55", llRes, eCur)
				}
			}
			if unsafe.Sizeof(uintptr(0)) == 4 {
				if pos, err := rawLseekCall(dirFD, 0x70000000, io.SeekStart); err != nil || pos != 0x70000000 {
					t.Fatalf("32-bit SYS_LSEEK(0x70000000) = (%#x, %v)", pos, err)
				}
				if _, err := rawLseekCall(dirFD, 0x20000000, io.SeekCurrent); !errors.Is(err, syscall.EOVERFLOW) {
					t.Fatalf("32-bit SYS_LSEEK(>0x7fffffff) = %v, want EOVERFLOW", err)
				}
				// f_pos must still have advanced to 0x90000000 despite 32-bit return EOVERFLOW.
				cur64, err := syscall.Seek(dirFD, 0, io.SeekCurrent)
				if err != nil || cur64 != 0x90000000 {
					t.Fatalf("f_pos after SYS_LSEEK EOVERFLOW = (%#x, %v), want 0x90000000", cur64, err)
				}
			}
			_, _ = syscall.Seek(dirFD, 0, io.SeekStart)

			// 2. PREAD64 / PWRITE64 and PREADV2 / PWRITEV2 across /proc/self/stat, /dev/null, and pipes.
			pStat, err := os.Open("/proc/self/stat")
			if err != nil {
				t.Fatal(err)
			}
			defer pStat.Close()
			var psBuf [12]byte
			if n, err := rawPread64Call(int(pStat.Fd()), uintptr(unsafe.Pointer(&psBuf[0])), 12, 0); err != nil || n != 12 {
				t.Fatalf("PREAD64(/proc/self/stat, 0) = (%d, %v)", n, err)
			}
			if n, err := rawPread64Call(int(pStat.Fd()), uintptr(unsafe.Pointer(&psBuf[0])), 12, 0x1_0000_1234); err != nil || n != 0 {
				t.Fatalf("PREAD64(/proc/self/stat, >4GiB) = (%d, %v), want (0, nil)", n, err)
			}
			if n, err := rawPwrite64Call(nullFD, uintptr(unsafe.Pointer(&psBuf[0])), 8, 0x2_0000_5678); err != nil || n != 8 {
				t.Fatalf("PWRITE64(/dev/null, >8GiB) = (%d, %v), want (8, nil)", n, err)
			}
			if _, err := rawPread64Call(-1, uintptr(unsafe.Pointer(&psBuf[0])), 4, -1); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("PREAD64(-1, off=-1) = %v, want EINVAL", err)
			}

			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer pr.Close()
			defer pw.Close()
			segA, segB := []byte("32-"), []byte("bit")
			wIovs := []syscall.Iovec{rawMakeIovec(segA), rawMakeIovec(segB)}
			if n, err := rawPwritev2Call(int(pw.Fd()), rawIovsPtr(wIovs), 2, -1, 0); err != nil || n != 6 {
				t.Fatalf("pipe PWRITEV2(off=-1) = (%d, %v)", n, err)
			}
			outA, outB := make([]byte, 2), make([]byte, 4)
			rIovs := []syscall.Iovec{rawMakeIovec(outA), rawMakeIovec(outB)}
			if n, err := rawPreadv2Call(int(pr.Fd()), rawIovsPtr(rIovs), 2, -1, rawRWFNowait); err != nil || n != 6 || string(outA)+string(outB) != "32-bit" {
				t.Fatalf("pipe PREADV2(off=-1) = (%d, %v, %q)", n, err, string(outA)+string(outB))
			}

			// 3. GETDENTS64 over VFS directory (including unaligned gdBuf[1:]) and 8 GiB -> MAX_RW_COUNT clamping on 32-bit.
			var gdBuf [257]byte
			nGD, err := rawGetdents64Call(dirFD, uintptr(unsafe.Pointer(&gdBuf[1])), len(gdBuf)-1)
			runtime.KeepAlive(&gdBuf)
			if err != nil {
				t.Fatalf("GETDENTS64 = %v", err)
			}
			recs, ok := rawParseDirents64(gdBuf[1 : 1+nGD])
			if !ok || len(recs) != 4 {
				t.Fatalf("GETDENTS64 recs = (%v, %+v), want ., .., fifo, sub", ok, recs)
			}
			var one32 [1]byte
			var clampIovs [8]syscall.Iovec
			for i := range clampIovs {
				clampIovs[i].Base = &one32[0]
				clampIovs[i].SetLen(0x40000000)
			}
			if nrClamp, err := rawReadvCall(nullFD, uintptr(unsafe.Pointer(&clampIovs[0])), len(clampIovs)); err != nil || nrClamp != 0 {
				t.Fatalf("readv(/dev/null, 8*1GiB) = (%d, %v), want (0, nil)", nrClamp, err)
			}
			if nwClamp, err := rawWritevCall(nullFD, uintptr(unsafe.Pointer(&clampIovs[0])), len(clampIovs)); err != nil || nwClamp != 0x7ffff000 {
				t.Fatalf("writev(/dev/null, 8*1GiB) = (%#x, %v), want (0x7ffff000, nil)", nwClamp, err)
			}
			runtime.KeepAlive(&one32)
			runtime.KeepAlive(&clampIovs)

			// 4. 32-bit TRUNCATE/FTRUNCATE signed off_t vs TRUNCATE64/FTRUNCATE64 64-bit loff_t.
			if unsafe.Sizeof(uintptr(0)) == 4 {
				var half32 uintptr = 0x80000000
				if _, _, e := syscall.Syscall(syscall.SYS_TRUNCATE, 0, half32, 0); e != syscall.EINVAL {
					t.Fatalf("32-bit SYS_TRUNCATE(NULL, 0x80000000 -> -2GiB) = %v, want EINVAL", e)
				}
				negFD := -1
				if _, _, e := syscall.Syscall(syscall.SYS_FTRUNCATE, uintptr(negFD), half32, 0); e != syscall.EINVAL {
					t.Fatalf("32-bit SYS_FTRUNCATE(-1, 0x80000000 -> -2GiB) = %v, want EINVAL", e)
				}
			}
			if trunc64Trap != ^uintptr(0) && ftrunc64Trap != ^uintptr(0) && runtime.GOARCH == "386" {
				negFD := -1
				// (lo=0x80000000, hi=0) is +2 GiB > 0, so fdget runs and returns EBADF on -1 and EFAULT on NULL path!
				if _, _, e := syscall.Syscall(ftrunc64Trap, uintptr(negFD), 0x80000000, 0); e != syscall.EBADF {
					t.Fatalf("386 SYS_FTRUNCATE64(-1, +2GiB) = %v, want EBADF", e)
				}
				assertRawFencePanic(t, "SYS_FTRUNCATE64(hostFD=3)", func() {
					_, _, _ = syscall.Syscall(ftrunc64Trap, 3, 0, 0)
				})
				if _, _, e := syscall.Syscall(trunc64Trap, 0, 0x80000000, 0); e != syscall.EFAULT {
					t.Fatalf("386 SYS_TRUNCATE64(NULL, +2GiB) = %v, want EFAULT", e)
				}
				pDir := mustCStr("/tmp/raw32")
				if _, _, e := syscall.Syscall(trunc64Trap, uintptr(unsafe.Pointer(pDir)), 0, 2); e != syscall.EISDIR {
					t.Fatalf("386 SYS_TRUNCATE64(dir, +8GiB) = %v, want EISDIR", e)
				}
				runtime.KeepAlive(pDir)
				if _, _, e := syscall.Syscall(ftrunc64Trap, uintptr(negFD), 0, 0x80000000); e != syscall.EINVAL {
					t.Fatalf("386 SYS_FTRUNCATE64(-1, <0) = %v, want EINVAL", e)
				}
			}

			// 5. 386 5-arg FADVISE64 (250) unsigned size_t (0x80000000 -> +2GiB) vs 6-arg FADVISE64_64 (272) signed loff_t.
			dontNeed, _, _ := rawFadviseConsts()
			if runtime.GOARCH == "386" && fadvTrap != ^uintptr(0) && fadv64Trap != ^uintptr(0) {
				if _, _, e := syscall.Syscall6(fadvTrap, uintptr(nullFD), 0x1000, 1, 0x80000000, uintptr(dontNeed), 0); e != 0 {
					t.Fatalf("386 5-arg SYS_FADVISE64(len=0x80000000 unsigned size_t) = %v, want 0", e)
				}
				if _, _, e := syscall.Syscall6(fadv64Trap, uintptr(nullFD), 0x1000, 1, 0x80000000, 0, uintptr(dontNeed)); e != 0 {
					t.Fatalf("386 6-arg SYS_FADVISE64_64(len=+2GiB) = %v, want 0", e)
				}
				if _, _, e := syscall.Syscall6(fadv64Trap, uintptr(nullFD), 0x1000, 1, 0xffffffff, 0xffffffff, uintptr(dontNeed)); e != syscall.EINVAL {
					t.Fatalf("386 6-arg SYS_FADVISE64_64(len=-1) = %v, want EINVAL", e)
				}
			} else {
				if err := rawFadvise64Call(nullFD, 0x1_0000_1000, 0x80000000, dontNeed); err != nil {
					t.Fatalf("fadvise64(>4GiB, +2GiB) = %v", err)
				}
			}
		})
	})
}
