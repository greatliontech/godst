// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"errors"
	"fmt"
	"internal/poll"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

func assertRawFencePanic(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("%s: did not panic at raw syscall fence", label)
		}
		if !strings.Contains(fmt.Sprint(r), "unsupported under deterministic simulation") {
			t.Fatalf("%s: unexpected panic %v", label, r)
		}
	}()
	fn()
}

func TestDSTVirtualFDFencesAndEMFILEBounds(t *testing.T) {
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.WriteFile("/tmp/base", []byte("abcdef"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			f, err := os.OpenFile("/tmp/base", os.O_RDWR, 0)
			if err != nil {
				t.Fatalf("OpenFile: %v", err)
			}
			defer f.Close()
			vfd := int(f.Fd())

			// Raw fence refusals on host/low FDs, unknown fcntl cmd, and non-O_PATH FIFO.
			assertRawFencePanic(t, "dup-host-fd", func() { _, _ = rawDupCall(1) })
			if testSysDup2Num() != ^uintptr(0) {
				assertRawFencePanic(t, "dup2-host-oldfd", func() { _, _ = rawDup2Call(1, vfd) })
				assertRawFencePanic(t, "dup2-into-low-stdio-fd", func() { _, _ = rawDup2Call(vfd, 2) })
			}
			assertRawFencePanic(t, "dup3-host-oldfd", func() { _, _ = rawDup3Call(1, vfd+1, 0) })
			assertRawFencePanic(t, "dup3-into-low-stdio-fd", func() { _, _ = rawDup3Call(vfd, 2, 0) })
			assertRawFencePanic(t, "fcntl-unknown-cmd", func() { _, _ = rawFcntlCall(vfd, 9999, 0) })
			assertRawFencePanic(t, "openat-host-dirfd-rel", func() { _, _ = rawOpenatCall(3, mustCStr("rel"), syscall.O_RDONLY, 0) })
			assertRawFencePanic(t, "openat2-host-dirfd-rel", func() {
				_, _ = rawOpenat2Call(3, "rel", testOpenHow{Flags: syscall.O_RDONLY})
			})
			assertRawFencePanic(t, "openat2-host-dirfd-inroot", func() {
				_, _ = rawOpenat2Call(3, "/tmp/base", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveInRoot})
			})
			if err := syscall.Mkfifo("/tmp/openat_fifo", 0o600); err != nil {
				t.Fatalf("Mkfifo: %v", err)
			}
			if _, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/openat_fifo"), syscall.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("openat(fifo, O_WRONLY|O_NONBLOCK) = %v, want ENXIO", err)
			}
			if fifoFD, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/openat_fifo"), syscall.O_RDONLY|syscall.O_NONBLOCK, 0); err != nil {
				t.Fatalf("openat(fifo, O_RDONLY|O_NONBLOCK): %v", err)
			} else {
				_ = syscall.Close(fifoFD)
			}
			assertRawFencePanic(t, "openat2-proc-root-non-opath", func() {
				_, _ = rawOpenat2Call(testATFdCwd, "/proc", testOpenHow{Flags: syscall.O_RDONLY})
			})

			// EMFILE at top of virtual FD range [1<<30, 1<<30+1<<20).
			const maxVirtFD = testVirtualFDBase + testVirtualFDCount
			if _, err := rawFcntlCall(vfd, syscall.F_DUPFD, maxVirtFD); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("F_DUPFD(maxVirtFD) = %v, want EINVAL", err)
			}
			if _, err := rawDup2Call(vfd, maxVirtFD); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("dup2(maxVirtFD) = %v, want EBADF", err)
			}
			topFD, err := rawFcntlCall(vfd, syscall.F_DUPFD, maxVirtFD-1)
			if err != nil || topFD != maxVirtFD-1 {
				t.Fatalf("F_DUPFD(maxVirtFD-1) = (%d, %v), want (%d, nil)", topFD, err, maxVirtFD-1)
			}
			if _, err := rawFcntlCall(vfd, syscall.F_DUPFD, maxVirtFD-1); !errors.Is(err, syscall.EMFILE) {
				t.Fatalf("F_DUPFD at full top = %v, want EMFILE", err)
			}
			_ = syscall.Close(topFD)

			// (*File)(nil).SyscallConn() returns ErrInvalid.
			var nilFile *os.File
			if _, err := nilFile.SyscallConn(); !errors.Is(err, os.ErrInvalid) {
				t.Fatalf("nilFile.SyscallConn() = %v, want ErrInvalid", err)
			}

			// Valid O_TMPFILE fails closed across os.OpenFile, SYS_OPENAT, and SYS_OPENAT2.
			const validOTmpfile = 0x400000 | syscall.O_DIRECTORY | syscall.O_RDWR
			if _, err := os.OpenFile("/tmp", validOTmpfile, 0o600); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("os.OpenFile(O_TMPFILE) = %v, want DSTErrUnsupportedFS", err)
			}
			assertRawFencePanic(t, "openat-valid-otmpfile", func() {
				_, _ = rawOpenatCall(testATFdCwd, mustCStr("/tmp"), validOTmpfile, 0o600)
			})
			assertRawFencePanic(t, "openat2-valid-otmpfile", func() {
				_, _ = rawOpenat2Call(testATFdCwd, "/tmp", testOpenHow{Flags: validOTmpfile, Mode: 0o600})
			})
			validTmpHow := testOpenHow{Flags: validOTmpfile, Mode: 0o600}
			if _, err := rawOpenat2BytesCall(-1, nil, (*byte)(unsafe.Pointer(&validTmpHow)), 24); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("openat2(valid O_TMPFILE, nil path) = %v, want EFAULT", err)
			}

			// Valid RESOLVE_CACHED (0x20) and O_ASYNC fail closed after upfront validation.
			assertRawFencePanic(t, "openat2-valid-resolve-cached", func() {
				_, _ = rawOpenat2Call(testATFdCwd, "/tmp/base", testOpenHow{Flags: syscall.O_RDONLY, Resolve: 0x20})
			})
			assertRawFencePanic(t, "openat2-valid-resolve-cached-beneath", func() {
				_, _ = rawOpenat2Call(vfd, ".", testOpenHow{Flags: syscall.O_RDONLY, Resolve: 0x20 | testResolveBeneath})
			})
			cachedHow := testOpenHow{Flags: syscall.O_RDONLY, Resolve: 0x20 | testResolveBeneath}
			if _, err := rawOpenat2BytesCall(testATFdCwd, nil, (*byte)(unsafe.Pointer(&cachedHow)), 24); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("openat2(RESOLVE_CACHED|RESOLVE_BENEATH, NULL) = %v, want EFAULT", err)
			}
			if _, err := os.OpenFile("/tmp/base", os.O_RDONLY|syscall.O_ASYNC, 0); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("os.OpenFile(O_ASYNC) = %v, want DSTErrUnsupportedFS", err)
			}
			assertRawFencePanic(t, "openat-oasync", func() {
				_, _ = rawOpenatCall(testATFdCwd, mustCStr("/tmp/base"), syscall.O_RDONLY|syscall.O_ASYNC, 0)
			})
			assertRawFencePanic(t, "openat2-oasync", func() {
				_, _ = rawOpenat2Call(testATFdCwd, "/tmp/base", testOpenHow{Flags: syscall.O_RDONLY | syscall.O_ASYNC})
			})
			assertRawFencePanic(t, "fcntl-setfl-oasync", func() {
				_, _ = rawFcntlCall(vfd, syscall.F_SETFL, syscall.O_ASYNC)
			})

			// EMFILE ordering (get_unused_fd_flags runs after build_open_flags/EFAULT and before "", dirfd, and RESOLVE_BENEATH).
			simulation.Process("emfile_order", func() {
				prev := os.DSTSetCurrentProcLowestFreeFD(maxVirtFD)
				defer os.DSTSetCurrentProcLowestFreeFD(prev)
				if _, err := os.OpenFile("", os.O_RDONLY, 0); !errors.Is(err, syscall.EMFILE) {
					t.Fatalf("os.OpenFile(\"\") at EMFILE = %v, want EMFILE", err)
				}
				if _, err := os.OpenFile("/tmp/no_such_emfile", os.O_RDONLY, 0); !errors.Is(err, syscall.EMFILE) {
					t.Fatalf("os.OpenFile(missing) at EMFILE = %v, want EMFILE", err)
				}
				if _, err := rawOpenatCall(testATFdCwd, mustCStr(""), syscall.O_RDONLY, 0); !errors.Is(err, syscall.EMFILE) {
					t.Fatalf("openat(\"\") at EMFILE = %v, want EMFILE", err)
				}
				if _, err := rawOpenatCall(testVirtualFDBase+555, mustCStr("rel"), syscall.O_RDONLY, 0); !errors.Is(err, syscall.EMFILE) {
					t.Fatalf("openat(bad virt dirfd) at EMFILE = %v, want EMFILE", err)
				}
				if _, err := rawOpenat2Call(testATFdCwd, "/tmp/base", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveBeneath}); !errors.Is(err, syscall.EMFILE) {
					t.Fatalf("openat2(RESOLVE_BENEATH, /abs) at EMFILE = %v, want EMFILE", err)
				}
				if _, err := rawOpenat2Call(testATFdCwd, "/tmp/base", testOpenHow{Flags: 1 << 60}); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("openat2(bad flags) at EMFILE = %v, want EINVAL", err)
				}
				okHow := testOpenHow{Flags: syscall.O_RDONLY}
				if _, err := rawOpenat2BytesCall(testATFdCwd, nil, (*byte)(unsafe.Pointer(&okHow)), 24); !errors.Is(err, syscall.EFAULT) {
					t.Fatalf("openat2(NULL path) at EMFILE = %v, want EFAULT", err)
				}
			})

			// Disconnected mount dirfd in SYS_OPENAT returns ENOTCONN; detached cloned /proc mount
			// refuses second SYS_UMOUNT2 via /proc/self/fd/<opath_proc_fd> with EINVAL; and cross-process
			// /proc/<other_pid>/fd enforces proc_fd_permission (EACCES on setxattr, EOPNOTSUPP on getxattr).
			if err := os.MkdirAll("/tmp/disc_mnt", 0o755); err != nil {
				t.Fatal(err)
			}
			discFlag := false
			if err := os.DSTAttachTestBackendMount("/tmp/disc_mnt", os.DSTTestMountBackendHooks{
				Disconnected: func() bool { return discFlag },
			}); err != nil {
				t.Fatalf("DSTAttachTestBackendMount: %v", err)
			}
			discDirF, err := os.OpenFile("/tmp/disc_mnt", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("open disc_mnt: %v", err)
			}
			discFlag = true
			if _, err := rawOpenatCall(int(discDirF.Fd()), mustCStr("sub"), syscall.O_RDONLY, 0); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("openat on disconnected mount dirfd = %v, want ENOTCONN", err)
			}
			_ = discDirF.Close()
			_ = rawUmount2Call(mustCStr("/tmp/disc_mnt"), syscall.MNT_DETACH)

			if err := os.MkdirAll("/tmp/rec_bind_root", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := rawMountCall(mustCStr("/"), mustCStr("/tmp/rec_bind_root"), nil, testMSBind|0x4000 /* MS_REC */, nil); err != nil {
				t.Fatalf("MS_BIND|MS_REC /: %v", err)
			}
			clonedProcF, err := os.OpenFile("/tmp/rec_bind_root/proc", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("open cloned /proc: %v", err)
			}
			if err := rawUmount2Call(mustCStr("/tmp/rec_bind_root/proc"), syscall.MNT_DETACH); err != nil {
				t.Fatalf("detach cloned /proc: %v", err)
			}
			if err := rawUmount2Call(mustCStr(fmt.Sprintf("/proc/self/fd/%d", clonedProcF.Fd())), syscall.MNT_DETACH); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("second umount2 on detached cloned /proc via /proc/self/fd = %v, want EINVAL", err)
			}
			_ = clonedProcF.Close()
			_ = rawUmount2Call(mustCStr("/tmp/rec_bind_root"), syscall.MNT_DETACH)

			peerHold := make(chan struct{})
			peerPIDCh := make(chan int, 1)
			peerExited := make(chan struct{})
			go func() {
				defer close(peerExited)
				simulation.Process("other_xattr_target", func() {
					peerPIDCh <- os.Getpid()
					<-peerHold
				})
			}()
			otherPID := <-peerPIDCh
			otherFDDirPath := fmt.Sprintf("/proc/%d/fd", otherPID)
			var vx byte = 'z'
			if _, err := rawXattrGet(syscall.SYS_GETXATTR, mustCStr(otherFDDirPath), 0, mustCStr("user.k"), nil, 0); !errors.Is(err, syscall.EOPNOTSUPP) {
				t.Fatalf("getxattr(%s, user.k) = %v, want EOPNOTSUPP", otherFDDirPath, err)
			}
			if err := rawXattrSet(syscall.SYS_SETXATTR, mustCStr(otherFDDirPath), 0, mustCStr("user.k"), &vx, 1, 0); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("setxattr(%s, user.k) = %v, want EACCES", otherFDDirPath, err)
			}
			otherFDDirF, err := os.Open(otherFDDirPath)
			if err != nil {
				t.Fatalf("Open(%s): %v", otherFDDirPath, err)
			}
			if err := rawXattrSet(syscall.SYS_FSETXATTR, nil, int(otherFDDirF.Fd()), mustCStr("user.k"), &vx, 1, 0); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("fsetxattr(%s, user.k) = %v, want EACCES", otherFDDirPath, err)
			}
			_ = otherFDDirF.Close()
			close(peerHold)
			<-peerExited

			// Exercise *dstProcFile handle operations, /proc/self/ns/pid & /proc/mounts non-O_PATH open refusals,
			// missing /proc/self/fd/<closed> Readlink, and rooted ReadDir("proc/self/fd").
			if pfLive, err := os.Open("/proc/self/stat"); err != nil {
				t.Fatal(err)
			} else {
				if err := pfLive.Truncate(-1); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("procFile.Truncate(-1) = %v, want EINVAL", err)
				}
				if err := pfLive.Truncate(0); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("procFile.Truncate(0) = %v, want EINVAL", err)
				}
				if err := pfLive.Chmod(0o600); !errors.Is(err, syscall.EPERM) {
					t.Fatalf("procFile.Chmod = %v, want EPERM", err)
				}
				if err := pfLive.SetDeadline(time.Now()); !errors.Is(err, os.ErrNoDeadline) {
					t.Fatalf("procFile.SetDeadline = %v, want ErrNoDeadline", err)
				}
				if _, err := pfLive.ReadDir(-1); !errors.Is(err, syscall.ENOTDIR) {
					t.Fatalf("procFile.ReadDir = %v, want ENOTDIR", err)
				}
				_ = pfLive.Close()
			}
			if pfDirOP, err := os.OpenFile("/proc/self/ns", testOPath|syscall.O_DIRECTORY, 0); err != nil {
				t.Fatal(err)
			} else {
				if err := pfDirOP.Chdir(); !errors.Is(err, os.DSTErrUnsupportedFS) {
					t.Fatalf("procDirOPath.Chdir = %v, want DSTErrUnsupportedFS", err)
				}
				_ = pfDirOP.Close()
			}
			if _, err := os.Readlink("/proc/self/fd/1074799999"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Readlink(unallocated /proc/self/fd) = %v, want ENOENT", err)
			}
			if _, err := os.OpenFile("/proc/self/ns/pid", os.O_RDONLY|syscall.O_DIRECTORY, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("OpenFile(ns/pid, O_DIRECTORY) = %v, want ENOTDIR", err)
			}
			if _, err := os.OpenFile("/proc/self/ns/pid", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("OpenFile(ns/pid, O_CREATE|O_EXCL) = %v, want EEXIST", err)
			}
			if _, err := os.OpenFile("/proc/self/ns/pid", os.O_RDONLY, 0); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("OpenFile(ns/pid, O_RDONLY) = %v, want DSTErrUnsupportedFS", err)
			}
			if _, err := os.OpenFile("/proc/mounts", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("OpenFile(/proc/mounts, O_CREATE|O_EXCL) = %v, want EEXIST", err)
			}
			if _, err := os.OpenFile("/proc/mounts", os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("OpenFile(/proc/mounts, O_DIRECTORY|O_NOFOLLOW) = %v, want ENOTDIR", err)
			}
			if rRoot, err := os.OpenRoot("/"); err != nil {
				t.Fatal(err)
			} else {
				if fdF, err := rRoot.Open("proc/self/fd"); err != nil {
					t.Fatalf("Root(/).Open(proc/self/fd): %v", err)
				} else {
					ents, rerr := fdF.ReadDir(-1)
					if rerr != nil || len(ents) == 0 {
						t.Fatalf("Root proc/self/fd ReadDir = (%d, %v)", len(ents), rerr)
					}
					_ = fdF.Close()
				}
				_ = rRoot.Close()
			}
		})
	})
}

func TestDSTVirtualFDNewFileRawConnAndRootConfinement(t *testing.T) {
	const validOTmpfile = 0x400000 | syscall.O_DIRECTORY | syscall.O_RDWR
	var leakedGood, leakedBad *os.File
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.WriteFile("/tmp/base", []byte("abcdef"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			f, err := os.OpenFile("/tmp/base", os.O_RDWR, 0)
			if err != nil {
				t.Fatalf("OpenFile: %v", err)
			}
			vfd := int(f.Fd())

			// Confined os.Root refuses following /proc/self/fd/<vfd> magic links with errPathEscapes,
			// while allowing Readlink and O_PATH|O_NOFOLLOW open of the magic symlink itself.
			jr, err := os.OpenRoot("/")
			if err != nil {
				t.Fatalf("OpenRoot(/): %v", err)
			}
			if _, err := jr.OpenFile("tmp", validOTmpfile, 0o600); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("jr.OpenFile(O_TMPFILE) = %v, want DSTErrUnsupportedFS", err)
			}
			if _, err := jr.OpenFile("tmp", 0x400000|syscall.O_DIRECTORY|syscall.O_RDONLY, 0o600); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("jr.OpenFile(O_TMPFILE|O_RDONLY) = %v, want EINVAL", err)
			}

			// Cloned /proc mount (MS_BIND | MS_REC of /) dirfd "..", nd_jump_link "..", readlink, and MNT_DETACH clamp.
			if err := os.MkdirAll("/tmp/bindroot", 0o755); err != nil {
				t.Fatalf("MkdirAll /tmp/bindroot: %v", err)
			}
			if err := rawMountCall(mustCStr("/"), mustCStr("/tmp/bindroot"), nil, testMSBind|testMSRec, nil); err != nil {
				t.Fatalf("MS_BIND|MS_REC / -> /tmp/bindroot: %v", err)
			}
			clonedProcDir, err := os.OpenFile("/tmp/bindroot/proc", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("OpenFile /tmp/bindroot/proc: %v", err)
			}
			clonedProcStat, err := os.OpenFile("/tmp/bindroot/proc/self/stat", testOPath, 0)
			if err != nil {
				t.Fatalf("OpenFile /tmp/bindroot/proc/self/stat: %v", err)
			}
			wantClonedStatRL := fmt.Sprintf("/tmp/bindroot/proc/%d/stat", os.Getpid())
			if gotRL, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", clonedProcStat.Fd())); err != nil || gotRL != wantClonedStatRL {
				t.Fatalf("Readlink(cloned proc stat) = (%q, %v), want %q", gotRL, err, wantClonedStatRL)
			}
			if upFD, err := rawOpenatCall(int(clonedProcDir.Fd()), mustCStr(".."), testOPath|syscall.O_DIRECTORY, 0); err != nil {
				t.Fatalf("openat(clonedProcDir, ..) = %v", err)
			} else {
				gotUpRL, rerr := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", upFD))
				_ = syscall.Close(upFD)
				if rerr != nil || gotUpRL != "/tmp/bindroot" {
					t.Fatalf("openat(clonedProcDir, ..) resolved to (%q, %v), want /tmp/bindroot", gotUpRL, rerr)
				}
			}
			if jumpUpRL, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d/../tmp/base", clonedProcDir.Fd())); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Readlink through clonedProcDir/../tmp/base = (%q, %v), want EINVAL on regular file", jumpUpRL, err)
			}
			if err := rawUmount2Call(mustCStr("/tmp/bindroot/proc"), syscall.MNT_DETACH); err != nil {
				t.Fatalf("umount2 /tmp/bindroot/proc MNT_DETACH: %v", err)
			}
			wantDetachedStatRL := fmt.Sprintf("/%d/stat", os.Getpid())
			if gotRL, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", clonedProcStat.Fd())); err != nil || gotRL != wantDetachedStatRL {
				t.Fatalf("Readlink(detached proc stat) = (%q, %v), want %q", gotRL, err, wantDetachedStatRL)
			}
			if gotRL, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", clonedProcDir.Fd())); err != nil || gotRL != "/" {
				t.Fatalf("Readlink(detached proc root) = (%q, %v), want /", gotRL, err)
			}
			if detUpFD, err := rawOpenatCall(int(clonedProcDir.Fd()), mustCStr(".."), testOPath|syscall.O_DIRECTORY, 0); err != nil {
				t.Fatalf("openat(detached clonedProcDir, ..) = %v", err)
			} else {
				gotDetUpRL, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", detUpFD))
				_ = syscall.Close(detUpFD)
				if gotDetUpRL != "/" {
					t.Fatalf("detached clonedProcDir/.. = %q, want /", gotDetUpRL)
				}
			}
			if _, err := rawOpenat2Call(int(clonedProcDir.Fd()), "..", testOpenHow{Flags: testOPath, Resolve: testResolveBeneath}); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("openat2(detached clonedProcDir, .., RESOLVE_BENEATH) = %v, want EXDEV", err)
			}
			_ = clonedProcStat.Close()
			_ = clonedProcDir.Close()
			_ = rawUmount2Call(mustCStr("/tmp/bindroot"), syscall.MNT_DETACH)

			relMagic := fmt.Sprintf("proc/self/fd/%d", vfd)
			if rl, err := jr.Readlink(relMagic); err != nil || rl != "/tmp/base" {
				t.Fatalf("jr.Readlink(%s) = (%q, %v), want (/tmp/base, nil)", relMagic, rl, err)
			}
			if _, err := jr.Open(relMagic); !errors.Is(err, os.DSTErrPathEscapes) {
				t.Fatalf("jr.Open(%s) = %v, want DSTErrPathEscapes", relMagic, err)
			}
			if _, err := jr.OpenFile(relMagic, testOPath|syscall.O_DIRECTORY, 0); !errors.Is(err, os.DSTErrPathEscapes) {
				t.Fatalf("jr.OpenFile(%s, O_PATH|O_DIRECTORY) = %v, want DSTErrPathEscapes", relMagic, err)
			}
			for _, fl := range []int{testOPath, testOPath | syscall.O_NOFOLLOW} {
				if opf, err := jr.OpenFile(relMagic, fl, 0); err != nil {
					t.Fatalf("jr.OpenFile(%s, %#x) = %v, want nil", relMagic, fl, err)
				} else {
					_ = opf.Close()
				}
			}
			_ = jr.Close()

			// SlowDisk locality on SYS_OPENAT / SYS_OPENAT2 / SYS_MKNODAT: /proc, tmpfs, invalid/non-dir,
			// and disconnected-backend dirfds incur 0 delay; physical root-disk dirfds and cwd incur latency.
			if err := os.Mkdir("/ram", 0o755); err != nil {
				t.Fatalf("Mkdir /ram: %v", err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/ram"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatalf("Mount /ram: %v", err)
			}
			if err := os.WriteFile("/ram/fast", []byte("f"), 0o644); err != nil {
				t.Fatalf("WriteFile /ram/fast: %v", err)
			}
			if err := os.Mkdir("/disc", 0o755); err != nil {
				t.Fatalf("Mkdir /disc: %v", err)
			}
			discDead := false
			if err := os.DSTAttachTestBackendMount("/disc", os.DSTTestMountBackendHooks{
				Disconnected: func() bool { return discDead },
			}); err != nil {
				t.Fatalf("Attach /disc: %v", err)
			}
			discDir, err := os.OpenFile("/disc", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("OpenFile /disc: %v", err)
			}
			discDead = true

			ramDir, _ := os.OpenFile("/ram", testOPath|syscall.O_DIRECTORY, 0)
			procDir, _ := os.OpenFile("/proc/self/fd", testOPath|syscall.O_DIRECTORY, 0)
			diskDir, _ := os.OpenFile("/tmp", testOPath|syscall.O_DIRECTORY, 0)
			nonDirF, _ := os.OpenFile("/tmp/base", testOPath, 0)
			simulation.SlowDisk("h", 5*time.Millisecond)

			t0 := time.Now()
			if rfd, err := rawOpenat2Call(int(ramDir.Fd()), "fast", testOpenHow{Flags: syscall.O_RDONLY}); err != nil {
				t.Fatalf("openat2 ram: %v", err)
			} else {
				_ = syscall.Close(rfd)
			}
			if pfd, err := rawOpenat2Call(int(procDir.Fd()), strconv.Itoa(int(ramDir.Fd())), testOpenHow{Flags: testOPath}); err != nil {
				t.Fatalf("openat2 proc->ram: %v", err)
			} else {
				_ = syscall.Close(pfd)
			}
			if _, err := rawOpenatCall(int(nonDirF.Fd()), mustCStr("sub"), syscall.O_RDONLY, 0); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("openat nonDirF under SlowDisk = %v, want ENOTDIR", err)
			}
			if _, err := rawOpenatCall(int(discDir.Fd()), mustCStr("sub"), syscall.O_RDONLY, 0); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("openat disconnected dirfd under SlowDisk = %v, want ENOTCONN", err)
			}
			if err := rawMknodAt(int(procDir.Fd()), mustCStr("no_mknod_in_proc"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("mknodat procDir under SlowDisk = %v, want ENOENT", err)
			}
			if err := rawMknodAt(int(discDir.Fd()), mustCStr("sub"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.ENOTCONN) {
				t.Fatalf("mknodat disconnected dirfd under SlowDisk = %v, want ENOTCONN", err)
			}
			if dt := time.Since(t0); dt != 0 {
				t.Fatalf("SlowDisk delayed non-disk/error openat2/mknodat by %v, want 0", dt)
			}

			_ = os.Chdir("/tmp")
			t1 := time.Now()
			if dfd, err := rawOpenat2Call(int(diskDir.Fd()), "base", testOpenHow{Flags: syscall.O_RDONLY}); err != nil {
				t.Fatalf("openat2 disk: %v", err)
			} else {
				_ = syscall.Close(dfd)
			}
			if cfd, err := rawOpenatCall(testATFdCwd, mustCStr("base"), syscall.O_RDONLY, 0); err != nil {
				t.Fatalf("openat AT_FDCWD rel under SlowDisk: %v", err)
			} else {
				_ = syscall.Close(cfd)
			}
			if dt := time.Since(t1); dt != 10*time.Millisecond {
				t.Fatalf("SlowDisk disk openat delay = %v, want 10ms", dt)
			}

			// Closing a /proc/self/fd dirfd mid-SlowDisk sleep (when jumping to a disk dirfd) returns EBADF.
			procMidClose, err := os.OpenFile("/proc/self/fd", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("OpenFile /proc/self/fd: %v", err)
			}
			procMidFD := int(procMidClose.Fd())
			relJumpDisk := fmt.Sprintf("%d/base", int(diskDir.Fd()))
			midDone := make(chan error, 1)
			go func() {
				_, oerr := rawOpenatCall(procMidFD, mustCStr(relJumpDisk), syscall.O_RDONLY, 0)
				midDone <- oerr
			}()
			time.Sleep(1 * time.Millisecond)
			_ = procMidClose.Close()
			if midErr := <-midDone; !errors.Is(midErr, syscall.EBADF) {
				t.Fatalf("openat via proc dirfd closed mid-SlowDisk = %v, want EBADF", midErr)
			}

			simulation.UnslowDisk("h")

			// /proc virtual-FD negative-offset, zero-length pread, O_PATH pwrite, invalid seek whence, and post-close refusals.
			procStatF, err := os.Open("/proc/self/stat")
			if err != nil {
				t.Fatalf("Open /proc/self/stat: %v", err)
			}
			procStatFD := int(procStatF.Fd())
			var pbuf [8]byte
			if _, err := syscall.Pread(procStatFD, pbuf[:], -1); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Pread(/proc/self/stat, -1) = %v, want EINVAL", err)
			}
			if n, err := syscall.Pread(procStatFD, nil, 0); n != 0 || err != nil {
				t.Fatalf("Pread(/proc/self/stat, nil, 0) = (%d, %v), want (0, nil)", n, err)
			}
			if _, err := syscall.Pwrite(procStatFD, pbuf[:1], -1); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Pwrite(/proc/self/stat, -1) = %v, want EINVAL", err)
			}
			if _, err := syscall.Pwrite(int(procDir.Fd()), pbuf[:1], 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("Pwrite(O_PATH /proc/self/fd, 0) = %v, want EBADF", err)
			}
			if _, err := syscall.Seek(procStatFD, 0, 99); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("Seek(/proc/self/stat, whence=99) = %v, want EINVAL", err)
			}
			_ = procStatF.Close()
			if _, err := procStatF.WriteAt(pbuf[:1], 0); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("closed /proc WriteAt = %v, want os.ErrClosed", err)
			}
			if err := procStatF.Truncate(0); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("closed /proc Truncate = %v, want os.ErrClosed", err)
			}
			if err := procStatF.Chdir(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("closed /proc Chdir = %v, want os.ErrClosed", err)
			}

			_ = ramDir.Close()
			_ = procDir.Close()
			_ = diskDir.Close()
			_ = nonDirF.Close()
			_ = discDir.Close()
			_ = rawUmount2Call(mustCStr("/disc"), syscall.MNT_DETACH)

			leakedGood = f
			leakedBad = os.NewFile(99999, "leaked-bad")
		})
	})

	// Post-run leaked handles refuse SyscallConn callbacks cleanly and return nil on 1st Close.
	rcLeaked, err := leakedGood.SyscallConn()
	if err != nil {
		t.Fatalf("post-run SyscallConn: %v", err)
	}
	if err := rcLeaked.Control(func(uintptr) {}); !errors.Is(err, poll.ErrFileClosing) {
		t.Fatalf("post-run Control = %v, want poll.ErrFileClosing", err)
	}
	if err := rcLeaked.Write(func(uintptr) bool { return true }); !errors.Is(err, poll.ErrFileClosing) {
		t.Fatalf("post-run Write = %v, want poll.ErrFileClosing", err)
	}
	if err := leakedGood.Close(); err != nil {
		t.Fatalf("post-run leakedGood 1st Close = %v, want nil", err)
	}
	if err := leakedBad.Close(); err != nil {
		t.Fatalf("post-run leakedBad 1st Close = %v, want nil", err)
	}
	if err := leakedBad.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("post-run leakedBad 2nd Close = %v, want ErrClosed", err)
	}
}

func TestDSTVirtualFDAuxFDAndOpenFileRefusalPrecedence(t *testing.T) {
	simulation.Run(409, func() {
		const maxVirtFD = testVirtualFDBase + testVirtualFDCount
		const validOTmpfile = 0x400000 | syscall.O_DIRECTORY | syscall.O_RDWR
		var sharedH1, badH1 *os.File
		simulation.Host("h1", func() {
			if err := os.WriteFile("/tmp/f", []byte("hi"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir("/tmp/dir", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("sym_loop", "/tmp/sym_loop"); err != nil {
				t.Fatal(err)
			}
			var err error
			sharedH1, err = os.Open("/tmp/f")
			if err != nil {
				t.Fatal(err)
			}
			badH1 = os.NewFile(999999, "bad-h1")

			// Cross-process auxFD minting hitting EMFILE on Fd() and SyscallConn().Control.
			simulation.Process("aux_emfile", func() {
				prev := os.DSTSetCurrentProcLowestFreeFD(maxVirtFD)
				defer os.DSTSetCurrentProcLowestFreeFD(prev)
				if got := sharedH1.Fd(); got != ^uintptr(0) {
					t.Fatalf("cross-proc Fd() at EMFILE = %d, want ^uintptr(0)", got)
				}
				rc, rerr := sharedH1.SyscallConn()
				if rerr != nil {
					t.Fatalf("SyscallConn: %v", rerr)
				}
				ran := false
				if cerr := rc.Control(func(uintptr) { ran = true }); !errors.Is(cerr, syscall.EMFILE) || ran {
					t.Fatalf("cross-proc Control at EMFILE = (%v, ran=%v), want (EMFILE, false)", cerr, ran)
				}
			})

			// dup2 / dup3 returning EBUSY on a reserved FD slot during SlowDisk open, plus CrashProcess cleanup.
			simulation.SlowDisk("h1", 20*time.Millisecond)
			simulation.Process("dup2_ebusy_reserved", func() {
				f0, oerr := os.Open("/tmp/dir")
				if oerr != nil {
					t.Fatal(oerr)
				}
				fd0 := int(f0.Fd())
				doneOpen := make(chan error, 1)
				go func() {
					cfd, e := rawOpenatCall(testATFdCwd, mustCStr("/tmp/f"), syscall.O_RDONLY, 0)
					if e == nil {
						_ = syscall.Close(cfd)
					}
					doneOpen <- e
				}()
				time.Sleep(1 * time.Millisecond)
				if _, derr := rawDup2Call(fd0, fd0+1); !errors.Is(derr, syscall.EBUSY) {
					t.Fatalf("dup2 onto reserved SlowDisk slot = %v, want EBUSY", derr)
				}
				if _, derr := rawDup3Call(fd0, fd0+1, syscall.O_CLOEXEC); !errors.Is(derr, syscall.EBUSY) {
					t.Fatalf("dup3 onto reserved SlowDisk slot = %v, want EBUSY", derr)
				}
				dupSkip, derr := rawDupCall(fd0)
				if derr != nil || dupSkip != fd0+2 {
					t.Fatalf("dup while fd0+1 reserved = (%d, %v), want (%d, nil)", dupSkip, derr, fd0+2)
				}
				_ = syscall.Close(dupSkip)
				if oerr := <-doneOpen; oerr != nil {
					t.Fatalf("SlowDisk open failed: %v", oerr)
				}
				_ = f0.Close()
			})

			crashStarted := make(chan struct{})
			go simulation.Process("crash_mid_reserve", func() {
				close(crashStarted)
				_, _ = os.Open("/tmp/f")
			})
			<-crashStarted
			time.Sleep(1 * time.Millisecond)
			simulation.CrashProcess("h1", "crash_mid_reserve")

			// Zero SlowDisk delay and exact precedence on upfront os.OpenFile & (*os.Root).OpenFile refusals.
			simulation.Process("upfront_no_slowdisk", func() {
				rt, rerr := os.OpenRoot("/tmp")
				if rerr != nil {
					t.Fatal(rerr)
				}
				defer rt.Close()

				t0 := time.Now()
				if _, e := os.OpenFile("a\x00b", validOTmpfile, 0o600); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("OpenFile(NUL, O_TMPFILE) = %v, want EINVAL", e)
				}
				if _, e := os.OpenFile("a\x00b", os.O_RDONLY|syscall.O_ASYNC, 0); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("OpenFile(NUL, O_ASYNC) = %v, want EINVAL", e)
				}
				if _, e := os.OpenFile("/tmp/f", os.O_CREATE|syscall.O_DIRECTORY, 0o644); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("OpenFile(O_CREATE|O_DIRECTORY) = %v, want EINVAL", e)
				}
				if _, e := rt.OpenFile("missing", os.O_CREATE|syscall.O_DIRECTORY, 0o644); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("Root.OpenFile(O_CREATE|O_DIRECTORY) = %v, want EINVAL", e)
				}

				prev := os.DSTSetCurrentProcLowestFreeFD(maxVirtFD)
				if _, e := os.OpenFile("a\x00b", os.O_RDONLY, 0); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("OpenFile(NUL) at EMFILE = %v, want EINVAL", e)
				}
				if _, e := os.OpenFile("/tmp/missing", os.O_RDONLY, 0); !errors.Is(e, syscall.EMFILE) {
					t.Fatalf("OpenFile(missing) at EMFILE = %v, want EMFILE", e)
				}
				if _, e := rt.OpenFile("../escape", os.O_RDONLY, 0); !errors.Is(e, os.DSTErrPathEscapes) {
					t.Fatalf("Root.OpenFile(../escape) at EMFILE = %v, want DSTErrPathEscapes", e)
				}
				if _, e := rt.OpenFile("a\x00b", os.O_RDONLY, 0); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("Root.OpenFile(NUL) at EMFILE = %v, want EINVAL", e)
				}
				if _, e := rt.OpenFile("missing", os.O_CREATE|syscall.O_DIRECTORY, 0o644); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("Root.OpenFile(missing, O_CREATE|O_DIR) at EMFILE = %v, want EINVAL", e)
				}
				if _, e := rt.OpenFile("missing", os.O_RDONLY, 0); !errors.Is(e, syscall.EMFILE) {
					t.Fatalf("Root.OpenFile(missing) at EMFILE = %v, want EMFILE", e)
				}
				if _, e := rt.OpenFile("missing_dir/f", os.O_RDONLY, 0); !errors.Is(e, syscall.EMFILE) {
					t.Fatalf("Root.OpenFile(missing_dir/f) at EMFILE = %v, want EMFILE", e)
				}
				if _, e := rt.OpenFile("missing_dir/f", os.O_CREATE|syscall.O_DIRECTORY, 0o644); !errors.Is(e, syscall.EMFILE) {
					t.Fatalf("Root.OpenFile(missing_dir/f, O_CREATE|O_DIR) at EMFILE = %v, want EMFILE", e)
				}
				if _, e := rt.OpenFile("sym_loop", os.O_RDONLY, 0); !errors.Is(e, syscall.EMFILE) {
					t.Fatalf("Root.OpenFile(sym_loop) at EMFILE = %v, want EMFILE", e)
				}
				if dt := time.Since(t0); dt != 0 {
					t.Fatalf("upfront OpenFile / Root.OpenFile refusals slept %v under SlowDisk, want 0", dt)
				}

				// Trailing-slash single-component Root.OpenFile runs lstatat before openat.
				if _, e := rt.OpenFile("missing/", os.O_RDONLY, 0); !errors.Is(e, syscall.ENOENT) {
					t.Fatalf("Root.OpenFile(missing/) at EMFILE = %v, want ENOENT", e)
				}
				if _, e := rt.OpenFile("f/", os.O_RDONLY, 0); !errors.Is(e, syscall.ENOTDIR) {
					t.Fatalf("Root.OpenFile(f/) at EMFILE = %v, want ENOTDIR", e)
				}
				if _, e := rt.OpenFile("dir/", os.O_CREATE|syscall.O_DIRECTORY, 0o644); !errors.Is(e, syscall.EINVAL) {
					t.Fatalf("Root.OpenFile(dir/, O_CREATE|O_DIR) at EMFILE = %v, want EINVAL", e)
				}
				if _, e := rt.OpenFile("dir/", os.O_RDONLY, 0); !errors.Is(e, syscall.EMFILE) {
					t.Fatalf("Root.OpenFile(dir/) at EMFILE = %v, want EMFILE", e)
				}
				os.DSTSetCurrentProcLowestFreeFD(prev)
			})
			simulation.UnslowDisk("h1")

			// *dstBadFDFile teardown across Process exit and CrashProcess.
			checkBadClosed := func(label string, bf *os.File) {
				if got := bf.Fd(); got != ^uintptr(0) {
					t.Fatalf("%s: Fd() = %d, want ^uintptr(0)", label, got)
				}
				if _, e := bf.Read(make([]byte, 1)); !errors.Is(e, os.ErrClosed) {
					t.Fatalf("%s: Read = %v, want ErrClosed", label, e)
				}
				if e := bf.Close(); !errors.Is(e, os.ErrClosed) {
					t.Fatalf("%s: Close = %v, want ErrClosed", label, e)
				}
				rc, rerr := bf.SyscallConn()
				if rerr != nil {
					t.Fatalf("%s: SyscallConn = %v", label, rerr)
				}
				if cerr := rc.Control(func(uintptr) { t.Fatalf("%s: Control ran after teardown", label) }); !errors.Is(cerr, poll.ErrFileClosing) {
					t.Fatalf("%s: Control = %v, want poll.ErrFileClosing", label, cerr)
				}
			}

			var badExit *os.File
			simulation.Process("bad_exit_proc", func() {
				badExit = os.NewFile(888888, "bad-exit")
			})
			checkBadClosed("after Process exit", badExit)

			badCrashCh := make(chan *os.File, 1)
			badCrashHold := make(chan struct{})
			go simulation.Process("bad_crash_proc", func() {
				badCrashCh <- os.NewFile(777777, "bad-crash")
				<-badCrashHold
			})
			badCrash := <-badCrashCh
			simulation.CrashProcess("h1", "bad_crash_proc")
			checkBadClosed("after CrashProcess", badCrash)
		})

		// Cross-host DST-NODE-ISOLATION on *dstBadFDFile.
		simulation.Host("h2", func() {
			if got := badH1.Fd(); got != ^uintptr(0) {
				t.Fatalf("cross-host badH1.Fd() on h2 = %d, want ^uintptr(0)", got)
			}
			rc, rerr := badH1.SyscallConn()
			if rerr != nil {
				t.Fatalf("badH1.SyscallConn: %v", rerr)
			}
			if cerr := rc.Control(func(uintptr) { t.Fatalf("cross-host badH1 Control ran on h2") }); !errors.Is(cerr, poll.ErrFileClosing) {
				t.Fatalf("cross-host badH1 Control on h2 = %v, want poll.ErrFileClosing", cerr)
			}
		})

		// CrashHost tears down h1's *dstBadFDFile.
		simulation.CrashHost("h1")
		simulation.Host("h1", func() {
			if got := badH1.Fd(); got != ^uintptr(0) {
				t.Fatalf("post-CrashHost badH1.Fd() = %d, want ^uintptr(0)", got)
			}
			if e := badH1.Close(); !errors.Is(e, os.ErrClosed) {
				t.Fatalf("post-CrashHost badH1.Close() = %v, want ErrClosed", e)
			}
		})
	})
}

func TestDSTVirtualFDPIDReuseNamespaceAndMountFaults(t *testing.T) {
	const maxVirtFD = testVirtualFDBase + testVirtualFDCount

	simulation.RunWith(416, simulation.Options{PID: 1, PIDMax: 2}, func() {
		simulation.Host("h", func() {
			if err := os.WriteFile("/tmp/pfile", []byte("payload"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir("/tmp/rec_bind_proc", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := rawMountCall(mustCStr("/"), mustCStr("/tmp/rec_bind_proc"), nil, testMSBind|0x4000 /* MS_REC */, nil); err != nil {
				t.Fatal(err)
			}
			var p1TaskOP, p1DetTaskOP, p1FDOP, p1NSOP, p1StatRD *os.File
			var p1TaskFI os.FileInfo
			p1Ready := make(chan int, 1)
			p1Hold := make(chan struct{})
			p1Done := make(chan struct{})
			go func() {
				defer close(p1Done)
				simulation.Process("p1", func() {
					p1Ready <- os.Getpid()
					<-p1Hold
				})
			}()
			if pid := <-p1Ready; pid != 2 {
				t.Fatalf("p1 pid = %d, want 2", pid)
			}
			{
				base := "/proc/2"
				var err error
				p1TaskOP, err = os.OpenFile(base, testOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					t.Fatal(err)
				}
				p1DetTaskOP, err = os.OpenFile("/tmp/rec_bind_proc/proc/2", testOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := rawUmount2Call(mustCStr("/tmp/rec_bind_proc"), syscall.MNT_DETACH); err != nil {
					t.Fatal(err)
				}
				p1TaskFI, err = p1TaskOP.Stat()
				if err != nil {
					t.Fatal(err)
				}
				p1FDOP, err = os.OpenFile(base+"/fd", testOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					t.Fatal(err)
				}
				p1NSOP, err = os.OpenFile(base+"/ns", testOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					t.Fatal(err)
				}
				p1StatRD, err = os.Open(base + "/stat")
				if err != nil {
					t.Fatal(err)
				}
			}
			close(p1Hold)
			<-p1Done

			p2Hold := make(chan struct{})
			p2Ready := make(chan int, 1)
			p2Done := make(chan struct{})
			go func() {
				defer close(p2Done)
				simulation.Process("p2", func() {
					if pid := os.Getpid(); pid != 2 {
						panic(fmt.Sprintf("p2 pid = %d, want recycled 2", pid))
					}
					f2, err := os.Open("/tmp/pfile")
					if err != nil {
						panic(err)
					}
					defer f2.Close()
					p2Ready <- int(f2.Fd())
					<-p2Hold
				})
			}()
			p2FD := <-p2Ready

			// p1's open /proc/2 handles stay bound to p1's dead incarnation (slot 1) and never leak p2 (slot 2).
			if rl, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", p1TaskOP.Fd())); err != nil || rl != "/proc/2 (deleted)" {
				t.Fatalf("Readlink(p1TaskOP) after PID reuse = (%q, %v), want (/proc/2 (deleted), nil)", rl, err)
			}
			if rl, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", p1DetTaskOP.Fd())); err != nil || rl != "/2 (deleted)" {
				t.Fatalf("Readlink(p1DetTaskOP) after PID reuse = (%q, %v), want (/2 (deleted), nil)", rl, err)
			}
			_ = p1DetTaskOP.Close()
			if _, err := rawOpenatCall(int(p1TaskOP.Fd()), mustCStr("stat"), syscall.O_RDONLY, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("openat(p1TaskOP, stat) after PID reuse = %v, want ESRCH", err)
			}
			if _, err := rawOpenatCall(int(p1FDOP.Fd()), mustCStr(strconv.Itoa(p2FD)), syscall.O_RDONLY, 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("openat(p1FDOP, p2FD) after PID reuse = %v, want ENOENT", err)
			}
			if _, err := os.Open(fmt.Sprintf("/proc/self/fd/%d/%d", p1FDOP.Fd(), p2FD)); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("nd_jump_link through p1FDOP into p2FD = %v, want ENOENT", err)
			}
			if _, err := rawOpenatCall(int(p1NSOP.Fd()), mustCStr("pid"), testOPath, 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("openat(p1NSOP, pid) after PID reuse = %v, want ENOENT", err)
			}
			if _, err := p1FDOP.Stat(); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("p1FDOP.Stat() after PID reuse = %v, want ENOENT", err)
			}
			upTaskFD, err := rawOpenatCall(int(p1FDOP.Fd()), mustCStr(".."), testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("openat(p1FDOP, ..) = %v, want nil", err)
			}
			upTaskF := os.NewFile(uintptr(upTaskFD), "p1-up")
			upTaskFI, err := upTaskF.Stat()
			if err != nil || !os.SameFile(p1TaskFI, upTaskFI) {
				t.Fatalf("p1FDOP/.. SameFile with p1TaskFI = (%v, %v), want (true, nil)", os.SameFile(p1TaskFI, upTaskFI), err)
			}
			p2LiveTaskFI, err := os.Stat("/proc/2")
			if err != nil || os.SameFile(upTaskFI, p2LiveTaskFI) {
				t.Fatalf("p1FDOP/.. aliased p2 /proc/2: err=%v same=%v", err, os.SameFile(upTaskFI, p2LiveTaskFI))
			}
			_ = upTaskF.Close()
			if _, err := p1StatRD.Read(make([]byte, 32)); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("p1StatRD.Read() after PID reuse = %v, want ESRCH", err)
			}

			// Remaining !allowProc / rawPins / F_SETFL disconnected / 0-len FailDisk coverage.
			liveF, _ := os.OpenFile("/tmp/pfile", os.O_RDWR, 0)
			if err := os.Remove(fmt.Sprintf("/proc/self/fd/%d", liveF.Fd())); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("Remove(/proc/self/fd/<vfd>) = %v, want DSTErrUnsupportedFS", err)
			}
			procOP, _ := os.OpenFile("/proc/self/stat", testOPath, 0)
			if err := os.Chmod(fmt.Sprintf("/proc/self/fd/%d", procOP.Fd()), 0o600); !errors.Is(err, os.DSTErrUnsupportedFS) {
				t.Fatalf("Chmod(/proc/self/fd/<proc_opath>) = %v, want DSTErrUnsupportedFS", err)
			}
			_ = procOP.Close()

			rc, _ := liveF.SyscallConn()
			nested := 0
			if err := rc.Control(func(fd1 uintptr) {
				nested++
				if err2 := rc.Control(func(fd2 uintptr) {
					if fd1 == fd2 {
						nested++
					}
				}); err2 != nil {
					t.Fatalf("nested Control: %v", err2)
				}
			}); err != nil || nested != 2 {
				t.Fatalf("re-entrant Control = (%d, %v), want (2, nil)", nested, err)
			}

			_ = os.Mkdir("/tmp/disc_setfl", 0o755)
			discSetflDead := false
			_ = os.DSTAttachTestBackendMount("/tmp/disc_setfl", os.DSTTestMountBackendHooks{
				Disconnected: func() bool { return discSetflDead },
			})
			_ = os.WriteFile("/tmp/disc_setfl/f", []byte("x"), 0o644)
			discF, _ := os.OpenFile("/tmp/disc_setfl/f", os.O_RDWR, 0)
			discSetflDead = true
			if _, ferr := rawFcntlCall(int(discF.Fd()), syscall.F_SETFL, syscall.O_APPEND); !errors.Is(ferr, syscall.ENOTCONN) {
				t.Fatalf("F_SETFL on disconnected mount = %v, want ENOTCONN", ferr)
			}
			_ = discF.Close()
			_ = rawUmount2Call(mustCStr("/tmp/disc_setfl"), syscall.MNT_DETACH)

			simulation.FailDisk("h")
			if _, rerr := syscall.Read(int(liveF.Fd()), nil); !errors.Is(rerr, syscall.EIO) {
				t.Fatalf("0-len Read under FailDisk = %v, want EIO", rerr)
			}
			if _, werr := syscall.Write(int(liveF.Fd()), nil); !errors.Is(werr, syscall.EIO) {
				t.Fatalf("0-len Write under FailDisk = %v, want EIO", werr)
			}
			simulation.HealDisk("h")
			_ = liveF.Close()

			close(p2Hold)
			<-p2Done
			_ = p1TaskOP.Close()
			_ = p1FDOP.Close()
			_ = p1NSOP.Close()
			_ = p1StatRD.Close()
		})
	})

	simulation.RunWith(4160, simulation.Options{PID: 1}, func() {
		simulation.Host("h", func() {
			// Shared root-process /proc/1 and sibling-namespace Process /proc/<pid> handles stay live
			// and report their owning task's PIDNamespace (never the caller's) across isolated PIDNamespaces.
			rootTaskOP, err := os.OpenFile("/proc/1", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			rootNSRL, err := os.Readlink("/proc/1/ns/pid")
			if err != nil {
				t.Fatal(err)
			}
			rootNSFI, err := os.Stat("/proc/1/ns/pid")
			if err != nil {
				t.Fatal(err)
			}
			rootStatRD, err := os.Open("/proc/1/stat")
			if err != nil {
				t.Fatal(err)
			}
			nsAHold := make(chan struct{})
			nsADone := make(chan struct{})
			type nsAHandles struct {
				taskOP *os.File
				nsRL   string
				nsFI   os.FileInfo
			}
			nsACh := make(chan nsAHandles, 1)
			go func() {
				defer close(nsADone)
				simulation.ProcessWith("ns_peer_a", simulation.ProcessConfig{PIDNamespace: "peer_ns_a"}, func() {
					top, e1 := os.OpenFile("/proc/self", testOPath|syscall.O_DIRECTORY, 0)
					rl, e2 := os.Readlink("/proc/self/ns/pid")
					fi, e3 := os.Stat("/proc/self/ns/pid")
					if e1 != nil || e2 != nil || e3 != nil {
						panic(fmt.Sprintf("ns_peer_a setup: %v / %v / %v", e1, e2, e3))
					}
					nsACh <- nsAHandles{taskOP: top, nsRL: rl, nsFI: fi}
					<-nsAHold
				})
			}()
			peerA := <-nsACh
			simulation.ProcessWith("ns_child", simulation.ProcessConfig{PIDNamespace: "iso_ns"}, func() {
				childNSRL, err := os.Readlink("/proc/self/ns/pid")
				if err != nil || childNSRL == rootNSRL || childNSRL == peerA.nsRL || rootNSRL == peerA.nsRL {
					t.Fatalf("distinct PIDNamespaces collided: root=%q peerA=%q child=%q err=%v", rootNSRL, peerA.nsRL, childNSRL, err)
				}
				childNSFI, err := os.Stat("/proc/self/ns/pid")
				if err != nil {
					t.Fatal(err)
				}
				rootJump := fmt.Sprintf("/proc/self/fd/%d", rootTaskOP.Fd())
				if rl, err := os.Readlink(rootJump); err != nil || rl != "/proc/1" {
					t.Fatalf("cross-PIDNamespace Readlink(rootTaskOP) = (%q, %v), want (/proc/1, nil)", rl, err)
				}
				if rl, err := os.Readlink(rootJump + "/ns/pid"); err != nil || rl != rootNSRL {
					t.Fatalf("cross-PIDNamespace Readlink(rootTaskOP/ns/pid) = (%q, %v), want (%q, nil)", rl, err, rootNSRL)
				}
				rootViaFD, err := os.OpenFile(rootJump+"/ns/pid", testOPath, 0)
				if err != nil {
					t.Fatalf("cross-PIDNamespace OpenFile(rootTaskOP/ns/pid) = %v", err)
				}
				rootViaFI, err := rootViaFD.Stat()
				_ = rootViaFD.Close()
				if err != nil || !os.SameFile(rootViaFI, rootNSFI) || os.SameFile(rootViaFI, childNSFI) {
					t.Fatalf("cross-PIDNamespace root ns/pid SameFile mismatch: err=%v eqRoot=%v eqChild=%v",
						err, os.SameFile(rootViaFI, rootNSFI), os.SameFile(rootViaFI, childNSFI))
				}

				peerAJump := fmt.Sprintf("/proc/self/fd/%d", peerA.taskOP.Fd())
				if rl, err := os.Readlink(peerAJump + "/ns/pid"); err != nil || rl != peerA.nsRL {
					t.Fatalf("cross-PIDNamespace Readlink(peerA/ns/pid) = (%q, %v), want (%q, nil)", rl, err, peerA.nsRL)
				}
				peerViaFD, err := rawOpenatCall(int(peerA.taskOP.Fd()), mustCStr("ns/pid"), testOPath, 0)
				if err != nil {
					t.Fatalf("cross-PIDNamespace openat(peerA, ns/pid) = %v", err)
				}
				peerViaFile := os.NewFile(uintptr(peerViaFD), "peerA-ns")
				peerViaFI, err := peerViaFile.Stat()
				peerViaRL, rlErr := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", peerViaFile.Fd()))
				_ = peerViaFile.Close()
				if err != nil || rlErr != nil || peerViaRL != peerA.nsRL || !os.SameFile(peerViaFI, peerA.nsFI) || os.SameFile(peerViaFI, childNSFI) {
					t.Fatalf("cross-PIDNamespace peerA ns/pid mismatch: rl=%q(%v) want=%q eqPeer=%v eqChild=%v",
						peerViaRL, rlErr, peerA.nsRL, os.SameFile(peerViaFI, peerA.nsFI), os.SameFile(peerViaFI, childNSFI))
				}

				var buf [32]byte
				if n, err := rootStatRD.Read(buf[:]); err != nil || n == 0 {
					t.Fatalf("cross-PIDNamespace rootStatRD.Read = (%d, %v), want (>0, nil)", n, err)
				}
				if _, err := rawOpenatCall(int(rootTaskOP.Fd()), mustCStr("stat/.."), testOPath, 0); !errors.Is(err, syscall.ENOTDIR) {
					t.Fatalf("cross-PIDNamespace openat(rootTaskOP, stat/..) = %v, want ENOTDIR", err)
				}
			})
			close(nsAHold)
			<-nsADone
			_ = peerA.taskOP.Close()
			_ = rootTaskOP.Close()
			_ = rootStatRD.Close()
		})
	})

	simulation.RunWith(425, simulation.Options{PID: 1}, func() {
		simulation.Host("h", func() {
			for _, p := range []string{
				"/proc/self/fd/01",
				"/proc/self/fd/99999999999",
				"/proc/99999999999/stat",
				"/proc/sys/other",
				"/proc/sys/kernel/other",
			} {
				if _, err := os.Stat(p); !errors.Is(err, syscall.ENOENT) {
					t.Fatalf("Stat(%q) = %v, want ENOENT", p, err)
				}
			}
			if err := rawMknodAt(testATFdCwd, mustCStr("/proc/new_fifo/"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("mknodat(/proc/new_fifo/) = %v, want ENOENT", err)
			}

			if err := os.MkdirAll("/tmp/emroot/a/b", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("a/b", "/tmp/emroot/sym_two"); err != nil {
				t.Fatal(err)
			}
			emRoot, err := os.OpenRoot("/tmp/emroot")
			if err != nil {
				t.Fatal(err)
			}
			prevLow := os.DSTSetCurrentProcLowestFreeFD(maxVirtFD)
			_, emErr := emRoot.OpenFile("sym_two/", os.O_RDONLY, 0)
			os.DSTSetCurrentProcLowestFreeFD(prevLow)
			_ = emRoot.Close()
			if !errors.Is(emErr, syscall.EMFILE) {
				t.Fatalf("Root.OpenFile(sym_two/) at EMFILE = %v, want EMFILE", emErr)
			}

			if err := os.MkdirAll("/tmp/wedged", 0o755); err != nil {
				t.Fatal(err)
			}
			var wedgedDisc bool
			if err := os.DSTAttachTestBackendMount("/tmp/wedged", os.DSTTestMountBackendHooks{
				FSType:       "fuse.test",
				Source:       "test",
				Disconnected: func() bool { return wedgedDisc },
			}); err != nil {
				t.Fatalf("DSTAttachTestBackendMount: %v", err)
			}
			wOP, err := os.OpenFile("/tmp/wedged", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("OpenFile(/tmp/wedged, O_PATH): %v", err)
			}
			wedgedDisc = true
			_, jumpDiscErr := os.Stat(fmt.Sprintf("/proc/self/fd/%d", wOP.Fd()))
			_ = wOP.Close()
			_ = syscall.Unmount("/tmp/wedged", syscall.MNT_DETACH)
			if !errors.Is(jumpDiscErr, syscall.ENOTCONN) {
				t.Fatalf("Stat(/proc/self/fd/<disconnected>) = %v, want ENOTCONN", jumpDiscErr)
			}

			simulation.SlowDisk("h", 5*time.Millisecond)
			randDirF, err := os.OpenFile("/proc/sys/kernel/random", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("OpenFile(/proc/sys/kernel/random, O_PATH): %v", err)
			}
			defer randDirF.Close()
			bootFD, oerr := rawOpenatCall(int(randDirF.Fd()), mustCStr("boot_id"), syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
			if oerr != nil {
				t.Fatalf("openat(randomDirFD, boot_id): %v", oerr)
			}
			var buf [64]byte
			n, rerr := syscall.Read(bootFD, buf[:])
			if fcntlRes, ferr := rawFcntlCall(bootFD, syscall.F_SETFL, syscall.O_NOATIME); !errors.Is(ferr, syscall.EPERM) || fcntlRes != -1 {
				t.Fatalf("fcntl(boot_id, F_SETFL, O_NOATIME) = (%d, %v), want (-1, EPERM)", fcntlRes, ferr)
			}
			_ = syscall.Close(bootFD)
			if rerr != nil || n != 37 {
				t.Fatalf("read(bootFD) = (%d, %v), want 37 bytes", n, rerr)
			}
			simulation.UnslowDisk("h")
		})
	})
}

func TestDSTVirtualFDOvermountAndCrashHostBoundaries(t *testing.T) {
	simulation.Run(435, func() {
		simulation.Host("h", func() {
			bootCheck, err := os.Open("/proc/sys/kernel/random/boot_id")
			if err != nil {
				t.Fatal(err)
			}
			bootFD := int(bootCheck.Fd())
			_ = bootCheck.Close()

			// Ungranted host *os.File SyscallConn() fence, O_PATH /proc WriteAt EBADF,
			// Close(badVirtFD) with non-empty table, Pwrite(closedVirtFD), and 0-FD child Dup* EBADF.
			var pe *os.PathError
			if _, err := os.Stdin.SyscallConn(); err == nil || !errors.As(err, &pe) || pe.Op != "syscallconn" {
				t.Fatalf("os.Stdin.SyscallConn() = %v, want fenced *os.PathError(op=syscallconn)", err)
			}
			procStatOP, err := os.OpenFile("/proc/self/stat", testOPath, 0)
			if err != nil {
				t.Fatalf("OpenFile(/proc/self/stat, O_PATH): %v", err)
			}
			if _, err := procStatOP.WriteAt([]byte("x"), 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("O_PATH /proc/self/stat WriteAt = %v, want EBADF", err)
			}
			if err := syscall.Close(testVirtualFDBase + 7777); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("Close(unallocated virtFD with live table) = %v, want EBADF", err)
			}
			_ = procStatOP.Close()
			if _, err := syscall.Pwrite(bootFD, []byte("x"), 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("Pwrite(closed virtFD) = %v, want EBADF", err)
			}
			simulation.Process("zero_table_dup_ebadf", func() {
				if _, derr := rawDupCall(testVirtualFDBase); !errors.Is(derr, syscall.EBADF) {
					t.Fatalf("rawDupCall in untouched Process = %v, want EBADF", derr)
				}
				if _, derr := rawDup2Call(testVirtualFDBase, testVirtualFDBase+1); !errors.Is(derr, syscall.EBADF) {
					t.Fatalf("rawDup2Call in untouched Process = %v, want EBADF", derr)
				}
			})

			// Overmounted recursive-bind /proc parent ".." follow + /proc root RESOLVE_BENEATH ".." EXDEV.
			procRootOP, err := os.OpenFile("/proc", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("OpenFile(/proc, O_PATH): %v", err)
			}
			_, beneathProcErr := rawOpenat2Call(int(procRootOP.Fd()), "..", testOpenHow{
				Flags:   testOPath,
				Resolve: testResolveBeneath,
			})
			_ = procRootOP.Close()
			if !errors.Is(beneathProcErr, syscall.EXDEV) {
				t.Fatalf("openat2(/proc, .., RESOLVE_BENEATH) = %v, want EXDEV", beneathProcErr)
			}
			if err := os.MkdirAll("/tmp/bindroot", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := rawMountCall(mustCStr("/"), mustCStr("/tmp/bindroot"), nil, syscall.MS_BIND|syscall.MS_REC, nil); err != nil {
				t.Fatalf("MS_BIND|MS_REC / -> /tmp/bindroot: %v", err)
			}
			bindProcF, err := os.OpenFile("/tmp/bindroot/proc", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("OpenFile(/tmp/bindroot/proc): %v", err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/bindroot"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatalf("overmount /tmp/bindroot tmpfs: %v", err)
			}
			if err := os.WriteFile("/tmp/bindroot/in_overmount", []byte("ok"), 0o644); err != nil {
				t.Fatal(err)
			}
			overFD, err := rawOpenatCall(int(bindProcF.Fd()), mustCStr("../in_overmount"), syscall.O_RDONLY, 0)
			if err != nil {
				t.Fatalf("openat(bindProcFD, ../in_overmount) = %v, want nil", err)
			}
			_ = syscall.Close(overFD)
			_ = bindProcF.Close()
			_ = rawUmount2Call(mustCStr("/tmp/bindroot"), syscall.MNT_DETACH)
			_ = rawUmount2Call(mustCStr("/tmp/bindroot"), syscall.MNT_DETACH)

			// Synced /mp/sub across CrashHost (with open /proc file on host) + SlowDisk RESOLVE_NO_XDEV "sub/.." overmount EXDEV.
			if err := os.MkdirAll("/mp/sub", 0o755); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{"/mp/sub", "/mp", "/"} {
				df, derr := os.Open(p)
				if derr != nil {
					t.Fatal(derr)
				}
				_ = df.Sync()
				_ = df.Close()
			}
			liveProcBeforeCrash, err := os.Open("/proc/self/stat")
			if err != nil {
				t.Fatal(err)
			}
			_ = liveProcBeforeCrash
		})
		simulation.CrashHost("h")
		simulation.Host("h", func() {
			mpF, err := os.OpenFile("/mp", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("post-CrashHost OpenFile(/mp): %v", err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/mp"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatalf("overmount /mp tmpfs: %v", err)
			}
			simulation.SlowDisk("h", 2*time.Millisecond)
			_, xdevErr := rawOpenat2Call(int(mpF.Fd()), "sub/..", testOpenHow{
				Flags:   syscall.O_RDONLY,
				Resolve: testResolveNoXdev,
			})
			simulation.UnslowDisk("h")
			_ = mpF.Close()
			_ = rawUmount2Call(mustCStr("/mp"), syscall.MNT_DETACH)
			if !errors.Is(xdevErr, syscall.EXDEV) {
				t.Fatalf("SlowDisk openat2(mpFD, sub/.., RESOLVE_NO_XDEV) = %v, want EXDEV", xdevErr)
			}
		})
	})
}
