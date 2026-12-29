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
	"io/fs"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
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
	testCapSysAdmin   uintptr = 21
	testTmpfsMagic    int64   = 0x01021994
	testExt4Magic     int64   = 0xef53
	testProcMagic     int64   = 0x9fa0
	testFuseMagic     int64   = 0x65735546
	testUmountNoFol   int     = 0x8
	testMntExpire     int     = 0x4
	testMSMgcVal      uintptr = 0xc0ed0000
	testMSNosuid      uintptr = 1 << 1
	testMSNodev       uintptr = 1 << 2
	testMSNoexec      uintptr = 1 << 3
	testMSRemount     uintptr = 1 << 5
	testMSNoatime     uintptr = 1 << 10
	testMSNodiratime  uintptr = 1 << 11
	testMSBind        uintptr = 1 << 12
	testMSRec         uintptr = 1 << 14
	testMSRelatime    uintptr = 1 << 21
	testMSStrictatime uintptr = 1 << 24
)

type mountRow struct {
	Tag   string `json:"tag"`
	Wrap  string `json:"wrap"`
	Op    string `json:"op"`
	Path  string `json:"path"`
	Old   string `json:"old"`
	New   string `json:"new"`
	Inner string `json:"inner"`
	State string `json:"state"`
}

func toMountRow(tag, base string, err error, state string) mountRow {
	v := projectSymErr(base, err)
	r := mountRow{
		Tag:  tag,
		Wrap: v.wrap,
		Op:   v.op,
		Path: v.relPath,
		Old:  v.oldPath,
		New:  v.newPath,
	}
	if v.nilErr {
		r.Wrap = "nil"
		r.State = state
	} else {
		r.Inner = v.inner
	}
	return r
}

func rawMountCall(src *byte, tgt *byte, fstype *byte, flags uintptr, data *byte) error {
	var a1, a2, a3, a5 uintptr
	if src != nil {
		a1 = uintptr(unsafe.Pointer(src))
	}
	if tgt != nil {
		a2 = uintptr(unsafe.Pointer(tgt))
	}
	if fstype != nil {
		a3 = uintptr(unsafe.Pointer(fstype))
	}
	if data != nil {
		a5 = uintptr(unsafe.Pointer(data))
	}
	_, _, e := syscall.Syscall6(syscall.SYS_MOUNT, a1, a2, a3, flags, a5, 0)
	if e != 0 {
		return e
	}
	return nil
}

func rawUmount2Call(tgt *byte, flags int) error {
	var a1 uintptr
	if tgt != nil {
		a1 = uintptr(unsafe.Pointer(tgt))
	}
	_, _, e := syscall.Syscall(syscall.SYS_UMOUNT2, a1, uintptr(flags), 0)
	if e != 0 {
		return e
	}
	return nil
}

func mustCStr(s string) *byte {
	p, err := syscall.BytePtrFromString(s)
	if err != nil {
		panic(err)
	}
	return p
}

type parsedMountInfo struct {
	id         int
	parentID   int
	majorMinor string
	root       string
	mountPoint string
	mntOpts    string
	fstype     string
	source     string
	superOpts  string
}

func parseProcMountinfoUnder(raw, base string) ([]parsedMountInfo, error) {
	var out []parsedMountInfo
	escapedBase := escapeMountPath(base)
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, " ")
		sep := slices.Index(fields, "-")
		if sep < 6 || len(fields) < sep+4 {
			return nil, fmt.Errorf("malformed mountinfo line %q", line)
		}
		mp := fields[4]
		if mp != escapedBase && !strings.HasPrefix(mp, escapedBase+"/") {
			continue
		}
		id, err1 := strconv.Atoi(fields[0])
		pid, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			return nil, fmt.Errorf("bad ids in %q", line)
		}
		relMP := "."
		if mp != escapedBase {
			relMP = strings.TrimPrefix(mp, escapedBase+"/")
		}
		out = append(out, parsedMountInfo{
			id:         id,
			parentID:   pid,
			majorMinor: fields[2],
			root:       fields[3],
			mountPoint: relMP,
			mntOpts:    fields[5],
			fstype:     fields[sep+1],
			source:     fields[sep+2],
			superOpts:  fields[sep+3],
		})
	}
	return out, nil
}

type parsedProcMount struct {
	source     string
	mountPoint string
	fstype     string
	opts       string
}

func parseProcMountsUnder(raw, base string) ([]parsedProcMount, error) {
	var out []parsedProcMount
	escapedBase := escapeMountPath(base)
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, " ")
		if len(fields) != 6 || fields[4] != "0" || fields[5] != "0" {
			return nil, fmt.Errorf("malformed mounts line %q", line)
		}
		mp := fields[1]
		if mp != escapedBase && !strings.HasPrefix(mp, escapedBase+"/") {
			continue
		}
		relMP := "."
		if mp != escapedBase {
			relMP = strings.TrimPrefix(mp, escapedBase+"/")
		}
		out = append(out, parsedProcMount{
			source:     fields[0],
			mountPoint: relMP,
			fstype:     fields[2],
			opts:       fields[3],
		})
	}
	return out, nil
}

func escapeMountPath(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\\' {
			fmt.Fprintf(&b, "\\%03o", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func normalizeMntOpts(opts string) string {
	// Retain all modeled VFS mount option tokens so host extra tokens (like
	// seclabel on SELinux kernels, inode64/huge=advise on host tmpfs, or
	// CLONE_NEWUSER init_user_ns host-runner uid=/gid= formatting) do not create
	// machine-dependent false diffs while every modeled token is compared 1-to-1.
	var kept []string
	for _, tok := range strings.Split(opts, ",") {
		switch {
		case tok == "ro", tok == "rw", tok == "lazytime",
			tok == "nosuid", tok == "nodev", tok == "noexec",
			tok == "noatime", tok == "nodiratime", tok == "relatime",
			strings.HasPrefix(tok, "size="),
			strings.HasPrefix(tok, "nr_inodes="),
			strings.HasPrefix(tok, "mode="):
			kept = append(kept, tok)
		}
	}
	return strings.Join(kept, ",")
}

func encodeLinuxDev(majorMinor string) (uint64, bool) {
	parts := strings.Split(majorMinor, ":")
	if len(parts) != 2 {
		return 0, false
	}
	maj, err1 := strconv.ParseUint(parts[0], 10, 32)
	min, err2 := strconv.ParseUint(parts[1], 10, 32)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	dev := ((maj & 0x00000fff) << 8) | ((maj & 0xfffff000) << 32) | (min & 0x000000ff) | ((min & 0xffffff00) << 12)
	return dev, true
}

func runMountScenario(baseDir string, rawRename func(oldname, newname string) error) []mountRow {
	var rows []mountRow
	rec := func(tag string, err error) {
		rows = append(rows, toMountRow(tag, baseDir, err, ""))
	}
	recRmAll := func(tag string, err error) {
		// Unrooted os.RemoveAll executes in a single scheduling step in simulation
		// (Op="removeall" vs host internal Op="unlinkat"; documented in
		// fs-removeall-op-name); compare wrapper class and inner errno.
		r := toMountRow(tag, baseDir, err, "")
		r.Op, r.Path = "", ""
		rows = append(rows, r)
	}
	recVal := func(tag, val string, err error) {
		rows = append(rows, toMountRow(tag, baseDir, err, val))
	}
	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}

	must(os.MkdirAll(baseDir, 0o755))
	must(syscall.Mount("base_root", baseDir, "tmpfs", 0, "mode=0755"))
	defer func() { _ = syscall.Unmount(baseDir, syscall.MNT_DETACH) }()

	origCwd, err := os.Getwd()
	must(err)
	must(os.Chdir(baseDir))
	defer func() { _ = os.Chdir(origCwd) }()

	baseSt, err := os.Stat(".")
	must(err)
	baseDev := uint64(baseSt.Sys().(*syscall.Stat_t).Dev)

	// 1. /proc/mounts symlink + /proc/{self,thread-self,<pid>}/{mounts,mountinfo}
	// + tmpfs options, octal escaping, NULL vs empty source, and "ro" data vs MS_RDONLY.
	linkTarget, err := os.Readlink("/proc/mounts")
	recVal("readlink(/proc/mounts)", linkTarget, err)
	_, err = os.Readlink("/proc/self/mountinfo")
	rec("readlink(/proc/self/mountinfo_einval)", err)
	lfiMounts, err := os.Lstat("/proc/mounts")
	if err == nil {
		lst := lfiMounts.Sys().(*syscall.Stat_t)
		recVal("lstat(/proc/mounts)", fmt.Sprintf("symlink=%v size=%d nonSimOwner=%v",
			lfiMounts.Mode()&os.ModeSymlink != 0, lfiMounts.Size(), lst.Uid != 7777 && lst.Gid != 7777), nil)
	} else {
		rec("lstat(/proc/mounts)", err)
	}
	_, err = os.OpenFile("/proc/mounts", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	rec("open(/proc/mounts,O_NOFOLLOW)", err)
	_, err = os.OpenFile("/proc/mounts", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	rec("open(/proc/mounts,O_CREAT|O_EXCL)", err)
	_, err = os.OpenFile("/proc/mounts", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	rec("open(/proc/mounts,O_NOFOLLOW|O_DIRECTORY)", err)
	rec("lchown(/proc/mounts,-1,-1)", os.Lchown("/proc/mounts", -1, -1))
	rec("lchown(/proc/mounts,7777,7777)", os.Lchown("/proc/mounts", 7777, 7777))
	rec("chown(/proc/mounts,-1,-1)", os.Chown("/proc/mounts", -1, -1))

	// VFS symlink chain pointing to /proc/mounts -> self/mounts -> <pid>/mounts (2 procfs hops):
	// 38 VFS hops + 2 procfs hops = 40 (ok); 39 VFS hops + 2 procfs hops = 41 (ELOOP);
	// 40 VFS hops hits ELOOP right on expanding /proc/mounts -> self/mounts!
	must(os.Symlink("/proc/mounts", "pm_hop_1"))
	for i := 2; i <= 40; i++ {
		must(os.Symlink(fmt.Sprintf("pm_hop_%d", i-1), fmt.Sprintf("pm_hop_%d", i)))
	}
	_, err = os.Stat("pm_hop_38")
	rec("stat(38_hops_to_/proc/mounts_ok)", err)
	_, err = os.Stat("pm_hop_39")
	rec("stat(39_hops_to_/proc/mounts_eloop_at_self)", err)
	_, err = os.Stat("pm_hop_40")
	rec("stat(40_hops_to_/proc/mounts_eloop_at_mounts)", err)

	for _, p := range []string{"/proc", "/proc/", "/proc/self", "/proc/self/mountinfo", "/proc/self/mountinfo/", "/proc/999999999"} {
		var pst syscall.Statfs_t
		perr := syscall.Statfs(p, &pst)
		recVal("statfs("+p+")", fmt.Sprintf("type=%#x", int64(pst.Type)), perr)
	}

	must(os.Mkdir("t_def", 0o700))
	must(os.WriteFile("t_def/under", []byte("shadowed"), 0o644))
	rec("mount(t_def)", rawMountCall(nil, mustCStr("t_def"), mustCStr("tmpfs"), 0, nil))
	fiDef, err := os.Stat("t_def")
	if err == nil {
		st := fiDef.Sys().(*syscall.Stat_t)
		recVal("stat(t_def)", fmt.Sprintf("mode=%#o diffDev=%v", fiDef.Mode()&(os.ModePerm|os.ModeSticky), uint64(st.Dev) != baseDev), nil)
	} else {
		rec("stat(t_def)", err)
	}
	_, err = os.Stat("t_def/under")
	rec("stat(t_def/under_shadowed)", err)

	var stfs syscall.Statfs_t
	err = syscall.Statfs("t_def", &stfs)
	recVal("statfs(t_def)", fmt.Sprintf("type=%#x flags=%#x", int64(stfs.Type), int64(stfs.Flags)&0x1fff), err)

	// Escaped source & mountpoint + custom mode + size cap + magic mask + flags.
	escDir := "mp \t\n\\#dir"
	escSrc := "src #1\t\n\\"
	must(os.Mkdir(escDir, 0o755))
	rec("mount(escaped_tmpfs)", syscall.Mount(escSrc, escDir, "tmpfs",
		testMSMgcVal|testMSNosuid|testMSNodev|testMSNoexec|testMSNoatime|testMSNodiratime,
		"mode=0750,size=16k"))
	fiEsc, err := os.Stat(escDir)
	if err == nil {
		recVal("stat(escaped_tmpfs)", fmt.Sprintf("perm=%#o", fiEsc.Mode().Perm()), nil)
	} else {
		rec("stat(escaped_tmpfs)", err)
	}
	err = syscall.Statfs(escDir, &stfs)
	recVal("statfs(escaped_tmpfs)", fmt.Sprintf("blocks=%d flags=%#x", stfs.Blocks, int64(stfs.Flags)&0x1fff), err)
	// 16 KiB = 4 pages: 16 KiB write succeeds, 5th page fails ENOSPC while parent tmpfs remains writable.
	rec("tmpfs_16k_fit", os.WriteFile(escDir+"/blob", bytes.Repeat([]byte("a"), 16*1024), 0o644))
	fOver, err := os.OpenFile(escDir+"/blob", os.O_WRONLY|os.O_APPEND, 0)
	must(err)
	_, werr := fOver.Write(bytes.Repeat([]byte("b"), 4096))
	_ = fOver.Close()
	rec("tmpfs_16k_enospc", werr)
	rec("parent_still_spacious", os.WriteFile("parent_ok", []byte("ok"), 0o644))

	// Empty source "" vs NULL source ("none") and "ro" in data vs MS_RDONLY in flags.
	must(os.Mkdir("t_data_ro", 0o755))
	rec("mount(data=ro,empty_src)", rawMountCall(mustCStr(""), mustCStr("t_data_ro"), mustCStr("tmpfs"), testMSStrictatime, mustCStr("ro,mode=1755")))
	err = syscall.Statfs("t_data_ro", &stfs)
	recVal("statfs(t_data_ro_st_rdonly)", fmt.Sprintf("ro=%v", stfs.Flags&1 != 0), err)
	must(os.Mkdir("t_flag_ro", 0o755))
	rec("mount(MS_RDONLY)", syscall.Mount("rosrc", "t_flag_ro", "tmpfs", syscall.MS_RDONLY, ""))

	pidStr := strconv.Itoa(os.Getpid())
	for _, item := range []struct {
		tag  string
		path string
	}{
		{"/proc/mounts", "/proc/mounts"},
		{"/proc/self/mounts", "/proc/self/mounts"},
		{"/proc/thread-self/mounts", "/proc/thread-self/mounts"},
		{"/proc/<pid>/mounts", "/proc/" + pidStr + "/mounts"},
	} {
		b, rerr := os.ReadFile(item.path)
		if rerr != nil {
			rec("read("+item.tag+")", rerr)
			continue
		}
		pm, perr := parseProcMountsUnder(string(b), baseDir)
		if perr != nil {
			panic(perr)
		}
		var summary []string
		for _, m := range pm {
			summary = append(summary, m.source+"@"+m.mountPoint+":"+m.fstype+":"+normalizeMntOpts(m.opts))
		}
		recVal("parsed("+item.tag+")", strings.Join(summary, "|"), nil)
	}

	for _, item := range []struct {
		tag  string
		path string
	}{
		{"/proc/self/mountinfo", "/proc/self/mountinfo"},
		{"/proc/thread-self/mountinfo", "/proc/thread-self/mountinfo"},
		{"/proc/<pid>/mountinfo", "/proc/" + pidStr + "/mountinfo"},
	} {
		b, rerr := os.ReadFile(item.path)
		if rerr != nil {
			rec("read("+item.tag+")", rerr)
			continue
		}
		mi, perr := parseProcMountinfoUnder(string(b), baseDir)
		if perr != nil {
			panic(perr)
		}
		idByMP := make(map[string]int, len(mi))
		for _, m := range mi {
			idByMP[m.mountPoint] = m.id
		}
		var summary []string
		for _, m := range mi {
			devEnc, ok := encodeLinuxDev(m.majorMinor)
			parentMatch := m.mountPoint == "." || m.parentID == idByMP["."]
			summary = append(summary, fmt.Sprintf("mp=%s pOk=%v devOk=%v root=%s mnt=%s fs=%s src=%s sb=%s",
				m.mountPoint, parentMatch, ok && devEnc != 0, m.root,
				normalizeMntOpts(m.mntOpts), m.fstype, m.source, normalizeMntOpts(m.superOpts)))
		}
		recVal("parsed("+item.tag+")", strings.Join(summary, "|"), nil)
	}

	// Verify major:minor in mountinfo matches Stat_t.Dev on t_def.
	miBytes, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	miList, err := parseProcMountinfoUnder(string(miBytes), baseDir)
	must(err)
	for _, m := range miList {
		if m.mountPoint == "t_def" {
			devEnc, _ := encodeLinuxDev(m.majorMinor)
			st := fiDef.Sys().(*syscall.Stat_t)
			recVal("mountinfo_dev_matches_stat(t_def)", fmt.Sprintf("%v", devEnc == uint64(st.Dev)), nil)
		}
	}

	// 2. Stacked mounts & upward ".." crossing.
	must(os.Mkdir("stack_mp", 0o755))
	must(os.WriteFile("stack_mp/layer0", []byte("L0"), 0o644))
	must(syscall.Mount("s1", "stack_mp", "tmpfs", 0, ""))
	must(os.WriteFile("stack_mp/layer1", []byte("L1"), 0o644))
	must(syscall.Mount("s2", "stack_mp", "tmpfs", 0, ""))
	must(os.WriteFile("stack_mp/layer2", []byte("L2"), 0o644))

	_, err = os.Stat("stack_mp/layer2")
	rec("stack_top_L2", err)
	_, err = os.Stat("stack_mp/layer1")
	rec("stack_top_hides_L1", err)
	bParent, err := os.ReadFile("stack_mp/../parent_ok")
	recVal("stack_dotdot_to_base", string(bParent), err)
	rec("umount_stack_s2", syscall.Unmount("stack_mp", 0))
	bL1, err := os.ReadFile("stack_mp/layer1")
	recVal("stack_after_s2_sees_L1", string(bL1), err)
	rec("umount_stack_s1", syscall.Unmount("stack_mp", 0))
	bL0, err := os.ReadFile("stack_mp/layer0")
	recVal("stack_after_s1_sees_L0", string(bL0), err)

	// 3. MS_BIND (directory & non-directory file) and MS_BIND | MS_REC (including self-bind).
	must(os.MkdirAll("src_tree/child_mp", 0o755))
	must(os.WriteFile("src_tree/top.txt", []byte("top"), 0o644))
	must(syscall.Mount("sub_tmp", "src_tree/child_mp", "tmpfs", 0, ""))
	must(os.WriteFile("src_tree/child_mp/sub.txt", []byte("sub"), 0o644))

	must(os.Mkdir("bind_nonrec", 0o755))
	// Initial MS_BIND | MS_RDONLY ignores MS_RDONLY and inherits writable source flags.
	rec("mount(bind_nonrec_with_ignored_rdonly)", syscall.Mount("src_tree", "bind_nonrec", "", testMSBind|syscall.MS_RDONLY, ""))
	rec("write_through_bind_nonrec", os.WriteFile("bind_nonrec/via_bind.txt", []byte("shared"), 0o644))
	bShared, err := os.ReadFile("src_tree/via_bind.txt")
	recVal("read_src_after_bind_write", string(bShared), err)
	_, err = os.Stat("bind_nonrec/child_mp/sub.txt")
	rec("bind_nonrec_does_not_copy_submount", err)
	fiSrc, err1 := os.Stat("src_tree/top.txt")
	fiBind, err2 := os.Stat("bind_nonrec/top.txt")
	must(err1)
	must(err2)
	recVal("bind_same_file", fmt.Sprintf("%v", os.SameFile(fiSrc, fiBind)), nil)

	// Check mountinfo root column for subdirectory bind mount ("/src_tree").
	miBytes, err = os.ReadFile("/proc/self/mountinfo")
	must(err)
	miList, err = parseProcMountinfoUnder(string(miBytes), baseDir)
	must(err)
	for _, m := range miList {
		if m.mountPoint == "bind_nonrec" {
			recVal("mountinfo_root(bind_nonrec)", m.root, nil)
		}
	}

	must(os.Mkdir("bind_rec", 0o755))
	rec("mount(bind_rec)", syscall.Mount("src_tree", "bind_rec", "", testMSBind|testMSRec, ""))
	bRecSub, err := os.ReadFile("bind_rec/child_mp/sub.txt")
	recVal("bind_rec_copies_submount", string(bRecSub), err)

	// Self-bind (ancestor bound onto its own descendant with MS_BIND | MS_REC).
	must(os.MkdirAll("self_bind/sub_mp", 0o755))
	must(os.Mkdir("self_bind/target", 0o755))
	must(syscall.Mount("self_sub", "self_bind/sub_mp", "tmpfs", 0, ""))
	must(os.WriteFile("self_bind/sub_mp/leaf", []byte("self"), 0o644))
	rec("mount(self_bind_rec)", syscall.Mount("self_bind", "self_bind/target", "", testMSBind|testMSRec, ""))
	bSelf, err := os.ReadFile("self_bind/target/sub_mp/leaf")
	recVal("self_bind_rec_leaf", string(bSelf), err)
	rec("umount(self_bind/target_lazy)", syscall.Unmount("self_bind/target", syscall.MNT_DETACH))

	// File bind mount + type-mismatch refusals + post-unmount unlink/rename of former file mountpoint.
	must(os.WriteFile("f_src", []byte("orig"), 0o644))
	must(os.WriteFile("f_mp", []byte("shadow"), 0o644))
	must(os.WriteFile("f_mp2", []byte("shadow2"), 0o644))
	rec("bind(dir_onto_file)", syscall.Mount("src_tree", "f_mp", "", testMSBind, ""))
	rec("bind(file_onto_dir)", syscall.Mount("f_src", "bind_nonrec", "", testMSBind, ""))
	rec("bind(empty_src)", syscall.Mount("", "f_mp", "", testMSBind, ""))
	rec("bind(file_onto_file)", syscall.Mount("f_src", "f_mp", "", testMSBind, ""))
	rec("bind(file_onto_file2)", syscall.Mount("f_src", "f_mp2", "", testMSBind, ""))
	fBindWrite, err := os.OpenFile("f_mp", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	must(err)
	_, _ = fBindWrite.Write([]byte("updated"))
	_ = fBindWrite.Close()
	bFSrc, err := os.ReadFile("f_src")
	recVal("file_bind_updated_src", string(bFSrc), err)
	rec("remove_mounted_file", os.Remove("f_mp"))
	recRmAll("removeall_mounted_file", os.RemoveAll("f_mp"))
	rec("umount_file_bind1", syscall.Unmount("f_mp", 0))
	rec("remove_unmounted_file_mp", os.Remove("f_mp"))
	rec("umount_file_bind2", syscall.Unmount("f_mp2", 0))
	rec("rename_unmounted_file_mp2", os.Rename("f_mp2", "f_mp2_moved"))

	// 4. Superblock MS_REMOUNT vs per-mount MS_BIND | MS_REMOUNT + writer & mmap EBUSY.
	must(os.Mkdir("rem_mp1", 0o755))
	must(os.Mkdir("rem_mp2", 0o755))
	must(syscall.Mount("rem_tmp", "rem_mp1", "tmpfs", 0, ""))
	must(os.WriteFile("rem_mp1/f", []byte("hello"), 0o644))
	must(syscall.Mount("rem_mp1", "rem_mp2", "", testMSBind, ""))

	rec("remount_non_mp_einval", syscall.Mount("", "rem_mp1/f", "", testMSRemount|syscall.MS_RDONLY, ""))
	rec("bind_remount_ignores_data", rawMountCall(mustCStr(""), mustCStr("rem_mp1"), mustCStr(""), testMSBind|testMSRemount|syscall.MS_RDONLY, mustCStr("ro")))
	rec("bind_remount_restore_rw", syscall.Mount("", "rem_mp1", "", testMSBind|testMSRemount, ""))

	// Per-mount RO on rem_mp1 leaves rem_mp2 writable.
	rec("bind_remount_mp1_ro", syscall.Mount("", "rem_mp1", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	rec("write_on_ro_mp1", os.WriteFile("rem_mp1/new", []byte("x"), 0o644))
	rec("write_on_rw_mp2", os.WriteFile("rem_mp2/new", []byte("x"), 0o644))
	rec("bind_remount_mp1_rw", syscall.Mount("", "rem_mp1", "", testMSBind|testMSRemount, ""))

	// Open writer on rem_mp2 blocks superblock RO remount on rem_mp1 and bind RO remount on rem_mp2,
	// while allowing bind RO remount on rem_mp1.
	wf, err := os.OpenFile("rem_mp2/f", os.O_WRONLY, 0)
	must(err)
	rec("bind_remount_mp1_ro_with_mp2_writer", syscall.Mount("", "rem_mp1", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	rec("bind_remount_mp1_rw_again", syscall.Mount("", "rem_mp1", "", testMSBind|testMSRemount, ""))
	rec("sb_remount_ro_with_mp2_writer_ebusy", syscall.Mount("", "rem_mp1", "", testMSRemount|syscall.MS_RDONLY, ""))
	rec("bind_remount_mp2_ro_with_mp2_writer_ebusy", syscall.Mount("", "rem_mp2", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	// Superblock remount with data="rw" + MS_RDONLY keeps SB rw and sets per-mount MNT_READONLY via set_mount_attributes.
	rec("sb_rw_mnt_ro_sets_mnt_readonly", syscall.Mount("", "rem_mp2", "", testMSRemount|syscall.MS_RDONLY, "rw"))
	rec("bind_remount_mp2_already_ro_noop", syscall.Mount("", "rem_mp2", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	rec("bind_remount_mp2_restore_rw", syscall.Mount("", "rem_mp2", "", testMSBind|testMSRemount, ""))
	_ = wf.Close()

	// MAP_SHARED PROT_READ from O_RDWR holds VM_MAYWRITE writer ref even after FD closes;
	// MAP_SHARED PROT_READ from O_RDONLY holds only openRef (allows RO remount, blocks umount).
	rwMapFile, err := os.OpenFile("rem_mp1/f", os.O_RDWR, 0)
	must(err)
	rwMap, err := syscall.Mmap(int(rwMapFile.Fd()), 0, 5, syscall.PROT_READ, syscall.MAP_SHARED)
	must(err)
	_ = rwMapFile.Close()
	rec("sb_remount_ro_with_rdwr_prot_read_mmap_ebusy", syscall.Mount("", "rem_mp1", "", testMSRemount|syscall.MS_RDONLY, ""))
	must(syscall.Munmap(rwMap))

	roMapFile, err := os.Open("rem_mp1/f")
	must(err)
	roMap, err := syscall.Mmap(int(roMapFile.Fd()), 0, 5, syscall.PROT_READ, syscall.MAP_SHARED)
	must(err)
	_ = roMapFile.Close()
	rec("sb_remount_ro_with_rdonly_mmap_ok", syscall.Mount("", "rem_mp1", "", testMSRemount|syscall.MS_RDONLY, ""))
	rec("write_mp2_after_sb_ro", os.WriteFile("rem_mp2/after_sb_ro", []byte("x"), 0o644))
	rec("umount_mp1_with_live_mmap_ebusy", syscall.Unmount("rem_mp1", 0))
	must(syscall.Munmap(roMap))
	rec("sb_remount_rw_mode_size", syscall.Mount("", "rem_mp1", "", testMSRemount, "rw,mode=0755,size=64k"))
	rec("write_mp2_after_sb_rw", os.WriteFile("rem_mp2/after_sb_rw", []byte("ok"), 0o644))

	// 5. Exhaustive EROFS, EXDEV, and EBUSY matrix across os, os.Root, *os.File, and raw rename.
	must(os.MkdirAll("ro_matrix/dir_nonempty", 0o755))
	must(syscall.Mount("ro_mat_tmp", "ro_matrix", "tmpfs", 0, ""))
	must(os.MkdirAll("ro_matrix/sub/nested", 0o755))
	must(os.Mkdir("ro_matrix/empty_dir", 0o755))
	must(os.Mkdir("ro_matrix/child_rw_mp", 0o755))
	must(os.Mkdir("ro_matrix/no_access", 0o000))
	must(os.WriteFile("ro_matrix/reg", []byte("content"), 0o644))
	must(os.WriteFile("ro_matrix/ro_reg", []byte("ro"), 0o444))
	must(os.Symlink("reg", "ro_matrix/sym_reg"))
	must(os.Symlink("missing_target", "ro_matrix/sym_dang"))
	must(syscall.Mount("child_rw", "ro_matrix/child_rw_mp", "tmpfs", 0, ""))
	must(os.WriteFile("ro_matrix/child_rw_mp/item", []byte("w"), 0o644))

	roOpenFile, err := os.Open("ro_matrix/reg")
	must(err)
	defer roOpenFile.Close()

	// Remount ro_matrix read-only (leaving child_rw_mp writable).
	must(syscall.Mount("", "ro_matrix", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))

	// Unrooted EROFS & precedence checks.
	_, err = os.Open("ro_matrix/reg")
	rec("ro.Open(reg)", err)
	_, err = os.OpenFile("ro_matrix/reg", os.O_WRONLY, 0)
	rec("ro.OpenFile(reg,O_WRONLY)", err)
	_, err = os.OpenFile("ro_matrix/reg", os.O_RDONLY|os.O_TRUNC, 0)
	rec("ro.OpenFile(reg,O_RDONLY|O_TRUNC)", err)
	_, err = os.OpenFile("ro_matrix/ro_reg", os.O_WRONLY, 0)
	rec("ro.OpenFile(ro_reg,O_WRONLY_eacces_before_erofs)", err)
	_, err = os.OpenFile("ro_matrix/reg", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	rec("ro.OpenFile(reg,O_CREAT|O_EXCL_eexist_before_erofs)", err)
	_, err = os.OpenFile("ro_matrix/sym_reg", os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	rec("ro.OpenFile(sym_reg,O_NOFOLLOW_eloop_before_erofs)", err)
	_, err = os.OpenFile("ro_matrix/newfile", os.O_RDWR|os.O_CREATE, 0o644)
	rec("ro.OpenFile(newfile,O_CREAT)", err)
	rec("ro.Mkdir(existing_eexist_before_erofs)", os.Mkdir("ro_matrix/reg", 0o755))
	rec("ro.Mkdir(new)", os.Mkdir("ro_matrix/newdir", 0o755))
	rec("ro.Symlink(existing_eexist_before_erofs)", os.Symlink("x", "ro_matrix/reg"))
	rec("ro.Symlink(new_slashed_enoent_before_erofs)", os.Symlink("x", "ro_matrix/newsym/"))
	rec("ro.Symlink(new)", os.Symlink("x", "ro_matrix/newsym"))
	rec("ro.Link(existing_eexist_before_erofs)", os.Link("ro_matrix/reg", "ro_matrix/ro_reg"))
	rec("ro.Link(new)", os.Link("ro_matrix/reg", "ro_matrix/newlink"))
	rec("ro.Link(cross_mount_erofs_before_exdev)", os.Link("parent_ok", "ro_matrix/crosslink"))
	rec("ro.Remove(dot_einval_before_erofs)", os.Remove("ro_matrix/."))
	rec("ro.Remove(dotdot_enotempty_before_erofs)", os.Remove("ro_matrix/sub/.."))
	rec("ro.Remove(missing_erofs_before_enoent)", os.Remove("ro_matrix/no_such_entry"))
	rec("ro.Remove(reg)", os.Remove("ro_matrix/reg"))
	recRmAll("ro.RemoveAll(missing_erofs)", os.RemoveAll("ro_matrix/no_such_entry"))
	recRmAll("ro.RemoveAll(child_rw_mp_stops_at_ro_parent)", os.RemoveAll("ro_matrix/child_rw_mp"))
	_, err = os.Stat("ro_matrix/child_rw_mp/item")
	rec("ro.child_rw_mp_item_survived", err)
	rec("ro.RemoveAll(child_rw_mp/item_writable)", os.RemoveAll("ro_matrix/child_rw_mp/item"))
	rec("ro.Rename(within_ro_missing_erofs_before_enoent)", os.Rename("ro_matrix/missing", "ro_matrix/dst"))
	rec("ro.Rename(cross_mount_exdev_before_erofs)", os.Rename("ro_matrix/reg", "cross_dst"))
	rec("ro.Truncate(ro_reg_eacces_before_erofs)", os.Truncate("ro_matrix/ro_reg", 0))
	rec("ro.Truncate(reg_erofs)", os.Truncate("ro_matrix/reg", 0))
	rec("ro.Chmod(reg)", os.Chmod("ro_matrix/reg", 0o600))
	rec("ro.File.Chmod(reg)", roOpenFile.Chmod(0o600))
	rec("ro.Chown(reg,-1,-1)", os.Chown("ro_matrix/reg", -1, -1))
	rec("ro.Lchown(sym_dang,-1,-1)", os.Lchown("ro_matrix/sym_dang", -1, -1))
	rec("ro.File.Chown(reg,-1,-1)", roOpenFile.Chown(-1, -1))
	rec("ro.Chtimes(reg)", os.Chtimes("ro_matrix/reg", time.Unix(10, 0), time.Unix(20, 0)))

	// Rooted EROFS, EXDEV, EBUSY, confinement, and ReadDir/Readdir over mounts.
	rootBase, err := os.OpenRoot(".")
	must(err)
	defer rootBase.Close()

	rlTarget, err := os.Readlink("ro_matrix/sym_reg")
	recVal("ro.Readlink(sym_reg)", rlTarget, err)
	rlTargetRoot, err := rootBase.Readlink("ro_matrix/sym_reg")
	recVal("root.ro.Readlink(sym_reg)", rlTargetRoot, err)
	_, err = rootBase.Open("ro_matrix/reg")
	rec("root.ro.Open(reg)", err)
	_, err = rootBase.OpenFile("ro_matrix/reg", os.O_WRONLY, 0)
	rec("root.ro.OpenFile(reg,O_WRONLY)", err)
	_, err = rootBase.OpenFile("ro_matrix/newfile", os.O_RDWR|os.O_CREATE, 0o644)
	rec("root.ro.OpenFile(newfile,O_CREAT)", err)
	rec("root.ro.Mkdir(new)", rootBase.Mkdir("ro_matrix/newdir", 0o755))
	rec("root.ro.MkdirAll(new)", rootBase.MkdirAll("ro_matrix/a/b", 0o755))
	rec("root.ro.Symlink(new)", rootBase.Symlink("x", "ro_matrix/newsym"))
	rec("root.ro.Link(new)", rootBase.Link("ro_matrix/reg", "ro_matrix/newlink"))
	rec("root.ro.Link(cross_erofs_before_exdev)", rootBase.Link("parent_ok", "ro_matrix/cross"))
	rec("root.ro.Remove(missing_erofs_before_enoent)", rootBase.Remove("ro_matrix/missing"))
	rec("root.ro.RemoveAll(missing_erofs)", rootBase.RemoveAll("ro_matrix/missing"))
	rec("root.ro.Rename(within_ro)", rootBase.Rename("ro_matrix/reg", "ro_matrix/reg2"))
	rec("root.ro.Chmod(reg)", rootBase.Chmod("ro_matrix/reg", 0o600))
	rec("root.ro.Chown(reg,-1,-1)", rootBase.Chown("ro_matrix/reg", -1, -1))
	rec("root.ro.Lchown(sym_dang,-1,-1)", rootBase.Lchown("ro_matrix/sym_dang", -1, -1))
	rec("root.ro.Chtimes(reg)", rootBase.Chtimes("ro_matrix/reg", time.Unix(10, 0), time.Unix(20, 0)))

	// Root opened on empty RO dir vs non-empty RO dir RemoveAll("sub/..").
	rootEmptyRO, err := rootBase.OpenRoot("ro_matrix/empty_dir")
	must(err)
	rec("rootEmptyRO.RemoveAll(a/..)", rootEmptyRO.RemoveAll("a/.."))
	_ = rootEmptyRO.Close()

	rootNonEmptyRO, err := rootBase.OpenRoot("ro_matrix")
	must(err)
	rec("rootNonEmptyRO.RemoveAll(sub/..)", rootNonEmptyRO.RemoveAll("sub/.."))
	_, err = rootNonEmptyRO.Stat("../parent_ok")
	rec("rootOnSubmount_dotdot_escape", err)
	_ = rootNonEmptyRO.Close()

	// Cross-mount EXDEV (including between two bind mounts of the SAME superblock!) and mountpoint EBUSY.
	rec("Link(cross_same_sb_bind_exdev)", os.Link("rem_mp1/f", "rem_mp2/f_link"))
	rec("Root.Link(cross_same_sb_bind_exdev)", rootBase.Link("rem_mp1/f", "rem_mp2/f_link"))
	rec("Link(old_is_file_mp_into_parent_mnt_exdev)", func() error {
		// f_src is on baseDir; mount a file bind mount on f_mp_link and link from f_mp_link into baseDir -> EXDEV!
		must(os.WriteFile("f_mp_link", []byte("u"), 0o644))
		must(syscall.Mount("rem_mp1/f", "f_mp_link", "", testMSBind, ""))
		defer syscall.Unmount("f_mp_link", 0)
		return os.Link("f_mp_link", "f_mp_link_dst")
	}())
	rec("Rename(cross_same_sb_bind_exdev)", os.Rename("rem_mp1/f", "rem_mp2/f_moved"))
	rec("Root.Rename(cross_same_sb_bind_exdev)", rootBase.Rename("rem_mp1/f", "rem_mp2/f_moved"))
	rec("Root.Rename(mp,mp/.)", rootBase.Rename("rem_mp1", "rem_mp1/."))
	rec("rawRename(mp,mp_same_noop)", rawRename("rem_mp1", "rem_mp1"))
	rec("Remove(active_mp_ebusy)", os.Remove("rem_mp1"))
	rec("Root.Remove(active_mp_ebusy)", rootBase.Remove("rem_mp1"))
	rec("rawRename(active_mp_src_ebusy)", rawRename("rem_mp1", "rem_mp1_moved"))
	rec("Root.Rename(active_mp_src_ebusy)", rootBase.Rename("rem_mp1", "rem_mp1_moved"))

	// RemoveAll over a writable mounted directory deletes entries inside it before returning EBUSY on the mountpoint.
	must(os.Mkdir("rmall_mp", 0o755))
	must(syscall.Mount("rmall_tmp", "rmall_mp", "tmpfs", 0, ""))
	must(os.MkdirAll("rmall_mp/a/b", 0o755))
	must(os.WriteFile("rmall_mp/a/b/c", []byte("gone"), 0o644))
	recRmAll("RemoveAll(rmall_mp_ebusy)", os.RemoveAll("rmall_mp"))
	entsAfterRmAll, err := os.ReadDir("rmall_mp")
	recVal("rmall_mp_emptied", fmt.Sprintf("n=%d", len(entsAfterRmAll)), err)
	must(os.WriteFile("rmall_mp/x", []byte("gone2"), 0o644))
	rec("Root.RemoveAll(rmall_mp_ebusy)", rootBase.RemoveAll("rmall_mp"))
	entsAfterRootRmAll, err := os.ReadDir("rmall_mp")
	recVal("rmall_mp_emptied_root", fmt.Sprintf("n=%d", len(entsAfterRootRmAll)), err)
	must(syscall.Unmount("rmall_mp", 0))

	// Directory listing (ReadDir + de.Info() and rooted ReadDir + File.Readdir) crosses child mounts.
	must(os.MkdirAll("dirlist/sub_mp", 0o755))
	must(os.Chmod("dirlist/sub_mp", 0o700))
	must(syscall.Mount("dl_tmp", "dirlist/sub_mp", "tmpfs", 0, "mode=1755"))
	dents, err := os.ReadDir("dirlist")
	must(err)
	if len(dents) == 1 {
		_ = fmt.Sprint(dents[0])
		di, ierr := dents[0].Info()
		if ierr == nil {
			recVal("ReadDir.Info(sub_mp)", fmt.Sprintf("mode=%#o diffDev=%v",
				di.Mode()&(os.ModePerm|os.ModeSticky),
				uint64(di.Sys().(*syscall.Stat_t).Dev) != baseDev), nil)
		} else {
			rec("ReadDir.Info(sub_mp)", ierr)
		}
	}
	rDirFile, err := rootBase.Open("dirlist")
	must(err)
	rDents, err := rDirFile.ReadDir(-1)
	_ = rDirFile.Close()
	must(err)
	if len(rDents) == 1 {
		rdi, ierr := rDents[0].Info()
		if ierr == nil {
			recVal("Root.ReadDir.Info(sub_mp)", fmt.Sprintf("mode=%#o diffDev=%v",
				rdi.Mode()&(os.ModePerm|os.ModeSticky),
				uint64(rdi.Sys().(*syscall.Stat_t).Dev) != baseDev), nil)
		}
	}
	must(syscall.Unmount("dirlist/sub_mp", 0))

	// 6. SYS_UMOUNT2: invalid flags, UMOUNT_NOFOLLOW, MNT_EXPIRE, MNT_FORCE, refcounted EBUSY, and MNT_DETACH.
	must(os.Mkdir("u_mp", 0o755))
	must(syscall.Mount("u_tmp", "u_mp", "tmpfs", 0, ""))
	must(os.WriteFile("u_mp/hello", []byte("world"), 0o644))
	must(os.Symlink("u_mp", "sym_u_mp"))

	rec("umount2(bad_flag)", syscall.Unmount("u_mp", 0x100))
	rec("umount2(expire_and_detach)", syscall.Unmount("u_mp", testMntExpire|syscall.MNT_DETACH))
	rec("umount2(expire_and_force)", syscall.Unmount("u_mp", testMntExpire|syscall.MNT_FORCE))
	rec("umount2(empty)", syscall.Unmount("", 0))
	rec("umount2(missing)", syscall.Unmount("no_such_mp", 0))
	rec("umount2(not_a_mp)", syscall.Unmount("parent_ok", 0))
	rec("umount2(nofollow_on_symlink)", syscall.Unmount("sym_u_mp", testUmountNoFol))
	rec("umount2(nofollow_on_slashed_file)", syscall.Unmount("parent_ok/", testUmountNoFol))
	// Trailing '/' forces symlink traversal even under UMOUNT_NOFOLLOW on Linux, unmounting u_mp!
	rec("umount2(nofollow_on_slashed_symlink_unmounts)", syscall.Unmount("sym_u_mp/", testUmountNoFol))
	must(syscall.Mount("u_tmp", "u_mp", "tmpfs", 0, ""))
	must(os.WriteFile("u_mp/hello", []byte("world"), 0o644))

	// Refcounted EBUSY: open file, open directory, open os.Root, cwd, and child mount.
	uFile, err := os.Open("u_mp/hello")
	must(err)
	rec("umount2(busy_open_file)", syscall.Unmount("u_mp", 0))
	rec("umount2(force_busy_open_file)", syscall.Unmount("u_mp", syscall.MNT_FORCE))
	_ = uFile.Close()

	uDir, err := os.Open("u_mp")
	must(err)
	rec("umount2(busy_open_dir)", syscall.Unmount("u_mp", 0))
	_ = uDir.Close()

	uRoot, err := os.OpenRoot("u_mp")
	must(err)
	rec("umount2(busy_open_root)", syscall.Unmount("u_mp", 0))
	_ = uRoot.Close()

	must(os.Chdir("u_mp"))
	rec("umount2(busy_cwd)", syscall.Unmount(baseDir+"/u_mp", 0))
	must(os.Chdir(baseDir))

	// Pre-mount cwd inside underlying subdir follows overmounted ancestor on "..".
	must(os.MkdirAll("pre_cwd_mp/under_sub", 0o755))
	must(os.WriteFile("pre_cwd_mp/under_only", []byte("u"), 0o644))
	must(os.Chdir("pre_cwd_mp/under_sub"))
	must(syscall.Mount("over_pre_cwd", baseDir+"/pre_cwd_mp", "tmpfs", 0, ""))
	must(os.WriteFile(baseDir+"/pre_cwd_mp/over_only", []byte("o"), 0o644))
	dotdotDents, err := os.ReadDir("..")
	var dotdotNames []string
	for _, de := range dotdotDents {
		dotdotNames = append(dotdotNames, de.Name())
	}
	recVal("pre_mount_cwd_dotdot_follows_mount", strings.Join(dotdotNames, ","), err)
	must(os.Chdir(baseDir))
	must(syscall.Unmount("pre_cwd_mp", 0))

	// MNT_EXPIRE mark -> touch clears mark -> two consecutive MNT_EXPIRE calls unmount.
	rec("umount2(expire_first_eagain)", syscall.Unmount("u_mp", testMntExpire))
	_, _ = os.Stat("u_mp/hello")
	rec("umount2(expire_after_touch_eagain)", syscall.Unmount("u_mp", testMntExpire))
	rec("umount2(expire_second_unmounts)", syscall.Unmount("u_mp", testMntExpire))

	// Re-mount and unmount through symlink (without UMOUNT_NOFOLLOW) and with MNT_FORCE.
	must(syscall.Mount("u_tmp2", "u_mp", "tmpfs", 0, ""))
	rec("umount2(follow_symlink_with_force)", syscall.Unmount("sym_u_mp", syscall.MNT_FORCE))

	// MNT_DETACH with open file, open Root, nested child mount, and process cwd inside detached mount.
	must(syscall.Mount("det_tmp", "u_mp", "tmpfs", 0, ""))
	must(os.Mkdir("u_mp/nested_mp", 0o755))
	must(os.WriteFile("u_mp/live.txt", []byte("before-detach"), 0o644))
	must(syscall.Mount("det_child", "u_mp/nested_mp", "tmpfs", 0, ""))
	must(os.WriteFile("u_mp/nested_mp/n.txt", []byte("nested"), 0o644))

	detFile, err := os.OpenFile("u_mp/live.txt", os.O_RDWR, 0)
	must(err)
	detRoot, err := os.OpenRoot("u_mp")
	must(err)
	must(os.Chdir("u_mp"))

	rec("umount2(MNT_DETACH_recursive)", syscall.Unmount(baseDir+"/u_mp", syscall.MNT_DETACH))

	// Detached mount is immediately gone from namespace and mountinfo.
	_, err = os.Stat(baseDir + "/u_mp/live.txt")
	rec("stat_abs_after_detach", err)
	miAfterDet, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	miDetList, err := parseProcMountinfoUnder(string(miAfterDet), baseDir)
	must(err)
	hasDetInMI := false
	for _, m := range miDetList {
		if strings.HasPrefix(m.mountPoint, "u_mp") {
			hasDetInMI = true
		}
	}
	recVal("detached_absent_from_mountinfo", fmt.Sprintf("%v", !hasDetInMI), nil)

	// Getwd inside detached mount fails ENOENT, relative lookup works, and ".." clamps at detached mount root!
	_, gerr := os.Getwd()
	rec("Getwd_in_detached_cwd", gerr)
	bRel, err := os.ReadFile("live.txt")
	recVal("rel_read_in_detached_cwd", string(bRel), err)
	_, err = os.Stat("../parent_ok")
	rec("dotdot_clamped_at_detached_root", err)
	bClamped, err := os.ReadFile("../../live.txt")
	recVal("dotdot_stays_in_detached_root", string(bClamped), err)

	// Mounting onto a detached mount fails ENOENT (lock_mount), while binding from or remounting
	// a detached mount fails EINVAL (check_mnt).
	must(os.MkdirAll(baseDir+"/u_live_dst", 0o755))
	must(os.WriteFile(baseDir+"/u_live_reg", []byte("reg"), 0o644))
	rec("mount_tmpfs_on_detached_cwd_enoent", syscall.Mount("child_on_det", ".", "tmpfs", 0, ""))
	rec("mount_tmpfs_on_detached_file_enoent", syscall.Mount("child_on_det_file", "live.txt", "tmpfs", 0, ""))
	rec("mount_tmpfs_badopt_on_live_reg_einval", syscall.Mount("child_badopt", baseDir+"/u_live_reg", "tmpfs", 0, "badopt=1"))
	rec("mount_bind_from_detached_to_live_einval", syscall.Mount(".", baseDir+"/u_live_dst", "", testMSBind, ""))
	rec("mount_bind_from_detached_dir_to_live_reg_einval", syscall.Mount(".", baseDir+"/u_live_reg", "", testMSBind, ""))
	rec("mount_bind_onto_detached_cwd_enoent", syscall.Mount(baseDir+"/u_live_dst", ".", "", testMSBind, ""))
	rec("mount_bind_reg_onto_detached_dir_cwd_enoent", syscall.Mount(baseDir+"/u_live_reg", ".", "", testMSBind, ""))
	rec("mount_remount_detached_cwd_einval", syscall.Mount("", ".", "", testMSRemount|syscall.MS_RDONLY, ""))
	rec("mount_bind_remount_detached_cwd_einval", syscall.Mount("", ".", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))

	// Open handle and open Root remain functional until closed.
	_, werr = detFile.WriteAt([]byte("AFTER!"), 0)
	rec("detached_fd_write", werr)
	bViaRoot, err := fs.ReadFile(detRoot.FS(), "live.txt")
	recVal("detached_root_read", string(bViaRoot), err)

	must(os.Chdir(baseDir))
	_ = detRoot.Close()
	_ = detFile.Close()

	// Navigating with os.Chdir inside a MNT_DETACHed mount whose ONLY reference is cwdRefs == 1 (openRefs == 0)
	// must keep the superblock alive (set_fs_pwd acquires new cwd ref before dropping old cwd ref)!
	must(os.Mkdir("det_cwd_only", 0o755))
	must(syscall.Mount("det_cwd_tmp", "det_cwd_only", "tmpfs", 0, ""))
	must(os.Mkdir("det_cwd_only/sub", 0o755))
	must(os.WriteFile("det_cwd_only/sub/data.txt", []byte("cwd-pinned"), 0o644))
	must(os.Chdir("det_cwd_only"))
	must(syscall.Unmount(baseDir+"/det_cwd_only", syscall.MNT_DETACH))
	rec("chdir_into_subdir_of_cwd_only_detached_mount", os.Chdir("sub"))
	rec("chdir_dot_in_cwd_only_detached_mount", os.Chdir("."))
	bCwdOnly, err := os.ReadFile("data.txt")
	recVal("read_after_chdir_in_cwd_only_detached_mount", string(bCwdOnly), err)
	rec("mkdir_after_chdir_in_cwd_only_detached_mount", os.Mkdir("created", 0o755))
	must(os.Chdir(baseDir))

	// File bind mount remains readable, writable, and truncatable after its source path is unlinked,
	// and /proc/self/mountinfo field 4 appends "//deleted" on unlinked file and directory bind sources.
	must(os.WriteFile("fbind_unlink_src", []byte("pinned-by-mount"), 0o644))
	must(os.WriteFile("fbind_unlink_mp", []byte("shadow"), 0o644))
	must(os.Mkdir("dbind_unlink_src", 0o755))
	must(os.Mkdir("dbind_unlink_mp", 0o755))
	must(syscall.Mount("fbind_unlink_src", "fbind_unlink_mp", "", testMSBind, ""))
	must(syscall.Mount("dbind_unlink_src", "dbind_unlink_mp", "", testMSBind, ""))
	rec("remove_file_bind_source", os.Remove("fbind_unlink_src"))
	rec("remove_dir_bind_source", os.Remove("dbind_unlink_src"))
	miAfterBindUnlink, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	miBindUnlinkList, err := parseProcMountinfoUnder(string(miAfterBindUnlink), baseDir)
	must(err)
	var fbindRootSuffix, dbindRootSuffix string
	for _, m := range miBindUnlinkList {
		if m.mountPoint == "fbind_unlink_mp" {
			fbindRootSuffix = fmt.Sprintf("deleted=%v", strings.HasSuffix(m.root, "/fbind_unlink_src//deleted"))
		}
		if m.mountPoint == "dbind_unlink_mp" {
			dbindRootSuffix = fmt.Sprintf("deleted=%v", strings.HasSuffix(m.root, "/dbind_unlink_src//deleted"))
		}
	}
	recVal("mountinfo_unlinked_file_bind_root_deleted", fbindRootSuffix, nil)
	recVal("mountinfo_unlinked_dir_bind_root_deleted", dbindRootSuffix, nil)
	// Mounting onto or binding from an unlinked-source bind mount (or rmdir'd cwd) follows lock_mount cant_mount / graft_tree precedence,
	// whereas MS_REMOUNT on an unlinked-source bind mount succeeds!
	must(os.Mkdir("dbind_dst2", 0o755))
	must(os.WriteFile("fbind_dst2", []byte("x"), 0o644))
	rec("tmpfs_onto_unlinked_src_dbind_enoent", syscall.Mount("t", "dbind_unlink_mp", "tmpfs", 0, ""))
	rec("bind_dir_onto_unlinked_src_dbind_enoent", syscall.Mount("u_live_dst", "dbind_unlink_mp", "", testMSBind, ""))
	rec("bind_from_unlinked_src_dbind_onto_dir_enoent", syscall.Mount("dbind_unlink_mp", "dbind_dst2", "", testMSBind, ""))
	rec("bind_from_unlinked_src_dbind_onto_reg_enotdir", syscall.Mount("dbind_unlink_mp", "u_live_reg", "", testMSBind, ""))
	rec("bind_remount_unlinked_src_dbind_ok", syscall.Mount("", "dbind_unlink_mp", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	rec("bind_reg_onto_unlinked_src_fbind_enoent", syscall.Mount("u_live_reg", "fbind_unlink_mp", "", testMSBind, ""))
	rec("bind_from_unlinked_src_fbind_onto_reg_enoent", syscall.Mount("fbind_unlink_mp", "fbind_dst2", "", testMSBind, ""))
	rec("bind_from_unlinked_src_fbind_onto_dir_enotdir", syscall.Mount("fbind_unlink_mp", "u_live_dst", "", testMSBind, ""))
	rec("bind_remount_unlinked_src_fbind_ok", syscall.Mount("", "fbind_unlink_mp", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	rec("bind_remount_unlinked_src_fbind_rw_ok", syscall.Mount("", "fbind_unlink_mp", "", testMSBind|testMSRemount, ""))
	must(syscall.Unmount("dbind_unlink_mp", 0))
	fbRead, err := os.ReadFile("fbind_unlink_mp")
	recVal("read_file_bind_after_src_unlink", string(fbRead), err)
	rec("write_file_bind_after_src_unlink", os.WriteFile("fbind_unlink_mp", []byte("updated-via-bind"), 0o644))
	rec("truncate_file_bind_after_src_unlink", os.Truncate("fbind_unlink_mp", 7))
	fbRead2, err := os.ReadFile("fbind_unlink_mp")
	recVal("read_file_bind_after_truncate", string(fbRead2), err)
	rec("umount_file_bind_after_src_unlink", syscall.Unmount("fbind_unlink_mp", 0))
	fbShadow, err := os.ReadFile("fbind_unlink_mp")
	recVal("read_file_bind_underlying_after_umount", string(fbShadow), err)

	// Unlinked (rmdir'd) cwd mount attempts on a live mount:
	must(os.Mkdir("rmdir_cwd", 0o755))
	must(os.Chdir("rmdir_cwd"))
	must(os.Remove(baseDir + "/rmdir_cwd"))
	rec("tmpfs_on_rmdir_cwd_enoent", syscall.Mount("t", ".", "tmpfs", 0, ""))
	rec("bind_dir_onto_rmdir_cwd_enoent", syscall.Mount(baseDir+"/u_live_dst", ".", "", testMSBind, ""))
	rec("bind_reg_onto_rmdir_cwd_enoent", syscall.Mount(baseDir+"/u_live_reg", ".", "", testMSBind, ""))
	rec("bind_rmdir_cwd_onto_dir_enoent", syscall.Mount(".", baseDir+"/u_live_dst", "", testMSBind, ""))
	rec("bind_rmdir_cwd_onto_reg_enotdir", syscall.Mount(".", baseDir+"/u_live_reg", "", testMSBind, ""))
	must(os.Chdir(baseDir))

	// sb_permission (SB_RDONLY -> EROFS ahead of 0444 DAC EACCES) vs MNT_READONLY (O_WRONLY/Truncate -> EACCES, O_TRUNC -> mnt_want_write EROFS)
	// plus MNT_EXPIRE preservation across intermediate RCU-walk umount2("/ea/sym", 0) and umount2("/ea/../eb", 0)!
	must(os.Mkdir("sbro_mp", 0o755))
	must(os.Mkdir("mntro_mp", 0o755))
	must(syscall.Mount("sbro_tmp", "sbro_mp", "tmpfs", 0, ""))
	must(os.WriteFile("sbro_mp/f444", []byte("ro"), 0o644))
	must(os.Chmod("sbro_mp/f444", 0o444))
	must(syscall.Mount("sbro_mp", "mntro_mp", "", testMSBind, ""))
	must(syscall.Mount("", "mntro_mp", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	rMntRO, err := os.OpenRoot("mntro_mp")
	must(err)
	rSBRO, err := os.OpenRoot("sbro_mp")
	must(err)
	_, err = os.OpenFile("mntro_mp/f444", os.O_WRONLY, 0)
	rec("mnt_ro_open_f444_wronly_eacces", err)
	_, err = os.OpenFile("mntro_mp/f444", os.O_WRONLY|os.O_TRUNC, 0)
	rec("mnt_ro_open_f444_wronly_trunc_erofs", err)
	_, err = os.OpenFile("mntro_mp/f444", os.O_RDONLY|os.O_TRUNC, 0)
	rec("mnt_ro_open_f444_rdonly_trunc_erofs", err)
	_, err = rMntRO.OpenFile("f444", os.O_WRONLY, 0)
	rec("mnt_ro_root_open_f444_wronly_eacces", err)
	_, err = rMntRO.OpenFile("f444", os.O_RDONLY|os.O_TRUNC, 0)
	rec("mnt_ro_root_open_f444_rdonly_trunc_erofs", err)
	rec("mnt_ro_truncate_f444_eacces", os.Truncate("mntro_mp/f444", 0))

	must(syscall.Mount("", "sbro_mp", "", testMSRemount|syscall.MS_RDONLY, ""))
	_, err = os.OpenFile("sbro_mp/f444", os.O_WRONLY, 0)
	rec("sb_ro_open_f444_wronly_erofs", err)
	_, err = os.OpenFile("sbro_mp/f444", os.O_WRONLY|os.O_TRUNC, 0)
	rec("sb_ro_open_f444_wronly_trunc_erofs", err)
	_, err = os.OpenFile("sbro_mp/f444", os.O_RDONLY|os.O_TRUNC, 0)
	rec("sb_ro_open_f444_rdonly_trunc_erofs", err)
	_, err = rSBRO.OpenFile("f444", os.O_WRONLY, 0)
	rec("sb_ro_root_open_f444_wronly_erofs", err)
	_, err = rSBRO.OpenFile("f444", os.O_RDONLY|os.O_TRUNC, 0)
	rec("sb_ro_root_open_f444_rdonly_trunc_erofs", err)
	rec("sb_ro_truncate_f444_erofs", os.Truncate("sbro_mp/f444", 0))
	_ = rMntRO.Close()
	_ = rSBRO.Close()
	must(syscall.Unmount("mntro_mp", 0))
	must(syscall.Unmount("sbro_mp", 0))

	must(os.Mkdir("exp_a1", 0o755))
	must(os.Mkdir("exp_b1", 0o755))
	must(syscall.Mount("ta1", "exp_a1", "tmpfs", 0, ""))
	must(os.Symlink(baseDir+"/exp_b1", "exp_a1/sym"))
	must(syscall.Mount("tb1", "exp_b1", "tmpfs", 0, ""))
	rec("expire_a1_first_eagain", syscall.Unmount("exp_a1", testMntExpire))
	rec("umount_b1_via_a1_sym_ok", syscall.Unmount("exp_a1/sym", 0))
	rec("expire_a1_second_after_umount_sym_unmounts", syscall.Unmount("exp_a1", testMntExpire))

	must(os.Mkdir("exp_a2", 0o755))
	must(os.Mkdir("exp_b2", 0o755))
	must(syscall.Mount("ta2", "exp_a2", "tmpfs", 0, ""))
	must(syscall.Mount("tb2", "exp_b2", "tmpfs", 0, ""))
	rec("expire_a2_first_eagain", syscall.Unmount("exp_a2", testMntExpire))
	rec("umount_b2_via_a2_dotdot_ok", syscall.Unmount("exp_a2/../exp_b2", 0))
	rec("expire_a2_second_after_umount_dotdot_unmounts", syscall.Unmount("exp_a2", testMntExpire))

	// Namespace-wide __is_local_mountpoint EBUSY across bind views + sibling hardlink negative control.
	must(os.MkdirAll("lmp_dir/mp", 0o755))
	must(os.Mkdir("lmp_view1", 0o755))
	must(os.Mkdir("lmp_view2", 0o755))
	must(syscall.Mount("lmp_dir", "lmp_view1", "", testMSBind, ""))
	must(syscall.Mount("lmp_dir", "lmp_view2", "", testMSBind, ""))
	must(syscall.Mount("lmp_child", "lmp_view1/mp", "tmpfs", 0, ""))
	must(os.WriteFile("lmp_view1/mp/inside", []byte("keep"), 0o644))
	rec("Remove(local_mp_via_orig_dir_ebusy)", os.Remove("lmp_dir/mp"))
	rec("Remove(local_mp_via_sibling_bind_ebusy)", os.Remove("lmp_view2/mp"))
	rec("Root.Remove(local_mp_via_orig_dir_ebusy)", rootBase.Remove("lmp_dir/mp"))
	recRmAll("RemoveAll(orig_dir_with_bind_mp_ebusy)", os.RemoveAll("lmp_dir"))
	rec("Root.RemoveAll(orig_dir_with_bind_mp_ebusy)", rootBase.RemoveAll("lmp_dir"))
	_, err = os.Stat("lmp_view1/mp/inside")
	rec("RemoveAll_orig_dir_did_not_cross_view1_child", err)
	rec("rawRename(local_mp_via_orig_dir_ebusy)", rawRename("lmp_dir/mp", "lmp_dir/mp_moved"))
	rec("Root.Rename(local_mp_via_orig_dir_ebusy)", rootBase.Rename("lmp_dir/mp", "lmp_dir/mp_moved"))
	must(syscall.Unmount("lmp_view1/mp", 0))
	must(syscall.Unmount("lmp_view2", 0))
	// Stacking a second mount atop lmp_view1 makes lmp_dir's own root dentry a local mountpoint!
	must(os.Remove("lmp_dir/mp"))
	must(syscall.Mount("stacked_on_bind", "lmp_view1", "tmpfs", 0, ""))
	rec("Remove(bind_src_when_stacked_on_view_ebusy)", os.Remove("lmp_dir"))
	must(syscall.Unmount("lmp_view1", 0))
	must(syscall.Unmount("lmp_view1", 0))

	// Hardlink sibling negative control: mounting onto hl1 makes hl1 EBUSY while unlinking sibling hl2
	// and same-inode POSIX rename(hl3 -> mounted hl1) succeed!
	must(os.WriteFile("hl_target_src", []byte("src"), 0o644))
	must(os.WriteFile("hl1", []byte("orig"), 0o644))
	must(os.Link("hl1", "hl2"))
	must(os.Link("hl1", "hl3"))
	must(syscall.Mount("hl_target_src", "hl1", "", testMSBind, ""))
	rec("Remove(hl1_mounted_ebusy)", os.Remove("hl1"))
	rec("Remove(hl2_unmounted_hardlink_ok)", os.Remove("hl2"))
	rec("Rename(hl3_onto_mounted_same_inode_hl1_noop)", os.Rename("hl3", "hl1"))
	_, err = os.Stat("hl3")
	rec("Stat(hl3_still_exists_after_same_inode_rename)", err)
	must(os.Remove("hl3"))
	must(syscall.Unmount("hl1", 0))

	// tmpfs size=0 (unlimited with size=0k in mountinfo and 0 blocks in statfs) & shmem_reconfigure MS_REMOUNT rules.
	must(os.Mkdir("sz0_mp", 0o755))
	must(syscall.Mount("sz_def", "sz0_mp", "tmpfs", 0, ""))
	must(os.WriteFile("sz0_mp/big", bytes.Repeat([]byte("a"), 8192), 0o644))
	rec("remount(default_tmpfs_size=4k_below_8k_used_einval)", syscall.Mount("", "sz0_mp", "", testMSRemount, "size=4k"))
	rec("remount(default_tmpfs_size=16k_above_8k_used_ok)", syscall.Mount("", "sz0_mp", "", testMSRemount, "size=16k"))
	rec("remount(capped_tmpfs_to_size=0_ok)", syscall.Mount("", "sz0_mp", "", testMSRemount, "size=0"))
	var sz0St syscall.Statfs_t
	must(syscall.Statfs("sz0_mp", &sz0St))
	recVal("statfs(size=0_blocks_bfree_bavail)", fmt.Sprintf("%d,%d,%d", sz0St.Blocks, sz0St.Bfree, sz0St.Bavail), nil)
	rec("write_more_on_size0_tmpfs", os.WriteFile("sz0_mp/big2", bytes.Repeat([]byte("b"), 8192), 0o644))
	rec("remount(size0_tmpfs_to_nonzero_size_einval)", syscall.Mount("", "sz0_mp", "", testMSRemount, "size=64k"))
	rec("remount(size0_tmpfs_to_size0_ok)", syscall.Mount("", "sz0_mp", "", testMSRemount, "size=0"))
	must(syscall.Unmount("sz0_mp", 0))
	rec("mount(tmpfs,initial_size=0)", syscall.Mount("sz0", "sz0_mp", "tmpfs", 0, "size=0"))
	must(syscall.Unmount("sz0_mp", 0))

	// Raw SYSCALL_DEFINE5(mount) >=4096B non-NUL argument validation order against real Linux.
	noNul5k := bytes.Repeat([]byte{'a'}, 5000)
	cSz0 := mustCStr(baseDir + "/sz0_mp")
	cTmpfs := mustCStr("tmpfs")
	rec("raw_mount(big_fstype_null_tgt)", rawMountCall(nil, nil, &noNul5k[0], 0, nil))
	rec("raw_mount(big_fstype_valid_tgt)", rawMountCall(nil, cSz0, &noNul5k[0], 0, nil))
	rec("raw_mount(big_src_null_tgt)", rawMountCall(&noNul5k[0], nil, cTmpfs, 0, nil))
	rec("raw_mount(big_src_valid_tgt)", rawMountCall(&noNul5k[0], cSz0, cTmpfs, 0, nil))
	rec("raw_mount(big_tgt)", rawMountCall(nil, &noNul5k[0], cTmpfs, 0, nil))
	rec("raw_mount(big_data_tmpfs)", rawMountCall(nil, cSz0, cTmpfs, 0, &noNul5k[0]))
	rec("raw_mount(big_data_bind)", rawMountCall(cSz0, cSz0, nil, testMSBind, &noNul5k[0]))
	must(syscall.Unmount("sz0_mp", 0))

	// Escaped bind-mount dentries (subdirectory renamed outside bind mount's mnt.root):
	// downward relative lookups succeed, ".." fails ENOENT via path_connected (while filename_parentat
	// terminal ".." on rmdir/mkdir stops at LAST_DOTDOT and os.Root doInRoot rewrites sub2/.. in user space),
	// /proc/self/{mounts,mountinfo} SEQ_SKIP unreachable child mounts, and renaming back restores connectivity!
	must(os.MkdirAll("esc_a/b/sub/sub2", 0o755))
	must(os.MkdirAll("esc_a/b/mp", 0o755))
	must(os.MkdirAll("esc_a/b/mp2", 0o755))
	must(os.MkdirAll("esc_x", 0o755))
	must(os.MkdirAll("esc_view", 0o755))
	must(syscall.Mount("esc_a", "esc_view", "", testMSBind, ""))
	must(syscall.Mount("esc_child_tmp", "esc_view/b/mp", "tmpfs", 0, ""))
	must(os.WriteFile("esc_view/b/mp/inside.txt", []byte("mp-alive"), 0o644))
	must(syscall.Mount("esc_stack_1", "esc_view/b/mp2", "tmpfs", 0, ""))
	must(syscall.Mount("esc_stack_2", "esc_view/b/mp2", "tmpfs", 0, ""))
	must(os.WriteFile("esc_view/b/mp2/stacked.txt", []byte("stack-alive"), 0o644))
	escDirB, err := os.Open("esc_view/b")
	must(err)
	escDirSub, err := os.Open("esc_view/b/sub")
	must(err)
	escDirMP, err := os.Open("esc_view/b/mp")
	must(err)
	escDirMP2, err := os.Open("esc_view/b/mp2")
	must(err)
	must(os.Chdir("esc_view/b/sub"))
	must(os.WriteFile("here.txt", []byte("alive"), 0o644))
	must(os.Mkdir("unmat_fresh", 0o755))
	must(os.Symlink("secret_target", "esc_sym"))
	rEscaped, err := os.OpenRoot(".")
	must(err)
	rec("esc_rename_outside_bind_root", os.Rename(baseDir+"/esc_a/b", baseDir+"/esc_x/b_moved"))
	_, err = os.Stat(".")
	rec("esc_stat_dot_ok", err)
	escBytes, err := os.ReadFile("here.txt")
	recVal("esc_read_here_ok", string(escBytes), err)
	_, err = os.Stat("sub2")
	rec("esc_stat_sub2_ok", err)
	_, err = rEscaped.Stat("sub2/..")
	rec("esc_root_doInRoot_sub2_dotdot_ok", err)
	_, err = os.Readlink("unmat_fresh/../esc_sym")
	rec("esc_readlink_unmat_fresh_dotdot_enoent", err)
	_, err = os.Stat("..")
	rec("esc_stat_dotdot_enoent", err)
	_, err = os.Stat("../mp")
	rec("esc_stat_dotdot_mp_enoent", err)
	_, err = os.Stat("sub2/..")
	rec("esc_stat_sub2_dotdot_enoent", err)
	_, err = os.Getwd()
	rec("esc_getwd_enoent", err)
	rec("esc_remove_dotdot_enotempty", os.Remove(".."))
	rec("esc_remove_sub2_dotdot_enotempty", os.Remove("sub2/.."))
	rec("esc_remove_dotdot_sub_enoent", os.Remove("../sub"))
	rec("esc_mkdir_dotdot_eexist", os.Mkdir("..", 0o755))
	rec("esc_removeall_dotdot_nil", os.RemoveAll(".."))
	rec("esc_removeall_sub2_dotdot_nil", os.RemoveAll("sub2/.."))

	// From cwd = /esc_view/b/mp (cur.dentry == cur.mnt.root on child tmpfs mounted inside escaped bind mount):
	// follow_dotdot ascends childTmpMnt -> (escViewMnt, dentry("mp")) and rejects dentry("mp").parent via path_connected!
	must(escDirMP.Chdir())
	_, err = os.Stat(".")
	rec("esc_mp_root_stat_dot_ok", err)
	mpInBytes, err := os.ReadFile("inside.txt")
	recVal("esc_mp_root_read_inside_ok", string(mpInBytes), err)
	_, err = os.Stat("..")
	rec("esc_mp_root_stat_dotdot_enoent", err)
	_, err = os.ReadFile("../inside.txt")
	rec("esc_mp_root_read_dotdot_inside_enoent", err)
	rec("esc_mp_root_write_dotdot_new_enoent", os.WriteFile("../new.txt", []byte("no"), 0o644))
	rec("esc_mp_root_remove_dotdot_enotempty", os.Remove(".."))
	rec("esc_mp_root_mkdir_dotdot_eexist", os.Mkdir("..", 0o755))
	rec("esc_mp_root_removeall_dotdot_nil", os.RemoveAll(".."))
	mpInAfterRmAll, err := os.ReadFile("inside.txt")
	recVal("esc_mp_root_inside_survives_removeall_dotdot", string(mpInAfterRmAll), err)

	// From cwd = /esc_view/b/mp2 (2 stacked tmpfs mounts atop escaped bind mount):
	must(escDirMP2.Chdir())
	_, err = os.Stat("..")
	rec("esc_stacked_mp2_root_stat_dotdot_enoent", err)
	rec("esc_stacked_mp2_root_removeall_dotdot_nil", os.RemoveAll(".."))
	mp2AfterRmAll, err := os.ReadFile("stacked.txt")
	recVal("esc_stacked_mp2_survives_removeall_dotdot", string(mp2AfterRmAll), err)

	// From cwd = /esc_view/b: crossing downward into child mount "mp" / "mp2" then stepping ".." back up:
	must(escDirB.Chdir())
	_, err = os.Stat("mp")
	rec("esc_b_stat_mp_ok", err)
	_, err = os.Stat("mp/..")
	rec("esc_b_stat_mp_dotdot_enoent", err)
	_, err = os.Stat("mp2/..")
	rec("esc_b_stat_mp2_dotdot_enoent", err)
	rec("esc_b_mkdir_mp_dotdot_x_enoent", os.Mkdir("mp/../x", 0o755))
	rec("esc_b_remove_mp_dotdot_sub_enoent", os.Remove("mp/../sub"))
	rec("esc_b_remove_mp_dotdot_enotempty", os.Remove("mp/.."))
	rec("esc_b_mkdir_mp_dotdot_eexist", os.Mkdir("mp/..", 0o755))
	rec("esc_b_rawRename_mp_dotdot_exdev", rawRename("mp/..", "dst_in_b"))

	must(escDirSub.Chdir())
	_ = escDirB.Close()
	_ = escDirSub.Close()
	_ = escDirMP.Close()
	_ = escDirMP2.Close()
	rec("esc_rawRename_cross_mount_dotdot_exdev", rawRename(baseDir+"/rem_mp1/..", baseDir+"/cross_dotdot_dst"))
	escMountsRaw, err := os.ReadFile("/proc/self/mounts")
	must(err)
	escMIRaw, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	recVal("esc_child_skipped_in_mounts", fmt.Sprintf("%v", !bytes.Contains(escMountsRaw, []byte("esc_child_tmp"))), nil)
	recVal("esc_child_skipped_in_mountinfo", fmt.Sprintf("%v", !bytes.Contains(escMIRaw, []byte("esc_child_tmp"))), nil)
	rec("esc_umount_view_busy_with_escaped_child", syscall.Unmount(baseDir+"/esc_view", 0))
	rec("esc_rename_back_inside_bind_root", os.Rename(baseDir+"/esc_x/b_moved", baseDir+"/esc_a/b"))
	escMIBack, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	recVal("esc_child_restored_in_mountinfo", fmt.Sprintf("%v", bytes.Contains(escMIBack, []byte("esc_child_tmp"))), nil)
	_, err = os.Stat("..")
	rec("esc_stat_dotdot_restored_ok", err)
	_, err = os.Getwd()
	rec("esc_getwd_restored_ok", err)
	_ = rEscaped.Close()
	must(os.Chdir(baseDir))
	must(syscall.Unmount("esc_view/b/mp2", 0))
	must(syscall.Unmount("esc_view/b/mp2", 0))
	must(syscall.Unmount("esc_view/b/mp", 0))
	must(syscall.Unmount("esc_view", 0))

	// Mount/remount flag fidelity: remount preserves atime flags by default, tmpfs remount ignores mode=/uid=/gid=,
	// initial MS_RDONLY + data="rw" sets MNT_READONLY with writable SB, and MS_NOATIME|MS_STRICTATIME clears noatime.
	must(os.Mkdir("fl_mp", 0o755))
	must(syscall.Mount("fl_t1", "fl_mp", "tmpfs", testMSNoatime, "mode=0700"))
	rec("remount_preserves_noatime_and_ignores_mode", syscall.Mount("", "fl_mp", "", testMSRemount|syscall.MS_RDONLY, "mode=0755"))
	flFI, err := os.Stat("fl_mp")
	must(err)
	flMI1, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	flList1, err := parseProcMountinfoUnder(string(flMI1), baseDir)
	must(err)
	var flState1 string
	for _, m := range flList1 {
		if m.mountPoint == "fl_mp" {
			flState1 = fmt.Sprintf("mnt=%s super=%s mode=%#o", normalizeMntOpts(m.mntOpts), normalizeMntOpts(m.superOpts), flFI.Mode().Perm())
		}
	}
	recVal("remount_noatime_mode_state", flState1, nil)
	rec("bind_remount_preserves_noatime", syscall.Mount("", "fl_mp", "", testMSBind|testMSRemount, ""))
	flMI2, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	flList2, err := parseProcMountinfoUnder(string(flMI2), baseDir)
	must(err)
	var flState2 string
	for _, m := range flList2 {
		if m.mountPoint == "fl_mp" {
			flState2 = normalizeMntOpts(m.mntOpts)
		}
	}
	recVal("bind_remount_noatime_state", flState2, nil)
	must(syscall.Unmount("fl_mp", 0))

	must(syscall.Mount("fl_t2", "fl_mp", "tmpfs", syscall.MS_RDONLY|testMSNoatime|testMSStrictatime, "rw"))
	flMI3, err := os.ReadFile("/proc/self/mountinfo")
	must(err)
	flList3, err := parseProcMountinfoUnder(string(flMI3), baseDir)
	must(err)
	var flState3 string
	for _, m := range flList3 {
		if m.mountPoint == "fl_mp" {
			flState3 = fmt.Sprintf("mnt=%s super=%s", normalizeMntOpts(m.mntOpts), normalizeMntOpts(m.superOpts))
		}
	}
	recVal("initial_rdonly_strictatime_data_rw_state", flState3, nil)
	must(syscall.Unmount("fl_mp", 0))

	// MS_RELATIME & MS_NODIRATIME & MS_LAZYTIME & tmpfs mode=/nr_inodes= combinations against real Linux.
	for idx, tc := range []struct {
		tag   string
		flags uintptr
	}{
		{"noatime_plus_relatime", testMSNoatime | testMSRelatime},
		{"strictatime_plus_relatime", testMSStrictatime | testMSRelatime},
	} {
		must(syscall.Mount(fmt.Sprintf("fl_rel_%d", idx), "fl_mp", "tmpfs", tc.flags, ""))
		miRel, rerr := os.ReadFile("/proc/self/mountinfo")
		must(rerr)
		relList, rerr := parseProcMountinfoUnder(string(miRel), baseDir)
		must(rerr)
		for _, m := range relList {
			if m.mountPoint == "fl_mp" {
				recVal("mntopts_"+tc.tag, normalizeMntOpts(m.mntOpts), nil)
			}
		}
		if idx == 1 {
			rec("remount_back_to_relatime", syscall.Mount("", "fl_mp", "", testMSRemount|testMSRelatime, ""))
			miRel2, rerr := os.ReadFile("/proc/self/mountinfo")
			must(rerr)
			relList2, rerr := parseProcMountinfoUnder(string(miRel2), baseDir)
			must(rerr)
			for _, m := range relList2 {
				if m.mountPoint == "fl_mp" {
					recVal("mntopts_after_remount_relatime", normalizeMntOpts(m.mntOpts), nil)
				}
			}
		}
		must(syscall.Unmount("fl_mp", 0))
	}

	// MS_NODIRATIME preservation across zero-atime remount / bind-remount and reset when any MS_*ATIME flag is passed.
	const testMSNodiratime uintptr = 1 << 11
	const testMSLazytime uintptr = 1 << 25
	must(syscall.Mount("fl_nodir", "fl_mp", "tmpfs", testMSNoatime|testMSNodiratime, ""))
	checkFlMP := func(tag string) {
		miRaw, ferr := os.ReadFile("/proc/self/mountinfo")
		must(ferr)
		mntsRaw, ferr := os.ReadFile("/proc/self/mounts")
		must(ferr)
		var stfs syscall.Statfs_t
		must(syscall.Statfs("fl_mp", &stfs))
		miList, ferr := parseProcMountinfoUnder(string(miRaw), baseDir)
		must(ferr)
		mntList, ferr := parseProcMountsUnder(string(mntsRaw), baseDir)
		must(ferr)
		var miState, mntState string
		for _, m := range miList {
			if m.mountPoint == "fl_mp" {
				miState = normalizeMntOpts(m.mntOpts) + "|" + normalizeMntOpts(m.superOpts)
			}
		}
		for _, m := range mntList {
			if m.mountPoint == "fl_mp" {
				mntState = normalizeMntOpts(m.opts)
			}
		}
		recVal(tag, fmt.Sprintf("mi=%s mnts=%s f_flags=%#x", miState, mntState, int64(stfs.Flags)), nil)
	}
	checkFlMP("nodiratime_init")
	rec("nodiratime_remount_rdonly_preserved", syscall.Mount("", "fl_mp", "", testMSRemount|syscall.MS_RDONLY, ""))
	checkFlMP("nodiratime_after_remount_rdonly")
	rec("nodiratime_bind_remount_preserved", syscall.Mount("", "fl_mp", "", testMSBind|testMSRemount, ""))
	checkFlMP("nodiratime_after_bind_remount")
	rec("nodiratime_remount_only_nodiratime_resets_noatime", syscall.Mount("", "fl_mp", "", testMSRemount|testMSNodiratime, ""))
	checkFlMP("nodiratime_after_remount_nodiratime_only")
	rec("nodiratime_remount_only_noatime_clears_nodiratime", syscall.Mount("", "fl_mp", "", testMSRemount|testMSNoatime, ""))
	checkFlMP("nodiratime_after_remount_noatime_only")
	must(syscall.Unmount("fl_mp", 0))

	// MS_LAZYTIME show_sb_opts order in /proc/self/{mounts,mountinfo} + preservation under MS_BIND|MS_REMOUNT + clearing under MS_REMOUNT.
	must(syscall.Mount("fl_lazy", "fl_mp", "tmpfs", testMSLazytime, "size=8k,nr_inodes=16,mode=0750"))
	checkFlMP("lazytime_init")
	rec("lazytime_bind_remount_untouched", syscall.Mount("", "fl_mp", "", testMSBind|testMSRemount, ""))
	checkFlMP("lazytime_after_bind_remount")
	rec("lazytime_sb_remount_clears", syscall.Mount("", "fl_mp", "", testMSRemount, ""))
	checkFlMP("lazytime_after_sb_remount")
	must(syscall.Unmount("fl_mp", 0))

	// tmpfs mode=1777 / mode=01777 omitted from super_options (shmem_show_options) vs non-default 0755 / 070 / 0.
	for _, mOpt := range []string{"", "mode=1777", "mode=01777", "mode=0755", "mode=070", "mode=0", "uid=7777,gid=7777"} {
		must(syscall.Mount("fl_mode", "fl_mp", "tmpfs", 0, mOpt))
		checkFlMP("tmpfs_mode_opt_" + mOpt)
		must(syscall.Unmount("fl_mp", 0))
	}

	// tmpfs nr_inodes= cap, Statfs Files/Ffree, ENOSPC, and shmem_reconfigure MS_REMOUNT transitions.
	must(syscall.Mount("fl_ino1", "fl_mp", "tmpfs", 0, "nr_inodes=1"))
	var inoSt syscall.Statfs_t
	must(syscall.Statfs("fl_mp", &inoSt))
	recVal("nr_inodes_1_statfs", fmt.Sprintf("%d,%d", inoSt.Files, inoSt.Ffree), nil)
	rec("nr_inodes_1_mkdir_enospc", os.Mkdir("fl_mp/sub", 0o755))
	must(syscall.Unmount("fl_mp", 0))

	must(syscall.Mount("fl_ino2", "fl_mp", "tmpfs", 0, "nr_inodes=2"))
	must(syscall.Statfs("fl_mp", &inoSt))
	recVal("nr_inodes_2_init_statfs", fmt.Sprintf("%d,%d", inoSt.Files, inoSt.Ffree), nil)
	rec("nr_inodes_2_first_create_ok", os.WriteFile("fl_mp/a", nil, 0o644))
	must(syscall.Statfs("fl_mp", &inoSt))
	recVal("nr_inodes_2_after_1_statfs", fmt.Sprintf("%d,%d", inoSt.Files, inoSt.Ffree), nil)
	rec("nr_inodes_2_second_create_enospc", os.WriteFile("fl_mp/b", nil, 0o644))
	rec("nr_inodes_remount_below_used_einval", syscall.Mount("", "fl_mp", "", testMSRemount, "nr_inodes=1"))
	rec("nr_inodes_remount_to_zero_ok", syscall.Mount("", "fl_mp", "", testMSRemount, "nr_inodes=0"))
	must(syscall.Statfs("fl_mp", &inoSt))
	recVal("nr_inodes_0_statfs", fmt.Sprintf("%d,%d", inoSt.Files, inoSt.Ffree), nil)
	rec("nr_inodes_0_unlimited_create_ok", os.WriteFile("fl_mp/b", nil, 0o644))
	rec("nr_inodes_0_remount_to_nonzero_einval", syscall.Mount("", "fl_mp", "", testMSRemount, "nr_inodes=10"))
	must(syscall.Unmount("fl_mp", 0))

	// Creation/removal/rename against "/proc/.." (LAST_DOTDOT over synthetic procfs mount).
	rec("mkdir(/proc/.._eexist)", os.Mkdir("/proc/..", 0o755))
	rec("symlink(/proc/.._eexist)", os.Symlink("target", "/proc/.."))
	rec("link(/proc/.._eexist)", os.Link("parent_ok", "/proc/.."))
	rec("remove(/proc/.._enotempty)", os.Remove("/proc/.."))
	rec("rawRename(/proc/..,dst_exdev)", rawRename("/proc/..", baseDir+"/proc_dotdot_dst"))

	// Self-bind overlapping directory RemoveAll (os.RemoveAll and (*os.Root).RemoveAll)
	// unlinking later sibling entries during inner mount recursion without crashing.
	for _, useRoot := range []bool{false, true} {
		tagPrefix := "self_bind_os_removeall"
		if useRoot {
			tagPrefix = "self_bind_root_removeall"
		}
		must(os.MkdirAll("sb_rm/a_before/leaf", 0o755))
		must(os.MkdirAll("sb_rm/sub", 0o755))
		must(os.MkdirAll("sb_rm/z_dir/leaf", 0o755))
		must(os.WriteFile("sb_rm/z_file", []byte("hi"), 0o644))
		must(syscall.Mount("sb_rm", "sb_rm/sub", "", testMSBind, ""))
		var rmErr error
		if useRoot {
			rWork, rerr := os.OpenRoot(".")
			must(rerr)
			rmErr = rWork.RemoveAll("sb_rm")
			must(rWork.Close())
			rec(tagPrefix+"_ebusy", rmErr)
		} else {
			rmErr = os.RemoveAll("sb_rm")
			recRmAll(tagPrefix+"_ebusy", rmErr)
		}
		ents, derr := os.ReadDir("sb_rm")
		var remNames []string
		for _, e := range ents {
			remNames = append(remNames, e.Name())
		}
		recVal(tagPrefix+"_remaining", strings.Join(remNames, ","), derr)
		must(syscall.Unmount("sb_rm/sub", 0))
		must(os.RemoveAll("sb_rm"))
	}

	// Directory bind mount whose source directory is unlinked: Getwd() returns ENOENT
	// while /proc/self/mountinfo keeps rendering the mountpoint with //deleted root.
	must(os.Mkdir("dbind_src", 0o755))
	must(os.Mkdir("dbind_mp", 0o755))
	must(syscall.Mount("dbind_src", "dbind_mp", "", testMSBind, ""))
	must(os.Chdir("dbind_mp"))
	wdBefore, wdErr := os.Getwd()
	recVal("dbind_getwd_before_rmdir", strings.TrimPrefix(wdBefore, baseDir), wdErr)
	rec("dbind_rmdir_src_ok", os.Remove(baseDir+"/dbind_src"))
	_, wdAfterErr := os.Getwd()
	rec("dbind_getwd_after_rmdir_enoent", wdAfterErr)
	miAfterRaw, ferr := os.ReadFile("/proc/self/mountinfo")
	must(ferr)
	miAfter, ferr := parseProcMountinfoUnder(string(miAfterRaw), baseDir)
	must(ferr)
	var sawDbindDeleted bool
	for _, m := range miAfter {
		if m.mountPoint == "dbind_mp" && strings.HasSuffix(m.root, "/dbind_src//deleted") {
			sawDbindDeleted = true
		}
	}
	recVal("dbind_mountinfo_deleted_visible", fmt.Sprintf("%v", sawDbindDeleted), nil)
	must(os.Chdir(baseDir))
	rec("dbind_chdir_after_rmdir_ok", os.Chdir("dbind_mp"))
	_, wdReenterErr := os.Getwd()
	rec("dbind_getwd_reenter_enoent", wdReenterErr)
	must(os.Chdir(baseDir))
	must(syscall.Unmount("dbind_mp", 0))
	must(os.Remove("dbind_mp"))

	// SYS_UMOUNT2 flag-validation precedence (ksys_umount unknown flags before
	// pointer/getname vs do_umount MNT_EXPIRE|(MNT_DETACH|MNT_FORCE) after lookup)
	// and SYS_MOUNT copy_mount_options PAGE_SIZE-1 (4095) clamping.
	noNul5000 := bytes.Repeat([]byte{'x'}, 5000)
	rec("umount2_null_unknown_flag_einval", rawUmount2Call(nil, 0x100))
	rec("umount2_null_neg1_flag_einval", rawUmount2Call(nil, -1))
	rec("umount2_nonul5000_unknown_flag_einval", rawUmount2Call(&noNul5000[0], 0x100))
	rec("umount2_null_expire_detach_efault", rawUmount2Call(nil, testMntExpire|syscall.MNT_DETACH))
	rec("umount2_nonul5000_expire_detach_enametoolong", rawUmount2Call(&noNul5000[0], testMntExpire|syscall.MNT_DETACH))
	rec("umount2_empty_expire_detach_enoent", syscall.Unmount("", testMntExpire|syscall.MNT_DETACH))
	rec("umount2_missing_expire_detach_enoent", syscall.Unmount("no_such_mp", testMntExpire|syscall.MNT_DETACH))
	must(os.WriteFile("u_reg", []byte("a"), 0o644))
	rec("umount2_reg_sub_expire_detach_enotdir", syscall.Unmount("u_reg/sub", testMntExpire|syscall.MNT_DETACH))
	rec("umount2_not_mp_expire_detach_einval", syscall.Unmount("u_reg", testMntExpire|syscall.MNT_DETACH))
	must(os.Mkdir("u_exp_mp", 0o755))
	must(syscall.Mount("u_exp_src", "u_exp_mp", "tmpfs", 0, ""))
	uExpBusyF, ferr := os.Open("u_exp_mp")
	must(ferr)
	rec("umount2_busy_expire_force_einval", syscall.Unmount("u_exp_mp", testMntExpire|syscall.MNT_FORCE))
	rec("umount2_busy_expire_detach_einval", syscall.Unmount("u_exp_mp", testMntExpire|syscall.MNT_DETACH))
	must(uExpBusyF.Close())
	rec("umount2_expire_mark_1_eagain", syscall.Unmount("u_exp_mp", testMntExpire))
	rec("umount2_expire_detach_preserves_mark_einval", syscall.Unmount("u_exp_mp", testMntExpire|syscall.MNT_DETACH))
	rec("umount2_expire_mark_2_unmounts_ok", syscall.Unmount("u_exp_mp", testMntExpire))

	commas5000 := bytes.Repeat([]byte{','}, 5000)
	rec("mount_commas5000_ok", rawMountCall(mustCStr("c5k"), mustCStr("u_exp_mp"), mustCStr("tmpfs"), 0, &commas5000[0]))
	must(syscall.Unmount("u_exp_mp", 0))
	roCutAt4095 := append(bytes.Repeat([]byte{','}, 4088), []byte("size=8k,ro")...)
	rec("mount_ro_cut_at_4095_ok", rawMountCall(mustCStr("cut4095"), mustCStr("u_exp_mp"), mustCStr("tmpfs"), 0, &roCutAt4095[0]))
	miCutRaw, ferr := os.ReadFile("/proc/self/mountinfo")
	must(ferr)
	miCut, ferr := parseProcMountinfoUnder(string(miCutRaw), baseDir)
	must(ferr)
	var cutSuper string
	for _, m := range miCut {
		if m.mountPoint == "u_exp_mp" {
			cutSuper = normalizeMntOpts(m.superOpts)
		}
	}
	recVal("mount_ro_cut_at_4095_super_rw", cutSuper, nil)
	must(syscall.Unmount("u_exp_mp", 0))
	badOpt5000 := bytes.Repeat([]byte{'a'}, 5000)
	rec("mount_bad5000_einval", rawMountCall(mustCStr("bad5k"), mustCStr("u_exp_mp"), mustCStr("tmpfs"), 0, &badOpt5000[0]))
	rec("mount_bind_ignores_bad5000_ok", rawMountCall(mustCStr("u_exp_mp"), mustCStr("u_exp_mp"), nil, testMSBind, &badOpt5000[0]))
	must(syscall.Unmount("u_exp_mp", 0))
	must(os.Remove("u_exp_mp"))
	must(os.Remove("u_reg"))

	// (*os.Root).Link doInRoot(oldname) -> doInRoot(newname) -> linkat(2) terminal-mount
	// ordering: unslashed oldname does not touch its terminal mountpoint when newname fails
	// in doInRoot, whereas slashed oldname/ or a valid newname reaching linkat(2) does.
	must(os.MkdirAll("rlink_p/sub_mp", 0o755))
	must(os.WriteFile("rlink_p/plain", []byte("p"), 0o644))
	must(syscall.Mount("rlink_tmp", "rlink_p/sub_mp", "tmpfs", 0, ""))
	rLinkP, rerr := os.OpenRoot("rlink_p")
	must(rerr)
	rec("rlink_exp_mark1_eagain", syscall.Unmount("rlink_p/sub_mp", testMntExpire))
	rec("rlink_unslashed_old_escape_new", rLinkP.Link("sub_mp", "../escape"))
	rec("rlink_unslashed_old_missing_parent_new", rLinkP.Link("sub_mp", "no_dir/dst"))
	rec("rlink_unslashed_old_slashed_file_new", rLinkP.Link("sub_mp", "plain/"))
	rec("rlink_exp_preserved_unmounts_ok", syscall.Unmount("rlink_p/sub_mp", testMntExpire))

	must(syscall.Mount("rlink_tmp2", "rlink_p/sub_mp", "tmpfs", 0, ""))
	rec("rlink_slashed_exp_mark1_eagain", syscall.Unmount("rlink_p/sub_mp", testMntExpire))
	rec("rlink_slashed_old_escape_new", rLinkP.Link("sub_mp/", "../escape"))
	rec("rlink_slashed_old_cleared_exp_eagain", syscall.Unmount("rlink_p/sub_mp", testMntExpire))
	rec("rlink_linkat_reached_exdev_or_eexist", rLinkP.Link("sub_mp", "fresh_dst"))
	rec("rlink_linkat_cleared_exp_eagain", syscall.Unmount("rlink_p/sub_mp", testMntExpire))
	rec("rlink_exp_final_unmount_ok", syscall.Unmount("rlink_p/sub_mp", testMntExpire))
	must(rLinkP.Close())
	must(os.RemoveAll("rlink_p"))

	// Differential SYS_MOUNT / SYS_UMOUNT2 / Statfs raw pointer bounds, NUL paths,
	// missing/file targets, MS_REC on new tmpfs mounts, and full Linux fsparam_u32oct
	// (mode=) + memparse (size=, nr_inodes=) matrix (zero simulation-only errno guesses).
	must(os.Mkdir("raw_mp", 0o755))
	must(os.WriteFile("raw_reg", []byte("x"), 0o644))
	noNul4096 := bytes.Repeat([]byte{'a'}, 4096)
	rec("raw_mount_null_target_efault", rawMountCall(nil, nil, mustCStr("tmpfs"), 0, nil))
	rec("raw_umount2_null_target_efault", rawUmount2Call(nil, 0))
	rec("raw_mount_4096_target_enametoolong", rawMountCall(nil, &noNul4096[0], mustCStr("tmpfs"), 0, nil))
	rec("raw_mount_4096_src_einval", rawMountCall(&noNul4096[0], mustCStr("raw_mp"), mustCStr("tmpfs"), 0, nil))
	rec("raw_mount_4096_fstype_einval", rawMountCall(nil, mustCStr("raw_mp"), &noNul4096[0], 0, nil))
	rec("raw_mount_4096_data_einval", rawMountCall(nil, mustCStr("raw_mp"), mustCStr("tmpfs"), 0, &noNul4096[0]))
	rec("raw_umount2_4096_target_enametoolong", rawUmount2Call(&noNul4096[0], 0))
	nulPrefix := []byte("raw_mp\x00bad\x00")
	rec("raw_mount_c_nul_prefix_ok", rawMountCall(nil, &nulPrefix[0], mustCStr("tmpfs"), 0, nil))
	must(syscall.Unmount("raw_mp", 0))
	rec("mount_go_nul_target_einval", syscall.Mount("none", "raw_mp\x00bad", "tmpfs", 0, ""))
	rec("umount_go_nul_target_einval", syscall.Unmount("raw_mp\x00bad", 0))
	rec("mount_empty_target_enoent", syscall.Mount("none", "", "tmpfs", 0, ""))
	rec("mount_missing_target_enoent", syscall.Mount("none", "no_such_dir", "tmpfs", 0, ""))
	rec("mount_under_file_enotdir", syscall.Mount("none", "raw_reg/child", "tmpfs", 0, ""))
	rec("mount_tmpfs_on_file_enotdir", syscall.Mount("none", "raw_reg", "tmpfs", 0, ""))
	rec("mount_bind_src_under_file_enotdir", syscall.Mount("raw_reg/child", "raw_mp", "", testMSBind, ""))
	rec("mount_bind_missing_src_enoent", syscall.Mount("no_such_src", "raw_mp", "", testMSBind, ""))
	rec("raw_mount_null_fstype_einval", rawMountCall(nil, mustCStr("raw_mp"), nil, 0, nil))
	rec("mount_bogus_fstype_enodev", syscall.Mount("none", "raw_mp", "bogusfs_nonexistent", 0, ""))
	rec("statfs_null_buf_efault", syscall.Statfs("raw_mp", nil))
	rec("statfs_proc_null_buf_efault", syscall.Statfs("/proc/self/mounts", nil))
	rec("mount_new_tmpfs_with_ms_rec_ok", syscall.Mount("none", "raw_mp", "tmpfs", testMSRec, ""))
	must(syscall.Unmount("raw_mp", 0))

	for _, badOpt := range []string{
		"mode=", "mode=999", "mode=-1", "mode=++755", "mode=+", "mode=0x1ff", "mode=040000000000",
		"size=", "size=k", "size=+4k", "size=-4k", "size=0x", "size=08k", "size=4k\n",
		"nr_inodes=", "nr_inodes=bad", "nr_inodes=+10", "nr_inodes=10\n", "nr_inodes=18014398509481984",
		"uid=", "uid=+", "uid=0x", "uid=0", "uid=007777", "uid=-1", "uid=4294967296", "gid=0", "gid=+0", "gid=bad",
		"unknown=1",
	} {
		rec("tmpfs_bad_opt_"+strings.ReplaceAll(badOpt, "\n", "\\n"), syscall.Mount("none", "raw_mp", "tmpfs", 0, badOpt))
	}

	for _, goodOpt := range []string{
		"mode=+0755", "mode=+755", "mode=040755", "mode=177777", "mode=00000755", "mode=037777777777", "mode=0755\n",
		"size=0", "size=64k,size=0", "size=64k,size=18446744073709551615",
		"size=64K", "size=1M", "size=1G", "size=1t", "size=1p", "size=1e", "size=16e",
		"size=0x1000", "size=0X2A00", "size=010k",
		"size=4611686018427387904", "size=9223372036854775807", "size=99999999999999g", "size=99999999999999999999999",
		"size=18446744073709547520", "size=18446744073709547521", "size=18446744073709551615",
		"nr_inodes=0", "nr_inodes=010", "nr_inodes=0x10", "nr_inodes=18014398509481983",
		"uid=+7777,gid=017141", "uid=0x1e61,gid=0X1E61", "uid=7777\n",
		"inode64,nr_inodes=1024,,rw",
	} {
		tag := "tmpfs_good_opt_" + strings.ReplaceAll(goodOpt, "\n", "\\n")
		merr := syscall.Mount("opt_src", "raw_mp", "tmpfs", 0, goodOpt)
		rec(tag+"_mount", merr)
		if merr == nil {
			fi, serr := os.Lstat("raw_mp")
			var stfs syscall.Statfs_t
			must(syscall.Statfs("raw_mp", &stfs))
			miRaw, ferr := os.ReadFile("/proc/self/mountinfo")
			must(ferr)
			miList, ferr := parseProcMountinfoUnder(string(miRaw), baseDir)
			must(ferr)
			var super string
			for _, m := range miList {
				if m.mountPoint == "raw_mp" {
					super = normalizeMntOpts(m.superOpts)
				}
			}
			// Compare st_mode, super_options, and explicit blocks/files caps when capped.
			blocksStr := "uncapped"
			if strings.Contains(super, "size=") {
				blocksStr = strconv.FormatUint(stfs.Blocks, 10)
			}
			filesStr := "uncapped"
			if strings.Contains(super, "nr_inodes=") {
				filesStr = strconv.FormatUint(stfs.Files, 10)
			}
			recVal(tag+"_state", fmt.Sprintf("mode=%#o blocks=%s files=%s super=%s", fi.Mode().Perm()|(fi.Mode()&(os.ModeSticky|os.ModeSetuid|os.ModeSetgid)), blocksStr, filesStr, super), serr)
			rec(tag+"_remount_mode6750", syscall.Mount("", "raw_mp", "", testMSRemount, "mode=6750"))
			rec(tag+"_remount_badopt", syscall.Mount("", "raw_mp", "", testMSRemount, "badopt=1"))
			must(syscall.Unmount("raw_mp", 0))
		}
	}
	must(os.Remove("raw_mp"))
	must(os.Remove("raw_reg"))

	// Differential tmpfs block-quota (size=) vs inode-quota (nr_inodes=), 127B inline vs
	// >=128B page-backed symlinks, and unlinked-but-pinned (file, dir, Root, cwd, bind) eviction.
	must(os.Mkdir("q_mp", 0o755))
	must(syscall.Mount("q_blk", "q_mp", "tmpfs", 0, "size=4k"))
	must(os.WriteFile("q_mp/fill", bytes.Repeat([]byte{'z'}, 4096), 0o644))
	rQ, rerr := os.OpenRoot("q_mp")
	must(rerr)
	rec("q_full4k_mkdir_ok", os.Mkdir("q_mp/sub1", 0o755))
	rec("q_full4k_root_mkdir_ok", rQ.Mkdir("sub2", 0o755))
	rec("q_full4k_root_mkdirall_ok", rQ.MkdirAll("sub3/nested", 0o755))
	rec("q_full4k_empty_create_ok", os.WriteFile("q_mp/empty1", nil, 0o644))
	fEmpty2, ferr := rQ.OpenFile("empty2", os.O_RDWR|os.O_CREATE, 0o644)
	rec("q_full4k_root_empty_create_ok", ferr)
	if fEmpty2 != nil {
		must(fEmpty2.Close())
	}
	sym127 := strings.Repeat("a", 127)
	sym128 := strings.Repeat("b", 128)
	rec("q_full4k_sym127_ok", os.Symlink(sym127, "q_mp/s127"))
	rec("q_full4k_root_sym127_ok", rQ.Symlink(sym127, "rs127"))
	fi127, ferr := os.Lstat("q_mp/s127")
	must(ferr)
	recVal("q_sym127_st_blocks", strconv.FormatInt(int64(fi127.Sys().(*syscall.Stat_t).Blocks), 10), nil)
	rec("q_full4k_sym128_enospc", os.Symlink(sym128, "q_mp/s128_fail"))
	rec("q_full4k_root_sym128_enospc", rQ.Symlink(sym128, "rs128_fail"))
	must(os.Remove("q_mp/fill"))
	rec("q_freed4k_sym128_ok", rQ.Symlink(sym128, "rs128_ok"))
	fi128, ferr := os.Lstat("q_mp/rs128_ok")
	must(ferr)
	var qStfs syscall.Statfs_t
	must(syscall.Statfs("q_mp", &qStfs))
	recVal("q_sym128_blocks_and_bfree", fmt.Sprintf("st_blocks=%d bfree=%d", fi128.Sys().(*syscall.Stat_t).Blocks, qStfs.Bfree), nil)
	rec("q_full_by_sym128_second_sym128_enospc", os.Symlink(sym128, "q_mp/s128_second"))
	must(rQ.Close())
	must(syscall.Unmount("q_mp", 0))

	// Unlinked-but-pinned tmpfs file & directories (open *os.File, *os.Root, cwd, and bind mount).
	must(syscall.Mount("q_pin", "q_mp", "tmpfs", 0, "size=4k,nr_inodes=6"))
	must(os.WriteFile("q_mp/f_open", bytes.Repeat([]byte{'p'}, 4096), 0o644))
	must(os.Mkdir("q_mp/d_open", 0o755))
	must(os.Mkdir("q_mp/d_root", 0o755))
	must(os.Mkdir("q_mp/d_cwd", 0o755))
	must(os.Mkdir("q_mp/d_bind", 0o755))
	must(os.Mkdir("q_bind_mp", 0o755))
	pinF, ferr := os.Open("q_mp/f_open")
	must(ferr)
	pinDirF, ferr := os.Open("q_mp/d_open")
	must(ferr)
	pinRoot, ferr := os.OpenRoot("q_mp/d_root")
	must(ferr)
	must(syscall.Mount("q_mp/d_bind", "q_bind_mp", "", testMSBind, ""))
	must(os.Chdir("q_mp/d_cwd"))
	must(os.Remove(baseDir + "/q_mp/f_open"))
	must(os.Remove(baseDir + "/q_mp/d_open"))
	must(os.Remove(baseDir + "/q_mp/d_root"))
	must(os.Remove(baseDir + "/q_mp/d_cwd"))
	must(os.Remove(baseDir + "/q_mp/d_bind"))
	must(syscall.Statfs(baseDir+"/q_mp", &qStfs))
	recVal("q_pinned_unlinked_statfs", fmt.Sprintf("bfree=%d ffree=%d", qStfs.Bfree, qStfs.Ffree), nil)
	rec("q_pinned_create_enospc", os.Mkdir(baseDir+"/q_mp/over", 0o755))
	rec("q_pinned_remount_inodes1_einval", syscall.Mount("", baseDir+"/q_mp", "", testMSRemount, "nr_inodes=1"))
	must(pinF.Close())
	must(pinDirF.Close())
	must(pinRoot.Close())
	must(os.Chdir(baseDir))
	must(syscall.Unmount("q_bind_mp", 0))
	must(syscall.Statfs("q_mp", &qStfs))
	recVal("q_unpinned_statfs", fmt.Sprintf("bfree=%d ffree=%d", qStfs.Bfree, qStfs.Ffree), nil)
	rec("q_unpinned_remount_inodes1_ok", syscall.Mount("", "q_mp", "", testMSRemount, "nr_inodes=1"))
	must(syscall.Unmount("q_mp", 0))
	must(os.Remove("q_bind_mp"))
	must(os.Remove("q_mp"))

	// Closed-while-blocked BSD flock and F_OFD_SETLKW retain their open file
	// description reference (Linux fdget f_count >= 1) until the blocked
	// syscall returns: Unmount(0), MS_REMOUNT|MS_RDONLY, MS_BIND|MS_REMOUNT|MS_RDONLY,
	// already-held OFD locks on the same description, and unlinked tmpfs
	// quota blocks all stay pinned until unlock wakes the waiter.
	const (
		confFcntlOFDSetlk  = 37
		confFcntlOFDSetlkw = 38
	)
	must(os.Mkdir("lk_mp1", 0o755))
	must(os.Mkdir("lk_mp2", 0o755))
	must(syscall.Mount("lk_tmp", "lk_mp1", "tmpfs", 0, "size=4k"))
	must(os.WriteFile("lk_mp1/lock", bytes.Repeat([]byte{'L'}, 4096), 0o644))
	must(syscall.Mount("lk_mp1", "lk_mp2", "", testMSBind, ""))

	// 1. Closed-while-blocked BSD Flock on O_RDWR description over bind mount + unlinked tmpfs quota.
	lkHolder, ferr := os.Open("lk_mp1/lock")
	must(ferr)
	must(syscall.Flock(int(lkHolder.Fd()), syscall.LOCK_EX))
	lkWaiter, ferr := os.OpenFile("lk_mp2/lock", os.O_RDWR, 0)
	must(ferr)
	lkWaitFD := int(lkWaiter.Fd())
	must(os.Remove("lk_mp1/lock"))
	lkEntered := make(chan struct{})
	lkDone := make(chan error, 1)
	go func() {
		close(lkEntered)
		lkDone <- syscall.Flock(lkWaitFD, syscall.LOCK_EX)
	}()
	<-lkEntered
	time.Sleep(20 * time.Millisecond)
	must(lkWaiter.Close())
	rec("flock_blocked_closed_umount_ebusy", syscall.Unmount("lk_mp2", 0))
	rec("flock_blocked_closed_bind_remount_ro_ebusy", syscall.Mount("", "lk_mp2", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""))
	rec("flock_blocked_closed_sb_remount_ro_ebusy", syscall.Mount("", "lk_mp1", "", testMSRemount|syscall.MS_RDONLY, ""))
	rec("flock_blocked_closed_unlinked_quota_enospc", os.WriteFile("lk_mp1/fill", bytes.Repeat([]byte{'Q'}, 4096), 0o644))
	must(lkHolder.Close())
	rec("flock_blocked_closed_wait_res", <-lkDone)
	rec("flock_after_drain_quota_write_ok", os.WriteFile("lk_mp1/lock", bytes.Repeat([]byte{'N'}, 4096), 0o644))
	rec("flock_after_drain_umount_ok", syscall.Unmount("lk_mp2", 0))
	rec("flock_after_drain_sb_remount_ro_ok", syscall.Mount("", "lk_mp1", "", testMSRemount|syscall.MS_RDONLY, ""))
	must(syscall.Mount("", "lk_mp1", "", testMSRemount, ""))

	// 2. Closed-while-blocked F_OFD_SETLKW retaining sibling OFD interval [100,200) and writable mount pin.
	must(syscall.Mount("lk_mp1", "lk_mp2", "", testMSBind, ""))
	ofdHolder, ferr := os.OpenFile("lk_mp1/lock", os.O_RDWR, 0)
	must(ferr)
	ofdHolderFD := ofdHolder.Fd()
	must(syscall.FcntlFlock(ofdHolderFD, confFcntlOFDSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 64}))
	ofdWaiter, ferr := os.OpenFile("lk_mp2/lock", os.O_RDWR, 0)
	must(ferr)
	ofdWaitFD := ofdWaiter.Fd()
	must(syscall.FcntlFlock(ofdWaitFD, confFcntlOFDSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 100, Len: 100}))
	ofdEntered := make(chan struct{})
	ofdDone := make(chan error, 1)
	go func() {
		close(ofdEntered)
		ofdDone <- syscall.FcntlFlock(ofdWaitFD, confFcntlOFDSetlkw, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 64})
	}()
	<-ofdEntered
	time.Sleep(20 * time.Millisecond)
	must(ofdWaiter.Close())
	rec("ofd_blocked_closed_held_range_eagain", syscall.FcntlFlock(ofdHolderFD, confFcntlOFDSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 100, Len: 100}))
	rec("ofd_blocked_closed_umount_ebusy", syscall.Unmount("lk_mp2", 0))
	rec("ofd_blocked_closed_sb_remount_ro_ebusy", syscall.Mount("", "lk_mp1", "", testMSRemount|syscall.MS_RDONLY, ""))
	must(ofdHolder.Close())
	rec("ofd_blocked_closed_wait_res", <-ofdDone)
	ofdProbe, ferr := os.OpenFile("lk_mp1/lock", os.O_RDWR, 0)
	must(ferr)
	rec("ofd_after_drain_held_range_ok", syscall.FcntlFlock(ofdProbe.Fd(), confFcntlOFDSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 100, Len: 100}))
	must(ofdProbe.Close())
	rec("ofd_after_drain_umount_ok", syscall.Unmount("lk_mp2", 0))

	// 3. Two concurrent blocking waiters on the SAME descriptor closed while
	// blocked (both BSD Flock and F_OFD_SETLKW): both waiters complete with nil
	// and final fdput releases the lock cleanly so a fresh nonblocking lock and
	// Unmount(0) succeed.
	must(syscall.Mount("lk_mp1", "lk_mp2", "", testMSBind, ""))
	mHolder, ferr := os.Open("lk_mp1/lock")
	must(ferr)
	must(syscall.Flock(int(mHolder.Fd()), syscall.LOCK_EX))
	mWaiter, ferr := os.OpenFile("lk_mp2/lock", os.O_RDWR, 0)
	must(ferr)
	mWaitFD := int(mWaiter.Fd())
	mE1, mE2 := make(chan struct{}), make(chan struct{})
	mD1, mD2 := make(chan error, 1), make(chan error, 1)
	go func() { close(mE1); mD1 <- syscall.Flock(mWaitFD, syscall.LOCK_EX) }()
	go func() { close(mE2); mD2 <- syscall.Flock(mWaitFD, syscall.LOCK_EX) }()
	<-mE1
	<-mE2
	time.Sleep(20 * time.Millisecond)
	must(mWaiter.Close())
	must(mHolder.Close())
	rec("multi_flock_blocked_closed_w1", <-mD1)
	rec("multi_flock_blocked_closed_w2", <-mD2)
	mProbe, ferr := os.OpenFile("lk_mp1/lock", os.O_RDWR, 0)
	must(ferr)
	rec("multi_flock_after_drain_lock_nb_ok", syscall.Flock(int(mProbe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	must(mProbe.Close())
	rec("multi_flock_after_drain_umount_ok", syscall.Unmount("lk_mp2", 0))

	must(syscall.Mount("lk_mp1", "lk_mp2", "", testMSBind, ""))
	moHolder, ferr := os.OpenFile("lk_mp1/lock", os.O_RDWR, 0)
	must(ferr)
	must(syscall.FcntlFlock(moHolder.Fd(), confFcntlOFDSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 32}))
	moWaiter, ferr := os.OpenFile("lk_mp2/lock", os.O_RDWR, 0)
	must(ferr)
	moWaitFD := moWaiter.Fd()
	moE1, moE2 := make(chan struct{}), make(chan struct{})
	moD1, moD2 := make(chan error, 1), make(chan error, 1)
	go func() {
		close(moE1)
		moD1 <- syscall.FcntlFlock(moWaitFD, confFcntlOFDSetlkw, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 32})
	}()
	go func() {
		close(moE2)
		moD2 <- syscall.FcntlFlock(moWaitFD, confFcntlOFDSetlkw, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 32})
	}()
	<-moE1
	<-moE2
	time.Sleep(20 * time.Millisecond)
	must(moWaiter.Close())
	must(moHolder.Close())
	rec("multi_ofd_blocked_closed_w1", <-moD1)
	rec("multi_ofd_blocked_closed_w2", <-moD2)
	moProbe, ferr := os.OpenFile("lk_mp1/lock", os.O_RDWR, 0)
	must(ferr)
	rec("multi_ofd_after_drain_setlk_ok", syscall.FcntlFlock(moProbe.Fd(), confFcntlOFDSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 32}))
	must(moProbe.Close())
	rec("multi_ofd_after_drain_umount_ok", syscall.Unmount("lk_mp2", 0))

	must(syscall.Unmount("lk_mp1", 0))
	must(os.Remove("lk_mp2"))
	must(os.Remove("lk_mp1"))

	// RemoveAll("..") crossing onto an overmounted parent vfsmount clears MNT_EXPIRE.
	must(os.MkdirAll("pre_cwd_mp/under_sub", 0o755))
	must(os.Chdir("pre_cwd_mp/under_sub"))
	must(syscall.Mount("over_pre_cwd", baseDir+"/pre_cwd_mp", "tmpfs", 0, ""))
	rec("rmall_dotdot_expire_1st_eagain", syscall.Unmount(baseDir+"/pre_cwd_mp", testMntExpire))
	recRmAll("rmall_dotdot_overmounted_enotempty", os.RemoveAll(".."))
	rec("rmall_dotdot_expire_after_touch_eagain", syscall.Unmount(baseDir+"/pre_cwd_mp", testMntExpire))
	rec("rmall_dotdot_expire_2nd_ok", syscall.Unmount(baseDir+"/pre_cwd_mp", testMntExpire))
	must(os.Chdir(baseDir))
	must(os.RemoveAll("pre_cwd_mp"))

	return rows
}

func TestDSTMountTableConformsToHostLinux(t *testing.T) {
	if os.Getenv("DST_MOUNT_HOST_HELPER") == "1" {
		base, err := os.MkdirTemp("", "dst-mount-host-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		defer os.RemoveAll(base)
		rawRename := func(oldname, newname string) error {
			pOld, err := syscall.BytePtrFromString(oldname)
			if err != nil {
				return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: syscall.EINVAL}
			}
			pNew, err := syscall.BytePtrFromString(newname)
			if err != nil {
				return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: syscall.EINVAL}
			}
			atFdcwd := -100
			_, _, e := syscall.Syscall6(testSysRenameat2Num(), uintptr(atFdcwd), uintptr(unsafe.Pointer(pOld)), uintptr(atFdcwd), uintptr(unsafe.Pointer(pNew)), 0, 0)
			if e != 0 {
				return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: e}
			}
			return nil
		}
		rows := runMountScenario(base, rawRename)
		enc, err := json.Marshal(rows)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		_, _ = os.Stdout.Write(append([]byte("DST_MOUNT_ROWS:"), append(enc, '\n')...))
		return
	}

	cmd := exec.Command("/proc/self/exe", "-test.run=^TestDSTMountTableConformsToHostLinux$")
	cmd.Env = append(os.Environ(), "DST_MOUNT_HOST_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getgid(), Size: 1}},
		AmbientCaps: []uintptr{testCapSysAdmin},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EACCES) {
			t.Skipf("unprivileged CLONE_NEWUSER|CLONE_NEWNS unavailable on host: %v", err)
		}
		t.Fatalf("host mount helper failed: %v\n%s", err, out)
	}
	var hostRows []mountRow
	for _, line := range bytes.Split(out, []byte("\n")) {
		if after, ok := bytes.CutPrefix(line, []byte("DST_MOUNT_ROWS:")); ok {
			if err := json.Unmarshal(after, &hostRows); err != nil {
				t.Fatalf("Unmarshal host rows: %v", err)
			}
			break
		}
	}
	if len(hostRows) == 0 {
		t.Fatalf("host helper produced zero rows:\n%s", out)
	}

	var simRows []mountRow
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			simRows = runMountScenario("/work", os.DSTRawRename)
		})
	})

	if len(hostRows) != len(simRows) {
		t.Fatalf("row count mismatch: host=%d sim=%d", len(hostRows), len(simRows))
	}
	for i := range hostRows {
		if hostRows[i] != simRows[i] {
			t.Errorf("row %d (%s) mismatch:\n  host: %+v\n   sim: %+v", i, hostRows[i].Tag, hostRows[i], simRows[i])
		}
	}
}

func TestDSTMountRawBoundsRefusalsAndMemfdReclamation(t *testing.T) {
	expectRefused := func(label string, fn func()) {
		t.Helper()
		var caught any
		func() {
			defer func() { caught = recover() }()
			fn()
		}()
		if caught == nil {
			t.Fatalf("%s: expected raw syscall fence refusal panic, got nil", label)
		}
	}

	simulation.Run(7, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/mp", 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile("/regular_non_dir", []byte("x"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if err := os.Link("/regular_non_dir", "/regular_non_dir_hl"); err != nil {
				t.Fatalf("Link /regular_non_dir_hl: %v", err)
			}
			var rootDiskStfs syscall.Statfs_t
			if err := syscall.Statfs("/", &rootDiskStfs); err != nil {
				t.Fatalf("Statfs(/): %v", err)
			}
			_ = os.Remove("/regular_non_dir_hl")

			// Process-private MAP_PRIVATE|MAP_ANON does not mark exit-teardown mount/flock resources,
			// whereas an open writable MAP_SHARED file mapping does even after closing its *os.File.
			simulation.Process("anon_mmap_check", func() {
				anonMem, merr := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
				if merr != nil {
					t.Fatalf("anon Mmap: %v", merr)
				}
				if os.DSTCurrentProcHasResources() {
					t.Fatalf("MAP_PRIVATE|MAP_ANON falsely reported exit-teardown kernel resources")
				}
				mf, ferr := os.OpenFile("/anon_vs_shared", os.O_RDWR|os.O_CREATE, 0o644)
				if ferr != nil {
					t.Fatalf("OpenFile /anon_vs_shared: %v", ferr)
				}
				if ferr := mf.Truncate(4096); ferr != nil {
					t.Fatalf("Truncate /anon_vs_shared: %v", ferr)
				}
				sharedMem, merr := syscall.Mmap(int(mf.Fd()), 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
				if merr != nil {
					t.Fatalf("shared Mmap: %v", merr)
				}
				_ = mf.Close()
				if !os.DSTCurrentProcHasResources() {
					t.Fatalf("writable MAP_SHARED mapping failed to report exit-teardown kernel resources")
				}
				_ = syscall.Munmap(sharedMem)
				_ = syscall.Munmap(anonMem)
			})
			_ = os.Remove("/anon_vs_shared")

			var procStfs syscall.Statfs_t
			if err := syscall.Statfs("/proc/self/mounts", &procStfs); err != nil {
				t.Fatalf("Statfs(/proc/self/mounts): %v", err)
			}
			if int64(procStfs.Type) != testProcMagic || procStfs.Flags == 0 {
				t.Fatalf("Statfs(/proc/self/mounts) = %+v, want PROC_SUPER_MAGIC and non-zero Flags", procStfs)
			}
			procF, err := os.Open("/proc/self/mounts")
			if err != nil {
				t.Fatalf("Open(/proc/self/mounts): %v", err)
			}
			if err := syscall.Fstatfs(int(procF.Fd()), nil); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("fstatfs(/proc/self/mounts, NULL) = %v, want EFAULT", err)
			}
			var procFStfs syscall.Statfs_t
			if err := syscall.Fstatfs(int(procF.Fd()), &procFStfs); err != nil || procFStfs.Flags != procStfs.Flags {
				t.Fatalf("Fstatfs(/proc/self/mounts) = %+v, %v, want Flags=%#x", procFStfs, err, procStfs.Flags)
			}
			if err := syscall.Close(int(procF.Fd())); err != nil {
				t.Fatalf("syscall.Close(procF.Fd()): %v", err)
			}
			_ = procF.Close()

			// MS_NODEV enforcement on character devices (/dev/null) across os.OpenFile and (*os.Root).OpenFile.
			if err := os.WriteFile("/null_mp", nil, 0o644); err != nil {
				t.Fatalf("WriteFile /null_mp: %v", err)
			}
			if err := syscall.Mount("/dev/null", "/null_mp", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /dev/null -> /null_mp: %v", err)
			}
			if nf, err := os.Open("/null_mp"); err != nil {
				t.Fatalf("Open /null_mp before MS_NODEV: %v", err)
			} else {
				_ = nf.Close()
			}
			if err := syscall.Mount("", "/null_mp", "", testMSBind|testMSRemount|testMSNodev, ""); err != nil {
				t.Fatalf("Remount /null_mp MS_NODEV: %v", err)
			}
			if _, err := os.Open("/null_mp"); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("Open /null_mp under MS_NODEV = %v, want EACCES", err)
			}
			if _, err := os.OpenFile("/null_mp", os.O_RDONLY|os.O_CREATE|os.O_EXCL, 0o644); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("OpenFile(O_EXCL) /null_mp under MS_NODEV = %v, want EEXIST", err)
			}
			if _, err := os.OpenFile("/null_mp", os.O_RDONLY|syscall.O_DIRECTORY, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("OpenFile(O_DIRECTORY) /null_mp under MS_NODEV = %v, want ENOTDIR", err)
			}
			rNodev, err := os.OpenRoot("/")
			if err != nil {
				t.Fatalf("OpenRoot(/): %v", err)
			}
			if _, err := rNodev.Open("null_mp"); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("Root.Open(null_mp) under MS_NODEV = %v, want EACCES", err)
			}
			_ = rNodev.Close()
			if err := syscall.Unmount("/null_mp", 0); err != nil {
				t.Fatalf("Unmount /null_mp: %v", err)
			}
			_ = os.Remove("/null_mp")

			// /proc/.. creation attempts must fail EEXIST without creating "proc" on the root disk.
			if err := os.Mkdir("/proc/..", 0o755); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("Mkdir(/proc/..) = %v, want EEXIST", err)
			}
			if err := os.Symlink("t", "/proc/.."); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("Symlink(/proc/..) = %v, want EEXIST", err)
			}
			if err := os.Link("/regular_non_dir", "/proc/.."); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("Link(/proc/..) = %v, want EEXIST", err)
			}
			rRootCheck, err := os.OpenRoot("/")
			if err != nil {
				t.Fatalf("OpenRoot(/): %v", err)
			}
			if err := rRootCheck.Mkdir("proc/..", 0o755); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("Root.Mkdir(proc/..) = %v, want EEXIST", err)
			}
			if err := rRootCheck.Symlink("t", "proc/.."); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("Root.Symlink(proc/..) = %v, want EEXIST", err)
			}
			if err := rRootCheck.Link("regular_non_dir", "proc/.."); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("Root.Link(proc/..) = %v, want EEXIST", err)
			}
			_ = rRootCheck.Close()
			rootDents, err := os.ReadDir("/")
			if err != nil {
				t.Fatalf("ReadDir(/): %v", err)
			}
			for _, de := range rootDents {
				if de.Name() == "proc" {
					t.Fatalf("/proc/.. unexpectedly created physical /proc entry on root disk")
				}
			}

			// Cloned /proc inside an escaped bind mount skips cleanly via SEQ_SKIP in mountinfo.
			if err := os.MkdirAll("/esc_p_a/b/rc", 0o755); err != nil {
				t.Fatalf("MkdirAll /esc_p_a/b/rc: %v", err)
			}
			if err := os.MkdirAll("/esc_p_x", 0o755); err != nil {
				t.Fatalf("MkdirAll /esc_p_x: %v", err)
			}
			if err := os.MkdirAll("/esc_p_view", 0o755); err != nil {
				t.Fatalf("MkdirAll /esc_p_view: %v", err)
			}
			if err := syscall.Mount("/esc_p_a", "/esc_p_view", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /esc_p_view: %v", err)
			}
			if err := syscall.Mount("/", "/esc_p_view/b/rc", "", testMSBind|testMSRec, ""); err != nil {
				t.Fatalf("Mount MS_BIND|MS_REC onto /esc_p_view/b/rc: %v", err)
			}
			if err := os.Rename("/esc_p_a/b", "/esc_p_x/b_moved"); err != nil {
				t.Fatalf("Rename /esc_p_a/b: %v", err)
			}
			if miEscProc, err := os.ReadFile("/proc/self/mountinfo"); err != nil || bytes.Contains(miEscProc, []byte("esc_p_view/b/rc")) || bytes.Contains(miEscProc, []byte("  ")) {
				t.Fatalf("mountinfo with escaped cloned /proc = %q, %v", miEscProc, err)
			}
			if err := syscall.Unmount("/esc_p_view", syscall.MNT_DETACH); err != nil {
				t.Fatalf("Unmount(/esc_p_view, MNT_DETACH): %v", err)
			}
			_ = os.RemoveAll("/esc_p_a")
			_ = os.RemoveAll("/esc_p_x")
			_ = os.RemoveAll("/esc_p_view")

			// Rooted ENOSPC & missing-target error coverage inside a capped 4 KiB, 4-inode tmpfs mount.
			if err := syscall.Mount("cap4k", "/mp", "tmpfs", 0, "size=4k,nr_inodes=4"); err != nil {
				t.Fatalf("Mount size=4k,nr_inodes=4: %v", err)
			}
			rCap, err := os.OpenRoot("/mp")
			if err != nil {
				t.Fatalf("OpenRoot(/mp): %v", err)
			}
			if err := rCap.Chmod("missing", 0o600); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("rCap.Chmod(missing) = %v, want ENOENT", err)
			}
			if err := rCap.Chtimes("missing", time.Now(), time.Now()); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("rCap.Chtimes(missing) = %v, want ENOENT", err)
			}
			if err := rCap.Remove("missing"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("rCap.Remove(missing) = %v, want ENOENT", err)
			}
			if err := rCap.Mkdir("sub", 0o755); err != nil {
				t.Fatalf("rCap.Mkdir(sub): %v", err)
			}
			if err := rCap.Remove("sub/.."); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("rCap.Remove(sub/..) = %v, want EINVAL", err)
			}
			fFill, err := rCap.OpenFile("fill", os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				t.Fatalf("rCap.OpenFile(fill): %v", err)
			}
			if _, err := fFill.Write(bytes.Repeat([]byte("z"), 4096)); err != nil {
				t.Fatalf("fFill.Write 4K: %v", err)
			}
			if err := os.Link("/mp/fill", "/mp/fill_hardlink"); err != nil {
				t.Fatalf("Link hardlink on tmpfs: %v", err)
			}
			if err := os.WriteFile("/mp/fourth_inode", nil, 0o644); err != nil {
				t.Fatalf("WriteFile fourth_inode: %v", err)
			}
			var capStfs syscall.Statfs_t
			if err := syscall.Statfs("/mp", &capStfs); err != nil || capStfs.Bfree != 0 || capStfs.Ffree != 0 {
				t.Fatalf("Statfs full 4K/4-inode tmpfs = %+v, %v", capStfs, err)
			}
			if _, err := rCap.OpenFile("over_file", os.O_RDWR|os.O_CREATE, 0o644); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("rCap.OpenFile on inode-full tmpfs = %v, want ENOSPC", err)
			}
			if err := rCap.Mkdir("over_dir", 0o755); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("rCap.Mkdir on inode-full tmpfs = %v, want ENOSPC", err)
			}
			if err := rCap.MkdirAll("over_all/sub", 0o755); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("rCap.MkdirAll on inode-full tmpfs = %v, want ENOSPC", err)
			}
			_ = fFill.Close()
			_ = rCap.Close()
			if err := syscall.Unmount("/mp", 0); err != nil {
				t.Fatalf("Unmount 4K tmpfs: %v", err)
			}

			// Mounts stacked directly on "/" match Linux nd_jump_root / follow_dotdot / lock_mount / lookup_mountpoint:
			// "/" starts at fs->root (so /proc/self/mountinfo remains reachable and reports mountpoint "/"),
			// "/.." crosses follow_mount onto the topmost stacked mount, and Unmount("/", 0) pops stacked mounts in LIFO order.
			if err := syscall.Mount("top_root1", "/", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount top_root1 on /: %v", err)
			}
			if mi, err := os.ReadFile("/proc/self/mountinfo"); err != nil || !bytes.Contains(mi, []byte(" / / rw,relatime - tmpfs top_root1 rw,uid=7777,gid=7777\n")) {
				t.Fatalf("mountinfo with top_root1 stacked on / = %q, %v", mi, err)
			}
			if err := os.Mkdir("/../on_top1", 0o755); err != nil {
				t.Fatalf("Mkdir(/../on_top1): %v", err)
			}
			if err := syscall.Mount("top_root2", "/", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount top_root2 on /: %v", err)
			}
			if err := os.Mkdir("/../on_top2", 0o755); err != nil {
				t.Fatalf("Mkdir(/../on_top2): %v", err)
			}
			if err := os.Chdir("/../on_top2"); err != nil {
				t.Fatalf("Chdir(/../on_top2): %v", err)
			}
			if wd, err := os.Getwd(); err != nil || wd != "/on_top2" {
				t.Fatalf("Getwd on stacked root subdir = %q, %v, want /on_top2", wd, err)
			}
			if _, err := os.ReadDir("."); err != nil {
				t.Fatalf("ReadDir(.) on stacked root subdir: %v", err)
			}
			if err := os.Chdir("/"); err != nil {
				t.Fatalf("Chdir(/): %v", err)
			}
			if _, err := os.Stat("/../on_top2"); err != nil {
				t.Fatalf("Stat(/../on_top2): %v", err)
			}
			if err := syscall.Unmount("/", 0); err != nil {
				t.Fatalf("Unmount top_root2 on /: %v", err)
			}
			if _, err := os.Stat("/../on_top1"); err != nil {
				t.Fatalf("Stat(/../on_top1) after popping top_root2: %v", err)
			}
			if err := os.RemoveAll("/.."); !errors.Is(err, syscall.ENOTEMPTY) {
				t.Fatalf("RemoveAll(/..) on stacked root mount = %v, want ENOTEMPTY", err)
			}
			if _, err := os.Stat("/../on_top1"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("RemoveAll(/..) should empty top_root1 before ENOTEMPTY, stat = %v", err)
			}
			if err := syscall.Unmount("/", 0); err != nil {
				t.Fatalf("Unmount top_root1 on /: %v", err)
			}

			// Unmounting "/" fails EINVAL; unmounting "/proc" fails EBUSY (non-lazy) while "/proc/self/mounts" fails EINVAL;
			// recursive bind of "/" clones "/copy/proc", which unmounts cleanly with flags=0!
			if err := syscall.Unmount("/", 0); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Unmount(/) = %v, want EINVAL", err)
			}
			if err := syscall.Unmount("/proc", 0); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Unmount(/proc, 0) = %v, want EBUSY", err)
			}
			if err := syscall.Unmount("/proc/self/mounts", 0); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Unmount(/proc/self/mounts) = %v, want EINVAL", err)
			}
			if err := syscall.Unmount("/proc/mounts", testUmountNoFol); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Unmount(/proc/mounts, UMOUNT_NOFOLLOW) = %v, want EINVAL", err)
			}
			if err := syscall.Unmount("/proc/self/mounts/", 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Unmount(/proc/self/mounts/) = %v, want ENOTDIR", err)
			}
			if err := syscall.Unmount("/proc/mounts/", testUmountNoFol); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Unmount(/proc/mounts/, UMOUNT_NOFOLLOW) = %v, want ENOTDIR", err)
			}
			if err := syscall.Unmount("/proc/no_such_entry", 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Unmount(/proc/no_such_entry) = %v, want ENOENT", err)
			}
			if err := syscall.Unmount("/proc/999999999", 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Unmount(/proc/999999999) = %v, want ENOENT", err)
			}
			if err := os.Mkdir("/root_copy", 0o755); err != nil {
				t.Fatalf("Mkdir(/root_copy): %v", err)
			}
			if err := syscall.Mount("/", "/root_copy", "", testMSBind|testMSRec, ""); err != nil {
				t.Fatalf("Mount(/ -> /root_copy, MS_BIND|MS_REC): %v", err)
			}
			copyProcF, err := os.Open("/root_copy/proc/self/mountinfo")
			if err != nil {
				t.Fatalf("Open(/root_copy/proc/self/mountinfo): %v", err)
			}
			if err := syscall.Unmount("/root_copy/proc", 0); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Unmount(/root_copy/proc) while open file held = %v, want EBUSY", err)
			}
			_ = copyProcF.Close()
			if err := syscall.Unmount("/root_copy", 0); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Unmount(/root_copy) with child /root_copy/proc = %v, want EBUSY", err)
			}
			if err := syscall.Unmount("/root_copy/proc", testMntExpire); !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("Unmount(/root_copy/proc, MNT_EXPIRE 1st) = %v, want EAGAIN", err)
			}
			if err := syscall.Unmount("/root_copy/proc", testMntExpire); err != nil {
				t.Fatalf("Unmount(/root_copy/proc, MNT_EXPIRE 2nd) = %v", err)
			}
			if err := syscall.Unmount("/root_copy", 0); err != nil {
				t.Fatalf("Unmount(/root_copy) = %v", err)
			}

			// Fail-closed fence checks for unmodeled flags and kernel filesystem types.
			for _, badFlag := range []uintptr{syscall.MS_SHARED, syscall.MS_PRIVATE, syscall.MS_SLAVE, syscall.MS_UNBINDABLE, syscall.MS_MOVE, syscall.MS_SYNCHRONOUS} {
				expectRefused(fmt.Sprintf("flag %#x", badFlag), func() {
					_ = syscall.Mount("none", "/mp", "", badFlag, "")
				})
			}

			// Exact in-bubble tmpfs super_options check: uid=7777,gid=7777 is emitted unconditionally
			// (matching shmem_show_options for 7777:7777 != 0 in the host's root userns) and mode=1777 is omitted.
			for _, dOpt := range []string{"", "mode=1777", "mode=01777", "uid=7777,gid=7777"} {
				if err := syscall.Mount("t_exact", "/mp", "tmpfs", 0, dOpt); err != nil {
					t.Fatalf("Mount t_exact (%q): %v", dOpt, err)
				}
				miExact, err := os.ReadFile("/proc/self/mountinfo")
				if err != nil {
					t.Fatalf("ReadFile mountinfo: %v", err)
				}
				if !bytes.Contains(miExact, []byte(" - tmpfs t_exact rw,uid=7777,gid=7777\n")) {
					t.Fatalf("mountinfo for data=%q missing exact super_options rw,uid=7777,gid=7777:\n%s", dOpt, miExact)
				}
				if err := syscall.Unmount("/mp", 0); err != nil {
					t.Fatalf("Unmount /mp: %v", err)
				}
			}
			for _, badFS := range []string{"fuse", "fuse.ocifs", "overlay", "ext4", "proc", "sysfs"} {
				expectRefused("fstype "+badFS, func() {
					_ = syscall.Mount("none", "/mp", badFS, 0, "")
				})
			}
			expectRefused("mount on /proc", func() {
				_ = syscall.Mount("none", "/proc", "tmpfs", 0, "")
			})
			expectRefused("bind from /proc", func() {
				_ = syscall.Mount("/proc", "/mp", "", testMSBind, "")
			})

			// Backed regular-file memfd reclamation across immediate Unmount (including synced-then-unlinked
			// files only reachable via syncedEntries!), unlinked file bind mounts, and delayed MNT_DETACH drain.
			baseBacked := os.DSTBackedNodeCount()
			if err := syscall.Mount("t_mem", "/mp", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount tmpfs: %v", err)
			}
			if err := os.Mkdir("/mp/sub", 0o755); err != nil {
				t.Fatalf("Mkdir: %v", err)
			}
			if err := os.WriteFile("/mp/a.bin", []byte("page1"), 0o644); err != nil {
				t.Fatalf("WriteFile a.bin: %v", err)
			}
			if err := os.WriteFile("/mp/sub/b.bin", []byte("page2"), 0o644); err != nil {
				t.Fatalf("WriteFile b.bin: %v", err)
			}
			if err := os.WriteFile("/mp/synced_unlinked.bin", []byte("wal"), 0o644); err != nil {
				t.Fatalf("WriteFile synced_unlinked.bin: %v", err)
			}
			mpDirF, err := os.Open("/mp")
			if err != nil {
				t.Fatalf("Open /mp: %v", err)
			}
			if err := mpDirF.Sync(); err != nil {
				t.Fatalf("mpDirF.Sync: %v", err)
			}
			_ = mpDirF.Close()
			if err := os.Remove("/mp/synced_unlinked.bin"); err != nil {
				t.Fatalf("Remove synced_unlinked.bin: %v", err)
			}
			if got := os.DSTBackedNodeCount(); got != baseBacked+2 {
				t.Fatalf("backed count after removing unpinned tmpfs file = %d, want %d", got, baseBacked+2)
			}
			if err := syscall.Unmount("/mp", 0); err != nil {
				t.Fatalf("Unmount: %v", err)
			}
			if got := os.DSTBackedNodeCount(); got != baseBacked {
				t.Fatalf("backed count after Unmount(0) = %d, want %d", got, baseBacked)
			}

			// File bind mount pins backing memfd after source unlink + parent Sync, and reclaims on Unmount!
			if err := os.WriteFile("/fb_src", []byte("mmap-bind"), 0o644); err != nil {
				t.Fatalf("WriteFile /fb_src: %v", err)
			}
			if err := os.WriteFile("/fb_mp", nil, 0o644); err != nil {
				t.Fatalf("WriteFile /fb_mp: %v", err)
			}
			if err := syscall.Mount("/fb_src", "/fb_mp", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount file bind: %v", err)
			}
			if err := os.Remove("/fb_src"); err != nil {
				t.Fatalf("Remove /fb_src: %v", err)
			}
			rootF, err := os.Open("/")
			if err != nil {
				t.Fatalf("Open /: %v", err)
			}
			_ = rootF.Sync()
			_ = rootF.Close()
			if got := os.DSTBackedNodeCount(); got != baseBacked+2 {
				t.Fatalf("backed count while file bind + underlying mp exist = %d, want %d", got, baseBacked+2)
			}
			fbF, err := os.OpenFile("/fb_mp", os.O_RDWR, 0)
			if err != nil {
				t.Fatalf("OpenFile /fb_mp: %v", err)
			}
			fbMap, err := syscall.Mmap(int(fbF.Fd()), 0, 9, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if err != nil {
				t.Fatalf("Mmap /fb_mp: %v", err)
			}
			if string(fbMap) != "mmap-bind" {
				t.Fatalf("Mmap(/fb_mp) = %q, want mmap-bind", fbMap)
			}
			_ = syscall.Munmap(fbMap)
			_ = fbF.Close()
			if err := syscall.Unmount("/fb_mp", 0); err != nil {
				t.Fatalf("Unmount /fb_mp: %v", err)
			}
			if got := os.DSTBackedNodeCount(); got != baseBacked+1 {
				t.Fatalf("backed count right after file bind unmount = %d, want %d", got, baseBacked+1)
			}
			if err := os.Remove("/fb_mp"); err != nil {
				t.Fatalf("Remove /fb_mp: %v", err)
			}
			rootF2, err := os.Open("/")
			if err != nil {
				t.Fatalf("Open / after Remove(/fb_mp): %v", err)
			}
			_ = rootF2.Sync()
			_ = rootF2.Close()
			if got := os.DSTBackedNodeCount(); got != baseBacked {
				t.Fatalf("backed count after underlying mp cleanup = %d, want %d", got, baseBacked)
			}

			// >1,024 tmpfs mount/unmount cycles keep st_dev strictly above root st_dev without wrap or collision.
			rootFI, err := os.Stat("/")
			if err != nil {
				t.Fatalf("Stat(/): %v", err)
			}
			seenDevs := map[uint64]bool{rootFI.Sys().(*syscall.Stat_t).Dev: true}
			for cycle := range 1030 {
				if err := syscall.Mount("cyc", "/mp", "tmpfs", 0, ""); err != nil {
					t.Fatalf("Mount cycle %d: %v", cycle, err)
				}
				mpFI, err := os.Stat("/mp")
				if err != nil {
					t.Fatalf("Stat(/mp) cycle %d: %v", cycle, err)
				}
				dev := mpFI.Sys().(*syscall.Stat_t).Dev
				if seenDevs[dev] {
					t.Fatalf("duplicate st_dev %#x at cycle %d", dev, cycle)
				}
				seenDevs[dev] = true
				if err := syscall.Unmount("/mp", 0); err != nil {
					t.Fatalf("Unmount cycle %d: %v", cycle, err)
				}
			}

			// Delayed MNT_DETACH reclamation across open File, mmap, os.Root, and cwd.
			if err := syscall.Mount("t_lazy", "/mp", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount t_lazy: %v", err)
			}
			if err := os.WriteFile("/mp/held.bin", []byte("held-bytes"), 0o644); err != nil {
				t.Fatalf("WriteFile held.bin: %v", err)
			}
			fHeld, err := os.OpenFile("/mp/held.bin", os.O_RDWR, 0)
			if err != nil {
				t.Fatalf("OpenFile: %v", err)
			}
			mm, err := syscall.Mmap(int(fHeld.Fd()), 0, 4, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if err != nil {
				t.Fatalf("Mmap: %v", err)
			}
			rHeld, err := os.OpenRoot("/mp")
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			if err := os.Chdir("/mp"); err != nil {
				t.Fatalf("Chdir: %v", err)
			}
			if err := syscall.Unmount("/mp", syscall.MNT_DETACH); err != nil {
				t.Fatalf("Unmount(MNT_DETACH): %v", err)
			}
			if got := os.DSTBackedNodeCount(); got != baseBacked+1 {
				t.Fatalf("backed count while pinned = %d, want %d", got, baseBacked+1)
			}
			_ = fHeld.Close()
			if got := os.DSTBackedNodeCount(); got != baseBacked+1 {
				t.Fatalf("backed count while mmap+Root+cwd remain = %d, want %d", got, baseBacked+1)
			}
			if err := syscall.Munmap(mm); err != nil {
				t.Fatalf("Munmap: %v", err)
			}
			_ = rHeld.Close()
			if got := os.DSTBackedNodeCount(); got != baseBacked+1 {
				t.Fatalf("backed count while cwd remains = %d, want %d", got, baseBacked+1)
			}
			if err := os.Chdir("/"); err != nil {
				t.Fatalf("Chdir(/): %v", err)
			}
			if got := os.DSTBackedNodeCount(); got != baseBacked {
				t.Fatalf("backed count after final drain = %d, want %d", got, baseBacked)
			}

			// Cloned /root_copy/proc prevents unlinking underlying /proc (isLocalMountpointLocked) and
			// blocks RemoveAll/Readdir on /root_copy from piercing into a shadowed root-disk /proc/secret!
			if err := syscall.Mount("/", "/root_copy", "", testMSBind|testMSRec, ""); err != nil {
				t.Fatalf("Mount(/ -> /root_copy, MS_BIND|MS_REC): %v", err)
			}
			if err := syscall.Unmount("/proc", syscall.MNT_DETACH); err != nil {
				t.Fatalf("Unmount(/proc, MNT_DETACH): %v", err)
			}
			if err := os.Mkdir("/proc", 0o755); err != nil {
				t.Fatalf("Mkdir(/proc) after detach: %v", err)
			}
			if err := os.Remove("/proc"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Remove(/proc) while /root_copy/proc is mounted = %v, want EBUSY", err)
			}
			if err := os.WriteFile("/proc/secret", []byte("keep"), 0o644); err != nil {
				t.Fatalf("WriteFile(/proc/secret): %v", err)
			}
			rcDir, err := os.Open("/root_copy")
			if err != nil {
				t.Fatalf("Open(/root_copy): %v", err)
			}
			_, rcReaddirErr := rcDir.Readdir(-1)
			_ = rcDir.Close()
			if !errors.Is(rcReaddirErr, os.DSTErrUnsupportedFS) {
				t.Fatalf("Readdir(/root_copy) over cloned /proc = %v, want DSTErrUnsupportedFS", rcReaddirErr)
			}
			if err := os.RemoveAll("/root_copy"); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("RemoveAll(/root_copy) over cloned /proc = %v, want DSTErrUnsupportedFS", err)
			}
			if sec, err := os.ReadFile("/proc/secret"); err != nil || string(sec) != "keep" {
				t.Fatalf("/proc/secret after RemoveAll(/root_copy) = %q, %v, want keep", sec, err)
			}
			if err := syscall.Unmount("/root_copy", syscall.MNT_DETACH); err != nil {
				t.Fatalf("Unmount(/root_copy, MNT_DETACH): %v", err)
			}

			// Mounting tmpfs onto "/" without chroot: "/" and "/." stay on rootMnt (nd_jump_root / LAST_DOT),
			// whereas "/.." crosses onto the stacked root mount via follow_dotdot's follow_mount!
			if err := syscall.Mount("over_slash", "/", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount(over_slash, /): %v", err)
			}
			if err := os.WriteFile("/../only_on_over_slash", []byte("top"), 0o644); err != nil {
				t.Fatalf("WriteFile(/../only_on_over_slash): %v", err)
			}
			slashDents, err := os.ReadDir("/")
			if err != nil {
				t.Fatalf("ReadDir(/): %v", err)
			}
			dotSlashDents, err := os.ReadDir("/.")
			if err != nil {
				t.Fatalf("ReadDir(/.): %v", err)
			}
			dotdotSlashDents, err := os.ReadDir("/..")
			if err != nil {
				t.Fatalf("ReadDir(/..): %v", err)
			}
			if len(slashDents) == 1 || len(dotSlashDents) != len(slashDents) {
				t.Fatalf("ReadDir(/) len=%d, ReadDir(/.) len=%d, expected rootMnt entries", len(slashDents), len(dotSlashDents))
			}
			if len(dotdotSlashDents) != 1 || dotdotSlashDents[0].Name() != "only_on_over_slash" {
				t.Fatalf("ReadDir(/..) = %v, want [only_on_over_slash]", dotdotSlashDents)
			}
			if err := syscall.Unmount("/", 0); err != nil {
				t.Fatalf("Unmount(/): %v", err)
			}
		})
	})
}

func TestDSTMountBackendSeamAndENOTCONN(t *testing.T) {
	if err := os.DSTAttachTestBackendMount("/mp", os.DSTTestMountBackendHooks{}); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("DSTAttachTestBackendMount outside bubble = %v, want ErrInvalid", err)
	}

	simulation.Run(11, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/parent/wedged", 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile("/parent/plain", []byte("ok"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if err := os.DSTAttachTestBackendMount("/no_such", os.DSTTestMountBackendHooks{}); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("attach missing = %v, want ENOENT", err)
			}
			if err := os.DSTAttachTestBackendMount("/parent/plain", os.DSTTestMountBackendHooks{}); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("attach file = %v, want ENOTDIR", err)
			}

			var (
				busyRefs     int
				disconnected bool
				statfsErr    syscall.Errno
				unmountCalls []bool
				drained      int
			)
			err := os.DSTAttachTestBackendMount("/parent/wedged", os.DSTTestMountBackendHooks{
				FSType: "fuse.ocifs",
				Source: "ocifs",
				Magic:  testFuseMagic,
				SuperOptions: func() string {
					return "fd=3,user_id=7777,group_id=7777"
				},
				Statfs: func() (uint64, uint64, uint64, uint64, uint64, uint64, syscall.Errno) {
					if statfsErr != 0 {
						return 0, 0, 0, 0, 0, 0, statfsErr
					}
					return 0, 2048, 1024, 900, 500, 400, 0
				},
				BusyRefs:     func() int { return busyRefs },
				Disconnected: func() bool { return disconnected },
				OnUnmount:    func(lazy bool) { unmountCalls = append(unmountCalls, lazy) },
				OnFinalDrain: func() { drained++ },
			})
			if err != nil {
				t.Fatalf("DSTAttachTestBackendMount: %v", err)
			}

			// Verify mountinfo super_options and custom statfs.
			mi, err := os.ReadFile("/proc/self/mountinfo")
			if err != nil {
				t.Fatalf("ReadFile mountinfo: %v", err)
			}
			if !bytes.Contains(mi, []byte(" - fuse.ocifs ocifs rw,fd=3,user_id=7777,group_id=7777\n")) {
				t.Fatalf("mountinfo missing backend super_options:\n%s", mi)
			}
			var stfs syscall.Statfs_t
			if err := syscall.Statfs("/parent/wedged", &stfs); err != nil {
				t.Fatalf("Statfs: %v", err)
			}
			if int64(stfs.Type) != testFuseMagic || stfs.Bsize != 4096 || stfs.Blocks != 2048 || stfs.Bavail != 900 {
				t.Fatalf("Statfs = %+v", stfs)
			}
			statfsErr = syscall.EIO
			if err := syscall.Statfs("/parent/wedged", &stfs); !errors.Is(err, syscall.EIO) {
				t.Fatalf("Statfs error propagation = %v, want EIO", err)
			}
			statfsErr = 0

			// Open file + open Root + child tmpfs mount before disconnecting.
			if err := os.Mkdir("/parent/wedged/sub", 0o755); err != nil {
				t.Fatalf("Mkdir in backend: %v", err)
			}
			if err := os.Mkdir("/parent/wedged/child_mp", 0o755); err != nil {
				t.Fatalf("Mkdir child_mp in backend: %v", err)
			}
			if err := syscall.Mount("healthy_child", "/parent/wedged/child_mp", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount healthy_child in backend: %v", err)
			}
			if err := os.WriteFile("/parent/wedged/in_fuse", []byte("data"), 0o644); err != nil {
				t.Fatalf("WriteFile in backend: %v", err)
			}
			childMPF, err := os.Open("/parent/wedged/child_mp")
			if err != nil {
				t.Fatalf("Open child_mp: %v", err)
			}
			if err := childMPF.Chdir(); err != nil {
				t.Fatalf("childMPF.Chdir: %v", err)
			}
			_ = childMPF.Close()
			openF, err := os.Open("/parent/wedged/in_fuse")
			if err != nil {
				t.Fatalf("Open in backend: %v", err)
			}
			openR, err := os.OpenRoot("/parent/wedged")
			if err != nil {
				t.Fatalf("OpenRoot on backend: %v", err)
			}
			parentR, err := os.OpenRoot("/parent")
			if err != nil {
				t.Fatalf("OpenRoot(/parent): %v", err)
			}
			defer parentR.Close()

			// Pending async backend reference blocks non-lazy Unmount with EBUSY even without VFS openRefs.
			busyRefs = 1
			// Transition backend to disconnected (ENOTCONN, e.g. crashed FUSE daemon).
			disconnected = true

			if _, err := os.Stat("/parent/wedged"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("Stat(wedged) = %v, want ENOTCONN", err)
			}
			// Relative ".." from healthy child tmpfs mount "/parent/wedged/child_mp" steps out onto disconnected wedged -> terminalDir ENOTCONN!
			if _, err := os.Stat(".."); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("Stat(..) from healthy child mount into disconnected parent = %v, want ENOTCONN", err)
			}
			if err := os.Chdir("/"); err != nil {
				t.Fatalf("Chdir(/): %v", err)
			}
			if err := syscall.Unmount("/parent/wedged/child_mp", syscall.MNT_DETACH); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("Unmount child through disconnected parent = %v, want ENOTCONN", err)
			}
			disconnected = false
			if err := syscall.Unmount("/parent/wedged/child_mp", 0); err != nil {
				t.Fatalf("Unmount healthy_child after reconnect: %v", err)
			}
			// File bind mount from backend's /parent/wedged/in_fuse onto /parent/f_mp: slashed parentR ops
			// run doInRoot lstatat before asserting ModeDir, surfacing ENOTCONN rather than ENOTDIR when disconnected!
			if err := os.WriteFile("/parent/f_mp", []byte("under"), 0o644); err != nil {
				t.Fatalf("WriteFile /parent/f_mp: %v", err)
			}
			if err := syscall.Mount("/parent/wedged/in_fuse", "/parent/f_mp", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount file bind /parent/f_mp: %v", err)
			}
			disconnected = true
			for _, op := range []struct {
				name string
				fn   func() error
			}{
				{"Remove(f_mp/)", func() error { return parentR.Remove("f_mp/") }},
				{"Symlink(x, f_mp/)", func() error { return parentR.Symlink("x", "f_mp/") }},
				{"Link(plain, f_mp/)", func() error { return parentR.Link("plain", "f_mp/") }},
				{"Link(f_mp/, ../escape)", func() error { return parentR.Link("f_mp/", "../escape") }},
				{"Link(f_mp, fresh_link)", func() error { return parentR.Link("f_mp", "fresh_link") }},
				{"Rename(f_mp/, moved)", func() error { return parentR.Rename("f_mp/", "moved") }},
				{"Rename(plain, f_mp/)", func() error { return parentR.Rename("plain", "f_mp/") }},
			} {
				if err := op.fn(); !errors.Is(err, syscall.ENOTCONN) {
					t.Fatalf("parentR.%s on disconnected file bind = %v, want ENOTCONN", op.name, err)
				}
			}
			// Unslashed oldname on disconnected mountpoints fails with newname's doInRoot error before linkat(2) crosses oldname.
			if err := parentR.Link("wedged", "../escape"); err == nil || errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Link(wedged, ../escape) = %v, want escape refusal (not ENOTCONN)", err)
			}
			if err := parentR.Link("wedged", "no_dir/dst"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("parentR.Link(wedged, no_dir/dst) = %v, want ENOENT", err)
			}
			if err := parentR.Link("f_mp", "plain/"); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("parentR.Link(f_mp, plain/) = %v, want ENOTDIR", err)
			}
			if err := parentR.Link("wedged/", "../escape"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Link(wedged/, ../escape) = %v, want ENOTCONN", err)
			}
			if err := parentR.Link("wedged", "fresh_link"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Link(wedged, fresh_link) = %v, want ENOTCONN", err)
			}
			// Non-lazy Unmount(0) of secondary bind mount /parent/f_mp succeeds even while busyRefs==1 on the
			// shared superblock (since /parent/wedged remains attached) without firing OnUnmount early!
			if err := syscall.Unmount("/parent/f_mp", 0); err != nil {
				t.Fatalf("Unmount(/parent/f_mp, 0): %v", err)
			}
			if err := os.Remove("/parent/f_mp"); err != nil {
				t.Fatalf("Remove(/parent/f_mp): %v", err)
			}
			// RemoveAll on a 0o500 non-writable directory containing a file bind mount:
			// unlinkat fails EACCES, then openDirAt crosses the file bind mount (surfacing ENOTCONN when
			// disconnected, and clearing MNT_EXPIRE before returning EACCES when connected).
			disconnected = false
			if err := os.Mkdir("/parent/ro500", 0o755); err != nil {
				t.Fatalf("Mkdir /parent/ro500: %v", err)
			}
			if err := os.WriteFile("/parent/ro500/f_mp", []byte("under"), 0o644); err != nil {
				t.Fatalf("WriteFile /parent/ro500/f_mp: %v", err)
			}
			if err := syscall.Mount("/parent/wedged/in_fuse", "/parent/ro500/f_mp", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /parent/ro500/f_mp: %v", err)
			}
			if err := os.Chmod("/parent/ro500", 0o500); err != nil {
				t.Fatalf("Chmod /parent/ro500: %v", err)
			}
			disconnected = true
			if err := os.RemoveAll("/parent/ro500"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("RemoveAll(/parent/ro500) over disconnected file bind = %v, want ENOTCONN", err)
			}
			disconnected = false
			if err := syscall.Unmount("/parent/ro500/f_mp", testMntExpire); !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("Unmount(ro500/f_mp, MNT_EXPIRE 1st) = %v, want EAGAIN", err)
			}
			if err := os.RemoveAll("/parent/ro500"); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("RemoveAll(/parent/ro500) over connected file bind = %v, want EACCES", err)
			}
			if err := syscall.Unmount("/parent/ro500/f_mp", testMntExpire); !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("Unmount(ro500/f_mp, MNT_EXPIRE after RemoveAll touch) = %v, want EAGAIN", err)
			}
			if err := os.Chmod("/parent/ro500", 0o755); err != nil {
				t.Fatalf("Chmod /parent/ro500 0755: %v", err)
			}
			if err := syscall.Unmount("/parent/ro500/f_mp", 0); err != nil {
				t.Fatalf("Unmount /parent/ro500/f_mp: %v", err)
			}
			if err := os.RemoveAll("/parent/ro500"); err != nil {
				t.Fatalf("RemoveAll /parent/ro500 cleanup: %v", err)
			}
			disconnected = true
			if _, err := os.Lstat("/parent/wedged"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("Lstat(wedged) = %v, want ENOTCONN", err)
			}
			if _, err := os.Stat("/parent/wedged/in_fuse"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("Stat(wedged/in_fuse) = %v, want ENOTCONN", err)
			}
			buf := make([]byte, 8)
			if _, err := openF.Read(buf); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("openF.Read on disconnected mount = %v, want ENOTCONN", err)
			}
			if err := syscall.Fstatfs(int(openF.Fd()), &stfs); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("Fstatfs on disconnected mount = %v, want ENOTCONN", err)
			}
			if _, err := openR.Stat("."); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("openR.Stat(.) on disconnected mount = %v, want ENOTCONN", err)
			}
			if _, err := openR.Stat("in_fuse"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("openR.Stat(in_fuse) = %v, want ENOTCONN", err)
			}
			if err := parentR.MkdirAll("wedged/sub", 0o755); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.MkdirAll(wedged/sub) = %v, want ENOTCONN", err)
			}
			if err := parentR.MkdirAll("wedged", 0o755); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("parentR.MkdirAll(wedged) = %v, want EEXIST", err)
			}
			if err := parentR.MkdirAll("wedged/", 0o755); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("parentR.MkdirAll(wedged/) = %v, want EEXIST", err)
			}
			if err := os.MkdirAll("/parent/wedged", 0o755); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("os.MkdirAll(/parent/wedged) = %v, want EEXIST", err)
			}
			if err := os.Symlink("wedged", "/parent/sym_wedged"); err != nil {
				t.Fatalf("Symlink sym_wedged: %v", err)
			}
			if err := parentR.MkdirAll("sym_wedged", 0o755); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.MkdirAll(sym_wedged) = %v, want ENOTCONN", err)
			}
			_ = os.Remove("/parent/sym_wedged")
			if err := openR.MkdirAll("a/b", 0o755); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("openR.MkdirAll(a/b) = %v, want ENOTCONN", err)
			}
			if err := openR.MkdirAll("only", 0o755); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("openR.MkdirAll(only) = %v, want ENOTCONN", err)
			}
			if err := os.Mkdir("/parent/existing_dir", 0o755); err != nil {
				t.Fatalf("Mkdir existing_dir: %v", err)
			}
			if err := parentR.Rename("wedged", "existing_dir"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Rename(wedged, existing_dir) = %v, want ENOTCONN", err)
			}
			if err := parentR.Rename("plain", "wedged"); !errors.Is(err, syscall.EISDIR) {
				t.Fatalf("parentR.Rename(plain, wedged) = %v, want EISDIR", err)
			}

			// Slashed vs unslashed parent Root operations over disconnected mountpoint:
			// unslashed Remove hits d_mountpoint EBUSY, whereas slashed Remove/Rename/Symlink/Link hit doInRoot lstatat ENOTCONN!
			if err := parentR.Remove("wedged"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("parentR.Remove(wedged) = %v, want EBUSY", err)
			}
			if err := parentR.Remove("wedged/"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Remove(wedged/) = %v, want ENOTCONN", err)
			}
			if err := parentR.Symlink("x", "wedged/"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Symlink(x, wedged/) = %v, want ENOTCONN", err)
			}
			if err := parentR.Link("plain", "wedged/"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Link(plain, wedged/) = %v, want ENOTCONN", err)
			}
			if err := parentR.Rename("wedged/", "moved"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Rename(wedged/, moved) = %v, want ENOTCONN", err)
			}
			if err := parentR.Rename("plain", "wedged/"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Rename(plain, wedged/) = %v, want ENOTCONN", err)
			}
			if err := parentR.Rename("wedged", "moved/"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("parentR.Rename(wedged, moved/) = %v, want ENOTCONN", err)
			}
			if err := os.RemoveAll("/parent/wedged"); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("RemoveAll(/parent/wedged) = %v, want ENOTCONN", err)
			}

			// Unrooted ReadDir on /parent succeeds without touching wedged; de.Info() surfaces ENOTCONN;
			// File.Readdir and rooted ReadDir eagerly lstatat and fail ENOTCONN.
			dents, err := os.ReadDir("/parent")
			if err != nil || len(dents) != 3 {
				t.Fatalf("os.ReadDir(/parent) = %v, %v; want 3 entries", dents, err)
			}
			for _, de := range dents {
				_, ierr := de.Info()
				if de.Name() == "wedged" && !errors.Is(ierr, syscall.ENOTCONN) {
					t.Fatalf("de.Info(wedged) = %v, want ENOTCONN", ierr)
				}
				if de.Name() != "wedged" && ierr != nil {
					t.Fatalf("de.Info(%s) = %v, want nil", de.Name(), ierr)
				}
			}
			pf, err := os.Open("/parent")
			if err != nil {
				t.Fatalf("Open(/parent): %v", err)
			}
			_, rerr := pf.Readdir(-1)
			_ = pf.Close()
			if !errors.Is(rerr, syscall.ENOTCONN) {
				t.Fatalf("File.Readdir(/parent) = %v, want ENOTCONN", rerr)
			}
			rpf, err := parentR.Open(".")
			if err != nil {
				t.Fatalf("parentR.Open(.): %v", err)
			}
			_, rerr = rpf.ReadDir(-1)
			_ = rpf.Close()
			if !errors.Is(rerr, syscall.ENOTCONN) {
				t.Fatalf("Root.Open.ReadDir(/parent) = %v, want ENOTCONN", rerr)
			}

			// Closing open handles on a disconnected mount succeeds cleanly.
			if err := openF.Close(); err != nil {
				t.Fatalf("openF.Close: %v", err)
			}
			// Pin via cwd while closing openR first so we also test busyRefs==1 with zero openRefs/cwdRefs!
			if err := openR.Close(); err != nil {
				t.Fatalf("openR.Close: %v", err)
			}
			// With openRefs==0 and cwdRefs==0, busyRefs==1 alone blocks non-lazy Unmount with EBUSY!
			if err := syscall.Unmount("/parent/wedged", 0); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Unmount(wedged, 0) with busyRefs=1 alone = %v, want EBUSY", err)
			}
			busyRefs = 0
			// MNT_EXPIRE on an unbusy disconnected mount marks expiring (EAGAIN), and parentR.MkdirAll("wedged")'s
			// post-EEXIST lstatat lookup clears expiring so the next MNT_EXPIRE returns EAGAIN again!
			if err := syscall.Unmount("/parent/wedged", testMntExpire); !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("Unmount(wedged, MNT_EXPIRE 1st) = %v, want EAGAIN", err)
			}
			if err := parentR.MkdirAll("wedged", 0o755); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("parentR.MkdirAll(wedged) = %v, want EEXIST", err)
			}
			if err := syscall.Unmount("/parent/wedged", testMntExpire); !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("Unmount(wedged, MNT_EXPIRE after MkdirAll touch) = %v, want EAGAIN", err)
			}
			// Re-attach a fresh backend mount to test MNT_DETACH OnUnmount(true) followed by delayed OnFinalDrain on openR.Close().
			disconnected = false
			if err := syscall.Unmount("/parent/wedged", 0); err != nil {
				t.Fatalf("Unmount(wedged, 0) once idle = %v", err)
			}
			if !slices.Equal(unmountCalls, []bool{false}) || drained != 1 {
				t.Fatalf("after non-lazy Unmount: unmountCalls=%v drained=%d", unmountCalls, drained)
			}
			unmountCalls = nil
			drained = 0
			if err := os.DSTAttachTestBackendMount("/parent/wedged", os.DSTTestMountBackendHooks{
				OnUnmount:    func(lazy bool) { unmountCalls = append(unmountCalls, lazy) },
				OnFinalDrain: func() { drained++ },
			}); err != nil {
				t.Fatalf("re-attach backend: %v", err)
			}
			openR2, err := os.OpenRoot("/parent/wedged")
			if err != nil {
				t.Fatalf("OpenRoot2: %v", err)
			}
			if err := syscall.Unmount("/parent/wedged", syscall.MNT_DETACH); err != nil {
				t.Fatalf("Unmount(wedged, MNT_DETACH) = %v", err)
			}
			if !slices.Equal(unmountCalls, []bool{true}) || drained != 0 {
				t.Fatalf("after MNT_DETACH: unmountCalls=%v drained=%d", unmountCalls, drained)
			}
			if err := openR2.Close(); err != nil {
				t.Fatalf("openR2.Close: %v", err)
			}
			if drained != 1 {
				t.Fatalf("after openR2.Close: drained=%d, want 1", drained)
			}

			// Closed-while-blocked Flock and F_OFD_SETLKW on a backend mount that
			// disconnects before wakeup must return ENOTCONN and still drain the mount.
			const fcntlOFDSetlk = 37
			const fcntlOFDSetlkw = 38
			for _, useOFD := range []bool{false, true} {
				disconnected = false
				unmountCalls = nil
				drained = 0
				if err := os.DSTAttachTestBackendMount("/parent/wedged", os.DSTTestMountBackendHooks{
					Disconnected: func() bool { return disconnected },
					OnUnmount:    func(lazy bool) { unmountCalls = append(unmountCalls, lazy) },
					OnFinalDrain: func() { drained++ },
				}); err != nil {
					t.Fatalf("attach backend (useOFD=%v): %v", useOFD, err)
				}
				if err := os.WriteFile("/parent/wedged/lk", []byte("x"), 0o644); err != nil {
					t.Fatalf("WriteFile backend lk (useOFD=%v): %v", useOFD, err)
				}
				bh, err := os.OpenFile("/parent/wedged/lk", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("open bh: %v", err)
				}
				bw, err := os.OpenFile("/parent/wedged/lk", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("open bw: %v", err)
				}
				bhFD, bwFD := bh.Fd(), bw.Fd()
				if useOFD {
					if err := syscall.FcntlFlock(bhFD, fcntlOFDSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Len: 8}); err != nil {
						t.Fatalf("bh OFD lock: %v", err)
					}
				} else {
					if err := syscall.Flock(int(bhFD), syscall.LOCK_EX); err != nil {
						t.Fatalf("bh Flock: %v", err)
					}
				}
				wEntered := make(chan struct{})
				wDone := make(chan error, 1)
				go func() {
					close(wEntered)
					if useOFD {
						wDone <- syscall.FcntlFlock(bwFD, fcntlOFDSetlkw, &syscall.Flock_t{Type: syscall.F_WRLCK, Len: 8})
					} else {
						wDone <- syscall.Flock(int(bwFD), syscall.LOCK_EX)
					}
				}()
				<-wEntered
				time.Sleep(5 * time.Millisecond)
				if err := bw.Close(); err != nil {
					t.Fatalf("bw.Close: %v", err)
				}
				disconnected = true
				if err := bh.Close(); err != nil {
					t.Fatalf("bh.Close: %v", err)
				}
				if wErr := <-wDone; !errors.Is(wErr, syscall.ENOTCONN) {
					t.Fatalf("closed-while-blocked waiter on disconnected backend (useOFD=%v) = %v, want ENOTCONN", useOFD, wErr)
				}
				if err := syscall.Unmount("/parent/wedged", 0); err != nil {
					t.Fatalf("Unmount(wedged, 0) after ENOTCONN waiter drain (useOFD=%v) = %v, want nil", useOFD, err)
				}
				if drained != 1 {
					t.Fatalf("drained after ENOTCONN waiter drain (useOFD=%v) = %d, want 1", useOFD, drained)
				}
			}

			// os.RemoveAll("..") ascending from a healthy child mount into a disconnected
			// parent backend mount must fail immediately with ENOTCONN without unlinking
			// entries in either mount.
			disconnected = false
			if err := os.DSTAttachTestBackendMount("/parent/wedged", os.DSTTestMountBackendHooks{
				Disconnected: func() bool { return disconnected },
			}); err != nil {
				t.Fatalf("attach backend for RemoveAll(..): %v", err)
			}
			if err := os.WriteFile("/parent/wedged/in_fuse", []byte("keep"), 0o644); err != nil {
				t.Fatalf("WriteFile in_fuse: %v", err)
			}
			if err := os.Mkdir("/parent/wedged/child_mp", 0o755); err != nil {
				t.Fatalf("Mkdir child_mp: %v", err)
			}
			if err := syscall.Mount("c", "/parent/wedged/child_mp", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount child_mp: %v", err)
			}
			if err := os.WriteFile("/parent/wedged/child_mp/healthy.txt", []byte("ok"), 0o644); err != nil {
				t.Fatalf("WriteFile healthy.txt: %v", err)
			}
			if err := os.Chdir("/parent/wedged/child_mp"); err != nil {
				t.Fatalf("Chdir child_mp: %v", err)
			}
			disconnected = true
			if err := os.RemoveAll(".."); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("os.RemoveAll(\"..\") into disconnected parent mount = %v, want ENOTCONN", err)
			}
			if _, err := os.Stat("healthy.txt"); err != nil {
				t.Fatalf("healthy.txt unlinked despite ENOTCONN on parent: %v", err)
			}
			disconnected = false
			if err := os.Chdir("/"); err != nil {
				t.Fatalf("Chdir /: %v", err)
			}
			if _, err := os.Stat("/parent/wedged/in_fuse"); err != nil {
				t.Fatalf("in_fuse unlinked inside disconnected mount: %v", err)
			}
			if err := syscall.Unmount("/parent/wedged/child_mp", 0); err != nil {
				t.Fatalf("Unmount child_mp: %v", err)
			}
			if err := syscall.Unmount("/parent/wedged", 0); err != nil {
				t.Fatalf("Unmount wedged: %v", err)
			}
		})
	})
}

func TestDSTMountHostFSFaultScopingCrashHostAndIsolation(t *testing.T) {
	opts := simulation.Options{CrashTear: true}
	simulation.RunWith(19, opts, func() {
		simulation.Host("hA", func() {
			if err := os.MkdirAll("/durable", 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile("/durable/under.txt", []byte("root-disk"), 0o644); err != nil {
				t.Fatalf("WriteFile under.txt: %v", err)
			}
			if err := os.MkdirAll("/ephem", 0o755); err != nil {
				t.Fatalf("MkdirAll /ephem: %v", err)
			}
			if err := os.WriteFile("/ephem/shadow.txt", []byte("shadowed-on-root"), 0o644); err != nil {
				t.Fatalf("WriteFile shadow.txt: %v", err)
			}
			if err := os.MkdirAll("/bind_view", 0o755); err != nil {
				t.Fatalf("MkdirAll /bind_view: %v", err)
			}
			rootDirF, err := os.Open("/")
			if err != nil {
				t.Fatalf("Open /: %v", err)
			}
			_ = rootDirF.Sync()
			_ = rootDirF.Close()

			// Mount tmpfs on /ephem and bind-mount /durable onto /bind_view.
			if err := syscall.Mount("ram", "/ephem", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount tmpfs: %v", err)
			}
			if err := os.WriteFile("/ephem/ram.txt", []byte("in-ram"), 0o644); err != nil {
				t.Fatalf("WriteFile ram.txt: %v", err)
			}
			if err := syscall.Mount("/durable", "/bind_view", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount bind: %v", err)
			}

			// Write and sync a durable file through the writable bind mount!
			bf, err := os.OpenFile("/bind_view/via_bind.txt", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				t.Fatalf("OpenFile via_bind.txt: %v", err)
			}
			if _, err := bf.Write([]byte("persisted-via-bind")); err != nil {
				t.Fatalf("Write via_bind: %v", err)
			}
			if err := bf.Sync(); err != nil {
				t.Fatalf("bf.Sync: %v", err)
			}
			_ = bf.Close()
			bdir, err := os.Open("/bind_view")
			if err != nil {
				t.Fatalf("Open /bind_view: %v", err)
			}
			if err := bdir.Sync(); err != nil {
				t.Fatalf("bdir.Sync: %v", err)
			}
			_ = bdir.Close()

			// Physical root-disk faults (FailDisk, FailWriteback, SlowDisk, LimitDisk) hit root-disk Roots/files, NOT tmpfs!
			simulation.SlowDisk("hA", 50*time.Millisecond)
			t0 := time.Now()
			if _, err := os.Stat("/ephem/ram.txt"); err != nil {
				t.Fatalf("Stat tmpfs under SlowDisk: %v", err)
			}
			rEphem, err := os.OpenRoot("/ephem")
			if err != nil {
				t.Fatalf("OpenRoot /ephem: %v", err)
			}
			// Exercise concurrent Root.Close() while an operation holds r.refs > 0 (decref releases mount ref!).
			rDur, err := os.OpenRoot("/durable")
			if err != nil {
				t.Fatalf("OpenRoot /durable: %v", err)
			}
			if elapsed := time.Since(t0); elapsed != 50*time.Millisecond {
				t.Fatalf("OpenRoot(/durable) elapsed %v, want 50ms", elapsed)
			}
			inOp := make(chan struct{})
			go func() {
				close(inOp)
				_, _ = rDur.Stat("via_bind.txt")
			}()
			<-inOp
			time.Sleep(10 * time.Millisecond)
			_ = rDur.Close()
			time.Sleep(50 * time.Millisecond)

			t1 := time.Now()
			if _, err := rEphem.Stat("ram.txt"); err != nil {
				t.Fatalf("rEphem.Stat under SlowDisk: %v", err)
			}
			if _, err := rEphem.Stat("missing_dir/leaf"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("rEphem.Stat(missing_dir/leaf) = %v, want ENOENT", err)
			}
			if _, err := rEphem.Stat(""); err == nil {
				t.Fatalf("rEphem.Stat(\"\") unexpectedly succeeded")
			}
			if _, err := rEphem.Stat("/abs"); err == nil {
				t.Fatalf("rEphem.Stat(\"/abs\") unexpectedly succeeded")
			}
			if _, err := os.Stat("/ephem/missing_dir/leaf"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("os.Stat(/ephem/missing_dir/leaf) = %v, want ENOENT", err)
			}
			// No-follow operations on a symlink stored on tmpfs pointing to the root disk stay 0ms on tmpfs,
			// whereas following that symlink (os.Stat / rEphem.Stat) touches the physical root disk (50ms)!
			if err := os.Symlink("/durable/under.txt", "/ephem/sym_to_root"); err != nil {
				t.Fatalf("Symlink /ephem/sym_to_root: %v", err)
			}
			if _, err := os.Lstat("/ephem/sym_to_root"); err != nil {
				t.Fatalf("Lstat(/ephem/sym_to_root): %v", err)
			}
			if _, err := rEphem.Lstat("sym_to_root"); err != nil {
				t.Fatalf("rEphem.Lstat(sym_to_root): %v", err)
			}
			if _, err := os.Readlink("/ephem/sym_to_root"); err != nil {
				t.Fatalf("Readlink(/ephem/sym_to_root): %v", err)
			}
			if _, err := rEphem.Readlink("sym_to_root"); err != nil {
				t.Fatalf("rEphem.Readlink(sym_to_root): %v", err)
			}
			if err := os.Lchown("/ephem/sym_to_root", -1, -1); err != nil {
				t.Fatalf("Lchown(/ephem/sym_to_root): %v", err)
			}
			if err := rEphem.Lchown("sym_to_root", -1, -1); err != nil {
				t.Fatalf("rEphem.Lchown(sym_to_root): %v", err)
			}
			if err := syscall.Unmount("/ephem/sym_to_root", testUmountNoFol); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Unmount(sym_to_root, UMOUNT_NOFOLLOW) = %v, want EINVAL", err)
			}
			if elapsed := time.Since(t1); elapsed != 0 {
				t.Fatalf("tmpfs lookups/no-follow symlink ops incurred SlowDisk latency %v, want 0", elapsed)
			}
			tFollowSym := time.Now()
			if _, err := os.Stat("/ephem/sym_to_root"); err != nil {
				t.Fatalf("Stat(/ephem/sym_to_root): %v", err)
			}
			if elapsed := time.Since(tFollowSym); elapsed != 50*time.Millisecond {
				t.Fatalf("Stat(/ephem/sym_to_root) elapsed %v, want 50ms", elapsed)
			}
			tRemoveTmpSym := time.Now()
			if err := os.Remove("/ephem/sym_to_root"); err != nil {
				t.Fatalf("Remove(/ephem/sym_to_root): %v", err)
			}
			if elapsed := time.Since(tRemoveTmpSym); elapsed != 0 {
				t.Fatalf("Remove(/ephem/sym_to_root) elapsed %v, want 0", elapsed)
			}
			rSlash, err := os.OpenRoot("/")
			if err != nil {
				t.Fatalf("OpenRoot(/): %v", err)
			}
			tSlash := time.Now()
			if _, err := rSlash.Stat("ephem/ram.txt"); err != nil {
				t.Fatalf("rSlash.Stat(ephem/ram.txt): %v", err)
			}
			if elapsed := time.Since(tSlash); elapsed != 0 {
				t.Fatalf("rSlash.Stat(ephem/ram.txt) incurred SlowDisk latency %v, want 0", elapsed)
			}
			_ = rSlash.Close()

			// Cross-mount bind of root-disk /durable inside tmpfs /ephem/dur_in_tmpfs MUST incur SlowDisk,
			// as must two-path Rename/Mount when either path is on the physical root disk, and non-bind Mount with source="/proc"!
			if err := os.Mkdir("/ephem/dur_in_tmpfs", 0o755); err != nil {
				t.Fatalf("Mkdir /ephem/dur_in_tmpfs: %v", err)
			}
			tBindMixed := time.Now()
			if err := syscall.Mount("/durable", "/ephem/dur_in_tmpfs", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /durable -> /ephem/dur_in_tmpfs: %v", err)
			}
			if elapsed := time.Since(tBindMixed); elapsed != 50*time.Millisecond {
				t.Fatalf("mixed MS_BIND(/durable -> tmpfs) elapsed %v, want 50ms", elapsed)
			}
			tRootCross := time.Now()
			if _, err := rEphem.Stat("dur_in_tmpfs/via_bind.txt"); err != nil {
				t.Fatalf("rEphem.Stat(dur_in_tmpfs/via_bind.txt): %v", err)
			}
			if elapsed := time.Since(tRootCross); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.Stat into root-disk bind mount elapsed %v, want 50ms", elapsed)
			}
			// Parent-entry ops (Remove/Root.Remove/Mkdir) on a mountpoint act on the parent directory's mount:
			// removing /ephem/dur_in_tmpfs fails EBUSY in RAM (0ms), while removing /ephem fails EBUSY on root disk (50ms)!
			tRmDurInTmpfs := time.Now()
			if err := os.Remove("/ephem/dur_in_tmpfs"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Remove(/ephem/dur_in_tmpfs) = %v, want EBUSY", err)
			}
			if err := rEphem.Remove("dur_in_tmpfs"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("rEphem.Remove(dur_in_tmpfs) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tRmDurInTmpfs); elapsed != 0 {
				t.Fatalf("Remove of mountpoint inside tmpfs parent elapsed %v, want 0", elapsed)
			}
			tRmEphemOnRoot := time.Now()
			if err := os.Remove("/ephem"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Remove(/ephem) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tRmEphemOnRoot); elapsed != 50*time.Millisecond {
				t.Fatalf("Remove(/ephem) on root-disk parent elapsed %v, want 50ms", elapsed)
			}
			if err := os.Mkdir("/ephem_empty", 0o755); err != nil {
				t.Fatalf("Mkdir /ephem_empty: %v", err)
			}
			if err := syscall.Mount("ram_empty", "/ephem_empty", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount /ephem_empty: %v", err)
			}
			rSlashRm, err := os.OpenRoot("/")
			if err != nil {
				t.Fatalf("OpenRoot(/) for RemoveAll: %v", err)
			}
			tRmAllRootMP := time.Now()
			if err := os.RemoveAll("/ephem_empty"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("os.RemoveAll(/ephem_empty) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tRmAllRootMP); elapsed != 50*time.Millisecond {
				t.Fatalf("os.RemoveAll(/ephem_empty) on root-disk parent elapsed %v, want 50ms", elapsed)
			}
			tRootRmAllMP := time.Now()
			if err := rSlashRm.RemoveAll("ephem_empty"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("rSlashRm.RemoveAll(ephem_empty) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tRootRmAllMP); elapsed != 50*time.Millisecond {
				t.Fatalf("rSlashRm.RemoveAll(ephem_empty) on root-disk parent elapsed %v, want 50ms", elapsed)
			}
			// Root.Readlink crosses terminal mounts (0ms on rSlashRm.Readlink("ephem_empty"), 50ms on rEphem.Readlink("dur_in_tmpfs")),
			// slashed Root.Remove("ephem_empty/") charges 50ms for "/" parent, and RemoveAll on a tmpfs subtree containing
			// a nested physical-disk bind mount (/ephem/sub_with_disk/dur_nested) charges 50ms while pure tmpfs RemoveAll stays 0ms!
			tRlEphem := time.Now()
			if _, err := rSlashRm.Readlink("ephem_empty"); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("rSlashRm.Readlink(ephem_empty) = %v, want EINVAL", err)
			}
			if elapsed := time.Since(tRlEphem); elapsed != 0 {
				t.Fatalf("rSlashRm.Readlink(ephem_empty) elapsed %v, want 0", elapsed)
			}
			tRlDurInTmp := time.Now()
			if _, err := rEphem.Readlink("dur_in_tmpfs"); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("rEphem.Readlink(dur_in_tmpfs) = %v, want EINVAL", err)
			}
			if elapsed := time.Since(tRlDurInTmp); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.Readlink(dur_in_tmpfs) elapsed %v, want 50ms", elapsed)
			}
			tSlashRmParent := time.Now()
			if err := rSlashRm.Remove("ephem_empty/"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("rSlashRm.Remove(ephem_empty/) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tSlashRmParent); elapsed != 50*time.Millisecond {
				t.Fatalf("rSlashRm.Remove(ephem_empty/) elapsed %v, want 50ms", elapsed)
			}
			if err := os.MkdirAll("/ephem/pure_tmp/leaf", 0o755); err != nil {
				t.Fatalf("MkdirAll /ephem/pure_tmp/leaf: %v", err)
			}
			tPureTmpRmAll := time.Now()
			if err := os.RemoveAll("/ephem/pure_tmp"); err != nil {
				t.Fatalf("os.RemoveAll(/ephem/pure_tmp): %v", err)
			}
			if err := os.MkdirAll("/ephem/pure_tmp2/leaf", 0o755); err != nil {
				t.Fatalf("MkdirAll /ephem/pure_tmp2/leaf: %v", err)
			}
			if err := rEphem.RemoveAll("pure_tmp2"); err != nil {
				t.Fatalf("rEphem.RemoveAll(pure_tmp2): %v", err)
			}
			if err := os.RemoveAll("/ephem/no_such_dir/leaf"); err != nil {
				t.Fatalf("os.RemoveAll(missing parent): %v", err)
			}
			if err := os.WriteFile("/ephem/rm_reg.txt", []byte("x"), 0o644); err != nil {
				t.Fatalf("WriteFile rm_reg.txt: %v", err)
			}
			if err := os.RemoveAll("/ephem/rm_reg.txt"); err != nil {
				t.Fatalf("os.RemoveAll(rm_reg.txt): %v", err)
			}
			if err := rEphem.MkdirAll("mk_sub/leaf", 0o755); err != nil {
				t.Fatalf("rEphem.MkdirAll: %v", err)
			}
			if err := rEphem.Link("ram.txt", "ram_hl.txt"); err != nil {
				t.Fatalf("rEphem.Link: %v", err)
			}
			if err := rEphem.Rename("ram_hl.txt", "ram_hl2.txt"); err != nil {
				t.Fatalf("rEphem.Rename: %v", err)
			}
			if err := rEphem.Remove("ram_hl2.txt"); err != nil {
				t.Fatalf("rEphem.Remove: %v", err)
			}
			if err := rEphem.RemoveAll("mk_sub"); err != nil {
				t.Fatalf("rEphem.RemoveAll(mk_sub): %v", err)
			}
			if err := os.RemoveAll(""); err != nil {
				t.Fatalf("os.RemoveAll(\"\"): %v", err)
			}
			if err := os.RemoveAll("/durable/."); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("os.RemoveAll(/durable/.) = %v, want EINVAL", err)
			}
			if elapsed := time.Since(tPureTmpRmAll); elapsed != 0 {
				t.Fatalf("pure tmpfs RemoveAll/Root ops elapsed %v, want 0", elapsed)
			}
			tSlashedChildDisk := time.Now()
			if err := rEphem.Remove("dur_in_tmpfs/"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("rEphem.Remove(dur_in_tmpfs/) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tSlashedChildDisk); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.Remove(dur_in_tmpfs/) elapsed %v, want 50ms", elapsed)
			}
			if err := os.MkdirAll("/ephem/sym_dotdot_tmp/sub", 0o755); err != nil {
				t.Fatalf("MkdirAll sym_dotdot_tmp: %v", err)
			}
			if err := os.Symlink("/ephem/sym_dotdot_tmp/sub", "/root_sym_to_ephem"); err != nil {
				t.Fatalf("Symlink /root_sym_to_ephem: %v", err)
			}
			tDiskSymRmAll := time.Now()
			if err := os.RemoveAll("/root_sym_to_ephem/.."); !errors.Is(err, syscall.ENOTEMPTY) {
				t.Fatalf("RemoveAll(/root_sym_to_ephem/..) = %v, want ENOTEMPTY", err)
			}
			if elapsed := time.Since(tDiskSymRmAll); elapsed != 50*time.Millisecond {
				t.Fatalf("RemoveAll(/root_sym_to_ephem/..) elapsed %v, want 50ms", elapsed)
			}
			_ = os.Remove("/root_sym_to_ephem")
			_ = os.RemoveAll("/ephem/sym_dotdot_tmp")
			if err := os.MkdirAll("/ephem/dotdot_tmp/sub", 0o755); err != nil {
				t.Fatalf("MkdirAll dotdot_tmp: %v", err)
			}
			if err := os.WriteFile("/ephem/dotdot_tmp/fbind_t", []byte("t"), 0o644); err != nil {
				t.Fatalf("WriteFile fbind_t: %v", err)
			}
			if err := syscall.Mount("/ephem/ram.txt", "/ephem/dotdot_tmp/fbind_t", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount tmpfs file bind: %v", err)
			}
			if err := os.Chdir("/ephem"); err != nil {
				t.Fatalf("Chdir /ephem: %v", err)
			}
			tTmpDotDotRmAll := time.Now()
			if err := os.RemoveAll("dotdot_tmp/sub/.."); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("RemoveAll(dotdot_tmp/sub/..) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tTmpDotDotRmAll); elapsed != 0 {
				t.Fatalf("RemoveAll(dotdot_tmp/sub/..) elapsed %v, want 0", elapsed)
			}
			_ = os.Chdir("/")
			_ = syscall.Unmount("/ephem/dotdot_tmp/fbind_t", 0)
			_ = os.RemoveAll("/ephem/dotdot_tmp")
			if err := os.MkdirAll("/ephem/sub_with_disk/dur_nested", 0o755); err != nil {
				t.Fatalf("MkdirAll /ephem/sub_with_disk/dur_nested: %v", err)
			}
			if err := os.MkdirAll("/dur_sacrificial", 0o755); err != nil {
				t.Fatalf("MkdirAll /dur_sacrificial: %v", err)
			}
			if err := os.WriteFile("/dur_sacrificial/v1.txt", []byte("1"), 0o644); err != nil {
				t.Fatalf("WriteFile v1.txt: %v", err)
			}
			if err := syscall.Mount("/dur_sacrificial", "/ephem/sub_with_disk/dur_nested", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /dur_sacrificial: %v", err)
			}
			tNestedDiskRmAll := time.Now()
			if err := os.RemoveAll("/ephem/sub_with_disk"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("os.RemoveAll(/ephem/sub_with_disk) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tNestedDiskRmAll); elapsed != 50*time.Millisecond {
				t.Fatalf("os.RemoveAll(/ephem/sub_with_disk) elapsed %v, want 50ms", elapsed)
			}
			if err := os.WriteFile("/dur_sacrificial/v2.txt", []byte("2"), 0o644); err != nil {
				t.Fatalf("WriteFile v2.txt: %v", err)
			}
			tRootNestedDiskRmAll := time.Now()
			if err := rEphem.RemoveAll("sub_with_disk"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("rEphem.RemoveAll(sub_with_disk) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tRootNestedDiskRmAll); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.RemoveAll(sub_with_disk) elapsed %v, want 50ms", elapsed)
			}
			if err := os.WriteFile("/dur_sacrificial/v3.txt", []byte("3"), 0o644); err != nil {
				t.Fatalf("WriteFile v3.txt: %v", err)
			}
			tDirectBindRmAll := time.Now()
			if err := os.RemoveAll("/ephem/sub_with_disk/dur_nested"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("os.RemoveAll(/ephem/sub_with_disk/dur_nested) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tDirectBindRmAll); elapsed != 50*time.Millisecond {
				t.Fatalf("os.RemoveAll(/ephem/sub_with_disk/dur_nested) elapsed %v, want 50ms", elapsed)
			}
			if err := syscall.Unmount("/ephem/sub_with_disk/dur_nested", 0); err != nil {
				t.Fatalf("Unmount dur_nested: %v", err)
			}
			_ = os.RemoveAll("/ephem/sub_with_disk")
			_ = os.RemoveAll("/dur_sacrificial")

			// Non-directory file bind mounts to physical-disk files inside tmpfs and writable physical-disk
			// bind mounts inside read-only tmpfs short-circuit on tmpfs without recursing (0ms SlowDisk),
			// whereas RemoveAll("/ephem_ro/dur_bind/..") opens parentDir on the physical disk (50ms)!
			if err := os.WriteFile("/ephem/fbind_to_root", nil, 0o644); err != nil {
				t.Fatalf("WriteFile /ephem/fbind_to_root: %v", err)
			}
			if err := syscall.Mount("/durable/under.txt", "/ephem/fbind_to_root", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount file bind to root: %v", err)
			}
			tFileBindInTmp := time.Now()
			if err := os.RemoveAll("/ephem/fbind_to_root"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("os.RemoveAll(/ephem/fbind_to_root) = %v, want EBUSY", err)
			}
			if err := rEphem.RemoveAll("fbind_to_root"); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("rEphem.RemoveAll(fbind_to_root) = %v, want EBUSY", err)
			}
			if elapsed := time.Since(tFileBindInTmp); elapsed != 0 {
				t.Fatalf("RemoveAll on file bind in tmpfs elapsed %v, want 0", elapsed)
			}
			_ = syscall.Unmount("/ephem/fbind_to_root", 0)
			_ = os.Remove("/ephem/fbind_to_root")

			if err := os.MkdirAll("/ephem/ro_sub/dur_ro_child", 0o755); err != nil {
				t.Fatalf("MkdirAll /ephem/ro_sub/dur_ro_child: %v", err)
			}
			if err := syscall.Mount("/ephem/ro_sub", "/ephem/ro_sub", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount self-bind /ephem/ro_sub: %v", err)
			}
			if err := syscall.Mount("/durable", "/ephem/ro_sub/dur_ro_child", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /durable -> /ephem/ro_sub/dur_ro_child: %v", err)
			}
			if err := syscall.Mount("", "/ephem/ro_sub", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""); err != nil {
				t.Fatalf("Bind-remount RO /ephem/ro_sub: %v", err)
			}
			rEphemRO, err := os.OpenRoot("/ephem/ro_sub")
			if err != nil {
				t.Fatalf("OpenRoot /ephem/ro_sub: %v", err)
			}
			tROTmpShortCircuit := time.Now()
			if err := os.RemoveAll("/ephem/ro_sub/dur_ro_child"); !errors.Is(err, syscall.EROFS) {
				t.Fatalf("os.RemoveAll(/ephem/ro_sub/dur_ro_child) = %v, want EROFS", err)
			}
			if err := rEphemRO.RemoveAll("dur_ro_child"); !errors.Is(err, syscall.EROFS) {
				t.Fatalf("rEphemRO.RemoveAll(dur_ro_child) = %v, want EROFS", err)
			}
			if err := os.RemoveAll("/ephem/ro_sub"); !errors.Is(err, syscall.EROFS) {
				t.Fatalf("os.RemoveAll(/ephem/ro_sub) = %v, want EROFS", err)
			}
			if err := rEphem.RemoveAll(""); err == nil {
				t.Fatalf("rEphem.RemoveAll(\"\") unexpectedly succeeded")
			}
			if err := os.RemoveAll("/proc/self/mounts"); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("os.RemoveAll(/proc/self/mounts) = %v, want DSTErrUnsupportedFS", err)
			}
			if err := rEphemRO.RemoveAll("."); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("rEphemRO.RemoveAll(.) = %v, want EINVAL", err)
			}
			if elapsed := time.Since(tROTmpShortCircuit); elapsed != 0 {
				t.Fatalf("RemoveAll on RO tmpfs parent elapsed %v, want 0", elapsed)
			}
			tRODurDotDot := time.Now()
			if err := os.RemoveAll("/ephem/ro_sub/dur_ro_child/.."); !errors.Is(err, syscall.EROFS) {
				t.Fatalf("os.RemoveAll(/ephem/ro_sub/dur_ro_child/..) = %v, want EROFS", err)
			}
			if elapsed := time.Since(tRODurDotDot); elapsed != 50*time.Millisecond {
				t.Fatalf("os.RemoveAll(/ephem/ro_sub/dur_ro_child/..) elapsed %v, want 50ms", elapsed)
			}
			_ = rEphemRO.Close()
			_ = syscall.Unmount("/ephem/ro_sub/dur_ro_child", 0)
			_ = syscall.Unmount("/ephem/ro_sub", 0)
			_ = os.RemoveAll("/ephem/ro_sub")
			_ = rSlashRm.Close()
			if err := syscall.Unmount("/ephem_empty", 0); err != nil {
				t.Fatalf("Unmount /ephem_empty: %v", err)
			}
			_ = os.Remove("/ephem_empty")

			// (*os.Root).Link / Rename SlowDisk preflight: failing in doInRoot on tmpfs
			// before touching a physical-disk terminal mountpoint incurs 0ms latency, while
			// reaching linkat(2) or a slashed physical-disk final incurs 50ms latency.
			if err := os.Mkdir("/ephem/tmp_dir", 0o755); err != nil {
				t.Fatalf("Mkdir /ephem/tmp_dir: %v", err)
			}
			tLinkZero := time.Now()
			_ = rEphem.Link("dur_in_tmpfs", "../escape")
			_ = rEphem.Link("dur_in_tmpfs", "ram.txt/")
			_ = rEphem.Link("../escape", "dur_in_tmpfs/")
			_ = rEphem.Link("ram.txt/", "dur_in_tmpfs/")
			_ = rEphem.Rename("../escape", "dur_in_tmpfs/")
			_ = rEphem.Link("tmp_dir/", "fresh_tmp_link")
			if elapsed := time.Since(tLinkZero); elapsed != 0 {
				t.Fatalf("tmpfs-failing Root.Link/Rename preflight elapsed %v, want 0", elapsed)
			}
			tLinkDisk1 := time.Now()
			if err := rEphem.Link("dur_in_tmpfs", "fresh_tmp_link"); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("rEphem.Link(dur_in_tmpfs, fresh_tmp_link) = %v, want EXDEV", err)
			}
			if elapsed := time.Since(tLinkDisk1); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.Link reaching physical-disk oldname elapsed %v, want 50ms", elapsed)
			}
			tLinkDisk2 := time.Now()
			_ = rEphem.Link("dur_in_tmpfs/", "../escape")
			if elapsed := time.Since(tLinkDisk2); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.Link slashed physical-disk oldname elapsed %v, want 50ms", elapsed)
			}
			tLinkDisk3 := time.Now()
			if err := rEphem.Link("ram.txt", "dur_in_tmpfs/dst_link"); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("rEphem.Link(ram.txt, dur_in_tmpfs/dst_link) = %v, want EXDEV", err)
			}
			if elapsed := time.Since(tLinkDisk3); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.Link into physical-disk newname parent elapsed %v, want 50ms", elapsed)
			}
			tRenameDisk1 := time.Now()
			if err := rEphem.Rename("dur_in_tmpfs/under.txt", "moved_tmp"); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("rEphem.Rename(dur_in_tmpfs/under.txt, moved_tmp) = %v, want EXDEV", err)
			}
			if elapsed := time.Since(tRenameDisk1); elapsed != 50*time.Millisecond {
				t.Fatalf("rEphem.Rename from physical-disk oldname parent elapsed %v, want 50ms", elapsed)
			}

			// DAC-blocked tmpfs directories (0o000 / 0o100 / 0o400) containing disk symlinks or nested
			// disk bind mounts, and two-path operations (os.Link, os.Rename, MS_BIND) whose first-walked
			// tmpfs path fails in RAM, must all incur 0ms SlowDisk latency (DST-FAULT-SOUND).
			if err := os.MkdirAll("/ephem/dac_sub/dur_nested", 0o755); err != nil {
				t.Fatalf("MkdirAll /ephem/dac_sub/dur_nested: %v", err)
			}
			if err := os.Symlink("/durable/under.txt", "/ephem/dac_sub/sym_disk"); err != nil {
				t.Fatalf("Symlink /ephem/dac_sub/sym_disk: %v", err)
			}
			if err := syscall.Mount("/durable", "/ephem/dac_sub/dur_nested", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /ephem/dac_sub/dur_nested: %v", err)
			}
			for _, perm := range []os.FileMode{0o000, 0o100, 0o400} {
				if err := os.Chmod("/ephem/dac_sub", perm); err != nil {
					t.Fatalf("Chmod /ephem/dac_sub %#o: %v", perm, err)
				}
				tDACZero := time.Now()
				if perm == 0o000 || perm == 0o400 {
					_, _ = os.Stat("/ephem/dac_sub/sym_disk")
					_, _ = rEphem.Stat("dac_sub/sym_disk")
				}
				if perm == 0o000 || perm == 0o100 {
					_, _ = rEphem.Stat("dac_sub/sym_disk")
					_ = rEphem.Link("dur_in_tmpfs", "dac_sub/dst")
					_ = rEphem.Link("dac_sub/src", "dur_in_tmpfs/dst")
					_ = rEphem.Rename("dac_sub/src", "dur_in_tmpfs/dst")
				}
				_ = os.RemoveAll("/ephem/dac_sub")
				_ = rEphem.RemoveAll("dac_sub")
				if elapsed := time.Since(tDACZero); elapsed != 0 {
					t.Fatalf("DAC-blocked tmpfs SlowDisk ops under perm %#o elapsed %v, want 0", perm, elapsed)
				}
			}
			_ = os.Chmod("/ephem/dac_sub", 0o755)
			if err := syscall.Unmount("/ephem/dac_sub/dur_nested", 0); err != nil {
				t.Fatalf("Unmount /ephem/dac_sub/dur_nested: %v", err)
			}
			_ = os.RemoveAll("/ephem/dac_sub")

			tTwoPathZero := time.Now()
			_ = os.Link("/ephem/no_such_src", "/durable/dst")
			_ = os.Link("/ephem/ram.txt/", "/durable/dst")
			_ = os.Link("/ephem/ram.txt\x00bad", "/durable/dst")
			_ = os.DSTRawRename("/ephem/no_such_dir/src", "/durable/dst")
			_ = os.DSTRawRename("/ephem/ram.txt\x00bad", "/durable/dst")
			_ = syscall.Mount("/durable", "/ephem/no_such_target", "", testMSBind, "")
			_ = syscall.Mount("", "/ephem/tmp_dir", "", testMSBind, "")
			if elapsed := time.Since(tTwoPathZero); elapsed != 0 {
				t.Fatalf("two-path ops failing on tmpfs first path elapsed %v, want 0", elapsed)
			}
			tTwoPathDisk := time.Now()
			_ = os.Link("/ephem/ram.txt", "/durable/no_such_dir/dst")
			_ = os.Link("/durable/under.txt", "/ephem/dst_from_disk")
			_ = os.DSTRawRename("/ephem/ram.txt", "/durable/no_such_dir/dst")
			_ = syscall.Mount("/durable/no_such_src", "/ephem/tmp_dir", "", testMSBind, "")
			if elapsed := time.Since(tTwoPathDisk); elapsed != 200*time.Millisecond {
				t.Fatalf("two-path ops reaching physical-disk path elapsed %v, want 200ms", elapsed)
			}

			// (*os.Root).Rename post-doInRoot lstatat terminal-mount crossings & /proc/.. synthetic 0ms SlowDisk checks.
			tProcDotDot := time.Now()
			_ = os.Mkdir("/proc/..", 0o755)
			_ = os.Remove("/proc/..")
			_ = os.Symlink("x", "/proc/..")
			_ = rEphem.Rename("dur_in_tmpfs", "../escape")
			_ = rEphem.Rename("dur_in_tmpfs", "ram.txt/")
			_ = rEphem.Rename("ram.txt", "missing_tmp_dir/")
			_ = rEphem.Rename("tmp_dir", "missing_tmp_dir/")
			_ = rEphem.Rename("missing_tmp_dir", "tmp_dir")
			_ = rEphem.Rename("ram.txt", "ram_moved.txt")
			_ = rEphem.Rename("ram_moved.txt", "ram.txt")
			if elapsed := time.Since(tProcDotDot); elapsed != 0 {
				t.Fatalf("/proc/.. and pure-tmpfs Root.Rename SlowDisk ops elapsed %v, want 0", elapsed)
			}
			tRootRenameTermMP := time.Now()
			if err := rEphem.Rename("ram.txt", "dur_in_tmpfs"); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("rEphem.Rename(ram.txt, dur_in_tmpfs) = %v, want EEXIST", err)
			}
			if err := rEphem.Rename("dur_in_tmpfs", "tmp_dir"); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("rEphem.Rename(dur_in_tmpfs, tmp_dir) = %v, want EEXIST", err)
			}
			if err := rEphem.Rename("dur_in_tmpfs", "missing_tmp_dir/"); !errors.Is(err, syscall.EXDEV) && !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("rEphem.Rename(dur_in_tmpfs, missing_tmp_dir/) = %v, want EXDEV/EBUSY", err)
			}
			if err := rEphem.Rename("ram.txt", "dur_in_tmpfs/dst_moved"); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("rEphem.Rename(ram.txt, dur_in_tmpfs/dst_moved) = %v, want EXDEV", err)
			}
			if elapsed := time.Since(tRootRenameTermMP); elapsed != 200*time.Millisecond {
				t.Fatalf("rEphem.Rename crossing physical-disk mountpoint elapsed %v, want 200ms", elapsed)
			}

			_ = rEphem.Close()
			if err := syscall.Unmount("/ephem/dur_in_tmpfs", 0); err != nil {
				t.Fatalf("Unmount /ephem/dur_in_tmpfs: %v", err)
			}

			// CrashProcess while a worker goroutine is parked mid-os.Root operation (r.refs == 1 under SlowDisk)
			// must still release the Root's vfsmount openRefs pin so Unmount(0) succeeds cleanly!
			if err := os.Mkdir("/crash_root_mp", 0o755); err != nil {
				t.Fatalf("Mkdir /crash_root_mp: %v", err)
			}
			if err := syscall.Mount("/durable", "/crash_root_mp", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /crash_root_mp: %v", err)
			}
			enteredSlowRoot := make(chan struct{})
			go simulation.Process("slow_root_victim", func() {
				rVictim, err := os.OpenRoot("/crash_root_mp")
				if err != nil {
					return
				}
				close(enteredSlowRoot)
				_, _ = rVictim.Stat("via_bind.txt")
			})
			<-enteredSlowRoot
			time.Sleep(10 * time.Millisecond)
			simulation.CrashProcess("hA", "slow_root_victim")
			if err := syscall.Unmount("/crash_root_mp", 0); err != nil {
				t.Fatalf("Unmount(/crash_root_mp, 0) after CrashProcess mid-Root.Stat = %v, want nil", err)
			}

			// Draining *os.Root (r.Close() called while a sibling goroutine is parked mid-Root.Stat
			// with dr.refs == 1 under SlowDisk) must remain registered in dstOpenRoots until
			// dstReleaseRootMount actually drops mnt.openRefs / node.openFiles, across both normal
			// Process exit and CrashProcess (and return ErrClosed cleanly to any shared caller).
			for _, crashMode := range []bool{false, true} {
				if err := syscall.Mount("/durable", "/crash_root_mp", "", testMSBind, ""); err != nil {
					t.Fatalf("Mount /crash_root_mp (crash=%v): %v", crashMode, err)
				}
				if err := syscall.Mount("", "/crash_root_mp", "", testMSBind|testMSRemount|syscall.MS_RDONLY, ""); err != nil {
					t.Fatalf("Remount RO /crash_root_mp (crash=%v): %v", crashMode, err)
				}
				var sharedR *os.Root
				rootPublished := make(chan struct{})
				drainingReady := make(chan struct{})
				allowExit := make(chan struct{})
				procDone := make(chan struct{})
				go func() {
					defer close(procDone)
					simulation.Process("draining_root_victim", func() {
						rDrain, err := os.OpenRoot("/crash_root_mp")
						if err != nil {
							return
						}
						sharedR = rDrain
						close(rootPublished)
						workerEntered := make(chan struct{})
						go func() {
							close(workerEntered)
							_, _ = rDrain.Stat("via_bind.txt")
						}()
						<-workerEntered
						time.Sleep(15 * time.Millisecond)
						_ = rDrain.Close()
						close(drainingReady)
						<-allowExit
					})
				}()
				<-rootPublished
				peerEntered := make(chan struct{})
				peerExit := make(chan struct{})
				inFlightStatDone := make(chan error, 1)
				inFlightMkdirDone := make(chan error, 1)
				go simulation.Process("shared_root_inflight_peer", func() {
					sEntered := make(chan struct{})
					mEntered := make(chan struct{})
					go func() {
						close(sEntered)
						_, err := sharedR.Stat("via_bind.txt")
						inFlightStatDone <- err
					}()
					go func() {
						close(mEntered)
						inFlightMkdirDone <- sharedR.MkdirAll("escaped_ro/child", 0o755)
					}()
					<-sEntered
					<-mEntered
					time.Sleep(5 * time.Millisecond)
					close(peerEntered)
					<-peerExit
				})
				<-peerEntered
				<-drainingReady
				siblingDone := make(chan error, 1)
				go simulation.Process("shared_root_peer", func() {
					_, err := sharedR.Stat("via_bind.txt")
					siblingDone <- err
				})
				if crashMode {
					simulation.CrashProcess("hA", "draining_root_victim")
				} else {
					close(allowExit)
					<-procDone
				}
				if err := syscall.Unmount("/crash_root_mp", 0); err != nil {
					t.Fatalf("Unmount(/crash_root_mp, 0) after draining Root teardown (crash=%v) = %v, want nil", crashMode, err)
				}
				if sibErr := <-siblingDone; !errors.Is(sibErr, os.ErrClosed) {
					t.Fatalf("shared Root op after owner teardown (crash=%v) = %v, want ErrClosed", crashMode, sibErr)
				}
				if inStatErr := <-inFlightStatDone; !errors.Is(inStatErr, os.ErrClosed) {
					t.Fatalf("in-flight shared Root.Stat across owner teardown (crash=%v) = %v, want ErrClosed", crashMode, inStatErr)
				}
				if inMkdirErr := <-inFlightMkdirDone; !errors.Is(inMkdirErr, os.ErrClosed) {
					t.Fatalf("in-flight shared Root.MkdirAll across owner teardown (crash=%v) = %v, want ErrClosed", crashMode, inMkdirErr)
				}
				close(peerExit)
				if _, err := os.Stat("/durable/escaped_ro"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("/durable/escaped_ro unexpectedly created through torn-down RO Root (crash=%v): err=%v", crashMode, err)
				}
			}

			tRenameMixed := time.Now()
			if err := os.DSTRawRename("/ephem/ram.txt", "/durable/cross.txt"); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("cross DSTRawRename = %v, want EXDEV", err)
			}
			if elapsed := time.Since(tRenameMixed); elapsed != 50*time.Millisecond {
				t.Fatalf("mixed DSTRawRename(tmpfs -> root) elapsed %v, want 50ms", elapsed)
			}
			tLinkMixed := time.Now()
			if err := os.Link("/ephem/ram.txt", "/durable/cross_link.txt"); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("cross Link = %v, want EXDEV", err)
			}
			if elapsed := time.Since(tLinkMixed); elapsed != 50*time.Millisecond {
				t.Fatalf("mixed Link(tmpfs -> root) elapsed %v, want 50ms", elapsed)
			}

			// Non-bind Mount with source="/proc" onto physical root-disk target incurs SlowDisk,
			// and two consecutive Unmount(MNT_EXPIRE) calls under SlowDisk return EAGAIN then nil without livelocking!
			if err := os.Mkdir("/exp_under_slow", 0o755); err != nil {
				t.Fatalf("Mkdir /exp_under_slow: %v", err)
			}
			tNonBindSrc := time.Now()
			if err := syscall.Mount("/proc", "/exp_under_slow", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount(source=/proc, tmpfs): %v", err)
			}
			if elapsed := time.Since(tNonBindSrc); elapsed != 50*time.Millisecond {
				t.Fatalf("non-bind Mount(source=/proc, root target) elapsed %v, want 50ms", elapsed)
			}
			if err := syscall.Unmount("/exp_under_slow", testMntExpire); !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("1st Unmount(MNT_EXPIRE) under SlowDisk = %v, want EAGAIN", err)
			}
			if err := syscall.Unmount("/exp_under_slow", testMntExpire); err != nil {
				t.Fatalf("2nd Unmount(MNT_EXPIRE) under SlowDisk = %v, want nil", err)
			}
			simulation.UnslowDisk("hA")

			simulation.FailWriteback("hA")
			fSyncTmp, err := os.OpenFile("/ephem/osync.txt", os.O_RDWR|os.O_CREATE|os.O_SYNC, 0o644)
			if err != nil {
				t.Fatalf("OpenFile osync on tmpfs: %v", err)
			}
			if _, err := fSyncTmp.Write([]byte("ok1")); err != nil {
				t.Fatalf("tmpfs O_SYNC Write under FailWriteback: %v", err)
			}
			if _, err := fSyncTmp.WriteAt([]byte("ok2"), 4); err != nil {
				t.Fatalf("tmpfs O_SYNC WriteAt under FailWriteback: %v", err)
			}
			if err := fSyncTmp.Sync(); err != nil {
				t.Fatalf("tmpfs Sync under FailWriteback: %v", err)
			}
			_ = fSyncTmp.Close()
			simulation.HealWriteback("hA")

			simulation.FailDisk("hA")
			if _, err := os.ReadFile("/ephem/ram.txt"); err != nil {
				t.Fatalf("tmpfs ReadFile under FailDisk: %v", err)
			}
			if _, err := os.ReadFile("/bind_view/via_bind.txt"); !errors.Is(err, syscall.EIO) {
				t.Fatalf("bind_view ReadFile under FailDisk = %v, want EIO", err)
			}
			simulation.HealDisk("hA")

			// CrashProcess of a sub-process holding cwd + open file + Root on a child tmpfs releases mount refs.
			if err := os.Mkdir("/ephem/proc_mp", 0o755); err != nil {
				t.Fatalf("Mkdir proc_mp: %v", err)
			}
			if err := syscall.Mount("proc_tmp", "/ephem/proc_mp", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount proc_mp: %v", err)
			}
			ready := make(chan struct{})
			go simulation.Process("holder", func() {
				_ = os.Chdir("/ephem/proc_mp")
				_, _ = os.OpenFile("pin", os.O_RDWR|os.O_CREATE, 0o644)
				_, _ = os.OpenRoot(".")
				close(ready)
				select {}
			})
			<-ready
			if err := syscall.Unmount("/ephem/proc_mp", 0); !errors.Is(err, syscall.EBUSY) {
				t.Fatalf("Unmount while holder alive = %v, want EBUSY", err)
			}
			simulation.CrashProcess("hA", "holder")
			if err := syscall.Unmount("/ephem/proc_mp", 0); err != nil {
				t.Fatalf("Unmount after CrashProcess(holder) = %v, want nil", err)
			}
			// Leave hA's root process with a live cwd entry before CrashHost so CrashHost exercises host-cwd teardown.
			if err := os.Chdir("/durable"); err != nil {
				t.Fatalf("Chdir(/durable): %v", err)
			}
		})

		// Multi-host isolation: hB sees only its own "/" and "/proc" mounts.
		simulation.Host("hB", func() {
			mi, err := os.ReadFile("/proc/self/mountinfo")
			if err != nil {
				t.Fatalf("hB mountinfo: %v", err)
			}
			if bytes.Contains(mi, []byte("/ephem")) || bytes.Contains(mi, []byte("/bind_view")) {
				t.Fatalf("hB leaked hA mounts:\n%s", mi)
			}
			var stfs syscall.Statfs_t
			if err := syscall.Statfs("/", &stfs); err != nil || int64(stfs.Type) != testExt4Magic {
				t.Fatalf("hB Statfs(/) = %+v, %v", stfs, err)
			}
			if err := syscall.Statfs("/proc", &stfs); err != nil || int64(stfs.Type) != testProcMagic {
				t.Fatalf("hB Statfs(/proc) = %+v, %v", stfs, err)
			}
			if err := syscall.Unmount("/proc", syscall.MNT_DETACH); err != nil {
				t.Fatalf("hB Unmount(/proc, MNT_DETACH) = %v", err)
			}
			if _, err := os.Stat("/proc/self/mountinfo"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("hB /proc after MNT_DETACH = %v, want ENOENT", err)
			}
		})

		// HostFS inspects the physical root disk directly (seeing /ephem/shadow.txt, not tmpfs ram.txt).
		hfs := simulation.HostFS("hA")
		if b, err := fs.ReadFile(hfs, "ephem/shadow.txt"); err != nil || string(b) != "shadowed-on-root" {
			t.Fatalf("HostFS ephem/shadow.txt = %q, %v", b, err)
		}
		if _, err := fs.Stat(hfs, "ephem/ram.txt"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("HostFS ephem/ram.txt = %v, want ENOENT", err)
		}

		// CrashHost wipes ephemeral mounts and reclaims tmpfs memfds while preserving synced bind-mount writes on /durable.
		simulation.Host("hA", func() {
			if err := os.MkdirAll("/durable/d1/d2", 0o755); err != nil {
				t.Fatalf("MkdirAll /durable/d1/d2: %v", err)
			}
			for _, p := range []string{"/durable/d1/d2", "/durable/d1", "/durable", "/"} {
				df, err := os.Open(p)
				if err != nil {
					t.Fatalf("Open %s: %v", p, err)
				}
				_ = df.Sync()
				_ = df.Close()
			}
		})
		simulation.CrashHost("hA")
		simulation.Host("hA", func() {
			// Immediately after CrashHost reboot, d1 and d2 dentries are unmaterialized; SlowDisk pre-lookup
			// exercises multi-level noDentry ".." traversal without materializing dentries.
			simulation.SlowDisk("hA", 5*time.Millisecond)
			if _, err := os.Stat("/durable/d1/d2/.."); err != nil {
				t.Fatalf("post-CrashHost SlowDisk Stat(/durable/d1/d2/..): %v", err)
			}
			simulation.SlowDisk("hA", 0)

			// FailFile/HealFile physical-root noMounts ".." clamping at "/" and stepping from "/durable/..".
			simulation.FailFile("hA", "/../durable/via_bind.txt")
			if _, err := os.ReadFile("/durable/via_bind.txt"); !errors.Is(err, syscall.EIO) {
				t.Fatalf("ReadFile after FailFile(/../durable/via_bind.txt) = %v, want EIO", err)
			}
			simulation.HealFile("hA", "/durable/../durable/via_bind.txt")

			// Pre-mount cwd with unmaterialized leaf subdir + overmount + SlowDisk "unmat_leaf/.." crosses onto overmount!
			if err := os.MkdirAll("/over_cwd_sd/unmat_leaf", 0o755); err != nil {
				t.Fatalf("MkdirAll /over_cwd_sd/unmat_leaf: %v", err)
			}
			if err := os.Chdir("/over_cwd_sd"); err != nil {
				t.Fatalf("Chdir /over_cwd_sd: %v", err)
			}
			if err := syscall.Mount("over_cwd_tmp", "/over_cwd_sd", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount /over_cwd_sd: %v", err)
			}
			if err := os.WriteFile("/over_cwd_sd/on_over_tmp", []byte("over"), 0o644); err != nil {
				t.Fatalf("WriteFile /over_cwd_sd/on_over_tmp: %v", err)
			}
			simulation.SlowDisk("hA", 5*time.Millisecond)
			if got, err := os.ReadFile("unmat_leaf/../on_over_tmp"); err != nil || string(got) != "over" {
				t.Fatalf("SlowDisk ReadFile(unmat_leaf/../on_over_tmp) = %q, %v, want over", got, err)
			}
			simulation.SlowDisk("hA", 0)
			_ = os.Chdir("/")
			if err := syscall.Unmount("/over_cwd_sd", 0); err != nil {
				t.Fatalf("Unmount /over_cwd_sd: %v", err)
			}

			// Overmounting "/" while /proc is active: "/proc/.." crosses onto the stacked "/" tmpfs mount!
			if err := syscall.Mount("over_root_with_proc", "/", "tmpfs", 0, ""); err != nil {
				t.Fatalf("Mount(over_root_with_proc, /): %v", err)
			}
			if err := os.WriteFile("/../from_proc_dotdot", []byte("proc-up"), 0o644); err != nil {
				t.Fatalf("WriteFile(/../from_proc_dotdot): %v", err)
			}
			if got, err := os.ReadFile("/proc/../from_proc_dotdot"); err != nil || string(got) != "proc-up" {
				t.Fatalf("ReadFile(/proc/../from_proc_dotdot) = %q, %v, want proc-up", got, err)
			}
			if err := syscall.Unmount("/", 0); err != nil {
				t.Fatalf("Unmount(/): %v", err)
			}

			mi, err := os.ReadFile("/proc/self/mountinfo")
			if err != nil {
				t.Fatalf("post-CrashHost mountinfo: %v", err)
			}
			if bytes.Contains(mi, []byte("/ephem")) || bytes.Contains(mi, []byte("/bind_view")) {
				t.Fatalf("ephemeral mounts survived CrashHost:\n%s", mi)
			}
			b, err := os.ReadFile("/durable/via_bind.txt")
			if err != nil || string(b) != "persisted-via-bind" {
				t.Fatalf("post-CrashHost /durable/via_bind.txt = %q, %v", b, err)
			}
			if _, err := os.Stat("/ephem/ram.txt"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("post-CrashHost /ephem/ram.txt = %v, want ENOENT", err)
			}

			// SlowDisk noDentry pre-lookup over deeper unmaterialized subdirectories inside an escaped bind mount.
			if err := os.MkdirAll("/sd_esc_a/b", 0o755); err != nil {
				t.Fatalf("MkdirAll /sd_esc_a/b: %v", err)
			}
			if err := os.MkdirAll("/sd_esc_x", 0o755); err != nil {
				t.Fatalf("MkdirAll /sd_esc_x: %v", err)
			}
			if err := os.MkdirAll("/sd_esc_view", 0o755); err != nil {
				t.Fatalf("MkdirAll /sd_esc_view: %v", err)
			}
			if err := syscall.Mount("/sd_esc_a", "/sd_esc_view", "", testMSBind, ""); err != nil {
				t.Fatalf("Mount /sd_esc_view: %v", err)
			}
			if err := os.Chdir("/sd_esc_view/b"); err != nil {
				t.Fatalf("Chdir /sd_esc_view/b: %v", err)
			}
			// Create two nested subdirectories via /sd_esc_a/b so their dentries under /sd_esc_view/b stay unmaterialized!
			if err := os.MkdirAll("/sd_esc_a/b/u1/u2", 0o755); err != nil {
				t.Fatalf("MkdirAll /sd_esc_a/b/u1/u2: %v", err)
			}
			if err := os.Rename("/sd_esc_a/b", "/sd_esc_x/b_moved"); err != nil {
				t.Fatalf("Rename /sd_esc_a/b: %v", err)
			}
			simulation.SlowDisk("hA", 5*time.Millisecond)
			if _, err := os.Stat("u1/u2/.."); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Stat(u1/u2/..) on escaped bind under SlowDisk = %v, want ENOENT", err)
			}
			if _, err := os.Stat("u1/.."); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Stat(u1/..) on escaped bind under SlowDisk = %v, want ENOENT", err)
			}
			simulation.SlowDisk("hA", 0)
			_ = os.Chdir("/")
			_ = syscall.Unmount("/sd_esc_view", syscall.MNT_DETACH)
		})
	})

	// Options.CrashTear dual-linked directory aliases (dirLinks == 2): active mountpoints attached via
	// one alias (/tear_a/mp) must be protected with EBUSY against Remove, RemoveAll, and Rename through
	// the sibling alias (/tear_b/mp), while direct mounts on /tear_a allow unlinking unmounted /tear_b!
	sawDualDirAlias := false
	for seed := uint64(1); seed <= 64 && !sawDualDirAlias; seed++ {
		simulation.RunWith(seed, simulation.Options{CrashTear: true}, func() {
			simulation.Host("hTear", func() {
				if err := os.MkdirAll("/tear_a/mp", 0o755); err != nil {
					t.Fatalf("MkdirAll /tear_a/mp: %v", err)
				}
				fTearFile, err := os.OpenFile("/tear_a/f.txt", os.O_RDWR|os.O_CREATE, 0o644)
				if err != nil {
					t.Fatalf("Create /tear_a/f.txt: %v", err)
				}
				if _, err := fTearFile.Write([]byte("boot1")); err != nil {
					t.Fatalf("Write /tear_a/f.txt: %v", err)
				}
				if err := fTearFile.Sync(); err != nil {
					t.Fatalf("Sync /tear_a/f.txt: %v", err)
				}
				_ = fTearFile.Close()
				for _, p := range []string{"/tear_a/mp", "/tear_a", "/"} {
					df, err := os.Open(p)
					if err != nil {
						t.Fatalf("Open %s: %v", p, err)
					}
					if err := df.Sync(); err != nil {
						t.Fatalf("Sync %s: %v", p, err)
					}
					_ = df.Close()
				}
				// Materialize Boot 1 non-directory dentries via file bind mounts on /tear_a/f.txt and /dev/null
				// to verify CrashHost clears stale pre-crash dentries across all non-directory nodes!
				_ = os.WriteFile("/boot1_fmp", nil, 0o644)
				_ = os.WriteFile("/boot1_devmp", nil, 0o644)
				if err := syscall.Mount("/tear_a/f.txt", "/boot1_fmp", "", testMSBind, ""); err != nil {
					t.Fatalf("Boot 1 file bind: %v", err)
				}
				if err := syscall.Mount("/dev/null", "/boot1_devmp", "", testMSBind, ""); err != nil {
					t.Fatalf("Boot 1 /dev/null bind: %v", err)
				}
				// Unsynced directory rename: CrashTear can retain both /tear_a and /tear_b pointing to the same dir inode!
				if err := os.Rename("/tear_a", "/tear_b"); err != nil {
					t.Fatalf("Rename /tear_a -> /tear_b: %v", err)
				}
			})
			simulation.CrashHost("hTear")
			simulation.Host("hTear", func() {
				fiA, errA := os.Stat("/tear_a")
				fiB, errB := os.Stat("/tear_b")
				if errA != nil || errB != nil || !os.SameFile(fiA, fiB) {
					return
				}
				sawDualDirAlias = true
				if got := os.DSTNodeDentryCount("/dev/null"); got != 0 {
					t.Fatalf("Boot 2 /dev/null pre-walk dentries = %d, want 0 (stale Boot 1 dentry leaked)", got)
				}
				if got := os.DSTNodeDentryCount("/tear_a/f.txt"); got != 0 {
					t.Fatalf("Boot 2 /tear_a/f.txt pre-walk dentries = %d, want 0 (stale Boot 1 dentry leaked)", got)
				}
				// Bind-mount /tear_b/f.txt onto /boot2_fmp, cross-dir rename /tear_a/f.txt -> /f_moved.txt,
				// and verify /f_moved.txt's dentry stays unified with /boot2_fmp's root (no stale Boot 1 dentry!).
				if err := os.WriteFile("/boot2_fmp", nil, 0o644); err != nil {
					t.Fatalf("WriteFile /boot2_fmp: %v", err)
				}
				if err := os.WriteFile("/boot2_src2", []byte("stacked-file"), 0o644); err != nil {
					t.Fatalf("WriteFile /boot2_src2: %v", err)
				}
				if err := syscall.Mount("/tear_b/f.txt", "/boot2_fmp", "", testMSBind, ""); err != nil {
					t.Fatalf("Boot 2 file bind: %v", err)
				}
				if err := os.Rename("/tear_a/f.txt", "/f_moved.txt"); err != nil {
					t.Fatalf("Rename /tear_a/f.txt -> /f_moved.txt: %v", err)
				}
				if got := os.DSTNodeDentryCount("/f_moved.txt"); got != 1 {
					t.Fatalf("Boot 2 /f_moved.txt dentries after bind+rename = %d, want 1", got)
				}
				miBoot2, err := os.ReadFile("/proc/self/mountinfo")
				if err != nil || !bytes.Contains(miBoot2, []byte(" /f_moved.txt /boot2_fmp ")) {
					t.Fatalf("Boot 2 mountinfo root after rename = %s (err=%v), want /f_moved.txt", miBoot2, err)
				}
				if err := syscall.Unmount("/boot2_fmp", 0); err != nil {
					t.Fatalf("Unmount /boot2_fmp: %v", err)
				}
				_ = os.Remove("/boot2_fmp")
				_ = os.Remove("/boot2_src2")
				_ = os.Remove("/f_moved.txt")
				for _, p := range []string{"/tear_a", "/"} {
					df, err := os.Open(p)
					if err == nil {
						_ = df.Sync()
						_ = df.Close()
					}
				}
				baseBacked := os.DSTBackedNodeCount()
				if err := syscall.Mount("tear_child", "/tear_a/mp", "tmpfs", 0, ""); err != nil {
					t.Fatalf("Mount /tear_a/mp: %v", err)
				}
				if err := os.WriteFile("/tear_a/mp/keep.bin", []byte("mounted-data"), 0o644); err != nil {
					t.Fatalf("WriteFile /tear_a/mp/keep.bin: %v", err)
				}
				if err := os.Remove("/tear_b/mp"); !errors.Is(err, syscall.EBUSY) {
					t.Fatalf("Remove(/tear_b/mp) across CrashTear alias = %v, want EBUSY", err)
				}
				if err := os.RemoveAll("/tear_b"); !errors.Is(err, syscall.EBUSY) {
					t.Fatalf("RemoveAll(/tear_b) across CrashTear alias = %v, want EBUSY", err)
				}
				if err := os.Rename("/tear_b/mp", "/tear_teleported"); !errors.Is(err, syscall.EBUSY) {
					t.Fatalf("Rename(/tear_b/mp) across CrashTear alias = %v, want EBUSY", err)
				}
				if got, err := os.ReadFile("/tear_a/mp/keep.bin"); err != nil || string(got) != "mounted-data" {
					t.Fatalf("ReadFile(/tear_a/mp/keep.bin) = %q, %v", got, err)
				}
				mi, err := os.ReadFile("/proc/self/mountinfo")
				if err != nil || !bytes.Contains(mi, []byte("/tear_a/mp")) {
					t.Fatalf("mountinfo missing /tear_a/mp:\n%s (err=%v)", mi, err)
				}
				if err := syscall.Unmount("/tear_a/mp", 0); err != nil {
					t.Fatalf("Unmount(/tear_a/mp): %v", err)
				}
				if got := os.DSTBackedNodeCount(); got != baseBacked {
					t.Fatalf("backed count after Unmount(/tear_a/mp) = %d, want %d", got, baseBacked)
				}
				if err := os.Remove("/tear_b/mp"); err != nil {
					t.Fatalf("Remove(/tear_b/mp) after unmount: %v", err)
				}

				// Now /tear_a (== /tear_b) is empty with dirLinks == 2: mounting directly on /tear_a allows
				// unlinking unmounted sibling /tear_b while keeping /tear_a protected with EBUSY!
				if err := syscall.Mount("tear_direct", "/tear_a", "tmpfs", 0, ""); err != nil {
					t.Fatalf("Mount /tear_a: %v", err)
				}
				if err := os.Remove("/tear_a"); !errors.Is(err, syscall.EBUSY) {
					t.Fatalf("Remove(/tear_a) while mounted = %v, want EBUSY", err)
				}
				if err := os.Remove("/tear_b"); err != nil {
					t.Fatalf("Remove(/tear_b) unmounted alias = %v, want nil", err)
				}
				if err := os.Remove("/tear_a"); !errors.Is(err, syscall.EBUSY) {
					t.Fatalf("Remove(/tear_a) after /tear_b unlinked = %v, want EBUSY", err)
				}
				if err := syscall.Unmount("/tear_a", 0); err != nil {
					t.Fatalf("Unmount(/tear_a): %v", err)
				}
			})
		})
	}
	if !sawDualDirAlias {
		t.Fatal("CrashTear seeds 1..64 never produced dual-linked /tear_a and /tear_b directory aliases")
	}
}

func TestDSTMountCloseUnmountRaceDPOR(t *testing.T) {
	var sawBusy, sawUnmounted atomic.Bool
	simulation.ExploreTest(t, 41, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/mp", 0o755); err != nil {
			return err
		}
		if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
			return err
		}
		f, err := os.OpenFile("/mp/f", os.O_RDWR|os.O_CREATE, 0o644)
		if err != nil {
			return err
		}
		var umountErr error
		go func() {
			_ = f.Close()
		}()
		go func() {
			umountErr = syscall.Unmount("/mp", 0)
		}()
		synctest.Wait()
		switch {
		case umountErr == nil:
			sawUnmounted.Store(true)
		case errors.Is(umountErr, syscall.EBUSY):
			sawBusy.Store(true)
			if err := syscall.Unmount("/mp", 0); err != nil {
				return err
			}
		default:
			return umountErr
		}
		return nil
	})
	if !sawBusy.Load() || !sawUnmounted.Load() {
		t.Fatalf("DPOR missed schedule outcome: sawBusy=%v sawUnmounted=%v", sawBusy.Load(), sawUnmounted.Load())
	}
}

func TestDSTMountDetachConcurrentReaderDPOR(t *testing.T) {
	var sawLive, sawGone atomic.Bool
	simulation.ExploreTest(t, 43, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/mp", 0o755); err != nil {
			return err
		}
		if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
			return err
		}
		if err := os.WriteFile("/mp/item", []byte("payload"), 0o644); err != nil {
			return err
		}
		var (
			readBytes []byte
			readErr   error
			umountErr error
		)
		go func() {
			readBytes, readErr = os.ReadFile("/mp/item")
		}()
		go func() {
			umountErr = syscall.Unmount("/mp", syscall.MNT_DETACH)
		}()
		synctest.Wait()
		if umountErr != nil {
			return umountErr
		}
		switch {
		case readErr == nil && string(readBytes) == "payload":
			sawLive.Store(true)
		case errors.Is(readErr, syscall.ENOENT):
			sawGone.Store(true)
		default:
			return fmt.Errorf("unexpected ReadFile = %q, %v", readBytes, readErr)
		}
		return nil
	})
	if !sawLive.Load() || !sawGone.Load() {
		t.Fatalf("DPOR missed detach schedule outcome: sawLive=%v sawGone=%v", sawLive.Load(), sawGone.Load())
	}
}

func TestDSTMountFileChdirRemountAndProcExitDPOR(t *testing.T) {
	t.Run("FileChdirVsUnmount", func(t *testing.T) {
		var sawBusy, sawUnmounted atomic.Bool
		simulation.ExploreTest(t, 51, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
				return err
			}
			rootDir, err := os.Open("/")
			if err != nil {
				return err
			}
			defer rootDir.Close()
			if err := os.Chdir("/mp"); err != nil {
				return err
			}
			var umountErr error
			go func() {
				_ = rootDir.Chdir()
			}()
			go func() {
				umountErr = syscall.Unmount("/mp", 0)
			}()
			synctest.Wait()
			switch {
			case umountErr == nil:
				sawUnmounted.Store(true)
			case errors.Is(umountErr, syscall.EBUSY):
				sawBusy.Store(true)
				if err := syscall.Unmount("/mp", 0); err != nil {
					return err
				}
			default:
				return umountErr
			}
			return nil
		})
		if !sawBusy.Load() || !sawUnmounted.Load() {
			t.Fatalf("File.Chdir vs Unmount missed outcome: sawBusy=%v sawUnmounted=%v", sawBusy.Load(), sawUnmounted.Load())
		}
	})

	t.Run("FileChmodVsBindRemountRO", func(t *testing.T) {
		var sawOK, sawEROFS atomic.Bool
		simulation.ExploreTest(t, 52, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
				return err
			}
			if err := os.WriteFile("/mp/f", []byte("x"), 0o644); err != nil {
				return err
			}
			roHandle, err := os.Open("/mp/f")
			if err != nil {
				return err
			}
			defer roHandle.Close()
			var chmodErr, remountErr error
			go func() {
				chmodErr = roHandle.Chmod(0o600)
			}()
			go func() {
				remountErr = syscall.Mount("", "/mp", "", testMSBind|testMSRemount|syscall.MS_RDONLY, "")
			}()
			synctest.Wait()
			if remountErr != nil {
				return remountErr
			}
			switch {
			case chmodErr == nil:
				sawOK.Store(true)
			case errors.Is(chmodErr, syscall.EROFS):
				sawEROFS.Store(true)
			default:
				return chmodErr
			}
			return syscall.Unmount("/mp", syscall.MNT_DETACH)
		})
		if !sawOK.Load() || !sawEROFS.Load() {
			t.Fatalf("File.Chmod vs BindRemountRO missed outcome: sawOK=%v sawEROFS=%v", sawOK.Load(), sawEROFS.Load())
		}
	})

	t.Run("ProcessExitCwdVsUnmount", func(t *testing.T) {
		var sawBusy, sawUnmounted atomic.Bool
		simulation.ExploreTest(t, 53, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var errOut error
			simulation.Host("h", func() {
				if err := os.Mkdir("/mp", 0o755); err != nil {
					errOut = err
					return
				}
				if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
					errOut = err
					return
				}
				ready := make(chan struct{})
				go simulation.Process("worker", func() {
					_ = os.Chdir("/mp")
					close(ready)
				})
				<-ready
				umountErr := syscall.Unmount("/mp", 0)
				synctest.Wait()
				switch {
				case umountErr == nil:
					sawUnmounted.Store(true)
				case errors.Is(umountErr, syscall.EBUSY):
					sawBusy.Store(true)
					errOut = syscall.Unmount("/mp", 0)
				default:
					errOut = umountErr
				}
			})
			return errOut
		})
		if !sawBusy.Load() || !sawUnmounted.Load() {
			t.Fatalf("Process exit cwd vs Unmount missed outcome: sawBusy=%v sawUnmounted=%v", sawBusy.Load(), sawUnmounted.Load())
		}
	})

	t.Run("TmpfsCapWriteVsRootSymlink128", func(t *testing.T) {
		var sawSymOK, sawSymENOSPC atomic.Bool
		longTarget := strings.Repeat("s", 128)
		simulation.ExploreTest(t, 54, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, "size=4k"); err != nil {
				return err
			}
			f, err := os.OpenFile("/mp/fill", os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				return err
			}
			defer f.Close()
			r, err := os.OpenRoot("/mp")
			if err != nil {
				return err
			}
			defer r.Close()
			buf := make([]byte, 4096)
			start := make(chan struct{})
			done1 := make(chan struct{})
			done2 := make(chan struct{})
			var symErr, writeErr error
			go func() {
				defer close(done1)
				<-start
				_, writeErr = f.Write(buf)
			}()
			go func() {
				defer close(done2)
				<-start
				symErr = r.Symlink(longTarget, "long_sym")
			}()
			synctest.Wait()
			close(start)
			<-done1
			<-done2
			switch {
			case symErr == nil && errors.Is(writeErr, syscall.ENOSPC):
				sawSymOK.Store(true)
			case errors.Is(symErr, syscall.ENOSPC) && writeErr == nil:
				sawSymENOSPC.Store(true)
			default:
				return fmt.Errorf("unexpected outcomes: symErr=%v writeErr=%v", symErr, writeErr)
			}
			return syscall.Unmount("/mp", syscall.MNT_DETACH)
		})
		if !sawSymOK.Load() || !sawSymENOSPC.Load() {
			t.Fatalf("Write vs 128B Root.Symlink on capped tmpfs missed outcome: sawSymOK=%v sawSymENOSPC=%v", sawSymOK.Load(), sawSymENOSPC.Load())
		}
	})

	t.Run("TmpfsUnlinkedCloseVsWriteENOSPC", func(t *testing.T) {
		var sawWriteOK, sawWriteENOSPC atomic.Bool
		simulation.ExploreTest(t, 62, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, "size=4k"); err != nil {
				return err
			}
			buf := make([]byte, 4096)
			if err := os.WriteFile("/mp/old", buf, 0o644); err != nil {
				return err
			}
			pinned, err := os.Open("/mp/old")
			if err != nil {
				return err
			}
			if err := os.Remove("/mp/old"); err != nil {
				_ = pinned.Close()
				return err
			}
			writer, err := os.OpenFile("/mp/new", os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				_ = pinned.Close()
				return err
			}
			defer writer.Close()
			start := make(chan struct{})
			done1 := make(chan struct{})
			done2 := make(chan struct{})
			var writeErr error
			go func() {
				defer close(done1)
				<-start
				_ = pinned.Close()
			}()
			go func() {
				defer close(done2)
				<-start
				_, writeErr = writer.Write(buf)
			}()
			synctest.Wait()
			close(start)
			<-done1
			<-done2
			switch {
			case writeErr == nil:
				sawWriteOK.Store(true)
			case errors.Is(writeErr, syscall.ENOSPC):
				sawWriteENOSPC.Store(true)
			default:
				return writeErr
			}
			return syscall.Unmount("/mp", syscall.MNT_DETACH)
		})
		if !sawWriteOK.Load() || !sawWriteENOSPC.Load() {
			t.Fatalf("Unlinked Close vs Write on capped tmpfs missed outcome: sawOK=%v sawENOSPC=%v", sawWriteOK.Load(), sawWriteENOSPC.Load())
		}
	})

	t.Run("TmpfsCapWriteVsRemoveAll", func(t *testing.T) {
		var sawWriteOK, sawWriteENOSPC atomic.Bool
		simulation.ExploreTest(t, 55, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, "size=4k"); err != nil {
				return err
			}
			if err := os.Mkdir("/mp/dir", 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile("/mp/writer", os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := os.WriteFile("/mp/dir/occupy", make([]byte, 4096), 0o644); err != nil {
				return err
			}
			buf := make([]byte, 4096)
			var writeErr, rmErr error
			go func() {
				_, writeErr = f.Write(buf)
			}()
			go func() {
				rmErr = os.RemoveAll("/mp/dir")
			}()
			synctest.Wait()
			if rmErr != nil {
				return rmErr
			}
			switch {
			case writeErr == nil:
				sawWriteOK.Store(true)
			case errors.Is(writeErr, syscall.ENOSPC):
				sawWriteENOSPC.Store(true)
			default:
				return writeErr
			}
			return syscall.Unmount("/mp", syscall.MNT_DETACH)
		})
		if !sawWriteOK.Load() || !sawWriteENOSPC.Load() {
			t.Fatalf("Write vs RemoveAll on capped tmpfs missed outcome: sawOK=%v sawENOSPC=%v", sawWriteOK.Load(), sawWriteENOSPC.Load())
		}
	})

	t.Run("SharedRootConcurrentOpsAndCloseExhaustedWithoutBlindBlocks", func(t *testing.T) {
		var sawStatOK, sawStatClosed atomic.Bool
		res := simulation.ExploreWith(56, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 256,
		}, func() error {
			var runErr error
			simulation.Host("h", func() {
				if err := os.MkdirAll("/src", 0o755); err != nil {
					runErr = err
					return
				}
				if err := os.WriteFile("/src/f", []byte("ok"), 0o644); err != nil {
					runErr = err
					return
				}
				if err := os.Mkdir("/mp", 0o755); err != nil {
					runErr = err
					return
				}
				if err := syscall.Mount("/src", "/mp", "", testMSBind, ""); err != nil {
					runErr = err
					return
				}
				r, err := os.OpenRoot("/mp")
				if err != nil {
					runErr = err
					return
				}
				simulation.SlowDisk("h", 5*time.Millisecond)
				var statErr error
				var closedMarker int
				d1 := make(chan struct{})
				d2 := make(chan struct{})
				go func() {
					defer close(d1)
					_, statErr = r.Stat("f")
				}()
				go func() {
					defer close(d2)
					closedMarker = 1
					_ = r.Close()
				}()
				<-d1
				<-d2
				simulation.SlowDisk("h", 0)
				switch {
				case statErr == nil:
					sawStatOK.Store(true)
				case errors.Is(statErr, os.ErrClosed):
					if closedMarker != 1 {
						runErr = fmt.Errorf("closedMarker = %d after ErrClosed, want 1", closedMarker)
						return
					}
					sawStatClosed.Store(true)
				default:
					runErr = statErr
					return
				}
				runErr = syscall.Unmount("/mp", 0)
			})
			return runErr
		})
		if len(res.Failures) > 0 || res.Uninstrumented || !res.Exhausted {
			t.Fatalf("shared Root DPOR result = %+v, want 0 failures, Uninstrumented=false, Exhausted=true", res)
		}
		if !sawStatOK.Load() || !sawStatClosed.Load() {
			t.Fatalf("shared Root DPOR missed outcome: sawStatOK=%v sawStatClosed=%v", sawStatOK.Load(), sawStatClosed.Load())
		}
	})

	t.Run("FstatfsVsBindRemountRO", func(t *testing.T) {
		var sawRW, sawRO atomic.Bool
		simulation.ExploreTest(t, 57, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
				return err
			}
			df, err := os.Open("/mp")
			if err != nil {
				return err
			}
			defer df.Close()
			dfd := int(df.Fd())
			var st syscall.Statfs_t
			var fstatErr, remErr error
			go func() {
				fstatErr = syscall.Fstatfs(dfd, &st)
			}()
			go func() {
				remErr = syscall.Mount("", "/mp", "", testMSBind|testMSRemount|syscall.MS_RDONLY, "")
			}()
			synctest.Wait()
			if fstatErr != nil {
				return fstatErr
			}
			if remErr != nil {
				return remErr
			}
			if st.Flags&1 != 0 {
				sawRO.Store(true)
			} else {
				sawRW.Store(true)
			}
			return syscall.Unmount("/mp", syscall.MNT_DETACH)
		})
		if !sawRW.Load() || !sawRO.Load() {
			t.Fatalf("Fstatfs vs BindRemountRO missed outcome: sawRW=%v sawRO=%v", sawRW.Load(), sawRO.Load())
		}
	})

	t.Run("DeviceOpenVsBindRemountNodev", func(t *testing.T) {
		var sawOK, sawEACCES atomic.Bool
		simulation.ExploreTest(t, 58, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.WriteFile("/null_mp", nil, 0o644); err != nil {
				return err
			}
			if err := syscall.Mount("/dev/null", "/null_mp", "", testMSBind, ""); err != nil {
				return err
			}
			var openF *os.File
			var openErr, remErr error
			go func() {
				openF, openErr = os.Open("/null_mp")
			}()
			go func() {
				remErr = syscall.Mount("", "/null_mp", "", testMSBind|testMSRemount|testMSNodev, "")
			}()
			synctest.Wait()
			if openF != nil {
				_ = openF.Close()
			}
			if remErr != nil {
				return remErr
			}
			switch {
			case openErr == nil:
				sawOK.Store(true)
			case errors.Is(openErr, syscall.EACCES):
				sawEACCES.Store(true)
			default:
				return openErr
			}
			return syscall.Unmount("/null_mp", 0)
		})
		if !sawOK.Load() || !sawEACCES.Load() {
			t.Fatalf("DeviceOpen vs BindRemountNodev missed outcome: sawOK=%v sawEACCES=%v", sawOK.Load(), sawEACCES.Load())
		}
	})

	t.Run("DetachedSingleMountConcurrentCloseFinalDrain", func(t *testing.T) {
		var sawBeforeDrain, sawAfterDrain atomic.Bool
		simulation.ExploreTest(t, 59, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			var drained atomic.Bool
			if err := os.DSTAttachTestBackendMount("/mp", os.DSTTestMountBackendHooks{
				FSType:       "fuse.ocifs",
				Source:       "ocifs",
				Magic:        testFuseMagic,
				OnFinalDrain: func() { drained.Store(true) },
			}); err != nil {
				return err
			}
			h1, err := os.Open("/mp")
			if err != nil {
				return err
			}
			h2, err := os.OpenRoot("/mp")
			if err != nil {
				_ = h1.Close()
				return err
			}
			if err := syscall.Unmount("/mp", syscall.MNT_DETACH); err != nil {
				_ = h1.Close()
				_ = h2.Close()
				return err
			}
			start := make(chan struct{})
			go func() {
				<-start
				_ = h2.Close()
			}()
			go func() {
				<-start
				_ = h1.Close()
				if drained.Load() {
					sawAfterDrain.Store(true)
				} else {
					sawBeforeDrain.Store(true)
				}
			}()
			synctest.Wait()
			close(start)
			synctest.Wait()
			if !drained.Load() {
				return errors.New("backend did not drain after all detached handles closed")
			}
			return nil
		})
		if !sawBeforeDrain.Load() || !sawAfterDrain.Load() {
			t.Fatalf("DetachedSingleMountConcurrentCloseFinalDrain missed outcome: sawBefore=%v sawAfter=%v",
				sawBeforeDrain.Load(), sawAfterDrain.Load())
		}
	})

	t.Run("DetachedDualBindMountsSharedSuperblockFinalDrain", func(t *testing.T) {
		var sawBeforeDrain, sawAfterDrain atomic.Bool
		simulation.ExploreTest(t, 60, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp1", 0o755); err != nil {
				return err
			}
			if err := os.Mkdir("/mp2", 0o755); err != nil {
				return err
			}
			var drained atomic.Bool
			if err := os.DSTAttachTestBackendMount("/mp1", os.DSTTestMountBackendHooks{
				FSType:       "fuse.ocifs",
				Source:       "ocifs",
				Magic:        testFuseMagic,
				OnFinalDrain: func() { drained.Store(true) },
			}); err != nil {
				return err
			}
			if err := syscall.Mount("/mp1", "/mp2", "", testMSBind, ""); err != nil {
				return err
			}
			h1, err := os.Open("/mp1")
			if err != nil {
				return err
			}
			h2, err := os.Open("/mp2")
			if err != nil {
				_ = h1.Close()
				return err
			}
			if err := syscall.Unmount("/mp1", syscall.MNT_DETACH); err != nil {
				_ = h1.Close()
				_ = h2.Close()
				return err
			}
			if err := syscall.Unmount("/mp2", syscall.MNT_DETACH); err != nil {
				_ = h1.Close()
				_ = h2.Close()
				return err
			}
			start := make(chan struct{})
			go func() {
				<-start
				_ = h2.Close()
			}()
			go func() {
				<-start
				_ = h1.Close()
				if drained.Load() {
					sawAfterDrain.Store(true)
				} else {
					sawBeforeDrain.Store(true)
				}
			}()
			synctest.Wait()
			close(start)
			synctest.Wait()
			if !drained.Load() {
				return errors.New("shared superblock did not drain after both detached bind mounts closed")
			}
			return nil
		})
		if !sawBeforeDrain.Load() || !sawAfterDrain.Load() {
			t.Fatalf("DetachedDualBindMountsSharedSuperblockFinalDrain missed outcome: sawBefore=%v sawAfter=%v",
				sawBeforeDrain.Load(), sawAfterDrain.Load())
		}
	})

	t.Run("DetachedBindBackendOpenReadVsPrimaryUnmountENOTCONN", func(t *testing.T) {
		var sawOK, sawENOTCONN atomic.Bool
		simulation.ExploreTest(t, 61, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp1", 0o755); err != nil {
				return err
			}
			if err := os.Mkdir("/mp2", 0o755); err != nil {
				return err
			}
			if err := os.DSTAttachTestBackendMount("/mp1", os.DSTTestMountBackendHooks{
				FSType:              "fuse.ocifs",
				Source:              "ocifs",
				Magic:               testFuseMagic,
				DisconnectOnUnmount: true,
			}); err != nil {
				return err
			}
			if err := os.WriteFile("/mp1/f", []byte("hello"), 0o644); err != nil {
				return err
			}
			if err := syscall.Mount("/mp1", "/mp2", "", testMSBind, ""); err != nil {
				return err
			}
			openF, err := os.Open("/mp2/f")
			if err != nil {
				return err
			}
			defer openF.Close()
			if err := syscall.Unmount("/mp2", syscall.MNT_DETACH); err != nil {
				return err
			}
			start := make(chan struct{})
			done1 := make(chan struct{})
			done2 := make(chan struct{})
			var readErr, umountErr error
			buf := make([]byte, 5)
			go func() {
				defer close(done1)
				<-start
				_, readErr = openF.ReadAt(buf, 0)
			}()
			go func() {
				defer close(done2)
				<-start
				umountErr = syscall.Unmount("/mp1", syscall.MNT_DETACH)
			}()
			synctest.Wait()
			close(start)
			<-done1
			<-done2
			if umountErr != nil {
				return umountErr
			}
			switch {
			case readErr == nil && string(buf) == "hello":
				sawOK.Store(true)
			case errors.Is(readErr, syscall.ENOTCONN):
				sawENOTCONN.Store(true)
			default:
				return fmt.Errorf("unexpected ReadAt result: %q, %v", buf, readErr)
			}
			return nil
		})
		if !sawOK.Load() || !sawENOTCONN.Load() {
			t.Fatalf("DetachedBindBackendOpenReadVsPrimaryUnmountENOTCONN missed outcome: sawOK=%v sawENOTCONN=%v",
				sawOK.Load(), sawENOTCONN.Load())
		}
	})

	t.Run("ProcessExitConcurrentLockedFileCloseReclaimsLockAndMount", func(t *testing.T) {
		simulation.ExploreTest(t, 63, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var errOut error
			simulation.Host("h", func() {
				if err := os.Mkdir("/mp", 0o755); err != nil {
					errOut = err
					return
				}
				if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
					errOut = err
					return
				}
				procDone := make(chan struct{})
				go func() {
					defer close(procDone)
					simulation.Process("victim", func() {
						f, err := os.OpenFile("/mp/lock", os.O_RDWR|os.O_CREATE, 0o644)
						if err != nil {
							return
						}
						if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
							_ = f.Close()
							return
						}
						ready := make(chan struct{})
						go func() {
							close(ready)
							_ = f.Close()
						}()
						<-ready
					})
				}()
				<-procDone
				peer, err := os.OpenFile("/mp/lock", os.O_RDWR, 0)
				if err != nil {
					errOut = err
					return
				}
				if err := syscall.Flock(int(peer.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					_ = peer.Close()
					errOut = fmt.Errorf("peer Flock after victim exit: %w", err)
					return
				}
				_ = peer.Close()
				if err := syscall.Unmount("/mp", 0); err != nil {
					errOut = fmt.Errorf("Unmount(/mp, 0) after victim exit: %w", err)
					return
				}
			})
			return errOut
		})
	})

	t.Run("ProcessExitDrainingClosedRootReclaimsMount", func(t *testing.T) {
		simulation.ExploreTest(t, 66, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var errOut error
			simulation.Host("h", func() {
				if err := os.Mkdir("/src", 0o755); err != nil {
					errOut = err
					return
				}
				if err := os.WriteFile("/src/f", []byte("ok"), 0o644); err != nil {
					errOut = err
					return
				}
				if err := os.Mkdir("/mp", 0o755); err != nil {
					errOut = err
					return
				}
				if err := syscall.Mount("/src", "/mp", "", testMSBind, ""); err != nil {
					errOut = err
					return
				}
				simulation.SlowDisk("h", 5*time.Millisecond)
				simulation.Process("victim", func() {
					r, err := os.OpenRoot("/mp")
					if err != nil {
						return
					}
					started := make(chan struct{})
					go func() {
						close(started)
						_, _ = r.Stat("f")
					}()
					<-started
					synctest.Wait()
					_ = r.Close()
				})
				simulation.SlowDisk("h", 0)
				if err := syscall.Unmount("/mp", 0); err != nil {
					errOut = fmt.Errorf("Unmount(/mp, 0) after draining Root exit: %w", err)
					return
				}
			})
			return errOut
		})
	})

	t.Run("ProcessExitConcurrentMunmapPendingLocksAndRawCloseAtomicity", func(t *testing.T) {
		const fcntlOFDSetlk = 37
		simulation.ExploreTest(t, 67, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var errOut error
			simulation.Host("h", func() {
				if err := os.Mkdir("/mp", 0o755); err != nil {
					errOut = err
					return
				}
				if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
					errOut = err
					return
				}
				if err := os.WriteFile("/mp/lock", make([]byte, 4096), 0o644); err != nil {
					errOut = err
					return
				}
				if err := os.WriteFile("/mp/rawlock", []byte("x"), 0o644); err != nil {
					errOut = err
					return
				}
				procDone := make(chan struct{})
				go func() {
					defer close(procDone)
					simulation.Process("victim", func() {
						f, err := os.OpenFile("/mp/lock", os.O_RDWR, 0)
						if err != nil {
							return
						}
						fd := int(f.Fd())
						if err := syscall.Flock(fd, syscall.LOCK_EX); err != nil {
							_ = f.Close()
							return
						}
						lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 64}
						if err := syscall.FcntlFlock(uintptr(fd), fcntlOFDSetlk, &lk); err != nil {
							_ = f.Close()
							return
						}
						mm, err := syscall.Mmap(fd, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
						if err != nil {
							_ = f.Close()
							return
						}
						_ = f.Close()

						f2, err := os.OpenFile("/mp/rawlock", os.O_RDWR, 0)
						if err != nil {
							_ = syscall.Munmap(mm)
							return
						}
						fd2 := int(f2.Fd())
						_ = syscall.Flock(fd2, syscall.LOCK_EX)
						r, err := os.OpenRoot("/mp")
						if err != nil {
							_ = syscall.Close(fd2)
							_ = syscall.Munmap(mm)
							return
						}

						r1 := make(chan struct{})
						r2 := make(chan struct{})
						r3 := make(chan struct{})
						go func() {
							close(r1)
							_ = syscall.Munmap(mm)
						}()
						go func() {
							close(r2)
							_ = syscall.Close(fd2)
						}()
						go func() {
							close(r3)
							_ = r.Close()
						}()
						<-r1
						<-r2
						<-r3
					})
				}()
				<-procDone

				peer, err := os.OpenFile("/mp/lock", os.O_RDWR, 0)
				if err != nil {
					errOut = err
					return
				}
				pfd := int(peer.Fd())
				if err := syscall.Flock(pfd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					_ = peer.Close()
					errOut = fmt.Errorf("peer Flock on /mp/lock after Munmap+exit: %w", err)
					return
				}
				lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: 0, Start: 0, Len: 64}
				if err := syscall.FcntlFlock(uintptr(pfd), fcntlOFDSetlk, &lk); err != nil {
					_ = peer.Close()
					errOut = fmt.Errorf("peer F_OFD_SETLK on /mp/lock after Munmap+exit: %w", err)
					return
				}
				_ = peer.Close()

				peer2, err := os.OpenFile("/mp/rawlock", os.O_RDWR, 0)
				if err != nil {
					errOut = err
					return
				}
				if err := syscall.Flock(int(peer2.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					_ = peer2.Close()
					errOut = fmt.Errorf("peer Flock on /mp/rawlock after raw Close+exit: %w", err)
					return
				}
				_ = peer2.Close()

				if err := syscall.Unmount("/mp", 0); err != nil {
					errOut = fmt.Errorf("Unmount(/mp, 0) after Munmap+Close+exit: %w", err)
					return
				}
			})
			return errOut
		})
	})

	t.Run("BlockedFlockClosedPinVsUnmountAndProcessTeardown", func(t *testing.T) {
		simulation.ExploreTest(t, 68, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var errOut error
			simulation.Host("h", func() {
				if err := os.Mkdir("/mp1", 0o755); err != nil {
					errOut = err
					return
				}
				if err := os.Mkdir("/mp2", 0o755); err != nil {
					errOut = err
					return
				}
				if err := syscall.Mount("t", "/mp1", "tmpfs", 0, ""); err != nil {
					errOut = err
					return
				}
				if err := os.WriteFile("/mp1/lock", []byte("x"), 0o644); err != nil {
					errOut = err
					return
				}
				if err := syscall.Mount("/mp1", "/mp2", "", testMSBind, ""); err != nil {
					errOut = err
					return
				}
				holder, err := os.Open("/mp1/lock")
				if err != nil {
					errOut = err
					return
				}
				defer holder.Close()
				_ = syscall.Flock(int(holder.Fd()), syscall.LOCK_EX)
				simulation.Process("victim_waiter", func() {
					w, err := os.OpenFile("/mp2/lock", os.O_RDWR, 0)
					if err != nil {
						return
					}
					wfd := int(w.Fd())
					entered := make(chan struct{})
					go func() {
						close(entered)
						_ = syscall.Flock(wfd, syscall.LOCK_EX)
					}()
					<-entered
					synctest.Wait()
					_ = w.Close()
				})
				if err := syscall.Unmount("/mp2", 0); err != nil {
					errOut = fmt.Errorf("Unmount(/mp2, 0) after blocked closed waiter Process exit: %w", err)
					return
				}
				_ = syscall.Unmount("/mp1", syscall.MNT_DETACH)
			})
			return errOut
		})

		var sawBusy, sawUnmounted atomic.Bool
		simulation.ExploreTest(t, 69, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp1", 0o755); err != nil {
				return err
			}
			if err := os.Mkdir("/mp2", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp1", "tmpfs", 0, ""); err != nil {
				return err
			}
			if err := os.WriteFile("/mp1/lock", []byte("x"), 0o644); err != nil {
				return err
			}
			if err := syscall.Mount("/mp1", "/mp2", "", testMSBind, ""); err != nil {
				return err
			}
			holder, err := os.Open("/mp1/lock")
			if err != nil {
				return err
			}
			_ = syscall.Flock(int(holder.Fd()), syscall.LOCK_EX)
			w2, err := os.OpenFile("/mp2/lock", os.O_RDWR, 0)
			if err != nil {
				_ = holder.Close()
				return err
			}
			w2fd := int(w2.Fd())
			w2Done := make(chan error, 1)
			go func() {
				w2Done <- syscall.Flock(w2fd, syscall.LOCK_EX)
			}()
			synctest.Wait()
			_ = w2.Close()

			start := make(chan struct{})
			d1 := make(chan struct{})
			d2 := make(chan struct{})
			var umErr error
			go func() {
				defer close(d1)
				<-start
				_ = holder.Close()
			}()
			go func() {
				defer close(d2)
				<-start
				umErr = syscall.Unmount("/mp2", 0)
			}()
			synctest.Wait()
			close(start)
			<-d1
			<-d2
			if wErr := <-w2Done; wErr != nil {
				return wErr
			}
			switch {
			case umErr == nil:
				sawUnmounted.Store(true)
			case errors.Is(umErr, syscall.EBUSY):
				sawBusy.Store(true)
				if err := syscall.Unmount("/mp2", 0); err != nil {
					return err
				}
			default:
				return umErr
			}
			return syscall.Unmount("/mp1", syscall.MNT_DETACH)
		})
		if !sawBusy.Load() || !sawUnmounted.Load() {
			t.Fatalf("closed-while-blocked Flock drain vs Unmount missed outcome: sawBusy=%v sawUnmounted=%v",
				sawBusy.Load(), sawUnmounted.Load())
		}

		// Two concurrent closed-while-blocked Flock waiters on the same fd plus a
		// third blocking contender must drain completely without leaking holders.
		simulation.ExploreTest(t, 70, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
				return err
			}
			if err := os.WriteFile("/mp/lock", []byte("x"), 0o644); err != nil {
				return err
			}
			holder, err := os.Open("/mp/lock")
			if err != nil {
				return err
			}
			_ = syscall.Flock(int(holder.Fd()), syscall.LOCK_EX)

			w, err := os.OpenFile("/mp/lock", os.O_RDWR, 0)
			if err != nil {
				_ = holder.Close()
				return err
			}
			wfd := int(w.Fd())
			p3, err := os.OpenFile("/mp/lock", os.O_RDWR, 0)
			if err != nil {
				_ = w.Close()
				_ = holder.Close()
				return err
			}
			p3fd := int(p3.Fd())

			d1 := make(chan error, 1)
			d2 := make(chan error, 1)
			d3 := make(chan error, 1)
			go func() { d1 <- syscall.Flock(wfd, syscall.LOCK_EX) }()
			go func() { d2 <- syscall.Flock(wfd, syscall.LOCK_EX) }()
			go func() {
				err := syscall.Flock(p3fd, syscall.LOCK_EX)
				_ = p3.Close()
				d3 <- err
			}()
			synctest.Wait()
			_ = w.Close()
			_ = holder.Close()

			if err := <-d1; err != nil {
				return err
			}
			if err := <-d2; err != nil {
				return err
			}
			if err := <-d3; err != nil {
				return err
			}
			probe, err := os.Open("/mp/lock")
			if err != nil {
				return err
			}
			if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				_ = probe.Close()
				return fmt.Errorf("probe Flock after two closed waiters + p3 drained: %w", err)
			}
			_ = probe.Close()
			return syscall.Unmount("/mp", 0)
		})
	})

	t.Run("UncappedTmpfsUnlinkedCloseVsFstatfsAndBindRemountCap", func(t *testing.T) {
		var sawPinnedBfree, sawFreedBfree atomic.Bool
		simulation.ExploreTest(t, 64, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp", "tmpfs", 0, ""); err != nil {
				return err
			}
			var baseSt syscall.Statfs_t
			if err := syscall.Statfs("/mp", &baseSt); err != nil {
				return err
			}
			if err := os.WriteFile("/mp/old", make([]byte, 4096), 0o644); err != nil {
				return err
			}
			pinned, err := os.Open("/mp/old")
			if err != nil {
				return err
			}
			if err := os.Remove("/mp/old"); err != nil {
				_ = pinned.Close()
				return err
			}
			mpDir, err := os.Open("/mp")
			if err != nil {
				_ = pinned.Close()
				return err
			}
			defer mpDir.Close()
			dfd := int(mpDir.Fd())
			start := make(chan struct{})
			done1 := make(chan struct{})
			done2 := make(chan struct{})
			var st syscall.Statfs_t
			var stErr error
			go func() {
				defer close(done1)
				<-start
				_ = pinned.Close()
			}()
			go func() {
				defer close(done2)
				<-start
				stErr = syscall.Fstatfs(dfd, &st)
			}()
			synctest.Wait()
			close(start)
			<-done1
			<-done2
			if stErr != nil {
				return stErr
			}
			switch st.Bfree {
			case baseSt.Bfree - 1:
				sawPinnedBfree.Store(true)
			case baseSt.Bfree:
				sawFreedBfree.Store(true)
			default:
				return fmt.Errorf("unexpected Bfree=%d (base=%d)", st.Bfree, baseSt.Bfree)
			}
			return syscall.Unmount("/mp", syscall.MNT_DETACH)
		})
		if !sawPinnedBfree.Load() || !sawFreedBfree.Load() {
			t.Fatalf("uncapped tmpfs unlinked Close vs Fstatfs missed outcome: sawPinned=%v sawFreed=%v",
				sawPinnedBfree.Load(), sawFreedBfree.Load())
		}

		var sawRemountOK, sawRemountEINVAL atomic.Bool
		simulation.ExploreTest(t, 65, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.Mkdir("/mp1", 0o755); err != nil {
				return err
			}
			if err := os.Mkdir("/mp2", 0o755); err != nil {
				return err
			}
			if err := syscall.Mount("t", "/mp1", "tmpfs", 0, ""); err != nil {
				return err
			}
			if err := syscall.Mount("/mp1", "/mp2", "", testMSBind, ""); err != nil {
				return err
			}
			buf := make([]byte, 4096)
			if err := os.WriteFile("/mp1/keep", buf, 0o644); err != nil {
				return err
			}
			if err := os.WriteFile("/mp1/old", buf, 0o644); err != nil {
				return err
			}
			pinned, err := os.Open("/mp1/old")
			if err != nil {
				return err
			}
			if err := os.Remove("/mp1/old"); err != nil {
				_ = pinned.Close()
				return err
			}
			start := make(chan struct{})
			done1 := make(chan struct{})
			done2 := make(chan struct{})
			var remErr error
			go func() {
				defer close(done1)
				<-start
				_ = pinned.Close()
			}()
			go func() {
				defer close(done2)
				<-start
				remErr = syscall.Mount("", "/mp2", "", testMSRemount, "size=4k")
			}()
			synctest.Wait()
			close(start)
			<-done1
			<-done2
			switch {
			case remErr == nil:
				sawRemountOK.Store(true)
			case errors.Is(remErr, syscall.EINVAL):
				sawRemountEINVAL.Store(true)
			default:
				return remErr
			}
			_ = syscall.Unmount("/mp2", syscall.MNT_DETACH)
			return syscall.Unmount("/mp1", syscall.MNT_DETACH)
		})
		if !sawRemountOK.Load() || !sawRemountEINVAL.Load() {
			t.Fatalf("uncapped tmpfs unlinked Close vs bind MS_REMOUNT(size=4k) missed outcome: sawOK=%v sawEINVAL=%v",
				sawRemountOK.Load(), sawRemountEINVAL.Load())
		}
	})
}

func testSysRenameat2Num() uintptr {
	switch runtime.GOARCH {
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
	panic("unsupported GOARCH: " + runtime.GOARCH)
}
