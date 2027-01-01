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
	"sync/atomic"
	"syscall"
	"testing"
	"testing/simulation"
	"unsafe"
)

func TestDSTRawIODPORSharedOffsetWritevVsReadv(t *testing.T) {
	// Concurrent writev and readv over a single shared open file description:
	// either readv runs first at offset 0 and observes "INIT" before writev
	// overwrites bytes 4..8 into "INITNEW!", or writev runs first at offset 0
	// into "NEW!TAIL" before readv reads "TAIL". Atomicity prevents torn mixes.
	var sawReadFirst, sawWriteFirst atomic.Bool
	simulation.ExploreTest(t, 601, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		const p = "/tmp/dpor_rwv"
		if err := os.MkdirAll("/tmp", 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte("INITTAIL"), 0o600); err != nil {
			return err
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		fd := int(f.Fd())

		wCh := make(chan error, 1)
		rCh := make(chan string, 1)
		rErrCh := make(chan error, 1)

		go func() {
			s0, s1 := []byte("NE"), []byte("W!")
			iovs := [2]syscall.Iovec{rawMakeIovec(s0), rawMakeIovec(s1)}
			nw, werr := rawWritevCall(fd, uintptr(unsafe.Pointer(&iovs[0])), 2)
			runtime.KeepAlive(s0)
			runtime.KeepAlive(s1)
			if werr == nil && nw != 4 {
				werr = fmt.Errorf("short writev %d", nw)
			}
			wCh <- werr
		}()
		go func() {
			var b0, b1 [2]byte
			iovs := [2]syscall.Iovec{rawMakeIovec(b0[:]), rawMakeIovec(b1[:])}
			nr, rerr := rawReadvCall(fd, uintptr(unsafe.Pointer(&iovs[0])), 2)
			runtime.KeepAlive(&b0)
			runtime.KeepAlive(&b1)
			if rerr != nil {
				rErrCh <- rerr
				return
			}
			if nr != 4 {
				rErrCh <- fmt.Errorf("short readv %d", nr)
				return
			}
			rErrCh <- nil
			rCh <- string(b0[:]) + string(b1[:])
		}()

		if err := <-wCh; err != nil {
			return err
		}
		if err := <-rErrCh; err != nil {
			return err
		}
		gotRead := <-rCh
		finalBytes, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		switch {
		case gotRead == "INIT" && string(finalBytes) == "INITNEW!":
			sawReadFirst.Store(true)
		case gotRead == "TAIL" && string(finalBytes) == "NEW!TAIL":
			sawWriteFirst.Store(true)
		default:
			return fmt.Errorf("non-serializable writev/readv interleaving: read=%q final=%q", gotRead, string(finalBytes))
		}
		return nil
	})
	if !sawReadFirst.Load() || !sawWriteFirst.Load() {
		t.Fatalf("DPOR missed writev vs readv interleaving: readFirst=%v writeFirst=%v", sawReadFirst.Load(), sawWriteFirst.Load())
	}
}

func TestDSTRawIODPORAppendPwritev2VsPreadv(t *testing.T) {
	// Concurrent pwritev2(..., off=0, RWF_APPEND) and preadv(..., off=0) over separate
	// descriptors: preadv observes either 0 bytes (before append) or all 4 appended
	// bytes ("ABCD"), never a torn multi-iov partial slice.
	var sawEmpty, sawAppended atomic.Bool
	simulation.ExploreTest(t, 602, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		const p = "/tmp/dpor_append"
		if err := os.MkdirAll("/tmp", 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			return err
		}
		wf, err := os.OpenFile(p, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		defer wf.Close()
		rf, err := os.OpenFile(p, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer rf.Close()

		wDone := make(chan error, 1)
		rDone := make(chan string, 1)
		rErr := make(chan error, 1)
		go func() {
			a, b := []byte("AB"), []byte("CD")
			iovs := [2]syscall.Iovec{rawMakeIovec(a), rawMakeIovec(b)}
			nw, err := rawPwritev2Call(int(wf.Fd()), uintptr(unsafe.Pointer(&iovs[0])), 2, 0, rawRWFAppend)
			runtime.KeepAlive(a)
			runtime.KeepAlive(b)
			if err == nil && nw != 4 {
				err = fmt.Errorf("short pwritev2 %d", nw)
			}
			wDone <- err
		}()
		go func() {
			var x, y [2]byte
			iovs := [2]syscall.Iovec{rawMakeIovec(x[:]), rawMakeIovec(y[:])}
			nr, err := rawPreadvCall(int(rf.Fd()), uintptr(unsafe.Pointer(&iovs[0])), 2, 0)
			runtime.KeepAlive(&x)
			runtime.KeepAlive(&y)
			if err != nil {
				rErr <- err
				return
			}
			rErr <- nil
			full := append(x[:], y[:]...)
			rDone <- string(full[:nr])
		}()
		if err := <-wDone; err != nil {
			return err
		}
		if err := <-rErr; err != nil {
			return err
		}
		switch got := <-rDone; got {
		case "":
			sawEmpty.Store(true)
		case "ABCD":
			sawAppended.Store(true)
		default:
			return fmt.Errorf("torn RWF_APPEND preadv payload %q", got)
		}
		return nil
	})
	if !sawEmpty.Load() || !sawAppended.Load() {
		t.Fatalf("DPOR missed RWF_APPEND vs preadv interleaving: empty=%v appended=%v", sawEmpty.Load(), sawAppended.Load())
	}
}

func TestDSTRawIODPORGetdents64VsUnlinkatAndClose(t *testing.T) {
	// 1. Concurrent getdents64 vs unlinkat explores both pre-unlink (seeing "victim")
	// and post-unlink (not seeing "victim") with valid linux_dirent64 framing.
	var sawVictim, sawGone atomic.Bool
	simulation.ExploreTest(t, 603, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		const d = "/tmp/dpor_gd"
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(d+"/keep", []byte("k"), 0o600); err != nil {
			return err
		}
		if err := os.WriteFile(d+"/victim", []byte("v"), 0o600); err != nil {
			return err
		}
		df, err := os.OpenFile(d, os.O_RDONLY|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		defer df.Close()
		dfd := int(df.Fd())

		uDone := make(chan error, 1)
		gDone := make(chan []rawDirent64, 1)
		gErr := make(chan error, 1)
		go func() {
			uDone <- rawUnlinkatCall(dfd, mustCStr("victim"), 0)
		}()
		go func() {
			var buf [256]byte
			n, err := rawGetdents64Call(dfd, uintptr(unsafe.Pointer(&buf[0])), len(buf))
			runtime.KeepAlive(&buf)
			if err != nil {
				gErr <- err
				return
			}
			recs, ok := rawParseDirents64(buf[:n])
			if !ok {
				gErr <- syscall.EINVAL
				return
			}
			gErr <- nil
			gDone <- recs
		}()
		if err := <-uDone; err != nil {
			return err
		}
		if err := <-gErr; err != nil {
			return err
		}
		hasVictim := false
		for _, r := range <-gDone {
			if r.Name == "victim" {
				hasVictim = true
			}
		}
		if hasVictim {
			sawVictim.Store(true)
		} else {
			sawGone.Store(true)
		}
		return nil
	})
	if !sawVictim.Load() || !sawGone.Load() {
		t.Fatalf("DPOR missed getdents64 vs unlinkat interleaving: victim=%v gone=%v", sawVictim.Load(), sawGone.Load())
	}

	// 2. Concurrent syscall.Close(fd) vs rawPread64Call(fd) explores both open success and closed EBADF cleanly.
	var sawOpenOK, sawClosedEBADF atomic.Bool
	simulation.ExploreTest(t, 604, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.WriteFile("/tmp/dpor_close", []byte("xy"), 0o600); err != nil {
			return err
		}
		fd, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/dpor_close"), syscall.O_RDONLY, 0)
		if err != nil {
			return err
		}
		cDone := make(chan error, 1)
		rDone := make(chan error, 1)
		go func() {
			cDone <- syscall.Close(fd)
		}()
		go func() {
			var b [2]byte
			_, rerr := rawPread64Call(fd, uintptr(unsafe.Pointer(&b[0])), 2, 0)
			runtime.KeepAlive(&b)
			rDone <- rerr
		}()
		if err := <-cDone; err != nil {
			return err
		}
		rerr := <-rDone
		if rerr == nil {
			sawOpenOK.Store(true)
		} else if errors.Is(rerr, syscall.EBADF) {
			sawClosedEBADF.Store(true)
		} else {
			return fmt.Errorf("unexpected close-vs-pread64 error: %w", rerr)
		}
		return nil
	})
	if !sawOpenOK.Load() || !sawClosedEBADF.Load() {
		t.Fatalf("DPOR missed close vs pread64 interleaving: ok=%v ebadf=%v", sawOpenOK.Load(), sawClosedEBADF.Load())
	}

	// 3. Concurrent Close(fd) against 10-segment (>8 crossover) writev on *dstFile,
	// getdents64 on /proc/self/fd, and fadvise64 on *dstPipeEnd explores pre-close
	// and post-close EBADF schedules with zero nil-node panics or wrong errnos.
	dontNeed, _, _ := rawFadviseConsts()
	_, pwritev2Trap, _, _, _, _, _, _ := rawIOTrapsCurrent()
	var sawVecOK, sawVecEBADF, sawProcGDOK, sawProcGDEBADF, sawPipeESPIPE, sawPipeEBADF atomic.Bool

	simulation.ExploreTest(t, 606, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		if err := os.WriteFile("/tmp/dpor_vec_close", nil, 0o600); err != nil {
			return err
		}
		fd, err := rawOpenatCall(testATFdCwd, mustCStr("/tmp/dpor_vec_close"), syscall.O_RDWR, 0)
		if err != nil {
			return err
		}
		cDone := make(chan error, 1)
		wDone := make(chan error, 1)
		go func() {
			cDone <- syscall.Close(fd)
		}()
		go func() {
			var segs [10][2]byte
			var iovs [10]syscall.Iovec
			for i := range 10 {
				segs[i] = [2]byte{'x', byte('0' + i)}
				iovs[i].Base = &segs[i][0]
				iovs[i].SetLen(2)
			}
			lo, hi := rawPosHiLo(0)
			_, _, e := syscall.Syscall6(pwritev2Trap, uintptr(fd), uintptr(unsafe.Pointer(&iovs[0])), 10, lo, hi, 0)
			wDone <- atErrno(e)
		}()
		if cerr := <-cDone; cerr != nil {
			return cerr
		}
		werr := <-wDone
		if werr == nil {
			sawVecOK.Store(true)
		} else if errors.Is(werr, syscall.EBADF) {
			sawVecEBADF.Store(true)
		} else {
			return fmt.Errorf("unexpected 10-iov writev vs Close err: %w", werr)
		}
		return nil
	})
	if !sawVecOK.Load() || !sawVecEBADF.Load() {
		t.Fatalf("DPOR missed 10-iov writev vs Close interleaving: ok=%v ebadf=%v", sawVecOK.Load(), sawVecEBADF.Load())
	}

	simulation.ExploreTest(t, 607, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		pfd, err := rawOpenatCall(testATFdCwd, mustCStr("/proc/self/fd"), syscall.O_RDONLY|syscall.O_DIRECTORY, 0)
		if err != nil {
			return err
		}
		cDone := make(chan error, 1)
		gDone := make(chan error, 1)
		go func() {
			cDone <- syscall.Close(pfd)
		}()
		go func() {
			var buf [256]byte
			_, _, e := syscall.Syscall(syscall.SYS_GETDENTS64, uintptr(pfd), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
			gDone <- atErrno(e)
		}()
		if cerr := <-cDone; cerr != nil {
			return cerr
		}
		gerr := <-gDone
		if gerr == nil {
			sawProcGDOK.Store(true)
		} else if errors.Is(gerr, syscall.EBADF) {
			sawProcGDEBADF.Store(true)
		} else {
			return fmt.Errorf("unexpected /proc/self/fd getdents64 vs Close err: %w", gerr)
		}
		return nil
	})
	if !sawProcGDOK.Load() || !sawProcGDEBADF.Load() {
		t.Fatalf("DPOR missed /proc/self/fd getdents64 vs Close interleaving: ok=%v ebadf=%v", sawProcGDOK.Load(), sawProcGDEBADF.Load())
	}

	simulation.ExploreTest(t, 608, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		var p [2]int
		if err := syscall.Pipe(p[:]); err != nil {
			return err
		}
		defer syscall.Close(p[1])
		cDone := make(chan error, 1)
		fDone := make(chan error, 1)
		go func() {
			cDone <- syscall.Close(p[0])
		}()
		go func() {
			fDone <- rawFadvise64Call(p[0], 0, 0, dontNeed)
		}()
		if cerr := <-cDone; cerr != nil {
			return cerr
		}
		ferr := <-fDone
		if errors.Is(ferr, syscall.ESPIPE) {
			sawPipeESPIPE.Store(true)
		} else if errors.Is(ferr, syscall.EBADF) {
			sawPipeEBADF.Store(true)
		} else {
			return fmt.Errorf("unexpected pipe fadvise64 vs Close err: %w", ferr)
		}
		return nil
	})
	if !sawPipeESPIPE.Load() || !sawPipeEBADF.Load() {
		t.Fatalf("DPOR missed pipe fadvise64 vs Close interleaving: espipe=%v ebadf=%v", sawPipeESPIPE.Load(), sawPipeEBADF.Load())
	}

	var sawProcVecOK, sawProcVecEBADF atomic.Bool
	simulation.ExploreTest(t, 609, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		psFD, err := rawOpenatCall(testATFdCwd, mustCStr("/proc/self/stat"), syscall.O_RDONLY, 0)
		if err != nil {
			return err
		}
		cDone := make(chan error, 1)
		rDone := make(chan error, 1)
		go func() {
			cDone <- syscall.Close(psFD)
		}()
		go func() {
			var a, b [4]byte
			iovs := [2]syscall.Iovec{rawMakeIovec(a[:]), rawMakeIovec(b[:])}
			lo, hi := rawPosHiLo(0)
			_, _, e := syscall.Syscall6(syscall.SYS_PREADV, uintptr(psFD), uintptr(unsafe.Pointer(&iovs[0])), 2, lo, hi, 0)
			rDone <- atErrno(e)
		}()
		if cerr := <-cDone; cerr != nil {
			return cerr
		}
		rerr := <-rDone
		if rerr == nil {
			sawProcVecOK.Store(true)
		} else if errors.Is(rerr, syscall.EBADF) {
			sawProcVecEBADF.Store(true)
		} else {
			return fmt.Errorf("unexpected /proc/self/stat preadv vs Close err: %w", rerr)
		}
		return nil
	})
	if !sawProcVecOK.Load() || !sawProcVecEBADF.Load() {
		t.Fatalf("DPOR missed /proc/self/stat preadv vs Close interleaving: ok=%v ebadf=%v", sawProcVecOK.Load(), sawProcVecEBADF.Load())
	}
}

func TestDSTRawIODPORFadviseDontNeedCorruptFileVsPread64(t *testing.T) {
	// Concurrent FADV_DONTNEED reloading pending CorruptFile platter bit-rot on a
	// clean synced page vs pread64: explores BOTH pre-reload warm-cache bytes and
	// post-reload platter-corrupted bytes cleanly under -race and DPOR.
	dontNeed, _, _ := rawFadviseConsts()
	var sawWarm, sawRotted atomic.Bool
	orig := bytes.Repeat([]byte{0x42}, 64)

	simulation.ExploreTest(t, 605, simulation.ExploreOptions{
		Mode:         simulation.DPOR,
		MaxSchedules: 64,
	}, func() error {
		const p = "/rot_dpor"
		simulation.Host("h", func() {
			f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
			if err != nil {
				panic(err)
			}
			if _, err := f.Write(orig); err != nil {
				panic(err)
			}
			if err := f.Sync(); err != nil {
				panic(err)
			}
			_ = f.Close()
		})
		simulation.CorruptFile("h", p)

		var runErr error
		simulation.Host("h", func() {
			f, err := os.OpenFile(p, os.O_RDONLY, 0)
			if err != nil {
				runErr = err
				return
			}
			defer f.Close()
			fd := int(f.Fd())

			faDone := make(chan error, 1)
			rdDone := make(chan []byte, 1)
			rdErr := make(chan error, 1)
			go func() {
				faDone <- rawFadvise64Call(fd, 0, 0, dontNeed)
			}()
			go func() {
				buf := make([]byte, len(orig))
				n, rerr := rawPread64Call(fd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
				runtime.KeepAlive(buf)
				if rerr != nil {
					rdErr <- rerr
					return
				}
				if n != len(orig) {
					rdErr <- fmt.Errorf("short pread64 %d", n)
					return
				}
				rdErr <- nil
				rdDone <- buf
			}()
			if err := <-faDone; err != nil {
				runErr = err
				return
			}
			if err := <-rdErr; err != nil {
				runErr = err
				return
			}
			got := <-rdDone
			if bytes.Equal(got, orig) {
				sawWarm.Store(true)
			} else {
				sawRotted.Store(true)
			}
		})
		return runErr
	})
	if !sawWarm.Load() || !sawRotted.Load() {
		t.Fatalf("DPOR missed FADV_DONTNEED vs pread64 interleaving: warm=%v rotted=%v", sawWarm.Load(), sawRotted.Load())
	}
}

func BenchmarkDSTRawIO(b *testing.B) {
	dontNeed, _, _ := rawFadviseConsts()
	for _, tc := range []struct {
		name      string
		chunkSize int
		dirFiles  int
	}{
		{name: "Small64B", chunkSize: 32, dirFiles: 2},
		{name: "Medium4KiB", chunkSize: 2048, dirFiles: 16},
		{name: "Large64KiB", chunkSize: 32768, dirFiles: 64},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			totalIO := int64(2 * tc.chunkSize)
			b.SetBytes(2 * totalIO)
			n := b.N
			// b.ResetTimer() MUST run outside simulation.Run so testing.B reads real wall-clock time.
			b.ResetTimer()
			simulation.Run(1, func() {
				simulation.Host("h", func() {
					if err := os.MkdirAll("/tmp/bench_rawio", 0o755); err != nil {
						b.Fatal(err)
					}
					for i := range tc.dirFiles {
						p := "/tmp/bench_rawio/f" + string(rune('a'+i%26)) + string(rune('0'+i/26))
						if err := os.WriteFile(p, nil, 0o600); err != nil {
							b.Fatal(err)
						}
					}
					f, err := os.OpenFile("/tmp/bench_rawio/target", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
					if err != nil {
						b.Fatal(err)
					}
					defer f.Close()
					fd := int(f.Fd())

					df, err := os.OpenFile("/tmp/bench_rawio", os.O_RDONLY|syscall.O_DIRECTORY, 0)
					if err != nil {
						b.Fatal(err)
					}
					defer df.Close()
					dfd := int(df.Fd())

					w0 := bytes.Repeat([]byte{'w'}, tc.chunkSize)
					w1 := bytes.Repeat([]byte{'v'}, tc.chunkSize)
					r0 := make([]byte, tc.chunkSize)
					r1 := make([]byte, tc.chunkSize)
					wIovs := [2]syscall.Iovec{rawMakeIovec(w0), rawMakeIovec(w1)}
					rIovs := [2]syscall.Iovec{rawMakeIovec(r0), rawMakeIovec(r1)}
					gdBuf := make([]byte, 4096)

					for range n {
						if _, err := rawPwritev2Call(fd, uintptr(unsafe.Pointer(&wIovs[0])), 2, 0, 0); err != nil {
							b.Fatal(err)
						}
						if _, err := rawPreadv2Call(fd, uintptr(unsafe.Pointer(&rIovs[0])), 2, 0, rawRWFHipri); err != nil {
							b.Fatal(err)
						}
						if _, err := rawLseekCall(dfd, 0, io.SeekStart); err != nil {
							b.Fatal(err)
						}
						if _, err := rawGetdents64Call(dfd, uintptr(unsafe.Pointer(&gdBuf[0])), len(gdBuf)); err != nil {
							b.Fatal(err)
						}
						if err := rawFadvise64Call(fd, 0, totalIO, dontNeed); err != nil {
							b.Fatal(err)
						}
					}
					runtime.KeepAlive(w0)
					runtime.KeepAlive(w1)
					runtime.KeepAlive(r0)
					runtime.KeepAlive(r1)
					runtime.KeepAlive(gdBuf)
				})
			})
		})
	}
}
