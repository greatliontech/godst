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
	file, ok := entry.backend.(*dstFile)
	if !ok {
		return syscall.ENOTSUP, true
	}
	op := how &^ syscall.LOCK_NB
	if op != syscall.LOCK_SH && op != syscall.LOCK_EX && op != syscall.LOCK_UN {
		return syscall.EINVAL, true
	}
	nonblock := how&syscall.LOCK_NB != 0
	exclusive := op == syscall.LOCK_EX
	// Coarse DPOR dependency (runtime.dstCoarseDep): flock is THE
	// cross-process mutual-exclusion decision — which contender wins a
	// LOCK_EX is outcome-determining, so both orders must be explorable.
	// Announce both the handle (read, pairing with Close) and the file node
	// (write) in a single scheduling step before enter() pins the node.
	if dstFSActive() {
		file.mu.Lock()
		peekNode := file.node
		peekLive := !file.closed && file.epoch == dstFSEpoch()
		file.mu.Unlock()
		dstCoarseRecord(uintptr(unsafe.Pointer(file)), false)
		if peekLive && peekNode != nil {
			dstCoarseRecord(uintptr(unsafe.Pointer(peekNode)), true)
		}
	}
	// Pin the open file description for the duration of the call: an in-flight
	// flock holds a struct file reference (fdget) on Linux, so a concurrent
	// close of the fd neither aborts the wait nor drops the description's
	// vfsmount, inode, or lock ownership until the syscall completes.
	if err := file.enter(); err != nil {
		return dstFDErr(err), true
	}
	node := file.node
	if node == nil || (op != syscall.LOCK_UN && !file.rd && !file.wr) {
		file.leave()
		return syscall.EBADF, true
	}
	file.pinOpenLocked(entry.proc)
	file.leave()
	defer file.unpinOpen(entry.proc)
	for {
		if err := file.enter(); err != nil {
			if !file.flockClosedInRun() {
				return dstFDErr(err), true // a leaked dead-run handle stays refused
			}
			// All FD slots for this description were closed elsewhere while we
			// were blocked. Linux keeps the wait alive on the pinned open file
			// description and grants the lock when it becomes available. The
			// deferred file.unpinOpen() releases the grant via finishReleaseLocked
			// once the last fdget and MAP_SHARED reference drops.
			dstFS.mu.Lock()
			if file.mntReleased {
				dstFS.mu.Unlock()
				return syscall.EBADF, true
			}
			if errno := file.mnt.checkConnectedLocked(false); errno != 0 {
				dstFS.mu.Unlock()
				return errno, true
			}
			if op == syscall.LOCK_UN {
				dstMMapRegistry.mu.Lock()
				dstStorePendingLocksLocked(file, node, true, false, false, false)
				dstMMapRegistry.mu.Unlock()
				node.flock.unlockNode(node, file)
				dstFS.mu.Unlock()
				return 0, true
			}
			node.flock.removeForConversionNode(node, file, exclusive)
			if node.flock.canLock(file, exclusive) {
				node.flock.lock(file, exclusive)
				dstMMapRegistry.mu.Lock()
				dstStorePendingLocksLocked(file, node, true, true, false, false)
				dstMMapRegistry.mu.Unlock()
				dstKernelRaceAcquire(unsafe.Pointer(&node.flock.raceSync))
				dstFS.mu.Unlock()
				return 0, true
			}
			if !node.flock.hasOwner(file) {
				dstMMapRegistry.mu.Lock()
				dstStorePendingLocksLocked(file, node, true, false, false, false)
				dstMMapRegistry.mu.Unlock()
			}
			if nonblock {
				dstFS.mu.Unlock()
				return syscall.EWOULDBLOCK, true
			}
			wait := node.flock.waiter()
			dstFS.mu.Unlock()
			<-wait
			if dstFSActive() {
				dstCoarseDep(uintptr(unsafe.Pointer(file)), false)
				dstCoarseRecord(uintptr(unsafe.Pointer(node)), true)
			}
			continue
		}
		if op == syscall.LOCK_UN {
			node.flock.unlockNode(node, file)
			file.leave()
			return 0, true
		}
		// Linux (fs/locks.c flock_lock_inode) removes the description's existing
		// holding of the OTHER type before scanning for conflicts, all under one
		// spinlock: a conversion is atomic when it succeeds, and a FAILED
		// nonblocking conversion has already lost the old lock — EWOULDBLOCK
		// leaves the description holding nothing. Retaining the old lock across a
		// failed conversion would keep executions no real kernel produces.
		node.flock.removeForConversionNode(node, file, exclusive)
		if node.flock.canLock(file, exclusive) {
			node.flock.lock(file, exclusive)
			dstKernelRaceAcquire(unsafe.Pointer(&node.flock.raceSync))
			file.leave()
			return 0, true
		}
		if nonblock {
			file.leave()
			return syscall.EWOULDBLOCK, true
		}
		wait := node.flock.waiter()
		file.leave()
		<-wait
		if dstFSActive() {
			dstCoarseDep(uintptr(unsafe.Pointer(file)), false)
			dstCoarseRecord(uintptr(unsafe.Pointer(node)), true)
		}
	}
}

// flockClosedInRun reports whether the handle died by an in-run close — the
// case Linux's in-flight flock survives on the pinned description — rather
// than by its run ending (a leaked handle stays refused).
func (d *dstFile) flockClosedInRun() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return dstFSActive() && d.closed && d.epoch == dstFSEpoch()
}

// dstFlockPending records advisory locks (BSD flock and/or OFD byte-range
// locks) whose open file description closed all of its descriptors while shared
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
		p.node.flock.unlockNode(p.node, p.file)
	}
	if p.hasOFD {
		p.node.ofd.unlockOwner(p.node, p.file)
	}
}

func (node *dstFSNode) flockReleaseHBLocked() {
	dstKernelRaceReleaseMerge(unsafe.Pointer(&node.flock.raceSync))
}

func (s *dstFlockState) hasOwner(owner *dstFile) bool {
	if owner == nil {
		return false
	}
	_, ok := s.holders[owner]
	return ok
}

func (s *dstFlockState) canLock(owner *dstFile, exclusive bool) bool {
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

func (s *dstFlockState) lock(owner *dstFile, exclusive bool) {
	if s.holders == nil {
		s.holders = make(map[*dstFile]bool)
	}
	// A conversion's old holding was already dropped by removeForConversionNode (as
	// the kernel deletes before its conflict scan), so this only grants or
	// re-grants the same type — no waiter can be unblocked by it.
	s.holders[owner] = exclusive
}

// removeForConversionNode drops owner's existing holding when it is of the OTHER
// type than the requested one — the kernel deletes the old flock before its
// conflict scan, so both the successful atomic conversion and the failed
// nonblocking conversion (which loses the lock) fall out of this one step. A
// same-type request is a re-grant and removes nothing. Dropping an exclusive
// (or shared) holding can make a blocked waiter compatible, hence the broadcast.
func (s *dstFlockState) removeForConversionNode(node *dstFSNode, owner *dstFile, wantExclusive bool) {
	held, ok := s.holders[owner]
	if !ok || held == wantExclusive {
		return
	}
	node.flockReleaseHBLocked()
	delete(s.holders, owner)
	s.broadcast()
}

func (s *dstFlockState) unlockNode(node *dstFSNode, owner *dstFile) {
	if _, ok := s.holders[owner]; !ok {
		return
	}
	node.flockReleaseHBLocked()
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
