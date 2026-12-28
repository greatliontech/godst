// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"archive/tar"
	"errors"
	"io/fs"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/simulation"
	"testing/synctest"
	"time"
)

func TestDSTStatSysCrossSurfaceConsistency(t *testing.T) {
	hostTmp := t.TempDir()
	hostFilePath := hostTmp + "/inherited.txt"
	if err := os.WriteFile(hostFilePath, []byte("host-bytes"), 0o640); err != nil {
		t.Fatal(err)
	}
	hostSrc, err := os.OpenFile(hostFilePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hostSrc.Close()

	simulation.Run(1, func() {
		const simUID, simGID = 7777, 7777

		// Mkfs baseline nodes must carry uid=7777, gid=7777 and non-nil *syscall.Stat_t.
		for _, mkfsPath := range []string{"/", "/tmp", "/dev", "/dev/null"} {
			fi, err := os.Stat(mkfsPath)
			if err != nil {
				t.Fatalf("Stat(%q): %v", mkfsPath, err)
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || st == nil {
				t.Fatalf("Stat(%q).Sys() = %T, want non-nil *syscall.Stat_t", mkfsPath, fi.Sys())
			}
			if st.Uid != simUID || st.Gid != simGID {
				t.Fatalf("Stat(%q) uid:gid = %d:%d, want %d:%d", mkfsPath, st.Uid, st.Gid, simUID, simGID)
			}
			if st.Dev != 1 || st.Ino == 0 || st.Blksize != 4096 {
				t.Fatalf("Stat(%q) Dev=%d Ino=%d Blksize=%d", mkfsPath, st.Dev, st.Ino, st.Blksize)
			}
			uid, gid, suid, sgid, ok := os.DSTFSNodeOwner(mkfsPath)
			if !ok || uid != simUID || gid != simGID || suid != simUID || sgid != simGID {
				t.Fatalf("DSTFSNodeOwner(%q) = (%d,%d,%d,%d,%v), want all %d", mkfsPath, uid, gid, suid, sgid, ok, simUID)
			}
		}

		// Regular file, directory, hard link, os.Root, ReadDir, and fresh-pointer non-aliasing.
		if err := os.MkdirAll("/work/sub", 0o750); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile("/work/file.bin", os.O_CREATE|os.O_RDWR, os.ModeSetuid|0o640)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Write(make([]byte, 5000)); err != nil {
			t.Fatal(err)
		}
		if err := os.Link("/work/file.bin", "/work/file.hard"); err != nil {
			t.Fatal(err)
		}

		var fstat syscall.Stat_t
		if err := syscall.Fstat(int(f.Fd()), nil); !errors.Is(err, syscall.EFAULT) {
			t.Fatalf("syscall.Fstat(nil) = %v, want EFAULT", err)
		}
		if err := syscall.Fstat(int(f.Fd()), &fstat); err != nil {
			t.Fatalf("syscall.Fstat: %v", err)
		}
		if fstat.Uid != simUID || fstat.Gid != simGID || fstat.Nlink != 2 || fstat.Blocks != 16 {
			t.Fatalf("Fstat = %+v, want uid/gid 7777, nlink 2, blocks 16", fstat)
		}
		if fstat.Mode != (syscall.S_IFREG | syscall.S_ISUID | 0o640) {
			t.Fatalf("Fstat.Mode = %#o, want %#o", fstat.Mode, syscall.S_IFREG|syscall.S_ISUID|0o640)
		}

		r, err := os.OpenRoot("/work")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()

		fiStat, err := os.Stat("/work/file.bin")
		if err != nil {
			t.Fatal(err)
		}
		fiLstat, err := os.Lstat("/work/file.hard")
		if err != nil {
			t.Fatal(err)
		}
		fiHandle, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		fiRootStat, err := r.Stat("file.bin")
		if err != nil {
			t.Fatal(err)
		}
		fiRootLstat, err := r.Lstat("file.hard")
		if err != nil {
			t.Fatal(err)
		}
		ents, err := os.ReadDir("/work")
		if err != nil {
			t.Fatal(err)
		}
		var fiDirEntry fs.FileInfo
		for _, e := range ents {
			if e.Name() == "file.bin" {
				fiDirEntry, err = e.Info()
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if fiDirEntry == nil {
			t.Fatal("ReadDir missing file.bin")
		}

		for label, fi := range map[string]fs.FileInfo{
			"os.Stat":     fiStat,
			"os.Lstat":    fiLstat,
			"File.Stat":   fiHandle,
			"Root.Stat":   fiRootStat,
			"Root.Lstat":  fiRootLstat,
			"DirEntry":    fiDirEntry,
		} {
			st := fi.Sys().(*syscall.Stat_t)
			if *st != fstat {
				t.Fatalf("%s Stat_t = %+v, want exact match with Fstat %+v", label, *st, fstat)
			}
			// Mutating the returned *syscall.Stat_t must never alias or corrupt
			// subsequent Sys() calls on the same FileInfo snapshot.
			st.Mode = 0
			st.Uid = 12345
			st.Size = -99
			st2 := fi.Sys().(*syscall.Stat_t)
			if *st2 != fstat {
				t.Fatalf("%s second Sys() after caller mutation = %+v, want %+v", label, *st2, fstat)
			}
			hdr, err := tar.FileInfoHeader(fi, "")
			if err != nil {
				t.Fatalf("%s tar.FileInfoHeader: %v", label, err)
			}
			if hdr.Uid != simUID || hdr.Gid != simGID || hdr.Size != 5000 {
				t.Fatalf("%s tar.Header = uid:%d gid:%d size:%d", label, hdr.Uid, hdr.Gid, hdr.Size)
			}
		}

		// /dev/null Stat_t matches Fstat (S_IFCHR, rdev 1:3, uid/gid 7777).
		dn, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer dn.Close()
		var dnFstat syscall.Stat_t
		if err := syscall.Fstat(int(dn.Fd()), &dnFstat); err != nil {
			t.Fatal(err)
		}
		dnFI, err := os.Stat(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		if got := *dnFI.Sys().(*syscall.Stat_t); got != dnFstat || got.Mode&syscall.S_IFMT != syscall.S_IFCHR || got.Rdev != (1<<8|3) {
			t.Fatalf("/dev/null Stat_t = %+v, Fstat = %+v", got, dnFstat)
		}

		// /proc/self/stat (owned by simulated process 7777:7777) vs boot_id (owned by root 0:0).
		pf, err := os.Open("/proc/self/stat")
		if err != nil {
			t.Fatal(err)
		}
		defer pf.Close()
		var pFstat syscall.Stat_t
		if err := syscall.Fstat(int(pf.Fd()), &pFstat); err != nil {
			t.Fatal(err)
		}
		pFI, err := os.Stat("/proc/self/stat")
		if err != nil {
			t.Fatal(err)
		}
		if got := *pFI.Sys().(*syscall.Stat_t); got != pFstat || got.Uid != simUID || got.Gid != simGID || got.Dev != 0 || got.Ino != 0 {
			t.Fatalf("/proc/self/stat Stat_t = %+v, Fstat = %+v", got, pFstat)
		}
		bFI, err := os.Stat("/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatal(err)
		}
		if got := *bFI.Sys().(*syscall.Stat_t); got.Uid != 0 || got.Gid != 0 || got.Mode != (syscall.S_IFREG|0o444) {
			t.Fatalf("boot_id Stat_t = %+v, want uid/gid 0 and mode 0100444", got)
		}

		// Anonymous pipe Stat_t carries S_IFIFO | 0600 and uid/gid 7777.
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		defer pw.Close()
		prFI, err := pr.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if got := *prFI.Sys().(*syscall.Stat_t); got.Mode != (syscall.S_IFIFO|0o600) || got.Uid != simUID || got.Gid != simGID || got.Nlink != 1 {
			t.Fatalf("pipe Stat_t = %+v", got)
		}

		// InheritedFile Stat().Sys() returns the real host Stat_t.
		inh, err := simulation.InheritFile(hostSrc)
		if err != nil {
			t.Fatal(err)
		}
		defer inh.Close()
		inhFI, err := inh.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := inhFI.Sys().(*syscall.Stat_t); !ok {
			t.Fatalf("InheritFile Stat.Sys() = %T, want *syscall.Stat_t", inhFI.Sys())
		}

		// Multi-host st_dev isolation including white-box HostFS inspection from root body.
		var devA, devB uint64
		simulation.Host("host-a", func() {
			if err := os.WriteFile("/a.txt", []byte("a"), 0o600); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat("/a.txt")
			if err != nil {
				t.Fatal(err)
			}
			devA = uint64(fi.Sys().(*syscall.Stat_t).Dev)
		})
		simulation.Host("host-b", func() {
			if err := os.MkdirAll("/locked", 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/locked/b.txt", []byte("b"), 0o000); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod("/locked", 0o000); err != nil {
				t.Fatal(err)
			}
		})
		// HostFS bypasses user 0000 DAC and still reports host-b's st_dev (not root 0's).
		hfsB := simulation.HostFS("host-b")
		hfiB, err := fs.Stat(hfsB, "locked/b.txt")
		if err != nil {
			t.Fatalf("HostFS Stat through 0000 dir: %v", err)
		}
		devB = uint64(hfiB.Sys().(*syscall.Stat_t).Dev)
		if devA <= 1 || devB <= 1 || devA == devB {
			t.Fatalf("per-host st_dev collision: root=1 host-a=%d host-b=%d", devA, devB)
		}
		// Uninitialized host disk inspected via HostFS also reports that host's st_dev.
		simulation.Host("host-c", func() {})
		hfsC := simulation.HostFS("host-c")
		hfiC, err := fs.Stat(hfsC, "tmp")
		if err != nil {
			t.Fatalf("HostFS Stat uninitialized host-c: %v", err)
		}
		devC := uint64(hfiC.Sys().(*syscall.Stat_t).Dev)
		if devC <= 1 || devC == devA || devC == devB {
			t.Fatalf("uninitialized host-c st_dev = %d (host-a=%d host-b=%d)", devC, devA, devB)
		}
	})
}

type dacOutcome struct {
	opName string
	rel    string
	errno  syscall.Errno
	other  bool
	mode   os.FileMode
}

func normalizeDACOutcome(base string, err error, mode os.FileMode) dacOutcome {
	if err == nil {
		return dacOutcome{mode: mode}
	}
	out := dacOutcome{mode: mode}
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &le):
		out.opName = le.Op
		err = le.Err
	case errors.As(err, &pe):
		out.opName = pe.Op
		p := pe.Path
		if len(p) > len(base)+1 && p[:len(base)] == base && p[len(base)] == '/' {
			p = p[len(base)+1:]
		} else if p == base {
			p = "."
		}
		out.rel = p
		err = pe.Err
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		out.errno = errno
	} else {
		out.other = true
	}
	return out
}

func runDACAndChownScenario(t *testing.T, workDir string) []dacOutcome {
	t.Helper()
	var outs []dacOutcome
	rec := func(err error) {
		outs = append(outs, normalizeDACOutcome(workDir, err, 0))
	}
	recMode := func(p string, err error) {
		var m os.FileMode
		if fi, stErr := os.Stat(p); stErr == nil {
			m = fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
		}
		outs = append(outs, normalizeDACOutcome(workDir, err, m))
	}

	ownUID, ownGID := os.Getuid(), os.Getgid()
	foreignUID := 65534
	if ownUID == foreignUID {
		foreignUID = 1
	}

	// 1. Exhaustive 8-mode regular-file OpenFile / Truncate / Chown / Chmod / Chtimes matrix.
	perms := []os.FileMode{0o000, 0o100, 0o200, 0o300, 0o400, 0o500, 0o600, 0o700}
	openFlags := []int{
		os.O_RDONLY,
		os.O_WRONLY,
		os.O_RDWR,
		os.O_RDONLY | os.O_TRUNC,
		os.O_WRONLY | os.O_TRUNC,
		os.O_RDWR | os.O_CREATE,
		os.O_RDWR | os.O_CREATE | os.O_EXCL,
	}
	fPath := workDir + "/f_matrix"
	if err := os.WriteFile(fPath, []byte("seed"), 0o600); err != nil {
		t.Fatal(err)
	}
	rootWork, err := os.OpenRoot(workDir)
	if err != nil {
		t.Fatal(err)
	}
	defer rootWork.Close()
	for _, perm := range perms {
		if err := os.Chmod(fPath, perm); err != nil {
			t.Fatal(err)
		}
		for _, fl := range openFlags {
			f, err := os.OpenFile(fPath, fl, 0o666)
			if f != nil {
				f.Close()
			}
			rec(err)
		}
		rec(os.Truncate(fPath, 2))
		r, err := os.OpenRoot(fPath)
		if r != nil {
			r.Close()
		}
		rec(err)
		rr, rrErr := rootWork.OpenRoot("f_matrix")
		if rr != nil {
			rr.Close()
		}
		rec(rrErr)
		rec(os.Chown(fPath, -1, -1))
		rec(os.Chown(fPath, ownUID, -1))
		rec(os.Lchown(fPath, -1, ownGID))
		rec(os.Chown(fPath, foreignUID, ownGID))
		rec(os.Chown(fPath, ownUID, foreignUID))
		rec(os.Chtimes(fPath, time.Unix(1700000000, 0), time.Unix(1700000000, 0)))
	}
	_ = os.Chmod(fPath, 0o600)

	// 2. S_ISUID / S_ISGID + S_IXGRP matrix across (-1,-1), (uid,-1), (-1,gid), (uid,gid).
	specialModes := []os.FileMode{
		os.ModeSetuid | os.ModeSetgid | 0o755,
		os.ModeSetgid | 0o755,
		os.ModeSetuid | os.ModeSetgid | 0o644,
		os.ModeSetgid | 0o644,
	}
	chownArgs := [][2]int{{-1, -1}, {ownUID, -1}, {-1, ownGID}, {ownUID, ownGID}, {foreignUID, ownGID}}
	for _, sm := range specialModes {
		for _, ca := range chownArgs {
			if err := os.Chmod(fPath, sm); err != nil {
				t.Fatal(err)
			}
			recMode(fPath, os.Chown(fPath, ca[0], ca[1]))
		}
	}

	// 3. Exhaustive 8-mode directory matrix across unrooted os and confined os.Root.
	dPath := workDir + "/d_matrix"
	if err := os.MkdirAll(dPath+"/sub", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dPath+"/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(origWD)

	for _, perm := range perms {
		if err := os.Chmod(dPath, 0o700); err != nil {
			t.Fatal(err)
		}
		// Pre-open directory handle and Root before restricting permissions.
		dirFD, err := os.Open(dPath)
		if err != nil {
			t.Fatal(err)
		}
		subRoot, err := os.OpenRoot(dPath)
		if err != nil {
			dirFD.Close()
			t.Fatal(err)
		}
		if err := os.Chdir(dPath); err != nil {
			subRoot.Close()
			dirFD.Close()
			t.Fatal(err)
		}
		if err := os.Chmod(dPath, perm); err != nil {
			t.Fatal(err)
		}

		// Relative lookups when cwd itself has perm.
		_, stErr := os.Stat("f")
		rec(stErr)
		_, stErr = os.Stat(".")
		rec(stErr)
		_, stErr = os.Stat("..")
		rec(stErr)
		_ = os.Chdir(origWD)

		// Unrooted lookups & mutations on dPath.
		_, stErr = os.Stat(dPath)
		rec(stErr)
		_, stErr = os.Stat(dPath + "/.")
		rec(stErr)
		_, stErr = os.Stat(dPath + "/..")
		rec(stErr)
		_, stErr = os.Stat(dPath + "/f")
		rec(stErr)
		_, rdErr := os.ReadDir(dPath)
		rec(rdErr)
		rec(os.Chdir(dPath))
		_ = os.Chdir(origWD)
		rec(dirFD.Chdir())
		_ = os.Chdir(origWD)
		or, orErr := os.OpenRoot(dPath)
		if or != nil {
			or.Close()
		}
		rec(orErr)
		for _, fl := range []int{os.O_RDONLY, os.O_WRONLY, os.O_RDONLY | os.O_TRUNC, os.O_RDONLY | os.O_CREATE | os.O_EXCL} {
			df, dfErr := os.OpenFile(dPath, fl, 0)
			if df != nil {
				df.Close()
			}
			rec(dfErr)
		}
		cf, cfErr := os.OpenFile(dPath+"/created", os.O_CREATE|os.O_WRONLY, 0o600)
		if cf != nil {
			cf.Close()
			_ = os.Chmod(dPath, 0o700)
			_ = os.Remove(dPath + "/created")
			_ = os.Chmod(dPath, perm)
		}
		rec(cfErr)
		rec(os.Mkdir(dPath+"/f", 0o700))
		mkErr := os.Mkdir(dPath+"/mk", 0o700)
		if mkErr == nil {
			_ = os.Chmod(dPath, 0o700)
			_ = os.Remove(dPath + "/mk")
			_ = os.Chmod(dPath, perm)
		}
		rec(mkErr)

		// Rooted lookups & MkdirAll through rootWork ("d_matrix/...") and subRoot ("...").
		_, rstErr := rootWork.Stat("d_matrix/..")
		rec(rstErr)
		_, rstErr = rootWork.Stat("d_matrix/f")
		rec(rstErr)
		sr, srErr := rootWork.OpenRoot("d_matrix")
		if sr != nil {
			sr.Close()
		}
		rec(srErr)
		rec(rootWork.MkdirAll("d_matrix", 0o755))
		rec(rootWork.MkdirAll("d_matrix/f", 0o755))
		rec(rootWork.MkdirAll("d_matrix/sub", 0o755))
		rmkErr := rootWork.MkdirAll("d_matrix/newa/newb", 0o755)
		if rmkErr == nil {
			_ = os.Chmod(dPath, 0o700)
			_ = os.RemoveAll(dPath + "/newa")
			_ = os.Chmod(dPath, perm)
		}
		rec(rmkErr)

		_, srstErr := subRoot.Stat(".")
		rec(srstErr)
		_, srstErr = subRoot.Stat("..")
		rec(srstErr)
		_, srstErr = subRoot.Stat("f")
		rec(srstErr)
		rec(subRoot.MkdirAll(".", 0o755))
		rec(subRoot.MkdirAll("sub", 0o755))
		srmkErr := subRoot.MkdirAll("snew/leaf", 0o755)
		if srmkErr == nil {
			_ = os.Chmod(dPath, 0o700)
			_ = os.RemoveAll(dPath + "/snew")
			_ = os.Chmod(dPath, perm)
		}
		rec(srmkErr)

		subRoot.Close()
		dirFD.Close()
	}
	_ = os.Chmod(dPath, 0o700)

	// 4. MkdirAll with un-traversable / unreadable createPerm (0o000 and 0o100).
	rec(os.MkdirAll(workDir+"/mk000/child", 0o000))
	_ = os.Chmod(workDir+"/mk000", 0o700)
	_ = os.RemoveAll(workDir + "/mk000")
	rec(rootWork.MkdirAll("rmk000/child", 0o000))
	_ = os.Chmod(workDir+"/rmk000", 0o700)
	_ = os.RemoveAll(workDir + "/rmk000")
	rec(rootWork.MkdirAll("rmk100/child", 0o100))
	_ = os.Chmod(workDir+"/rmk100", 0o700)
	_ = os.RemoveAll(workDir + "/rmk100")

	// 5. RemoveAll & Root.RemoveAll partial-deletion and f000/x vs f000//x precedence.
	f000 := workDir + "/f000"
	if err := os.WriteFile(f000, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	// Compare errno only for os.RemoveAll (Op differs per recorded fs-removeall-op-name).
	for _, sub := range []string{"/x", "//x"} {
		rmF000 := normalizeDACOutcome(workDir, os.RemoveAll(f000+sub), 0)
		rmF000.opName, rmF000.rel = "", ""
		outs = append(outs, rmF000)
	}
	rec(rootWork.RemoveAll("f000/x"))
	rec(rootWork.RemoveAll("f000//x"))
	_ = os.Chmod(f000, 0o600)
	rmF600 := normalizeDACOutcome(workDir, os.RemoveAll(f000+"/x"), 0)
	rmF600.opName, rmF600.rel = "", ""
	outs = append(outs, rmF600)
	_ = os.Remove(f000)

	// Non-empty 0700 directory inside 0500 parent: deletes children, then fails EACCES on parent.
	if err := os.MkdirAll(workDir+"/p500/nonempty", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/p500/nonempty/c", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/p500", 0o500); err != nil {
		t.Fatal(err)
	}
	rmReadOnlyParent := normalizeDACOutcome(workDir, os.RemoveAll(workDir+"/p500/nonempty"), 0)
	rmReadOnlyParent.opName, rmReadOnlyParent.rel = "", ""
	outs = append(outs, rmReadOnlyParent)
	_, childStatErr := os.Stat(workDir + "/p500/nonempty/c")
	rec(childStatErr)
	_ = os.Chmod(workDir+"/p500", 0o700)
	_ = os.RemoveAll(workDir + "/p500")

	// Trailing-slash regular-file RemoveAll across 0700, 0500, and 0300 parents,
	// plus un-traversable ancestor in fallback open(parentDir) ("/d400/f000/x")
	// and /proc fence refusal.
	if err := os.MkdirAll(workDir+"/ts700", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ts700/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	rmTS700 := normalizeDACOutcome(workDir, os.RemoveAll(workDir+"/ts700/f/"), 0)
	rmTS700.opName, rmTS700.rel = "", ""
	outs = append(outs, rmTS700)
	_, ts700Stat := os.Stat(workDir + "/ts700/f")
	rec(ts700Stat)

	if err := os.MkdirAll(workDir+"/ts500", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ts500/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ts500", 0o500); err != nil {
		t.Fatal(err)
	}
	rmTS500 := normalizeDACOutcome(workDir, os.RemoveAll(workDir+"/ts500/f/"), 0)
	rmTS500.opName, rmTS500.rel = "", ""
	outs = append(outs, rmTS500)

	if err := os.MkdirAll(workDir+"/ts300", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ts300/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ts300", 0o300); err != nil {
		t.Fatal(err)
	}
	rmTS300 := normalizeDACOutcome(workDir, os.RemoveAll(workDir+"/ts300/f/"), 0)
	rmTS300.opName, rmTS300.rel = "", ""
	outs = append(outs, rmTS300)
	_ = os.Chmod(workDir+"/ts300", 0o700)
	_, ts300Stat := os.Stat(workDir + "/ts300/f")
	rec(ts300Stat)

	if err := os.MkdirAll(workDir+"/anc400", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/anc400/f", []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/anc400", 0o400); err != nil {
		t.Fatal(err)
	}
	rmAnc400 := normalizeDACOutcome(workDir, os.RemoveAll(workDir+"/anc400/f/x"), 0)
	rmAnc400.opName, rmAnc400.rel = "", ""
	outs = append(outs, rmAnc400)

	_ = os.Chmod(workDir+"/ts500", 0o700)
	_ = os.Chmod(workDir+"/anc400", 0o700)
	_ = os.Chmod(workDir+"/anc400/f", 0o600)
	_ = os.RemoveAll(workDir + "/ts700")
	_ = os.RemoveAll(workDir + "/ts500")
	_ = os.RemoveAll(workDir + "/ts300")
	_ = os.RemoveAll(workDir + "/anc400")

	// Unlinked 0700 / 0500 directory precedence (IS_DEADDIR -> ENOENT ahead of
	// oldParent/newParent EACCES, EPERM, and regular-file trailing-slash ENOTDIR)
	// and 32-bit uid_t/gid_t truncation (^uint32(0) == -1).
	if err := os.MkdirAll(workDir+"/ro500", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ro500/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ro500", 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/dead700", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir + "/dead700"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(workDir + "/dead700"); err != nil {
		t.Fatal(err)
	}
	dfDead700, dfDead700Err := os.OpenFile("dest", os.O_CREATE|os.O_WRONLY, 0o600)
	if dfDead700 != nil {
		dfDead700.Close()
	}
	rec(dfDead700Err)
	dfDeadSlash, dfDeadSlashErr := os.OpenFile("dest/", os.O_CREATE|os.O_WRONLY, 0o600)
	if dfDeadSlash != nil {
		dfDeadSlash.Close()
	}
	rec(dfDeadSlashErr)
	rec(os.Mkdir("dest", 0o700))
	rec(os.Link(fPath, "dest"))
	rec(os.Link(dPath, "dest"))
	rec(os.Rename(workDir+"/ro500/f", "dest"))
	rec(os.Rename(fPath, "dest/"))
	rec(os.Rename(fPath, "dest"))
	_ = os.Chdir(origWD)

	if err := os.MkdirAll(workDir+"/dead500", 0o700); err != nil {
		t.Fatal(err)
	}
	deadR, err := os.OpenRoot(workDir + "/dead500")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir + "/dead500"); err != nil {
		deadR.Close()
		t.Fatal(err)
	}
	_ = os.Chmod(workDir+"/dead500", 0o500)
	_ = os.Remove(workDir + "/dead500")
	rec(os.Mkdir("dest", 0o700))
	rec(os.Link(dPath, "dest"))
	rec(os.Rename(fPath, "dest"))
	_ = os.Chdir(origWD)

	dfDead, dfDeadErr := deadR.OpenFile("newf", os.O_CREATE|os.O_WRONLY, 0o600)
	if dfDead != nil {
		dfDead.Close()
	}
	rec(dfDeadErr)
	rec(deadR.Mkdir("newd", 0o700))
	rec(deadR.MkdirAll("newa/newb", 0o700))
	deadR.Close()
	_ = os.Chmod(workDir+"/ro500", 0o700)
	_ = os.RemoveAll(workDir + "/ro500")

	noChangeU32 := ^uint32(0)
	rec(os.Chown(fPath, int(noChangeU32), int(noChangeU32)))
	wrappedOwnUID := uint(uint32(ownUID)) | ((^uint(0) >> 32) & 1 << 32)
	rec(os.Chown(fPath, int(wrappedOwnUID), int(noChangeU32)))

	// 6. Complete unrooted & rooted namespace mutation DAC + Chown error arms:
	//    Remove, RemoveAll (0500/f, 0100 nonempty, 0500 nonempty, 0600 nonempty,
	//    0300 parent, Root "d/.."), Link, Rename, Root.OpenFile/Mkdir, Chown/Lchown.
	rec(os.Chown("", -1, -1))
	rec(os.Chown(workDir+"/no_such_file", -1, -1))
	rec(os.Lchown(workDir+"/no_such_file", -1, -1))
	rec(rootWork.Chown("../escape", -1, -1))
	rec(rootWork.Chown("no_such_file", -1, -1))
	rec(rootWork.Lchown("no_such_file", -1, -1))

	if err := os.MkdirAll(workDir+"/ns/p500/sub500", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ns/p500/f", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/ns/p700/d100", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ns/p700/d100/c", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/ns/p700/d500", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ns/p700/d500/c1", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ns/p700/d500/c2", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/ns/p700/d600", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ns/p700/d600/c", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/ns/p300/nonempty", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ns/p300/nonempty/c", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/ns/p700/src", []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/ns/p700/mv500", 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ns/p500", 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ns/p700/d100", 0o100); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ns/p700/d500", 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ns/p700/d600", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(workDir+"/ns/p300", 0o300); err != nil {
		t.Fatal(err)
	}

	// Unrooted Remove, RemoveAll, Link, Rename across all restricted parent/child modes.
	rec(os.Remove(workDir + "/ns/p500/f"))
	for _, rmTarget := range []string{
		workDir + "/ns/p500/f",
		workDir + "/ns/p500//f",
		workDir + "/ns/p700/d100",
		workDir + "/ns/p700/d500",
		workDir + "/ns/p700/d600",
		workDir + "/ns/p300/nonempty",
	} {
		rmOut := normalizeDACOutcome(workDir, os.RemoveAll(rmTarget), 0)
		rmOut.opName, rmOut.rel = "", ""
		outs = append(outs, rmOut)
	}
	rec(os.Link(workDir+"/ns/p700/src", workDir+"/ns/p500/newlink"))
	rec(os.Rename(workDir+"/ns/p700/src", workDir+"/ns/p500/moved"))
	rec(os.Rename(workDir+"/ns/p700/mv500", workDir+"/ns/moved_mv500"))

	// Rooted OpenFile(O_CREATE), Mkdir, Remove, RemoveAll, Link, Rename across the same modes.
	rf, rfErr := rootWork.OpenFile("ns/p500/newf", os.O_CREATE|os.O_WRONLY, 0o600)
	if rf != nil {
		rf.Close()
	}
	rec(rfErr)
	rec(rootWork.Mkdir("ns/p500/newd", 0o700))
	rec(rootWork.Remove("ns/p500/f"))
	rec(rootWork.RemoveAll("ns/p500/f"))
	rec(rootWork.RemoveAll("ns/p700/d100"))
	rec(rootWork.RemoveAll("ns/p700/d500"))
	rec(rootWork.RemoveAll("ns/p700/d600"))
	rec(rootWork.Link("ns/p700/src", "ns/p500/newlink"))
	rec(rootWork.Rename("ns/p500/f", "ns/moved"))
	rec(rootWork.Rename("ns/p700/src", "ns/p500/moved"))
	rec(rootWork.Rename("ns/p700/mv500", "ns/moved_mv500"))

	// Unrooted os.Remove and rooted (*Root).Remove terminal "." vs ".." precedence
	// across empty/non-empty directories and 0700 / 0500 / 0400 / 0100 modes.
	if err := os.MkdirAll(workDir+"/ns/p700/d400", 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/ns/p700/empty_sub", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/ns/p700/a/b", 0o700); err != nil {
		t.Fatal(err)
	}
	rec(os.Remove("/.."))
	rec(os.Remove(workDir + "/."))
	rec(os.Remove(workDir + "/.."))
	rec(os.Remove(workDir + "/ns/p500/."))
	rec(os.Remove(workDir + "/ns/p500/.."))
	rec(os.Remove(workDir + "/ns/p700/d100/."))
	rec(os.Remove(workDir + "/ns/p700/d100/.."))
	rec(os.Remove(workDir + "/ns/p700/d400/."))
	rec(os.Remove(workDir + "/ns/p700/d400/.."))

	rec(rootWork.Remove("."))
	rec(rootWork.Remove("ns/p700/empty_sub/.."))
	rec(rootWork.Remove("ns/p700/empty_sub/."))
	rec(rootWork.Remove("ns/p700/empty_sub/./"))
	rec(rootWork.Remove("ns/p700/a/b/../."))
	rec(rootWork.Remove("ns/p700/d500/."))
	rec(rootWork.Remove("ns/p500/sub500/."))
	rec(rootWork.Remove("ns/p700/d100/."))
	rec(rootWork.Remove("ns/p700/d400/."))
	_, emptySubStat := os.Stat(workDir + "/ns/p700/empty_sub")
	rec(emptySubStat)
	_ = os.Chmod(workDir+"/ns/p700/d400", 0o700)

	// Unrooted os.RemoveAll terminal ".", "./", "..", and "../" differential
	// matrix across missing/file/dir targets, child/parent DAC modes, and
	// partial-deletion side effects.
	recRmAllErrno := func(p string) {
		rmOut := normalizeDACOutcome(workDir, os.RemoveAll(p), 0)
		rmOut.opName, rmOut.rel = "", ""
		outs = append(outs, rmOut)
	}
	if err := os.MkdirAll(workDir+"/rma", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(workDir+"/rma/d000", 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/rma/d100/c", 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(workDir+"/rma/d100", 0o100)
	if err := os.MkdirAll(workDir+"/rma/d400", 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/rma/d500/c", 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(workDir+"/rma/d500", 0o500)
	if err := os.MkdirAll(workDir+"/rma/d700/c", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rma/f000", []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rma/f600", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// endsWithDot(path) preserves exact PathError{Op: "RemoveAll"} on both legs.
	rec(os.RemoveAll(workDir + "/rma/missing/."))
	rec(os.RemoveAll(workDir + "/rma/d000/."))
	rec(os.RemoveAll(workDir + "/rma/d400/."))
	rec(os.RemoveAll(workDir + "/rma/f000/."))
	rec(os.RemoveAll(workDir + "/rma/f600/."))
	// Slashed "./" and ".." resolve on disk via removeAllFrom (compare errno + side effects).
	recRmAllErrno(workDir + "/rma/missing/./")
	recRmAllErrno(workDir + "/rma/missing/..")
	recRmAllErrno(workDir + "/rma/d400/./")
	recRmAllErrno(workDir + "/rma/f000/./")
	recRmAllErrno(workDir + "/rma/f000/..")
	recRmAllErrno(workDir + "/rma/f600/./")
	recRmAllErrno(workDir + "/rma/f600/..")
	recRmAllErrno(workDir + "/rma/d100/./")
	recRmAllErrno(workDir + "/rma/d500/./")
	recRmAllErrno(workDir + "/rma/d700/./")
	_, rma700Child := os.Stat(workDir + "/rma/d700/c")
	rec(rma700Child)

	if err := os.MkdirAll(workDir+"/rma/s1/a/b", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rma/s1/a/sib", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	recRmAllErrno(workDir + "/rma/s1/a/b/..")
	_, rmaS1Sib := os.Stat(workDir + "/rma/s1/a/sib")
	rec(rmaS1Sib)

	if err := os.MkdirAll(workDir+"/rma/s2/a/b", 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(workDir+"/rma/s2/a/b", 0o100)
	recRmAllErrno(workDir + "/rma/s2/a/b/..")
	_ = os.Chmod(workDir+"/rma/s2/a/b", 0o400)
	recRmAllErrno(workDir + "/rma/s2/a/b/..")
	_ = os.Chmod(workDir+"/rma/s2/a/b", 0o700)

	if err := os.MkdirAll(workDir+"/rma/s3/a/b", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rma/s3/a/sib", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(workDir+"/rma/s3/a", 0o500)
	recRmAllErrno(workDir + "/rma/s3/a/b/..")
	_ = os.Chmod(workDir+"/rma/s3/a", 0o700)

	// Relative ".", "./", "..", and "../" from cwd across 0700 and 0400/0100 modes.
	if err := os.MkdirAll(workDir+"/rma/rel/sub/c", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rma/rel/sib", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir + "/rma/rel/sub"); err != nil {
		t.Fatal(err)
	}
	rec(os.RemoveAll("."))
	recRmAllErrno("./")
	_, relChildStat := os.Stat(workDir + "/rma/rel/sub/c")
	rec(relChildStat)
	_ = os.Chmod(workDir+"/rma/rel/sub", 0o400)
	rec(os.RemoveAll("."))
	recRmAllErrno("./")
	recRmAllErrno("..")
	_ = os.Chmod(workDir+"/rma/rel/sub", 0o100)
	recRmAllErrno("./")
	recRmAllErrno("../")
	_ = os.Chmod(workDir+"/rma/rel/sub", 0o700)
	recRmAllErrno("../")
	_ = os.Chdir(origWD)
	_, relSibStat := os.Stat(workDir + "/rma/rel/sib")
	rec(relSibStat)

	for _, p := range []string{"d000", "d100", "d400", "d500"} {
		_ = os.Chmod(workDir+"/rma/"+p, 0o700)
	}
	_ = os.Chmod(workDir+"/rma/f000", 0o600)
	_ = os.RemoveAll(workDir + "/rma")

	// Root.RemoveAll("sub/..") on 0100, 0500, and 0700 captured Root.
	// Also cover Readdir / ReadDir / Readdirnames / fs.ReadDir(root.FS())
	// fstatat MAY_EXEC DAC across empty, 1-entry, and 2-entry directories.
	recCountErr := func(cnt int, err error) {
		out := normalizeDACOutcome(workDir, err, os.FileMode(cnt))
		out.rel = ""
		outs = append(outs, out)
	}
	if err := os.MkdirAll(workDir+"/rdl", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(workDir+"/rdl/empty", 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/rdl/one", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rdl/one/only", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir+"/rdl/two", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rdl/two/a", []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/rdl/two/b", []byte("b"), 0o600); err != nil {
		t.Fatal(err)
	}
	preOpen000, err := os.Open(workDir + "/rdl/one")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(workDir+"/rdl/one", 0o000)
	_, preErr := preOpen000.Readdir(-1)
	rec(preErr)
	preOpen000.Close()

	// Empty 0400 directory: Readdir(-1), Readdir(1), and rooted fs.ReadDir succeed / EOF without fstatat.
	fe400, err := os.Open(workDir + "/rdl/empty")
	if err != nil {
		t.Fatal(err)
	}
	fis, feErr := fe400.Readdir(-1)
	recCountErr(len(fis), feErr)
	fis, feErr = fe400.Readdir(1)
	recCountErr(len(fis), feErr)
	fe400.Close()
	rdes, rfeErr := fs.ReadDir(rootWork.FS(), "rdl/empty")
	recCountErr(len(rdes), rfeErr)

	// 1-entry directory across 0400 and 0600: exact PathError{Op:"fstatat", Path:".../only", Err:EACCES}
	// on Readdir and rooted ReadDir / fs.ReadDir, while Readdirnames and unrooted ReadDir succeed.
	for _, m := range []os.FileMode{0o400, 0o600} {
		_ = os.Chmod(workDir+"/rdl/one", m)
		fNames, err := os.Open(workDir + "/rdl/one")
		if err != nil {
			t.Fatal(err)
		}
		ns, nErr := fNames.Readdirnames(-1)
		recCountErr(len(ns), nErr)
		fNames.Close()

		fRD, err := os.Open(workDir + "/rdl/one")
		if err != nil {
			t.Fatal(err)
		}
		des, dErr := fRD.ReadDir(-1)
		recCountErr(len(des), dErr)
		fRD.Close()

		fFI, err := os.Open(workDir + "/rdl/one")
		if err != nil {
			t.Fatal(err)
		}
		_, fiErr := fFI.Readdir(-1)
		rec(fiErr)
		fFI.Close()

		fSlash, err := os.Open(workDir + "/rdl/one/")
		if err != nil {
			t.Fatal(err)
		}
		_, slErr := fSlash.Readdir(-1)
		rec(slErr)
		fSlash.Close()

		rfNames, err := rootWork.Open("rdl/one")
		if err != nil {
			t.Fatal(err)
		}
		rns, rnErr := rfNames.Readdirnames(-1)
		recCountErr(len(rns), rnErr)
		rfNames.Close()

		rfRD, err := rootWork.Open("rdl/one")
		if err != nil {
			t.Fatal(err)
		}
		_, rrdErr := rfRD.ReadDir(-1)
		rec(rrdErr)
		rfRD.Close()

		_, fsRDErr := fs.ReadDir(rootWork.FS(), "rdl/one")
		rec(fsRDErr)
	}

	// 2-entry 0400 directory: chunked Readdir(1) and rooted ReadDir(1) advance cursor by 1 per failed entry,
	// then hit io.EOF on call #3; restoring 0700 after call #1 yields the remaining 1 entry.
	_ = os.Chmod(workDir+"/rdl/two", 0o400)
	fChunk, err := os.Open(workDir + "/rdl/two")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		cfis, cErr := fChunk.Readdir(1)
		recCountErr(len(cfis), cErr)
	}
	fChunk.Close()

	rfChunk, err := rootWork.Open("rdl/two")
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		cdes, cErr := rfChunk.ReadDir(1)
		recCountErr(len(cdes), cErr)
	}
	rfChunk.Close()

	fRecover, err := os.Open(workDir + "/rdl/two")
	if err != nil {
		t.Fatal(err)
	}
	cfis, cErr := fRecover.Readdir(1)
	recCountErr(len(cfis), cErr)
	_ = os.Chmod(workDir+"/rdl/two", 0o700)
	cfis, cErr = fRecover.Readdir(-1)
	recCountErr(len(cfis), cErr)
	fRecover.Close()

	_ = os.Chmod(workDir+"/rdl/empty", 0o700)
	_ = os.Chmod(workDir+"/rdl/one", 0o700)
	_ = os.RemoveAll(workDir + "/rdl")
	if err := os.MkdirAll(workDir+"/dotroot/sub", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir+"/dotroot/keep", []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	dotR, err := os.OpenRoot(workDir + "/dotroot")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(workDir+"/dotroot", 0o100)
	rec(dotR.RemoveAll("sub/.."))
	_ = os.Chmod(workDir+"/dotroot", 0o500)
	rec(dotR.RemoveAll("sub/.."))
	_ = os.Chmod(workDir+"/dotroot", 0o700)
	rec(dotR.RemoveAll("sub/.."))
	dotR.Close()

	// Restore permissions for clean removal.
	_ = os.Chmod(workDir+"/ns/p500", 0o700)
	_ = os.Chmod(workDir+"/ns/p700/d100", 0o700)
	_ = os.Chmod(workDir+"/ns/p700/d500", 0o700)
	_ = os.Chmod(workDir+"/ns/p700/d600", 0o700)
	_ = os.Chmod(workDir+"/ns/p300", 0o700)
	_ = os.Chmod(workDir+"/ns/p700/mv500", 0o700)
	_ = os.RemoveAll(workDir + "/ns")
	_ = os.RemoveAll(workDir + "/dotroot")

	return outs
}

func TestDSTDACAndChownDifferentialMatrix(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("host runner has euid 0 (CAP_DAC_OVERRIDE/CAP_CHOWN); unprivileged differential matrix requires non-root host")
	}
	hostDir := t.TempDir() + "/work"
	if err := os.MkdirAll(hostDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hostOuts := runDACAndChownScenario(t, hostDir)

	var simOuts []dacOutcome
	simulation.Run(1, func() {
		const simDir = "/work"
		if err := os.MkdirAll(simDir, 0o700); err != nil {
			t.Fatal(err)
		}
		simOuts = runDACAndChownScenario(t, simDir)
	})

	if len(hostOuts) != len(simOuts) {
		t.Fatalf("outcome count mismatch: host=%d sim=%d", len(hostOuts), len(simOuts))
	}
	for i := range hostOuts {
		if hostOuts[i] != simOuts[i] {
			t.Fatalf("row %d mismatch:\n  host: %+v\n  sim:  %+v", i, hostOuts[i], simOuts[i])
		}
	}
}

func TestDSTChownAndDACBackendsAndPrecedence(t *testing.T) {
	hostDir := t.TempDir()
	hostFile := hostDir + "/cap.txt"
	if err := os.WriteFile(hostFile, []byte("cap"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Verify outside-bubble passthrough on os.Chown, os.Lchown, (*File).Chown,
	// (*Root).Chown, and (*Root).Lchown.
	if err := os.Chown(hostFile, -1, -1); err != nil {
		t.Fatalf("host os.Chown(-1,-1): %v", err)
	}
	if err := os.Lchown(hostFile, -1, -1); err != nil {
		t.Fatalf("host os.Lchown(-1,-1): %v", err)
	}
	hf, err := os.OpenFile(hostFile, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer hf.Close()
	hdirHandle, err := os.Open(hostDir)
	if err != nil {
		t.Fatal(err)
	}
	defer hdirHandle.Close()
	if err := hf.Chown(-1, -1); err != nil {
		t.Fatalf("host File.Chown(-1,-1): %v", err)
	}
	hr, err := os.OpenRoot(hostDir)
	if err != nil {
		t.Fatal(err)
	}
	defer hr.Close()
	if err := hr.Chown("cap.txt", -1, -1); err != nil {
		t.Fatalf("host Root.Chown(-1,-1): %v", err)
	}
	if err := hr.Lchown("cap.txt", -1, -1); err != nil {
		t.Fatalf("host Root.Lchown(-1,-1): %v", err)
	}

	if err := os.DSTProcChownOutsideBubblePrecondition(); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("DSTProcChownOutsideBubblePrecondition = %v, want ENOENT", err)
	}

	// Isolated root-".." RemoveAll bubble: exercises pres.nodeDentry.parent == nil
	// at "/" without disturbing /dev/null in the main backend scenario below.
	simulation.Run(98, func() {
		if err := os.WriteFile("/root_victim", []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll("/.."); !errors.Is(err, syscall.ENOTEMPTY) {
			t.Fatalf("RemoveAll(/..) = %v, want ENOTEMPTY", err)
		}
		if _, err := os.Stat("/root_victim"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Stat(/root_victim) after RemoveAll(/..) = %v, want ENOENT", err)
		}
	})

	var leakedInh, leakedPipe, leakedFile *os.File
	simulation.Run(1, func() {
		if err := os.RemoveAll("/"); !errors.Is(err, syscall.EBUSY) {
			t.Fatalf("RemoveAll(/) = %v, want EBUSY", err)
		}
		if err := os.RemoveAll("/proc/self"); !errors.Is(err, os.DSTErrUnsupportedFS) {
			t.Fatalf("RemoveAll(/proc/self) = %v, want DSTErrUnsupportedFS", err)
		}

		// 1. /proc Chown & handle Chown across proc-owned (7777), magic-link (/proc/self/ns/pid),
		// and root-owned (boot_id, 0) leaves.
		if err := os.Chown("/proc/missing", -1, -1); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Chown(/proc/missing) = %v, want ENOENT", err)
		}
		if err := os.Chown("/proc/self/stat", -1, -1); err != nil {
			t.Fatalf("Chown(/proc/self/stat, -1, -1) = %v", err)
		}
		if err := os.Chown("/proc/self/stat", 7777, 7777); err != nil {
			t.Fatalf("Chown(/proc/self/stat, 7777, 7777) = %v", err)
		}
		if err := os.Chown("/proc/self/stat", 0, 0); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("Chown(/proc/self/stat, 0, 0) = %v, want EPERM", err)
		}
		if err := os.Chown("/proc/self/ns/pid", -1, -1); err != nil {
			t.Fatalf("Chown(/proc/self/ns/pid, -1, -1) = %v", err)
		}
		if err := os.Chown("/proc/self/ns/pid", 7777, 7777); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("Chown(/proc/self/ns/pid, 7777, 7777) = %v, want EPERM (nsfs target is root-owned)", err)
		}
		if err := os.Lchown("/proc/self/ns/pid", 7777, 7777); err != nil {
			t.Fatalf("Lchown(/proc/self/ns/pid, 7777, 7777) = %v", err)
		}
		if err := os.Lchown("/proc/self/ns/pid", 0, 0); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("Lchown(/proc/self/ns/pid, 0, 0) = %v, want EPERM", err)
		}
		if err := os.Lchown("/proc/self/ns/pid/", -1, -1); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("Lchown(/proc/self/ns/pid/, -1, -1) = %v, want ENOTDIR", err)
		}
		if err := os.Chown("/proc/sys/kernel/random/boot_id", -1, -1); err != nil {
			t.Fatalf("Chown(boot_id, -1, -1) = %v", err)
		}
		if err := os.Chown("/proc/sys/kernel/random/boot_id", 7777, 7777); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("Chown(boot_id, 7777, 7777) = %v, want EPERM", err)
		}

		// Root.Chown / Root.Lchown traversing into /proc via OpenRoot("/").
		slashRoot, err := os.OpenRoot("/")
		if err != nil {
			t.Fatal(err)
		}
		defer slashRoot.Close()
		if err := slashRoot.Chown("proc/self/stat", 7777, 7777); err != nil {
			t.Fatalf("Root(/).Chown(proc/self/stat): %v", err)
		}
		if err := slashRoot.Chown("proc/self/ns/pid", -1, -1); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Root(/).Chown(proc/self/ns/pid) = %v, want ENOENT", err)
		}
		if err := slashRoot.Lchown("proc/self/ns/pid", 7777, 7777); err != nil {
			t.Fatalf("Root(/).Lchown(proc/self/ns/pid, 7777) = %v", err)
		}
		if err := slashRoot.Lchown("proc/self/ns/pid/", -1, -1); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Root(/).Lchown(proc/self/ns/pid/) = %v, want ENOENT", err)
		}
		if err := slashRoot.Chown("proc/sys/kernel/random/boot_id", 7777, 7777); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("Root(/).Chown(boot_id, 7777) = %v, want EPERM", err)
		}

		pfStat, err := os.Open("/proc/self/stat")
		if err != nil {
			t.Fatal(err)
		}
		if err := pfStat.Chown(7777, 7777); err != nil {
			t.Fatalf("procFile(stat).Chown(7777) = %v", err)
		}
		if err := pfStat.Chown(0, 0); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("procFile(stat).Chown(0) = %v, want EPERM", err)
		}
		if _, err := pfStat.Readdirnames(-1); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("procFile(stat).Readdirnames = %v, want ENOTDIR", err)
		}
		pfStat.Close()
		if err := pfStat.Chown(-1, -1); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed procFile.Chown = %v, want ErrClosed", err)
		}
		if _, err := pfStat.Readdirnames(-1); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed procFile.Readdirnames = %v, want ErrClosed", err)
		}

		pfBoot, err := os.Open("/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatal(err)
		}
		if err := pfBoot.Chown(-1, -1); err != nil {
			t.Fatalf("procFile(boot_id).Chown(-1,-1) = %v", err)
		}
		if err := pfBoot.Chown(7777, 7777); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("procFile(boot_id).Chown(7777) = %v, want EPERM", err)
		}
		pfBoot.Close()

		// 2. Pipe and /dev/null backend Chown (live, S_ISUID/S_ISGID clearing, foreign EPERM, closed, leaked).
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := pr.Chmod(os.ModeSetuid | os.ModeSetgid | 0o610); err != nil {
			t.Fatal(err)
		}
		if err := pr.Chown(-1, -1); err != nil {
			t.Fatalf("pipe.Chown(-1,-1) = %v", err)
		}
		if pfi, err := pr.Stat(); err != nil || pfi.Mode() != (os.ModeNamedPipe|0o610) {
			t.Fatalf("pipe after 0610+Chown mode = %v (%v), want ModeNamedPipe|0610", pfi.Mode(), err)
		}
		if err := pr.Chmod(os.ModeSetuid | os.ModeSetgid | 0o600); err != nil {
			t.Fatal(err)
		}
		if err := pw.Chown(7777, 7777); err != nil {
			t.Fatalf("pipe.Chown(7777,7777) = %v", err)
		}
		if pfi, err := pr.Stat(); err != nil || pfi.Mode() != (os.ModeNamedPipe|os.ModeSetgid|0o600) {
			t.Fatalf("pipe after 0600+Chown mode = %v (%v), want ModeNamedPipe|ModeSetgid|0600", pfi.Mode(), err)
		}
		if err := pr.Chown(0, 0); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("pipe.Chown(0,0) = %v, want EPERM", err)
		}
		if _, err := pr.Readdirnames(-1); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("pipe.Readdirnames = %v, want ENOTDIR", err)
		}
		pw.Close()
		if err := pw.Chown(-1, -1); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed pipe.Chown = %v, want ErrClosed", err)
		}
		if _, err := pw.Readdirnames(-1); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed pipe.Readdirnames = %v, want ErrClosed", err)
		}
		leakedPipe = pr

		if err := os.Chmod(os.DevNull, os.ModeSetuid|os.ModeSetgid|0o676); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(os.DevNull, -1, -1); err != nil {
			t.Fatal(err)
		}
		if dnFI, err := os.Stat(os.DevNull); err != nil || dnFI.Mode() != (os.ModeDevice|os.ModeCharDevice|0o676) {
			t.Fatalf("/dev/null after Chown mode = %v (%v), want ModeDevice|ModeCharDevice|0676", dnFI.Mode(), err)
		}
		if err := os.Chmod(os.DevNull, 0o666); err != nil {
			t.Fatal(err)
		}

		// 3. InheritedFile backend Chown (live, node-scoped refusal, closed, post-run stale).
		inh, err := simulation.InheritFile(hf)
		if err != nil {
			t.Fatal(err)
		}
		if err := inh.Chown(-1, -1); err != nil {
			t.Fatalf("InheritFile.Chown(-1,-1) = %v", err)
		}
		var crossErr error
		simulation.Host("other-host", func() {
			crossErr = inh.Chown(-1, -1)
		})
		if crossErr == nil || errors.Is(crossErr, os.ErrClosed) {
			t.Fatalf("cross-host InheritFile.Chown = %v, want node-scoped refusal", crossErr)
		}
		inh2, err := simulation.InheritFile(hf)
		if err != nil {
			t.Fatal(err)
		}
		inh2.Close()
		if err := inh2.Chown(-1, -1); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed InheritFile.Chown = %v, want ErrClosed", err)
		}
		// InheritedFile directory listing across all 3 modes (Readdirnames, ReadDir, Readdir)
		// and single-wrapped *PathError on non-directory InheritFile.Readdirnames.
		inhDir, err := simulation.InheritFile(hdirHandle)
		if err != nil {
			t.Fatal(err)
		}
		inhNames, err := inhDir.Readdirnames(-1)
		if err != nil || len(inhNames) != 1 || inhNames[0] != "cap.txt" {
			t.Fatalf("InheritFile(dir).Readdirnames(-1) = %v, %v; want [cap.txt], nil", inhNames, err)
		}
		if _, err := inhDir.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		inhDEs, err := inhDir.ReadDir(-1)
		if err != nil || len(inhDEs) != 1 || inhDEs[0].Name() != "cap.txt" {
			t.Fatalf("InheritFile(dir).ReadDir(-1) = %v, %v; want [cap.txt], nil", inhDEs, err)
		}
		if _, err := inhDir.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		inhFIs, err := inhDir.Readdir(-1)
		if err != nil || len(inhFIs) != 1 || inhFIs[0].Name() != "cap.txt" {
			t.Fatalf("InheritFile(dir).Readdir(-1) = %v, %v; want [cap.txt], nil", inhFIs, err)
		}
		inhDir.Close()
		if _, err := inhDir.Readdirnames(-1); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed InheritFile(dir).Readdirnames = %v, want ErrClosed", err)
		}
		_, inhFileRDErr := inh.Readdirnames(-1)
		var inhPE *os.PathError
		if !errors.Is(inhFileRDErr, syscall.ENOTDIR) || !errors.As(inhFileRDErr, &inhPE) || inhPE.Err != syscall.ENOTDIR {
			t.Fatalf("InheritFile(file).Readdirnames = %#v, want single-wrapped *PathError{Err: ENOTDIR}", inhFileRDErr)
		}
		leakedInh = inh

		// 4. DSTRawRename kernel DAC vs EISDIR / ENOTDIR / ENOTEMPTY / cross-parent 0500 dir precedence.
		if err := os.MkdirAll("/raw/p500/sub", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("/raw/p500/f", []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("/raw/p700/nonempty/c", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("/raw/p700/sub500", 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("/raw/p700/f", []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod("/raw/p500", 0o500); err != nil {
			t.Fatal(err)
		}
		if err := os.DSTRawRename("/raw/p500/f", "/raw/p700/nonempty"); !errors.Is(err, syscall.EACCES) {
			t.Fatalf("raw rename file in 0500 over dir = %v, want EACCES ahead of EISDIR", err)
		}
		// lock_rename new_dentry == trap (moving child onto ancestor) precedes
		// both parent MAY_WRITE EACCES and !oldNode.isDir EISDIR.
		if err := os.DSTRawRename("/raw/p500/sub", "/raw/p500"); !errors.Is(err, syscall.ENOTEMPTY) {
			t.Fatalf("raw rename child dir onto ancestor in 0500 parent = %v, want ENOTEMPTY ahead of EACCES", err)
		}
		if err := os.DSTRawRename("/raw/p700/f", "/raw/p700"); !errors.Is(err, syscall.ENOTEMPTY) {
			t.Fatalf("raw rename child file onto ancestor dir = %v, want ENOTEMPTY ahead of EISDIR", err)
		}
		if err := os.DSTRawRename("/raw/p700/f", "/raw/p700/nonempty"); !errors.Is(err, syscall.EISDIR) {
			t.Fatalf("raw rename file over dir = %v, want EISDIR", err)
		}
		if err := os.DSTRawRename("/raw/p700/sub500", "/raw/p700/f"); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("raw rename 0500 dir over file = %v, want ENOTDIR", err)
		}
		if err := os.MkdirAll("/raw/dest700/nonempty/c", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("/raw/dest700/empty", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("/raw/dest700/f", []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.DSTRawRename("/raw/p700/sub500", "/raw/dest700/f"); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("cross-parent 0500 dir over file = %v, want ENOTDIR ahead of oldNode EACCES", err)
		}
		if err := os.DSTRawRename("/raw/p700/sub500", "/raw/dest700/nonempty"); !errors.Is(err, syscall.EACCES) {
			t.Fatalf("cross-parent 0500 dir over nonempty dir = %v, want oldNode EACCES ahead of ENOTEMPTY", err)
		}
		if err := os.Chmod("/raw/p700/sub500", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.DSTRawRename("/raw/p700/sub500", "/raw/dest700/nonempty"); !errors.Is(err, syscall.ENOTEMPTY) {
			t.Fatalf("cross-parent 0700 dir over nonempty dir = %v, want ENOTEMPTY", err)
		}
		if err := os.DSTRawRename("/raw/p700/sub500", "/raw/dest700/empty"); err != nil {
			t.Fatalf("cross-parent 0700 dir over empty dir = %v", err)
		}

		// 5. EACCES precedes LimitDisk ENOSPC on OpenFile(O_CREATE), Mkdir, and Root.MkdirAll,
		// and FailFile/HealFile/CorruptFile bypass user 0000 DAC.
		simulation.Host("full-host", func() {
			if err := os.MkdirAll("/ro", 0o700); err != nil {
				t.Fatal(err)
			}
			vf, err := os.OpenFile("/ro/victim", os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := vf.Write([]byte("abcd")); err != nil {
				t.Fatal(err)
			}
			if err := vf.Sync(); err != nil {
				t.Fatal(err)
			}
			vf.Close()
			if err := os.Chmod("/ro/victim", 0o000); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod("/ro", 0o500); err != nil {
				t.Fatal(err)
			}
		})
		simulation.LimitDisk("full-host", 0)
		// Fault injection resolves through 0000/0500 directories via dstLookupBypassDAC.
		simulation.FailFile("full-host", "/ro/victim")
		simulation.HealFile("full-host", "/ro/victim")
		simulation.CorruptFile("full-host", "/ro/victim")

		simulation.Host("full-host", func() {
			if err := os.RemoveAll("/ro/victim"); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("RemoveAll in 0500 dir on full disk = %v, want EACCES", err)
			}
			if _, err := os.OpenFile("/ro/new", os.O_CREATE|os.O_WRONLY, 0o600); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("OpenFile(O_CREATE) in 0500 dir on full disk = %v, want EACCES ahead of ENOSPC", err)
			}
			if err := os.Mkdir("/ro/newdir", 0o700); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("Mkdir in 0500 dir on full disk = %v, want EACCES ahead of ENOSPC", err)
			}
			r, err := os.OpenRoot("/ro")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if err := r.MkdirAll("a/b", 0o700); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("Root.MkdirAll in 0500 root on full disk = %v, want EACCES ahead of ENOSPC", err)
			}
		})

		lf, err := os.OpenFile("/leaked", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		leakedFile = lf
	})

	// Post-run temporal checks on leaked handles.
	if err := leakedFile.Chown(-1, -1); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("leaked VFS File.Chown = %v, want ErrClosed", err)
	}
	if _, err := leakedFile.Readdirnames(-1); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("leaked VFS File.Readdirnames = %v, want ErrClosed", err)
	}
	if err := leakedPipe.Chown(-1, -1); !errors.Is(err, os.DSTErrUnsupportedFS) {
		t.Fatalf("leaked pipe.Chown = %v, want DSTErrUnsupportedFS", err)
	}
	if _, err := leakedPipe.Readdirnames(-1); !errors.Is(err, os.DSTErrUnsupportedFS) {
		t.Fatalf("leaked pipe.Readdirnames = %v, want DSTErrUnsupportedFS", err)
	}
	_ = leakedPipe.Close()
	if err := leakedInh.Chown(-1, -1); err == nil || errors.Is(err, os.ErrClosed) {
		t.Fatalf("leaked InheritFile.Chown = %v, want stale-run error", err)
	}
	_ = leakedInh.Close()
}

func TestDSTChownAndDACDurabilityAndExplore(t *testing.T) {
	for _, tear := range []bool{false, true} {
		simulation.RunWith(1, simulation.Options{CrashTear: tear}, func() {
			simulation.Host("node", func() {
				dir, err := os.Open("/tmp")
				if err != nil {
					t.Fatal(err)
				}
				f, err := os.OpenFile("/tmp/suid", os.O_CREATE|os.O_RDWR, os.ModeSetuid|os.ModeSetgid|0o755)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.Write([]byte("payload")); err != nil {
					t.Fatal(err)
				}
				if err := f.Sync(); err != nil {
					t.Fatal(err)
				}
				if err := dir.Sync(); err != nil {
					t.Fatal(err)
				}
				dir.Close()

				// Non-no-op Chown drops S_ISUID|S_ISGID in live state ONLY;
				// fdatasync commits data without metadata, so CrashHost restores 06755!
				if err := os.Chown("/tmp/suid", 7777, 7777); err != nil {
					t.Fatal(err)
				}
				_, _, _, _, liveMode, syncedMode, ok := os.DSTFSNodeState("/tmp/suid")
				if !ok || liveMode != 0o755 || syncedMode != (os.ModeSetuid|os.ModeSetgid|0o755) {
					t.Fatalf("after unsynced Chown: live=%04o synced=%04o", liveMode, syncedMode)
				}
				if err := syscall.Fdatasync(int(f.Fd())); err != nil {
					t.Fatal(err)
				}
				f.Close()
			})

			simulation.CrashHost("node")

			simulation.Host("node", func() {
				// Mkfs ownership and pre-Chown syncedMode survive CrashHost.
				for _, p := range []string{"/", "/tmp", "/dev", "/dev/null", "/tmp/suid"} {
					fi, err := os.Stat(p)
					if err != nil {
						t.Fatalf("post-crash1 Stat(%q): %v", p, err)
					}
					st := fi.Sys().(*syscall.Stat_t)
					if st.Uid != 7777 || st.Gid != 7777 {
						t.Fatalf("post-crash1 %q uid:gid = %d:%d", p, st.Uid, st.Gid)
					}
				}
				fi, err := os.Stat("/tmp/suid")
				if err != nil {
					t.Fatal(err)
				}
				if want := os.ModeSetuid | os.ModeSetgid | 0o755; fi.Mode() != want {
					t.Fatalf("post-crash1 /tmp/suid mode = %04o, want %04o", fi.Mode(), want)
				}

				// Now Chown + full File.Sync commits the stripped mode durably.
				f, err := os.OpenFile("/tmp/suid", os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := f.Chown(7777, 7777); err != nil {
					t.Fatal(err)
				}
				if err := f.Sync(); err != nil {
					t.Fatal(err)
				}
				f.Close()
			})

			simulation.CrashHost("node")

			simulation.Host("node", func() {
				fi, err := os.Stat("/tmp/suid")
				if err != nil {
					t.Fatal(err)
				}
				if fi.Mode() != 0o755 {
					t.Fatalf("post-crash2 /tmp/suid mode = %04o, want 0755", fi.Mode())
				}
			})
		})
	}

	// Dual-alias CrashHost recovery: unlinking one recovered alias dentry marks
	// that alias dead (Root.Rename, Root.Link, and dead-cwd os.Rename into it
	// must fail ENOENT even when oldNode/newNode exist through the surviving
	// sibling alias, preserving live child dentry parent chains and Getwd).
	simulation.Run(99, func() {
		syncDir := func(p string) {
			d, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.Sync(); err != nil {
				d.Close()
				t.Fatal(err)
			}
			d.Close()
		}
		simulation.Host("dual", func() {
			if err := os.MkdirAll("/da/a/empty", 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll("/da/b", 0o700); err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{"/da/a/empty", "/da/a", "/da/b", "/da", "/"} {
				syncDir(d)
			}
			if err := os.Rename("/da/a/empty", "/da/b/empty"); err != nil {
				t.Fatal(err)
			}
			syncDir("/da/b")
		})
		simulation.CrashHost("dual")
		simulation.Host("dual", func() {
			deadAliasRoot, err := os.OpenRoot("/da/a/empty")
			if err != nil {
				t.Fatal(err)
			}
			defer deadAliasRoot.Close()
			if err := os.Chdir("/da/a/empty"); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove("/da/a/empty"); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll("/da/b/empty/dir/sub", 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/da/b/empty/src", []byte("src"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/da/b/empty/existing", []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			// Dead cwd (/da/a/empty) os.Rename into missing or existing name fails ENOENT.
			if err := os.Rename("/da/b/empty/src", "moved_dead_cwd"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("dead-cwd Rename new target = %v, want ENOENT", err)
			}
			if err := os.Rename("/da/b/empty/src", "existing"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("dead-cwd Rename existing target = %v, want ENOENT", err)
			}
			// Dead Root (/da/a/empty) Link and Rename fail ENOENT without poisoning /da/b/empty dentries.
			var le *os.LinkError
			if err := deadAliasRoot.Link("src", "newlink"); !errors.Is(err, syscall.ENOENT) || !errors.As(err, &le) || le.Op != "linkat" {
				t.Fatalf("deadAliasRoot.Link = %v, want linkat ENOENT", err)
			}
			if err := deadAliasRoot.Rename("dir/sub", "moved_sub"); !errors.Is(err, syscall.ENOENT) || !errors.As(err, &le) || le.Op != "renameat" {
				t.Fatalf("deadAliasRoot.Rename(dir/sub -> moved_sub) = %v, want renameat ENOENT", err)
			}
			if err := deadAliasRoot.Rename("src", "existing"); !errors.Is(err, syscall.ENOENT) || !errors.As(err, &le) || le.Op != "renameat" {
				t.Fatalf("deadAliasRoot.Rename(src -> existing) = %v, want renameat ENOENT", err)
			}
			if err := os.Chdir("/da/b/empty/dir/sub"); err != nil {
				t.Fatalf("Chdir surviving /da/b/empty/dir/sub: %v", err)
			}
			if wd, err := os.Getwd(); err != nil || wd != "/da/b/empty/dir/sub" {
				t.Fatalf("Getwd() in surviving alias subtree = %q, %v; want /da/b/empty/dir/sub", wd, err)
			}
			if got, err := os.ReadFile("/da/b/empty/existing"); err != nil || string(got) != "keep" {
				t.Fatalf("surviving /da/b/empty/existing = %q, %v; want keep", got, err)
			}
		})
	})

	// ExploreTest (DPOR): concurrent directory DAC restriction vs file creation
	// + Chown across two simulated processes must explore BOTH interleavings
	// (OpenFile before Chmod -> created; Chmod 0500 before OpenFile -> EACCES).
	var sawCreated, sawDenied atomic.Bool
	simulation.ExploreTest(t, 1, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/gate", 0o700); err != nil {
			return err
		}
		var err1, err2 error
		go func() {
			simulation.Process("chmodder", func() {
				err1 = os.Chmod("/gate", 0o500)
			})
		}()
		go func() {
			simulation.Process("creator", func() {
				f, err := os.OpenFile("/gate/entry", os.O_CREATE|os.O_RDWR, os.ModeSetuid|0o600)
				if err != nil {
					if !errors.Is(err, syscall.EACCES) {
						err2 = err
						return
					}
					sawDenied.Store(true)
					return
				}
				defer f.Close()
				if err := f.Chown(7777, 7777); err != nil {
					err2 = err
					return
				}
				fi, err := f.Stat()
				if err != nil {
					err2 = err
					return
				}
				st := fi.Sys().(*syscall.Stat_t)
				if fi.Mode() != 0o600 || st.Uid != 7777 || st.Gid != 7777 {
					err2 = os.ErrInvalid
					return
				}
				sawCreated.Store(true)
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !sawCreated.Load() || !sawDenied.Load() {
		t.Fatalf("DPOR did not explore both Chmod(0500) vs OpenFile(O_CREATE) orders: created=%v denied=%v", sawCreated.Load(), sawDenied.Load())
	}

	// Open-handle (*File).Chmod vs (*File).Chdir (zero namespace ops!) and
	// open-handle (*File).Chmod vs path OpenFile(O_CREATE) must BOTH conflict on
	// the shared VFS node under DPOR.
	var fchdirOK, fchdirDenied atomic.Bool
	simulation.ExploreTest(t, 2, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/hdir", 0o700); err != nil {
			return err
		}
		// Leave pre-opened setup handles for per-episode run teardown rather than
		// deferring Close after synctest.Wait(): synctest.Wait() adds no DPOR HB
		// edge to the coordinator, so post-wait Close calls would conflict with
		// both workers and explore alternate worker orders even if the shared-node
		// coarse conflict under test were missing.
		h1, err := os.Open("/hdir")
		if err != nil {
			return err
		}
		h2, err := os.Open("/hdir")
		if err != nil {
			return err
		}

		var err1, err2 error
		go func() {
			simulation.Process("fchmod", func() {
				err1 = h1.Chmod(0o400)
			})
		}()
		go func() {
			simulation.Process("fchdir", func() {
				err := h2.Chdir()
				if err == nil {
					fchdirOK.Store(true)
					return
				}
				if errors.Is(err, syscall.EACCES) {
					fchdirDenied.Store(true)
					return
				}
				err2 = err
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !fchdirOK.Load() || !fchdirDenied.Load() {
		t.Fatalf("DPOR did not explore both (*File).Chmod(0400) vs (*File).Chdir orders: ok=%v denied=%v", fchdirOK.Load(), fchdirDenied.Load())
	}

	var handleChmodCreated, handleChmodDenied atomic.Bool
	simulation.ExploreTest(t, 3, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/hgate", 0o700); err != nil {
			return err
		}
		dirH, err := os.Open("/hgate")
		if err != nil {
			return err
		}

		var err1, err2 error
		go func() {
			simulation.Process("fchmod", func() {
				err1 = dirH.Chmod(0o500)
			})
		}()
		go func() {
			simulation.Process("open-create", func() {
				f, err := os.OpenFile("/hgate/item", os.O_CREATE|os.O_WRONLY, 0o600)
				if err == nil {
					f.Close()
					handleChmodCreated.Store(true)
					return
				}
				if errors.Is(err, syscall.EACCES) {
					handleChmodDenied.Store(true)
					return
				}
				err2 = err
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !handleChmodCreated.Load() || !handleChmodDenied.Load() {
		t.Fatalf("DPOR did not explore both (*File).Chmod(0500) vs OpenFile(O_CREATE) orders: created=%v denied=%v", handleChmodCreated.Load(), handleChmodDenied.Load())
	}

	// /dev/null handle Chmod(0000) vs os.Open(os.DevNull) must conflict on the
	// character-device inode under DPOR.
	var dnOpenOK, dnOpenDenied atomic.Bool
	simulation.ExploreTest(t, 4, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		dnH, err := os.Open(os.DevNull)
		if err != nil {
			return err
		}

		var err1, err2 error
		go func() {
			simulation.Process("devnull-fchmod", func() {
				err1 = dnH.Chmod(0o000)
			})
		}()
		go func() {
			simulation.Process("devnull-open", func() {
				f, err := os.Open(os.DevNull)
				if err == nil {
					f.Close()
					dnOpenOK.Store(true)
					return
				}
				if errors.Is(err, syscall.EACCES) {
					dnOpenDenied.Store(true)
					return
				}
				err2 = err
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !dnOpenOK.Load() || !dnOpenDenied.Load() {
		t.Fatalf("DPOR did not explore both /dev/null (*File).Chmod(0000) vs Open orders: ok=%v denied=%v", dnOpenOK.Load(), dnOpenDenied.Load())
	}

	// (*File).Chown(7777, 7777) stripping S_ISUID on /rdir/f vs directory
	// handle ReadDir(-1) inspecting DirEntry.Info() Mode & Stat_t.Mode must
	// conflict on the child VFS node under DPOR.
	var rdSawSetuid, rdSawStripped atomic.Bool
	simulation.ExploreTest(t, 5, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/rdir", 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile("/rdir/f", os.O_CREATE|os.O_RDWR, 0o700)
		if err != nil {
			return err
		}
		if err := f.Chmod(os.ModeSetuid | 0o700); err != nil {
			return err
		}
		dirH, err := os.Open("/rdir")
		if err != nil {
			return err
		}

		var err1, err2 error
		go func() {
			simulation.Process("fchown-strip", func() {
				err1 = f.Chown(7777, 7777)
			})
		}()
		go func() {
			simulation.Process("readdir-info", func() {
				ents, err := dirH.ReadDir(-1)
				if err != nil {
					err2 = err
					return
				}
				if len(ents) != 1 {
					err2 = os.ErrInvalid
					return
				}
				info, err := ents[0].Info()
				if err != nil {
					err2 = err
					return
				}
				st := info.Sys().(*syscall.Stat_t)
				if info.Mode()&os.ModeSetuid != 0 {
					if st.Mode&syscall.S_ISUID == 0 {
						err2 = os.ErrInvalid
						return
					}
					rdSawSetuid.Store(true)
				} else {
					if st.Mode&syscall.S_ISUID != 0 {
						err2 = os.ErrInvalid
						return
					}
					rdSawStripped.Store(true)
				}
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !rdSawSetuid.Load() || !rdSawStripped.Load() {
		t.Fatalf("DPOR did not explore both (*File).Chown(S_ISUID strip) vs (*File).ReadDir orders: setuid=%v stripped=%v", rdSawSetuid.Load(), rdSawStripped.Load())
	}

	// Open-handle (*File).Stat() Sys().(*Stat_t).Nlink vs os.Link must conflict
	// on the target VFS node under DPOR.
	var statSawNlink1, statSawNlink2 atomic.Bool
	simulation.ExploreTest(t, 6, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/lnk", 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile("/lnk/a", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}

		var err1, err2 error
		go func() {
			simulation.Process("link-peer", func() {
				err1 = os.Link("/lnk/a", "/lnk/b")
			})
		}()
		go func() {
			simulation.Process("fstat-peer", func() {
				fi, err := f.Stat()
				if err != nil {
					err2 = err
					return
				}
				switch fi.Sys().(*syscall.Stat_t).Nlink {
				case 1:
					statSawNlink1.Store(true)
				case 2:
					statSawNlink2.Store(true)
				default:
					err2 = os.ErrInvalid
				}
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !statSawNlink1.Load() || !statSawNlink2.Load() {
		t.Fatalf("DPOR did not explore both (*File).Stat().Nlink vs os.Link orders: nlink1=%v nlink2=%v", statSawNlink1.Load(), statSawNlink2.Load())
	}

	// Open directory handle (*File).Stat().ModTime() vs child creation must
	// conflict on the parent directory VFS node under DPOR.
	var dirSawOldMtime, dirSawNewMtime atomic.Bool
	simulation.ExploreTest(t, 7, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/mdir", 0o700); err != nil {
			return err
		}
		dirH, err := os.Open("/mdir")
		if err != nil {
			return err
		}
		initFI, err := dirH.Stat()
		if err != nil {
			return err
		}
		initMtime := initFI.ModTime()
		time.Sleep(10 * time.Millisecond)

		var err1, err2 error
		go func() {
			simulation.Process("create-child", func() {
				f, err := os.OpenFile("/mdir/child", os.O_CREATE|os.O_WRONLY, 0o600)
				if err == nil {
					f.Close()
				}
				err1 = err
			})
		}()
		go func() {
			simulation.Process("dir-fstat", func() {
				fi, err := dirH.Stat()
				if err != nil {
					err2 = err
					return
				}
				if fi.ModTime().Equal(initMtime) {
					dirSawOldMtime.Store(true)
				} else if fi.ModTime().After(initMtime) {
					dirSawNewMtime.Store(true)
				} else {
					err2 = os.ErrInvalid
				}
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !dirSawOldMtime.Load() || !dirSawNewMtime.Load() {
		t.Fatalf("DPOR did not explore both dir (*File).Stat().ModTime() vs OpenFile(O_CREATE) orders: old=%v new=%v", dirSawOldMtime.Load(), dirSawNewMtime.Load())
	}

	// Open-handle (*File).Stat() Sys().(*Stat_t).Nlink vs os.Remove must
	// conflict on the unlinked VFS node under DPOR (Nlink 1 vs 0).
	var statSawUnlink1, statSawUnlink0 atomic.Bool
	simulation.ExploreTest(t, 8, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/unlnk", 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile("/unlnk/a", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}

		var err1, err2 error
		go func() {
			simulation.Process("remove-peer", func() {
				err1 = os.Remove("/unlnk/a")
			})
		}()
		go func() {
			simulation.Process("fstat-unlink-peer", func() {
				fi, err := f.Stat()
				if err != nil {
					err2 = err
					return
				}
				switch fi.Sys().(*syscall.Stat_t).Nlink {
				case 1:
					statSawUnlink1.Store(true)
				case 0:
					statSawUnlink0.Store(true)
				default:
					err2 = os.ErrInvalid
				}
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !statSawUnlink1.Load() || !statSawUnlink0.Load() {
		t.Fatalf("DPOR did not explore both (*File).Stat().Nlink vs os.Remove orders: nlink1=%v nlink0=%v", statSawUnlink1.Load(), statSawUnlink0.Load())
	}

	// (*File).Chmod(0400) vs (*File).Readdir(-1) on a non-empty directory must
	// conflict on the directory VFS node under DPOR (succeeding vs fstatat EACCES).
	var readdirOK, readdirDenied atomic.Bool
	simulation.ExploreTest(t, 9, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.Mkdir("/rddpor", 0o700); err != nil {
			return err
		}
		if err := os.WriteFile("/rddpor/f", []byte("x"), 0o600); err != nil {
			return err
		}
		hChmod, err := os.Open("/rddpor")
		if err != nil {
			return err
		}
		hList, err := os.Open("/rddpor")
		if err != nil {
			return err
		}

		var err1, err2 error
		go func() {
			simulation.Process("dir-fchmod-400", func() {
				err1 = hChmod.Chmod(0o400)
			})
		}()
		go func() {
			simulation.Process("dir-readdir-fi", func() {
				fis, err := hList.Readdir(-1)
				if err == nil {
					if len(fis) != 1 {
						err2 = os.ErrInvalid
						return
					}
					readdirOK.Store(true)
					return
				}
				var pe *os.PathError
				if errors.Is(err, syscall.EACCES) && errors.As(err, &pe) && pe.Op == "fstatat" {
					readdirDenied.Store(true)
					return
				}
				err2 = err
			})
		}()
		synctest.Wait()
		if err1 != nil {
			return err1
		}
		return err2
	})
	if !readdirOK.Load() || !readdirDenied.Load() {
		t.Fatalf("DPOR did not explore both (*File).Chmod(0400) vs (*File).Readdir(-1) orders: ok=%v denied=%v", readdirOK.Load(), readdirDenied.Load())
	}
}
