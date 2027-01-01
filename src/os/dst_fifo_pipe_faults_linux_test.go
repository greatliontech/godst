// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

func TestDSTPipeRawTrapAndEMFILEFaultMatrix(t *testing.T) {
	const maxVirtFD = testVirtualFDBase + testVirtualFDCount

	simulation.Run(4, func() {
		simulation.Host("h", func() {
			// Paired validControl vs singleFaultControl across SYS_PIPE2 and dstSysPipe
			// via both RawSyscall6 and Syscall6.
			var validPair [2]int32
			if _, _, e := syscall.RawSyscall6(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&validPair)), syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0, 0, 0, 0); e != 0 {
				t.Fatalf("valid RawSyscall6(SYS_PIPE2): %v", e)
			}
			_ = syscall.Close(int(validPair[0]))
			_ = syscall.Close(int(validPair[1]))

			if _, _, e := syscall.Syscall6(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&validPair)), 0, 0, 0, 0, 0); e != 0 {
				t.Fatalf("valid Syscall6(SYS_PIPE2, 0): %v", e)
			}
			_ = syscall.Close(int(validPair[0]))
			_ = syscall.Close(int(validPair[1]))

			// Fault 1: unknown flags on SYS_PIPE2 return EINVAL ahead of NULL pointer EFAULT.
			if _, _, e := syscall.RawSyscall6(syscall.SYS_PIPE2, 0, 0x400000, 0, 0, 0, 0); e != syscall.EINVAL {
				t.Fatalf("RawSyscall6(SYS_PIPE2, NULL, badFlags) = %v, want EINVAL", e)
			}
			if _, _, e := syscall.Syscall6(syscall.SYS_PIPE2, 0, 0x1000, 0, 0, 0, 0); e != syscall.EINVAL {
				t.Fatalf("Syscall6(SYS_PIPE2, NULL, badFlags) = %v, want EINVAL", e)
			}

			// Fault 2: NULL pointer with valid flags returns EFAULT.
			if _, _, e := syscall.RawSyscall6(syscall.SYS_PIPE2, 0, syscall.O_CLOEXEC, 0, 0, 0, 0); e != syscall.EFAULT {
				t.Fatalf("RawSyscall6(SYS_PIPE2, NULL, O_CLOEXEC) = %v, want EFAULT", e)
			}
			if _, _, e := syscall.Syscall6(syscall.SYS_PIPE2, 0, 0, 0, 0, 0, 0); e != syscall.EFAULT {
				t.Fatalf("Syscall6(SYS_PIPE2, NULL, 0) = %v, want EFAULT", e)
			}

			// Fault 3: unmodeled Linux packet-mode (O_DIRECT) and notification (O_EXCL == 0x80)
			// flags fail closed into loud syscall refusal on both RawSyscall6 and Syscall6.
			assertRawFencePanic(t, "RawSyscall6(SYS_PIPE2, O_DIRECT)", func() {
				_, _, _ = syscall.RawSyscall6(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&validPair)), syscall.O_DIRECT, 0, 0, 0, 0)
			})
			assertRawFencePanic(t, "Syscall6(SYS_PIPE2, O_EXCL)", func() {
				_, _, _ = syscall.Syscall6(syscall.SYS_PIPE2, uintptr(unsafe.Pointer(&validPair)), syscall.O_EXCL, 0, 0, 0, 0)
			})

			if pipeTrap := testSysPipeNum(); pipeTrap != ^uintptr(0) {
				if _, _, e := syscall.RawSyscall(pipeTrap, uintptr(unsafe.Pointer(&validPair)), 0x400000, 0); e != 0 {
					t.Fatalf("valid RawSyscall(SYS_PIPE) ignores second arg: %v", e)
				}
				_ = syscall.Close(int(validPair[0]))
				_ = syscall.Close(int(validPair[1]))
				if _, _, e := syscall.RawSyscall(pipeTrap, 0, 0, 0); e != syscall.EFAULT {
					t.Fatalf("RawSyscall(SYS_PIPE, NULL) = %v, want EFAULT", e)
				}
				if _, _, e := syscall.Syscall(pipeTrap, 0, 0, 0); e != syscall.EFAULT {
					t.Fatalf("Syscall(SYS_PIPE, NULL) = %v, want EFAULT", e)
				}
			}

			// Paired EMFILE boundary controls: 2 slots free (valid), 1 slot free (abort first
			// reserved slot cleanly without leaking it), and 0 slots free (fail immediately).
			simulation.Process("pipe_emfile", func() {
				anchor, err := os.Open("/dev/null")
				if err != nil {
					t.Fatalf("Open anchor /dev/null: %v", err)
				}
				defer anchor.Close()

				prev := os.DSTSetCurrentProcLowestFreeFD(maxVirtFD - 2)
				defer os.DSTSetCurrentProcLowestFreeFD(prev)

				r, w, err := os.Pipe()
				if err != nil {
					t.Fatalf("os.Pipe with 2 free slots: %v", err)
				}
				_ = r.Close()
				_ = w.Close()

				os.DSTSetCurrentProcLowestFreeFD(maxVirtFD - 1)
				_, _, err = os.Pipe()
				var sysErr *os.SyscallError
				if !errors.As(err, &sysErr) || sysErr.Syscall != "pipe2" || !errors.Is(err, syscall.EMFILE) {
					t.Fatalf("os.Pipe with 1 free slot = %T(%v), want *SyscallError(pipe2, EMFILE)", err, err)
				}
				var fds [2]int
				if perr := syscall.Pipe2(fds[:], syscall.O_CLOEXEC); !errors.Is(perr, syscall.EMFILE) {
					t.Fatalf("syscall.Pipe2 with 1 free slot = %v, want EMFILE", perr)
				}
				// Prove the aborted first slot was released back to the table.
				lastF, err := os.Open("/dev/null")
				if err != nil {
					t.Fatalf("Open(/dev/null) into remaining single slot after failed pipe2: %v", err)
				}
				// Now 0 free slots remain.
				if _, _, err := os.Pipe(); !errors.Is(err, syscall.EMFILE) {
					t.Fatalf("os.Pipe with 0 free slots = %v, want EMFILE", err)
				}
				if perr := syscall.Pipe2(fds[:], 0); !errors.Is(perr, syscall.EMFILE) {
					t.Fatalf("syscall.Pipe2 with 0 free slots = %v, want EMFILE", perr)
				}
				_ = lastF.Close()
			})
		})
	})
}

func TestDSTFIFOOpenAndAnonPipeReopenFaultMatrix(t *testing.T) {
	simulation.Run(5, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/fmat", 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			fifoPath := "/tmp/fmat/f"
			if err := syscall.Mknod(fifoPath, syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatalf("Mknod: %v", err)
			}
			if err := os.Symlink("f", "/tmp/fmat/sym_f"); err != nil {
				t.Fatalf("Symlink: %v", err)
			}
			rt, err := os.OpenRoot("/tmp/fmat")
			if err != nil {
				t.Fatalf("OpenRoot: %v", err)
			}
			defer rt.Close()

			// Named FIFO paired valid/fault open controls across OpenFile, Root.OpenFile, openat, openat2.
			if _, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("OpenFile(WO|NB, 0 readers) = %v, want ENXIO", err)
			}
			if _, err := rt.OpenFile("f", os.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("Root.OpenFile(WO|NB, 0 readers) = %v, want ENXIO", err)
			}
			roValid, err := rt.OpenFile("f", os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("valid Root.OpenFile(RO|NB): %v", err)
			}
			woValid, err := rt.OpenFile("f", os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("valid Root.OpenFile(WO|NB with reader): %v", err)
			}
			_ = woValid.Close()

			for _, tc := range []struct {
				name string
				rel  string
				flag int
				want error
			}{
				{"acc3", "f", 0x3 | syscall.O_NONBLOCK, syscall.EINVAL},
				{"odirect", "f", os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_DIRECT, syscall.EINVAL},
				{"odir", "f", os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_DIRECTORY, syscall.ENOTDIR},
				{"excl", "f", os.O_RDONLY | syscall.O_NONBLOCK | os.O_CREATE | os.O_EXCL, syscall.EEXIST},
			} {
				if _, err := os.OpenFile("/tmp/fmat/"+tc.rel, tc.flag, 0o600); !errors.Is(err, tc.want) {
					t.Fatalf("OpenFile(%s) = %v, want %v", tc.name, err, tc.want)
				}
				if _, err := rt.OpenFile(tc.rel, tc.flag, 0o600); !errors.Is(err, tc.want) {
					t.Fatalf("Root.OpenFile(%s) = %v, want %v", tc.name, err, tc.want)
				}
			}
			// Unrooted OpenFile with O_NOFOLLOW rejects symlink-to-FIFO with ELOOP, whereas
			// stdlib Root.OpenFile expands O_NOFOLLOW symlinks unless O_CREATE|O_EXCL is set.
			if _, err := os.OpenFile("/tmp/fmat/sym_f", os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0); !errors.Is(err, syscall.ELOOP) {
				t.Fatalf("OpenFile(sym_f, O_NOFOLLOW) = %v, want ELOOP", err)
			}
			if symF, err := rt.OpenFile("sym_f", os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0); err != nil {
				t.Fatalf("Root.OpenFile(sym_f, O_NOFOLLOW) = %v, want nil", err)
			} else {
				_ = symF.Close()
			}

			// Pipe/FIFO VFD used as dirfd in openat, openat2, and mknodat returns ENOTDIR (or EBADF when closed).
			fifoVFD := int(roValid.Fd())
			if _, err := rawOpenatCall(fifoVFD, mustCStr("child"), syscall.O_RDONLY, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("openat(fifoDirFD, rel) = %v, want ENOTDIR", err)
			}
			if _, err := rawOpenat2Call(fifoVFD, "child", testOpenHow{Flags: syscall.O_RDONLY}); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("openat2(fifoDirFD, rel) = %v, want ENOTDIR", err)
			}
			if err := rawMknodAt(fifoVFD, mustCStr("child"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("mknodat(fifoDirFD, rel) = %v, want ENOTDIR", err)
			}
			_ = roValid.Close()

			verifyAnonPipeMagicLinkAndOPathFaults(t)
		})
	})
}

func verifyAnonPipeMagicLinkAndOPathFaults(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	wVFD := int(w.Fd())
	wLink := fmt.Sprintf("/proc/self/fd/%d", wVFD)

	// Linux fs/fifo.c is_pipe rule: reopening an anonymous pipe O_WRONLY|O_NONBLOCK
	// succeeds WITHOUT ENXIO even when 0 readers remain open!
	_ = r.Close()
	wReopen, err := os.OpenFile(wLink, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("valid anon pipe O_WRONLY|O_NONBLOCK reopen with 0 readers: %v", err)
	}
	_ = wReopen.Close()

	// Single-fault controls on /proc/self/fd/<anon_pipe> reopen and path operations.
	for _, tc := range []struct {
		name string
		path string
		flag int
		want error
	}{
		{"excl", wLink, os.O_WRONLY | os.O_CREATE | os.O_EXCL, syscall.EEXIST},
		{"odir", wLink, os.O_RDONLY | syscall.O_DIRECTORY, syscall.ENOTDIR},
		{"trailing-slash", wLink + "/", os.O_RDONLY, syscall.ENOTDIR},
		{"subpath", wLink + "/sub", os.O_RDONLY, syscall.ENOTDIR},
		{"acc3", wLink, 0x3, syscall.EINVAL},
		{"odirect", wLink, os.O_RDONLY | syscall.O_DIRECT, syscall.EINVAL},
	} {
		if _, err := os.OpenFile(tc.path, tc.flag, 0o600); !errors.Is(err, tc.want) {
			t.Fatalf("anon pipe magic-link OpenFile(%s) = %v, want %v", tc.name, err, tc.want)
		}
	}

	if _, err := rawOpenat2Call(testATFdCwd, wLink, testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveNoXdev}); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("openat2(anon pipe, RESOLVE_NO_XDEV) = %v, want EXDEV", err)
	}
	if _, err := rawOpenat2Call(testATFdCwd, wLink, testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveNoMagiclinks}); !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("openat2(anon pipe, RESOLVE_NO_MAGICLINKS) = %v, want ELOOP", err)
	}

	// DAC faults on anonymous pipe reopen across 0400 and 0200 modes.
	if err := os.Chmod(wLink, 0o400); err != nil {
		t.Fatalf("Chmod(anon pipe, 0400): %v", err)
	}
	if _, err := os.OpenFile(wLink, os.O_WRONLY, 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("OpenFile(anon pipe 0400, O_WRONLY) = %v, want EACCES", err)
	}
	if _, err := os.OpenFile(wLink, os.O_RDONLY|os.O_TRUNC, 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("OpenFile(anon pipe 0400, O_RDONLY|O_TRUNC) = %v, want EACCES", err)
	}
	if err := os.Chmod(wLink, 0o200); err != nil {
		t.Fatalf("Chmod(anon pipe, 0200): %v", err)
	}
	if _, err := os.OpenFile(wLink, os.O_RDONLY, 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("OpenFile(anon pipe 0200, O_RDONLY) = %v, want EACCES", err)
	}
	_ = os.Chmod(wLink, 0o600)

	// Path-level non-dir / special refusals on /proc/self/fd/<anon_pipe>.
	if _, err := os.Readlink(wLink + "/child"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Readlink(anon pipe/child) = %v, want ENOTDIR", err)
	}
	if err := os.Chdir(wLink); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Chdir(anon pipe) = %v, want ENOTDIR", err)
	}
	_, refNonDirErr := os.OpenRoot("/dev/null")
	var refPE, gotPE *os.PathError
	_, gotRootErr := os.OpenRoot(wLink)
	if !errors.As(refNonDirErr, &refPE) || !errors.As(gotRootErr, &gotPE) ||
		gotPE.Op != "open" || gotPE.Path != wLink || gotPE.Err != refPE.Err {
		t.Fatalf("OpenRoot(anon pipe) = %v, want %v", gotRootErr, refNonDirErr)
	}
	// When mode 0000 blocks read DAC on anon pipe, OpenRoot returns EACCES ahead of dstErrNotADirectory.
	_ = os.Chmod(wLink, 0o000)
	if _, err := os.OpenRoot(wLink); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("OpenRoot(anon pipe 0000) = %v, want EACCES", err)
	}
	_ = os.Chmod(wLink, 0o600)
	if err := os.Lchown(wLink, -1, -1); err != nil {
		t.Fatalf("Lchown(anon pipe symlink, -1, -1): %v", err)
	}
	var xbuf [16]byte
	if _, err := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(wLink), 0, mustCStr("security.selinux"), &xbuf[0], 16); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("getxattr(anon pipe, security.*) = %v, want EOPNOTSUPP", err)
	}
	if n, err := rawXattrList(syscall.SYS_LISTXATTR, mustCStr(wLink), 0, &xbuf[0], 16); err != nil || n != 0 {
		t.Fatalf("listxattr(anon pipe) = (%d, %v), want (0, nil)", n, err)
	}
	if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr(wLink), 0, mustCStr("user.k"), &xbuf[0], 1, 0); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("setxattr(anon pipe, user.k) = %v, want EPERM", err)
	}
	if err := rawXattrRemove(syscall.SYS_REMOVEXATTR, mustCStr(wLink), 0, mustCStr("user.k")); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("removexattr(anon pipe, user.k) = %v, want EPERM", err)
	}

	// O_PATH *dstPipeEnd paired valid vs EBADF fault matrix.
	opPipe, err := os.OpenFile(wLink, testOPath, 0)
	if err != nil {
		t.Fatalf("OpenFile(anon pipe, O_PATH): %v", err)
	}
	opFD := int(opPipe.Fd())
	if fi, err := opPipe.Stat(); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("valid opPipe.Stat = (%v, %v), want ModeNamedPipe", fi, err)
	}
	if fl, err := rawFcntlCall(opFD, syscall.F_GETFL, 0); err != nil || fl != testOPath {
		t.Fatalf("valid F_GETFL(opPipe) = (%#x, %v), want %#x", fl, err, testOPath)
	}
	var b2 [2]byte
	// Negative offset on Pread/Pwrite returns EINVAL ahead of O_PATH EBADF.
	if _, err := syscall.Pread(opFD, b2[:], -1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Pread(opPipe, -1) = %v, want EINVAL", err)
	}
	if _, err := syscall.Pwrite(opFD, b2[:], -1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Pwrite(opPipe, -1) = %v, want EINVAL", err)
	}
	// FCHDIR accepts O_PATH descriptors and checks !S_ISDIR -> ENOTDIR.
	if err := opPipe.Chdir(); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("O_PATH anon pipe Chdir = %v, want ENOTDIR", err)
	}
	if err := opPipe.SetDeadline(time.Now()); !errors.Is(err, os.ErrNoDeadline) {
		t.Fatalf("O_PATH anon pipe SetDeadline = %v, want ErrNoDeadline", err)
	}
	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"Read", func() error { _, e := opPipe.Read(b2[:]); return e }},
		{"Write", func() error { _, e := opPipe.Write(b2[:]); return e }},
		{"ReadAt", func() error { _, e := opPipe.ReadAt(b2[:], 0); return e }},
		{"WriteAt", func() error { _, e := opPipe.WriteAt(b2[:], 0); return e }},
		{"Pread0", func() error { _, e := syscall.Pread(opFD, b2[:], 0); return e }},
		{"Pwrite0", func() error { _, e := syscall.Pwrite(opFD, b2[:], 0); return e }},
		{"Seek", func() error { _, e := opPipe.Seek(0, io.SeekStart); return e }},
		{"Chmod", func() error { return opPipe.Chmod(0o600) }},
		{"Chown", func() error { return opPipe.Chown(-1, -1) }},
		{"Truncate", func() error { return opPipe.Truncate(0) }},
		{"Sync", func() error { return opPipe.Sync() }},
		{"Fdatasync", func() error { return syscall.Fdatasync(opFD) }},
		{"Readdirnames", func() error { _, e := opPipe.Readdirnames(1); return e }},
		{"Flock", func() error { return syscall.Flock(opFD, syscall.LOCK_EX|syscall.LOCK_NB) }},
		{"OFDGetlk", func() error {
			return syscall.FcntlFlock(uintptr(opFD), 36, &syscall.Flock_t{Type: syscall.F_WRLCK, Len: 4})
		}},
		{"FSetfl", func() error { _, e := rawFcntlCall(opFD, syscall.F_SETFL, syscall.O_NONBLOCK); return e }},
		{"Fallocate", func() error { return syscall.Fallocate(opFD, 0, 0, 4) }},
		{"Mmap", func() error {
			_, e := syscall.Mmap(opFD, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE)
			return e
		}},
		{"Fsetxattr", func() error {
			return rawXattrSet(syscall.SYS_FSETXATTR, nil, opFD, mustCStr("user.k"), &b2[0], 1, 0)
		}},
	} {
		if got := tc.fn(); !errors.Is(got, syscall.EBADF) {
			t.Fatalf("O_PATH anon pipe %s = %v, want EBADF", tc.name, got)
		}
	}
	rcOP, err := opPipe.SyscallConn()
	if err != nil {
		t.Fatalf("opPipe.SyscallConn: %v", err)
	}
	var opInnerRdErr, opInnerWrErr error
	if err := rcOP.Read(func(fd uintptr) bool { _, opInnerRdErr = syscall.Read(int(fd), b2[:]); return true }); err != nil || !errors.Is(opInnerRdErr, syscall.EBADF) {
		t.Fatalf("O_PATH RawConn.Read(true) = (%v, inner=%v), want (nil, EBADF)", err, opInnerRdErr)
	}
	if err := rcOP.Write(func(fd uintptr) bool { _, opInnerWrErr = syscall.Write(int(fd), b2[:]); return true }); err != nil || !errors.Is(opInnerWrErr, syscall.EBADF) {
		t.Fatalf("O_PATH RawConn.Write(true) = (%v, inner=%v), want (nil, EBADF)", err, opInnerWrErr)
	}
	if err := rcOP.Read(func(uintptr) bool { return false }); !errors.Is(err, os.DSTErrWaitUnsupported) {
		t.Fatalf("O_PATH RawConn.Read(false) = %v, want DSTErrWaitUnsupported", err)
	}
	if err := rcOP.Write(func(uintptr) bool { return false }); !errors.Is(err, os.DSTErrWaitUnsupported) {
		t.Fatalf("O_PATH RawConn.Write(false) = %v, want DSTErrWaitUnsupported", err)
	}
	_ = opPipe.Close()
	_ = w.Close()
}

func TestDSTPipeEndDescriptorOpAndDisconnectedMountFaultMatrix(t *testing.T) {
	var leakedR, leakedW *os.File
	var leakedPreRC syscall.RawConn
	simulation.Run(6, func() {
		simulation.Host("h", func() {
			// 1. Non-pollable os.NewFile EAGAIN + RawConn DSTErrWaitUnsupported + F_SETFL O_ASYNC fence.
			var fds [2]int
			if err := syscall.Pipe2(fds[:], 0); err != nil {
				t.Fatalf("Pipe2(0): %v", err)
			}
			// Turn O_NONBLOCK on AFTER creating blocking descriptors, then adopt into non-pollable os.NewFile:
			// wait, adopt BEFORE setting O_NONBLOCK so nf.pollable == false while pe.nonblock == true!
			nfR := os.NewFile(uintptr(fds[0]), "nonpoll-r")
			nfW := os.NewFile(uintptr(fds[1]), "nonpoll-w")
			if _, err := rawFcntlCall(fds[0], syscall.F_SETFL, syscall.O_NONBLOCK); err != nil {
				t.Fatalf("F_SETFL r: %v", err)
			}
			if _, err := rawFcntlCall(fds[1], syscall.F_SETFL, syscall.O_NONBLOCK); err != nil {
				t.Fatalf("F_SETFL w: %v", err)
			}
			var b4 [4]byte
			if _, err := nfR.Read(b4[:]); !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("non-pollable nfR.Read with O_NONBLOCK = %v, want EAGAIN", err)
			}
			rcNPR, _ := nfR.SyscallConn()
			if err := rcNPR.Read(func(uintptr) bool { return false }); !errors.Is(err, os.DSTErrWaitUnsupported) {
				t.Fatalf("non-pollable RawConn.Read(false) = %v, want DSTErrWaitUnsupported", err)
			}
			rcNPW, _ := nfW.SyscallConn()
			if err := rcNPW.Write(func(uintptr) bool { return false }); !errors.Is(err, os.DSTErrWaitUnsupported) {
				t.Fatalf("non-pollable RawConn.Write(false) = %v, want DSTErrWaitUnsupported", err)
			}
			assertRawFencePanic(t, "F_SETFL(O_ASYNC) on pipe", func() {
				_, _ = rawFcntlCall(fds[0], syscall.F_SETFL, syscall.O_ASYNC)
			})
			_ = nfR.Close()
			_ = nfW.Close()

			// 2. Disconnected backend mount hosting a named S_IFIFO: paired connected vs ENOTCONN controls.
			if err := os.MkdirAll("/tmp/wedged_fifo", 0o755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			disconnected := false
			if err := os.DSTAttachTestBackendMount("/tmp/wedged_fifo", os.DSTTestMountBackendHooks{
				FSType: "fuse.fifo",
				Source: "fifofs",
				Magic:  testFuseMagic,
				Statfs: func() (uint64, uint64, uint64, uint64, uint64, uint64, syscall.Errno) {
					return 4096, 100, 50, 50, 100, 50, 0
				},
				Disconnected: func() bool { return disconnected },
			}); err != nil {
				t.Fatalf("DSTAttachTestBackendMount: %v", err)
			}
			wfPath := "/tmp/wedged_fifo/f"
			if err := syscall.Mknod(wfPath, syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatalf("Mknod on backend mount: %v", err)
			}
			wf, err := os.OpenFile(wfPath, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("OpenFile on connected backend mount: %v", err)
			}
			wfd := int(wf.Fd())
			if _, err := wf.Stat(); err != nil {
				t.Fatalf("valid connected wf.Stat: %v", err)
			}
			verifyDirectSyscallFDWrappersOnPipeAndFIFO(t)

			var preRawConn syscall.RawConn
			disconnected = true
			for _, tc := range []struct {
				name string
				fn   func() error
			}{
				{"Read", func() error { _, e := wf.Read(b4[:]); return e }},
				{"Write", func() error { _, e := wf.Write(b4[:]); return e }},
				{"ZeroRead", func() error { _, e := syscall.Read(wfd, nil); return e }},
				{"ZeroWrite", func() error { _, e := syscall.Write(wfd, nil); return e }},
				{"Chdir", func() error { return wf.Chdir() }},
				{"Stat", func() error { _, e := wf.Stat(); return e }},
				{"Fstatfs", func() error { var s syscall.Statfs_t; return syscall.Fstatfs(wfd, &s) }},
				{"Chmod", func() error { return wf.Chmod(0o640) }},
				{"Chown", func() error { return wf.Chown(-1, -1) }},
				{"Flock", func() error { return syscall.Flock(wfd, syscall.LOCK_EX|syscall.LOCK_NB) }},
				{"OFDSetlk", func() error {
					return syscall.FcntlFlock(uintptr(wfd), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Len: 4})
				}},
				{"FSetfl", func() error { _, e := rawFcntlCall(wfd, syscall.F_SETFL, syscall.O_NONBLOCK); return e }},
				{"Fallocate", func() error { return syscall.Fallocate(wfd, 0, 0, 4) }},
				{"Mmap", func() error {
					_, e := syscall.Mmap(wfd, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE)
					return e
				}},
				{"MknodatDirFD", func() error { return rawMknodAt(wfd, mustCStr("child"), syscall.S_IFIFO|0o600, 0) }},
				{"Flistxattr", func() error {
					_, e := rawXattrList(syscall.SYS_FLISTXATTR, nil, wfd, &b4[0], 4)
					return e
				}},
				{"ProcJumpStat", func() error {
					_, e := os.Stat(fmt.Sprintf("/proc/self/fd/%d", wfd))
					return e
				}},
				{"OpenatDirFD", func() error {
					_, e := rawOpenatCall(wfd, mustCStr("rel"), syscall.O_RDONLY, 0)
					return e
				}},
			} {
				if got := tc.fn(); !errors.Is(got, syscall.ENOTCONN) {
					t.Fatalf("disconnected FIFO %s = %v, want ENOTCONN", tc.name, got)
				}
			}
			_ = wf.Close()
			_ = rawUmount2Call(mustCStr("/tmp/wedged_fifo"), syscall.MNT_DETACH)

			leakedR, leakedW, err = os.Pipe()
			if err != nil {
				t.Fatalf("os.Pipe for post-run leak check: %v", err)
			}
			preRawConn, err = leakedR.SyscallConn()
			if err != nil {
				t.Fatalf("leakedR.SyscallConn inside run: %v", err)
			}
			_ = preRawConn
			leakedPreRC = preRawConn
		})
	})

	// 3. Post-run leaked *dstPipeEnd handles return DSTErrUnsupportedFS across all methods
	// while permitting first Close() -> nil and second Close() -> os.ErrClosed.
	var b2 [2]byte
	for _, tc := range []struct {
		name string
		fn   func() error
	}{
		{"Read", func() error { _, e := leakedR.Read(b2[:]); return e }},
		{"Write", func() error { _, e := leakedW.Write(b2[:]); return e }},
		{"ReadAt", func() error { _, e := leakedR.ReadAt(b2[:], 0); return e }},
		{"WriteAt", func() error { _, e := leakedW.WriteAt(b2[:], 0); return e }},
		{"Seek", func() error { _, e := leakedR.Seek(0, io.SeekStart); return e }},
		{"Truncate", func() error { return leakedW.Truncate(0) }},
		{"Sync", func() error { return leakedW.Sync() }},
		{"Chdir", func() error { return leakedR.Chdir() }},
		{"Readdirnames", func() error { _, e := leakedR.Readdirnames(1); return e }},
		{"Chmod", func() error { return leakedR.Chmod(0o600) }},
		{"Chown", func() error { return leakedR.Chown(-1, -1) }},
		{"Stat", func() error { _, e := leakedR.Stat(); return e }},
		{"SetDeadline", func() error { return leakedR.SetDeadline(time.Now()) }},
		{"SyscallConn", func() error { _, e := leakedR.SyscallConn(); return e }},
		{"PreRawConnControl", func() error { return leakedPreRC.Control(func(uintptr) {}) }},
	} {
		if got := tc.fn(); !errors.Is(got, os.DSTErrUnsupportedFS) {
			t.Fatalf("post-run leaked pipe %s = %v, want DSTErrUnsupportedFS", tc.name, got)
		}
	}
	if got := leakedR.Fd(); got != ^uintptr(0) {
		t.Fatalf("post-run leakedR.Fd() = %d, want ^uintptr(0)", got)
	}
	if got := leakedW.Fd(); got != ^uintptr(0) {
		t.Fatalf("post-run leakedW.Fd() = %d, want ^uintptr(0)", got)
	}
	if err := leakedR.Close(); err != nil {
		t.Fatalf("post-run leakedR first Close = %v, want nil", err)
	}
	if err := leakedR.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("post-run leakedR second Close = %v, want ErrClosed", err)
	}
	if err := leakedW.Close(); err != nil {
		t.Fatalf("post-run leakedW first Close = %v, want nil", err)
	}
}

func verifyDirectSyscallFDWrappersOnPipeAndFIFO(t *testing.T) {
	t.Helper()
	const pipefsMagic = 0x50495045

	var fds [2]int
	if err := syscall.Pipe2(fds[:], syscall.O_NONBLOCK|syscall.O_CLOEXEC); err != nil {
		t.Fatalf("Pipe2: %v", err)
	}
	rfd, wfd := fds[0], fds[1]
	defer syscall.Close(rfd)
	defer syscall.Close(wfd)

	// Zero-length syscall.Read / syscall.Write checks direction ahead of EAGAIN/EPIPE.
	if n, err := syscall.Read(rfd, nil); err != nil || n != 0 {
		t.Fatalf("syscall.Read(rfd, nil) = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := syscall.Read(wfd, nil); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("syscall.Read(wfd, nil) = %v, want EBADF", err)
	}
	if n, err := syscall.Write(wfd, nil); err != nil || n != 0 {
		t.Fatalf("syscall.Write(wfd, nil) = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := syscall.Write(rfd, nil); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("syscall.Write(rfd, nil) = %v, want EBADF", err)
	}

	// Positional, seek, sync, fallocate, mmap, fstat, fstatfs, and f*xattr on non-O_PATH pipe FDs.
	var b4 [4]byte
	if _, err := syscall.Pread(rfd, nil, 0); !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("Pread(rfd, nil, 0) = %v, want ESPIPE", err)
	}
	if _, err := syscall.Pread(rfd, b4[:], -1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Pread(rfd, b, -1) = %v, want EINVAL", err)
	}
	if _, err := syscall.Pread(rfd, b4[:], 0); !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("Pread(rfd, b, 0) = %v, want ESPIPE", err)
	}
	if _, err := syscall.Pwrite(wfd, nil, 0); !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("Pwrite(wfd, nil, 0) = %v, want ESPIPE", err)
	}
	if _, err := syscall.Pwrite(wfd, b4[:], -1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Pwrite(wfd, b, -1) = %v, want EINVAL", err)
	}
	if _, err := syscall.Pwrite(wfd, b4[:], 0); !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("Pwrite(wfd, b, 0) = %v, want ESPIPE", err)
	}
	if _, err := syscall.Seek(rfd, 0, io.SeekStart); !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("Seek(rfd) = %v, want ESPIPE", err)
	}
	if err := syscall.Fsync(wfd); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Fsync(wfd) = %v, want EINVAL", err)
	}
	if err := syscall.Fdatasync(wfd); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Fdatasync(wfd) = %v, want EINVAL", err)
	}
	if err := syscall.Fallocate(wfd, 0, -1, 4); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Fallocate(wfd, off=-1) = %v, want EINVAL", err)
	}
	if err := syscall.Fallocate(wfd, 0x1000, 0, 4); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("Fallocate(wfd, badMode) = %v, want EOPNOTSUPP", err)
	}
	if err := syscall.Fallocate(rfd, 0, 0, 4); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("Fallocate(rfd) = %v, want EBADF", err)
	}
	if err := syscall.Fallocate(wfd, 0, 0, 4); !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("Fallocate(wfd) = %v, want ESPIPE", err)
	}
	if _, err := syscall.Mmap(rfd, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("Mmap(rfd, SHARED|WRITE) = %v, want EACCES", err)
	}
	if _, err := syscall.Mmap(wfd, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("Mmap(wfd, READ) = %v, want EACCES", err)
	}
	if _, err := syscall.Mmap(rfd, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE); !errors.Is(err, syscall.ENODEV) {
		t.Fatalf("Mmap(rfd, PRIVATE|READ) = %v, want ENODEV", err)
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(rfd, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		t.Fatalf("Fstat(rfd) = (%#o, %v), want S_IFIFO", st.Mode, err)
	}
	var stfs syscall.Statfs_t
	if err := syscall.Fstatfs(rfd, &stfs); err != nil || stfs.Type != pipefsMagic {
		t.Fatalf("Fstatfs(rfd) = (%#x, %v), want %#x", stfs.Type, err, pipefsMagic)
	}
	if err := syscall.Fstatfs(rfd, nil); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("Fstatfs(rfd, nil) = %v, want EFAULT", err)
	}
	if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, rfd, mustCStr("user.k"), &b4[0], 1, 0); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("fsetxattr(rfd) = %v, want EPERM", err)
	}
	if _, err := rawXattrGet(syscall.SYS_FGETXATTR, nil, rfd, mustCStr("user.k"), &b4[0], 4); !errors.Is(err, syscall.ENODATA) {
		t.Fatalf("fgetxattr(rfd) = %v, want ENODATA", err)
	}
	if n, err := rawXattrList(syscall.SYS_FLISTXATTR, nil, rfd, &b4[0], 4); err != nil || n != 0 {
		t.Fatalf("flistxattr(rfd) = (%d, %v), want (0, nil)", n, err)
	}

	if _, err := syscall.Mmap(rfd, 0, 4096, syscall.PROT_READ, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Mmap(rfd, flags=0) = %v, want EINVAL", err)
	}
	if _, err := rawFcntlCall(rfd, syscall.F_SETFL, syscall.O_DIRECT); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("F_SETFL(rfd, O_DIRECT) = %v, want EINVAL", err)
	}
	rLink := fmt.Sprintf("/proc/self/fd/%d", rfd)
	if err := syscall.Statfs(rLink, nil); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("Statfs(anonPipe, nil) = %v, want EFAULT", err)
	}
	if err := os.Link(rLink+"/", "/tmp/link_anon_slash"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Link(anonPipe/, dst) = %v, want ENOTDIR", err)
	}
	_ = os.Symlink(rLink, "/tmp/sym_anon_link")
	if err := os.Link("/tmp/sym_anon_link/", "/tmp/link_sym_anon_slash"); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("Link(sym_anonPipe/, dst) = %v, want ENOTDIR", err)
	}
	if rootSlash, rerr := os.OpenRoot("/"); rerr == nil {
		relAnon := fmt.Sprintf("proc/self/fd/%d", rfd)
		if _, e := rootSlash.Stat(relAnon); !errors.Is(e, syscall.ENOENT) {
			t.Fatalf("Root(/).Stat(anonPipe) = %v, want ENOENT (doInRoot readlinkat pipe:[ino])", e)
		}
		if e := rootSlash.Link(relAnon+"/", "tmp/root_link_anon_slash"); !errors.Is(e, os.DSTErrUnsupportedFS) {
			t.Fatalf("Root(/).Link(anonPipe/, dst) = %v, want DSTErrUnsupportedFS", e)
		}
		_ = rootSlash.Close()
	}
	if _, err := os.OpenFile(rLink, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600); !errors.Is(err, syscall.EEXIST) {
		t.Fatalf("OpenFile(anonPipe, O_CREATE|O_EXCL|O_RDWR) = %v, want EEXIST", err)
	}
	if _, err := os.OpenFile(rLink, testOPath|syscall.O_DIRECTORY, 0); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("OpenFile(anonPipe, O_PATH|O_DIRECTORY) = %v, want ENOTDIR", err)
	}
	if err := rawUmount2Call(mustCStr(rLink), 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Umount2(anonPipe) = %v, want EINVAL", err)
	}
	procFDDir, err := os.OpenFile("/proc/self/fd", testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatalf("OpenFile /proc/self/fd: %v", err)
	}
	if _, err := rawOpenat2Call(int(procFDDir.Fd()), fmt.Sprintf("%d", rfd), testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveNoXdev}); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("openat2(procFDDir, anonPipe, RESOLVE_NO_XDEV) = %v, want EXDEV", err)
	}

	// Non-pollable write EAGAIN on full pipe and File.ReadAt/Truncate negative argument checks.
	var blkPair [2]int
	_ = syscall.Pipe2(blkPair[:], syscall.O_CLOEXEC)
	nfBlkW := os.NewFile(uintptr(blkPair[1]), "nonpoll-full-w")
	_, _ = rawFcntlCall(blkPair[1], syscall.F_SETFL, syscall.O_NONBLOCK)
	_, _ = nfBlkW.Write(make([]byte, 65536))
	if _, err := nfBlkW.Write([]byte("x")); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("non-pollable nfBlkW.Write on full pipe = %v, want EAGAIN", err)
	}
	if err := nfBlkW.Truncate(-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("Truncate(-1) = %v, want EINVAL", err)
	}
	_ = syscall.Close(blkPair[0])
	if n, err := syscall.Write(blkPair[1], nil); err != nil || n != 0 {
		t.Fatalf("syscall.Write(wfd, nil) after reader close = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := syscall.Write(blkPair[1], []byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("syscall.Write(wfd, non-empty) after reader close = %v, want EPIPE", err)
	}
	_ = nfBlkW.Close()

	// Also verify Fstat, Fstatfs, Fstatfs(nil), f*xattr, magic-link NO_XDEV/ENOTDIR, and EROFS handle Chmod/Chown on a named VFS FIFO.
	_ = os.MkdirAll("/tmp/ro_fwrap", 0o755)
	_ = rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/ro_fwrap"), mustCStr("tmpfs"), 0, nil)
	defer rawUmount2Call(mustCStr("/tmp/ro_fwrap"), syscall.MNT_DETACH)
	_ = syscall.Mknod("/tmp/ro_fwrap/f", syscall.S_IFIFO|0o600, 0)
	fifoF, err := os.OpenFile("/tmp/ro_fwrap/f", os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("OpenFile /tmp/ro_fwrap/f: %v", err)
	}
	defer fifoF.Close()
	fifoFD := int(fifoF.Fd())
	if _, err := rawOpenat2Call(int(procFDDir.Fd()), fmt.Sprintf("%d", fifoFD), testOpenHow{Flags: syscall.O_RDONLY | syscall.O_NONBLOCK, Resolve: testResolveNoXdev}); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("openat2(procFDDir, fifoFD, RESOLVE_NO_XDEV) = %v, want EXDEV", err)
	}
	_ = procFDDir.Close()
	if _, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d/", fifoFD), os.O_RDONLY|syscall.O_NONBLOCK, 0); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("OpenFile(/proc/self/fd/<fifo>/, O_RDONLY) = %v, want ENOTDIR", err)
	}
	if err := syscall.Fstat(fifoFD, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		t.Fatalf("Fstat(fifoFD) = (%#o, %v), want S_IFIFO", st.Mode, err)
	}
	if err := syscall.Fstatfs(fifoFD, &stfs); err != nil || int64(stfs.Type) != testTmpfsMagic {
		t.Fatalf("Fstatfs(fifoFD) = (%#x, %v), want %#x", stfs.Type, err, testTmpfsMagic)
	}
	if err := syscall.Fstatfs(fifoFD, nil); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("Fstatfs(fifoFD, nil) = %v, want EFAULT", err)
	}
	if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, fifoFD, mustCStr("user.k"), &b4[0], 1, 0); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("fsetxattr(fifoFD) = %v, want EPERM", err)
	}
	if err := rawMountCall(nil, mustCStr("/tmp/ro_fwrap"), nil, testMSRemount|syscall.MS_RDONLY, nil); err != nil {
		t.Fatalf("remount /tmp/ro_fwrap MS_RDONLY: %v", err)
	}
	if err := fifoF.Chmod(0o644); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("fifoF.Chmod on MS_RDONLY = %v, want EROFS", err)
	}
	if err := fifoF.Chown(-1, -1); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("fifoF.Chown on MS_RDONLY = %v, want EROFS", err)
	}
}
