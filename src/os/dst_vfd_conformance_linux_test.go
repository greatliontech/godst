// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"internal/poll"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

const (
	testSysOpenat2 = 437

	testResolveNoXdev       = 0x01
	testResolveNoMagiclinks = 0x02
	testResolveNoSymlinks   = 0x04
	testResolveBeneath      = 0x08
	testResolveInRoot       = 0x10

	testRawOSync    = 0x100000
	testRawOTmpfile = 0x400000

	testVirtualFDBase  = 1 << 30
	testVirtualFDCount = 1 << 20
)

type testOpenHow struct {
	Flags   uint64
	Mode    uint64
	Resolve uint64
}

func testSysOpenNum() uintptr {
	switch runtime.GOARCH {
	case "amd64":
		return 2
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 5
	default:
		return ^uintptr(0)
	}
}

func testSysCreatNum() uintptr {
	switch runtime.GOARCH {
	case "amd64":
		return 85
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 8
	default:
		return ^uintptr(0)
	}
}

func testSysDup2Num() uintptr {
	switch runtime.GOARCH {
	case "amd64":
		return 33
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 63
	default:
		return ^uintptr(0)
	}
}

func rawOpenatCall(dirfd int, path *byte, flags int, mode uint32) (int, error) {
	var p uintptr
	if path != nil {
		p = uintptr(unsafe.Pointer(path))
	}
	r1, _, e := syscall.Syscall6(syscall.SYS_OPENAT, uintptr(dirfd), p, uintptr(flags), uintptr(mode), 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawOpenLegacyCall(path *byte, flags int, mode uint32) (int, error) {
	trap := testSysOpenNum()
	if trap == ^uintptr(0) {
		return rawOpenatCall(testATFdCwd, path, flags, mode)
	}
	var p uintptr
	if path != nil {
		p = uintptr(unsafe.Pointer(path))
	}
	r1, _, e := syscall.Syscall(trap, p, uintptr(flags), uintptr(mode))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawCreatLegacyCall(path *byte, mode uint32) (int, error) {
	trap := testSysCreatNum()
	if trap == ^uintptr(0) {
		return rawOpenatCall(testATFdCwd, path, syscall.O_CREAT|syscall.O_WRONLY|syscall.O_TRUNC, mode)
	}
	var p uintptr
	if path != nil {
		p = uintptr(unsafe.Pointer(path))
	}
	r1, _, e := syscall.Syscall(trap, p, uintptr(mode), 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawOpenat2BytesCall(dirfd int, path *byte, howPtr *byte, size uintptr) (int, error) {
	var p, h uintptr
	if path != nil {
		p = uintptr(unsafe.Pointer(path))
	}
	if howPtr != nil {
		h = uintptr(unsafe.Pointer(howPtr))
	}
	r1, _, e := syscall.Syscall6(testSysOpenat2, uintptr(dirfd), p, h, size, 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawOpenat2Call(dirfd int, path string, how testOpenHow) (int, error) {
	return rawOpenat2BytesCall(dirfd, mustCStr(path), (*byte)(unsafe.Pointer(&how)), unsafe.Sizeof(how))
}

func rawDupCall(oldfd int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_DUP, uintptr(oldfd), 0, 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawDup2Call(oldfd, newfd int) (int, error) {
	trap := testSysDup2Num()
	if trap == ^uintptr(0) {
		if oldfd == newfd {
			if _, err := rawFcntlCall(oldfd, syscall.F_GETFD, 0); err != nil {
				return -1, err
			}
			return newfd, nil
		}
		return rawDup3Call(oldfd, newfd, 0)
	}
	r1, _, e := syscall.Syscall(trap, uintptr(oldfd), uintptr(newfd), 0)
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawDup3Call(oldfd, newfd, flags int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_DUP3, uintptr(oldfd), uintptr(newfd), uintptr(flags))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func rawFcntlCall(fd, cmd, arg int) (int, error) {
	r1, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(cmd), uintptr(arg))
	if e != 0 {
		return -1, e
	}
	return int(r1), nil
}

func scrubProcFDNums(p string) string {
	for _, pfx := range []string{"/proc/self/fd/", "/proc/thread-self/fd/"} {
		if strings.HasPrefix(p, pfx) {
			rest := p[len(pfx):]
			i := 0
			for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
				i++
			}
			if i > 0 {
				return pfx + "<FD>" + rest[i:]
			}
		}
	}
	return p
}

type openatFDDiffCtx struct {
	base      string
	isSim     bool
	diskDir   string
	subMnt    string
	bindMnt   string
	roSB      string
	roBindSrc string
	roBind    string
	nodevNull string
	detachMnt string
	underMnt  string
	jailDir   string
	longBytes []byte

	underFD         int
	detLiveF        *os.File
	detGoneF        *os.File
	diskDirF        *os.File
	diskDirFD       int
	regOPathF       *os.File
	regOPathFD      int
	procRootF       *os.File
	procRootFD      int
	procStatOPathF  *os.File
	procStatOPathFD int
	subMntF         *os.File
	subMntFD        int
	innerF          *os.File
	innerFD         int
	peerF           *os.File
	peerFD          int

	rows     []mountRow
	cleanups []func()
}

func (c *openatFDDiffCtx) rec(tag string, err error, state string) {
	r := toMountRow(tag, c.base, err, state)
	r.Path = scrubProcFDNums(r.Path)
	c.rows = append(c.rows, r)
}

func (c *openatFDDiffCtx) deferFn(fn func()) {
	c.cleanups = append(c.cleanups, fn)
}

func (c *openatFDDiffCtx) runCleanups() {
	for i := len(c.cleanups) - 1; i >= 0; i-- {
		c.cleanups[i]()
	}
}

func runOpenatFDDifferentialScenario(base string, isSim bool) []mountRow {
	c := &openatFDDiffCtx{
		base:      base,
		isSim:     isSim,
		diskDir:   base + "/disk",
		subMnt:    base + "/disk/submnt",
		bindMnt:   base + "/bindmnt",
		roSB:      base + "/rosb",
		roBindSrc: base + "/robind_src",
		roBind:    base + "/robind",
		nodevNull: base + "/null_nodev",
		detachMnt: base + "/detachmnt",
		underMnt:  base + "/undermnt",
		jailDir:   base + "/jail",
		longBytes: append(bytes.Repeat([]byte{'a'}, 4096), 0),
	}
	defer c.runCleanups()

	if !c.setupMountsAndFixtures() {
		return c.rows
	}
	if !c.stageOpenatAndAccMode() {
		return c.rows
	}
	if !c.stageOpenat2Resolve() {
		return c.rows
	}
	if !c.stageOPathMatrix() {
		return c.rows
	}
	if !c.stageDupFcntlAndNewFile() {
		return c.rows
	}
	if !c.stageProcLiveNSAndOpenFlags() {
		return c.rows
	}
	if !c.stageProcSelfFDAndReadlink() {
		return c.rows
	}
	c.stageRootConfinementAndNewFileNames()
	c.stageProcEdgesAndHandles()
	c.stageProcDeadTaskLifecycle()
	c.stageProcEloopNoXdevAndZeroLenIO()

	_ = c.regOPathF.Close()
	return c.rows
}

func (c *openatFDDiffCtx) setupMountsAndFixtures() bool {
	for _, d := range []string{c.diskDir, c.subMnt, c.bindMnt, c.roSB, c.roBindSrc, c.roBind, c.detachMnt, c.underMnt + "/child", c.jailDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			c.rec("setup-mkdir-"+d, err, "")
			return false
		}
	}
	if err := os.WriteFile(c.underMnt+"/under_file", []byte("under"), 0o644); err != nil {
		c.rec("setup-under-file", err, "")
		return false
	}
	underF, err := os.OpenFile(c.underMnt, testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		c.rec("open-under-dir", err, "")
		return false
	}
	c.deferFn(func() { _ = underF.Close() })
	c.underFD = int(underF.Fd())
	c.rec("mount-over-underfd", rawMountCall(mustCStr("tmpfs"), mustCStr(c.underMnt), mustCStr("tmpfs"), 0, mustCStr("size=64k,mode=0755")), "ok")
	if err := os.WriteFile(c.underMnt+"/over_file", []byte("over"), 0o644); err != nil {
		c.rec("seed-over-file", err, "")
		return false
	}
	if err := os.WriteFile(c.nodevNull, nil, 0o644); err != nil {
		c.rec("setup-nodev-file", err, "")
		return false
	}
	c.rec("mount-submnt", rawMountCall(mustCStr("tmpfs"), mustCStr(c.subMnt), mustCStr("tmpfs"), 0, mustCStr("size=64k,mode=0755")), "ok")
	c.rec("mount-bind", rawMountCall(mustCStr(c.diskDir), mustCStr(c.bindMnt), nil, testMSBind, nil), "ok")
	c.rec("mount-rosb", rawMountCall(mustCStr("tmpfs"), mustCStr(c.roSB), mustCStr("tmpfs"), 0, mustCStr("size=64k,mode=0755")), "ok")
	if err := os.WriteFile(c.roSB+"/rofile", []byte("immutable"), 0o644); err != nil {
		c.rec("seed-rofile", err, "")
		return false
	}
	c.rec("mount-robind-src", rawMountCall(mustCStr("tmpfs"), mustCStr(c.roBindSrc), mustCStr("tmpfs"), 0, mustCStr("size=64k,mode=0755")), "ok")
	for _, rootDir := range []string{c.roSB, c.roBindSrc} {
		for _, mf := range []struct {
			name string
			mode os.FileMode
		}{
			{"m600", 0o600},
			{"m400", 0o400},
			{"m000", 0o000},
		} {
			p := rootDir + "/" + mf.name
			if err := os.WriteFile(p, []byte("accdata"), 0o600); err != nil {
				c.rec("seed-acc-"+p, err, "")
				return false
			}
			if err := os.Chmod(p, mf.mode); err != nil {
				c.rec("chmod-acc-"+p, err, "")
				return false
			}
		}
	}
	c.rec("remount-rosb", rawMountCall(nil, mustCStr(c.roSB), nil, testMSRemount|syscall.MS_RDONLY, mustCStr("ro")), "ok")
	c.rec("mount-robind", rawMountCall(mustCStr(c.roBindSrc), mustCStr(c.roBind), nil, testMSBind, nil), "ok")
	var roBindSt syscall.Statfs_t
	_ = syscall.Statfs(c.roBind, &roBindSt)
	keepRoBindFlags := uintptr(roBindSt.Flags) & (testMSNosuid | testMSNodev | testMSNoexec)
	c.rec("remount-robind", rawMountCall(nil, mustCStr(c.roBind), nil, testMSBind|testMSRemount|syscall.MS_RDONLY|keepRoBindFlags, nil), "ok")

	c.rec("mount-nodev-bind", rawMountCall(mustCStr("/dev/null"), mustCStr(c.nodevNull), nil, testMSBind, nil), "ok")
	var nodevSt syscall.Statfs_t
	_ = syscall.Statfs(c.nodevNull, &nodevSt)
	keepNodevFlags := uintptr(nodevSt.Flags) & (testMSNosuid | testMSNodev | testMSNoexec)
	c.rec("remount-nodev", rawMountCall(nil, mustCStr(c.nodevNull), nil, testMSBind|testMSRemount|testMSNodev|keepNodevFlags, nil), "ok")
	_, nodevOpenErr := os.Open(c.nodevNull)
	c.rec("open-nodev-regular-eacces", nodevOpenErr, "")
	c.rec("mount-detach", rawMountCall(mustCStr("tmpfs"), mustCStr(c.detachMnt), mustCStr("tmpfs"), 0, mustCStr("size=64k,mode=0755")), "ok")
	if err := os.MkdirAll(c.detachMnt+"/sub", 0o755); err != nil {
		c.rec("seed-detach-sub", err, "")
		return false
	}
	if err := os.WriteFile(c.detachMnt+"/sub/live", []byte("dlive"), 0o644); err != nil {
		c.rec("seed-detach-live", err, "")
		return false
	}
	if err := os.WriteFile(c.detachMnt+"/sub/gone", []byte("dgone"), 0o644); err != nil {
		c.rec("seed-detach-gone", err, "")
		return false
	}
	detLiveF, err := os.OpenFile(c.detachMnt+"/sub/live", testOPath, 0)
	if err != nil {
		c.rec("open-detach-live", err, "")
		return false
	}
	c.detLiveF = detLiveF
	c.deferFn(func() { _ = detLiveF.Close() })
	detGoneF, err := os.OpenFile(c.detachMnt+"/sub/gone", testOPath, 0)
	if err != nil {
		c.rec("open-detach-gone", err, "")
		return false
	}
	c.detGoneF = detGoneF
	c.deferFn(func() { _ = detGoneF.Close() })
	_ = os.Remove(c.detachMnt + "/sub/gone")
	c.rec("umount-detach", rawUmount2Call(mustCStr(c.detachMnt), syscall.MNT_DETACH), "ok")

	// Live seq_file refresh across Mount and Unmount via Seek(0)+Read and ReadAt(0) (runs before dropping CAP_SYS_ADMIN).
	{
		seqMP := c.diskDir + "/seq_refresh_mp"
		_ = os.MkdirAll(seqMP, 0o755)
		mntSeqF, _ := os.Open("/proc/self/mounts")
		miSeqF, _ := os.Open("/proc/self/mountinfo")
		bBefore, _ := io.ReadAll(mntSeqF)
		mErr := rawMountCall(mustCStr("tmpfs"), mustCStr(seqMP), mustCStr("tmpfs"), 0, mustCStr("size=64k,mode=0755"))
		_, _ = mntSeqF.Seek(0, io.SeekStart)
		bDuring, _ := io.ReadAll(mntSeqF)
		miBuf := make([]byte, 32768)
		miN, _ := miSeqF.ReadAt(miBuf, 0)
		uErr := rawUmount2Call(mustCStr(seqMP), 0)
		_, _ = mntSeqF.Seek(0, io.SeekStart)
		bAfter, _ := io.ReadAll(mntSeqF)
		_ = mntSeqF.Close()
		_ = miSeqF.Close()
		_ = os.Remove(seqMP)
		c.rec("proc-seqfile-live-mount-refresh", mErr, fmt.Sprintf(
			"u=%v before=%v during=%v miDuring=%v after=%v",
			uErr,
			bytes.Contains(bBefore, []byte("seq_refresh_mp")),
			bytes.Contains(bDuring, []byte("seq_refresh_mp")),
			bytes.Contains(miBuf[:max(miN, 0)], []byte("seq_refresh_mp")),
			bytes.Contains(bAfter, []byte("seq_refresh_mp"))))
	}

	if !c.isSim {
		if err := dropAllProcessCaps(); err != nil {
			c.rec("drop-caps", err, "")
			return false
		}
	}

	// Seed rich VFS fixture under diskDir and subMnt.
	_ = os.MkdirAll(c.diskDir+"/dir/inner", 0o755)
	_ = os.MkdirAll(c.diskDir+"/dir000/sub", 0o755)
	_ = os.WriteFile(c.diskDir+"/dir000/sub/f", []byte("hidden"), 0o644)
	_ = os.Chmod(c.diskDir+"/dir000", 0o000)
	c.deferFn(func() { _ = os.Chmod(c.diskDir+"/dir000", 0o755) })

	_ = os.WriteFile(c.diskDir+"/reg", []byte("hello"), 0o644)
	_ = os.WriteFile(c.diskDir+"/reg600", []byte("rw600"), 0o600)
	_ = os.Chmod(c.diskDir+"/reg600", 0o600)
	_ = os.WriteFile(c.diskDir+"/dir/inner/leaf", []byte("leafdata"), 0o644)
	_ = os.WriteFile(c.diskDir+"/reg000", []byte("secret"), 0o600)
	_ = os.Chmod(c.diskDir+"/reg000", 0o000)
	_ = os.WriteFile(c.diskDir+"/reg400", []byte("ro400"), 0o400)
	_ = os.Chmod(c.diskDir+"/reg400", 0o400)
	_ = os.WriteFile(c.subMnt+"/subfile", []byte("in-submnt"), 0o644)
	_ = os.Symlink(c.diskDir+"/reg", c.subMnt+"/abs_to_disk")
	_ = os.Symlink("reg", c.diskDir+"/sym_reg")
	_ = os.Symlink("dir", c.diskDir+"/sym_dir")
	_ = os.Symlink("no_such_target", c.diskDir+"/sym_dang")
	_ = os.Symlink(c.diskDir+"/reg", c.diskDir+"/sym_abs")
	_ = os.Symlink("../../reg", c.diskDir+"/dir/inner/sym_up2")
	_ = os.Symlink("../../../reg", c.diskDir+"/dir/inner/sym_escape")
	_ = syscall.Mkfifo(c.diskDir+"/fifo", 0o600)
	_ = syscall.Mknod(c.diskDir+"/sock", syscall.S_IFSOCK|0o600, 0)
	return true
}

func (c *openatFDDiffCtx) stageOpenatAndAccMode() bool {
	_, err := rawOpenatCall(testATFdCwd, nil, syscall.O_RDONLY, 0)
	c.rec("openat-nil-path", err, "")
	_, err = rawOpenatCall(testATFdCwd, &c.longBytes[0], syscall.O_RDONLY, 0)
	c.rec("openat-enametoolong", err, "")
	_, err = rawOpenatCall(testATFdCwd, mustCStr(""), syscall.O_RDONLY, 0)
	c.rec("openat-empty", err, "")
	_, err = rawOpenatCall(testATFdCwd, mustCStr(c.diskDir+"/new_bad"), syscall.O_CREAT|syscall.O_DIRECTORY, 0o644)
	c.rec("openat-creat-directory-einval", err, "")

	// Validation order on openat & mknodat with bad/non-virtual dirfd (-1) + __O_SYNC (0x100000) & __O_TMPFILE (0x400000).
	_, err = rawOpenatCall(-1, nil, syscall.O_CREAT|syscall.O_DIRECTORY, 0)
	c.rec("openat-badfd-nil-creatdir-einval", err, "")
	_, err = rawOpenatCall(-1, &c.longBytes[0], syscall.O_CREAT|syscall.O_DIRECTORY, 0)
	c.rec("openat-badfd-long-creatdir-einval", err, "")
	_, err = rawOpenatCall(-1, mustCStr("rel"), syscall.O_CREAT|syscall.O_DIRECTORY, 0)
	c.rec("openat-badfd-rel-creatdir-einval", err, "")
	_, err = rawOpenatCall(-1, nil, syscall.O_RDONLY, 0)
	c.rec("openat-badfd-nil-efault", err, "")
	_, err = rawOpenatCall(-1, &c.longBytes[0], syscall.O_RDONLY, 0)
	c.rec("openat-badfd-long-enametoolong", err, "")
	_, err = rawOpenatCall(-1, mustCStr(""), syscall.O_RDONLY, 0)
	c.rec("openat-badfd-empty-enoent", err, "")

	if sfd, serr := rawOpenatCall(testATFdCwd, mustCStr(c.diskDir+"/reg"), testRawOSync, 0); serr != nil {
		c.rec("openat-standalone-osync-fgetfl", serr, "")
	} else {
		fl, ferr := rawFcntlCall(sfd, syscall.F_GETFL, 0)
		_ = syscall.Close(sfd)
		c.rec("openat-standalone-osync-fgetfl", ferr, fmt.Sprintf("hasSync=%v hasDsync=%v",
			fl&testRawOSync != 0, fl&syscall.O_DSYNC != 0))
	}
	if sfd2, serr := rawOpenat2Call(testATFdCwd, c.diskDir+"/reg", testOpenHow{Flags: testRawOSync}); serr != nil {
		c.rec("openat2-standalone-osync-fgetfl", serr, "")
	} else {
		fl, ferr := rawFcntlCall(sfd2, syscall.F_GETFL, 0)
		_ = syscall.Close(sfd2)
		c.rec("openat2-standalone-osync-fgetfl", ferr, fmt.Sprintf("hasSync=%v hasDsync=%v",
			fl&testRawOSync != 0, fl&syscall.O_DSYNC != 0))
	}
	for _, tf := range []struct {
		tag  string
		flag int
	}{
		{"nodir", testRawOTmpfile | syscall.O_RDWR},
		{"rdonly", testRawOTmpfile | syscall.O_DIRECTORY | syscall.O_RDONLY},
		{"creat", testRawOTmpfile | syscall.O_DIRECTORY | syscall.O_CREAT | syscall.O_RDWR},
		{"acc3-efault", testRawOTmpfile | syscall.O_DIRECTORY | 0x3},
	} {
		_, terr := rawOpenatCall(-1, nil, tf.flag, 0o600)
		c.rec("openat-tmpfile-"+tf.tag, terr, "")
	}

	c.rec("mknodat-badfd-nil-dir-eperm", rawMknodAt(-1, nil, syscall.S_IFDIR|0o755, 0), "")
	c.rec("mknodat-badfd-nil-fifo-efault", rawMknodAt(-1, nil, syscall.S_IFIFO|0o600, 0), "")
	c.rec("mknodat-badfd-long-fifo-enametoolong", rawMknodAt(-1, &c.longBytes[0], syscall.S_IFIFO|0o600, 0), "")
	c.rec("mknodat-badfd-empty-fifo-enoent", rawMknodAt(-1, mustCStr(""), syscall.S_IFIFO|0o600, 0), "")

	if fd, err := rawOpenLegacyCall(mustCStr(c.diskDir+"/legacy_open"), syscall.O_CREAT|syscall.O_RDWR, 0o640); err != nil {
		c.rec("legacy-open-create", err, "")
	} else {
		_, _ = syscall.Write(fd, []byte("leg"))
		_ = syscall.Close(fd)
		b, rerr := os.ReadFile(c.diskDir + "/legacy_open")
		c.rec("legacy-open-create", rerr, string(b))
	}
	if fd, err := rawCreatLegacyCall(mustCStr(c.diskDir+"/legacy_open"), 0o600); err != nil {
		c.rec("legacy-creat-trunc", err, "")
	} else {
		_ = syscall.Close(fd)
		b, rerr := os.ReadFile(c.diskDir + "/legacy_open")
		c.rec("legacy-creat-trunc", rerr, fmt.Sprintf("len=%d", len(b)))
	}
	_, err = rawCreatLegacyCall(mustCStr(c.diskDir+"/dir"), 0o600)
	c.rec("legacy-creat-dir-eisdir", err, "")

	// O_ACCMODE == 3 (neither FMODE_READ nor FMODE_WRITE, requires MAY_READ|MAY_WRITE).
	_, err = rawOpenatCall(testATFdCwd, mustCStr(c.diskDir+"/dir"), 0x3, 0)
	c.rec("openat-acc3-dir", err, "")
	_, err = rawOpenatCall(testATFdCwd, mustCStr(c.diskDir+"/reg400"), 0x3, 0)
	c.rec("openat-acc3-ro400", err, "")
	_, err = rawOpenatCall(testATFdCwd, mustCStr(c.roSB+"/rofile"), 0x3, 0)
	c.rec("openat-acc3-erofs", err, "")
	if fd3, err := rawOpenatCall(testATFdCwd, mustCStr(c.diskDir+"/reg"), 0x3, 0); err != nil {
		c.rec("openat-acc3-reg", err, "")
	} else {
		fl, ferr := rawFcntlCall(fd3, syscall.F_GETFL, 0)
		var b1 [1]byte
		_, rerr := syscall.Read(fd3, b1[:])
		_, werr := syscall.Write(fd3, []byte("x"))
		lfi, lerr := os.Lstat(fmt.Sprintf("/proc/self/fd/%d", fd3))
		perm := os.FileMode(0)
		if lerr == nil {
			perm = lfi.Mode().Perm()
		}
		_ = syscall.Close(fd3)
		c.rec("openat-acc3-reg", ferr, fmt.Sprintf("acc=%d r=%v w=%v lerr=%v perm=%04o",
			fl&0x3, errors.Is(rerr, syscall.EBADF), errors.Is(werr, syscall.EBADF), lerr, perm))
	}

	// Flock on an acc_mode == 3 (0x3) regular-file FD: LOCK_SH and LOCK_EX fail with EBADF, LOCK_UN succeeds.
	if fd3Flock, ferr := rawOpenatCall(testATFdCwd, mustCStr(c.diskDir+"/reg600"), 0x3, 0); ferr != nil {
		c.rec("openat-acc3-flock-open", ferr, "")
	} else {
		c.rec("openat-acc3-flock-sh-ebadf", syscall.Flock(fd3Flock, syscall.LOCK_SH|syscall.LOCK_NB), "")
		c.rec("openat-acc3-flock-ex-ebadf", syscall.Flock(fd3Flock, syscall.LOCK_EX|syscall.LOCK_NB), "")
		c.rec("openat-acc3-flock-un-ok", syscall.Flock(fd3Flock, syscall.LOCK_UN), "ok")
		_ = syscall.Close(fd3Flock)
	}

	// Per-mount MNT_READONLY bind over RW superblock vs SB_RDONLY superblock across modes 0o600, 0o400, 0o000
	// and flags O_RDONLY, O_WRONLY, O_RDWR, 0x3, O_RDONLY|O_TRUNC, and 0x3|O_TRUNC.
	for _, mt := range []struct {
		tag string
		dir string
	}{
		{"robind", c.roBind},
		{"rosb", c.roSB},
	} {
		for _, modeName := range []string{"m600", "m400", "m000"} {
			p := mt.dir + "/" + modeName
			for _, fc := range []struct {
				tag  string
				flag int
			}{
				{"rdonly", syscall.O_RDONLY},
				{"wronly", syscall.O_WRONLY},
				{"rdwr", syscall.O_RDWR},
				{"acc3", 0x3},
				{"rdonly-trunc", syscall.O_RDONLY | syscall.O_TRUNC},
				{"acc3-trunc", 0x3 | syscall.O_TRUNC},
			} {
				rowTag := "openat-" + mt.tag + "-" + modeName + "-" + fc.tag
				fd, oerr := rawOpenatCall(testATFdCwd, mustCStr(p), fc.flag, 0)
				if oerr == nil {
					_ = syscall.Close(fd)
					c.rec(rowTag, nil, "ok")
				} else {
					c.rec(rowTag, oerr, "")
				}
			}
		}
	}

	// Virtual dirfd anchoring across O_RDONLY dir, O_PATH dir, closed FD, and non-dir FD.
	diskDirF, err := os.OpenFile(c.diskDir, testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		c.rec("open-diskdir-opath", err, "")
		return false
	}
	c.diskDirF = diskDirF
	c.diskDirFD = int(diskDirF.Fd())
	c.deferFn(func() { _ = diskDirF.Close() })

	if rfd, err := rawOpenatCall(c.diskDirFD, mustCStr("reg"), syscall.O_RDONLY, 0); err != nil {
		c.rec("openat-opath-dirfd-rel", err, "")
	} else {
		var buf [5]byte
		n, rerr := syscall.Read(rfd, buf[:])
		_ = syscall.Close(rfd)
		c.rec("openat-opath-dirfd-rel", rerr, string(buf[:max(n, 0)]))
	}

	regOPathF, err := os.OpenFile(c.diskDir+"/reg", testOPath, 0)
	if err != nil {
		c.rec("open-reg-opath", err, "")
		return false
	}
	c.regOPathF = regOPathF
	c.regOPathFD = int(regOPathF.Fd())
	_, err = rawOpenatCall(c.regOPathFD, mustCStr("child"), syscall.O_RDONLY, 0)
	c.rec("openat-nondir-opath-dirfd", err, "")
	if absFD, aerr := rawOpenatCall(-1, mustCStr(c.diskDir+"/reg"), syscall.O_RDONLY, 0); aerr != nil {
		c.rec("openat-bad-dirfd-ignored-on-abs", aerr, "")
	} else {
		_ = syscall.Close(absFD)
		c.rec("openat-bad-dirfd-ignored-on-abs", nil, "ok")
	}

	// Relative AT_FDCWD openat, closed dirfd EBADF, proc-leaf dirfd ENOTDIR, and /proc/self/stat EACCES.
	savedWD, _ := os.Getwd()
	_ = os.Chdir(c.diskDir)
	if relFD, rerr := rawOpenatCall(testATFdCwd, mustCStr("reg"), syscall.O_RDONLY, 0); rerr != nil {
		c.rec("openat-atfdcwd-rel", rerr, "")
	} else {
		_ = syscall.Close(relFD)
		c.rec("openat-atfdcwd-rel", nil, "ok")
	}
	_ = os.Chdir(savedWD)

	tmpClosedF, _ := os.Open(c.diskDir + "/reg")
	closedDirFD := int(tmpClosedF.Fd())
	_ = tmpClosedF.Close()
	_, err = rawOpenatCall(closedDirFD, mustCStr("child"), syscall.O_RDONLY, 0)
	c.rec("openat-closed-dirfd-ebadf", err, "")

	procLeafForDirF, _ := os.Open("/proc/self/stat")
	_, err = rawOpenatCall(int(procLeafForDirF.Fd()), mustCStr("child"), syscall.O_RDONLY, 0)
	_ = procLeafForDirF.Close()
	c.rec("openat-procleaf-dirfd-enotdir", err, "")

	_, err = rawOpenatCall(testATFdCwd, mustCStr("/proc/self/stat"), syscall.O_WRONLY, 0)
	c.rec("openat-proc-stat-wronly-eacces", err, "")
	return true
}

func (c *openatFDDiffCtx) stageOpenat2Resolve() bool {
	var extZero [40]byte
	var extDirty [40]byte
	extDirty[31] = 1
	_, err := rawOpenat2BytesCall(testATFdCwd, nil, nil, 0)
	c.rec("openat2-size0-einval", err, "")
	_, err = rawOpenat2BytesCall(testATFdCwd, nil, nil, 23)
	c.rec("openat2-size23-einval", err, "")
	_, err = rawOpenat2BytesCall(testATFdCwd, nil, nil, 4097)
	c.rec("openat2-size4097-e2big", err, "")
	_, err = rawOpenat2BytesCall(testATFdCwd, nil, nil, 24)
	c.rec("openat2-nil-how-efault", err, "")
	_, err = rawOpenat2BytesCall(testATFdCwd, nil, &extDirty[0], uintptr(len(extDirty)))
	c.rec("openat2-nonzero-tail-e2big", err, "")
	if fd, err := rawOpenat2BytesCall(c.diskDirFD, mustCStr("reg"), &extZero[0], uintptr(len(extZero))); err != nil {
		c.rec("openat2-zero-tail-ok", err, "")
	} else {
		_ = syscall.Close(fd)
		c.rec("openat2-zero-tail-ok", nil, "ok")
	}

	for _, badHow := range []struct {
		tag string
		how testOpenHow
	}{
		{"unknown-flag", testOpenHow{Flags: 1 << 62}},
		{"unknown-resolve", testOpenHow{Flags: syscall.O_RDONLY, Resolve: 0x40}},
		{"beneath-and-inroot", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveBeneath | testResolveInRoot}},
		{"mode-without-creat", testOpenHow{Flags: syscall.O_RDONLY, Mode: 0o600}},
		{"mode-overflow-creat", testOpenHow{Flags: syscall.O_CREAT | syscall.O_RDWR, Mode: 0o10000}},
		{"creat-and-directory", testOpenHow{Flags: syscall.O_CREAT | syscall.O_DIRECTORY, Mode: 0o755}},
		{"opath-with-creat", testOpenHow{Flags: testOPath | syscall.O_CREAT}},
		{"opath-with-wronly", testOpenHow{Flags: testOPath | syscall.O_WRONLY}},
		{"opath-with-mode", testOpenHow{Flags: testOPath, Mode: 0o644}},
		{"tmpfile-nodir", testOpenHow{Flags: testRawOTmpfile | syscall.O_RDWR, Mode: 0o600}},
		{"tmpfile-rdonly", testOpenHow{Flags: testRawOTmpfile | syscall.O_DIRECTORY | syscall.O_RDONLY, Mode: 0o600}},
		{"tmpfile-creat", testOpenHow{Flags: testRawOTmpfile | syscall.O_DIRECTORY | syscall.O_CREAT | syscall.O_RDWR, Mode: 0o600}},
		{"tmpfile-mode-overflow", testOpenHow{Flags: testRawOTmpfile | syscall.O_DIRECTORY | syscall.O_RDWR, Mode: 0o10000}},
	} {
		// Pass nil pathname and invalid dirfd=-1 to pin that open_how validation runs FIRST.
		_, berr := rawOpenat2BytesCall(-1, nil, (*byte)(unsafe.Pointer(&badHow.how)), 24)
		c.rec("openat2-how-"+badHow.tag, berr, "")
	}
	validHow := testOpenHow{Flags: syscall.O_RDONLY}
	_, err = rawOpenat2BytesCall(c.diskDirFD, nil, (*byte)(unsafe.Pointer(&validHow)), 24)
	c.rec("openat2-nil-path-efault", err, "")
	_, err = rawOpenat2BytesCall(c.diskDirFD, &c.longBytes[0], (*byte)(unsafe.Pointer(&validHow)), 24)
	c.rec("openat2-long-path-enametoolong", err, "")
	_, err = rawOpenat2Call(-1, "", validHow)
	c.rec("openat2-empty-path-enoent-before-dirfd", err, "")
	_, err = rawOpenat2Call(-1, c.diskDir+"/reg", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveBeneath})
	c.rec("openat2-abs-beneath-exdev-before-dirfd", err, "")
	_, err = rawOpenat2Call(c.regOPathFD, "/reg", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveInRoot})
	c.rec("openat2-abs-inroot-nondir-enotdir", err, "")

	procRootF, err := os.OpenFile("/proc", testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		c.rec("open-proc-root-opath", err, "")
		return false
	}
	c.procRootF = procRootF
	c.procRootFD = int(procRootF.Fd())
	c.deferFn(func() { _ = procRootF.Close() })

	procStatOPathF, err := os.OpenFile("/proc/self/stat", testOPath, 0)
	if err != nil {
		c.rec("open-proc-stat-opath", err, "")
		return false
	}
	c.procStatOPathF = procStatOPathF
	c.procStatOPathFD = int(procStatOPathF.Fd())
	c.deferFn(func() { _ = procStatOPathF.Close() })

	subMntF, err := os.OpenFile(c.subMnt, testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		c.rec("open-submnt-opath", err, "")
		return false
	}
	c.subMntF = subMntF
	c.subMntFD = int(subMntF.Fd())
	c.deferFn(func() { _ = subMntF.Close() })

	innerF, err := os.OpenFile(c.diskDir+"/dir/inner", testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		c.rec("open-inner-opath", err, "")
		return false
	}
	c.innerF = innerF
	c.innerFD = int(innerF.Fd())
	c.deferFn(func() { _ = innerF.Close() })

	procMagicRel := fmt.Sprintf("self/fd/%d", c.regOPathFD)
	procSameMntMagicRel := fmt.Sprintf("self/fd/%d", c.procStatOPathFD)

	for _, tc := range []struct {
		tag   string
		dfd   int
		path  string
		flags uint64
		res   uint64
	}{
		// RESOLVE_NO_SYMLINKS vs RESOLVE_NO_MAGICLINKS.
		{"nosym-vfs-sym", c.diskDirFD, "sym_reg", syscall.O_RDONLY, testResolveNoSymlinks},
		{"nomagic-vfs-sym-ok", c.diskDirFD, "sym_reg", syscall.O_RDONLY, testResolveNoMagiclinks},
		{"nosym-vfs-sym-opath-nofol-ok", c.diskDirFD, "sym_reg", testOPath | syscall.O_NOFOLLOW, testResolveNoSymlinks},
		{"nosym-proc-mounts-eloop", c.procRootFD, "mounts", syscall.O_RDONLY, testResolveNoSymlinks},
		{"nomagic-proc-mounts-ok", c.procRootFD, "mounts", syscall.O_RDONLY, testResolveNoMagiclinks},
		{"nosym-proc-mounts-opath-nofol-ok", c.procRootFD, "mounts", testOPath | syscall.O_NOFOLLOW, testResolveNoSymlinks},
		{"nosym-proc-self-eloop", c.procRootFD, "self/stat", syscall.O_RDONLY, testResolveNoSymlinks},
		{"nomagic-proc-self-ok", c.procRootFD, "self/stat", syscall.O_RDONLY, testResolveNoMagiclinks},
		{"nomagic-proc-fd-magic-eloop", c.procRootFD, procMagicRel, syscall.O_RDONLY, testResolveNoMagiclinks},
		{"nomagic-proc-fd-opath-nofol-ok", c.procRootFD, procMagicRel, testOPath | syscall.O_NOFOLLOW, testResolveNoMagiclinks},
		{"nomagic-nosym-proc-self-fd-opath-nofol-eloop", c.procRootFD, procMagicRel, testOPath | syscall.O_NOFOLLOW, testResolveNoMagiclinks | testResolveNoSymlinks},
		{"nomagic-nosym-proc-pid-fd-opath-nofol-ok", c.procRootFD, fmt.Sprintf("%d/fd/%d", os.Getpid(), c.subMntFD), testOPath | syscall.O_NOFOLLOW, testResolveNoMagiclinks | testResolveNoSymlinks},
		{"beneath-plus-nomagic-eloop", c.procRootFD, procSameMntMagicRel, syscall.O_RDONLY, testResolveBeneath | testResolveNoMagiclinks},
		{"inroot-plus-nosym-eloop", c.procRootFD, procSameMntMagicRel, syscall.O_RDONLY, testResolveInRoot | testResolveNoSymlinks},
		{"nomagic-proc-nspid-eloop", c.procRootFD, "self/ns/pid", testOPath, testResolveNoMagiclinks},
		{"nomagic-proc-nspid-nofol-ok", c.procRootFD, "self/ns/pid", testOPath | syscall.O_NOFOLLOW, testResolveNoMagiclinks},

		// RESOLVE_NO_XDEV.
		{"noxdev-same-mnt-ok", c.diskDirFD, "dir/inner/../../reg", syscall.O_RDONLY, testResolveNoXdev},
		{"noxdev-into-tmpfs-exdev", c.diskDirFD, "submnt/subfile", syscall.O_RDONLY, testResolveNoXdev},
		{"noxdev-into-bind-exdev", testATFdCwd, c.bindMnt + "/reg", syscall.O_RDONLY, testResolveNoXdev},
		{"noxdev-cross-bind-rel-exdev", c.subMntFD, "../reg", syscall.O_RDONLY, testResolveNoXdev},
		{"noxdev-abs-sym-cross-mnt-exdev", c.subMntFD, "abs_to_disk", syscall.O_RDONLY, testResolveNoXdev},
		{"noxdev-proc-same-mnt-magic-ok", c.procRootFD, procSameMntMagicRel, syscall.O_RDONLY, testResolveNoXdev},
		{"noxdev-proc-cross-mnt-magic-exdev", c.procRootFD, procMagicRel, syscall.O_RDONLY, testResolveNoXdev},
		{"noxdev-proc-dotdot-root-exdev", c.procRootFD, "..", testOPath, testResolveNoXdev},

		// RESOLVE_BENEATH.
		{"beneath-rel-ok", c.diskDirFD, "dir/inner/../inner/leaf", syscall.O_RDONLY, testResolveBeneath},
		{"beneath-dotdot-at-start-exdev", c.diskDirFD, "..", testOPath, testResolveBeneath},
		{"beneath-dotdot-escape-exdev", c.innerFD, "../../..", testOPath, testResolveBeneath},
		{"beneath-sym-in-bounds-ok", c.diskDirFD, "dir/inner/sym_up2", syscall.O_RDONLY, testResolveBeneath},
		{"beneath-sym-escape-exdev", c.diskDirFD, "dir/inner/sym_escape", syscall.O_RDONLY, testResolveBeneath},
		{"beneath-sym-abs-exdev", c.diskDirFD, "sym_abs", syscall.O_RDONLY, testResolveBeneath},
		{"beneath-cross-child-submnt-ok", c.diskDirFD, "submnt/subfile", syscall.O_RDONLY, testResolveBeneath},
		{"beneath-child-submnt-dotdot-back-ok", c.diskDirFD, "submnt/../reg", syscall.O_RDONLY, testResolveBeneath},
		{"beneath-magiclink-exdev", c.procRootFD, procSameMntMagicRel, syscall.O_RDONLY, testResolveBeneath},
		{"beneath-proc-dotdot-exdev", c.procRootFD, "..", testOPath, testResolveBeneath},

		// RESOLVE_IN_ROOT.
		{"inroot-leading-slash-clamped-ok", c.diskDirFD, "/reg", syscall.O_RDONLY, testResolveInRoot},
		{"inroot-dotdot-clamped-ok", c.diskDirFD, "/../../../../dir/../../reg", syscall.O_RDONLY, testResolveInRoot},
		{"inroot-submnt-dotdot-clamped-ok", c.diskDirFD, "submnt/../../../../reg", syscall.O_RDONLY, testResolveInRoot},
		{"inroot-proc-clamped-ok", c.procRootFD, "/../../self/stat", syscall.O_RDONLY, testResolveInRoot},
		{"inroot-magiclink-exdev", c.procRootFD, procSameMntMagicRel, syscall.O_RDONLY, testResolveInRoot},
		{"covered-underfd-beneath-child-dotdot-ok", c.underFD, "child/..", testOPath, testResolveBeneath},
		{"covered-underfd-beneath-escape-exdev", c.underFD, "child/../..", testOPath, testResolveBeneath},
		{"covered-underfd-inroot-underfile-ok", c.underFD, "/under_file", syscall.O_RDONLY, testResolveInRoot},
		{"covered-underfd-inroot-overfile-enoent", c.underFD, "/over_file", syscall.O_RDONLY, testResolveInRoot},
		{"covered-underfd-inroot-dotdot-overfile-ok", c.underFD, "/../../../over_file", syscall.O_RDONLY, testResolveInRoot},
		{"covered-underfd-inroot-dotdot-underfile-enoent", c.underFD, "/../../../under_file", syscall.O_RDONLY, testResolveInRoot},

		// RESOLVE_CACHED write-flag rejections in build_open_flags (Linux >= 5.12: 0x20 -> EAGAIN).
		{"cached-with-creat-eagain", c.diskDirFD, "new_cached", syscall.O_CREAT | syscall.O_RDWR, 0x20},
		{"cached-with-trunc-eagain", c.diskDirFD, "reg", syscall.O_TRUNC | syscall.O_RDWR, 0x20},
		{"cached-with-tmpfile-eagain", c.diskDirFD, ".", 0x400000 | syscall.O_DIRECTORY | syscall.O_RDWR, 0x20},
		{"cached-beneath-plus-inroot-einval", c.diskDirFD, "reg", syscall.O_RDONLY, 0x20 | testResolveBeneath | testResolveInRoot},
	} {
		fd, oerr := rawOpenat2Call(tc.dfd, tc.path, testOpenHow{Flags: tc.flags, Resolve: tc.res})
		if oerr == nil {
			_ = syscall.Close(fd)
			c.rec("openat2-"+tc.tag, nil, "ok")
		} else {
			c.rec("openat2-"+tc.tag, oerr, "")
		}
	}

	// Bind-mount crossing from parent directory under RESOLVE_NO_XDEV.
	baseDirF, err := os.OpenFile(c.base, testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		c.rec("open-basedir-opath", err, "")
		return false
	}
	c.deferFn(func() { _ = baseDirF.Close() })
	_, err = rawOpenat2Call(int(baseDirF.Fd()), "bindmnt/reg", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveNoXdev})
	c.rec("openat2-noxdev-bind-same-sb-exdev", err, "")
	return true
}

func (c *openatFDDiffCtx) stageOPathMatrix() bool {
	for _, nt := range []struct {
		tag  string
		path string
		flag int
	}{
		{"reg000", c.diskDir + "/reg000", testOPath},
		{"dir000", c.diskDir + "/dir000", testOPath | syscall.O_DIRECTORY},
		{"rosb-strip-wr-trunc", c.roSB + "/rofile", testOPath | os.O_RDWR | os.O_TRUNC | os.O_CREATE},
		{"missing-strip-creat", c.diskDir + "/no_opath_create", testOPath | os.O_CREATE},
		{"sym-follow", c.diskDir + "/sym_reg", testOPath},
		{"sym-dang-follow", c.diskDir + "/sym_dang", testOPath},
		{"sym-nofol", c.diskDir + "/sym_reg", testOPath | syscall.O_NOFOLLOW},
		{"sym-dang-nofol", c.diskDir + "/sym_dang", testOPath | syscall.O_NOFOLLOW},
		{"sym-nofol-dir-err", c.diskDir + "/sym_dir", testOPath | syscall.O_NOFOLLOW | syscall.O_DIRECTORY},
		{"sym-dir-slash-nofol", c.diskDir + "/sym_dir/", testOPath | syscall.O_NOFOLLOW},
		{"sym-reg-slash-nofol", c.diskDir + "/sym_reg/", testOPath | syscall.O_NOFOLLOW},
		{"fifo", c.diskDir + "/fifo", testOPath | syscall.O_NOFOLLOW},
		{"sock", c.diskDir + "/sock", testOPath | syscall.O_NOFOLLOW},
		{"devnull-nodev", c.nodevNull, testOPath},
		{"proc-root", "/proc", testOPath | syscall.O_DIRECTORY},
		{"proc-self-follow", "/proc/self", testOPath | syscall.O_DIRECTORY},
		{"proc-self-nofol", "/proc/self", testOPath | syscall.O_NOFOLLOW},
		{"proc-mounts-nofol", "/proc/mounts", testOPath | syscall.O_NOFOLLOW},
		{"proc-fddir", "/proc/self/fd", testOPath | syscall.O_DIRECTORY},
	} {
		f, oerr := os.OpenFile(nt.path, nt.flag, 0o644)
		if oerr != nil {
			c.rec("opath-open-"+nt.tag, oerr, "")
			continue
		}
		fi, serr := f.Stat()
		fl, ferr := rawFcntlCall(int(f.Fd()), syscall.F_GETFL, 0)
		var stfs syscall.Statfs_t
		fserr := syscall.Fstatfs(int(f.Fd()), &stfs)
		_ = f.Close()
		if serr != nil {
			c.rec("opath-open-"+nt.tag, serr, "")
			continue
		}
		if ferr != nil {
			c.rec("opath-open-"+nt.tag, ferr, "")
			continue
		}
		c.rec("opath-open-"+nt.tag, fserr, fmt.Sprintf("type=%#o fl=%#x fstype=%v",
			uint32(fi.Mode()&os.ModeType), fl, stfs.Type != 0))
	}
	// Verify roSB/rofile was NOT truncated by O_PATH|O_RDWR|O_TRUNC.
	if b, rerr := os.ReadFile(c.roSB + "/rofile"); rerr != nil || string(b) != "immutable" {
		c.rec("opath-no-trunc-verify", rerr, string(b))
	} else {
		c.rec("opath-no-trunc-verify", nil, "immutable")
	}

	// Exhaustive O_PATH handle operation matrix on regular file, 0o755 dir, 0o000 dir, and /proc leaf.
	dir000OPath, err := os.OpenFile(c.diskDir+"/dir000", testOPath, 0)
	if err != nil {
		c.rec("opath-dir000-handle", err, "")
		return false
	}
	c.rec("opath-dir000-fchdir", dir000OPath.Chdir(), "")
	_ = dir000OPath.Close()

	origWD, _ := os.Getwd()
	c.rec("opath-gooddir-fchdir", c.diskDirF.Chdir(), "ok")
	_ = os.Chdir(origWD)
	c.rec("opath-reg-fchdir", c.regOPathF.Chdir(), "")
	c.rec("opath-reg-deadline", c.regOPathF.SetDeadline(time.Now()), "")

	var b1 [1]byte
	zn, zerr := c.regOPathF.Read(nil)
	c.rec("opath-file-read0", zerr, fmt.Sprintf("n=%d", zn))
	_, err = c.regOPathF.Read(b1[:])
	c.rec("opath-file-read1", err, "")
	_, err = syscall.Read(c.regOPathFD, nil)
	c.rec("opath-sys-read0", err, "")
	_, err = c.regOPathF.ReadAt(b1[:], 0)
	c.rec("opath-file-readat", err, "")
	_, err = syscall.Pread(c.regOPathFD, b1[:], -1)
	c.rec("opath-sys-pread-neg", err, "")
	_, err = syscall.Pread(c.regOPathFD, nil, 0)
	c.rec("opath-sys-pread0", err, "")
	_, err = c.regOPathF.Write(nil)
	c.rec("opath-file-write0", err, "")
	_, err = c.regOPathF.Write(b1[:])
	c.rec("opath-file-write1", err, "")
	_, err = c.regOPathF.WriteAt(b1[:], 0)
	c.rec("opath-file-writeat", err, "")
	_, err = syscall.Pwrite(c.regOPathFD, b1[:], -1)
	c.rec("opath-sys-pwrite-neg", err, "")
	_, err = syscall.Pwrite(c.regOPathFD, nil, 0)
	c.rec("opath-sys-pwrite0", err, "")
	_, err = c.regOPathF.Seek(0, io.SeekStart)
	c.rec("opath-file-seek", err, "")
	_, err = c.diskDirF.ReadDir(-1)
	c.rec("opath-dir-readdir", err, "")
	c.rec("opath-file-chmod", c.regOPathF.Chmod(0o600), "")
	c.rec("opath-file-chown", c.regOPathF.Chown(-1, -1), "")
	c.rec("opath-file-trunc-neg", c.regOPathF.Truncate(-1), "")
	c.rec("opath-file-trunc0", c.regOPathF.Truncate(0), "")
	c.rec("opath-file-sync", c.regOPathF.Sync(), "")
	c.rec("opath-sys-fsync", syscall.Fsync(c.regOPathFD), "")
	c.rec("opath-sys-fdatasync", syscall.Fdatasync(c.regOPathFD), "")
	c.rec("opath-sys-flock", syscall.Flock(c.regOPathFD, syscall.LOCK_EX|syscall.LOCK_NB), "")
	c.rec("opath-sys-fallocate", syscall.Fallocate(c.regOPathFD, 0, -1, 0), "")
	_, err = rawFcntlCall(c.regOPathFD, syscall.F_SETFL, syscall.O_APPEND)
	c.rec("opath-fcntl-setfl", err, "")
	c.rec("opath-fcntl-ofd-nil", func() error {
		_, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(c.regOPathFD), 36, 0)
		if e != 0 {
			return e
		}
		return nil
	}(), "")
	_, err = syscall.Mmap(c.regOPathFD, 0, 0, syscall.PROT_READ, syscall.MAP_SHARED)
	c.rec("opath-mmap-len0", err, "")
	_, err = syscall.Mmap(c.regOPathFD, 1, 4096, syscall.PROT_READ, syscall.MAP_SHARED)
	c.rec("opath-mmap-unaligned", err, "")
	_, err = syscall.Mmap(c.regOPathFD, 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED)
	c.rec("opath-mmap-reg-ebadf", err, "")
	_, err = syscall.Mmap(c.diskDirFD, 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED)
	c.rec("opath-mmap-dir-ebadf", err, "")
	vByte := byte('x')
	c.rec("opath-fsetxattr", rawXattrSet(syscall.SYS_FSETXATTR, nil, c.regOPathFD, mustCStr("user.k"), &vByte, 1, 0), "")
	_, err = rawXattrGet(syscall.SYS_FGETXATTR, nil, c.regOPathFD, mustCStr("user.k"), nil, 0)
	c.rec("opath-fgetxattr", err, "")
	_, err = rawXattrList(syscall.SYS_FLISTXATTR, nil, c.regOPathFD, nil, 0)
	c.rec("opath-flistxattr", err, "")
	c.rec("opath-fremovexattr", rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, c.regOPathFD, mustCStr("user.k")), "")
	c.rec("opath-mknodat-dir-ok", rawMknodAt(c.diskDirFD, mustCStr("mknod_via_opath"), syscall.S_IFIFO|0o600, 0), "ok")
	c.rec("opath-mknodat-nondir-enotdir", rawMknodAt(c.regOPathFD, mustCStr("bad"), syscall.S_IFIFO|0o600, 0), "")

	// Same EBADF matrix on O_PATH *dstProcFile.
	procOPathFD := c.procStatOPathFD
	zn, zerr = c.procStatOPathF.Read(nil)
	c.rec("opath-proc-read0", zerr, fmt.Sprintf("n=%d", zn))
	_, err = c.procStatOPathF.Read(b1[:])
	c.rec("opath-proc-read1", err, "")
	_, err = syscall.Read(procOPathFD, nil)
	c.rec("opath-proc-sys-read0", err, "")
	_, err = c.procStatOPathF.ReadAt(b1[:], 0)
	c.rec("opath-proc-readat", err, "")
	_, err = c.procStatOPathF.Write(b1[:])
	c.rec("opath-proc-write", err, "")
	_, err = c.procStatOPathF.Seek(0, io.SeekStart)
	c.rec("opath-proc-seek", err, "")
	c.rec("opath-proc-trunc-neg", c.procStatOPathF.Truncate(-1), "")
	c.rec("opath-proc-trunc0", c.procStatOPathF.Truncate(0), "")
	c.rec("opath-proc-sync", c.procStatOPathF.Sync(), "")
	c.rec("opath-proc-chmod", c.procStatOPathF.Chmod(0o600), "")
	c.rec("opath-proc-chown", c.procStatOPathF.Chown(-1, -1), "")
	_, err = c.procRootF.ReadDir(-1)
	c.rec("opath-proc-dir-readdir", err, "")

	// (*os.Root).OpenFile with O_PATH.
	jailRoot, err := os.OpenRoot(c.jailDir)
	if err != nil {
		c.rec("openroot-jail", err, "")
		return false
	}
	c.deferFn(func() { _ = jailRoot.Close() })
	_ = jailRoot.WriteFile("rf", []byte("rcontent"), 0o600)
	_ = jailRoot.Chmod("rf", 0o000)
	_ = jailRoot.Mkdir("rsub", 0o755)
	_ = jailRoot.Symlink("rsub", "rsym_dir")
	_ = jailRoot.Symlink("../outside", "rsym_esc")

	if rf0, err := jailRoot.OpenFile("rf", testOPath, 0); err != nil {
		c.rec("root-opath-000", err, "")
	} else {
		fl, _ := rawFcntlCall(int(rf0.Fd()), syscall.F_GETFL, 0)
		_ = rf0.Close()
		c.rec("root-opath-000", nil, fmt.Sprintf("fl=%#x", fl))
	}
	if rfs, err := jailRoot.OpenFile("rsym_esc", testOPath, 0); err != nil {
		c.rec("root-opath-sym-esc-nofol", err, "")
	} else {
		fi, serr := rfs.Stat()
		_ = rfs.Close()
		c.rec("root-opath-sym-esc-nofol", serr, fmt.Sprintf("isLnk=%v", fi != nil && fi.Mode()&os.ModeSymlink != 0))
	}
	if rfd, err := jailRoot.OpenFile("rsym_dir", testOPath|syscall.O_DIRECTORY, 0); err != nil {
		c.rec("root-opath-sym-dir-followed", err, "")
	} else {
		fi, serr := rfd.Stat()
		_ = rfd.Close()
		c.rec("root-opath-sym-dir-followed", serr, fmt.Sprintf("isDir=%v", fi != nil && fi.IsDir()))
	}
	_, err = jailRoot.OpenFile("rsym_esc", testOPath|syscall.O_DIRECTORY, 0)
	c.rec("root-opath-sym-esc-dir-escapes", err, "")
	_, err = jailRoot.OpenFile("rsym_esc/", testOPath|syscall.O_NOFOLLOW, 0)
	c.rec("root-opath-sym-esc-slash-escapes", err, "")
	return true
}

func (c *openatFDDiffCtx) stageDupFcntlAndNewFile() bool {
	var b1 [1]byte
	sharedPath := c.diskDir + "/shared"
	_ = os.WriteFile(sharedPath, []byte("0123456789"), 0o644)
	sf1, err := os.OpenFile(sharedPath, os.O_RDWR, 0)
	if err != nil {
		c.rec("open-shared", err, "")
		return false
	}
	fd1 := int(sf1.Fd())
	c1, gerr := rawFcntlCall(fd1, syscall.F_GETFD, 0)
	c.rec("fcntl-getfd-initial-cloexec", gerr, fmt.Sprintf("fdflags=%d", c1))

	fdDup, err := rawDupCall(fd1)
	c.rec("dup-valid", err, fmt.Sprintf("gt=%v", fdDup > fd1))
	cDup, _ := rawFcntlCall(fdDup, syscall.F_GETFD, 0)
	c.rec("dup-clears-cloexec", nil, fmt.Sprintf("fdflags=%d", cDup))
	_, err = rawFcntlCall(fdDup, syscall.F_SETFD, syscall.FD_CLOEXEC)
	cDupAfter, _ := rawFcntlCall(fdDup, syscall.F_GETFD, 0)
	c.rec("fcntl-setfd-cloexec", err, fmt.Sprintf("fdflags=%d", cDupAfter))

	// dup2(fd, fd) preserves FD_CLOEXEC; dup3(fd, fd, ...) is EINVAL.
	sameFD, err := rawDup2Call(fdDup, fdDup)
	cDupSame, _ := rawFcntlCall(fdDup, syscall.F_GETFD, 0)
	c.rec("dup2-same-preserves-cloexec", err, fmt.Sprintf("eq=%v fdflags=%d", sameFD == fdDup, cDupSame))
	_, err = rawDup3Call(fdDup, fdDup, 0)
	c.rec("dup3-same-einval", err, "")
	_, err = rawDup3Call(fdDup, fdDup+100, 0x1234)
	c.rec("dup3-badflags-einval", err, "")
	_, err = rawDup2Call(fdDup, -1)
	c.rec("dup2-neg-newfd-ebadf", err, "")

	// F_DUPFD and F_DUPFD_CLOEXEC + error precedence.
	fdupMin, err := rawFcntlCall(fd1, syscall.F_DUPFD, fdDup+5)
	cMin, _ := rawFcntlCall(fdupMin, syscall.F_GETFD, 0)
	c.rec("fcntl-fdupfd-min", err, fmt.Sprintf("ge=%v cloexec=%d", fdupMin >= fdDup+5, cMin))
	fdupClo, err := rawFcntlCall(fd1, syscall.F_DUPFD_CLOEXEC, fdDup+5)
	cClo, _ := rawFcntlCall(fdupClo, syscall.F_GETFD, 0)
	c.rec("fcntl-fdupfd-cloexec", err, fmt.Sprintf("gt=%v cloexec=%d", fdupClo > fdupMin, cClo))
	_, err = rawFcntlCall(fd1, syscall.F_DUPFD, -1)
	c.rec("fcntl-fdupfd-neg-einval", err, "")

	// Shared-OFD status flags (F_SETFL O_APPEND|O_NONBLOCK), cursor, Flock, and OFD locks.
	_, err = rawFcntlCall(fd1, syscall.F_SETFL, syscall.O_APPEND|syscall.O_NONBLOCK)
	flDup, ferr := rawFcntlCall(fdDup, syscall.F_GETFL, 0)
	c.rec("fcntl-setfl-shared-ofd", ferr, fmt.Sprintf("err=%v app=%v nb=%v",
		err, flDup&syscall.O_APPEND != 0, flDup&syscall.O_NONBLOCK != 0))

	// os.NewFile adopting fdupMin observes O_APPEND from the shared description.
	adoptedF := os.NewFile(uintptr(fdupMin), "adopted-shared")
	_, wAtErr := adoptedF.WriteAt([]byte("x"), 0)
	c.rec("newfile-adopts-appendmode", nil, fmt.Sprintf("writeAtRefused=%v", wAtErr != nil))
	_, _ = sf1.Seek(2, io.SeekStart)
	posViaAdopted, serr := adoptedF.Seek(0, io.SeekCurrent)
	c.rec("shared-ofd-cursor", serr, fmt.Sprintf("pos=%d", posViaAdopted))
	_, werr := adoptedF.Write([]byte("!")) // appends at offset 10 -> size 11, pos 11
	posAfterAppend, _ := sf1.Seek(0, io.SeekCurrent)
	c.rec("shared-ofd-append-write", werr, fmt.Sprintf("pos=%d", posAfterAppend))
	_, _ = rawFcntlCall(fd1, syscall.F_SETFL, 0)

	// Shared-OFD BSD flock and F_OFD_SETLK across dup + partial close.
	peerF, err := os.OpenFile(sharedPath, os.O_RDWR, 0)
	if err != nil {
		c.rec("open-peer", err, "")
		return false
	}
	c.peerF = peerF
	c.peerFD = int(peerF.Fd())
	c.deferFn(func() { _ = peerF.Close() })

	c.rec("flock-ex-fd1", syscall.Flock(fd1, syscall.LOCK_EX|syscall.LOCK_NB), "ok")
	c.rec("flock-ex-same-ofd-dup", syscall.Flock(fdDup, syscall.LOCK_EX|syscall.LOCK_NB), "ok")
	c.rec("flock-ex-peer-blocked", syscall.Flock(c.peerFD, syscall.LOCK_EX|syscall.LOCK_NB), "")
	c.rec("ofd-wrlck-fd1", syscall.FcntlFlock(uintptr(fd1), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 4}), "ok")
	c.rec("close-sf1-keeps-ofd-alive", sf1.Close(), "ok")
	c.rec("closed-sf1-read-errclosed", func() error { _, e := sf1.Read(b1[:]); return e }(), "")
	c.rec("flock-still-held-after-sf1-close", syscall.Flock(c.peerFD, syscall.LOCK_EX|syscall.LOCK_NB), "")
	c.rec("ofd-still-held-after-sf1-close", syscall.FcntlFlock(uintptr(c.peerFD), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 4}), "")
	c.rec("flock-unlock-via-dup", syscall.Flock(fdDup, syscall.LOCK_UN), "ok")
	c.rec("flock-peer-acquires-after-dup-unlock", syscall.Flock(c.peerFD, syscall.LOCK_EX|syscall.LOCK_NB), "ok")
	_ = syscall.Flock(c.peerFD, syscall.LOCK_UN)

	// dup2 onto an already-open target atomically closes the target description.
	victimF, _ := os.OpenFile(sharedPath, os.O_RDWR, 0)
	victimFD := int(victimF.Fd())
	_ = syscall.Flock(victimFD, syscall.LOCK_EX|syscall.LOCK_NB)
	_, err = rawDup2Call(c.peerFD, victimFD)
	// victimF's sole FD slot was overwritten by peerFD, so victimF's exclusive flock released!
	probeF, _ := os.OpenFile(sharedPath, os.O_RDWR, 0)
	flockAfterOverwrite := syscall.Flock(int(probeF.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	_ = syscall.Flock(int(probeF.Fd()), syscall.LOCK_UN)
	_ = probeF.Close()
	_ = syscall.Close(victimFD)
	c.rec("dup2-atomic-target-close-releases-flock", err, fmt.Sprintf("probeErr=%v", flockAfterOverwrite))

	// Close remaining dup'd slots on shared description -> releases OFD lock.
	_ = adoptedF.Close()
	_ = syscall.Close(fdDup)
	_ = syscall.Close(fdupClo)
	c.rec("ofd-released-after-last-dup-close", syscall.FcntlFlock(uintptr(c.peerFD), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 4}), "ok")

	// Closed FD error precedence on DUP*, FCNTL.
	_, err = rawDupCall(fdupClo)
	c.rec("dup-closed-ebadf", err, "")
	_, err = rawDup2Call(fdupClo, fdupClo)
	c.rec("dup2-closed-same-ebadf", err, "")
	_, err = rawDup3Call(fdupClo, fdupClo, 0)
	c.rec("dup3-closed-same-einval-beats-ebadf", err, "")
	_, err = rawFcntlCall(fdupClo, syscall.F_DUPFD, -1)
	c.rec("fcntl-closed-ebadf-beats-neg-minfd", err, "")
	_, err = rawFcntlCall(fdupClo, syscall.F_GETFD, 0)
	c.rec("fcntl-getfd-closed-ebadf", err, "")
	_, err = rawFcntlCall(fdupClo, syscall.F_SETFD, 1)
	c.rec("fcntl-setfd-closed-ebadf", err, "")
	_, err = rawFcntlCall(fdupClo, syscall.F_GETFL, 0)
	c.rec("fcntl-getfl-closed-ebadf", err, "")

	// os.NewFile(<0) and os.NewFile(closed/unowned FD) + SyscallConn lifecycle.
	c.rec("newfile-neg-nil", nil, fmt.Sprintf("nil=%v", os.NewFile(^uintptr(0), "neg") == nil))
	c.recordUnownedNewFileMatrix(fdupClo)
	return true
}

func (c *openatFDDiffCtx) recordUnownedNewFileMatrix(closedFD int) {
	var b1 [1]byte
	badF := os.NewFile(uintptr(closedFD), "unowned-fd")
	badFDPre := badF.Fd()
	rcBad, rcErr := badF.SyscallConn()
	var ctrlFD uintptr
	ctrlErr := rcBad.Control(func(fd uintptr) { ctrlFD = fd })
	readWaitErr := rcBad.Read(func(uintptr) bool { return false })
	writeWaitErr := rcBad.Write(func(uintptr) bool { return false })
	readDoneErr := rcBad.Read(func(uintptr) bool { return true })
	writeDoneErr := rcBad.Write(func(uintptr) bool { return true })
	zn, zerr := badF.Read(nil)
	_, badRead1 := badF.Read(b1[:])
	_, badReadAt := badF.ReadAt(b1[:], 0)
	_, badWrite := badF.Write(b1[:])
	_, badWriteAt := badF.WriteAt(b1[:], 0)
	_, badSeek := badF.Seek(0, io.SeekStart)
	_, badStat := badF.Stat()
	badChmod := badF.Chmod(0o600)
	badChown := badF.Chown(-1, -1)
	badChdir := badF.Chdir()
	_, badReaddir := badF.ReadDir(-1)
	badSync := badF.Sync()
	badTruncNeg := badF.Truncate(-1)
	badTrunc0 := badF.Truncate(0)
	badDeadline := badF.SetDeadline(time.Now())
	badClose1 := badF.Close()
	badClose2 := badF.Close()
	badFDPost := badF.Fd()
	ctrlClosedErr := rcBad.Control(func(uintptr) {})
	rcAfterClose, rcAfterCloseErr := badF.SyscallConn()
	readClosedErr := rcAfterClose.Read(func(uintptr) bool { return true })
	c.rec("newfile-unowned-rawread-wait", readWaitErr, "")
	c.rec("newfile-unowned-rawwrite-wait", writeWaitErr, "")
	if c.isSim && (!errors.Is(readWaitErr, os.DSTErrWaitUnsupported) || !errors.Is(writeWaitErr, os.DSTErrWaitUnsupported)) {
		c.rec("newfile-unowned-sim-sentinel-mismatch", readWaitErr, "")
	}
	// Post-close operations on badF must all report ErrClosed / poll.ErrFileClosing.
	_, badClosedRead := badF.Read(b1[:])
	_, badClosedReadAt := badF.ReadAt(b1[:], 0)
	_, badClosedWrite := badF.Write(b1[:])
	_, badClosedWriteAt := badF.WriteAt(b1[:], 0)
	_, badClosedSeek := badF.Seek(0, io.SeekStart)
	badClosedTrunc := badF.Truncate(0)
	badClosedSync := badF.Sync()
	badClosedChdir := badF.Chdir()
	_, badClosedStat := badF.Stat()
	_, badClosedReaddir := badF.ReadDir(-1)
	badClosedChmod := badF.Chmod(0o600)
	badClosedChown := badF.Chown(-1, -1)
	badClosedDeadline := badF.SetDeadline(time.Now())
	allPostCloseOK := errors.Is(badClosedRead, os.ErrClosed) &&
		errors.Is(badClosedReadAt, os.ErrClosed) &&
		errors.Is(badClosedWrite, os.ErrClosed) &&
		errors.Is(badClosedWriteAt, os.ErrClosed) &&
		errors.Is(badClosedSeek, os.ErrClosed) &&
		errors.Is(badClosedTrunc, os.ErrClosed) &&
		errors.Is(badClosedSync, os.ErrClosed) &&
		errors.Is(badClosedChdir, os.ErrClosed) &&
		errors.Is(badClosedStat, os.ErrClosed) &&
		(errors.Is(badClosedReaddir, os.ErrClosed) || (!c.isSim && errors.Is(badClosedReaddir, poll.ErrFileClosing))) &&
		errors.Is(badClosedChmod, os.ErrClosed) &&
		errors.Is(badClosedChown, os.ErrClosed) &&
		errors.Is(badClosedDeadline, poll.ErrFileClosing)

	// Close() inside an active RawConn.Control callback on an unowned NewFile handle
	// defers closing until Control returns without EBADF.
	badPinF := os.NewFile(uintptr(closedFD), "unowned-pinned")
	rcBadPin, _ := badPinF.SyscallConn()
	var innerBadClose error
	pinCtrlErr := rcBadPin.Control(func(uintptr) {
		innerBadClose = badPinF.Close()
	})
	afterPinClose := badPinF.Close()

	c.rec("newfile-unowned-matrix", rcErr, fmt.Sprintf(
		"fdMatch=%v ctrlMatch=%v ctrlErr=%v rwOk=%v/%v r0=%d/%v ebadf=%v/%v/%v/%v/%v/%v/%v/%v/%v/%v/%v truncNeg=%v trunc0=%v dl=%v c1=%v c2=%v postFD=%v postCtrl=%v rc2=%v postRead=%v allPostClosed=%v pinClose=%v/%v/%v",
		badFDPre == uintptr(closedFD),
		ctrlFD == uintptr(closedFD),
		ctrlErr,
		readDoneErr == nil,
		writeDoneErr == nil,
		zn, zerr,
		errors.Is(badRead1, syscall.EBADF),
		errors.Is(badReadAt, syscall.EBADF),
		errors.Is(badWrite, syscall.EBADF),
		errors.Is(badWriteAt, syscall.EBADF),
		errors.Is(badSeek, syscall.EBADF),
		errors.Is(badStat, syscall.EBADF),
		errors.Is(badChmod, syscall.EBADF),
		errors.Is(badChown, syscall.EBADF),
		errors.Is(badChdir, syscall.EBADF),
		errors.Is(badReaddir, syscall.EBADF),
		errors.Is(badSync, syscall.EBADF),
		errors.Is(badTruncNeg, syscall.EINVAL),
		errors.Is(badTrunc0, syscall.EBADF),
		errors.Is(badDeadline, os.ErrNoDeadline),
		errors.Is(badClose1, syscall.EBADF),
		errors.Is(badClose2, os.ErrClosed),
		badFDPost == ^uintptr(0),
		errors.Is(ctrlClosedErr, poll.ErrFileClosing),
		rcAfterCloseErr == nil,
		errors.Is(readClosedErr, poll.ErrFileClosing),
		allPostCloseOK,
		innerBadClose == nil,
		pinCtrlErr == nil,
		errors.Is(afterPinClose, os.ErrClosed),
	))
}

func (c *openatFDDiffCtx) stageProcLiveNSAndOpenFlags() bool {
	var b1 [1]byte
	vByte := byte('x')

	// Non-O_PATH /proc/self/stat and /proc/self/fd virtual-FD matrix (F_GETFL, F_SETFL, NewFile,
	// SyscallConn, raw Read/Write/Pread/Pwrite/Seek/Fsync/Fdatasync, Chdir, WriteAt, f*xattr).
	procLiveF, err := os.Open("/proc/self/stat")
	if err != nil {
		c.rec("open-proc-live-stat", err, "")
		return false
	}
	procLiveFD := int(procLiveF.Fd())
	_, procSetflErr := rawFcntlCall(procLiveFD, syscall.F_SETFL, syscall.O_APPEND|syscall.O_NONBLOCK)
	procFlAfter, procGetflErr := rawFcntlCall(procLiveFD, syscall.F_GETFL, 0)
	procDupFD, _ := rawDupCall(procLiveFD)
	procAdopted := os.NewFile(uintptr(procDupFD), "adopted-proc-stat")
	_, procAdoptedWriteAt := procAdopted.WriteAt(b1[:], 0)
	procRC, procRCErr := procAdopted.SyscallConn()
	var procRCCtrlFD uintptr
	_ = procRC.Control(func(fd uintptr) { procRCCtrlFD = fd })
	_, procSysRead0 := syscall.Read(procLiveFD, nil)
	_, procSysWrite0 := syscall.Write(procLiveFD, nil)
	_, procSysWrite1 := syscall.Write(procLiveFD, b1[:])
	var procPreadBuf [4]byte
	procPreadN, procPreadErr := syscall.Pread(procLiveFD, procPreadBuf[:], 0)
	_, procPwriteErr := syscall.Pwrite(procLiveFD, b1[:], 0)
	procSeekPos, procSeekErr := syscall.Seek(procLiveFD, 2, io.SeekCurrent)
	procSeek2GPos, procSeek2GErr := syscall.Seek(procLiveFD, 1<<31, io.SeekStart)
	_, procSeekEndErr := syscall.Seek(procLiveFD, 0, io.SeekEnd)
	_, procSeekBadErr := syscall.Seek(procLiveFD, -100, io.SeekStart)
	procFsyncErr := syscall.Fsync(procLiveFD)
	procFdatasyncErr := syscall.Fdatasync(procLiveFD)
	procChdirErr := procLiveF.Chdir()
	_, procWriteAtErr := procLiveF.WriteAt(b1[:], 0)
	_ = procAdopted.Close()
	_ = procLiveF.Close()
	bootF, _ := os.Open("/proc/sys/kernel/random/boot_id")
	_, bootPwriteErr := syscall.Pwrite(int(bootF.Fd()), b1[:], 0)
	bootSeek2GPos, bootSeek2GErr := bootF.Seek(1<<31, io.SeekStart)
	bootSeekEndPos, bootSeekEndErr := bootF.Seek(0, io.SeekEnd)
	_ = bootF.Close()
	c.rec("proc-live-stat-fd-matrix", procRCErr, fmt.Sprintf(
		"setfl=%v getfl=%v app=%v nb=%v adoptedWAt=%v rcMatch=%v r0=%v w0=%v w1=%v pread=%v/%v pwrite=%v bootPw=%v seek=%d/%v/%v/%v/%v bootSeek=%v/%v/%d/%v fsync=%v/%v chdir=%v wat=%v",
		procSetflErr,
		procGetflErr,
		procFlAfter&syscall.O_APPEND != 0,
		procFlAfter&syscall.O_NONBLOCK != 0,
		procAdoptedWriteAt != nil,
		procRCCtrlFD == uintptr(procDupFD),
		procSysRead0,
		errors.Is(procSysWrite0, syscall.EBADF),
		errors.Is(procSysWrite1, syscall.EBADF),
		procPreadN == 4,
		procPreadErr,
		errors.Is(procPwriteErr, syscall.ESPIPE),
		errors.Is(bootPwriteErr, syscall.EBADF),
		procSeekPos,
		procSeekErr,
		procSeek2GPos == 1<<31 && procSeek2GErr == nil,
		errors.Is(procSeekEndErr, syscall.EINVAL),
		errors.Is(procSeekBadErr, syscall.EINVAL),
		bootSeek2GPos == 1<<31 && bootSeek2GErr == nil,
		bootSeekEndErr,
		bootSeekEndPos,
		bootSeekEndPos == 0,
		errors.Is(procFsyncErr, syscall.EINVAL),
		errors.Is(procFdatasyncErr, syscall.EINVAL),
		errors.Is(procChdirErr, syscall.ENOTDIR),
		errors.Is(procWriteAtErr, syscall.ESPIPE),
	))

	// Open /proc/self/fd (non-O_PATH) and exercise fgetxattr/fsetxattr + reopen via /proc/self/fd/<dir_fd>.
	procFDDirLive, err := os.Open("/proc/self/fd")
	if err == nil {
		fddFD := int(procFDDirLive.Fd())
		_, fgErr := rawXattrGet(syscall.SYS_FGETXATTR, nil, fddFD, mustCStr("user.k"), nil, 0)
		fsErr := rawXattrSet(syscall.SYS_FSETXATTR, nil, fddFD, mustCStr("user.k"), &vByte, 1, 0)
		reopenedFDDir, roErr := os.Open(fmt.Sprintf("/proc/self/fd/%d", fddFD))
		if reopenedFDDir != nil {
			_ = reopenedFDDir.Close()
		}
		_ = procFDDirLive.Close()
		c.rec("proc-fddir-live-fxattr-and-reopen", roErr, fmt.Sprintf("fget=%v fset=%v",
			errors.Is(fgErr, syscall.EOPNOTSUPP), errors.Is(fsErr, syscall.EOPNOTSUPP)))
	}

	// Open /proc/self/ns/pid and /proc/self/ns with O_PATH and inspect Statfs/Fstatfs (NSFS_MAGIC),
	// RESOLVE_NO_XDEV via /proc/self/fd/<fd>, canonical /proc/<pid>/ns* & /proc/thread-self/ns*,
	// non-O_PATH S_IMMUTABLE / O_NOATIME / O_DIRECT open refusal matrix, Chown, Getxattr, and Mknod.
	if nsOPath, nserr := os.OpenFile("/proc/self/ns/pid", testOPath, 0); nserr == nil {
		nsLink := fmt.Sprintf("/proc/self/fd/%d", nsOPath.Fd())
		var nsDirectStfs, nsThreadStfs, nsPidStfs, nsStfs, nsFstfs syscall.Statfs_t
		dirStfsErr := syscall.Statfs("/proc/self/ns/pid", &nsDirectStfs)
		thrStfsErr := syscall.Statfs("/proc/thread-self/ns/pid", &nsThreadStfs)
		pidStfsErr := syscall.Statfs(fmt.Sprintf("/proc/%d/ns/pid", os.Getpid()), &nsPidStfs)
		stfsErr := syscall.Statfs(nsLink, &nsStfs)
		fstfsErr := syscall.Fstatfs(int(nsOPath.Fd()), &nsFstfs)
		_, noxdevErr := rawOpenat2Call(c.procRootFD, fmt.Sprintf("self/fd/%d", nsOPath.Fd()), testOpenHow{Flags: uint64(testOPath), Resolve: testResolveNoXdev})
		chErr := os.Chown(nsLink, 7777, 7777)
		_, gxErr := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(nsLink), 0, mustCStr("user.k"), nil, 0)
		sxErr := rawXattrSet(syscall.SYS_SETXATTR, mustCStr(nsLink), 0, mustCStr("user.k"), &vByte, 1, 0)
		mkErr := rawMknodAt(testATFdCwd, mustCStr(nsLink), syscall.S_IFIFO|0o600, 0)
		stInfo, stInfoErr := os.Stat(nsLink)
		reopenOPath, ropErr := os.OpenFile(nsLink, testOPath, 0)
		if reopenOPath != nil {
			_ = reopenOPath.Close()
		}
		nsOpenRefusalsOK := true
		for _, tgt := range []string{"/proc/self/ns/pid", nsLink} {
			for _, tc := range []struct {
				fl   int
				want syscall.Errno
			}{
				{syscall.O_WRONLY, syscall.EPERM},
				{syscall.O_RDWR, syscall.EPERM},
				{syscall.O_RDONLY | syscall.O_TRUNC, syscall.EPERM},
				{0x3, syscall.EPERM},
				{syscall.O_CREAT | syscall.O_WRONLY, syscall.EPERM},
				{syscall.O_CREAT | syscall.O_EXCL | syscall.O_WRONLY, syscall.EEXIST},
				{syscall.O_WRONLY | syscall.O_DIRECTORY, syscall.ENOTDIR},
				{syscall.O_RDONLY | syscall.O_NOATIME, syscall.EPERM},
				{syscall.O_RDONLY | syscall.O_DIRECT, syscall.EINVAL},
			} {
				var mode uint32
				if tc.fl&syscall.O_CREAT != 0 {
					mode = 0o600
				}
				fd, e := rawOpenatCall(testATFdCwd, mustCStr(tgt), tc.fl, mode)
				if e == nil {
					_ = syscall.Close(fd)
				}
				if !errors.Is(e, tc.want) {
					nsOpenRefusalsOK = false
				}
				_, oe := os.OpenFile(tgt, tc.fl, os.FileMode(mode))
				if !errors.Is(oe, tc.want) {
					nsOpenRefusalsOK = false
				}
			}
		}
		_, eProcDirNOA := rawOpenatCall(testATFdCwd, mustCStr("/proc"), syscall.O_RDONLY|syscall.O_NOATIME, 0)
		_, eProcSelfDirect := rawOpenatCall(testATFdCwd, mustCStr("/proc/self"), syscall.O_RDONLY|syscall.O_DIRECT, 0)
		_ = nsOPath.Close()
		c.rec("proc-ns-pid-opath-via-fd", stfsErr, fmt.Sprintf(
			"dirStfs=%v/%v/%v fstfs=%v magic=%#x/%#x/%#x/%#x/%#x noxdev=%v chownEperm=%v gx=%v sx=%v mkEexist=%v st=%v/%04o rop=%v nsOpen=%v pdir=%v/%v",
			dirStfsErr, thrStfsErr, pidStfsErr, fstfsErr,
			int64(nsDirectStfs.Type), int64(nsThreadStfs.Type), int64(nsPidStfs.Type), int64(nsStfs.Type), int64(nsFstfs.Type),
			errors.Is(noxdevErr, syscall.EXDEV),
			errors.Is(chErr, syscall.EPERM), errors.Is(gxErr, syscall.EOPNOTSUPP), errors.Is(sxErr, syscall.EPERM),
			errors.Is(mkErr, syscall.EEXIST), stInfoErr, stInfo.Mode()&0o7777, ropErr,
			nsOpenRefusalsOK, errors.Is(eProcDirNOA, syscall.EPERM), errors.Is(eProcSelfDirect, syscall.EINVAL)))
	}

	// Open /proc/self/ns directory with O_PATH|O_DIRECTORY and traverse "pid" and "..", plus /proc/<pid>/ns/pid & /proc/thread-self/ns/pid.
	if nsDirF, nserr := os.OpenFile("/proc/self/ns", testOPath|syscall.O_DIRECTORY, 0); nserr == nil {
		nsDirFD := int(nsDirF.Fd())
		pidLinkFD, e1 := rawOpenatCall(nsDirFD, mustCStr("pid"), testOPath|syscall.O_NOFOLLOW, 0)
		var pidLinkStfs syscall.Statfs_t
		if e1 == nil {
			_ = syscall.Fstatfs(pidLinkFD, &pidLinkStfs)
			_ = syscall.Close(pidLinkFD)
		}
		pidNsFD, e2 := rawOpenatCall(nsDirFD, mustCStr("pid"), testOPath, 0)
		var pidNsStfs syscall.Statfs_t
		if e2 == nil {
			_ = syscall.Fstatfs(pidNsFD, &pidNsStfs)
			_ = syscall.Close(pidNsFD)
		}
		upTaskFD, e3 := rawOpenatCall(nsDirFD, mustCStr(".."), testOPath|syscall.O_DIRECTORY, 0)
		if e3 == nil {
			_ = syscall.Close(upTaskFD)
		}
		rlViaFD, e4 := os.Readlink(fmt.Sprintf("/proc/self/fd/%d/pid", nsDirFD))
		curPID := os.Getpid()
		rlByPID, e5 := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", curPID))
		rlThread, e6 := os.Readlink("/proc/thread-self/ns/pid")
		nsDirInfo, e7 := os.Stat(fmt.Sprintf("/proc/%d/ns", curPID))
		nsSetErr := rawXattrSet(syscall.SYS_SETXATTR, mustCStr(fmt.Sprintf("/proc/%d/ns", curPID)), 0, mustCStr("user.k"), &vByte, 1, 0)
		_, eNsNoXdev := rawOpenat2Call(nsDirFD, "pid", testOpenHow{Flags: uint64(testOPath), Resolve: testResolveNoXdev})
		_ = nsDirF.Close()
		c.rec("proc-ns-dirfd-and-canonical-pid", e1, fmt.Sprintf(
			"e2=%v e3=%v e4=%v e5=%v e6=%v sameRL=%v magic=%#x/%#x nsMode=%v/%04o nsSetEacces=%v noxdev=%v",
			e2, e3, e4, e5, e6, rlViaFD != "" && rlViaFD == rlByPID && rlByPID == rlThread,
			int64(pidLinkStfs.Type), int64(pidNsStfs.Type), e7, nsDirInfo.Mode().Perm(), errors.Is(nsSetErr, syscall.EACCES), errors.Is(eNsNoXdev, syscall.EXDEV)))
	}

	c.recordProcChmodOpenFlagsAndSyscallConn()
	return true
}

func (c *openatFDDiffCtx) recordProcChmodOpenFlagsAndSyscallConn() {
	// Chmod on VFS symlink via /proc/self/fd/<symlink_opath_fd>, slashed O_CREAT on /proc/self/fd/<missing>/,
	// non-O_PATH O_NOFOLLOW open on /proc/self/fd/<vfd>, and /proc O_PATH reopen.
	symOP, symOPErr := os.OpenFile(c.diskDir+"/sym_abs", testOPath|syscall.O_NOFOLLOW, 0)
	var symChmodErr error
	if symOPErr == nil {
		symChmodErr = os.Chmod(fmt.Sprintf("/proc/self/fd/%d", symOP.Fd()), 0)
		_ = symOP.Close()
	}
	symLfi, symLerr := os.Lstat(c.diskDir + "/sym_abs")
	_, slashMissingErr := os.OpenFile("/proc/self/fd/1074700000/", os.O_CREATE|os.O_RDWR, 0o600)
	_, nofolMagicErr := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", c.peerFD), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	procSymOPath, psErr := os.OpenFile("/proc/mounts", testOPath|syscall.O_NOFOLLOW, 0)
	var procSymReopenErr error
	if psErr == nil {
		_, procSymReopenErr = os.Open(fmt.Sprintf("/proc/self/fd/%d", procSymOPath.Fd()))
		_ = procSymOPath.Close()
	}
	procStatOP, psoErr := os.OpenFile("/proc/self/stat", testOPath, 0)
	var procStatReopenErr error
	if psoErr == nil {
		rf, rerr := os.Open(fmt.Sprintf("/proc/self/fd/%d", procStatOP.Fd()))
		procStatReopenErr = rerr
		if rf != nil {
			_ = rf.Close()
		}
		_ = procStatOP.Close()
	}
	c.rec("proc-fd-chmod-sym-and-reopen-edges", symLerr, fmt.Sprintf(
		"chmodEop=%v symPerm=%04o slashCreatEisdir=%v nofolEloop=%v symReopenEloop=%v statReopen=%v",
		errors.Is(symChmodErr, syscall.EOPNOTSUPP), symLfi.Mode().Perm(),
		errors.Is(slashMissingErr, syscall.EISDIR), errors.Is(nofolMagicErr, syscall.ELOOP),
		errors.Is(procSymReopenErr, syscall.ELOOP), procStatReopenErr))

	// O_NOATIME, O_DIRECT, F_GETFL, F_SETFL, and 64-bit high-bit FD/arg truncation conformance.
	regNOA, eRegNOA := rawOpenat2Call(c.diskDirFD, "reg", testOpenHow{Flags: uint64(syscall.O_RDONLY | syscall.O_NOATIME | syscall.O_DIRECT)})
	var regFl int
	var setClearErr error
	if eRegNOA == nil {
		regFl, _ = rawFcntlCall(regNOA, syscall.F_GETFL, 0)
		_, setClearErr = rawFcntlCall(regNOA, syscall.F_SETFL, 0)
		regFl2, _ := rawFcntlCall(regNOA, syscall.F_GETFL, 0)
		if regFl2&(syscall.O_NOATIME|syscall.O_DIRECT) != 0 {
			setClearErr = syscall.EINVAL
		}
		_ = syscall.Close(regNOA)
	}
	_, eDirDirect := rawOpenat2Call(c.diskDirFD, "dir", testOpenHow{Flags: uint64(syscall.O_RDONLY | syscall.O_DIRECT)})
	dirNOAFD, eDirNOA := rawOpenatCall(c.diskDirFD, mustCStr("dir"), syscall.O_RDONLY|syscall.O_NOATIME, 0)
	var setDirDirectErr error
	if eDirNOA == nil {
		_, setDirDirectErr = rawFcntlCall(dirNOAFD, syscall.F_SETFL, syscall.O_DIRECT)
		_ = syscall.Close(dirNOAFD)
	}
	_, eBootNOA := rawOpenat2Call(testATFdCwd, "/proc/sys/kernel/random/boot_id", testOpenHow{Flags: uint64(syscall.O_RDONLY | syscall.O_NOATIME)})
	_, eStatDirect := rawOpenatCall(testATFdCwd, mustCStr("/proc/self/stat"), syscall.O_RDONLY|syscall.O_DIRECT, 0)
	statNOAFD, eStatNOA := rawOpenat2Call(testATFdCwd, "/proc/self/stat", testOpenHow{Flags: uint64(syscall.O_RDONLY | syscall.O_NOATIME)})
	var statNOAFl int
	var statSetDirectErr error
	if eStatNOA == nil {
		statNOAFl, _ = rawFcntlCall(statNOAFD, syscall.F_GETFL, 0)
		_, statSetDirectErr = rawFcntlCall(statNOAFD, syscall.F_SETFL, syscall.O_DIRECT)
		_ = syscall.Close(statNOAFD)
	}
	bootPlainF, _ := os.Open("/proc/sys/kernel/random/boot_id")
	_, bootSetNOAErr := rawFcntlCall(int(bootPlainF.Fd()), syscall.F_SETFL, syscall.O_NOATIME)
	_, bootSetDirectErr := rawFcntlCall(int(bootPlainF.Fd()), syscall.F_SETFL, syscall.O_DIRECT)
	_ = bootPlainF.Close()

	// 64-bit register upper-32-bit truncation on virtual fd and fcntl arg.
	hiTruncOK := true
	if unsafe.Sizeof(uintptr(0)) == 8 {
		shift := uint(35)
		hiBit := uintptr(1) << shift
		_, _, eFget := syscall.Syscall(syscall.SYS_FCNTL, uintptr(uint32(c.peerFD))|hiBit, syscall.F_GETFL, 0)
		dupHi, _, eFdup := syscall.Syscall(syscall.SYS_FCNTL, uintptr(uint32(c.peerFD))|hiBit, syscall.F_DUPFD, hiBit|uintptr(uint32(c.peerFD)))
		if eFdup == 0 {
			_, _, eClose := syscall.Syscall(syscall.SYS_CLOSE, uintptr(uint32(dupHi))|hiBit, 0, 0)
			hiTruncOK = eFget == 0 && eClose == 0
		} else {
			hiTruncOK = false
		}
	}
	c.rec("open-noatime-direct-and-32bit-trunc", eRegNOA, fmt.Sprintf(
		"regKeep=%v/%v clr=%v dirDir=%v dirNOA=%v/%v bootNOA=%v statDir=%v statNOA=%v/%v/%v bootSet=%v/%v hiTrunc=%v",
		regFl&syscall.O_NOATIME != 0, regFl&syscall.O_DIRECT != 0, setClearErr,
		errors.Is(eDirDirect, syscall.EINVAL), eDirNOA, errors.Is(setDirDirectErr, syscall.EINVAL),
		errors.Is(eBootNOA, syscall.EPERM), errors.Is(eStatDirect, syscall.EINVAL),
		eStatNOA, statNOAFl&syscall.O_NOATIME != 0, errors.Is(statSetDirectErr, syscall.EINVAL),
		errors.Is(bootSetNOAErr, syscall.EPERM), errors.Is(bootSetDirectErr, syscall.EINVAL), hiTruncOK))

	// Live SyscallConn on *dstFile.
	rcPeer, err := c.peerF.SyscallConn()
	var sawPeerSt syscall.Stat_t
	var peerFstatErr error
	peerCtrlErr := rcPeer.Control(func(fd uintptr) {
		peerFstatErr = syscall.Fstat(int(fd), &sawPeerSt)
	})
	c.rec("syscallconn-live-file", err, fmt.Sprintf("ctrl=%v fstat=%v size=%d", peerCtrlErr, peerFstatErr, sawPeerSt.Size))
}

func (c *openatFDDiffCtx) stageProcSelfFDAndReadlink() bool {
	vByte := byte('x')
	roF, _ := os.OpenFile(c.diskDir+"/reg", os.O_RDONLY, 0)
	c.deferFn(func() { _ = roF.Close() })
	woF, _ := os.OpenFile(c.diskDir+"/reg", os.O_WRONLY, 0)
	c.deferFn(func() { _ = woF.Close() })

	for _, tm := range []struct {
		tag string
		fd  int
	}{
		{"ro", int(roF.Fd())},
		{"wo", int(woF.Fd())},
		{"rw", c.peerFD},
		{"opath", c.regOPathFD},
	} {
		lfi, lerr := os.Lstat(fmt.Sprintf("/proc/self/fd/%d", tm.fd))
		if lerr != nil {
			c.rec("proc-fd-lstat-"+tm.tag, lerr, "")
		} else {
			st := lfi.Sys().(*syscall.Stat_t)
			fdPath := fmt.Sprintf("/proc/self/fd/%d", tm.fd)
			_, lgOtherErr := rawXattrGet(syscall.SYS_LGETXATTR, mustCStr(fdPath), 0, mustCStr("other.k"), nil, 0)
			lsOtherErr := rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(fdPath), 0, mustCStr("other.k"), &vByte, 1, 0)
			c.rec("proc-fd-lstat-"+tm.tag, nil, fmt.Sprintf("lnk=%v perm=%04o size=%d uid=%v lg=%v ls=%v",
				lfi.Mode()&os.ModeSymlink != 0, lfi.Mode().Perm(), lfi.Size(), st.Uid == 7777, lgOtherErr, lsOtherErr))
		}
	}

	fdDirEntries, err := os.ReadDir("/proc/self/fd")
	foundPeerInFDDir := false
	allSymlinks := true
	peerName := strconv.Itoa(c.peerFD)
	for _, e := range fdDirEntries {
		if e.Name() == peerName {
			foundPeerInFDDir = true
		}
		if e.Type()&os.ModeSymlink == 0 {
			allSymlinks = false
		}
	}
	c.rec("proc-self-fd-readdir", err, fmt.Sprintf("foundPeer=%v allLnk=%v", foundPeerInFDDir, allSymlinks))

	// Chunked Readdir (FileInfo) and Readdirnames + Seek(0) rewind on /proc/self/fd.
	if fdDirH, err := os.Open("/proc/self/fd"); err != nil {
		c.rec("proc-self-fd-chunked-rewind", err, "")
	} else {
		infos1, err1 := fdDirH.Readdir(1)
		_, seekErr := fdDirH.Seek(0, io.SeekStart)
		names2, err2 := fdDirH.Readdirnames(1)
		maxPos, seekMaxErr := fdDirH.Seek(0x7fffffff, io.SeekStart)
		namesMax, errMax := fdDirH.Readdirnames(1)
		_, seek2GErr := fdDirH.Seek(1<<31, io.SeekStart)
		endPos, seekEndErr := fdDirH.Seek(0, io.SeekEnd)
		_ = fdDirH.Close()
		sameFirst := len(infos1) == 1 && len(names2) == 1 && infos1[0].Name() == names2[0] && infos1[0].Mode()&os.ModeSymlink != 0
		c.rec("proc-self-fd-chunked-rewind", seekErr, fmt.Sprintf("e1=%v e2=%v sameFirst=%v max=%v/%v/%v/%d s2g=%v end=%d/%v",
			err1, err2, sameFirst, maxPos == 0x7fffffff, seekMaxErr, errors.Is(errMax, io.EOF), len(namesMax),
			errors.Is(seek2GErr, syscall.EINVAL), endPos, seekEndErr))
	}

	// Readlink across rename, unlink, rmdir, detached live, detached unlinked, /dev/null, and /proc.
	trackPath := c.diskDir + "/track_orig"
	_ = os.WriteFile(trackPath, []byte("tracked-payload"), 0o644)
	trackOPathF, err := os.OpenFile(trackPath, testOPath, 0)
	if err != nil {
		c.rec("open-track-opath", err, "")
		return false
	}
	c.deferFn(func() { _ = trackOPathF.Close() })
	trackProcLink := fmt.Sprintf("/proc/self/fd/%d", trackOPathF.Fd())

	rl1, e1 := os.Readlink(trackProcLink)
	c.rec("proc-fd-readlink-orig", e1, strings.TrimPrefix(rl1, c.base))

	_ = os.Rename(trackPath, c.diskDir+"/track_moved")
	rl2, e2 := os.Readlink(trackProcLink)
	c.rec("proc-fd-readlink-renamed", e2, strings.TrimPrefix(rl2, c.base))

	// Set/get xattr and chmod through /proc/self/fd/<opath_fd> while linked, then unlink and reopen!
	mx := []byte("magic-xattr")
	c.rec("proc-fd-jump-setxattr", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(trackProcLink), 0, mustCStr("user.m"), &mx[0], uintptr(len(mx)), 0), "ok")
	c.rec("proc-fd-jump-chmod", os.Chmod(trackProcLink, 0o600), "ok")
	c.rec("proc-fd-lchown-self", os.Lchown(trackProcLink, 7777, 7777), "ok")
	c.rec("proc-fd-chown-self", os.Chown(trackProcLink, 7777, 7777), "ok")

	_ = os.Remove(c.diskDir + "/track_moved")
	rl3, e3 := os.Readlink(trackProcLink)
	c.rec("proc-fd-readlink-unlinked", e3, strings.TrimPrefix(rl3, c.base))

	// Reopen unlinked file for O_RDWR via /proc/self/fd/<opath_fd> (nd_jump_link)!
	if reopened, err := os.OpenFile(trackProcLink, os.O_RDWR, 0); err != nil {
		c.rec("proc-fd-reopen-unlinked", err, "")
	} else {
		var xbuf [32]byte
		xn, xerr := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(trackProcLink), 0, mustCStr("user.m"), &xbuf[0], uintptr(len(xbuf)))
		_, _ = reopened.WriteAt([]byte("NEW!"), 0)
		data, rerr := io.ReadAll(reopened)
		_ = reopened.Close()
		tErr := os.Truncate(trackProcLink, 4)
		fiAfter, sErr := os.Stat(trackProcLink)
		szAfter := int64(-1)
		if sErr == nil {
			szAfter = fiAfter.Size()
		}
		c.rec("proc-fd-reopen-unlinked", rerr, fmt.Sprintf("data=%s x=%s/%v trunc=%v sz=%d",
			string(data), string(xbuf[:max(xn, 0)]), xerr, tErr, szAfter))
	}

	// Unlinked directory readlink (" (deleted)").
	rmDirPath := c.diskDir + "/rmdir_me"
	_ = os.Mkdir(rmDirPath, 0o755)
	rmDirF, _ := os.OpenFile(rmDirPath, testOPath|syscall.O_DIRECTORY, 0)
	_ = os.Remove(rmDirPath)
	rlDirDel, eDirDel := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", rmDirF.Fd()))
	_ = rmDirF.Close()
	c.rec("proc-fd-readlink-rmdir", eDirDel, strings.TrimPrefix(rlDirDel, c.base))

	// Detached mount readlink: live file has NO " (deleted)", unlinked file HAS " (deleted)".
	rlDetLive, eDetLive := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", c.detLiveF.Fd()))
	c.rec("proc-fd-readlink-detached-live", eDetLive, rlDetLive)
	rlDetGone, eDetGone := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", c.detGoneF.Fd()))
	c.rec("proc-fd-readlink-detached-unlinked", eDetGone, rlDetGone)

	// /dev/null and /proc readlink.
	dnF, _ := os.OpenFile("/dev/null", testOPath, 0)
	rlDN, eDN := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dnF.Fd()))
	_ = dnF.Close()
	c.rec("proc-fd-readlink-devnull", eDN, rlDN)

	rlProcStat, eProcStat := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", c.procStatOPathFD))
	wantProcStat := fmt.Sprintf("/proc/%d/stat", os.Getpid())
	c.rec("proc-fd-readlink-proc-stat", eProcStat, fmt.Sprintf("match=%v", rlProcStat == wantProcStat))

	// O_PATH|O_NOFOLLOW symlink FD through /proc/self/fd/<sym_fd>.
	symOPathF, _ := os.OpenFile(c.diskDir+"/sym_dir", testOPath|syscall.O_NOFOLLOW, 0)
	symProcPath := fmt.Sprintf("/proc/self/fd/%d", symOPathF.Fd())
	symJumpFI, symJumpStatErr := os.Stat(symProcPath)
	_, symOpenErr := os.Open(symProcPath)
	_, symSlashErr := os.Open(symProcPath + "/")
	symReopenOPath, symReopenOPathErr := os.OpenFile(symProcPath, testOPath, 0)
	if symReopenOPath != nil {
		_ = symReopenOPath.Close()
	}
	_ = symOPathF.Close()
	c.rec("proc-fd-jump-symlink-opath", symJumpStatErr, fmt.Sprintf("isLnk=%v openEloop=%v slashEnotdir=%v opathOk=%v",
		symJumpFI != nil && symJumpFI.Mode()&os.ModeSymlink != 0,
		errors.Is(symOpenErr, syscall.ELOOP),
		errors.Is(symSlashErr, syscall.ENOTDIR),
		symReopenOPathErr == nil))

	// Directory traversal through /proc/self/fd/<dir_fd>/... + ENOTDIR vs EACCES on 0o000 reg vs dir.
	travBytes, travErr := os.ReadFile(fmt.Sprintf("/proc/self/fd/%d/dir/inner/leaf", c.diskDirFD))
	c.rec("proc-fd-jump-dir-traverse", travErr, string(travBytes))
	c.rec("proc-fd-jump-dir-mkdir", os.Mkdir(fmt.Sprintf("/proc/self/fd/%d/via_proc_fd_dir", c.diskDirFD), 0o755), "ok")

	reg000OPathF, _ := os.OpenFile(c.diskDir+"/reg000", testOPath, 0)
	_, err = os.Stat(fmt.Sprintf("/proc/self/fd/%d/child", reg000OPathF.Fd()))
	_ = reg000OPathF.Close()
	c.rec("proc-fd-jump-reg000-child-enotdir", err, "")

	dir000OPath2, _ := os.OpenFile(c.diskDir+"/dir000", testOPath, 0)
	_, err = os.Stat(fmt.Sprintf("/proc/self/fd/%d/sub/f", dir000OPath2.Fd()))
	_ = dir000OPath2.Close()
	c.rec("proc-fd-jump-dir000-child-eacces", err, "")

	// lgetxattr / lsetxattr on /proc/self/fd and /proc/self/fd/<fd> across O_RDONLY, O_WRONLY, and O_PATH.
	for _, ns := range []string{"user.k", "security.k", "trusted.k"} {
		_, gerr := rawXattrGet(syscall.SYS_GETXATTR, mustCStr("/proc/self/fd"), 0, mustCStr(ns), nil, 0)
		c.rec("proc-fddir-getxattr-"+ns, gerr, "")
		c.rec("proc-fddir-setxattr-"+ns, rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/proc/self/fd"), 0, mustCStr(ns), &vByte, 1, 0), "")
		_, lgerr := rawXattrGet(syscall.SYS_LGETXATTR, mustCStr(fmt.Sprintf("/proc/self/fd/%d", c.regOPathFD)), 0, mustCStr(ns), nil, 0)
		c.rec("proc-fdentry-opath-lgetxattr-"+ns, lgerr, "")
		c.rec("proc-fdentry-opath-lsetxattr-"+ns, rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(fmt.Sprintf("/proc/self/fd/%d", c.regOPathFD)), 0, mustCStr(ns), &vByte, 1, 0), "")
	}
	return true
}

func (c *openatFDDiffCtx) stageRootConfinementAndNewFileNames() {
	rSlash, rErr := os.OpenRoot("/")
	if rErr != nil {
		c.rec("openroot-slash", rErr, "")
	} else {
		_, eSysUpTmp := rSlash.Stat("proc/sys/../../tmp")
		_, eSelfUpTmp := rSlash.Stat("proc/self/../../tmp")
		_, eSysEsc3 := rSlash.Stat("proc/sys/../../..")
		_, eSysEsc4 := rSlash.Stat("proc/sys/../../../..")
		_, eSelfEsc3 := rSlash.Stat("proc/self/../../..")
		_, eMissingUp := rSlash.Stat("proc/nonexistent_dst_entry/../../tmp")
		_, eLeafUp := rSlash.Stat("proc/self/stat/../../../tmp")
		_, eLeafSubUp := rSlash.Stat("proc/self/stat/sub/../../../../tmp")
		var longBuilder strings.Builder
		for range 90 {
			longBuilder.WriteString("proc/sys/../../")
		}
		longBuilder.WriteString("tmp")
		_, eLongRestarts := rSlash.Stat(longBuilder.String())
		c.rec("root-proc-dotdot-matrix", nil, fmt.Sprintf(
			"sysTmp=%v selfTmp=%v esc3=%v esc4=%v selfEsc=%v miss=%v leaf=%v leafSub=%v long=%v",
			eSysUpTmp, eSelfUpTmp,
			eSysEsc3 != nil && !errors.Is(eSysEsc3, syscall.ENOENT),
			eSysEsc4 != nil && !errors.Is(eSysEsc4, syscall.ENOENT),
			eSelfEsc3 != nil && !errors.Is(eSelfEsc3, syscall.ENOENT),
			errors.Is(eMissingUp, syscall.ENOENT),
			errors.Is(eLeafUp, syscall.ENOTDIR),
			errors.Is(eLeafSubUp, syscall.ENOTDIR),
			errors.Is(eLongRestarts, syscall.ENAMETOOLONG)))

		_, eNSStat := rSlash.Stat("proc/self/ns/pid")
		nsLfi, eNSLstat := rSlash.Lstat("proc/self/ns/pid")
		_, eNSLstatSlash := rSlash.Lstat("proc/self/ns/pid/")
		nsRL, eNSRL := rSlash.Readlink("proc/self/ns/pid")
		_, eNSRLSlash := rSlash.Readlink("proc/self/ns/pid/")
		eNSChown := rSlash.Chown("proc/self/ns/pid", -1, -1)
		eNSLchown := rSlash.Lchown("proc/self/ns/pid", -1, -1)
		_, eNSOpenRD := rSlash.OpenFile("proc/self/ns/pid", os.O_RDONLY, 0)
		nsOPF, eNSOpenOP := rSlash.OpenFile("proc/self/ns/pid", testOPath, 0)
		var eStatNSMagicLinkFD error
		if nsOPF != nil {
			_, eStatNSMagicLinkFD = rSlash.Stat(fmt.Sprintf("proc/self/fd/%d", nsOPF.Fd()))
			_ = nsOPF.Close()
		}
		nsUnrootedOPF, eNSUnrootedOP := os.OpenFile("/proc/self/ns/pid", testOPath, 0)
		var eStatNSFsFD error
		if nsUnrootedOPF != nil {
			_, eStatNSFsFD = rSlash.Stat(fmt.Sprintf("proc/self/fd/%d", nsUnrootedOPF.Fd()))
			_ = nsUnrootedOPF.Close()
		}
		_, eNSOpenOPDir := rSlash.OpenFile("proc/self/ns/pid", testOPath|syscall.O_DIRECTORY, 0)
		_, eNSOpenOPSlash := rSlash.OpenFile("proc/self/ns/pid/", testOPath, 0)
		nsSubRoot, eNSOpenRoot := rSlash.OpenRoot("proc/self/ns/pid")
		if nsSubRoot != nil {
			_ = nsSubRoot.Close()
		}
		_, eStatVFSFD := rSlash.Stat(fmt.Sprintf("proc/self/fd/%d", c.regOPathFD))
		c.rec("root-proc-ns-pid-matrix", nil, fmt.Sprintf(
			"stat=%v lstat=%v/%v lstatSl=%v rl=%v/%v rlSl=%v chown=%v lchown=%v rd=%v op=%v uop=%v opDir=%v opSl=%v or=%v nsLnkEsc=%v nsFsEnoent=%v vfsFDEsc=%v",
			errors.Is(eNSStat, syscall.ENOENT),
			eNSLstat, nsLfi != nil && nsLfi.Mode()&os.ModeSymlink != 0,
			errors.Is(eNSLstatSlash, syscall.ENOENT),
			eNSRL, strings.HasPrefix(nsRL, "pid:["),
			errors.Is(eNSRLSlash, syscall.ENOENT),
			errors.Is(eNSChown, syscall.ENOENT),
			eNSLchown,
			errors.Is(eNSOpenRD, syscall.ENOENT),
			eNSOpenOP,
			eNSUnrootedOP,
			errors.Is(eNSOpenOPDir, syscall.ENOENT),
			errors.Is(eNSOpenOPSlash, syscall.ENOENT),
			errors.Is(eNSOpenRoot, syscall.ENOENT),
			eStatNSMagicLinkFD != nil && !errors.Is(eStatNSMagicLinkFD, syscall.ENOENT),
			errors.Is(eStatNSFsFD, syscall.ENOENT),
			eStatVFSFD != nil && !errors.Is(eStatVFSFD, syscall.ENOENT)))
		_ = rSlash.Close()
	}

	// openat2(RESOLVE_BENEATH) descending into child /proc and stepping ".." back to dirfd.
	slashDirF, eSlashDir := os.OpenFile("/", testOPath|syscall.O_DIRECTORY, 0)
	localProcRootF, eProcRoot := os.OpenFile("/proc", testOPath|syscall.O_DIRECTORY, 0)
	if eSlashDir == nil && eProcRoot == nil {
		b1FD, eB1 := rawOpenat2Call(int(slashDirF.Fd()), "proc/..", testOpenHow{Flags: testOPath, Resolve: testResolveBeneath})
		if eB1 == nil {
			_ = syscall.Close(b1FD)
		}
		b2FD, eB2 := rawOpenat2Call(int(slashDirF.Fd()), "proc/../tmp", testOpenHow{Flags: testOPath, Resolve: testResolveBeneath})
		if eB2 == nil {
			_ = syscall.Close(b2FD)
		}
		_, eB3 := rawOpenat2Call(int(slashDirF.Fd()), "proc/../..", testOpenHow{Flags: testOPath, Resolve: testResolveBeneath})
		_, eB4 := rawOpenat2Call(int(localProcRootF.Fd()), "..", testOpenHow{Flags: testOPath, Resolve: testResolveBeneath})
		c.rec("openat2-beneath-child-proc-dotdot", nil, fmt.Sprintf("b1=%v b2=%v b3=%v b4=%v",
			eB1, eB2, errors.Is(eB3, syscall.EXDEV), errors.Is(eB4, syscall.EXDEV)))
	}
	if slashDirF != nil {
		_ = slashDirF.Close()
	}
	if localProcRootF != nil {
		_ = localProcRootF.Close()
	}

	// O_CREAT on trailing-slash "/proc/self/fd/<live_fd>/" across regular, directory, and /proc FDs,
	// plus EFAULT on SYS_FSTATFS(procFD, nil).
	_, eLiveRegCreat := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d/", c.regOPathFD)), syscall.O_CREAT|syscall.O_RDWR, 0o600)
	_, eLiveDirCreat := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d/", c.diskDirFD)), syscall.O_CREAT|syscall.O_RDWR, 0o600)
	_, eLiveProcCreat := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d/", c.procStatOPathFD)), syscall.O_CREAT|syscall.O_RDWR, 0o600)
	_, _, eProcFstatfsNull := syscall.Syscall(syscall.SYS_FSTATFS, uintptr(c.procStatOPathFD), 0, 0)
	c.rec("proc-fd-live-slash-creat-eisdir", nil, fmt.Sprintf("reg=%v dir=%v proc=%v fstatfsEfault=%v",
		errors.Is(eLiveRegCreat, syscall.EISDIR),
		errors.Is(eLiveDirCreat, syscall.EISDIR),
		errors.Is(eLiveProcCreat, syscall.EISDIR),
		eProcFstatfsNull == syscall.EFAULT))

	// os.NewFile per-handle name propagation across Stat().Name(), ReadDir().Info(), and Readdir() PathError.Path.
	prevWD, _ := os.Getwd()
	_ = os.Chdir("/")
	relSubFD, eRelSub := rawOpenatCall(c.diskDirFD, mustCStr("dir"), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	var subStatName string
	var subInfoErr error
	if eRelSub == nil {
		subF := os.NewFile(uintptr(relSubFD), c.diskDir+"/dir")
		if fi, e := subF.Stat(); e == nil {
			subStatName = fi.Name()
		}
		if ents, e := subF.ReadDir(-1); e == nil && len(ents) > 0 {
			_, subInfoErr = ents[0].Info()
		}
		_ = subF.Close()
	}
	noExecDir := c.diskDir + "/noexec_newfile"
	_ = os.Mkdir(noExecDir, 0o755)
	_ = os.WriteFile(noExecDir+"/a", []byte("x"), 0o644)
	_ = os.Chmod(noExecDir, 0o400)
	relNoExecFD, eRelNoExec := rawOpenatCall(c.diskDirFD, mustCStr("noexec_newfile"), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	var noExecPathOK bool
	if eRelNoExec == nil {
		neF := os.NewFile(uintptr(relNoExecFD), noExecDir)
		_, rerr := neF.Readdir(-1)
		var pe *os.PathError
		if errors.As(rerr, &pe) && pe.Path == noExecDir+"/a" && errors.Is(pe.Err, syscall.EACCES) {
			noExecPathOK = true
		}
		_ = neF.Close()
	}
	_ = os.Chmod(noExecDir, 0o755)

	procRootRD, eProcRD := rawOpenatCall(testATFdCwd, mustCStr("/proc"), testOPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	var procSubStatName string
	var procSubInfoErr error
	if eProcRD == nil {
		relFDFD, eRelFD := rawOpenatCall(procRootRD, mustCStr("self/fd"), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		if eRelFD == nil {
			pfdF := os.NewFile(uintptr(relFDFD), "/proc/self/fd")
			if fi, e := pfdF.Stat(); e == nil {
				procSubStatName = fi.Name()
			}
			if ents, e := pfdF.ReadDir(-1); e == nil && len(ents) > 0 {
				_, procSubInfoErr = ents[0].Info()
			}
			_ = pfdF.Close()
		}
		_ = syscall.Close(procRootRD)
	}

	emptyFD, eEmpty := rawOpenatCall(c.diskDirFD, mustCStr("dir"), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	var emptyStatName string
	if eEmpty == nil {
		ef := os.NewFile(uintptr(emptyFD), "")
		if fi, e := ef.Stat(); e == nil {
			emptyStatName = fi.Name()
		}
		_ = ef.Close()
	}
	_ = os.Chdir(prevWD)

	_, eNulOpen := os.OpenFile("a\x00b", os.O_RDONLY, 0)
	c.rec("newfile-handle-name-and-nul-open", nil, fmt.Sprintf(
		"sub=%s/%v nePath=%v proc=%s/%v empty=%s nul=%v",
		subStatName, subInfoErr, noExecPathOK, procSubStatName, procSubInfoErr, emptyStatName,
		errors.Is(eNulOpen, syscall.EINVAL)))
}

func (c *openatFDDiffCtx) stageProcEdgesAndHandles() {
	_, eDotStat := os.Stat("/proc/self/stat/.")
	_, eDotMounts := os.Lstat("/proc/mounts/.")
	_, eDotBoot := os.Open("/proc/sys/kernel/random/boot_id/.")
	_, eDotNSPid := os.Stat("/proc/self/ns/pid/.")
	rDot, _ := os.OpenRoot("/")
	var eRootDotStat, eRootOpenRootLeaf error
	if rDot != nil {
		_, eRootDotStat = rDot.Stat("proc/self/stat/.")
		_, eRootOpenRootLeaf = rDot.OpenRoot("proc/self/stat")
		_ = rDot.Close()
	}
	c.rec("proc-leaf-dot-and-openroot-leaf", nil, fmt.Sprintf(
		"stat=%v mnts=%v boot=%v ns=%v rstat=%v ror=%v",
		errors.Is(eDotStat, syscall.ENOTDIR),
		errors.Is(eDotMounts, syscall.ENOTDIR),
		errors.Is(eDotBoot, syscall.ENOTDIR),
		errors.Is(eDotNSPid, syscall.ENOTDIR),
		errors.Is(eRootDotStat, syscall.ENOTDIR),
		eRootOpenRootLeaf != nil && !errors.Is(eRootOpenRootLeaf, syscall.ENOENT)))

	_, eBootSlash := os.Stat("/proc/sys/kernel/random/boot_id/")
	_, eMountsSlash := os.Lstat("/proc/mounts/")
	_, eStatOPDir := os.OpenFile("/proc/self/stat", testOPath|syscall.O_DIRECTORY, 0)
	_, eProcExcl := rawOpenatCall(testATFdCwd, mustCStr("/proc"), syscall.O_CREAT|syscall.O_EXCL|syscall.O_RDONLY, 0o600)
	_, eProcWr := rawOpenatCall(testATFdCwd, mustCStr("/proc"), syscall.O_WRONLY, 0)
	_, eFDDirRW := os.OpenFile("/proc/self/fd", os.O_RDWR, 0)
	_, eFDDirDirect := os.OpenFile("/proc/self/fd", os.O_RDONLY|syscall.O_DIRECT, 0)
	fdH, eFDH := os.Open("/proc/self/fd")
	var eFDRd, eFDRdAt, eFDWrNeg, eFDWr0, eFDSeekOvf error
	var fdPage2OK bool
	if eFDH == nil {
		var one [1]byte
		_, eFDRd = fdH.Read(one[:])
		_, eFDRdAt = fdH.ReadAt(one[:], 0)
		_, eFDWrNeg = fdH.WriteAt(one[:], -1)
		_, eFDWr0 = fdH.WriteAt(one[:], 0)
		n1, er1 := fdH.Readdirnames(1)
		n2, er2 := fdH.Readdirnames(1)
		fdPage2OK = er1 == nil && er2 == nil && len(n1) == 1 && len(n2) == 1 && n1[0] != n2[0]
		_, _ = fdH.Seek(10, io.SeekStart)
		_, eFDSeekOvf = fdH.Seek(1<<63-1, io.SeekCurrent)
		_ = fdH.Close()
	}
	bootH, eBootH := os.Open("/proc/sys/kernel/random/boot_id")
	var eBootRdNeg, eBootRdEOF, eBootWr0, eBootTrNeg error
	if eBootH == nil {
		var one [1]byte
		_, eBootRdNeg = bootH.ReadAt(one[:], -1)
		_, eBootRdEOF = bootH.ReadAt(one[:], 1000)
		_, eBootWr0 = bootH.WriteAt(one[:], 0)
		eBootTrNeg = bootH.Truncate(-1)
		_ = bootH.Close()
	}
	statOPH, eStatOPH := os.OpenFile("/proc/self/stat", testOPath, 0)
	var eStatOPWr, eStatOPSync, eStatOPTr0 error
	if eStatOPH == nil {
		var one [1]byte
		_, eStatOPWr = statOPH.Write(one[:])
		eStatOPSync = statOPH.Sync()
		eStatOPTr0 = statOPH.Truncate(0)
		_ = statOPH.Close()
	}
	c.rec("proc-open-and-handle-edge-matrix", nil, fmt.Sprintf(
		"bs=%v ms=%v sopd=%v excl=%v pwr=%v fdrw=%v fddir=%v fdr=%v/%v fdw=%v/%v pg2=%v ovf=%v br=%v/%v bw=%v btr=%v op=%v/%v/%v",
		errors.Is(eBootSlash, syscall.ENOTDIR),
		errors.Is(eMountsSlash, syscall.ENOTDIR),
		errors.Is(eStatOPDir, syscall.ENOTDIR),
		errors.Is(eProcExcl, syscall.EEXIST),
		errors.Is(eProcWr, syscall.EISDIR),
		errors.Is(eFDDirRW, syscall.EISDIR),
		errors.Is(eFDDirDirect, syscall.EINVAL),
		errors.Is(eFDRd, syscall.EISDIR),
		errors.Is(eFDRdAt, syscall.EISDIR),
		errors.Is(eFDWrNeg, syscall.EINVAL),
		errors.Is(eFDWr0, syscall.EBADF),
		fdPage2OK,
		errors.Is(eFDSeekOvf, syscall.EINVAL),
		errors.Is(eBootRdNeg, syscall.EINVAL),
		errors.Is(eBootRdEOF, io.EOF),
		errors.Is(eBootWr0, syscall.EBADF),
		errors.Is(eBootTrNeg, syscall.EINVAL),
		errors.Is(eStatOPWr, syscall.EBADF),
		errors.Is(eStatOPSync, syscall.EBADF),
		errors.Is(eStatOPTr0, syscall.EBADF)))
}

func (c *openatFDDiffCtx) stageProcDeadTaskLifecycle() {
	vByte := byte('x')
	var deadPID int
	var deadTaskOP, deadFDOP, deadFDRD, deadNSOP, deadStatOP, deadStatRD, deadMountsOP, deadMountsRD, deadMIOP int
	openDeadHandles := func(pid int) {
		deadPID = pid
		pBase := "/proc/" + strconv.Itoa(pid)
		deadTaskOP, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase), testOPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		deadFDOP, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/fd"), testOPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		deadFDRD, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/fd"), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		deadNSOP, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/ns"), testOPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
		deadStatOP, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/stat"), testOPath|syscall.O_CLOEXEC, 0)
		deadStatRD, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/stat"), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		deadMountsOP, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/mounts"), testOPath|syscall.O_CLOEXEC, 0)
		deadMountsRD, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/mounts"), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
		deadMIOP, _ = rawOpenatCall(testATFdCwd, mustCStr(pBase+"/mountinfo"), testOPath|syscall.O_CLOEXEC, 0)
	}
	if c.isSim {
		pidCh := make(chan int, 1)
		hold := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			simulation.Process("short_lived_proc", func() {
				pidCh <- os.Getpid()
				<-hold
			})
		}()
		openDeadHandles(<-pidCh)
		close(hold)
		<-done
	} else {
		cmd := exec.Command("/bin/sleep", "30")
		if err := cmd.Start(); err != nil {
			panic(err)
		}
		openDeadHandles(cmd.Process.Pid)
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	}
	var dstSt syscall.Stat_t
	eFT := syscall.Fstat(deadTaskOP, &dstSt)
	eFFO := syscall.Fstat(deadFDOP, &dstSt)
	eFFR := syscall.Fstat(deadFDRD, &dstSt)
	eFN := syscall.Fstat(deadNSOP, &dstSt)
	eFS := syscall.Fstat(deadStatOP, &dstSt)
	_, eStJumpFD := os.Stat(fmt.Sprintf("/proc/self/fd/%d", deadFDOP))
	_, eStJumpTask := os.Stat(fmt.Sprintf("/proc/self/fd/%d", deadTaskOP))

	tryDeadOpenat := func(dfd int, rel string) error {
		fd, e := rawOpenatCall(dfd, mustCStr(rel), testOPath|syscall.O_CLOEXEC, 0)
		if e == nil {
			_ = syscall.Close(fd)
		}
		return e
	}
	eTDot := tryDeadOpenat(deadTaskOP, ".")
	eTUp := tryDeadOpenat(deadTaskOP, "..")
	eTStat := tryDeadOpenat(deadTaskOP, "stat")
	eFDDot := tryDeadOpenat(deadFDOP, ".")
	eFDUp := tryDeadOpenat(deadFDOP, "..")
	eFDUp2 := tryDeadOpenat(deadFDOP, "../..")
	eFDUpStat := tryDeadOpenat(deadFDOP, "../stat")
	eFD0 := tryDeadOpenat(deadFDOP, "0")
	_, eFDBeneathUp := rawOpenat2Call(deadFDOP, "..", testOpenHow{Flags: uint64(testOPath | syscall.O_CLOEXEC), Resolve: testResolveBeneath})
	fdInRootUp, eFDInRootUp := rawOpenat2Call(deadFDOP, "..", testOpenHow{Flags: uint64(testOPath | syscall.O_CLOEXEC), Resolve: testResolveInRoot})
	if eFDInRootUp == nil {
		_ = syscall.Close(fdInRootUp)
	}
	eNSDot := tryDeadOpenat(deadNSOP, ".")
	eNSUp := tryDeadOpenat(deadNSOP, "..")
	eNSUp2 := tryDeadOpenat(deadNSOP, "../..")
	eNSPid := tryDeadOpenat(deadNSOP, "pid")

	reStatFD, eReStatOpen := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d", deadStatOP)), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	var rbuf [64]byte
	var eReStatRd, ePreStatRd, ePreStatPrd error
	if eReStatOpen == nil {
		_, eReStatRd = syscall.Read(reStatFD, rbuf[:])
		_ = syscall.Close(reStatFD)
	}
	_, ePreStatRd = syscall.Read(deadStatRD, rbuf[:])
	_, ePreStatPrd = syscall.Pread(deadStatRD, rbuf[:], 0)
	_, eReMntOpen := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d", deadMountsOP)), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	_, eReMIOpen := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d", deadMIOP)), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	nPreMnt, ePreMntRd := syscall.Read(deadMountsRD, rbuf[:])

	wantDeadTaskRL := fmt.Sprintf("/proc/%d (deleted)", deadPID)
	deadTaskJump := fmt.Sprintf("/proc/self/fd/%d", deadTaskOP)
	rlDeadTask, eRLDeadTask := os.Readlink(deadTaskJump)
	rlDeadFD, eRLDeadFD := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", deadFDOP))
	rlDeadNS, eRLDeadNS := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", deadNSOP))
	rlDeadStat, eRLDeadStat := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", deadStatOP))
	reTaskFD, eReTask := rawOpenatCall(testATFdCwd, mustCStr(deadTaskJump), testOPath|syscall.O_CLOEXEC, 0)
	var rlReTask string
	if eReTask == nil {
		rlReTask, _ = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", reTaskFD))
		_ = syscall.Close(reTaskFD)
	}
	upFromDeadFD, eUpDead := rawOpenatCall(deadFDOP, mustCStr(".."), testOPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	var rlUpDead string
	if eUpDead == nil {
		rlUpDead, _ = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", upFromDeadFD))
		_ = syscall.Close(upFromDeadFD)
	}
	var rlRootDeadTask string
	if rDead, rErr := os.OpenRoot("/"); rErr == nil {
		rlRootDeadTask, _ = rDead.Readlink(fmt.Sprintf("proc/self/fd/%d", deadTaskOP))
		_ = rDead.Close()
	}
	deadRLMatch := eRLDeadTask == nil && rlDeadTask == wantDeadTaskRL &&
		rlReTask == wantDeadTaskRL && rlUpDead == wantDeadTaskRL && rlRootDeadTask == wantDeadTaskRL &&
		eRLDeadFD == nil && rlDeadFD == fmt.Sprintf("/proc/%d/fd", deadPID) &&
		eRLDeadNS == nil && rlDeadNS == fmt.Sprintf("/proc/%d/ns", deadPID) &&
		eRLDeadStat == nil && rlDeadStat == fmt.Sprintf("/proc/%d/stat", deadPID)

	// proc_pid_permission (ESRCH) and S_IMMUTABLE (EPERM) on dead dstProcEntryTaskDir:
	// non-O_PATH open/openat2, (*os.File).Chdir, getxattr/setxattr/listxattr, and Chown.
	_, eDeadTaskOpenRD := rawOpenatCall(testATFdCwd, mustCStr(deadTaskJump), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	_, eDeadTaskOpenDir := rawOpenatCall(testATFdCwd, mustCStr(deadTaskJump), syscall.O_RDONLY|syscall.O_DIRECT|syscall.O_CLOEXEC, 0)
	_, eDeadTaskOpenNOA := rawOpenatCall(testATFdCwd, mustCStr(deadTaskJump), syscall.O_RDONLY|syscall.O_NOATIME|syscall.O_CLOEXEC, 0)
	_, eDeadTaskOpenWR := rawOpenatCall(testATFdCwd, mustCStr(deadTaskJump), syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
	_, eDeadTaskOpenExcl := rawOpenatCall(testATFdCwd, mustCStr(deadTaskJump), syscall.O_CREAT|syscall.O_EXCL|syscall.O_RDONLY|syscall.O_CLOEXEC, 0o600)
	_, eDeadFDUpOpenRD := rawOpenatCall(deadFDOP, mustCStr(".."), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	_, eDeadTaskInRootRD := rawOpenat2Call(deadTaskOP, "/", testOpenHow{Flags: syscall.O_RDONLY | syscall.O_CLOEXEC, Resolve: testResolveInRoot})
	inRootOP, eDeadTaskInRootOP := rawOpenat2Call(deadTaskOP, "/", testOpenHow{Flags: uint64(testOPath | syscall.O_CLOEXEC), Resolve: testResolveInRoot})
	if eDeadTaskInRootOP == nil {
		_ = syscall.Close(inRootOP)
	}
	deadTaskFile := os.NewFile(uintptr(deadTaskOP), "dead-task-op")
	eDeadTaskChdir := deadTaskFile.Chdir()
	_, eDeadGxUser := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(deadTaskJump), 0, mustCStr("user.k"), nil, 0)
	_, eDeadGxUserDot := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(deadTaskJump), 0, mustCStr("user."), nil, 0)
	_, eDeadGxOther := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(deadTaskJump), 0, mustCStr("foo.k"), nil, 0)
	_, eDeadGxSec := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(deadTaskJump), 0, mustCStr("security.k"), nil, 0)
	_, eDeadGxTrust := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(deadTaskJump), 0, mustCStr("trusted.k"), nil, 0)
	eDeadSxUser := rawXattrSet(syscall.SYS_SETXATTR, mustCStr(deadTaskJump), 0, mustCStr("user.k"), &vByte, 1, 0)
	_, eDeadLx := rawXattrList(syscall.SYS_LISTXATTR, mustCStr(deadTaskJump), 0, nil, 0)
	eDeadChownSelf := os.Chown(deadTaskJump, 7777, 7777)
	eDeadChownNoop := os.Chown(deadTaskJump, -1, -1)
	eLiveSelfChown := os.Chown("/proc/self", 7777, 7777)
	eLiveSelfChownNoop := os.Chown("/proc/self", -1, -1)
	_, eDeadFDCreatSl := rawOpenatCall(deadFDOP, mustCStr("999999/"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	_, eDeadFDCreatSub := rawOpenatCall(deadFDOP, mustCStr("sub/999999/"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	_, eDeadNSCreatSl := rawOpenatCall(deadNSOP, mustCStr("pid/"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	_, eDeadNSCreatSub := rawOpenatCall(deadNSOP, mustCStr("sub/pid/"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	_, eDeadTaskCreatSl := rawOpenatCall(deadTaskOP, mustCStr("new/"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	_, eDeadJumpFDCreatSl := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d/999999/", deadFDOP), os.O_CREATE|os.O_RDWR, 0o600)
	deadPermMatch := errors.Is(eDeadTaskOpenRD, syscall.ESRCH) &&
		errors.Is(eDeadTaskOpenDir, syscall.ESRCH) &&
		errors.Is(eDeadTaskOpenNOA, syscall.ESRCH) &&
		errors.Is(eDeadTaskOpenWR, syscall.EISDIR) &&
		errors.Is(eDeadTaskOpenExcl, syscall.EEXIST) &&
		errors.Is(eDeadFDUpOpenRD, syscall.ESRCH) &&
		errors.Is(eDeadTaskInRootRD, syscall.ESRCH) &&
		eDeadTaskInRootOP == nil &&
		errors.Is(eDeadTaskChdir, syscall.ESRCH) &&
		errors.Is(eDeadGxUser, syscall.ESRCH) &&
		errors.Is(eDeadGxUserDot, syscall.ESRCH) &&
		errors.Is(eDeadGxOther, syscall.ESRCH) &&
		errors.Is(eDeadGxSec, syscall.EOPNOTSUPP) &&
		errors.Is(eDeadGxTrust, syscall.ENODATA) &&
		errors.Is(eDeadSxUser, syscall.EPERM) &&
		eDeadLx == nil &&
		errors.Is(eDeadChownSelf, syscall.EPERM) &&
		eDeadChownNoop == nil &&
		errors.Is(eLiveSelfChown, syscall.EPERM) &&
		eLiveSelfChownNoop == nil &&
		errors.Is(eDeadFDCreatSl, syscall.EISDIR) &&
		errors.Is(eDeadFDCreatSub, syscall.ENOENT) &&
		errors.Is(eDeadNSCreatSl, syscall.EISDIR) &&
		errors.Is(eDeadNSCreatSub, syscall.ENOENT) &&
		errors.Is(eDeadTaskCreatSl, syscall.ESRCH) &&
		errors.Is(eDeadJumpFDCreatSl, syscall.EISDIR)

	_ = deadTaskFile.Close()
	for _, dfd := range []int{deadFDOP, deadFDRD, deadNSOP, deadStatOP, deadStatRD, deadMountsOP, deadMountsRD, deadMIOP} {
		_ = syscall.Close(dfd)
	}
	c.rec("proc-dead-task-lifecycle-matrix", nil, fmt.Sprintf(
		"fstat=%v/%v/%v/%v/%v jst=%v/%v t=%v/%v/%v fd=%v/%v/%v/%v/%v/%v/%v ns=%v/%v/%v/%v st=%v/%v/%v/%v mnt=%v/%v/%v rl=%v perm=%v",
		eFT, errors.Is(eFFO, syscall.ENOENT), errors.Is(eFFR, syscall.ENOENT), eFN, eFS,
		errors.Is(eStJumpFD, syscall.ENOENT), eStJumpTask,
		errors.Is(eTDot, syscall.ESRCH), errors.Is(eTUp, syscall.ESRCH), errors.Is(eTStat, syscall.ESRCH),
		eFDDot, eFDUp, errors.Is(eFDUp2, syscall.ESRCH), errors.Is(eFDUpStat, syscall.ESRCH), errors.Is(eFD0, syscall.ENOENT),
		errors.Is(eFDBeneathUp, syscall.EXDEV), eFDInRootUp,
		eNSDot, eNSUp, errors.Is(eNSUp2, syscall.ESRCH), errors.Is(eNSPid, syscall.ENOENT),
		eReStatOpen, errors.Is(eReStatRd, syscall.ESRCH), errors.Is(ePreStatRd, syscall.ESRCH), errors.Is(ePreStatPrd, syscall.ESRCH),
		errors.Is(eReMntOpen, syscall.EINVAL), errors.Is(eReMIOpen, syscall.EINVAL), nPreMnt > 0 && ePreMntRd == nil,
		deadRLMatch, deadPermMatch))
}

func (c *openatFDDiffCtx) stageProcEloopNoXdevAndZeroLenIO() {
	// 40-symlink chains into /proc/<numeric_pid>/fd/<vfd> and /proc/<numeric_pid>/ns/pid -> ELOOP,
	// /proc/self/fd/<proc_leaf>/sub -> ENOTDIR, RESOLVE_NO_XDEV into /proc and ".." out of unlinked submount dir -> EXDEV,
	// and 0-len Read/Pread/Write.
	numProcMagic := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), c.regOPathFD)
	_ = os.Symlink(numProcMagic, c.diskDir+"/chain_0")
	numNsMagic := fmt.Sprintf("/proc/%d/ns/pid", os.Getpid())
	_ = os.Symlink(numNsMagic, c.diskDir+"/nschain_0")
	for k := 1; k <= 40; k++ {
		_ = os.Symlink(fmt.Sprintf("chain_%d", k-1), fmt.Sprintf("%s/chain_%d", c.diskDir, k))
		_ = os.Symlink(fmt.Sprintf("nschain_%d", k-1), fmt.Sprintf("%s/nschain_%d", c.diskDir, k))
	}
	_, eChain38 := os.Stat(c.diskDir + "/chain_38")
	_, eChain39 := os.Stat(c.diskDir + "/chain_39")
	_, eNsChain38 := os.Stat(c.diskDir + "/nschain_38")
	_, eNsChain39 := os.Stat(c.diskDir + "/nschain_39")
	nsC38F, eNsOpen38 := os.OpenFile(c.diskDir+"/nschain_38", testOPath, 0)
	if nsC38F != nil {
		_ = nsC38F.Close()
	}
	_, eNsOpen39 := os.OpenFile(c.diskDir+"/nschain_39", testOPath, 0)
	_, eJumpProcLeafSub := os.Stat(fmt.Sprintf("/proc/self/fd/%d/sub", c.procStatOPathFD))
	_, eJumpProcLeafSl := os.Stat(fmt.Sprintf("/proc/self/fd/%d/", c.procStatOPathFD))

	slashFD2, _ := os.OpenFile("/", testOPath|syscall.O_DIRECTORY, 0)
	_, eNoXdevProc := rawOpenat2Call(int(slashFD2.Fd()), "proc/self/stat", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveNoXdev})
	_ = slashFD2.Close()

	_ = os.Mkdir(c.subMnt+"/unlinked_d", 0o755)
	unlDF, _ := os.OpenFile(c.subMnt+"/unlinked_d", testOPath|syscall.O_DIRECTORY, 0)
	_ = os.Remove(c.subMnt + "/unlinked_d")
	_, eNoXdevUnlUp := rawOpenat2Call(int(unlDF.Fd()), "../..", testOpenHow{Flags: testOPath, Resolve: testResolveNoXdev})
	_ = unlDF.Close()

	dirZeroF, _ := os.Open(c.diskDir + "/dir")
	_, eZeroDirRd := syscall.Read(int(dirZeroF.Fd()), nil)
	_, eZeroDirPrd := syscall.Pread(int(dirZeroF.Fd()), nil, 0)
	_ = dirZeroF.Close()
	dnZeroF, _ := os.OpenFile("/dev/null", os.O_RDWR, 0)
	_, eZeroDNRd := syscall.Read(int(dnZeroF.Fd()), nil)
	_, eZeroDNWr := syscall.Write(int(dnZeroF.Fd()), nil)
	_ = dnZeroF.Close()

	c.rec("proc-eloop-noxdev-and-zerolen-io", nil, fmt.Sprintf(
		"c38=%v c39=%v nsc38=%v/%v nsc39=%v/%v jsub=%v jsl=%v xproc=%v xunl=%v zdr=%v/%v zdn=%v/%v",
		eChain38 == nil, errors.Is(eChain39, syscall.ELOOP),
		eNsChain38 == nil, eNsOpen38 == nil, errors.Is(eNsChain39, syscall.ELOOP), errors.Is(eNsOpen39, syscall.ELOOP),
		errors.Is(eJumpProcLeafSub, syscall.ENOTDIR), errors.Is(eJumpProcLeafSl, syscall.ENOTDIR),
		errors.Is(eNoXdevProc, syscall.EXDEV), errors.Is(eNoXdevUnlUp, syscall.EXDEV),
		errors.Is(eZeroDirRd, syscall.EISDIR), errors.Is(eZeroDirPrd, syscall.EISDIR),
		eZeroDNRd, eZeroDNWr))
}

func TestDSTOpenatAndProcFDHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DST_OPENAT_FD_HELPER") != "1" {
		return
	}
	runtime.LockOSThread()
	syscall.Umask(0)
	base, err := os.MkdirTemp("", "dst-openat-fd-host")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdirtemp: %v\n", err)
		os.Exit(2)
	}
	if err := rawMountCall(mustCStr("tmpfs"), mustCStr(base), mustCStr("tmpfs"), 0, mustCStr("size=16m,mode=0755")); err != nil {
		fmt.Fprintf(os.Stderr, "scratch tmpfs: %v\n", err)
		os.Exit(2)
	}
	rows := runOpenatFDDifferentialScenario(base, false)
	enc, err := json.Marshal(rows)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal: %v\n", err)
		os.Exit(2)
	}
	os.Stdout.Write(enc)
	os.Exit(0)
}

func TestDSTOpenatVirtualFDAndProcFDConformsToLinux(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestDSTOpenatAndProcFDHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_DST_OPENAT_FD_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
		AmbientCaps:                []uintptr{testCapSysAdmin},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EACCES) ||
			bytes.Contains(out, []byte("operation not permitted")) || bytes.Contains(out, []byte("permission denied")) {
			t.Skipf("unprivileged CLONE_NEWUSER|CLONE_NEWNS unavailable on host: %v (%s)", err, bytes.TrimSpace(out))
		}
		t.Fatalf("host helper failed: %v\n%s", err, out)
	}
	var hostRows []mountRow
	if err := json.Unmarshal(out, &hostRows); err != nil {
		t.Fatalf("unmarshal host rows: %v\nraw: %s", err, out)
	}

	var simRows []mountRow
	simulation.Run(1, func() {
		base := "/tmp/openat-fd-sim"
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatalf("sim mkdir: %v", err)
		}
		simRows = runOpenatFDDifferentialScenario(base, true)
	})

	if len(hostRows) != len(simRows) {
		t.Fatalf("row count mismatch: host=%d sim=%d", len(hostRows), len(simRows))
	}
	wantSuffixErrno := map[string]syscall.Errno{
		"-exdev":   syscall.EXDEV,
		"-eloop":   syscall.ELOOP,
		"-einval":  syscall.EINVAL,
		"-eagain":  syscall.EAGAIN,
		"-enoent":  syscall.ENOENT,
		"-eacces":  syscall.EACCES,
		"-eperm":   syscall.EPERM,
		"-ebadf":   syscall.EBADF,
		"-eisdir":  syscall.EISDIR,
		"-enotdir": syscall.ENOTDIR,
		"-erofs":   syscall.EROFS,
		"-e2big":   syscall.E2BIG,
		"-efault":  syscall.EFAULT,
	}
	wantExactTagInner := map[string]string{
		"openat-robind-m600-acc3":       "",
		"openat-robind-m600-acc3-trunc": fmt.Sprintf("errno:%d", int(syscall.EROFS)),
		"openat-robind-m400-wronly":     fmt.Sprintf("errno:%d", int(syscall.EACCES)),
		"openat-robind-m400-acc3":       fmt.Sprintf("errno:%d", int(syscall.EACCES)),
		"openat-robind-m400-acc3-trunc": fmt.Sprintf("errno:%d", int(syscall.EROFS)),
		"openat-rosb-m600-acc3":         fmt.Sprintf("errno:%d", int(syscall.EROFS)),
		"openat-rosb-m400-acc3":         fmt.Sprintf("errno:%d", int(syscall.EROFS)),
		"openat-rosb-m000-acc3":         fmt.Sprintf("errno:%d", int(syscall.EROFS)),
		"openat-rosb-m000-rdonly":       fmt.Sprintf("errno:%d", int(syscall.EACCES)),
		"openat-acc3-flock-sh-ebadf":    fmt.Sprintf("errno:%d", int(syscall.EBADF)),
		"openat-acc3-flock-ex-ebadf":    fmt.Sprintf("errno:%d", int(syscall.EBADF)),
		"openat-acc3-flock-un-ok":       "",
	}
	seenExact := 0
	for i := range hostRows {
		if hostRows[i] != simRows[i] {
			t.Fatalf("row %d (%s) mismatch:\n  host: %+v\n  sim:  %+v", i, hostRows[i].Tag, hostRows[i], simRows[i])
		}
		if wantInner, ok := wantExactTagInner[hostRows[i].Tag]; ok {
			seenExact++
			if wantInner == "" {
				if hostRows[i].Wrap != "nil" {
					t.Fatalf("row %d (%s) expected nil err, got: %+v", i, hostRows[i].Tag, hostRows[i])
				}
			} else if hostRows[i].Inner != wantInner {
				t.Fatalf("row %d (%s) inner = %q, want %q: %+v", i, hostRows[i].Tag, hostRows[i].Inner, wantInner, hostRows[i])
			}
		}
		if strings.HasPrefix(hostRows[i].Tag, "openat2-") {
			if strings.HasSuffix(hostRows[i].Tag, "-ok") && hostRows[i].Wrap != "nil" {
				t.Fatalf("row %d (%s) tagged -ok but failed: %+v", i, hostRows[i].Tag, hostRows[i])
			}
			for suf, errno := range wantSuffixErrno {
				if strings.HasSuffix(hostRows[i].Tag, suf) {
					wantInner := fmt.Sprintf("errno:%d", int(errno))
					if hostRows[i].Inner != wantInner {
						t.Fatalf("row %d (%s) tagged %s (want %s) but got: %+v", i, hostRows[i].Tag, suf, wantInner, hostRows[i])
					}
				}
			}
		}
	}
	if seenExact != len(wantExactTagInner) {
		t.Fatalf("anchored acc_mode==3 / Flock rows seen = %d, want %d", seenExact, len(wantExactTagInner))
	}
}
