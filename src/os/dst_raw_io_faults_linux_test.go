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
	"runtime"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

func TestDSTRawIOScalarAndVectoredFaultMatrix(t *testing.T) {
	simulation.Run(301, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/rfm/sub", 0o755); err != nil {
				t.Fatal(err)
			}
			const regPath = "/tmp/rfm/reg"
			if err := os.WriteFile(regPath, []byte("01234567"), 0o600); err != nil {
				t.Fatal(err)
			}
			const empPath = "/tmp/rfm/empty"
			if err := os.WriteFile(empPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			rwF, _ := os.OpenFile(regPath, os.O_RDWR, 0)
			defer rwF.Close()
			roF, _ := os.OpenFile(regPath, os.O_RDONLY, 0)
			defer roF.Close()
			woF, _ := os.OpenFile(regPath, os.O_WRONLY, 0)
			defer woF.Close()
			empF, _ := os.OpenFile(empPath, os.O_RDWR, 0)
			defer empF.Close()
			opF, _ := os.OpenFile(regPath, testOPath, 0)
			defer opF.Close()
			dirF, _ := os.OpenFile("/tmp/rfm", os.O_RDONLY|syscall.O_DIRECTORY, 0)
			defer dirF.Close()
			devNull, _ := os.OpenFile("/dev/null", os.O_RDWR, 0)
			defer devNull.Close()

			closedF, _ := os.Open(regPath)
			closedFD := int(closedF.Fd())
			_ = closedF.Close()
			unissuedVFD := (1 << 30) + 99999

			var b4 [4]byte
			bPtr := uintptr(unsafe.Pointer(&b4[0]))

			// 1. Positional offset check precedes fdget (-1, closed, unissued, O_PATH).
			for _, badFD := range []int{-1, closedFD, unissuedVFD, int(opF.Fd())} {
				if _, err := rawPread64Call(badFD, bPtr, 4, -1); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("pread64(fd=%d, off=-1) = %v, want EINVAL", badFD, err)
				}
				if _, err := rawPwrite64Call(badFD, bPtr, 4, -1); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("pwrite64(fd=%d, off=-1) = %v, want EINVAL", badFD, err)
				}
				if _, err := rawPreadvCall(badFD, 0, 0, -1); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("preadv(fd=%d, off=-1) = %v, want EINVAL", badFD, err)
				}
				if _, err := rawPreadv2Call(badFD, 0, 0, -2, 0); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("preadv2(fd=%d, off=-2) = %v, want EINVAL", badFD, err)
				}
				// Valid offset >= 0 (or -1 on *v2) reaches fdget -> EBADF.
				if _, err := rawPread64Call(badFD, bPtr, 4, 0); !errors.Is(err, syscall.EBADF) {
					t.Fatalf("pread64(fd=%d, off=0) = %v, want EBADF", badFD, err)
				}
				if _, err := rawPreadv2Call(badFD, 0, 0, -1, 0); !errors.Is(err, syscall.EBADF) {
					t.Fatalf("preadv2(fd=%d, off=-1) = %v, want EBADF", badFD, err)
				}
			}

			// 2. Pipe and /proc positional ESPIPE vs direction EBADF precedences.
			pr, pw, _ := os.Pipe()
			defer pr.Close()
			defer pw.Close()
			// Pipe positional ESPIPE beats wrong direction, bad iovcnt, and unknown RWF flags.
			if _, err := rawPreadv2Call(int(pw.Fd()), 0, -9, 0, rawRWFUnknown); !errors.Is(err, syscall.ESPIPE) {
				t.Fatalf("pipe writer preadv2(off=0, bad iovcnt/flags) = %v, want ESPIPE", err)
			}
			if _, err := rawPwritev2Call(int(pr.Fd()), 0, -9, 0, rawRWFUnknown); !errors.Is(err, syscall.ESPIPE) {
				t.Fatalf("pipe reader pwritev2(off=0, bad iovcnt/flags) = %v, want ESPIPE", err)
			}
			// Pipe stream (off == -1) checks direction EBADF ahead of bad iovcnt/flags.
			if _, err := rawPreadv2Call(int(pw.Fd()), 0, -9, -1, rawRWFUnknown); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("pipe writer preadv2(off=-1) = %v, want EBADF", err)
			}
			if _, err := rawPwritev2Call(int(pr.Fd()), 0, -9, -1, rawRWFUnknown); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("pipe reader pwritev2(off=-1) = %v, want EBADF", err)
			}
			if n, err := rawReadCall(int(pr.Fd()), 0, 0); err != nil || n != 0 {
				t.Fatalf("pipe reader 0-byte rawRead = (%d, %v), want (0, nil)", n, err)
			}

			pStat, _ := os.Open("/proc/self/stat")
			defer pStat.Close()
			bootF, _ := os.Open("/proc/sys/kernel/random/boot_id")
			defer bootF.Close()
			pFDF, _ := os.OpenFile("/proc/self/fd", os.O_RDONLY|syscall.O_DIRECTORY, 0)
			defer pFDF.Close()
			if n, err := rawPread64Call(int(pStat.Fd()), bPtr, 4, 0); err != nil || n != 4 {
				t.Fatalf("proc stat pread64 valid control = (%d, %v)", n, err)
			}
			if _, err := rawPwrite64Call(int(pStat.Fd()), bPtr, 1, 0); !errors.Is(err, syscall.ESPIPE) {
				t.Fatalf("proc stat pwrite64 = %v, want ESPIPE", err)
			}
			if _, err := syscall.Pwrite(int(pStat.Fd()), nil, 0); !errors.Is(err, syscall.ESPIPE) {
				t.Fatalf("proc stat 0-byte syscall.Pwrite = %v, want ESPIPE", err)
			}
			if _, err := rawPwritev2Call(int(pStat.Fd()), 0, -5, -1, 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("proc stat stream pwritev2 = %v, want EBADF", err)
			}
			if _, err := rawPwrite64Call(int(bootF.Fd()), bPtr, 1, 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("boot_id pwrite64 = %v, want EBADF", err)
			}
			if _, err := rawPwrite64Call(int(pFDF.Fd()), bPtr, 1, 0); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("/proc/self/fd pwrite64 = %v, want EBADF", err)
			}
			if _, err := rawReadCall(int(pFDF.Fd()), bPtr, 1); !errors.Is(err, syscall.EISDIR) {
				t.Fatalf("/proc/self/fd read = %v, want EISDIR", err)
			}
			if _, err := rawPreadv2Call(int(pFDF.Fd()), 0, 0, 0, rawRWFSync); err != nil {
				t.Fatalf("/proc/self/fd 0-byte preadv2 = %v, want nil", err)
			}
			var pfdOne [2]byte
			pfdIov := []syscall.Iovec{rawMakeIovec(pfdOne[:])}
			if _, err := rawPreadv2Call(int(pFDF.Fd()), rawIovsPtr(pfdIov), 1, 0, rawRWFSync); !errors.Is(err, syscall.EOPNOTSUPP) {
				t.Fatalf("/proc/self/fd preadv2(RWF_SYNC) = %v, want EOPNOTSUPP", err)
			}
			runtime.KeepAlive(&pfdOne)

			// 3. Access direction EBADF precedes iovcnt, NULL buffer, negative count, and RWF flags.
			if _, err := rawPreadv2Call(int(woF.Fd()), 0, -7, 0, rawRWFUnknown); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("O_WRONLY preadv2(bad iovcnt/flags) = %v, want EBADF", err)
			}
			if _, err := rawPwritev2Call(int(roF.Fd()), 0, -7, 0, rawRWFUnknown); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("O_RDONLY pwritev2(bad iovcnt/flags) = %v, want EBADF", err)
			}
			if _, err := rawPwritev2Call(int(dirF.Fd()), 0, -7, 0, rawRWFUnknown); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("dir pwritev2 = %v, want EBADF", err)
			}

			// 4. Scalar high-VA / negative-count / NULL-buffer / directory zero-count boundaries.
			highVA := ^uintptr(0) - 2
			if _, err := rawReadCall(int(rwF.Fd()), highVA, 16); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("scalar read(highVA, 16) = %v, want EFAULT", err)
			}
			if unsafe.Sizeof(uintptr(0)) == 8 {
				if _, err := rawReadCall(int(dirF.Fd()), bPtr, ^uintptr(0)); !errors.Is(err, syscall.EFAULT) {
					t.Fatalf("64-bit dir read(count=-1) = %v, want EFAULT", err)
				}
			}
			if _, err := rawReadCall(int(dirF.Fd()), 0, 0); !errors.Is(err, syscall.EISDIR) {
				t.Fatalf("dir read(NULL, 0) = %v, want EISDIR", err)
			}
			if n, err := rawReadCall(int(empF.Fd()), 0, 4); err != nil || n != 0 {
				t.Fatalf("empty file read(NULL, 4) = (%d, %v), want (0, nil)", n, err)
			}
			if _, err := rawPread64Call(int(rwF.Fd()), 0, 4, 0); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("non-empty pread64(NULL, 4) = %v, want EFAULT", err)
			}
			if _, err := rawPwrite64Call(int(rwF.Fd()), 0, 4, 0); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("pwrite64(NULL, 4) = %v, want EFAULT", err)
			}
			if n, err := rawWriteCall(int(devNull.Fd()), 0, 4); err != nil || n != 4 {
				t.Fatalf("/dev/null write(NULL, 4) = (%d, %v), want (4, nil)", n, err)
			}

			// 5. Vectored iov bounds, high-VA protection, mid-vector NULL Base, and RWF_* flags.
			verifyRawIOVectoredAndRWFControls(t, int(rwF.Fd()), int(dirF.Fd()), int(devNull.Fd()), int(pStat.Fd()))
			runtime.KeepAlive(&b4)
		})
	})
}

func verifyRawIOVectoredAndRWFControls(t *testing.T, rwFD, dirFD, nullFD, procFD int) {
	t.Helper()
	highVA := ^uintptr(0) - 4
	if _, err := rawReadvCall(rwFD, highVA, 4); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("readv(highVA, 4) = %v, want EFAULT", err)
	}
	if _, err := rawReadvCall(rwFD, 0, -1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("readv(iovcnt=-1) = %v, want EINVAL", err)
	}
	if _, err := rawReadvCall(rwFD, 0, 1025); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("readv(iovcnt=1025) = %v, want EINVAL", err)
	}
	if _, err := rawReadvCall(rwFD, 0, 2); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("readv(NULL, 2) = %v, want EFAULT", err)
	}

	// Individual negative iov.Len -> EINVAL, cumulative >SSIZE_MAX clamping to MAX_RW_COUNT (0x7ffff000), and high-VA iov.Base -> EFAULT.
	var one [2]byte
	var badIov syscall.Iovec
	badIov.Base = &one[0]
	badIov.SetLen(-1)
	if _, err := rawReadvCall(rwFD, uintptr(unsafe.Pointer(&badIov)), 1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("readv(neg iov.Len) = %v, want EINVAL", err)
	}
	var clampIovs [4]syscall.Iovec
	for i := range clampIovs {
		clampIovs[i].Base = &one[0]
		clampIovs[i].SetLen(0x40000000)
	}
	if nwClamp, err := rawWritevCall(nullFD, uintptr(unsafe.Pointer(&clampIovs[0])), len(clampIovs)); err != nil || nwClamp != 0x7ffff000 {
		t.Fatalf("writev(/dev/null, 4*1GiB) = (%#x, %v), want (0x7ffff000, nil)", nwClamp, err)
	}
	var highBaseIov syscall.Iovec
	highBaseIov.Base = (*byte)(unsafe.Pointer(highVA))
	highBaseIov.SetLen(32)
	if _, err := rawReadvCall(rwFD, uintptr(unsafe.Pointer(&highBaseIov)), 1); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("readv(high iov.Base) = %v, want EFAULT", err)
	}

	// Directory 0-byte vectored (0, nil) vs >0-byte EISDIR / EOPNOTSUPP.
	var zeroIov syscall.Iovec
	if n, err := rawPreadv2Call(dirFD, uintptr(unsafe.Pointer(&zeroIov)), 1, 0, rawRWFUnknown); err != nil || n != 0 {
		t.Fatalf("dir 0-byte preadv2 = (%d, %v), want (0, nil)", n, err)
	}
	oneIov := []syscall.Iovec{rawMakeIovec(one[:])}
	if _, err := rawPreadv2Call(dirFD, rawIovsPtr(oneIov), 1, 0, rawRWFHipri); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("dir 2-byte preadv2(RWF_HIPRI) = %v, want EISDIR", err)
	}
	if _, err := rawPreadv2Call(dirFD, rawIovsPtr(oneIov), 1, 0, rawRWFSync); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("dir 2-byte preadv2(RWF_SYNC) = %v, want EOPNOTSUPP", err)
	}

	// Mid-vector NULL Base across regular file, /proc file, and pipe.
	var nullSeg syscall.Iovec
	nullSeg.SetLen(4)
	if _, err := rawPreadvCall(procFD, rawIovsPtr([]syscall.Iovec{nullSeg}), 1, 0); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("proc index-0 NULL Base preadv = %v, want EFAULT", err)
	}
	if n, err := rawPreadvCall(procFD, rawIovsPtr([]syscall.Iovec{rawMakeIovec(one[:]), nullSeg}), 2, 0); err != nil || n != 2 {
		t.Fatalf("proc mid-vector NULL Base preadv = (%d, %v), want (2, nil)", n, err)
	}

	pr, pw, _ := os.Pipe()
	defer pr.Close()
	defer pw.Close()
	if _, err := rawWritevCall(int(pw.Fd()), rawIovsPtr([]syscall.Iovec{nullSeg}), 1); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("pipe index-0 NULL Base writev = %v, want EFAULT", err)
	}
	wGood := []byte("ok")
	if n, err := rawWritevCall(int(pw.Fd()), rawIovsPtr([]syscall.Iovec{rawMakeIovec(wGood), nullSeg}), 2); err != nil || n != 2 {
		t.Fatalf("pipe mid-vector NULL Base writev = (%d, %v), want (2, nil)", n, err)
	}
	if _, err := rawReadvCall(int(pr.Fd()), rawIovsPtr([]syscall.Iovec{nullSeg}), 1); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("pipe index-0 NULL Base readv = %v, want EFAULT", err)
	}
	if n, err := rawReadvCall(int(pr.Fd()), rawIovsPtr([]syscall.Iovec{rawMakeIovec(one[:]), nullSeg}), 2); err != nil || n != 2 || string(one[:]) != "ok" {
		t.Fatalf("pipe mid-vector NULL Base readv = (%d, %v, %q)", n, err, string(one[:]))
	}

	// RWF_NOWAIT & unsupported RWF flags across pipe, /dev/null, /proc, tmpfs, and root disk.
	if _, err := rawPreadv2Call(int(pr.Fd()), rawIovsPtr(oneIov), 1, -1, rawRWFUnknown); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("pipe preadv2(unknown RWF) = %v, want EOPNOTSUPP", err)
	}
	// Leading zero-length iov followed by non-empty iov on writev and preadv.
	if nw, err := rawPwritevCall(rwFD, rawIovsPtr([]syscall.Iovec{zeroIov, rawMakeIovec([]byte("Z!"))}), 2, 0); err != nil || nw != 2 {
		t.Fatalf("leading-zero-iov pwritev = (%d, %v), want (2, nil)", nw, err)
	}
	if nr, err := rawPreadvCall(rwFD, rawIovsPtr([]syscall.Iovec{zeroIov, rawMakeIovec(one[:])}), 2, 0); err != nil || nr != 2 || string(one[:]) != "Z!" {
		t.Fatalf("leading-zero-iov preadv = (%d, %v, %q), want (2, nil, Z!)", nr, err, string(one[:]))
	}
	if _, err := rawPreadv2Call(int(pr.Fd()), rawIovsPtr(oneIov), 1, -1, rawRWFNowait); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("empty pipe preadv2(RWF_NOWAIT) = %v, want EAGAIN", err)
	}
	if n, err := rawPwritev2Call(nullFD, rawIovsPtr(oneIov), 1, 0, rawRWFNowait|rawRWFDontcache|rawRWFNosignal); err != nil || n != 2 {
		t.Fatalf("/dev/null pwritev2(RWF_NOWAIT) = (%d, %v)", n, err)
	}
	if _, err := rawPreadv2Call(procFD, rawIovsPtr(oneIov), 1, 0, rawRWFNowait); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("proc preadv2(RWF_NOWAIT) = %v, want EOPNOTSUPP", err)
	}
	if n, err := rawPreadv2Call(rwFD, rawIovsPtr(oneIov), 1, 0, rawRWFNowait); err != nil || n != 2 {
		t.Fatalf("root-disk preadv2(RWF_NOWAIT) = (%d, %v), want (2, nil)", n, err)
	}
	if _, err := rawPwritev2Call(rwFD, rawIovsPtr(oneIov), 1, 0, rawRWFNowait); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("root-disk pwritev2(RWF_NOWAIT) = %v, want EOPNOTSUPP", err)
	}
	if _, err := rawPwritev2Call(rwFD, rawIovsPtr(oneIov), 1, 0, rawRWFAppend|rawRWFNoappend); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("pwritev2(RWF_APPEND|RWF_NOAPPEND) = %v, want EINVAL", err)
	}
	if _, err := rawPwritev2Call(rwFD, rawIovsPtr(oneIov), 1, 0, rawRWFAtomic); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("pwritev2(RWF_ATOMIC) = %v, want EOPNOTSUPP", err)
	}

	// rw_verify_area LLONG_MAX overflow -> EINVAL (including O_APPEND, RWF_APPEND, and NULL buffer) vs s_maxbytes -> EFBIG.
	if _, err := rawPreadvCall(rwFD, rawIovsPtr(oneIov), 1, 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("preadv(MaxInt64, 2) = %v, want EINVAL", err)
	}
	if _, err := rawPreadvCall(procFD, rawIovsPtr(oneIov), 1, 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc preadv(MaxInt64, 2) = %v, want EINVAL", err)
	}
	if _, err := rawPwrite64Call(rwFD, uintptr(unsafe.Pointer(&one[0])), 2, 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("pwrite64(MaxInt64, 2) = %v, want EINVAL", err)
	}
	if _, err := rawPwrite64Call(rwFD, 0, 2, 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("pwrite64(NULL, 2, MaxInt64) = %v, want EINVAL before EFAULT", err)
	}
	if _, err := rawPwritevCall(rwFD, rawIovsPtr(oneIov), 1, 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("pwritev(MaxInt64, 2) = %v, want EINVAL", err)
	}
	var stBeforeApp syscall.Stat_t
	_ = syscall.Fstat(rwFD, &stBeforeApp)
	if _, err := rawPwritev2Call(rwFD, rawIovsPtr(oneIov), 1, 1<<63-1, rawRWFAppend); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("pwritev2(MaxInt64, RWF_APPEND) = %v, want EINVAL", err)
	}
	var stAfterApp syscall.Stat_t
	_ = syscall.Fstat(rwFD, &stAfterApp)
	if stAfterApp.Size != stBeforeApp.Size {
		t.Fatalf("pwritev2(MaxInt64, RWF_APPEND) mutated file size %d -> %d", stBeforeApp.Size, stAfterApp.Size)
	}
	if _, err := rawPwrite64Call(rwFD, 0, 2, os.DSTSMaxBytes()); !errors.Is(err, syscall.EFBIG) {
		t.Fatalf("pwrite64(NULL, 2, DSTSMaxBytes) = %v, want EFBIG before EFAULT", err)
	}
	if _, err := rawPwritevCall(rwFD, rawIovsPtr(oneIov), 1, os.DSTSMaxBytes()); !errors.Is(err, syscall.EFBIG) {
		t.Fatalf("pwritev(DSTSMaxBytes, 2) = %v, want EFBIG", err)
	}

	// PROT_NONE user buffer must NEVER be dereferenced by /dev/null writes or invalid-RWF pwritev2.
	if unsafe.Sizeof(uintptr(0)) == 8 {
		protNone, merr := syscall.Mmap(-1, 0, 4096, syscall.PROT_NONE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
		if merr != nil {
			t.Fatal(merr)
		}
		defer syscall.Munmap(protNone)
		pnIov := []syscall.Iovec{rawMakeIovec(protNone)}
		if nw, err := syscall.Write(nullFD, protNone); err != nil || nw != len(protNone) {
			t.Fatalf("syscall.Write(/dev/null, PROT_NONE) = (%d, %v), want (%d, nil)", nw, err, len(protNone))
		}
		if nw, err := rawPwritev2Call(nullFD, rawIovsPtr(pnIov), 1, 0, 0); err != nil || nw != len(protNone) {
			t.Fatalf("pwritev2(/dev/null, PROT_NONE) = (%d, %v), want (%d, nil)", nw, err, len(protNone))
		}
		if _, err := rawPwritev2Call(rwFD, rawIovsPtr(pnIov), 1, 0, rawRWFUnknown); !errors.Is(err, syscall.EOPNOTSUPP) {
			t.Fatalf("pwritev2(reg, PROT_NONE, unknown RWF) = %v, want EOPNOTSUPP without fault", err)
		}
	}
	runtime.KeepAlive(&one)
}

func TestDSTRawIODiskFaultsDisconnectedMountAndSlowDiskMatrix(t *testing.T) {
	simulation.Run(302, func() {
		const wbPath = "/wb_rwf"
		simulation.Host("h", func() {
			if err := os.WriteFile(wbPath, []byte("base"), 0o600); err != nil {
				t.Fatal(err)
			}
			f, _ := os.OpenFile(wbPath, os.O_RDWR, 0)
			_ = f.Sync()
			_ = f.Close()
			rootDir, _ := os.Open("/")
			_ = rootDir.Sync()
			_ = rootDir.Close()
		})

		// 1. FailWriteback + RWF_SYNC / RWF_DSYNC -> EIO + fsyncgate drop without advancing stream f_pos.
		simulation.FailWriteback("h")
		simulation.Host("h", func() {
			f, err := os.OpenFile(wbPath, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			fd := int(f.Fd())
			_, _ = rawLseekCall(fd, 4, io.SeekStart)

			seg := []byte("-DIRTY")
			iov := []syscall.Iovec{rawMakeIovec(seg)}
			ov := []byte("LOST")
			ovIov := []syscall.Iovec{rawMakeIovec(ov)}
			// Buffered pwritev2 (flags == 0) succeeds under FailWriteback!
			if nw, err := rawPwritev2Call(fd, rawIovsPtr(ovIov), 1, 0, 0); err != nil || nw != 4 {
				t.Fatalf("buffered pwritev2 under FailWriteback = (%d, %v), want (4, nil)", nw, err)
			}
			// Stream RWF_DSYNC and positional RWF_SYNC fail with EIO, leave f_pos == 4, and drop dirty pages from writeback!
			if _, err := rawPwritev2Call(fd, rawIovsPtr(iov), 1, -1, rawRWFDsync); !errors.Is(err, syscall.EIO) {
				t.Fatalf("pwritev2(RWF_DSYNC) under FailWriteback = %v, want EIO", err)
			}
			if pos, _ := rawLseekCall(fd, 0, io.SeekCurrent); pos != 4 {
				t.Fatalf("f_pos after failed stream RWF_DSYNC = %d, want 4", pos)
			}
			if _, err := rawPwritev2Call(fd, rawIovsPtr(ovIov), 1, 0, rawRWFSync); !errors.Is(err, syscall.EIO) {
				t.Fatalf("pwritev2(RWF_SYNC) under FailWriteback = %v, want EIO", err)
			}
			runtime.KeepAlive(seg)
			runtime.KeepAlive(ov)
		})
		simulation.HealWriteback("h")
		simulation.Host("h", func() {
			// Retried Sync commits i_size=10 metadata without persisting fsyncgate-dropped dirty page 0!
			f, _ := os.OpenFile(wbPath, os.O_RDWR, 0)
			if err := f.Sync(); err != nil {
				t.Fatalf("post-heal Sync = %v", err)
			}
			_ = f.Close()
		})
		simulation.CrashHost("h")
		simulation.Host("h", func() {
			afterCrash, err := os.ReadFile(wbPath)
			const wantAfterCrash = "base\x00\x00\x00\x00\x00\x00"
			if err != nil || string(afterCrash) != wantAfterCrash {
				t.Fatalf("after fsyncgate drop + CrashHost, ReadFile = (%q, %v), want %q", string(afterCrash), err, wantAfterCrash)
			}
		})

		// 2. FailFile / FailDisk EIO (including 0-byte READ/WRITE) + LimitDisk partial vectored ENOSPC.
		const eioPath = "/eio_raw"
		const capPath = "/cap_raw"
		simulation.Host("h", func() {
			_ = os.WriteFile(eioPath, []byte("ok"), 0o600)
			_ = os.WriteFile(capPath, nil, 0o600)
		})
		simulation.FailFile("h", eioPath)
		simulation.Host("h", func() {
			ef, _ := os.OpenFile(eioPath, os.O_RDWR, 0)
			defer ef.Close()
			efd := int(ef.Fd())
			if _, err := rawReadCall(efd, 0, 0); !errors.Is(err, syscall.EIO) {
				t.Fatalf("0-byte rawRead on FailFile = %v, want EIO", err)
			}
			if _, err := rawWriteCall(efd, 0, 0); !errors.Is(err, syscall.EIO) {
				t.Fatalf("0-byte rawWrite on FailFile = %v, want EIO", err)
			}
			b := [2]byte{'a', 'b'}
			iov := []syscall.Iovec{rawMakeIovec(b[:])}
			if _, err := rawPreadvCall(efd, rawIovsPtr(iov), 1, 0); !errors.Is(err, syscall.EIO) {
				t.Fatalf("rawPreadv on FailFile = %v, want EIO", err)
			}
			if _, err := rawPwritevCall(efd, rawIovsPtr(iov), 1, 0); !errors.Is(err, syscall.EIO) {
				t.Fatalf("rawPwritev on FailFile = %v, want EIO", err)
			}
			if _, err := rawPwrite64Call(efd, 0, 2, 0); !errors.Is(err, syscall.EIO) {
				t.Fatalf("NULL-buf rawPwrite64 on FailFile = %v, want EIO before EFAULT", err)
			}
			runtime.KeepAlive(&b)
		})
		simulation.HealFile("h", eioPath)

		// LimitDisk: 1 existing page ("base" + "ok" = 2 pages) + 1 free page (total 3 pages = 12288B).
		simulation.LimitDisk("h", 3*4096)
		simulation.Host("h", func() {
			cf, _ := os.OpenFile(capPath, os.O_RDWR, 0)
			defer cf.Close()
			cfd := int(cf.Fd())
			p0 := bytes.Repeat([]byte{'A'}, 3000)
			p1 := bytes.Repeat([]byte{'B'}, 3000)
			iovs := []syscall.Iovec{rawMakeIovec(p0), rawMakeIovec(p1)}
			// 1 free 4096-byte page remains: multi-iov writev writes 4096 bytes and returns (4096, nil), then next write returns ENOSPC!
			nw, err := rawWritevCall(cfd, rawIovsPtr(iovs), 2)
			if err != nil || nw != 4096 {
				t.Fatalf("partial ENOSPC writev = (%d, %v), want (4096, nil)", nw, err)
			}
			if _, err := rawWritevCall(cfd, rawIovsPtr(iovs), 2); !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("full-disk writev = %v, want ENOSPC", err)
			}
			runtime.KeepAlive(p0)
			runtime.KeepAlive(p1)
		})
		simulation.UnlimitDisk("h")

		// 3. Disconnected backend mount ENOTCONN + SlowDisk single-charge atomicity.
		simulation.Host("h", func() {
			verifyRawIODisconnectedAndSlowDisk(t)
		})
	})
}

func verifyRawIODisconnectedAndSlowDisk(t *testing.T) {
	t.Helper()
	var disconnected bool
	if err := os.MkdirAll("/mnt_disc", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.DSTAttachTestBackendMount("/mnt_disc", os.DSTTestMountBackendHooks{
		Disconnected: func() bool { return disconnected },
	}); err != nil {
		t.Fatal(err)
	}
	if err := rawMknodAt(testATFdCwd, mustCStr("/mnt_disc/fifo"), syscall.S_IFIFO|0o600, 0); err != nil {
		t.Fatal(err)
	}
	dirF, err := os.OpenFile("/mnt_disc", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer dirF.Close()
	fifoF, err := os.OpenFile("/mnt_disc/fifo", os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fifoF.Close()

	disconnected = true
	var gdBuf [64]byte
	if _, err := rawGetdents64Call(int(dirF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), len(gdBuf)); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected getdents64 = %v, want ENOTCONN", err)
	}
	if _, err := rawLseekCall(int(dirF.Fd()), 0, io.SeekStart); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected dir lseek = %v, want ENOTCONN", err)
	}
	if _, err := rawReadCall(int(fifoF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), 4); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected FIFO read = %v, want ENOTCONN", err)
	}
	if _, err := rawReadCall(int(fifoF.Fd()), 0, 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected FIFO 0-byte read = %v, want ENOTCONN", err)
	}
	if _, err := rawWriteCall(int(fifoF.Fd()), 0, 4); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected FIFO NULL-buf write = %v, want ENOTCONN", err)
	}
	if _, err := rawReadCall(int(dirF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), 4); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected dir read = %v, want ENOTCONN", err)
	}
	if _, err := rawGetdents64Call(int(fifoF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), len(gdBuf)); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected FIFO getdents64 = %v, want ENOTCONN", err)
	}
	if _, err := rawLseekCall(int(fifoF.Fd()), 0, io.SeekStart); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected FIFO lseek = %v, want ENOTCONN", err)
	}
	if err := rawFtruncateCall(int(dirF.Fd()), 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected dir ftruncate = %v, want ENOTCONN", err)
	}
	if err := dirF.Truncate(-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("disconnected dir File.Truncate(-1) = %v, want EINVAL before ENOTCONN", err)
	}
	if err := rawFtruncateCall(int(fifoF.Fd()), 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected FIFO ftruncate = %v, want ENOTCONN", err)
	}
	if err := rawFadvise64Call(int(dirF.Fd()), 0, 0, 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected dir fadvise64 = %v, want ENOTCONN", err)
	}
	if err := rawFadvise64Call(int(fifoF.Fd()), 0, 0, 0); !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("disconnected FIFO fadvise64 = %v, want ENOTCONN", err)
	}
	runtime.KeepAlive(&gdBuf)

	// SlowDisk: multi-iov writev/readv and regular FADV_DONTNEED each pay exactly 1 * perOp,
	// whereas upfront TRUNCATE(size<0), LSEEK, and FADV_NORMAL pay 0!
	sf, err := os.OpenFile("/slow_probe", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer sf.Close()
	sfd := int(sf.Fd())

	const perOp = 10 * time.Millisecond
	simulation.SlowDisk("h", perOp)
	defer simulation.UnslowDisk("h")

	t0 := time.Now()
	s0, s1, s2 := []byte("aa"), []byte("bb"), []byte("cc")
	wIovs := []syscall.Iovec{rawMakeIovec(s0), rawMakeIovec(s1), rawMakeIovec(s2)}
	if _, err := rawWritevCall(sfd, rawIovsPtr(wIovs), 3); err != nil {
		t.Fatal(err)
	}
	if dt := time.Since(t0); dt != perOp {
		t.Fatalf("3-segment writev charged %v, want %v", dt, perOp)
	}

	t1 := time.Now()
	if _, err := rawLseekCall(sfd, 0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	_ = rawTruncateCall(nil, -1)
	_ = rawFtruncateCall(sfd, -1)
	_ = sf.Truncate(-1)
	_ = rawFadvise64Call(sfd, 0, 0, 0)
	if dt := time.Since(t1); dt != 0 {
		t.Fatalf("in-memory / upfront-refused ops charged %v, want 0", dt)
	}

	dontNeed, _, _ := rawFadviseConsts()
	rootDirF, err := os.OpenFile("/", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rootDirF.Close()
	tDir := time.Now()
	if err := rawFadvise64Call(int(rootDirF.Fd()), 0, 0, dontNeed); err != nil {
		t.Fatal(err)
	}
	if dt := time.Since(tDir); dt != 0 {
		t.Fatalf("directory FADV_DONTNEED charged %v, want 0", dt)
	}
	t2 := time.Now()
	if err := rawFadvise64Call(sfd, 0, 0, dontNeed); err != nil {
		t.Fatal(err)
	}
	if dt := time.Since(t2); dt != perOp {
		t.Fatalf("regular FADV_DONTNEED charged %v, want %v", dt, perOp)
	}
	runtime.KeepAlive(s0)
	runtime.KeepAlive(s1)
	runtime.KeepAlive(s2)
}

func TestDSTRawIOGetdentsSeekTruncateFadviseAndFenceFaultMatrix(t *testing.T) {
	// Open a real host file outside simulation.Run so we have a non-virtual host FD >= 3.
	hostF, err := os.CreateTemp("", "dst-rawio-hostfd-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(hostF.Name())
	defer hostF.Close()
	hostFD := int(hostF.Fd())

	simulation.Run(303, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/gfm/unl", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/tmp/gfm/f", []byte("abcd"), 0o600); err != nil {
				t.Fatal(err)
			}

			// 1. Exited task /proc/<pid>/fd GETDENTS64 -> ENOENT & large-count (> 1<<20) clamping.
			pidCh := make(chan int, 1)
			done := make(chan struct{})
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				simulation.Process("child", func() {
					pidCh <- os.Getpid()
					<-done
				})
			}()
			childPID := <-pidCh
			childFDF, err := os.OpenFile(fmt.Sprintf("/proc/%d/fd", childPID), os.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer childFDF.Close()
			childStatF, err := os.Open(fmt.Sprintf("/proc/%d/stat", childPID))
			if err != nil {
				t.Fatal(err)
			}
			defer childStatF.Close()
			close(done)
			<-exited

			var gdBuf [256]byte
			if _, err := rawReadCall(int(childStatF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), 16); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("exited /proc/<pid>/stat rawRead = %v, want ESRCH", err)
			}
			if _, err := rawGetdents64Call(int(childFDF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), 2<<20); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("exited /proc/<pid>/fd getdents64 = %v, want ENOENT", err)
			}
			if _, err := rawGetdents64Call(int(childFDF.Fd()), 0, 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("exited /proc/<pid>/fd getdents64(cnt=0) = %v, want ENOENT before EINVAL", err)
			}
			if _, err := rawGetdents64Call(int(childFDF.Fd()), ^uintptr(0)-4, 64); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("exited /proc/<pid>/fd getdents64(highVA) = %v, want ENOENT before EFAULT", err)
			}

			dirF, _ := os.OpenFile("/tmp/gfm", os.O_RDONLY|syscall.O_DIRECTORY, 0)
			defer dirF.Close()
			if _, err := rawGetdents64Call(int(dirF.Fd()), ^uintptr(0)-4, 64); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("live dir getdents64(highVA) = %v, want EFAULT", err)
			}

			// 2. LSEEK int64 base + offset overflow -> EINVAL, and TRUNCATE NUL, "", ENAMETOOLONG, EFBIG.
			regF, _ := os.OpenFile("/tmp/gfm/f", os.O_RDWR, 0)
			defer regF.Close()
			regFD := int(regF.Fd())
			_, _ = rawLseekCall(regFD, 100, io.SeekStart)
			if _, err := rawLseekCall(regFD, 1<<63-50, io.SeekCurrent); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("lseek(base+off > MaxInt64) = %v, want EINVAL", err)
			}
			if err := os.Truncate("bad\x00name", 0); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("os.Truncate(NUL) = %v, want EINVAL", err)
			}
			if err := os.Truncate("", 0); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("os.Truncate(\"\") = %v, want ENOENT", err)
			}
			longPath := append(bytes.Repeat([]byte{'x'}, 4096), 0)
			if err := rawTruncateCall(&longPath[0], 0); !errors.Is(err, syscall.ENAMETOOLONG) {
				t.Fatalf("rawTruncate(4096B) = %v, want ENAMETOOLONG", err)
			}
			runtime.KeepAlive(longPath)
			if err := rawFtruncateCall(regFD, os.DSTSMaxBytes()+1); !errors.Is(err, syscall.EFBIG) {
				t.Fatalf("ftruncate(>DSTSMaxBytes) = %v, want EFBIG", err)
			}

			// 3. FADVISE64 offset+length int64 overflow on clean rot & MAP_SHARED dirty page preservation.
			dontNeed, _, _ := rawFadviseConsts()
			_ = regF.Sync()
			simulation.CorruptFile("h", "/tmp/gfm/f")
			mapped, err := syscall.Mmap(regFD, 0, 4, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if err != nil {
				t.Fatal(err)
			}
			mapped[0] = 'Z'
			if err := rawFadvise64Call(regFD, 0, 1<<63-1, dontNeed); err != nil {
				t.Fatalf("fadvise64(0, MaxInt64, DONTNEED) = %v", err)
			}
			if mapped[0] != 'Z' {
				t.Fatalf("mmap dirty byte overwritten by FADV_DONTNEED: got %q", mapped[0])
			}
			_ = syscall.Munmap(mapped)

			// 4. Bubble fd 1/2 stdio capture vs host fd 0 / hostFD >= 3 raw fences vs RawSyscall* & legacy SYS_GETDENTS fences.
			msg := []byte("stdio-ok\n")
			if n, err := rawWriteCall(1, uintptr(unsafe.Pointer(&msg[0])), uintptr(len(msg))); err != nil || n != len(msg) {
				t.Fatalf("rawWrite(stdout) = (%d, %v)", n, err)
			}
			if n, err := rawWriteCall(2, 0, 0); err != nil || n != 0 {
				t.Fatalf("rawWrite(stderr, NULL, 0) = (%d, %v), want (0, nil)", n, err)
			}
			if _, err := rawWriteCall(1, 0, 5); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("rawWrite(stdout, NULL, 5) = %v, want EFAULT", err)
			}
			runtime.KeepAlive(msg)

			assertRawFencePanic(t, "SYS_READ(stdin=0)", func() {
				_, _ = rawReadCall(0, uintptr(unsafe.Pointer(&gdBuf[0])), 1)
			})
			assertRawFencePanic(t, "SYS_READ(hostFD)", func() {
				_, _ = rawReadCall(hostFD, uintptr(unsafe.Pointer(&gdBuf[0])), 1)
			})
			assertRawFencePanic(t, "SYS_WRITE(hostFD)", func() {
				_, _ = rawWriteCall(hostFD, uintptr(unsafe.Pointer(&gdBuf[0])), 1)
			})
			if _, err := syscall.Pread(-1, gdBuf[:2], -1); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("syscall.Pread(-1, buf, -1) = %v, want EINVAL", err)
			}
			assertRawFencePanic(t, "syscall.Pread(hostFD, off=-1)", func() {
				_, _ = syscall.Pread(hostFD, gdBuf[:2], -1)
			})
			assertRawFencePanic(t, "syscall.Pwrite(hostFD, off=-1)", func() {
				_, _ = syscall.Pwrite(hostFD, gdBuf[:2], -1)
			})
			assertRawFencePanic(t, "SYS_READV(hostFD)", func() {
				_, _ = rawReadvCall(hostFD, 0, 0)
			})
			assertRawFencePanic(t, "SYS_GETDENTS64(hostFD)", func() {
				_, _ = rawGetdents64Call(hostFD, uintptr(unsafe.Pointer(&gdBuf[0])), 64)
			})
			assertRawFencePanic(t, "SYS_LSEEK(hostFD)", func() {
				_, _ = rawLseekCall(hostFD, 0, io.SeekStart)
			})
			assertRawFencePanic(t, "SYS_FTRUNCATE(hostFD)", func() {
				_ = rawFtruncateCall(hostFD, 0)
			})
			assertRawFencePanic(t, "SYS_FADVISE64(hostFD)", func() {
				_ = rawFadvise64Call(hostFD, 0, 0, 0)
			})
			assertRawFencePanic(t, "RawSyscall(SYS_READ, vfd)", func() {
				_, _, _ = syscall.RawSyscall(syscall.SYS_READ, uintptr(regFD), uintptr(unsafe.Pointer(&gdBuf[0])), 1)
			})
			assertRawFencePanic(t, "RawSyscall6(SYS_PREAD64, vfd)", func() {
				_, _, _ = syscall.RawSyscall6(syscall.SYS_PREAD64, uintptr(regFD), uintptr(unsafe.Pointer(&gdBuf[0])), 1, 0, 0, 0)
			})
			if runtime.GOARCH == "amd64" {
				assertRawFencePanic(t, "legacy SYS_GETDENTS(78)", func() {
					_, _, _ = syscall.Syscall(78, uintptr(dirF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), 64)
				})
			} else if runtime.GOARCH == "386" {
				assertRawFencePanic(t, "legacy SYS_GETDENTS(141)", func() {
					_, _, _ = syscall.Syscall(141, uintptr(dirF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), 64)
				})
			}
			runtime.KeepAlive(&gdBuf)

			verifyRawIOCompleteEmitterControls(t, regF)
		})
	})
}

func verifyRawIOCompleteEmitterControls(t *testing.T, regF *os.File) {
	t.Helper()
	regFD := int(regF.Fd())
	dontNeed, _, badAdv := rawFadviseConsts()

	// 1. 0-byte PREAD64/PWRITE64, /dev/null & proc 0-byte READ, unknown RWF on regFD, f.Read/ReadAt at MaxInt64, and iovcnt==0.
	if n, err := rawPread64Call(regFD, 0, 0, 0); err != nil || n != 0 {
		t.Fatalf("0-byte pread64 = (%d, %v)", n, err)
	}
	if n, err := rawPwrite64Call(regFD, 0, 0, 0); err != nil || n != 0 {
		t.Fatalf("0-byte pwrite64 = (%d, %v)", n, err)
	}
	if n, err := rawReadvCall(regFD, 0, 0); err != nil || n != 0 {
		t.Fatalf("readv(iovcnt=0) = (%d, %v)", n, err)
	}
	var one [2]byte
	if _, err := rawPreadv2Call(regFD, rawIovsPtr([]syscall.Iovec{rawMakeIovec(one[:])}), 1, 0, rawRWFUnknown); !errors.Is(err, syscall.EOPNOTSUPP) {
		t.Fatalf("reg preadv2(unknown flag) = %v, want EOPNOTSUPP", err)
	}
	_, _ = regF.Seek(1<<63-1, io.SeekStart)
	if _, err := regF.Read(one[:]); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("File.Read at MaxInt64 = %v, want EINVAL", err)
	}
	if _, err := regF.ReadAt(one[:], 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("File.ReadAt at MaxInt64 = %v, want EINVAL", err)
	}
	if _, err := regF.Write(one[:]); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("File.Write at MaxInt64 = %v, want EINVAL", err)
	}
	if _, err := regF.WriteAt(one[:], 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("File.WriteAt at MaxInt64 = %v, want EINVAL", err)
	}
	_, _ = regF.Seek(0, io.SeekStart)

	appRegF, err := os.OpenFile(regF.Name(), os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer appRegF.Close()
	appBefore, _ := appRegF.Stat()
	if _, err := rawPwrite64Call(int(appRegF.Fd()), uintptr(unsafe.Pointer(&one[0])), 2, 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("O_APPEND pwrite64(MaxInt64) = %v, want EINVAL", err)
	}
	_, _ = appRegF.Seek(1<<63-1, io.SeekStart)
	if _, err := appRegF.Write(one[:]); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("O_APPEND File.Write at MaxInt64 = %v, want EINVAL", err)
	}
	appAfter, _ := appRegF.Stat()
	if appAfter.Size() != appBefore.Size() {
		t.Fatalf("O_APPEND write at MaxInt64 mutated size %d -> %d", appBefore.Size(), appAfter.Size())
	}

	devNull, _ := os.OpenFile("/dev/null", os.O_RDWR, 0)
	defer devNull.Close()
	if _, err := devNull.Seek(0, 99); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("/dev/null Seek(99) = %v, want EINVAL", err)
	}
	if n, err := rawReadCall(int(devNull.Fd()), 0, 0); err != nil || n != 0 {
		t.Fatalf("/dev/null 0-byte rawRead = (%d, %v)", n, err)
	}
	if n, err := rawReadCall(int(devNull.Fd()), uintptr(unsafe.Pointer(&one[0])), 2); err != nil || n != 0 {
		t.Fatalf("/dev/null rawRead = (%d, %v)", n, err)
	}

	// 2. Pipe full RWF_NOWAIT EAGAIN, NULL-Base pipe EPIPE/EOF/EAGAIN, pipe/proc seek/getdents/ftruncate/fadvise.
	pr, pw, _ := os.Pipe()
	defer pr.Close()
	defer pw.Close()
	fill := bytes.Repeat([]byte{'p'}, 65536)
	fillIov := []syscall.Iovec{rawMakeIovec(fill)}
	if nw, err := rawWritevCall(int(pw.Fd()), rawIovsPtr(fillIov), 1); err != nil || nw != 65536 {
		t.Fatalf("fill pipe = (%d, %v)", nw, err)
	}
	oneIov := []syscall.Iovec{rawMakeIovec(one[:])}
	if _, err := rawPwritev2Call(int(pw.Fd()), rawIovsPtr(oneIov), 1, -1, rawRWFNowait); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("full pipe pwritev2(RWF_NOWAIT) = %v, want EAGAIN", err)
	}
	var fullNullSeg syscall.Iovec
	fullNullSeg.SetLen(4)
	if _, err := rawPwritev2Call(int(pw.Fd()), rawIovsPtr([]syscall.Iovec{fullNullSeg}), 1, -1, rawRWFNowait); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("full pipe NULL-Base pwritev2(RWF_NOWAIT) = %v, want EAGAIN before EFAULT", err)
	}
	if _, err := rawLseekCall(int(pr.Fd()), 0, 99); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("pipe lseek(99) = %v, want EINVAL", err)
	}
	if _, err := rawGetdents64Call(int(pr.Fd()), 0, 0); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("pipe getdents64 = %v, want ENOTDIR", err)
	}
	if err := rawFtruncateCall(int(pw.Fd()), 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("pipe ftruncate = %v, want EINVAL", err)
	}
	if err := rawFadvise64Call(int(pr.Fd()), -1, -1, badAdv); !errors.Is(err, syscall.ESPIPE) {
		t.Fatalf("pipe fadvise64 = %v, want ESPIPE", err)
	}

	// Drain or test NULL-Base pipe read/write on fresh empty/broken/EOF pipes.
	var nullSeg syscall.Iovec
	nullSeg.SetLen(4)
	pr2, pw2, _ := os.Pipe()
	if _, err := rawPreadv2Call(int(pr2.Fd()), rawIovsPtr([]syscall.Iovec{nullSeg}), 1, -1, rawRWFNowait); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("empty pipe NULL-Base preadv2(RWF_NOWAIT) = %v, want EAGAIN", err)
	}
	_ = pw2.Close()
	if n, err := rawReadvCall(int(pr2.Fd()), rawIovsPtr([]syscall.Iovec{nullSeg}), 1); err != nil || n != 0 {
		t.Fatalf("EOF pipe NULL-Base readv = (%d, %v), want (0, nil)", n, err)
	}
	_ = pr2.Close()
	pr3, pw3, _ := os.Pipe()
	_ = pr3.Close()
	if _, err := rawWritevCall(int(pw3.Fd()), rawIovsPtr([]syscall.Iovec{nullSeg}), 1); !errors.Is(err, syscall.EPIPE) {
		t.Fatalf("broken pipe NULL-Base writev = %v, want EPIPE", err)
	}
	_ = pw3.Close()

	// 3. GETDENTS64 DT_CHR (/dev), DT_SOCK, VFS/proc errors & EOF, and empty-dir Readdirnames(1).
	devDir, _ := os.OpenFile("/dev", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer devDir.Close()
	var gdBuf [256]byte
	if n, err := rawGetdents64Call(int(devDir.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), len(gdBuf)); err != nil || n <= 0 {
		t.Fatalf("getdents64(/dev) = (%d, %v)", n, err)
	}
	_ = os.MkdirAll("/tmp/sock_gd/emp", 0o755)
	_ = rawMknodAt(testATFdCwd, mustCStr("/tmp/sock_gd/s"), syscall.S_IFSOCK|0o600, 0)
	sgdF, _ := os.OpenFile("/tmp/sock_gd", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer sgdF.Close()
	sgdFD := int(sgdF.Fd())
	if _, err := rawGetdents64Call(regFD, 0, 0); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("reg getdents64 = %v, want ENOTDIR", err)
	}
	if _, err := rawGetdents64Call(-1, 0, 64); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("getdents64(-1) = %v, want EBADF", err)
	}
	if _, err := rawGetdents64Call(sgdFD, 0, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("dir getdents64(cnt=0) = %v, want EINVAL", err)
	}
	if _, err := rawGetdents64Call(sgdFD, uintptr(unsafe.Pointer(&gdBuf[0])), 10); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("dir getdents64(cnt=10) = %v, want EINVAL", err)
	}
	if _, err := rawGetdents64Call(sgdFD, uintptr(unsafe.Pointer(&gdBuf[0])), len(gdBuf)); err != nil {
		t.Fatal(err)
	}
	if n, err := rawGetdents64Call(sgdFD, 0, 64); err != nil || n != 0 {
		t.Fatalf("dir getdents64 at EOF = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := rawGetdents64Call(sgdFD, 0, 0); err != nil || n != 0 {
		t.Fatalf("dir getdents64(0, 0) at EOF = (%d, %v), want (0, nil)", n, err)
	}
	empDirF, _ := os.OpenFile("/tmp/sock_gd/emp", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if _, err := empDirF.Readdirnames(1); !errors.Is(err, io.EOF) {
		t.Fatalf("empty dir Readdirnames(1) = %v, want io.EOF", err)
	}
	_ = syscall.Rmdir("/tmp/sock_gd/emp")
	if _, err := rawGetdents64Call(int(empDirF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), len(gdBuf)); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("unlinked dir getdents64 = %v, want ENOENT", err)
	}
	if _, err := rawGetdents64Call(int(empDirF.Fd()), 0, 0); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("unlinked dir getdents64(cnt=0) = %v, want ENOENT before EINVAL", err)
	}
	_ = empDirF.Close()

	// 4. /proc seek, getdents64, Read/ReadAt MaxInt64, truncate, ftruncate, and fadvise64 controls.
	pStat, _ := os.Open("/proc/self/stat")
	defer pStat.Close()
	if n, err := rawReadCall(int(pStat.Fd()), 0, 0); err != nil || n != 0 {
		t.Fatalf("proc stat 0-byte rawRead = (%d, %v)", n, err)
	}
	if n, err := rawReadCall(int(pStat.Fd()), uintptr(unsafe.Pointer(&one[0])), 2); err != nil || n != 2 {
		t.Fatalf("proc stat stream rawRead = (%d, %v)", n, err)
	}
	if _, err := pStat.ReadAt(one[:], 1<<63-1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc stat ReadAt(MaxInt64) = %v, want EINVAL", err)
	}
	_, _ = pStat.Seek(1<<63-1, io.SeekStart)
	if _, err := pStat.Read(one[:]); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc stat Read at MaxInt64 = %v, want EINVAL", err)
	}
	_, _ = pStat.Seek(0, io.SeekStart)
	bootF, _ := os.Open("/proc/sys/kernel/random/boot_id")
	defer bootF.Close()
	pFDF, _ := os.OpenFile("/proc/self/fd", os.O_RDONLY|syscall.O_DIRECTORY, 0)
	defer pFDF.Close()
	if _, err := rawLseekCall(int(pStat.Fd()), 0, rawSeekData); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc stat SEEK_DATA = %v, want EINVAL", err)
	}
	if _, err := rawLseekCall(int(bootF.Fd()), 0, rawSeekData); !errors.Is(err, syscall.ENXIO) {
		t.Fatalf("boot_id SEEK_DATA = %v, want ENXIO", err)
	}
	if _, err := rawGetdents64Call(int(pStat.Fd()), 0, 64); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("proc stat getdents64 = %v, want ENOTDIR", err)
	}
	if _, err := rawGetdents64Call(int(pFDF.Fd()), 0, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc fd getdents64(cnt=0) = %v, want EINVAL", err)
	}
	if _, err := rawGetdents64Call(int(pFDF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), 10); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc fd getdents64(cnt=10) = %v, want EINVAL", err)
	}
	for {
		n, err := rawGetdents64Call(int(pFDF.Fd()), uintptr(unsafe.Pointer(&gdBuf[0])), len(gdBuf))
		if err != nil || n == 0 {
			break
		}
	}
	if err := rawFtruncateCall(int(pStat.Fd()), 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc stat ftruncate = %v, want EINVAL", err)
	}
	if err := rawFtruncateCall(-1, -1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("ftruncate(-1, -1) = %v, want EINVAL before EBADF", err)
	}
	if err := rawFtruncateCall(-1, 0); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("ftruncate(-1, 0) = %v, want EBADF", err)
	}
	if err := rawTruncateCall(nil, -1); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("truncate(NULL, -1) = %v, want EINVAL before EFAULT", err)
	}
	if err := rawTruncateCall(nil, 0); !errors.Is(err, syscall.EFAULT) {
		t.Fatalf("truncate(NULL, 0) = %v, want EFAULT", err)
	}
	if err := rawTruncateCall(mustCStr("/proc"), 0); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("truncate(/proc) = %v, want EISDIR", err)
	}
	if err := rawTruncateCall(mustCStr("/proc/self/stat"), 0); !errors.Is(err, syscall.EACCES) {
		t.Fatalf("truncate(/proc/self/stat) = %v, want EACCES", err)
	}
	if err := rawTruncateCall(mustCStr("/proc/self/ns/pid"), 0); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("truncate(/proc/self/ns/pid) = %v, want EPERM", err)
	}
	pmOPath, err := os.OpenFile("/proc/mounts", testOPath|syscall.O_NOFOLLOW, 0)
	if err != nil {
		t.Fatalf("OpenFile(/proc/mounts, O_PATH|O_NOFOLLOW): %v", err)
	}
	pmLink := fmt.Sprintf("/proc/self/fd/%d", pmOPath.Fd())
	if err := rawTruncateCall(mustCStr(pmLink), 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("truncate(%s -> /proc/mounts symlink) = %v, want EINVAL", pmLink, err)
	}
	_ = pmOPath.Close()

	if err := rawFadvise64Call(-1, 0, 0, 0); !errors.Is(err, syscall.EBADF) {
		t.Fatalf("fadvise64(-1) = %v, want EBADF", err)
	}
	if err := rawFadvise64Call(int(pStat.Fd()), 0, 0, badAdv); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("proc fadvise64(badAdv) = %v, want EINVAL", err)
	}
	if err := rawFadvise64Call(int(pStat.Fd()), 0, 0, dontNeed); err != nil {
		t.Fatalf("proc fadvise64(DONTNEED) = %v", err)
	}
	if err := rawFadvise64Call(regFD, -1, 0, 0); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("reg fadvise64(off=-1) = %v, want EINVAL", err)
	}

	// 5. FADV_DONTNEED zero-page and non-zero-page COW transitions + non-overlapping page rot window.
	_ = os.WriteFile("/tmp/sock_gd/z", []byte{0x00}, 0o600)
	zf, _ := os.OpenFile("/tmp/sock_gd/z", os.O_RDWR, 0)
	_ = zf.Sync()
	simulation.CorruptFile("h", "/tmp/sock_gd/z")
	// Grow live file to 8192B without syncing page 1 while rot sits on page 0, then FADV_DONTNEED page 1 [4096..8192).
	_ = rawFtruncateCall(int(zf.Fd()), 8192)
	if err := rawFadvise64Call(int(zf.Fd()), 4096, 4096, dontNeed); err != nil {
		t.Fatal(err)
	}
	_ = rawFtruncateCall(int(zf.Fd()), 1)
	if err := rawFadvise64Call(int(zf.Fd()), 0, 0, dontNeed); err != nil {
		t.Fatal(err)
	}
	gotZ, _ := os.ReadFile("/tmp/sock_gd/z")
	if len(gotZ) != 1 || gotZ[0] == 0 {
		t.Fatalf("all-zero page FADV_DONTNEED rot reload = %x, want non-zero", gotZ)
	}
	for range 64 {
		cur, _ := os.ReadFile("/tmp/sock_gd/z")
		if len(cur) == 1 && cur[0] == 0 {
			break
		}
		_, _ = zf.WriteAt([]byte{0x01}, 0)
		_ = zf.Sync()
		simulation.CorruptFile("h", "/tmp/sock_gd/z")
		_ = rawFadvise64Call(int(zf.Fd()), 0, 0, dontNeed)
	}
	_ = zf.Close()
	runtime.KeepAlive(&one)
	runtime.KeepAlive(&gdBuf)
	runtime.KeepAlive(fill)
}
