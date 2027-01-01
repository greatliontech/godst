// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/simulation"
	"unsafe"
)

func TestDSTAtDPORConcurrentNamespaceAndMetadata(t *testing.T) {
	// 1. Concurrent virtual-dirfd renameat2 vs fstatat explores BOTH pre-rename
	// success and post-rename ENOENT cleanly under DPOR.
	var sawPreRename, sawPostRename atomic.Bool
	simulation.ExploreTest(t, 41, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.MkdirAll("/tmp/dpor1", 0o755); err != nil {
			return err
		}
		if err := os.WriteFile("/tmp/dpor1/a", []byte("v"), 0o600); err != nil {
			return err
		}
		dirF, err := os.OpenFile("/tmp/dpor1", testOPath|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		defer dirF.Close()
		dfd := int(dirF.Fd())

		g1 := make(chan error, 1)
		g2 := make(chan error, 1)
		go func() {
			g1 <- rawRenameat2Call(dfd, mustCStr("a"), dfd, mustCStr("b"), 0)
		}()
		go func() {
			var st syscall.Stat_t
			g2 <- rawFstatatCall(dfd, mustCStr("a"), &st, 0)
		}()
		if err := <-g1; err != nil {
			return fmt.Errorf("renameat2: %w", err)
		}
		stErr := <-g2
		if stErr == nil {
			sawPreRename.Store(true)
		} else if errors.Is(stErr, syscall.ENOENT) {
			sawPostRename.Store(true)
		} else {
			return fmt.Errorf("unexpected fstatat outcome: %w", stErr)
		}
		return nil
	})
	if !sawPreRename.Load() || !sawPostRename.Load() {
		t.Fatalf("DPOR renameat2 vs fstatat missed interleaving: pre=%v post=%v", sawPreRename.Load(), sawPostRename.Load())
	}

	// 2. Concurrent virtual-dirfd unlinkat vs linkat explores BOTH hardlink-before-unlink
	// (surviving link) and unlink-before-hardlink (ENOENT).
	var sawLinked, sawUnlinkedFirst atomic.Bool
	simulation.ExploreTest(t, 42, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.MkdirAll("/tmp/dpor2", 0o755); err != nil {
			return err
		}
		if err := os.WriteFile("/tmp/dpor2/src", []byte("lk"), 0o600); err != nil {
			return err
		}
		dirF, err := os.OpenFile("/tmp/dpor2", testOPath|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		defer dirF.Close()
		dfd := int(dirF.Fd())

		uDone := make(chan error, 1)
		lDone := make(chan error, 1)
		go func() {
			uDone <- rawUnlinkatCall(dfd, mustCStr("src"), 0)
		}()
		go func() {
			lDone <- rawLinkatCall(dfd, mustCStr("src"), dfd, mustCStr("hard"), 0)
		}()
		if err := <-uDone; err != nil {
			return fmt.Errorf("unlinkat: %w", err)
		}
		lErr := <-lDone
		if lErr == nil {
			sawLinked.Store(true)
			var sx atStatx
			if err := rawStatxCall(dfd, mustCStr("hard"), 0, atStatxBasicAndMnt, &sx); err != nil || sx.Nlink != 1 {
				return fmt.Errorf("surviving hardlink statx = (nl=%d, err=%v), want nl=1", sx.Nlink, err)
			}
		} else if errors.Is(lErr, syscall.ENOENT) {
			sawUnlinkedFirst.Store(true)
		} else {
			return fmt.Errorf("unexpected linkat outcome: %w", lErr)
		}
		return nil
	})
	if !sawLinked.Load() || !sawUnlinkedFirst.Load() {
		t.Fatalf("DPOR unlinkat vs linkat missed interleaving: linked=%v unlinkedFirst=%v", sawLinked.Load(), sawUnlinkedFirst.Load())
	}

	// 3. Concurrent fchdir(O_PATH dir) + utimensat vs getcwd + statx across goroutines in one process.
	var sawOldCwd, sawNewCwd atomic.Bool
	simulation.ExploreTest(t, 43, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.MkdirAll("/tmp/dpor3/sub", 0o755); err != nil {
			return err
		}
		if err := os.WriteFile("/tmp/dpor3/sub/f", []byte("t"), 0o600); err != nil {
			return err
		}
		if err := os.Chdir("/tmp/dpor3"); err != nil {
			return err
		}
		opSub, err := os.OpenFile("/tmp/dpor3/sub", testOPath|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		defer opSub.Close()
		subFD := int(opSub.Fd())

		wDone := make(chan error, 1)
		rDone := make(chan string, 1)
		go func() {
			if err := syscall.Fchdir(subFD); err != nil {
				wDone <- err
				return
			}
			ts := [2]syscall.Timespec{{Sec: 1700999999, Nsec: 0}, {Sec: 1700999999, Nsec: 0}}
			wDone <- rawUtimensatCall(subFD, mustCStr("f"), &ts, 0)
		}()
		go func() {
			wd, _ := syscall.Getwd()
			rDone <- wd
		}()
		if err := <-wDone; err != nil {
			return err
		}
		switch wd := <-rDone; wd {
		case "/tmp/dpor3":
			sawOldCwd.Store(true)
		case "/tmp/dpor3/sub":
			sawNewCwd.Store(true)
		default:
			return fmt.Errorf("unexpected concurrent Getwd: %q", wd)
		}
		return nil
	})
	if !sawOldCwd.Load() || !sawNewCwd.Load() {
		t.Fatalf("DPOR fchdir vs getcwd missed interleaving: old=%v new=%v", sawOldCwd.Load(), sawNewCwd.Load())
	}

	// 4. Concurrent syscall.Close(dirfd) vs fstatat(dirfd, "a") and futimens(regFD, nil)
	// explores both open-success and closed-EBADF outcomes with zero data races.
	var sawCloseStatOK, sawCloseStatEBADF atomic.Bool
	simulation.ExploreTest(t, 45, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.MkdirAll("/tmp/dpor4", 0o755); err != nil {
			return err
		}
		if err := os.WriteFile("/tmp/dpor4/a", []byte("x"), 0o600); err != nil {
			return err
		}
		dfd, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/dpor4"), testOPath|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		rfd, err := rawOpenatCall(dfd, mustCStr("a"), syscall.O_RDWR, 0)
		if err != nil {
			_ = syscall.Close(dfd)
			return err
		}
		var closedBeforeDirClose bool
		cDone := make(chan struct{})
		sDone := make(chan error, 1)
		uDone := make(chan error, 1)
		go func() {
			closedBeforeDirClose = true
			_ = syscall.Close(dfd)
			_ = syscall.Close(rfd)
			close(cDone)
		}()
		go func() {
			var st syscall.Stat_t
			err := rawFstatatCall(dfd, mustCStr("a"), &st, 0)
			if errors.Is(err, syscall.EBADF) && !closedBeforeDirClose {
				sDone <- errors.New("observed EBADF before close write")
				return
			}
			sDone <- err
		}()
		go func() {
			uDone <- rawUtimensatCall(rfd, nil, nil, 0)
		}()
		<-cDone
		sErr := <-sDone
		uErr := <-uDone
		if sErr == nil {
			sawCloseStatOK.Store(true)
		} else if errors.Is(sErr, syscall.EBADF) {
			sawCloseStatEBADF.Store(true)
		} else {
			return fmt.Errorf("unexpected close vs fstatat error: %w", sErr)
		}
		if uErr != nil && !errors.Is(uErr, syscall.EBADF) {
			return fmt.Errorf("unexpected close vs futimens error: %w", uErr)
		}
		return nil
	})
	if !sawCloseStatOK.Load() || !sawCloseStatEBADF.Load() {
		t.Fatalf("DPOR close vs fstatat missed interleaving: ok=%v ebadf=%v", sawCloseStatOK.Load(), sawCloseStatEBADF.Load())
	}

	// 5. Concurrent Fchmod(wfd, 0400) vs faccessat2(rfd, "", W_OK, AT_EMPTY_PATH) on an
	// anonymous pipe records conflict on the shared *dstPipe across both schedules.
	var sawPipeWritable, sawPipeReadonly atomic.Bool
	simulation.ExploreTest(t, 46, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		pr, pw, err := os.Pipe()
		if err != nil {
			return err
		}
		defer pr.Close()
		defer pw.Close()
		rfd := int(pr.Fd())
		wfd := int(pw.Fd())

		cErrCh := make(chan error, 1)
		aErrCh := make(chan error, 1)
		go func() {
			cErrCh <- syscall.Fchmod(wfd, 0o400)
		}()
		go func() {
			aErrCh <- rawFaccessat2Call(rfd, mustCStr(""), 2, atFlagEmptyPath)
		}()
		if err := <-cErrCh; err != nil {
			return fmt.Errorf("pipe Fchmod: %w", err)
		}
		aErr := <-aErrCh
		if aErr == nil {
			sawPipeWritable.Store(true)
		} else if errors.Is(aErr, syscall.EACCES) {
			sawPipeReadonly.Store(true)
		} else {
			return fmt.Errorf("unexpected pipe faccessat2 outcome: %w", aErr)
		}
		return nil
	})
	if !sawPipeWritable.Load() || !sawPipeReadonly.Load() {
		t.Fatalf("DPOR pipe Fchmod vs faccessat2 missed interleaving: writable=%v readonly=%v",
			sawPipeWritable.Load(), sawPipeReadonly.Load())
	}

	// 6. Concurrent Close(vfd) vs readlinkat(opProcFDLink, "") and os.NewFile(uintptr(vfd))
	// preserves TSAN happens-before across both dstFDLookupProcSlot ENOENT and dstNewFileFromFD EBADF.
	var sawProcLinkOpen, sawProcLinkClosed atomic.Bool
	simulation.ExploreTest(t, 47, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		f, err := os.Create("/tmp/dpor6_target")
		if err != nil {
			return err
		}
		vfd, err := rawDupCall(int(f.Fd()))
		if err != nil {
			_ = f.Close()
			return err
		}
		vfd2, err := rawDupCall(int(f.Fd()))
		if err != nil {
			_ = syscall.Close(vfd)
			_ = f.Close()
			return err
		}
		_ = f.Close()
		opLink, err := rawOpenatCall(testATFdCwd, mustCStr(fmt.Sprintf("/proc/self/fd/%d", vfd)), testOPath|syscall.O_NOFOLLOW, 0)
		if err != nil {
			_ = syscall.Close(vfd)
			_ = syscall.Close(vfd2)
			return err
		}
		defer syscall.Close(opLink)

		var closedBeforeSlotDrop bool
		cDone := make(chan struct{})
		rlDone := make(chan error, 1)
		nfCh := make(chan *os.File, 1)
		nfDone := make(chan error, 1)
		go func() {
			closedBeforeSlotDrop = true
			_ = syscall.Close(vfd)
			_ = syscall.Close(vfd2)
			close(cDone)
		}()
		go func() {
			var buf [64]byte
			_, err := rawReadlinkatCall(opLink, mustCStr(""), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
			if errors.Is(err, syscall.ENOENT) && !closedBeforeSlotDrop {
				rlDone <- errors.New("observed ENOENT before slot close")
				return
			}
			rlDone <- err
		}()
		go func() {
			nf := os.NewFile(uintptr(vfd2), "adopted")
			_, err := nf.Stat()
			if errors.Is(err, syscall.EBADF) && !closedBeforeSlotDrop {
				nfCh <- nf
				nfDone <- errors.New("observed NewFile EBADF before slot close")
				return
			}
			nfCh <- nf
			nfDone <- nil
		}()
		<-cDone
		rlErr := <-rlDone
		adoptedNF := <-nfCh
		nfErr := <-nfDone
		_ = adoptedNF.Close()
		if nfErr != nil {
			return nfErr
		}
		if rlErr == nil {
			sawProcLinkOpen.Store(true)
		} else if errors.Is(rlErr, syscall.ENOENT) {
			sawProcLinkClosed.Store(true)
		} else {
			return fmt.Errorf("unexpected proc fd link readlinkat outcome: %w", rlErr)
		}
		return nil
	})
	if !sawProcLinkOpen.Load() || !sawProcLinkClosed.Load() {
		t.Fatalf("DPOR Close vs readlinkat(procFDLink) missed interleaving: open=%v closed=%v",
			sawProcLinkOpen.Load(), sawProcLinkClosed.Load())
	}
}

func TestDSTAtExtreme64BitTimestampsAndDurability(t *testing.T) {
	const (
		farFutureSec int64 = 1 << 40 // ~year 36812, well past int64 UnixNano 2262 ceiling
		farPastSec   int64 = -(1 << 36)
		wantNsec     int64 = 987654321
	)
	_, _, utimens64Trap := atTrapMiscFamily()

	setExtremeTime := func(dfd int, rel string, sec, nsec int64) error {
		if unsafe.Sizeof(uintptr(0)) == 8 {
			var ts [2]syscall.Timespec
			*(*int64)(unsafe.Pointer(&ts[0].Sec)) = sec
			*(*int64)(unsafe.Pointer(&ts[0].Nsec)) = nsec
			*(*int64)(unsafe.Pointer(&ts[1].Sec)) = sec
			*(*int64)(unsafe.Pointer(&ts[1].Nsec)) = nsec
			return rawUtimensatCall(dfd, mustCStr(rel), &ts, 0)
		}
		ts64 := [2][2]int64{{sec, nsec}, {sec, nsec}}
		_, _, e := syscall.Syscall6(utimens64Trap, uintptr(dfd), uintptr(unsafe.Pointer(mustCStr(rel))), uintptr(unsafe.Pointer(&ts64)), 0, 0, 0)
		return atErrno(e)
	}

	simulation.Run(44, func() {
		simulation.Host("h", func() {
			f, err := os.OpenFile("/extreme_ts", os.O_CREATE|os.O_RDWR, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			rootOP, err := os.OpenFile("/", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := setExtremeTime(int(rootOP.Fd()), "extreme_ts", farFutureSec, wantNsec); err != nil {
				t.Fatalf("set farFutureSec: %v", err)
			}

			var sx atStatx
			if err := rawStatxCall(int(rootOP.Fd()), mustCStr("extreme_ts"), 0, atStatxBasicAndMnt, &sx); err != nil {
				t.Fatal(err)
			}
			if sx.Mtime.Sec != farFutureSec || int64(sx.Mtime.Nsec) != wantNsec {
				t.Fatalf("farFuture statx mtime = (%d, %d), want (%d, %d)", sx.Mtime.Sec, sx.Mtime.Nsec, farFutureSec, wantNsec)
			}
			if unsafe.Sizeof(uintptr(0)) == 8 {
				var st syscall.Stat_t
				if err := rawFstatatCall(int(rootOP.Fd()), mustCStr("extreme_ts"), &st, 0); err != nil {
					t.Fatal(err)
				}
				if int64(st.Mtim.Sec) != farFutureSec || int64(st.Mtim.Nsec) != wantNsec {
					t.Fatalf("farFuture fstatat mtime = (%d, %d), want (%d, %d)", st.Mtim.Sec, st.Mtim.Nsec, farFutureSec, wantNsec)
				}
			}

			// Sync file + root directory so farFutureSec becomes durable, then overwrite
			// with unsynced farPastSec and CrashHost to verify durable restoration.
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			rootSync, err := os.Open("/")
			if err != nil {
				t.Fatal(err)
			}
			if err := rootSync.Sync(); err != nil {
				t.Fatal(err)
			}
			_ = rootSync.Close()

			if err := setExtremeTime(int(rootOP.Fd()), "extreme_ts", farPastSec, 111); err != nil {
				t.Fatalf("set farPastSec: %v", err)
			}
			if err := rawStatxCall(int(rootOP.Fd()), mustCStr("extreme_ts"), 0, atStatxBasicAndMnt, &sx); err != nil || sx.Mtime.Sec != farPastSec {
				t.Fatalf("farPast statx = (%d, %v), want %d", sx.Mtime.Sec, err, farPastSec)
			}
			_ = rootOP.Close()
		})

		simulation.CrashHost("h")

		simulation.Host("h", func() {
			var sx atStatx
			if err := rawStatxCall(testATFdCwd, mustCStr("/extreme_ts"), 0, atStatxBasicAndMnt, &sx); err != nil {
				t.Fatalf("post-CrashHost statx: %v", err)
			}
			if sx.Mtime.Sec != farFutureSec || int64(sx.Mtime.Nsec) != wantNsec {
				t.Fatalf("post-CrashHost mtime = (%d, %d), want durable (%d, %d)", sx.Mtime.Sec, sx.Mtime.Nsec, farFutureSec, wantNsec)
			}
		})
	})
}

func BenchmarkDSTAtMetadata(b *testing.B) {
	b.ReportAllocs()
	n := b.N
	// b.ResetTimer() MUST run outside simulation.Run so testing.B reads real wall-clock time.
	b.ResetTimer()
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/bench_at", 0o755); err != nil {
				b.Fatal(err)
			}
			if err := os.WriteFile("/tmp/bench_at/a", []byte("bench"), 0o600); err != nil {
				b.Fatal(err)
			}
			if err := os.Symlink("a", "/tmp/bench_at/sym"); err != nil {
				b.Fatal(err)
			}
			dirF, err := os.OpenFile("/tmp/bench_at", testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				b.Fatal(err)
			}
			defer dirF.Close()
			dfd := int(dirF.Fd())

			cA := mustCStr("a")
			cB := mustCStr("b")
			cSym := mustCStr("sym")
			var st syscall.Stat_t
			var sx atStatx
			var rl [16]byte
			ts := [2]syscall.Timespec{{Sec: 1700000000, Nsec: 0}, {Sec: 1700000000, Nsec: 0}}

			for i := range n {
				cur := cA
				next := cB
				if i&1 == 1 {
					cur = cB
					next = cA
				}
				if err := rawFstatatCall(dfd, cur, &st, 0); err != nil {
					b.Fatal(err)
				}
				if err := rawStatxCall(dfd, cur, 0, atStatxBasicAndMnt, &sx); err != nil {
					b.Fatal(err)
				}
				if err := rawFaccessat2Call(dfd, cur, 6, 0); err != nil {
					b.Fatal(err)
				}
				if err := rawUtimensatCall(dfd, cur, &ts, 0); err != nil {
					b.Fatal(err)
				}
				if _, err := rawReadlinkatCall(dfd, cSym, uintptr(unsafe.Pointer(&rl[0])), uintptr(len(rl))); err != nil {
					b.Fatal(err)
				}
				if err := rawRenameat2Call(dfd, cur, dfd, next, 0); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}
