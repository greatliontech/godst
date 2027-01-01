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
	"math/rand/v2"
	"os"
	"slices"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
)

const (
	modelPipeCap     = 65536
	modelPipeBuf     = 4096
	modelFDCloexec   = 1
	modelFDupCloexec = 0x406
	modelFOfdGetlk   = 36
	modelFOfdSetlk   = 37
)

func genOneOf[T any](rng *rand.Rand, gens ...func(*rand.Rand) T) T {
	return gens[rng.IntN(len(gens))](rng)
}

// genCrossoverPayloadSize pairs small everyday buffers with PIPE_BUF (4096)
// and full-ring (65536) crossover sizes without clustering exclusively at small lengths.
func genCrossoverPayloadSize(rng *rand.Rand) int {
	return genOneOf(rng,
		func(r *rand.Rand) int { return r.IntN(65) },
		func(r *rand.Rand) int { return modelPipeBuf - 8 + r.IntN(32) },
		func(r *rand.Rand) int { return modelPipeBuf + 1 + r.IntN(16384) },
	)
}

type modelStream struct {
	isFIFO  bool
	path    string
	aliases []string
	buf     []byte
	readers int
	writers int
	flockBy *modelStreamDesc
	ofdExcl *modelStreamDesc
}

type modelStreamDesc struct {
	stream   *modelStream
	canRead  bool
	canWrite bool
	opath    bool
	nonblock bool
	app      bool
	noatime  bool
	openRefs int
}

type modelStreamHandle struct {
	fd                int
	file              *os.File
	desc              *modelStreamDesc
	cloexec           bool
	pollable          bool
	clearNonblockOnFd bool
}

type streamModelState struct {
	t       *testing.T
	seed    uint64
	rng     *rand.Rand
	streams []*modelStream
	handles []*modelStreamHandle
	seqByte byte
}

func (ms *streamModelState) nextPayload(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		ms.seqByte++
		out[i] = ms.seqByte
	}
	return out
}

func (ms *streamModelState) closeHandleAt(idx int) {
	h := ms.handles[idx]
	ms.handles = slices.Delete(ms.handles, idx, idx+1)
	if h.file != nil {
		if err := h.file.Close(); err != nil {
			ms.t.Fatalf("seed %d File.Close: %v", ms.seed, err)
		}
	} else {
		if err := syscall.Close(h.fd); err != nil {
			ms.t.Fatalf("seed %d syscall.Close(%d): %v", ms.seed, h.fd, err)
		}
	}
	d := h.desc
	d.openRefs--
	if d.openRefs < 0 {
		ms.t.Fatalf("seed %d negative openRefs on desc", ms.seed)
	}
	if d.openRefs == 0 {
		st := d.stream
		if st.flockBy == d {
			st.flockBy = nil
		}
		if st.ofdExcl == d {
			st.ofdExcl = nil
		}
		if !d.opath {
			if d.canRead {
				st.readers--
			}
			if d.canWrite {
				st.writers--
			}
			if st.readers == 0 && st.writers == 0 {
				st.buf = nil
			}
		}
	}
}

func (ms *streamModelState) stepMintAnonPipe() {
	useRaw := genOneOf(ms.rng,
		func(*rand.Rand) bool { return false },
		func(*rand.Rand) bool { return true },
	)
	st := &modelStream{readers: 1, writers: 1}
	ms.streams = append(ms.streams, st)
	if !useRaw {
		r, w, err := os.Pipe()
		if err != nil {
			ms.t.Fatalf("seed %d os.Pipe: %v", ms.seed, err)
		}
		dr := &modelStreamDesc{stream: st, canRead: true, nonblock: true, openRefs: 1}
		dw := &modelStreamDesc{stream: st, canWrite: true, nonblock: true, openRefs: 1}
		ms.handles = append(ms.handles,
			&modelStreamHandle{fd: -1, file: r, desc: dr, cloexec: true, pollable: true, clearNonblockOnFd: true},
			&modelStreamHandle{fd: -1, file: w, desc: dw, cloexec: true, pollable: true, clearNonblockOnFd: true},
		)
		return
	}
	clo := ms.rng.IntN(2) == 0
	nb := ms.rng.IntN(2) == 0
	flags := 0
	if clo {
		flags |= syscall.O_CLOEXEC
	}
	if nb {
		flags |= syscall.O_NONBLOCK
	}
	var fds [2]int
	if err := syscall.Pipe2(fds[:], flags); err != nil {
		ms.t.Fatalf("seed %d Pipe2(%#x): %v", ms.seed, flags, err)
	}
	dr := &modelStreamDesc{stream: st, canRead: true, nonblock: nb, openRefs: 1}
	dw := &modelStreamDesc{stream: st, canWrite: true, nonblock: nb, openRefs: 1}
	ms.handles = append(ms.handles,
		&modelStreamHandle{fd: fds[0], desc: dr, cloexec: clo},
		&modelStreamHandle{fd: fds[1], desc: dw, cloexec: clo},
	)
}

func (ms *streamModelState) stepOpenFIFO() {
	var fifos []*modelStream
	for _, s := range ms.streams {
		if s.isFIFO {
			fifos = append(fifos, s)
		}
	}
	st := fifos[ms.rng.IntN(len(fifos))]
	name := st.aliases[ms.rng.IntN(len(st.aliases))]
	modeSel := ms.rng.IntN(4)
	useOSFile := ms.rng.IntN(2) == 0

	switch modeSel {
	case 0: // O_RDONLY | O_NONBLOCK
		d := &modelStreamDesc{stream: st, canRead: true, nonblock: true, openRefs: 1}
		if useOSFile {
			f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				ms.t.Fatalf("seed %d OpenFile(RO|NB): %v", ms.seed, err)
			}
			st.readers++
			ms.handles = append(ms.handles, &modelStreamHandle{fd: -1, file: f, desc: d, cloexec: true, pollable: true})
		} else {
			fd, err := rawOpenatCall(testATFdCwd, mustCStr(name), syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
			if err != nil {
				ms.t.Fatalf("seed %d openat(RO|NB): %v", ms.seed, err)
			}
			st.readers++
			ms.handles = append(ms.handles, &modelStreamHandle{fd: fd, desc: d, cloexec: true})
		}
	case 1: // O_WRONLY | O_NONBLOCK (checks ENXIO <==> st.readers == 0)
		if useOSFile {
			f, err := os.OpenFile(name, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if st.readers == 0 {
				if !errors.Is(err, syscall.ENXIO) {
					ms.t.Fatalf("seed %d OpenFile(WO|NB) with 0 readers = %v, want ENXIO", ms.seed, err)
				}
				return
			}
			if err != nil {
				ms.t.Fatalf("seed %d OpenFile(WO|NB) with %d readers: %v", ms.seed, st.readers, err)
			}
			st.writers++
			d := &modelStreamDesc{stream: st, canWrite: true, nonblock: true, openRefs: 1}
			ms.handles = append(ms.handles, &modelStreamHandle{fd: -1, file: f, desc: d, cloexec: true, pollable: true})
		} else {
			fd, err := rawOpenat2Call(testATFdCwd, name, testOpenHow{Flags: syscall.O_WRONLY | syscall.O_NONBLOCK})
			if st.readers == 0 {
				if !errors.Is(err, syscall.ENXIO) {
					ms.t.Fatalf("seed %d openat2(WO|NB) with 0 readers = %v, want ENXIO", ms.seed, err)
				}
				return
			}
			if err != nil {
				ms.t.Fatalf("seed %d openat2(WO|NB) with %d readers: %v", ms.seed, st.readers, err)
			}
			st.writers++
			d := &modelStreamDesc{stream: st, canWrite: true, nonblock: true, openRefs: 1}
			ms.handles = append(ms.handles, &modelStreamHandle{fd: fd, desc: d})
		}
	case 2: // O_RDWR (no ENXIO even with 0 peers)
		callerNB := ms.rng.IntN(2) == 0
		flag := os.O_RDWR
		if callerNB {
			flag |= syscall.O_NONBLOCK
		}
		f, err := os.OpenFile(name, flag, 0)
		if err != nil {
			ms.t.Fatalf("seed %d OpenFile(O_RDWR): %v", ms.seed, err)
		}
		st.readers++
		st.writers++
		d := &modelStreamDesc{stream: st, canRead: true, canWrite: true, nonblock: true, openRefs: 1}
		ms.handles = append(ms.handles, &modelStreamHandle{
			fd: -1, file: f, desc: d, cloexec: true, pollable: true, clearNonblockOnFd: !callerNB,
		})
	default: // O_PATH
		fd, err := rawOpenatCall(testATFdCwd, mustCStr(name), testOPath|syscall.O_CLOEXEC, 0)
		if err != nil {
			ms.t.Fatalf("seed %d openat(O_PATH): %v", ms.seed, err)
		}
		d := &modelStreamDesc{stream: st, opath: true, openRefs: 1}
		ms.handles = append(ms.handles, &modelStreamHandle{fd: fd, desc: d, cloexec: true})
	}
}

func (ms *streamModelState) materializeFD(h *modelStreamHandle) int {
	if h.file == nil {
		return h.fd
	}
	vfd := int(h.file.Fd())
	if h.clearNonblockOnFd {
		h.desc.nonblock = false
		h.clearNonblockOnFd = false
	}
	return vfd
}

func (ms *streamModelState) stepDupOrNewFile() {
	src := ms.handles[ms.rng.IntN(len(ms.handles))]
	srcFD := ms.materializeFD(src)
	kind := ms.rng.IntN(3)
	var newFD int
	var clo bool
	switch kind {
	case 0:
		var err error
		newFD, err = rawDupCall(srcFD)
		if err != nil {
			ms.t.Fatalf("seed %d Dup(%d): %v", ms.seed, srcFD, err)
		}
		clo = false
	case 1:
		var err error
		newFD, err = rawFcntlCall(srcFD, modelFDupCloexec, testVirtualFDBase+10)
		if err != nil {
			ms.t.Fatalf("seed %d F_DUPFD_CLOEXEC(%d): %v", ms.seed, srcFD, err)
		}
		clo = true
	default:
		var err error
		newFD, err = rawDupCall(srcFD)
		if err != nil {
			ms.t.Fatalf("seed %d Dup for NewFile: %v", ms.seed, err)
		}
		src.desc.openRefs++
		nf := os.NewFile(uintptr(newFD), "adopted")
		wantPollable := !src.desc.opath && src.desc.nonblock
		dlErr := nf.SetReadDeadline(time.Time{})
		if wantPollable && dlErr != nil {
			ms.t.Fatalf("seed %d pollable NewFile SetReadDeadline = %v, want nil", ms.seed, dlErr)
		}
		if !wantPollable && !errors.Is(dlErr, os.ErrNoDeadline) {
			ms.t.Fatalf("seed %d non-pollable NewFile SetReadDeadline = %v, want ErrNoDeadline", ms.seed, dlErr)
		}
		ms.handles = append(ms.handles, &modelStreamHandle{
			fd: -1, file: nf, desc: src.desc, cloexec: false, pollable: wantPollable,
		})
		return
	}
	src.desc.openRefs++
	gotClo, err := rawFcntlCall(newFD, syscall.F_GETFD, 0)
	if err != nil || (gotClo == modelFDCloexec) != clo {
		ms.t.Fatalf("seed %d F_GETFD(%d) = (%d, %v), want cloexec=%v", ms.seed, newFD, gotClo, err, clo)
	}
	ms.handles = append(ms.handles, &modelStreamHandle{fd: newFD, desc: src.desc, cloexec: clo})
}

func (ms *streamModelState) stepSetStatusFlags() {
	h := ms.handles[ms.rng.IntN(len(ms.handles))]
	fd := ms.materializeFD(h)
	nb := ms.rng.IntN(2) == 0
	app := ms.rng.IntN(2) == 0
	noa := ms.rng.IntN(2) == 0
	arg := 0
	if nb {
		arg |= syscall.O_NONBLOCK
	}
	if app {
		arg |= syscall.O_APPEND
	}
	if noa {
		arg |= syscall.O_NOATIME
	}
	_, err := rawFcntlCall(fd, syscall.F_SETFL, arg)
	if h.desc.opath {
		if !errors.Is(err, syscall.EBADF) {
			ms.t.Fatalf("seed %d F_SETFL on O_PATH = %v, want EBADF", ms.seed, err)
		}
		return
	}
	if err != nil {
		ms.t.Fatalf("seed %d F_SETFL(%#x): %v", ms.seed, arg, err)
	}
	h.desc.nonblock = nb
	h.desc.app = app
	h.desc.noatime = noa

	// Verify immediate visibility on every sibling handle sharing h.desc.
	const mask = syscall.O_NONBLOCK | syscall.O_APPEND | syscall.O_NOATIME
	for _, sib := range ms.handles {
		if sib.desc != h.desc {
			continue
		}
		var fl int
		if sib.file != nil {
			rc, err := sib.file.SyscallConn()
			if err != nil {
				ms.t.Fatalf("seed %d SyscallConn: %v", ms.seed, err)
			}
			_ = rc.Control(func(raw uintptr) { fl, _ = rawFcntlCall(int(raw), syscall.F_GETFL, 0) })
		} else {
			fl, _ = rawFcntlCall(sib.fd, syscall.F_GETFL, 0)
		}
		if fl&mask != arg {
			ms.t.Fatalf("seed %d sibling F_GETFL&mask = %#x, want %#x", ms.seed, fl&mask, arg)
		}
	}
}

func (ms *streamModelState) stepWriteAndRead() {
	h := ms.handles[ms.rng.IntN(len(ms.handles))]
	d := h.desc
	st := d.stream
	doWrite := ms.rng.IntN(2) == 0

	if doWrite {
		sz := genCrossoverPayloadSize(ms.rng)
		free := modelPipeCap - len(st.buf)
		canBoundWithDeadline := h.file != nil && h.pollable && d.nonblock
		// Avoid blocking writes without O_NONBLOCK when space is insufficient and readers exist.
		if !d.opath && d.canWrite && !d.nonblock && st.readers > 0 && sz > 0 && sz > free {
			return
		}
		payload := ms.nextPayload(sz)
		var n int
		var err error
		if canBoundWithDeadline {
			_ = h.file.SetWriteDeadline(time.Now().Add(20 * time.Millisecond))
			n, err = h.file.Write(payload)
			_ = h.file.SetWriteDeadline(time.Time{})
		} else if h.file != nil {
			n, err = h.file.Write(payload)
		} else {
			n, err = syscall.Write(h.fd, payload)
			if n < 0 {
				n = 0
			}
		}

		switch {
		case d.opath || !d.canWrite:
			if !errors.Is(err, syscall.EBADF) {
				ms.t.Fatalf("seed %d write wrong-mode = (%d, %v), want EBADF", ms.seed, n, err)
			}
		case sz == 0:
			if err != nil || n != 0 {
				ms.t.Fatalf("seed %d 0-byte write = (%d, %v), want (0, nil)", ms.seed, n, err)
			}
		case st.readers == 0:
			if !errors.Is(err, syscall.EPIPE) || n != 0 {
				ms.t.Fatalf("seed %d readerless write = (%d, %v), want (0, EPIPE)", ms.seed, n, err)
			}
		case sz <= free:
			if err != nil || n != sz {
				ms.t.Fatalf("seed %d fitting write(%d, free=%d) = (%d, %v)", ms.seed, sz, free, n, err)
			}
			st.buf = append(st.buf, payload...)
		case canBoundWithDeadline:
			// Pollable *os.File loops until write completes or deadline fires:
			// <= PIPE_BUF is atomic (0 bytes on deadline), > PIPE_BUF transfers free bytes then hits deadline.
			wantN := 0
			if sz > modelPipeBuf {
				wantN = free
			}
			if !errors.Is(err, os.ErrDeadlineExceeded) || n != wantN {
				ms.t.Fatalf("seed %d deadline write(sz=%d, free=%d) = (%d, %v), want (%d, ErrDeadlineExceeded)", ms.seed, sz, free, n, err, wantN)
			}
			st.buf = append(st.buf, payload[:n]...)
		default:
			// Nonblocking single raw syscall vs non-pollable *os.File:
			// <= PIPE_BUF or free == 0 -> EAGAIN (n=0).
			// > PIPE_BUF with free > 0 -> raw syscall.Write returns (free, nil), whereas
			// non-pollable (*os.File).Write transfers free bytes on iteration 1 and hits EAGAIN on iteration 2!
			if sz <= modelPipeBuf || free == 0 {
				if !errors.Is(err, syscall.EAGAIN) || n != 0 {
					ms.t.Fatalf("seed %d nonblock atomic write(sz=%d, free=%d) = (%d, %v), want (0, EAGAIN)", ms.seed, sz, free, n, err)
				}
			} else if h.file != nil {
				if !errors.Is(err, syscall.EAGAIN) || n != free {
					ms.t.Fatalf("seed %d non-pollable File partial write(sz=%d, free=%d) = (%d, %v), want (%d, EAGAIN)", ms.seed, sz, free, n, err, free)
				}
				st.buf = append(st.buf, payload[:n]...)
			} else {
				if err != nil || n != free {
					ms.t.Fatalf("seed %d nonblock raw partial write(sz=%d, free=%d) = (%d, %v), want (%d, nil)", ms.seed, sz, free, n, err, free)
				}
				st.buf = append(st.buf, payload[:n]...)
			}
		}
		return
	}

	// Read arm.
	sz := genCrossoverPayloadSize(ms.rng)
	canBoundWithDeadline := h.file != nil && h.pollable && d.nonblock
	if !d.opath && d.canRead && !d.nonblock && len(st.buf) == 0 && st.writers > 0 && sz > 0 {
		return
	}
	buf := make([]byte, sz)
	var n int
	var err error
	if canBoundWithDeadline {
		_ = h.file.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		n, err = h.file.Read(buf)
		_ = h.file.SetReadDeadline(time.Time{})
	} else if h.file != nil {
		n, err = h.file.Read(buf)
	} else {
		n, err = syscall.Read(h.fd, buf)
		if n < 0 {
			n = 0
		}
	}

	switch {
	case d.opath || !d.canRead:
		if !errors.Is(err, syscall.EBADF) {
			ms.t.Fatalf("seed %d read wrong-mode = (%d, %v), want EBADF", ms.seed, n, err)
		}
	case sz == 0:
		if err != nil || n != 0 {
			ms.t.Fatalf("seed %d 0-byte read = (%d, %v), want (0, nil)", ms.seed, n, err)
		}
	case len(st.buf) > 0:
		wantN := min(sz, len(st.buf))
		if err != nil || n != wantN || !bytes.Equal(buf[:n], st.buf[:wantN]) {
			ms.t.Fatalf("seed %d read data mismatch: n=%d want=%d err=%v", ms.seed, n, wantN, err)
		}
		st.buf = st.buf[wantN:]
	case st.writers == 0:
		if h.file != nil {
			if err != io.EOF || n != 0 {
				ms.t.Fatalf("seed %d File EOF read = (%d, %v), want (0, io.EOF)", ms.seed, n, err)
			}
		} else if err != nil || n != 0 {
			ms.t.Fatalf("seed %d raw EOF read = (%d, %v), want (0, nil)", ms.seed, n, err)
		}
	case canBoundWithDeadline:
		if !errors.Is(err, os.ErrDeadlineExceeded) || n != 0 {
			ms.t.Fatalf("seed %d pollable empty read = (%d, %v), want (0, ErrDeadlineExceeded)", ms.seed, n, err)
		}
	default:
		if !errors.Is(err, syscall.EAGAIN) || n != 0 {
			ms.t.Fatalf("seed %d nonblock empty read = (%d, %v), want (0, EAGAIN)", ms.seed, n, err)
		}
	}
}

func (ms *streamModelState) stepLocks() {
	h := ms.handles[ms.rng.IntN(len(ms.handles))]
	fd := ms.materializeFD(h)
	d := h.desc
	st := d.stream

	if ms.rng.IntN(2) == 0 {
		// BSD Flock exclusive acquire/unlock check.
		if st.flockBy == d && ms.rng.IntN(2) == 0 {
			if err := syscall.Flock(fd, syscall.LOCK_UN); err != nil {
				ms.t.Fatalf("seed %d Flock(LOCK_UN): %v", ms.seed, err)
			}
			st.flockBy = nil
			return
		}
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case d.opath:
			if !errors.Is(err, syscall.EBADF) {
				ms.t.Fatalf("seed %d Flock(O_PATH) = %v, want EBADF", ms.seed, err)
			}
		case st.flockBy == nil || st.flockBy == d:
			if err != nil {
				ms.t.Fatalf("seed %d Flock(LOCK_EX|LOCK_NB) = %v, want nil", ms.seed, err)
			}
			st.flockBy = d
		default:
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				ms.t.Fatalf("seed %d contended Flock = %v, want EWOULDBLOCK", ms.seed, err)
			}
		}
		return
	}

	// OFD byte-range lock [0, 32) check.
	if st.ofdExcl == d && ms.rng.IntN(2) == 0 {
		err := syscall.FcntlFlock(uintptr(fd), modelFOfdSetlk, &syscall.Flock_t{Type: syscall.F_UNLCK, Start: 0, Len: 32})
		if err != nil {
			ms.t.Fatalf("seed %d OFD unlock: %v", ms.seed, err)
		}
		st.ofdExcl = nil
		return
	}
	lkType := int16(syscall.F_WRLCK)
	if !d.canWrite && d.canRead && ms.rng.IntN(2) == 0 {
		// Exercise EBADF when requesting F_WRLCK on read-only stream vs F_RDLCK.
		lkType = syscall.F_WRLCK
	} else if !d.canWrite {
		lkType = syscall.F_RDLCK
	}
	err := syscall.FcntlFlock(uintptr(fd), modelFOfdSetlk, &syscall.Flock_t{Type: lkType, Start: 0, Len: 32})
	switch {
	case d.opath || (lkType == syscall.F_WRLCK && !d.canWrite) || (lkType == syscall.F_RDLCK && !d.canRead):
		if !errors.Is(err, syscall.EBADF) {
			ms.t.Fatalf("seed %d OFD lock mode mismatch = %v, want EBADF", ms.seed, err)
		}
	case st.ofdExcl == nil || st.ofdExcl == d:
		if err != nil {
			ms.t.Fatalf("seed %d OFD setlk = %v, want nil", ms.seed, err)
		}
		if lkType == syscall.F_WRLCK {
			st.ofdExcl = d
		}
	default:
		if !errors.Is(err, syscall.EAGAIN) {
			ms.t.Fatalf("seed %d contended OFD setlk = %v, want EAGAIN", ms.seed, err)
		}
	}
}

func TestDSTFIFOPipeSharedDescriptionStateMachineModel(t *testing.T) {
	for seed := uint64(1); seed <= 8; seed++ {
		simulation.Run(seed, func() {
			simulation.Host("h", func() {
				ms := &streamModelState{
					t:    t,
					seed: seed,
					rng:  rand.New(rand.NewPCG(seed, 0xF1F091BE)),
				}
				if err := os.MkdirAll("/tmp/model", 0o755); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				for i := range 2 {
					p := fmt.Sprintf("/tmp/model/fifo_%d", i)
					hp := fmt.Sprintf("/tmp/model/fifo_%d_ln", i)
					if err := syscall.Mknod(p, syscall.S_IFIFO|0o600, 0); err != nil {
						t.Fatalf("Mknod %s: %v", p, err)
					}
					if err := os.Link(p, hp); err != nil {
						t.Fatalf("Link %s: %v", hp, err)
					}
					ms.streams = append(ms.streams, &modelStream{
						isFIFO:  true,
						path:    p,
						aliases: []string{p, hp},
					})
				}

				for step := 0; step < 180; step++ {
					if len(ms.handles) == 0 {
						if ms.rng.IntN(2) == 0 {
							ms.stepMintAnonPipe()
						} else {
							ms.stepOpenFIFO()
						}
						continue
					}
					if len(ms.handles) > 22 {
						ms.closeHandleAt(ms.rng.IntN(len(ms.handles)))
						continue
					}
					switch ms.rng.IntN(7) {
					case 0:
						ms.stepMintAnonPipe()
					case 1:
						ms.stepOpenFIFO()
					case 2:
						ms.stepDupOrNewFile()
					case 3:
						ms.stepSetStatusFlags()
					case 4, 5:
						ms.stepWriteAndRead()
					case 6:
						if ms.rng.IntN(2) == 0 {
							ms.stepLocks()
						} else {
							ms.closeHandleAt(ms.rng.IntN(len(ms.handles)))
						}
					}
				}

				for len(ms.handles) > 0 {
					ms.closeHandleAt(len(ms.handles) - 1)
				}
			})
		})
	}

	// Deterministic pin of the non-pollable (*os.File).Write + later F_SETFL(O_NONBLOCK)
	// > PIPE_BUF partial-transfer EAGAIN regime versus raw single-syscall (free, nil).
	simulation.Run(99, func() {
		simulation.Host("h", func() {
			var p [2]int
			if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
				t.Fatal(err)
			}
			nfW := os.NewFile(uintptr(p[1]), "nonpoll-partial-w")
			defer nfW.Close()
			defer syscall.Close(p[0])
			if _, err := rawFcntlCall(p[1], syscall.F_SETFL, syscall.O_NONBLOCK); err != nil {
				t.Fatal(err)
			}
			if _, err := syscall.Write(p[1], make([]byte, modelPipeCap-5000)); err != nil {
				t.Fatal(err)
			}
			n, err := nfW.Write(make([]byte, 8192))
			if n != 5000 || !errors.Is(err, syscall.EAGAIN) {
				t.Fatalf("non-pollable File partial >PIPE_BUF write = (%d, %v), want (5000, EAGAIN)", n, err)
			}
		})
	})
}
