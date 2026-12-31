// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"errors"
	"fmt"
	"internal/poll"
	"internal/race"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/simulation"
	"testing/synctest"
)

func TestDSTVirtualFDMultiProcessSharedOFDLifecycle(t *testing.T) {
	// Process exit and CrashProcess preserve multi-process shared open descriptions
	// (cursor, O_APPEND, Flock, F_OFD_SETLK, and vfsmount pin) while peer holds an FD,
	// whereas last-holder close/exit and CrashHost release everything.
	simulation.Run(2, func() {
		simulation.Host("h", func() {
			if err := os.Mkdir("/mnt", 0o755); err != nil {
				t.Fatalf("Mkdir /mnt: %v", err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/mnt"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatalf("Mount /mnt: %v", err)
			}
			if err := os.WriteFile("/mnt/shared", []byte("0123456789"), 0o644); err != nil {
				t.Fatalf("WriteFile /mnt/shared: %v", err)
			}

			type sharedMsg struct {
				pid int
				f   *os.File
			}
			openedCh := make(chan sharedMsg, 1)
			adoptedReady := make(chan struct{})
			survivorProceed := make(chan struct{})
			survivorDone := make(chan struct{})

			go simulation.Process("opener", func() {
				f, err := os.OpenFile("/mnt/shared", os.O_RDWR, 0)
				if err != nil {
					panic(err)
				}
				fd := int(f.Fd())
				if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					panic(err)
				}
				if err := syscall.FcntlFlock(uintptr(fd), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 4}); err != nil {
					panic(err)
				}
				if _, err := f.Seek(4, io.SeekStart); err != nil {
					panic(err)
				}
				openedCh <- sharedMsg{pid: os.Getpid(), f: f}
				select {}
			})

			msg := <-openedCh
			go simulation.Process("survivor", func() {
				defer close(survivorDone)
				// Mint a virtual FD in survivor's table, dup it, and adopt via os.NewFile.
				sfd := int(msg.f.Fd())
				dupFD, err := rawDupCall(sfd)
				if err != nil {
					panic(err)
				}
				sf := os.NewFile(uintptr(dupFD), "/mnt/shared")
				_ = syscall.Close(sfd)
				close(adoptedReady)
				<-survivorProceed

				// Verify cursor (4), read/write, and locks all survived CrashProcess(opener)!
				pos, err := sf.Seek(0, io.SeekCurrent)
				if err != nil || pos != 4 {
					panic(fmt.Sprintf("survivor cursor after opener crash = (%d, %v), want 4", pos, err))
				}
				var b2 [2]byte
				if n, err := sf.Read(b2[:]); err != nil || n != 2 || string(b2[:]) != "45" {
					panic(fmt.Sprintf("survivor Read = (%q, %v), want 45", b2[:n], err))
				}
				if err := sf.Close(); err != nil {
					panic(err)
				}
			})

			<-adoptedReady
			simulation.CrashProcess("h", "opener")

			// While survivor still holds dupFD, /mnt is EBUSY and both Flock and OFD locks stay held!
			simulation.Process("contender", func() {
				cf, err := os.OpenFile("/mnt/shared", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("contender open: %v", err)
				}
				defer cf.Close()
				if err := syscall.Flock(int(cf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Fatalf("Flock while survivor alive = %v, want EWOULDBLOCK", err)
				}
				if err := syscall.FcntlFlock(cf.Fd(), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 4}); !errors.Is(err, syscall.EAGAIN) {
					t.Fatalf("OFD lock while survivor alive = %v, want EAGAIN", err)
				}
				if err := rawUmount2Call(mustCStr("/mnt"), 0); !errors.Is(err, syscall.EBUSY) {
					t.Fatalf("Umount while survivor alive = %v, want EBUSY", err)
				}
			})

			close(survivorProceed)
			<-survivorDone

			// Once survivor closed the last FD to the description, locks and mount pin are gone!
			simulation.Process("after_survivor", func() {
				cf, err := os.OpenFile("/mnt/shared", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("after_survivor open: %v", err)
				}
				if err := syscall.Flock(int(cf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Fatalf("Flock after survivor close: %v", err)
				}
				if err := syscall.FcntlFlock(cf.Fd(), 37, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 4}); err != nil {
					t.Fatalf("OFD lock after survivor close: %v", err)
				}
				_ = cf.Close()
				if err := rawUmount2Call(mustCStr("/mnt"), 0); err != nil {
					t.Fatalf("Umount after survivor close: %v", err)
				}
			})
		})

		// Cross-process Fd() auxFD caching, stale-slot re-minting, NewFile adoption of an auxFD,
		// and parent f.Close() detaching live auxFDs across multiple co-located processes
		// (including when pinned by SyscallConn.Control + raw Close(primaryFD)).
		simulation.Host("h_aux", func() {
			_ = os.WriteFile("/tmp/aux", []byte("aux-data"), 0o644)
			parentF, err := os.OpenFile("/tmp/aux", os.O_RDWR, 0)
			if err != nil {
				t.Fatalf("OpenFile /tmp/aux: %v", err)
			}

			// Child 1: cached Fd() returns identical slot, syscall.Close invalidates slot, next Fd() re-mints,
			// and os.NewFile directly adopts the auxFD slot.
			simulation.Process("aux_adopt", func() {
				fdA := int(parentF.Fd())
				fdB := int(parentF.Fd())
				if fdA != fdB || fdA < testVirtualFDBase {
					t.Fatalf("cached cross-proc Fd() = (%d, %d)", fdA, fdB)
				}
				_ = syscall.Close(fdA)
				fdReminted := int(parentF.Fd())
				if fdReminted < testVirtualFDBase {
					t.Fatalf("re-minted cross-proc Fd() = %d", fdReminted)
				}
				adopted := os.NewFile(uintptr(fdReminted), "adopted-aux")
				_ = adopted.Close()
			})

			// Children 2 & 3 keep live auxFD slots open while parent closes parentF (also testing
			// pendingClose + raw syscall.Close(primaryFD) inside RawConn.Control!).
			var c2FD, c3FD int
			ready2, ready3 := make(chan struct{}), make(chan struct{})
			checkDone2, checkDone3 := make(chan struct{}), make(chan struct{})
			proceedAux := make(chan struct{})
			go simulation.Process("aux_p2", func() {
				defer close(checkDone2)
				c2FD = int(parentF.Fd())
				close(ready2)
				<-proceedAux
				var st syscall.Stat_t
				if err := syscall.Fstat(c2FD, &st); !errors.Is(err, syscall.EBADF) {
					panic(fmt.Sprintf("aux_p2 Fstat after parent Close = %v, want EBADF", err))
				}
			})
			go simulation.Process("aux_p3", func() {
				defer close(checkDone3)
				c3FD = int(parentF.Fd())
				close(ready3)
				<-proceedAux
				var st syscall.Stat_t
				if err := syscall.Fstat(c3FD, &st); !errors.Is(err, syscall.EBADF) {
					panic(fmt.Sprintf("aux_p3 Fstat after parent Close = %v, want EBADF", err))
				}
			})
			<-ready2
			<-ready3

			rcParent, _ := parentF.SyscallConn()
			_ = rcParent.Control(func(rawFD uintptr) {
				_ = parentF.Close()           // sets closeCalled = true while rawRefs == 1
				_ = syscall.Close(int(rawFD)) // closes primaryFD while preserving teardown for auxFDs
			})
			close(proceedAux)
			<-checkDone2
			<-checkDone3

			// Reverse order inside Control (syscall.Close(rawFD) BEFORE parentF.Close()) AND
			// standalone syscall.Close(fd) outside Control must also detach live cross-proc auxFDs!
			for _, withControl := range []bool{true, false} {
				pf2, err := os.OpenFile("/tmp/aux", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("OpenFile /tmp/aux (withControl=%v): %v", withControl, err)
				}
				var peerAuxFD int
				pReady, pGo, pDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
				go simulation.Process("aux_rev", func() {
					defer close(pDone)
					peerAuxFD = int(pf2.Fd())
					close(pReady)
					<-pGo
					var st syscall.Stat_t
					if err := syscall.Fstat(peerAuxFD, &st); !errors.Is(err, syscall.EBADF) {
						panic(fmt.Sprintf("withControl=%v peerAuxFD Fstat = %v, want EBADF", withControl, err))
					}
				})
				<-pReady
				if withControl {
					rc2, _ := pf2.SyscallConn()
					_ = rc2.Control(func(rawFD uintptr) {
						_ = syscall.Close(int(rawFD))
						if err := pf2.Close(); !errors.Is(err, os.ErrClosed) {
							panic(fmt.Sprintf("Close after raw Close inside Control = %v, want ErrClosed", err))
						}
					})
				} else {
					_ = syscall.Close(int(pf2.Fd()))
				}
				close(pGo)
				<-pDone
			}
		})

		// CrashProcess and Process-exit of a goroutine pinned inside SyscallConn().Control
		// drain rawPins so surviving handles complete deferred Close(), releasing Flock and mount pins.
		simulation.Host("h_pin_crash", func() {
			if err := os.Mkdir("/pinmnt", 0o755); err != nil {
				t.Fatalf("Mkdir /pinmnt: %v", err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/pinmnt"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatalf("Mount /pinmnt: %v", err)
			}
			if err := os.WriteFile("/pinmnt/lock", []byte("L"), 0o644); err != nil {
				t.Fatalf("WriteFile /pinmnt/lock: %v", err)
			}

			for _, crashMode := range []bool{true, false} {
				pf, err := os.OpenFile("/pinmnt/lock", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("OpenFile /pinmnt/lock: %v", err)
				}
				if err := syscall.Flock(int(pf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Fatalf("Flock /pinmnt/lock: %v", err)
				}
				rc, _ := pf.SyscallConn()
				pinnedCh := make(chan struct{})
				if crashMode {
					go simulation.Process("pinner_crash", func() {
						_ = rc.Control(func(uintptr) {
							close(pinnedCh)
							select {}
						})
					})
					<-pinnedCh
					if err := pf.Close(); err != nil {
						t.Fatalf("deferred pf.Close before CrashProcess: %v", err)
					}
					simulation.CrashProcess("h_pin_crash", "pinner_crash")
				} else {
					exitDone := make(chan struct{})
					go func() {
						defer close(exitDone)
						simulation.Process("pinner_exit", func() {
							go func() {
								_ = rc.Control(func(uintptr) {
									close(pinnedCh)
									select {}
								})
							}()
							<-pinnedCh
						})
					}()
					<-pinnedCh
					if err := pf.Close(); err != nil {
						t.Fatalf("deferred pf.Close before Process exit: %v", err)
					}
					<-exitDone
				}

				probeF, err := os.OpenFile("/pinmnt/lock", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("probe OpenFile (crashMode=%v): %v", crashMode, err)
				}
				if err := syscall.Flock(int(probeF.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Fatalf("Flock still wedged after pinner death (crashMode=%v): %v", crashMode, err)
				}
				_ = syscall.Flock(int(probeF.Fd()), syscall.LOCK_UN)
				_ = probeF.Close()
			}

			// Blocking Flock waiter (pinOpenLocked fdget pin) killed by CrashProcess
			// must release its in-flight open-description pin so /pinmnt unmounts cleanly.
			holdF, err := os.OpenFile("/pinmnt/lock", os.O_RDWR, 0)
			if err != nil {
				t.Fatalf("holdF OpenFile: %v", err)
			}
			if err := syscall.Flock(int(holdF.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatalf("holdF Flock: %v", err)
			}
			waitEntered := make(chan struct{})
			go simulation.Process("flock_waiter_crash", func() {
				wf, werr := os.OpenFile("/pinmnt/lock", os.O_RDWR, 0)
				if werr != nil {
					panic(werr)
				}
				wfd := int(wf.Fd())
				close(waitEntered)
				_ = syscall.Flock(wfd, syscall.LOCK_EX)
			})
			<-waitEntered
			synctest.Wait()
			simulation.CrashProcess("h_pin_crash", "flock_waiter_crash")
			_ = holdF.Close()

			if err := rawUmount2Call(mustCStr("/pinmnt"), 0); err != nil {
				t.Fatalf("umount2 /pinmnt after pinner deaths = %v, want nil", err)
			}
		})

		// Standalone __O_SYNC (0x100000 without O_DSYNC) enforces full data+metadata durability across CrashHost.
		simulation.Host("h_osync", func() {
			sfd, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/osync_standalone"), testRawOSync|syscall.O_CREAT|syscall.O_RDWR, 0o600)
			if err != nil {
				t.Fatalf("openat(__O_SYNC): %v", err)
			}
			tmpDirF, _ := os.Open("/tmp")
			_ = tmpDirF.Sync()
			_ = tmpDirF.Close()
			if _, err := syscall.Write(sfd, []byte("durable-osync")); err != nil {
				t.Fatalf("Write(__O_SYNC): %v", err)
			}
			_ = syscall.Close(sfd)
		})
		simulation.CrashHost("h_osync")
		simulation.Host("h_osync", func() {
			got, err := os.ReadFile("/tmp/osync_standalone")
			if err != nil || string(got) != "durable-osync" {
				t.Fatalf("post-CrashHost standalone __O_SYNC content = (%q, %v), want durable-osync", got, err)
			}
		})

		// Cross-host Fd() refusal returns ^uintptr(0).
		var h1File *os.File
		simulation.Host("h_cross_1", func() {
			_ = os.WriteFile("/tmp/ch1", []byte("x"), 0o644)
			h1File, _ = os.Open("/tmp/ch1")
		})
		simulation.Host("h_cross_2", func() {
			if got := h1File.Fd(); got != ^uintptr(0) {
				t.Fatalf("cross-host Fd() = %d, want ^uintptr(0)", got)
			}
			rc, _ := h1File.SyscallConn()
			if err := rc.Control(func(uintptr) {}); !errors.Is(err, poll.ErrFileClosing) {
				t.Fatalf("cross-host SyscallConn.Control = %v, want poll.ErrFileClosing", err)
			}
		})
		simulation.Host("h_cross_1", func() {
			_ = h1File.Close()
		})

		// CrashHost drops all FD tables and open descriptions across co-located processes.
		var leakedHostFD int
		simulation.Host("h", func() {
			_ = os.WriteFile("/tmp/hc", []byte("x"), 0o644)
			fCh := make(chan *os.File, 1)
			ready := make(chan struct{})
			go simulation.Process("p1", func() {
				f, _ := os.OpenFile("/tmp/hc", os.O_RDWR, 0)
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
				fCh <- f
				select {}
			})
			shared := <-fCh
			go simulation.Process("p2", func() {
				leakedHostFD = int(shared.Fd())
				close(ready)
				select {}
			})
			<-ready
		})
		simulation.CrashHost("h")
		simulation.Host("h", func() {
			var st syscall.Stat_t
			if err := syscall.Fstat(leakedHostFD, &st); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("post-CrashHost Fstat(leakedHostFD) = %v, want EBADF", err)
			}
		})
	})
}

func TestDSTVirtualFDDPORRawConnAndOpenCloseRaces(t *testing.T) {
	// SyscallConn().Control pinning rawFD liveness against concurrent f.Close()
	// (callback never sees EBADF; explores both nil and poll.ErrFileClosing).
	var sawCtrlOK, sawCtrlClosing atomic.Bool
	simulation.ExploreTest(t, 71, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.WriteFile("/tmp/sc_race", []byte("ok"), 0o644); err != nil {
			return err
		}
		f, err := os.Open("/tmp/sc_race")
		if err != nil {
			return err
		}
		rc, err := f.SyscallConn()
		if err != nil {
			return err
		}
		start := make(chan struct{})
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		var ctrlErr, innerFstatErr error
		go func() {
			defer close(d1)
			<-start
			ctrlErr = rc.Control(func(fd uintptr) {
				var st syscall.Stat_t
				innerFstatErr = syscall.Fstat(int(fd), &st)
			})
		}()
		go func() {
			defer close(d2)
			<-start
			_ = f.Close()
		}()
		synctest.Wait()
		close(start)
		<-d1
		<-d2
		if innerFstatErr != nil {
			return fmt.Errorf("Fstat inside pinned RawConn.Control failed: %v", innerFstatErr)
		}
		switch {
		case ctrlErr == nil:
			sawCtrlOK.Store(true)
		case errors.Is(ctrlErr, poll.ErrFileClosing):
			sawCtrlClosing.Store(true)
		default:
			return fmt.Errorf("unexpected Control err: %v", ctrlErr)
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(testVirtualFDBase, &st); !errors.Is(err, syscall.EBADF) {
			return fmt.Errorf("deferred Close after Control exited left vfd open: %v", err)
		}
		return nil
	})
	if !sawCtrlOK.Load() || !sawCtrlClosing.Load() {
		t.Fatalf("DPOR missed SyscallConn.Control vs Close outcome: sawOK=%v sawClosing=%v",
			sawCtrlOK.Load(), sawCtrlClosing.Load())
	}

	if race.Enabled {
		return
	}

	// Same-process SYS_OPENAT allocating 1<<30 racing syscall.Fstat(1<<30) explores both outcomes.
	var sawOpenFstatOK, sawOpenFstatEBADF atomic.Bool
	simulation.ExploreTest(t, 73, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.WriteFile("/tmp/open_race", []byte("z"), 0o644); err != nil {
			return err
		}
		start := make(chan struct{})
		d1 := make(chan struct{})
		d2 := make(chan struct{})
		var openedFD int
		var ferr error
		go func() {
			defer close(d1)
			<-start
			var oerr error
			openedFD, oerr = rawOpenatCall(testATFdCwd, mustCStr("/tmp/open_race"), syscall.O_RDONLY, 0)
			if oerr != nil {
				panic(oerr)
			}
		}()
		go func() {
			defer close(d2)
			<-start
			var st syscall.Stat_t
			ferr = syscall.Fstat(testVirtualFDBase, &st)
		}()
		synctest.Wait()
		close(start)
		<-d1
		<-d2
		_ = syscall.Close(openedFD)
		switch {
		case ferr == nil:
			sawOpenFstatOK.Store(true)
		case errors.Is(ferr, syscall.EBADF):
			sawOpenFstatEBADF.Store(true)
		default:
			return fmt.Errorf("unexpected Fstat vs openat err: %v", ferr)
		}
		return nil
	})
	if !sawOpenFstatOK.Load() || !sawOpenFstatEBADF.Load() {
		t.Fatalf("DPOR missed openat(1<<30) vs Fstat(1<<30): sawOK=%v sawEBADF=%v",
			sawOpenFstatOK.Load(), sawOpenFstatEBADF.Load())
	}

	// Lstat("/proc/self/fd/1<<30") racing Open("/tmp/pfd_race"), ReadDir("/proc/self/fd") racing Dup,
	// and dup2 overwriting f's FD while openRefs == 2 racing f.Read regardless of goroutine spawn order.
	for _, readerFirst := range []bool{false, true} {
		var sawProcFDGone, sawProcFDLive atomic.Bool
		simulation.ExploreTest(t, 79, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.WriteFile("/tmp/pfd_race", []byte("z"), 0o644); err != nil {
				return err
			}
			start := make(chan struct{})
			d1 := make(chan struct{})
			d2 := make(chan struct{})
			var opened *os.File
			var lfi os.FileInfo
			var lerr error
			targetLink := fmt.Sprintf("/proc/self/fd/%d", testVirtualFDBase)
			runOpen := func(done chan struct{}) {
				defer close(done)
				<-start
				var oerr error
				opened, oerr = os.Open("/tmp/pfd_race")
				if oerr != nil {
					panic(oerr)
				}
			}
			runLstat := func(done chan struct{}) {
				defer close(done)
				<-start
				lfi, lerr = os.Lstat(targetLink)
			}
			if readerFirst {
				go runLstat(d1)
				go runOpen(d2)
			} else {
				go runOpen(d1)
				go runLstat(d2)
			}
			synctest.Wait()
			close(start)
			<-d1
			<-d2
			_ = opened.Close()
			switch {
			case lerr == nil && lfi.Mode()&os.ModeSymlink != 0:
				sawProcFDLive.Store(true)
			case errors.Is(lerr, syscall.ENOENT):
				sawProcFDGone.Store(true)
			default:
				return fmt.Errorf("unexpected Lstat(%s) result: fi=%v err=%v", targetLink, lfi, lerr)
			}
			return nil
		})
		if !sawProcFDLive.Load() || !sawProcFDGone.Load() {
			t.Fatalf("DPOR (readerFirst=%v) missed Lstat(/proc/self/fd/1<<30) vs Open: live=%v gone=%v",
				readerFirst, sawProcFDLive.Load(), sawProcFDGone.Load())
		}

		var sawDir2, sawDir3 atomic.Bool
		simulation.ExploreTest(t, 83, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.WriteFile("/tmp/pfd_other", []byte("x"), 0o644); err != nil {
				return err
			}
			otherF, err := os.Open("/tmp/pfd_other")
			if err != nil {
				return err
			}
			otherFD := int(otherF.Fd())
			fdDir, err := os.Open("/proc/self/fd")
			if err != nil {
				_ = otherF.Close()
				return err
			}
			start := make(chan struct{})
			d1 := make(chan struct{})
			d2 := make(chan struct{})
			var dupFD int
			var names []string
			runDup := func(done chan struct{}) {
				defer close(done)
				<-start
				var derr error
				dupFD, derr = rawDupCall(otherFD)
				if derr != nil {
					panic(derr)
				}
			}
			runReaddir := func(done chan struct{}) {
				defer close(done)
				<-start
				var rerr error
				names, rerr = fdDir.Readdirnames(-1)
				if rerr != nil {
					panic(rerr)
				}
			}
			if readerFirst {
				go runReaddir(d1)
				go runDup(d2)
			} else {
				go runDup(d1)
				go runReaddir(d2)
			}
			synctest.Wait()
			close(start)
			<-d1
			<-d2
			_ = syscall.Close(dupFD)
			_ = fdDir.Close()
			_ = otherF.Close()
			switch len(names) {
			case 2:
				sawDir2.Store(true)
			case 3:
				sawDir3.Store(true)
			default:
				return fmt.Errorf("unexpected /proc/self/fd entry count %d: %v", len(names), names)
			}
			return nil
		})
		if !sawDir2.Load() || !sawDir3.Load() {
			t.Fatalf("DPOR (readerFirst=%v) missed ReadDir(/proc/self/fd) vs independent Dup: saw2=%v saw3=%v",
				readerFirst, sawDir2.Load(), sawDir3.Load())
		}

		var sawDupReadOK, sawDupReadClosed atomic.Bool
		simulation.ExploreTest(t, 89, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			if err := os.WriteFile("/tmp/dup_x", []byte("X"), 0o644); err != nil {
				return err
			}
			if err := os.WriteFile("/tmp/dup_y", []byte("Y"), 0o644); err != nil {
				return err
			}
			fx, err := os.Open("/tmp/dup_x")
			if err != nil {
				return err
			}
			vfdX := int(fx.Fd())
			keepDup, err := rawDupCall(vfdX)
			if err != nil {
				_ = fx.Close()
				return err
			}
			fy, err := os.Open("/tmp/dup_y")
			if err != nil {
				_ = syscall.Close(keepDup)
				_ = fx.Close()
				return err
			}
			vfdY := int(fy.Fd())
			start := make(chan struct{})
			d1 := make(chan struct{})
			d2 := make(chan struct{})
			var rerr error
			runRead := func(done chan struct{}) {
				defer close(done)
				<-start
				var b [1]byte
				_, rerr = fx.Read(b[:])
			}
			runOverwrite := func(done chan struct{}) {
				defer close(done)
				<-start
				if _, derr := rawDup2Call(vfdY, vfdX); derr != nil {
					panic(derr)
				}
			}
			if readerFirst {
				go runRead(d1)
				go runOverwrite(d2)
			} else {
				go runOverwrite(d1)
				go runRead(d2)
			}
			synctest.Wait()
			close(start)
			<-d1
			<-d2
			_ = syscall.Close(vfdX)
			_ = syscall.Close(keepDup)
			_ = fy.Close()
			switch {
			case rerr == nil:
				sawDupReadOK.Store(true)
			case errors.Is(rerr, os.ErrClosed):
				sawDupReadClosed.Store(true)
			default:
				return fmt.Errorf("unexpected fx.Read vs dup2 err: %v", rerr)
			}
			return nil
		})
		if !sawDupReadOK.Load() || !sawDupReadClosed.Load() {
			t.Fatalf("DPOR (readerFirst=%v) missed fx.Read vs dup2 overwrite: ok=%v closed=%v",
				readerFirst, sawDupReadOK.Load(), sawDupReadClosed.Load())
		}
	}
}

func TestDSTVirtualFDDPORDupAndSharedLockRaces(t *testing.T) {
	if race.Enabled {
		return
	}

	// Cross-process /proc/<pid2>/fd/<dupFD> Lstat racing P2 exit explores both ModeSymlink and ENOENT.
	for _, readerFirst := range []bool{false, true} {
		var sawCrossLive, sawCrossDead atomic.Bool
		simulation.ExploreTest(t, 97, simulation.ExploreOptions{
			Mode:         simulation.DPOR,
			MaxSchedules: 64,
		}, func() error {
			var resErr error
			simulation.Host("h_xproc", func() {
				_ = os.WriteFile("/tmp/xp", []byte("x"), 0o644)
				sharedF, err := os.Open("/tmp/xp")
				if err != nil {
					resErr = err
					return
				}
				defer sharedF.Close()

				type p2Info struct {
					pid int
					fd  int
				}
				ready := make(chan p2Info, 1)
				p2Done := make(chan struct{})
				dLstat := make(chan struct{})
				var lfi os.FileInfo
				var lerr error

				startP2 := func() {
					go func() {
						defer close(p2Done)
						simulation.Process("p2_dup_exit", func() {
							dupFD, derr := rawDupCall(int(sharedF.Fd()))
							if derr != nil {
								panic(derr)
							}
							ready <- p2Info{pid: os.Getpid(), fd: dupFD}
						})
					}()
				}
				runCrossLstat := func() {
					go func() {
						defer close(dLstat)
						info := <-ready
						lfi, lerr = os.Lstat(fmt.Sprintf("/proc/%d/fd/%d", info.pid, info.fd))
					}()
				}

				if readerFirst {
					runCrossLstat()
					startP2()
				} else {
					startP2()
					runCrossLstat()
				}
				<-p2Done
				<-dLstat
				switch {
				case lerr == nil && lfi.Mode()&os.ModeSymlink != 0:
					sawCrossLive.Store(true)
				case errors.Is(lerr, syscall.ENOENT):
					sawCrossDead.Store(true)
				default:
					resErr = fmt.Errorf("unexpected cross-proc Lstat: fi=%v err=%v", lfi, lerr)
				}
			})
			return resErr
		})
		if !sawCrossLive.Load() || !sawCrossDead.Load() {
			t.Fatalf("DPOR (readerFirst=%v) missed cross-proc /proc/<pid2>/fd/<dupFD> vs immediate P2 exit: live=%v dead=%v",
				readerFirst, sawCrossLive.Load(), sawCrossDead.Load())
		}
	}

	// Opener Process exit detaching co-located auxFDs (releasing shared Flock and mount pin,
	// including deferred RawConn.Control close), plus DPOR dirfd-anchored SYS_OPENAT and
	// Readdirnames on /proc/<pid2>/fd racing P2 exit.
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/tmp/aux_mnt", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/aux_mnt"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatal(err)
			}
			var borrowedF *os.File
			var p2AuxFD int
			p1Ready := make(chan struct{})
			p1Exit := make(chan struct{})
			p1Done := make(chan struct{})
			go func() {
				defer close(p1Done)
				simulation.Process("p1_opener", func() {
					var oerr error
					borrowedF, oerr = os.OpenFile("/tmp/aux_mnt/lk", os.O_CREATE|os.O_RDWR, 0o644)
					if oerr != nil {
						panic(oerr)
					}
					if ferr := syscall.Flock(int(borrowedF.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); ferr != nil {
						panic(ferr)
					}
					close(p1Ready)
					<-p1Exit
				})
			}()
			<-p1Ready

			p2Borrowed := make(chan struct{})
			p2Check := make(chan struct{})
			p2Done := make(chan struct{})
			var postExitFstatErr, postExitFlockErr, postExitUmountErr error
			go func() {
				defer close(p2Done)
				simulation.Process("p2_borrower", func() {
					p2AuxFD = int(borrowedF.Fd())
					close(p2Borrowed)
					<-p2Check
					var st syscall.Stat_t
					postExitFstatErr = syscall.Fstat(p2AuxFD, &st)
					probeF, perr := os.OpenFile("/tmp/aux_mnt/lk", os.O_RDWR, 0)
					if perr != nil {
						panic(perr)
					}
					postExitFlockErr = syscall.Flock(int(probeF.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
					_ = probeF.Close()
					postExitUmountErr = rawUmount2Call(mustCStr("/tmp/aux_mnt"), 0)
				})
			}()
			<-p2Borrowed
			close(p1Exit)
			<-p1Done
			close(p2Check)
			<-p2Done
			if !errors.Is(postExitFstatErr, syscall.EBADF) || postExitFlockErr != nil || postExitUmountErr != nil {
				t.Fatalf("opener exit leaked borrower auxFD: fstat=%v flock=%v umount=%v",
					postExitFstatErr, postExitFlockErr, postExitUmountErr)
			}

			// Deferred explicit Close() inside P2 RawConn.Control while P1 exits drains auxFD on Control exit.
			if err := rawMountCall(mustCStr("tmpfs"), mustCStr("/tmp/aux_mnt"), mustCStr("tmpfs"), 0, nil); err != nil {
				t.Fatal(err)
			}
			var rcFile *os.File
			rcReady := make(chan struct{})
			rcP1Exit := make(chan struct{})
			rcP1Done := make(chan struct{})
			go func() {
				defer close(rcP1Done)
				simulation.Process("p1_rc_opener", func() {
					var oerr error
					rcFile, oerr = os.OpenFile("/tmp/aux_mnt/rc", os.O_CREATE|os.O_RDWR, 0o644)
					if oerr != nil {
						panic(oerr)
					}
					close(rcReady)
					<-rcP1Exit
					_ = rcFile.Close()
				})
			}()
			<-rcReady
			inCtrl := make(chan uintptr, 1)
			relCtrl := make(chan struct{})
			p2RCDone := make(chan struct{})
			var afterCtrlFstatErr error
			go func() {
				defer close(p2RCDone)
				simulation.Process("p2_rc_pin", func() {
					rc, rerr := rcFile.SyscallConn()
					if rerr != nil {
						panic(rerr)
					}
					var pinnedFD int
					_ = rc.Control(func(fd uintptr) {
						pinnedFD = int(fd)
						inCtrl <- fd
						<-relCtrl
					})
					var st syscall.Stat_t
					afterCtrlFstatErr = syscall.Fstat(pinnedFD, &st)
				})
			}()
			<-inCtrl
			close(rcP1Exit)
			<-rcP1Done
			close(relCtrl)
			<-p2RCDone
			if !errors.Is(afterCtrlFstatErr, syscall.EBADF) {
				t.Fatalf("auxFD survived deferred Close + P1 exit after RawConn.Control: %v", afterCtrlFstatErr)
			}
			if err := rawUmount2Call(mustCStr("/tmp/aux_mnt"), 0); err != nil {
				t.Fatalf("umount /tmp/aux_mnt after deferred RawConn.Control close: %v", err)
			}
		})
	})

	// DPOR: dirfd-anchored SYS_OPENAT on /proc/<pid2>/fd/<vfd> racing P2 exit.
	var sawOpenatLive, sawOpenatDead atomic.Bool
	simulation.ExploreTest(t, 407, simulation.ExploreOptions{Mode: simulation.DPOR}, func() error {
		var resErr error
		simulation.Host("h", func() {
			if err := os.WriteFile("/tmp/dp_at", []byte("at"), 0o644); err != nil {
				resErr = err
				return
			}
			type infoT struct {
				pid int
				fd  int
			}
			infoCh := make(chan infoT, 1)
			goGate := make(chan struct{})
			p2Done := make(chan struct{})
			dOpen := make(chan struct{})
			go func() {
				defer close(p2Done)
				simulation.Process("p2_at_target", func() {
					f, err := os.Open("/tmp/dp_at")
					if err != nil {
						panic(err)
					}
					infoCh <- infoT{pid: os.Getpid(), fd: int(f.Fd())}
					<-goGate
				})
			}()
			inf := <-infoCh
			fdDir, err := os.OpenFile(fmt.Sprintf("/proc/%d/fd", inf.pid), testOPath|syscall.O_DIRECTORY, 0)
			if err != nil {
				resErr = err
				close(goGate)
				<-p2Done
				return
			}
			defer fdDir.Close()
			var openedFD int
			var openErr error
			fdStr := strconv.Itoa(inf.fd)
			go func() {
				defer close(dOpen)
				<-goGate
				openedFD, openErr = rawOpenatCall(int(fdDir.Fd()), mustCStr(fdStr), syscall.O_RDONLY, 0)
				if openErr == nil {
					_ = syscall.Close(openedFD)
				}
			}()
			synctest.Wait()
			close(goGate)
			<-p2Done
			<-dOpen
			switch {
			case openErr == nil:
				sawOpenatLive.Store(true)
			case errors.Is(openErr, syscall.ENOENT):
				sawOpenatDead.Store(true)
			default:
				resErr = fmt.Errorf("unexpected dirfd openat err: %v", openErr)
			}
		})
		return resErr
	})
	if !sawOpenatLive.Load() || !sawOpenatDead.Load() {
		t.Fatalf("DPOR missed dirfd-anchored /proc/<pid2>/fd openat vs P2 exit: live=%v dead=%v",
			sawOpenatLive.Load(), sawOpenatDead.Load())
	}

	// DPOR: Readdirnames(-1) on already-open /proc/<pid2>/fd racing 0-FD P2 exit.
	var sawEmptyDir, sawDeadDir atomic.Bool
	simulation.ExploreTest(t, 408, simulation.ExploreOptions{Mode: simulation.DPOR}, func() error {
		var resErr error
		simulation.Host("h", func() {
			pidCh := make(chan int, 1)
			goGate := make(chan struct{})
			p2Done := make(chan struct{})
			dRead := make(chan struct{})
			go func() {
				defer close(p2Done)
				simulation.Process("p2_zero_fd", func() {
					pidCh <- os.Getpid()
					<-goGate
				})
			}()
			pid2 := <-pidCh
			fdDir, err := os.Open(fmt.Sprintf("/proc/%d/fd", pid2))
			if err != nil {
				resErr = err
				close(goGate)
				<-p2Done
				return
			}
			defer fdDir.Close()
			var names []string
			var rdErr error
			go func() {
				defer close(dRead)
				<-goGate
				names, rdErr = fdDir.Readdirnames(-1)
			}()
			synctest.Wait()
			close(goGate)
			<-p2Done
			<-dRead
			switch {
			case rdErr == nil && len(names) == 0:
				sawEmptyDir.Store(true)
			case errors.Is(rdErr, syscall.ENOENT):
				sawDeadDir.Store(true)
			default:
				resErr = fmt.Errorf("unexpected 0-FD /proc/<pid2>/fd Readdirnames: names=%v err=%v", names, rdErr)
			}
		})
		return resErr
	})
	if !sawEmptyDir.Load() || !sawDeadDir.Load() {
		t.Fatalf("DPOR missed 0-FD /proc/<pid2>/fd Readdirnames vs P2 exit: empty=%v dead=%v",
			sawEmptyDir.Load(), sawDeadDir.Load())
	}
}

func TestDSTVirtualFDDPORProcFSAndTableConflicts(t *testing.T) {
	dporOpts := simulation.ExploreOptions{Mode: simulation.DPOR}
	if race.Enabled {
		dporOpts.MaxSchedules = 64
	}
	const nsfsMagic = 0x6e736673
	var sawNSLive, sawNSClosed atomic.Bool
	simulation.ExploreTest(t, 410, dporOpts, func() error {
		var resErr error
		simulation.Host("h", func() {
			nsf, err := os.OpenFile("/proc/self/ns/pid", testOPath, 0)
			if err != nil {
				resErr = err
				return
			}
			nsFD := int(nsf.Fd())
			goGate := make(chan struct{})
			d1, d2 := make(chan struct{}), make(chan struct{})
			var st syscall.Statfs_t
			var stErr error
			go func() {
				defer close(d1)
				<-goGate
				stErr = syscall.Fstatfs(nsFD, &st)
			}()
			go func() {
				defer close(d2)
				<-goGate
				_ = syscall.Close(nsFD)
			}()
			synctest.Wait()
			close(goGate)
			<-d1
			<-d2
			switch {
			case stErr == nil:
				if int64(st.Type) != nsfsMagic {
					resErr = fmt.Errorf("torn Fstatfs on nsfs FD: Type=%#x, want %#x", uint64(st.Type), nsfsMagic)
					return
				}
				sawNSLive.Store(true)
			case errors.Is(stErr, syscall.EBADF):
				sawNSClosed.Store(true)
			default:
				resErr = fmt.Errorf("unexpected nsfs Fstatfs err: %v", stErr)
			}
		})
		return resErr
	})
	if !race.Enabled && (!sawNSLive.Load() || !sawNSClosed.Load()) {
		t.Fatalf("DPOR nsfs Fstatfs vs Close incomplete: live=%v closed=%v", sawNSLive.Load(), sawNSClosed.Load())
	}

	var sawXLive, sawXClosed atomic.Bool
	simulation.ExploreTest(t, 411, dporOpts, func() error {
		var resErr error
		simulation.Host("h", func() {
			sf, err := os.Open("/proc/self/stat")
			if err != nil {
				resErr = err
				return
			}
			sFD := int(sf.Fd())
			goGate := make(chan struct{})
			d1, d2 := make(chan struct{}), make(chan struct{})
			var xerr error
			go func() {
				defer close(d1)
				<-goGate
				_, xerr = rawXattrGet(syscall.SYS_FGETXATTR, nil, sFD, mustCStr("user.k"), nil, 0)
			}()
			go func() {
				defer close(d2)
				<-goGate
				_ = syscall.Close(sFD)
			}()
			synctest.Wait()
			close(goGate)
			<-d1
			<-d2
			switch {
			case errors.Is(xerr, syscall.EOPNOTSUPP):
				sawXLive.Store(true)
			case errors.Is(xerr, syscall.EBADF):
				sawXClosed.Store(true)
			default:
				resErr = fmt.Errorf("unexpected proc Fgetxattr err: %v", xerr)
			}
		})
		return resErr
	})
	if !race.Enabled && (!sawXLive.Load() || !sawXClosed.Load()) {
		t.Fatalf("DPOR proc Fgetxattr vs Close incomplete: live=%v closed=%v", sawXLive.Load(), sawXClosed.Load())
	}

	var sawProcFstatfsOK, sawProcFstatfsEBADF atomic.Bool
	simulation.ExploreTest(t, 4251, dporOpts, func() error {
		var resErr error
		simulation.Host("h", func() {
			pf, err := os.Open("/proc/self/stat")
			if err != nil {
				resErr = err
				return
			}
			pfd := int(pf.Fd())
			d1, d2 := make(chan struct{}), make(chan struct{})
			var stErr error
			go func() {
				defer close(d1)
				var st syscall.Statfs_t
				stErr = syscall.Fstatfs(pfd, &st)
			}()
			go func() {
				defer close(d2)
				_ = pf.Close()
			}()
			<-d1
			<-d2
			if stErr == nil {
				sawProcFstatfsOK.Store(true)
			} else if errors.Is(stErr, syscall.EBADF) {
				sawProcFstatfsEBADF.Store(true)
			} else {
				resErr = stErr
			}
		})
		return resErr
	})
	if !race.Enabled && (!sawProcFstatfsOK.Load() || !sawProcFstatfsEBADF.Load()) {
		t.Fatalf("Fstatfs(procFD) vs Close DPOR incomplete: ok=%v ebadf=%v",
			sawProcFstatfsOK.Load(), sawProcFstatfsEBADF.Load())
	}

	// Verify running Process("empty_untouched", func() {}) followed by rand.Uint64() produces
	// the exact same uint64 in a fresh untouched dstFDRegistry bubble as in a same-seed bubble
	// where a sibling Host("other") first churned dstFDRegistry across processes.
	runEmptyProcRNG := func(churnOtherHost bool) uint64 {
		var got uint64
		simulation.Run(4120, func() {
			startH := make(chan struct{})
			doneH := make(chan struct{})
			go func() {
				defer close(doneH)
				<-startH
				simulation.Host("h", func() {
					simulation.Process("empty_untouched", func() {})
					got = rand.Uint64()
				})
			}()
			var keepOther *os.File
			if churnOtherHost {
				simulation.Host("other", func() {
					var err error
					keepOther, err = os.OpenFile("/tmp/keep_other", os.O_CREATE|os.O_RDWR, 0o644)
					if err != nil {
						t.Fatal(err)
					}
					for i := 0; i < 3; i++ {
						simulation.Process("churn_"+strconv.Itoa(i), func() {
							f, oerr := os.OpenFile("/tmp/churn_fd", os.O_CREATE|os.O_RDWR, 0o644)
							if oerr != nil {
								t.Fatal(oerr)
							}
							dupFD, derr := rawDupCall(int(f.Fd()))
							if derr != nil {
								t.Fatal(derr)
							}
							_ = syscall.Close(dupFD)
							_ = f.Close()
						})
					}
				})
			}
			close(startH)
			<-doneH
			if keepOther != nil {
				simulation.Host("other", func() {
					_ = keepOther.Close()
				})
			}
		})
		return got
	}
	if rFresh, rChurned := runEmptyProcRNG(false), runEmptyProcRNG(true); rFresh != rChurned {
		t.Fatalf("empty_untouched Process exit RNG drifted after sibling-host dstFDRegistry churn: fresh=%#x churned=%#x", rFresh, rChurned)
	}

	// Read-only /proc/<pid> walks on a 0-FD foreign process and untouched-registry Process exits
	// draw zero g.dstrand values: outcomes(DPOR) == outcomes(Exhaustive).
	if !race.Enabled {
		collectReadOnlyProcOutcomes := func(mode simulation.ExploreMode) map[[2]uint64]bool {
			seen := make(map[[2]uint64]bool)
			simulation.ExploreTest(t, 412, simulation.ExploreOptions{Mode: mode}, func() error {
				var pair [2]uint64
				var resErr error
				simulation.Host("h", func() {
					if _, e := os.Stat("/tmp"); e != nil {
						resErr = e
						return
					}
					simulation.Process("empty_untouched", func() {})
					pidCh := make(chan int, 1)
					hold := make(chan struct{})
					p2Done := make(chan struct{})
					go func() {
						defer close(p2Done)
						simulation.Process("p2_readonly_target", func() {
							pidCh <- os.Getpid()
							<-hold
						})
					}()
					pid2 := <-pidCh
					nsPath := fmt.Sprintf("/proc/%d/ns/pid", pid2)
					statPath := fmt.Sprintf("/proc/%d/stat", pid2)
					goGate := make(chan struct{})
					d1, d2 := make(chan struct{}), make(chan struct{})
					go func() {
						defer close(d1)
						<-goGate
						if _, e := os.Readlink(nsPath); e != nil {
							resErr = e
						}
						pair[0] = rand.Uint64()
					}()
					go func() {
						defer close(d2)
						<-goGate
						if _, e := os.Stat(statPath); e != nil {
							resErr = e
						}
						pair[1] = rand.Uint64()
					}()
					synctest.Wait()
					close(goGate)
					<-d1
					<-d2
					close(hold)
					<-p2Done
				})
				seen[pair] = true
				return resErr
			})
			return seen
		}
		dporReadOutcomes := collectReadOnlyProcOutcomes(simulation.DPOR)
		exhReadOutcomes := collectReadOnlyProcOutcomes(simulation.Exhaustive)
		if !maps.Equal(dporReadOutcomes, exhReadOutcomes) || len(exhReadOutcomes) != 1 {
			t.Fatalf("read-only /proc/<pid> RNG perturbation: DPOR=%v Exhaustive=%v (want 1 identical outcome)",
				dporReadOutcomes, exhReadOutcomes)
		}
	}

	testDSTVirtualFDDPORFDTableSlotConflicts(t, dporOpts)
}

func testDSTVirtualFDDPORFDTableSlotConflicts(t *testing.T, dporOpts simulation.ExploreOptions) {
	t.Helper()

	// Close(fd0) vs Open("/tmp/b") explores BOTH fd0+1 and lowest-free reuse fd0 under DPOR.
	var sawReuseFD0, sawAllocFD1 atomic.Bool
	simulation.ExploreTest(t, 413, dporOpts, func() error {
		var resErr error
		simulation.Host("h", func() {
			_ = os.WriteFile("/tmp/a", []byte("a"), 0o644)
			_ = os.WriteFile("/tmp/b", []byte("b"), 0o644)
			f0, err := os.Open("/tmp/a")
			if err != nil {
				resErr = err
				return
			}
			fd0 := int(f0.Fd())
			goGate := make(chan struct{})
			d1, d2 := make(chan struct{}), make(chan struct{})
			var gotFD int
			go func() {
				defer close(d1)
				<-goGate
				f1, e := os.Open("/tmp/b")
				if e != nil {
					resErr = e
					return
				}
				gotFD = int(f1.Fd())
				_ = f1.Close()
			}()
			go func() {
				defer close(d2)
				<-goGate
				_ = syscall.Close(fd0)
			}()
			synctest.Wait()
			close(goGate)
			<-d1
			<-d2
			if gotFD == fd0 {
				sawReuseFD0.Store(true)
			} else if gotFD == fd0+1 {
				sawAllocFD1.Store(true)
			}
		})
		return resErr
	})
	if !race.Enabled && (!sawReuseFD0.Load() || !sawAllocFD1.Load()) {
		t.Fatalf("DPOR missed Close(fd0) vs Open lowest-free reuse: reuse=%v next=%v",
			sawReuseFD0.Load(), sawAllocFD1.Load())
	}

	// Open("/tmp/a") vs Open("/tmp/b") in same process explores BOTH FD assignment orders under DPOR.
	var sawOrderAB, sawOrderBA atomic.Bool
	simulation.ExploreTest(t, 414, dporOpts, func() error {
		var resErr error
		simulation.Host("h", func() {
			_ = os.WriteFile("/tmp/a", []byte("a"), 0o644)
			_ = os.WriteFile("/tmp/b", []byte("b"), 0o644)
			goGate := make(chan struct{})
			d1, d2 := make(chan struct{}), make(chan struct{})
			var fa, fb *os.File
			var fdA, fdB int
			go func() {
				defer close(d1)
				<-goGate
				var e error
				fa, e = os.Open("/tmp/a")
				if e != nil {
					resErr = e
					return
				}
				fdA = int(fa.Fd())
			}()
			go func() {
				defer close(d2)
				<-goGate
				var e error
				fb, e = os.Open("/tmp/b")
				if e != nil {
					resErr = e
					return
				}
				fdB = int(fb.Fd())
			}()
			synctest.Wait()
			close(goGate)
			<-d1
			<-d2
			if fa != nil {
				_ = fa.Close()
			}
			if fb != nil {
				_ = fb.Close()
			}
			if fdA == fdB {
				resErr = fmt.Errorf("concurrent open assigned duplicate FD %d", fdA)
				return
			}
			if fdA < fdB {
				sawOrderAB.Store(true)
			} else {
				sawOrderBA.Store(true)
			}
		})
		return resErr
	})
	if !race.Enabled && (!sawOrderAB.Load() || !sawOrderBA.Load()) {
		t.Fatalf("DPOR missed concurrent Open vs Open FD orderings: AB=%v BA=%v",
			sawOrderAB.Load(), sawOrderBA.Load())
	}

	// os.NewFile adoption of closure-borrowed auxFD vs foreign ReadDir(/proc/<pid2>/fd) under DPOR.
	var sawHiddenBeforeAdopt, sawVisibleAfterAdopt atomic.Bool
	simulation.ExploreTest(t, 415, dporOpts, func() error {
		var resErr error
		simulation.Host("h", func() {
			_ = os.WriteFile("/tmp/adopt", []byte("x"), 0o644)
			p1F, err := os.Open("/tmp/adopt")
			if err != nil {
				resErr = err
				return
			}
			defer p1F.Close()

			type p2Info struct {
				pid   int
				auxFD int
			}
			infoCh := make(chan p2Info, 1)
			goGate := make(chan struct{})
			releaseP2 := make(chan struct{})
			dAdopt := make(chan struct{})
			p2Done := make(chan struct{})
			dRead := make(chan struct{})

			go func() {
				defer close(p2Done)
				simulation.Process("p2_adopter", func() {
					aux := int(p1F.Fd())
					infoCh <- p2Info{pid: os.Getpid(), auxFD: aux}
					<-goGate
					af := os.NewFile(uintptr(aux), "adopted")
					close(dAdopt)
					<-releaseP2
					_ = af.Close()
				})
			}()
			inf := <-infoCh
			var sawCount int
			go func() {
				defer close(dRead)
				<-goGate
				ents, e := os.ReadDir(fmt.Sprintf("/proc/%d/fd", inf.pid))
				if e != nil {
					resErr = e
					return
				}
				sawCount = len(ents)
			}()
			synctest.Wait()
			close(goGate)
			<-dAdopt
			<-dRead
			close(releaseP2)
			<-p2Done
			switch sawCount {
			case 0:
				sawHiddenBeforeAdopt.Store(true)
			case 1:
				sawVisibleAfterAdopt.Store(true)
			default:
				resErr = fmt.Errorf("unexpected /proc/<pid2>/fd count: %d", sawCount)
			}
		})
		return resErr
	})
	if !race.Enabled && (!sawHiddenBeforeAdopt.Load() || !sawVisibleAfterAdopt.Load()) {
		t.Fatalf("DPOR missed os.NewFile auxFD adoption vs foreign ReadDir: hidden=%v visible=%v",
			sawHiddenBeforeAdopt.Load(), sawVisibleAfterAdopt.Load())
	}

	// dstProcFDFull() records ProcFDTableID read so Dup(lastSlot) vs OpenFile("", O_RDONLY) explores both ENOENT and EMFILE.
	if !race.Enabled {
		const maxVirtFD = testVirtualFDBase + testVirtualFDCount
		var sawEmptyENOENT, sawEmptyEMFILE atomic.Bool
		simulation.ExploreTest(t, 420, simulation.ExploreOptions{Mode: simulation.DPOR}, func() error {
			var resErr error
			simulation.Host("h", func() {
				_ = os.WriteFile("/tmp/seed", []byte("s"), 0o644)
				f0, err := os.Open("/tmp/seed")
				if err != nil {
					resErr = err
					return
				}
				fd0 := int(f0.Fd())
				prev := os.DSTSetCurrentProcLowestFreeFD(maxVirtFD - 1)
				defer os.DSTSetCurrentProcLowestFreeFD(prev)

				dDup, dEmpty := make(chan struct{}), make(chan struct{})
				var dupFD int
				var dupErr, emptyErr error
				go func() {
					defer close(dDup)
					dupFD, dupErr = rawDupCall(fd0)
				}()
				go func() {
					defer close(dEmpty)
					_, emptyErr = os.OpenFile("", os.O_RDONLY, 0)
				}()
				<-dDup
				<-dEmpty
				if dupErr == nil {
					_ = syscall.Close(dupFD)
				}
				_ = f0.Close()
				switch {
				case errors.Is(emptyErr, syscall.ENOENT):
					sawEmptyENOENT.Store(true)
				case errors.Is(emptyErr, syscall.EMFILE):
					sawEmptyEMFILE.Store(true)
				default:
					resErr = fmt.Errorf("unexpected OpenFile(\"\") err: %v", emptyErr)
				}
			})
			return resErr
		})
		if !sawEmptyENOENT.Load() || !sawEmptyEMFILE.Load() {
			t.Fatalf("DPOR Dup(lastSlot) vs OpenFile(\"\") missed outcome: enoent=%v emfile=%v",
				sawEmptyENOENT.Load(), sawEmptyEMFILE.Load())
		}
	}
}

func TestDSTVirtualFDDPORTaskReadlinkAndAuxFDExit(t *testing.T) {
	if race.Enabled {
		return
	}

	// KernelMutex maps_rand() isolation: cross-host open/close + non-empty registry sweeps
	// and concurrent read-only opens never perturb peer g.dstrand (outcomes(DPOR) == outcomes(Exhaustive)).
	collectCrossHostRNG := func(mode simulation.ExploreMode) map[[2]uint64]bool {
		seen := make(map[[2]uint64]bool)
		simulation.ExploreTest(t, 417, simulation.ExploreOptions{Mode: mode}, func() error {
			var out [2]uint64
			var resErr error
			d1, d2 := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(d1)
				simulation.Host("h1", func() {
					simulation.Process("p1_empty", func() {})
					f1, e := os.Open("/tmp")
					if e != nil {
						resErr = e
						return
					}
					_ = f1.Close()
					out[0] = rand.Uint64()
				})
			}()
			go func() {
				defer close(d2)
				simulation.Host("h2", func() {
					f2, e := os.Create("/tmp/x")
					if e != nil {
						resErr = e
						return
					}
					_ = f2.Close()
					out[1] = rand.Uint64()
				})
			}()
			<-d1
			<-d2
			seen[out] = true
			return resErr
		})
		return seen
	}
	dporXH := collectCrossHostRNG(simulation.DPOR)
	exhXH := collectCrossHostRNG(simulation.Exhaustive)
	if !maps.Equal(dporXH, exhXH) || len(exhXH) != 1 {
		t.Fatalf("cross-host KernelMutex map RNG perturbation: DPOR=%v Exhaustive=%v", dporXH, exhXH)
	}

	var sawCrashLive, sawCrashDead atomic.Bool
	simulation.ExploreTest(t, 419, simulation.ExploreOptions{Mode: simulation.DPOR}, func() error {
		var resErr error
		simulation.Host("h", func() {
			ready := make(chan int, 1)
			hold := make(chan struct{})
			go simulation.Process("p2_crash_s0", func() {
				ready <- os.Getpid()
				<-hold
			})
			pid2 := <-ready
			dCrash, dRead := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(dCrash)
				simulation.CrashProcess("h", "p2_crash_s0")
			}()
			go func() {
				defer close(dRead)
				ents, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid2))
				switch {
				case err == nil && len(ents) == 0:
					sawCrashLive.Store(true)
				case errors.Is(err, syscall.ENOENT):
					sawCrashDead.Store(true)
				default:
					resErr = fmt.Errorf("unexpected CrashProcess ReadDir: %v (%v)", ents, err)
				}
			}()
			<-dCrash
			<-dRead
		})
		return resErr
	})
	if !sawCrashLive.Load() || !sawCrashDead.Load() {
		t.Fatalf("DPOR 0-FD CrashProcess vs /proc/<pid>/fd incomplete: live=%v dead=%v",
			sawCrashLive.Load(), sawCrashDead.Load())
	}

	// DPOR == Exhaustive on Readlink("/proc/self/fd/<p2TaskOP>") vs Process exit (" (deleted)" transition).
	collectDeadTaskReadlink := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 421, simulation.ExploreOptions{Mode: mode}, func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				hold := make(chan struct{})
				p2Done := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_rl", func() {
						pidCh <- os.Getpid()
						<-hold
					})
				}()
				pid2 := <-pidCh
				taskOP, err := os.OpenFile(fmt.Sprintf("/proc/%d", pid2), testOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					close(hold)
					<-p2Done
					resErr = err
					return
				}
				fdPath := fmt.Sprintf("/proc/self/fd/%d", taskOP.Fd())
				dRead := make(chan struct{})
				var rl string
				var rlErr error
				close(hold)
				go func() {
					defer close(dRead)
					rl, rlErr = os.Readlink(fdPath)
				}()
				<-p2Done
				<-dRead
				_ = taskOP.Close()
				if rlErr != nil {
					resErr = rlErr
					return
				}
				seen[rl] = true
			})
			return resErr
		})
		return seen
	}
	dporRL := collectDeadTaskReadlink(simulation.DPOR)
	exhRL := collectDeadTaskReadlink(simulation.Exhaustive)
	if !maps.Equal(dporRL, exhRL) || !dporRL["/proc/2"] || !dporRL["/proc/2 (deleted)"] {
		t.Fatalf("Readlink(/proc/self/fd/<p2TaskOP>) vs Process exit incomplete: DPOR=%v Exhaustive=%v", dporRL, exhRL)
	}

	// DPOR == Exhaustive when P2 opens /proc/self (O_PATH), P1 clones the shared
	// description via rawDupCall and observes it via Readlink, P2 closes its own handle (0 FDs!),
	// unblocks dRead via close(startRead), and exits immediately with zero user yields.
	collectAdoptedSelfExit := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 422, simulation.ExploreOptions{Mode: mode}, func() error {
			var resErr error
			simulation.Host("h", func() {
				fileCh := make(chan *os.File, 1)
				ack := make(chan struct{})
				closedCh := make(chan struct{})
				goExit := make(chan struct{})
				startRead := make(chan struct{})
				p2Done := make(chan struct{})
				dRead := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_self_s0", func() {
						selfOP, e := os.OpenFile("/proc/self", testOPath|syscall.O_DIRECTORY, 0)
						if e != nil {
							panic(e)
						}
						fileCh <- selfOP
						<-ack
						_ = selfOP.Close()
						close(closedCh)
						<-goExit
						close(startRead)
					})
				}()
				selfOP := <-fileCh
				p1DupFD, err := rawDupCall(int(selfOP.Fd()))
				close(ack)
				if err != nil {
					close(goExit)
					<-p2Done
					resErr = err
					return
				}
				<-closedCh
				fdPath := fmt.Sprintf("/proc/self/fd/%d", p1DupFD)
				go func() {
					defer close(dRead)
					<-startRead
					rl, rlErr := os.Readlink(fdPath)
					if rlErr != nil {
						resErr = rlErr
						return
					}
					seen[rl] = true
				}()
				close(goExit)
				<-p2Done
				<-dRead
				_ = syscall.Close(p1DupFD)
			})
			return resErr
		})
		return seen
	}
	dporSelf := collectAdoptedSelfExit(simulation.DPOR)
	exhSelf := collectAdoptedSelfExit(simulation.Exhaustive)
	if !maps.Equal(dporSelf, exhSelf) || !dporSelf["/proc/2"] || !dporSelf["/proc/2 (deleted)"] {
		t.Fatalf("adopted /proc/self 0-FD exit vs Readlink incomplete: DPOR=%v Exhaustive=%v", dporSelf, exhSelf)
	}

	// Pre-exit yield + DPOR conflict on a multi-goroutine Process holding only a borrowed auxFD (openRefs == 2):
	// (a) Exhaustive reaches both {0, 64} when main wakes a child goroutine via close(ch) and returns with 0 user yields;
	// (b) DPOR == Exhaustive reaches both {0, 64} when the child wakes main right before Fallocate(auxFD).
	exhAuxWake := make(map[int64]bool)
	simulation.ExploreTest(t, 423, simulation.ExploreOptions{Mode: simulation.Exhaustive}, func() error {
		var resErr error
		simulation.Host("h", func() {
			p1File, err := os.OpenFile("/tmp/aux_child_wake", os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
			if err != nil {
				resErr = err
				return
			}
			p2Done := make(chan struct{})
			go func() {
				defer close(p2Done)
				simulation.Process("p2_aux_child_wake", func() {
					auxFD := int(p1File.Fd())
					ch := make(chan struct{})
					ready := make(chan struct{})
					go func() {
						close(ready)
						<-ch
						_ = syscall.Fallocate(auxFD, 0, 0, 64)
					}()
					<-ready
					close(ch)
				})
			}()
			<-p2Done
			fi, err := p1File.Stat()
			_ = p1File.Close()
			if err != nil {
				resErr = err
				return
			}
			exhAuxWake[fi.Size()] = true
		})
		return resErr
	})
	if !exhAuxWake[0] || !exhAuxWake[64] {
		t.Fatalf("borrowed auxFD child-wake pre-exit yield missed outcome: Exhaustive=%v", exhAuxWake)
	}

	collectAuxFDChildExit := func(mode simulation.ExploreMode) map[int64]bool {
		seen := make(map[int64]bool)
		simulation.ExploreTest(t, 424, simulation.ExploreOptions{Mode: mode}, func() error {
			var resErr error
			simulation.Host("h", func() {
				p1File, err := os.OpenFile("/tmp/aux_child", os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
				if err != nil {
					resErr = err
					return
				}
				p2Done := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_aux_child", func() {
						auxFD := int(p1File.Fd())
						chExit := make(chan struct{})
						go func() {
							close(chExit)
							_ = syscall.Fallocate(auxFD, 0, 0, 64)
						}()
						<-chExit
					})
				}()
				<-p2Done
				fi, err := p1File.Stat()
				_ = p1File.Close()
				if err != nil {
					resErr = err
					return
				}
				seen[fi.Size()] = true
			})
			return resErr
		})
		return seen
	}
	dporAux := collectAuxFDChildExit(simulation.DPOR)
	exhAux := collectAuxFDChildExit(simulation.Exhaustive)
	if !maps.Equal(dporAux, exhAux) || !dporAux[0] || !dporAux[64] {
		t.Fatalf("borrowed auxFD child-goroutine exit DPOR mismatch: DPOR=%v Exhaustive=%v", dporAux, exhAux)
	}
}

func TestDSTVirtualFDDPORProcessExitAndKillOrdering(t *testing.T) {
	optsFor := func(mode simulation.ExploreMode) simulation.ExploreOptions {
		opts := simulation.ExploreOptions{Mode: mode}
		if race.Enabled {
			opts.MaxSchedules = 256
		}
		return opts
	}
	checkModes := func(name string, collect func(simulation.ExploreMode) map[string]bool, want ...string) {
		dpor := collect(simulation.DPOR)
		for _, w := range want {
			if !dpor[w] {
				t.Fatalf("%s DPOR missing %q: got %v", name, w, dpor)
			}
		}
		if !race.Enabled {
			exh := collect(simulation.Exhaustive)
			if !maps.Equal(dpor, exh) || len(dpor) != len(want) {
				t.Fatalf("%s DPOR vs Exhaustive mismatch: DPOR=%v Exhaustive=%v", name, dpor, exh)
			}
		}
	}

	// 1. 0-FD Process exit (channel PID publication with zero Gosched) vs /proc/<pid2>/fd ReadDir.
	collectZeroFDExit := func(mode simulation.ExploreMode) map[bool]bool {
		seen := make(map[bool]bool)
		simulation.ExploreTest(t, 418, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				ready := make(chan int, 1)
				p2Done := make(chan struct{})
				dRead := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_s0", func() {
						ready <- os.Getpid()
					})
				}()
				go func() {
					defer close(dRead)
					pid2 := <-ready
					ents, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid2))
					switch {
					case err == nil && len(ents) == 0:
						seen[true] = true
					case errors.Is(err, syscall.ENOENT):
						seen[false] = true
					default:
						resErr = fmt.Errorf("unexpected ReadDir: %v (%v)", ents, err)
					}
				}()
				<-p2Done
				<-dRead
			})
			return resErr
		})
		return seen
	}
	dporS0 := collectZeroFDExit(simulation.DPOR)
	if !dporS0[true] || !dporS0[false] {
		t.Fatalf("0-FD Process exit vs /proc/<pid>/fd incomplete: DPOR=%v", dporS0)
	}
	if !race.Enabled {
		exhS0 := collectZeroFDExit(simulation.Exhaustive)
		if !maps.Equal(dporS0, exhS0) {
			t.Fatalf("0-FD Process exit vs /proc/<pid>/fd mismatch: DPOR=%v Exhaustive=%v", dporS0, exhS0)
		}
	}

	// 2. 0-FD Process exit (channel PID publication, zero warmup Kill, zero hold) vs syscall.Kill(pid, 0).
	collectKillZeroFDExit := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 426, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				p2Done := make(chan struct{})
				dKill := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_empty_kill", func() {
						pidCh <- os.Getpid()
					})
				}()
				go func() {
					defer close(dKill)
					p2PID := <-pidCh
					err := syscall.Kill(p2PID, 0)
					if err == nil {
						seen["alive"] = true
					} else if errors.Is(err, syscall.ESRCH) {
						seen["esrch"] = true
					} else {
						resErr = err
					}
				}()
				<-p2Done
				<-dKill
			})
			return resErr
		})
		return seen
	}
	checkModes("Kill(pid, 0) vs 0-FD Process exit", collectKillZeroFDExit, "alive", "esrch")

	// 3. 0-FD atomic pidfile publication (WriteFile + Rename, holding 0 FDs at exit) vs read + Kill(pid, 0).
	collectKillZeroFDPidfileExit := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 427, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				p2Done := make(chan struct{})
				dProbe := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_pidfile", func() {
						pid := os.Getpid()
						if err := os.WriteFile("/tmp/p.tmp", []byte(strconv.Itoa(pid)), 0o600); err != nil {
							panic(err)
						}
						if err := os.Rename("/tmp/p.tmp", "/tmp/p.pid"); err != nil {
							panic(err)
						}
					})
				}()
				go func() {
					defer close(dProbe)
					data, err := os.ReadFile("/tmp/p.pid")
					if errors.Is(err, os.ErrNotExist) {
						seen["before_pidfile"] = true
						return
					}
					if err != nil {
						resErr = err
						return
					}
					pid, perr := strconv.Atoi(string(data))
					if perr != nil {
						resErr = perr
						return
					}
					kerr := syscall.Kill(pid, 0)
					if kerr == nil {
						seen["alive"] = true
					} else if errors.Is(kerr, syscall.ESRCH) {
						seen["esrch"] = true
					} else {
						resErr = kerr
					}
				}()
				<-p2Done
				<-dProbe
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD atomic pidfile publication", collectKillZeroFDPidfileExit, "before_pidfile", "alive", "esrch")

	// 4. 0-FD child-goroutine publication (child sends Getpid() on pidCh and exits before Process returns).
	collectKillZeroFDChildPubExit := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 428, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				p2Done := make(chan struct{})
				dKill := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_child_pub", func() {
						done := make(chan struct{})
						go func() {
							pidCh <- os.Getpid()
							close(done)
						}()
						<-done
					})
				}()
				go func() {
					defer close(dKill)
					pid := <-pidCh
					err := syscall.Kill(pid, 0)
					if err == nil {
						seen["alive"] = true
					} else if errors.Is(err, syscall.ESRCH) {
						seen["esrch"] = true
					} else {
						resErr = err
					}
				}()
				<-p2Done
				<-dKill
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD child-goroutine publication", collectKillZeroFDChildPubExit, "alive", "esrch")

	// 5. 0-FD buffered channel publication after a read-only VFS yield vs non-blocking select + Kill(pid, 0).
	collectKillZeroFDBufSelectExit := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 429, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				p2Done := make(chan struct{})
				dKill := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_buf_select", func() {
						pid := os.Getpid()
						if _, err := os.Stat("/tmp"); err != nil {
							panic(err)
						}
						pidCh <- pid
					})
				}()
				go func() {
					defer close(dKill)
					select {
					case pid := <-pidCh:
						err := syscall.Kill(pid, 0)
						if err == nil {
							seen["alive"] = true
						} else if errors.Is(err, syscall.ESRCH) {
							seen["esrch"] = true
						} else {
							resErr = err
						}
					default:
						seen["before_send"] = true
					}
				}()
				<-p2Done
				<-dKill
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD buffered-channel select", collectKillZeroFDBufSelectExit, "before_send", "alive", "esrch")
}

//go:noinline
func registerTestPIDCleanup(pidCh chan int, done chan struct{}) {
	box := new([64]byte)
	runtime.AddCleanup(box, func(ch chan int) {
		ch <- os.Getpid()
		close(done)
	}, pidCh)
}

func TestDSTVirtualFDDPORProcSelfSelectNestedAndCleanupExit(t *testing.T) {
	optsFor := func(mode simulation.ExploreMode) simulation.ExploreOptions {
		opts := simulation.ExploreOptions{Mode: mode}
		if race.Enabled {
			opts.MaxSchedules = 256
		}
		return opts
	}
	checkModes := func(name string, collect func(simulation.ExploreMode) map[string]bool, want ...string) {
		dpor := collect(simulation.DPOR)
		for _, w := range want {
			if !dpor[w] {
				t.Fatalf("%s DPOR missing %q: got %v", name, w, dpor)
			}
		}
		if !race.Enabled {
			exh := collect(simulation.Exhaustive)
			if !maps.Equal(dpor, exh) || len(dpor) != len(want) {
				t.Fatalf("%s DPOR vs Exhaustive mismatch: DPOR=%v Exhaustive=%v", name, dpor, exh)
			}
		}
	}

	// 6. 0-FD /proc/self PID discovery (under dstFS.mu kernel depth) + multi-case selectgo bufsend,
	// synchronous nested Process("inner"), and runtime.AddCleanup on bubble.gcDrain.
	collectProcSelfSelectSend := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 430, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				neverCh := make(chan struct{})
				p2Done := make(chan struct{})
				dKill := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_proc_self_sel", func() {
						target, err := os.Readlink("/proc/self")
						if err != nil {
							panic(err)
						}
						pid, err := strconv.Atoi(target)
						if err != nil {
							panic(err)
						}
						if _, err := os.Stat("/tmp"); err != nil {
							panic(err)
						}
						select {
						case pidCh <- pid:
						case <-neverCh:
						}
					})
				}()
				go func() {
					defer close(dKill)
					select {
					case pid := <-pidCh:
						if err := syscall.Kill(pid, 0); err == nil {
							seen["alive"] = true
						} else if errors.Is(err, syscall.ESRCH) {
							seen["esrch"] = true
						} else {
							resErr = err
						}
					default:
						seen["before_send"] = true
					}
				}()
				<-p2Done
				<-dKill
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD /proc/self + multi-case select bufsend", collectProcSelfSelectSend, "before_send", "alive", "esrch")

	collectNestedSyncProcess := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 431, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				p2Done := make(chan struct{})
				dKill := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_outer_sync", func() {
						pidCh <- os.Getpid()
						simulation.Process("p2_inner_empty", func() {})
					})
				}()
				go func() {
					defer close(dKill)
					pid := <-pidCh
					if err := syscall.Kill(pid, 0); err == nil {
						seen["alive"] = true
					} else if errors.Is(err, syscall.ESRCH) {
						seen["esrch"] = true
					} else {
						resErr = err
					}
				}()
				<-p2Done
				<-dKill
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD synchronous nested Process", collectNestedSyncProcess, "alive", "esrch")

	collectCleanupDrainPub := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 432, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				p2Done := make(chan struct{})
				dKill := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_cleanup_pub", func() {
						done := make(chan struct{})
						registerTestPIDCleanup(pidCh, done)
						runtime.GC()
						<-done
					})
				}()
				go func() {
					defer close(dKill)
					pid := <-pidCh
					if err := syscall.Kill(pid, 0); err == nil {
						seen["alive"] = true
					} else if errors.Is(err, syscall.ESRCH) {
						seen["esrch"] = true
					} else {
						resErr = err
					}
				}()
				<-p2Done
				<-dKill
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD AddCleanup gcDrain publication", collectCleanupDrainPub, "alive", "esrch")

	collectDirectSelfSlotObserve := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 434, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				p2Done := make(chan struct{})
				dKill := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_direct_self", func() {
						if _, err := os.Stat("/proc/2"); err != nil {
							panic(err)
						}
						pidCh <- 2
					})
				}()
				go func() {
					defer close(dKill)
					pid := <-pidCh
					if err := syscall.Kill(pid, 0); err == nil {
						seen["alive"] = true
					} else if errors.Is(err, syscall.ESRCH) {
						seen["esrch"] = true
					} else {
						resErr = err
					}
				}()
				<-p2Done
				<-dKill
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD direct /proc/<own_pid> self-observation", collectDirectSelfSlotObserve, "alive", "esrch")
}

func TestDSTVirtualFDDPORPidfileCloseAndSemDrainExit(t *testing.T) {
	optsFor := func(mode simulation.ExploreMode) simulation.ExploreOptions {
		opts := simulation.ExploreOptions{Mode: mode}
		if race.Enabled {
			opts.MaxSchedules = 256
		}
		return opts
	}
	checkModes := func(name string, collect func(simulation.ExploreMode) map[string]bool, want ...string) {
		dpor := collect(simulation.DPOR)
		for _, w := range want {
			if !dpor[w] {
				t.Fatalf("%s DPOR missing %q: got %v", name, w, dpor)
			}
		}
		if !race.Enabled {
			exh := collect(simulation.Exhaustive)
			if !maps.Equal(dpor, exh) || len(dpor) != len(want) {
				t.Fatalf("%s DPOR vs Exhaustive mismatch: DPOR=%v Exhaustive=%v", name, dpor, exh)
			}
		}
	}

	collectPidfileStatClose := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 435, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				ready := make(chan struct{})
				p2Done := make(chan struct{})
				dProbe := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_pidfile_stat_close", func() {
						if err := os.WriteFile("/tmp/p2c.pid", []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
							panic(err)
						}
						if _, err := os.Stat("/tmp/p2c.pid"); err != nil {
							panic(err)
						}
						close(ready)
					})
				}()
				go func() {
					defer close(dProbe)
					select {
					case <-ready:
						raw, err := os.ReadFile("/tmp/p2c.pid")
						if err != nil {
							resErr = err
							return
						}
						pid, err := strconv.Atoi(string(raw))
						if err != nil {
							resErr = err
							return
						}
						if kerr := syscall.Kill(pid, 0); kerr == nil {
							seen["alive"] = true
						} else if errors.Is(kerr, syscall.ESRCH) {
							seen["esrch"] = true
						} else {
							resErr = kerr
						}
					default:
						seen["before_close"] = true
					}
				}()
				<-p2Done
				<-dProbe
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD VFS pidfile + Stat + close(ready)", collectPidfileStatClose, "before_close", "alive", "esrch")

	collectStatBufDrain := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 436, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidCh := make(chan int, 1)
				sem := make(chan struct{}, 1)
				sem <- struct{}{}
				p2Done := make(chan struct{})
				dProbe := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_stat_buf_drain", func() {
						pidCh <- os.Getpid()
						if _, err := os.Stat("/tmp"); err != nil {
							panic(err)
						}
						<-sem
					})
				}()
				go func() {
					defer close(dProbe)
					select {
					case sem <- struct{}{}:
						pid := <-pidCh
						if kerr := syscall.Kill(pid, 0); kerr == nil {
							seen["alive"] = true
						} else if errors.Is(kerr, syscall.ESRCH) {
							seen["esrch"] = true
						} else {
							resErr = kerr
						}
					default:
						seen["before_drain"] = true
					}
				}()
				<-p2Done
				<-dProbe
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD Getpid + Stat + buffered <-sem drain", collectStatBufDrain, "before_drain", "alive", "esrch")

	collectSharedHandleWriteAtClose := func(mode simulation.ExploreMode) map[string]bool {
		seen := make(map[string]bool)
		simulation.ExploreTest(t, 437, optsFor(mode), func() error {
			var resErr error
			simulation.Host("h", func() {
				pidFile, err := os.OpenFile("/tmp/shared_wat.pid", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
				if err != nil {
					resErr = err
					return
				}
				defer pidFile.Close()
				ready := make(chan struct{})
				p2Done := make(chan struct{})
				dProbe := make(chan struct{})
				go func() {
					defer close(p2Done)
					simulation.Process("p2_wat_close", func() {
						if _, err := pidFile.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0); err != nil {
							panic(err)
						}
						if _, err := os.Stat("/tmp/shared_wat.pid"); err != nil {
							panic(err)
						}
						close(ready)
					})
				}()
				go func() {
					defer close(dProbe)
					select {
					case <-ready:
						raw, err := os.ReadFile("/tmp/shared_wat.pid")
						if err != nil {
							resErr = err
							return
						}
						pid, err := strconv.Atoi(string(raw))
						if err != nil {
							resErr = err
							return
						}
						if kerr := syscall.Kill(pid, 0); kerr == nil {
							seen["alive"] = true
						} else if errors.Is(kerr, syscall.ESRCH) {
							seen["esrch"] = true
						} else {
							resErr = kerr
						}
					default:
						seen["before_close"] = true
					}
				}()
				<-p2Done
				<-dProbe
			})
			return resErr
		})
		return seen
	}
	checkModes("0-FD parent-handle WriteAt + Stat + close(ready)", collectSharedHandleWriteAtClose, "before_close", "alive", "esrch")

	if strconv.IntSize == 64 {
		collectMmapMunmapClose := func(mode simulation.ExploreMode) map[string]bool {
			seen := make(map[string]bool)
			simulation.ExploreTest(t, 438, optsFor(mode), func() error {
				var resErr error
				simulation.Host("h", func() {
					ready := make(chan struct{})
					p2Done := make(chan struct{})
					dProbe := make(chan struct{})
					go func() {
						defer close(p2Done)
						simulation.Process("p2_mmap_munmap_close", func() {
							mf, err := os.OpenFile("/tmp/p2m.pid", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
							if err != nil {
								panic(err)
							}
							if err := mf.Truncate(16); err != nil {
								panic(err)
							}
							b, err := syscall.Mmap(int(mf.Fd()), 0, 16, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
							if err != nil {
								panic(err)
							}
							_ = mf.Close()
							s := strconv.Itoa(os.Getpid())
							b[0] = byte(len(s))
							copy(b[1:], s)
							if err := syscall.Munmap(b); err != nil {
								panic(err)
							}
							if _, err := os.Stat("/tmp/p2m.pid"); err != nil {
								panic(err)
							}
							close(ready)
						})
					}()
					go func() {
						defer close(dProbe)
						select {
						case <-ready:
							raw, err := os.ReadFile("/tmp/p2m.pid")
							if err != nil {
								resErr = err
								return
							}
							n := int(raw[0])
							pid, err := strconv.Atoi(string(raw[1 : 1+n]))
							if err != nil {
								resErr = err
								return
							}
							if kerr := syscall.Kill(pid, 0); kerr == nil {
								seen["alive"] = true
							} else if errors.Is(kerr, syscall.ESRCH) {
								seen["esrch"] = true
							} else {
								resErr = kerr
							}
						default:
							seen["before_close"] = true
						}
					}()
					<-p2Done
					<-dProbe
				})
				return resErr
			})
			return seen
		}
		checkModes("0-FD MAP_SHARED + Munmap + Stat + close(ready)", collectMmapMunmapClose, "before_close", "alive", "esrch")
	}

	if race.Enabled {
		// Under -tags dst -race, shared-memory publication via close(readyCh) is instrumented
		// through dstYieldAccess(..., write=true) and explores alive vs esrch cleanly.
		collectRaceClosePub := func(mode simulation.ExploreMode) map[string]bool {
			seen := make(map[string]bool)
			simulation.ExploreTest(t, 433, optsFor(mode), func() error {
				var resErr error
				simulation.Host("h", func() {
					var sharedPID int
					ready := make(chan struct{})
					p2Done := make(chan struct{})
					dKill := make(chan struct{})
					go func() {
						defer close(p2Done)
						simulation.Process("p2_race_close_pub", func() {
							sharedPID = os.Getpid()
							if _, err := os.Stat("/tmp"); err != nil {
								panic(err)
							}
							close(ready)
						})
					}()
					go func() {
						defer close(dKill)
						select {
						case <-ready:
							if err := syscall.Kill(sharedPID, 0); err == nil {
								seen["alive"] = true
							} else if errors.Is(err, syscall.ESRCH) {
								seen["esrch"] = true
							} else {
								resErr = err
							}
						default:
							seen["before_close"] = true
						}
					}()
					<-p2Done
					<-dKill
				})
				return resErr
			})
			return seen
		}
		checkModes("0-FD -race close(ready) shared-memory publication", collectRaceClosePub, "before_close", "alive", "esrch")
	}
}

func TestDSTVirtualFDCrossHostIsolationAndObservedSlotOverflow(t *testing.T) {
	// 1. Cross-host heap/process-alloc & RNG isolation on Process exit and CrashProcess.
	type h1Metrics struct {
		ephMallocs    uint64
		ephTotalAlloc uint64
		crMallocs     uint64
		crTotalAlloc  uint64
		rands         [3]uint64
	}
	runIsolationBubble := func(withH2 bool) h1Metrics {
		var out h1Metrics
		simulation.Run(901, func() {
			startH1 := make(chan struct{})
			doneH1 := make(chan struct{})
			go func() {
				defer close(doneH1)
				<-startH1
				simulation.Host("h1", func() {
					simulation.Process("worker", func() {
						if _, err := os.Stat("/tmp"); err != nil {
							panic(err)
						}
						var ms0, ms1, ms2, ms3 runtime.MemStats
						out.rands[0] = rand.Uint64()
						runtime.ReadMemStats(&ms0)
						simulation.Process("ephemeral", func() {})
						runtime.ReadMemStats(&ms1)
						out.rands[1] = rand.Uint64()
						out.ephMallocs = ms1.Mallocs - ms0.Mallocs
						out.ephTotalAlloc = ms1.TotalAlloc - ms0.TotalAlloc

						vReady := make(chan struct{})
						go simulation.Process("victim", func() {
							vf, err := os.OpenFile("/tmp/h1_v", os.O_CREATE|os.O_RDWR, 0o644)
							if err != nil {
								panic(err)
							}
							_ = vf
							close(vReady)
							select {}
						})
						<-vReady

						runtime.ReadMemStats(&ms2)
						simulation.CrashProcess("h1", "victim")
						runtime.ReadMemStats(&ms3)
						out.rands[2] = rand.Uint64()
						out.crMallocs = ms3.Mallocs - ms2.Mallocs
						out.crTotalAlloc = ms3.TotalAlloc - ms2.TotalAlloc
					})
				})
			}()

			var h2Release chan struct{}
			var h2HolderDone, h2WaiterDone chan struct{}
			if withH2 {
				h2Release = make(chan struct{})
				h2Ready := make(chan struct{})
				h2HolderDone = make(chan struct{})
				h2WaiterDone = make(chan struct{})
				go func() {
					defer close(h2HolderDone)
					simulation.Host("h2", func() {
						simulation.Process("h2_holder", func() {
							files := make([]*os.File, 32)
							for i := range files {
								f, err := os.OpenFile("/tmp/h2_"+strconv.Itoa(i), os.O_CREATE|os.O_RDWR, 0o644)
								if err != nil {
									panic(err)
								}
								files[i] = f
							}
							if err := syscall.Flock(int(files[0].Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
								panic(err)
							}
							close(h2Ready)
							<-h2Release
							_ = syscall.Flock(int(files[0].Fd()), syscall.LOCK_UN)
							for _, f := range files {
								_ = f.Close()
							}
						})
					})
				}()
				<-h2Ready

				waiterEntered := make(chan struct{})
				go func() {
					defer close(h2WaiterDone)
					simulation.Host("h2", func() {
						simulation.Process("h2_waiter", func() {
							wf, err := os.OpenFile("/tmp/h2_0", os.O_RDWR, 0)
							if err != nil {
								panic(err)
							}
							close(waiterEntered)
							if err := syscall.Flock(int(wf.Fd()), syscall.LOCK_EX); err != nil {
								panic(err)
							}
							_ = syscall.Flock(int(wf.Fd()), syscall.LOCK_UN)
							_ = wf.Close()
						})
					})
				}()
				<-waiterEntered
				synctest.Wait()
			}

			close(startH1)
			<-doneH1

			if withH2 {
				close(h2Release)
				<-h2HolderDone
				<-h2WaiterDone
			}
		})
		return out
	}

	gotAlone := runIsolationBubble(false)
	gotWithH2 := runIsolationBubble(true)
	if gotAlone != gotWithH2 {
		t.Fatalf("cross-host open/pinned files perturbed h1 Process exit / CrashProcess:\n  alone:   %+v\n  with h2: %+v",
			gotAlone, gotWithH2)
	}

	// 2. > 64 observed process slots across consecutive runs (off-heap sysAlloc crossover & cross-run reset).
	for runIdx, numProcs := range []int{72, 72, 264} {
		simulation.Run(uint64(902+runIdx), func() {
			simulation.Host("h", func() {
				pidCh := make(chan int, numProcs)
				release := make(chan struct{})
				done := make([]chan struct{}, numProcs)
				for i := 0; i < numProcs; i++ {
					ch := make(chan struct{})
					done[i] = ch
					pName := "obs_" + strconv.Itoa(i)
					go func(c chan struct{}, name string) {
						defer close(c)
						simulation.Process(name, func() {
							pidCh <- os.Getpid()
							<-release
						})
					}(ch, pName)
				}

				pids := make([]int, numProcs)
				for i := 0; i < numProcs; i++ {
					pids[i] = <-pidCh
				}
				for _, pid := range pids {
					if err := syscall.Kill(pid, 0); err != nil {
						t.Fatalf("run %d Kill(%d, 0) while live = %v, want nil", runIdx, pid, err)
					}
					if _, err := os.Stat(fmt.Sprintf("/proc/%d/stat", pid)); err != nil {
						t.Fatalf("run %d Stat(/proc/%d/stat) while live = %v, want nil", runIdx, pid, err)
					}
				}

				close(release)
				for _, ch := range done {
					<-ch
				}
				for _, pid := range pids {
					if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
						t.Fatalf("run %d Kill(%d, 0) after exit = %v, want ESRCH", runIdx, pid, err)
					}
				}
			})
		})
	}
}
