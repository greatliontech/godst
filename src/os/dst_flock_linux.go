// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"syscall"
	"unsafe"
)

func dstFDFlock(fd int, how int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	desc, ok := entry.backend.(dstLockableDesc)
	if !ok {
		return syscall.ENOTSUP, true
	}
	op := how &^ syscall.LOCK_NB
	if op != syscall.LOCK_SH && op != syscall.LOCK_EX && op != syscall.LOCK_UN {
		return syscall.EINVAL, true
	}
	nonblock := how&syscall.LOCK_NB != 0
	exclusive := op == syscall.LOCK_EX

	desc.coarseLockDep(true)

	flock, _, canRead, canWrite, _, _, err := desc.enterLock()
	if err != nil {
		return dstFDErr(err), true
	}
	if op != syscall.LOCK_UN && !canRead && !canWrite {
		desc.leaveLock()
		return syscall.EBADF, true
	}
	desc.pinOpenLocked(entry.proc)
	desc.leaveLock()
	defer desc.unpinOpen(entry.proc)
	for {
		flock, _, _, _, _, _, err = desc.enterLock()
		if err != nil {
			if !desc.flockClosedInRun() {
				return dstFDErr(err), true
			}
			cFlock, _, cerr := desc.enterClosedLock()
			if cerr != 0 {
				return cerr, true
			}
			if op == syscall.LOCK_UN {
				desc.storePendingLocksLocked(true, false, false, false)
				cFlock.unlock(desc)
				dstFS.mu.Unlock()
				return 0, true
			}
			cFlock.removeForConversion(desc, exclusive)
			if cFlock.canLock(desc, exclusive) {
				cFlock.lock(desc, exclusive)
				desc.storePendingLocksLocked(true, true, false, false)
				dstKernelRaceAcquire(unsafe.Pointer(&cFlock.raceSync))
				dstFS.mu.Unlock()
				return 0, true
			}
			if !cFlock.hasOwner(desc) {
				desc.storePendingLocksLocked(true, false, false, false)
			}
			if nonblock {
				dstFS.mu.Unlock()
				return syscall.EWOULDBLOCK, true
			}
			wait := cFlock.waiter()
			dstFS.mu.Unlock()
			<-wait
			desc.coarseLockWakeDep(true)
			continue
		}
		if op == syscall.LOCK_UN {
			flock.unlock(desc)
			desc.leaveLock()
			return 0, true
		}
		flock.removeForConversion(desc, exclusive)
		if flock.canLock(desc, exclusive) {
			flock.lock(desc, exclusive)
			dstKernelRaceAcquire(unsafe.Pointer(&flock.raceSync))
			desc.leaveLock()
			return 0, true
		}
		if nonblock {
			desc.leaveLock()
			return syscall.EWOULDBLOCK, true
		}
		wait := flock.waiter()
		desc.leaveLock()
		<-wait
		desc.coarseLockWakeDep(true)
	}
}

func (d *dstFile) flockClosedInRun() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return dstFSActive() && d.closed && d.epoch == dstFSEpoch()
}

// dstFlockPending records advisory locks (BSD flock and OFD byte-range locks)
// whose open file description closed all of its descriptors while shared
// mappings taken through the description were still live, released at the last
// unmap.
type dstFlockPending struct {
	node     *dstFSNode
	file     *dstFile
	hasFlock bool
	hasOFD   bool
}

// dstStorePendingLocksLocked updates file.flockPending while preserving the
// sibling lock family's pending state. Caller holds dstFS.mu and
// dstMMapRegistry.mu.
func dstStorePendingLocksLocked(file *dstFile, node *dstFSNode, setFlock, hasFlock, setOFD, hasOFD bool) {
	var next dstFlockPending
	if prev := file.flockPending.Load(); prev != nil {
		next = *prev
	}
	next.node = node
	next.file = file
	if setFlock {
		next.hasFlock = hasFlock
	}
	if setOFD {
		next.hasOFD = hasOFD
	}
	if !next.hasFlock && !next.hasOFD {
		file.flockPending.Store(nil)
		return
	}
	file.flockPending.Store(&next)
}

// dstFlockReleasePendingLocked releases the advisory locks a closed open file
// description left pending once the description's last mapping is gone. Caller
// holds dstFS.mu.
func dstFlockReleasePendingLocked(p *dstFlockPending) {
	if p == nil || p.node == nil || (!p.hasFlock && !p.hasOFD) {
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(p.node)), true)
	if p.hasFlock {
		p.node.flock.unlock(p.file)
	}
	if p.hasOFD {
		p.node.ofd.unlockOwner(p.file)
	}
}

func (s *dstFlockState) releaseHBLocked() {
	dstKernelRaceReleaseMerge(unsafe.Pointer(&s.raceSync))
}

func (s *dstFlockState) hasOwner(owner dstOpenDesc) bool {
	if owner == nil {
		return false
	}
	_, ok := s.holders[owner]
	return ok
}

func (s *dstFlockState) canLock(owner dstOpenDesc, exclusive bool) bool {
	for holder, holderExclusive := range s.holders {
		if holder == owner {
			continue
		}
		if exclusive || holderExclusive {
			return false
		}
	}
	return true
}

func (s *dstFlockState) lock(owner dstOpenDesc, exclusive bool) {
	if s.holders == nil {
		s.holders = make(map[dstOpenDesc]bool)
	}
	s.holders[owner] = exclusive
}

func (s *dstFlockState) removeForConversion(owner dstOpenDesc, wantExclusive bool) {
	held, ok := s.holders[owner]
	if !ok || held == wantExclusive {
		return
	}
	s.releaseHBLocked()
	delete(s.holders, owner)
	s.broadcast()
}

func (s *dstFlockState) unlock(owner dstOpenDesc) {
	if _, ok := s.holders[owner]; !ok {
		return
	}
	s.releaseHBLocked()
	delete(s.holders, owner)
	s.broadcast()
}

func (s *dstFlockState) waiter() chan struct{} {
	if s.wait == nil {
		s.wait = make(chan struct{})
	}
	return s.wait
}

func (s *dstFlockState) broadcast() {
	if s.wait != nil {
		close(s.wait)
		s.wait = nil
	}
}
