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
	"internal/race"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/simulation"
	"testing/synctest"
	"time"
	"unsafe"
)

const (
	testOPath        = 0x200000
	testXattrCreate  = 0x1
	testXattrReplace = 0x2
	testATFdCwd      = -0x64
)

type capHeader struct {
	version uint32
	pid     int32
}

type capData struct {
	effective   uint32
	permitted   uint32
	inheritable uint32
}

func dropAllProcessCaps() error {
	// Linux capset(2) updates only the calling OS thread's credentials; lock
	// the helper goroutine to this OS thread for the remainder of the helper
	// subprocess so Go M-scheduling cannot migrate subsequent syscalls onto a
	// sibling thread that still holds inherited ambient CAP_SYS_ADMIN.
	runtime.LockOSThread()
	hdr := capHeader{version: 0x20080522}
	var data [2]capData
	_, _, e := syscall.RawSyscall(syscall.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0])), 0)
	if e != 0 {
		return e
	}
	return nil
}

func rawXattrSet(trap uintptr, path *byte, fd int, name *byte, val *byte, size uintptr, flags int) error {
	var a1 uintptr
	if trap == syscall.SYS_FSETXATTR {
		a1 = uintptr(fd)
	} else if path != nil {
		a1 = uintptr(unsafe.Pointer(path))
	}
	var a2, a3 uintptr
	if name != nil {
		a2 = uintptr(unsafe.Pointer(name))
	}
	if val != nil {
		a3 = uintptr(unsafe.Pointer(val))
	}
	_, _, e := syscall.Syscall6(trap, a1, a2, a3, size, uintptr(flags), 0)
	if e != 0 {
		return e
	}
	return nil
}

func rawXattrGet(trap uintptr, path *byte, fd int, name *byte, buf *byte, size uintptr) (int, error) {
	var a1 uintptr
	if trap == syscall.SYS_FGETXATTR {
		a1 = uintptr(fd)
	} else if path != nil {
		a1 = uintptr(unsafe.Pointer(path))
	}
	var a2, a3 uintptr
	if name != nil {
		a2 = uintptr(unsafe.Pointer(name))
	}
	if buf != nil {
		a3 = uintptr(unsafe.Pointer(buf))
	}
	r0, _, e := syscall.Syscall6(trap, a1, a2, a3, size, 0, 0)
	if e != 0 {
		return 0, e
	}
	return int(r0), nil
}

func rawXattrList(trap uintptr, path *byte, fd int, buf *byte, size uintptr) (int, error) {
	var a1 uintptr
	if trap == syscall.SYS_FLISTXATTR {
		a1 = uintptr(fd)
	} else if path != nil {
		a1 = uintptr(unsafe.Pointer(path))
	}
	var a2 uintptr
	if buf != nil {
		a2 = uintptr(unsafe.Pointer(buf))
	}
	r0, _, e := syscall.Syscall(trap, a1, a2, size)
	if e != 0 {
		return 0, e
	}
	return int(r0), nil
}

func rawXattrRemove(trap uintptr, path *byte, fd int, name *byte) error {
	var a1 uintptr
	if trap == syscall.SYS_FREMOVEXATTR {
		a1 = uintptr(fd)
	} else if path != nil {
		a1 = uintptr(unsafe.Pointer(path))
	}
	var a2 uintptr
	if name != nil {
		a2 = uintptr(unsafe.Pointer(name))
	}
	_, _, e := syscall.Syscall(trap, a1, a2, 0)
	if e != 0 {
		return e
	}
	return nil
}

func rawMknodAt(dirfd int, path *byte, mode uint32, dev uint64) error {
	var a2 uintptr
	if path != nil {
		a2 = uintptr(unsafe.Pointer(path))
	}
	_, _, e := syscall.Syscall6(syscall.SYS_MKNODAT, uintptr(dirfd), a2, uintptr(mode), uintptr(dev), 0, 0)
	if e != 0 {
		return e
	}
	return nil
}

func testSysMknodNum() uintptr {
	switch runtime.GOARCH {
	case "amd64":
		return 133
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 14
	default:
		return ^uintptr(0)
	}
}

func rawMknodLegacy(path *byte, mode uint32, dev uint64) error {
	trap := testSysMknodNum()
	if trap == ^uintptr(0) {
		return rawMknodAt(testATFdCwd, path, mode, dev)
	}
	var a1 uintptr
	if path != nil {
		a1 = uintptr(unsafe.Pointer(path))
	}
	_, _, e := syscall.Syscall(trap, a1, uintptr(mode), uintptr(dev))
	if e != 0 {
		return e
	}
	return nil
}

func parseSortedXattrNames(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	if raw[len(raw)-1] != 0 {
		return "", fmt.Errorf("missing trailing NUL in %q", raw)
	}
	parts := bytes.Split(raw[:len(raw)-1], []byte{0})
	names := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) == 0 {
			return "", fmt.Errorf("empty xattr name in %q", raw)
		}
		s := string(p)
		if strings.HasPrefix(s, "user.") {
			names = append(names, s)
		}
	}
	sort.Strings(names)
	return strings.Join(names, "|"), nil
}

type xattrMknodHelperPayload struct {
	CheckSockUser bool       `json:"check_sock_user"`
	Rows          []mountRow `json:"rows"`
}

func probeDirSupportsSockUserXattr(dir string) bool {
	sp := dir + "/.sock_user_xattr_probe"
	if err := syscall.Mknod(sp, syscall.S_IFSOCK|0o600, 0); err != nil {
		return false
	}
	defer os.Remove(sp)
	val := byte('x')
	return rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(sp), 0, mustCStr("user.probe"), &val, 1, 0) == nil
}

func runXattrMknodDifferentialScenario(base string, isSim, checkSockUser bool) []mountRow {
	var rows []mountRow
	rec := func(tag string, err error, state string) {
		rows = append(rows, toMountRow(tag, base, err, state))
	}
	recStat := func(tag, p string) {
		fi, err := os.Lstat(p)
		if err != nil {
			rec(tag, err, "")
			return
		}
		st := fi.Sys().(*syscall.Stat_t)
		rec(tag, nil, fmt.Sprintf("mode=%#o ifmt=%#o perm=%#o nlink=%d uid=%d gid=%d size=%d blocks=%d",
			uint32(fi.Mode()), st.Mode&syscall.S_IFMT, st.Mode&0o7777, st.Nlink, st.Uid, st.Gid, st.Size, st.Blocks))
	}

	mustErr := func(tag string, err error) {
		rec(tag, err, "")
	}

	// Setup mounts (requires CAP_SYS_ADMIN on host leg before cap drop):
	//   base/disk       : normal writable directory
	//   base/tmp4k      : tmpfs size=4k filled with 4096B regular file
	//   base/tmpino     : tmpfs nr_inodes=4
	//   base/ro_sb      : tmpfs remounted SB_RDONLY
	//   base/ro_bind    : MS_BIND | MS_RDONLY view of base/disk
	diskDir := base + "/disk"
	tmp4k := base + "/tmp4k"
	tmpIno := base + "/tmpino"
	roSB := base + "/ro_sb"
	roBind := base + "/ro_bind"
	for _, d := range []string{diskDir, tmp4k, tmpIno, roSB, roBind} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			rec("mkdir-"+d, err, "")
			return rows
		}
	}
	rec("mount-tmp4k", rawMountCall(mustCStr("tmpfs"), mustCStr(tmp4k), mustCStr("tmpfs"), 0, mustCStr("size=4k")), "ok")
	rec("mount-tmpino", rawMountCall(mustCStr("tmpfs"), mustCStr(tmpIno), mustCStr("tmpfs"), 0, mustCStr("nr_inodes=4")), "ok")
	rec("mount-rosb", rawMountCall(mustCStr("tmpfs"), mustCStr(roSB), mustCStr("tmpfs"), 0, mustCStr("size=64k")), "ok")

	// Populate ro_sb before remounting RO.
	if err := os.WriteFile(roSB+"/reg", []byte("ro"), 0o644); err != nil {
		rec("seed-rosb-reg", err, "")
		return rows
	}
	if err := os.WriteFile(roSB+"/reg000", []byte("ro"), 0o000); err != nil {
		rec("seed-rosb-reg000", err, "")
		return rows
	}
	_ = os.Chmod(roSB+"/reg000", 0)
	_ = os.Symlink("reg", roSB+"/sym")
	_ = syscall.Mknod(roSB+"/fifo", syscall.S_IFIFO|0o644, 0)
	_ = syscall.Mknod(roSB+"/sock", syscall.S_IFSOCK|0o644, 0)
	_ = syscall.Mknod(roSB+"/sock000", syscall.S_IFSOCK|0o000, 0)
	_ = os.Chmod(roSB+"/sock000", 0)
	rec("remount-rosb", rawMountCall(nil, mustCStr(roSB), nil, testMSRemount|syscall.MS_RDONLY, mustCStr("ro")), "ok")

	// Bind-mount diskDir read-only onto roBind.
	rec("bind-ro", rawMountCall(mustCStr(diskDir), mustCStr(roBind), nil, testMSBind, nil), "ok")
	rec("remount-bind-ro", rawMountCall(nil, mustCStr(roBind), nil, testMSBind|testMSRemount|syscall.MS_RDONLY, nil), "ok")

	if !isSim {
		if err := dropAllProcessCaps(); err != nil {
			rec("drop-caps", err, "")
			return rows
		}
	}

	// 1. Upfront pointer, flag, name-length, and value-size bounds across path and fd traps.
	regPath := diskDir + "/reg"
	mustErr("create-reg", os.WriteFile(regPath, []byte("hello"), 0o644))
	regFile, err := os.OpenFile(regPath, os.O_RDWR, 0)
	if err != nil {
		rec("open-reg", err, "")
		return rows
	}
	defer regFile.Close()
	regFD := int(regFile.Fd())

	roFDFile, err := os.OpenFile(regPath, os.O_RDONLY, 0)
	if err != nil {
		rec("open-reg-ro", err, "")
		return rows
	}
	defer roFDFile.Close()
	roFD := int(roFDFile.Fd())

	name255 := "user." + strings.Repeat("k", 250)
	name256 := "user." + strings.Repeat("k", 251)
	longPath := "/" + strings.Repeat("p", 4096)
	longPathBytes := append([]byte(longPath), 0)
	val1 := []byte("v")
	val64k := bytes.Repeat([]byte{0x5a}, 65536)

	mustErr("set-badflag-0x4", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.k"), &val1[0], 1, 0x4))
	mustErr("set-badflag-neg", rawXattrSet(syscall.SYS_SETXATTR, nil, 0, nil, nil, 99999, -1))
	mustErr("fset-badflag", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, nil, nil, 99999, 0x8))
	mustErr("set-null-name", rawXattrSet(syscall.SYS_SETXATTR, nil, 0, nil, &val1[0], 1, 0))
	mustErr("fset-null-name", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, nil, &val1[0], 1, 0))
	mustErr("set-empty-name-missing", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(diskDir+"/missing"), 0, mustCStr(""), &val1[0], 1, 0))
	mustErr("set-empty-name-nullval", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr(""), nil, 1, 0))
	mustErr("set-256-name-missing", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(diskDir+"/missing"), 0, mustCStr(name256), &val1[0], 1, 0))
	mustErr("set-256-name-nullval", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr(name256), nil, 1, 0))
	mustErr("fset-empty-name", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr(""), &val1[0], 1, 0))
	mustErr("fset-empty-name-nullval", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr(""), nil, 1, 0))
	mustErr("fset-256-name", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr(name256), &val1[0], 1, 0))
	mustErr("fset-256-name-nullval", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr(name256), nil, 1, 0))
	mustErr("set-e2big-missing", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(diskDir+"/missing"), 0, mustCStr("user.k"), &val64k[0], 65537, 0))
	mustErr("set-e2big-nullval", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.k"), nil, 65537, 0))
	mustErr("fset-e2big", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr("user.k"), &val64k[0], 65537, 0))
	mustErr("fset-e2big-nullval", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr("user.k"), nil, 65537, 0))
	mustErr("set-null-val-size1", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.k"), nil, 1, 0))
	mustErr("fset-null-val-size1", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr("user.k"), nil, 1, 0))
	mustErr("set-null-path", rawXattrSet(syscall.SYS_SETXATTR, nil, 0, mustCStr("user.k"), &val1[0], 1, 0))
	mustErr("set-long-path", rawXattrSet(syscall.SYS_SETXATTR, &longPathBytes[0], 0, mustCStr("user.k"), &val1[0], 1, 0))
	mustErr("set-empty-path", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(""), 0, mustCStr("user.k"), &val1[0], 1, 0))

	_, err = rawXattrGet(syscall.SYS_GETXATTR, nil, 0, nil, nil, 0)
	mustErr("get-null-name", err)
	_, err = rawXattrGet(syscall.SYS_FGETXATTR, nil, regFD, nil, nil, 0)
	mustErr("fget-null-name", err)
	_, err = rawXattrGet(syscall.SYS_GETXATTR, nil, 0, mustCStr(""), nil, 0)
	mustErr("get-empty-name-nullpath", err)
	_, err = rawXattrGet(syscall.SYS_GETXATTR, &longPathBytes[0], 0, mustCStr(name256), nil, 0)
	mustErr("get-256-name-longpath", err)
	_, err = rawXattrGet(syscall.SYS_GETXATTR, nil, 0, mustCStr("user.k"), nil, 0)
	mustErr("get-null-path", err)
	_, err = rawXattrGet(syscall.SYS_GETXATTR, &longPathBytes[0], 0, mustCStr("user.k"), nil, 0)
	mustErr("get-long-path", err)

	_, err = rawXattrList(syscall.SYS_LISTXATTR, nil, 0, nil, 0)
	mustErr("list-null-path", err)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, &longPathBytes[0], 0, nil, 0)
	mustErr("list-long-path", err)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(diskDir+"/missing"), 0, nil, 16)
	mustErr("list-missing", err)

	mustErr("rm-null-name", rawXattrRemove(syscall.SYS_REMOVEXATTR, nil, 0, nil))
	mustErr("frm-null-name", rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, regFD, nil))
	mustErr("rm-empty-name-nullpath", rawXattrRemove(syscall.SYS_REMOVEXATTR, nil, 0, mustCStr("")))
	mustErr("rm-256-name", rawXattrRemove(syscall.SYS_REMOVEXATTR, mustCStr(regPath), 0, mustCStr(name256)))
	mustErr("rm-null-path", rawXattrRemove(syscall.SYS_REMOVEXATTR, nil, 0, mustCStr("user.k")))
	mustErr("rm-long-path", rawXattrRemove(syscall.SYS_REMOVEXATTR, &longPathBytes[0], 0, mustCStr("user.k")))

	// 2. XATTR_CREATE, XATTR_REPLACE, 0x3 (both), 0-byte value with NULL ptr, 255B name, 64KiB value, buffer/NULL edge cases.
	mustErr("set-replace-missing", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &val1[0], 1, testXattrReplace))
	mustErr("set-both-missing", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &val1[0], 1, testXattrCreate|testXattrReplace))
	mustErr("set-create-ok", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &val1[0], 1, testXattrCreate))
	mustErr("set-create-dup", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &val1[0], 1, testXattrCreate))
	mustErr("set-both-existing", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &val1[0], 1, testXattrCreate|testXattrReplace))
	abc := []byte("abc")
	mustErr("set-replace-ok", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &abc[0], 3, testXattrReplace))
	mustErr("set-empty-null-val", rawXattrSet(syscall.SYS_FSETXATTR, nil, regFD, mustCStr("user.empty"), nil, 0, 0))
	mustErr("set-255-64k", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr(name255), &val64k[0], 65536, 0))

	// Get edge cases: size=0 probe, empty attr with NULL buf & size>0, short buf ERANGE (with ptr & NULL), NULL buf with sufficient size -> EFAULT, size>64k clamp.
	n, err := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), nil, 0)
	rec("get-probe-3", err, fmt.Sprintf("n=%d", n))
	n, err = rawXattrGet(syscall.SYS_FGETXATTR, nil, regFD, mustCStr("user.empty"), nil, 10)
	rec("get-empty-nullbuf-sz10", err, fmt.Sprintf("n=%d", n))
	var small2 [2]byte
	_, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &small2[0], 2)
	mustErr("get-short-buf", err)
	_, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), nil, 2)
	mustErr("get-short-null", err)
	_, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), nil, 3)
	mustErr("get-fit-null-efault", err)
	var exact3 [3]byte
	n, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &exact3[0], 100000)
	rec("get-clamp-100k", err, fmt.Sprintf("n=%d val=%s", n, string(exact3[:n])))
	got64k := make([]byte, 65536)
	n, err = rawXattrGet(syscall.SYS_FGETXATTR, nil, regFD, mustCStr(name255), &got64k[0], 65536)
	rec("get-255-64k", err, fmt.Sprintf("n=%d eq=%v", n, bytes.Equal(got64k[:n], val64k)))

	// List edge cases: size=0, short NULL -> ERANGE, sufficient NULL -> EFAULT, valid buffer.
	ln0, err := rawXattrList(syscall.SYS_LISTXATTR, mustCStr(regPath), 0, nil, 0)
	rec("list-probe", err, fmt.Sprintf("n=%d", ln0))
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(regPath), 0, nil, 4)
	mustErr("list-short-null", err)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(regPath), 0, nil, 4096)
	mustErr("list-fit-null-efault", err)
	lbuf := make([]byte, 1024)
	ln, err := rawXattrList(syscall.SYS_FLISTXATTR, nil, regFD, &lbuf[0], uintptr(len(lbuf)))
	parsedList, perr := parseSortedXattrNames(lbuf[:ln])
	if perr != nil {
		rec("flist-parse", perr, "")
	} else {
		rec("flist-ok", err, fmt.Sprintf("n=%d names=%s", ln, parsedList))
	}
	mustErr("frm-255", rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, regFD, mustCStr(name255)))
	mustErr("frm-255-again", rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, regFD, mustCStr(name255)))

	// Remove remaining user.a and user.empty so node.xattrs drains back to 0 entries (nil map).
	mustErr("rm-user-a-drain", rawXattrRemove(syscall.SYS_REMOVEXATTR, mustCStr(regPath), 0, mustCStr("user.a")))
	mustErr("rm-user-empty-last", rawXattrRemove(syscall.SYS_REMOVEXATTR, mustCStr(regPath), 0, mustCStr("user.empty")))
	lnAfterDrain, err := rawXattrList(syscall.SYS_LISTXATTR, mustCStr(regPath), 0, nil, 0)
	rec("list-after-full-drain", err, fmt.Sprintf("n=%d", lnAfterDrain))
	// Restore user.a for hardlink/truncate checks below.
	mustErr("restore-user-a", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath), 0, mustCStr("user.a"), &abc[0], 3, 0))

	// >64 KiB total listxattr / flistxattr name list: size==0 returns total (>65536),
	// 0 < size < 65536 returns ERANGE, and size >= 65536 returns E2BIG (with valid or NULL buffer).
	manyPath := diskDir + "/many_xattrs"
	mustErr("create-many-xattrs", os.WriteFile(manyPath, nil, 0o600))
	manyFile, err := os.Open(manyPath)
	if err != nil {
		rec("open-many-xattrs", err, "")
		return rows
	}
	manyFD := int(manyFile.Fd())
	// 262 * (255 + 1) = 67072 bytes > 65536.
	for i := 0; i < 262; i++ {
		k := fmt.Sprintf("user.%04d.%s", i, strings.Repeat("x", 245))
		if serr := rawXattrSet(syscall.SYS_FSETXATTR, nil, manyFD, mustCStr(k), nil, 0, 0); serr != nil {
			rec("seed-many-xattr", serr, "")
			manyFile.Close()
			return rows
		}
	}
	manyTotal, err := rawXattrList(syscall.SYS_LISTXATTR, mustCStr(manyPath), 0, nil, 0)
	rec("list-gt64k-sz0", err, fmt.Sprintf("n=%d", manyTotal))
	bigListBuf := make([]byte, 100000)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(manyPath), 0, &bigListBuf[0], 100)
	mustErr("list-gt64k-sz100-erange", err)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(manyPath), 0, &bigListBuf[0], 65535)
	mustErr("list-gt64k-sz65535-erange", err)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(manyPath), 0, &bigListBuf[0], 65536)
	mustErr("list-gt64k-sz65536-e2big", err)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(manyPath), 0, nil, 65536)
	mustErr("list-gt64k-sz65536-null-e2big", err)
	_, err = rawXattrList(syscall.SYS_FLISTXATTR, nil, manyFD, &bigListBuf[0], 100000)
	mustErr("flist-gt64k-sz100k-e2big", err)
	manyFile.Close()
	_ = os.Remove(manyPath)

	// fsetxattr / fgetxattr on O_RDONLY fd tracks live inode DAC mode, not open flags!
	for _, m := range []os.FileMode{0o644, 0o400, 0o200, 0o000} {
		_ = os.Chmod(regPath, m)
		es := rawXattrSet(syscall.SYS_FSETXATTR, nil, roFD, mustCStr("user.rofd"), &val1[0], 1, 0)
		var b [4]byte
		gn, eg := rawXattrGet(syscall.SYS_FGETXATTR, nil, roFD, mustCStr("user.rofd"), &b[0], 4)
		rec(fmt.Sprintf("rofd-fset-%04o", m), es, "ok")
		rec(fmt.Sprintf("rofd-fget-%04o", m), eg, fmt.Sprintf("n=%d", gn))
		// flistxattr succeeds even on 0o000!
		fln, el := rawXattrList(syscall.SYS_FLISTXATTR, nil, roFD, &lbuf[0], uintptr(len(lbuf)))
		pl, _ := parseSortedXattrNames(lbuf[:fln])
		rec(fmt.Sprintf("rofd-flist-%04o", m), el, pl)
	}
	_ = os.Chmod(regPath, 0o644)

	// Hard link shares inode xattrs; truncate and O_TRUNC preserve xattrs.
	hardPath := diskDir + "/reg_hard"
	rec("link-reg", os.Link(regPath, hardPath), "ok")
	n, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(hardPath), 0, mustCStr("user.a"), &exact3[0], 3)
	rec("get-via-hardlink", err, string(exact3[:n]))
	rec("truncate-preserves-xattr", os.Truncate(regPath, 1), "ok")
	n, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(hardPath), 0, mustCStr("user.a"), &exact3[0], 3)
	rec("get-after-truncate", err, string(exact3[:n]))

	// 3. MKNOD & MKNODAT + Special Node (S_IFIFO, S_IFSOCK, S_IFREG, S_IFCHR, S_IFBLK, S_IFDIR, bad IFMT) matrix.
	dirFile, err := os.Open(diskDir)
	if err != nil {
		rec("open-diskdir", err, "")
		return rows
	}
	defer dirFile.Close()
	dirFD := int(dirFile.Fd())

	mustErr("mknod-null", rawMknodAt(testATFdCwd, nil, syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-long", rawMknodAt(testATFdCwd, &longPathBytes[0], syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-empty", rawMknodAt(testATFdCwd, mustCStr(""), syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-ifdir-null", rawMknodAt(testATFdCwd, nil, syscall.S_IFDIR|0o755, 0))
	mustErr("mknod-ifdir-long", rawMknodAt(testATFdCwd, &longPathBytes[0], syscall.S_IFDIR|0o755, 0))
	mustErr("mknod-badifmt-null", rawMknodAt(testATFdCwd, nil, syscall.S_IFLNK|0o777, 0))
	mustErr("mknod-badifmt-long", rawMknodAt(testATFdCwd, &longPathBytes[0], syscall.S_IFLNK|0o777, 0))
	closedDirProbe, err := os.Open(diskDir)
	if err != nil {
		rec("open-closed-dirprobe", err, "")
		return rows
	}
	closedDirFD := int(closedDirProbe.Fd())
	closedDirProbe.Close()
	mustErr("mknodat-closedfd-ifdir", rawMknodAt(closedDirFD, mustCStr("rel"), syscall.S_IFDIR|0o755, 0))
	mustErr("mknodat-closedfd-badifmt", rawMknodAt(closedDirFD, mustCStr("rel"), syscall.S_IFLNK|0o777, 0))
	mustErr("mknod-ifdir-missing-parent", rawMknodAt(testATFdCwd, mustCStr(diskDir+"/no/d"), syscall.S_IFDIR|0o755, 0))
	mustErr("mknod-badifmt-missing-parent", rawMknodAt(testATFdCwd, mustCStr(diskDir+"/no/x"), syscall.S_IFLNK|0o777, 0))
	mustErr("mknodat-regfd", rawMknodAt(roFD, mustCStr("rel_fifo"), syscall.S_IFIFO|0o600, 0))
	mustErr("mknodat-badfd-abs", rawMknodAt(99999, mustCStr(diskDir+"/abs_fifo"), syscall.S_IFIFO|0o6755, 0))
	recStat("stat-abs-fifo-6755", diskDir+"/abs_fifo")

	// Chown on FIFO and socket clears S_ISUID and (iff 0o010) S_ISGID.
	mustErr("mknodat-fifo", rawMknodAt(dirFD, mustCStr("p_fifo"), syscall.S_IFIFO|0o6745, 0))
	recStat("stat-fifo-before-chown", diskDir+"/p_fifo")
	rec("chown-fifo-noop", os.Chown(diskDir+"/p_fifo", -1, -1), "ok")
	recStat("stat-fifo-after-noop-chown", diskDir+"/p_fifo")
	rec("chown-fifo-self-6745", os.Chown(diskDir+"/p_fifo", os.Getuid(), os.Getgid()), "ok")
	recStat("stat-fifo-after-chown-6745", diskDir+"/p_fifo")
	rec("chown-abs-fifo-6755", os.Chown(diskDir+"/abs_fifo", os.Getuid(), os.Getgid()), "ok")
	recStat("stat-abs-fifo-after-chown-6755", diskDir+"/abs_fifo")

	mustErr("mknodat-sock", rawMknodAt(dirFD, mustCStr("p_sock"), syscall.S_IFSOCK|0o6755, 0))
	recStat("stat-sock-before-chown", diskDir+"/p_sock")
	rec("chown-sock-self", os.Chown(diskDir+"/p_sock", os.Getuid(), os.Getgid()), "ok")
	recStat("stat-sock-after-chown", diskDir+"/p_sock")

	mustErr("mknodat-reg0", rawMknodAt(dirFD, mustCStr("p_reg0"), 0o1640, 0))
	recStat("stat-mknod-reg0", diskDir+"/p_reg0")

	// Legacy SYS_MKNOD trap (where architecture defines it), walk ENOTDIR, and /proc mknod refusal arms.
	mustErr("legacy-mknod-null", rawMknodLegacy(nil, syscall.S_IFIFO|0o600, 0))
	mustErr("legacy-mknod-ifdir-null", rawMknodLegacy(nil, syscall.S_IFDIR|0o755, 0))
	mustErr("legacy-mknod-badifmt-null", rawMknodLegacy(nil, syscall.S_IFLNK|0o777, 0))
	mustErr("legacy-mknod-long", rawMknodLegacy(&longPathBytes[0], syscall.S_IFIFO|0o600, 0))
	mustErr("legacy-mknod-ok", rawMknodLegacy(mustCStr(diskDir+"/legacy_fifo"), syscall.S_IFIFO|0o600, 0))
	recStat("stat-legacy-fifo", diskDir+"/legacy_fifo")
	mustErr("mknod-through-reg", rawMknodAt(dirFD, mustCStr("reg/child"), syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-proc-mounts", rawMknodAt(testATFdCwd, mustCStr("/proc/self/mounts"), syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-proc-mounts-slash", rawMknodAt(testATFdCwd, mustCStr("/proc/self/mounts/"), syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-proc-mounts-child", rawMknodAt(testATFdCwd, mustCStr("/proc/self/mounts/child"), syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-proc-mounts-dotdot-child", rawMknodAt(testATFdCwd, mustCStr("/proc/self/mounts/../child"), syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-proc-missing-dir-child", rawMknodAt(testATFdCwd, mustCStr("/proc/no_such_dst_dir/child"), syscall.S_IFIFO|0o600, 0))
	mustErr("mknod-proc-new", rawMknodAt(testATFdCwd, mustCStr("/proc/new_fifo"), syscall.S_IFIFO|0o600, 0))
	mustErr("set-through-reg", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(regPath+"/child"), 0, mustCStr("user.k"), &val1[0], 1, 0))
	_, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(regPath+"/child"), 0, mustCStr("user.k"), nil, 0)
	mustErr("get-through-reg", err)
	_, err = rawXattrList(syscall.SYS_LISTXATTR, mustCStr(regPath+"/child"), 0, nil, 0)
	mustErr("list-through-reg", err)
	mustErr("rm-through-reg", rawXattrRemove(syscall.SYS_REMOVEXATTR, mustCStr(regPath+"/child"), 0, mustCStr("user.k")))
	_, err = rawXattrGet(syscall.SYS_FGETXATTR, nil, regFD, mustCStr(""), nil, 0)
	mustErr("fget-empty-name", err)
	mustErr("frm-empty-name", rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, regFD, mustCStr("")))

	// S_IFCHR / S_IFBLK precedence: missing parent -> ENOENT, existing -> EEXIST, slashed -> ENOENT, RO -> EROFS, 0500 parent -> EACCES, valid -> EPERM.
	dev13 := uint64(1<<8 | 3)
	_ = os.Mkdir(diskDir+"/d500", 0o500)
	mustErr("mknod-chr-missing-parent", rawMknodAt(dirFD, mustCStr("no/c"), syscall.S_IFCHR|0o600, dev13))
	mustErr("mknod-chr-existing", rawMknodAt(dirFD, mustCStr("reg"), syscall.S_IFCHR|0o600, dev13))
	mustErr("mknod-chr-slashed", rawMknodAt(dirFD, mustCStr("newc/"), syscall.S_IFCHR|0o600, dev13))
	mustErr("mknod-chr-ro-sb", rawMknodAt(testATFdCwd, mustCStr(roSB+"/c"), syscall.S_IFCHR|0o600, dev13))
	mustErr("mknod-chr-ro-bind", rawMknodAt(testATFdCwd, mustCStr(roBind+"/c"), syscall.S_IFCHR|0o600, dev13))
	mustErr("mknod-chr-0500", rawMknodAt(dirFD, mustCStr("d500/c"), syscall.S_IFCHR|0o600, dev13))
	mustErr("mknod-chr-eperm", rawMknodAt(dirFD, mustCStr("c_dev"), syscall.S_IFCHR|0o600, dev13))
	mustErr("mknod-blk-eperm", rawMknodAt(dirFD, mustCStr("b_dev"), syscall.S_IFBLK|0o600, 8<<8))
	_ = os.Chmod(diskDir+"/d500", 0o755)

	// Special node operations: ReadDir DirEntry.Type(), Link, Rename, Truncate, Rmdir/Remove, S_IFSOCK open ladder.
	ents, err := os.ReadDir(diskDir)
	if err != nil {
		rec("readdir-disk", err, "")
	} else {
		var kinds []string
		for _, e := range ents {
			kinds = append(kinds, fmt.Sprintf("%s:%v", e.Name(), e.Type()))
		}
		rec("readdir-disk", nil, strings.Join(kinds, ","))
	}
	rec("link-sock", os.Link(diskDir+"/p_sock", diskDir+"/p_sock_link"), "ok")
	recStat("stat-sock-linked", diskDir+"/p_sock")
	rec("rename-sock-link", os.Rename(diskDir+"/p_sock_link", diskDir+"/p_sock_moved"), "ok")
	rec("remove-sock-moved", os.Remove(diskDir+"/p_sock_moved"), "ok")
	rec("truncate-fifo", os.Truncate(diskDir+"/p_fifo", 0), "")
	rec("truncate-sock", os.Truncate(diskDir+"/p_sock", 0), "")

	// S_IFSOCK open precedence across RW and RO mounts, 0o644 and 0o000, unrooted and os.Root!
	for _, tc := range []struct {
		tag  string
		path string
		flag int
	}{
		{"open-sock-rd", diskDir + "/p_sock", os.O_RDONLY},
		{"open-sock-wr", diskDir + "/p_sock", os.O_WRONLY},
		{"open-sock-dir", diskDir + "/p_sock", os.O_RDONLY | syscall.O_DIRECTORY},
		{"open-sock-excl", diskDir + "/p_sock", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-rosock-wr", roSB + "/sock", os.O_WRONLY},
		{"open-rosock-trunc", roSB + "/sock", os.O_WRONLY | os.O_TRUNC},
		{"open-rosock000-rd", roSB + "/sock000", os.O_RDONLY},
		{"open-rosock000-wr", roSB + "/sock000", os.O_WRONLY},
		{"open-rosock000-dir", roSB + "/sock000", os.O_RDONLY | syscall.O_DIRECTORY},
		{"open-rosock000-excl", roSB + "/sock000", os.O_RDONLY | os.O_CREATE | os.O_EXCL},
	} {
		f, oerr := os.OpenFile(tc.path, tc.flag, 0o644)
		if f != nil {
			f.Close()
		}
		rec(tc.tag, oerr, "")
	}
	rootHandle, err := os.OpenRoot(roSB)
	if err == nil {
		for _, tc := range []struct {
			tag  string
			name string
			flag int
		}{
			{"root-open-rosock-wr", "sock", os.O_WRONLY},
			{"root-open-rosock000-wr", "sock000", os.O_WRONLY},
			{"root-open-rosock-dir", "sock", os.O_RDONLY | syscall.O_DIRECTORY},
			{"root-open-rosock-excl", "sock", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		} {
			f, oerr := rootHandle.OpenFile(tc.name, tc.flag, 0o644)
			if f != nil {
				f.Close()
			}
			rec(tc.tag, oerr, "")
		}
		rootHandle.Close()
	}

	// 4. tmpfs size=4k full data pages still allows xattrs and S_IFIFO / S_IFSOCK; tmpfs nr_inodes=4 caps mknod!
	mustErr("fill-tmp4k", os.WriteFile(tmp4k+"/full", make([]byte, 4096), 0o644))
	mustErr("tmp4k-setxattr", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(tmp4k+"/full"), 0, mustCStr("user.meta"), &val1[0], 1, 0))
	mustErr("tmp4k-mknod-fifo", rawMknodAt(testATFdCwd, mustCStr(tmp4k+"/p"), syscall.S_IFIFO|0o600, 0))
	mustErr("tmp4k-mknod-sock", rawMknodAt(testATFdCwd, mustCStr(tmp4k+"/s"), syscall.S_IFSOCK|0o600, 0))
	// tmpIno has nr_inodes=4: root inode (1) + 3 special nodes = 4; 4th fails ENOSPC!
	mustErr("tmpino-1", rawMknodAt(testATFdCwd, mustCStr(tmpIno+"/n1"), syscall.S_IFIFO|0o600, 0))
	mustErr("tmpino-2", rawMknodAt(testATFdCwd, mustCStr(tmpIno+"/n2"), syscall.S_IFSOCK|0o600, 0))
	mustErr("tmpino-3", rawMknodAt(testATFdCwd, mustCStr(tmpIno+"/n3"), syscall.S_IFREG|0o600, 0))
	mustErr("tmpino-4-enospc", rawMknodAt(testATFdCwd, mustCStr(tmpIno+"/n4"), syscall.S_IFIFO|0o600, 0))

	// 5. Full xattr_permission & namespace matrix across node types, DAC modes, symlinks (follow, nofollow, trailing '/'), RO mounts, /dev/null, and /proc.
	subDir := diskDir + "/xdir"
	_ = os.Mkdir(subDir, 0o755)
	_ = os.Symlink("xdir", diskDir+"/sym_dir")
	_ = os.Symlink("reg", diskDir+"/sym_reg")
	_ = os.Symlink("missing_tgt", diskDir+"/sym_dang")
	reg000 := diskDir + "/xreg000"
	_ = os.WriteFile(reg000, nil, 0o600)
	_ = os.Chmod(reg000, 0)
	dir000 := diskDir + "/xdir000"
	_ = os.Mkdir(dir000, 0o700)
	_ = os.Chmod(dir000, 0)
	fifo000 := diskDir + "/xfifo000"
	_ = syscall.Mknod(fifo000, syscall.S_IFIFO|0o000, 0)
	_ = os.Chmod(fifo000, 0)

	// Trailing '/' on lsetxattr("sym_dir/", ...) traverses symlink to xdir!
	mustErr("lset-symdir-slash", rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(diskDir+"/sym_dir/"), 0, mustCStr("user.dirk"), &abc[0], 3, 0))
	n, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr(subDir), 0, mustCStr("user.dirk"), &exact3[0], 3)
	rec("get-xdir-after-slash", err, string(exact3[:n]))
	_, err = rawXattrList(syscall.SYS_LLISTXATTR, mustCStr(diskDir+"/sym_reg/"), 0, &lbuf[0], 64)
	mustErr("llist-symreg-slash", err)
	mustErr("set-sym-dang", rawXattrSet(syscall.SYS_SETXATTR, mustCStr(diskDir+"/sym_dang"), 0, mustCStr("user.k"), &val1[0], 1, 0))
	mustErr("lset-sym-dang", rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(diskDir+"/sym_dang"), 0, mustCStr("user.k"), &val1[0], 1, 0))

	namespaces := []string{"user.k", "user.", "security.k", "security.", "trusted.k", "trusted.", "system.k", "other.k", "noval"}
	targets := []struct {
		label string
		path  string
	}{
		{"reg", regPath},
		{"reg000", reg000},
		{"dir", subDir},
		{"dir000", dir000},
		{"sym", diskDir + "/sym_reg"},
		{"fifo", diskDir + "/p_fifo"},
		{"fifo000", fifo000},
		{"devnull", "/dev/null"},
		{"rosb_reg000", roSB + "/reg000"},
		{"rosb_sym", roSB + "/sym"},
		{"rosb_fifo", roSB + "/fifo"},
		{"robind_reg", roBind + "/reg"},
		{"proc_root", "/proc"},
		{"proc_mounts_sym", "/proc/mounts"},
		{"proc_self_sym", "/proc/self"},
		{"proc_dot_self_sym", "/proc/./self"},
		{"proc_self_dot", "/proc/self/."},
		{"proc_threadself_dot", "/proc/thread-self/."},
		{"proc_self_dir", "/proc/self/"},
		{"proc_own_pid_dir", fmt.Sprintf("/proc/%d", os.Getpid())},
		{"proc_self_mounts", "/proc/self/mounts"},
		{"proc_self_mounts_slash", "/proc/self/mounts/"},
		{"proc_self_mounts_child", "/proc/self/mounts/child"},
		{"proc_self_mounts_dotdot", "/proc/self/mounts/../child"},
		{"proc_nspid", "/proc/self/ns/pid"},
		{"proc_nspid_slash", "/proc/self/ns/pid/"},
		{"proc_nspid_child", "/proc/self/ns/pid/child"},
		{"proc_bootid", "/proc/sys/kernel/random/boot_id"},
		{"proc_missing", "/proc/no_such_dst_proc_leaf"},
		{"proc_missing_dir_child", "/proc/no_such_dst_dir/child"},
	}
	for _, tgt := range targets {
		for _, nofol := range []bool{true, false} {
			if !nofol && tgt.label != "sym" && tgt.label != "proc_mounts_sym" && tgt.label != "proc_self_sym" && tgt.label != "proc_nspid" {
				continue
			}
			strap, gtrap, ltrap, rtrap := uintptr(syscall.SYS_SETXATTR), uintptr(syscall.SYS_GETXATTR), uintptr(syscall.SYS_LISTXATTR), uintptr(syscall.SYS_REMOVEXATTR)
			modeLbl := "fol"
			if nofol {
				strap, gtrap, ltrap, rtrap = syscall.SYS_LSETXATTR, syscall.SYS_LGETXATTR, syscall.SYS_LLISTXATTR, syscall.SYS_LREMOVEXATTR
				modeLbl = "nofol"
			}
			for _, ns := range namespaces {
				tag := fmt.Sprintf("perm-%s-%s-%s", tgt.label, modeLbl, ns)
				es := rawXattrSet(strap, mustCStr(tgt.path), 0, mustCStr(ns), &val1[0], 1, 0)
				rec(tag+"-set", es, "ok")
				gn, eg := rawXattrGet(gtrap, mustCStr(tgt.path), 0, mustCStr(ns), nil, 0)
				rec(tag+"-get", eg, fmt.Sprintf("n=%d", gn))
				er := rawXattrRemove(rtrap, mustCStr(tgt.path), 0, mustCStr(ns))
				rec(tag+"-rm", er, "ok")
			}
			ln, el := rawXattrList(ltrap, mustCStr(tgt.path), 0, &lbuf[0], uintptr(len(lbuf)))
			pl := ""
			if el == nil {
				pl, _ = parseSortedXattrNames(lbuf[:ln])
			}
			rec(fmt.Sprintf("perm-%s-%s-list", tgt.label, modeLbl), el, pl)
		}
	}

	// Also test f*xattr on open /proc/self/mounts, /proc/sys/kernel/random/boot_id, and /dev/null fds!
	for _, fdt := range []struct {
		label string
		path  string
	}{
		{"fd_proc_mounts", "/proc/self/mounts"},
		{"fd_bootid", "/proc/sys/kernel/random/boot_id"},
		{"fd_devnull", "/dev/null"},
	} {
		f, ferr := os.Open(fdt.path)
		if ferr != nil {
			rec(fdt.label+"-open", ferr, "")
			continue
		}
		fd := int(f.Fd())
		for _, ns := range []string{"user.k", "user.", "security.k", "security.", "trusted.k", "system.k", "other.k"} {
			tag := fmt.Sprintf("%s-%s", fdt.label, ns)
			rec(tag+"-fset", rawXattrSet(syscall.SYS_FSETXATTR, nil, fd, mustCStr(ns), &val1[0], 1, 0), "ok")
			gn, eg := rawXattrGet(syscall.SYS_FGETXATTR, nil, fd, mustCStr(ns), nil, 0)
			rec(tag+"-fget", eg, fmt.Sprintf("n=%d", gn))
			rec(tag+"-frm", rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, fd, mustCStr(ns)), "ok")
		}
		fln, el := rawXattrList(syscall.SYS_FLISTXATTR, nil, fd, &lbuf[0], uintptr(len(lbuf)))
		pl := ""
		if el == nil {
			pl, _ = parseSortedXattrNames(lbuf[:fln])
		}
		rec(fdt.label+"-flist", el, pl)
		f.Close()
	}

	// S_IFSOCK non-user namespaces match unconditionally across all Linux versions.
	for _, ns := range []string{"security.k", "security.", "trusted.k", "system.k"} {
		tag := "sock-" + ns
		rec(tag+"-set", rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(diskDir+"/p_sock"), 0, mustCStr(ns), &val1[0], 1, 0), "ok")
		gn, eg := rawXattrGet(syscall.SYS_LGETXATTR, mustCStr(diskDir+"/p_sock"), 0, mustCStr(ns), nil, 0)
		rec(tag+"-get", eg, fmt.Sprintf("n=%d", gn))
		rec(tag+"-rm", rawXattrRemove(syscall.SYS_LREMOVEXATTR, mustCStr(diskDir+"/p_sock"), 0, mustCStr(ns)), "ok")
	}
	if checkSockUser {
		for _, ns := range []string{"user.k", "user."} {
			tag := "sock-" + ns
			rec(tag+"-set", rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(diskDir+"/p_sock"), 0, mustCStr(ns), &val1[0], 1, 0), "ok")
			gn, eg := rawXattrGet(syscall.SYS_LGETXATTR, mustCStr(diskDir+"/p_sock"), 0, mustCStr(ns), nil, 0)
			rec(tag+"-get", eg, fmt.Sprintf("n=%d", gn))
			rec(tag+"-rm", rawXattrRemove(syscall.SYS_LREMOVEXATTR, mustCStr(diskDir+"/p_sock"), 0, mustCStr(ns)), "ok")
		}
	}

	return rows
}

func TestDSTXattrAndMknodHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_DST_XATTR_MKNOD_HELPER") != "1" {
		return
	}
	runtime.LockOSThread()
	syscall.Umask(0)
	base, err := os.MkdirTemp("", "dst-xattr-mknod-host")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdirtemp: %v\n", err)
		os.Exit(2)
	}
	if err := rawMountCall(mustCStr("tmpfs"), mustCStr(base), mustCStr("tmpfs"), 0, mustCStr("size=16m,mode=0755")); err != nil {
		fmt.Fprintf(os.Stderr, "scratch tmpfs: %v\n", err)
		os.Exit(2)
	}
	checkSockUser := !probeDirSupportsSockUserXattr(base)
	payload := xattrMknodHelperPayload{
		CheckSockUser: checkSockUser,
		Rows:          runXattrMknodDifferentialScenario(base, false, checkSockUser),
	}
	enc, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal: %v\n", err)
		os.Exit(2)
	}
	os.Stdout.Write(enc)
	os.Exit(0)
}

func TestDSTXattrAndMknodConformsToLinux(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestDSTXattrAndMknodHelperProcess$")
	cmd.Env = append(os.Environ(), "GO_WANT_DST_XATTR_MKNOD_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:                 syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getgid(), Size: 1}},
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
	var payload xattrMknodHelperPayload
	if err := json.Unmarshal(out, &payload); err != nil {
		t.Fatalf("unmarshal host rows: %v\nraw: %s", err, out)
	}
	hostRows := payload.Rows

	var simRows []mountRow
	simulation.Run(1, func() {
		base := "/tmp/xattr-mknod-sim"
		if err := os.MkdirAll(base, 0o755); err != nil {
			t.Fatalf("sim mkdir: %v", err)
		}
		simRows = runXattrMknodDifferentialScenario(base, true, payload.CheckSockUser)
	})

	if len(hostRows) != len(simRows) {
		t.Fatalf("row count mismatch: host=%d sim=%d", len(hostRows), len(simRows))
	}
	for i := range hostRows {
		if hostRows[i] != simRows[i] {
			t.Fatalf("row %d (%s) mismatch:\n  host: %+v\n  sim:  %+v", i, hostRows[i].Tag, hostRows[i], simRows[i])
		}
	}
}

func TestDSTXattrAndSpecialNodesModel(t *testing.T) {
	type modelNode struct {
		kind   byte // 'f', 'd', 'L', 'p', 'S'
		mode   os.FileMode
		target string
		xattrs map[string][]byte
	}
	for seed := uint64(1); seed <= 8; seed++ {
		simulation.Run(seed, func() {
			rng := rand.New(rand.NewPCG(seed, 0x5A77))
			const root = "/tmp/model"
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatalf("mkdir root: %v", err)
			}
			// Pin deterministic lexicographical NUL-separated raw listxattr/flistxattr output over >=4 unsorted insertions.
			orderFile := root + "/_order"
			if err := os.WriteFile(orderFile, nil, 0o600); err != nil {
				t.Fatalf("write _order: %v", err)
			}
			v1 := byte('1')
			for _, k := range []string{"user.z", "user.a", "user.mid", "user.b"} {
				if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr(orderFile), 0, mustCStr(k), &v1, 1, 0); err != nil {
					t.Fatalf("setxattr %s: %v", k, err)
				}
			}
			var rawList [128]byte
			ln, err := rawXattrList(syscall.SYS_LISTXATTR, mustCStr(orderFile), 0, &rawList[0], uintptr(len(rawList)))
			const wantSortedRaw = "user.a\x00user.b\x00user.mid\x00user.z\x00"
			if err != nil || string(rawList[:ln]) != wantSortedRaw {
				t.Fatalf("raw listxattr = (%q, %v), want %q", rawList[:ln], err, wantSortedRaw)
			}
			if err := os.Remove(orderFile); err != nil {
				t.Fatalf("remove _order: %v", err)
			}
			dirF, err := os.Open(root)
			if err != nil {
				t.Fatalf("open root: %v", err)
			}
			defer dirF.Close()
			dirFD := int(dirF.Fd())

			names := []string{"a", "b", "c", "d", "e", "f"}
			keys := []string{"user.z", "user.a", "user.mid", "user.empty"}
			nodes := make(map[string]*modelNode)

			for step := 0; step < 160; step++ {
				nm := names[rng.IntN(len(names))]
				full := root + "/" + nm
				cur := nodes[nm]
				switch rng.IntN(7) {
				case 0: // create regular / dir / symlink / fifo / sock
					var wantKind byte
					var perm os.FileMode = 0o600
					var createErr error
					switch rng.IntN(5) {
					case 0:
						wantKind = 'f'
						createErr = rawMknodAt(dirFD, mustCStr(nm), syscall.S_IFREG|0o600, 0)
					case 1:
						wantKind = 'd'
						perm = 0o700
						createErr = os.Mkdir(full, 0o700)
					case 2:
						wantKind = 'L'
						perm = 0o777
						tgt := names[rng.IntN(len(names))]
						createErr = os.Symlink(tgt, full)
						if createErr == nil {
							nodes[nm] = &modelNode{kind: 'L', mode: 0o777, target: tgt, xattrs: map[string][]byte{}}
							continue
						}
					case 3:
						wantKind = 'p'
						createErr = rawMknodAt(dirFD, mustCStr(nm), syscall.S_IFIFO|0o600, 0)
					case 4:
						wantKind = 'S'
						createErr = rawMknodAt(testATFdCwd, mustCStr(full), syscall.S_IFSOCK|0o600, 0)
					}
					if cur != nil {
						if !errors.Is(createErr, syscall.EEXIST) {
							t.Fatalf("step %d create over existing %s (%c): got %v, want EEXIST", step, nm, cur.kind, createErr)
						}
					} else {
						if createErr != nil {
							t.Fatalf("step %d create %s (%c): unexpected %v", step, nm, wantKind, createErr)
						}
						nodes[nm] = &modelNode{kind: wantKind, mode: perm, xattrs: map[string][]byte{}}
					}

				case 1: // lsetxattr
					key := keys[rng.IntN(len(keys))]
					payload := make([]byte, rng.IntN(24))
					for i := range payload {
						payload[i] = byte('a' + (step+i)%26)
					}
					var vp *byte
					if len(payload) > 0 {
						vp = &payload[0]
					}
					flags := []int{0, testXattrCreate, testXattrReplace}[rng.IntN(3)]
					err := rawXattrSet(syscall.SYS_LSETXATTR, mustCStr(full), 0, mustCStr(key), vp, uintptr(len(payload)), flags)
					if cur == nil {
						if !errors.Is(err, syscall.ENOENT) {
							t.Fatalf("step %d lsetxattr missing: got %v, want ENOENT", step, err)
						}
						continue
					}
					if cur.kind != 'f' && cur.kind != 'd' {
						if !errors.Is(err, syscall.EPERM) {
							t.Fatalf("step %d lsetxattr special %c: got %v, want EPERM", step, cur.kind, err)
						}
						continue
					}
					if cur.mode&0o200 == 0 {
						if !errors.Is(err, syscall.EACCES) {
							t.Fatalf("step %d lsetxattr mode %04o: got %v, want EACCES", step, cur.mode, err)
						}
						continue
					}
					_, had := cur.xattrs[key]
					switch {
					case flags == testXattrCreate && had:
						if !errors.Is(err, syscall.EEXIST) {
							t.Fatalf("step %d XATTR_CREATE dup: got %v, want EEXIST", step, err)
						}
					case flags == testXattrReplace && !had:
						if !errors.Is(err, syscall.ENODATA) {
							t.Fatalf("step %d XATTR_REPLACE missing: got %v, want ENODATA", step, err)
						}
					default:
						if err != nil {
							t.Fatalf("step %d lsetxattr valid: got %v", step, err)
						}
						cur.xattrs[key] = slices.Clone(payload)
					}

				case 2: // lgetxattr
					key := keys[rng.IntN(len(keys))]
					buf := make([]byte, 64)
					n, err := rawXattrGet(syscall.SYS_LGETXATTR, mustCStr(full), 0, mustCStr(key), &buf[0], uintptr(len(buf)))
					if cur == nil {
						if !errors.Is(err, syscall.ENOENT) {
							t.Fatalf("step %d lgetxattr missing: got %v, want ENOENT", step, err)
						}
						continue
					}
					if cur.kind != 'f' && cur.kind != 'd' {
						if !errors.Is(err, syscall.ENODATA) {
							t.Fatalf("step %d lgetxattr special %c: got %v, want ENODATA", step, cur.kind, err)
						}
						continue
					}
					if cur.mode&0o400 == 0 {
						if !errors.Is(err, syscall.EACCES) {
							t.Fatalf("step %d lgetxattr mode %04o: got %v, want EACCES", step, cur.mode, err)
						}
						continue
					}
					want, ok := cur.xattrs[key]
					if !ok {
						if !errors.Is(err, syscall.ENODATA) {
							t.Fatalf("step %d lgetxattr absent key: got %v, want ENODATA", step, err)
						}
						continue
					}
					if err != nil || !bytes.Equal(buf[:n], want) {
						t.Fatalf("step %d lgetxattr = (%q, %v), want %q", step, buf[:n], err, want)
					}

				case 3: // llistxattr exact sorted NUL-separated output
					buf := make([]byte, 256)
					n, err := rawXattrList(syscall.SYS_LLISTXATTR, mustCStr(full), 0, &buf[0], uintptr(len(buf)))
					if cur == nil {
						if !errors.Is(err, syscall.ENOENT) {
							t.Fatalf("step %d llistxattr missing: got %v, want ENOENT", step, err)
						}
						continue
					}
					if err != nil {
						t.Fatalf("step %d llistxattr %c: unexpected %v", step, cur.kind, err)
					}
					var wantKeys []string
					for k := range cur.xattrs {
						wantKeys = append(wantKeys, k)
					}
					slices.Sort(wantKeys)
					var wantBuf []byte
					for _, k := range wantKeys {
						wantBuf = append(wantBuf, k...)
						wantBuf = append(wantBuf, 0)
					}
					if !bytes.Equal(buf[:n], wantBuf) {
						t.Fatalf("step %d sorted llistxattr = %q, want %q", step, buf[:n], wantBuf)
					}

				case 4: // lremovexattr
					key := keys[rng.IntN(len(keys))]
					err := rawXattrRemove(syscall.SYS_LREMOVEXATTR, mustCStr(full), 0, mustCStr(key))
					if cur == nil {
						if !errors.Is(err, syscall.ENOENT) {
							t.Fatalf("step %d lremovexattr missing: got %v", step, err)
						}
						continue
					}
					if cur.kind != 'f' && cur.kind != 'd' {
						if !errors.Is(err, syscall.EPERM) {
							t.Fatalf("step %d lremovexattr special %c: got %v, want EPERM", step, cur.kind, err)
						}
						continue
					}
					if cur.mode&0o200 == 0 {
						if !errors.Is(err, syscall.EACCES) {
							t.Fatalf("step %d lremovexattr mode %04o: got %v, want EACCES", step, cur.mode, err)
						}
						continue
					}
					if _, had := cur.xattrs[key]; !had {
						if !errors.Is(err, syscall.ENODATA) {
							t.Fatalf("step %d lremovexattr absent: got %v, want ENODATA", step, err)
						}
						continue
					}
					if err != nil {
						t.Fatalf("step %d lremovexattr valid: got %v", step, err)
					}
					delete(cur.xattrs, key)

				case 5: // chmod toggle on non-symlink
					if cur == nil || cur.kind == 'L' {
						continue
					}
					modes := []os.FileMode{0o000, 0o200, 0o400, 0o600}
					if cur.kind == 'd' {
						modes = []os.FileMode{0o000, 0o300, 0o500, 0o700}
					}
					nextMode := modes[rng.IntN(len(modes))]
					if err := os.Chmod(full, nextMode); err != nil {
						t.Fatalf("step %d chmod: %v", step, err)
					}
					cur.mode = nextMode

				case 6: // remove
					err := os.Remove(full)
					if cur == nil {
						if !errors.Is(err, syscall.ENOENT) {
							t.Fatalf("step %d remove missing: got %v", step, err)
						}
						continue
					}
					if err != nil {
						t.Fatalf("step %d remove %c: %v", step, cur.kind, err)
					}
					delete(nodes, nm)
				}
			}
		})
	}
}

func TestDSTXattrFencesAndSpecialNodeFailClosed(t *testing.T) {
	simulation.Run(1, func() {
		if err := os.WriteFile("/tmp/f", []byte("x"), 0o644); err != nil {
			t.Fatalf("writefile: %v", err)
		}
		if err := syscall.Mkfifo("/tmp/fifo", 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		if err := syscall.Mknod("/tmp/fifo000", syscall.S_IFIFO|0o000, 0); err != nil {
			t.Fatalf("mknod fifo000: %v", err)
		}
		if err := os.Chmod("/tmp/fifo000", 0); err != nil {
			t.Fatalf("chmod fifo000: %v", err)
		}
		if err := syscall.Mknod("/tmp/sock", syscall.S_IFSOCK|0o600, 0); err != nil {
			t.Fatalf("mknod sock: %v", err)
		}

		// 1. O_PATH succeeds across os.OpenFile and (*os.Root).OpenFile (and fails ErrClosed on closed Root).
		if f, err := os.OpenFile("/tmp/f", testOPath, 0); err != nil {
			t.Fatalf("OpenFile(O_PATH): %v", err)
		} else {
			var buf [1]byte
			if _, rerr := f.Read(buf[:]); !errors.Is(rerr, syscall.EBADF) {
				t.Fatalf("OpenFile(O_PATH).Read = %v, want EBADF", rerr)
			}
			_ = f.Close()
		}
		r, err := os.OpenRoot("/tmp")
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		if f, err := r.OpenFile("f", testOPath, 0); err != nil {
			t.Fatalf("Root.OpenFile(O_PATH): %v", err)
		} else {
			var buf [1]byte
			if _, rerr := f.Read(buf[:]); !errors.Is(rerr, syscall.EBADF) {
				t.Fatalf("Root.OpenFile(O_PATH).Read = %v, want EBADF", rerr)
			}
			_ = f.Close()
		}

		// 2. S_IFIFO open enforces O_EXCL (EEXIST), O_DIRECTORY (ENOTDIR), DAC (EACCES), ENXIO, and stream I/O.
		if _, err := os.OpenFile("/tmp/fifo", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600); !errors.Is(err, syscall.EEXIST) {
			t.Fatalf("OpenFile(fifo, O_EXCL) = %v, want EEXIST", err)
		}
		if _, err := os.OpenFile("/tmp/fifo", os.O_RDONLY|syscall.O_DIRECTORY, 0); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("OpenFile(fifo, O_DIRECTORY) = %v, want ENOTDIR", err)
		}
		if _, err := os.OpenFile("/tmp/fifo000", os.O_RDONLY, 0); !errors.Is(err, syscall.EACCES) {
			t.Fatalf("OpenFile(fifo000, O_RDONLY) = %v, want EACCES", err)
		}
		if _, err := os.OpenFile("/tmp/fifo", os.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(err, syscall.ENXIO) {
			t.Fatalf("OpenFile(fifo, O_WRONLY|O_NONBLOCK) = %v, want ENXIO", err)
		}
		fifoR, err := os.OpenFile("/tmp/fifo", os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatalf("OpenFile(fifo, O_RDONLY|O_NONBLOCK): %v", err)
		}
		fifoW, err := r.OpenFile("fifo", os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("Root.OpenFile(fifo, O_WRONLY): %v", err)
		}
		if _, err := fifoW.Write([]byte("hi")); err != nil {
			t.Fatalf("fifoW.Write: %v", err)
		}
		var fifoBuf [2]byte
		if n, err := fifoR.Read(fifoBuf[:]); err != nil || n != 2 || string(fifoBuf[:]) != "hi" {
			t.Fatalf("fifoR.Read = (%d, %q, %v), want (2, \"hi\", nil)", n, fifoBuf[:n], err)
		}
		_ = fifoW.Close()
		_ = fifoR.Close()

		if err := r.Close(); err != nil {
			t.Fatalf("Root.Close: %v", err)
		}
		if _, err := r.OpenFile("f", testOPath, 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed Root.OpenFile(O_PATH) = %v, want ErrClosed", err)
		}

		// 3. Unissued/closed virtual FDs return EBADF on f*xattr and mknodat, while host FDs hit the raw-syscall fence.
		f, err := os.Open("/tmp/f")
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		vfd := int(f.Fd())
		f.Close()
		val := byte('v')
		var buf [8]byte
		if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, vfd, mustCStr("user.k"), &val, 1, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fsetxattr closed vfd = %v, want EBADF", err)
		}
		if _, err := rawXattrGet(syscall.SYS_FGETXATTR, nil, vfd, mustCStr("user.k"), &buf[0], 8); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fgetxattr closed vfd = %v, want EBADF", err)
		}
		if _, err := rawXattrList(syscall.SYS_FLISTXATTR, nil, vfd, &buf[0], 8); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("flistxattr closed vfd = %v, want EBADF", err)
		}
		if err := rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, vfd, mustCStr("user.k")); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fremovexattr closed vfd = %v, want EBADF", err)
		}
		if err := rawMknodAt(vfd, mustCStr("rel"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("mknodat closed vfd = %v, want EBADF", err)
		}

		// Proc FD: ENOTDIR on mknodat when live, EBADF once closed.
		pf, err := os.Open("/proc/self/mounts")
		if err != nil {
			t.Fatalf("Open proc: %v", err)
		}
		pfd := int(pf.Fd())
		if err := rawMknodAt(pfd, mustCStr("rel"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("mknodat proc fd = %v, want ENOTDIR", err)
		}
		pf.Close()
		if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, pfd, mustCStr("user.k"), &val, 1, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fsetxattr closed proc fd = %v, want EBADF", err)
		}
		if _, err := rawXattrGet(syscall.SYS_FGETXATTR, nil, pfd, mustCStr("user.k"), &buf[0], 8); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fgetxattr closed proc fd = %v, want EBADF", err)
		}
		if _, err := rawXattrList(syscall.SYS_FLISTXATTR, nil, pfd, &buf[0], 8); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("flistxattr closed proc fd = %v, want EBADF", err)
		}
		if err := rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, pfd, mustCStr("user.k")); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fremovexattr closed proc fd = %v, want EBADF", err)
		}
		if err := rawMknodAt(pfd, mustCStr("rel"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("mknodat closed proc fd = %v, want EBADF", err)
		}

		// Unlinked directory FD -> ENOENT on mknodat; disconnected backend mount -> ENOTCONN on xattrs and mknodat.
		if err := os.Mkdir("/tmp/dead_dir", 0o755); err != nil {
			t.Fatalf("mkdir dead_dir: %v", err)
		}
		deadDirF, err := os.Open("/tmp/dead_dir")
		if err != nil {
			t.Fatalf("open dead_dir: %v", err)
		}
		deadFD := int(deadDirF.Fd())
		if err := os.Remove("/tmp/dead_dir"); err != nil {
			t.Fatalf("remove dead_dir: %v", err)
		}
		if err := rawMknodAt(deadFD, mustCStr("child"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("mknodat dead dirfd = %v, want ENOENT", err)
		}
		deadDirF.Close()

		disconnected := false
		if err := os.Mkdir("/tmp/fuse_mp", 0o755); err != nil {
			t.Fatalf("mkdir fuse_mp: %v", err)
		}
		if err := os.DSTAttachTestBackendMount("/tmp/fuse_mp", os.DSTTestMountBackendHooks{
			Disconnected: func() bool { return disconnected },
		}); err != nil {
			t.Fatalf("attach backend mount: %v", err)
		}
		mpF, err := os.Open("/tmp/fuse_mp")
		if err != nil {
			t.Fatalf("open fuse_mp: %v", err)
		}
		mpFD := int(mpF.Fd())
		disconnected = true
		if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/tmp/fuse_mp"), 0, mustCStr("user.k"), &val, 1, 0); !errors.Is(err, syscall.ENOTCONN) {
			t.Fatalf("setxattr disconnected = %v, want ENOTCONN", err)
		}
		if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, mpFD, mustCStr("user.k"), &val, 1, 0); !errors.Is(err, syscall.ENOTCONN) {
			t.Fatalf("fsetxattr disconnected = %v, want ENOTCONN", err)
		}
		if _, err := rawXattrGet(syscall.SYS_FGETXATTR, nil, mpFD, mustCStr("user.k"), &buf[0], 8); !errors.Is(err, syscall.ENOTCONN) {
			t.Fatalf("fgetxattr disconnected = %v, want ENOTCONN", err)
		}
		if _, err := rawXattrList(syscall.SYS_FLISTXATTR, nil, mpFD, &buf[0], 8); !errors.Is(err, syscall.ENOTCONN) {
			t.Fatalf("flistxattr disconnected = %v, want ENOTCONN", err)
		}
		if err := rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, mpFD, mustCStr("user.k")); !errors.Is(err, syscall.ENOTCONN) {
			t.Fatalf("fremovexattr disconnected = %v, want ENOTCONN", err)
		}
		if err := rawMknodAt(mpFD, mustCStr("child"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.ENOTCONN) {
			t.Fatalf("mknodat disconnected dirfd = %v, want ENOTCONN", err)
		}
		mpF.Close()

		// Host FDs and sentinel ^uintptr(0) traps hit dstSyscallRefuse across raw dispatch.
		for _, fn := range []func(){
			func() { _ = rawXattrSet(syscall.SYS_FSETXATTR, nil, 3, mustCStr("user.k"), &val, 1, 0) },
			func() { _, _ = rawXattrGet(syscall.SYS_FGETXATTR, nil, 3, mustCStr("user.k"), &buf[0], 8) },
			func() { _, _ = rawXattrList(syscall.SYS_FLISTXATTR, nil, 3, &buf[0], 8) },
			func() { _ = rawXattrRemove(syscall.SYS_FREMOVEXATTR, nil, 3, mustCStr("user.k")) },
			func() { _ = rawMknodAt(3, mustCStr("rel"), syscall.S_IFIFO|0o600, 0) },
			func() { _, _, _ = syscall.Syscall(^uintptr(0), 0, 0, 0) },
			func() { _, _, _ = syscall.Syscall6(^uintptr(0), 0, 0, 0, 0, 0, 0) },
		} {
			panicked := false
			func() {
				defer func() {
					if r := recover(); r != nil {
						panicked = true
					}
				}()
				fn()
			}()
			if !panicked {
				t.Fatal("expected host-fd raw xattr/mknodat call to panic at the syscall fence")
			}
		}
	})
}

func TestDSTXattrAndSpecialNodeDurabilityHostFSAndFaults(t *testing.T) {
	// 1. Durability monotonicity: setxattr, removexattr, fdatasync, and O_DSYNC leave syncedXattrs untouched;
	// File.Sync, fsync, O_SYNC (>0B), and directory Sync commit syncedXattrs; reboot does not alias maps!
	for _, tear := range []bool{false, true} {
		t.Run(fmt.Sprintf("tear=%v", tear), func(t *testing.T) {
			simulation.RunWith(42, simulation.Options{CrashTear: tear}, func() {
				var backedBefore int
				simulation.Host("h1", func() {
					backedBefore = os.DSTBackedNodeCount()
					f, err := os.OpenFile("/tmp/dur", os.O_RDWR|os.O_CREATE, 0o644)
					if err != nil {
						t.Fatalf("create: %v", err)
					}
					if _, err := f.Write([]byte("v1")); err != nil {
						t.Fatalf("write: %v", err)
					}
					v1 := []byte("durable-val")
					if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, int(f.Fd()), mustCStr("user.keep"), &v1[0], uintptr(len(v1)), 0); err != nil {
						t.Fatalf("fsetxattr: %v", err)
					}

					// Before sync, syncedXattrs is empty; fdatasync commits data only, NOT xattrs!
					curX, synX, ok := os.DSTFSNodeXattrs("/tmp/dur")
					if !ok || curX["user.keep"] != "durable-val" || len(synX) != 0 {
						t.Fatalf("pre-sync xattrs: cur=%v synced=%v ok=%v", curX, synX, ok)
					}
					if err := syscall.Fdatasync(int(f.Fd())); err != nil {
						t.Fatalf("fdatasync: %v", err)
					}
					_, synX, _ = os.DSTFSNodeXattrs("/tmp/dur")
					if len(synX) != 0 {
						t.Fatalf("fdatasync unexpectedly committed xattrs: %v", synX)
					}

					// File.Sync commits syncedXattrs.
					if err := f.Sync(); err != nil {
						t.Fatalf("sync: %v", err)
					}
					_, synX, _ = os.DSTFSNodeXattrs("/tmp/dur")
					if synX["user.keep"] != "durable-val" {
						t.Fatalf("post-sync syncedXattrs = %v", synX)
					}
					f.Close()

					// O_DSYNC write also leaves unsynced xattr changes uncommitted, whereas O_SYNC write commits them.
					dsf, err := os.OpenFile("/tmp/dur", os.O_WRONLY|syscall.O_DSYNC, 0)
					if err != nil {
						t.Fatalf("open O_DSYNC: %v", err)
					}
					v2 := []byte("unsynced-val")
					if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/tmp/dur"), 0, mustCStr("user.ephem"), &v2[0], uintptr(len(v2)), 0); err != nil {
						t.Fatalf("setxattr ephem: %v", err)
					}
					if _, err := dsf.Write([]byte("v2")); err != nil {
						t.Fatalf("O_DSYNC write: %v", err)
					}
					dsf.Close()
					_, synX, _ = os.DSTFSNodeXattrs("/tmp/dur")
					if _, committed := synX["user.ephem"]; committed {
						t.Fatalf("O_DSYNC write unexpectedly committed xattrs: %v", synX)
					}

					// Directory xattrs + special nodes (S_IFIFO and S_IFSOCK) allocate zero memfds!
					if err := syscall.Mkfifo("/tmp/dur_fifo", 0o640); err != nil {
						t.Fatalf("mkfifo: %v", err)
					}
					if err := syscall.Mknod("/tmp/dur_sock", syscall.S_IFSOCK|0o600, 0); err != nil {
						t.Fatalf("mknod sock: %v", err)
					}
					if got := os.DSTBackedNodeCount(); got != backedBefore+1 {
						t.Fatalf("special nodes allocated memfd page caches: backed=%d, want %d", got, backedBefore+1)
					}
					dirVal := []byte("dir-meta")
					if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/tmp"), 0, mustCStr("user.dirmeta"), &dirVal[0], uintptr(len(dirVal)), 0); err != nil {
						t.Fatalf("setxattr /tmp: %v", err)
					}
					tmpDir, err := os.Open("/tmp")
					if err != nil {
						t.Fatalf("open /tmp: %v", err)
					}
					if err := tmpDir.Sync(); err != nil {
						t.Fatalf("sync /tmp: %v", err)
					}
					tmpDir.Close()

					// Unsynced removal of user.keep and unsynced special node (when !tear) revert on CrashHost.
					if err := rawXattrRemove(syscall.SYS_REMOVEXATTR, mustCStr("/tmp/dur"), 0, mustCStr("user.keep")); err != nil {
						t.Fatalf("removexattr user.keep: %v", err)
					}
					if !tear {
						if err := syscall.Mkfifo("/tmp/unsynced_fifo", 0o600); err != nil {
							t.Fatalf("mkfifo unsynced: %v", err)
						}
					}
				})

				// Inspect special nodes via HostFS while offline/online!
				hfs := simulation.HostFS("h1")
				for _, rel := range []struct {
					name string
					mode fs.FileMode
				}{
					{"tmp/dur_fifo", fs.ModeNamedPipe | 0o640},
					{"tmp/dur_sock", fs.ModeSocket | 0o600},
				} {
					fi, err := fs.Stat(hfs, rel.name)
					if err != nil || fi.Mode() != rel.mode || fi.Size() != 0 {
						t.Fatalf("HostFS Stat(%s) = (%v, %v), want mode %v size 0", rel.name, fi, err, rel.mode)
					}
					hf, err := hfs.Open(rel.name)
					if err != nil {
						t.Fatalf("HostFS Open(%s): %v", rel.name, err)
					}
					var b [4]byte
					if n, rerr := hf.Read(b[:]); n != 0 || rerr != io.EOF {
						t.Fatalf("HostFS Read(%s) = (%d, %v), want (0, EOF)", rel.name, n, rerr)
					}
					hf.Close()
				}

				// CrashHost #1: user.keep and user.dirmeta survive, user.ephem disappears, synced special nodes survive!
				simulation.CrashHost("h1")
				simulation.Host("h1", func() {
					var buf [32]byte
					n, err := rawXattrGet(syscall.SYS_GETXATTR, mustCStr("/tmp/dur"), 0, mustCStr("user.keep"), &buf[0], uintptr(len(buf)))
					if err != nil || string(buf[:n]) != "durable-val" {
						t.Fatalf("post-crash1 user.keep = (%q, %v), want durable-val", buf[:n], err)
					}
					if _, err := rawXattrGet(syscall.SYS_GETXATTR, mustCStr("/tmp/dur"), 0, mustCStr("user.ephem"), &buf[0], uintptr(len(buf))); !errors.Is(err, syscall.ENODATA) {
						t.Fatalf("post-crash1 user.ephem = %v, want ENODATA", err)
					}
					n, err = rawXattrGet(syscall.SYS_GETXATTR, mustCStr("/tmp"), 0, mustCStr("user.dirmeta"), &buf[0], uintptr(len(buf)))
					if err != nil || string(buf[:n]) != "dir-meta" {
						t.Fatalf("post-crash1 /tmp user.dirmeta = (%q, %v)", buf[:n], err)
					}
					if fi, err := os.Lstat("/tmp/dur_fifo"); err != nil || fi.Mode() != os.ModeNamedPipe|0o640 {
						t.Fatalf("post-crash1 dur_fifo = (%v, %v)", fi, err)
					}
					if fi, err := os.Lstat("/tmp/dur_sock"); err != nil || fi.Mode() != os.ModeSocket|0o600 {
						t.Fatalf("post-crash1 dur_sock = (%v, %v)", fi, err)
					}
					if !tear {
						if _, err := os.Lstat("/tmp/unsynced_fifo"); !errors.Is(err, syscall.ENOENT) {
							t.Fatalf("post-crash1 unsynced_fifo = %v, want ENOENT", err)
						}
					}
					// Mutate live xattr WITHOUT sync, then crash a second time to verify dstRestoreNodeLocked cloned syncedXattrs!
					mut := []byte("corrupt-if-aliased")
					if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/tmp/dur"), 0, mustCStr("user.keep"), &mut[0], uintptr(len(mut)), 0); err != nil {
						t.Fatalf("post-crash1 mutate: %v", err)
					}
				})

				simulation.CrashHost("h1")
				simulation.Host("h1", func() {
					var buf [32]byte
					n, err := rawXattrGet(syscall.SYS_GETXATTR, mustCStr("/tmp/dur"), 0, mustCStr("user.keep"), &buf[0], uintptr(len(buf)))
					if err != nil || string(buf[:n]) != "durable-val" {
						t.Fatalf("post-crash2 user.keep = (%q, %v), want durable-val (map aliased!)", buf[:n], err)
					}
					// Overwrite a >32-byte xattr key (> slicebytetostring tmpBuf) from one goroutine
					// and read keys from an unsynchronized peer goroutine + post-CrashHost reboot
					// under -race to verify kernel string cloning on existing-key SwissTable updates.
					longKey := "user." + strings.Repeat("k", 64)
					vInit := []byte("v0")
					if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/tmp/dur"), 0, mustCStr(longKey), &vInit[0], 2, testXattrCreate); err != nil {
						t.Fatalf("create long xattr: %v", err)
					}
					doneW := make(chan struct{})
					doneR := make(chan struct{})
					go func() {
						defer close(doneW)
						freshKey := append([]byte(longKey), 0)
						vNext := []byte("v1")
						_ = rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/tmp/dur"), 0, &freshKey[0], &vNext[0], 2, testXattrReplace)
						if df, oerr := os.OpenFile("/tmp/dur", os.O_RDWR, 0); oerr == nil {
							_ = df.Sync()
							_ = df.Close()
						}
					}()
					go func() {
						defer close(doneR)
						runtime.Gosched()
						curX, synX, ok := os.DSTFSNodeXattrs("/tmp/dur")
						if !ok || (curX[longKey] != "v0" && curX[longKey] != "v1") {
							t.Errorf("concurrent DSTFSNodeXattrs cur=%v ok=%v", curX, ok)
						}
						_ = synX[longKey]
					}()
					<-doneW
					<-doneR
				})
				simulation.CrashHost("h1")
				simulation.Host("h1", func() {
					longKey := "user." + strings.Repeat("k", 64)
					curX, synX, ok := os.DSTFSNodeXattrs("/tmp/dur")
					if !ok || curX[longKey] != "v1" || synX[longKey] != "v1" {
						t.Fatalf("post-crash3 longKey cur=%v syn=%v ok=%v", curX, synX, ok)
					}
				})
			})
		})
	}

	// 2. SlowDisk latency (root disk vs tmpfs vs root-disk symlink into tmpfs) and LimitDisk(0) ENOSPC on mknod!
	simulation.Run(7, func() {
		simulation.Host("h1", func() {
			if err := os.Mkdir("/tmp/ram", 0o755); err != nil {
				t.Fatalf("mkdir ram: %v", err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/ram"), mustCStr("tmpfs"), 0, mustCStr("size=64k")); err != nil {
				t.Fatalf("mount tmpfs: %v", err)
			}
			if err := os.Symlink("/tmp/ram", "/tmp/sym_to_ram"); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			simulation.SlowDisk("h1", 25*time.Millisecond)

			// Pure tmpfs mknod, mknodat(dirfd), closed-dirfd mknodat, + setxattr incur 0 disk latency.
			ramDirF, err := os.Open("/tmp/ram")
			if err != nil {
				t.Fatalf("open ram: %v", err)
			}
			ramDirFD := int(ramDirF.Fd())
			t0 := time.Now()
			if err := syscall.Mkfifo("/tmp/ram/fast_fifo", 0o600); err != nil {
				t.Fatalf("tmpfs mkfifo: %v", err)
			}
			if err := rawMknodAt(ramDirFD, mustCStr("fast_via_dirfd"), syscall.S_IFSOCK|0o600, 0); err != nil {
				t.Fatalf("tmpfs mknodat dirfd: %v", err)
			}
			ramDirF.Close()
			if err := rawMknodAt(ramDirFD, mustCStr("bad_dirfd"), syscall.S_IFSOCK|0o600, 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("closed dirfd under SlowDisk = %v, want EBADF", err)
			}
			// Non-directory virtual FDs (proc leaf and regular file) also skip SlowDisk latency and fail ENOTDIR.
			procSlowF, err := os.Open("/proc/self/mounts")
			if err != nil {
				t.Fatalf("open proc under SlowDisk: %v", err)
			}
			if err := rawMknodAt(int(procSlowF.Fd()), mustCStr("rel"), syscall.S_IFSOCK|0o600, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("proc dirfd under SlowDisk = %v, want ENOTDIR", err)
			}
			procSlowF.Close()
			if err := os.WriteFile("/tmp/ram/reg", []byte("x"), 0o600); err != nil {
				t.Fatalf("write ram/reg: %v", err)
			}
			regSlowF, err := os.Open("/tmp/ram/reg")
			if err != nil {
				t.Fatalf("open ram/reg: %v", err)
			}
			if err := rawMknodAt(int(regSlowF.Fd()), mustCStr("rel"), syscall.S_IFSOCK|0o600, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("reg dirfd under SlowDisk = %v, want ENOTDIR", err)
			}
			regSlowF.Close()
			v := byte('1')
			if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr("/tmp/ram"), 0, mustCStr("user.fast"), &v, 1, 0); err != nil {
				t.Fatalf("tmpfs setxattr: %v", err)
			}
			if got := time.Since(t0); got != 0 {
				t.Fatalf("tmpfs ops incurred disk latency %s, want 0", got)
			}

			// Root-disk relative AT_FDCWD mknod and root-disk symlink traversal into tmpfs each incur 25ms SlowDisk latency!
			if err := os.Chdir("/tmp"); err != nil {
				t.Fatalf("chdir /tmp: %v", err)
			}
			t1 := time.Now()
			if err := syscall.Mkfifo("disk_rel_cwd_fifo", 0o600); err != nil {
				t.Fatalf("disk rel mkfifo: %v", err)
			}
			if got := time.Since(t1); got != 25*time.Millisecond {
				t.Fatalf("disk rel mkfifo latency = %s, want 25ms", got)
			}
			t2 := time.Now()
			if err := syscall.Mkfifo("sym_to_ram/via_disk_sym", 0o600); err != nil {
				t.Fatalf("disk-symlink mkfifo: %v", err)
			}
			if got := time.Since(t2); got != 25*time.Millisecond {
				t.Fatalf("disk-symlink mkfifo latency = %s, want 25ms", got)
			}
			// Root-disk dirfd closed concurrently while mknodat sleeps in SlowDisk preflight fails cleanly with EBADF under -race.
			diskDirF, err := os.Open("/tmp")
			if err != nil {
				t.Fatalf("open /tmp under SlowDisk: %v", err)
			}
			diskDirFD := int(diskDirF.Fd())
			closeMidSleepDone := make(chan struct{})
			go func() {
				defer close(closeMidSleepDone)
				time.Sleep(10 * time.Millisecond)
				_ = diskDirF.Close()
			}()
			if err := rawMknodAt(diskDirFD, mustCStr("closed_during_slowdisk"), syscall.S_IFSOCK|0o600, 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("mknodat dirfd closed mid-SlowDisk = %v, want EBADF", err)
			}
			<-closeMidSleepDone
			simulation.UnslowDisk("h1")

			// Sub-mount MAP_SHARED mapping held across closed *os.File by an exiting Process keeps tmpfs busy until Process exit!
			if err := os.WriteFile("/tmp/ram/mapped", make([]byte, 4096), 0o644); err != nil {
				t.Fatalf("write ram/mapped: %v", err)
			}
			doneMapProc := make(chan struct{})
			mappedReady := make(chan struct{})
			allowExit := make(chan struct{})
			go func() {
				defer close(doneMapProc)
				simulation.Process("submnt-mapper", func() {
					mf, merr := os.Open("/tmp/ram/mapped")
					if merr != nil {
						t.Errorf("open ram/mapped: %v", merr)
						close(mappedReady)
						return
					}
					_, merr = syscall.Mmap(int(mf.Fd()), 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED)
					_ = mf.Close()
					if merr != nil {
						t.Errorf("mmap ram/mapped: %v", merr)
					}
					close(mappedReady)
					<-allowExit
				})
			}()
			<-mappedReady
			if uerr := rawUmount2Call(mustCStr("/tmp/ram"), 0); !errors.Is(uerr, syscall.EBUSY) {
				t.Fatalf("umount submount with live proc mapping = %v, want EBUSY", uerr)
			}
			close(allowExit)
			<-doneMapProc
			if err := os.Chdir("/"); err != nil {
				t.Fatalf("chdir /: %v", err)
			}
			if uerr := rawUmount2Call(mustCStr("/tmp/ram"), 0); uerr != nil {
				t.Fatalf("umount submount after mapper proc exit = %v, want nil", uerr)
			}

			// Full root disk rejects mknod with ENOSPC.
			simulation.LimitDisk("h1", 0)
			if err := syscall.Mkfifo("/tmp/full_fifo", 0o600); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("full-disk mkfifo = %v, want ENOSPC", err)
			}
		})
	})
}

func TestDSTXattrAndMknodExploreDPOR(t *testing.T) {
	sharedCStr := mustCStr("/tmp/shared")
	attrCStr := mustCStr("user.v")
	initVal := []byte("old")
	nextVal := []byte("new-val")

	// 1. Concurrent fsetxattr vs fgetxattr across distinct open descriptors to one inode explores both orderings cleanly.
	var sawOld, sawNew atomic.Bool
	simulation.ExploreTest(t, 11, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.WriteFile("/tmp/shared", []byte("x"), 0o644); err != nil {
			return err
		}
		if err := rawXattrSet(syscall.SYS_SETXATTR, sharedCStr, 0, attrCStr, &initVal[0], 3, 0); err != nil {
			return err
		}
		f1, err := os.OpenFile("/tmp/shared", os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer f1.Close()
		f2, err := os.OpenFile("/tmp/shared", os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer f2.Close()
		fd1, fd2 := int(f1.Fd()), int(f2.Fd())

		start := make(chan struct{})
		done1 := make(chan struct{})
		done2 := make(chan struct{})
		var setErr, getErr error
		var got string
		go func() {
			defer close(done1)
			<-start
			setErr = rawXattrSet(syscall.SYS_FSETXATTR, nil, fd1, attrCStr, &nextVal[0], uintptr(len(nextVal)), 0)
		}()
		go func() {
			defer close(done2)
			<-start
			var buf [16]byte
			n, err := rawXattrGet(syscall.SYS_FGETXATTR, nil, fd2, attrCStr, &buf[0], uintptr(len(buf)))
			getErr = err
			if err == nil {
				got = string(buf[:n])
			}
		}()
		synctest.Wait()
		close(start)
		<-done1
		<-done2
		if setErr != nil {
			return setErr
		}
		if getErr != nil {
			return getErr
		}
		switch got {
		case "old":
			sawOld.Store(true)
		case "new-val":
			sawNew.Store(true)
		default:
			return fmt.Errorf("torn xattr value %q", got)
		}
		return nil
	})
	if !sawOld.Load() || !sawNew.Load() {
		t.Fatalf("DPOR failed to explore both xattr orderings: sawOld=%v sawNew=%v", sawOld.Load(), sawNew.Load())
	}

	// 2a. mknodat(dirfd) racing concurrent Close(dirfd) explores both creation and EBADF cleanly.
	relSockCStr := mustCStr("race_sock")
	var sawMknodOK, sawEBADF atomic.Bool
	simulation.ExploreTest(t, 19, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		d, err := os.Open("/tmp")
		if err != nil {
			return err
		}
		dfd := int(d.Fd())
		start := make(chan struct{})
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		var merr error
		go func() {
			defer close(d1)
			<-start
			merr = rawMknodAt(dfd, relSockCStr, syscall.S_IFSOCK|0o600, 0)
		}()
		go func() {
			defer close(d2)
			<-start
			_ = d.Close()
		}()
		synctest.Wait()
		close(start)
		<-d1
		<-d2
		switch {
		case merr == nil:
			sawMknodOK.Store(true)
		case errors.Is(merr, syscall.EBADF):
			sawEBADF.Store(true)
		default:
			return fmt.Errorf("unexpected mknodat vs Close err: %v", merr)
		}
		return nil
	})
	if !sawMknodOK.Load() || !sawEBADF.Load() {
		t.Fatalf("DPOR missed mknodat vs Close outcome: sawOK=%v sawEBADF=%v", sawMknodOK.Load(), sawEBADF.Load())
	}

	// 2b. Multi-process mknodat(dirfd) vs peer mknod explores both winners and EEXIST cleanly.
	absSockCStr := mustCStr("/tmp/race_sock")
	var p1Won, p2Won atomic.Bool
	simulation.ExploreTest(t, 23, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		var e1, e2 error
		done1 := make(chan struct{})
		done2 := make(chan struct{})
		go func() {
			defer close(done1)
			simulation.Process("p1", func() {
				d, err := os.Open("/tmp")
				if err != nil {
					e1 = err
					return
				}
				defer d.Close()
				e1 = rawMknodAt(int(d.Fd()), relSockCStr, syscall.S_IFSOCK|0o600, 0)
			})
		}()
		go func() {
			defer close(done2)
			simulation.Process("p2", func() {
				e2 = rawMknodAt(testATFdCwd, absSockCStr, syscall.S_IFIFO|0o600, 0)
			})
		}()
		<-done1
		<-done2
		switch {
		case e1 == nil && errors.Is(e2, syscall.EEXIST):
			p1Won.Store(true)
		case e2 == nil && errors.Is(e1, syscall.EEXIST):
			p2Won.Store(true)
		default:
			return fmt.Errorf("unexpected multi-process mknod outcomes: p1=%v p2=%v", e1, e2)
		}
		return nil
	})
	if !p1Won.Load() || !p2Won.Load() {
		t.Fatalf("DPOR missed multi-process mknod winner: p1Won=%v p2Won=%v", p1Won.Load(), p2Won.Load())
	}

	// 3. fgetxattr and mknodat on a /proc leaf FD racing concurrent Close() explore both pre-close and EBADF cleanly.
	var sawProcXattrPre, sawProcXattrEBADF atomic.Bool
	var sawProcMknodPre, sawProcMknodEBADF atomic.Bool
	simulation.ExploreTest(t, 29, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		pf, err := os.Open("/proc/self/mounts")
		if err != nil {
			return err
		}
		pfd := int(pf.Fd())
		start := make(chan struct{})
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		var gerr, merr error
		go func() {
			defer close(d1)
			<-start
			_, gerr = rawXattrGet(syscall.SYS_FGETXATTR, nil, pfd, attrCStr, nil, 0)
			merr = rawMknodAt(pfd, relSockCStr, syscall.S_IFSOCK|0o600, 0)
		}()
		go func() {
			defer close(d2)
			<-start
			_ = pf.Close()
		}()
		synctest.Wait()
		close(start)
		<-d1
		<-d2
		switch {
		case errors.Is(gerr, syscall.EOPNOTSUPP):
			sawProcXattrPre.Store(true)
		case errors.Is(gerr, syscall.EBADF):
			sawProcXattrEBADF.Store(true)
		default:
			return fmt.Errorf("unexpected proc fgetxattr vs Close err: %v", gerr)
		}
		switch {
		case errors.Is(merr, syscall.ENOTDIR):
			sawProcMknodPre.Store(true)
		case errors.Is(merr, syscall.EBADF):
			sawProcMknodEBADF.Store(true)
		default:
			return fmt.Errorf("unexpected proc mknodat vs Close err: %v", merr)
		}
		return nil
	})
	if !sawProcXattrPre.Load() || !sawProcXattrEBADF.Load() || !sawProcMknodPre.Load() || !sawProcMknodEBADF.Load() {
		t.Fatalf("DPOR missed proc FD vs Close outcome: xattr=(%v,%v) mknod=(%v,%v)",
			sawProcXattrPre.Load(), sawProcXattrEBADF.Load(), sawProcMknodPre.Load(), sawProcMknodEBADF.Load())
	}

	// 4. Path getxattr/setxattr/removexattr on a 0o000 file racing (*os.File).Chmod(0o600) explores both EACCES and post-Chmod outcomes!
	dacCStr := mustCStr("/tmp/dac_race")
	var sawDACEACCES, sawDACOK atomic.Bool
	simulation.ExploreTest(t, 31, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		fh, err := os.OpenFile("/tmp/dac_race", os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		defer fh.Close()
		if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, int(fh.Fd()), attrCStr, &initVal[0], 3, 0); err != nil {
			return err
		}
		if err := fh.Chmod(0); err != nil {
			return err
		}
		start := make(chan struct{})
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		var gerr error
		go func() {
			defer close(d1)
			<-start
			_, gerr = rawXattrGet(syscall.SYS_GETXATTR, dacCStr, 0, attrCStr, nil, 0)
		}()
		go func() {
			defer close(d2)
			<-start
			_ = fh.Chmod(0o600)
		}()
		synctest.Wait()
		close(start)
		<-d1
		<-d2
		switch {
		case errors.Is(gerr, syscall.EACCES):
			sawDACEACCES.Store(true)
		case gerr == nil:
			sawDACOK.Store(true)
		default:
			return fmt.Errorf("unexpected getxattr vs fchmod err: %v", gerr)
		}
		return nil
	})
	if !sawDACEACCES.Load() || !sawDACOK.Load() {
		t.Fatalf("DPOR missed getxattr EACCES vs fchmod conflict: sawEACCES=%v sawOK=%v", sawDACEACCES.Load(), sawDACOK.Load())
	}

	// 5. Writable root-mount MAP_SHARED held past Close() by exiting p1 racing p2's Close()+MS_REMOUNT|MS_RDONLY on "/" explores both EBUSY and success!
	rootSlashCStr := mustCStr("/")
	roOptCStr := mustCStr("ro")
	rwOptCStr := mustCStr("rw")
	var sawRemountEBUSY, sawRemountOK atomic.Bool
	simulation.ExploreTest(t, 37, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.WriteFile("/tmp/root_wmap", make([]byte, 4096), 0o644); err != nil {
			return err
		}
		ready := make(chan struct{})
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		var remountErr error
		go func() {
			defer close(d1)
			simulation.Process("p1", func() {
				f1, err := os.OpenFile("/tmp/root_wmap", os.O_RDWR, 0)
				if err != nil {
					panic(err)
				}
				if _, err := syscall.Mmap(int(f1.Fd()), 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED); err != nil {
					panic(err)
				}
				_ = f1.Close()
				close(ready)
			})
		}()
		go func() {
			defer close(d2)
			simulation.Process("p2", func() {
				f2, err := os.OpenFile("/tmp/root_wmap", os.O_RDWR, 0)
				if err != nil {
					panic(err)
				}
				<-ready
				_ = f2.Close()
				remountErr = rawMountCall(nil, rootSlashCStr, nil, testMSRemount|syscall.MS_RDONLY, roOptCStr)
				if remountErr == nil {
					if err := rawMountCall(nil, rootSlashCStr, nil, testMSRemount, rwOptCStr); err != nil {
						panic(err)
					}
				}
			})
		}()
		<-d1
		<-d2
		switch {
		case errors.Is(remountErr, syscall.EBUSY):
			sawRemountEBUSY.Store(true)
		case remountErr == nil:
			sawRemountOK.Store(true)
		default:
			return fmt.Errorf("unexpected root MS_REMOUNT|MS_RDONLY err: %v", remountErr)
		}
		return nil
	})
	if !sawRemountEBUSY.Load() || !sawRemountOK.Load() {
		t.Fatalf("DPOR missed root MS_REMOUNT|MS_RDONLY vs exiting MAP_SHARED writer: sawEBUSY=%v sawOK=%v",
			sawRemountEBUSY.Load(), sawRemountOK.Load())
	}

	// 6. (*os.File).Fd() minting virtual FD 1<<30 racing fgetxattr(1<<30) and mknodat(1<<30, ...)
	// explores both outcomes under BOTH goroutine spawn-order polarities (minter-first and consumer-first)!
	const firstVirtualFD = 1 << 30
	for _, consumerFirst := range []bool{false, true} {
		var sawMintENODATA, sawMintEBADF atomic.Bool
		simulation.ExploreTest(t, 41, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var mintedFD int
			var gerr error
			simulation.Host("h", func() {
				if err := os.WriteFile("/tmp/fd_mint", []byte("x"), 0o600); err != nil {
					panic(err)
				}
				fh, err := os.Open("/tmp/fd_mint")
				if err != nil {
					panic(err)
				}
				defer fh.Close()
				simulation.Process("peer", func() {
					start := make(chan struct{})
					d1 := make(chan struct{})
					d2 := make(chan struct{})
					runMinter := func() {
						defer close(d1)
						<-start
						mintedFD = int(fh.Fd())
					}
					runConsumer := func() {
						defer close(d2)
						<-start
						_, gerr = rawXattrGet(syscall.SYS_FGETXATTR, nil, firstVirtualFD, attrCStr, nil, 0)
					}
					if consumerFirst {
						go runConsumer()
						go runMinter()
					} else {
						go runMinter()
						go runConsumer()
					}
					synctest.Wait()
					close(start)
					<-d1
					<-d2
				})
			})
			if mintedFD != firstVirtualFD {
				return fmt.Errorf("minted virtual FD = %d, want %d", mintedFD, firstVirtualFD)
			}
			switch {
			case errors.Is(gerr, syscall.ENODATA):
				sawMintENODATA.Store(true)
			case errors.Is(gerr, syscall.EBADF):
				sawMintEBADF.Store(true)
			default:
				return fmt.Errorf("unexpected fgetxattr vs File.Fd err: %v", gerr)
			}
			return nil
		})
		if !sawMintENODATA.Load() || !sawMintEBADF.Load() {
			t.Fatalf("DPOR missed File.Fd() vs fgetxattr outcome (consumerFirst=%v): sawENODATA=%v sawEBADF=%v",
				consumerFirst, sawMintENODATA.Load(), sawMintEBADF.Load())
		}

		var sawMintMknodOK, sawMintMknodEBADF atomic.Bool
		simulation.ExploreTest(t, 43, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var mintedFD int
			var merr error
			simulation.Host("h", func() {
				dh, err := os.Open("/tmp")
				if err != nil {
					panic(err)
				}
				defer dh.Close()
				simulation.Process("peer", func() {
					start := make(chan struct{})
					d1 := make(chan struct{})
					d2 := make(chan struct{})
					runMinter := func() {
						defer close(d1)
						<-start
						mintedFD = int(dh.Fd())
					}
					runConsumer := func() {
						defer close(d2)
						<-start
						merr = rawMknodAt(firstVirtualFD, relSockCStr, syscall.S_IFSOCK|0o600, 0)
					}
					if consumerFirst {
						go runConsumer()
						go runMinter()
					} else {
						go runMinter()
						go runConsumer()
					}
					synctest.Wait()
					close(start)
					<-d1
					<-d2
				})
			})
			if mintedFD != firstVirtualFD {
				return fmt.Errorf("minted dir virtual FD = %d, want %d", mintedFD, firstVirtualFD)
			}
			switch {
			case merr == nil:
				sawMintMknodOK.Store(true)
			case errors.Is(merr, syscall.EBADF):
				sawMintMknodEBADF.Store(true)
			default:
				return fmt.Errorf("unexpected mknodat vs File.Fd err: %v", merr)
			}
			return nil
		})
		if !sawMintMknodOK.Load() || !sawMintMknodEBADF.Load() {
			t.Fatalf("DPOR missed File.Fd() vs mknodat outcome (consumerFirst=%v): sawOK=%v sawEBADF=%v",
				consumerFirst, sawMintMknodOK.Load(), sawMintMknodEBADF.Load())
		}
	}

	// 7. Unified dstFDLookup explores File.Fd() vs syscall.Fstat(1<<30) under both spawn-order polarities,
	// plus pre-coarseOp argument validation (syscall.Pread(-1) -> EINVAL) racing fh.Close() (-> EBADF).
	for _, consumerFirst := range []bool{false, true} {
		var sawFstatOK, sawFstatEBADF atomic.Bool
		simulation.ExploreTest(t, 59, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var st syscall.Stat_t
			var serr error
			simulation.Host("h", func() {
				if err := os.WriteFile("/tmp/fd_fstat", []byte("x"), 0o600); err != nil {
					panic(err)
				}
				fh, err := os.Open("/tmp/fd_fstat")
				if err != nil {
					panic(err)
				}
				defer fh.Close()
				simulation.Process("peer", func() {
					start := make(chan struct{})
					d1 := make(chan struct{})
					d2 := make(chan struct{})
					runMinter := func() {
						defer close(d1)
						<-start
						_ = fh.Fd()
					}
					runConsumer := func() {
						defer close(d2)
						<-start
						serr = syscall.Fstat(firstVirtualFD, &st)
					}
					if consumerFirst {
						go runConsumer()
						go runMinter()
					} else {
						go runMinter()
						go runConsumer()
					}
					synctest.Wait()
					close(start)
					<-d1
					<-d2
				})
			})
			switch {
			case serr == nil:
				sawFstatOK.Store(true)
			case errors.Is(serr, syscall.EBADF):
				sawFstatEBADF.Store(true)
			default:
				return fmt.Errorf("unexpected Fstat vs File.Fd err: %v", serr)
			}
			return nil
		})
		if !sawFstatOK.Load() || !sawFstatEBADF.Load() {
			t.Fatalf("DPOR missed File.Fd() vs Fstat outcome (consumerFirst=%v): sawOK=%v sawEBADF=%v",
				consumerFirst, sawFstatOK.Load(), sawFstatEBADF.Load())
		}
	}

	var sawSeekEINVAL, sawSeekEBADF atomic.Bool
	simulation.ExploreTest(t, 61, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.WriteFile("/tmp/fd_pread_val", []byte("x"), 0o600); err != nil {
			return err
		}
		fh, err := os.Open("/tmp/fd_pread_val")
		if err != nil {
			return err
		}
		fd := int(fh.Fd())
		start := make(chan struct{})
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		var serr error
		go func() {
			defer close(d1)
			<-start
			_, serr = syscall.Seek(fd, 0, 99)
		}()
		go func() {
			defer close(d2)
			<-start
			_ = fh.Close()
		}()
		synctest.Wait()
		close(start)
		<-d1
		<-d2
		switch {
		case errors.Is(serr, syscall.EINVAL):
			sawSeekEINVAL.Store(true)
		case errors.Is(serr, syscall.EBADF):
			sawSeekEBADF.Store(true)
		default:
			return fmt.Errorf("unexpected Seek(99) vs Close err: %v", serr)
		}
		return nil
	})
	if !sawSeekEINVAL.Load() || !sawSeekEBADF.Load() {
		t.Fatalf("DPOR missed Seek(99) validation vs Close() outcome: sawEINVAL=%v sawEBADF=%v",
			sawSeekEINVAL.Load(), sawSeekEBADF.Load())
	}

	// 8. Virtual-FD syscalls (syscall.Fstat / syscall.Pread) racing fh.Close() take a single
	// scheduling transition per syscall (exploring the exact 2 schedules without a 3rd mid-fdget phantom).
	if runtime.Compiler == "gc" {
		var sawSingleFstatOK, sawSingleFstatEBADF atomic.Bool
		res := simulation.ExploreWith(67, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 16,
		}, func() error {
			if err := os.WriteFile("/tmp/fd_single_step", []byte("x"), 0o600); err != nil {
				return err
			}
			fh, err := os.Open("/tmp/fd_single_step")
			if err != nil {
				return err
			}
			fd := int(fh.Fd())
			start := make(chan struct{})
			d1 := make(chan struct{})
			d2 := make(chan struct{})
			var st syscall.Stat_t
			var serr error
			go func() {
				defer close(d1)
				<-start
				serr = syscall.Fstat(fd, &st)
			}()
			go func() {
				defer close(d2)
				<-start
				_ = fh.Close()
			}()
			synctest.Wait()
			close(start)
			<-d1
			<-d2
			switch {
			case serr == nil:
				sawSingleFstatOK.Store(true)
			case errors.Is(serr, syscall.EBADF):
				sawSingleFstatEBADF.Store(true)
			default:
				return fmt.Errorf("unexpected single-step Fstat vs Close err: %v", serr)
			}
			return nil
		})
		if len(res.Failures) != 0 || !sawSingleFstatOK.Load() || !sawSingleFstatEBADF.Load() {
			t.Fatalf("single-step Fstat vs Close failures=%d sawOK=%v sawEBADF=%v",
				len(res.Failures), sawSingleFstatOK.Load(), sawSingleFstatEBADF.Load())
		}
		// Under non-race DPOR, 1 single-transition Fstat racing 1 Close explores exactly 2 schedules
		// (a double-yielding Fstat explores 3 schedules due to the synthetic mid-fdget gap).
		if !race.Enabled && res.Schedules != 2 {
			t.Fatalf("Fstat vs Close explored %d DPOR schedules, want 2 (no phantom mid-fdget split)", res.Schedules)
		}
	}
}
