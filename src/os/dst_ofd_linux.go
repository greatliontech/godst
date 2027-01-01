// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"cmp"
	"slices"
	"syscall"
	"unsafe"
)

const (
	dstFcntlOFDGetlk  = 36
	dstFcntlOFDSetlk  = 37
	dstFcntlOFDSetlkw = 38

	dstOffsetMax int64 = 1<<63 - 1
)

func dstFDOFDFlock(fd int, cmd int, lk *syscall.Flock_t) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	desc, ok := entry.backend.(dstLockableDesc)
	if !ok {
		if lk == nil {
			return syscall.EFAULT, true
		}
		return syscall.ENOTSUP, true
	}
	if lk == nil {
		return syscall.EFAULT, true
	}
	if cmd != dstFcntlOFDGetlk && cmd != dstFcntlOFDSetlk && cmd != dstFcntlOFDSetlkw {
		return syscall.EINVAL, true
	}

	desc.coarseLockDep(cmd != dstFcntlOFDGetlk)

	req := *lk
	_, ofd, canRead, canWrite, seekCur, seekEnd, err := desc.enterLock()
	if err != nil {
		return dstFDErr(err), true
	}
	var base int64
	switch req.Whence {
	case 0: // SEEK_SET
		base = 0
	case 1: // SEEK_CUR
		base = seekCur
	case 2: // SEEK_END
		base = seekEnd
	default:
		desc.leaveLock()
		return syscall.EINVAL, true
	}
	start, end, rerr := dstResolveOFDRange(base, req.Start, req.Len)
	if rerr != 0 {
		desc.leaveLock()
		return rerr, true
	}
	switch req.Type {
	case syscall.F_RDLCK, syscall.F_WRLCK, syscall.F_UNLCK:
	default:
		desc.leaveLock()
		return syscall.EINVAL, true
	}
	if req.Pid != 0 {
		desc.leaveLock()
		return syscall.EINVAL, true
	}
	if cmd != dstFcntlOFDGetlk {
		if req.Type == syscall.F_RDLCK && !canRead {
			desc.leaveLock()
			return syscall.EBADF, true
		}
		if req.Type == syscall.F_WRLCK && !canWrite {
			desc.leaveLock()
			return syscall.EBADF, true
		}
	}

	openSeq := desc.openSeqVal()
	exclusive := req.Type == syscall.F_WRLCK

	if cmd == dstFcntlOFDGetlk {
		var c dstOFDLock
		var found bool
		if req.Type == syscall.F_UNLCK {
			c, found = ofd.firstOwnOverlap(desc, start, end)
		} else {
			c, found = ofd.firstConflict(desc, start, end, exclusive)
		}
		dstKernelRaceAcquire(unsafe.Pointer(&ofd.raceSync))
		desc.leaveLock()
		if !found {
			lk.Type = syscall.F_UNLCK
			return 0, true
		}
		out := req
		if c.exclusive {
			out.Type = syscall.F_WRLCK
		} else {
			out.Type = syscall.F_RDLCK
		}
		out.Whence = 0
		out.Start = c.start
		if c.end == dstOffsetMax {
			out.Len = 0
		} else {
			out.Len = c.end - c.start + 1
		}
		out.Pid = -1
		*lk = out
		return 0, true
	}

	if req.Type == syscall.F_UNLCK {
		ofd.apply(desc, openSeq, start, end, syscall.F_UNLCK)
		desc.leaveLock()
		return 0, true
	}

	if _, conflict := ofd.firstConflict(desc, start, end, exclusive); !conflict {
		ofd.apply(desc, openSeq, start, end, req.Type)
		dstKernelRaceAcquire(unsafe.Pointer(&ofd.raceSync))
		desc.leaveLock()
		return 0, true
	}
	if cmd == dstFcntlOFDSetlk {
		desc.leaveLock()
		return syscall.EAGAIN, true
	}

	desc.pinOpenLocked(entry.proc)
	wait := ofd.waiter()
	desc.leaveLock()
	defer desc.unpinOpen(entry.proc)
	for {
		<-wait
		desc.coarseLockWakeDep(true)
		_, ofd, _, _, _, _, err = desc.enterLock()
		if err != nil {
			if !desc.flockClosedInRun() {
				return dstFDErr(err), true
			}
			_, cOFD, cerr := desc.enterClosedLock()
			if cerr != 0 {
				return cerr, true
			}
			if _, conflict := cOFD.firstConflict(desc, start, end, exclusive); !conflict {
				cOFD.apply(desc, openSeq, start, end, req.Type)
				desc.storePendingLocksLocked(false, false, true, cOFD.hasOwner(desc))
				dstKernelRaceAcquire(unsafe.Pointer(&cOFD.raceSync))
				dstFS.mu.Unlock()
				return 0, true
			}
			wait = cOFD.waiter()
			dstFS.mu.Unlock()
			continue
		}
		if _, conflict := ofd.firstConflict(desc, start, end, exclusive); !conflict {
			ofd.apply(desc, openSeq, start, end, req.Type)
			dstKernelRaceAcquire(unsafe.Pointer(&ofd.raceSync))
			desc.leaveLock()
			return 0, true
		}
		wait = ofd.waiter()
		desc.leaveLock()
	}
}

func dstResolveOFDRange(base, lstart, llen int64) (start, end int64, errno syscall.Errno) {
	if lstart > 0 && base > dstOffsetMax-lstart {
		return 0, 0, syscall.EOVERFLOW
	}
	start = base + lstart
	if start < 0 {
		return 0, 0, syscall.EINVAL
	}
	end = dstOffsetMax
	if llen > 0 {
		if llen-1 > dstOffsetMax-start {
			return 0, 0, syscall.EOVERFLOW
		}
		end = start + llen - 1
	} else if llen < 0 {
		if start+llen < 0 {
			return 0, 0, syscall.EINVAL
		}
		end = start - 1
		start += llen
	}
	return start, end, 0
}

func (s *dstOFDState) releaseHBLocked() {
	dstKernelRaceReleaseMerge(unsafe.Pointer(&s.raceSync))
}

func (s *dstOFDState) hasOwner(owner dstOpenDesc) bool {
	if owner == nil {
		return false
	}
	for i := range s.locks {
		if s.locks[i].owner == owner {
			return true
		}
	}
	return false
}

func (s *dstOFDState) firstOwnOverlap(owner dstOpenDesc, start, end int64) (dstOFDLock, bool) {
	for i := range s.locks {
		l := s.locks[i]
		if l.owner != owner {
			continue
		}
		if l.end < start || end < l.start {
			continue
		}
		return l, true
	}
	return dstOFDLock{}, false
}

func (s *dstOFDState) firstConflict(owner dstOpenDesc, start, end int64, exclusive bool) (dstOFDLock, bool) {
	for i := range s.locks {
		l := s.locks[i]
		if l.owner == owner {
			continue
		}
		if l.end < start || end < l.start {
			continue
		}
		if exclusive || l.exclusive {
			return l, true
		}
	}
	return dstOFDLock{}, false
}

func (s *dstOFDState) apply(owner dstOpenDesc, ownerSeq uint64, start, end int64, typ int16) {
	var others []dstOFDLock
	var mine []dstOFDLock
	var released bool

	for _, l := range s.locks {
		if l.owner != owner {
			others = append(others, l)
			continue
		}
		if l.end < start || end < l.start {
			mine = append(mine, l)
			continue
		}
		if typ == syscall.F_UNLCK || (l.exclusive && typ == syscall.F_RDLCK) {
			released = true
		}
		if l.start < start {
			mine = append(mine, dstOFDLock{
				owner:     owner,
				ownerSeq:  ownerSeq,
				start:     l.start,
				end:       start - 1,
				exclusive: l.exclusive,
			})
		}
		if l.end > end {
			mine = append(mine, dstOFDLock{
				owner:     owner,
				ownerSeq:  ownerSeq,
				start:     end + 1,
				end:       l.end,
				exclusive: l.exclusive,
			})
		}
	}

	if typ != syscall.F_UNLCK {
		mine = append(mine, dstOFDLock{
			owner:     owner,
			ownerSeq:  ownerSeq,
			start:     start,
			end:       end,
			exclusive: typ == syscall.F_WRLCK,
		})
	}
	if len(mine) > 1 {
		slices.SortFunc(mine, func(a, b dstOFDLock) int {
			return cmp.Compare(a.start, b.start)
		})
		merged := mine[:1]
		for _, cur := range mine[1:] {
			prev := &merged[len(merged)-1]
			if prev.exclusive == cur.exclusive && prev.end < dstOffsetMax && prev.end+1 == cur.start {
				prev.end = cur.end
			} else {
				merged = append(merged, cur)
			}
		}
		mine = merged
	}

	out := make([]dstOFDLock, 0, len(others)+len(mine))
	out = append(out, others...)
	out = append(out, mine...)
	slices.SortFunc(out, func(a, b dstOFDLock) int {
		if c := cmp.Compare(a.ownerSeq, b.ownerSeq); c != 0 {
			return c
		}
		return cmp.Compare(a.start, b.start)
	})
	if len(out) == 0 {
		s.locks = nil
	} else {
		s.locks = out
	}

	if released {
		s.releaseHBLocked()
		s.broadcast()
	}
}

func (s *dstOFDState) unlockOwner(owner dstOpenDesc) {
	if owner == nil || len(s.locks) == 0 {
		return
	}
	out := s.locks[:0]
	var removed bool
	for _, l := range s.locks {
		if l.owner == owner {
			removed = true
			continue
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		s.locks = nil
	} else {
		s.locks = out
	}
	if removed {
		s.releaseHBLocked()
		s.broadcast()
	}
}

func (s *dstOFDState) waiter() chan struct{} {
	if s.wait == nil {
		s.wait = make(chan struct{})
	}
	return s.wait
}

func (s *dstOFDState) broadcast() {
	if s.wait != nil {
		close(s.wait)
		s.wait = nil
	}
}
