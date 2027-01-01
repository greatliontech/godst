// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

func TestDSTAtStatAndAccessFaultMatrix(t *testing.T) {
	simulation.Run(21, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/fstat_m", 0o755); err != nil {
				t.Fatal(err)
			}
			reg := "/tmp/fstat_m/reg"
			fifo := "/tmp/fstat_m/fifo"
			sym := "/tmp/fstat_m/sym"
			if err := os.WriteFile(reg, []byte("ok"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mknod(fifo, syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("reg", sym); err != nil {
				t.Fatal(err)
			}

			dirF, _ := os.OpenFile("/tmp/fstat_m", testOPath|syscall.O_DIRECTORY, 0)
			defer dirF.Close()
			dfd := int(dirF.Fd())
			regOP, _ := os.OpenFile(reg, testOPath, 0)
			defer regOP.Close()
			procStatOP, _ := os.OpenFile("/proc/self/stat", testOPath, 0)
			defer procStatOP.Close()
			procFDDirOP, _ := os.OpenFile("/proc/self/fd", testOPath|syscall.O_DIRECTORY, 0)
			defer procFDDirOP.Close()
			pr, pw, _ := os.Pipe()
			defer pr.Close()
			defer pw.Close()

			unissuedVFD := testVirtualFDBase + 99999
			longPath := append(bytes.Repeat([]byte("a"), 4096), 0)

			// Valid controls first.
			var st syscall.Stat_t
			var sx atStatx
			if err := rawFstatatCall(dfd, mustCStr("reg"), &st, 0); err != nil {
				t.Fatalf("valid fstatat: %v", err)
			}
			if err := rawStatxCall(dfd, mustCStr("reg"), 0, atStatxBasicAndMnt, &sx); err != nil {
				t.Fatalf("valid statx: %v", err)
			}
			if err := rawFaccessat2Call(dfd, mustCStr("reg"), 6, 0); err != nil {
				t.Fatalf("valid faccessat2: %v", err)
			}
			if err := rawFaccessat2Call(int(procStatOP.Fd()), mustCStr(""), 4, atFlagEmptyPath); err != nil {
				t.Fatalf("valid faccessat2(/proc/self/stat, R_OK): %v", err)
			}
			if err := rawFaccessat2Call(int(procFDDirOP.Fd()), mustCStr("."), 5, 0); err != nil {
				t.Fatalf("valid faccessat2(/proc/self/fd/.): %v", err)
			}
			if err := rawFaccessat2Call(int(pr.Fd()), mustCStr(""), 0, atFlagEmptyPath); err != nil {
				t.Fatalf("valid faccessat2(pipe, F_OK): %v", err)
			}

			// Single-fault controls for fstatat, fstat, statx, and faccessat2.
			for _, tc := range []struct {
				name string
				err  error
				want syscall.Errno
			}{
				{"fstatat-bad-flags", rawFstatatCall(unissuedVFD, nil, nil, 0x200), syscall.EINVAL},
				{"fstatat-null-path", rawFstatatCall(dfd, nil, &st, 0), syscall.EFAULT},
				{"fstatat-long-path", rawFstatatCall(dfd, &longPath[0], &st, 0), syscall.ENAMETOOLONG},
				{"fstatat-empty-no-flag", rawFstatatCall(unissuedVFD, mustCStr(""), &st, 0), syscall.ENOENT},
				{"fstatat-bad-dirfd", rawFstatatCall(unissuedVFD, mustCStr("reg"), &st, 0), syscall.EBADF},
				{"fstatat-empty-bad-dirfd", rawFstatatCall(unissuedVFD, mustCStr(""), &st, atFlagEmptyPath), syscall.EBADF},
				{"fstatat-notdir-vfs", rawFstatatCall(int(regOP.Fd()), mustCStr("x"), &st, 0), syscall.ENOTDIR},
				{"fstatat-notdir-proc", rawFstatatCall(int(procStatOP.Fd()), mustCStr("x"), &st, 0), syscall.ENOTDIR},
				{"fstatat-notdir-pipe", rawFstatatCall(int(pr.Fd()), mustCStr("x"), &st, 0), syscall.ENOTDIR},
				{"fstatat-null-buf", rawFstatatCall(dfd, mustCStr("reg"), nil, 0), syscall.EFAULT},
				{"fstatat-missing-null-buf", rawFstatatCall(dfd, mustCStr("missing"), nil, 0), syscall.ENOENT},
				{"statx-bad-flags", rawStatxCall(unissuedVFD, nil, 0x200, atStatxBasicAndMnt, nil), syscall.EINVAL},
				{"statx-sync-both", rawStatxCall(unissuedVFD, nil, atFlagStatxSyncType, atStatxBasicAndMnt, nil), syscall.EINVAL},
				{"statx-reserved-mask", rawStatxCall(unissuedVFD, nil, 0, atStatxReservedMask, nil), syscall.EINVAL},
				{"statx-null-path", rawStatxCall(dfd, nil, 0, atStatxBasicAndMnt, &sx), syscall.EFAULT},
				{"statx-long-path", rawStatxCall(dfd, &longPath[0], 0, atStatxBasicAndMnt, &sx), syscall.ENAMETOOLONG},
				{"statx-empty-no-flag", rawStatxCall(unissuedVFD, mustCStr(""), 0, atStatxBasicAndMnt, &sx), syscall.ENOENT},
				{"statx-bad-dirfd", rawStatxCall(unissuedVFD, mustCStr("reg"), 0, atStatxBasicAndMnt, &sx), syscall.EBADF},
				{"statx-null-buf", rawStatxCall(dfd, mustCStr("reg"), 0, atStatxBasicAndMnt, nil), syscall.EFAULT},
				{"statx-missing-null-buf", rawStatxCall(dfd, mustCStr("missing"), 0, atStatxBasicAndMnt, nil), syscall.ENOENT},
				{"faccess-bad-flags", rawFaccessat2Call(unissuedVFD, nil, 0, 0x400), syscall.EINVAL},
				{"faccess-bad-mode", rawFaccessat2Call(unissuedVFD, nil, 8, 0), syscall.EINVAL},
				{"faccess-null-path", rawFaccessat2Call(dfd, nil, 0, 0), syscall.EFAULT},
				{"faccess-long-path", rawFaccessat2Call(dfd, &longPath[0], 0, 0), syscall.ENAMETOOLONG},
				{"faccess-missing", rawFaccessat2Call(dfd, mustCStr("missing"), 0, 0), syscall.ENOENT},
				{"faccess-proc-w", rawFaccessat2Call(int(procStatOP.Fd()), mustCStr(""), 2, atFlagEmptyPath), syscall.EACCES},
				{"faccess-pipe-x", rawFaccessat2Call(int(pr.Fd()), mustCStr(""), 1, atFlagEmptyPath), syscall.EACCES},
			} {
				if !errors.Is(tc.err, tc.want) {
					t.Fatalf("%s = %v, want %v", tc.name, tc.err, tc.want)
				}
			}

			// Exited task /proc/<pid>/fd O_PATH handle returns ENOENT on fstatat, faccessat2, and utimensat.
			var deadFDDir int
			done := make(chan struct{})
			go simulation.Process("short_lived", func() {
				defer close(done)
				p := fmt.Sprintf("/proc/%d/fd", os.Getpid())
				fd, err := rawOpenatCall(testATFdCwd, mustCStr(p), testOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					panic(err)
				}
				deadFDDir = fd
			})
			<-done
			// Re-open dead task's /proc/<pid>/fd before exit in a surviving process to hold a live FD to a dead task's fd dir.
			pidCh := make(chan int, 1)
			releaseCh := make(chan struct{})
			exitedCh := make(chan struct{})
			go simulation.Process("victim_proc", func() {
				defer close(exitedCh)
				pidCh <- os.Getpid()
				<-releaseCh
			})
			vpid := <-pidCh
			deadTaskDir, err := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/%d", vpid)), testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("open /proc/%d: %v", vpid, err)
			}
			deadFDDir, err = rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/%d/fd", vpid)), testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatalf("open /proc/%d/fd: %v", vpid, err)
			}
			close(releaseCh)
			<-exitedCh
			if err := rawFstatatCall(deadFDDir, mustCStr(""), &st, atFlagEmptyPath); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("fstatat(dead /proc/pid/fd, AT_EMPTY_PATH) = %v, want ENOENT", err)
			}
			for _, m := range []uint32{0, 1, 4} {
				if err := rawFaccessat2Call(deadFDDir, mustCStr(""), m, atFlagEmptyPath); err != nil {
					t.Fatalf("faccessat2(dead /proc/pid/fd, mode=%d, AT_EMPTY_PATH) = %v, want nil", m, err)
				}
				if err := rawFaccessat2Call(deadTaskDir, mustCStr(""), m, atFlagEmptyPath); !errors.Is(err, syscall.ESRCH) {
					t.Fatalf("faccessat2(dead /proc/pid, mode=%d, AT_EMPTY_PATH) = %v, want ESRCH", m, err)
				}
			}
			if err := rawFaccessat2Call(deadFDDir, mustCStr(""), 2, atFlagEmptyPath); !errors.Is(err, syscall.EACCES) {
				t.Fatalf("faccessat2(dead /proc/pid/fd, W_OK, AT_EMPTY_PATH) = %v, want EACCES", err)
			}
			if err := rawFaccessat2Call(deadTaskDir, mustCStr(""), 2, atFlagEmptyPath); !errors.Is(err, syscall.EPERM) {
				t.Fatalf("faccessat2(dead /proc/pid, W_OK, AT_EMPTY_PATH) = %v, want EPERM", err)
			}
			ts := [2]syscall.Timespec{{Sec: 100, Nsec: 0}, {Sec: 100, Nsec: 0}}
			if err := rawUtimensatCall(deadFDDir, mustCStr(""), &ts, atFlagEmptyPath); err != nil {
				t.Fatalf("utimensat(dead /proc/pid/fd, AT_EMPTY_PATH) = %v, want nil", err)
			}
			if err := rawUtimensatCall(deadTaskDir, mustCStr(""), nil, atFlagEmptyPath); !errors.Is(err, syscall.EPERM) {
				t.Fatalf("utimensat(dead /proc/pid, NULL, AT_EMPTY_PATH) = %v, want EPERM", err)
			}
			_ = syscall.Close(deadTaskDir)
			_ = syscall.Close(deadFDDir)
		})
	})
}

func TestDSTAtCwdChmodChownUtimensFaultMatrix(t *testing.T) {
	simulation.Run(22, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/mut_m/ro_sb", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll("/tmp/mut_m/ro_mnt", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/mut_m/ro_sb"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatal(err)
			}
			regRO := "/tmp/mut_m/ro_sb/f"
			fifoRO := "/tmp/mut_m/ro_sb/fifo"
			symRO := "/tmp/mut_m/ro_sb/sym"
			if err := os.WriteFile(regRO, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mknod(fifoRO, syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("f", symRO); err != nil {
				t.Fatal(err)
			}

			// Open writable handles BEFORE bind-mounting ro_mnt read-only (keeping ro_sb writable first for open handles!).
			regRW, err := os.OpenFile(regRO, os.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer regRW.Close()
			fifoRW, err := os.OpenFile(fifoRO, os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fifoRW.Close()

			if err := rawMountCall(mustCStr("/tmp/mut_m/ro_sb"), mustCStr("/tmp/mut_m/ro_mnt"), nil, syscall.MS_BIND, nil); err != nil {
				t.Fatal(err)
			}
			if err := rawMountCall(nil, mustCStr("/tmp/mut_m/ro_mnt"), nil, syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, nil); err != nil {
				t.Fatal(err)
			}
			roRegFD, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/mut_m/ro_mnt/f"), syscall.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(roRegFD)
			roFifoFD, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/mut_m/ro_mnt/fifo"), syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(roFifoFD)

			procStatRD, err := rawOpenatCall(testATFdCwd, mustCStr("/proc/self/stat"), syscall.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(procStatRD)
			procBootRD, err := rawOpenatCall(testATFdCwd, mustCStr("/proc/sys/kernel/random/boot_id"), syscall.O_RDONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(procBootRD)
			procFDDirOP, err := rawOpenatCall(testATFdCwd, mustCStr("/proc/self/fd"), testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(procFDDirOP)

			pr, pw, _ := os.Pipe()
			defer pr.Close()
			defer pw.Close()

			unissuedVFD := testVirtualFDBase + 88888
			longPath := append(bytes.Repeat([]byte("c"), 4096), 0)

			// Chdir and Fchdir fault controls + /proc directory fence refusals.
			if _, _, e := syscall.Syscall(syscall.SYS_CHDIR, 0, 0, 0); e != syscall.EFAULT {
				t.Fatalf("chdir(NULL) = %v, want EFAULT", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_CHDIR, uintptr(unsafe.Pointer(&longPath[0])), 0, 0); e != syscall.ENAMETOOLONG {
				t.Fatalf("chdir(long) = %v, want ENAMETOOLONG", e)
			}
			pEmpty := mustCStr("")
			if _, _, e := syscall.Syscall(syscall.SYS_CHDIR, uintptr(unsafe.Pointer(pEmpty)), 0, 0); e != syscall.ENOENT {
				t.Fatalf("chdir(\"\") = %v, want ENOENT", e)
			}
			pProcFile := mustCStr("/proc/self/stat")
			if _, _, e := syscall.Syscall(syscall.SYS_CHDIR, uintptr(unsafe.Pointer(pProcFile)), 0, 0); e != syscall.ENOTDIR {
				t.Fatalf("chdir(/proc/self/stat) = %v, want ENOTDIR", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_FCHDIR, uintptr(unissuedVFD), 0, 0); e != syscall.EBADF {
				t.Fatalf("fchdir(unissued) = %v, want EBADF", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_FCHDIR, uintptr(procStatRD), 0, 0); e != syscall.ENOTDIR {
				t.Fatalf("fchdir(/proc/self/stat) = %v, want ENOTDIR", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_FCHDIR, pr.Fd(), 0, 0); e != syscall.ENOTDIR {
				t.Fatalf("fchdir(pipe) = %v, want ENOTDIR", e)
			}
			assertRawFencePanic(t, "chdir(/proc)", func() {
				p := mustCStr("/proc")
				_, _, _ = syscall.Syscall(syscall.SYS_CHDIR, uintptr(unsafe.Pointer(p)), 0, 0)
				runtime.KeepAlive(p)
			})
			assertRawFencePanic(t, "fchdir(/proc/self/fd)", func() {
				_, _, _ = syscall.Syscall(syscall.SYS_FCHDIR, uintptr(procFDDirOP), 0, 0)
			})

			// Fchmod and Fchown on /proc, FIFO, pipe, and read-only mounts.
			_, _, fchownTrap, _, _, _ := atTrapChownFamily()
			if _, _, e := syscall.Syscall(syscall.SYS_FCHMOD, uintptr(unissuedVFD), 0o600, 0); e != syscall.EBADF {
				t.Fatalf("fchmod(unissued) = %v, want EBADF", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_FCHMOD, uintptr(procStatRD), 0o600, 0); e != syscall.EPERM {
				t.Fatalf("fchmod(/proc/self/stat) = %v, want EPERM", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_FCHMOD, uintptr(roRegFD), 0o600, 0); e != syscall.EROFS {
				t.Fatalf("fchmod(roRegFD) = %v, want EROFS", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_FCHMOD, uintptr(roFifoFD), 0o600, 0); e != syscall.EROFS {
				t.Fatalf("fchmod(roFifoFD) = %v, want EROFS", e)
			}
			if _, _, e := syscall.Syscall(syscall.SYS_FCHMOD, fifoRW.Fd(), 0o640, 0); e != 0 {
				t.Fatalf("valid fchmod(fifoRW) = %v", e)
			}
			if _, _, e := syscall.Syscall(fchownTrap, uintptr(unissuedVFD), 7777, 7777); e != syscall.EBADF {
				t.Fatalf("fchown(unissued) = %v, want EBADF", e)
			}
			if _, _, e := syscall.Syscall(fchownTrap, uintptr(procStatRD), 7777, 7777); e != 0 {
				t.Fatalf("fchown(/proc/self/stat, 7777) = %v, want 0", e)
			}
			if _, _, e := syscall.Syscall(fchownTrap, uintptr(procStatRD), 99999, 7777); e != syscall.EPERM {
				t.Fatalf("fchown(/proc/self/stat, 99999) = %v, want EPERM", e)
			}
			if _, _, e := syscall.Syscall(fchownTrap, uintptr(procBootRD), 7777, 7777); e != syscall.EPERM {
				t.Fatalf("fchown(boot_id, 7777) = %v, want EPERM", e)
			}
			if _, _, e := syscall.Syscall(fchownTrap, pr.Fd(), 7777, 7777); e != 0 {
				t.Fatalf("fchown(pipe, 7777) = %v, want 0", e)
			}
			if _, _, e := syscall.Syscall(fchownTrap, fifoRW.Fd(), 7777, 7777); e != 0 {
				t.Fatalf("fchown(fifoRW, 7777) = %v, want 0", e)
			}
			if _, _, e := syscall.Syscall(fchownTrap, uintptr(roFifoFD), 7777, 7777); e != syscall.EROFS {
				t.Fatalf("fchown(roFifoFD) = %v, want EROFS", e)
			}

			// Utimensat futimens and path modes across FIFO, anonPipe, /proc, and EROFS.
			goodTS := [2]syscall.Timespec{{Sec: 1700500000, Nsec: 0}, {Sec: 1700500000, Nsec: 0}}
			badTS := [2]syscall.Timespec{{Sec: 1700500000, Nsec: -5}, {Sec: 1700500000, Nsec: 0}}
			if err := rawUtimensatCall(unissuedVFD, nil, &goodTS, 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("futimens(unissued) = %v, want EBADF", err)
			}
			if err := rawUtimensatCall(roRegFD, nil, &goodTS, 0); !errors.Is(err, syscall.EROFS) {
				t.Fatalf("futimens(roRegFD) = %v, want EROFS", err)
			}
			if err := rawUtimensatCall(roFifoFD, nil, &goodTS, 0); !errors.Is(err, syscall.EROFS) {
				t.Fatalf("futimens(roFifoFD) = %v, want EROFS", err)
			}
			if err := rawUtimensatCall(int(fifoRW.Fd()), nil, &goodTS, 0); err != nil {
				t.Fatalf("valid futimens(fifoRW) = %v", err)
			}
			if err := rawUtimensatCall(procStatRD, nil, &goodTS, 0); err != nil {
				t.Fatalf("valid futimens(/proc/self/stat) = %v, want nil", err)
			}
			if err := rawUtimensatCall(procBootRD, nil, &goodTS, 0); !errors.Is(err, syscall.EPERM) {
				t.Fatalf("futimens(boot_id) = %v, want EPERM", err)
			}
			if err := rawUtimensatCall(int(pr.Fd()), mustCStr(""), &badTS, atFlagEmptyPath); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("utimensat(pipe, AT_EMPTY_PATH, badNsec) = %v, want EINVAL", err)
			}
			if err := rawUtimensatCall(int(pr.Fd()), mustCStr(""), &goodTS, atFlagEmptyPath); err != nil {
				t.Fatalf("valid utimensat(pipe, AT_EMPTY_PATH) = %v", err)
			}
			if err := rawUtimensatCall(testATFdCwd, mustCStr("/proc/self/stat"), &badTS, 0); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("utimensat(/proc/self/stat, badNsec) = %v, want EINVAL", err)
			}
			if err := rawUtimensatCall(testATFdCwd, mustCStr("/proc/self/stat"), &goodTS, 0); err != nil {
				t.Fatalf("valid utimensat(/proc/self/stat, goodTS) = %v", err)
			}
			if err := rawUtimensatCall(testATFdCwd, mustCStr("/proc/sys/kernel/random/boot_id"), &goodTS, 0); !errors.Is(err, syscall.EPERM) {
				t.Fatalf("utimensat(boot_id, goodTS) = %v, want EPERM", err)
			}
		})
	})
}

func TestDSTAtNamespaceSlowDiskAndRawFenceMatrix(t *testing.T) {
	simulation.Run(23, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/ns_m/a", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll("/tmp/ns_m/tmpfs_mp", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/ns_m/tmpfs_mp"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/tmp/ns_m/a/f", []byte("disk"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/tmp/ns_m/tmpfs_mp/tf", []byte("ram"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("f", "/tmp/ns_m/a/s"); err != nil {
				t.Fatal(err)
			}

			opDiskDir, _ := os.OpenFile("/tmp/ns_m/a", testOPath|syscall.O_DIRECTORY, 0)
			defer opDiskDir.Close()
			opTmpDir, _ := os.OpenFile("/tmp/ns_m/tmpfs_mp", testOPath|syscall.O_DIRECTORY, 0)
			defer opTmpDir.Close()
			opDiskFile, _ := os.OpenFile("/tmp/ns_m/a/f", testOPath, 0)
			defer opDiskFile.Close()
			opTmpFile, _ := os.OpenFile("/tmp/ns_m/tmpfs_mp/tf", testOPath, 0)
			defer opTmpFile.Close()
			procStatOP, _ := os.OpenFile("/proc/self/stat", testOPath, 0)
			defer procStatOP.Close()

			unissuedVFD := testVirtualFDBase + 77777
			longPath := append(bytes.Repeat([]byte("z"), 4096), 0)

			// Dual-anchor (linkat / renameat2) and single-anchor error precedence controls.
			for _, tc := range []struct {
				name string
				err  error
				want syscall.Errno
			}{
				{"linkat-old-null", rawLinkatCall(int(opDiskDir.Fd()), nil, unissuedVFD, nil, 0), syscall.EFAULT},
				{"linkat-old-empty-noflag", rawLinkatCall(unissuedVFD, mustCStr(""), unissuedVFD, nil, 0), syscall.ENOENT},
				{"linkat-old-badfd", rawLinkatCall(unissuedVFD, mustCStr("f"), int(opDiskDir.Fd()), mustCStr("n"), 0), syscall.EBADF},
				{"linkat-old-empty-badfd", rawLinkatCall(unissuedVFD, mustCStr(""), int(opDiskDir.Fd()), mustCStr("n"), atFlagEmptyPath), syscall.EBADF},
				{"linkat-old-notdir-proc", rawLinkatCall(int(procStatOP.Fd()), mustCStr("x"), int(opDiskDir.Fd()), mustCStr("n"), 0), syscall.ENOTDIR},
				{"linkat-old-notdir-vfs", rawLinkatCall(int(opDiskFile.Fd()), mustCStr("x"), int(opDiskDir.Fd()), mustCStr("n"), 0), syscall.ENOTDIR},
				{"linkat-new-null", rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), unissuedVFD, nil, 0), syscall.EFAULT},
				{"linkat-new-long", rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), unissuedVFD, &longPath[0], 0), syscall.ENAMETOOLONG},
				{"linkat-new-empty", rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), unissuedVFD, mustCStr(""), 0), syscall.ENOENT},
				{"linkat-new-badfd", rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), unissuedVFD, mustCStr("n"), 0), syscall.EBADF},
				{"linkat-new-notdir", rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), int(opDiskFile.Fd()), mustCStr("n"), 0), syscall.ENOTDIR},
				{"linkat-into-proc-new", rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), testATFdCwd, mustCStr("/proc/new_hard"), 0), syscall.ENOENT},
				{"linkat-into-proc-exist", rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), testATFdCwd, mustCStr("/proc/self/stat"), 0), syscall.EEXIST},
				{"symlinkat-old-null", rawSymlinkatCall(nil, unissuedVFD, mustCStr("x")), syscall.EFAULT},
				{"symlinkat-new-null", rawSymlinkatCall(mustCStr("t"), int(opDiskDir.Fd()), nil), syscall.EFAULT},
				{"symlinkat-into-proc", rawSymlinkatCall(mustCStr("t"), testATFdCwd, mustCStr("/proc/new_sym")), syscall.ENOENT},
				{"mkdirat-into-proc", rawMkdiratCall(testATFdCwd, mustCStr("/proc/new_dir"), 0o755), syscall.ENOENT},
				{"unlinkat-proc-file", rawUnlinkatCall(testATFdCwd, mustCStr("/proc/self/stat"), 0), syscall.EPERM},
				{"unlinkat-root", rawUnlinkatCall(testATFdCwd, mustCStr("/"), 0), syscall.EISDIR},
				{"rmdir-root", rawUnlinkatCall(testATFdCwd, mustCStr("/"), atFlagRemoveDir), syscall.EBUSY},
				{"renameat2-into-proc", rawRenameat2Call(int(opDiskDir.Fd()), mustCStr("f"), testATFdCwd, mustCStr("/proc/new_ren"), 0), syscall.EXDEV},
			} {
				if !errors.Is(tc.err, tc.want) {
					t.Fatalf("%s = %v, want %v", tc.name, tc.err, tc.want)
				}
			}

			// SlowDisk preflight probe coverage across disk (charged) vs tmpfs/proc (uncharged).
			simulation.SlowDisk("h", 10*time.Millisecond)
			t0 := time.Now()
			var st syscall.Stat_t
			_ = rawFstatatCall(int(opTmpDir.Fd()), mustCStr("tf"), &st, 0)
			_ = rawRenameat2Call(int(opTmpDir.Fd()), mustCStr("tf"), int(opTmpDir.Fd()), mustCStr("tf2"), 0)
			_ = rawLinkatCall(int(opTmpFile.Fd()), mustCStr(""), int(opTmpDir.Fd()), mustCStr("tf_hard"), atFlagEmptyPath)
			if got := time.Since(t0); got != 0 {
				t.Fatalf("SlowDisk charged tmpfs *at calls %v, want 0", got)
			}

			t1 := time.Now()
			_ = rawFstatatCall(int(opDiskDir.Fd()), mustCStr("f"), &st, 0)
			_ = rawFchmodat2Call(int(opDiskFile.Fd()), mustCStr(""), 0o640, atFlagEmptyPath)
			_ = rawLinkatCall(int(opDiskDir.Fd()), mustCStr("f"), int(opDiskDir.Fd()), mustCStr("f_hard"), 0)
			_ = rawLinkatCall(int(opDiskFile.Fd()), mustCStr(""), int(opDiskDir.Fd()), mustCStr("f_empty_hard"), atFlagEmptyPath)
			_ = rawRenameat2Call(int(opDiskDir.Fd()), mustCStr("f_hard"), int(opDiskDir.Fd()), mustCStr("f_hard2"), 0)
			if got := time.Since(t1); got < 50*time.Millisecond {
				t.Fatalf("SlowDisk charged disk *at calls %v, want >= 50ms", got)
			}
			simulation.UnslowDisk("h")

			// Real host FD (dirfd = 3 / fd = 3) and legacy old-stat raw fence refusals.
			verifyAtHostFDFences(t)
			verifyAtRemainingEmitterMatrix(t)
			verifyAtNegativeFDsPathMaxAndProcNamespace(t)
		})
	})
}

func verifyAtRemainingEmitterMatrix(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll("/tmp/rem_m/sb_ro", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("/tmp/rem_m/mnt_ro", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/rem_m/sb_ro"), mustCStr("tmpfs"), 0, nil); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile("/tmp/rem_m/sb_ro/f400", []byte("x"), 0o400)
	_ = os.WriteFile("/tmp/rem_m/sb_ro/f600", []byte("x"), 0o600)
	_ = os.Symlink("f600", "/tmp/rem_m/sb_ro/sym")
	if err := rawMountCall(mustCStr("/tmp/rem_m/sb_ro"), mustCStr("/tmp/rem_m/mnt_ro"), nil, syscall.MS_BIND, nil); err != nil {
		t.Fatal(err)
	}
	if err := rawMountCall(nil, mustCStr("/tmp/rem_m/mnt_ro"), nil, syscall.MS_BIND|syscall.MS_REMOUNT|syscall.MS_RDONLY, nil); err != nil {
		t.Fatal(err)
	}

	// MNT_READONLY faccessat2: 0400 -> EACCES, 0600 -> EROFS. Then SB_RDONLY: 0400 -> EROFS!
	if err := rawFaccessat2Call(testATFdCwd, mustCStr("/tmp/rem_m/mnt_ro/f400"), 2, 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("MNT_READONLY faccessat2(0400, W_OK) = %v, want EACCES", err)
	}
	if err := rawFaccessat2Call(testATFdCwd, mustCStr("/tmp/rem_m/mnt_ro/f600"), 2, 0); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("MNT_READONLY faccessat2(0600, W_OK) = %v, want EROFS", err)
	}
	if err := rawMountCall(nil, mustCStr("/tmp/rem_m/sb_ro"), nil, syscall.MS_REMOUNT|syscall.MS_RDONLY, nil); err != nil {
		t.Fatal(err)
	}
	if err := rawFaccessat2Call(testATFdCwd, mustCStr("/tmp/rem_m/sb_ro/f400"), 2, 0); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("SB_RDONLY faccessat2(0400, W_OK) = %v, want EROFS", err)
	}

	// AT_FDCWD + AT_EMPTY_PATH, getcwd ENOENT/ERANGE/EFAULT, readlinkat <=0 and NULL EFAULT, and /proc unmodeled fence.
	var st syscall.Stat_t
	if err := rawFstatatCall(testATFdCwd, mustCStr(""), &st, atFlagEmptyPath); err != nil {
		t.Fatalf("fstatat(AT_FDCWD, \"\", AT_EMPTY_PATH) = %v", err)
	}
	if err := rawFaccessat2Call(testATFdCwd, mustCStr(""), 0, atFlagEmptyPath); err != nil {
		t.Fatalf("faccessat2(AT_FDCWD, \"\", F_OK, AT_EMPTY_PATH) = %v", err)
	}
	if err := rawLinkatCall(testATFdCwd, mustCStr(""), testATFdCwd, mustCStr("/tmp/rem_m/cwd_link"), atFlagEmptyPath); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("linkat(AT_FDCWD, \"\", AT_EMPTY_PATH) = %v, want EPERM", err)
	}
	if err := rawLinkatCall(testATFdCwd, mustCStr("/tmp/rem_m/sb_ro/sym"), testATFdCwd, mustCStr("/tmp/rem_m/xdev_sym"), atFlagSymlinkFollow); !errors.Is(err, syscall.EXDEV) {
		t.Fatalf("linkat(AT_SYMLINK_FOLLOW cross-mount) = %v, want EXDEV", err)
	}

	origWD, _ := os.Getwd()
	_ = os.Mkdir("/tmp/rem_m/unl_cwd", 0o755)
	_ = os.Chdir("/tmp/rem_m/unl_cwd")
	if _, _, e := syscall.Syscall(syscall.SYS_GETCWD, 0, 1, 0); e != syscall.ERANGE {
		t.Fatalf("getcwd(NULL, 1) = %v, want ERANGE", e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_GETCWD, 0, 4096, 0); e != syscall.EFAULT {
		t.Fatalf("getcwd(NULL, 4096) = %v, want EFAULT", e)
	}
	_ = os.Remove("/tmp/rem_m/unl_cwd")
	if _, _, e := syscall.Syscall(syscall.SYS_GETCWD, 0, 0, 0); e != syscall.ENOENT {
		t.Fatalf("getcwd(unlinked cwd, NULL, 0) = %v, want ENOENT", e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_GETCWD, 0, 4096, 0); e != syscall.ENOENT {
		t.Fatalf("getcwd(unlinked cwd) = %v, want ENOENT", e)
	}
	_ = os.Chdir(origWD)

	if _, err := rawReadlinkatCall(testATFdCwd, mustCStr("/tmp/rem_m/sb_ro/sym"), 0, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("readlinkat(sz=0) = %v, want EINVAL", err)
	}
	if _, err := rawReadlinkatCall(testATFdCwd, mustCStr("/tmp/rem_m/sb_ro/sym"), 0, 8); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("readlinkat(sym, NULL, 8) = %v, want EFAULT", err)
	}
	var rl [16]byte
	assertRawFencePanic(t, "readlinkat(/proc/unmodeled)", func() {
		_, _ = rawReadlinkatCall(testATFdCwd, mustCStr("/proc/unmodeled_dst_leaf"), uintptr(unsafe.Pointer(&rl[0])), uintptr(len(rl)))
	})

	// Bad flags on fchmodat2, fchownat, linkat, unlinkat, plus utimensat [OMIT, OMIT], (AT_FDCWD, NULL),
	// futimens(pipe), and /proc immutable EPERM vs non-owner NULL EACCES.
	if err := rawFchmodat2Call(testATFdCwd, nil, 0o600, 0x200); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("fchmodat2 bad flags = %v, want EINVAL", err)
	}
	if err := rawFchownatCall(testATFdCwd, nil, -1, -1, 0x200); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("fchownat bad flags = %v, want EINVAL", err)
	}
	if err := rawLinkatCall(testATFdCwd, nil, testATFdCwd, nil, 0x100); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("linkat bad flags = %v, want EINVAL", err)
	}
	if err := rawUnlinkatCall(testATFdCwd, nil, 0x100); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("unlinkat bad flags = %v, want EINVAL", err)
	}

	omitBoth := [2]syscall.Timespec{{Sec: 0, Nsec: atUtimeOmit}, {Sec: 0, Nsec: atUtimeOmit}}
	if err := rawUtimensatCall(testATFdCwd, nil, &omitBoth, 0x999); err != nil {
		t.Fatalf("utimensat([OMIT, OMIT]) = %v, want nil", err)
	}
	nowOmit := [2]syscall.Timespec{{Sec: 0, Nsec: atUtimeNow}, {Sec: 0, Nsec: atUtimeOmit}}
	if err := rawUtimensatCall(testATFdCwd, nil, &nowOmit, 0x200); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("utimensat bad flags = %v, want EINVAL", err)
	}
	if err := rawUtimensatCall(testATFdCwd, nil, &nowOmit, 0); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("utimensat(AT_FDCWD, NULL) = %v, want EFAULT", err)
	}
	pr, pw, _ := os.Pipe()
	if err := rawUtimensatCall(int(pr.Fd()), nil, &nowOmit, 0x100); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("futimens bad flags = %v, want EINVAL", err)
	}
	if err := rawUtimensatCall(int(pr.Fd()), nil, &nowOmit, 0); err != nil {
		t.Fatalf("futimens(pipe, [NOW, OMIT]) = %v", err)
	}
	_ = pr.Close()
	_ = pw.Close()

	if err := rawUtimensatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/%d", os.Getpid())), nil, 0); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("utimensat(/proc/<pid>, NULL) = %v, want EPERM", err)
	}
	if err := rawUtimensatCall(testATFdCwd, mustCStr("/proc/sys/kernel/random/boot_id"), nil, 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("utimensat(boot_id, NULL) = %v, want EACCES", err)
	}
	if err := rawUtimensatCall(testATFdCwd, mustCStr("/proc/mounts"), nil, atFlagSymlinkNoFollow); err != nil {
		t.Fatalf("utimensat(/proc/mounts, NULL, AT_SYMLINK_NOFOLLOW) = %v, want nil", err)
	}
	if err := rawUtimensatCall(testATFdCwd, mustCStr("/proc/mounts"), &nowOmit, atFlagSymlinkNoFollow); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("utimensat(/proc/mounts, explicit, AT_SYMLINK_NOFOLLOW) = %v, want EPERM", err)
	}
	longUtimePath := append(bytes.Repeat([]byte("u"), 4096), 0)
	if err := rawUtimensatCall(testATFdCwd, &longUtimePath[0], &omitBoth, 0); err != nil {
		t.Fatalf("utimensat(longPath, [OMIT, OMIT]) = %v, want nil", err)
	}
	if err := rawUtimensatCall(testATFdCwd, &longUtimePath[0], &nowOmit, 0); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("utimensat(longPath, [NOW, OMIT]) = %v, want ENAMETOOLONG", err)
	}

	// SlowDisk preflight probe error arms across single-anchor and dual-anchor helpers.
	regOP, _ := os.OpenFile("/tmp/rem_m/sb_ro/f600", testOPath, 0)
	procFDDir, _ := os.OpenFile("/proc/self/fd", testOPath|syscall.O_DIRECTORY, 0)
	procStatOP, _ := os.OpenFile("/proc/self/stat", testOPath, 0)
	simulation.SlowDisk("h", 5*time.Millisecond)
	_ = rawFstatatCall(int(regOP.Fd()), mustCStr("child"), &st, 0)
	_ = rawFstatatCall(int(procFDDir.Fd()), mustCStr("."), &st, 0)
	_ = rawLinkatCall(int(procStatOP.Fd()), mustCStr(""), int(regOP.Fd()), mustCStr("x"), atFlagEmptyPath)
	_ = rawLinkatCall(int(procFDDir.Fd()), mustCStr("999999"), testATFdCwd, mustCStr("/tmp/rem_m/x"), 0)
	_ = rawLinkatCall(int(procFDDir.Fd()), mustCStr("."), int(regOP.Fd()), mustCStr("x"), 0)
	_ = rawLinkatCall(int(procFDDir.Fd()), mustCStr("."), testATFdCwd, mustCStr(""), 0)
	simulation.UnslowDisk("h")
	_ = regOP.Close()
	_ = procFDDir.Close()
	_ = procStatOP.Close()

	// Remaining single-fault emitters: statx/faccessat2 AT_SYMLINK_NOFOLLOW, /proc F_OK, chdir missing,
	// futimens(pipe, NULL) and bad nsec, utimensat path AT_SYMLINK_NOFOLLOW / missing / EROFS,
	// symlinkat empty oldpath, renameat2 bad flags and missing new parent, and disconnected mount ENOTCONN.
	var sx atStatx
	if err := rawStatxCall(testATFdCwd, mustCStr("/tmp/rem_m/sb_ro/sym"), atFlagSymlinkNoFollow, atStatxBasicAndMnt, &sx); err != nil {
		t.Fatalf("statx(AT_SYMLINK_NOFOLLOW) = %v", err)
	}
	if err := rawFaccessat2Call(testATFdCwd, mustCStr("/tmp/rem_m/sb_ro/sym"), 0, atFlagSymlinkNoFollow); err != nil {
		t.Fatalf("faccessat2(AT_SYMLINK_NOFOLLOW) = %v", err)
	}
	if err := rawFaccessat2Call(testATFdCwd, mustCStr("/proc/self/stat"), 0, 0); err != nil {
		t.Fatalf("faccessat2(/proc/self/stat, F_OK) = %v", err)
	}
	pMissDir := mustCStr("/tmp/rem_m/no_parent/no_such_dir")
	if _, _, e := syscall.Syscall(syscall.SYS_CHDIR, uintptr(unsafe.Pointer(pMissDir)), 0, 0); e != syscall.ENOENT {
		t.Fatalf("chdir(missing parent) = %v, want ENOENT", e)
	}
	pr2, pw2, _ := os.Pipe()
	badNsecTS := [2]syscall.Timespec{{Sec: 10, Nsec: -9}, {Sec: 10, Nsec: 0}}
	if err := rawUtimensatCall(int(pr2.Fd()), nil, &badNsecTS, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("futimens(pipe, badNsec) = %v, want EINVAL", err)
	}
	if err := rawUtimensatCall(int(pr2.Fd()), nil, nil, 0); err != nil {
		t.Fatalf("futimens(pipe, NULL) = %v", err)
	}
	_ = pr2.Close()
	_ = pw2.Close()

	_ = os.WriteFile("/tmp/rem_m/src_ren", []byte("r"), 0o600)
	if err := rawUtimensatCall(testATFdCwd, mustCStr("/tmp/rem_m/src_ren"), &badNsecTS, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("utimensat(VFS badNsec) = %v, want EINVAL", err)
	}
	procStatOP2, _ := os.OpenFile("/proc/self/stat", testOPath, 0)
	simulation.SlowDisk("h", 5*time.Millisecond)
	if err := rawLinkatCall(testATFdCwd, mustCStr("/tmp/rem_m/src_ren"), int(procStatOP2.Fd()), mustCStr("x"), 0); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("linkat(newdirfd=/proc/self/stat) = %v, want ENOTDIR", err)
	}
	simulation.UnslowDisk("h")
	_ = procStatOP2.Close()

	if err := rawUtimensatCall(testATFdCwd, mustCStr("/tmp/rem_m/no_parent/leaf"), nil, 0); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("utimensat(missing parent) = %v, want ENOENT", err)
	}
	if err := rawUtimensatCall(testATFdCwd, mustCStr("/tmp/rem_m/missing_leaf"), nil, 0); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("utimensat(missing leaf) = %v, want ENOENT", err)
	}
	if err := rawUtimensatCall(testATFdCwd, mustCStr("/tmp/rem_m/sb_ro/sym"), nil, atFlagSymlinkNoFollow); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("utimensat(EROFS sym) = %v, want EROFS", err)
	}
	if err := rawSymlinkatCall(mustCStr(""), testATFdCwd, mustCStr("/tmp/rem_m/x")); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("symlinkat(empty oldpath) = %v, want ENOENT", err)
	}
	if err := rawRenameat2Call(testATFdCwd, mustCStr("/tmp/rem_m/x"), testATFdCwd, mustCStr("/tmp/rem_m/y"), atRenameExchange); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("renameat2(RENAME_EXCHANGE) = %v, want EINVAL", err)
	}
	if err := rawRenameat2Call(testATFdCwd, mustCStr("/tmp/rem_m/src_ren"), testATFdCwd, mustCStr("/tmp/rem_m/no_parent/dst"), 0); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("renameat2(missing new parent) = %v, want ENOENT", err)
	}

	verifyAtDisconnectedMountControls(t)
}

func verifyAtDisconnectedMountControls(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll("/tmp/disc_mp", 0o755); err != nil {
		t.Fatal(err)
	}
	disconnected := false
	if err := os.DSTAttachTestBackendMount("/tmp/disc_mp", os.DSTTestMountBackendHooks{
		FSType:       "fuse.test",
		Source:       "test",
		Magic:        0x65735546,
		Disconnected: func() bool { return disconnected },
	}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mknod("/tmp/disc_mp/fifo", syscall.S_IFIFO|0o600, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/tmp/disc_mp/f", []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	discDirF, err := os.OpenFile("/tmp/disc_mp", testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer discDirF.Close()
	discFileF, err := os.OpenFile("/tmp/disc_mp/f", testOPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer discFileF.Close()
	discFifoRW, err := os.OpenFile("/tmp/disc_mp/fifo", os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer discFifoRW.Close()

	origWD, _ := os.Getwd()
	_ = os.Chdir("/tmp/disc_mp")
	disconnected = true

	var st syscall.Stat_t
	simulation.SlowDisk("h", 5*time.Millisecond)
	if err := rawFstatatCall(testATFdCwd, mustCStr(""), &st, atFlagEmptyPath); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("fstatat(disconnected AT_FDCWD, AT_EMPTY_PATH) = %v, want ENOTCONN", err)
	}
	if err := rawFstatatCall(int(discFileF.Fd()), mustCStr(""), &st, atFlagEmptyPath); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("fstatat(disconnected O_PATH, AT_EMPTY_PATH) = %v, want ENOTCONN", err)
	}
	if err := rawFstatatCall(int(discDirF.Fd()), mustCStr("f"), &st, 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("fstatat(disconnected dirfd, rel) = %v, want ENOTCONN", err)
	}
	if err := rawLinkatCall(int(discFileF.Fd()), mustCStr(""), testATFdCwd, mustCStr("/tmp/rem_m/disc_lk"), atFlagEmptyPath); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("linkat(disconnected O_PATH, AT_EMPTY_PATH) = %v, want ENOTCONN", err)
	}
	if err := rawLinkatCall(int(discDirF.Fd()), mustCStr("f"), testATFdCwd, mustCStr("/tmp/rem_m/disc_lk2"), 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("linkat(disconnected olddirfd, rel) = %v, want ENOTCONN", err)
	}
	if err := rawLinkatCall(testATFdCwd, mustCStr("/tmp/rem_m/src_ren"), int(discDirF.Fd()), mustCStr("new_in_disc"), 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("linkat(disconnected newdirfd, rel) = %v, want ENOTCONN", err)
	}
	if err := rawUtimensatCall(int(discFifoRW.Fd()), nil, nil, 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("futimens(disconnected FIFO) = %v, want ENOTCONN", err)
	}
	simulation.UnslowDisk("h")
	disconnected = false
	_ = os.Chdir(origWD)
}

func verifyAtHostFDFences(t *testing.T) {
	t.Helper()
	fstatatTrap, _, _, fstatTrap, statxTrap := atTrapStatFamily()
	_, _, utimens64Trap := atTrapMiscFamily()
	_, _, fchownTrap, _, _, fchown16Trap := atTrapChownFamily()
	_, _, _, renameat2Trap, _, _, _, _, _ := atTrapNamespaceFamily()

	const hostFD uintptr = 3
	pRel := mustCStr("rel")
	pEmpty := mustCStr("")
	var st syscall.Stat_t
	var sx atStatx
	var buf [16]byte
	omitTS := [2]syscall.Timespec{{Sec: 0, Nsec: atUtimeOmit}, {Sec: 0, Nsec: atUtimeOmit}}

	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"fstatat(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall6(fstatatTrap, hostFD, uintptr(unsafe.Pointer(pRel)), uintptr(unsafe.Pointer(&st)), 0, 0, 0)
		}},
		{"fstatat(hostFD, empty)", func() {
			_, _, _ = syscall.Syscall6(fstatatTrap, hostFD, uintptr(unsafe.Pointer(pEmpty)), uintptr(unsafe.Pointer(&st)), atFlagEmptyPath, 0, 0)
		}},
		{"statx(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall6(statxTrap, hostFD, uintptr(unsafe.Pointer(pRel)), 0, atStatxBasicAndMnt, uintptr(unsafe.Pointer(&sx)), 0)
		}},
		{"faccessat2(hostFD, rel)", func() { _, _, _ = syscall.Syscall6(atSysFaccessat2, hostFD, uintptr(unsafe.Pointer(pRel)), 0, 0, 0, 0) }},
		{"fchdir(hostFD)", func() { _, _, _ = syscall.Syscall(syscall.SYS_FCHDIR, hostFD, 0, 0) }},
		{"fchmodat2(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall6(atSysFchmodat2, hostFD, uintptr(unsafe.Pointer(pRel)), 0o600, 0, 0, 0)
		}},
		{"fchmod(hostFD)", func() { _, _, _ = syscall.Syscall(syscall.SYS_FCHMOD, hostFD, 0o600, 0) }},
		{"utimensat(hostFD, NULL, omit)", func() {
			_, _, _ = syscall.Syscall6(syscall.SYS_UTIMENSAT, hostFD, 0, uintptr(unsafe.Pointer(&omitTS)), 0, 0, 0)
		}},
		{"utimensat(hostFD, rel, omit)", func() {
			_, _, _ = syscall.Syscall6(syscall.SYS_UTIMENSAT, hostFD, uintptr(unsafe.Pointer(pRel)), uintptr(unsafe.Pointer(&omitTS)), 0, 0, 0)
		}},
		{"utimensat(hostFD, empty, omit)", func() {
			_, _, _ = syscall.Syscall6(syscall.SYS_UTIMENSAT, hostFD, uintptr(unsafe.Pointer(pEmpty)), uintptr(unsafe.Pointer(&omitTS)), atFlagEmptyPath, 0, 0)
		}},
		{"fchownat(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall6(syscall.SYS_FCHOWNAT, hostFD, uintptr(unsafe.Pointer(pRel)), 7777, 7777, 0, 0)
		}},
		{"fchown(hostFD)", func() { _, _, _ = syscall.Syscall(fchownTrap, hostFD, 7777, 7777) }},
		{"linkat(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall6(syscall.SYS_LINKAT, hostFD, uintptr(unsafe.Pointer(pRel)), hostFD, uintptr(unsafe.Pointer(pRel)), 0, 0)
		}},
		{"symlinkat(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall(syscall.SYS_SYMLINKAT, uintptr(unsafe.Pointer(pRel)), hostFD, uintptr(unsafe.Pointer(pRel)))
		}},
		{"readlinkat(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall6(syscall.SYS_READLINKAT, hostFD, uintptr(unsafe.Pointer(pRel)), uintptr(unsafe.Pointer(&buf[0])), 8, 0, 0)
		}},
		{"renameat2(hostFD, rel)", func() {
			_, _, _ = syscall.Syscall6(renameat2Trap, hostFD, uintptr(unsafe.Pointer(pRel)), hostFD, uintptr(unsafe.Pointer(pRel)), 0, 0)
		}},
		{"unlinkat(hostFD, rel)", func() { _, _, _ = syscall.Syscall(syscall.SYS_UNLINKAT, hostFD, uintptr(unsafe.Pointer(pRel)), 0) }},
		{"mkdirat(hostFD, rel)", func() { _, _, _ = syscall.Syscall(syscall.SYS_MKDIRAT, hostFD, uintptr(unsafe.Pointer(pRel)), 0o755) }},
	} {
		assertRawFencePanic(t, tc.name, tc.fn)
	}
	if fstatTrap != ^uintptr(0) {
		assertRawFencePanic(t, "fstat(hostFD)", func() {
			_, _, _ = syscall.Syscall(fstatTrap, hostFD, uintptr(unsafe.Pointer(&st)), 0)
		})
	}
	if utimens64Trap != ^uintptr(0) {
		var ts64 [2][2]int64
		assertRawFencePanic(t, "utimensat64(hostFD, NULL)", func() {
			_, _, _ = syscall.Syscall6(utimens64Trap, hostFD, 0, uintptr(unsafe.Pointer(&ts64)), 0, 0, 0)
		})
	}
	if fchown16Trap != ^uintptr(0) {
		assertRawFencePanic(t, "fchown16(hostFD)", func() {
			_, _, _ = syscall.Syscall(fchown16Trap, hostFD, 0xffff, 0xffff)
		})
	}
	if runtime.GOARCH == "386" || runtime.GOARCH == "arm" {
		for _, oldStatTrap := range []uintptr{18, 28, 84, 106, 107, 108} {
			trap := oldStatTrap
			assertRawFencePanic(t, fmt.Sprintf("legacy-oldstat(%d)", trap), func() {
				_, _, _ = syscall.Syscall(trap, uintptr(unsafe.Pointer(pRel)), uintptr(unsafe.Pointer(&st)), 0)
			})
		}
	} else if runtime.GOARCH == "ppc64" || runtime.GOARCH == "ppc64le" {
		for _, oldStatTrap := range []uintptr{18, 28, 84} {
			trap := oldStatTrap
			assertRawFencePanic(t, fmt.Sprintf("legacy-oldstat(%d)", trap), func() {
				_, _, _ = syscall.Syscall(trap, uintptr(unsafe.Pointer(pRel)), uintptr(unsafe.Pointer(&st)), 0)
			})
		}
	}
	runtime.KeepAlive(pRel)
	runtime.KeepAlive(pEmpty)
}

func verifyAtNegativeFDsPathMaxAndProcNamespace(t *testing.T) {
	t.Helper()
	_, _, _, fstatTrap, _ := atTrapStatFamily()
	_, _, fchownTrap, _, _, _ := atTrapChownFamily()

	// 1. openat2(AT_FDCWD, "/...", RESOLVE_IN_ROOT) confines to cwd rather than root "/".
	origWD, _ := os.Getwd()
	if err := os.MkdirAll("/tmp/inroot_cwd/sub", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/tmp/inroot_cwd/sub/inside", []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("/tmp/inroot_cwd/sub"); err != nil {
		t.Fatal(err)
	}
	inRootFD, err := rawOpenat2Call(testATFdCwd, "/inside", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveInRoot})
	if err != nil {
		t.Fatalf("openat2(AT_FDCWD, /inside, RESOLVE_IN_ROOT) = %v, want nil", err)
	}
	_ = syscall.Close(inRootFD)
	if _, err := rawOpenat2Call(testATFdCwd, "/tmp", testOpenHow{Flags: syscall.O_RDONLY, Resolve: testResolveInRoot}); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("openat2(AT_FDCWD, /tmp, RESOLVE_IN_ROOT) = %v, want ENOENT", err)
	}
	_ = os.Chdir(origWD)

	// 2. Negative non-AT_FDCWD descriptors (such as int(closedSimFile.Fd()) == -1 and -500)
	// return EBADF cleanly instead of hitting the raw host-FD panic fence.
	closedF, err := os.Open("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	_ = closedF.Close()
	negFD := int(closedF.Fd())
	if negFD != -1 {
		t.Fatalf("closed *os.File.Fd() = %d, want -1", negFD)
	}
	var st syscall.Stat_t
	var sx atStatx
	var stfs syscall.Statfs_t
	var rlBuf [16]byte
	omitBoth := [2]syscall.Timespec{{Sec: 0, Nsec: atUtimeOmit}, {Sec: 0, Nsec: atUtimeOmit}}
	for _, badNeg := range []int{negFD, -500} {
		if err := rawFstatatCall(badNeg, mustCStr("rel"), &st, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fstatat(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if err := rawFstatatCall(badNeg, mustCStr("/tmp"), &st, 0); err != nil {
			t.Fatalf("fstatat(%d, /tmp) = %v, want nil", badNeg, err)
		}
		if err := rawFstatatCall(badNeg, mustCStr(""), &st, atFlagEmptyPath); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fstatat(%d, \"\", AT_EMPTY_PATH) = %v, want EBADF", badNeg, err)
		}
		if fstatTrap != ^uintptr(0) {
			if _, _, e := syscall.Syscall(fstatTrap, uintptr(badNeg), uintptr(unsafe.Pointer(&st)), 0); e != syscall.EBADF {
				t.Fatalf("fstat(%d) = %v, want EBADF", badNeg, e)
			}
		}
		if err := rawStatxCall(badNeg, mustCStr("rel"), 0, atStatxBasicAndMnt, &sx); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("statx(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if err := rawFaccessat2Call(badNeg, mustCStr("rel"), 0, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("faccessat2(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if _, _, e := syscall.Syscall(syscall.SYS_FCHDIR, uintptr(badNeg), 0, 0); e != syscall.EBADF {
			t.Fatalf("fchdir(%d) = %v, want EBADF", badNeg, e)
		}
		if err := rawFchmodat2Call(badNeg, mustCStr("rel"), 0o600, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fchmodat2(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if _, _, e := syscall.Syscall(syscall.SYS_FCHMOD, uintptr(badNeg), 0o600, 0); e != syscall.EBADF {
			t.Fatalf("fchmod(%d) = %v, want EBADF", badNeg, e)
		}
		if err := rawUtimensatCall(badNeg, nil, &omitBoth, 0x999); err != nil {
			t.Fatalf("utimensat(%d, NULL, [OMIT, OMIT]) = %v, want nil", badNeg, err)
		}
		if err := rawUtimensatCall(badNeg, mustCStr("rel"), &omitBoth, 0); err != nil {
			t.Fatalf("utimensat(%d, rel, [OMIT, OMIT]) = %v, want nil", badNeg, err)
		}
		if err := rawUtimensatCall(badNeg, nil, nil, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("utimensat(%d, NULL, nil) = %v, want EBADF", badNeg, err)
		}
		if err := rawUtimensatCall(badNeg, mustCStr("rel"), nil, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("utimensat(%d, rel, nil) = %v, want EBADF", badNeg, err)
		}
		if err := rawFchownatCall(badNeg, mustCStr("rel"), -1, -1, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fchownat(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if _, _, e := syscall.Syscall(fchownTrap, uintptr(badNeg), 7777, 7777); e != syscall.EBADF {
			t.Fatalf("fchown(%d) = %v, want EBADF", badNeg, e)
		}
		if err := rawLinkatCall(badNeg, mustCStr("rel"), testATFdCwd, mustCStr("/tmp/neg_lnk"), 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("linkat(old=%d) = %v, want EBADF", badNeg, err)
		}
		if err := rawSymlinkatCall(mustCStr("t"), badNeg, mustCStr("rel")); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("symlinkat(new=%d) = %v, want EBADF", badNeg, err)
		}
		if _, err := rawReadlinkatCall(badNeg, mustCStr("rel"), uintptr(unsafe.Pointer(&rlBuf[0])), 8); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("readlinkat(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if err := rawRenameat2Call(badNeg, mustCStr("rel"), testATFdCwd, mustCStr("/tmp/neg_ren"), 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("renameat2(old=%d) = %v, want EBADF", badNeg, err)
		}
		if err := rawUnlinkatCall(badNeg, mustCStr("rel"), 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("unlinkat(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if err := rawMkdiratCall(badNeg, mustCStr("rel"), 0o755); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("mkdirat(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if _, err := rawOpenatCall(badNeg, mustCStr("rel"), syscall.O_RDONLY, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("openat(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if err := rawMknodAt(badNeg, mustCStr("rel"), syscall.S_IFIFO|0o600, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("mknodat(%d, rel) = %v, want EBADF", badNeg, err)
		}
		if _, err := rawDupCall(badNeg); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("dup(%d) = %v, want EBADF", badNeg, err)
		}
		if _, err := rawFcntlCall(badNeg, syscall.F_GETFD, 0); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fcntl(%d, F_GETFD) = %v, want EBADF", badNeg, err)
		}
		if err := syscall.Fstatfs(badNeg, &stfs); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fstatfs(%d) = %v, want EBADF", badNeg, err)
		}
		if err := syscall.Flock(badNeg, syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("flock(%d) = %v, want EBADF", badNeg, err)
		}
		if err := syscall.Fsync(badNeg); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fsync(%d) = %v, want EBADF", badNeg, err)
		}
		if err := syscall.Fdatasync(badNeg); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fdatasync(%d) = %v, want EBADF", badNeg, err)
		}
		if err := syscall.Fallocate(badNeg, 0, 0, 4096); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("fallocate(%d) = %v, want EBADF", badNeg, err)
		}
		if _, err := syscall.Mmap(badNeg, 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED); !errors.Is(err, syscall.EBADF) {
			t.Fatalf("mmap(%d, MAP_SHARED) = %v, want EBADF", badNeg, err)
		}
	}

	// 3. SYS_GETCWD and /proc/self/fd/<vfd> readlink PATH_MAX (4096 including NUL) boundary:
	// len == 4095 succeeds while len >= 4096 fails ENAMETOOLONG ahead of ERANGE and EFAULT,
	// whereas os.Getwd() still formats paths longer than 4096 bytes.
	const basePMax = "/tmp/pmax_cwd"
	if err := os.MkdirAll(basePMax, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(basePMax); err != nil {
		t.Fatal(err)
	}
	curLen := len(basePMax)
	seg200 := string(bytes.Repeat([]byte("d"), 200))
	for curLen+201 < 4095 {
		if err := rawMkdiratCall(testATFdCwd, mustCStr(seg200), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(seg200); err != nil {
			t.Fatal(err)
		}
		curLen += 201
	}
	tailSeg := string(bytes.Repeat([]byte("x"), 4095-curLen-1))
	if err := rawMkdiratCall(testATFdCwd, mustCStr(tailSeg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tailSeg); err != nil {
		t.Fatal(err)
	}
	op4095, err := os.OpenFile(".", testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var buf8k [8192]byte
	r1Fit, _, eFit := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&buf8k[0])), uintptr(len(buf8k)), 0)
	if eFit != 0 || r1Fit != 4096 {
		t.Fatalf("getcwd(len=4095) = (r1=%d, err=%v), want (4096, 0)", r1Fit, eFit)
	}
	if rl4095, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", op4095.Fd())); err != nil || len(rl4095) != 4095 {
		t.Fatalf("Readlink(/proc/self/fd len=4095) = (len=%d, err=%v), want (4095, nil)", len(rl4095), err)
	}
	_ = op4095.Close()

	if err := rawMkdiratCall(testATFdCwd, mustCStr("y"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir("y"); err != nil {
		t.Fatal(err)
	}
	op4097, err := os.OpenFile(".", testOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_GETCWD, uintptr(unsafe.Pointer(&buf8k[0])), uintptr(len(buf8k)), 0); e != syscall.ENAMETOOLONG {
		t.Fatalf("getcwd(len=4097, 8192) = %v, want ENAMETOOLONG", e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_GETCWD, 0, 1, 0); e != syscall.ENAMETOOLONG {
		t.Fatalf("getcwd(len=4097, NULL, 1) = %v, want ENAMETOOLONG ahead of ERANGE", e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_GETCWD, 0, 8192, 0); e != syscall.ENAMETOOLONG {
		t.Fatalf("getcwd(len=4097, NULL, 8192) = %v, want ENAMETOOLONG ahead of EFAULT", e)
	}
	if _, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", op4097.Fd())); !errors.Is(err, syscall.ENAMETOOLONG) {
		t.Fatalf("Readlink(/proc/self/fd len=4097) = %v, want ENAMETOOLONG", err)
	}
	if wdLong, err := os.Getwd(); err != nil || len(wdLong) != 4097 {
		t.Fatalf("os.Getwd() at len=4097 = (len=%d, err=%v), want (4097, nil)", len(wdLong), err)
	}
	_ = op4097.Close()
	_ = os.Chdir(origWD)

	// 4. /proc mountpoint, read-only /proc bind mount, cross-process /proc/<other>/fd DAC,
	// and statx positive distinct mnt_id on pipefs and nsfs.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	var sxRoot, sxProc, sxNS, sxPipe atStatx
	if err := rawStatxCall(testATFdCwd, mustCStr("/"), 0, atStatxBasicAndMnt, &sxRoot); err != nil {
		t.Fatal(err)
	}
	if err := rawStatxCall(testATFdCwd, mustCStr("/proc"), 0, atStatxBasicAndMnt, &sxProc); err != nil {
		t.Fatal(err)
	}
	if err := rawStatxCall(testATFdCwd, mustCStr("/proc/self/ns/pid"), atFlagSymlinkNoFollow, atStatxBasicAndMnt, &sxNS); err != nil {
		t.Fatal(err)
	}
	if err := rawStatxCall(int(pr.Fd()), mustCStr(""), atFlagEmptyPath, atStatxBasicAndMnt, &sxPipe); err != nil {
		t.Fatal(err)
	}
	if sxNS.MntID == 0 || sxPipe.MntID == 0 || sxNS.MntID == sxPipe.MntID || sxPipe.MntID == sxRoot.MntID || sxPipe.MntID == sxProc.MntID {
		t.Fatalf("statx pseudo mnt_ids must be positive and distinct: root=%d proc=%d ns=%d pipe=%d",
			sxRoot.MntID, sxProc.MntID, sxNS.MntID, sxPipe.MntID)
	}

	rLink := fmt.Sprintf("/proc/self/fd/%d", pr.Fd())
	wLink := fmt.Sprintf("/proc/self/fd/%d", pw.Fd())
	for _, tc := range []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"unlink(/proc)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc"), 0), syscall.EISDIR},
		{"rmdir(/proc)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc"), atFlagRemoveDir), syscall.EBUSY},
		{"rename(/proc -> /tmp/x)", rawRenameat2Call(testATFdCwd, mustCStr("/proc"), testATFdCwd, mustCStr("/tmp/proc_ren_dst"), 0), syscall.EBUSY},
		{"unlink(/proc/mounts)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc/mounts"), 0), syscall.EACCES},
		{"rmdir(/proc/self)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc/self"), atFlagRemoveDir), syscall.EACCES},
		{"unlink(self/fd/r)", rawUnlinkatCall(testATFdCwd, mustCStr(rLink), 0), syscall.EPERM},
		{"rmdir(self/fd/r)", rawUnlinkatCall(testATFdCwd, mustCStr(rLink), atFlagRemoveDir), syscall.ENOTDIR},
		{"rename(self/fd/r -> same, 0)", rawRenameat2Call(testATFdCwd, mustCStr(rLink), testATFdCwd, mustCStr(rLink), 0), 0},
		{"rename(self/fd/r -> same, NOREPLACE)", rawRenameat2Call(testATFdCwd, mustCStr(rLink), testATFdCwd, mustCStr(rLink), atRenameNoreplace), syscall.EEXIST},
		{"rename(self/fd/r -> self/fd/w)", rawRenameat2Call(testATFdCwd, mustCStr(rLink), testATFdCwd, mustCStr(wLink), 0), syscall.EPERM},
		{"rename(/proc/mounts -> /proc/no_such)", rawRenameat2Call(testATFdCwd, mustCStr("/proc/mounts"), testATFdCwd, mustCStr("/proc/no_such"), 0), syscall.ENOENT},
		{"rename(/proc/mounts -> /proc/self/stat)", rawRenameat2Call(testATFdCwd, mustCStr("/proc/mounts"), testATFdCwd, mustCStr("/proc/self/stat"), 0), syscall.EACCES},
	} {
		if tc.want == 0 {
			if tc.err != nil {
				t.Fatalf("%s = %v, want nil", tc.name, tc.err)
			}
		} else if !errors.Is(tc.err, tc.want) {
			t.Fatalf("%s = %v, want %v", tc.name, tc.err, tc.want)
		}
	}

	peerPIDCh := make(chan int, 1)
	peerFDCh := make(chan int, 1)
	peerHold := make(chan struct{})
	peerDone := make(chan struct{})
	go simulation.Process("peer_proc", func() {
		defer close(peerDone)
		f, e := os.Open("/tmp")
		if e != nil {
			panic(e)
		}
		defer f.Close()
		peerPIDCh <- os.Getpid()
		peerFDCh <- int(f.Fd())
		<-peerHold
	})
	peerPID := <-peerPIDCh
	peerVFD := <-peerFDCh
	peerFDDir := fmt.Sprintf("/proc/%d/fd", peerPID)
	peerFDLink := fmt.Sprintf("/proc/%d/fd/%d", peerPID, peerVFD)
	if err := rawFaccessat2Call(testATFdCwd, mustCStr(peerFDDir), 2, 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("faccessat2(%s, W_OK) = %v, want EACCES", peerFDDir, err)
	}
	if err := rawFaccessat2Call(testATFdCwd, mustCStr("/proc/self/fd"), 2, 0); err != nil {
		t.Fatalf("faccessat2(/proc/self/fd, W_OK) = %v, want nil", err)
	}
	if err := rawUnlinkatCall(testATFdCwd, mustCStr(peerFDLink), 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("unlinkat(%s) = %v, want EACCES", peerFDLink, err)
	}
	close(peerHold)
	<-peerDone

	if err := os.MkdirAll("/tmp/rec_root_mp", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := rawMountCall(mustCStr("/"), mustCStr("/tmp/rec_root_mp"), nil, syscall.MS_BIND|testMSRec, nil); err != nil {
		t.Fatal(err)
	}
	var sxClonedProc atStatx
	if err := rawStatxCall(testATFdCwd, mustCStr("/tmp/rec_root_mp/proc"), 0, atStatxBasicAndMnt, &sxClonedProc); err != nil {
		t.Fatalf("statx(cloned /proc) = %v", err)
	}
	if sxClonedProc.MntID == 0 || sxClonedProc.MntID == sxProc.MntID || sxClonedProc.Attributes&atStatxAttrMountRoot == 0 {
		t.Fatalf("statx(cloned /proc) = (mnt=%d, attrs=%#x), want distinct mount root", sxClonedProc.MntID, sxClonedProc.Attributes)
	}
	if err := rawUnlinkatCall(testATFdCwd, mustCStr("/tmp/rec_root_mp/proc"), atFlagRemoveDir); !errors.Is(err, syscall.EBUSY) {
		t.Fatalf("rmdir(cloned /proc) = %v, want EBUSY", err)
	}
	if err := rawRenameat2Call(testATFdCwd, mustCStr("/tmp/rec_root_mp/proc"), testATFdCwd, mustCStr("/tmp/rec_root_mp/proc"), 0); err != nil {
		t.Fatalf("renameat2(cloned /proc -> same, 0) = %v, want nil", err)
	}
	if err := rawRenameat2Call(testATFdCwd, mustCStr("/tmp/rec_root_mp/proc"), testATFdCwd, mustCStr("/tmp/rec_root_mp/proc"), atRenameNoreplace); !errors.Is(err, syscall.EEXIST) {
		t.Fatalf("renameat2(cloned /proc -> same, NOREPLACE) = %v, want EEXIST", err)
	}
	_ = syscall.Unmount("/tmp/rec_root_mp", syscall.MNT_DETACH)

	verifyAtRound2EdgeAndBranchMatrix(t)
}

func verifyAtRound2EdgeAndBranchMatrix(t *testing.T) {
	t.Helper()

	// 1. 64-bit readlinkat signed 32-bit int bufsiz truncation rejects 0x80000000 and
	// 1<<32 with EINVAL and clamps 1<<32|2 to 2 bytes without writing byte 2.
	if err := os.Symlink("abcdef", "/tmp/rl_32cast"); err != nil {
		t.Fatal(err)
	}
	var guardBuf [4]byte
	guardBuf[2], guardBuf[3] = 0xaa, 0xbb
	if _, err := rawReadlinkatCall(testATFdCwd, mustCStr("/tmp/rl_32cast"), uintptr(unsafe.Pointer(&guardBuf[0])), 0x80000000); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("readlinkat(0x80000000) = %v, want EINVAL", err)
	}
	if unsafe.Sizeof(uintptr(0)) == 8 {
		var hiZero uintptr = 1
		hiZero <<= 32
		if _, err := rawReadlinkatCall(testATFdCwd, mustCStr("/tmp/rl_32cast"), uintptr(unsafe.Pointer(&guardBuf[0])), hiZero); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("readlinkat(1<<32) = %v, want EINVAL", err)
		}
		n2, err := rawReadlinkatCall(testATFdCwd, mustCStr("/tmp/rl_32cast"), uintptr(unsafe.Pointer(&guardBuf[0])), hiZero|2)
		if err != nil || n2 != 2 || guardBuf[0] != 'a' || guardBuf[1] != 'b' || guardBuf[2] != 0xaa || guardBuf[3] != 0xbb {
			t.Fatalf("readlinkat(1<<32|2) = (n=%d, err=%v, buf=%x), want (2, nil, 6162aabb)", n2, err, guardBuf)
		}
	}

	// 2. dstLookupNoDentry ".." walk through freshly created uncached intermediate directory.
	if err := os.Mkdir("/tmp/fresh_nodentry_dir", 0o755); err != nil {
		t.Fatal(err)
	}
	var stND syscall.Stat_t
	var sxND atStatx
	if err := rawFstatatCall(testATFdCwd, mustCStr("/tmp/fresh_nodentry_dir/.."), &stND, 0); err != nil {
		t.Fatalf("fstatat(/tmp/fresh_nodentry_dir/..) = %v", err)
	}
	if err := rawStatxCall(testATFdCwd, mustCStr("/tmp/fresh_nodentry_dir/.."), 0, atStatxBasicAndMnt, &sxND); err != nil {
		t.Fatalf("statx(/tmp/fresh_nodentry_dir/..) = %v", err)
	}
	if err := os.Chmod("/tmp/fresh_nodentry_dir/..", os.ModeSticky|0o777); err != nil {
		t.Fatalf("os.Chmod(/tmp/fresh_nodentry_dir/..) = %v", err)
	}

	// 3. O_PATH|O_NOFOLLOW handle on /proc/<pid>/fd/<vfd> readlinkat(fd, "", ...) across live,
	// closed target (ENOENT), and exited peer task (ENOENT).
	tgtF, err := os.Create("/tmp/proc_fd_link_tgt")
	if err != nil {
		t.Fatal(err)
	}
	opOwnLink, err := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d", tgtF.Fd())), testOPath|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatalf("openat(O_PATH|O_NOFOLLOW /proc/self/fd/<vfd>): %v", err)
	}
	var rlOut [128]byte
	nOwn, err := rawReadlinkatCall(opOwnLink, mustCStr(""), uintptr(unsafe.Pointer(&rlOut[0])), uintptr(len(rlOut)))
	if err != nil || string(rlOut[:nOwn]) != "/tmp/proc_fd_link_tgt" {
		t.Fatalf("readlinkat(opOwnLink, \"\") = (%q, %v), want /tmp/proc_fd_link_tgt", string(rlOut[:max(nOwn, 0)]), err)
	}
	_ = tgtF.Close()
	if _, err := rawReadlinkatCall(opOwnLink, mustCStr(""), uintptr(unsafe.Pointer(&rlOut[0])), uintptr(len(rlOut))); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("readlinkat(opOwnLink after target close) = %v, want ENOENT", err)
	}
	_ = syscall.Close(opOwnLink)

	pPIDCh := make(chan int, 1)
	pFDCh := make(chan int, 1)
	pRelease := make(chan struct{})
	pExited := make(chan struct{})
	go simulation.Process("fdlink_peer", func() {
		defer close(pExited)
		pf, e := os.Open("/tmp")
		if e != nil {
			panic(e)
		}
		defer pf.Close()
		pPIDCh <- os.Getpid()
		pFDCh <- int(pf.Fd())
		<-pRelease
	})
	pPID := <-pPIDCh
	pVFD := <-pFDCh
	opPeerLink, err := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/%d/fd/%d", pPID, pVFD)), testOPath|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatalf("openat(O_PATH|O_NOFOLLOW peer fd link): %v", err)
	}
	close(pRelease)
	<-pExited
	if _, err := rawReadlinkatCall(opPeerLink, mustCStr(""), uintptr(unsafe.Pointer(&rlOut[0])), uintptr(len(rlOut))); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("readlinkat(opPeerLink after peer exit) = %v, want ENOENT", err)
	}
	_ = syscall.Close(opPeerLink)

	// 4. Remaining /proc, linkat, readlinkat, chmodat, and pipe chtimes emitter branches.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	rLink := fmt.Sprintf("/proc/self/fd/%d", pr.Fd())
	myTaskDir := fmt.Sprintf("/proc/%d", os.Getpid())

	if err := os.Chtimes(rLink, time.Time{}, time.Time{}); err != nil {
		t.Fatalf("os.Chtimes(pipe, zero, zero) = %v", err)
	}
	if _, err := rawReadlinkatCall(int(pr.Fd()), mustCStr(""), uintptr(unsafe.Pointer(&rlOut[0])), uintptr(len(rlOut))); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("readlinkat(pipeFD, \"\") = %v, want ENOENT", err)
	}

	unlF, err := os.Create("/tmp/unlinked_empty_link")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove("/tmp/unlinked_empty_link")
	if err := rawLinkatCall(int(unlF.Fd()), mustCStr(""), testATFdCwd, mustCStr("/tmp/unlinked_empty_dst"), atFlagEmptyPath); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("linkat(unlinked open fd, AT_EMPTY_PATH) = %v, want ENOENT", err)
	}
	_ = unlF.Close()

	_ = os.Mkdir("/tmp/unl_slash_dir", 0o755)
	for _, tc := range []struct {
		name string
		err  error
		want syscall.Errno
	}{
		{"faccessat2(live /proc/<pid>, F_OK)", rawFaccessat2Call(testATFdCwd, mustCStr(myTaskDir), 0, atFlagSymlinkNoFollow), 0},
		{"faccessat2(live /proc/<pid>, R|X)", rawFaccessat2Call(testATFdCwd, mustCStr(myTaskDir), 5, atFlagSymlinkNoFollow), 0},
		{"mkdirat(/proc/self/stat)", rawMkdiratCall(testATFdCwd, mustCStr("/proc/self/stat"), 0o755), syscall.EEXIST},
		{"unlinkat(/proc/no_such)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc/no_such"), 0), syscall.ENOENT},
		{"unlinkat(/proc/self/stat/)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc/self/stat/"), 0), syscall.ENOTDIR},
		{"unlinkat(/proc/self/fd)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc/self/fd"), 0), syscall.EPERM},
		{"rmdir(/proc/self/fd)", rawUnlinkatCall(testATFdCwd, mustCStr("/proc/self/fd"), atFlagRemoveDir), syscall.EPERM},
		{"unlinkat(VFS dir/, 0)", rawUnlinkatCall(testATFdCwd, mustCStr("/tmp/unl_slash_dir/"), 0), syscall.EISDIR},
		{"linkat(/proc/self/stat/, /tmp/x)", rawLinkatCall(testATFdCwd, mustCStr("/proc/self/stat/"), testATFdCwd, mustCStr("/tmp/proc_sl_lnk"), 0), syscall.ENOTDIR},
		{"renameat2(/proc -> /proc, 0)", rawRenameat2Call(testATFdCwd, mustCStr("/proc"), testATFdCwd, mustCStr("/proc"), 0), 0},
		{"renameat2(/proc -> /proc, NOREPLACE)", rawRenameat2Call(testATFdCwd, mustCStr("/proc"), testATFdCwd, mustCStr("/proc"), atRenameNoreplace), syscall.EEXIST},
		{"renameat2(self/fd/r/ -> self/fd/r)", rawRenameat2Call(testATFdCwd, mustCStr(rLink+"/"), testATFdCwd, mustCStr(rLink), 0), syscall.ENOTDIR},
		{"renameat2(self/fd/r -> /proc/mounts)", rawRenameat2Call(testATFdCwd, mustCStr(rLink), testATFdCwd, mustCStr("/proc/mounts"), 0), syscall.EACCES},
		{"fchmodat2(/proc/mounts, NOFOLLOW)", rawFchmodat2Call(testATFdCwd, mustCStr("/proc/mounts"), 0o600, atFlagSymlinkNoFollow), syscall.EOPNOTSUPP},
		{"fchmodat2(/proc/self/stat)", rawFchmodat2Call(testATFdCwd, mustCStr("/proc/self/stat"), 0o600, 0), syscall.EPERM},
	} {
		if tc.want == 0 {
			if tc.err != nil {
				t.Fatalf("%s = %v, want nil", tc.name, tc.err)
			}
		} else if !errors.Is(tc.err, tc.want) {
			t.Fatalf("%s = %v, want %v", tc.name, tc.err, tc.want)
		}
	}

	// 5. SlowDisk concurrent-close mid-delay arms on AT_EMPTY_PATH (file & FIFO),
	// futimens (file & FIFO), and dual-anchor non-dir /proc newdirfd probe.
	_ = os.WriteFile("/tmp/sd_close_reg", []byte("x"), 0o600)
	_ = syscall.Mknod("/tmp/sd_close_fifo", syscall.S_IFIFO|0o600, 0)
	opReg1, _ := rawOpenatCall(testATFdCwd, mustCStr("/tmp/sd_close_reg"), testOPath, 0)
	opFifo1, _ := rawOpenatCall(testATFdCwd, mustCStr("/tmp/sd_close_fifo"), testOPath|syscall.O_NOFOLLOW, 0)
	rwReg2, _ := rawOpenatCall(testATFdCwd, mustCStr("/tmp/sd_close_reg"), syscall.O_RDWR, 0)
	rwFifo2, _ := rawOpenatCall(testATFdCwd, mustCStr("/tmp/sd_close_fifo"), syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	procStatOP, _ := rawOpenatCall(testATFdCwd, mustCStr("/proc/self/stat"), testOPath, 0)
	procFDDirOP, _ := rawOpenatCall(testATFdCwd, mustCStr("/proc/self/fd"), testOPath|syscall.O_DIRECTORY, 0)

	simulation.SlowDisk("h", 10*time.Millisecond)
	_ = rawLinkatCall(procFDDirOP, mustCStr("."), procStatOP, mustCStr("rel"), 0)

	c1 := make(chan error, 1)
	c2 := make(chan error, 1)
	c3 := make(chan error, 1)
	c4 := make(chan error, 1)
	go func() { c1 <- rawFchmodat2Call(opReg1, mustCStr(""), 0o644, atFlagEmptyPath) }()
	go func() { c2 <- rawFchmodat2Call(opFifo1, mustCStr(""), 0o644, atFlagEmptyPath) }()
	go func() { c3 <- rawUtimensatCall(rwReg2, nil, nil, 0) }()
	go func() { c4 <- rawUtimensatCall(rwFifo2, nil, nil, 0) }()
	time.Sleep(2 * time.Millisecond)
	_ = syscall.Close(opReg1)
	_ = syscall.Close(opFifo1)
	_ = syscall.Close(rwReg2)
	_ = syscall.Close(rwFifo2)
	for i, ch := range []chan error{c1, c2, c3, c4} {
		if err := <-ch; !errors.Is(err, syscall.EBADF) {
			t.Fatalf("SlowDisk mid-delay close arm %d = %v, want EBADF", i, err)
		}
	}
	simulation.UnslowDisk("h")
	_ = syscall.Close(procStatOP)
	_ = syscall.Close(procFDDirOP)
}
