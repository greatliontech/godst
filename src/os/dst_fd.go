// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"cmp"
	"errors"
	"internal/poll"
	isync "internal/sync"
	"io"
	"runtime"
	"slices"
	"syscall"
	"unsafe" // go:linkname + coarse sync
)

const dstVirtualFDBase = 1 << 30
const dstVirtualFDCount = 1 << 20

//go:linkname dstSetReadHook syscall.dstSetReadHook
func dstSetReadHook(func(fd int, p []byte) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetWriteHook syscall.dstSetWriteHook
func dstSetWriteHook(func(fd int, p []byte) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetPreadHook syscall.dstSetPreadHook
func dstSetPreadHook(func(fd int, p []byte, offset int64) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetPwriteHook syscall.dstSetPwriteHook
func dstSetPwriteHook(func(fd int, p []byte, offset int64) (n int, err syscall.Errno, handled bool))

//go:linkname dstSetCloseHook syscall.dstSetCloseHook
func dstSetCloseHook(func(fd int) (err syscall.Errno, handled bool))

//go:linkname dstSetFstatHook syscall.dstSetFstatHook
func dstSetFstatHook(func(fd int, stat *syscall.Stat_t) (err syscall.Errno, handled bool))

//go:linkname dstSetStatfsHook syscall.dstSetStatfsHook
func dstSetStatfsHook(func(path string, buf *syscall.Statfs_t) (err syscall.Errno, handled bool))

//go:linkname dstSetFstatfsHook syscall.dstSetFstatfsHook
func dstSetFstatfsHook(func(fd int, buf *syscall.Statfs_t) (err syscall.Errno, handled bool))

//go:linkname dstSetSeekHook syscall.dstSetSeekHook
func dstSetSeekHook(func(fd int, offset int64, whence int) (off int64, err syscall.Errno, handled bool))

//go:linkname dstSetFsyncHook syscall.dstSetFsyncHook
func dstSetFsyncHook(func(fd int) (err syscall.Errno, handled bool))

//go:linkname dstSetFdatasyncHook syscall.dstSetFdatasyncHook
func dstSetFdatasyncHook(func(fd int) (err syscall.Errno, handled bool))

//go:linkname dstSetFlockHook syscall.dstSetFlockHook
func dstSetFlockHook(func(fd int, how int) (err syscall.Errno, handled bool))

//go:linkname dstSetOFDFlockHook syscall.dstSetOFDFlockHook
func dstSetOFDFlockHook(func(fd int, cmd int, lk *syscall.Flock_t) (err syscall.Errno, handled bool))

//go:linkname dstSetRenameat2Hook syscall.dstSetRenameat2Hook
func dstSetRenameat2Hook(func(oldpath, newpath string, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetFallocateHook syscall.dstSetFallocateHook
func dstSetFallocateHook(func(fd int, mode int, off, length int64) (err syscall.Errno, handled bool))

//go:linkname dstSetFutexHook syscall.dstSetFutexHook
func dstSetFutexHook(func(addr *uint32, op int, val uint32, timeoutNs int64, hasTimeout bool) (ret int, err syscall.Errno, handled bool))

//go:linkname dstSetMountHook syscall.dstSetMountHook
func dstSetMountHook(func(source string, hasSrc bool, target string, fstype string, hasFS bool, flags uintptr, data string) (err syscall.Errno, handled bool))

//go:linkname dstSetUmount2Hook syscall.dstSetUmount2Hook
func dstSetUmount2Hook(func(target string, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetSetxattrHook syscall.dstSetSetxattrHook
func dstSetSetxattrHook(func(path, name string, val []byte, flags int, nofollow bool) (err syscall.Errno, handled bool))

//go:linkname dstSetFsetxattrHook syscall.dstSetFsetxattrHook
func dstSetFsetxattrHook(func(fd int, name string, val []byte, flags int) (err syscall.Errno, handled bool))

//go:linkname dstSetGetxattrHook syscall.dstSetGetxattrHook
func dstSetGetxattrHook(func(path, name string, nofollow bool) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetFgetxattrHook syscall.dstSetFgetxattrHook
func dstSetFgetxattrHook(func(fd int, name string) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetListxattrHook syscall.dstSetListxattrHook
func dstSetListxattrHook(func(path string, nofollow bool) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetFlistxattrHook syscall.dstSetFlistxattrHook
func dstSetFlistxattrHook(func(fd int) (val []byte, err syscall.Errno, handled bool))

//go:linkname dstSetRemovexattrHook syscall.dstSetRemovexattrHook
func dstSetRemovexattrHook(func(path, name string, nofollow bool) (err syscall.Errno, handled bool))

//go:linkname dstSetFremovexattrHook syscall.dstSetFremovexattrHook
func dstSetFremovexattrHook(func(fd int, name string) (err syscall.Errno, handled bool))

//go:linkname dstSetMknodatHook syscall.dstSetMknodatHook
func dstSetMknodatHook(func(dirfd int, useCwd bool, path string, mode uint32, dev uint64) (err syscall.Errno, handled bool))

func init() {
	dstSetReadHook(dstFDRead)
	dstSetWriteHook(dstFDWrite)
	dstSetPreadHook(dstFDPread)
	dstSetPwriteHook(dstFDPwrite)
	dstSetCloseHook(dstFDClose)
	dstSetFstatHook(dstFDFstat)
	dstSetStatfsHook(dstStatfs)
	dstSetFstatfsHook(dstFDFstatfs)
	dstSetSeekHook(dstFDSeek)
	dstSetFsyncHook(dstFDFsync)
	dstSetFdatasyncHook(dstFDFdatasync)
	dstSetFlockHook(dstFDFlock)
	dstSetOFDFlockHook(dstFDOFDFlock)
	dstSetRenameat2Hook(dstRenameat2)
	dstSetFallocateHook(dstFDFallocate)
	dstSetFutexHook(dstFutexOp)
	dstSetMountHook(dstSysMount)
	dstSetUmount2Hook(dstSysUmount2)
	dstSetSetxattrHook(dstSetxattr)
	dstSetFsetxattrHook(dstFsetxattr)
	dstSetGetxattrHook(dstGetxattr)
	dstSetFgetxattrHook(dstFgetxattr)
	dstSetListxattrHook(dstListxattr)
	dstSetFlistxattrHook(dstFlistxattr)
	dstSetRemovexattrHook(dstRemovexattr)
	dstSetFremovexattrHook(dstFremovexattr)
	dstSetMknodatHook(dstSysMknodat)
}

type dstFDEntry struct {
	backend dstFileBackend
	epoch   uint64
	host    uint32
	proc    uint32
}

var dstFDRegistry struct {
	mu    isync.KernelMutex
	epoch uint64
	next  int
	fds   map[int]dstFDEntry
}

func dstFDRollLocked() {
	if e := dstFSEpoch(); e != dstFDRegistry.epoch || dstFDRegistry.fds == nil {
		dstFDRegistry.epoch = e
		dstFDRegistry.next = dstVirtualFDBase
		dstFDRegistry.fds = make(map[int]dstFDEntry)
	}
}

func dstFD(file *file) int {
	state := dstFileStateOf(file)
	if state == nil {
		panic("os: Fd on a simulated file: " + dstErrUnsupportedFS.Error())
	}
	// Tree files and proc-overlay files both mint virtual fds — the
	// proc-overlay contract (zero (st_dev, st_ino) through fstat) is only
	// reachable through here. Leaked handles from a finished run return -1
	// (^uintptr(0) at File.Fd) like closed handles, both between runs and in
	// later runs, without minting state. Other backends (pipes, inherited
	// capabilities) keep the fence.
	active := dstFSActive()
	epoch := dstFSEpoch()
	var closed bool
	switch b := state.backend.(type) {
	case *dstFile:
		if active && b.epoch == epoch {
			dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		}
		b.mu.Lock()
		closed = b.closed || !active || b.epoch == 0 || b.epoch != epoch
		if b.closed && active && b.epoch == epoch {
			dstKernelRaceAcquire(unsafe.Pointer(&b.closeSync))
		}
		b.mu.Unlock()
	case *dstProcFile:
		if active && b.epoch == epoch {
			dstCoarseRecord(uintptr(unsafe.Pointer(b)), false)
		}
		b.mu.Lock()
		closed = b.closed || !active || b.epoch == 0 || b.epoch != epoch
		if b.closed && active && b.epoch == epoch {
			dstKernelRaceAcquire(unsafe.Pointer(&b.closeSync))
		}
		b.mu.Unlock()
	default:
		panic("os: Fd on a simulated file: " + dstErrUnsupportedFS.Error())
	}
	if closed {
		runtime.KeepAlive(file)
		return -1
	}
	host, proc := dstFSCurrentNode()
	key := dstFDKey{epoch: epoch, host: host, proc: proc}
	dstFDRegistry.mu.Lock()
	defer dstFDRegistry.mu.Unlock()
	dstFDRollLocked()
	if fd := state.fds[key]; fd != 0 {
		entry, ok := dstFDRegistry.fds[fd]
		if ok && entry.backend == state.backend && entry.epoch == epoch && entry.host == host && entry.proc == proc {
			return fd
		}
		delete(state.fds, key)
	}
	if dstFDRegistry.next >= dstVirtualFDBase+dstVirtualFDCount {
		panic("os: too many simulated file descriptors")
	}
	fd := dstFDRegistry.next
	dstFDRegistry.next++
	if state.fds == nil {
		state.fds = make(map[dstFDKey]int)
	}
	state.fds[key] = fd
	dstFDRegistry.fds[fd] = dstFDEntry{backend: state.backend, epoch: epoch, host: host, proc: proc}
	dstCoarseRecord(dstCoarseFDID(fd), true)
	// The file, not the derived state pointer, anchors the row across
	// this whole function (see dstFileStateOf).
	runtime.KeepAlive(file)
	return fd
}

func dstReleaseFD(file *file) {
	dstReleaseFDState(dstFileStateOf(file))
	runtime.KeepAlive(file)
}

// dstReleaseFDState is dstReleaseFD on the file's out-of-line state
// directly: the row's cleanup releases fds after the *file is already
// unreachable (dst_filestate.go).
func dstReleaseFDState(state *dstFileState) {
	if state == nil || state.fds == nil {
		return
	}
	type release struct {
		fd    int
		entry dstFDEntry
	}
	var releases []release
	dstFDRegistry.mu.Lock()
	dstFDRollLocked()
	for key, fd := range state.fds {
		entry, ok := dstFDRegistry.fds[fd]
		if ok && entry.backend == state.backend && entry.epoch == key.epoch && entry.host == key.host && entry.proc == key.proc {
			delete(dstFDRegistry.fds, fd)
			releases = append(releases, release{fd: fd, entry: entry})
		}
		delete(state.fds, key)
	}
	dstFDRegistry.mu.Unlock()
	slices.SortFunc(releases, func(a, b release) int { return cmp.Compare(a.fd, b.fd) })
	for _, rel := range releases {
		dstCoarseRecord(dstCoarseFDID(rel.fd), true)
		dstFlockReleaseFD(rel.entry, rel.fd)
	}
}

func dstReleaseBackendFDs(backend dstFileBackend) {
	type release struct {
		fd    int
		entry dstFDEntry
	}
	var releases []release
	dstFDRegistry.mu.Lock()
	dstFDRollLocked()
	for fd, entry := range dstFDRegistry.fds {
		if entry.backend == backend {
			delete(dstFDRegistry.fds, fd)
			releases = append(releases, release{fd: fd, entry: entry})
		}
	}
	dstFDRegistry.mu.Unlock()
	slices.SortFunc(releases, func(a, b release) int { return cmp.Compare(a.fd, b.fd) })
	for _, rel := range releases {
		dstCoarseRecord(dstCoarseFDID(rel.fd), true)
		dstFlockReleaseFD(rel.entry, rel.fd)
	}
}

// dstReleaseProcFDs sweeps the fd registry for entries ATTRIBUTED to proc.
// dstCloseProcFiles already released the fds of every file proc opened; what
// remains is the out-of-model residue of a *File shared across processes — an
// fd minted by proc on a file some OTHER process opened (fd entries key by the
// minting goroutine's node, open-file entries by the opener's). Sweeping those
// keeps the attribution invariant: no fd of a dead process survives teardown.
func dstReleaseProcFDs(proc uint32) {
	dstReleaseFDs(func(e dstFDEntry) bool { return e.proc == proc })
}

func dstFDHasFlockForProc(proc uint32) bool {
	type cand struct {
		fd    int
		entry dstFDEntry
	}
	var cands []cand
	dstFDRegistry.mu.Lock()
	dstFDRollLocked()
	for fd, entry := range dstFDRegistry.fds {
		if entry.proc == proc {
			cands = append(cands, cand{fd: fd, entry: entry})
		}
	}
	dstFDRegistry.mu.Unlock()
	for _, c := range cands {
		file, ok := c.entry.backend.(*dstFile)
		if !ok {
			continue
		}
		owner := dstFlockOwner{host: c.entry.host, proc: c.entry.proc, fd: c.fd}
		file.mu.Lock()
		node := file.node
		file.mu.Unlock()
		if node != nil {
			dstFS.mu.Lock()
			_, held := node.flock.holders[owner]
			if !held {
				held = node.ofd.hasOwner(file)
			}
			dstFS.mu.Unlock()
			if held {
				return true
			}
		}
	}
	return false
}

func dstReleaseFDs(match func(dstFDEntry) bool) {
	type release struct {
		fd    int
		entry dstFDEntry
	}
	var releases []release
	dstFDRegistry.mu.Lock()
	dstFDRollLocked()
	for fd, entry := range dstFDRegistry.fds {
		if match(entry) {
			delete(dstFDRegistry.fds, fd)
			releases = append(releases, release{fd: fd, entry: entry})
		}
	}
	dstFDRegistry.mu.Unlock()
	slices.SortFunc(releases, func(a, b release) int { return cmp.Compare(a.fd, b.fd) })
	for _, rel := range releases {
		dstCoarseRecord(dstCoarseFDID(rel.fd), true)
		dstFlockReleaseFD(rel.entry, rel.fd)
	}
}

func dstDropClosedNode(backend dstFileBackend) bool {
	switch b := backend.(type) {
	case *dstFile:
		return b.releaseResources(false)
	case *dstProcFile:
		b.dropClosedMount()
	}
	return true
}

func dstDropClosedNodeForce(backend dstFileBackend) {
	switch b := backend.(type) {
	case *dstFile:
		b.releaseResources(true)
	case *dstProcFile:
		b.dropClosedMount()
	}
}

func dstFDInVirtualRange(fd int) bool {
	return fd >= dstVirtualFDBase && fd < dstVirtualFDBase+dstVirtualFDCount
}

func dstFDLookupCurrent(fd int) (dstFDEntry, bool) {
	host, proc := dstFSCurrentNode()
	epoch := dstFSEpoch()
	dstFDRegistry.mu.Lock()
	dstFDRollLocked()
	entry, ok := dstFDRegistry.fds[fd]
	dstFDRegistry.mu.Unlock()
	if !ok || entry.epoch != epoch || entry.host != host || entry.proc != proc {
		return dstFDEntry{}, false
	}
	return entry, true
}

// dstFDLookup yields on dstCoarseFDID(fd) before reading dstFDRegistry so
// concurrent (*os.File).Fd() minting, Close(), and virtual-FD operations
// explore all reachable orderings regardless of goroutine spawn order.
func dstFDLookup(fd int) (entry dstFDEntry, handled bool, errno syscall.Errno) {
	if !dstFDInVirtualRange(fd) {
		// Non-virtual fds fall through to the host wrappers, which bottom out in
		// the fenced Syscall/RawSyscall trampolines — answering EBADF for
		// SYS_CLOSE (dstSyscallHostClose) and panicking uniformly on every other
		// raw host-fd operation (dstSyscallRefuse).
		return dstFDEntry{}, false, 0
	}
	if !dstFSActive() {
		return dstFDEntry{}, true, syscall.EBADF
	}
	dstCoarseDep(dstCoarseFDID(fd), false)
	entry, ok := dstFDLookupCurrent(fd)
	if !ok {
		return dstFDEntry{}, true, syscall.EBADF
	}
	return entry, true, 0
}

func dstFDErr(err error) syscall.Errno {
	if err == nil || errors.Is(err, io.EOF) {
		return 0
	}
	if errors.Is(err, poll.ErrFileClosing) {
		return syscall.EBADF
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno
	}
	return syscall.EIO
}

func dstFDCountResult(n int, err error) (int, syscall.Errno, bool) {
	if n > 0 {
		return n, 0, true
	}
	if errno := dstFDErr(err); errno != 0 {
		return -1, errno, true
	}
	return n, 0, true
}

func dstFDZeroRead(entry dstFDEntry, op uint8) syscall.Errno {
	if f, ok := entry.backend.(*dstFile); ok {
		f.coarseRecordAfterDep(false, false)
		f.diskDelay()
		if err := f.enter(); err != nil {
			return dstFDErr(err)
		}
		defer f.leave()
		if !f.rd {
			return syscall.EBADF
		}
		if f.node.isDir {
			return syscall.EISDIR
		}
		if f.node.isDevice() {
			return 0
		}
		if err := f.diskEIOOp(op); err != nil {
			return dstFDErr(err)
		}
		return 0
	}
	_, err := entry.backend.(*dstProcFile).readOp(nil, true)
	return dstFDErr(err)
}

func dstFDZeroWrite(entry dstFDEntry, op uint8) syscall.Errno {
	if f, ok := entry.backend.(*dstFile); ok {
		f.coarseRecordAfterDep(false, false)
		f.diskDelay()
		if err := f.enter(); err != nil {
			return dstFDErr(err)
		}
		defer f.leave()
		if !f.wr {
			return syscall.EBADF
		}
		if f.node.isDevice() {
			return 0
		}
		if err := f.diskEIOOp(op); err != nil {
			return dstFDErr(err)
		}
		return 0
	}
	_, err := entry.backend.(*dstProcFile).writeOp(true)
	return dstFDErr(err)
}

func dstFDRead(fd int, p []byte) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if len(p) == 0 {
		if errno := dstFDZeroRead(entry, dstFSOpRead); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	if f, ok := entry.backend.(*dstFile); ok {
		read, err := f.readOp(p, true)
		return dstFDCountResult(read, err)
	}
	read, err := entry.backend.(*dstProcFile).readOp(p, true)
	return dstFDCountResult(read, err)
}

func dstFDWrite(fd int, p []byte) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if len(p) == 0 {
		if errno := dstFDZeroWrite(entry, dstFSOpWrite); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	if f, ok := entry.backend.(*dstFile); ok {
		written, err := f.writeOp(p, false, true)
		return dstFDCountResult(written, err)
	}
	written, err := entry.backend.(*dstProcFile).writeOp(true)
	return dstFDCountResult(written, err)
}

func dstFDPread(fd int, p []byte, off int64) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if off < 0 {
		return -1, syscall.EINVAL, true
	}
	if len(p) == 0 {
		if errno := dstFDZeroRead(entry, dstFSOpPread); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	if f, ok := entry.backend.(*dstFile); ok {
		read, err := f.preadOp(p, off, true)
		return dstFDCountResult(read, err)
	}
	read, err := entry.backend.(*dstProcFile).preadOp(p, off, true)
	return dstFDCountResult(read, err)
}

func dstFDPwrite(fd int, p []byte, off int64) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if off < 0 {
		return -1, syscall.EINVAL, true
	}
	if len(p) == 0 {
		if errno := dstFDZeroWrite(entry, dstFSOpPwrite); errno != 0 {
			return -1, errno, true
		}
		return 0, 0, true
	}
	if f, ok := entry.backend.(*dstFile); ok {
		written, err := f.pwriteOp(p, off, true)
		return dstFDCountResult(written, err)
	}
	written, err := entry.backend.(*dstProcFile).pwriteOp(true)
	return dstFDCountResult(written, err)
}

func dstFDSeek(fd int, off int64, whence int) (int64, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	var newOff int64
	var err error
	if f, ok := entry.backend.(*dstFile); ok {
		newOff, err = f.seekOp(off, whence, true)
	} else {
		newOff, err = entry.backend.(*dstProcFile).seekOp(off, whence, true)
	}
	if errno := dstFDErr(err); errno != 0 {
		return -1, errno, true
	}
	return newOff, 0, true
}

func dstFDFsync(fd int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	if f, ok := entry.backend.(*dstFile); ok {
		return dstFDErr(f.syncOp(true)), true
	}
	return dstFDErr(entry.backend.(*dstProcFile).syncOp(true)), true
}

func dstFDFdatasync(fd int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	if file, ok := entry.backend.(*dstFile); ok {
		return dstFDErr(file.datasyncOp(true)), true
	}
	return dstFDErr(entry.backend.(*dstProcFile).syncOp(true)), true
}

func dstFDClose(fd int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	return dstFDErr(dstCloseBackendAfterDep(nil, entry.backend, true)), true
}

// dstFDFallocate backs the SYS_FALLOCATE dispatch (unix.Fallocate and
// syscall.Fallocate — one operation through the trampolines). vfs_fallocate's
// gate order: write access first (EBADF), then the file-type checks; a
// procfs-overlay fd answers EOPNOTSUPP (a filesystem without an ->fallocate
// op), and the mode allowlist lives with the tree backend.
func dstFDFallocate(fd int, mode int, off, length int64) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	f, ok := entry.backend.(*dstFile)
	if !ok {
		// The proc overlay is the only other fd-minting backend, and it is
		// read-only: FMODE_WRITE loses before procfs's missing ->fallocate
		// could answer, so every reachable proc fd is EBADF (argument gates
		// still come first, as in the tree backend).
		if off < 0 || length <= 0 {
			return syscall.EINVAL, true
		}
		if mode&^dstFallocSupportedMask != 0 {
			return syscall.EOPNOTSUPP, true
		}
		return syscall.EBADF, true
	}
	return dstFDErr(f.fallocateOp(mode, off, length, true)), true
}

// dstRenameat2 backs the raw SYS_RENAMEAT2 dispatch (the x/sys/unix
// Renameat2 path databases use for an atomic no-clobber publish). Flags
// allowlist per the partially-supported-syscall convention: 0 and
// RENAME_NOREPLACE are modeled; RENAME_EXCHANGE / RENAME_WHITEOUT (and any
// unknown bit) answer EINVAL — the kernel's own shape for a filesystem
// without the capability, so a caller's degradation path sees the errno it
// was written against. handled=false (inactive FS) sends the caller to the
// fence, mirroring every other hook.
func dstRenameat2(oldpath, newpath string, flags int) (syscall.Errno, bool) {
	const dstRenameNoreplace = 0x1
	if flags&^dstRenameNoreplace != 0 {
		// Answered before path resolution; a kernel filesystem lacking the
		// capability resolves paths first (missing source → ENOENT before
		// the capability EINVAL). Degradation ladders probe with existing
		// files, so the pre-lookup shape is indistinguishable there.
		return syscall.EINVAL, true
	}
	handled, err := dstRenameFlags(oldpath, newpath, flags&dstRenameNoreplace != 0)
	if !handled {
		return 0, false
	}
	if err == nil {
		return 0, true
	}
	if le, ok := err.(*LinkError); ok {
		err = le.Err
	}
	if e, ok := err.(syscall.Errno); ok {
		return e, true
	}
	// The one non-errno shape is the reserved-/proc refusal; the kernel
	// answers EPERM for a procfs rename.
	return syscall.EPERM, true
}
