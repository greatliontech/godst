// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package conformance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

const (
	confATFdCwd            = -100
	confATSymlinkNoFollow  = 0x100
	confATEaccess          = 0x200
	confATRemoveDir        = 0x200
	confATSymlinkFollow    = 0x400
	confATNoAutomount      = 0x800
	confATEmptyPath        = 0x1000
	confATStatxSyncType    = 0x6000
	confStatxBasicAndMnt   = 0x17ff
	confStatxReservedMask  = 0x80000000
	confStatxAttrMountRoot = 0x2000
	confRenameNoreplace    = 0x1
	confRenameExchange     = 0x2
	confSysFaccessat2      = 439
	confSysFchmodat2       = 452
	confUtimeNow           = (1 << 30) - 1
	confUtimeOmit          = (1 << 30) - 2
)

type confStatxTimestamp struct {
	Sec      int64
	Nsec     uint32
	Reserved int32
}

type confStatx struct {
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
	Atime          confStatxTimestamp
	Btime          confStatxTimestamp
	Ctime          confStatxTimestamp
	Mtime          confStatxTimestamp
	RdevMajor      uint32
	RdevMinor      uint32
	DevMajor       uint32
	DevMinor       uint32
	MntID          uint64
	SpareTail      [13]uint64
}

var _ [256]byte = [unsafe.Sizeof(confStatx{})]byte{}

func confTrapStatFamily() (fstatat, stat, lstat, fstat, statx uintptr) {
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

func confTrapMiscFamily() (access, chmod, utimensat64 uintptr) {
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

func confTrapChownFamily() (chown, lchown, fchown, chown16, lchown16, fchown16 uintptr) {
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

func confTrapNamespaceFamily() (link, symlink, readlink, renameat2, renameat, rename, unlink, rmdir, mkdir uintptr) {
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

func confErrnoErr(e syscall.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

func confTSVal[T ~int32 | ~int64](_ T, v int64) T {
	return T(v)
}

func confMakeTimespec(sec, nsec int64) (ts syscall.Timespec) {
	ts.Sec = confTSVal(ts.Sec, sec)
	ts.Nsec = confTSVal(ts.Nsec, nsec)
	return ts
}

func confRawFstatat(dirfd int, pathp *byte, st *syscall.Stat_t, flags int) error {
	trap, _, _, _, _ := confTrapStatFamily()
	_, _, e := syscall.Syscall6(trap, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(unsafe.Pointer(st)), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	runtime.KeepAlive(st)
	return confErrnoErr(e)
}

func confRawStatx(dirfd int, pathp *byte, flags int, mask uint32, sx *confStatx) error {
	_, _, _, _, trap := confTrapStatFamily()
	_, _, e := syscall.Syscall6(trap, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(flags), uintptr(mask), uintptr(unsafe.Pointer(sx)), 0)
	runtime.KeepAlive(pathp)
	runtime.KeepAlive(sx)
	return confErrnoErr(e)
}

func confRawFaccessat2(dirfd int, pathp *byte, mode uint32, flags int) error {
	_, _, e := syscall.Syscall6(confSysFaccessat2, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(mode), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	return confErrnoErr(e)
}

func confRawFchmodat2(dirfd int, pathp *byte, mode uint32, flags int) error {
	_, _, e := syscall.Syscall6(confSysFchmodat2, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(mode), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	return confErrnoErr(e)
}

func confRawUtimensat(dirfd int, pathp *byte, ts *[2]syscall.Timespec, flags int) error {
	_, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(unsafe.Pointer(ts)), uintptr(flags), 0, 0)
	runtime.KeepAlive(pathp)
	runtime.KeepAlive(ts)
	return confErrnoErr(e)
}

func confRawFchownat(dirfd int, pathp *byte, uid, gid, flags int) error {
	_, _, e := syscall.Syscall6(syscall.SYS_FCHOWNAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(uid), uintptr(gid), uintptr(flags), 0)
	runtime.KeepAlive(pathp)
	return confErrnoErr(e)
}

func confRawLinkat(olddirfd int, oldp *byte, newdirfd int, newp *byte, flags int) error {
	_, _, e := syscall.Syscall6(syscall.SYS_LINKAT, uintptr(olddirfd), uintptr(unsafe.Pointer(oldp)), uintptr(newdirfd), uintptr(unsafe.Pointer(newp)), uintptr(flags), 0)
	runtime.KeepAlive(oldp)
	runtime.KeepAlive(newp)
	return confErrnoErr(e)
}

func confRawSymlinkat(oldp *byte, newdirfd int, newp *byte) error {
	_, _, e := syscall.Syscall(syscall.SYS_SYMLINKAT, uintptr(unsafe.Pointer(oldp)), uintptr(newdirfd), uintptr(unsafe.Pointer(newp)))
	runtime.KeepAlive(oldp)
	runtime.KeepAlive(newp)
	return confErrnoErr(e)
}

func confRawReadlinkat(dirfd int, pathp *byte, bufAddr, sz uintptr) (int, error) {
	r1, _, e := syscall.Syscall6(syscall.SYS_READLINKAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), bufAddr, sz, 0, 0)
	runtime.KeepAlive(pathp)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawRenameat2(olddirfd int, oldp *byte, newdirfd int, newp *byte, flags uint32) error {
	_, _, _, trap, _, _, _, _, _ := confTrapNamespaceFamily()
	_, _, e := syscall.Syscall6(trap, uintptr(olddirfd), uintptr(unsafe.Pointer(oldp)), uintptr(newdirfd), uintptr(unsafe.Pointer(newp)), uintptr(flags), 0)
	runtime.KeepAlive(oldp)
	runtime.KeepAlive(newp)
	return confErrnoErr(e)
}

func confRawUnlinkat(dirfd int, pathp *byte, flags int) error {
	_, _, e := syscall.Syscall(syscall.SYS_UNLINKAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(flags))
	runtime.KeepAlive(pathp)
	return confErrnoErr(e)
}

func confRawMkdirat(dirfd int, pathp *byte, mode uint32) error {
	_, _, e := syscall.Syscall(syscall.SYS_MKDIRAT, uintptr(dirfd), uintptr(unsafe.Pointer(pathp)), uintptr(mode))
	runtime.KeepAlive(pathp)
	return confErrnoErr(e)
}

var confHostHasFchmodat2 = func() bool {
	err := confRawFchmodat2(confATFdCwd, confRawCStr(""), 0o600, 0)
	return !errors.Is(err, syscall.ENOSYS)
}()

var confHostHasLinkatEmptyPath = func() bool {
	dir, err := os.MkdirTemp("", "dst-conf-linkat-*")
	if err != nil {
		return false
	}
	defer os.RemoveAll(dir)
	src := dir + "/a"
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		return false
	}
	f, err := os.Open(src)
	if err != nil {
		return false
	}
	defer f.Close()
	lerr := confRawLinkat(int(f.Fd()), confRawCStr(""), confATFdCwd, confRawCStr(dir+"/b"), confATEmptyPath)
	return lerr == nil
}()

func confClosedFD(baseDir string) int {
	f, err := os.Open(baseDir)
	if err != nil {
		panic(err)
	}
	fd := int(f.Fd())
	_ = f.Close()
	return fd
}

func confAtStatAndStatxPart(baseDir string, add func(string, string)) {
	_, statTrap, lstatTrap, fstatTrap, _ := confTrapStatFamily()
	regPath := baseDir + "/reg"
	symPath := baseDir + "/sym"
	fifoPath := baseDir + "/fifo"
	_ = os.WriteFile(regPath, []byte("hello-statx"), 0o640)
	_ = os.Chmod(regPath, 0o640)
	fixedT := time.Unix(1700001234, 567890123)
	_ = os.Chtimes(regPath, fixedT, fixedT)
	_ = os.Symlink("reg", symPath)
	_ = syscall.Mknod(fifoPath, syscall.S_IFIFO|0o600, 0)
	_ = os.Chmod(fifoPath, 0o600)

	closedFD := confClosedFD(baseDir)
	var st syscall.Stat_t
	var sx confStatx

	// Precedence across fstatat and statx: bad flags/mask > NULL path > "" without AT_EMPTY_PATH > bad dirfd > NULL buf.
	eBadFlF := confRawFstatat(closedFD, nil, nil, 0x200)
	eSyncBothF := confRawFstatat(confATFdCwd, confRawCStr(regPath), &st, confATStatxSyncType)
	eNullPathF := confRawFstatat(closedFD, nil, &st, 0)
	eEmptyNoFlagF := confRawFstatat(closedFD, confRawCStr(""), &st, 0)
	eBadDirF := confRawFstatat(closedFD, confRawCStr("reg"), &st, 0)
	eNullBufF := confRawFstatat(confATFdCwd, confRawCStr(regPath), nil, 0)
	eMissNullBufF := confRawFstatat(confATFdCwd, confRawCStr(baseDir+"/missing"), nil, 0)
	add("fstatat.prec", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s",
		errClass(eBadFlF), errClass(eSyncBothF), errClass(eNullPathF),
		errClass(eEmptyNoFlagF), errClass(eBadDirF), errClass(eNullBufF), errClass(eMissNullBufF)))

	eBadFlX := confRawStatx(closedFD, nil, 0x200, confStatxBasicAndMnt, nil)
	eSyncBothX := confRawStatx(closedFD, nil, confATStatxSyncType, confStatxBasicAndMnt, nil)
	eResMaskX := confRawStatx(closedFD, nil, 0, confStatxReservedMask, nil)
	eNullPathX := confRawStatx(closedFD, nil, 0, confStatxBasicAndMnt, &sx)
	eEmptyNoFlagX := confRawStatx(closedFD, confRawCStr(""), 0, confStatxBasicAndMnt, &sx)
	eBadDirX := confRawStatx(closedFD, confRawCStr("reg"), 0, confStatxBasicAndMnt, &sx)
	eNullBufX := confRawStatx(confATFdCwd, confRawCStr(regPath), 0, confStatxBasicAndMnt, nil)
	add("statx.prec", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s",
		errClass(eBadFlX), errClass(eSyncBothX), errClass(eResMaskX),
		errClass(eNullPathX), errClass(eEmptyNoFlagX), errClass(eBadDirX), errClass(eNullBufX)))

	// Legacy stat, lstat, and fstat traps where present on the architecture.
	if statTrap != ^uintptr(0) {
		pReg := confRawCStr(regPath)
		pSym := confRawCStr(symPath)
		var st1, st2 syscall.Stat_t
		_, _, e1 := syscall.Syscall(statTrap, uintptr(unsafe.Pointer(pSym)), uintptr(unsafe.Pointer(&st1)), 0)
		_, _, e2 := syscall.Syscall(lstatTrap, uintptr(unsafe.Pointer(pSym)), uintptr(unsafe.Pointer(&st2)), 0)
		runtime.KeepAlive(pReg)
		runtime.KeepAlive(pSym)
		add("stat.legacy", fmt.Sprintf("%s:%#o/%s:%#o",
			errClass(confErrnoErr(e1)), st1.Mode&syscall.S_IFMT,
			errClass(confErrnoErr(e2)), st2.Mode&syscall.S_IFMT))
	}
	regF, _ := os.Open(regPath)
	if fstatTrap != ^uintptr(0) {
		var fst syscall.Stat_t
		_, _, ef := syscall.Syscall(fstatTrap, regF.Fd(), uintptr(unsafe.Pointer(&fst)), 0)
		_, _, efNull := syscall.Syscall(fstatTrap, regF.Fd(), 0, 0)
		add("fstat.raw", fmt.Sprintf("%s:%d:%#o/%s",
			errClass(confErrnoErr(ef)), fst.Size, fst.Mode&0o7777, errClass(confErrnoErr(efNull))))
	}
	_ = regF.Close()

	// AT_EMPTY_PATH across AT_FDCWD, O_PATH regular/dir/symlink/FIFO, anon pipe, and /proc symlink.
	opReg, _ := os.OpenFile(regPath, confOPath, 0)
	opDir, _ := os.OpenFile(baseDir, confOPath|syscall.O_DIRECTORY, 0)
	opSym, _ := os.OpenFile(symPath, confOPath|syscall.O_NOFOLLOW, 0)
	opFifo, _ := os.OpenFile(fifoPath, confOPath, 0)
	opProc, _ := os.OpenFile("/proc/mounts", confOPath|syscall.O_NOFOLLOW, 0)
	pr, pw, _ := os.Pipe()

	var stCwd, stReg, stDir, stSym, stFifo, stPipe, stProc syscall.Stat_t
	eCwd := confRawFstatat(confATFdCwd, confRawCStr(""), &stCwd, confATEmptyPath)
	eReg := confRawFstatat(int(opReg.Fd()), confRawCStr(""), &stReg, confATEmptyPath)
	eDir := confRawFstatat(int(opDir.Fd()), confRawCStr(""), &stDir, confATEmptyPath)
	// Without AT_SYMLINK_NOFOLLOW, AT_EMPTY_PATH on O_PATH symlink still stats the symlink itself.
	eSym := confRawFstatat(int(opSym.Fd()), confRawCStr(""), &stSym, confATEmptyPath)
	eFifo := confRawFstatat(int(opFifo.Fd()), confRawCStr(""), &stFifo, confATEmptyPath)
	ePipe := confRawFstatat(int(pr.Fd()), confRawCStr(""), &stPipe, confATEmptyPath)
	eProc := confRawFstatat(int(opProc.Fd()), confRawCStr(""), &stProc, confATEmptyPath)
	add("fstatat.empty", fmt.Sprintf("%s:%#o/%s:%#o/%s:%#o/%s:%#o/%s:%#o/%s:%#o/%s:%#o",
		errClass(eCwd), stCwd.Mode&syscall.S_IFMT,
		errClass(eReg), stReg.Mode&0o7777,
		errClass(eDir), stDir.Mode&syscall.S_IFMT,
		errClass(eSym), stSym.Mode&syscall.S_IFMT,
		errClass(eFifo), stFifo.Mode&syscall.S_IFMT,
		errClass(ePipe), stPipe.Mode&syscall.S_IFMT,
		errClass(eProc), stProc.Mode&syscall.S_IFMT))

	var sxReg, sxSym, sxDevNull confStatx
	exReg := confRawStatx(int(opDir.Fd()), confRawCStr("reg"), 0, confStatxBasicAndMnt, &sxReg)
	exSym := confRawStatx(int(opSym.Fd()), confRawCStr(""), confATEmptyPath, confStatxBasicAndMnt, &sxSym)
	exNull := confRawStatx(confATFdCwd, confRawCStr("/dev/null"), 0, confStatxBasicAndMnt, &sxDevNull)
	add("statx.fields", fmt.Sprintf("%s:%v:%d:%#o:%d:%d:%v/%s:%#o:%v/%s:%d:%d",
		errClass(exReg), sxReg.Mask&confStatxBasicAndMnt == confStatxBasicAndMnt,
		sxReg.Nlink, sxReg.Mode, sxReg.Size, sxReg.Mtime.Sec, sxReg.MntID != 0 && sxReg.MntID == sxSym.MntID,
		errClass(exSym), sxSym.Mode&syscall.S_IFMT, sxSym.Blocks == 0,
		errClass(exNull), sxDevNull.RdevMajor, sxDevNull.RdevMinor))

	_ = opReg.Close()
	_ = opDir.Close()
	_ = opSym.Close()
	_ = opFifo.Close()
	_ = opProc.Close()
	_ = pr.Close()
	_ = pw.Close()
}

func confAtAccessChdirGetcwdPart(baseDir string, add func(string, string)) {
	accessTrap, _, _ := confTrapMiscFamily()
	closedFD := confClosedFD(baseDir)

	f400 := baseDir + "/a400"
	f600 := baseDir + "/a600"
	d100 := baseDir + "/d100"
	d000 := baseDir + "/d000"
	dang := baseDir + "/dangling"
	_ = os.WriteFile(f400, []byte("ro"), 0o400)
	_ = os.Chmod(f400, 0o400)
	_ = os.WriteFile(f600, []byte("rw"), 0o600)
	_ = os.Chmod(f600, 0o600)
	_ = os.Mkdir(d100, 0o700)
	_ = os.Chmod(d100, 0o100)
	_ = os.Mkdir(d000, 0o700)
	_ = os.Chmod(d000, 0o000)
	defer os.Chmod(d100, 0o700)
	defer os.Chmod(d000, 0o700)
	_ = os.Symlink("no_target", dang)

	eBadFlags := confRawFaccessat2(closedFD, nil, 0, 0x400)
	eBadMode := confRawFaccessat2(closedFD, nil, 0x8, 0)
	_, _, e3Arg := syscall.Syscall6(syscall.SYS_FACCESSAT, ^uintptr(99), uintptr(unsafe.Pointer(confRawCStr(f400))), 4, 0xdeadbeef, 0, 0)
	eDangFollow := confRawFaccessat2(confATFdCwd, confRawCStr(dang), 0, 0)
	eDangNoFollow := confRawFaccessat2(confATFdCwd, confRawCStr(dang), 0, confATSymlinkNoFollow)
	add("access.base", fmt.Sprintf("%s/%s/%s/%s/%s",
		errClass(eBadFlags), errClass(eBadMode), errClass(confErrnoErr(e3Arg)),
		errClass(eDangFollow), errClass(eDangNoFollow)))

	if accessTrap != ^uintptr(0) {
		p600 := confRawCStr(f600)
		_, _, ea := syscall.Syscall(accessTrap, uintptr(unsafe.Pointer(p600)), 6, 0)
		runtime.KeepAlive(p600)
		add("access.legacy", errClass(confErrnoErr(ea)))
	}
	if !hostIsRoot {
		op400, _ := os.OpenFile(f400, confOPath, 0)
		pr, pw, _ := os.Pipe()
		e400R := confRawFaccessat2(int(op400.Fd()), confRawCStr(""), 4, confATEmptyPath)
		e400W := confRawFaccessat2(int(op400.Fd()), confRawCStr(""), 2, confATEmptyPath)
		e400X := confRawFaccessat2(int(op400.Fd()), confRawCStr(""), 1, confATEmptyPath)
		ePipeRW := confRawFaccessat2(int(pr.Fd()), confRawCStr(""), 6, confATEmptyPath)
		ePipeX := confRawFaccessat2(int(pr.Fd()), confRawCStr(""), 1, confATEmptyPath)
		_ = op400.Close()
		_ = pr.Close()
		_ = pw.Close()
		add("access.dac", fmt.Sprintf("%s/%s/%s/%s/%s",
			errClass(e400R), errClass(e400W), errClass(e400X), errClass(ePipeRW), errClass(ePipeX)))
	}

	// CHDIR, FCHDIR, and GETCWD (preserving caller working directory via open FD).
	origDirF, err := os.OpenFile(".", confOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		add("cwd.orig", errClass(err))
		return
	}
	defer func() {
		_, _, _ = syscall.Syscall(syscall.SYS_FCHDIR, origDirF.Fd(), 0, 0)
		_ = origDirF.Close()
	}()

	sub := baseDir + "/cwd_sub"
	_ = os.Mkdir(sub, 0o755)
	subSym := baseDir + "/cwd_sym"
	_ = os.Symlink("cwd_sub", subSym)
	opSub, _ := os.OpenFile(sub, confOPath|syscall.O_DIRECTORY, 0)
	opSymDir, _ := os.OpenFile(subSym, confOPath|syscall.O_NOFOLLOW, 0)
	opReg, _ := os.OpenFile(f600, confOPath, 0)

	pSub := confRawCStr(sub)
	_, _, eChdir := syscall.Syscall(syscall.SYS_CHDIR, uintptr(unsafe.Pointer(pSub)), 0, 0)
	runtime.KeepAlive(pSub)

	var cwdBuf [4096]byte
	r1OK, _, eGwdOK := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&cwdBuf[0])), uintptr(len(cwdBuf)), 0)
	gotCwd := ""
	nulTerminated := false
	if eGwdOK == 0 && r1OK > 0 {
		gotCwd = string(cwdBuf[:r1OK-1])
		nulTerminated = cwdBuf[r1OK-1] == 0
	}
	_, _, eRangeShort := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&cwdBuf[0])), uintptr(len(sub)), 0)
	_, _, eRangeNull0 := syscall.Syscall(syscall.SYS_GETCWD, 0, 0, 0)
	_, _, eRangeNull1 := syscall.Syscall(syscall.SYS_GETCWD, 0, 1, 0)
	_, _, eFaultNull := syscall.Syscall(syscall.SYS_GETCWD, 0, 4096, 0)
	add("getcwd.order", fmt.Sprintf("%s:%v:%v/%s/%s/%s/%s",
		errClass(confErrnoErr(eChdir)), gotCwd == sub, nulTerminated,
		errClass(confErrnoErr(eRangeShort)), errClass(confErrnoErr(eRangeNull0)),
		errClass(confErrnoErr(eRangeNull1)), errClass(confErrnoErr(eFaultNull))))

	// Unlinking current working directory makes GETCWD return ENOENT (even ahead of size=0 ERANGE) while FCHDIR on unlinked 0755 O_PATH dir succeeds.
	_ = os.Remove(sub)
	_, _, eGwdUnlinked := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&cwdBuf[0])), uintptr(len(cwdBuf)), 0)
	_, _, eGwdUnlinkedZero := syscall.Syscall(syscall.SYS_GETCWD, 0, 0, 0)
	_, _, eFchdirUnlinked := syscall.Syscall(syscall.SYS_FCHDIR, opSub.Fd(), 0, 0)
	_, _, eFchdirSym := syscall.Syscall(syscall.SYS_FCHDIR, opSymDir.Fd(), 0, 0)
	_, _, eFchdirReg := syscall.Syscall(syscall.SYS_FCHDIR, opReg.Fd(), 0, 0)
	add("fchdir.cases", fmt.Sprintf("%s/%s/%s/%s/%s",
		errClass(confErrnoErr(eGwdUnlinked)), errClass(confErrnoErr(eGwdUnlinkedZero)),
		errClass(confErrnoErr(eFchdirUnlinked)), errClass(confErrnoErr(eFchdirSym)),
		errClass(confErrnoErr(eFchdirReg))))

	if !hostIsRoot {
		opD100, _ := os.OpenFile(d100, confOPath|syscall.O_DIRECTORY, 0)
		opD000, _ := os.OpenFile(d000, confOPath|syscall.O_DIRECTORY, 0)
		_, _, e100 := syscall.Syscall(syscall.SYS_FCHDIR, opD100.Fd(), 0, 0)
		_, _, e000 := syscall.Syscall(syscall.SYS_FCHDIR, opD000.Fd(), 0, 0)
		_ = opD100.Close()
		_ = opD000.Close()
		add("fchdir.dac", errClass(confErrnoErr(e100))+"/"+errClass(confErrnoErr(e000)))
	}
	_ = opSub.Close()
	_ = opSymDir.Close()
	_ = opReg.Close()
}

func confAtChmodChownUtimensPart(baseDir string, add func(string, string)) {
	_, chmodTrap, utimens64Trap := confTrapMiscFamily()
	chownTrap, lchownTrap, fchownTrap, chown16Trap, lchown16Trap, fchown16Trap := confTrapChownFamily()
	closedFD := confClosedFD(baseDir)

	reg := baseDir + "/cm_reg"
	sym := baseDir + "/cm_sym"
	dang := baseDir + "/cm_dang"
	_ = os.WriteFile(reg, []byte("cm"), 0o600)
	_ = os.Symlink("cm_reg", sym)
	_ = os.Symlink("missing_target", dang)

	opReg, _ := os.OpenFile(reg, confOPath, 0)
	opSym, _ := os.OpenFile(sym, confOPath|syscall.O_NOFOLLOW, 0)
	rwReg, _ := os.OpenFile(reg, os.O_RDWR, 0)
	pr, pw, _ := os.Pipe()

	// FCHMOD rejects O_PATH with EBADF and succeeds on regular and pipe FDs.
	_, _, eFchmodOP := syscall.Syscall(syscall.SYS_FCHMOD, opReg.Fd(), 0o644, 0)
	_, _, eFchmodRW := syscall.Syscall(syscall.SYS_FCHMOD, rwReg.Fd(), 0o640, 0)
	_, _, eFchmodPipe := syscall.Syscall(syscall.SYS_FCHMOD, pr.Fd(), 0o600, 0)
	_, _, eFchmodat3 := syscall.Syscall6(syscall.SYS_FCHMODAT, ^uintptr(99), uintptr(unsafe.Pointer(confRawCStr(reg))), 0o644, 0xdeadbeef, 0, 0)
	if chmodTrap != ^uintptr(0) {
		p := confRawCStr(reg)
		_, _, _ = syscall.Syscall(chmodTrap, uintptr(unsafe.Pointer(p)), 0o644, 0)
		runtime.KeepAlive(p)
	}
	fiReg, _ := os.Stat(reg)
	add("chmod.base", fmt.Sprintf("%s/%s/%s/%s:%#o",
		errClass(confErrnoErr(eFchmodOP)), errClass(confErrnoErr(eFchmodRW)),
		errClass(confErrnoErr(eFchmodPipe)), errClass(confErrnoErr(eFchmodat3)), fiReg.Mode().Perm()))

	if confHostHasFchmodat2 {
		eBadFl := confRawFchmodat2(closedFD, nil, 0o600, 0x200)
		eNoFollowReg := confRawFchmodat2(confATFdCwd, confRawCStr(reg), 0o600, confATSymlinkNoFollow)
		eNoFollowSym := confRawFchmodat2(confATFdCwd, confRawCStr(sym), 0o600, confATSymlinkNoFollow)
		eEmptyOPReg := confRawFchmodat2(int(opReg.Fd()), confRawCStr(""), 0o640, confATEmptyPath)
		eEmptyOPSym := confRawFchmodat2(int(opSym.Fd()), confRawCStr(""), 0o640, confATEmptyPath)
		fiAfter, _ := os.Stat(reg)
		add("fchmodat2", fmt.Sprintf("%s/%s/%s/%s:%#o/%s",
			errClass(eBadFl), errClass(eNoFollowReg), errClass(eNoFollowSym),
			errClass(eEmptyOPReg), fiAfter.Mode().Perm(), errClass(eEmptyOPSym)))
		if !hostIsRoot {
			eProc := confRawFchmodat2(confATFdCwd, confRawCStr("/proc/self/stat"), 0o644, 0)
			add("fchmodat2.proc", errClass(eProc))
		}
	}

	// UTIMENSAT: [OMIT, OMIT] immediate 0, futimens (fd, NULL), path precedence, and O_PATH symlink AT_EMPTY_PATH.
	omitBoth := [2]syscall.Timespec{{Sec: 0, Nsec: confUtimeOmit}, {Sec: 0, Nsec: confUtimeOmit}}
	eOmitMiss := confRawUtimensat(closedFD, confRawCStr("no_such"), &omitBoth, 0x7777)
	eOmitNull := confRawUtimensat(confATFdCwd, nil, &omitBoth, 0x7777)

	badTS := [2]syscall.Timespec{{Sec: 10, Nsec: 1_000_000_000}, {Sec: 10, Nsec: 0}}
	goodTS := [2]syscall.Timespec{{Sec: 1700002000, Nsec: 123456789}, {Sec: 1700003000, Nsec: 987654321}}
	keepTS := [2]syscall.Timespec{{Sec: 0, Nsec: confUtimeNow}, {Sec: 99, Nsec: confUtimeOmit}}
	symTS := [2]syscall.Timespec{{Sec: 1700004000, Nsec: 0}, {Sec: 1700005000, Nsec: 0}}

	eFutBadFlags := confRawUtimensat(int(opReg.Fd()), nil, &badTS, confATSymlinkNoFollow)
	eFutOPath := confRawUtimensat(int(opReg.Fd()), nil, &badTS, 0)
	eFutBadNsec := confRawUtimensat(int(rwReg.Fd()), nil, &badTS, 0)
	eFutGood := confRawUtimensat(int(rwReg.Fd()), nil, &goodTS, 0)
	eFutKeep := confRawUtimensat(int(rwReg.Fd()), nil, &keepTS, 0)
	eFutPipe := confRawUtimensat(int(pr.Fd()), nil, &goodTS, 0)

	ePathCwdNull := confRawUtimensat(confATFdCwd, nil, &goodTS, 0)
	ePathBadFlNull := confRawUtimensat(confATFdCwd, nil, &goodTS, 0x200)
	ePathMissBadNsec := confRawUtimensat(confATFdCwd, confRawCStr(baseDir+"/missing"), &badTS, 0)
	ePathHitBadNsec := confRawUtimensat(confATFdCwd, confRawCStr(reg), &badTS, 0)
	ePathOPSym := confRawUtimensat(int(opSym.Fd()), confRawCStr(""), &symTS, confATEmptyPath)

	fiRegT, _ := os.Lstat(reg)
	fiSymT, _ := os.Lstat(sym)
	add("utimensat", fmt.Sprintf("omit:%s/%s,fut:%s/%s/%s/%s/%s/%s,path:%s/%s/%s/%s/%s,t:%d:%d/%d",
		errClass(eOmitMiss), errClass(eOmitNull),
		errClass(eFutBadFlags), errClass(eFutOPath), errClass(eFutBadNsec),
		errClass(eFutGood), errClass(eFutKeep), errClass(eFutPipe),
		errClass(ePathCwdNull), errClass(ePathBadFlNull), errClass(ePathMissBadNsec),
		errClass(ePathHitBadNsec), errClass(ePathOPSym),
		fiRegT.ModTime().Unix(), fiRegT.ModTime().Nanosecond(), fiSymT.ModTime().Unix()))

	if utimens64Trap != ^uintptr(0) {
		ts64 := [2][2]int64{{1700006000, 0}, {1700007000, 250}}
		_, _, e64 := syscall.Syscall6(utimens64Trap, uintptr(opSym.Fd()), uintptr(unsafe.Pointer(confRawCStr(""))), uintptr(unsafe.Pointer(&ts64)), confATEmptyPath, 0, 0)
		fiSym64, _ := os.Lstat(sym)
		add("utimensat64", fmt.Sprintf("%s:%d:%d", errClass(confErrnoErr(e64)), fiSym64.ModTime().Unix(), fiSym64.ModTime().Nanosecond()))
	}

	// FCHOWNAT and *CHOWN* including setuid/setgid clearing via O_PATH + AT_EMPTY_PATH.
	_ = os.Chmod(reg, os.ModeSetuid|os.ModeSetgid|0o755)
	eChBadFl := confRawFchownat(closedFD, nil, -1, -1, 0x200)
	eChOPSetid := confRawFchownat(int(opReg.Fd()), confRawCStr(""), -1, -1, confATEmptyPath)
	fiDrop1, _ := os.Stat(reg)
	_ = os.Chmod(reg, os.ModeSetgid|0o744)
	eChKeepSgid := confRawFchownat(int(opReg.Fd()), confRawCStr(""), -1, -1, confATEmptyPath)
	fiKeepSgid, _ := os.Stat(reg)
	eChDangNoFollow := confRawFchownat(confATFdCwd, confRawCStr(dang), -1, -1, confATSymlinkNoFollow)
	_, _, eFchownOP := syscall.Syscall(fchownTrap, opReg.Fd(), ^uintptr(0), ^uintptr(0))
	_, _, eFchownRW := syscall.Syscall(fchownTrap, rwReg.Fd(), ^uintptr(0), ^uintptr(0))
	add("chown.base", fmt.Sprintf("%s/%s:%#o/%s:%#o/%s/%s/%s",
		errClass(eChBadFl), errClass(eChOPSetid), fiDrop1.Mode()&(os.ModeSetuid|os.ModeSetgid|0o777),
		errClass(eChKeepSgid), fiKeepSgid.Mode()&(os.ModeSetuid|os.ModeSetgid|0o777),
		errClass(eChDangNoFollow), errClass(confErrnoErr(eFchownOP)), errClass(confErrnoErr(eFchownRW))))

	if chownTrap != ^uintptr(0) {
		pReg := confRawCStr(reg)
		pDang := confRawCStr(dang)
		_, _, ec := syscall.Syscall(chownTrap, uintptr(unsafe.Pointer(pReg)), ^uintptr(0), ^uintptr(0))
		_, _, el := syscall.Syscall(lchownTrap, uintptr(unsafe.Pointer(pDang)), ^uintptr(0), ^uintptr(0))
		runtime.KeepAlive(pReg)
		runtime.KeepAlive(pDang)
		add("chown.legacy", errClass(confErrnoErr(ec))+"/"+errClass(confErrnoErr(el)))
	}
	if chown16Trap != ^uintptr(0) {
		pReg := confRawCStr(reg)
		pDang := confRawCStr(dang)
		_, _, ec16 := syscall.Syscall(chown16Trap, uintptr(unsafe.Pointer(pReg)), 0xffff, 0xffff)
		_, _, el16 := syscall.Syscall(lchown16Trap, uintptr(unsafe.Pointer(pDang)), 0xffff, 0xffff)
		_, _, ef16 := syscall.Syscall(fchown16Trap, rwReg.Fd(), 0xffff, 0xffff)
		runtime.KeepAlive(pReg)
		runtime.KeepAlive(pDang)
		add("chown.uid16", fmt.Sprintf("%s/%s/%s",
			errClass(confErrnoErr(ec16)), errClass(confErrnoErr(el16)), errClass(confErrnoErr(ef16))))
	}
	if !hostIsRoot {
		eForeign := confRawFchownat(confATFdCwd, confRawCStr(reg), 65432, -1, 0)
		add("chown.eperm", errClass(eForeign))
	}

	_ = opReg.Close()
	_ = opSym.Close()
	_ = rwReg.Close()
	_ = pr.Close()
	_ = pw.Close()
}

func confAtLinkSymlinkReadlinkPart(baseDir string, add func(string, string)) {
	linkTrap, symlinkTrap, readlinkTrap, _, _, _, _, _, _ := confTrapNamespaceFamily()
	closedFD := confClosedFD(baseDir)

	dA := baseDir + "/la"
	dB := baseDir + "/lb"
	_ = os.Mkdir(dA, 0o755)
	_ = os.Mkdir(dB, 0o755)
	opA, _ := os.OpenFile(dA, confOPath|syscall.O_DIRECTORY, 0)
	opB, _ := os.OpenFile(dB, confOPath|syscall.O_DIRECTORY, 0)
	defer opA.Close()
	defer opB.Close()

	// SYMLINKAT: oldpath "" and >=4096 checked ahead of newdirfd EBADF.
	longTarget := bytes.Repeat([]byte("x"), 4096)
	longTarget = append(longTarget, 0)
	eSymEmptyOld := confRawSymlinkat(confRawCStr(""), closedFD, confRawCStr("x"))
	eSymLongOld := confRawSymlinkat(&longTarget[0], closedFD, confRawCStr("x"))
	eSymBadFD := confRawSymlinkat(confRawCStr("target_rel"), closedFD, confRawCStr("x"))
	eSymOK := confRawSymlinkat(confRawCStr("src_file"), int(opA.Fd()), confRawCStr("sym1"))
	eSymDup := confRawSymlinkat(confRawCStr("other"), int(opA.Fd()), confRawCStr("sym1"))
	if symlinkTrap != ^uintptr(0) {
		pOld := confRawCStr("legacy_tgt")
		pNew := confRawCStr(dA + "/sym_leg")
		_, _, es := syscall.Syscall(symlinkTrap, uintptr(unsafe.Pointer(pOld)), uintptr(unsafe.Pointer(pNew)), 0)
		runtime.KeepAlive(pOld)
		runtime.KeepAlive(pNew)
		add("symlink.legacy", errClass(confErrnoErr(es)))
	}
	add("symlinkat", fmt.Sprintf("%s/%s/%s/%s/%s",
		errClass(eSymEmptyOld), errClass(eSymLongOld), errClass(eSymBadFD), errClass(eSymOK), errClass(eSymDup)))

	// LINKAT: virtual dirfds, AT_SYMLINK_FOLLOW, /proc/self/fd/<fd> relink, and AT_EMPTY_PATH.
	_ = os.WriteFile(dA+"/src_file", []byte("linkdata"), 0o600)
	eLkBadFl := confRawLinkat(closedFD, nil, closedFD, nil, 0x100)
	eLkNoFollowSym := confRawLinkat(int(opA.Fd()), confRawCStr("sym1"), int(opB.Fd()), confRawCStr("sym_copy"), 0)
	eLkFollowSym := confRawLinkat(int(opA.Fd()), confRawCStr("sym1"), int(opB.Fd()), confRawCStr("reg_copy"), confATSymlinkFollow)
	eLkExistSlash := confRawLinkat(int(opA.Fd()), confRawCStr("src_file"), int(opB.Fd()), confRawCStr("reg_copy/"), 0)
	eLkDirPerm := confRawLinkat(confATFdCwd, confRawCStr(dA), int(opB.Fd()), confRawCStr("dir_hard"), 0)
	fiSymCopy, _ := os.Lstat(dB + "/sym_copy")
	fiRegCopy, _ := os.Lstat(dB + "/reg_copy")

	// Open unlinked file, confirm direct linkat via /proc/self/fd/<fd> without AT_SYMLINK_FOLLOW fails EXDEV,
	// and with AT_SYMLINK_FOLLOW resurrects a new directory entry to the unlinked inode (when nlink > 0 vs nlink == 0!).
	// Note: Linux vfs_link rejects nlink == 0 unless O_TMPFILE, so test live open file via /proc/self/fd/<fd> first,
	// and also test nlink == 0 -> ENOENT!
	liveF, _ := os.Open(dA + "/src_file")
	pfdPath := fmt.Sprintf("/proc/self/fd/%d", liveF.Fd())
	eLkProcNoFollow := confRawLinkat(confATFdCwd, confRawCStr(pfdPath), int(opB.Fd()), confRawCStr("from_proc_nf"), 0)
	eLkProcFollow := confRawLinkat(confATFdCwd, confRawCStr(pfdPath), int(opB.Fd()), confRawCStr("from_proc_f"), confATSymlinkFollow)
	_ = liveF.Close()

	unlPath := dA + "/unlinked_only"
	_ = os.WriteFile(unlPath, []byte("gone"), 0o600)
	unlF, _ := os.Open(unlPath)
	_ = os.Remove(unlPath)
	unlPFD := fmt.Sprintf("/proc/self/fd/%d", unlF.Fd())
	eLkUnlProc := confRawLinkat(confATFdCwd, confRawCStr(unlPFD), int(opB.Fd()), confRawCStr("resurrect"), confATSymlinkFollow)
	_ = unlF.Close()

	add("linkat", fmt.Sprintf("%s/%s:%#o/%s:%#o/%s/%s/%s/%s/%s",
		errClass(eLkBadFl),
		errClass(eLkNoFollowSym), fiSymCopy.Mode()&os.ModeSymlink,
		errClass(eLkFollowSym), fiRegCopy.Mode()&os.ModeSymlink,
		errClass(eLkExistSlash), errClass(eLkDirPerm),
		errClass(eLkProcNoFollow), errClass(eLkProcFollow), errClass(eLkUnlProc)))

	if linkTrap != ^uintptr(0) {
		pOld := confRawCStr(dA + "/src_file")
		pNew := confRawCStr(dB + "/leg_hard")
		_, _, el := syscall.Syscall(linkTrap, uintptr(unsafe.Pointer(pOld)), uintptr(unsafe.Pointer(pNew)), 0)
		runtime.KeepAlive(pOld)
		runtime.KeepAlive(pNew)
		add("link.legacy", errClass(confErrnoErr(el)))
	}
	if confHostHasLinkatEmptyPath {
		opSym, _ := os.OpenFile(dA+"/sym1", confOPath|syscall.O_NOFOLLOW, 0)
		opReg, _ := os.OpenFile(dA+"/src_file", confOPath, 0)
		eEmptySym := confRawLinkat(int(opSym.Fd()), confRawCStr(""), int(opB.Fd()), confRawCStr("emp_sym"), confATEmptyPath|confATSymlinkFollow)
		eEmptyReg := confRawLinkat(int(opReg.Fd()), confRawCStr(""), int(opB.Fd()), confRawCStr("emp_reg"), confATEmptyPath)
		fiEmpSym, _ := os.Lstat(dB + "/emp_sym")
		fiEmpReg, _ := os.Lstat(dB + "/emp_reg")
		_ = opSym.Close()
		_ = opReg.Close()
		add("linkat.empty", fmt.Sprintf("%s:%v/%s:%v",
			errClass(eEmptySym), fiEmpSym.Mode()&os.ModeSymlink != 0,
			errClass(eEmptyReg), fiEmpReg.Mode().IsRegular()))
	}

	// READLINKAT: signed bufsiz <= 0 -> EINVAL, empty path on O_PATH symlink vs non-symlink ENOENT,
	// non-empty path on non-symlink EINVAL ahead of NULL buf EFAULT, and truncation without NUL.
	opSym, _ := os.OpenFile(dA+"/sym1", confOPath|syscall.O_NOFOLLOW, 0)
	opReg, _ := os.OpenFile(dA+"/src_file", confOPath, 0)
	opProcMounts, _ := os.OpenFile("/proc/mounts", confOPath|syscall.O_NOFOLLOW, 0)
	tmpF, _ := os.Open(dA + "/src_file")
	opProcFD, _ := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", tmpF.Fd()), confOPath|syscall.O_NOFOLLOW, 0)

	var rlBuf [4096]byte
	_, eRLZero := confRawReadlinkat(closedFD, nil, 0, 0)
	_, eRLNeg := confRawReadlinkat(closedFD, nil, 0, ^uintptr(0))
	nSymEmpty, eRLSymEmpty := confRawReadlinkat(int(opSym.Fd()), confRawCStr(""), uintptr(unsafe.Pointer(&rlBuf[0])), uintptr(len(rlBuf)))
	gotSymEmpty := string(rlBuf[:max(nSymEmpty, 0)])
	_, eRLRegEmpty := confRawReadlinkat(int(opReg.Fd()), confRawCStr(""), 0, 16)
	_, eRLCwdEmpty := confRawReadlinkat(confATFdCwd, confRawCStr(""), 0, 16)
	_, eRLRegNullBuf := confRawReadlinkat(int(opA.Fd()), confRawCStr("src_file"), 0, 16)
	_, eRLSymNullBuf := confRawReadlinkat(int(opA.Fd()), confRawCStr("sym1"), 0, 16)

	rlBuf[3] = 'Z'
	nTrunc, eRLTrunc := confRawReadlinkat(int(opA.Fd()), confRawCStr("sym1"), uintptr(unsafe.Pointer(&rlBuf[0])), 3)
	truncOK := nTrunc == 3 && string(rlBuf[:4]) == "srcZ"

	nPM, ePM := confRawReadlinkat(int(opProcMounts.Fd()), confRawCStr(""), uintptr(unsafe.Pointer(&rlBuf[0])), uintptr(len(rlBuf)))
	gotPM := string(rlBuf[:max(nPM, 0)])
	nPFDLive, ePFDLive := confRawReadlinkat(int(opProcFD.Fd()), confRawCStr(""), uintptr(unsafe.Pointer(&rlBuf[0])), uintptr(len(rlBuf)))
	gotPFDLive := string(rlBuf[:max(nPFDLive, 0)])
	_ = tmpF.Close()
	_, ePFDClosed := confRawReadlinkat(int(opProcFD.Fd()), confRawCStr(""), uintptr(unsafe.Pointer(&rlBuf[0])), uintptr(len(rlBuf)))

	add("readlinkat", fmt.Sprintf("%s/%s/%s:%s/%s/%s/%s/%s/%s:%v/%s:%s/%s:%v/%s",
		errClass(eRLZero), errClass(eRLNeg), errClass(eRLSymEmpty), gotSymEmpty,
		errClass(eRLRegEmpty), errClass(eRLCwdEmpty), errClass(eRLRegNullBuf), errClass(eRLSymNullBuf),
		errClass(eRLTrunc), truncOK, errClass(ePM), gotPM,
		errClass(ePFDLive), gotPFDLive == dA+"/src_file", errClass(ePFDClosed)))

	if readlinkTrap != ^uintptr(0) {
		pSym := confRawCStr(dA + "/sym1")
		nLeg, _, eLeg := syscall.Syscall(readlinkTrap, uintptr(unsafe.Pointer(pSym)), uintptr(unsafe.Pointer(&rlBuf[0])), uintptr(len(rlBuf)))
		runtime.KeepAlive(pSym)
		add("readlink.legacy", fmt.Sprintf("%s:%s", errClass(confErrnoErr(eLeg)), string(rlBuf[:nLeg])))
	}

	_ = opSym.Close()
	_ = opReg.Close()
	_ = opProcMounts.Close()
	_ = opProcFD.Close()
}

func confAtRenameUnlinkMkdirPart(baseDir string, add func(string, string)) {
	_, _, _, _, renameatTrap, renameTrap, unlinkTrap, rmdirTrap, mkdirTrap := confTrapNamespaceFamily()
	closedFD := confClosedFD(baseDir)

	opBase, _ := os.OpenFile(baseDir, confOPath|syscall.O_DIRECTORY, 0)
	defer opBase.Close()

	// MKDIRAT and MKDIR: trailing slash allowed, O_PATH dirfd, unlinked dirfd ENOENT, existing EEXIST.
	eMkSlash := confRawMkdirat(int(opBase.Fd()), confRawCStr("mk_d1/"), 0o755)
	eMkDup := confRawMkdirat(int(opBase.Fd()), confRawCStr("mk_d1"), 0o755)
	eMkBadFD := confRawMkdirat(closedFD, confRawCStr("mk_bad"), 0o755)
	opUnlDir, _ := os.OpenFile(baseDir+"/mk_d1", confOPath|syscall.O_DIRECTORY, 0)
	eRmD1 := confRawUnlinkat(int(opBase.Fd()), confRawCStr("mk_d1/"), confATRemoveDir)
	eMkOnUnl := confRawMkdirat(int(opUnlDir.Fd()), confRawCStr("child"), 0o755)
	_ = opUnlDir.Close()
	add("mkdirat", fmt.Sprintf("%s/%s/%s/%s/%s",
		errClass(eMkSlash), errClass(eMkDup), errClass(eMkBadFD), errClass(eRmD1), errClass(eMkOnUnl)))

	if mkdirTrap != ^uintptr(0) {
		p := confRawCStr(baseDir + "/mk_leg/")
		_, _, em := syscall.Syscall(mkdirTrap, uintptr(unsafe.Pointer(p)), 0o755, 0)
		runtime.KeepAlive(p)
		add("mkdir.legacy", errClass(confErrnoErr(em)))
	}

	// RENAMEAT2, RENAMEAT, RENAME across virtual O_PATH dirfds.
	_ = confRawMkdirat(int(opBase.Fd()), confRawCStr("rd1"), 0o755)
	_ = confRawMkdirat(int(opBase.Fd()), confRawCStr("rd2"), 0o755)
	opRD1, _ := os.OpenFile(baseDir+"/rd1", confOPath|syscall.O_DIRECTORY, 0)
	opRD2, _ := os.OpenFile(baseDir+"/rd2", confOPath|syscall.O_DIRECTORY, 0)
	_ = os.WriteFile(baseDir+"/rd1/f1", []byte("one"), 0o600)
	_ = os.WriteFile(baseDir+"/rd2/f2", []byte("two"), 0o600)

	eRenBadFl := confRawRenameat2(int(opRD1.Fd()), confRawCStr("f1"), int(opRD2.Fd()), confRawCStr("f2"), 0x80)
	eRenNoRep := confRawRenameat2(int(opRD1.Fd()), confRawCStr("f1"), int(opRD2.Fd()), confRawCStr("f2"), confRenameNoreplace)
	eRenMove := confRawRenameat2(int(opRD1.Fd()), confRawCStr("f1"), int(opRD2.Fd()), confRawCStr("f3"), confRenameNoreplace)
	eRenReplace := confRawRenameat2(int(opRD2.Fd()), confRawCStr("f3"), int(opRD2.Fd()), confRawCStr("f2"), 0)
	gotF2, _ := os.ReadFile(baseDir + "/rd2/f2")
	add("renameat2", fmt.Sprintf("%s/%s/%s/%s:%s",
		errClass(eRenBadFl), errClass(eRenNoRep), errClass(eRenMove), errClass(eRenReplace), string(gotF2)))

	if renameatTrap != ^uintptr(0) {
		pOld := confRawCStr("f2")
		pNew := confRawCStr("f4")
		_, _, er := syscall.Syscall6(renameatTrap, opRD2.Fd(), uintptr(unsafe.Pointer(pOld)), opRD1.Fd(), uintptr(unsafe.Pointer(pNew)), 0, 0)
		runtime.KeepAlive(pOld)
		runtime.KeepAlive(pNew)
		add("renameat.legacy", errClass(confErrnoErr(er)))
		_ = confRawRenameat2(int(opRD1.Fd()), confRawCStr("f4"), int(opRD2.Fd()), confRawCStr("f2"), 0)
	}
	if renameTrap != ^uintptr(0) {
		pOld := confRawCStr(baseDir + "/rd2/f2")
		pNew := confRawCStr(baseDir + "/rd1/f_ren")
		_, _, er := syscall.Syscall(renameTrap, uintptr(unsafe.Pointer(pOld)), uintptr(unsafe.Pointer(pNew)), 0)
		runtime.KeepAlive(pOld)
		runtime.KeepAlive(pNew)
		add("rename.legacy", errClass(confErrnoErr(er)))
	}
	_ = opRD1.Close()
	_ = opRD2.Close()

	// UNLINKAT, UNLINK, RMDIR: ".", "..", trailing slashes, and symlink-to-directory behavior.
	uDir := baseDir + "/udir"
	_ = os.Mkdir(uDir, 0o755)
	_ = os.Mkdir(uDir+"/sub", 0o755)
	_ = os.WriteFile(uDir+"/reg", []byte("r"), 0o600)
	_ = os.Symlink("sub", uDir+"/sym_dir")
	opU, _ := os.OpenFile(uDir, confOPath|syscall.O_DIRECTORY, 0)

	eBadFl := confRawUnlinkat(closedFD, nil, 0x100)
	eUnlDot := confRawUnlinkat(int(opU.Fd()), confRawCStr("."), 0)
	eRmdDot := confRawUnlinkat(int(opU.Fd()), confRawCStr("."), confATRemoveDir)
	eUnlDotDot := confRawUnlinkat(int(opU.Fd()), confRawCStr(".."), 0)
	eRmdDotDot := confRawUnlinkat(int(opU.Fd()), confRawCStr(".."), confATRemoveDir)
	eUnlSubSlash := confRawUnlinkat(int(opU.Fd()), confRawCStr("sub/"), 0)
	eUnlRegSlash := confRawUnlinkat(int(opU.Fd()), confRawCStr("reg/"), 0)
	eRmdRegSlash := confRawUnlinkat(int(opU.Fd()), confRawCStr("reg/"), confATRemoveDir)
	eUnlSymSlash := confRawUnlinkat(int(opU.Fd()), confRawCStr("sym_dir/"), 0)
	eRmdSymSlash := confRawUnlinkat(int(opU.Fd()), confRawCStr("sym_dir/"), confATRemoveDir)
	eRmdSym := confRawUnlinkat(int(opU.Fd()), confRawCStr("sym_dir"), confATRemoveDir)
	eUnlSym := confRawUnlinkat(int(opU.Fd()), confRawCStr("sym_dir"), 0)
	eRmdSub := confRawUnlinkat(int(opU.Fd()), confRawCStr("sub"), confATRemoveDir)
	add("unlinkat", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s",
		errClass(eBadFl), errClass(eUnlDot), errClass(eRmdDot), errClass(eUnlDotDot), errClass(eRmdDotDot),
		errClass(eUnlSubSlash), errClass(eUnlRegSlash), errClass(eRmdRegSlash),
		errClass(eUnlSymSlash), errClass(eRmdSymSlash), errClass(eRmdSym), errClass(eUnlSym), errClass(eRmdSub)))

	if unlinkTrap != ^uintptr(0) && rmdirTrap != ^uintptr(0) {
		_ = os.Mkdir(uDir+"/leg_d", 0o755)
		pReg := confRawCStr(uDir + "/reg")
		pDir := confRawCStr(uDir + "/leg_d")
		_, _, eu := syscall.Syscall(unlinkTrap, uintptr(unsafe.Pointer(pReg)), 0, 0)
		_, _, er := syscall.Syscall(rmdirTrap, uintptr(unsafe.Pointer(pDir)), 0, 0)
		runtime.KeepAlive(pReg)
		runtime.KeepAlive(pDir)
		add("unlink.rmdir.legacy", errClass(confErrnoErr(eu))+"/"+errClass(confErrnoErr(er)))
	}
	_ = opU.Close()
}

func confAtProcNegativeFDAndPathMaxPart(baseDir string, add func(string, string)) {
	const (
		sysOpenat2    = 437
		resolveInRoot = 0x10
	)
	type openHow struct {
		Flags   uint64
		Mode    uint64
		Resolve uint64
	}
	origWD, _ := os.Getwd()

	// 1. openat2(AT_FDCWD, "/...", RESOLVE_IN_ROOT) after Chdir confines absolute paths to cwd.
	inRootDir := baseDir + "/inroot_cwd"
	_ = os.MkdirAll(inRootDir, 0o755)
	_ = os.WriteFile(inRootDir+"/hit", []byte("1"), 0o600)
	_ = os.Chdir(inRootDir)
	how := openHow{Flags: syscall.O_RDONLY, Resolve: resolveInRoot}
	pHit := confRawCStr("/hit")
	pEsc := confRawCStr(baseDir)
	atFdcwd := confATFdCwd
	fdHit, _, eInRootHit := syscall.Syscall6(sysOpenat2, uintptr(atFdcwd), uintptr(unsafe.Pointer(pHit)), uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
	if eInRootHit == 0 {
		_ = syscall.Close(int(fdHit))
	}
	fdEsc, _, eInRootEsc := syscall.Syscall6(sysOpenat2, uintptr(atFdcwd), uintptr(unsafe.Pointer(pEsc)), uintptr(unsafe.Pointer(&how)), unsafe.Sizeof(how), 0, 0)
	if eInRootEsc == 0 {
		_ = syscall.Close(int(fdEsc))
	}
	runtime.KeepAlive(pHit)
	runtime.KeepAlive(pEsc)
	if eInRootHit != syscall.ENOSYS {
		add("openat2.cwd_in_root", errClass(confErrnoErr(eInRootHit))+"/"+errClass(confErrnoErr(eInRootEsc)))
	}
	_ = os.Chdir(origWD)

	// 2. Negative non-AT_FDCWD descriptors (-1 and -500) across *at and f* traps.
	var st syscall.Stat_t
	var sx confStatx
	var rlBuf [16]byte
	omitBoth := [2]syscall.Timespec{confMakeTimespec(0, confUtimeOmit), confMakeTimespec(0, confUtimeOmit)}
	_, _, _, fstatTrap, _ := confTrapStatFamily()
	_, _, fchownTrap, _, _, _ := confTrapChownFamily()
	for _, neg := range []int{-1, -500} {
		tag := fmt.Sprintf("negfd.%d", neg)
		eFsRel := confRawFstatat(neg, confRawCStr("rel"), &st, 0)
		eFsAbs := confRawFstatat(neg, confRawCStr(baseDir), &st, 0)
		eFsEmp := confRawFstatat(neg, confRawCStr(""), &st, confATEmptyPath)
		eSxRel := confRawStatx(neg, confRawCStr("rel"), 0, confStatxBasicAndMnt, &sx)
		eAcRel := confRawFaccessat2(neg, confRawCStr("rel"), 0, 0)
		_, _, eFc := syscall.Syscall(syscall.SYS_FCHDIR, uintptr(neg), 0, 0)
		_, _, eFcm := syscall.Syscall(syscall.SYS_FCHMOD, uintptr(neg), 0o600, 0)
		_, _, eFco := syscall.Syscall(fchownTrap, uintptr(neg), uintptr(os.Getuid()), uintptr(os.Getgid()))
		eUtOmitNull := confRawUtimensat(neg, nil, &omitBoth, 0)
		eUtOmitRel := confRawUtimensat(neg, confRawCStr("rel"), &omitBoth, 0)
		eUtNull := confRawUtimensat(neg, nil, nil, 0)
		eUtRel := confRawUtimensat(neg, confRawCStr("rel"), nil, 0)
		eLk := confRawLinkat(neg, confRawCStr("rel"), confATFdCwd, confRawCStr(baseDir+"/neg_l"), 0)
		eSy := confRawSymlinkat(confRawCStr("t"), neg, confRawCStr("rel"))
		_, eRl := confRawReadlinkat(neg, confRawCStr("rel"), uintptr(unsafe.Pointer(&rlBuf[0])), 8)
		eRn := confRawRenameat2(neg, confRawCStr("rel"), confATFdCwd, confRawCStr(baseDir+"/neg_r"), 0)
		eUn := confRawUnlinkat(neg, confRawCStr("rel"), 0)
		eMk := confRawMkdirat(neg, confRawCStr("rel"), 0o755)
		eFst := "skip"
		if fstatTrap != ^uintptr(0) {
			_, _, ef := syscall.Syscall(fstatTrap, uintptr(neg), uintptr(unsafe.Pointer(&st)), 0)
			eFst = errClass(confErrnoErr(ef))
		}
		add(tag, fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s",
			errClass(eFsRel), errClass(eFsAbs), errClass(eFsEmp), eFst,
			errClass(eSxRel), errClass(eAcRel), errClass(confErrnoErr(eFc)),
			errClass(confErrnoErr(eFcm)), errClass(confErrnoErr(eFco)),
			errClass(eUtOmitNull), errClass(eUtOmitRel), errClass(eUtNull), errClass(eUtRel),
			errClass(eLk), errClass(eSy), errClass(eRl), errClass(eRn), errClass(eUn), errClass(eMk)))
	}

	// 3. SYS_GETCWD and /proc/self/fd/<fd> readlinkat at len == 4095 vs len == 4097 (ENAMETOOLONG).
	pmaxRoot := baseDir + "/pmax"
	_ = os.MkdirAll(pmaxRoot, 0o755)
	_ = os.Chdir(pmaxRoot)
	curLen := len(pmaxRoot)
	seg200 := string(bytes.Repeat([]byte("d"), 200))
	// Keep curLen <= 4093 so rem = 4095 - curLen - 1 >= 1 for every baseDir length.
	for curLen+201 < 4094 {
		_ = os.Mkdir(seg200, 0o755)
		_ = os.Chdir(seg200)
		curLen += 201
	}
	rem := 4095 - curLen - 1
	tailSeg := string(bytes.Repeat([]byte("x"), rem))
	_ = os.Mkdir(tailSeg, 0o755)
	_ = os.Chdir(tailSeg)
	op4095, _ := os.OpenFile(".", confOPath|syscall.O_DIRECTORY, 0)
	var buf8k [8192]byte
	r14095, _, e4095 := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&buf8k[0])), uintptr(len(buf8k)), 0)
	nRL4095, eRL4095 := confRawReadlinkat(confATFdCwd, confRawCStr(fmt.Sprintf("/proc/self/fd/%d", op4095.Fd())), uintptr(unsafe.Pointer(&buf8k[0])), uintptr(len(buf8k)))
	_ = op4095.Close()

	_ = os.Mkdir("y", 0o755)
	_ = os.Chdir("y")
	op4097, _ := os.OpenFile(".", confOPath|syscall.O_DIRECTORY, 0)
	_, _, e4097 := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&buf8k[0])), uintptr(len(buf8k)), 0)
	_, _, e4097Short := syscall.Syscall(syscall.SYS_GETCWD, 0, 1, 0)
	_, _, e4097Null := syscall.Syscall(syscall.SYS_GETCWD, 0, 8192, 0)
	_, eRL4097 := confRawReadlinkat(confATFdCwd, confRawCStr(fmt.Sprintf("/proc/self/fd/%d", op4097.Fd())), uintptr(unsafe.Pointer(&buf8k[0])), uintptr(len(buf8k)))
	_ = op4097.Close()
	_ = os.Chdir(origWD)
	add("getcwd.pathmax", fmt.Sprintf("%d:%s/%d:%s/%s/%s/%s/%s",
		r14095, errClass(confErrnoErr(e4095)), nRL4095, errClass(eRL4095),
		errClass(confErrnoErr(e4097)), errClass(confErrnoErr(e4097Short)),
		errClass(confErrnoErr(e4097Null)), errClass(eRL4097)))

	// 4. Live /proc faccessat2, utimensat, unlinkat/rmdir, renameat2, and statx pseudo mnt_id.
	pr, pw, _ := os.Pipe()
	defer pr.Close()
	defer pw.Close()
	rLink := fmt.Sprintf("/proc/self/fd/%d", pr.Fd())
	wLink := fmt.Sprintf("/proc/self/fd/%d", pw.Fd())

	if !hostIsRoot {
		for _, p := range []struct {
			tag  string
			path string
		}{
			{"proc", "/proc"},
			{"self", "/proc/self"},
			{"selffd", "/proc/self/fd"},
			{"selfns", "/proc/self/ns"},
			{"nspid", "/proc/self/ns/pid"},
			{"stat", "/proc/self/stat"},
			{"mounts", "/proc/mounts"},
		} {
			e0 := confRawFaccessat2(confATFdCwd, confRawCStr(p.path), 0, 0)
			e1 := confRawFaccessat2(confATFdCwd, confRawCStr(p.path), 1, 0)
			e2 := confRawFaccessat2(confATFdCwd, confRawCStr(p.path), 2, 0)
			e4 := confRawFaccessat2(confATFdCwd, confRawCStr(p.path), 4, 0)
			add("proc.faccess."+p.tag, fmt.Sprintf("%s/%s/%s/%s", errClass(e0), errClass(e1), errClass(e2), errClass(e4)))
		}
		ts := [2]syscall.Timespec{confMakeTimespec(1700000111, 0), confMakeTimespec(1700000111, 0)}
		myTask := fmt.Sprintf("/proc/%d", os.Getpid())
		add("proc.utimens", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s/%s",
			errClass(confRawUtimensat(confATFdCwd, confRawCStr("/proc"), &ts, confATSymlinkNoFollow)),
			errClass(confRawUtimensat(confATFdCwd, confRawCStr("/proc"), nil, confATSymlinkNoFollow)),
			errClass(confRawUtimensat(confATFdCwd, confRawCStr(myTask), &ts, confATSymlinkNoFollow)),
			errClass(confRawUtimensat(confATFdCwd, confRawCStr(myTask), nil, confATSymlinkNoFollow)),
			errClass(confRawUtimensat(confATFdCwd, confRawCStr("/proc/self/fd"), &ts, confATSymlinkNoFollow)),
			errClass(confRawUtimensat(confATFdCwd, confRawCStr("/proc/mounts"), &ts, confATSymlinkNoFollow)),
			errClass(confRawUtimensat(confATFdCwd, confRawCStr("/proc/mounts"), nil, confATSymlinkNoFollow)),
			errClass(confRawUtimensat(confATFdCwd, confRawCStr("/proc/sys/kernel/random/boot_id"), nil, 0))))
		add("proc.unlink_rename", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s/%s/%s/%s",
			errClass(confRawUnlinkat(confATFdCwd, confRawCStr("/proc/mounts"), 0)),
			errClass(confRawUnlinkat(confATFdCwd, confRawCStr("/proc/self"), confATRemoveDir)),
			errClass(confRawUnlinkat(confATFdCwd, confRawCStr("/proc/self/stat"), 0)),
			errClass(confRawUnlinkat(confATFdCwd, confRawCStr(rLink), 0)),
			errClass(confRawUnlinkat(confATFdCwd, confRawCStr(rLink), confATRemoveDir)),
			errClass(confRawRenameat2(confATFdCwd, confRawCStr(rLink), confATFdCwd, confRawCStr(rLink), 0)),
			errClass(confRawRenameat2(confATFdCwd, confRawCStr(rLink), confATFdCwd, confRawCStr(rLink), confRenameNoreplace)),
			errClass(confRawRenameat2(confATFdCwd, confRawCStr(rLink), confATFdCwd, confRawCStr(wLink), 0)),
			errClass(confRawRenameat2(confATFdCwd, confRawCStr("/proc/mounts"), confATFdCwd, confRawCStr("/proc/no_such"), 0)),
			errClass(confRawRenameat2(confATFdCwd, confRawCStr("/proc/mounts"), confATFdCwd, confRawCStr("/proc/self/stat"), 0))))
	}

	var sxPipe, sxNS confStatx
	eSxP := confRawStatx(int(pr.Fd()), confRawCStr(""), confATEmptyPath, confStatxBasicAndMnt, &sxPipe)
	eSxN := confRawStatx(confATFdCwd, confRawCStr("/proc/self/ns/pid"), confATSymlinkNoFollow, confStatxBasicAndMnt, &sxNS)
	add("statx.pseudo_mntid", fmt.Sprintf("%s:%v/%s:%v/%v",
		errClass(eSxP), sxPipe.MntID > 0, errClass(eSxN), sxNS.MntID > 0, sxPipe.MntID != sxNS.MntID))

	// 5. readlinkat signed 32-bit int bufsiz truncation on 64-bit & 32-bit Linux + linkat(/proc/self/stat/).
	sym32 := baseDir + "/sym_rl32"
	_ = os.Symlink("abcdef", sym32)
	var rl32Buf [4]byte
	rl32Buf[2], rl32Buf[3] = 0xaa, 0xbb
	_, eRLNeg32 := confRawReadlinkat(confATFdCwd, confRawCStr(sym32), uintptr(unsafe.Pointer(&rl32Buf[0])), 0x80000000)
	rl64Tag := "32bit"
	if unsafe.Sizeof(uintptr(0)) == 8 {
		var hi uintptr = 1
		hi <<= 32
		_, eRLHiZero := confRawReadlinkat(confATFdCwd, confRawCStr(sym32), uintptr(unsafe.Pointer(&rl32Buf[0])), hi)
		nHi2, eRLHi2 := confRawReadlinkat(confATFdCwd, confRawCStr(sym32), uintptr(unsafe.Pointer(&rl32Buf[0])), hi|2)
		rl64Tag = fmt.Sprintf("%s/%d:%s:%v", errClass(eRLHiZero), nHi2, errClass(eRLHi2), rl32Buf[2] == 0xaa && rl32Buf[3] == 0xbb)
	}
	eProcStatSlLnk := confRawLinkat(confATFdCwd, confRawCStr("/proc/self/stat/"), confATFdCwd, confRawCStr(baseDir+"/pstat_sl_lnk"), 0)
	add("readlink.int32_and_proc_slash_link", fmt.Sprintf("%s/%s/%s", errClass(eRLNeg32), rl64Tag, errClass(eProcStatSlLnk)))
}

func runAtMetadataSuite(baseDir string) []string {
	var rows []string
	add := func(k, v string) { rows = append(rows, k+"="+v) }
	confAtStatAndStatxPart(baseDir, add)
	confAtAccessChdirGetcwdPart(baseDir, add)
	confAtChmodChownUtimensPart(baseDir, add)
	confAtLinkSymlinkReadlinkPart(baseDir, add)
	confAtRenameUnlinkMkdirPart(baseDir, add)
	confAtProcNegativeFDAndPathMaxPart(baseDir, add)
	return rows
}

func TestDSTConformanceAtMetadata(t *testing.T) {
	hostDir := t.TempDir()
	t.Cleanup(func() { restoreTreePerms(hostDir) })
	hostRows := runAtMetadataSuite(hostDir)

	var simRows []string
	simulation.Run(1, func() {
		const simBase = "/tmp/conf_at_meta"
		if err := os.MkdirAll(simBase, 0o755); err != nil {
			t.Fatalf("MkdirAll simBase: %v", err)
		}
		simRows = runAtMetadataSuite(simBase)
	})

	if len(hostRows) != len(simRows) {
		t.Fatalf("row count mismatch: host=%d sim=%d\nhost=%v\nsim=%v", len(hostRows), len(simRows), hostRows, simRows)
	}
	for i := range hostRows {
		if hostRows[i] != simRows[i] {
			t.Errorf("row %d mismatch:\n  host: %s\n   sim: %s", i, hostRows[i], simRows[i])
		}
	}
}

func runAtMountBoundaryScenario(base string) []string {
	var rows []string
	add := func(k, v string) { rows = append(rows, k+"="+v) }

	sbRW := base + "/sb_rw"
	mntRO := base + "/mnt_ro"
	sbRO := base + "/sb_ro"
	fileMP := base + "/file_mp"
	detMP := base + "/det_mp"
	for _, d := range []string{sbRW, mntRO, sbRO, detMP} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return []string{"mkdir:" + errClass(err)}
		}
	}
	_ = os.WriteFile(fileMP, []byte("target"), 0o600)

	if err := syscall.Mount("tmpfs", sbRW, "tmpfs", 0, ""); err != nil {
		return []string{"mount.sbrw:" + errClass(err)}
	}
	defer syscall.Unmount(sbRW, syscall.MNT_DETACH)

	_ = os.WriteFile(sbRW+"/f600", []byte("rw"), 0o600)
	_ = os.Chmod(sbRW+"/f600", 0o600)
	_ = os.WriteFile(sbRW+"/f400", []byte("ro"), 0o400)
	_ = os.Chmod(sbRW+"/f400", 0o400)
	_ = os.Symlink("f600", sbRW+"/sym")
	_ = syscall.Mknod(sbRW+"/fifo", syscall.S_IFIFO|0o600, 0)
	_ = os.Chmod(sbRW+"/fifo", 0o600)

	// Per-vfsmount MNT_READONLY bind mount over writable superblock sbRW.
	if err := syscall.Mount(sbRW, mntRO, "", syscall.MS_BIND, ""); err != nil {
		return []string{"mount.bind:" + errClass(err)}
	}
	defer syscall.Unmount(mntRO, syscall.MNT_DETACH)
	if err := syscall.Mount("", mntRO, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		return []string{"remount.mntro:" + errClass(err)}
	}

	// Superblock SB_RDONLY tmpfs mount populated first then remounted SB_RDONLY.
	if err := syscall.Mount("tmpfs", sbRO, "tmpfs", 0, ""); err != nil {
		return []string{"mount.sbro:" + errClass(err)}
	}
	defer syscall.Unmount(sbRO, syscall.MNT_DETACH)
	_ = os.WriteFile(sbRO+"/f600", []byte("rw"), 0o600)
	_ = os.Chmod(sbRO+"/f600", 0o600)
	_ = os.WriteFile(sbRO+"/f400", []byte("ro"), 0o400)
	_ = os.Chmod(sbRO+"/f400", 0o400)
	_ = os.Symlink("f600", sbRO+"/sym")
	_ = syscall.Mknod(sbRO+"/fifo", syscall.S_IFIFO|0o600, 0)
	_ = os.Chmod(sbRO+"/fifo", 0o600)
	if err := syscall.Mount("", sbRO, "", syscall.MS_REMOUNT|syscall.MS_RDONLY, ""); err != nil {
		return []string{"remount.sbro:" + errClass(err)}
	}

	// Non-directory file bind mount for unlink vs rmdir mountpoint checks.
	if err := syscall.Mount(sbRW+"/f600", fileMP, "", syscall.MS_BIND, ""); err != nil {
		return []string{"mount.filemp:" + errClass(err)}
	}
	defer syscall.Unmount(fileMP, syscall.MNT_DETACH)

	// 1. STATX mount root attribute and distinct stx_mnt_id across mounts.
	var sxBase, sxSubRoot, sxSubChild, sxBindRoot, sxOPRoot confStatx
	opSubRoot, _ := os.OpenFile(sbRW, confOPath|syscall.O_DIRECTORY, 0)
	_ = confRawStatx(confATFdCwd, confRawCStr(base), 0, confStatxBasicAndMnt, &sxBase)
	_ = confRawStatx(confATFdCwd, confRawCStr(sbRW), 0, confStatxBasicAndMnt, &sxSubRoot)
	_ = confRawStatx(confATFdCwd, confRawCStr(sbRW+"/f600"), 0, confStatxBasicAndMnt, &sxSubChild)
	_ = confRawStatx(confATFdCwd, confRawCStr(mntRO), 0, confStatxBasicAndMnt, &sxBindRoot)
	_ = confRawStatx(int(opSubRoot.Fd()), confRawCStr(""), confATEmptyPath, confStatxBasicAndMnt, &sxOPRoot)
	_ = opSubRoot.Close()
	add("statx.mnt", fmt.Sprintf("root:%v/%v/%v/%v,mask:%v,distinct:%v/%v/%v",
		sxSubRoot.Attributes&confStatxAttrMountRoot != 0,
		sxSubChild.Attributes&confStatxAttrMountRoot != 0,
		sxBindRoot.Attributes&confStatxAttrMountRoot != 0,
		sxOPRoot.Attributes&confStatxAttrMountRoot != 0,
		sxSubRoot.AttributesMask&confStatxAttrMountRoot != 0,
		sxBase.MntID != sxSubRoot.MntID,
		sxSubRoot.MntID != sxBindRoot.MntID,
		sxSubRoot.MntID == sxSubChild.MntID))

	// 2. FACCESSAT2: SB_RDONLY EROFS ahead of DAC vs MNT_READONLY DAC ahead of EROFS, plus S_IFIFO exemption.
	eSB400W := confRawFaccessat2(confATFdCwd, confRawCStr(sbRO+"/f400"), 2, 0)
	eSB600W := confRawFaccessat2(confATFdCwd, confRawCStr(sbRO+"/f600"), 2, 0)
	eSBFifoW := confRawFaccessat2(confATFdCwd, confRawCStr(sbRO+"/fifo"), 2, 0)
	eMnt400W := confRawFaccessat2(confATFdCwd, confRawCStr(mntRO+"/f400"), 2, 0)
	eMnt600W := confRawFaccessat2(confATFdCwd, confRawCStr(mntRO+"/f600"), 2, 0)
	eMntFifoW := confRawFaccessat2(confATFdCwd, confRawCStr(mntRO+"/fifo"), 2, 0)
	add("faccessat2.ro", fmt.Sprintf("sb:%s/%s/%s,mnt:%s/%s/%s",
		errClass(eSB400W), errClass(eSB600W), errClass(eSBFifoW),
		errClass(eMnt400W), errClass(eMnt600W), errClass(eMntFifoW)))

	// 3. Read-only precedence across chmod, chown, utimensat, symlinkat, mkdirat, linkat, renameat2, unlinkat.
	if confHostHasFchmodat2 {
		// EROFS precedes symlink EOPNOTSUPP in fchmodat2!
		eROChmodSym := confRawFchmodat2(confATFdCwd, confRawCStr(mntRO+"/sym"), 0o600, confATSymlinkNoFollow)
		add("ro.fchmodat2.sym", errClass(eROChmodSym))
	}
	eROChownForeign := confRawFchownat(confATFdCwd, confRawCStr(mntRO+"/f600"), 65432, -1, 0)
	badTS := [2]syscall.Timespec{{Sec: 1, Nsec: 1_000_000_000}, {Sec: 1, Nsec: 0}}
	goodTS := [2]syscall.Timespec{{Sec: 1700001000, Nsec: 0}, {Sec: 1700001000, Nsec: 0}}
	eROUtimeBadNsec := confRawUtimensat(confATFdCwd, confRawCStr(mntRO+"/f600"), &badTS, 0)
	eROUtimeGood := confRawUtimensat(confATFdCwd, confRawCStr(mntRO+"/f600"), &goodTS, 0)
	eROSymExist := confRawSymlinkat(confRawCStr("x"), confATFdCwd, confRawCStr(mntRO+"/f600"))
	eROSymNew := confRawSymlinkat(confRawCStr("x"), confATFdCwd, confRawCStr(mntRO+"/new_sym"))
	eROMkExist := confRawMkdirat(confATFdCwd, confRawCStr(mntRO+"/f600"), 0o755)
	eROMkNew := confRawMkdirat(confATFdCwd, confRawCStr(mntRO+"/new_dir"), 0o755)
	eROLkExist := confRawLinkat(confATFdCwd, confRawCStr(mntRO+"/f600"), confATFdCwd, confRawCStr(mntRO+"/f400"), 0)
	eROLkSlash := confRawLinkat(confATFdCwd, confRawCStr(mntRO+"/f600"), confATFdCwd, confRawCStr(mntRO+"/new_lk/"), 0)
	eROLkRO := confRawLinkat(confATFdCwd, confRawCStr(mntRO+"/f600"), confATFdCwd, confRawCStr(mntRO+"/new_lk"), 0)
	eLkXdev := confRawLinkat(confATFdCwd, confRawCStr(sbRW+"/f600"), confATFdCwd, confRawCStr(base+"/xdev_lk"), 0)
	eRenXdev := confRawRenameat2(confATFdCwd, confRawCStr(sbRW+"/f600"), confATFdCwd, confRawCStr(base+"/xdev_ren"), 0)
	eRenBusy := confRawRenameat2(confATFdCwd, confRawCStr(sbRW), confATFdCwd, confRawCStr(base+"/moved_mp"), 0)
	add("ro.xdev.prec", fmt.Sprintf("ch:%s,ut:%s/%s,sym:%s/%s,mk:%s/%s,lk:%s/%s/%s/%s,ren:%s/%s",
		errClass(eROChownForeign), errClass(eROUtimeBadNsec), errClass(eROUtimeGood),
		errClass(eROSymExist), errClass(eROSymNew), errClass(eROMkExist), errClass(eROMkNew),
		errClass(eROLkExist), errClass(eROLkSlash), errClass(eROLkRO), errClass(eLkXdev),
		errClass(eRenXdev), errClass(eRenBusy)))

	// 4. UNLINKAT / RMDIR on read-only mount and directory vs non-directory mountpoints.
	eROUnlDot := confRawUnlinkat(confATFdCwd, confRawCStr(mntRO+"/."), 0)
	eRORmdDot := confRawUnlinkat(confATFdCwd, confRawCStr(mntRO+"/."), confATRemoveDir)
	eROUnlMiss := confRawUnlinkat(confATFdCwd, confRawCStr(mntRO+"/no_such"), 0)
	eUnlDirMP := confRawUnlinkat(confATFdCwd, confRawCStr(sbRW), 0)
	eRmdDirMP := confRawUnlinkat(confATFdCwd, confRawCStr(sbRW), confATRemoveDir)
	eUnlFileMP := confRawUnlinkat(confATFdCwd, confRawCStr(fileMP), 0)
	eRmdFileMP := confRawUnlinkat(confATFdCwd, confRawCStr(fileMP), confATRemoveDir)
	add("unlink.mp", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s",
		errClass(eROUnlDot), errClass(eRORmdDot), errClass(eROUnlMiss),
		errClass(eUnlDirMP), errClass(eRmdDirMP), errClass(eUnlFileMP), errClass(eRmdFileMP)))

	// 5. GETCWD on MNT_DETACHed mount returns ENOENT.
	origDir, err := os.OpenFile(".", confOPath|syscall.O_DIRECTORY, 0)
	if err == nil {
		defer func() {
			_, _, _ = syscall.Syscall(syscall.SYS_FCHDIR, origDir.Fd(), 0, 0)
			_ = origDir.Close()
		}()
		if err := syscall.Mount("tmpfs", detMP, "tmpfs", 0, ""); err == nil {
			pDet := confRawCStr(detMP)
			_, _, _ = syscall.Syscall(syscall.SYS_CHDIR, uintptr(unsafe.Pointer(pDet)), 0, 0)
			runtime.KeepAlive(pDet)
			_ = syscall.Unmount(detMP, syscall.MNT_DETACH)
			_, eDetCwd := syscall.Getwd()
			add("getcwd.detached", errClass(eDetCwd))
		}
	}
	return rows
}

func TestDSTConformanceAtMountBoundaries(t *testing.T) {
	const capSysAdmin uintptr = 21
	if os.Getenv("DST_AT_MOUNT_CONF_HELPER") == "1" {
		base, err := os.MkdirTemp("", "dst-at-mnt-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		defer os.RemoveAll(base)
		rows := runAtMountBoundaryScenario(base)
		enc, err := json.Marshal(rows)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		_, _ = os.Stdout.Write(append([]byte("DST_AT_MOUNT_ROWS:"), append(enc, '\n')...))
		return
	}

	cmd := exec.Command("/proc/self/exe", "-test.run=^TestDSTConformanceAtMountBoundaries$")
	cmd.Env = append(os.Environ(), "DST_AT_MOUNT_CONF_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getgid(), Size: 1}},
		AmbientCaps: []uintptr{capSysAdmin},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EACCES) {
			t.Skipf("unprivileged CLONE_NEWUSER|CLONE_NEWNS unavailable on host: %v", err)
		}
		t.Fatalf("host mount helper failed: %v\n%s", err, out)
	}
	var hostRows []string
	for _, line := range bytes.Split(out, []byte("\n")) {
		if after, ok := bytes.CutPrefix(line, []byte("DST_AT_MOUNT_ROWS:")); ok {
			if err := json.Unmarshal(after, &hostRows); err != nil {
				t.Fatalf("Unmarshal host rows: %v", err)
			}
			break
		}
	}
	if len(hostRows) == 0 {
		t.Fatalf("host helper produced zero rows:\n%s", out)
	}

	var simRows []string
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			simRows = runAtMountBoundaryScenario("/tmp/at_mnt_sim")
		})
	})

	if len(hostRows) != len(simRows) {
		t.Fatalf("row count mismatch: host=%v sim=%v", hostRows, simRows)
	}
	for i := range hostRows {
		if hostRows[i] != simRows[i] {
			t.Errorf("row %d mismatch:\n  host: %s\n   sim: %s", i, hostRows[i], simRows[i])
		}
	}
}

func atSlotFD(w *world, slot int) int {
	if slot < 0 || slot >= len(w.files) || w.files[slot] == nil {
		return confATFdCwd
	}
	return int(w.files[slot].Fd())
}

func genAtOps(seed uint64, count int) []op {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	dirNames := []string{"d0", "d1", "d2"}
	leafNames := []string{"a", "b", "c", "sym", "sub"}

	var ops []op
	for idx, dn := range dirNames {
		dName := dn
		slotIdx := idx
		ops = append(ops, op{
			name: fmt.Sprintf("setup-dir(%q -> slot %d)", dName, slotIdx),
			run: func(w *world) outcome {
				p := w.path(dName)
				if err := os.MkdirAll(p, 0o755); err != nil {
					return outcome{Err: errClass(err), N: -1}
				}
				_ = os.Chmod(p, 0o755)
				f, err := os.OpenFile(p, confOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					return outcome{Err: errClass(err), N: -1}
				}
				w.files = append(w.files, f)
				return outcome{N: -1, State: "ok"}
			},
		})
	}

	for len(ops) < count {
		dSlot := rng.IntN(len(dirNames))
		dSlot2 := rng.IntN(len(dirNames))
		leaf := leafNames[rng.IntN(len(leafNames))]
		leaf2 := leafNames[rng.IntN(len(leafNames))]
		switch rng.IntN(10) {
		case 0: // openat O_CREAT + explicit fchmod
			perm := uint32(0o600)
			if rng.IntN(2) == 1 {
				perm = 0o640
			}
			payload := pat(4+rng.IntN(20), byte(len(ops)))
			ops = append(ops, op{
				name: fmt.Sprintf("at-create(dir %d, %q, %04o)", dSlot, leaf, perm),
				run: func(w *world) outcome {
					fd, err := confRawOpenat(atSlotFD(w, dSlot), leaf, syscall.O_CREAT|syscall.O_RDWR|syscall.O_TRUNC, perm)
					if err != nil {
						return outcome{Err: errClass(err), N: -1}
					}
					_, _, _ = syscall.Syscall(syscall.SYS_FCHMOD, uintptr(fd), uintptr(perm), 0)
					n, werr := syscall.Write(fd, payload)
					_ = syscall.Close(fd)
					return outcome{Err: errClass(werr), N: n}
				},
			})
		case 1: // mkdirat + fchmodat
			ops = append(ops, op{
				name: fmt.Sprintf("at-mkdir(dir %d, %q)", dSlot, leaf),
				run: func(w *world) outcome {
					dfd := atSlotFD(w, dSlot)
					err := confRawMkdirat(dfd, confRawCStr(leaf), 0o755)
					if err == nil {
						_, _, _ = syscall.Syscall6(syscall.SYS_FCHMODAT, uintptr(dfd), uintptr(unsafe.Pointer(confRawCStr(leaf))), 0o755, 0, 0, 0)
					}
					return outcome{Err: errClass(err), N: -1}
				},
			})
		case 2: // symlinkat + readlinkat
			target := leaf2
			ops = append(ops, op{
				name: fmt.Sprintf("at-symlink-readlink(dir %d, %q -> %q)", dSlot, leaf, target),
				run: func(w *world) outcome {
					dfd := atSlotFD(w, dSlot)
					serr := confRawSymlinkat(confRawCStr(target), dfd, confRawCStr(leaf))
					var buf [128]byte
					n, rerr := confRawReadlinkat(dfd, confRawCStr(leaf), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
					got := ""
					if rerr == nil && n >= 0 {
						got = string(buf[:n])
					}
					return outcome{Err: errClass(serr), N: n, State: errClass(rerr) + ":" + got}
				},
			})
		case 3: // linkat
			follow := 0
			if rng.IntN(2) == 1 {
				follow = confATSymlinkFollow
			}
			ops = append(ops, op{
				name: fmt.Sprintf("at-link(dir %d %q -> dir %d %q, fl=%#x)", dSlot, leaf, dSlot2, leaf2, follow),
				run: func(w *world) outcome {
					err := confRawLinkat(atSlotFD(w, dSlot), confRawCStr(leaf), atSlotFD(w, dSlot2), confRawCStr(leaf2), follow)
					return outcome{Err: errClass(err), N: -1}
				},
			})
		case 4: // renameat2
			fl := uint32(0)
			if rng.IntN(2) == 1 {
				fl = confRenameNoreplace
			}
			ops = append(ops, op{
				name: fmt.Sprintf("at-rename(dir %d %q -> dir %d %q, fl=%#x)", dSlot, leaf, dSlot2, leaf2, fl),
				run: func(w *world) outcome {
					err := confRawRenameat2(atSlotFD(w, dSlot), confRawCStr(leaf), atSlotFD(w, dSlot2), confRawCStr(leaf2), fl)
					return outcome{Err: errClass(err), N: -1}
				},
			})
		case 5: // unlinkat (0 or AT_REMOVEDIR)
			fl := 0
			if rng.IntN(3) == 0 {
				fl = confATRemoveDir
			}
			ops = append(ops, op{
				name: fmt.Sprintf("at-unlink(dir %d, %q, fl=%#x)", dSlot, leaf, fl),
				run: func(w *world) outcome {
					err := confRawUnlinkat(atSlotFD(w, dSlot), confRawCStr(leaf), fl)
					return outcome{Err: errClass(err), N: -1}
				},
			})
		case 6: // fstatat + statx
			fl := 0
			if rng.IntN(2) == 1 {
				fl = confATSymlinkNoFollow
			}
			ops = append(ops, op{
				name: fmt.Sprintf("at-stat-statx(dir %d, %q, fl=%#x)", dSlot, leaf, fl),
				run: func(w *world) outcome {
					dfd := atSlotFD(w, dSlot)
					var st syscall.Stat_t
					e1 := confRawFstatat(dfd, confRawCStr(leaf), &st, fl)
					var sx confStatx
					e2 := confRawStatx(dfd, confRawCStr(leaf), fl, confStatxBasicAndMnt, &sx)
					if e1 != nil || e2 != nil {
						return outcome{Err: errClass(e1), N: -1, State: errClass(e2)}
					}
					eq := uint32(sx.Mode) == st.Mode && sx.Nlink == uint32(st.Nlink) && sx.Size == uint64(st.Size)
					if st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
						return outcome{
							N:     -1,
							State: fmt.Sprintf("ifmt=%#o perm=%#o eq=%v", st.Mode&syscall.S_IFMT, st.Mode&0o777, eq),
						}
					}
					return outcome{
						N:     -1,
						State: fmt.Sprintf("ifmt=%#o perm=%#o nl=%d sz=%d eq=%v", st.Mode&syscall.S_IFMT, st.Mode&0o777, st.Nlink, st.Size, eq),
					}
				},
			})
		case 7: // faccessat2
			mode := uint32(rng.IntN(8))
			fl := 0
			if rng.IntN(2) == 1 {
				fl = confATSymlinkNoFollow
			}
			ops = append(ops, op{
				name: fmt.Sprintf("at-access(dir %d, %q, m=%d, fl=%#x)", dSlot, leaf, mode, fl),
				run: func(w *world) outcome {
					if hostIsRoot && mode != 0 {
						mode = 0
					}
					err := confRawFaccessat2(atSlotFD(w, dSlot), confRawCStr(leaf), mode, fl)
					return outcome{Err: errClass(err), N: -1}
				},
			})
		case 8: // utimensat explicit timestamp + fstatat mtime check
			sec := int64(1700100000 + len(ops)*17)
			nsec := int64((len(ops) * 12345) % 1_000_000_000)
			fl := 0
			if rng.IntN(2) == 1 {
				fl = confATSymlinkNoFollow
			}
			ops = append(ops, op{
				name: fmt.Sprintf("at-utimens(dir %d, %q, fl=%#x)", dSlot, leaf, fl),
				run: func(w *world) outcome {
					dfd := atSlotFD(w, dSlot)
					ts := [2]syscall.Timespec{confMakeTimespec(sec, nsec), confMakeTimespec(sec, nsec)}
					err := confRawUtimensat(dfd, confRawCStr(leaf), &ts, fl)
					if err != nil {
						return outcome{Err: errClass(err), N: -1}
					}
					var sx confStatx
					if serr := confRawStatx(dfd, confRawCStr(leaf), fl, confStatxBasicAndMnt, &sx); serr != nil {
						return outcome{Err: errClass(serr), N: -1}
					}
					return outcome{N: -1, State: fmt.Sprintf("mt=%d:%d", sx.Mtime.Sec, sx.Mtime.Nsec)}
				},
			})
		default: // O_PATH open + AT_EMPTY_PATH fchownat + statx
			ops = append(ops, op{
				name: fmt.Sprintf("at-opath-empty(dir %d, %q)", dSlot, leaf),
				run: func(w *world) outcome {
					fd, err := confRawOpenat(atSlotFD(w, dSlot), leaf, confOPath|syscall.O_NOFOLLOW, 0)
					if err != nil {
						return outcome{Err: errClass(err), N: -1}
					}
					defer syscall.Close(fd)
					cerr := confRawFchownat(fd, confRawCStr(""), -1, -1, confATEmptyPath)
					var sx confStatx
					xerr := confRawStatx(fd, confRawCStr(""), confATEmptyPath, confStatxBasicAndMnt, &sx)
					return outcome{Err: errClass(cerr), N: -1, State: fmt.Sprintf("%s:%#o", errClass(xerr), sx.Mode&syscall.S_IFMT)}
				},
			})
		}
	}
	return ops
}

func TestDSTConformanceAtSweep(t *testing.T) {
	for _, seed := range sweepSeeds(t) {
		ops := genAtOps(seed, 140)
		host := runOpsHost(t, ops)
		sim := runOpsSim(t, seed, ops)
		if d := diffOutcomes(ops, host, sim, nil, nil); d != nil {
			reportDivergence(t, "at-metadata", seed, ops, d)
		}
	}
}
