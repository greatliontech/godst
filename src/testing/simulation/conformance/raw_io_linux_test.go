// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package conformance

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"unsafe"
)

const (
	confSeekData = 3
	confSeekHole = 4

	confRWFHipri     = 0x001
	confRWFDsync     = 0x002
	confRWFSync      = 0x004
	confRWFNowait    = 0x008
	confRWFAppend    = 0x010
	confRWFNoappend  = 0x020
	confRWFAtomic    = 0x040
	confRWFDontcache = 0x080
	confRWFNosignal  = 0x100
	confRWFUnknown   = 0x8000
)

type confDirent64 struct {
	Ino  uint64
	Off  int64
	Type uint8
	Name string
}

func confTrapRawIOFamily() (preadv2, pwritev2, llseek, truncate64, ftruncate64, fadvise64, fadvise64_64, armFadvise64_64 uintptr) {
	switch runtime.GOARCH {
	case "amd64":
		return 327, 328, ^uintptr(0), ^uintptr(0), ^uintptr(0), 221, ^uintptr(0), ^uintptr(0)
	case "386":
		return 378, 379, 140, 193, 194, 250, 272, ^uintptr(0)
	case "arm":
		return 392, 393, 140, 193, 194, ^uintptr(0), ^uintptr(0), 270
	case "arm64", "riscv64":
		return 286, 287, ^uintptr(0), ^uintptr(0), ^uintptr(0), 223, ^uintptr(0), ^uintptr(0)
	case "ppc64", "ppc64le":
		return 380, 381, 140, ^uintptr(0), ^uintptr(0), 233, ^uintptr(0), ^uintptr(0)
	case "s390x":
		return 376, 377, ^uintptr(0), ^uintptr(0), ^uintptr(0), 253, ^uintptr(0), ^uintptr(0)
	}
	panic("unsupported arch: " + runtime.GOARCH)
}

func confFadviseConsts() (dontNeed, noReuse, badLow int) {
	if runtime.GOARCH == "s390x" {
		return 6, 7, 4
	}
	return 4, 5, 6
}

func confRawRead(fd int, addr, count uintptr) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_READ, uintptr(fd), addr, count)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawWrite(fd int, addr, count uintptr) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_WRITE, uintptr(fd), addr, count)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawPread64(fd int, addr, count uintptr, off int64) (int, error) {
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

func confRawPwrite64(fd int, addr, count uintptr, off int64) (int, error) {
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

func confPosHiLo(off int64) (lo, hi uintptr) {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		return uintptr(off), 0
	}
	return uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off) >> 32))
}

func confRawReadv(fd int, iovAddr uintptr, iovcnt int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_READV, uintptr(fd), iovAddr, uintptr(iovcnt))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawWritev(fd int, iovAddr uintptr, iovcnt int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_WRITEV, uintptr(fd), iovAddr, uintptr(iovcnt))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawPreadv(fd int, iovAddr uintptr, iovcnt int, off int64) (int, error) {
	lo, hi := confPosHiLo(off)
	r1, _, e := syscall.Syscall6(syscall.SYS_PREADV, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawPwritev(fd int, iovAddr uintptr, iovcnt int, off int64) (int, error) {
	lo, hi := confPosHiLo(off)
	r1, _, e := syscall.Syscall6(syscall.SYS_PWRITEV, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawPreadv2(fd int, iovAddr uintptr, iovcnt int, off int64, flags int) (int, error) {
	trap, _, _, _, _, _, _, _ := confTrapRawIOFamily()
	lo, hi := confPosHiLo(off)
	r1, _, e := syscall.Syscall6(trap, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, uintptr(flags))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confRawPwritev2(fd int, iovAddr uintptr, iovcnt int, off int64, flags int) (int, error) {
	_, trap, _, _, _, _, _, _ := confTrapRawIOFamily()
	lo, hi := confPosHiLo(off)
	r1, _, e := syscall.Syscall6(trap, uintptr(fd), iovAddr, uintptr(iovcnt), lo, hi, uintptr(flags))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confIovsAddr(iovs []syscall.Iovec) uintptr {
	if len(iovs) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(&iovs[0]))
}

func confMakeIovec(b []byte) syscall.Iovec {
	var iv syscall.Iovec
	if len(b) > 0 {
		iv.Base = &b[0]
		iv.SetLen(len(b))
	}
	return iv
}

func confRawGetdents64(fd int, addr uintptr, count int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_GETDENTS64, uintptr(fd), addr, uintptr(count))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func confParseDirents64(buf []byte) ([]confDirent64, bool) {
	var out []confDirent64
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
		out = append(out, confDirent64{
			Ino:  ino,
			Off:  off,
			Type: dtype,
			Name: string(rawName[:nul]),
		})
		buf = buf[reclen:]
	}
	return out, true
}

func confRawLseek(fd int, off int64, whence int) (int64, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_LSEEK, uintptr(fd), uintptr(off), uintptr(whence))
	if e != 0 {
		return -1, e
	}
	if unsafe.Sizeof(uintptr(0)) == 4 {
		return int64(int32(r1)), nil
	}
	return int64(r1), nil
}

func confRawTruncate(pathp *byte, length int64) error {
	_, _, _, trunc64, _, _, _, _ := confTrapRawIOFamily()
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
	return confErrnoErr(e)
}

func confRawFtruncate(fd int, length int64) error {
	_, _, _, _, ftrunc64, _, _, _ := confTrapRawIOFamily()
	var e syscall.Errno
	switch {
	case unsafe.Sizeof(uintptr(0)) == 8:
		_, _, e = syscall.Syscall(syscall.SYS_FTRUNCATE, uintptr(fd), uintptr(length), 0)
	case runtime.GOARCH == "arm":
		_, _, e = syscall.Syscall6(ftrunc64, uintptr(fd), 0, uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)), 0, 0)
	default:
		_, _, e = syscall.Syscall(ftrunc64, uintptr(fd), uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)))
	}
	return confErrnoErr(e)
}

func confRawFadvise64(fd int, off, length int64, advice int) error {
	_, _, _, _, _, fadv, fadv64, armFadv := confTrapRawIOFamily()
	var e syscall.Errno
	switch {
	case unsafe.Sizeof(uintptr(0)) == 8:
		_, _, e = syscall.Syscall6(fadv, uintptr(fd), uintptr(off), uintptr(length), uintptr(advice), 0, 0)
	case runtime.GOARCH == "arm":
		_, _, e = syscall.Syscall6(armFadv, uintptr(fd), uintptr(advice), uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)), uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)))
	default:
		_, _, e = syscall.Syscall6(fadv64, uintptr(fd), uintptr(uint32(uint64(off))), uintptr(uint32(uint64(off)>>32)), uintptr(uint32(uint64(length))), uintptr(uint32(uint64(length)>>32)), uintptr(advice))
	}
	return confErrnoErr(e)
}

type confRawIOHostCaps struct {
	hasRWFNoappend  bool
	hasRWFDontcache bool
	hasRWFNosignal  bool
	hasExt4Nowait   bool
	has4KBlocks     bool
}

func confProbeWriteRWF(dir string, flag int) bool {
	f, err := os.CreateTemp(dir, "dst-conf-rwf-*")
	if err != nil {
		return false
	}
	name := f.Name()
	defer os.Remove(name)
	defer f.Close()
	b := [1]byte{'x'}
	iov := [1]syscall.Iovec{confMakeIovec(b[:])}
	_, werr := confRawPwritev2(int(f.Fd()), uintptr(unsafe.Pointer(&iov[0])), 1, 0, flag)
	runtime.KeepAlive(&b)
	return !errors.Is(werr, syscall.EOPNOTSUPP) && !errors.Is(werr, syscall.ENOSYS)
}

func confProbeRawIOHostCaps(hostDir string) confRawIOHostCaps {
	var stfs syscall.Statfs_t
	_ = syscall.Statfs(hostDir, &stfs)
	const ext4SuperMagic = 0xef53
	return confRawIOHostCaps{
		hasRWFNoappend:  confProbeWriteRWF(hostDir, confRWFNoappend),
		hasRWFDontcache: confProbeWriteRWF(hostDir, confRWFDontcache),
		hasRWFNosignal:  confProbeWriteRWF(hostDir, confRWFNosignal),
		hasExt4Nowait:   stfs.Type == ext4SuperMagic,
		has4KBlocks:     stfs.Bsize == 4096,
	}
}

func confRawIOScalarAndPreadPart(baseDir string, add func(string, string)) {
	regPath := baseDir + "/scalar_reg"
	_ = os.WriteFile(regPath, []byte("abcdefgh"), 0o600)
	rwF, err := os.OpenFile(regPath, os.O_RDWR, 0)
	if err != nil {
		add("scalar.open", errClass(err))
		return
	}
	defer rwF.Close()
	rwFD := int(rwF.Fd())

	roF, _ := os.OpenFile(regPath, os.O_RDONLY, 0)
	defer roF.Close()
	woF, _ := os.OpenFile(regPath, os.O_WRONLY, 0)
	defer woF.Close()
	appF, _ := os.OpenFile(regPath, os.O_RDWR|os.O_APPEND, 0)
	defer appF.Close()
	opF, _ := os.OpenFile(regPath, confOPath, 0)
	defer opF.Close()
	dirF, _ := os.OpenFile(baseDir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer dirF.Close()
	closedFD := confClosedFD(baseDir)

	// Basic scalar READ/WRITE and PREAD64/PWRITE64 without moving f_pos on positional ops.
	var rbuf [4]byte
	nr1, er1 := confRawRead(rwFD, uintptr(unsafe.Pointer(&rbuf[0])), 4)
	wpayload := [2]byte{'X', 'Y'}
	nw1, ew1 := confRawPwrite64(rwFD, uintptr(unsafe.Pointer(&wpayload[0])), 2, 1)
	curAfterPwrite, _ := confRawLseek(rwFD, 0, io.SeekCurrent)
	var pbuf [6]byte
	np1, ep1 := confRawPread64(rwFD, uintptr(unsafe.Pointer(&pbuf[0])), 6, 0)
	curAfterPread, _ := confRawLseek(rwFD, 0, io.SeekCurrent)
	runtime.KeepAlive(&rbuf)
	runtime.KeepAlive(&wpayload)
	runtime.KeepAlive(&pbuf)
	add("scalar.rw_pread_pwrite", fmt.Sprintf("r=%d:%s:%s,pw=%d:%s@%d,pr=%d:%s:%s@%d",
		nr1, string(rbuf[:max(0, nr1)]), errClass(er1),
		nw1, errClass(ew1), curAfterPwrite,
		np1, string(pbuf[:max(0, np1)]), errClass(ep1), curAfterPread))

	// PWRITE64 on O_APPEND ignores offset, appends at EOF, and leaves f_pos unchanged.
	_, _ = confRawLseek(int(appF.Fd()), 2, io.SeekStart)
	appTail := [2]byte{'!', '?'}
	nApp, eApp := confRawPwrite64(int(appF.Fd()), uintptr(unsafe.Pointer(&appTail[0])), 2, 0)
	appPos, _ := confRawLseek(int(appF.Fd()), 0, io.SeekCurrent)
	fullAfterApp, _ := os.ReadFile(regPath)
	runtime.KeepAlive(&appTail)
	add("scalar.pwrite_o_append", fmt.Sprintf("%d:%s,pos=%d,body=%s", nApp, errClass(eApp), appPos, string(fullAfterApp)))

	// Positional negative offset precedes fdget (closed, -1, O_PATH).
	var one [1]byte
	_, ePrNegClosed := confRawPread64(closedFD, uintptr(unsafe.Pointer(&one[0])), 1, -1)
	_, ePwNegMinus1 := confRawPwrite64(-1, uintptr(unsafe.Pointer(&one[0])), 1, -5)
	_, ePrNegOPath := confRawPread64(int(opF.Fd()), uintptr(unsafe.Pointer(&one[0])), 1, -1)
	_, ePrOPath := confRawPread64(int(opF.Fd()), uintptr(unsafe.Pointer(&one[0])), 1, 0)
	_, eRdWO := confRawRead(int(woF.Fd()), uintptr(unsafe.Pointer(&one[0])), 1)
	_, eWrRO := confRawWrite(int(roF.Fd()), uintptr(unsafe.Pointer(&one[0])), 1)
	_, eWrDir := confRawWrite(int(dirF.Fd()), uintptr(unsafe.Pointer(&one[0])), 0)
	runtime.KeepAlive(&one)
	add("scalar.gate_order", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s",
		errClass(ePrNegClosed), errClass(ePwNegMinus1), errClass(ePrNegOPath),
		errClass(ePrOPath), errClass(eRdWO), errClass(eWrRO), errClass(eWrDir)))

	// Directory scalar READ returns EISDIR even for count == 0 and NULL buffer.
	_, eDirRd0 := confRawRead(int(dirF.Fd()), uintptr(unsafe.Pointer(&one[0])), 0)
	_, eDirRdNull0 := confRawRead(int(dirF.Fd()), 0, 0)
	_, eDirRdNull4 := confRawRead(int(dirF.Fd()), 0, 4)
	_, eDirPr0 := confRawPread64(int(dirF.Fd()), 0, 0, 0)
	negCountTag := "32bit"
	if unsafe.Sizeof(uintptr(0)) == 8 {
		negCnt := ^uintptr(0)
		_, eRegNegCnt := confRawRead(rwFD, uintptr(unsafe.Pointer(&one[0])), negCnt)
		_, eDirNegCnt := confRawRead(int(dirF.Fd()), uintptr(unsafe.Pointer(&one[0])), negCnt)
		_, eWONegCnt := confRawRead(int(woF.Fd()), uintptr(unsafe.Pointer(&one[0])), negCnt)
		negCountTag = fmt.Sprintf("%s/%s/%s", errClass(eRegNegCnt), errClass(eDirNegCnt), errClass(eWONegCnt))
	}
	runtime.KeepAlive(&one)
	add("scalar.dir_and_neg_count", fmt.Sprintf("%s/%s/%s/%s,neg=%s",
		errClass(eDirRd0), errClass(eDirRdNull0), errClass(eDirRdNull4), errClass(eDirPr0), negCountTag))

	// NULL buffer semantics on empty file, non-empty file, and /dev/null.
	emptyPath := baseDir + "/empty_reg"
	_ = os.WriteFile(emptyPath, nil, 0o600)
	emptyF, _ := os.OpenFile(emptyPath, os.O_RDWR, 0)
	defer emptyF.Close()
	nEmpRdNull, eEmpRdNull := confRawRead(int(emptyF.Fd()), 0, 4)
	_, eFullRdNull := confRawPread64(rwFD, 0, 4, 0)
	_, eFullWrNull := confRawPwrite64(rwFD, 0, 4, 0)
	devNullF, _ := os.OpenFile("/dev/null", os.O_RDWR, 0)
	defer devNullF.Close()
	nNullRd, eNullRd := confRawRead(int(devNullF.Fd()), 0, 4)
	nNullWr, eNullWr := confRawWrite(int(devNullF.Fd()), 0, 4)
	add("scalar.null_buf", fmt.Sprintf("emp=%d:%s,full=%s/%s,devnull=%d:%s/%d:%s",
		nEmpRdNull, errClass(eEmpRdNull), errClass(eFullRdNull), errClass(eFullWrNull),
		nNullRd, errClass(eNullRd), nNullWr, errClass(eNullWr)))

	// /proc seq_file vs boot_id and pipe positional ESPIPE + broken-pipe 0-byte write.
	procStatF, _ := os.Open("/proc/self/stat")
	defer procStatF.Close()
	var psBuf [8]byte
	nPS, ePSRd := confRawPread64(int(procStatF.Fd()), uintptr(unsafe.Pointer(&psBuf[0])), 8, 0)
	_, ePSPw := confRawPwrite64(int(procStatF.Fd()), uintptr(unsafe.Pointer(&psBuf[0])), 1, 0)
	_, ePSPw0 := syscall.Pwrite(int(procStatF.Fd()), nil, 0)
	bootF, _ := os.Open("/proc/sys/kernel/random/boot_id")
	defer bootF.Close()
	_, eBootPw := confRawPwrite64(int(bootF.Fd()), uintptr(unsafe.Pointer(&psBuf[0])), 1, 0)
	runtime.KeepAlive(&psBuf)

	pr, pw, _ := os.Pipe()
	defer pr.Close()
	defer pw.Close()
	_, ePipePreadOnWriter := confRawPread64(int(pw.Fd()), uintptr(unsafe.Pointer(&psBuf[0])), 1, 0)
	_, ePipePwriteOnReader := confRawPwrite64(int(pr.Fd()), uintptr(unsafe.Pointer(&psBuf[0])), 1, 0)
	_ = pr.Close()
	nBroken0, eBroken0 := confRawWrite(int(pw.Fd()), 0, 0)
	var b1 = [1]byte{'z'}
	_, eBroken1 := confRawWrite(int(pw.Fd()), uintptr(unsafe.Pointer(&b1[0])), 1)
	runtime.KeepAlive(&b1)
	add("scalar.proc_and_pipe", fmt.Sprintf("ps=%v:%s/%s/%s,boot=%s,pipe=%s/%s,brk=%d:%s/%s",
		nPS == 8, errClass(ePSRd), errClass(ePSPw), errClass(ePSPw0), errClass(eBootPw),
		errClass(ePipePreadOnWriter), errClass(ePipePwriteOnReader),
		nBroken0, errClass(eBroken0), errClass(eBroken1)))
}

func confRawIOVectoredAndRWFPart(baseDir string, caps confRawIOHostCaps, add func(string, string)) {
	vPath := baseDir + "/vec_reg"
	_ = os.WriteFile(vPath, []byte("0123456789"), 0o600)
	f, err := os.OpenFile(vPath, os.O_RDWR, 0)
	if err != nil {
		add("vec.open", errClass(err))
		return
	}
	defer f.Close()
	fd := int(f.Fd())

	roF, _ := os.OpenFile(vPath, os.O_RDONLY, 0)
	defer roF.Close()
	woF, _ := os.OpenFile(vPath, os.O_WRONLY, 0)
	defer woF.Close()
	dirF, _ := os.OpenFile(baseDir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer dirF.Close()
	closedFD := confClosedFD(baseDir)

	// Multi-segment WRITEV + READV + PREADV + PWRITEV.
	w0, w1, w2 := []byte("AB"), []byte{}, []byte("CDE")
	wIovs := []syscall.Iovec{confMakeIovec(w0), confMakeIovec(w1), confMakeIovec(w2)}
	nw, ew := confRawWritev(fd, confIovsAddr(wIovs), len(wIovs))
	_, _ = confRawLseek(fd, 0, io.SeekStart)
	r0, r1 := make([]byte, 3), make([]byte, 4)
	rIovs := []syscall.Iovec{confMakeIovec(r0), confMakeIovec(r1)}
	nr, er := confRawReadv(fd, confIovsAddr(rIovs), len(rIovs))
	pwSeg := []byte("xy")
	pwIov := []syscall.Iovec{confMakeIovec(pwSeg)}
	npw, epw := confRawPwritev(fd, confIovsAddr(pwIov), 1, 2)
	pr0, pr1 := make([]byte, 2), make([]byte, 3)
	prIovs := []syscall.Iovec{confMakeIovec(pr0), confMakeIovec(pr1)}
	npr, epr := confRawPreadv(fd, confIovsAddr(prIovs), 2, 1)
	runtime.KeepAlive(w0)
	runtime.KeepAlive(w2)
	runtime.KeepAlive(r0)
	runtime.KeepAlive(r1)
	runtime.KeepAlive(pwSeg)
	runtime.KeepAlive(pr0)
	runtime.KeepAlive(pr1)
	add("vec.basic", fmt.Sprintf("wv=%d:%s,rv=%d:%s:%s|%s,pwv=%d:%s,prv=%d:%s:%s|%s",
		nw, errClass(ew), nr, errClass(er), string(r0), string(r1),
		npw, errClass(epw), npr, errClass(epr), string(pr0), string(pr1)))

	// PREADV2 / PWRITEV2 off == -1 stream mode (including 64-bit pos_h == 0) vs off < -1 EINVAL before fdget.
	sBuf := []byte("ZZ")
	sIov := []syscall.Iovec{confMakeIovec(sBuf)}
	_, _ = confRawLseek(fd, 1, io.SeekStart)
	nsw, esw := confRawPwritev2(fd, confIovsAddr(sIov), 1, -1, confRWFHipri|confRWFSync|confRWFDsync)
	posAfterSW, _ := confRawLseek(fd, 0, io.SeekCurrent)
	srBuf := make([]byte, 3)
	srIov := []syscall.Iovec{confMakeIovec(srBuf)}
	nsr, esr := confRawPreadv2(fd, confIovsAddr(srIov), 1, -1, confRWFHipri)
	posAfterSR, _ := confRawLseek(fd, 0, io.SeekCurrent)
	_, eNeg2Closed := confRawPreadv2(closedFD, confIovsAddr(srIov), 1, -2, 0)
	_, ePrvNeg1Closed := confRawPreadv(closedFD, confIovsAddr(srIov), 1, -1)
	hiZeroTag := "32bit"
	if unsafe.Sizeof(uintptr(0)) == 8 {
		preadv2Trap, _, _, _, _, _, _, _ := confTrapRawIOFamily()
		r1, _, eHi0 := syscall.Syscall6(preadv2Trap, uintptr(fd), confIovsAddr(srIov), 1, ^uintptr(0), 0, 0)
		hiZeroTag = fmt.Sprintf("%d:%s", int(r1), errClass(confErrnoErr(eHi0)))
	}
	runtime.KeepAlive(sBuf)
	runtime.KeepAlive(srBuf)
	add("vec.stream_and_off_gate", fmt.Sprintf("sw=%d:%s@%d,sr=%d:%s:%s@%d,neg=%s/%s,hi0=%s",
		nsw, errClass(esw), posAfterSW, nsr, errClass(esr), string(srBuf), posAfterSR,
		errClass(eNeg2Closed), errClass(ePrvNeg1Closed), hiZeroTag))

	// Error precedences: pipe positional ESPIPE > direction EBADF > iovcnt EINVAL > flags EOPNOTSUPP.
	pr, pw, _ := os.Pipe()
	defer pr.Close()
	defer pw.Close()
	_, ePipePosBadAll := confRawPreadv2(int(pw.Fd()), 0, -5, 0, confRWFUnknown)
	_, eDirBadIovcntOnRO := confRawPwritev2(int(roF.Fd()), 0, -5, 0, confRWFUnknown)
	_, eBadIovcntNeg := confRawReadv(fd, 0, -1)
	_, eBadIovcnt1025 := confRawReadv(fd, 0, 1025)
	_, eNullIovPtr := confRawReadv(fd, 0, 2)
	oneB := make([]byte, 1)
	var negLenIov syscall.Iovec
	negLenIov.Base = &oneB[0]
	negLenIov.SetLen(-1)
	_, eNegLenIov := confRawReadv(fd, uintptr(unsafe.Pointer(&negLenIov)), 1)
	var clampIovs [8]syscall.Iovec
	for i := range clampIovs {
		clampIovs[i].Base = &oneB[0]
		clampIovs[i].SetLen(0x40000000)
	}
	empF, _ := os.Open(baseDir + "/empty_reg")
	defer empF.Close()
	nClampEmp, eClampEmp := confRawReadv(int(empF.Fd()), uintptr(unsafe.Pointer(&clampIovs[0])), len(clampIovs))
	_, ePosOverflow := confRawPread64(fd, uintptr(unsafe.Pointer(&oneB[0])), 5, 1<<63-1)
	_, eWPosOverflow := confRawPwrite64(fd, uintptr(unsafe.Pointer(&oneB[0])), 5, 1<<63-1)
	_, eWNullOverflow := confRawPwrite64(fd, 0, 5, 1<<63-1)
	appOvIov := [1]syscall.Iovec{confMakeIovec(oneB)}
	_, eWAppOverflow := confRawPwritev2(fd, uintptr(unsafe.Pointer(&appOvIov[0])), 1, 1<<63-1, confRWFAppend)
	runtime.KeepAlive(&appOvIov)
	protNoneTag := "32bit"
	if unsafe.Sizeof(uintptr(0)) == 8 {
		pn, pnErr := syscall.Mmap(-1, 0, 4096, syscall.PROT_NONE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
		if pnErr == nil {
			dnF, _ := os.OpenFile("/dev/null", os.O_WRONLY, 0)
			nDN, eDN := syscall.Write(int(dnF.Fd()), pn)
			_ = dnF.Close()
			pnIov := [1]syscall.Iovec{confMakeIovec(pn)}
			_, ePNRWF := confRawPwritev2(fd, uintptr(unsafe.Pointer(&pnIov[0])), 1, 0, confRWFUnknown)
			_ = syscall.Munmap(pn)
			protNoneTag = fmt.Sprintf("%d:%s/%s", nDN, errClass(eDN), errClass(ePNRWF))
		}
	}
	add("vec.precedence_and_bounds", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%d:%s/%s/%s/%s/%s/%s",
		errClass(ePipePosBadAll), errClass(eDirBadIovcntOnRO),
		errClass(eBadIovcntNeg), errClass(eBadIovcnt1025), errClass(eNullIovPtr),
		errClass(eNegLenIov), nClampEmp, errClass(eClampEmp),
		errClass(ePosOverflow), errClass(eWPosOverflow), errClass(eWNullOverflow), errClass(eWAppOverflow), protNoneTag))

	// Zero-byte vectored rules on directories and broken pipes.
	var zeroIov syscall.Iovec
	nDir0Cnt, eDir0Cnt := confRawPreadv2(int(dirF.Fd()), 0, 0, 0, confRWFUnknown)
	nDir0Len, eDir0Len := confRawPreadv2(int(dirF.Fd()), uintptr(unsafe.Pointer(&zeroIov)), 1, 0, confRWFUnknown)
	oneIov := []syscall.Iovec{confMakeIovec(oneB)}
	_, eDir1Hipri := confRawPreadv2(int(dirF.Fd()), confIovsAddr(oneIov), 1, 0, confRWFHipri)
	_, eDir1Sync := confRawPreadv2(int(dirF.Fd()), confIovsAddr(oneIov), 1, 0, confRWFSync)

	// Pipe stream PREADV2/PWRITEV2 (off == -1), RWF_NOWAIT EAGAIN (including full-pipe NULL Base), and broken-pipe 0-byte WRITEV.
	_, ePipeNowaitEmpty := confRawPreadv2(int(pr.Fd()), confIovsAddr(oneIov), 1, -1, confRWFNowait)
	pMsg := []byte("pi")
	pMsgIov := []syscall.Iovec{confMakeIovec(pMsg)}
	nPW, ePW := confRawPwritev2(int(pw.Fd()), confIovsAddr(pMsgIov), 1, -1, 0)
	pOut := make([]byte, 2)
	pOutIov := []syscall.Iovec{confMakeIovec(pOut)}
	nPR, ePR := confRawPreadv2(int(pr.Fd()), confIovsAddr(pOutIov), 1, -1, confRWFNowait)
	fullPR, fullPW, _ := os.Pipe()
	fillChunk := bytes.Repeat([]byte{'f'}, 4096)
	fillIov := [1]syscall.Iovec{confMakeIovec(fillChunk)}
	for {
		_, efw := confRawPwritev2(int(fullPW.Fd()), uintptr(unsafe.Pointer(&fillIov[0])), 1, -1, confRWFNowait)
		if efw != nil {
			break
		}
	}
	var nullPipeIov syscall.Iovec
	nullPipeIov.SetLen(4)
	_, eFullNullNowait := confRawPwritev2(int(fullPW.Fd()), uintptr(unsafe.Pointer(&nullPipeIov)), 1, -1, confRWFNowait)
	_ = fullPR.Close()
	_ = fullPW.Close()
	runtime.KeepAlive(fillChunk)
	_ = pr.Close()
	nBrkV0, eBrkV0 := confRawPwritev2(int(pw.Fd()), uintptr(unsafe.Pointer(&zeroIov)), 1, -1, confRWFUnknown)
	_, eBrkV1 := confRawPwritev2(int(pw.Fd()), confIovsAddr(pMsgIov), 1, -1, 0)
	runtime.KeepAlive(oneB)
	runtime.KeepAlive(pMsg)
	runtime.KeepAlive(pOut)
	add("vec.zero_dir_and_pipe", fmt.Sprintf("dir=%d:%s/%d:%s/%s/%s,pipe=%s/%s/%d:%s/%d:%s:%s,brk=%d:%s/%s",
		nDir0Cnt, errClass(eDir0Cnt), nDir0Len, errClass(eDir0Len),
		errClass(eDir1Hipri), errClass(eDir1Sync),
		errClass(ePipeNowaitEmpty), errClass(eFullNullNowait), nPW, errClass(ePW), nPR, errClass(ePR), string(pOut),
		nBrkV0, errClass(eBrkV0), errClass(eBrkV1)))

	// Mid-vector NULL Base partial transfer vs index-0 NULL Base EFAULT.
	goodSeg := []byte("OK")
	var badSeg syscall.Iovec
	badSeg.SetLen(3)
	midNullWrite := []syscall.Iovec{confMakeIovec(goodSeg), badSeg}
	nMidW, eMidW := confRawPwritev(fd, confIovsAddr(midNullWrite), 2, 0)
	firstNull := []syscall.Iovec{badSeg, confMakeIovec(goodSeg)}
	_, eFirstW := confRawPwritev(fd, confIovsAddr(firstNull), 2, 0)
	rdGood := make([]byte, 2)
	midNullRead := []syscall.Iovec{confMakeIovec(rdGood), badSeg}
	nMidR, eMidR := confRawPreadv(fd, confIovsAddr(midNullRead), 2, 0)
	_, eFirstR := confRawPreadv(fd, confIovsAddr([]syscall.Iovec{badSeg}), 1, 0)
	runtime.KeepAlive(goodSeg)
	runtime.KeepAlive(rdGood)
	add("vec.mid_null_iov", fmt.Sprintf("w=%d:%s/%s,r=%d:%s:%s/%s",
		nMidW, errClass(eMidW), errClass(eFirstW),
		nMidR, errClass(eMidR), string(rdGood), errClass(eFirstR)))

	// RWF_APPEND / RWF_NOAPPEND / RWF_ATOMIC / unknown flags / RWF_NOWAIT.
	appPath := baseDir + "/rwf_append"
	_ = os.WriteFile(appPath, []byte("base"), 0o600)
	regRW, _ := os.OpenFile(appPath, os.O_RDWR, 0)
	defer regRW.Close()
	_, _ = confRawLseek(int(regRW.Fd()), 1, io.SeekStart)
	tail1 := []byte("+1")
	t1Iov := []syscall.Iovec{confMakeIovec(tail1)}
	nApPos, eApPos := confRawPwritev2(int(regRW.Fd()), confIovsAddr(t1Iov), 1, 0, confRWFAppend)
	posApPos, _ := confRawLseek(int(regRW.Fd()), 0, io.SeekCurrent)
	tail2 := []byte("+2")
	t2Iov := []syscall.Iovec{confMakeIovec(tail2)}
	nApStr, eApStr := confRawPwritev2(int(regRW.Fd()), confIovsAddr(t2Iov), 1, -1, confRWFAppend)
	posApStr, _ := confRawLseek(int(regRW.Fd()), 0, io.SeekCurrent)

	noappTag := "skip"
	if caps.hasRWFNoappend {
		appH, _ := os.OpenFile(appPath, os.O_RDWR|os.O_APPEND, 0)
		defer appH.Close()
		_, _ = confRawLseek(int(appH.Fd()), 2, io.SeekStart)
		ov := []byte("NO")
		ovIov := []syscall.Iovec{confMakeIovec(ov)}
		nNA, eNA := confRawPwritev2(int(appH.Fd()), confIovsAddr(ovIov), 1, 0, confRWFNoappend)
		posNA, _ := confRawLseek(int(appH.Fd()), 0, io.SeekCurrent)
		_, eBoth := confRawPwritev2(int(appH.Fd()), confIovsAddr(ovIov), 1, 0, confRWFAppend|confRWFNoappend)
		bodyNA, _ := os.ReadFile(appPath)
		runtime.KeepAlive(ov)
		noappTag = fmt.Sprintf("%d:%s@%d,both=%s,body=%s", nNA, errClass(eNA), posNA, errClass(eBoth), string(bodyNA))
	}
	_, eAtomic := confRawPwritev2(int(regRW.Fd()), confIovsAddr(t1Iov), 1, 0, confRWFAtomic)
	_, eUnk := confRawPreadv2(int(regRW.Fd()), confIovsAddr(t1Iov), 1, 0, confRWFUnknown)

	dontcacheTag := "skip"
	if caps.hasRWFDontcache {
		_, eDC := confRawPwritev2(int(regRW.Fd()), confIovsAddr(t1Iov), 1, 0, confRWFDontcache)
		dontcacheTag = errClass(eDC)
	}
	nosigTag := "skip"
	if caps.hasRWFNosignal {
		_, eNS := confRawPwritev2(int(regRW.Fd()), confIovsAddr(t1Iov), 1, 0, confRWFNosignal)
		nosigTag = errClass(eNS)
	}

	devNullF, _ := os.OpenFile("/dev/null", os.O_RDWR, 0)
	defer devNullF.Close()
	_, eNullNW := confRawPwritev2(int(devNullF.Fd()), confIovsAddr(t1Iov), 1, 0, confRWFNowait)
	diskNWTag := "non-ext4"
	if caps.hasExt4Nowait {
		nwOut := make([]byte, 2)
		nwIov := []syscall.Iovec{confMakeIovec(nwOut)}
		_, eDiskRNW := confRawPreadv2(int(regRW.Fd()), confIovsAddr(nwIov), 1, 0, confRWFNowait)
		_, eDiskWNW := confRawPwritev2(int(regRW.Fd()), confIovsAddr(t1Iov), 1, 0, confRWFNowait)
		runtime.KeepAlive(nwOut)
		diskNWTag = fmt.Sprintf("r=%s,w=%s", errClass(eDiskRNW), errClass(eDiskWNW))
	}
	runtime.KeepAlive(tail1)
	runtime.KeepAlive(tail2)
	add("vec.rwf_flags", fmt.Sprintf("ap=%d:%s@%d/%d:%s@%d,noap=%s,at=%s,unk=%s,dc=%s,ns=%s,nw=%s/%s",
		nApPos, errClass(eApPos), posApPos, nApStr, errClass(eApStr), posApStr,
		noappTag, errClass(eAtomic), errClass(eUnk), dontcacheTag, nosigTag, errClass(eNullNW), diskNWTag))
}

func confRawIOGetdentsPart(baseDir string, add func(string, string)) {
	dPath := baseDir + "/gd_dir"
	_ = os.MkdirAll(dPath+"/d", 0o755)
	_ = os.WriteFile(dPath+"/f", []byte("hi"), 0o600)
	_ = os.Symlink("f", dPath+"/s")
	_ = syscall.Mknod(dPath+"/p", syscall.S_IFIFO|0o600, 0)

	var stSelf, stParent syscall.Stat_t
	_ = syscall.Lstat(dPath, &stSelf)
	_ = syscall.Lstat(baseDir, &stParent)

	df, err := os.OpenFile(dPath, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		add("getdents.open", errClass(err))
		return
	}
	defer df.Close()
	dfd := int(df.Fd())

	// Full listing with relative inode verification and d_type accuracy.
	var rawBuf [512]byte
	nAll, eAll := confRawGetdents64(dfd, uintptr(unsafe.Pointer(&rawBuf[0])), len(rawBuf))
	ents, ok := confParseDirents64(rawBuf[:max(0, nAll)])
	var summary []string
	for _, ent := range ents {
		var inoMatch bool
		switch ent.Name {
		case ".":
			inoMatch = ent.Ino == stSelf.Ino
		case "..":
			inoMatch = ent.Ino == stParent.Ino
		default:
			var cst syscall.Stat_t
			if syscall.Lstat(dPath+"/"+ent.Name, &cst) == nil {
				inoMatch = ent.Ino == cst.Ino
			}
		}
		summary = append(summary, fmt.Sprintf("%s:t=%d:ino=%v", ent.Name, ent.Type, inoMatch))
	}
	slices.Sort(summary)
	nEOF, eEOF := confRawGetdents64(dfd, 0, 64)
	nEOFZero, eEOFZero := confRawGetdents64(dfd, 0, 0)
	runtime.KeepAlive(&rawBuf)
	add("getdents.full_and_eof", fmt.Sprintf("err=%s,ok=%v,ents=%s,eof=%d:%s/%d:%s",
		errClass(eAll), ok, strings.Join(summary, ","), nEOF, errClass(eEOF), nEOFZero, errClass(eEOFZero)))

	// Rewind + 23-byte EINVAL vs 24-byte one-record streaming + d_off LSEEK resume.
	_, _ = confRawLseek(dfd, 0, io.SeekStart)
	var b24 [24]byte
	_, eShort23 := confRawGetdents64(dfd, uintptr(unsafe.Pointer(&b24[0])), 23)
	_, eZeroCnt := confRawGetdents64(dfd, uintptr(unsafe.Pointer(&b24[0])), 0)
	_, eNegCnt := confRawGetdents64(dfd, uintptr(unsafe.Pointer(&b24[0])), -4)
	_, eNullStart := confRawGetdents64(dfd, 0, 64)

	var streamed []string
	var savedOff int64
	for step := 0; ; step++ {
		n1, e1 := confRawGetdents64(dfd, uintptr(unsafe.Pointer(&b24[0])), 24)
		if e1 != nil || n1 == 0 {
			add("getdents.stream_end", fmt.Sprintf("steps=%d,n=%d,err=%s", step, n1, errClass(e1)))
			break
		}
		rec, rok := confParseDirents64(b24[:n1])
		if !rok || len(rec) != 1 {
			add("getdents.stream_bad", fmt.Sprintf("step=%d,n=%d,ok=%v", step, n1, rok))
			break
		}
		if step == 1 {
			savedOff = rec[0].Off
		}
		streamed = append(streamed, rec[0].Name)
	}
	slices.Sort(streamed)
	_, _ = confRawLseek(dfd, savedOff, io.SeekStart)
	var remBuf [256]byte
	nRem, eRem := confRawGetdents64(dfd, uintptr(unsafe.Pointer(&remBuf[0])), len(remBuf))
	remEnts, _ := confParseDirents64(remBuf[:max(0, nRem)])
	runtime.KeepAlive(&b24)
	runtime.KeepAlive(&remBuf)
	add("getdents.short_and_resume", fmt.Sprintf("short=%s/%s/%s/%s,stream=%s,rem=%d:%s",
		errClass(eShort23), errClass(eZeroCnt), errClass(eNegCnt), errClass(eNullStart),
		strings.Join(streamed, ","), len(remEnts), errClass(eRem)))

	// Shared open description across dup + Readdirnames + Seek(0, SeekStart).
	dupFD, _ := syscall.Dup(dfd)
	defer syscall.Close(dupFD)
	_, _ = df.Seek(0, io.SeekStart)
	namesAll, eNamesAll := df.Readdirnames(-1)
	slices.Sort(namesAll)
	nDupEOF, eDupEOF := confRawGetdents64(dupFD, uintptr(unsafe.Pointer(&rawBuf[0])), len(rawBuf))
	_, _ = df.Seek(0, io.SeekStart)
	nDupRestart, eDupRestart := confRawGetdents64(dupFD, uintptr(unsafe.Pointer(&rawBuf[0])), len(rawBuf))
	restEnts, _ := confParseDirents64(rawBuf[:max(0, nDupRestart)])
	add("getdents.shared_cursor", fmt.Sprintf("names=%s:%s,eof=%d:%s,re=%d:%s",
		strings.Join(namesAll, ","), errClass(eNamesAll),
		nDupEOF, errClass(eDupEOF), len(restEnts), errClass(eDupRestart)))

	// Error precedence: O_PATH EBADF, non-dir ENOTDIR (even with cnt <= 0), unlinked dir ENOENT, /proc/self/fd.
	opDir, _ := os.OpenFile(dPath, confOPath|syscall.O_DIRECTORY, 0)
	defer opDir.Close()
	_, eOPDir := confRawGetdents64(int(opDir.Fd()), 0, 0)
	regF, _ := os.Open(dPath + "/f")
	defer regF.Close()
	_, eRegNotDir := confRawGetdents64(int(regF.Fd()), 0, 0)
	pr, pw, _ := os.Pipe()
	defer pr.Close()
	defer pw.Close()
	_, ePipeNotDir := confRawGetdents64(int(pr.Fd()), 0, 0)
	pStat, _ := os.Open("/proc/self/stat")
	defer pStat.Close()
	_, eProcRegNotDir := confRawGetdents64(int(pStat.Fd()), 0, 0)

	unlPath := baseDir + "/gd_unlinked"
	_ = os.Mkdir(unlPath, 0o755)
	unlF, _ := os.OpenFile(unlPath, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer unlF.Close()
	_ = syscall.Rmdir(unlPath)
	_, eUnlinked := confRawGetdents64(int(unlF.Fd()), uintptr(unsafe.Pointer(&rawBuf[0])), len(rawBuf))
	_, eUnlinkedZero := confRawGetdents64(int(unlF.Fd()), 0, 0)

	procFDF, _ := os.OpenFile("/proc/self/fd", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer procFDF.Close()
	var pfdBuf [2048]byte
	var hasDot, hasDotDot, hasRegFD, allNonZeroIno = false, false, false, true
	for {
		npfd, epfd := confRawGetdents64(int(procFDF.Fd()), uintptr(unsafe.Pointer(&pfdBuf[0])), len(pfdBuf))
		if epfd != nil || npfd == 0 {
			break
		}
		pEnts, pok := confParseDirents64(pfdBuf[:npfd])
		if !pok {
			allNonZeroIno = false
			break
		}
		for _, pe := range pEnts {
			if pe.Ino == 0 {
				allNonZeroIno = false
			}
			if pe.Name == "." && pe.Type == syscall.DT_DIR {
				hasDot = true
			}
			if pe.Name == ".." && pe.Type == syscall.DT_DIR {
				hasDotDot = true
			}
			if pe.Name == fmt.Sprintf("%d", regF.Fd()) && pe.Type == syscall.DT_LNK {
				hasRegFD = true
			}
		}
	}
	runtime.KeepAlive(&pfdBuf)
	add("getdents.errors_and_procfd", fmt.Sprintf("%s/%s/%s/%s/%s/%s,pfd=%v/%v/%v/%v",
		errClass(eOPDir), errClass(eRegNotDir), errClass(ePipeNotDir), errClass(eProcRegNotDir), errClass(eUnlinked), errClass(eUnlinkedZero),
		hasDot, hasDotDot, hasRegFD, allNonZeroIno))
}

func confRawIOSeekTruncateFadvisePart(baseDir string, caps confRawIOHostCaps, add func(string, string)) {
	// 1. LSEEK across SEEK_SET/CUR/END/DATA/HOLE, /dev/null, /proc, and pipes.
	spPath := baseDir + "/sparse_seek"
	spF, err := os.OpenFile(spPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		add("seek.open", errClass(err))
		return
	}
	defer spF.Close()
	spFD := int(spF.Fd())
	_ = confRawFtruncate(spFD, 24576)
	blkTag := []byte("DATA")
	_, _ = confRawPwrite64(spFD, uintptr(unsafe.Pointer(&blkTag[0])), uintptr(len(blkTag)), 0)
	_, _ = confRawPwrite64(spFD, uintptr(unsafe.Pointer(&blkTag[0])), uintptr(len(blkTag)), 16384)
	runtime.KeepAlive(blkTag)

	sSet, eSet := confRawLseek(spFD, 100, io.SeekStart)
	sCur, eCur := confRawLseek(spFD, 25, io.SeekCurrent)
	sEnd, eEnd := confRawLseek(spFD, -76, io.SeekEnd)
	_, eNeg := confRawLseek(spFD, -1, io.SeekStart)
	_, eBadWhence := confRawLseek(spFD, 0, 99)

	sparseTag := "non4k"
	if caps.has4KBlocks {
		var parts []string
		for _, probeOff := range []int64{-1, 0, 2000, 4096, 8192, 16384, 20480, 24576} {
			dPos, dErr := confRawLseek(spFD, probeOff, confSeekData)
			hPos, hErr := confRawLseek(spFD, probeOff, confSeekHole)
			parts = append(parts, fmt.Sprintf("%d->d(%d:%s)h(%d:%s)", probeOff, dPos, errClass(dErr), hPos, errClass(hErr)))
		}
		sparseTag = strings.Join(parts, ";")
	}

	devNullF, _ := os.OpenFile("/dev/null", os.O_RDWR, 0)
	defer devNullF.Close()
	dnD, eDnD := confRawLseek(int(devNullF.Fd()), 50, confSeekData)
	dnH, eDnH := confRawLseek(int(devNullF.Fd()), 50, confSeekHole)
	_, eDnBad := confRawLseek(int(devNullF.Fd()), 0, 5)

	pStat, _ := os.Open("/proc/self/stat")
	defer pStat.Close()
	_, ePSData := confRawLseek(int(pStat.Fd()), 0, confSeekData)
	bootF, _ := os.Open("/proc/sys/kernel/random/boot_id")
	defer bootF.Close()
	_, eBootData := confRawLseek(int(bootF.Fd()), 0, confSeekData)
	pFDF, _ := os.OpenFile("/proc/self/fd", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer pFDF.Close()
	_, ePFDData := confRawLseek(int(pFDF.Fd()), 0, confSeekData)

	pr, pw, _ := os.Pipe()
	defer pr.Close()
	defer pw.Close()
	_, ePipeSet := confRawLseek(int(pr.Fd()), 0, io.SeekStart)
	_, ePipeHole := confRawLseek(int(pr.Fd()), 0, confSeekHole)
	_, ePipeBadW := confRawLseek(int(pr.Fd()), 0, 5)
	_, ePipeNegW := confRawLseek(int(pr.Fd()), 0, -1)
	goSeekErrOff, goSeekErr := syscall.Seek(-1, 0, io.SeekStart)

	add("seek.all", fmt.Sprintf("basic=%d:%s/%d:%s/%d:%s/%s/%s,sp=%s,dn=%d:%s/%d:%s/%s,proc=%s/%s/%s,pipe=%s/%s/%s/%s,goseek=%d:%s",
		sSet, errClass(eSet), sCur, errClass(eCur), sEnd, errClass(eEnd), errClass(eNeg), errClass(eBadWhence),
		sparseTag, dnD, errClass(eDnD), dnH, errClass(eDnH), errClass(eDnBad),
		errClass(ePSData), errClass(eBootData), errClass(ePFDData),
		errClass(ePipeSet), errClass(ePipeHole), errClass(ePipeBadW), errClass(ePipeNegW),
		goSeekErrOff, errClass(goSeekErr)))

	// 2. TRUNCATE* and FTRUNCATE* gates and size transitions.
	trPath := baseDir + "/trunc_reg"
	_ = os.WriteFile(trPath, []byte("hello world"), 0o600)
	eTrShrink := confRawTruncate(confRawCStr(trPath), 5)
	b5, _ := os.ReadFile(trPath)
	eTrGrow := confRawTruncate(confRawCStr(trPath), 8)
	b8, _ := os.ReadFile(trPath)
	eTrNegNull := confRawTruncate(nil, -1)
	eTrPosNull := confRawTruncate(nil, 0)
	eTrDir := confRawTruncate(confRawCStr(baseDir), 0)
	eTrDevNull := confRawTruncate(confRawCStr("/dev/null"), 0)
	eTrProcDir := confRawTruncate(confRawCStr("/proc"), 0)
	eTrProcReg := confRawTruncate(confRawCStr("/proc/self/stat"), 0)
	eTrProcNS := confRawTruncate(confRawCStr("/proc/self/ns/pid"), 0)
	opPM, _ := os.OpenFile("/proc/mounts", confOPath|syscall.O_NOFOLLOW, 0)
	eTrProcSymFD := confRawTruncate(confRawCStr(fmt.Sprintf("/proc/self/fd/%d", opPM.Fd())), 0)
	_ = opPM.Close()

	opReg, _ := os.OpenFile(trPath, confOPath, 0)
	defer opReg.Close()
	roReg, _ := os.OpenFile(trPath, os.O_RDONLY, 0)
	defer roReg.Close()
	eFtrNegMinus1 := confRawFtruncate(-1, -1)
	eFtrNegOPath := confRawFtruncate(int(opReg.Fd()), -1)
	eFtrPosOPath := confRawFtruncate(int(opReg.Fd()), 0)
	eFtrRO := confRawFtruncate(int(roReg.Fd()), 0)
	eFtrPipe := confRawFtruncate(int(pw.Fd()), 0)
	eFtrDevNull := confRawFtruncate(int(devNullF.Fd()), 0)
	add("truncate.all", fmt.Sprintf("tr=%s:%q/%s:%x/%s/%s/%s/%s/%s/%s/%s/%s,ftr=%s/%s/%s/%s/%s/%s",
		errClass(eTrShrink), string(b5), errClass(eTrGrow), b8,
		errClass(eTrNegNull), errClass(eTrPosNull), errClass(eTrDir), errClass(eTrDevNull),
		errClass(eTrProcDir), errClass(eTrProcReg), errClass(eTrProcNS), errClass(eTrProcSymFD),
		errClass(eFtrNegMinus1), errClass(eFtrNegOPath), errClass(eFtrPosOPath), errClass(eFtrRO), errClass(eFtrPipe), errClass(eFtrDevNull)))

	// 3. FADVISE64* gates and valid descriptor classes.
	dontNeed, noReuse, badAdvice := confFadviseConsts()
	closedFD := confClosedFD(baseDir)
	eFaClosed := confRawFadvise64(closedFD, 0, 0, 0)
	eFaOPath := confRawFadvise64(int(opReg.Fd()), 0, 0, 0)
	eFaPipeBeforeBad := confRawFadvise64(int(pr.Fd()), -5, -5, 99)
	eFaBadAdv := confRawFadvise64(spFD, -5, -5, badAdvice)
	eFaNegOff := confRawFadvise64(spFD, -1, 0, 0)
	eFaNegLen := confRawFadvise64(spFD, 0, -1, 0)
	eFaDontNeed := confRawFadvise64(spFD, 0, 0, dontNeed)
	eFaNoReuse := confRawFadvise64(spFD, 0, 4096, noReuse)
	woReg, _ := os.OpenFile(trPath, os.O_WRONLY, 0)
	defer woReg.Close()
	dirF, _ := os.OpenFile(baseDir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer dirF.Close()
	eFaWO := confRawFadvise64(int(woReg.Fd()), 0, 0, dontNeed)
	eFaDir := confRawFadvise64(int(dirF.Fd()), 0, 0, dontNeed)
	eFaDevNull := confRawFadvise64(int(devNullF.Fd()), 0, 0, dontNeed)
	eFaProc := confRawFadvise64(int(pStat.Fd()), 0, 0, dontNeed)
	add("fadvise.all", fmt.Sprintf("%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s/%s",
		errClass(eFaClosed), errClass(eFaOPath), errClass(eFaPipeBeforeBad),
		errClass(eFaBadAdv), errClass(eFaNegOff), errClass(eFaNegLen),
		errClass(eFaDontNeed), errClass(eFaNoReuse),
		errClass(eFaWO), errClass(eFaDir), errClass(eFaDevNull), errClass(eFaProc)))
}

func runRawIOSuite(baseDir string, caps confRawIOHostCaps) []string {
	var rows []string
	add := func(k, v string) { rows = append(rows, k+"="+v) }
	confRawIOScalarAndPreadPart(baseDir, add)
	confRawIOVectoredAndRWFPart(baseDir, caps, add)
	confRawIOGetdentsPart(baseDir, add)
	confRawIOSeekTruncateFadvisePart(baseDir, caps, add)
	return rows
}

func TestDSTConformanceRawIO(t *testing.T) {
	hostDir := t.TempDir()
	t.Cleanup(func() { restoreTreePerms(hostDir) })
	caps := confProbeRawIOHostCaps(hostDir)
	hostRows := runRawIOSuite(hostDir, caps)

	var simRows []string
	simulation.Run(1, func() {
		const simBase = "/tmp/conf_raw_io"
		if err := os.MkdirAll(simBase, 0o755); err != nil {
			t.Fatalf("MkdirAll simBase: %v", err)
		}
		simRows = runRawIOSuite(simBase, caps)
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

func confReadDirentMap(fd int) (map[string]confDirent64, error) {
	out := make(map[string]confDirent64)
	var buf [1024]byte
	for {
		n, err := confRawGetdents64(fd, uintptr(unsafe.Pointer(&buf[0])), len(buf))
		runtime.KeepAlive(&buf)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return out, nil
		}
		ents, ok := confParseDirents64(buf[:n])
		if !ok {
			return nil, syscall.EINVAL
		}
		for _, e := range ents {
			out[e.Name] = e
		}
	}
}

func runRawIOMountGetdentsScenario(base string) []string {
	var rows []string
	add := func(k, v string) { rows = append(rows, k+"="+v) }

	subMP := base + "/sub_mp"
	srcParent := base + "/src_parent"
	srcSub := srcParent + "/src_sub"
	bindMP := base + "/bind_mp"
	mntRO := base + "/mnt_ro"
	sbRO := base + "/sb_ro"
	for _, d := range []string{subMP, srcSub, bindMP, mntRO, sbRO} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return []string{"mkdir:" + errClass(err)}
		}
	}

	var stBase, stCoveredMP, stSrcParent, stSrcSub syscall.Stat_t
	_ = syscall.Lstat(base, &stBase)
	_ = syscall.Lstat(subMP, &stCoveredMP)
	_ = syscall.Lstat(srcParent, &stSrcParent)
	_ = syscall.Lstat(srcSub, &stSrcSub)

	// Mount tmpfs onto subMP and create a file inside tmpfs.
	if err := syscall.Mount("tmpfs", subMP, "tmpfs", 0, ""); err != nil {
		return []string{"mount.sub:" + errClass(err)}
	}
	defer syscall.Unmount(subMP, syscall.MNT_DETACH)
	_ = os.WriteFile(subMP+"/tf", []byte("tmpfs-data"), 0o600)
	_ = os.Chmod(subMP+"/tf", 0o600)
	_ = os.WriteFile(subMP+"/ro400", []byte("ro"), 0o400)
	_ = os.Chmod(subMP+"/ro400", 0o400)

	var stTmpfsRoot syscall.Stat_t
	_ = syscall.Stat(subMP, &stTmpfsRoot)

	// Bind-mount srcParent/srcSub onto bindMP.
	_ = os.WriteFile(srcSub+"/bf", []byte("bind"), 0o600)
	if err := syscall.Mount(srcSub, bindMP, "", syscall.MS_BIND, ""); err != nil {
		return []string{"mount.bind:" + errClass(err)}
	}
	defer syscall.Unmount(bindMP, syscall.MNT_DETACH)

	// 1. GETDENTS64 on tmpfs mount root: "." and ".." both report tmpfs root d_ino (parent_ino stays in superblock).
	fSub, _ := os.OpenFile(subMP, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	subEnts, eSubGD := confReadDirentMap(int(fSub.Fd()))
	_ = fSub.Close()
	add("getdents.tmpfs_root_parent_ino", fmt.Sprintf("err=%s,dot=%v,dotdot_self=%v,dotdot_base=%v",
		errClass(eSubGD),
		subEnts["."].Ino == stTmpfsRoot.Ino,
		subEnts[".."].Ino == stTmpfsRoot.Ino,
		subEnts[".."].Ino == stBase.Ino))

	// 2. GETDENTS64 on directory bind-mount root: ".." reports srcParent's d_ino (superblock dentry parent), NOT base's d_ino.
	fBind, _ := os.OpenFile(bindMP, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	bindEnts, eBindGD := confReadDirentMap(int(fBind.Fd()))
	_ = fBind.Close()
	add("getdents.bind_root_parent_ino", fmt.Sprintf("err=%s,dot=%v,dotdot_srcparent=%v,dotdot_base=%v",
		errClass(eBindGD),
		bindEnts["."].Ino == stSrcSub.Ino,
		bindEnts[".."].Ino == stSrcParent.Ino,
		bindEnts[".."].Ino == stBase.Ino))

	// 3. GETDENTS64 on parent dir containing covered mountpoint subMP reports covered dentry's d_ino without crossing sub-mount.
	fBase, _ := os.OpenFile(base, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	baseEnts, eBaseGD := confReadDirentMap(int(fBase.Fd()))
	_ = fBase.Close()
	add("getdents.covered_mountpoint_ino", fmt.Sprintf("err=%s,type=%d,eq_covered=%v",
		errClass(eBaseGD),
		baseEnts["sub_mp"].Type,
		baseEnts["sub_mp"].Ino == stCoveredMP.Ino))

	// 4. tmpfs RWF_NOWAIT returns EOPNOTSUPP on both PREADV2 and PWRITEV2.
	tfF, _ := os.OpenFile(subMP+"/tf", os.O_RDWR, 0)
	b2 := []byte("ab")
	iov := []syscall.Iovec{confMakeIovec(b2)}
	_, eTmpfsRNW := confRawPreadv2(int(tfF.Fd()), confIovsAddr(iov), 1, 0, confRWFNowait)
	_, eTmpfsWNW := confRawPwritev2(int(tfF.Fd()), confIovsAddr(iov), 1, 0, confRWFNowait)
	_ = tfF.Close()
	runtime.KeepAlive(b2)
	add("tmpfs.rwf_nowait", fmt.Sprintf("r=%s,w=%s", errClass(eTmpfsRNW), errClass(eTmpfsWNW)))

	// 5. TRUNCATE read-only precedence: MNT_READONLY (DAC EACCES before EROFS) vs SB_RDONLY (EROFS before DAC EACCES).
	if err := syscall.Mount(subMP, mntRO, "", syscall.MS_BIND, ""); err == nil {
		defer syscall.Unmount(mntRO, syscall.MNT_DETACH)
		_ = syscall.Mount("", mntRO, "", syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, "")
		eMnt400 := confRawTruncate(confRawCStr(mntRO+"/ro400"), 0)
		eMnt600 := confRawTruncate(confRawCStr(mntRO+"/tf"), 0)
		add("truncate.mnt_ro", fmt.Sprintf("400=%s,600=%s", errClass(eMnt400), errClass(eMnt600)))
	}
	if err := syscall.Mount("tmpfs", sbRO, "tmpfs", 0, ""); err == nil {
		defer syscall.Unmount(sbRO, syscall.MNT_DETACH)
		_ = os.WriteFile(sbRO+"/f600", []byte("rw"), 0o600)
		_ = os.Chmod(sbRO+"/f600", 0o600)
		_ = os.WriteFile(sbRO+"/f400", []byte("ro"), 0o400)
		_ = os.Chmod(sbRO+"/f400", 0o400)
		_ = syscall.Mount("", sbRO, "", syscall.MS_REMOUNT|syscall.MS_RDONLY, "")
		eSB400 := confRawTruncate(confRawCStr(sbRO+"/f400"), 0)
		eSB600 := confRawTruncate(confRawCStr(sbRO+"/f600"), 0)
		add("truncate.sb_ro", fmt.Sprintf("400=%s,600=%s", errClass(eSB400), errClass(eSB600)))
	}
	return rows
}

func TestDSTConformanceRawIOMountGetdents(t *testing.T) {
	const capSysAdmin uintptr = 21
	if os.Getenv("DST_RAW_IO_MOUNT_CONF_HELPER") == "1" {
		base, err := os.MkdirTemp("", "dst-rawio-mnt-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		defer os.RemoveAll(base)
		rows := runRawIOMountGetdentsScenario(base)
		enc, err := json.Marshal(rows)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		_, _ = os.Stdout.Write(append([]byte("DST_RAW_IO_MOUNT_ROWS:"), append(enc, '\n')...))
		return
	}

	cmd := exec.Command("/proc/self/exe", "-test.run=^TestDSTConformanceRawIOMountGetdents$")
	cmd.Env = append(os.Environ(), "DST_RAW_IO_MOUNT_CONF_HELPER=1")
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
		if after, ok := bytes.CutPrefix(line, []byte("DST_RAW_IO_MOUNT_ROWS:")); ok {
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
			simRows = runRawIOMountGetdentsScenario("/tmp/rawio_mnt_sim")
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

func rawIOSlotFD(w *world, slot int) int {
	if slot < 0 || slot >= len(w.files) || w.files[slot] == nil {
		return -1
	}
	return int(w.files[slot].Fd())
}

func genRawIOOps(seed uint64, count int) []op {
	rng := rand.New(rand.NewPCG(seed, seed^0x517cc1b727220a95))
	const numSlots = 4
	leaves := []string{"f0", "f1", "f2", "sub/f3"}

	ops := []op{{
		name: "rawio-init",
		run: func(w *world) outcome {
			w.files = make([]*os.File, numSlots)
			if err := os.MkdirAll(w.path("sub"), 0o755); err != nil {
				return outcome{Err: errClass(err), N: -1}
			}
			for i, rel := range []string{"f0", "f1", "sub/f3"} {
				p := w.path(rel)
				if err := os.WriteFile(p, []byte("init-"+rel), 0o600); err != nil {
					return outcome{Err: errClass(err), N: -1}
				}
				fl := os.O_RDWR
				if i == 1 {
					fl |= os.O_APPEND
				}
				f, err := os.OpenFile(p, fl, 0)
				if err != nil {
					return outcome{Err: errClass(err), N: -1}
				}
				w.files[i] = f
			}
			df, err := os.OpenFile(w.path(""), os.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				return outcome{Err: errClass(err), N: -1}
			}
			w.files[3] = df
			return outcome{N: -1, State: "ok"}
		},
	}}

	dontNeed, noReuse, _ := confFadviseConsts()
	fadvChoices := []int{0, 1, 2, 3, dontNeed, noReuse, 99}

	for len(ops) < count {
		slot := rng.IntN(numSlots)
		leaf := leaves[rng.IntN(len(leaves))]
		switch rng.IntN(9) {
		case 0: // scalar write or pwrite64
			sz := rng.IntN(24)
			usePos := rng.IntN(2) == 1
			off := int64(rng.IntN(48)) - 4
			payload := make([]byte, sz)
			for i := range payload {
				payload[i] = byte('a' + (len(ops)+i)%26)
			}
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-write(slot %d, sz=%d, pos=%v, off=%d)", slot, sz, usePos, off),
				run: func(w *world) outcome {
					fd := rawIOSlotFD(w, slot)
					var addr uintptr
					if len(payload) > 0 {
						addr = uintptr(unsafe.Pointer(&payload[0]))
					}
					var n int
					var err error
					if usePos {
						n, err = confRawPwrite64(fd, addr, uintptr(len(payload)), off)
					} else {
						n, err = confRawWrite(fd, addr, uintptr(len(payload)))
					}
					runtime.KeepAlive(payload)
					return outcome{Err: errClass(err), N: n}
				},
			})
		case 1: // scalar read or pread64
			sz := rng.IntN(32)
			usePos := rng.IntN(2) == 1
			off := int64(rng.IntN(48)) - 4
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-read(slot %d, sz=%d, pos=%v, off=%d)", slot, sz, usePos, off),
				run: func(w *world) outcome {
					fd := rawIOSlotFD(w, slot)
					buf := make([]byte, sz)
					var addr uintptr
					if sz > 0 {
						addr = uintptr(unsafe.Pointer(&buf[0]))
					}
					var n int
					var err error
					if usePos {
						n, err = confRawPread64(fd, addr, uintptr(sz), off)
					} else {
						n, err = confRawRead(fd, addr, uintptr(sz))
					}
					runtime.KeepAlive(buf)
					if err != nil || n <= 0 {
						return outcome{Err: errClass(err), N: n}
					}
					return outcome{N: n, State: contentHash(buf[:n])}
				},
			})
		case 2: // vectored writev / pwritev2
			nSeg := rng.IntN(4)
			segs := make([][]byte, nSeg)
			for i := range segs {
				seg := make([]byte, rng.IntN(12))
				for j := range seg {
					seg[j] = byte('A' + (len(ops)+i+j)%26)
				}
				segs[i] = seg
			}
			off := int64(rng.IntN(40)) - 2
			flags := 0
			switch rng.IntN(5) {
			case 1:
				flags = confRWFAppend
			case 2:
				flags = confRWFSync
			case 3:
				flags = confRWFDsync
			case 4:
				flags = confRWFUnknown
			}
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-pwritev2(slot %d, segs=%d, off=%d, fl=%#x)", slot, nSeg, off, flags),
				run: func(w *world) outcome {
					fd := rawIOSlotFD(w, slot)
					iovs := make([]syscall.Iovec, len(segs))
					for i, s := range segs {
						iovs[i] = confMakeIovec(s)
					}
					n, err := confRawPwritev2(fd, confIovsAddr(iovs), len(iovs), off, flags)
					runtime.KeepAlive(segs)
					return outcome{Err: errClass(err), N: n}
				},
			})
		case 3: // vectored readv / preadv2
			nSeg := rng.IntN(4)
			lens := make([]int, nSeg)
			for i := range lens {
				lens[i] = rng.IntN(14)
			}
			off := int64(rng.IntN(40)) - 2
			flags := 0
			if rng.IntN(4) == 1 {
				flags = confRWFHipri
			}
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-preadv2(slot %d, segs=%d, off=%d, fl=%#x)", slot, nSeg, off, flags),
				run: func(w *world) outcome {
					fd := rawIOSlotFD(w, slot)
					bufs := make([][]byte, len(lens))
					iovs := make([]syscall.Iovec, len(lens))
					for i, ln := range lens {
						bufs[i] = make([]byte, ln)
						iovs[i] = confMakeIovec(bufs[i])
					}
					n, err := confRawPreadv2(fd, confIovsAddr(iovs), len(iovs), off, flags)
					runtime.KeepAlive(bufs)
					if err != nil || n <= 0 {
						return outcome{Err: errClass(err), N: n}
					}
					var flat []byte
					rem := n
					for _, b := range bufs {
						take := min(len(b), rem)
						flat = append(flat, b[:take]...)
						rem -= take
					}
					return outcome{N: n, State: contentHash(flat)}
				},
			})
		case 4: // lseek
			whences := []int{io.SeekStart, io.SeekCurrent, io.SeekEnd, 99}
			wh := whences[rng.IntN(len(whences))]
			off := int64(rng.IntN(40)) - 4
			if slot == 3 && wh != 99 {
				wh = io.SeekStart
				off = 0
			}
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-lseek(slot %d, off=%d, wh=%d)", slot, off, wh),
				run: func(w *world) outcome {
					pos, err := confRawLseek(rawIOSlotFD(w, slot), off, wh)
					if err != nil {
						return outcome{Err: errClass(err), N: -1}
					}
					return outcome{N: -1, State: fmt.Sprintf("pos=%d", pos)}
				},
			})
		case 5: // ftruncate or path truncate
			useFD := rng.IntN(2) == 1
			sz := int64(rng.IntN(80)) - 5
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-trunc(useFD=%v, slot=%d, %q, sz=%d)", useFD, slot, leaf, sz),
				run: func(w *world) outcome {
					var err error
					if useFD {
						err = confRawFtruncate(rawIOSlotFD(w, slot), sz)
					} else {
						err = confRawTruncate(confRawCStr(w.path(leaf)), sz)
					}
					return outcome{Err: errClass(err), N: -1}
				},
			})
		case 6: // fadvise64
			off := int64(rng.IntN(32)) - 4
			ln := int64(rng.IntN(64)) - 4
			adv := fadvChoices[rng.IntN(len(fadvChoices))]
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-fadvise(slot %d, off=%d, ln=%d, adv=%d)", slot, off, ln, adv),
				run: func(w *world) outcome {
					err := confRawFadvise64(rawIOSlotFD(w, slot), off, ln, adv)
					return outcome{Err: errClass(err), N: -1}
				},
			})
		case 7: // getdents64 full listing or non-dir refusal
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-getdents(slot %d)", slot),
				run: func(w *world) outcome {
					fd := rawIOSlotFD(w, slot)
					if slot == 3 {
						_, _ = confRawLseek(fd, 0, io.SeekStart)
					}
					m, err := confReadDirentMap(fd)
					if slot == 3 {
						_, _ = confRawLseek(fd, 0, io.SeekStart)
					}
					if err != nil {
						return outcome{Err: errClass(err), N: -1}
					}
					names := make([]string, 0, len(m))
					for k, v := range m {
						names = append(names, fmt.Sprintf("%s:%d", k, v.Type))
					}
					slices.Sort(names)
					return outcome{N: len(names), State: strings.Join(names, ",")}
				},
			})
		default: // reopen slot on a regular file
			reopenSlot := rng.IntN(3)
			ops = append(ops, op{
				name: fmt.Sprintf("rawio-reopen(slot %d, %q)", reopenSlot, leaf),
				run: func(w *world) outcome {
					f, err := os.OpenFile(w.path(leaf), os.O_CREATE|os.O_RDWR, 0o600)
					if err != nil {
						return outcome{Err: errClass(err), N: -1}
					}
					if w.files[reopenSlot] != nil {
						_ = w.files[reopenSlot].Close()
					}
					w.files[reopenSlot] = f
					return outcome{N: -1, State: "open"}
				},
			})
		}
	}
	return ops
}

func TestDSTConformanceRawIOSweep(t *testing.T) {
	for _, seed := range sweepSeeds(t) {
		ops := genRawIOOps(seed, 140)
		host := runOpsHost(t, ops)
		sim := runOpsSim(t, seed, ops)
		if d := diffOutcomes(ops, host, sim, nil, nil); d != nil {
			reportDivergence(t, "raw-io", seed, ops, d)
		}
	}
}
