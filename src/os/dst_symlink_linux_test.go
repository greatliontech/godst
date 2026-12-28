// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/simulation"
	"testing/synctest"
	"time"
)

type symErrView struct {
	nilErr  bool
	wrap    string // "path" | "link" | "raw"
	op      string
	relPath string
	oldPath string
	newPath string
	inner   string
}

func projectSymErr(base string, err error) symErrView {
	if err == nil {
		return symErrView{nilErr: true}
	}
	v := symErrView{wrap: "raw"}
	trim := func(p string) string {
		if base != "" && p == base {
			return "."
		}
		if base != "" && strings.HasPrefix(p, base+"/") {
			return strings.TrimPrefix(p, base+"/")
		}
		return p
	}
	inner := err
	var pe *os.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &le):
		v.wrap = "link"
		v.op = le.Op
		v.oldPath = trim(le.Old)
		v.newPath = trim(le.New)
		inner = le.Err
	case errors.As(err, &pe):
		v.wrap = "path"
		v.op = pe.Op
		v.relPath = trim(pe.Path)
		inner = pe.Err
	}
	var subPE *os.PathError
	if errors.As(inner, &subPE) {
		v.inner = "sub:" + subPE.Op + ":" + trim(subPE.Path) + ":" + classifySymLeaf(subPE.Err)
	} else {
		v.inner = classifySymLeaf(inner)
	}
	return v
}

func classifySymLeaf(err error) string {
	var errno syscall.Errno
	switch {
	case errors.As(err, &errno):
		return fmt.Sprintf("errno:%d", int(errno))
	case errors.Is(err, os.ErrPathEscapes):
		return "ErrPathEscapes"
	case errors.Is(err, os.ErrInvalid):
		return "ErrInvalid"
	case errors.Is(err, os.ErrClosed):
		return "ErrClosed"
	case errors.Is(err, os.DSTErrUnsupportedFS):
		return "ErrUnsupportedFS"
	default:
		return "untyped"
	}
}

type symRow struct {
	tag   string
	err   symErrView
	state string
}

// runSymlinkScenario executes a single exhaustive symlink & os.Root scenario
// against baseDir (a host TempDir outside a bubble, or "/work" inside a bubble)
// and returns deterministic observations for 1-to-1 host-vs-sim comparison.
func runSymlinkScenario(baseDir, outsideDir string, rawRename func(oldname, newname string) error) []symRow {
	var rows []symRow
	recErr := func(tag string, err error) {
		rows = append(rows, symRow{tag: tag, err: projectSymErr(baseDir, err)})
	}
	recVal := func(tag, val string, err error) {
		r := symRow{tag: tag, err: projectSymErr(baseDir, err)}
		if err == nil {
			r.state = val
		}
		rows = append(rows, r)
	}
	recFI := func(tag string, fi os.FileInfo, err error) {
		r := symRow{tag: tag, err: projectSymErr(baseDir, err)}
		if err == nil {
			st := fi.Sys().(*syscall.Stat_t)
			size := fi.Size()
			nlink := int(st.Nlink)
			if fi.IsDir() {
				// Directory sizes and subdirectory link counts vary across host
				// filesystems (design.md, fs-dir-nlink).
				size = -1
				nlink = -1
			}
			r.state = fmt.Sprintf("name=%s type=%v size=%d ifmt=%#o nlink=%d",
				fi.Name(), fi.Mode()&os.ModeType, size, st.Mode&syscall.S_IFMT, nlink)
		}
		rows = append(rows, r)
	}

	must := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	must(os.MkdirAll(baseDir, 0o755))
	must(os.MkdirAll(outsideDir, 0o755))
	must(os.WriteFile(outsideDir+"/secret", []byte("top-secret"), 0o644))

	origCwd, err := os.Getwd()
	must(err)
	must(os.Chdir(baseDir))
	defer func() { _ = os.Chdir(origCwd) }()

	// Baseline fixtures inside baseDir.
	must(os.WriteFile("file", []byte("hello"), 0o644))
	must(os.Chmod("file", 0o644))
	must(os.MkdirAll("dir/sub", 0o755))
	must(os.WriteFile("dir/inner", []byte("inside"), 0o644))
	must(os.Mkdir("emptydir", 0o755))
	must(os.Mkdir("rodir", 0o500))
	defer func() { _ = os.Chmod(baseDir+"/rodir", 0o700) }()

	// 1. Target bounds, NUL precedence, non-UTF-8 bytes, and slashed newname on os.Symlink.
	long4095 := strings.Repeat("a", 4095)
	long4096 := strings.Repeat("a", 4096)
	nonUTF8 := "raw-\xff\xfe\x80-target"

	recErr("os.Symlink(empty,valid)", os.Symlink("", "s_bad_empty"))
	recErr("os.Symlink(empty,missing_parent)", os.Symlink("", "no_dir/s"))
	recErr("os.Symlink(empty,file_parent)", os.Symlink("", "file/s"))
	recErr("os.Symlink(4096,valid)", os.Symlink(long4096, "s_4096"))
	recErr("os.Symlink(4096,empty)", os.Symlink(long4096, ""))
	recErr("os.Symlink(empty,nul_new)", os.Symlink("", "bad\x00"))
	recErr("os.Symlink(nul_old,empty)", os.Symlink("bad\x00", ""))
	recErr("os.Symlink(4096,nul_new)", os.Symlink(long4096, "bad\x00"))
	recErr("os.Symlink(ok,empty)", os.Symlink("file", ""))
	recErr("os.Symlink(ok,dot)", os.Symlink("file", "."))
	recErr("os.Symlink(ok,existing_file)", os.Symlink("file", "file"))
	recErr("os.Symlink(ok,existing_file_slash)", os.Symlink("file", "file/"))
	recErr("os.Symlink(ok,existing_dir_slash)", os.Symlink("file", "dir/"))
	recErr("os.Symlink(ok,missing_slash)", os.Symlink("file", "new_sym_slash/"))
	if os.Getuid() != 0 {
		recErr("os.Symlink(ok,rodir)", os.Symlink("file", "rodir/s"))
	}

	recErr("os.Symlink(4095)", os.Symlink(long4095, "s_4095"))
	got4095, err := os.Readlink("s_4095")
	recVal("os.Readlink(4095)", fmt.Sprintf("len=%d eq=%v", len(got4095), got4095 == long4095), err)
	fi4095, err := os.Lstat("s_4095")
	recFI("os.Lstat(4095)", fi4095, err)
	must(os.Remove("s_4095"))

	recErr("os.Symlink(nonUTF8)", os.Symlink(nonUTF8, "s_bin"))
	gotBin, err := os.Readlink("s_bin")
	recVal("os.Readlink(nonUTF8)", fmt.Sprintf("eq=%v", gotBin == nonUTF8), err)
	must(os.Remove("s_bin"))

	// Create canonical symlinks for follow/no-follow matrix.
	must(os.Symlink("file", "s_file"))
	must(os.Symlink("file/", "s_file_slash"))
	must(os.Symlink("dir", "s_dir"))
	must(os.Symlink("dir/", "s_dir_slash"))
	must(os.Symlink(strings.Repeat("dir/../", 9)+"dir", "s_dir_wide_target"))
	must(os.Symlink("emptydir", "s_empty"))
	must(os.Symlink("no_such", "s_dang"))
	must(os.Symlink("new_slash/", "s_new_slash"))
	must(os.Symlink(".", "s_dot"))
	must(os.Symlink("emptydir/.", "s_edot"))
	must(os.Symlink("/", "s_root"))
	must(os.Symlink("s_dir", "s_chain_dir"))
	must(os.Symlink("s_loop_b", "s_loop_a"))
	must(os.Symlink("s_loop_a", "s_loop_b"))

	// 2. Unrooted Stat / Lstat / Readlink / OpenDir / ReadDir / Statfs.
	for _, p := range []string{"", "a\x00", "file", "dir", "s_file", "s_file/", "s_file_slash", "s_dir", "s_dir/", "s_chain_dir/", "s_dang", "s_dang/", "s_dot", "s_dot/", "s_loop_a"} {
		v, rerr := os.Readlink(p)
		recVal("os.Readlink("+p+")", v, rerr)
		fi, lerr := os.Lstat(p)
		recFI("os.Lstat("+p+")", fi, lerr)
		sfi, serr := os.Stat(p)
		recFI("os.Stat("+p+")", sfi, serr)
	}
	// Intermediate symlink with trailing slash in target ("s_dir_slash/inner")
	// and >16-component stack-to-heap crossover suffix after an intermediate symlink.
	bInner, err := os.ReadFile("s_dir_slash/inner")
	recVal("os.ReadFile(s_dir_slash/inner)", string(bInner), err)
	deep18 := strings.Repeat("sub/../", 18) + "inner"
	bDeepUnrooted, err := os.ReadFile("s_dir/" + deep18)
	recVal("os.ReadFile(s_dir/deep18)", string(bDeepUnrooted), err)
	bWideTarget, err := os.ReadFile("s_dir_wide_target/inner")
	recVal("os.ReadFile(s_dir_wide_target/inner)", string(bWideTarget), err)
	sRootFI, err := os.Stat("s_root/tmp")
	recFI("os.Stat(s_root/tmp)", sRootFI, err)

	ents, err := os.ReadDir("s_dir")
	recVal("os.ReadDir(s_dir)", fmt.Sprintf("n=%d", len(ents)), err)
	_, err = os.ReadDir("s_file")
	recErr("os.ReadDir(s_file)", err)
	_, err = os.ReadDir("s_dang")
	recErr("os.ReadDir(s_dang)", err)

	var stfs syscall.Statfs_t
	recErr("Statfs(s_file)", syscall.Statfs("s_file", &stfs))
	recErr("Statfs(s_dang)", syscall.Statfs("s_dang", &stfs))

	// 3. Unrooted OpenFile matrix: O_NOFOLLOW, O_DIRECTORY, O_CREATE, O_EXCL,
	// chained terminal-slash symlinks, /proc O_CREATE trailing slashes, and dangling O_CREATE in 0500 dir.
	must(os.Mkdir("ro_sym_holder", 0o700))
	must(os.Symlink("../created_via_dang", "ro_sym_holder/s_create"))
	must(os.Chmod("ro_sym_holder", 0o500))
	defer func() { _ = os.Chmod(baseDir+"/ro_sym_holder", 0o700) }()

	must(os.Mkdir("noexec_dir", 0o000))
	defer func() { _ = os.Chmod(baseDir+"/noexec_dir", 0o700) }()
	must(os.Symlink("s_loop_a/", "s1_to_loop_slash"))
	must(os.Symlink("noexec_dir/x", "s_to_noexec"))
	must(os.Symlink("s_to_noexec/", "s1_to_noexec_slash"))
	must(os.Symlink("file/x", "s_to_enotdir"))
	must(os.Symlink("s_to_enotdir/", "s1_to_enotdir_slash"))
	must(os.Symlink("/proc/self/stat/", "s1_to_proc_stat_slash"))

	for _, tc := range []struct {
		tag  string
		path string
		flag int
	}{
		{"open-nofollow-file", "s_file", os.O_RDONLY | syscall.O_NOFOLLOW},
		{"open-nofollow-dir", "s_dir", os.O_RDONLY | syscall.O_NOFOLLOW},
		{"open-nofollow-dang", "s_dang", os.O_RDONLY | syscall.O_NOFOLLOW},
		{"open-nofollow-odir-file", "s_file", os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_DIRECTORY},
		{"open-nofollow-odir-dir", "s_dir", os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_DIRECTORY},
		{"open-nofollow-slash-dir", "s_dir/", os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_DIRECTORY},
		{"open-nofollow-create-dang", "s_dang", os.O_RDWR | os.O_CREATE | syscall.O_NOFOLLOW},
		{"open-odir-plain-file", "file", os.O_RDONLY | syscall.O_DIRECTORY},
		{"open-excl-dang", "s_dang", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-excl-sfile", "s_file", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-slash-dang", "s_dang/", os.O_RDWR | os.O_CREATE},
		{"open-create-slash-dir", "s_dir/", os.O_RDWR | os.O_CREATE},
		{"open-create-excl-slash-dir", "s_dir/", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-s-file-slash", "s_file_slash", os.O_RDWR | os.O_CREATE},
		{"open-create-s-new-slash", "s_new_slash", os.O_RDWR | os.O_CREATE},
		{"open-create-s1-loop-slash", "s1_to_loop_slash", os.O_RDWR | os.O_CREATE},
		{"open-create-excl-s1-loop-slash", "s1_to_loop_slash", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-s1-noexec-slash", "s1_to_noexec_slash", os.O_RDWR | os.O_CREATE},
		{"open-create-s1-enotdir-slash", "s1_to_enotdir_slash", os.O_RDWR | os.O_CREATE},
		{"open-create-s1-proc-stat-slash", "s1_to_proc_stat_slash", os.O_RDWR | os.O_CREATE},
		{"open-create-excl-s1-proc-stat-slash", "s1_to_proc_stat_slash", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-proc-slash", "/proc/", os.O_RDWR | os.O_CREATE},
		{"open-create-excl-proc-slash", "/proc/", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-proc-stat-slash", "/proc/self/stat/", os.O_RDWR | os.O_CREATE},
		{"open-create-excl-proc-stat-slash", "/proc/self/stat/", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-proc-ns-slash", "/proc/self/ns/pid/", os.O_RDWR | os.O_CREATE},
		{"open-create-proc-bootid-slash", "/proc/sys/kernel/random/boot_id/", os.O_RDWR | os.O_CREATE},
		{"open-create-proc-dead-stat-slash", "/proc/99999999/stat/", os.O_RDWR | os.O_CREATE},
		{"open-create-dot", ".", os.O_RDWR | os.O_CREATE},
		{"open-create-excl-dot", ".", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-excl-dotslash", "./", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"open-create-through-ro-sym", "ro_sym_holder/s_create", os.O_RDWR | os.O_CREATE},
	} {
		f, oerr := os.OpenFile(tc.path, tc.flag, 0o644)
		if f != nil {
			_ = f.Close()
		}
		recErr(tc.tag, oerr)
	}
	_, err = os.Stat("created_via_dang")
	recErr("created_via_dang-exists", err)
	_ = os.Remove("created_via_dang")

	// 4. Unrooted Chmod, Chown/Lchown, Chtimes, Truncate, Chdir/Getwd, OpenRoot, Mkdir/MkdirAll.
	must(os.Chmod("file", os.ModeSetuid|os.ModeSetgid|0o755))
	recErr("os.Lchown(s_file,self)", os.Lchown("s_file", os.Getuid(), os.Getgid()))
	fiAfterLchown, _ := os.Stat("file")
	recVal("s_file-target-kept-suid-on-lchown", fmt.Sprintf("mode=%04o", fiAfterLchown.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid)), nil)
	recErr("os.Chown(s_file,self)", os.Chown("s_file", os.Getuid(), os.Getgid()))
	fiAfterChown, _ := os.Stat("file")
	recVal("s_file-target-dropped-suid-on-chown", fmt.Sprintf("mode=%04o", fiAfterChown.Mode()&(os.ModePerm|os.ModeSetuid|os.ModeSetgid)), nil)

	recErr("os.Lchown(s_dang,-1,-1)", os.Lchown("s_dang", -1, -1))
	recErr("os.Chown(s_dang,-1,-1)", os.Chown("s_dang", -1, -1))
	recErr("os.Lchown(s_file/,self)", os.Lchown("s_file/", os.Getuid(), os.Getgid()))
	recErr("os.Lchown(s_dir/,self)", os.Lchown("s_dir/", os.Getuid(), os.Getgid()))
	if os.Getuid() != 0 {
		recErr("os.Lchown(s_dang,foreign)", os.Lchown("s_dang", 65534, 65534))
	}
	recErr("os.Chmod(s_file,0600)", os.Chmod("s_file", 0o600))
	lfiSym, _ := os.Lstat("s_file")
	recVal("s_file-mode-still-0777", fmt.Sprintf("perm=%04o", lfiSym.Mode().Perm()), nil)
	recErr("os.Chmod(s_dang,0600)", os.Chmod("s_dang", 0o600))
	must(os.Chmod("file", 0o644))

	fixed := time.Unix(1_710_000_000, 0)
	recErr("os.Chtimes(s_file)", os.Chtimes("s_file", fixed, fixed))
	recErr("os.Chtimes(s_dang)", os.Chtimes("s_dang", fixed, fixed))
	recErr("os.Truncate(s_file,2)", os.Truncate("s_file", 2))
	bTrunc, err := os.ReadFile("file")
	recVal("file-after-sym-truncate", string(bTrunc), err)
	recErr("os.Truncate(s_dang,0)", os.Truncate("s_dang", 0))
	must(os.WriteFile("file", []byte("hello"), 0o644))

	recErr("os.Chdir(s_file)", os.Chdir("s_file"))
	recErr("os.Chdir(s_dir)", os.Chdir("s_dir"))
	wd, err := os.Getwd()
	recVal("Getwd-after-Chdir(s_dir)", filepath.Base(wd), err)
	must(os.Chdir(baseDir))

	or1, err := os.OpenRoot("s_file")
	if or1 != nil {
		_ = or1.Close()
	}
	recErr("os.OpenRoot(s_file)", err)
	or2, err := os.OpenRoot("s_dir")
	if or2 != nil {
		_ = or2.Close()
	}
	recErr("os.OpenRoot(s_dir)", err)

	recErr("os.Mkdir(s_dir)", os.Mkdir("s_dir", 0o755))
	recErr("os.Mkdir(s_dir/)", os.Mkdir("s_dir/", 0o755))
	recErr("os.Mkdir(s_dang)", os.Mkdir("s_dang", 0o755))
	recErr("os.Mkdir(s_dang/)", os.Mkdir("s_dang/", 0o755))
	recErr("os.Mkdir(s_dir/mkchild)", os.Mkdir("s_dir/mkchild", 0o755))
	_ = os.Remove("dir/mkchild")
	recErr("os.MkdirAll(s_dir)", os.MkdirAll("s_dir", 0o755))
	recErr("os.MkdirAll(s_file)", os.MkdirAll("s_file", 0o755))
	recErr("os.MkdirAll(s_dang)", os.MkdirAll("s_dang", 0o755))
	recErr("os.MkdirAll(s_loop_a)", os.MkdirAll("s_loop_a", 0o755))

	// 5. Unrooted Link, Rename / syscall.Rename, Remove, RemoveAll, and 40/41 ELOOP boundary.
	recErr("os.Link(s_file,s_hard)", os.Link("s_file", "s_hard"))
	hfi1, _ := os.Lstat("s_file")
	hfi2, _ := os.Lstat("s_hard")
	recVal("os.Link-symlink-samefile", fmt.Sprintf("same=%v nlink=%d", os.SameFile(hfi1, hfi2), hfi1.Sys().(*syscall.Stat_t).Nlink), nil)
	must(os.Remove("s_hard"))
	recErr("os.Link(s_file/,lnk_bad)", os.Link("s_file/", "lnk_bad"))
	recErr("os.Link(s_dir/,lnk_bad)", os.Link("s_dir/", "lnk_bad"))
	recErr("os.Link(file,s_dang/)", os.Link("file", "s_dang/"))
	recErr("os.Link(a\\x00,b)", os.Link("a\x00", "b"))

	must(os.Mkdir("dsrc", 0o755))
	recErr("os.Rename(dsrc,s_empty/)", os.Rename("dsrc", "s_empty/"))
	recErr("rawRename(dsrc,s_empty/)", rawRename("dsrc", "s_empty/"))
	recErr("rawRename(a\\x00,b)", rawRename("a\x00", "b"))
	recErr("os.Rename(s_dir/,dst)", os.Rename("s_dir/", "dst"))
	_ = os.Remove("dsrc")

	must(os.Symlink("dir", "s_rm_dir"))
	recErr("os.Remove(s_dot/)", os.Remove("s_dot/"))
	recErr("os.Remove(s_edot/)", os.Remove("s_edot/"))
	recErr("os.Remove(s_rm_dir/)", os.Remove("s_rm_dir/"))
	recErr("os.RemoveAll(s_rm_dir/)", os.RemoveAll("s_rm_dir/"))
	_, err = os.Lstat("s_rm_dir")
	recErr("s_rm_dir-unlinked", err)
	_, err = os.Stat("dir/inner")
	recErr("dir/inner-survived-removeall-symlink", err)

	// RemoveAll NUL-byte and permission precedence (comparing inner errno; Op differs per fs-removeall-op-name).
	must(os.Mkdir("rm_d400", 0o400))
	must(os.Mkdir("rm_d100", 0o100))
	defer func() {
		_ = os.Chmod(baseDir+"/rm_d400", 0o700)
		_ = os.Chmod(baseDir+"/rm_d100", 0o700)
	}()
	for _, p := range []string{"bad\x00", "bad\x00/x", "rodir/bad\x00", "rm_d400/bad\x00", "rm_d100/bad\x00", "rodir/missing/"} {
		if os.Getuid() == 0 && strings.HasPrefix(p, "rm_d100") {
			continue
		}
		rmView := projectSymErr(baseDir, os.RemoveAll(p))
		rmView.op, rmView.relPath = "", ""
		rows = append(rows, symRow{tag: "os.RemoveAll(" + p + ")", err: rmView})
	}

	for i := 1; i <= 41; i++ {
		target := "file"
		if i > 1 {
			target = fmt.Sprintf("uhop_%02d", i-1)
		}
		must(os.Symlink(target, fmt.Sprintf("uhop_%02d", i)))
	}
	_, err = os.Stat("uhop_40")
	recErr("unrooted-40-hops", err)
	_, err = os.Stat("uhop_41")
	recErr("unrooted-41-hops", err)
	for i := 1; i <= 41; i++ {
		must(os.Remove(fmt.Sprintf("uhop_%02d", i)))
	}

	// 6. Confined (*os.Root) symlink creation, escape ladders, 8/9 ELOOP, and asymmetric ops.
	r, err := os.OpenRoot(".")
	must(err)
	defer r.Close()

	// Root.Symlink precedence: doInRoot walks newname BEFORE validating oldname.
	recErr("r.Symlink(empty,escape)", r.Symlink("", "../esc"))
	recErr("r.Symlink(4096,escape)", r.Symlink(long4096, "../esc"))
	recErr("r.Symlink(nul_old,escape)", r.Symlink("a\x00", "../esc"))
	recErr("r.Symlink(4096,missing_parent)", r.Symlink(long4096, "no_dir/s"))
	recErr("r.Symlink(nul_old,missing_parent)", r.Symlink("a\x00", "no_dir/s"))
	recErr("r.Symlink(4096,missing_slash)", r.Symlink(long4096, "no_final/"))
	recErr("r.Symlink(4096,s_dang_slash)", r.Symlink(long4096, "s_dang/"))
	recErr("r.Symlink(empty,file)", r.Symlink("", "file"))
	recErr("r.Symlink(4096,file)", r.Symlink(long4096, "file"))
	recErr("r.Symlink(nul_old,file)", r.Symlink("a\x00", "file"))
	recErr("r.Symlink(ok,empty)", r.Symlink("file", ""))
	recErr("r.Symlink(ok,nul_new)", r.Symlink("file", "bad\x00"))
	recErr("r.Symlink(ok,dot)", r.Symlink("file", "."))
	recErr("r.Symlink(empty,dot)", r.Symlink("", "."))
	recErr("r.Symlink(ok,s_dir_slash)", r.Symlink("file", "s_dir/"))
	if os.Getuid() != 0 {
		recErr("r.Symlink(ok,rodir)", r.Symlink("file", "rodir/s"))
	}

	// Escape symlinks inside r: creation succeeds verbatim; traversal fails errPathEscapes.
	recErr("r.Symlink(abs)", r.Symlink("/abs/outside/secret", "rs_abs"))
	recErr("r.Symlink(rel_up)", r.Symlink("../"+filepath.Base(outsideDir)+"/secret", "rs_up"))
	recErr("r.Symlink(chain1)", r.Symlink("dir/rs_chain2", "rs_chain1"))
	recErr("r.Symlink(chain2)", r.Symlink("../../"+filepath.Base(outsideDir)+"/secret", "dir/rs_chain2"))
	recErr("r.Symlink(in_bounds_up)", r.Symlink("../file", "dir/rs_ok"))
	recErr("r.Symlink(s_to_missing_dir)", r.Symlink("mk_target/nested", "rs_mkdir_chain"))

	// Unslashed no-follow ops on escaping symlink inside r succeed without escaping.
	_, err = r.Readlink("no_such_entry")
	recErr("r.Readlink(no_such_entry)", err)
	vAbs, err := r.Readlink("rs_abs")
	recVal("r.Readlink(rs_abs)", fmt.Sprintf("is_abs=%v", strings.HasSuffix(vAbs, "/secret")), err)
	rfiAbs, err := r.Lstat("rs_abs")
	recFI("r.Lstat(rs_abs)", rfiAbs, err)
	recErr("r.Lchown(rs_abs,-1,-1)", r.Lchown("rs_abs", -1, -1))
	recErr("r.Link(rs_abs,rs_abs_lnk)", r.Link("rs_abs", "rs_abs_lnk"))
	recErr("r.Rename(rs_abs_lnk,rs_abs_ren)", r.Rename("rs_abs_lnk", "rs_abs_ren"))
	recErr("r.Remove(rs_abs_ren)", r.Remove("rs_abs_ren"))

	// Traversal or slashed no-follow ops on escaping symlinks all refuse with errPathEscapes.
	for _, p := range []string{"rs_abs", "rs_up", "rs_chain1"} {
		_, serr := r.Stat(p)
		recErr("r.Stat("+p+")", serr)
		_, oerr := r.Open(p)
		recErr("r.Open("+p+")", oerr)
		recErr("r.Chmod("+p+")", r.Chmod(p, 0o600))
		recErr("r.Chown("+p+")", r.Chown(p, -1, -1))
		recErr("r.Chtimes("+p+")", r.Chtimes(p, fixed, fixed))
		subR, srErr := r.OpenRoot(p)
		if subR != nil {
			_ = subR.Close()
		}
		recErr("r.OpenRoot("+p+")", srErr)
	}
	_, err = r.Readlink("rs_abs/")
	recErr("r.Readlink(rs_abs/)", err)
	_, err = r.Lstat("rs_abs/")
	recErr("r.Lstat(rs_abs/)", err)
	recErr("r.Symlink(x,rs_abs/)", r.Symlink("file", "rs_abs/"))
	recErr("r.Remove(rs_abs/)", r.Remove("rs_abs/"))
	recErr("r.Rename(rs_abs/,x)", r.Rename("rs_abs/", "x"))
	recErr("r.Link(rs_abs/,x)", r.Link("rs_abs/", "x"))

	// In-bounds relative "../file", intermediate s_dot -> ".", and >16-component suffix crossover inside r.
	bOk, err := r.ReadFile("dir/rs_ok")
	recVal("r.ReadFile(dir/rs_ok)", string(bOk), err)
	bDotFile, err := r.ReadFile("s_dot/file")
	recVal("r.ReadFile(s_dot/file)", string(bDotFile), err)
	bDeepRooted, err := r.ReadFile("s_dir/" + deep18)
	recVal("r.ReadFile(s_dir/deep_crossover)", string(bDeepRooted), err)

	// Root.OpenFile asymmetries: O_NOFOLLOW still follows unless O_CREATE|O_EXCL!
	for _, tc := range []struct {
		tag  string
		path string
		flag int
	}{
		{"r.OpenFile(s_file,O_NOFOLLOW)", "s_file", os.O_RDONLY | syscall.O_NOFOLLOW},
		{"r.OpenFile(s_dir,O_NOFOLLOW|O_DIRECTORY)", "s_dir", os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_DIRECTORY},
		{"r.OpenFile(s_dang,O_NOFOLLOW|O_DIRECTORY)", "s_dang", os.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_DIRECTORY},
		{"r.OpenFile(s_dang,O_CREATE|O_NOFOLLOW)", "s_dang", os.O_RDWR | os.O_CREATE | syscall.O_NOFOLLOW},
		{"r.OpenFile(rs_abs,O_CREATE|O_EXCL)", "rs_abs", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"r.OpenFile(rs_abs/,O_CREATE|O_EXCL)", "rs_abs/", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"r.OpenFile(s_dir/,O_CREATE)", "s_dir/", os.O_RDWR | os.O_CREATE},
		{"r.OpenFile(s_dir/,O_CREATE|O_EXCL)", "s_dir/", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"r.OpenFile(s_new_slash,O_CREATE)", "s_new_slash", os.O_RDWR | os.O_CREATE},
	} {
		f, oerr := r.OpenFile(tc.path, tc.flag, 0o644)
		if f != nil {
			_ = f.Close()
		}
		recErr(tc.tag, oerr)
	}
	// Restore s_dang to dangling after O_CREATE|O_NOFOLLOW created "no_such".
	_ = r.Remove("no_such")
	fExclDang, err := r.OpenFile("s_dang", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if fExclDang != nil {
		_ = fExclDang.Close()
	}
	recErr("r.OpenFile(s_dang,O_CREATE|O_EXCL)", err)
	fExclDangSlash, err := r.OpenFile("s_dang/", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if fExclDangSlash != nil {
		_ = fExclDangSlash.Close()
	}
	recErr("r.OpenFile(s_dang/,O_CREATE|O_EXCL)", err)

	// Root.Mkdir and Root.MkdirAll (intermediate symlink creation + terminal statat classification + NUL).
	recErr("r.Mkdir(s_dir/)", r.Mkdir("s_dir/", 0o755))
	recErr("r.Mkdir(s_dang/)", r.Mkdir("s_dang/", 0o755))
	recErr("r.Mkdir(rs_abs/)", r.Mkdir("rs_abs/", 0o755))
	recErr("r.MkdirAll(rs_mkdir_chain/leaf)", r.MkdirAll("rs_mkdir_chain/leaf", 0o755))
	_, err = r.Stat("mk_target/nested/leaf")
	recErr("r.MkdirAll-created-through-intermediate-symlink", err)
	recErr("r.MkdirAll(s_dir)", r.MkdirAll("s_dir", 0o755))
	recErr("r.MkdirAll(s_dir/)", r.MkdirAll("s_dir/", 0o755))
	recErr("r.MkdirAll(s_file)", r.MkdirAll("s_file", 0o755))
	recErr("r.MkdirAll(s_file/)", r.MkdirAll("s_file/", 0o755))
	recErr("r.MkdirAll(s_dang)", r.MkdirAll("s_dang", 0o755))
	recErr("r.MkdirAll(s_dang/)", r.MkdirAll("s_dang/", 0o755))
	recErr("r.MkdirAll(s_loop_a)", r.MkdirAll("s_loop_a", 0o755))
	recErr("r.MkdirAll(s_loop_a/)", r.MkdirAll("s_loop_a/", 0o755))
	recErr("r.MkdirAll(dir/../rs_abs)", r.MkdirAll("dir/../rs_abs", 0o755))
	recErr("r.MkdirAll(a\\x00/b)", r.MkdirAll("a\x00/b", 0o755))
	recErr("r.MkdirAll(dir/b\\x00)", r.MkdirAll("dir/b\x00", 0o755))

	// Root.Remove, Root.RemoveAll, Root.Rename, Root.Link on slashed symlinks.
	recErr("r.Remove(s_dot/)", r.Remove("s_dot/"))
	recErr("r.Remove(s_edot/)", r.Remove("s_edot/"))
	recErr("r.Rename(s_dot/,x)", r.Rename("s_dot/", "x"))
	recErr("r.Rename(s_edot/,x)", r.Rename("s_edot/", "x"))
	recErr("r.Remove(s_empty/)", r.Remove("s_empty/")) // follows s_empty/ and rmdirs emptydir!
	_, err = r.Stat("emptydir")
	recErr("emptydir-removed-by-r.Remove(s_empty/)", err)
	_ = r.Mkdir("emptydir", 0o755)
	recErr("r.Rename(s_empty/,emptydir_moved)", r.Rename("s_empty/", "emptydir_moved"))
	_, err = r.Stat("emptydir_moved")
	recErr("emptydir-renamed-by-r.Rename(s_empty/)", err)
	recErr("r.Link(file,s_dang/)", r.Link("file", "s_dang/"))
	recErr("r.Link(s_dang/,../escape)", r.Link("s_dang/", "../escape"))
	recErr("r.RemoveAll(s_dang/child)", r.RemoveAll("s_dang/child"))
	recErr("r.RemoveAll(rs_abs/)", r.RemoveAll("rs_abs/"))
	for _, p := range []string{"bad\x00", "bad\x00/x", "rodir/bad\x00", "rm_d400/bad\x00", "rm_d100/bad\x00", "rodir/missing/"} {
		if os.Getuid() == 0 && strings.HasPrefix(p, "rm_d100") {
			continue
		}
		recErr("r.RemoveAll("+p+")", r.RemoveAll(p))
	}

	// Root 8-hop pass / 9-hop ELOOP boundary.
	for i := 1; i <= 9; i++ {
		target := "file"
		if i > 1 {
			target = fmt.Sprintf("rhop_%d", i-1)
		}
		must(r.Symlink(target, fmt.Sprintf("rhop_%d", i)))
	}
	_, err = r.Stat("rhop_8")
	recErr("rooted-8-hops", err)
	_, err = r.Stat("rhop_9")
	recErr("rooted-9-hops", err)

	// 7. Orthogonal OpenFile flag x target species matrix (including O_CREATE|O_DIRECTORY,
	// /proc leaves directly and via VFS symlinks, and doInRoot preflight boundaries)
	// plus RemoveAll missing/dangling/non-dir/NUL-byte differential matrix.
	must(os.Symlink("/proc/self/stat", "s_proc_stat"))
	for _, p := range []string{"s_file", "s_dir", "s_proc_stat", "/proc/self/stat"} {
		f, oerr := os.Open(p)
		if oerr == nil {
			fi, ferr := f.Stat()
			recFI("os.Open("+p+").Stat()", fi, ferr)
			_ = f.Close()
		} else {
			recErr("os.Open("+p+")", oerr)
		}
	}
	for _, p := range []string{"s_file", "s_dir"} {
		rf, oerr := r.Open(p)
		if oerr == nil {
			fi, ferr := rf.Stat()
			recFI("r.Open("+p+").Stat()", fi, ferr)
			_ = rf.Close()
		} else {
			recErr("r.Open("+p+")", oerr)
		}
	}
	{
		rSlash, serr := os.OpenRoot("/")
		must(serr)
		rf, oerr := rSlash.Open("proc/self/stat")
		if oerr == nil {
			fi, ferr := rf.Stat()
			recFI("Root(/).Open(proc/self/stat).Stat()", fi, ferr)
			_ = rf.Close()
		} else {
			recErr("Root(/).Open(proc/self/stat)", oerr)
		}
		_ = rSlash.Close()
	}
	must(os.WriteFile("f000", []byte("secret"), 0o600))
	must(os.Chmod("f000", 0o000))
	must(os.Symlink("f000", "s_f000"))
	defer func() {
		_ = os.Chmod(baseDir+"/f000", 0o600)
	}()

	openFlagMatrix := []struct {
		tag  string
		flag int
	}{
		{"RDONLY|DIR", os.O_RDONLY | syscall.O_DIRECTORY},
		{"RDWR|DIR", os.O_RDWR | syscall.O_DIRECTORY},
		{"RDONLY|CREAT", os.O_RDONLY | os.O_CREATE},
		{"RDONLY|CREAT|EXCL", os.O_RDONLY | os.O_CREATE | os.O_EXCL},
		{"RDWR|CREAT|EXCL", os.O_RDWR | os.O_CREATE | os.O_EXCL},
		{"RDONLY|CREAT|DIR", os.O_RDONLY | os.O_CREATE | syscall.O_DIRECTORY},
		{"RDWR|CREAT|DIR", os.O_RDWR | os.O_CREATE | syscall.O_DIRECTORY},
		{"RDWR|CREAT|EXCL|DIR", os.O_RDWR | os.O_CREATE | os.O_EXCL | syscall.O_DIRECTORY},
		{"RDWR|CREAT|NOF|DIR", os.O_RDWR | os.O_CREATE | syscall.O_NOFOLLOW | syscall.O_DIRECTORY},
	}
	openTargetMatrix := []string{
		"", ".", "./", "..", "dir/..", "dir/../..", "a\x00", "rm_d400/bad\x00", "rm_d100/bad\x00",
		"file", "file/", "dir", "dir/", "missing_probe", "missing_probe/", "missing_probe/sub",
		"rm_d400/x", "rm_d400/x/", "rm_d400/missing", "rm_d400/missing/", "rm_d100/x", "rm_d100/x/",
		"s_file", "s_file/", "s_dir", "s_dir/", "s_dang", "s_dang/",
		"rs_abs", "rs_abs/", "s_loop_a", "s_loop_a/", "s_proc_stat", "s_proc_stat/",
	}
	for _, fm := range openFlagMatrix {
		for _, tgt := range openTargetMatrix {
			if os.Getuid() == 0 && (strings.HasPrefix(tgt, "rm_d400") || strings.HasPrefix(tgt, "rm_d100")) {
				continue
			}
			// Skip unrooted non-DIR opens that traverse outside baseDir ("..", "dir/../..", "rs_abs"),
			// while keeping all confined Root.OpenFile and all O_CREATE|O_DIRECTORY cases.
			if fm.flag&syscall.O_DIRECTORY == 0 && (strings.HasPrefix(tgt, "rs_abs") || tgt == ".." || tgt == "dir/../..") {
				// Root.OpenFile only below.
			} else {
				f, oerr := os.OpenFile(tgt, fm.flag, 0o644)
				if f != nil {
					_ = f.Close()
				}
				_ = os.Remove("missing_probe")
				_ = os.Remove("no_such")
				recErr("os.OpenFile("+fm.tag+","+tgt+")", oerr)
			}

			rf, rerr := r.OpenFile(tgt, fm.flag, 0o644)
			if rf != nil {
				_ = rf.Close()
			}
			_ = os.Remove("missing_probe")
			_ = os.Remove("no_such")
			recErr("r.OpenFile("+fm.tag+","+tgt+")", rerr)
		}
		for _, procRel := range []string{
			"proc/self/stat", "proc/self/stat/",
			"proc/sys/kernel/random/boot_id", "proc/sys/kernel/random/boot_id/",
			"proc/self/missing_proc/", "proc/999999999/stat/", "proc/no_such_proc_dir/x/",
		} {
			f, oerr := os.OpenFile("/"+procRel, fm.flag, 0o644)
			if f != nil {
				_ = f.Close()
			}
			recErr("os.OpenFile("+fm.tag+",/"+procRel+")", oerr)

			rSlash, serr := os.OpenRoot("/")
			if serr != nil {
				panic(serr)
			}
			rf, rerr := rSlash.OpenFile(procRel, fm.flag, 0o644)
			if rf != nil {
				_ = rf.Close()
			}
			_ = rSlash.Close()
			recErr("Root(/).OpenFile("+fm.tag+","+procRel+")", rerr)
		}
	}

	rmMatrix := []string{
		"missing_rm/bad\x00", "no_a/no_b/bad\x00",
		"s_dang/child", "s_dang/bad\x00", "s_dang/sub/bad\x00",
		"file/child", "file/bad\x00", "s_file/child", "s_file/bad\x00",
		"f000/child", "f000/bad\x00", "s_f000/child", "s_f000/bad\x00",
		"s_loop_a/child", "s_loop_a/bad\x00",
	}
	for _, p := range rmMatrix {
		if os.Getuid() == 0 && (strings.HasPrefix(p, "f000") || strings.HasPrefix(p, "s_f000")) {
			continue
		}
		rmView := projectSymErr(baseDir, os.RemoveAll(p))
		rmView.op, rmView.relPath = "", ""
		rows = append(rows, symRow{tag: "os.RemoveAll(" + p + ")", err: rmView})
		recErr("r.RemoveAll("+p+")", r.RemoveAll(p))
	}

	return rows
}

func TestDSTSymlinkDifferentialMatrix(t *testing.T) {
	hostRawRename := func(oldname, newname string) error {
		if err := syscall.Rename(oldname, newname); err != nil {
			return &os.LinkError{Op: "rename", Old: oldname, New: newname, Err: err}
		}
		return nil
	}
	hostTmp := t.TempDir()
	hostRows := runSymlinkScenario(hostTmp+"/work", hostTmp+"/outside", hostRawRename)

	var simRows []symRow
	simulation.Run(1, func() {
		simRows = runSymlinkScenario("/work", "/outside", os.DSTRawRename)
	})

	if len(hostRows) != len(simRows) {
		t.Fatalf("row count mismatch: host=%d sim=%d", len(hostRows), len(simRows))
	}
	for i := range hostRows {
		h, s := hostRows[i], simRows[i]
		if h != s {
			t.Errorf("row %d (%s) mismatch:\n  host: %+v\n   sim: %+v", i, h.tag, h, s)
		}
	}
}

func TestDSTSymlinkProcHostFSAndFaults(t *testing.T) {
	// Outside-bubble fallthrough on os.Symlink and os.Readlink.
	hostDir := t.TempDir()
	hostSym := filepath.Join(hostDir, "host_sym")
	if err := os.Symlink("host_target", hostSym); err != nil {
		t.Fatalf("host os.Symlink outside bubble: %v", err)
	}
	if got, err := os.Readlink(hostSym); err != nil || got != "host_target" {
		t.Fatalf("host os.Readlink outside bubble = %q, %v; want host_target, nil", got, err)
	}

	var leakedHFS fs.FS
	simulation.Run(7, func() {
		simulation.Host("h1", func() {
			if err := os.WriteFile("/real", []byte("payload-bytes"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll("/dir/sub", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/dir/sub/item", []byte("sub-item"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real", "/s_real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("dir", "/s_dir"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("missing", "/s_dang"); err != nil {
				t.Fatal(err)
			}
			for i := 1; i <= 41; i++ {
				target := "real"
				if i > 1 {
					target = fmt.Sprintf("hfs_hop_%02d", i-1)
				}
				if err := os.Symlink(target, fmt.Sprintf("/hfs_hop_%02d", i)); err != nil {
					t.Fatal(err)
				}
			}

			// VFS symlinks pointing into /proc leaves and intermediate /proc dir.
			if err := os.Symlink("/proc/self/stat", "/s_proc_stat"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/proc/self/ns/pid", "/s_proc_ns"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("/proc", "/s_proc_dir"); err != nil {
				t.Fatal(err)
			}
			if got, err := os.Readlink("/s_proc_ns"); err != nil || got != "/proc/self/ns/pid" {
				t.Fatalf("Readlink(/s_proc_ns) = %q, %v", got, err)
			}
			if got, err := os.Readlink("/s_proc_dir/self/ns/pid"); err != nil || !strings.HasPrefix(got, "pid:[") {
				t.Fatalf("Readlink(/s_proc_dir/self/ns/pid) = %q, %v", got, err)
			}
			if _, err := os.Readlink("/s_proc_ns/"); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Readlink(/s_proc_ns/) = %v, want ENOTDIR", err)
			}
			if b, err := os.ReadFile("/s_proc_stat"); err != nil || len(b) == 0 {
				t.Fatalf("ReadFile(/s_proc_stat) = %dB, %v", len(b), err)
			}
			if fi, err := os.Lstat("/s_proc_stat"); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("Lstat(/s_proc_stat) = %v, %v; want ModeSymlink", fi, err)
			}
			if fi, err := os.Stat("/s_proc_stat"); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("Stat(/s_proc_stat) = %v, %v; want regular proc stat", fi, err)
			}

			// OpenRoot("/") with relative symlink into procfs (no leading '/'):
			// exercises Readlink, Stat, and MkdirAll's terminal-symlink procfs classification.
			rootAtSlash, err := os.OpenRoot("/")
			if err != nil {
				t.Fatal(err)
			}
			if err := rootAtSlash.Symlink("proc/self/ns/pid", "rel_proc_ns"); err != nil {
				t.Fatal(err)
			}
			if err := rootAtSlash.Symlink("proc/self/stat", "rel_proc_stat"); err != nil {
				t.Fatal(err)
			}
			if err := rootAtSlash.Symlink("proc/999999/stat", "rel_proc_dead"); err != nil {
				t.Fatal(err)
			}
			if got, err := rootAtSlash.Readlink("proc/self/ns/pid"); err != nil || !strings.HasPrefix(got, "pid:[") {
				t.Fatalf("Root(/).Readlink(proc/self/ns/pid) = %q, %v", got, err)
			}
			if _, err := rootAtSlash.Readlink("proc/self/stat"); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Root(/).Readlink(proc/self/stat) = %v, want EINVAL", err)
			}
			if _, err := rootAtSlash.Stat("proc/bad\x00"); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Root(/).Stat(proc/bad\\x00) = %v, want EINVAL", err)
			}
			if _, err := rootAtSlash.Readlink("proc/bad\x00"); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Root(/).Readlink(proc/bad\\x00) = %v, want EINVAL", err)
			}
			if _, err := rootAtSlash.OpenFile("proc/self/stat/", os.O_RDWR|os.O_CREATE, 0o644); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Root(/).OpenFile(proc/self/stat/, O_CREATE) = %v, want ENOTDIR", err)
			}
			if err := rootAtSlash.MkdirAll("rel_proc_stat", 0o755); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Root(/).MkdirAll(rel_proc_stat) = %v, want ENOTDIR", err)
			}
			if err := rootAtSlash.MkdirAll("rel_proc_dead", 0o755); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("Root(/).MkdirAll(rel_proc_dead) = %v, want EEXIST", err)
			}
			rpf, err := rootAtSlash.Open("rel_proc_stat")
			if err != nil {
				t.Fatalf("Root(/).Open(rel_proc_stat): %v", err)
			}
			rpfi, err := rpf.Stat()
			_ = rpf.Close()
			if err != nil || rpfi.Name() != "rel_proc_stat" {
				t.Fatalf("Root(/).Open(rel_proc_stat).Stat().Name() = %v, %v; want rel_proc_stat", rpfi, err)
			}
			_ = rootAtSlash.Close()
			if err := rootAtSlash.Symlink("a", "b"); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("closed Root.Symlink = %v, want ErrClosed", err)
			}
			if _, err := rootAtSlash.Readlink("rel_proc_ns"); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("closed Root.Readlink = %v, want ErrClosed", err)
			}

			// Unlinked cwd / unlinked Root dead-parent ENOENT on Symlink and Root.Symlink.
			if err := os.Mkdir("/ephemeral", 0o755); err != nil {
				t.Fatal(err)
			}
			ephRoot, err := os.OpenRoot("/ephemeral")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir("/ephemeral"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove("/ephemeral"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target", "in_dead_cwd"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("os.Symlink in unlinked cwd = %v, want ENOENT", err)
			}
			if err := ephRoot.Symlink("target", "in_dead_root"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Root.Symlink in unlinked Root = %v, want ENOENT", err)
			}
			_ = ephRoot.Close()
			if err := os.Chdir("/"); err != nil {
				t.Fatal(err)
			}
		})

		// HostFS ReadLinkFS white-box verification on h1 and untouched h2.
		hfs := simulation.HostFS("h1")
		leakedHFS = hfs
		if got, err := fs.ReadLink(hfs, "s_real"); err != nil || got != "real" {
			t.Fatalf("HostFS ReadLink(s_real) = %q, %v; want real, nil", got, err)
		}
		if _, err := fs.ReadLink(hfs, "real"); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("HostFS ReadLink(real) = %v, want EINVAL", err)
		}
		if _, err := fs.ReadLink(hfs, "no_such"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("HostFS ReadLink(no_such) = %v, want ENOENT", err)
		}
		lfi, err := fs.Lstat(hfs, "s_real")
		if err != nil || lfi.Name() != "s_real" || lfi.Mode()&fs.ModeSymlink == 0 || lfi.Size() != 4 {
			t.Fatalf("HostFS Lstat(s_real) = (%v, %v), want ModeSymlink size 4 name s_real", lfi, err)
		}
		sfi, err := fs.Stat(hfs, "s_real")
		if err != nil || sfi.Name() != "s_real" || !sfi.Mode().IsRegular() || sfi.Size() != 13 {
			t.Fatalf("HostFS Stat(s_real) = (%v, %v), want regular size 13 name s_real", sfi, err)
		}
		if _, err := fs.Stat(hfs, "s_dang"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("HostFS Stat(s_dang) = %v, want ENOENT", err)
		}
		if _, err := hfs.Open("s_dang"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("HostFS Open(s_dang) = %v, want ENOENT", err)
		}
		if b, err := fs.ReadFile(hfs, "dev/null"); err != nil || len(b) != 0 {
			t.Fatalf("HostFS ReadFile(dev/null) = %q, %v; want empty, nil", b, err)
		}
		if b, err := fs.ReadFile(hfs, "s_real"); err != nil || string(b) != "payload-bytes" {
			t.Fatalf("HostFS ReadFile(s_real) = %q, %v", b, err)
		}
		if b, err := fs.ReadFile(hfs, "s_dir/sub/item"); err != nil || string(b) != "sub-item" {
			t.Fatalf("HostFS ReadFile(s_dir/sub/item) = %q, %v", b, err)
		}
		if ents, err := fs.ReadDir(hfs, "s_dir"); err != nil || len(ents) != 1 || ents[0].Name() != "sub" {
			t.Fatalf("HostFS ReadDir(s_dir) = %v, %v", ents, err)
		}
		hfDir, err := hfs.Open("s_dir")
		if err != nil {
			t.Fatalf("HostFS Open(s_dir): %v", err)
		}
		if dents, err := hfDir.(fs.ReadDirFile).ReadDir(-1); err != nil || len(dents) != 1 || dents[0].Name() != "sub" {
			t.Fatalf("HostFS Open(s_dir).ReadDir = %v, %v", dents, err)
		}
		_ = hfDir.Close()
		if _, err := fs.ReadDir(hfs, "s_real"); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("HostFS ReadDir(s_real) = %v, want ENOTDIR", err)
		}
		if _, err := fs.ReadDir(hfs, "s_dang"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("HostFS ReadDir(s_dang) = %v, want ENOENT", err)
		}
		if _, err := fs.ReadLink(hfs, "/abs"); !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("HostFS ReadLink(/abs) = %v, want fs.ErrInvalid", err)
		}
		if _, err := hfs.Open("s_dang"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("HostFS Open(s_dang) = %v, want ENOENT", err)
		}
		if _, err := fs.Stat(hfs, "hfs_hop_40"); err != nil {
			t.Fatalf("HostFS Stat(hfs_hop_40): %v", err)
		}
		if _, err := fs.Stat(hfs, "hfs_hop_41"); !errors.Is(err, syscall.ELOOP) {
			t.Fatalf("HostFS Stat(hfs_hop_41) = %v, want ELOOP", err)
		}

		// Cold untouched host h2 (declared with zero FS ops) supports Lstat/ReadLink without side effects.
		simulation.Host("h2", func() {})
		hfsCold := simulation.HostFS("h2")
		if fi, err := fs.Lstat(hfsCold, "tmp"); err != nil || !fi.IsDir() {
			t.Fatalf("cold HostFS Lstat(tmp) = %v, %v", fi, err)
		}
		if _, err := fs.ReadLink(hfsCold, "tmp"); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("cold HostFS ReadLink(tmp) = %v, want EINVAL", err)
		}

		// Fault injection: LimitDisk ENOSPC on Symlink & Root.Symlink, FailFile through symlink, SlowDisk delay.
		simulation.LimitDisk("h1", 4096) // 2 allocated regular files (/real and /dir/sub/item) already use 8192 B -> 0 free!
		simulation.Host("h1", func() {
			if err := os.Symlink("real", "/enospc_sym"); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("os.Symlink on full disk = %v, want ENOSPC", err)
			}
			r, err := os.OpenRoot("/")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := r.Symlink("real", "enospc_root_sym"); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("Root.Symlink on full disk = %v, want ENOSPC", err)
			}
		})
		simulation.UnlimitDisk("h1")

		// FailFile resolved through a symlink faults the target regular file;
		// FailFile on a dangling symlink is a state-neutral no-op.
		simulation.FailFile("h1", "s_dang")
		simulation.FailFile("h1", "s_real")
		simulation.Host("h1", func() {
			if _, err := os.ReadFile("/real"); !errors.Is(err, syscall.EIO) {
				t.Fatalf("ReadFile(/real) after FailFile(s_real) = %v, want EIO", err)
			}
		})
		simulation.HealFile("h1", "s_real")

		simulation.SlowDisk("h1", 5*time.Millisecond)
		simulation.Host("h1", func() {
			t0 := time.Now()
			if got, err := os.Readlink("/s_real"); err != nil || got != "real" {
				t.Fatalf("Readlink under SlowDisk = %q, %v", got, err)
			}
			if dt := time.Since(t0); dt < 5*time.Millisecond {
				t.Fatalf("VFS Readlink elapsed %v under 5ms SlowDisk", dt)
			}
			t1 := time.Now()
			if _, err := os.Readlink("/proc/self/ns/pid"); err != nil {
				t.Fatal(err)
			}
			if dt := time.Since(t1); dt != 0 {
				t.Fatalf("/proc Readlink slept %v under SlowDisk, want 0", dt)
			}
			t2 := time.Now()
			if got, err := os.Readlink("/s_proc_ns"); err != nil || got != "/proc/self/ns/pid" {
				t.Fatalf("Readlink(/s_proc_ns) under SlowDisk = %q, %v", got, err)
			}
			if dt := time.Since(t2); dt < 5*time.Millisecond {
				t.Fatalf("VFS symlink-to-/proc Readlink elapsed %v under 5ms SlowDisk, want >= 5ms", dt)
			}
			t3 := time.Now()
			if _, err := os.ReadFile("/s_proc_stat"); err != nil {
				t.Fatalf("ReadFile(/s_proc_stat) under SlowDisk: %v", err)
			}
			if dt := time.Since(t3); dt < 5*time.Millisecond {
				t.Fatalf("VFS symlink-to-/proc ReadFile elapsed %v under 5ms SlowDisk, want >= 5ms", dt)
			}
		})
		simulation.UnslowDisk("h1")
	})

	if _, err := fs.Lstat(leakedHFS, "s_real"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("post-run HostFS.Lstat = %v, want fs.ErrClosed", err)
	}
	if _, err := fs.ReadLink(leakedHFS, "s_real"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("post-run HostFS.ReadLink = %v, want fs.ErrClosed", err)
	}
	outsideHFS := simulation.HostFS("h1")
	if _, err := fs.ReadLink(outsideHFS, "s_real"); !errors.Is(err, fs.ErrClosed) {
		t.Fatalf("outside-run HostFS.ReadLink = %v, want fs.ErrClosed", err)
	}
	simulation.Run(21, func() {
		simulation.Host("h1", func() {
			if err := os.Mkdir("/mdir", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("mdir", "/s_mdir"); err != nil {
				t.Fatal(err)
			}
			df, err := os.Open("/s_mdir")
			if err != nil {
				t.Fatal(err)
			}
			defer df.Close()
			if _, err := syscall.Mmap(int(df.Fd()), 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED); !errors.Is(err, syscall.ENODEV) {
				t.Fatalf("Mmap on directory opened via symlink = %v, want ENODEV", err)
			}
			if err := os.Symlink("/dev/null", "/s_null"); err != nil {
				t.Fatal(err)
			}
			nf, err := os.Open("/s_null")
			if err != nil {
				t.Fatal(err)
			}
			defer nf.Close()
			if _, err := syscall.Mmap(int(nf.Fd()), 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED); !errors.Is(err, syscall.ENODEV) {
				t.Fatalf("Mmap on /dev/null opened via symlink = %v, want ENODEV", err)
			}
		})
	})
}

func TestDSTSymlinkDurabilityAndExplore(t *testing.T) {
	// 1. Zero-memfd invariant and untorn CrashHost durability (including hard-linked symlinks).
	simulation.Run(19, func() {
		var durableIno uint64
		simulation.Host("h", func() {
			if got := os.DSTBackedNodeCount(); got != 0 {
				t.Fatalf("initial DSTBackedNodeCount = %d, want 0", got)
			}
			for i := range 32 {
				if err := os.Symlink(fmt.Sprintf("/target-%d", i), fmt.Sprintf("/tmp/ephem-%d", i)); err != nil {
					t.Fatal(err)
				}
			}
			if got := os.DSTBackedNodeCount(); got != 0 {
				t.Fatalf("DSTBackedNodeCount after 32 symlinks = %d, want 0 (S_IFLNK must not allocate memfds)", got)
			}

			if err := os.Mkdir("/app", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("v1/config", "/app/current"); err != nil {
				t.Fatal(err)
			}
			if err := os.Link("/app/current", "/app/current_backup"); err != nil {
				t.Fatal(err)
			}
			lfi, err := os.Lstat("/app/current")
			if err != nil {
				t.Fatal(err)
			}
			durableIno = lfi.Sys().(*syscall.Stat_t).Ino

			// Sync "/" and "/app" so /app/current and /app/current_backup (nlink=2) are durable.
			rootDir, err := os.Open("/")
			if err != nil {
				t.Fatal(err)
			}
			if err := rootDir.Sync(); err != nil {
				t.Fatal(err)
			}
			_ = rootDir.Close()
			appDir, err := os.Open("/app")
			if err != nil {
				t.Fatal(err)
			}
			if err := appDir.Sync(); err != nil {
				t.Fatal(err)
			}
			_ = appDir.Close()

			// Unsynced mutations after parent Sync:
			// - extra hard link (/app/unsynced_link)
			// - removal of /app/current_backup
			// - replacement of /app/current via atomic Rename
			if err := os.Link("/app/current", "/app/unsynced_link"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove("/app/current_backup"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("v2/config", "/app/current.new"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename("/app/current.new", "/app/current"); err != nil {
				t.Fatal(err)
			}
		})

		simulation.CrashHost("h")
		simulation.Host("h", func() {
			got, err := os.Readlink("/app/current")
			if err != nil || got != "v1/config" {
				t.Fatalf("post-CrashHost Readlink(/app/current) = %q, %v; want v1/config", got, err)
			}
			gotBak, err := os.Readlink("/app/current_backup")
			if err != nil || gotBak != "v1/config" {
				t.Fatalf("post-CrashHost Readlink(/app/current_backup) = %q, %v; want v1/config", gotBak, err)
			}
			if _, err := os.Lstat("/app/unsynced_link"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("unsynced hard link survived CrashHost: %v", err)
			}
			if _, err := os.Lstat("/app/current.new"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("unsynced current.new survived CrashHost: %v", err)
			}
			fi1, err := os.Lstat("/app/current")
			if err != nil {
				t.Fatal(err)
			}
			fi2, err := os.Lstat("/app/current_backup")
			if err != nil {
				t.Fatal(err)
			}
			st := fi1.Sys().(*syscall.Stat_t)
			if !os.SameFile(fi1, fi2) || st.Ino != durableIno || st.Nlink != 2 || st.Mode != (syscall.S_IFLNK|0o777) {
				t.Fatalf("post-CrashHost hard-linked symlink stat = (same=%v, ino=%d want %d, nlink=%d, mode=%#o)",
					os.SameFile(fi1, fi2), st.Ino, durableIno, st.Nlink, st.Mode)
			}

			// Durably replace /app/current and remove /app/current_backup via a second
			// parent directory Sync, replacing the prior durable symlink entries.
			if err := os.Symlink("v2/config", "/app/current.v2"); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename("/app/current.v2", "/app/current"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove("/app/current_backup"); err != nil {
				t.Fatal(err)
			}
			appDir, err := os.Open("/app")
			if err != nil {
				t.Fatal(err)
			}
			if err := appDir.Sync(); err != nil {
				t.Fatal(err)
			}
			_ = appDir.Close()
		})

		simulation.CrashHost("h")
		simulation.Host("h", func() {
			got, err := os.Readlink("/app/current")
			if err != nil || got != "v2/config" {
				t.Fatalf("post-second-CrashHost Readlink(/app/current) = %q, %v; want v2/config", got, err)
			}
			if _, err := os.Lstat("/app/current_backup"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("durably unlinked symlink survived CrashHost: %v", err)
			}
			fi, err := os.Lstat("/app/current")
			if err != nil {
				t.Fatal(err)
			}
			st := fi.Sys().(*syscall.Stat_t)
			if st.Ino == durableIno || st.Nlink != 1 || st.Mode != (syscall.S_IFLNK|0o777) {
				t.Fatalf("post-second-CrashHost replaced symlink stat = (ino=%d old=%d, nlink=%d, mode=%#o)",
					st.Ino, durableIno, st.Nlink, st.Mode)
			}
			if got := os.DSTBackedNodeCount(); got != 0 {
				t.Fatalf("post-second-CrashHost DSTBackedNodeCount = %d, want 0", got)
			}
		})
	})

	// 2. Options.CrashTear across seeds: atomic symlink swap tears cleanly between v1 and v2,
	// never corrupts target bytes, and a second crash with no intervening writes is a no-op.
	sawV1, sawV2 := false, false
	for seed := uint64(1); seed <= 24; seed++ {
		simulation.RunWith(seed, simulation.Options{CrashTear: true}, func() {
			simulation.Host("h", func() {
				if err := os.WriteFile("/tmp/v1", []byte("version-one"), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile("/tmp/v2", []byte("version-two"), 0o644); err != nil {
					t.Fatal(err)
				}
				for _, p := range []string{"/tmp/v1", "/tmp/v2"} {
					f, err := os.Open(p)
					if err != nil {
						t.Fatal(err)
					}
					if err := f.Sync(); err != nil {
						t.Fatal(err)
					}
					_ = f.Close()
				}
				if err := os.Symlink("v1", "/tmp/active"); err != nil {
					t.Fatal(err)
				}
				d, err := os.Open("/tmp")
				if err != nil {
					t.Fatal(err)
				}
				if err := d.Sync(); err != nil {
					t.Fatal(err)
				}
				_ = d.Close()

				// Unsynced atomic symlink replacement in /tmp.
				if err := os.Symlink("v2", "/tmp/active.tmp"); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename("/tmp/active.tmp", "/tmp/active"); err != nil {
					t.Fatal(err)
				}
			})

			simulation.CrashHost("h")
			var target1 string
			var payload1 []byte
			simulation.Host("h", func() {
				var err error
				target1, err = os.Readlink("/tmp/active")
				if err != nil {
					t.Fatalf("seed %d: post-CrashTear Readlink(/tmp/active): %v", seed, err)
				}
				switch target1 {
				case "v1":
					sawV1 = true
				case "v2":
					sawV2 = true
				default:
					t.Fatalf("seed %d: unexpected torn symlink target %q", seed, target1)
				}
				payload1, err = os.ReadFile("/tmp/active")
				if err != nil {
					t.Fatalf("seed %d: post-CrashTear ReadFile(/tmp/active): %v", seed, err)
				}
			})

			// Second CrashHost with zero writes must preserve the exact post-boot state.
			simulation.CrashHost("h")
			simulation.Host("h", func() {
				target2, err := os.Readlink("/tmp/active")
				if err != nil || target2 != target1 {
					t.Fatalf("seed %d: second CrashHost shifted symlink target %q -> %q (%v)", seed, target1, target2, err)
				}
				payload2, err := os.ReadFile("/tmp/active")
				if err != nil || !bytes.Equal(payload2, payload1) {
					t.Fatalf("seed %d: second CrashHost shifted payload %q -> %q (%v)", seed, payload1, payload2, err)
				}
			})
		})
	}
	if !sawV1 || !sawV2 {
		t.Fatalf("CrashTear over atomic symlink swap did not explore both outcomes: sawV1=%v sawV2=%v", sawV1, sawV2)
	}

	// 3. ExploreTest(DPOR): concurrent atomic symlink swap vs ReadFile, and concurrent Symlink creation race.
	t.Run("DPORAtomicSymlinkSwapVsReadFile", func(t *testing.T) {
		var sawOld, sawNew atomic.Bool
		simulation.ExploreTest(t, 1, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.WriteFile("/v1", []byte("one"), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile("/v2", []byte("two"), 0o644); err != nil {
				return err
			}
			if err := os.Symlink("/v1", "/live"); err != nil {
				return err
			}
			if err := os.Symlink("/v2", "/live.next"); err != nil {
				return err
			}

			var swapErr, readErr error
			var data []byte
			go func() {
				swapErr = os.Rename("/live.next", "/live")
			}()
			go func() {
				data, readErr = os.ReadFile("/live")
			}()
			synctest.Wait()

			if swapErr != nil {
				return swapErr
			}
			if readErr != nil {
				return readErr
			}
			switch string(data) {
			case "one":
				sawOld.Store(true)
			case "two":
				sawNew.Store(true)
			default:
				return fmt.Errorf("ReadFile(/live) = %q, want one or two", data)
			}
			return nil
		})
		if !sawOld.Load() || !sawNew.Load() {
			t.Fatalf("DPOR did not explore both atomic symlink swap orders: sawOld=%v sawNew=%v", sawOld.Load(), sawNew.Load())
		}
	})

	t.Run("DPORConcurrentSymlinkCreateRace", func(t *testing.T) {
		var saw1Wins, saw2Wins atomic.Bool
		simulation.ExploreTest(t, 2, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var err1, err2 error
			go func() {
				err1 = os.Symlink("target-1", "/race_sym")
			}()
			go func() {
				err2 = os.Symlink("target-2", "/race_sym")
			}()
			synctest.Wait()

			got, rerr := os.Readlink("/race_sym")
			if rerr != nil {
				return rerr
			}
			switch {
			case err1 == nil && errors.Is(err2, syscall.EEXIST) && got == "target-1":
				saw1Wins.Store(true)
			case err2 == nil && errors.Is(err1, syscall.EEXIST) && got == "target-2":
				saw2Wins.Store(true)
			default:
				return fmt.Errorf("unexpected concurrent Symlink outcome: err1=%v err2=%v target=%q", err1, err2, got)
			}
			return nil
		})
		if !saw1Wins.Load() || !saw2Wins.Load() {
			t.Fatalf("DPOR did not explore both Symlink creation winners: saw1Wins=%v saw2Wins=%v", saw1Wins.Load(), saw2Wins.Load())
		}
	})
}
