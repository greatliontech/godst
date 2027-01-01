// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"errors"
	"fmt"
	"internal/poll"
	"io"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/simulation"
	"testing/synctest"
	"time"
)

func TestDSTFIFOMultiProcessLifecycleAndMidRendezvousCrash(t *testing.T) {
	simulation.Run(8, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/mnt", 0o755); err != nil {
				t.Fatalf("MkdirAll /mnt: %v", err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/mnt"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatalf("Mount /mnt: %v", err)
			}
			fifoPath := "/mnt/rv.fifo"
			if err := syscall.Mknod(fifoPath, syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatalf("Mknod: %v", err)
			}

			// 1. CrashProcess killing a process blocked mid-fifo_open rendezvous (both
			// os.OpenFile and raw SYS_OPENAT) must release reserved slot.desc, decrement
			// p.readers/p.writers back to 0, drop vfsmount open refs, and unregister dstOpenFiles.
			startedWaiter := make(chan struct{})
			go simulation.Process("blocked_reader", func() {
				close(startedWaiter)
				// Blocks waiting for a writer partner.
				_, _ = os.OpenFile(fifoPath, os.O_RDONLY, 0)
			})
			<-startedWaiter
			synctest.Wait()

			simulation.CrashProcess("h", "blocked_reader")

			// If p.readers was leaked (> 0), O_WRONLY|O_NONBLOCK would succeed instead of ENXIO!
			if _, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("after CrashProcess(blocked_reader), O_WRONLY|O_NONBLOCK = %v, want ENXIO", err)
			}

			startedRawWriter := make(chan struct{})
			go simulation.Process("blocked_raw_writer", func() {
				close(startedRawWriter)
				_, _ = rawOpenatCall(testATFdCwd, mustCStr(fifoPath), syscall.O_WRONLY, 0)
			})
			<-startedRawWriter
			synctest.Wait()

			simulation.CrashProcess("h", "blocked_raw_writer")

			// Verify mount has zero leaked open references after both mid-rendezvous kills!
			if err := rawUmount2Call(mustCStr("/mnt"), 0); err != nil {
				t.Fatalf("Umount /mnt after mid-rendezvous CrashProcess kills = %v, want nil", err)
			}

			// 2. Cross-process Fd() auxFD sharing, Flock + F_OFD_SETLKW blocked-waiter kill
			// on an anonymous pipe, and survivor continuation after creator CrashProcess.
			verifyCrossProcessPipeAuxFDAndLockCrash(t)
		})
	})
}

func verifyCrossProcessPipeAuxFDAndLockCrash(t *testing.T) {
	t.Helper()
	type pipeShare struct {
		r, w *os.File
	}
	shareCh := make(chan pipeShare, 1)
	survivorAdopted := make(chan struct{})
	lockWaiterBlocked := make(chan struct{})
	survivorProceed := make(chan struct{})
	survivorDone := make(chan struct{})

	go simulation.Process("creator", func() {
		r, w, err := os.Pipe()
		if err != nil {
			panic(err)
		}
		wfd := int(w.Fd())
		if err := syscall.Flock(wfd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			panic(err)
		}
		if err := syscall.FcntlFlock(uintptr(wfd), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 8}); err != nil {
			panic(err)
		}
		if _, err := w.Write([]byte("before-crash:")); err != nil {
			panic(err)
		}
		shareCh <- pipeShare{r: r, w: w}
		select {}
	})

	sh := <-shareCh
	// Spawn a contender process that blocks in F_OFD_SETLKW (cmd 38) on the read end,
	// then kill the contender mid-wait via CrashProcess to verify clean pin release!
	go simulation.Process("lock_waiter", func() {
		rfd := int(sh.r.Fd())
		close(lockWaiterBlocked)
		_ = syscall.FcntlFlock(uintptr(rfd), 38, &syscall.Flock_t{Type: syscall.F_RDLCK, Start: 0, Len: 8})
	})
	<-lockWaiterBlocked
	synctest.Wait()
	simulation.CrashProcess("h", "lock_waiter")

	survivorRCh := make(chan *os.File, 1)
	go simulation.Process("survivor", func() {
		defer close(survivorDone)
		auxW := int(sh.w.Fd())
		dupW, err := rawDupCall(auxW)
		if err != nil {
			panic(err)
		}
		nfW := os.NewFile(uintptr(dupW), "survivor-w")
		auxR := int(sh.r.Fd())
		dupR, err := rawDupCall(auxR)
		if err != nil {
			panic(err)
		}
		nfR := os.NewFile(uintptr(dupR), "survivor-r")
		survivorRCh <- nfR
		close(survivorAdopted)
		<-survivorProceed

		if _, err := nfW.Write([]byte("after-crash")); err != nil {
			panic(err)
		}
		_ = nfW.Close()
		got, err := io.ReadAll(nfR)
		_ = nfR.Close()
		if err != nil || string(got) != "before-crash:after-crash" {
			panic(fmt.Sprintf("survivor read = (%q, %v), want before-crash:after-crash", got, err))
		}
	})

	<-survivorAdopted
	survivorR := <-survivorRCh
	simulation.CrashProcess("h", "creator")

	// Creator's own *os.File handles report closed (^uintptr(0)) after CrashProcess,
	// while survivor's adopted dupW keeps creator's Flock and OFD locks alive!
	if gotFD := sh.r.Fd(); gotFD != ^uintptr(0) {
		t.Fatalf("crashed creator sh.r.Fd() = %d, want ^uintptr(0)", gotFD)
	}
	simulation.Process("probe_locks", func() {
		rfd := int(survivorR.Fd())
		if err := syscall.Flock(rfd, syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("Flock while survivor holds dupW = %v, want EWOULDBLOCK", err)
		}
	})

	close(survivorProceed)
	<-survivorDone
}

func TestDSTFIFOCrashHostAndCrashTearSemantics(t *testing.T) {
	// 1. Default strict durability CrashHost (CrashTear: false): unsynced FIFO dirent
	// always reverts to ENOENT, while synced FIFO dirent survives with a reset stream.
	simulation.Run(9, func() {
		var preCrashRW *os.File
		var preCrashVFD int
		simulation.Host("h", func() {
			if err := syscall.Mknod("/synced.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatalf("Mknod /synced.fifo: %v", err)
			}
			rootDir, err := os.Open("/")
			if err != nil {
				t.Fatalf("Open /: %v", err)
			}
			if err := rootDir.Sync(); err != nil {
				t.Fatalf("Sync /: %v", err)
			}
			_ = rootDir.Close()

			if err := syscall.Mknod("/unsynced.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatalf("Mknod /unsynced.fifo: %v", err)
			}
			preCrashRW, err = os.OpenFile("/synced.fifo", os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("OpenFile /synced.fifo: %v", err)
			}
			if _, err := preCrashRW.Write([]byte("volatile-in-ram")); err != nil {
				t.Fatalf("Write pre-crash FIFO: %v", err)
			}
			preCrashVFD = int(preCrashRW.Fd())
		})

		simulation.CrashHost("h")

		simulation.Host("h", func() {
			// Pre-crash *os.File handle reports ErrClosed and ^uintptr(0), while the
			// pre-crash virtual FD integer fails with EBADF after host crash.
			var b4 [4]byte
			if _, err := preCrashRW.Read(b4[:]); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("preCrashRW.Read after CrashHost = %v, want ErrClosed", err)
			}
			if gotFD := preCrashRW.Fd(); gotFD != ^uintptr(0) {
				t.Fatalf("preCrashRW.Fd() after CrashHost = %d, want ^uintptr(0)", gotFD)
			}
			if _, err := syscall.Read(preCrashVFD, b4[:]); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("syscall.Read(preCrashVFD) after CrashHost = %v, want EBADF", err)
			}

			// Unsynced FIFO dirent is lost, whereas synced FIFO dirent survives with
			// a clean reset stream (0 readers, 0 buffered bytes).
			if _, err := os.Lstat("/unsynced.fifo"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Lstat(/unsynced.fifo) after CrashHost = %v, want ENOENT", err)
			}
			fi, err := os.Lstat("/synced.fifo")
			if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
				t.Fatalf("Lstat(/synced.fifo) after CrashHost = (%v, %v), want ModeNamedPipe", fi, err)
			}
			if _, err := os.OpenFile("/synced.fifo", os.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("post-reboot O_WRONLY|O_NONBLOCK = %v, want ENXIO (0 active readers)", err)
			}
			ro, err := os.OpenFile("/synced.fifo", os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("post-reboot O_RDONLY|O_NONBLOCK: %v", err)
			}
			n, rerr := ro.Read(b4[:])
			_ = ro.Close()
			if n != 0 || rerr != io.EOF {
				t.Fatalf("post-reboot FIFO retained volatile bytes: n=%d err=%v, want (0, EOF)", n, rerr)
			}

			// SlowDisk delays disk path metadata/open walks on disk-backed FIFOs,
			// while stream Read/Write on an already-open FIFO stays pure RAM (0 delay).
			rw, err := os.OpenFile("/synced.fifo", os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatalf("OpenFile O_RDWR: %v", err)
			}
			defer rw.Close()
			simulation.SlowDisk("h", 50*time.Millisecond)
			tBeforeIO := time.Now()
			if _, err := rw.Write([]byte("ram")); err != nil {
				t.Fatalf("FIFO Write under SlowDisk: %v", err)
			}
			if _, err := rw.Read(b4[:]); err != nil {
				t.Fatalf("FIFO Read under SlowDisk: %v", err)
			}
			if elapsed := time.Since(tBeforeIO); elapsed != 0 {
				t.Fatalf("stream I/O on open FIFO incurred disk delay %v, want 0", elapsed)
			}
			tBeforeStat := time.Now()
			if _, err := os.Stat("/synced.fifo"); err != nil {
				t.Fatalf("Stat(/synced.fifo) under SlowDisk: %v", err)
			}
			if elapsed := time.Since(tBeforeStat); elapsed < 50*time.Millisecond {
				t.Fatalf("disk path walk Stat(/synced.fifo) elapsed %v, want >= 50ms", elapsed)
			}
			// Handle Chmod/Chown on disk-backed FIFO pays SlowDisk latency.
			tBeforeChmod := time.Now()
			if err := rw.Chmod(0o640); err != nil {
				t.Fatalf("FIFO handle Chmod under SlowDisk: %v", err)
			}
			if err := rw.Chown(-1, -1); err != nil {
				t.Fatalf("FIFO handle Chown under SlowDisk: %v", err)
			}
			if elapsed := time.Since(tBeforeChmod); elapsed < 100*time.Millisecond {
				t.Fatalf("FIFO handle Chmod+Chown elapsed %v, want >= 100ms", elapsed)
			}
			simulation.UnslowDisk("h")
			verifyPipeRawConnFutureDeadlineAndClosedFlockWait(t)
		})
	})

	// 2. Options{CrashTear: true}: unsynced FIFO dirents may coin-flip survive or tear
	// across seeds, and even when an unsynced FIFO dirent survives, its volatile stream
	// buffer and reader/writer counts are completely cleared on reboot.
	sawSurvived, sawTorn := false, false
	for seed := uint64(1); seed <= 16; seed++ {
		simulation.RunWith(seed, simulation.Options{CrashTear: true}, func() {
			simulation.Host("h", func() {
				if err := syscall.Mknod("/tear.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
					t.Fatalf("Mknod /tear.fifo: %v", err)
				}
				rw, err := os.OpenFile("/tear.fifo", os.O_RDWR|syscall.O_NONBLOCK, 0)
				if err != nil {
					t.Fatalf("OpenFile /tear.fifo: %v", err)
				}
				_, _ = rw.Write([]byte("unsynced-ram-bytes"))
			})
			simulation.CrashHost("h")
			simulation.Host("h", func() {
				_, err := os.Lstat("/tear.fifo")
				if errors.Is(err, syscall.ENOENT) {
					sawTorn = true
					return
				}
				if err != nil {
					t.Fatalf("seed %d Lstat(/tear.fifo): %v", seed, err)
				}
				sawSurvived = true
				if _, werr := os.OpenFile("/tear.fifo", os.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(werr, syscall.ENXIO) {
					t.Fatalf("seed %d surviving CrashTear FIFO leaked reader count: %v", seed, werr)
				}
				ro, rerr := os.OpenFile("/tear.fifo", os.O_RDONLY|syscall.O_NONBLOCK, 0)
				if rerr != nil {
					t.Fatalf("seed %d OpenFile RO: %v", seed, rerr)
				}
				var b4 [4]byte
				n, eofErr := ro.Read(b4[:])
				_ = ro.Close()
				if n != 0 || eofErr != io.EOF {
					t.Fatalf("seed %d surviving CrashTear FIFO retained volatile bytes: (%d, %v)", seed, n, eofErr)
				}
			})
		})
	}
	if !sawSurvived || !sawTorn {
		t.Fatalf("CrashTear sweep did not observe both outcomes: survived=%v torn=%v", sawSurvived, sawTorn)
	}
}

func TestDSTFIFOPipeDPORRendezvousCloseAndRawConnSchedules(t *testing.T) {
	// 1. DPOR exploration of concurrent blocking O_RDONLY vs blocking O_WRONLY FIFO
	// rendezvous, transfer, and teardown across schedules.
	var rendezvousRuns atomic.Int64
	simulation.ExploreTest(t, 81, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 32,
	}, func() error {
		rendezvousRuns.Add(1)
		if err := syscall.Mknod("/tmp/dpor.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
			return err
		}
		var got []byte
		var rErr, wErr error
		rDone := make(chan struct{})
		wDone := make(chan struct{})
		go func() {
			defer close(rDone)
			r, err := os.OpenFile("/tmp/dpor.fifo", os.O_RDONLY, 0)
			if err != nil {
				rErr = err
				return
			}
			got, rErr = io.ReadAll(r)
			_ = r.Close()
		}()
		go func() {
			defer close(wDone)
			w, err := os.OpenFile("/tmp/dpor.fifo", os.O_WRONLY, 0)
			if err != nil {
				wErr = err
				return
			}
			_, wErr = w.Write([]byte("dpor-msg"))
			_ = w.Close()
		}()
		<-rDone
		<-wDone
		if rErr != nil || wErr != nil || string(got) != "dpor-msg" {
			return fmt.Errorf("FIFO rendezvous DPOR outcome: got=%q rErr=%v wErr=%v", got, rErr, wErr)
		}
		return nil
	})
	if rendezvousRuns.Load() < 2 {
		t.Fatalf("expected >= 2 DPOR FIFO rendezvous schedules, ran %d", rendezvousRuns.Load())
	}

	// 2. DPOR exploration of per-handle wakeHandleClose when f.Close() races with
	// blocked f.Read / RawConn.Read while a duplicate VFD keeps pe.openRefs > 0!
	var sawReadClosed, sawRawClosed atomic.Bool
	simulation.ExploreTest(t, 82, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 32,
	}, func() error {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		defer w.Close()
		rc, err := r.SyscallConn()
		if err != nil {
			return err
		}
		// Keep a duplicate VFD open so pe.openRefs stays >= 1 across r.Close()!
		var dupR int
		_ = rc.Control(func(fd uintptr) {
			dupR, _ = rawDupCall(int(fd))
		})
		defer syscall.Close(dupR)

		var readErr, rawErr error
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		d3 := make(chan struct{})
		go func() {
			defer close(d1)
			var b [4]byte
			_, readErr = r.Read(b[:])
		}()
		go func() {
			defer close(d2)
			rawErr = rc.Read(func(fd uintptr) bool {
				var b [4]byte
				_, e := syscall.Read(int(fd), b[:])
				return e != syscall.EAGAIN
			})
		}()
		go func() {
			defer close(d3)
			_ = r.Close()
		}()
		<-d1
		<-d2
		<-d3
		if !errors.Is(readErr, os.ErrClosed) {
			return fmt.Errorf("r.Read with live dupR after r.Close = %v, want os.ErrClosed", readErr)
		}
		if !errors.Is(rawErr, poll.ErrFileClosing) && !errors.Is(rawErr, os.ErrClosed) {
			return fmt.Errorf("RawConn.Read with live dupR after r.Close = %v, want ErrFileClosing", rawErr)
		}
		sawReadClosed.Store(true)
		sawRawClosed.Store(true)
		return nil
	})
	if !sawReadClosed.Load() || !sawRawClosed.Load() {
		t.Fatalf("DPOR handle-close wake exploration did not observe closed outcomes")
	}
}

func BenchmarkDSTPipeFIFO(b *testing.B) {
	for _, kind := range []string{"AnonPipe", "NamedFIFO"} {
		for _, sz := range []int{64, 4096, 65536} {
			b.Run(fmt.Sprintf("%s/%dB", kind, sz), func(b *testing.B) {
				payload := make([]byte, sz)
				for i := range payload {
					payload[i] = byte(i)
				}
				recv := make([]byte, sz)
				b.SetBytes(int64(sz))
				b.ReportAllocs()
				b.ResetTimer()

				simulation.Run(1, func() {
					simulation.Host("h", func() {
						var r, w *os.File
						var err error
						if kind == "AnonPipe" {
							r, w, err = os.Pipe()
							if err != nil {
								b.Fatalf("os.Pipe: %v", err)
							}
						} else {
							if err := syscall.Mknod("/tmp/bench.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
								b.Fatalf("Mknod: %v", err)
							}
							r, err = os.OpenFile("/tmp/bench.fifo", os.O_RDONLY|syscall.O_NONBLOCK, 0)
							if err != nil {
								b.Fatalf("OpenFile R: %v", err)
							}
							w, err = os.OpenFile("/tmp/bench.fifo", os.O_WRONLY|syscall.O_NONBLOCK, 0)
							if err != nil {
								b.Fatalf("OpenFile W: %v", err)
							}
						}
						defer r.Close()
						defer w.Close()

						for range b.N {
							wn, werr := w.Write(payload)
							if werr != nil || wn != sz {
								b.Fatalf("Write: (%d, %v)", wn, werr)
							}
							rn, rerr := r.Read(recv)
							if rerr != nil || rn != sz {
								b.Fatalf("Read: (%d, %v)", rn, rerr)
							}
						}
					})
				})
			})
		}
	}
}

func verifyPipeRawConnFutureDeadlineAndClosedFlockWait(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	rcR, _ := r.SyscallConn()
	rcW, _ := w.SyscallConn()

	// Armed future deadline on RawConn.Read times out with ErrDeadlineExceeded.
	_ = r.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	err = rcR.Read(func(fd uintptr) bool {
		var b [4]byte
		_, e := syscall.Read(int(fd), b[:])
		return e != syscall.EAGAIN
	})
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("RawConn.Read future deadline = %v, want ErrDeadlineExceeded", err)
	}
	_ = r.SetReadDeadline(time.Time{})

	// Armed future deadline on RawConn.Read woken early by concurrent peer write.
	_ = r.SetReadDeadline(time.Now().Add(time.Second))
	go func() {
		time.Sleep(10 * time.Millisecond)
		_ = rcW.Write(func(fd uintptr) bool {
			_, e := syscall.Write(int(fd), []byte("wake"))
			return e != syscall.EAGAIN
		})
	}()
	var got [4]byte
	err = rcR.Read(func(fd uintptr) bool {
		n, e := syscall.Read(int(fd), got[:])
		return e != syscall.EAGAIN && n == 4
	})
	_ = r.SetReadDeadline(time.Time{})
	if err != nil || string(got[:]) != "wake" {
		t.Fatalf("RawConn.Read early wake = (%q, %v), want wake", got, err)
	}

	// Blocking Flock waiter whose own virtual FD is closed mid-wait acquires via
	// enterClosedLock and releases cleanly when unpinOpen drops the last pin.
	var fds [2]int
	if err := syscall.Pipe2(fds[:], syscall.O_CLOEXEC); err != nil {
		t.Fatalf("Pipe2: %v", err)
	}
	if err := syscall.Flock(fds[0], syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("Flock fds[0]: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- syscall.Flock(fds[1], syscall.LOCK_EX)
	}()
	synctest.Wait()
	// Close fds[1] while the goroutine is parked inside Flock(fds[1], LOCK_EX).
	if err := syscall.Close(fds[1]); err != nil {
		t.Fatalf("Close(fds[1]) mid-Flock: %v", err)
	}
	if err := syscall.Flock(fds[0], syscall.LOCK_UN); err != nil {
		t.Fatalf("Flock(fds[0], LOCK_UN): %v", err)
	}
	if werr := <-waitDone; werr != nil {
		t.Fatalf("Flock(fds[1]) after own close + peer unlock = %v, want nil", werr)
	}
	// Verify fds[1]'s unpinOpen finalized and unlocked so fds[0] can re-lock immediately!
	if err := syscall.Flock(fds[0], syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("re-Flock(fds[0]) after fds[1] unpin finalize = %v, want nil", err)
	}
	_ = syscall.Close(fds[0])

	// RawConn.Read fast-retry when p.gen advances inside fn before returning false.
	triggeredGenAdvance := false
	err = rcR.Read(func(fd uintptr) bool {
		if !triggeredGenAdvance {
			triggeredGenAdvance = true
			_, _ = w.Write([]byte("g"))
			return false
		}
		var b [1]byte
		n, e := syscall.Read(int(fd), b[:])
		return e == nil && n == 1 && b[0] == 'g'
	})
	if err != nil {
		t.Fatalf("RawConn.Read mid-callback gen advance = %v, want nil", err)
	}

	// Raw blocking Read/Write woken by concurrent Close of own FD and peer FD.
	var rClosePair [2]int
	_ = syscall.Pipe2(rClosePair[:], syscall.O_CLOEXEC)
	rCloseCh := make(chan error, 1)
	go func() {
		var b [8]byte
		_, e := syscall.Read(rClosePair[0], b[:])
		rCloseCh <- e
	}()
	synctest.Wait()
	_ = syscall.Close(rClosePair[0])
	if got := <-rCloseCh; !errors.Is(got, syscall.EBADF) {
		t.Fatalf("raw blocking Read after own Close = %v, want EBADF", got)
	}
	_ = syscall.Close(rClosePair[1])

	var wClosePair [2]int
	_ = syscall.Pipe2(wClosePair[:], syscall.O_CLOEXEC)
	wCloseCh := make(chan error, 1)
	go func() {
		_, e := syscall.Write(wClosePair[1], make([]byte, 70000))
		wCloseCh <- e
	}()
	synctest.Wait()
	_ = syscall.Close(wClosePair[0])
	if got := <-wCloseCh; got != nil {
		t.Fatalf("raw partial Write woken by reader Close = %v, want nil (partial 65536B)", got)
	}
	_ = syscall.Close(wClosePair[1])

	var wOwnClosePair [2]int
	_ = syscall.Pipe2(wOwnClosePair[:], syscall.O_CLOEXEC)
	_, _ = syscall.Write(wOwnClosePair[1], make([]byte, 65536))
	wOwnCloseCh := make(chan error, 1)
	go func() {
		_, e := syscall.Write(wOwnClosePair[1], []byte("more"))
		wOwnCloseCh <- e
	}()
	synctest.Wait()
	_ = syscall.Close(wOwnClosePair[1])
	if got := <-wOwnCloseCh; !errors.Is(got, syscall.EBADF) {
		t.Fatalf("raw full Write woken by own Close = %v, want EBADF", got)
	}
	_ = syscall.Close(wOwnClosePair[0])

	// CrashProcess while a sub-process is blocked in Flock on its own pipe end
	// exercises releaseProcPin after dstReleaseProcFDs closes the pinned description.
	var flockCrashPair [2]int
	_ = syscall.Pipe2(flockCrashPair[:], syscall.O_CLOEXEC)
	_ = syscall.Flock(flockCrashPair[0], syscall.LOCK_EX|syscall.LOCK_NB)
	parentPID := os.Getpid()
	dupForVictim := flockCrashPair[1]
	victimEntered := make(chan struct{})
	go simulation.Process("pipe-flock-victim", func() {
		vf, _ := os.OpenFile(fmt.Sprintf("/proc/%d/fd/%d", parentPID, dupForVictim), os.O_WRONLY, 0)
		vfd := int(vf.Fd())
		close(victimEntered)
		_ = syscall.Flock(vfd, syscall.LOCK_EX)
	})
	<-victimEntered
	synctest.Wait()
	simulation.CrashProcess("h", "pipe-flock-victim")
	_ = syscall.Flock(flockCrashPair[0], syscall.LOCK_UN)
	if err := syscall.Flock(flockCrashPair[0], syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("Flock after victim CrashProcess releaseProcPin = %v, want nil", err)
	}
	_ = syscall.Close(flockCrashPair[0])
	_ = syscall.Close(flockCrashPair[1])
}

func TestDSTPipeConcurrentWriteCloseAndSlowDiskEdges(t *testing.T) {
	// 1. SlowDisk Chmod/Chown racing own Close, mid-wait backend mount ENOTCONN across
	// Read/Write/closed-FD Flock, and CrashHost tearing down a closed-FD pinned Flock wait.
	simulation.Run(83, func() {
		simulation.Host("h", func() {
			if err := syscall.Mknod("/tmp/slow.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			f1, err := os.OpenFile("/tmp/slow.fifo", os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			f2, err := os.OpenFile("/tmp/slow.fifo", os.O_RDWR|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			fd1 := int(f1.Fd())
			fd2 := int(f2.Fd())
			simulation.SlowDisk("h", 20*time.Millisecond)
			ch1 := make(chan error, 1)
			ch2 := make(chan error, 1)
			go func() { ch1 <- f1.Chmod(0o640) }()
			go func() { ch2 <- f2.Chown(-1, -1) }()
			synctest.Wait()
			_ = syscall.Close(fd1)
			_ = syscall.Close(fd2)
			if e1 := <-ch1; !errors.Is(e1, os.ErrClosed) {
				t.Fatalf("SlowDisk Chmod after raw Close = %v, want ErrClosed", e1)
			}
			if e2 := <-ch2; !errors.Is(e2, os.ErrClosed) {
				t.Fatalf("SlowDisk Chown after raw Close = %v, want ErrClosed", e2)
			}
			_ = f1.Close()
			_ = f2.Close()
			simulation.SlowDisk("h", 0)

			// Mid-wait backend mount disconnect (ENOTCONN) across Read, Write, and closed-FD Flock.
			if err := os.MkdirAll("/tmp/mid_wedge", 0o755); err != nil {
				t.Fatal(err)
			}
			var disc atomic.Bool
			if err := os.DSTAttachTestBackendMount("/tmp/mid_wedge", os.DSTTestMountBackendHooks{
				FSType:       "fuse.fifo",
				Source:       "fifofs",
				Magic:        0x65735546,
				Disconnected: func() bool { return disc.Load() },
			}); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mknod("/tmp/mid_wedge/fr", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mknod("/tmp/mid_wedge/fw", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			fr, _ := os.OpenFile("/tmp/mid_wedge/fr", os.O_RDWR|syscall.O_NONBLOCK, 0)
			fw, _ := os.OpenFile("/tmp/mid_wedge/fw", os.O_RDWR|syscall.O_NONBLOCK, 0)
			fl1, _ := os.OpenFile("/tmp/mid_wedge/fr", os.O_RDWR|syscall.O_NONBLOCK, 0)
			fl2, _ := os.OpenFile("/tmp/mid_wedge/fr", os.O_RDWR|syscall.O_NONBLOCK, 0)
			fl1FD := int(fl1.Fd())
			fl2FD := int(fl2.Fd())
			_ = syscall.Flock(fl1FD, syscall.LOCK_EX|syscall.LOCK_NB)

			rErrCh := make(chan error, 1)
			wErrCh := make(chan error, 1)
			flErrCh := make(chan error, 1)
			go func() {
				var b [4]byte
				_, e := fr.Read(b[:])
				rErrCh <- e
			}()
			_, _ = fw.Write(make([]byte, 65536))
			go func() {
				_, e := fw.Write([]byte("x"))
				wErrCh <- e
			}()
			go func() {
				flErrCh <- syscall.Flock(fl2FD, syscall.LOCK_EX)
			}()
			synctest.Wait()
			_ = syscall.Close(fl2FD)
			disc.Store(true)
			_ = fr.SetReadDeadline(time.Now().Add(time.Hour))
			_ = fw.SetWriteDeadline(time.Now().Add(time.Hour))
			_ = fl1.Close()
			if got := <-rErrCh; !errors.Is(got, syscall.ENOTCONN) {
				t.Fatalf("blocked FIFO Read on mid-wait disconnect = %v, want ENOTCONN", got)
			}
			if got := <-wErrCh; !errors.Is(got, syscall.ENOTCONN) {
				t.Fatalf("blocked FIFO Write on mid-wait disconnect = %v, want ENOTCONN", got)
			}
			if got := <-flErrCh; !errors.Is(got, syscall.ENOTCONN) {
				t.Fatalf("closed-FD FIFO Flock on mid-wait disconnect = %v, want ENOTCONN", got)
			}
			_ = fr.Close()
			_ = fw.Close()
			_ = fl1.Close()
			_ = fl2.Close()

			// CrashHost while a closed-FD pipe Flock waiter in a Host process still holds a procPin.
			crashReady := make(chan struct{})
			go simulation.Process("crash_flock", func() {
				var p [2]int
				_ = syscall.Pipe2(p[:], syscall.O_CLOEXEC)
				_ = syscall.Flock(p[0], syscall.LOCK_EX|syscall.LOCK_NB)
				go func() {
					_ = syscall.Flock(p[1], syscall.LOCK_EX)
				}()
				synctest.Wait()
				_ = syscall.Close(p[1])
				close(crashReady)
				select {}
			})
			<-crashReady
		})
		simulation.CrashHost("h")
		simulation.Host("h", func() {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			_ = r.Close()
			_ = w.Close()
		})
	})

	// 2. DPOR two-writer PIPE_BUF space race (both nonblocking EAGAIN and blocking retry)
	// and multi-chunk write vs concurrent Close race.
	simulation.ExploreTest(t, 84, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		var p [2]int
		if err := syscall.Pipe2(p[:], syscall.O_NONBLOCK|syscall.O_CLOEXEC); err != nil {
			return err
		}
		defer syscall.Close(p[0])
		defer syscall.Close(p[1])
		// Leave 3500 bytes free so only one of two concurrent 3000-byte PIPE_BUF writes fits.
		if _, err := syscall.Write(p[1], make([]byte, 65536-3500)); err != nil {
			return err
		}
		buf := make([]byte, 3000)
		var e1, e2 error
		var n1, n2 int
		d1, d2 := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(d1)
			n1, e1 = syscall.Write(p[1], buf)
		}()
		go func() {
			defer close(d2)
			n2, e2 = syscall.Write(p[1], buf)
		}()
		<-d1
		<-d2
		if !((e1 == nil && n1 == 3000 && errors.Is(e2, syscall.EAGAIN) && n2 == -1) ||
			(e2 == nil && n2 == 3000 && errors.Is(e1, syscall.EAGAIN) && n1 == -1)) {
			return fmt.Errorf("PIPE_BUF NB race: (%d,%v) vs (%d,%v)", n1, e1, n2, e2)
		}
		return nil
	})

	simulation.ExploreTest(t, 85, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		defer r.Close()
		_, _ = w.Write(make([]byte, 65536-3500))
		d1, d2, d3 := make(chan struct{}), make(chan struct{}), make(chan struct{})
		go func() {
			defer close(d1)
			_, _ = w.Write(make([]byte, 3000))
		}()
		go func() {
			defer close(d2)
			_, _ = w.Write(make([]byte, 70000))
		}()
		go func() {
			defer close(d3)
			_ = w.Close()
		}()
		<-d1
		<-d2
		<-d3
		return nil
	})

	// 3. TSan happens-before verification under -race for FIFO last-reader Close -> ENXIO
	// and anonymous-pipe Chmod -> /proc/self/fd reopen EACCES.
	simulation.Run(86, func() {
		simulation.Host("h", func() {
			if err := syscall.Mknod("/tmp/hb.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			rf, err := os.OpenFile("/tmp/hb.fifo", os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Fatal(err)
			}
			var readerClosedState int
			doneClose := make(chan struct{})
			go func() {
				readerClosedState = 42
				_ = rf.Close()
				close(doneClose)
			}()
			for {
				wf, oerr := os.OpenFile("/tmp/hb.fifo", os.O_WRONLY|syscall.O_NONBLOCK, 0)
				if errors.Is(oerr, syscall.ENXIO) {
					if readerClosedState != 42 {
						t.Fatalf("readerClosedState = %d, want 42", readerClosedState)
					}
					break
				}
				if wf != nil {
					_ = wf.Close()
				}
				time.Sleep(time.Millisecond)
			}
			<-doneClose

			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer pr.Close()
			defer pw.Close()
			rLink := fmt.Sprintf("/proc/self/fd/%d", pr.Fd())
			var chmodDoneState int
			doneChmod := make(chan struct{})
			go func() {
				chmodDoneState = 77
				_ = pw.Chmod(0o400)
				close(doneChmod)
			}()
			for {
				wf, oerr := os.OpenFile(rLink, os.O_WRONLY, 0)
				if errors.Is(oerr, syscall.EACCES) {
					if chmodDoneState != 77 {
						t.Fatalf("chmodDoneState = %d, want 77", chmodDoneState)
					}
					break
				}
				if wf != nil {
					_ = wf.Close()
				}
				time.Sleep(time.Millisecond)
			}
			<-doneChmod

			// Mid-deadline-wait Fd() / F_SETFL(0) clearing O_NONBLOCK on pollable Read & Write
			// (including deadline extension mid-wait), empty-name NewFile Stat().Name() == ".",
			// and F_SETFL(O_NONBLOCK) non-wake of in-flight blocking syscall.Read / syscall.Write.
			mr, mw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			_ = mr.SetReadDeadline(time.Now().Add(30 * time.Millisecond))
			mrCh := make(chan error, 1)
			go func() {
				var b [4]byte
				_, e := mr.Read(b[:])
				mrCh <- e
			}()
			synctest.Wait()
			_ = mr.Fd()
			_ = mr.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			if e := <-mrCh; !errors.Is(e, os.ErrDeadlineExceeded) {
				t.Fatalf("pollable Read after mid-wait Fd() + deadline extend = %v, want ErrDeadlineExceeded", e)
			}
			_ = mr.Close()
			_ = mw.Close()

			mr2, mw2, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			_, _ = mw2.Write(make([]byte, 65536))
			_ = mw2.SetWriteDeadline(time.Now().Add(30 * time.Millisecond))
			mwCh := make(chan error, 1)
			go func() {
				_, e := mw2.Write([]byte("full"))
				mwCh <- e
			}()
			synctest.Wait()
			_ = mw2.Fd()
			if e := <-mwCh; !errors.Is(e, os.ErrDeadlineExceeded) {
				t.Fatalf("pollable Write after mid-wait Fd() = %v, want ErrDeadlineExceeded", e)
			}
			_ = mr2.Close()
			_ = mw2.Close()

			if err := syscall.Mknod("/tmp/emptyname.fifo", syscall.S_IFIFO|0o600, 0); err != nil {
				t.Fatal(err)
			}
			rawFifoFD, oerr := rawOpenatCall(testATFdCwd, mustCStr("/tmp/emptyname.fifo"), syscall.O_RDWR|syscall.O_NONBLOCK, 0)
			if oerr != nil {
				t.Fatal(oerr)
			}
			nfEmpty := os.NewFile(uintptr(rawFifoFD), "")
			fiEmpty, stErr := nfEmpty.Stat()
			if stErr != nil || fiEmpty.Name() != "." {
				t.Fatalf("NewFile(fifoFD, \"\").Stat() = (%v, %v), want Name() == \".\"", fiEmpty, stErr)
			}
			_ = nfEmpty.Close()

			var blkP [2]int
			if err := syscall.Pipe(blkP[:]); err != nil {
				t.Fatal(err)
			}
			inFlightCh := make(chan error, 1)
			go func() {
				var b [3]byte
				n, e := syscall.Read(blkP[0], b[:])
				if e == nil && (n != 3 || string(b[:]) != "xyz") {
					t.Errorf("in-flight blocking Read got (%d, %q)", n, b[:n])
				}
				inFlightCh <- e
			}()
			synctest.Wait()
			_, _ = rawFcntlCall(blkP[0], syscall.F_SETFL, syscall.O_NONBLOCK)
			time.Sleep(10 * time.Millisecond)
			_, _ = syscall.Write(blkP[1], []byte("xyz"))
			if e := <-inFlightCh; e != nil {
				t.Fatalf("in-flight blocking Read woken by F_SETFL(O_NONBLOCK) = %v, want nil", e)
			}
			_ = syscall.Close(blkP[0])
			_ = syscall.Close(blkP[1])

			// RawConn.Read and RawConn.Write mid-wait Fd() + SetDeadline(future) neither
			// re-invoke fn spuriously nor deadlock when pe.nonblock is cleared.
			rcPR, rcPW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			rcRConn, _ := rcPR.SyscallConn()
			rcWConn, _ := rcPW.SyscallConn()
			_ = rcPR.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			rcCalls := 0
			rcCh := make(chan error, 1)
			go func() {
				rcCh <- rcRConn.Read(func(fd uintptr) bool {
					rcCalls++
					var b [4]byte
					_, e := syscall.Read(int(fd), b[:])
					return e != syscall.EAGAIN
				})
			}()
			synctest.Wait()
			_ = rcPR.Fd()
			_ = rcPR.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
			_ = rcPW.SetWriteDeadline(time.Now().Add(40 * time.Millisecond))
			if e := <-rcCh; !errors.Is(e, os.ErrDeadlineExceeded) || rcCalls != 1 {
				t.Fatalf("RawConn.Read mid-wait Fd()+SetDeadline = (calls=%d, err=%v), want (1, ErrDeadlineExceeded)", rcCalls, e)
			}
			_ = rcPR.SetReadDeadline(time.Time{})
			_ = rcPW.SetWriteDeadline(time.Time{})
			if _, err := rcPW.Write(make([]byte, 65536)); err != nil {
				t.Fatal(err)
			}
			_ = rcPW.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
			rcWCalls := 0
			rcWCh := make(chan error, 1)
			go func() {
				rcWCh <- rcWConn.Write(func(fd uintptr) bool {
					rcWCalls++
					_, e := syscall.Write(int(fd), []byte("x"))
					return e != syscall.EAGAIN
				})
			}()
			synctest.Wait()
			_ = rcPW.Fd()
			_ = rcPW.SetWriteDeadline(time.Now().Add(40 * time.Millisecond))
			if e := <-rcWCh; !errors.Is(e, os.ErrDeadlineExceeded) || rcWCalls != 1 {
				t.Fatalf("RawConn.Write mid-wait Fd()+SetDeadline = (calls=%d, err=%v), want (1, ErrDeadlineExceeded)", rcWCalls, e)
			}
			_ = rcPR.Close()
			_ = rcPW.Close()
		})
	})

	// 4. DPOR schedule completeness across shared *dstPipeEnd status-flag mutations:
	// (a) F_SETFL(O_NONBLOCK) vs Dup Read explores BOTH EAGAIN and (0, nil) EOF.
	// (b) (*os.File).Fd() clearing O_NONBLOCK vs Dup Read explores BOTH EAGAIN and (0, nil) EOF.
	var sawSetflEAGAIN, sawSetflEOF atomic.Bool
	simulation.ExploreTest(t, 87, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		var fds [2]int
		if err := syscall.Pipe2(fds[:], syscall.O_CLOEXEC); err != nil {
			return err
		}
		dupR, err := rawDupCall(fds[0])
		if err != nil {
			return err
		}
		defer syscall.Close(fds[0])
		defer syscall.Close(dupR)

		g1Done := make(chan struct{})
		g2Done := make(chan struct{})
		var rN int
		var rErr error
		go func() {
			_, _ = rawFcntlCall(fds[0], syscall.F_SETFL, syscall.O_NONBLOCK)
			close(g1Done)
		}()
		go func() {
			defer close(g2Done)
			var b [4]byte
			rN, rErr = syscall.Read(dupR, b[:])
		}()
		<-g1Done
		_ = syscall.Close(fds[1])
		<-g2Done
		if errors.Is(rErr, syscall.EAGAIN) {
			sawSetflEAGAIN.Store(true)
		} else if rErr == nil && rN == 0 {
			sawSetflEOF.Store(true)
		} else {
			return fmt.Errorf("unexpected F_SETFL vs Dup Read outcome: (%d, %v)", rN, rErr)
		}
		return nil
	})
	if !sawSetflEAGAIN.Load() || !sawSetflEOF.Load() {
		t.Fatalf("DPOR F_SETFL vs Dup Read missed outcome: EAGAIN=%v EOF=%v", sawSetflEAGAIN.Load(), sawSetflEOF.Load())
	}

	var sawFdEAGAIN, sawFdEOF atomic.Bool
	simulation.ExploreTest(t, 88, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		rc, err := r.SyscallConn()
		if err != nil {
			return err
		}
		var dupR int
		_ = rc.Control(func(fd uintptr) {
			dupR, _ = rawDupCall(int(fd))
		})
		defer r.Close()
		defer syscall.Close(dupR)

		g1Done := make(chan struct{})
		g2Done := make(chan struct{})
		var rN int
		var rErr error
		go func() {
			_ = r.Fd()
			close(g1Done)
		}()
		go func() {
			defer close(g2Done)
			var b [4]byte
			rN, rErr = syscall.Read(dupR, b[:])
		}()
		<-g1Done
		_ = w.Close()
		<-g2Done
		if errors.Is(rErr, syscall.EAGAIN) {
			sawFdEAGAIN.Store(true)
		} else if rErr == nil && rN == 0 {
			sawFdEOF.Store(true)
		} else {
			return fmt.Errorf("unexpected Fd() vs Dup Read outcome: (%d, %v)", rN, rErr)
		}
		return nil
	})
	if !sawFdEAGAIN.Load() || !sawFdEOF.Load() {
		t.Fatalf("DPOR Fd() vs Dup Read missed outcome: EAGAIN=%v EOF=%v", sawFdEAGAIN.Load(), sawFdEOF.Load())
	}
}
