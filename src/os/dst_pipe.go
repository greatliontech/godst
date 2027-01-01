// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"internal/filepathlite"
	"internal/poll"
	isync "internal/sync"
	"io"
	"syscall"
	"time"
	"unsafe"
)

// Under deterministic simulation, anonymous pipes created via os.Pipe,
// syscall.Pipe, syscall.Pipe2, or raw PIPE and PIPE2 traps and named VFS FIFOs
// (S_IFIFO) share one in-memory byte-stream kernel (dstPipe) and enroll their
// open ends (dstPipeEnd) as first-class shared open descriptions in the
// per-process [2^30, 2^30+2^20) virtual FD table. Blocking waits park on
// channels inside the synctest bubble and per-handle deadlines ride the virtual
// clock. No host file descriptor is ever allocated.

const (
	dstPipeCap           = 65536      // default Linux pipe capacity
	dstPipeBuf           = 4096       // Linux PIPE_BUF atomic write bound
	dstStatfsPipefsMagic = 0x50495045 // Linux PIPEFS_MAGIC
)

const dstPipefsDevMinorBase uint32 = 1 << 19

func dstPipefsDevMinor(host uint32) uint32 {
	return dstPipefsDevMinorBase + host + 1
}

var dstPipeIno struct {
	mu      isync.KernelMutex
	epoch   uint64
	nextIno uint64
}

// dstAllocPipeIno allocates a per-run synthetic pipefs inode number from a
// dedicated counter so pipe-only runs never instantiate dstFSDisk or perturb
// dstFS.nextIno.
func dstAllocPipeIno() uint64 {
	e := dstFSEpoch()
	dstPipeIno.mu.Lock()
	if dstPipeIno.epoch != e {
		dstPipeIno.epoch = e
		dstPipeIno.nextIno = 0
	}
	dstPipeIno.nextIno++
	ino := dstPipeIno.nextIno
	dstPipeIno.mu.Unlock()
	return ino
}

// dstPipe is the shared stream backing an anonymous pipe (node == nil) or an
// open named VFS S_IFIFO inode (node != nil). Stream state is guarded by mu,
// which sits at the top of the canonical lock hierarchy ahead of dstFS.mu.
type dstPipe struct {
	mu        isync.KernelMutex
	epoch     uint64
	host      uint32
	ino       uint64
	node      *dstFSNode
	buf       []byte
	gen       chan struct{}
	readers   int
	writers   int
	rgen      uint64
	wgen      uint64
	ioGen     uint64
	mode      FileMode
	ctime     time.Time
	openSync  uint64
	metaSync  uint64
	raceSync  uint64
	eofSync   uint64
	epipeSync uint64

	// Advisory locks for anonymous pipes, guarded by dstFS.mu. Named FIFOs use
	// node.flock and node.ofd under dstFS.mu.
	flock dstFlockState
	ofd   dstOFDState
}

// bump wakes every goroutine blocked on p's open, read, write, or timer state.
// Caller holds p.mu inside an active run.
func (p *dstPipe) bump() {
	close(p.gen)
	p.gen = make(chan struct{})
}

// bumpIO records a stream data or peer-count readiness transition and wakes
// blocked waiters. Control-only wakes such as SetDeadline timer updates and
// single-handle invalidations call bump directly so netpoll waiters do not see
// false readiness edges. Caller holds p.mu inside an active run.
func (p *dstPipe) bumpIO() {
	p.ioGen++
	p.bump()
}

func (p *dstPipe) recordMetaConflict(write bool) {
	if dstFSActive() && dstInSimBubble() && p.epoch == dstFSEpoch() {
		dstCoarseRecord(uintptr(unsafe.Pointer(p)), write)
	}
}

func (p *dstPipe) readMode() FileMode {
	p.recordMetaConflict(false)
	p.mu.Lock()
	if dstFSActive() && p.epoch == dstFSEpoch() {
		dstKernelRaceAcquire(unsafe.Pointer(&p.metaSync))
	}
	m := p.mode
	p.mu.Unlock()
	return m
}

func (p *dstPipe) statInfoVal(name string) dstFileInfo {
	p.recordMetaConflict(false)
	p.mu.Lock()
	if dstFSActive() && p.epoch == dstFSEpoch() {
		dstKernelRaceAcquire(unsafe.Pointer(&p.metaSync))
	}
	mode, ctime := p.mode, p.ctime
	p.mu.Unlock()
	return dstFileInfoValForAnonPipe(name, p, mode, ctime)
}

func (p *dstPipe) chmod(mode FileMode) {
	p.recordMetaConflict(true)
	p.mu.Lock()
	p.mode = p.mode&^dstFSModeMask | mode&dstFSModeMask
	if dstFSActive() && p.epoch == dstFSEpoch() {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&p.metaSync))
	}
	p.mu.Unlock()
}

func (p *dstPipe) chown(uid, gid int) syscall.Errno {
	p.recordMetaConflict(true)
	p.mu.Lock()
	cerr := dstCheckChownCred(dstSimUID, uid, gid)
	if cerr == 0 {
		p.mode = dstDropChownPrivBits(p.mode)
		if dstFSActive() && p.epoch == dstFSEpoch() {
			dstKernelRaceReleaseMerge(unsafe.Pointer(&p.metaSync))
		}
	}
	p.mu.Unlock()
	return cerr
}

func (p *dstPipe) chtimes(mtime time.Time) {
	if mtime.IsZero() {
		p.recordMetaConflict(true)
		return
	}
	p.setCtime(mtime)
}

func (p *dstPipe) setCtime(t time.Time) {
	p.recordMetaConflict(true)
	p.mu.Lock()
	p.ctime = t
	if dstFSActive() && p.epoch == dstFSEpoch() {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&p.metaSync))
	}
	p.mu.Unlock()
}

var _ dstOpenDesc = (*dstPipeEnd)(nil)

// dstPipeEnd is a refcounted shared open file description over a dstPipe.
// Per-*os.File poller registration, clear-on-Fd flag, and deadlines live on
// dstFileState so duplicated descriptors and os.NewFile handles share the
// underlying stream description and status flags cleanly.
type dstPipeEnd struct {
	p            *dstPipe
	mnt          *dstVFSMount
	dentry       *dstFSDentry
	mntReleased  bool
	openRefs     int
	openSeq      uint64
	procRefs     map[uint32]int
	refs         int
	canRead      bool
	canWrite     bool
	opath        bool
	openFlags    int
	app          bool
	nonblock     bool
	noatime      bool
	closed       bool
	countsActive bool
	closeSync    uint64
}

func dstBuildAnonPipeEndsLocked(host, proc uint32, now time.Time, nonblock bool) (*dstPipeEnd, *dstPipeEnd) {
	epoch := dstFSEpoch()
	p := &dstPipe{
		epoch:   epoch,
		host:    host,
		ino:     dstAllocPipeIno(),
		gen:     make(chan struct{}),
		readers: 1,
		writers: 1,
		rgen:    1,
		wgen:    1,
		mode:    0o600,
		ctime:   now,
	}
	peR := &dstPipeEnd{
		p:            p,
		canRead:      true,
		openFlags:    O_RDONLY,
		nonblock:     nonblock,
		countsActive: true,
	}
	peW := &dstPipeEnd{
		p:            p,
		canWrite:     true,
		openFlags:    O_WRONLY,
		nonblock:     nonblock,
		countsActive: true,
	}
	_ = dstInitOpenBackendLocked(peR, host, proc)
	_ = dstInitOpenBackendLocked(peW, host, proc)
	return peR, peW
}

// dstNewPipe builds a simulated os.Pipe pair while a run is active, minting
// two O_CLOEXEC virtual descriptors and registering both *os.File handles as
// pollable with clearNonblockOnFd set.
func dstNewPipe() (r, w *File, err error, handled bool) {
	if !dstFSActive() {
		return nil, nil, nil, false
	}
	host, proc := dstFSCurrentNode()
	dstCoarseDep(dstCoarseProcFDTableIDFor(host, proc), true)
	rfd, errno := dstReserveProcFD(true)
	if errno != 0 {
		return nil, nil, NewSyscallError("pipe2", errno), true
	}
	wfd, errno := dstReserveProcFD(true)
	if errno != 0 {
		dstAbortReservedProcFD(rfd)
		return nil, nil, NewSyscallError("pipe2", errno), true
	}
	now := time.Now()
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	epoch := dstFSEpoch()
	peR, peW := dstBuildAnonPipeEndsLocked(host, proc, now, true)
	rf := &File{&file{name: "|0"}}
	wf := &File{&file{name: "|1"}}
	rState := dstRegisterFileState(rf.file, dstFileState{
		backend:           peR,
		name:              "|0",
		epoch:             epoch,
		openerHost:        host,
		openerProc:        proc,
		primaryFD:         rfd,
		pollable:          true,
		clearNonblockOnFd: true,
	})
	wState := dstRegisterFileState(wf.file, dstFileState{
		backend:           peW,
		name:              "|1",
		epoch:             epoch,
		openerHost:        host,
		openerProc:        proc,
		primaryFD:         wfd,
		pollable:          true,
		clearNonblockOnFd: true,
	})
	dstCommitReservedDesc(rfd, peR, rState)
	dstCommitReservedDesc(wfd, peW, wState)
	return rf, wf, nil, true
}

// dstSysPipe2 implements split-safe SYS_PIPE and SYS_PIPE2 inside a bubble,
// minting two virtual FDs in the calling process's FD table without creating
// *os.File wrappers.
func dstSysPipe2(flags int) (rfd, wfd int, err syscall.Errno, handled bool) {
	host, proc := dstFSCurrentNode()
	dstCoarseDep(dstCoarseProcFDTableIDFor(host, proc), true)
	cloexec := flags&syscall.O_CLOEXEC != 0
	nonblock := flags&syscall.O_NONBLOCK != 0
	rfd, errno := dstReserveProcFD(cloexec)
	if errno != 0 {
		return -1, -1, errno, true
	}
	wfd, errno = dstReserveProcFD(cloexec)
	if errno != 0 {
		dstAbortReservedProcFD(rfd)
		return -1, -1, errno, true
	}
	now := time.Now()
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	peR, peW := dstBuildAnonPipeEndsLocked(host, proc, now, nonblock)
	dstCommitReservedDesc(rfd, peR, nil)
	dstCommitReservedDesc(wfd, peW, nil)
	return rfd, wfd, 0, true
}

// dstFinishPipeOpen performs Linux fs/fifo.c fifo_open validation, active
// reader/writer counting, and blocking reader/writer rendezvous after dstFS.mu
// has been released.
func dstFinishPipeOpen(pe *dstPipeEnd, effFlag int) error {
	p := pe.p
	if dstFSActive() && dstInSimBubble() {
		dstCoarseRecord(uintptr(unsafe.Pointer(p)), true)
	}
	p.mu.Lock()
	if p.node == nil {
		dstKernelRaceAcquire(unsafe.Pointer(&p.metaSync))
		rawAcc := effFlag & 0x3
		var wantPerm FileMode
		if rawAcc != O_WRONLY {
			wantPerm |= dstPermRead
		}
		if rawAcc != O_RDONLY || effFlag&O_TRUNC != 0 {
			wantPerm |= dstPermWrite
		}
		if p.mode&wantPerm != wantPerm {
			p.mu.Unlock()
			return syscall.EACCES
		}
		if rawAcc == 0x3 || effFlag&syscall.O_DIRECT != 0 {
			p.mu.Unlock()
			return syscall.EINVAL
		}
	} else if pe.canWrite && !pe.canRead && pe.nonblock && p.readers == 0 {
		dstKernelRaceAcquire(unsafe.Pointer(&p.epipeSync))
		dstKernelRaceAcquire(unsafe.Pointer(&p.openSync))
		p.mu.Unlock()
		return syscall.ENXIO
	}

	startRGen := p.rgen
	startWGen := p.wgen
	pe.countsActive = true
	if pe.canRead {
		p.readers++
		p.rgen++
	}
	if pe.canWrite {
		p.writers++
		p.wgen++
	}
	dstKernelRaceReleaseMerge(unsafe.Pointer(&p.openSync))
	p.bumpIO()

	if p.node != nil && !pe.nonblock {
		needWriter := pe.canRead && !pe.canWrite
		needReader := pe.canWrite && !pe.canRead
		for (needWriter && p.writers == 0 && p.wgen == startWGen) ||
			(needReader && p.readers == 0 && p.rgen == startRGen) {
			gen := p.gen
			p.mu.Unlock()
			<-gen
			if dstFSActive() && dstInSimBubble() {
				dstCoarseDep(uintptr(unsafe.Pointer(p)), true)
			}
			p.mu.Lock()
		}
	}
	dstKernelRaceAcquire(unsafe.Pointer(&p.openSync))
	p.mu.Unlock()
	return nil
}

// wakeHandleClose broadcasts on p.gen when a per-*os.File handle or virtual FD
// slot closes while shared references or RawConn pins still keep pe open.
// Callers invoke this after releasing dstFDRegistry.mu inside an active run.
func (e *dstPipeEnd) wakeHandleClose() {
	p := e.p
	p.mu.Lock()
	if dstFSActive() && p.epoch == dstFSEpoch() {
		p.bump()
	}
	p.mu.Unlock()
}

func (e *dstPipeEnd) enter() error {
	e.p.mu.Lock()
	if e.closed || !dstFSActive() || e.p.epoch != dstFSEpoch() {
		if e.closed && dstFSActive() && e.p.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&e.closeSync))
		}
		e.p.mu.Unlock()
		return poll.ErrFileClosing
	}
	return nil
}

func (e *dstPipeEnd) enterForState(s *dstFileState) error {
	if err := s.pipeHandleErr(); err != nil {
		return err
	}
	return e.enter()
}

func (e *dstPipeEnd) ownClosedLocked() bool {
	if e.closed {
		if dstFSActive() && e.p.epoch == dstFSEpoch() {
			dstKernelRaceAcquire(unsafe.Pointer(&e.closeSync))
		}
		return true
	}
	return false
}

func (e *dstPipeEnd) checkMountConnectedLocked() syscall.Errno {
	if e.mnt == nil || e.mnt.sb == nil || e.mnt.sb.backend == nil {
		return 0
	}
	dstFS.mu.Lock()
	errno := e.mnt.checkConnectedLocked(false)
	dstFS.mu.Unlock()
	return errno
}

func (e *dstPipeEnd) enterConnected() error {
	if err := e.enter(); err != nil {
		return err
	}
	if cerr := e.checkMountConnectedLocked(); cerr != 0 {
		e.p.mu.Unlock()
		return cerr
	}
	return nil
}

func (e *dstPipeEnd) diskDelay() {
	if e.p.node == nil {
		return
	}
	dstKernelSectionEnter()
	if !dstDiskSlow.Load() {
		dstKernelSectionExit()
		return
	}
	e.p.mu.Lock()
	var lat int64
	if !e.opath && !e.closed && dstFSActive() && e.p.epoch == dstFSEpoch() && e.p.node != nil && !e.p.node.isEphemeralSB() && e.p.node.disk != nil {
		lat = e.p.node.disk.latency.Load()
	}
	e.p.mu.Unlock()
	dstKernelSectionExit()
	if lat > 0 {
		time.Sleep(time.Duration(lat))
	}
}

func (e *dstPipeEnd) touchNamedFIFOModTimeLocked() {
	if e.p.node == nil {
		return
	}
	dstFS.mu.Lock()
	if dstFS.disks != nil && e.p.epoch == dstFSEpoch() && e.mnt != nil && e.mnt.checkWriteLocked() == 0 {
		e.p.node.touchModTimeLocked()
	}
	dstFS.mu.Unlock()
}

func (e *dstPipeEnd) stateDeadlineLocked(s *dstFileState, read bool) time.Time {
	if read {
		return s.rd
	}
	return s.wd
}

func (e *dstPipeEnd) stateDeadlineExpiredLocked(s *dstFileState, read bool) bool {
	d := e.stateDeadlineLocked(s, read)
	return !d.IsZero() && !time.Now().Before(d)
}

func (e *dstPipeEnd) netpollReadyLocked(read bool, needWriteSpace int) bool {
	if read {
		return len(e.p.buf) > 0 || e.p.writers == 0
	}
	return dstPipeCap-len(e.p.buf) >= needWriteSpace || e.p.readers == 0
}

func (e *dstPipeEnd) netpollWaitLocked(s *dstFileState, read bool, prevIOGen uint64, needWriteSpace int) error {
	p := e.p
	for {
		if e.stateDeadlineExpiredLocked(s, read) {
			return poll.ErrDeadlineExceeded
		}
		if (p.ioGen != prevIOGen && e.netpollReadyLocked(read, needWriteSpace)) || e.checkMountConnectedLocked() != 0 {
			return nil
		}
		gen := p.gen
		d := e.stateDeadlineLocked(s, read)
		p.mu.Unlock()
		if d.IsZero() {
			<-gen
		} else {
			t := time.NewTimer(time.Until(d))
			select {
			case <-gen:
			case <-t.C:
			}
			t.Stop()
		}
		hErr := s.pipeHandleErr()
		p.mu.Lock()
		if hErr != nil {
			return hErr
		}
	}
}

func (e *dstPipeEnd) waitForStateLocked(s *dstFileState, read, useDeadline bool, needWriteSpace int) error {
	p := e.p
	if !useDeadline {
		gen := p.gen
		p.mu.Unlock()
		<-gen
		hErr := s.pipeHandleErr()
		p.mu.Lock()
		return hErr
	}
	return e.netpollWaitLocked(s, read, p.ioGen, needWriteSpace)
}

func (e *dstPipeEnd) rawPrepareForState(s *dstFileState, read bool) (uint64, error) {
	if dstFSActive() && dstInSimBubble() {
		dstCoarseDep(uintptr(unsafe.Pointer(&s.closeSync)), false)
		dstCoarseRecord(uintptr(unsafe.Pointer(e)), false)
		if read {
			dstCoarseRecord(uintptr(unsafe.Pointer(&s.rd)), false)
		} else {
			dstCoarseRecord(uintptr(unsafe.Pointer(&s.wd)), false)
		}
	}
	if err := e.enterForState(s); err != nil {
		return 0, err
	}
	if e.stateDeadlineExpiredLocked(s, read) {
		e.p.mu.Unlock()
		return 0, poll.ErrDeadlineExceeded
	}
	ioGen := e.p.ioGen
	e.p.mu.Unlock()
	return ioGen, nil
}

func (e *dstPipeEnd) rawWaitIOGenForState(s *dstFileState, read bool, prevIOGen uint64) error {
	if err := e.enterForState(s); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	return e.netpollWaitLocked(s, read, prevIOGen, 1)
}

func (e *dstPipeEnd) coarseStateStep(s *dstFileState, pipeWrite, afterDep bool) {
	if !dstFSActive() || !dstInSimBubble() {
		return
	}
	id := uintptr(unsafe.Pointer(e.p))
	if afterDep {
		dstCoarseRecord(id, pipeWrite)
	} else {
		dstCoarseDep(id, pipeWrite)
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(e)), false)
	if s != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(&s.closeSync)), false)
	}
}

func (e *dstPipeEnd) peekOrReadStreamForState(s *dstFileState, maxBytes int, peekOnly, forceNonblock, afterDep bool) (kbuf []byte, err error) {
	p := e.p
	if !afterDep {
		e.coarseStateStep(s, true, false)
	}
	if s != nil && s.pollable && dstFSActive() && dstInSimBubble() {
		dstCoarseRecord(uintptr(unsafe.Pointer(&s.rd)), false)
	}
	err = func() error {
		if err := e.enterForState(s); err != nil {
			return err
		}
		defer p.mu.Unlock()
		if errno := e.checkMountConnectedLocked(); errno != 0 {
			return errno
		}
		if s != nil && !peekOnly && maxBytes == 0 {
			return nil
		}
		effNonblock := e.nonblock || forceNonblock
		first := true
		for {
			if !first {
				if e.ownClosedLocked() {
					return poll.ErrFileClosing
				}
				if errno := e.checkMountConnectedLocked(); errno != 0 {
					return errno
				}
			}
			if s != nil && s.pollable && (first || effNonblock) && e.stateDeadlineExpiredLocked(s, true) {
				return poll.ErrDeadlineExceeded
			}
			if first {
				first = false
				if e.opath || !e.canRead {
					return syscall.EBADF
				}
			}
			if len(p.buf) > 0 {
				if peekOnly {
					return nil
				}
				take := min(maxBytes, len(p.buf))
				kbuf = make([]byte, take)
				copy(kbuf, p.buf[:take])
				p.buf = p.buf[:copy(p.buf, p.buf[take:])]
				dstKernelRaceAcquire(unsafe.Pointer(&p.raceSync))
				p.bumpIO()
				return nil
			}
			if p.writers == 0 {
				dstKernelRaceAcquire(unsafe.Pointer(&p.raceSync))
				dstKernelRaceAcquire(unsafe.Pointer(&p.eofSync))
				dstKernelRaceAcquire(unsafe.Pointer(&p.openSync))
				return io.EOF
			}
			if effNonblock && (s == nil || !s.pollable) {
				return syscall.EAGAIN
			}
			if werr := e.waitForStateLocked(s, true, s != nil && s.pollable && effNonblock, 0); werr != nil {
				return werr
			}
		}
	}()
	return kbuf, err
}

func (e *dstPipeEnd) readForState(s *dstFileState, b []byte) (n int, err error) {
	kbuf, err := e.peekOrReadStreamForState(s, len(b), false, false, false)
	if len(kbuf) > 0 {
		n = copy(b, kbuf)
	}
	return n, err
}

func (e *dstPipeEnd) checkWriteLiveLocked(s *dstFileState) error {
	if errno := e.checkMountConnectedLocked(); errno != 0 {
		return errno
	}
	if s != nil && s.pollable && e.nonblock && e.stateDeadlineExpiredLocked(s, false) {
		return poll.ErrDeadlineExceeded
	}
	if e.p.readers == 0 {
		dstKernelRaceAcquire(unsafe.Pointer(&e.p.epipeSync))
		return syscall.EPIPE
	}
	return nil
}

func (e *dstPipeEnd) writeForState(s *dstFileState, b []byte) (n int, err error) {
	return e.writeStreamForState(s, b, len(b), false, false, false)
}

func (e *dstPipeEnd) writeStreamForState(s *dstFileState, b []byte, reqLen int, faultOnly, forceNonblock, afterDep bool) (n int, err error) {
	p := e.p
	if !afterDep {
		e.coarseStateStep(s, true, false)
	}
	if dstFSActive() && dstInSimBubble() {
		if s != nil && s.pollable {
			dstCoarseRecord(uintptr(unsafe.Pointer(&s.wd)), false)
		}
		if p.node != nil && reqLen > 0 && !e.opath && e.canWrite {
			dstCoarseNodeRecord(p.node, true)
		}
	}
	done, entryErr := func() (bool, error) {
		if err := e.enterForState(s); err != nil {
			return true, err
		}
		defer p.mu.Unlock()
		if errno := e.checkMountConnectedLocked(); errno != 0 {
			return true, errno
		}
		if s != nil && s.pollable && e.stateDeadlineExpiredLocked(s, false) {
			return true, poll.ErrDeadlineExceeded
		}
		if e.opath || !e.canWrite {
			return true, syscall.EBADF
		}
		if reqLen == 0 {
			return true, nil
		}
		return false, nil
	}()
	if done {
		return 0, entryErr
	}

	for n < reqLen {
		remLen := reqLen - n
		want, waitErr := func() (int, error) {
			if err := e.enterForState(s); err != nil {
				return 0, err
			}
			defer p.mu.Unlock()
			first := true
			for {
				if !first && e.ownClosedLocked() {
					return 0, poll.ErrFileClosing
				}
				first = false
				if cerr := e.checkWriteLiveLocked(s); cerr != nil {
					return 0, cerr
				}
				effNonblock := e.nonblock || forceNonblock
				free := dstPipeCap - len(p.buf)
				if remLen <= dstPipeBuf {
					if free >= remLen {
						return remLen, nil
					}
				} else if free > 0 {
					return min(free, remLen), nil
				}
				if effNonblock && (s == nil || !s.pollable) {
					return 0, syscall.EAGAIN
				}
				needWriteSpace := 1
				if remLen <= dstPipeBuf {
					needWriteSpace = remLen
				}
				if werr := e.waitForStateLocked(s, false, s != nil && s.pollable && effNonblock, needWriteSpace); werr != nil {
					return 0, werr
				}
			}
		}()
		if waitErr != nil {
			return n, waitErr
		}
		if faultOnly {
			return 0, syscall.EFAULT
		}
		chunk := make([]byte, want)
		copy(chunk, b[n:n+want])
		wrote, stopSingleCall, postErr := func() (int, bool, error) {
			if err := e.enterForState(s); err != nil {
				return 0, false, err
			}
			defer p.mu.Unlock()
			if cerr := e.checkWriteLiveLocked(s); cerr != nil {
				return 0, false, cerr
			}
			effNonblock := e.nonblock || forceNonblock
			free := dstPipeCap - len(p.buf)
			singleNB := s == nil && effNonblock
			needSpace := 1
			if remLen <= dstPipeBuf {
				needSpace = len(chunk)
			}
			if free < needSpace {
				if effNonblock && (s == nil || !s.pollable) {
					return 0, false, syscall.EAGAIN
				}
				return 0, false, nil
			}
			k := min(free, len(chunk))
			p.buf = append(p.buf, chunk[:k]...)
			e.touchNamedFIFOModTimeLocked()
			dstKernelRaceReleaseMerge(unsafe.Pointer(&p.raceSync))
			p.bumpIO()
			return k, singleNB, nil
		}()
		n += wrote
		if postErr != nil {
			return n, postErr
		}
		if stopSingleCall && wrote > 0 {
			return n, nil
		}
	}
	return n, nil
}

func (e *dstPipeEnd) positionalErrForState(s *dstFileState) error {
	e.coarseStateStep(s, false, false)
	if err := e.enterForState(s); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	if e.opath {
		return syscall.EBADF
	}
	return syscall.ESPIPE
}

func (e *dstPipeEnd) preadForState(s *dstFileState, _ int64) (int, error) {
	return 0, e.positionalErrForState(s)
}

func (e *dstPipeEnd) pwriteForState(s *dstFileState, _ int64) (int, error) {
	return 0, e.positionalErrForState(s)
}

func (e *dstPipeEnd) seekForState(s *dstFileState, whence int, afterDep bool) (int64, error) {
	e.coarseStateStep(s, false, afterDep)
	if err := e.enterForState(s); err != nil {
		return 0, err
	}
	defer e.p.mu.Unlock()
	if e.opath {
		return 0, syscall.EBADF
	}
	if cerr := e.checkMountConnectedLocked(); cerr != 0 {
		return 0, cerr
	}
	if uint(whence) > dstSeekMax {
		return 0, syscall.EINVAL
	}
	return 0, syscall.ESPIPE
}

func (e *dstPipeEnd) truncateForState(s *dstFileState, size int64, afterDep bool) error {
	e.coarseStateStep(s, false, afterDep)
	if err := e.enterForState(s); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	if size < 0 {
		return syscall.EINVAL
	}
	if e.opath {
		return syscall.EBADF
	}
	if cerr := e.checkMountConnectedLocked(); cerr != 0 {
		return cerr
	}
	return syscall.EINVAL
}

func (e *dstPipeEnd) syncForState(s *dstFileState, afterDep bool) error {
	e.coarseStateStep(s, false, afterDep)
	if err := e.enterForState(s); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	if e.opath {
		return syscall.EBADF
	}
	return syscall.EINVAL
}

func (e *dstPipeEnd) chdirForState(s *dstFileState, afterDep bool) error {
	e.coarseStateStep(s, false, afterDep)
	if err := e.enterForState(s); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	if errno := e.checkMountConnectedLocked(); errno != 0 {
		return errno
	}
	return syscall.ENOTDIR
}

func (e *dstPipeEnd) readdirForState(s *dstFileState) ([]string, []DirEntry, []FileInfo, error) {
	e.coarseStateStep(s, false, false)
	if err := e.enterForState(s); err != nil {
		return nil, nil, nil, err
	}
	defer e.p.mu.Unlock()
	if e.opath {
		return nil, nil, nil, syscall.EBADF
	}
	return nil, nil, nil, syscall.ENOTDIR
}

func (e *dstPipeEnd) chmodForState(s *dstFileState, mode FileMode, afterDep bool) error {
	e.coarseStateStep(s, true, afterDep)
	if err := s.pipeHandleErr(); err != nil {
		return err
	}
	e.diskDelay()
	if err := e.enter(); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	if e.opath {
		return syscall.EBADF
	}
	if e.p.node != nil {
		dstFS.mu.Lock()
		defer dstFS.mu.Unlock()
		if errno := e.mnt.checkConnectedLocked(false); errno != 0 {
			return errno
		}
		if errno := e.mnt.checkWriteLocked(); errno != 0 {
			return errno
		}
		e.p.node.chmodLocked(mode)
		return nil
	}
	e.p.mode = e.p.mode&^dstFSModeMask | mode&dstFSModeMask
	dstKernelRaceReleaseMerge(unsafe.Pointer(&e.p.metaSync))
	return nil
}

func (e *dstPipeEnd) chownForState(s *dstFileState, uid, gid int, afterDep bool) error {
	e.coarseStateStep(s, true, afterDep)
	if err := s.pipeHandleErr(); err != nil {
		return err
	}
	e.diskDelay()
	if err := e.enter(); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	if e.opath {
		return syscall.EBADF
	}
	if e.p.node != nil {
		dstFS.mu.Lock()
		defer dstFS.mu.Unlock()
		if errno := e.mnt.checkConnectedLocked(false); errno != 0 {
			return errno
		}
		if errno := e.mnt.checkWriteLocked(); errno != 0 {
			return errno
		}
		return e.p.node.chownLocked(uid, gid)
	}
	if errno := dstCheckChownCred(dstSimUID, uid, gid); errno != 0 {
		return errno
	}
	e.p.mode = dstDropChownPrivBits(e.p.mode)
	dstKernelRaceReleaseMerge(unsafe.Pointer(&e.p.metaSync))
	return nil
}

func dstFileInfoValForAnonPipe(name string, p *dstPipe, mode FileMode, modTime time.Time) dstFileInfo {
	return dstFileInfo{
		name:     name,
		size:     0,
		mode:     ModeNamedPipe | mode,
		modTime:  modTime,
		ident:    p,
		host:     p.host,
		devMinor: dstPipefsDevMinor(p.host),
		hasTree:  true,
		ino:      p.ino,
		nlink:    1,
		uid:      dstSimUID,
		gid:      dstSimGID,
	}
}

func (e *dstPipeEnd) statValForState(s *dstFileState, afterDep bool) (dstFileInfo, error) {
	e.coarseStateStep(s, false, afterDep)
	if err := e.enterForState(s); err != nil {
		return dstFileInfo{}, err
	}
	defer e.p.mu.Unlock()
	var name string
	if s != nil {
		name = filepathlite.Base(s.name)
	}
	if e.p.node != nil {
		dstFS.mu.Lock()
		defer dstFS.mu.Unlock()
		if errno := e.mnt.checkConnectedLocked(false); errno != 0 {
			return dstFileInfo{}, errno
		}
		dstCoarseNodeRecord(e.p.node, false)
		return dstFileInfoValForNode(name, e.p.node), nil
	}
	dstKernelRaceAcquire(unsafe.Pointer(&e.p.metaSync))
	return dstFileInfoValForAnonPipe(name, e.p, e.p.mode, e.p.ctime), nil
}

func (e *dstPipeEnd) setDeadlineForState(s *dstFileState, rd, wd bool, t time.Time) error {
	if dstFSActive() && dstInSimBubble() {
		dstCoarseDep(uintptr(unsafe.Pointer(&s.closeSync)), false)
		dstCoarseRecord(uintptr(unsafe.Pointer(e)), false)
		if rd {
			dstCoarseRecord(uintptr(unsafe.Pointer(&s.rd)), true)
		}
		if wd {
			dstCoarseRecord(uintptr(unsafe.Pointer(&s.wd)), true)
		}
	}
	if err := e.enterForState(s); err != nil {
		return err
	}
	defer e.p.mu.Unlock()
	if e.opath || !s.pollable {
		return poll.ErrNoDeadline
	}
	if rd {
		s.rd = t
	}
	if wd {
		s.wd = t
	}
	e.p.bump()
	return nil
}

func (e *dstPipeEnd) coarseCloseStep(afterDep bool) {
	if !dstFSActive() || !dstInSimBubble() {
		return
	}
	id := uintptr(unsafe.Pointer(e.p))
	if afterDep {
		dstCoarseRecord(id, true)
	} else {
		dstCoarseDep(id, true)
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(e)), true)
}

func (e *dstPipeEnd) closeFile() error {
	p := e.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if e.ownClosedLocked() {
		return poll.ErrFileClosing
	}
	e.closed = true
	var droppedLastReader, droppedLastWriter bool
	if e.countsActive {
		e.countsActive = false
		if e.canRead && p.readers > 0 {
			p.readers--
			droppedLastReader = p.readers == 0
		}
		if e.canWrite && p.writers > 0 {
			p.writers--
			droppedLastWriter = p.writers == 0
		}
		if p.readers == 0 && p.writers == 0 {
			p.buf = nil
		}
	}
	if dstFSActive() && p.epoch == dstFSEpoch() {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&e.closeSync))
		if droppedLastReader {
			dstKernelRaceReleaseMerge(unsafe.Pointer(&p.epipeSync))
		}
		if droppedLastWriter {
			dstKernelRaceReleaseMerge(unsafe.Pointer(&p.eofSync))
		}
		p.bumpIO()
	}
	return nil
}

func (e *dstPipeEnd) openSeqVal() uint64 { return e.openSeq }

func (e *dstPipeEnd) lockTargetID() uintptr {
	if e.p.node != nil {
		return uintptr(unsafe.Pointer(e.p.node))
	}
	return uintptr(unsafe.Pointer(e.p))
}

func (e *dstPipeEnd) coarseLockDep(writeLockTable bool) {
	e.p.mu.Lock()
	live := !e.closed && e.p.epoch == dstFSEpoch()
	e.p.mu.Unlock()
	dstCoarseRecord(uintptr(unsafe.Pointer(e)), false)
	if live {
		dstCoarseRecord(e.lockTargetID(), writeLockTable)
	}
}

func (e *dstPipeEnd) coarseLockWakeDep(writeLockTable bool) {
	dstCoarseDep(uintptr(unsafe.Pointer(e)), false)
	dstCoarseRecord(e.lockTargetID(), writeLockTable)
}

func (e *dstPipeEnd) lockTables() (*dstFlockState, *dstOFDState) {
	if e.p.node != nil {
		return &e.p.node.flock, &e.p.node.ofd
	}
	return &e.p.flock, &e.p.ofd
}

func (e *dstPipeEnd) enterLock() (flock *dstFlockState, ofd *dstOFDState, canRead, canWrite bool, seekCur, seekEnd int64, err error) {
	if err := e.enter(); err != nil {
		return nil, nil, false, false, 0, 0, err
	}
	dstFS.mu.Lock()
	dstFSRoll()
	if e.mnt != nil {
		if errno := e.mnt.checkConnectedLocked(false); errno != 0 {
			dstFS.mu.Unlock()
			e.p.mu.Unlock()
			return nil, nil, false, false, 0, 0, errno
		}
	}
	fl, of := e.lockTables()
	return fl, of, e.canRead, e.canWrite, 0, 0, nil
}

func (e *dstPipeEnd) leaveLock() {
	dstFS.mu.Unlock()
	e.p.mu.Unlock()
}

func (e *dstPipeEnd) flockClosedInRun() bool {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	return dstFSActive() && e.closed && e.p.epoch == dstFSEpoch()
}

func (e *dstPipeEnd) enterClosedLock() (flock *dstFlockState, ofd *dstOFDState, errno syscall.Errno) {
	dstFS.mu.Lock()
	if e.mnt != nil {
		if cerr := e.mnt.checkConnectedLocked(false); cerr != 0 {
			dstFS.mu.Unlock()
			return nil, nil, cerr
		}
	}
	fl, of := e.lockTables()
	return fl, of, 0
}

func (e *dstPipeEnd) storePendingLocksLocked(_, _, _, _ bool) {}

func (e *dstPipeEnd) pinOpenLocked(proc uint32) {
	e.refs++
	if e.procRefs == nil {
		e.procRefs = make(map[uint32]int)
	}
	if e.procRefs[proc] == 0 {
		if dstFS.procPins == nil {
			dstFS.procPins = make(map[uint32][]dstLockableDesc)
		}
		dstFS.procPins[proc] = append(dstFS.procPins[proc], e)
	}
	e.procRefs[proc]++
}

func (e *dstPipeEnd) unpinOpen(proc uint32) {
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	e.p.mu.Lock()
	dstFS.mu.Lock()
	if e.procRefs[proc] > 0 {
		e.procRefs[proc]--
		if e.procRefs[proc] == 0 {
			delete(e.procRefs, proc)
			if len(e.procRefs) == 0 {
				e.procRefs = nil
			}
			dstRemoveProcPinLocked(proc, e)
		}
		e.refs--
	}
	if !e.closed || e.mntReleased || e.refs > 0 {
		dstFS.mu.Unlock()
		e.p.mu.Unlock()
		return
	}
	e.finishReleaseLocked()
	dstUnregisterOpenFile(e)
}

func (e *dstPipeEnd) releaseProcPin(proc uint32) {
	e.p.mu.Lock()
	dstFS.mu.Lock()
	n := e.procRefs[proc]
	delete(e.procRefs, proc)
	if len(e.procRefs) == 0 {
		e.procRefs = nil
	}
	e.refs -= n
	if !e.closed || e.mntReleased || e.refs > 0 {
		dstFS.mu.Unlock()
		e.p.mu.Unlock()
		return
	}
	e.finishReleaseLocked()
	dstUnregisterOpenFile(e)
}

func (e *dstPipeEnd) releaseResources(force bool) bool {
	e.p.mu.Lock()
	dstFS.mu.Lock()
	if (!e.closed && !force) || e.mntReleased || (!force && e.refs > 0) {
		dstFS.mu.Unlock()
		e.p.mu.Unlock()
		return false
	}
	e.finishReleaseLocked()
	return true
}

// finishReleaseLocked drops e's open-description mount, inode, and advisory
// lock references, consuming both e.p.mu and dstFS.mu in canonical lock order.
func (e *dstPipeEnd) finishReleaseLocked() {
	e.mntReleased = true
	for proc := range e.procRefs {
		dstRemoveProcPinLocked(proc, e)
	}
	e.procRefs = nil
	e.refs = 0
	p := e.p
	node := p.node
	mnt := e.mnt
	epoch := p.epoch
	e.mnt = nil
	e.dentry = nil
	e.p.mu.Unlock()

	if dstFSActive() && epoch == dstFSEpoch() {
		if node != nil {
			if dstFS.disks != nil && dstFS.epoch == epoch {
				hasFlock := node.flock.hasOwner(e)
				hasOFD := node.ofd.hasOwner(e)
				if hasFlock || hasOFD {
					dstCoarseRecord(uintptr(unsafe.Pointer(node)), true)
					if hasFlock {
						node.flock.unlock(e)
					}
					if hasOFD {
						node.ofd.unlockOwner(e)
					}
				}
				if mnt != nil {
					mnt.dropOpenRefLocked(false)
				}
				if node.openFiles > 0 {
					node.openFiles--
					dstNodeNotifyPinDropLocked(node)
				}
			}
		} else if dstFS.epoch == epoch {
			hasFlock := p.flock.hasOwner(e)
			hasOFD := p.ofd.hasOwner(e)
			if hasFlock || hasOFD {
				dstCoarseRecord(uintptr(unsafe.Pointer(p)), true)
				if hasFlock {
					p.flock.unlock(e)
				}
				if hasOFD {
					p.ofd.unlockOwner(e)
				}
			}
		}
	}
	dstFS.mu.Unlock()
}
