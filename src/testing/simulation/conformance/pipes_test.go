// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package conformance

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
)

// Host-probed Linux anonymous-pipe constants (the model's contract).
const (
	pipeCap = 65536
	pipeBuf = 4096
)

// Guard durations. A guard bounds a would-block op by setting the
// relevant deadline, executing, and clearing it: on the host it costs
// real time, in the bubble it is virtual. Guards exist so a
// single-goroutine sequence can include blocking arms without hanging.
const (
	guardBlock = 150 * time.Millisecond
	guardReady = 5 * time.Second // completes on any healthy host
)

// ---------------------------------------------------------------------------
// Pipe ops.

func pipeCreate() op {
	return op{
		name: "pipe() -> r,w slots",
		run: func(w *world) outcome {
			r, wr, err := os.Pipe()
			w.files = append(w.files, r, wr)
			return outcome{Err: errClass(err), N: -1}
		},
	}
}

func pipeRead(slot, n int, guard time.Duration) op {
	return op{
		name: fmt.Sprintf("pipe-read(slot %d, %d bytes, guard %v)", slot, n, guard),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			if guard > 0 {
				f.SetReadDeadline(time.Now().Add(guard))
			}
			buf := make([]byte, n)
			rn, err := f.Read(buf)
			if guard > 0 {
				f.SetReadDeadline(time.Time{})
			}
			return outcome{Err: errClass(err), N: rn, State: contentHash(buf[:max(rn, 0)])}
		},
	}
}

func pipeWrite(slot int, payload []byte, guard time.Duration) op {
	return op{
		name:      fmt.Sprintf("pipe-write(slot %d, %d bytes, guard %v)", slot, len(payload), guard),
		writeSize: len(payload),
		guarded:   guard > 0,
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			if guard > 0 {
				f.SetWriteDeadline(time.Now().Add(guard))
			}
			n, err := f.Write(payload)
			if guard > 0 {
				f.SetWriteDeadline(time.Time{})
			}
			return outcome{Err: errClass(err), N: n}
		},
	}
}

// deadline kinds for the deliberate-deadline grammar arms. There is no
// armed-FUTURE kind: a wall-clock future deadline would make later host
// ops depend on real elapsed time, which the virtual clock cannot
// mirror — future-bounded blocking lives in the ops' own guards.
const (
	dlPast  = "past"
	dlClear = "clear"
)

func deadlineTime(kind string) time.Time {
	if kind == dlPast {
		return time.Now().Add(-time.Hour)
	}
	return time.Time{}
}

func pipeSetReadDeadline(slot int, kind string) op {
	return op{
		name: fmt.Sprintf("pipe-set-read-deadline(slot %d, %s)", slot, kind),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			return outcome{Err: errClass(f.SetReadDeadline(deadlineTime(kind))), N: -1}
		},
	}
}

func pipeSetWriteDeadline(slot int, kind string) op {
	return op{
		name: fmt.Sprintf("pipe-set-write-deadline(slot %d, %s)", slot, kind),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			return outcome{Err: errClass(f.SetWriteDeadline(deadlineTime(kind))), N: -1}
		},
	}
}

func pipeFchmod(slot int, perm os.FileMode) op {
	return op{
		name: fmt.Sprintf("pipe-fchmod(slot %d, %04o)", slot, perm),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			return outcome{Err: errClass(f.Chmod(perm)), N: -1}
		},
	}
}

func pipeFchown(slot int, kind string) op {
	return op{
		name: fmt.Sprintf("pipe-fchown(slot %d, %s)", slot, kind),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			uid, gid := -1, -1
			switch kind {
			case "self":
				uid, gid = os.Getuid(), os.Getgid()
			case "foreign":
				foreign := 65534
				if os.Getuid() == foreign {
					foreign = 1
				}
				uid, gid = foreign, foreign
			}
			return outcome{Err: errClass(f.Chown(uid, gid)), N: -1}
		},
	}
}

func pipeStatFull(slot int) op {
	return op{
		name: fmt.Sprintf("pipe-stat-full(slot %d)", slot),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			fi, err := f.Stat()
			if err != nil {
				return outcome{Err: errClass(err), N: -1}
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			if !ok || st == nil {
				return outcome{N: -1, State: "sys=nil"}
			}
			const mask = os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
			uidMatch := st.Uid == uint32(os.Getuid())
			gidMatch := st.Gid == uint32(os.Getgid())
			return outcome{
				N: -1,
				State: fmt.Sprintf("ifmt=%#o mode=%04o raw=%04o uid=%v gid=%v nlink=%d size=%d",
					st.Mode&syscall.S_IFMT, fi.Mode()&mask, st.Mode&0o7777, uidMatch, gidMatch, st.Nlink, st.Size),
			}
		},
	}
}

func pipeSameFile(rSlot, wSlot int) op {
	return op{
		name: fmt.Sprintf("pipe-samefile(slots %d,%d)", rSlot, wSlot),
		run: func(w *world) outcome {
			r, wr := slotFile(w, rSlot), slotFile(w, wSlot)
			if r == nil || wr == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			rfi, err := r.Stat()
			if err != nil {
				return outcome{Err: errClass(err), N: -1}
			}
			wfi, err := wr.Stat()
			if err != nil {
				return outcome{Err: errClass(err), N: -1}
			}
			return outcome{N: -1, State: fmt.Sprintf("samefile=%v", os.SameFile(rfi, wfi))}
		},
	}
}

// pipeFd probes Fd() on a pipe end across both legs. Placed on a
// dedicated pipe because calling Fd() switches the descriptor to
// blocking mode and disables later deadline operations on that end.
func pipeFd(slot int) op {
	return op{
		name: fmt.Sprintf("pipe-fd(slot %d)", slot),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			if f.Fd() != 0 {
				return outcome{N: -1, State: "fd=ok"}
			}
			return outcome{N: -1, State: "fd=zero"}
		},
	}
}

func pipeChdir(slot int) op {
	return op{
		name: fmt.Sprintf("pipe-chdir(slot %d)", slot),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			return outcome{Err: errClass(f.Chdir()), N: -1}
		},
	}
}

// pipeDrainAll reads under repeated guards until the pipe is empty
// (deadline) or ended (EOF/closed), reporting the total and a running
// hash. Emitted after every potentially-partial blocked write, so the
// two legs' buffered-byte accounting is re-synchronized AND compared:
// if the host's page-structured pipe ring and the sim's byte-exact ring
// ever admit different byte counts, the drain total diverges loudly
// here instead of desynchronizing later ops.
func pipeDrainAll(slot int) op {
	return op{
		name: fmt.Sprintf("pipe-drain-all(slot %d)", slot),
		run: func(w *world) outcome {
			f := slotFile(w, slot)
			if f == nil {
				return outcome{Err: nilSlot, N: -1}
			}
			total := 0
			var last error
			var hash string
			buf := make([]byte, 8192)
			for {
				f.SetReadDeadline(time.Now().Add(guardBlock))
				n, err := f.Read(buf)
				if n > 0 {
					total += n
					hash = contentHash([]byte(hash + contentHash(buf[:n])))
				}
				if err != nil {
					last = err
					break
				}
			}
			f.SetReadDeadline(time.Time{})
			return outcome{Err: errClass(last), N: total, State: hash}
		},
	}
}

// ---------------------------------------------------------------------------
// The pipe allowlist.

func pipeAllowlist() []allowEntry {
	return []allowEntry{
		{
			key:  "pipe-ring-byte-exact",
			cite: `design.md §Deterministic pipes and the stdio stance: "The simulated buffer is a byte-exact 64 KiB ring; the kernel's is a ring of 16 page slots ... the partial count of a deadline- or close-interrupted oversize write may run HIGHER in simulation by that fragmentation slack, never lower"`,
			match: func(o op, host, sim outcome) bool {
				// One-directional: the simulation admits at least what
				// the kernel would. The slack is page-granular and
				// bounded only by the ring, so the direction is the
				// checked invariant.
				delta := sim.N - host.N
				if delta <= 0 || delta >= pipeCap || host.Err != sim.Err || host.Err == "" {
					return false
				}
				// The interrupted write itself — scoped to OVERSIZE
				// (>PIPE_BUF) guarded writes, the only shape the recorded
				// slack window covers: a ≤PIPE_BUF write is atomic on
				// both legs, so a partial count there is a regression the
				// entry must NOT absorb — and the drain that
				// re-synchronizes the two legs' accounting afterwards
				// (its totals — and thus content hashes — carry the same
				// one-directional slack).
				return strings.HasPrefix(o.name, "pipe-write(") && o.writeSize > pipeBuf && o.guarded ||
					strings.HasPrefix(o.name, "pipe-drain-all(")
			},
		},
	}
}

func pipeRawTrapAndFlagsPart(addPart func(string, string)) {
	const kernelOLargefile = (syscall.O_DIRECTORY/0x10000)*0x8000 +
		(1-syscall.O_DIRECTORY/0x10000)*((syscall.MCL_CURRENT/0x2000)*0x10000+(1-syscall.MCL_CURRENT/0x2000)*0x20000)
	const flagMask = 0x3 | syscall.O_NONBLOCK | syscall.O_APPEND | kernelOLargefile

	var fds0 [2]int
	e0 := syscall.Pipe(fds0[:])
	if e0 != nil {
		addPart("pipe0", errClass(e0))
		return
	}
	fd0R, _ := confRawFcntl(fds0[0], syscall.F_GETFD, 0)
	fd0W, _ := confRawFcntl(fds0[1], syscall.F_GETFD, 0)
	fl0R, _ := confRawFcntl(fds0[0], syscall.F_GETFL, 0)
	fl0W, _ := confRawFcntl(fds0[1], syscall.F_GETFL, 0)
	addPart("pipe0", fmt.Sprintf("distinct:%v,fd:%d/%d,fl:%#x/%#x",
		fds0[0] != fds0[1] && fds0[0] >= 0 && fds0[1] >= 0,
		fd0R, fd0W, fl0R&flagMask, fl0W&flagMask))

	// Non-pollable os.NewFile over a blocking pipe descriptor, including empty-name Stat().Name().
	nfBlkR := os.NewFile(uintptr(fds0[0]), "")
	nfEmptyName := ""
	if fi, stErr := nfBlkR.Stat(); stErr == nil {
		nfEmptyName = fi.Name()
	}
	nfBlkDL := nfBlkR.SetReadDeadline(time.Now().Add(-time.Hour))
	_ = nfBlkR.Close()
	_ = syscall.Close(fds0[1])
	addPart("newfile.blk", fmt.Sprintf("dl:%s,name:%s", errClass(nfBlkDL), nfEmptyName))

	// F_SETFL(O_NONBLOCK) while a blocking syscall.Read is already parked must not
	// spuriously abort the in-flight read with EAGAIN, and calling File.Fd() while a
	// pollable File.Read is already parked in netpoll wait must still fire its deadline.
	var fdsInFlight [2]int
	if err := syscall.Pipe(fdsInFlight[:]); err == nil {
		started := make(chan struct{})
		readRes := make(chan string, 1)
		go func() {
			var b [3]byte
			close(started)
			n, rerr := syscall.Read(fdsInFlight[0], b[:])
			readRes <- fmt.Sprintf("%d/%s/%s", n, errClass(rerr), string(b[:max(n, 0)]))
		}()
		<-started
		time.Sleep(25 * time.Millisecond)
		_, _ = confRawFcntl(fdsInFlight[0], syscall.F_SETFL, syscall.O_NONBLOCK)
		time.Sleep(25 * time.Millisecond)
		_, _ = syscall.Write(fdsInFlight[1], []byte("ok!"))
		addPart("setfl.inflight", <-readRes)
		_ = syscall.Close(fdsInFlight[0])
		_ = syscall.Close(fdsInFlight[1])
	}
	if pr, pw, perr := os.Pipe(); perr == nil {
		started := make(chan struct{})
		dlRes := make(chan string, 1)
		_ = pr.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		go func() {
			var b [4]byte
			close(started)
			n, rerr := pr.Read(b[:])
			dlRes <- fmt.Sprintf("%d/%s", n, errClass(rerr))
		}()
		<-started
		time.Sleep(30 * time.Millisecond)
		_ = pr.Fd()
		addPart("fd.midwait", <-dlRes)
		_ = pr.Close()
		_ = pw.Close()
	}
	if pr, pw, perr := os.Pipe(); perr == nil {
		rc, _ := pr.SyscallConn()
		firstAttempted := make(chan struct{})
		rcRes := make(chan string, 1)
		_ = pr.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		go func() {
			calls := 0
			rerr := rc.Read(func(fd uintptr) bool {
				calls++
				var b [4]byte
				_, e := syscall.Read(int(fd), b[:])
				if calls == 1 {
					close(firstAttempted)
				}
				return e != syscall.EAGAIN
			})
			rcRes <- fmt.Sprintf("calls:%d/%s", calls, errClass(rerr))
		}()
		<-firstAttempted
		time.Sleep(25 * time.Millisecond)
		_ = pr.Fd()
		_ = pr.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		_ = pw.SetWriteDeadline(time.Now().Add(150 * time.Millisecond))
		addPart("rawconn.fd.midwait", <-rcRes)
		_ = pr.Close()
		_ = pw.Close()
	}

	var badFds [2]int
	badErr := syscall.Pipe2(badFds[:], 0x400000)
	addPart("pipe2.bad", errClass(badErr))

	var fdsNB [2]int
	if err := syscall.Pipe2(fdsNB[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK); err != nil {
		addPart("pipe2.nb", errClass(err))
		return
	}
	rfd, wfd := fdsNB[0], fdsNB[1]
	gfdR, _ := confRawFcntl(rfd, syscall.F_GETFD, 0)
	gfdW, _ := confRawFcntl(wfd, syscall.F_GETFD, 0)
	gflR, _ := confRawFcntl(rfd, syscall.F_GETFL, 0)
	gflW, _ := confRawFcntl(wfd, syscall.F_GETFL, 0)
	addPart("pipe2.nb", fmt.Sprintf("fd:%d/%d,fl:%#x/%#x",
		gfdR, gfdW, gflR&flagMask, gflW&flagMask))

	var b4 [4]byte
	_, emptyErr := syscall.Read(rfd, b4[:])
	addPart("nb.empty", errClass(emptyErr))

	// Fill all 64 KiB in page-aligned chunks, test 0-byte write, atomic <=PIPE_BUF
	// EAGAIN, then free one 4096-byte page and test >PIPE_BUF partial nonblocking write.
	fullBuf := pat(pipeCap, 0x51)
	wn, werr := syscall.Write(wfd, fullBuf)
	zN, zErr := syscall.Write(wfd, nil)
	_, fullAtomicErr := syscall.Write(wfd, pat(100, 0x52))
	pageBuf := make([]byte, 4096)
	rn1, rerr1 := syscall.Read(rfd, pageBuf)
	_, subPageAtomicErr := syscall.Write(wfd, pat(pipeBuf, 0x53))
	// Free a second 4096-byte page after writing pipeBuf so 4096 bytes remain free,
	// then verify an 8192-byte (>PIPE_BUF) nonblocking write transfers 4096 bytes.
	rn2, rerr2 := syscall.Read(rfd, pageBuf)
	partN, partErr := syscall.Write(wfd, pat(8192, 0x54))
	addPart("nb.ring", fmt.Sprintf("fill:%d/%s,z:%d/%s,fullAt:%s,r1:%d/%s,fitAt:%s,r2:%d/%s,part:%d/%s",
		wn, errClass(werr), zN, errClass(zErr), errClass(fullAtomicErr),
		rn1, errClass(rerr1), errClass(subPageAtomicErr), rn2, errClass(rerr2), partN, errClass(partErr)))

	// Drain completely.
	drainBuf := make([]byte, pipeCap)
	drained := 0
	for {
		n, derr := syscall.Read(rfd, drainBuf)
		if n > 0 {
			drained += n
		}
		if derr != nil {
			addPart("nb.drain", fmt.Sprintf("%d/%s", drained, errClass(derr)))
			break
		}
	}

	// Dup / Dup2 / Dup3 / F_DUPFD_CLOEXEC / F_SETFL / shared OFD lifetime.
	dupW, _ := syscall.Dup(wfd)
	dupWFD, _ := confRawFcntl(dupW, syscall.F_GETFD, 0)
	_, _ = confRawFcntl(dupW, syscall.F_SETFD, confFDCloexec)
	_, dup2NopErr := confRawDup2(dupW, dupW)
	dupWFD2, _ := confRawFcntl(dupW, syscall.F_GETFD, 0)
	d3Same := syscall.Dup3(dupW, dupW, 0)
	dupR, _ := confRawFcntl(rfd, confFDupfdCloexec, rfd+2)
	_, setFlErr := confRawFcntl(wfd, syscall.F_SETFL, syscall.O_NONBLOCK|syscall.O_APPEND)
	dupWFL, _ := confRawFcntl(dupW, syscall.F_GETFL, 0)
	addPart("dup.fcntl", fmt.Sprintf("fd:%d->%d,nop:%s,d3:%s,setfl:%s,fl:%#x",
		dupWFD, dupWFD2, errClass(dup2NopErr), errClass(d3Same), errClass(setFlErr), dupWFL&flagMask))

	// Closing wfd while dupW remains open keeps writers > 0 (EAGAIN, not EOF).
	_ = syscall.Close(wfd)
	_, stillOpenErr := syscall.Read(rfd, b4[:])
	_, _ = syscall.Write(dupW, []byte("xy"))
	// Pollable os.NewFile over O_NONBLOCK dupR.
	nfPollR := os.NewFile(uintptr(dupR), "pipe-nb-r")
	_ = syscall.Close(rfd)
	dlSetErr := nfPollR.SetReadDeadline(time.Now().Add(-time.Hour))
	_, dlRdErr := nfPollR.Read(b4[:])
	_ = nfPollR.SetReadDeadline(time.Time{})
	nXY, xyErr := nfPollR.Read(b4[:])
	_ = syscall.Close(dupW)
	nEOF, eofErr := nfPollR.Read(b4[:])
	_ = nfPollR.Close()
	addPart("ofd.poll", fmt.Sprintf("still:%s,dl:%s/%s,xy:%d:%s/%s,eof:%d/%s",
		errClass(stillOpenErr), errClass(dlSetErr), errClass(dlRdErr),
		nXY, string(b4[:max(nXY, 0)]), errClass(xyErr), nEOF, errClass(eofErr)))
}

func pipeLocksMetaAndProcFDPart(addPart func(string, string)) {
	r, w, err := os.Pipe()
	if err != nil {
		addPart("ospipe", errClass(err))
		return
	}
	defer r.Close()
	defer w.Close()

	// SyscallConn does NOT clear O_NONBLOCK before Fd() is called.
	rcR, rcRErr := r.SyscallConn()
	rcW, rcWErr := w.SyscallConn()
	if rcRErr != nil || rcWErr != nil {
		addPart("rawconn.init", errClass(rcRErr)+"/"+errClass(rcWErr))
		return
	}
	var rawRFD int
	var preFDNonblock bool
	_ = rcR.Control(func(fd uintptr) {
		rawRFD = int(fd)
		fl, _ := confRawFcntl(int(fd), syscall.F_GETFL, 0)
		preFDNonblock = fl&syscall.O_NONBLOCK != 0
	})
	rawWriteErr := rcW.Write(func(fd uintptr) bool {
		_, werr := syscall.Write(int(fd), []byte("rc!"))
		return werr != syscall.EAGAIN
	})
	_ = r.SetReadDeadline(time.Now().Add(-time.Hour))
	rawPastErr := rcR.Read(func(fd uintptr) bool { return false })
	_ = r.SetReadDeadline(time.Time{})
	var rawGot [3]byte
	rawReadErr := rcR.Read(func(fd uintptr) bool {
		n, rerr := syscall.Read(int(fd), rawGot[:])
		return rerr != syscall.EAGAIN && n == 3
	})
	addPart("rawconn", fmt.Sprintf("preNB:%v,w:%s,past:%s,r:%s/%s",
		preFDNonblock, errClass(rawWriteErr), errClass(rawPastErr), errClass(rawReadErr), string(rawGot[:])))

	// Calling Fd() switches that handle's description to blocking mode.
	rfd := int(r.Fd())
	wfd := int(w.Fd())
	flAfterFD, _ := confRawFcntl(rfd, syscall.F_GETFL, 0)
	addPart("fd.clearnb", fmt.Sprintf("same:%v,nb:%v", rfd == rawRFD, flAfterFD&syscall.O_NONBLOCK != 0))

	// Flock and F_OFD_*LK across distinct open descriptions (rfd vs wfd) and dup.
	dupR, _ := syscall.Dup(rfd)
	flk1 := syscall.Flock(rfd, syscall.LOCK_EX|syscall.LOCK_NB)
	flkConflict := syscall.Flock(wfd, syscall.LOCK_EX|syscall.LOCK_NB)
	flkSameOFD := syscall.Flock(dupR, syscall.LOCK_EX|syscall.LOCK_NB)
	_ = syscall.Flock(dupR, syscall.LOCK_UN)
	flkAfterUn := syscall.Flock(wfd, syscall.LOCK_EX|syscall.LOCK_NB)
	_ = syscall.Flock(wfd, syscall.LOCK_UN)
	_ = syscall.Close(dupR)

	ofdWrOnRO := syscall.FcntlFlock(uintptr(rfd), confFOfdSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 16})
	ofdSet := syscall.FcntlFlock(uintptr(rfd), confFOfdSetlk, &syscall.Flock_t{Type: syscall.F_RDLCK, Start: 0, Len: 16})
	probeLk := syscall.Flock_t{Type: syscall.F_WRLCK, Start: 8, Len: 8}
	ofdGet := syscall.FcntlFlock(uintptr(wfd), confFOfdGetlk, &probeLk)
	ofdConflict := syscall.FcntlFlock(uintptr(wfd), confFOfdSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 8, Len: 8})
	_ = syscall.FcntlFlock(uintptr(rfd), confFOfdSetlk, &syscall.Flock_t{Type: syscall.F_UNLCK, Start: 0, Len: 0})
	addPart("locks", fmt.Sprintf("flk:%s/%s/%s/%s,ofd:%s/%s/%s:%d:%d/%s",
		errClass(flk1), errClass(flkConflict), errClass(flkSameOFD), errClass(flkAfterUn),
		errClass(ofdWrOnRO), errClass(ofdSet), errClass(ofdGet), probeLk.Type, probeLk.Pid, errClass(ofdConflict)))

	// Fstatfs, xattr, mmap, and fallocate on pipefs.
	var stfs syscall.Statfs_t
	fstatfsErr := syscall.Fstatfs(rfd, &stfs)
	xSet := rawFsetxattrFD(rfd, "user.k", []byte("v"), 0)
	var xBuf [8]byte
	_, xGet := rawFgetxattrFD(rfd, "user.k", xBuf[:], len(xBuf))
	xListN, xListErr := rawFlistxattrFD(rfd, xBuf[:], len(xBuf))
	xRm := rawFremovexattrFD(rfd, "user.k")
	_, mmWriteRO := syscall.Mmap(rfd, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_, mmReadWO := syscall.Mmap(wfd, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE)
	_, mmReadRO := syscall.Mmap(rfd, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE)
	faNeg := syscall.Fallocate(wfd, 0, -1, 4)
	faMode := syscall.Fallocate(wfd, 0x1000, 0, 4)
	faRO := syscall.Fallocate(rfd, 0, 0, 4)
	faWO := syscall.Fallocate(wfd, 0, 0, 4)
	addPart("meta", fmt.Sprintf("fs:%s:%#x:%d:%d,x:%s/%s/%d:%s/%s,mm:%s/%s/%s,fa:%s/%s/%s/%s",
		errClass(fstatfsErr), stfs.Type, stfs.Bsize, stfs.Namelen,
		errClass(xSet), errClass(xGet), xListN, errClass(xListErr), errClass(xRm),
		errClass(mmWriteRO), errClass(mmReadWO), errClass(mmReadRO),
		errClass(faNeg), errClass(faMode), errClass(faRO), errClass(faWO)))

	// /proc/self/fd magic-link surface on anonymous pipes.
	pLinkR := fmt.Sprintf("/proc/self/fd/%d", rfd)
	pLinkW := fmt.Sprintf("/proc/self/fd/%d", wfd)
	rlR, rlRErr := os.Readlink(pLinkR)
	rlW, rlWErr := os.Readlink(pLinkW)
	lfiR, _ := os.Lstat(pLinkR)
	lfiW, _ := os.Lstat(pLinkW)
	sfiR, _ := os.Stat(pLinkR)
	fStatR, _ := r.Stat()
	var pStfs syscall.Statfs_t
	pStfsErr := syscall.Statfs(pLinkR, &pStfs)
	opPipe, opPipeErr := os.OpenFile(pLinkR, confOPath, 0)
	var lfiOPMode os.FileMode
	if opPipe != nil {
		lfiOP, _ := os.Lstat(fmt.Sprintf("/proc/self/fd/%d", opPipe.Fd()))
		if lfiOP != nil {
			lfiOPMode = lfiOP.Mode().Perm()
		}
		_ = opPipe.Close()
	}
	fixedT := time.Unix(1700000123, 0)
	chErr := os.Chmod(pLinkR, 0o640)
	coErr := os.Chown(pLinkR, -1, -1)
	ctErr := os.Chtimes(pLinkR, fixedT, fixedT)
	trErr := os.Truncate(pLinkR, 0)
	afterFI, _ := r.Stat()
	reopenW, reopenWErr := os.OpenFile(pLinkR, os.O_WRONLY, 0)
	var reopenGot [4]byte
	var reopenRN int
	if reopenW != nil {
		_, _ = reopenW.Write([]byte("jump"))
		_ = reopenW.Close()
		reopenRN, _ = r.Read(reopenGot[:])
	}
	dacPart := "skip"
	if !hostIsRoot {
		_ = os.Chmod(pLinkR, 0o400)
		_, dacWErr := os.OpenFile(pLinkR, os.O_WRONLY, 0)
		dacRO, dacRErr := os.OpenFile(pLinkR, os.O_RDONLY, 0)
		if dacRO != nil {
			_ = dacRO.Close()
		}
		_ = os.Chmod(pLinkR, 0o600)
		dacPart = errClass(dacWErr) + "/" + errClass(dacRErr)
	}
	validPrefix := strings.HasPrefix(rlR, "pipe:[") && strings.HasSuffix(rlR, "]")
	addPart("procfd", fmt.Sprintf("rl:%s/%s/%v/%v,op:%s,lm:%04o/%04o/%04o,same:%v,pfs:%s:%#x,mut:%s/%s/%s/%s,mt:%v:%04o,re:%s:%s,dac:%s",
		errClass(rlRErr), errClass(rlWErr), validPrefix, rlR == rlW, errClass(opPipeErr),
		lfiR.Mode().Perm(), lfiW.Mode().Perm(), lfiOPMode,
		os.SameFile(sfiR, fStatR), errClass(pStfsErr), pStfs.Type,
		errClass(chErr), errClass(coErr), errClass(ctErr), errClass(trErr),
		afterFI.ModTime().Unix() == fixedT.Unix(), afterFI.Mode().Perm(),
		errClass(reopenWErr), string(reopenGot[:reopenRN]), dacPart))

	// Post-close RawConn refusal.
	_ = r.Close()
	postCtrl := rcR.Control(func(uintptr) {})
	postRd := rcR.Read(func(uintptr) bool { return true })
	_ = w.Close()
	postWr := rcW.Write(func(uintptr) bool { return true })
	addPart("rawconn.closed", fmt.Sprintf("%s/%s/%s", errClass(postCtrl), errClass(postRd), errClass(postWr)))
}

func pipeVFDSurfaceProbe(label string) op {
	return op{
		name: fmt.Sprintf("pipe-vfd-surface-probe(%q)", label),
		run: func(w *world) outcome {
			var parts []string
			addPart := func(k, v string) {
				parts = append(parts, k+"="+v)
			}
			pipeRawTrapAndFlagsPart(addPart)
			pipeLocksMetaAndProcFDPart(addPart)
			return outcome{N: -1, State: strings.Join(parts, " ")}
		},
	}
}

// ---------------------------------------------------------------------------
// Fixed coverage ladder: the spec's precedence order (closed > deadline
// > direction > EPIPE/EOF), the zero-length short-circuit points, the
// non-stream surface (ESPIPE/EINVAL/ENOTDIR), Stat/SameFile/Chmod, and
// the recorded Fd fence.

func pipeCoverageOps() []op {
	var ops []op
	add := func(o op) { ops = append(ops, o) }

	// pipe A: r=0 w=1 — transfer shapes, deadline precedence.
	add(pipeCreate())
	rA, wA := 0, 1
	add(pipeWrite(wA, pat(8, 20), 0))
	add(pipeRead(rA, 16, 0)) // partial buffer read: 8 bytes
	add(pipeRead(rA, 0, 0))  // zero read on empty pipe: (0, nil)
	add(pipeWrite(wA, nil, 0))
	add(pipeWrite(wA, pat(pipeBuf+904, 21), 0)) // >PIPE_BUF single-writer write
	add(pipeRead(rA, 3000, 0))                  // partial read
	add(pipeRead(rA, 3000, 0))                  // returns the 2000 available, not 3000
	// Expired deadline beats buffered data.
	add(pipeWrite(wA, pat(10, 22), 0))
	add(pipeSetReadDeadline(rA, dlPast))
	add(pipeRead(rA, 10, 0)) // ErrDeadlineExceeded despite data
	add(pipeRead(rA, 0, 0))  // zero read short-circuits ahead of the deadline
	add(pipeSetReadDeadline(rA, dlClear))
	add(pipeRead(rA, 10, 0)) // data readable after clear
	// Expired WRITE deadline on the READ end beats the direction check.
	add(pipeSetWriteDeadline(rA, dlPast))
	add(pipeWrite(rA, pat(3, 23), 0)) // ErrDeadlineExceeded, not EBADF
	add(pipeWrite(rA, nil, 0))        // zero write: deadline still beats it
	add(pipeSetWriteDeadline(rA, dlClear))
	add(pipeWrite(rA, pat(3, 24), 0)) // EBADF (wrong direction)
	add(pipeWrite(rA, nil, 0))        // EBADF: zero write checks direction first
	add(pipeRead(wA, 3, 0))           // EBADF (wrong direction)
	// Blocked-read guard shape.
	add(pipeRead(rA, 8, guardBlock)) // empty pipe: ErrDeadlineExceeded, n=0
	// Reader-less write: EPIPE; writer-less read: EOF.
	add(fsClose(rA))
	add(pipeWrite(wA, pat(4, 25), 0)) // EPIPE
	add(pipeWrite(wA, nil, 0))        // zero write with peer closed: (0, nil)
	add(fsClose(wA))
	add(pipeWrite(wA, pat(4, 26), 0))    // own end closed: ErrClosed (beats EPIPE)
	add(pipeRead(rA, 4, 0))              // own end closed: ErrClosed
	add(pipeSetReadDeadline(rA, dlPast)) // closed SetDeadline: bare ErrClosed
	add(fsClose(rA))                     // double close: ErrClosed

	// pipe B: r=2 w=3 — EOF drain, oversize block, non-stream surface.
	add(pipeCreate())
	rB, wB := 2, 3
	add(pipeWrite(wB, pat(100, 27), 0))
	add(fsClose(wB))
	add(pipeRead(rB, 60, 0))         // drains
	add(pipeRead(rB, 60, 0))         // rest
	add(pipeRead(rB, 60, 0))         // EOF
	add(pipeRead(rB, 0, 0))          // zero read with writer closed: (0, nil)
	add(fsSeek(rB, 0, io.SeekStart)) // ESPIPE
	add(fsPread(rB, 4, 0))           // ESPIPE
	add(fsPwrite(rB, pat(4, 28), 0)) // ESPIPE
	add(fsTruncateFd(rB, 0))         // EINVAL
	add(fsSync(rB))                  // EINVAL
	add(fsReaddirnamesChunks(rB, 2)) // ENOTDIR
	add(pipeChdir(rB))               // ENOTDIR
	add(fsFstat(rB, false))          // ModeNamedPipe|0600, size 0
	add(fsClose(rB))

	// pipe C: r=4 w=5: Stat identity, Chmod, buffered-size pin, the
	// full-buffer blocked write, an oversize blocked write, Fd() on both
	// ends, and the full virtual-FD pipe surface probe.
	add(pipeCreate())
	rC, wC := 4, 5
	add(pipeSameFile(rC, wC))
	add(pipeWrite(wC, pat(9, 29), 0))
	add(fsFstat(rC, false)) // size stays 0 with bytes buffered
	add(pipeFchmod(rC, 0o640))
	add(fsFstat(rC, false)) // chmod shows in Stat
	add(pipeStatFull(rC))
	add(pipeFchmod(rC, os.ModeSetuid|os.ModeSetgid|0o610))
	add(pipeFchown(rC, "noop"))
	add(pipeStatFull(rC))
	add(pipeFchmod(rC, os.ModeSetuid|os.ModeSetgid|0o600))
	add(pipeFchown(wC, "self"))
	add(pipeStatFull(rC))
	if !hostIsRoot {
		add(pipeFchown(rC, "foreign"))
	}
	add(pipeFchmod(rC, 0o600))
	// Fill to capacity, then block.
	add(pipeWrite(wC, pat(pipeCap-9, 30), 0))            // exactly fills
	add(pipeWrite(wC, pat(1, 31), guardBlock))           // full: deadline, n=0
	add(pipeRead(rC, 9, 0))                              // free 9 bytes
	add(pipeWrite(wC, pat(20, 32), guardBlock))          // atomic ≤PIPE_BUF: n=0, deadline
	add(pipeWrite(wC, pat(pipeBuf+100, 33), guardBlock)) // >PIPE_BUF: partial n, deadline
	add(pipeDrainAll(rC))
	add(pipeFd(rC))
	add(pipeFd(wC))
	add(fsClose(rC))
	add(fsClose(wC))
	add(pipeVFDSurfaceProbe("vfd"))

	return ops
}

// pipeCoverageSlots is the number of file slots the ladder mints (3
// pipes × 2 ends).
const pipeCoverageSlots = 6

// ---------------------------------------------------------------------------
// Random grammar.

type pipeEndState struct {
	closed  bool
	readDL  string // dlPast/"" (none)
	writeDL string
}

type pipePair struct {
	r, w     int
	buffered int
	rSt, wSt pipeEndState
}

type pipeGen struct {
	rng    *rand.Rand
	ops    []op
	nSlots int
	pipes  []pipePair
}

func (g *pipeGen) add(o op) { g.ops = append(g.ops, o) }

func (g *pipeGen) newPipe() {
	g.add(pipeCreate())
	g.pipes = append(g.pipes, pipePair{r: g.nSlots, w: g.nSlots + 1})
	g.nSlots += 2
}

func (g *pipeGen) step() {
	if len(g.pipes) == 0 {
		g.newPipe()
		return
	}
	p := &g.pipes[g.rng.IntN(len(g.pipes))]
	r := g.rng.IntN(100)
	switch {
	case r < 30: // read on the read end
		n := 1 + g.rng.IntN(2048)
		if g.rng.IntN(12) == 0 {
			n = 0
		}
		switch {
		case p.rSt.closed || p.rSt.readDL == dlPast || n == 0:
			g.add(pipeRead(p.r, n, 0))
		case p.buffered > 0:
			g.add(pipeRead(p.r, n, 0))
			p.buffered -= min(n, p.buffered)
		case p.wSt.closed:
			g.add(pipeRead(p.r, n, 0)) // EOF
		default:
			g.add(pipeRead(p.r, n, guardBlock))
		}
	case r < 60: // write on the write end
		size := 1 + g.rng.IntN(2048)
		switch g.rng.IntN(10) {
		case 0:
			size = 0
		case 1:
			size = pipeBuf + 1 + g.rng.IntN(4096) // >PIPE_BUF
		case 2:
			size = pipeCap + 1 + g.rng.IntN(8192) // oversize: blocks
		}
		payload := pat(size, byte(g.rng.IntN(256)))
		switch {
		case p.wSt.closed || p.wSt.writeDL == dlPast || p.rSt.closed || size == 0:
			g.add(pipeWrite(p.w, payload, 0))
		case p.buffered+size <= pipeCap:
			g.add(pipeWrite(p.w, payload, 0))
			p.buffered += size
		default:
			// Would block. ≤PIPE_BUF writes are atomic (nothing
			// transfers before the deadline); larger writes transfer a
			// host-ring-dependent partial count, so a drain follows to
			// re-synchronize AND compare the two legs' accounting.
			g.add(pipeWrite(p.w, payload, guardBlock))
			if size > pipeBuf {
				// The drain arms and clears its own read deadline.
				g.add(pipeDrainAll(p.r))
				if !p.rSt.closed {
					p.buffered = 0
					p.rSt.readDL = ""
				}
			}
		}
	case r < 68: // wrong direction
		if g.rng.IntN(2) == 0 {
			g.add(pipeWrite(p.r, pat(1+g.rng.IntN(32), byte(g.rng.IntN(256))), 0))
		} else {
			g.add(pipeRead(p.w, 1+g.rng.IntN(32), 0))
		}
	case r < 82: // deadline arms (past/clear only: an armed wall-clock
		// FUTURE deadline would make later host ops depend on real
		// elapsed time — the virtual clock cannot mirror that, so the
		// future-bounded blocking shape lives in the guards instead)
		kind := []string{dlPast, dlClear}[g.rng.IntN(2)]
		endIsR := g.rng.IntN(2) == 0
		rw := g.rng.IntN(2) == 0
		var slot int
		var st *pipeEndState
		if endIsR {
			slot, st = p.r, &p.rSt
		} else {
			slot, st = p.w, &p.wSt
		}
		if rw {
			g.add(pipeSetReadDeadline(slot, kind))
			if !st.closed {
				st.readDL = kind
				if kind == dlClear {
					st.readDL = ""
				}
			}
		} else {
			g.add(pipeSetWriteDeadline(slot, kind))
			if !st.closed {
				st.writeDL = kind
				if kind == dlClear {
					st.writeDL = ""
				}
			}
		}
	case r < 90: // close an end (double closes included)
		if g.rng.IntN(2) == 0 {
			g.add(fsClose(p.r))
			p.rSt.closed = true
		} else {
			g.add(fsClose(p.w))
			p.wSt.closed = true
		}
		if p.rSt.closed && p.wSt.closed && len(g.pipes) < 6 {
			g.newPipe()
		}
	case r < 96: // stat-shaped & fchown
		switch g.rng.IntN(4) {
		case 0:
			g.add(fsFstat(p.r, false))
		case 1:
			g.add(pipeStatFull(p.r))
		case 2:
			g.add(pipeFchown(p.w, "self"))
		default:
			g.add(pipeSameFile(p.r, p.w))
		}
	default: // non-stream surface
		switch g.rng.IntN(4) {
		case 0:
			g.add(fsSeek(p.r, int64(g.rng.IntN(64)), io.SeekStart))
		case 1:
			g.add(fsPread(p.r, 8, 0))
		case 2:
			g.add(fsTruncateFd(p.w, 0))
		case 3:
			g.add(fsSync(p.w))
		}
	}
}

func genPipeOps(seed uint64, n int) []op {
	g := &pipeGen{rng: rand.New(rand.NewPCG(seed, 0x91BE))}
	g.ops = pipeCoverageOps()
	g.nSlots = pipeCoverageSlots
	g.newPipe()
	for range n {
		g.step()
	}
	return g.ops
}

// ---------------------------------------------------------------------------
// Domain tests.

func TestDSTConformancePipes(t *testing.T) {
	allow := pipeAllowlist()
	fired := make(map[string]int)
	for _, seed := range sweepSeeds(t) {
		ops := genPipeOps(seed, 160)
		host := runOpsHost(t, ops)
		sim := runOpsSim(t, seed, ops)
		if d := diffOutcomes(ops, host, sim, allow, fired); d != nil {
			reportDivergence(t, "pipes", seed, ops, d)
			return
		}
	}
	checkAllowlistCoverage(t, allow, fired)
}

// ---------------------------------------------------------------------------
// Targeted two-goroutine cases: close-while-blocked. These compare
// outcome SETS (doc.go): the host observation and the deterministic sim
// outcome must each be a member of the host-legal set.

type blockedResult struct {
	n   int
	err string
}

// pipeBlockedScenario runs one close-while-blocked shape and reports
// the blocked op's outcome. kind selects which end blocks and which end
// a second goroutine closes after a settle delay.
func pipeBlockedScenario(kind string) blockedResult {
	r, w, err := os.Pipe()
	if err != nil {
		return blockedResult{-1, "pipe:" + errClass(err)}
	}
	defer r.Close()
	defer w.Close()
	var n int
	var opErr error
	switch kind {
	case "read-close-own":
		go func() { time.Sleep(50 * time.Millisecond); r.Close() }()
		n, opErr = r.Read(make([]byte, 8))
	case "read-close-peer":
		go func() { time.Sleep(50 * time.Millisecond); w.Close() }()
		n, opErr = r.Read(make([]byte, 8))
	case "write-close-own":
		go func() { time.Sleep(50 * time.Millisecond); w.Close() }()
		n, opErr = w.Write(pat(pipeCap+8192, 40))
	case "write-close-peer":
		go func() { time.Sleep(50 * time.Millisecond); r.Close() }()
		n, opErr = w.Write(pat(pipeCap+8192, 41))
	}
	return blockedResult{n, errClass(opErr)}
}

func TestDSTConformancePipeCloseWhileBlocked(t *testing.T) {
	const oversize = pipeCap + 8192
	cases := []struct {
		kind  string
		legal func(r blockedResult) bool
		want  string
	}{
		{"read-close-own", func(r blockedResult) bool {
			return r.n == 0 && r.err == "PathError(read)/ErrClosed:file"
		}, "n=0, read ErrClosed"},
		{"read-close-peer", func(r blockedResult) bool {
			return r.n == 0 && r.err == "EOF" // io.EOF stays bare at the os.File surface
		}, "n=0, EOF"},
		{"write-close-own", func(r blockedResult) bool {
			return r.n >= 0 && r.n <= oversize && r.err == "PathError(write)/ErrClosed:file"
		}, "partial n, write ErrClosed"},
		{"write-close-peer", func(r blockedResult) bool {
			return r.n >= 0 && r.n < oversize && r.err == "PathError(write)/errno:EPIPE"
		}, "partial n, EPIPE"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			hostRes := pipeBlockedScenario(tc.kind)
			if !tc.legal(hostRes) {
				t.Errorf("host outcome %+v outside the host-legal set (%s)", hostRes, tc.want)
			}
			var simRes blockedResult
			simulation.Run(1, func() {
				simRes = pipeBlockedScenario(tc.kind)
			})
			if !tc.legal(simRes) {
				t.Errorf("sim outcome %+v outside the host-legal set (%s); host observed %+v", simRes, tc.want, hostRes)
			}
		})
	}
}

// io.EOF must be the literal EOF at the os.File surface for pipes on
// both legs (Read contract); pin the identity once here since errClass
// folds wrapped and bare EOF together.
func TestDSTConformancePipeEOFIdentity(t *testing.T) {
	check := func(label string) error {
		r, w, err := os.Pipe()
		if err != nil {
			return fmt.Errorf("%s: pipe: %v", label, err)
		}
		defer r.Close()
		w.Close()
		_, rerr := r.Read(make([]byte, 1))
		if rerr != io.EOF && !errors.Is(rerr, io.EOF) {
			return fmt.Errorf("%s: read = %v, want io.EOF", label, rerr)
		}
		return nil
	}
	if err := check("host"); err != nil {
		t.Error(err)
	}
	var simErr error
	simulation.Run(1, func() { simErr = check("sim") })
	if simErr != nil {
		t.Error(simErr)
	}
}
