// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

const (
	atFlagSymlinkNoFollow = 0x100
	atFlagEaccess         = 0x200
	atFlagRemoveDir       = 0x200
	atFlagSymlinkFollow   = 0x400
	atFlagNoAutomount     = 0x800
	atFlagEmptyPath       = 0x1000
	atFlagStatxSyncType   = 0x6000
	atStatxBasicAndMnt    = 0x17ff
	atStatxReservedMask   = 0x80000000
	atStatxAttrMountRoot  = 0x2000
	atRenameNoreplace     = 0x1
	atRenameExchange      = 0x2
	atSysFaccessat2       = 439
	atSysFchmodat2        = 452
	atUtimeNow            = (1 << 30) - 1
	atUtimeOmit           = (1 << 30) - 2
)

type atStatxTimestamp struct {
	Sec      int64
	Nsec     uint32
	Reserved int32
}

type atStatx struct {
	Mask           uint32
	Blksize        uint32
	Attributes     uint64
	Nlink          uint32
	Uid            uint32
	Gid            uint32
	Mode           uint16
	Spare0         uint16
	Ino            uint64
	Size           uint64
	Blocks         uint64
	AttributesMask uint64
	Atime          atStatxTimestamp
	Btime          atStatxTimestamp
	Ctime          atStatxTimestamp
	Mtime          atStatxTimestamp
	RdevMajor      uint32
	RdevMinor      uint32
	DevMajor       uint32
	DevMinor       uint32
	MntID          uint64
	SpareTail      [13]uint64
}

var _ [256]byte = [unsafe.Sizeof(atStatx{})]byte{}

func atTrapStatFamily() (fstatat, stat, lstat, fstat, statx uintptr) {
	switch runtime.GOARCH {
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
	panic("unsupported arch: " + runtime.GOARCH)
}

func atTrapMiscFamily() (access, chmod, utimensat64 uintptr) {
	switch runtime.GOARCH {
	case "amd64":
		return 21, 90, ^uintptr(0)
	case "386", "arm":
		return 33, 15, 412
	case "ppc64", "ppc64le", "s390x":
		return 33, 15, ^uintptr(0)
	default:
		return ^uintptr(0), ^uintptr(0), ^uintptr(0)
	}
}

func atTrapChownFamily() (chown, lchown, fchown, chown16, lchown16, fchown16 uintptr) {
	switch runtime.GOARCH {
	case "amd64":
		return 92, 94, 93, ^uintptr(0), ^uintptr(0), ^uintptr(0)
	case "386", "arm":
		return 212, 198, 207, 182, 16, 95
	case "s390x":
		return 212, 198, 207, ^uintptr(0), ^uintptr(0), ^uintptr(0)
	case "ppc64", "ppc64le":
		return 181, 16, 95, ^uintptr(0), ^uintptr(0), ^uintptr(0)
	default:
		return ^uintptr(0), ^uintptr(0), 55, ^uintptr(0), ^uintptr(0), ^uintptr(0)
	}
}

func atTrapNamespaceFamily() (link, symlink, readlink, renameat2, renameat, rename, unlink, rmdir, mkdir uintptr) {
	switch runtime.GOARCH {
	case "amd64":
		return 86, 88, 89, 316, 264, 82, 87, 84, 83
	case "386":
		return 9, 83, 85, 353, 302, 38, 10, 40, 39
	case "arm":
		return 9, 83, 85, 382, 329, 38, 10, 40, 39
	case "arm64":
		return ^uintptr(0), ^uintptr(0), ^uintptr(0), 276, 38, ^uintptr(0), ^uintptr(0), ^uintptr(0), ^uintptr(0)
	case "riscv64":
		return ^uintptr(0), ^uintptr(0), ^uintptr(0), 276, ^uintptr(0), ^uintptr(0), ^uintptr(0), ^uintptr(0), ^uintptr(0)
	case "ppc64", "ppc64le":
		return 9, 83, 85, 357, 293, 38, 10, 40, 39
	case "s390x":
		return 9, 83, 85, 347, 295, 38, 10, 40, 39
	}
	panic("unsupported arch: " + runtime.GOARCH)
}

func atErrno(e syscall.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

func atTSVal[T ~int32 | ~int64](_ T, v int64) T {
	return T(v)
}

func atMakeTimespec(sec, nsec int64) (ts syscall.Timespec) {
	ts.Sec = atTSVal(ts.Sec, sec)
	ts.Nsec = atTSVal(ts.Nsec, nsec)
	return ts
}

func rawFstatatCall(dirfd int, pathp *byte, st *syscall.Stat_t, flags int) error {
	trap, _, _, _, _ := atTrapStatFamily()
	_, _, e := syscall.Syscall6(trap, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(unsafe.Pointer(st)), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	runtime.KeepAlive(st)
	return atErrno(e)
}

func rawStatxCall(dirfd int, pathp *byte, flags int, mask uint32, sx *atStatx) error {
	_, _, _, _, trap := atTrapStatFamily()
	_, _, e := syscall.Syscall6(trap, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(flags), uintptr(mask), uintptr(unsafe.Pointer(sx)), 0)
	runtime.KeepAlive(pathp)
	runtime.KeepAlive(sx)
	return atErrno(e)
}

func rawFaccessat2Call(dirfd int, pathp *byte, mode uint32, flags int) error {
	_, _, e := syscall.Syscall6(atSysFaccessat2, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(mode), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	return atErrno(e)
}

func rawFchmodat2Call(dirfd int, pathp *byte, mode uint32, flags int) error {
	_, _, e := syscall.Syscall6(atSysFchmodat2, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(mode), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	return atErrno(e)
}

func rawUtimensatCall(dirfd int, pathp *byte, ts *[2]syscall.Timespec, flags int) error {
	_, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(unsafe.Pointer(ts)), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	runtime.KeepAlive(ts)
	return atErrno(e)
}

func rawFchownatCall(dirfd int, pathp *byte, uid, gid, flags int) error {
	_, _, e := syscall.Syscall6(syscall.SYS_FCHOWNAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(uid), uintptr(gid), uintptr(flags), 0)
	runtime.KeepAlive(pathp)
	return atErrno(e)
}

func rawLinkatCall(olddirfd int, oldp *byte, newdirfd int, newp *byte, flags int) error {
	_, _, e := syscall.Syscall6(syscall.SYS_LINKAT, uintptr(olddirfd), uintptr(unsafe.Pointer(oldp)), uintptr(newdirfd), uintptr(unsafe.Pointer(newp)), uintptr(flags), 0)
	runtime.KeepAlive(oldp)
	runtime.KeepAlive(newp)
	return atErrno(e)
}

func rawSymlinkatCall(oldp *byte, newdirfd int, newp *byte) error {
	_, _, e := syscall.Syscall(syscall.SYS_SYMLINKAT, uintptr(unsafe.Pointer(oldp)), uintptr(newdirfd), uintptr(unsafe.Pointer(newp)))
	runtime.KeepAlive(oldp)
	runtime.KeepAlive(newp)
	return atErrno(e)
}

func rawReadlinkatCall(dirfd int, pathp *byte, bufAddr, sz uintptr) (int, error) {
	r1, _, e := syscall.Syscall6(syscall.SYS_READLINKAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), bufAddr, sz, 0, 0)
	runtime.KeepAlive(pathp)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawRenameat2Call(olddirfd int, oldp *byte, newdirfd int, newp *byte, flags uint32) error {
	_, _, _, trap, _, _, _, _, _ := atTrapNamespaceFamily()
	_, _, e := syscall.Syscall6(trap, uintptr(olddirfd), uintptr(unsafe.Pointer(oldp)), uintptr(newdirfd), uintptr(unsafe.Pointer(newp)), uintptr(flags), 0)
	runtime.KeepAlive(oldp)
	runtime.KeepAlive(newp)
	return atErrno(e)
}

func rawUnlinkatCall(dirfd int, pathp *byte, flags int) error {
	_, _, e := syscall.Syscall(syscall.SYS_UNLINKAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(flags))
	runtime.KeepAlive(pathp)
	return atErrno(e)
}

func rawMkdiratCall(dirfd int, pathp *byte, mode uint32) error {
	_, _, e := syscall.Syscall(syscall.SYS_MKDIRAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(mode))
	runtime.KeepAlive(pathp)
	return atErrno(e)
}

func assertStatMatchesStatx(t *testing.T, label string, st syscall.Stat_t, sx atStatx, wantMntRoot bool) {
	t.Helper()
	if sx.Mask != atStatxBasicAndMnt || sx.Blksize != 4096 || sx.AttributesMask != atStatxAttrMountRoot {
		t.Fatalf("%s statx header = (mask=%#x blk=%d attrMask=%#x)", label, sx.Mask, sx.Blksize, sx.AttributesMask)
	}
	gotRoot := sx.Attributes&atStatxAttrMountRoot != 0
	if gotRoot != wantMntRoot {
		t.Fatalf("%s statx mount root = %v, want %v (attr=%#x)", label, gotRoot, wantMntRoot, sx.Attributes)
	}
	if uint32(sx.Mode) != uint32(st.Mode) || sx.Nlink != uint32(st.Nlink) || sx.Uid != st.Uid || sx.Gid != st.Gid {
		t.Fatalf("%s stat/statx identity mismatch: st=(mode=%#o nl=%d uid=%d gid=%d) sx=(mode=%#o nl=%d uid=%d gid=%d)",
			label, st.Mode, st.Nlink, st.Uid, st.Gid, sx.Mode, sx.Nlink, sx.Uid, sx.Gid)
	}
	if sx.Ino != st.Ino || sx.Size != uint64(st.Size) || sx.Blocks != uint64(st.Blocks) {
		t.Fatalf("%s stat/statx size mismatch: st=(ino=%d sz=%d blk=%d) sx=(ino=%d sz=%d blk=%d)",
			label, st.Ino, st.Size, st.Blocks, sx.Ino, sx.Size, sx.Blocks)
	}
	if sx.Mtime.Sec != int64(st.Mtim.Sec) || int64(sx.Mtime.Nsec) != int64(st.Mtim.Nsec) {
		t.Fatalf("%s stat/statx mtime mismatch: st=(%d,%d) sx=(%d,%d)",
			label, st.Mtim.Sec, st.Mtim.Nsec, sx.Mtime.Sec, sx.Mtime.Nsec)
	}
}

func verifyAtStatAndStatxEquivalence(t *testing.T) {
	t.Helper()
	_, statTrap, lstatTrap, fstatTrap, _ := atTrapStatFamily()

	if err := os.MkdirAll("/tmp/law/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/law/sub"), mustCStr("tmpfs"), 0, nil); err != nil {
		t.Fatal(err)
	}
	defer rawUmount2Call(mustCStr("/tmp/law/sub"), 2)

	reg := "/tmp/law/sub/file"
	sym := "/tmp/law/sub/link"
	fifo := "/tmp/law/sub/fifo"
	if err := os.WriteFile(reg, []byte("equivalence-payload"), 0o640); err != nil {
		t.Fatal(err)
	}
	ts := time.Unix(1700008888, 333444555)
	if err := os.Chtimes(reg, ts, ts); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", sym); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mknod(fifo, syscall.S_IFIFO|0o600, 0); err != nil {
		t.Fatal(err)
	}

	opSub, err := os.OpenFile("/tmp/law/sub", testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer opSub.Close()
	dfd := int(opSub.Fd())

	// Regular file across os.Stat, File.Stat, syscall.Stat, fstatat, legacy stat/fstat, and statx.
	fiOS, err := os.Stat(reg)
	if err != nil {
		t.Fatal(err)
	}
	stOS := *fiOS.Sys().(*syscall.Stat_t)

	var stSys, stAt, stEmpty syscall.Stat_t
	if err := syscall.Stat(reg, &stSys); err != nil {
		t.Fatal(err)
	}
	if err := rawFstatatCall(dfd, mustCStr("file"), &stAt, 0); err != nil {
		t.Fatal(err)
	}
	opReg, err := os.OpenFile(reg, testOPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer opReg.Close()
	if err := rawFstatatCall(int(opReg.Fd()), mustCStr(""), &stEmpty, atFlagEmptyPath); err != nil {
		t.Fatal(err)
	}
	if stOS != stSys || stOS != stAt || stOS != stEmpty {
		t.Fatalf("regular Stat_t mismatch across os/syscall/fstatat/AT_EMPTY_PATH")
	}
	if statTrap != ^uintptr(0) {
		var stLeg syscall.Stat_t
		p := mustCStr(reg)
		if _, _, e := syscall.Syscall(statTrap, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&stLeg)), 0); e != 0 || stLeg != stOS {
			t.Fatalf("legacy stat = (%v, %+v), want %+v", e, stLeg, stOS)
		}
		runtime.KeepAlive(p)
	}
	if fstatTrap != ^uintptr(0) {
		var stF syscall.Stat_t
		if _, _, e := syscall.Syscall(fstatTrap, opReg.Fd(), uintptr(unsafe.Pointer(&stF)), 0); e != 0 || stF != stOS {
			t.Fatalf("raw fstat = (%v, %+v), want %+v", e, stF, stOS)
		}
	}

	var sxFile, sxRoot, sxNull atStatx
	if err := rawStatxCall(dfd, mustCStr("file"), 0, atStatxBasicAndMnt, &sxFile); err != nil {
		t.Fatal(err)
	}
	assertStatMatchesStatx(t, "sub/file", stOS, sxFile, false)

	var stSubRoot syscall.Stat_t
	if err := rawFstatatCall(dfd, mustCStr(""), &stSubRoot, atFlagEmptyPath); err != nil {
		t.Fatal(err)
	}
	if err := rawStatxCall(dfd, mustCStr(""), atFlagEmptyPath, atStatxBasicAndMnt, &sxRoot); err != nil {
		t.Fatal(err)
	}
	assertStatMatchesStatx(t, "sub mount root", stSubRoot, sxRoot, true)
	if sxRoot.MntID == 0 || sxRoot.MntID != sxFile.MntID {
		t.Fatalf("sub-mount mntID mismatch: root=%d file=%d", sxRoot.MntID, sxFile.MntID)
	}

	var stNull syscall.Stat_t
	if err := syscall.Stat("/dev/null", &stNull); err != nil {
		t.Fatal(err)
	}
	if err := rawStatxCall(testATFdCwd, mustCStr("/dev/null"), 0, atStatxBasicAndMnt, &sxNull); err != nil {
		t.Fatal(err)
	}
	assertStatMatchesStatx(t, "/dev/null", stNull, sxNull, false)
	if sxNull.RdevMajor != 1 || sxNull.RdevMinor != 3 {
		t.Fatalf("/dev/null rdev = (%d, %d), want (1, 3)", sxNull.RdevMajor, sxNull.RdevMinor)
	}

	// Symlink across os.Lstat, syscall.Lstat, fstatat(AT_SYMLINK_NOFOLLOW), legacy lstat, and O_PATH AT_EMPTY_PATH.
	fiSym, err := os.Lstat(sym)
	if err != nil {
		t.Fatal(err)
	}
	stSymOS := *fiSym.Sys().(*syscall.Stat_t)
	var stSymSys, stSymOP syscall.Stat_t
	if err := syscall.Lstat(sym, &stSymSys); err != nil {
		t.Fatal(err)
	}
	opSym, err := os.OpenFile(sym, testOPath|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer opSym.Close()
	if err := rawFstatatCall(int(opSym.Fd()), mustCStr(""), &stSymOP, atFlagEmptyPath); err != nil {
		t.Fatal(err)
	}
	if stSymOS != stSymSys || stSymOS != stSymOP {
		t.Fatalf("symlink Stat_t mismatch across os.Lstat / syscall.Lstat / O_PATH AT_EMPTY_PATH")
	}
	if lstatTrap != ^uintptr(0) {
		var stL syscall.Stat_t
		p := mustCStr(sym)
		if _, _, e := syscall.Syscall(lstatTrap, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&stL)), 0); e != 0 || stL != stSymOS {
			t.Fatalf("legacy lstat = (%v, %+v), want %+v", e, stL, stSymOS)
		}
		runtime.KeepAlive(p)
	}
}

func verifyAtAccessCwdMetadataAndNamespaceLaws(t *testing.T) {
	t.Helper()
	accessTrap, chmodTrap, utimens64Trap := atTrapMiscFamily()
	chownTrap, lchownTrap, fchownTrap, chown16Trap, lchown16Trap, fchown16Trap := atTrapChownFamily()
	linkTrap, symlinkTrap, readlinkTrap, _, renameatTrap, renameTrap, unlinkTrap, rmdirTrap, mkdirTrap := atTrapNamespaceFamily()

	base := "/tmp/law_ns"
	if err := syscall.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	opBase, err := os.OpenFile(base, testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer opBase.Close()
	dfd := int(opBase.Fd())

	// Chdir, Fchdir, Getcwd, and huge reqSize slice-clamping law.
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(origWD)

	if err := syscall.Chdir(base); err != nil {
		t.Fatal(err)
	}
	wd1, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wd2, err := syscall.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var hugeBuf [64]byte
	r1, _, eHuge := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&hugeBuf[0])), 1<<30, 0)
	if eHuge != 0 || int(r1) != len(base)+1 || string(hugeBuf[:r1-1]) != base || hugeBuf[r1-1] != 0 || wd1 != base || wd2 != base {
		t.Fatalf("getcwd law mismatch: wd1=%q wd2=%q r1=%d e=%v", wd1, wd2, r1, eHuge)
	}
	if err := syscall.Chdir("/"); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Fchdir(dfd); err != nil {
		t.Fatal(err)
	}
	if wd3, err := syscall.Getwd(); err != nil || wd3 != base {
		t.Fatalf("Fchdir(O_PATH dir) -> Getwd = (%q, %v), want %q", wd3, err, base)
	}

	// Mkdirat/Mkdir, Symlinkat/Symlink, Readlinkat/Readlink (including huge bufsiz clamp), Linkat/Link, Renameat*, Unlinkat/Rmdir.
	if err := rawMkdiratCall(dfd, mustCStr("d1/"), 0o755); err != nil {
		t.Fatal(err)
	}
	if mkdirTrap != ^uintptr(0) {
		p := mustCStr(base + "/d2")
		if _, _, e := syscall.Syscall(mkdirTrap, uintptr(unsafe.Pointer(p)), 0o755, 0); e != 0 {
			t.Fatalf("legacy mkdir: %v", e)
		}
		runtime.KeepAlive(p)
	} else if err := syscall.Mkdirat(dfd, "d2", 0o755); err != nil {
		t.Fatal(err)
	}

	fPath := base + "/d1/f"
	if err := os.WriteFile(fPath, []byte("law"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Access(fPath, 6); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Faccessat(dfd, "d1/f", 6, atFlagEaccess); err != nil {
		t.Fatal(err)
	}
	if accessTrap != ^uintptr(0) {
		p := mustCStr(fPath)
		if _, _, e := syscall.Syscall(accessTrap, uintptr(unsafe.Pointer(p)), 6, 0); e != 0 {
			t.Fatalf("legacy access: %v", e)
		}
		runtime.KeepAlive(p)
	}

	// Chmod, Chown, Utimensat laws across syscall wrappers and raw traps.
	if err := syscall.Chmod(fPath, 0o6755); err != nil {
		t.Fatal(err)
	}
	if chmodTrap != ^uintptr(0) {
		p := mustCStr(fPath)
		if _, _, e := syscall.Syscall(chmodTrap, uintptr(unsafe.Pointer(p)), 0o6750, 0); e != 0 {
			t.Fatalf("legacy chmod: %v", e)
		}
		runtime.KeepAlive(p)
	} else if err := syscall.Fchmodat(dfd, "d1/f", 0o6750, 0); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Fchmodat(dfd, "d1/f", 0o6755, atFlagSymlinkNoFollow); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Chown(fPath, 7777, 7777); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(fPath); err != nil || fi.Mode()&(os.ModeSetuid|os.ModeSetgid|0o777) != 0o755 {
		t.Fatalf("after syscall.Chown setid clear, mode = %v (err=%v), want 0755", fi.Mode(), err)
	}

	if err := rawSymlinkatCall(mustCStr("d1/f"), dfd, mustCStr("s1")); err != nil {
		t.Fatal(err)
	}
	if symlinkTrap != ^uintptr(0) {
		pO, pN := mustCStr("d1/f"), mustCStr(base+"/s2")
		if _, _, e := syscall.Syscall(symlinkTrap, uintptr(unsafe.Pointer(pO)), uintptr(unsafe.Pointer(pN)), 0); e != 0 {
			t.Fatalf("legacy symlink: %v", e)
		}
		runtime.KeepAlive(pO)
		runtime.KeepAlive(pN)
	} else if err := syscall.Symlink("d1/f", base+"/s2"); err != nil {
		t.Fatal(err)
	}

	var rlBuf [32]byte
	nRL, err := rawReadlinkatCall(dfd, mustCStr("s1"), uintptr(unsafe.Pointer(&rlBuf[0])), 1<<30)
	if err != nil || string(rlBuf[:nRL]) != "d1/f" {
		t.Fatalf("readlinkat huge bufsiz clamp = (%d, %q, %v), want d1/f", nRL, rlBuf[:max(nRL, 0)], err)
	}
	if readlinkTrap != ^uintptr(0) {
		p := mustCStr(base + "/s1")
		n2, _, e := syscall.Syscall(readlinkTrap, uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&rlBuf[0])), uintptr(len(rlBuf)))
		runtime.KeepAlive(p)
		if e != 0 || string(rlBuf[:n2]) != "d1/f" {
			t.Fatalf("legacy readlink = (%d, %v)", n2, e)
		}
	}

	if err := syscall.Lchown(base+"/s1", -1, -1); err != nil {
		t.Fatal(err)
	}
	fOpen, err := os.OpenFile(fPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Fchmod(int(fOpen.Fd()), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Fchown(int(fOpen.Fd()), 7777, -1); err != nil {
		t.Fatal(err)
	}
	if chownTrap != ^uintptr(0) {
		pF, pS := mustCStr(fPath), mustCStr(base+"/s1")
		_, _, e1 := syscall.Syscall(chownTrap, uintptr(unsafe.Pointer(pF)), 7777, 7777)
		_, _, e2 := syscall.Syscall(lchownTrap, uintptr(unsafe.Pointer(pS)), 7777, 7777)
		runtime.KeepAlive(pF)
		runtime.KeepAlive(pS)
		if e1 != 0 || e2 != 0 {
			t.Fatalf("legacy chown/lchown = (%v, %v)", e1, e2)
		}
	}
	if _, _, e := syscall.Syscall(fchownTrap, fOpen.Fd(), 7777, 7777); e != 0 {
		t.Fatalf("raw fchown: %v", e)
	}
	if chown16Trap != ^uintptr(0) {
		pF, pS := mustCStr(fPath), mustCStr(base+"/s1")
		_, _, e1 := syscall.Syscall(chown16Trap, uintptr(unsafe.Pointer(pF)), 7777, 0xffff)
		_, _, e2 := syscall.Syscall(lchown16Trap, uintptr(unsafe.Pointer(pS)), 0xffff, 7777)
		_, _, e3 := syscall.Syscall(fchown16Trap, fOpen.Fd(), 0xffff, 0xffff)
		runtime.KeepAlive(pF)
		runtime.KeepAlive(pS)
		if e1 != 0 || e2 != 0 || e3 != 0 {
			t.Fatalf("uid16 chown traps = (%v, %v, %v)", e1, e2, e3)
		}
	}
	_ = fOpen.Close()

	// NULL timespec sets virtual time.Now(), and utimensat64 sets exact 64-bit timestamps when present.
	time.Sleep(2 * time.Second)
	wantNow := time.Now()
	if err := rawUtimensatCall(dfd, mustCStr("d1/f"), nil, 0); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(fPath); err != nil || !fi.ModTime().Equal(wantNow) {
		t.Fatalf("utimensat(NULL) mtime = %v (err=%v), want %v", fi.ModTime(), err, wantNow)
	}
	if utimens64Trap != ^uintptr(0) {
		ts64 := [2][2]int64{{0, atUtimeOmit}, {1700099999, 123}}
		if _, _, e := syscall.Syscall6(utimens64Trap, uintptr(dfd), uintptr(unsafe.Pointer(mustCStr("d1/f"))), uintptr(unsafe.Pointer(&ts64)), 0, 0, 0); e != 0 {
			t.Fatalf("utimensat64: %v", e)
		}
	}

	// Link, Rename, Unlink, Rmdir cross-API completion.
	if err := syscall.Link(fPath, base+"/d2/hard1"); err != nil {
		t.Fatal(err)
	}
	if linkTrap != ^uintptr(0) {
		pO, pN := mustCStr(fPath), mustCStr(base+"/d2/hard2")
		if _, _, e := syscall.Syscall(linkTrap, uintptr(unsafe.Pointer(pO)), uintptr(unsafe.Pointer(pN)), 0); e != 0 {
			t.Fatalf("legacy link: %v", e)
		}
		runtime.KeepAlive(pO)
		runtime.KeepAlive(pN)
	} else if err := rawLinkatCall(dfd, mustCStr("d1/f"), dfd, mustCStr("d2/hard2"), 0); err != nil {
		t.Fatal(err)
	}
	if renameatTrap != ^uintptr(0) {
		pO, pN := mustCStr("d2/hard2"), mustCStr("d2/hard3")
		if _, _, e := syscall.Syscall6(renameatTrap, uintptr(dfd), uintptr(unsafe.Pointer(pO)), uintptr(dfd), uintptr(unsafe.Pointer(pN)), 0, 0); e != 0 {
			t.Fatalf("legacy renameat: %v", e)
		}
		runtime.KeepAlive(pO)
		runtime.KeepAlive(pN)
	} else if err := rawRenameat2Call(dfd, mustCStr("d2/hard2"), dfd, mustCStr("d2/hard3"), 0); err != nil {
		t.Fatal(err)
	}
	if renameTrap != ^uintptr(0) {
		pO, pN := mustCStr(base+"/d2/hard3"), mustCStr(base+"/d2/hard4")
		if _, _, e := syscall.Syscall(renameTrap, uintptr(unsafe.Pointer(pO)), uintptr(unsafe.Pointer(pN)), 0); e != 0 {
			t.Fatalf("legacy rename: %v", e)
		}
		runtime.KeepAlive(pO)
		runtime.KeepAlive(pN)
	} else if err := syscall.Rename(base+"/d2/hard3", base+"/d2/hard4"); err != nil {
		t.Fatal(err)
	}

	if unlinkTrap != ^uintptr(0) && rmdirTrap != ^uintptr(0) {
		for _, pStr := range []string{base + "/d2/hard1", base + "/d2/hard4"} {
			p := mustCStr(pStr)
			if _, _, e := syscall.Syscall(unlinkTrap, uintptr(unsafe.Pointer(p)), 0, 0); e != 0 {
				t.Fatalf("legacy unlink(%s): %v", pStr, e)
			}
			runtime.KeepAlive(p)
		}
		pD := mustCStr(base + "/d2")
		if _, _, e := syscall.Syscall(rmdirTrap, uintptr(unsafe.Pointer(pD)), 0, 0); e != 0 {
			t.Fatalf("legacy rmdir: %v", e)
		}
		runtime.KeepAlive(pD)
	} else {
		_ = syscall.Unlink(base + "/d2/hard1")
		_ = syscall.Unlink(base + "/d2/hard4")
		if err := syscall.Rmdir(base + "/d2"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDSTAtCrossAPIEquivalenceLaws(t *testing.T) {
	simulation.Run(11, func() {
		simulation.Host("h", func() {
			verifyAtStatAndStatxEquivalence(t)
			verifyAtAccessCwdMetadataAndNamespaceLaws(t)
		})
	})
}

func recurseAtStackGrowth(dfd int, depth int) error {
	var pad [192]byte
	pad[0] = byte(depth)
	pad[len(pad)-1] = byte(depth >> 1)

	switch depth % 7 {
	case 0:
		var st syscall.Stat_t
		if err := rawFstatatCall(dfd, mustCStr("f"), &st, 0); err != nil {
			return err
		}
	case 1:
		var sx atStatx
		if err := rawStatxCall(dfd, mustCStr("f"), 0, atStatxBasicAndMnt, &sx); err != nil {
			return err
		}
	case 2:
		if err := rawFaccessat2Call(dfd, mustCStr("f"), 6, 0); err != nil {
			return err
		}
	case 3:
		var buf [64]byte
		r1, _, e := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
		if e != 0 || r1 == 0 {
			return fmt.Errorf("getcwd depth %d: r1=%d e=%v", depth, r1, e)
		}
	case 4:
		var rl [16]byte
		n, err := rawReadlinkatCall(dfd, mustCStr("s"), uintptr(unsafe.Pointer(&rl[0])), uintptr(len(rl)))
		if err != nil || string(rl[:n]) != "f" {
			return fmt.Errorf("readlinkat depth %d: n=%d err=%v", depth, n, err)
		}
	case 5:
		ts := [2]syscall.Timespec{atMakeTimespec(int64(1700000000+depth), 0), atMakeTimespec(int64(1700000000+depth), 0)}
		if err := rawUtimensatCall(dfd, mustCStr("f"), &ts, 0); err != nil {
			return err
		}
	default:
		if err := rawFchmodat2Call(dfd, mustCStr("f"), 0o600, 0); err != nil {
			return err
		}
		if err := rawFchownatCall(dfd, mustCStr("f"), -1, -1, 0); err != nil {
			return err
		}
	}
	if pad[0] != byte(depth) {
		return fmt.Errorf("stack corruption at depth %d", depth)
	}
	if depth <= 1 {
		return nil
	}
	return recurseAtStackGrowth(dfd, depth-1)
}

func TestDSTAtStackGrowth512Frames(t *testing.T) {
	simulation.Run(12, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/stk", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/tmp/stk/f", []byte("stk"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("f", "/tmp/stk/s"); err != nil {
				t.Fatal(err)
			}
			d, err := os.OpenFile("/tmp/stk", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if err := recurseAtStackGrowth(int(d.Fd()), 512); err != nil {
				t.Fatalf("512-frame recursive *at stack-growth probe failed: %v", err)
			}
		})
	})
}

func TestDSTAt32BitMemfdFreeMetadataAndUID16(t *testing.T) {
	// Directories, symlinks, named FIFOs, /dev/null, /proc, and anonymous pipes
	// allocate no 64-bit page-cache memfd, so this test executes live on both
	// 64-bit and 32-bit (GOARCH=386) Linux binaries!
	simulation.Run(13, func() {
		simulation.Host("h", func() {
			_, statTrap, lstatTrap, fstatTrap, _ := atTrapStatFamily()
			_, _, utimens64Trap := atTrapMiscFamily()
			_, _, _, chown16Trap, lchown16Trap, fchown16Trap := atTrapChownFamily()

			if err := rawMkdiratCall(testATFdCwd, mustCStr("/tmp/m32"), 0o755); err != nil {
				t.Fatal(err)
			}
			dirFD, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/m32"), testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(dirFD)

			if err := rawMknodAt(dirFD, mustCStr("fifo"), syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			if err := rawSymlinkatCall(mustCStr("fifo"), dirFD, mustCStr("sym")); err != nil {
				t.Fatal(err)
			}
			fifoRW, err := rawOpenatCall(dirFD, mustCStr("fifo"), syscall.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fifoRW)

			var st syscall.Stat_t
			var sx atStatx
			if err := rawFstatatCall(dirFD, mustCStr("fifo"), &st, 0); err != nil {
				t.Fatal(err)
			}
			if err := rawStatxCall(dirFD, mustCStr("fifo"), 0, atStatxBasicAndMnt, &sx); err != nil {
				t.Fatal(err)
			}
			if st.Ino == 0 || sx.Ino != st.Ino {
				t.Fatalf("ino mismatch: st=%d sx=%d", st.Ino, sx.Ino)
			}
			if runtime.GOARCH == "386" || runtime.GOARCH == "arm" {
				got32 := reflect.ValueOf(st).FieldByName("X__st_ino").Uint()
				if got32 != uint64(uint32(st.Ino)) {
					t.Fatalf("32-bit Stat_t.X__st_ino = %d, want %d", got32, uint32(st.Ino))
				}
			}
			if statTrap != ^uintptr(0) && lstatTrap != ^uintptr(0) && fstatTrap != ^uintptr(0) {
				var st1, st2, st3 syscall.Stat_t
				pSym := mustCStr("/tmp/m32/sym")
				if _, _, e := syscall.Syscall(statTrap, uintptr(unsafe.Pointer(pSym)), uintptr(unsafe.Pointer(&st1)), 0); e != 0 || st1.Mode&syscall.S_IFMT != syscall.S_IFIFO {
					t.Fatalf("stat(sym) = (%v, %#o)", e, st1.Mode)
				}
				if _, _, e := syscall.Syscall(lstatTrap, uintptr(unsafe.Pointer(pSym)), uintptr(unsafe.Pointer(&st2)), 0); e != 0 || st2.Mode&syscall.S_IFMT != syscall.S_IFLNK {
					t.Fatalf("lstat(sym) = (%v, %#o)", e, st2.Mode)
				}
				if _, _, e := syscall.Syscall(fstatTrap, uintptr(fifoRW), uintptr(unsafe.Pointer(&st3)), 0); e != 0 || st3.Ino != st.Ino {
					t.Fatalf("fstat(fifo) = (%v, ino=%d), want ino=%d", e, st3.Ino, st.Ino)
				}
				runtime.KeepAlive(pSym)
			}
			if chown16Trap != ^uintptr(0) {
				pFifo := mustCStr("/tmp/m32/fifo")
				pSym := mustCStr("/tmp/m32/sym")
				if _, _, e := syscall.Syscall(chown16Trap, uintptr(unsafe.Pointer(pFifo)), 7777, 0xffff); e != 0 {
					t.Fatalf("chown16(fifo, 7777, -1) = %v", e)
				}
				if _, _, e := syscall.Syscall(lchown16Trap, uintptr(unsafe.Pointer(pSym)), 0xffff, 7777); e != 0 {
					t.Fatalf("lchown16(sym, -1, 7777) = %v", e)
				}
				if _, _, e := syscall.Syscall(fchown16Trap, uintptr(fifoRW), 0xffff, 0xffff); e != 0 {
					t.Fatalf("fchown16(fifo, -1, -1) = %v", e)
				}
				negOne := -1
				if _, _, e := syscall.Syscall(fchown16Trap, uintptr(negOne), 0xffff, 0xffff); e != syscall.EBADF {
					t.Fatalf("fchown16(-1) = %v, want EBADF", e)
				}
				if _, _, e := syscall.Syscall(chown16Trap, uintptr(unsafe.Pointer(pFifo)), 1234, 0xffff); e != syscall.EPERM {
					t.Fatalf("chown16(fifo, 1234) = %v, want EPERM", e)
				}
				runtime.KeepAlive(pFifo)
				runtime.KeepAlive(pSym)
			}
			if utimens64Trap != ^uintptr(0) {
				const farSec int64 = 1 << 40
				ts64 := [2][2]int64{{farSec, 777}, {farSec, 777}}
				if _, _, e := syscall.Syscall6(utimens64Trap, uintptr(dirFD), uintptr(unsafe.Pointer(mustCStr("fifo"))), uintptr(unsafe.Pointer(&ts64)), 0, 0, 0); e != 0 {
					t.Fatalf("utimensat64(fifo) = %v", e)
				}
				if err := rawStatxCall(dirFD, mustCStr("fifo"), 0, atStatxBasicAndMnt, &sx); err != nil || sx.Mtime.Sec != farSec || sx.Mtime.Nsec != 777 {
					t.Fatalf("after utimensat64, statx mtime = (%d, %d, %v), want (%d, 777)", sx.Mtime.Sec, sx.Mtime.Nsec, err, farSec)
				}
				long64Path := append(bytes.Repeat([]byte("z"), 4096), 0)
				omit64 := [2][2]int64{{0, atUtimeOmit}, {0, atUtimeOmit}}
				if _, _, e := syscall.Syscall6(utimens64Trap, uintptr(dirFD), uintptr(unsafe.Pointer(&long64Path[0])), uintptr(unsafe.Pointer(&omit64)), 0, 0, 0); e != 0 {
					t.Fatalf("utimensat64(longPath, [OMIT, OMIT]) = %v, want 0", e)
				}
				if _, _, e := syscall.Syscall6(utimens64Trap, uintptr(dirFD), uintptr(unsafe.Pointer(&long64Path[0])), uintptr(unsafe.Pointer(&ts64)), 0, 0, 0); e != syscall.ENAMETOOLONG {
					t.Fatalf("utimensat64(longPath, ts64) = %v, want ENAMETOOLONG", e)
				}
				runtime.KeepAlive(long64Path)
			}
			if _, err := rawReadlinkatCall(dirFD, mustCStr("sym"), 0, ^uintptr(0)); err != syscall.EINVAL {
				t.Fatalf("readlinkat(sz=-1) = %v, want EINVAL", err)
			}
			if runtime.GOARCH == "386" || runtime.GOARCH == "arm" {
				pFifo := mustCStr("/tmp/m32/fifo")
				for _, oldStatTrap := range []uintptr{18, 28, 84, 106, 107, 108} {
					trap := oldStatTrap
					assertRawFencePanic(t, fmt.Sprintf("32bit-oldstat(%d)", trap), func() {
						_, _, _ = syscall.Syscall(trap, uintptr(unsafe.Pointer(pFifo)), uintptr(unsafe.Pointer(&st)), 0)
					})
				}
				runtime.KeepAlive(pFifo)
			}
		})
	})
}
