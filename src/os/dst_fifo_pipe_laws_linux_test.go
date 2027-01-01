// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

func testSysPipeNum() uintptr {
	switch runtime.GOARCH {
	case "amd64":
		return 22
	case "386", "arm", "ppc64", "ppc64le", "s390x":
		return 42
	default:
		return ^uintptr(0)
	}
}

func TestDSTRawSyscall6ZeroMorestackAcross8LinuxArches(t *testing.T) {
	arches := []string{
		"amd64",
		"386",
		"arm",
		"arm64",
		"riscv64",
		"ppc64",
		"ppc64le",
		"s390x",
	}
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	workDir, err := os.MkdirTemp("", "dst_item7_objdump_*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(workDir)

	srcPath := filepath.Join(workDir, "main.go")
	const prog = `package main

import (
	"os"
	"syscall"
)

func main() {
	var fds [2]int
	_ = syscall.Pipe(fds[:])
	_ = syscall.Pipe2(fds[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK)
	_, _, _ = syscall.RawSyscall6(syscall.SYS_PIPE2, 0, 0, 0, 0, 0, 0)
	_, _, _ = syscall.Syscall6(syscall.SYS_PIPE2, 0, 0, 0, 0, 0, 0)
	_, _, _ = os.Pipe()
}
`
	if err := os.WriteFile(srcPath, []byte(prog), 0o600); err != nil {
		t.Fatalf("WriteFile main.go: %v", err)
	}

	baseEnv := os.Environ()
	for _, arch := range arches {
		t.Run(arch, func(t *testing.T) {
			binPath := filepath.Join(workDir, "probe_"+arch)
			env := append(append([]string(nil), baseEnv...),
				"GOOS=linux",
				"GOARCH="+arch,
				"CGO_ENABLED=0",
				"GOROOT="+runtime.GOROOT(),
				"GOTOOLCHAIN=local",
			)

			buildCmd := exec.Command(goBin, "build", "-tags", "dst", "-o", binPath, srcPath)
			buildCmd.Env = env
			if out, err := buildCmd.CombinedOutput(); err != nil {
				t.Fatalf("go build -tags dst (%s): %v\n%s", arch, err, out)
			}

			dumpCmd := exec.Command(goBin, "tool", "objdump", "-s", `^syscall\.RawSyscall6$`, binPath)
			dumpCmd.Env = env
			out, err := dumpCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go tool objdump (%s): %v\n%s", arch, err, out)
			}
			if !bytes.Contains(out, []byte("TEXT syscall.RawSyscall6(SB)")) {
				t.Fatalf("objdump (%s) missing syscall.RawSyscall6 disassembly:\n%s", arch, out)
			}
			if bytes.Contains(out, []byte("morestack")) {
				t.Fatalf("syscall.RawSyscall6 (%s) contains runtime.morestack call:\n%s", arch, out)
			}
		})
	}
}

func recursePipeStackGrowth(depth int) error {
	var pad [192]byte
	pad[0] = byte(depth)
	pad[len(pad)-1] = byte(depth >> 1)

	var localRaw [2]int32
	mode := depth % 5
	switch mode {
	case 0:
		var fds [2]int
		if err := syscall.Pipe(fds[:]); err != nil {
			return err
		}
		localRaw = [2]int32{int32(fds[0]), int32(fds[1])}
	case 1:
		var fds [2]int
		if err := syscall.Pipe2(fds[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
			return err
		}
		localRaw = [2]int32{int32(fds[0]), int32(fds[1])}
	case 2:
		_, _, e := syscall.RawSyscall(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&localRaw)), syscall.O_CLOEXEC, 0)
		if e != 0 {
			return e
		}
	case 3:
		_, _, e := syscall.Syscall(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&localRaw)), syscall.O_NONBLOCK, 0)
		if e != 0 {
			return e
		}
	default:
		trap := testSysPipeNum()
		if trap != ^uintptr(0) {
			if depth%2 == 0 {
				_, _, e := syscall.RawSyscall(trap, uintptr(unsafe.Pointer(&localRaw)), 0, 0)
				if e != 0 {
					return e
				}
			} else {
				_, _, e := syscall.Syscall(trap, uintptr(unsafe.Pointer(&localRaw)), 0, 0)
				if e != 0 {
					return e
				}
			}
		} else {
			_, _, e := syscall.RawSyscall(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&localRaw)), 0, 0)
			if e != 0 {
				return e
			}
		}
	}

	rfd, wfd := int(localRaw[0]), int(localRaw[1])
	if rfd < testVirtualFDBase || wfd < testVirtualFDBase || rfd == wfd {
		return fmt.Errorf("depth %d minted invalid vfds (%d, %d)", depth, rfd, wfd)
	}
	msg := [2]byte{pad[0], pad[len(pad)-1]}
	if n, err := syscall.Write(wfd, msg[:]); err != nil || n != 2 {
		return fmt.Errorf("depth %d write: n=%d err=%v", depth, n, err)
	}
	var got [2]byte
	if n, err := syscall.Read(rfd, got[:]); err != nil || n != 2 || got != msg {
		return fmt.Errorf("depth %d read: got=%v n=%d err=%v", depth, got, n, err)
	}
	if err := syscall.Close(rfd); err != nil {
		return err
	}
	if err := syscall.Close(wfd); err != nil {
		return err
	}

	if depth <= 1 {
		return nil
	}
	return recursePipeStackGrowth(depth - 1)
}

func TestDSTPipeStackGrowth512FramesAcrossSyscallSurfaces(t *testing.T) {
	simulation.Run(7, func() {
		simulation.Host("h", func() {
			if err := recursePipeStackGrowth(512); err != nil {
				t.Fatalf("512-frame recursive pipe stack-growth probe failed: %v", err)
			}
		})
	})
}

func TestDSTPipeAndFIFOCrossAPISharedDescriptionLaws(t *testing.T) {
	// Law 1: Pipe creation uses a dedicated per-epoch pipefs inode counter and
	// never perturbs VFS inode numbering on disk.
	var baselineInoB, withPipesInoB uint64
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			_ = os.WriteFile("/tmp/a", []byte("a"), 0o600)
			_ = os.WriteFile("/tmp/b", []byte("b"), 0o600)
			fi, err := os.Stat("/tmp/b")
			if err != nil {
				t.Fatalf("Stat /tmp/b: %v", err)
			}
			baselineInoB = fi.Sys().(*syscall.Stat_t).Ino
		})
	})
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			_ = os.WriteFile("/tmp/a", []byte("a"), 0o600)
			seenPipeIno := make(map[uint64]bool)
			for i := range 6 {
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatalf("os.Pipe %d: %v", i, err)
				}
				rfi, _ := r.Stat()
				wfi, _ := w.Stat()
				rst := rfi.Sys().(*syscall.Stat_t)
				wst := wfi.Sys().(*syscall.Stat_t)
				if rst.Ino != wst.Ino || rst.Dev != wst.Dev || seenPipeIno[rst.Ino] {
					t.Fatalf("pipe %d stat mismatch: r=(%d,%d) w=(%d,%d)", i, rst.Dev, rst.Ino, wst.Dev, wst.Ino)
				}
				seenPipeIno[rst.Ino] = true
				_ = r.Close()
				_ = w.Close()
			}
			_ = os.WriteFile("/tmp/b", []byte("b"), 0o600)
			fi, err := os.Stat("/tmp/b")
			if err != nil {
				t.Fatalf("Stat /tmp/b with pipes: %v", err)
			}
			withPipesInoB = fi.Sys().(*syscall.Stat_t).Ino
		})
	})
	if baselineInoB == 0 || baselineInoB != withPipesInoB {
		t.Fatalf("pipe allocations perturbed VFS inode sequence: baseline=%d withPipes=%d", baselineInoB, withPipesInoB)
	}

	// Law 2: F_GETFL O_LARGEFILE distinction, Fd() vs SyscallConn() nonblock
	// clearing across os.Pipe, os.OpenFile, Root.OpenFile, and os.NewFile, and
	// mtime update law on named FIFOs vs anonymous pipes.
	simulation.Run(2, func() {
		simulation.Host("h", func() {
			verifyPipeAndFIFOFlagsAndModTimeLaws(t)
		})
	})
}

func verifyPipeAndFIFOFlagsAndModTimeLaws(t *testing.T) {
	t.Helper()
	const oLargefile64 = (syscall.O_DIRECTORY/0x10000)*0x8000 +
		(1-syscall.O_DIRECTORY/0x10000)*((syscall.MCL_CURRENT/0x2000)*0x10000+(1-syscall.MCL_CURRENT/0x2000)*0x20000)
	is64 := unsafe.Sizeof(uintptr(0)) == 8

	var rawFds [2]int
	if err := syscall.Pipe2(rawFds[:], syscall.O_NONBLOCK); err != nil {
		t.Fatalf("Pipe2: %v", err)
	}
	flPipeR, err := rawFcntlCall(rawFds[0], syscall.F_GETFL, 0)
	if err != nil {
		t.Fatalf("F_GETFL pipe: %v", err)
	}
	if flPipeR&oLargefile64 != 0 {
		t.Fatalf("pipe2 F_GETFL = %#x unexpectedly carried O_LARGEFILE", flPipeR)
	}
	_ = syscall.Close(rawFds[0])
	_ = syscall.Close(rawFds[1])

	if err := syscall.Mknod("/tmp/law.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
		t.Fatalf("Mknod: %v", err)
	}

	// OpenFile without caller O_NONBLOCK sets runtime nonblock and clears it on Fd().
	// OpenFile with caller O_NONBLOCK keeps O_NONBLOCK across Fd().
	roNB, err := os.OpenFile("/tmp/law.fifo", os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("OpenFile O_RDONLY|O_NONBLOCK: %v", err)
	}
	woBlk, err := os.OpenFile("/tmp/law.fifo", os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("OpenFile O_WRONLY: %v", err)
	}
	rcBlk, err := woBlk.SyscallConn()
	if err != nil {
		t.Fatalf("woBlk.SyscallConn: %v", err)
	}
	var preFDFl int
	_ = rcBlk.Control(func(fd uintptr) {
		preFDFl, _ = rawFcntlCall(int(fd), syscall.F_GETFL, 0)
	})
	if preFDFl&syscall.O_NONBLOCK == 0 {
		t.Fatalf("SyscallConn before Fd() observed F_GETFL=%#x, want O_NONBLOCK set", preFDFl)
	}
	if is64 && preFDFl&oLargefile64 == 0 {
		t.Fatalf("64-bit FIFO OpenFile F_GETFL=%#x missing O_LARGEFILE", preFDFl)
	}
	woVFD := int(woBlk.Fd())
	postFDFl, _ := rawFcntlCall(woVFD, syscall.F_GETFL, 0)
	if postFDFl&syscall.O_NONBLOCK != 0 {
		t.Fatalf("Fd() on blocking-opened FIFO left O_NONBLOCK set: %#x", postFDFl)
	}
	roVFD := int(roNB.Fd())
	roPostFDFl, _ := rawFcntlCall(roVFD, syscall.F_GETFL, 0)
	if roPostFDFl&syscall.O_NONBLOCK == 0 {
		t.Fatalf("Fd() on caller-O_NONBLOCK FIFO cleared O_NONBLOCK: %#x", roPostFDFl)
	}

	// Root.OpenFile follows the exact same caller-O_NONBLOCK vs Fd() law.
	rt, err := os.OpenRoot("/tmp")
	if err != nil {
		t.Fatalf("OpenRoot /tmp: %v", err)
	}
	defer rt.Close()
	rtRWBlk, err := rt.OpenFile("law.fifo", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("Root.OpenFile O_RDWR: %v", err)
	}
	rtVFD := int(rtRWBlk.Fd())
	rtFl, _ := rawFcntlCall(rtVFD, syscall.F_GETFL, 0)
	if rtFl&syscall.O_NONBLOCK != 0 {
		t.Fatalf("Root.OpenFile(O_RDWR).Fd() left O_NONBLOCK set: %#x", rtFl)
	}
	_ = rtRWBlk.Close()

	//ModTime law: >0-byte FIFO writes advance VFS mtime, 0-byte writes do not,
	// and anonymous pipe writes leave pipefs ctime fixed.
	fi0, _ := os.Stat("/tmp/law.fifo")
	t0 := fi0.ModTime()
	time.Sleep(10 * time.Millisecond)
	_, _ = woBlk.Write(nil)
	fiZero, _ := os.Stat("/tmp/law.fifo")
	if !fiZero.ModTime().Equal(t0) {
		t.Fatalf("0-byte FIFO write mutated mtime: got %v, want %v", fiZero.ModTime(), t0)
	}
	_, _ = woBlk.Write([]byte("mt"))
	fiAfter, _ := os.Stat("/tmp/law.fifo")
	if !fiAfter.ModTime().After(t0) {
		t.Fatalf(">0-byte FIFO write did not advance mtime: before=%v after=%v", t0, fiAfter.ModTime())
	}
	_ = roNB.Close()
	_ = woBlk.Close()

	pr, pw, _ := os.Pipe()
	pfi0, _ := pr.Stat()
	pt0 := pfi0.ModTime()
	time.Sleep(10 * time.Millisecond)
	_, _ = pw.Write([]byte("pipe-bytes"))
	pfi1, _ := pr.Stat()
	if !pfi1.ModTime().Equal(pt0) {
		t.Fatalf("anonymous pipe write mutated ctime: got %v, want %v", pfi1.ModTime(), pt0)
	}
	_ = pr.Close()
	_ = pw.Close()
}

func TestDSTPipeAndFIFOProcSelfFDMagicLinkLaws(t *testing.T) {
	simulation.Run(3, func() {
		simulation.Host("h", func() {
			const pipefsMagic = 0x50495045

			// Anonymous pipe magic-link laws: readlink, lstat modes, statfs, reopen, and mutations.
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe: %v", err)
			}
			defer r.Close()
			defer w.Close()
			rLink := fmt.Sprintf("/proc/self/fd/%d", r.Fd())
			wLink := fmt.Sprintf("/proc/self/fd/%d", w.Fd())

			rlR, err := os.Readlink(rLink)
			if err != nil || !strings.HasPrefix(rlR, "pipe:[") || !strings.HasSuffix(rlR, "]") {
				t.Fatalf("Readlink(%s) = (%q, %v), want pipe:[<ino>]", rLink, rlR, err)
			}
			rlW, err := os.Readlink(wLink)
			if err != nil || rlW != rlR {
				t.Fatalf("Readlink(%s) = (%q, %v), want %q", wLink, rlW, err, rlR)
			}

			// Reopen anonymous pipe with O_RDWR and with O_PATH, then verify Lstat tid_fd_mode (0500, 0300, 0700, 0000).
			rwAnon, err := os.OpenFile(rLink, os.O_RDWR, 0)
			if err != nil {
				t.Fatalf("OpenFile(%s, O_RDWR): %v", rLink, err)
			}
			defer rwAnon.Close()
			opAnon, err := os.OpenFile(rLink, testOPath, 0)
			if err != nil {
				t.Fatalf("OpenFile(%s, O_PATH): %v", rLink, err)
			}
			defer opAnon.Close()
			opLink := fmt.Sprintf("/proc/self/fd/%d", opAnon.Fd())
			if rlOP, err := os.Readlink(opLink); err != nil || rlOP != rlR {
				t.Fatalf("Readlink(anon O_PATH) = (%q, %v), want %q", rlOP, err, rlR)
			}

			for _, tc := range []struct {
				link string
				want os.FileMode
			}{
				{rLink, 0o500},
				{wLink, 0o300},
				{fmt.Sprintf("/proc/self/fd/%d", rwAnon.Fd()), 0o700},
				{opLink, 0o000},
			} {
				lfi, err := os.Lstat(tc.link)
				if err != nil || lfi.Mode()&os.ModeSymlink == 0 || lfi.Mode().Perm() != tc.want {
					t.Fatalf("Lstat(%s) = (%v, %v), want ModeSymlink|%04o", tc.link, lfi, err, tc.want)
				}
			}

			var stfs syscall.Statfs_t
			if err := syscall.Statfs(opLink, &stfs); err != nil || stfs.Type != pipefsMagic {
				t.Fatalf("Statfs(anon O_PATH magic link) = (%#x, %v), want %#x", stfs.Type, err, pipefsMagic)
			}
			verifyAnonPipePathWrapperLaws(t, r, rLink)

			// Named FIFO magic-link laws across rename, hardlink, and unlink.
			if err := os.MkdirAll("/tmp/ml", 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := syscall.Mknod("/tmp/ml/f", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatalf("Mknod: %v", err)
			}
			fifoR, err := os.OpenFile("/tmp/ml/f", os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("OpenFile FIFO: %v", err)
			}
			defer fifoR.Close()
			fifoLink := fmt.Sprintf("/proc/self/fd/%d", fifoR.Fd())
			if rl, err := os.Readlink(fifoLink); err != nil || rl != "/tmp/ml/f" {
				t.Fatalf("Readlink(linked FIFO) = (%q, %v), want /tmp/ml/f", rl, err)
			}
			if err := os.Rename("/tmp/ml/f", "/tmp/ml/moved"); err != nil {
				t.Fatalf("Rename FIFO: %v", err)
			}
			if rl, err := os.Readlink(fifoLink); err != nil || rl != "/tmp/ml/moved" {
				t.Fatalf("Readlink(renamed FIFO) = (%q, %v), want /tmp/ml/moved", rl, err)
			}
			if err := os.Remove("/tmp/ml/moved"); err != nil {
				t.Fatalf("Remove FIFO: %v", err)
			}
			if rl, err := os.Readlink(fifoLink); err != nil || rl != "/tmp/ml/moved (deleted)" {
				t.Fatalf("Readlink(unlinked FIFO) = (%q, %v), want '/tmp/ml/moved (deleted)'", rl, err)
			}
			reopenW, err := os.OpenFile(fifoLink, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("reopen unlinked FIFO writer via %s: %v", fifoLink, err)
			}
			if _, err := reopenW.Write([]byte("still-connected")); err != nil {
				t.Fatalf("Write unlinked FIFO: %v", err)
			}
			_ = reopenW.Close()
			got, err := io.ReadAll(fifoR)
			if err != nil || string(got) != "still-connected" {
				t.Fatalf("ReadAll unlinked FIFO = (%q, %v), want still-connected", got, err)
			}
			if err := os.Truncate(fifoLink, 0); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Truncate(FIFO magic link) = %v, want EINVAL", err)
			}
		})
	})
}

func verifyAnonPipePathWrapperLaws(t *testing.T, r *os.File, rLink string) {
	t.Helper()
	pfi, err := os.Stat(rLink)
	if err != nil || pfi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("Stat(%s) = (%v, %v), want ModeNamedPipe", rLink, pfi, err)
	}
	rfi, _ := r.Stat()
	if !os.SameFile(pfi, rfi) {
		t.Fatalf("Stat(%s) and r.Stat() are not SameFile", rLink)
	}
	if err := os.Truncate(rLink, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Truncate(%s) = %v, want EINVAL", rLink, err)
	}
	if err := os.Chmod(rLink, os.ModeSetuid|os.ModeSetgid|0o610); err != nil {
		t.Fatalf("Chmod(%s): %v", rLink, err)
	}
	if err := os.Chown(rLink, -1, -1); err != nil {
		t.Fatalf("Chown(%s, -1, -1): %v", rLink, err)
	}
	if err := os.Chown(rLink, 9999, 9999); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("Chown(%s, 9999, 9999) = %v, want EPERM", rLink, err)
	}
	_ = os.Chmod(rLink, 0o600)
	fixedT := time.Unix(1700000999, 0)
	if err := os.Chtimes(rLink, fixedT, fixedT); err != nil {
		t.Fatalf("Chtimes(%s): %v", rLink, err)
	}
	if afterFI, err := os.Stat(rLink); err != nil || afterFI.ModTime().Unix() != fixedT.Unix() {
		t.Fatalf("Stat(%s) after Chtimes = (%v, %v), want unix %d", rLink, afterFI, err, fixedT.Unix())
	}
	if err := os.RemoveAll(rLink + "/sub"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("RemoveAll(%s/sub) = %v, want ENOTDIR", rLink, err)
	}
	// Symlink chained to /proc/self/fd/<anon_pipe> followed by trailing slash in Readlink resolves to anonPipe -> EINVAL.
	_ = os.Symlink(rLink, "/tmp/sym_to_anon_pipe")
	if _, err := os.Readlink("/tmp/sym_to_anon_pipe/"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Readlink(/tmp/sym_to_anon_pipe/) = %v, want ENOTDIR", err)
	}
	_ = os.Remove("/tmp/sym_to_anon_pipe")
}
