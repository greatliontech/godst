// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"internal/filepathlite"
	"internal/poll"
	"internal/strconv"
	"internal/stringslite"
	isync "internal/sync"
	"io"
	"path"
	"syscall"
	"time"
	"unsafe" // go:linkname + coarse handle identities
)

//go:linkname dstPidStarttime runtime.dstPidStarttime
func dstPidStarttime(pid int32) (start uint64, slot uint32, ok bool)

//go:linkname dstHostBootIdent runtime.dstHostBootIdent
func dstHostBootIdent() (hi, lo uint64, host uint32, boot uint64, ok bool)

//go:linkname dstSelfPidNS runtime.dstSelfPidNS
func dstSelfPidNS() (ns uint32, ok bool)

// dstProcBootIDPath is the per-boot host identity leaf: a UUID constant within
// one boot of the calling goroutine's host, shared by its processes, and
// regenerated when the machine boots (first declaration, or Host re-declaration
// after CrashHost) — the cross-boot epoch discriminator. Derived
// deterministically from (run seed, host, boot count) in the runtime.
const dstProcBootIDPath = "/proc/sys/kernel/random/boot_id"

func dstProcLeafOwner(procAbs string) (uid, gid uint32) {
	if procAbs == dstProcBootIDPath {
		return 0, 0
	}
	return dstSimUID, dstSimGID
}

func dstProcDirExists(dir string) bool {
	switch dir {
	case "/", "/proc", "/proc/sys", "/proc/sys/kernel", "/proc/sys/kernel/random", "/proc/self/ns":
		return true
	}
	const prefix = "/proc/"
	if stringslite.HasPrefix(dir, prefix) {
		rest := dir[len(prefix):]
		if rest != "" && stringslite.IndexByte(rest, '/') < 0 {
			if pid, ok := dstProcResolvePID(rest); ok {
				_, _, ok = dstPidStarttime(int32(pid))
				return ok
			}
		}
	}
	return false
}

// dstProcOpenAbsFileLocked returns a generated procfs *File for the synthetic
// /proc surface DST models. Caller holds dstFS.mu.
func dstProcOpenAbsFileLocked(displayPath, procAbs string, mnt *dstVFSMount, flag int, inRoot, lastNorm bool) (*File, error) {
	// Unrooted O_CREATE slashed /proc check.
	if !inRoot && flag&O_CREATE != 0 && lastNorm && stringslite.HasSuffix(procAbs, "/") {
		trimmed := procAbs
		for len(trimmed) > 0 && trimmed[len(trimmed)-1] == '/' {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if dstProcDirExists(path.Dir(trimmed)) {
			return nil, syscall.EISDIR
		}
		_, _, errno := dstProcStatDataAbs(procAbs)
		return nil, errno
	}
	if procAbs == "/proc/mounts" {
		if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
			return nil, syscall.EEXIST
		}
		if flag&syscall.O_DIRECTORY != 0 {
			return nil, syscall.ENOTDIR
		}
		return nil, syscall.ELOOP
	}
	data, ident, errno := dstProcStatDataAbs(procAbs)
	if errno != 0 {
		return nil, errno
	}
	if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
		return nil, syscall.EEXIST
	}
	if flag&syscall.O_DIRECTORY != 0 {
		return nil, syscall.ENOTDIR
	}
	if flag&(O_WRONLY|O_RDWR|O_TRUNC) != 0 {
		return nil, syscall.EACCES
	}
	ownerUID, ownerGID := dstProcLeafOwner(procAbs)
	return dstNewFile(&dstProcFile{
		data:     data,
		name:     displayPath,
		ident:    ident,
		mnt:      mnt,
		ownerUID: ownerUID,
		ownerGID: ownerGID,
	}, displayPath), nil
}

func dstProcStatInfoAbsLocked(displayBase, procAbs string) (FileInfo, error) {
	if procAbs == "/proc/mounts" {
		_, _, host, boot, _ := dstHostBootIdent()
		ident := "/proc/mounts#e" + strconv.FormatUint(dstFSEpoch(), 10) + "#h" + strconv.Itoa(int(host)) + "#b" + strconv.FormatUint(boot, 10)
		return &dstFileInfo{
			name:  displayBase,
			size:  int64(len("self/mounts")),
			mode:  ModeSymlink | ModePerm,
			ident: ident,
			nlink: 1,
			uid:   0,
			gid:   0,
		}, nil
	}
	_, ident, errno := dstProcStatDataAbs(procAbs)
	if errno != 0 {
		return nil, errno
	}
	ownerUID, ownerGID := dstProcLeafOwner(procAbs)
	return &dstFileInfo{
		name:  displayBase,
		mode:  0o444,
		ident: ident,
		nlink: 1,
		uid:   ownerUID,
		gid:   ownerGID,
	}, nil
}

func dstProcChownAbs(procAbs string, uid, gid int, nofollow, inRoot bool) error {
	trimmed := procAbs
	for len(trimmed) > 0 && trimmed[len(trimmed)-1] == '/' {
		trimmed = trimmed[:len(trimmed)-1]
	}
	if trimmed == "/proc/mounts" {
		if !dstProcLeafExists(trimmed) {
			return syscall.ENOENT
		}
		if errno := dstCheckChownCred(0, uid, gid); errno != 0 {
			return errno
		}
		return nil
	}
	if trimmed == "/proc/self/ns/pid" {
		if !dstProcLeafExists(trimmed) {
			return syscall.ENOENT
		}
		trailingSlash := len(procAbs) > len(trimmed)
		if inRoot && (!nofollow || trailingSlash) {
			// Inside os.Root, following "/proc/self/ns/pid" (or asserting a
			// trailing slash via doInRoot checkSymlink) expands readlinkat's
			// magic "pid:[<ns>]" target relative to "/proc/self/ns", failing
			// ENOENT.
			return syscall.ENOENT
		}
		if trailingSlash {
			// Unrooted chown/lchown with a trailing slash traverses the magic
			// link to the non-directory nsfs inode and fails ENOTDIR.
			return syscall.ENOTDIR
		}
		// Lchown acts on the procfs magic symlink (owned by 7777:7777),
		// whereas Chown follows the magic link to the root-owned (0:0) nsfs
		// PID-namespace inode.
		ownerUID := uint32(0)
		if nofollow {
			ownerUID = dstSimUID
		}
		if errno := dstCheckChownCred(ownerUID, uid, gid); errno != 0 {
			return errno
		}
		return nil
	}
	if _, _, errno := dstProcStatDataAbs(procAbs); errno != 0 {
		return errno
	}
	ownerUID, _ := dstProcLeafOwner(procAbs)
	if errno := dstCheckChownCred(ownerUID, uid, gid); errno != 0 {
		return errno
	}
	return nil
}

// dstProcReadlinkAbs answers readlink for a canonical /proc path, shared by
// the plain and Root resolvers so the two surfaces cannot diverge: the ns/pid
// symlink's target; for a MODELED regular leaf (a stat file, boot_id) — not a
// symlink — the host kernel's answer, EINVAL when the leaf exists and its
// lookup errno (ENOENT dead pid, ENOTDIR trailing slash on an existing leaf)
// when it does not; the deterministic unsupported-surface answer elsewhere.
// A trailing slash on the ns/pid symlink itself takes the lookup-errno route
// too — the slash forces the resolver past the link, exactly as on the host.
func dstProcReadlinkAbs(abs string) (string, error) {
	if abs == "/proc/mounts" {
		if _, ok := dstSimGetpid(); !ok {
			return "", syscall.ENOENT
		}
		return "self/mounts", nil
	}
	if abs == "/proc/self/ns/pid" {
		if _, ok := dstSimGetpid(); !ok {
			return "", syscall.ENOENT
		}
		// The caller's pid-namespace identity: pid:[1] is the root namespace,
		// named namespaces (ProcessWith) have their interned identities —
		// the sibling-container model (design.md, pid namespaces).
		ns, ok := dstSelfPidNS()
		if !ok {
			return "", syscall.ENOENT
		}
		return "pid:[" + strconv.Itoa(int(ns)) + "]", nil
	}
	trimmed := abs
	for len(trimmed) > 0 && trimmed[len(trimmed)-1] == '/' {
		trimmed = trimmed[:len(trimmed)-1]
	}
	_, _, isTaskLeaf := dstProcTaskLeaf(trimmed)
	if isTaskLeaf || trimmed == dstProcBootIDPath || trimmed == "/proc/self/ns/pid" || trimmed == "/proc/mounts" {
		_, _, errno := dstProcStatDataAbs(abs)
		if errno == 0 {
			errno = syscall.EINVAL
		}
		return "", errno
	}
	return "", dstErrUnsupportedFS
}

// dstProcLeafExists reports whether the slash-trimmed proc path names a leaf
// that currently exists: a live pid's stat/mounts/mountinfo file, the
// /proc/mounts or ns/pid symlink of a live simulated pid, or the boot_id leaf.
func dstProcLeafExists(trimmed string) bool {
	if pidText, _, ok := dstProcTaskLeaf(trimmed); ok {
		pid, ok := dstProcResolvePID(pidText)
		if !ok {
			return false
		}
		_, _, ok = dstPidStarttime(int32(pid))
		return ok
	}
	if trimmed == "/proc/self/ns/pid" || trimmed == "/proc/mounts" {
		_, ok := dstSimGetpid()
		return ok
	}
	if trimmed == dstProcBootIDPath {
		_, _, _, _, ok := dstHostBootIdent()
		return ok
	}
	return false
}

func dstProcStatDataAbs(abs string) (data []byte, ident string, errno syscall.Errno) {
	if stringslite.HasSuffix(abs, "/") {
		// A trailing slash asserts directory-ness; on a proc LEAF that EXISTS
		// the host answers ENOTDIR (the filesystem section's trailing-slash
		// clause), and ENOENT elsewhere — including a leaf-shaped name whose
		// pid is dead: the kernel resolves the missing entry before the
		// trailing slash matters.
		trimmed := abs
		for len(trimmed) > 0 && trimmed[len(trimmed)-1] == '/' {
			trimmed = trimmed[:len(trimmed)-1]
		}
		if dstProcLeafExists(trimmed) {
			return nil, abs, syscall.ENOTDIR
		}
		return nil, abs, syscall.ENOENT
	}
	if abs == dstProcBootIDPath {
		hi, lo, host, boot, ok := dstHostBootIdent()
		if !ok {
			return nil, abs, syscall.ENOENT
		}
		data, ident := dstProcBootIDContents(hi, lo, host, boot)
		return data, ident, 0
	}
	pidText, leaf, ok := dstProcTaskLeaf(abs)
	if !ok {
		return nil, abs, syscall.ENOENT
	}
	pid, ok := dstProcResolvePID(pidText)
	if !ok {
		return nil, abs, syscall.ENOENT
	}
	start, slot, ok := dstPidStarttime(int32(pid))
	if !ok {
		return nil, abs, syscall.ENOENT
	}
	_, _, host, boot, _ := dstHostBootIdent()
	// The identity uses the canonical pid form scoped to (epoch, host, boot,
	// slot, start), so /proc/self/<leaf> and /proc/<own-pid>/<leaf> are one file
	// to SameFile within one task incarnation while distinct runs, machines,
	// reboots, and reused pids never share a procfs inode.
	ident = "/proc/" + strconv.Itoa(pid) + "/" + leaf + "#e" + strconv.FormatUint(dstFSEpoch(), 10) + "#h" + strconv.Itoa(int(host)) + "#b" + strconv.FormatUint(boot, 10) + "#s" + strconv.Itoa(int(slot)) + "#t" + strconv.FormatUint(start, 10)
	switch leaf {
	case "mounts":
		return dstRenderProcMountsLocked(dstFSDiskHere()), ident, 0
	case "mountinfo":
		return dstRenderProcMountinfoLocked(dstFSDiskHere()), ident, 0
	default:
		return []byte(dstProcStatContents(pid, start)), ident, 0
	}
}

// dstProcBootIDContents renders the boot_id leaf: the canonical lowercase
// 8-4-4-4-12 UUID text plus newline, exactly the host kernel's shape, with RFC
// 4122 version-4 and variant bits set over the deterministic 128-bit material.
// The SameFile identity is per (epoch, host, boot): each boot mounts a fresh
// procfs instance, and distinct machines or runs never share one.
func dstProcBootIDContents(hi, lo uint64, host uint32, boot uint64) (data []byte, ident string) {
	var b [16]byte
	for i := 0; i < 8; i++ {
		b[i] = byte(hi >> (56 - 8*i))
		b[8+i] = byte(lo >> (56 - 8*i))
	}
	b[6] = 0x40 | b[6]&0x0f // version 4
	b[8] = 0x80 | b[8]&0x3f // variant 10
	const hexdig = "0123456789abcdef"
	out := make([]byte, 0, 37)
	for i, c := range b {
		switch i {
		case 4, 6, 8, 10:
			out = append(out, '-')
		}
		out = append(out, hexdig[c>>4], hexdig[c&0xf])
	}
	out = append(out, '\n')
	return out, dstProcBootIDPath + "#e" + strconv.FormatUint(dstFSEpoch(), 10) + "#h" + strconv.Itoa(int(host)) + "#b" + strconv.FormatUint(boot, 10)
}

func dstProcTaskLeaf(abs string) (pidText, leaf string, ok bool) {
	const prefix = "/proc/"
	if !stringslite.HasPrefix(abs, prefix) {
		return "", "", false
	}
	rest := abs[len(prefix):]
	slash := stringslite.IndexByte(rest, '/')
	if slash <= 0 {
		return "", "", false
	}
	pidText = rest[:slash]
	leaf = rest[slash+1:]
	switch leaf {
	case "stat", "mounts", "mountinfo":
		return pidText, leaf, true
	}
	return "", "", false
}

func dstProcResolvePID(pidText string) (int, bool) {
	if pidText == "self" || pidText == "thread-self" {
		pid, ok := dstSimGetpid()
		return pid, ok && pid > 0
	}
	// Linux procfs's name_to_int rejects a leading zero ("0424242" is not a pid
	// entry), so a zero-padded alias never names a live pid here either.
	if pidText[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(pidText); i++ {
		if pidText[i] < '0' || pidText[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(pidText, 10, 32)
	if err != nil || n <= 0 {
		return 0, false
	}
	return int(n), true
}

func dstProcStatContents(pid int, start uint64) string {
	pidText := strconv.Itoa(pid)
	startText := strconv.FormatUint(start, 10)
	ppid := "1"
	if p, ok := dstSimGetppid(); ok {
		ppid = strconv.Itoa(p)
	}
	// Field 22 is starttime. The preceding fields are deterministic placeholders
	// for the Linux proc_pid_stat shape a liveness-recovery reader parses
	// (pid-reuse detection compares this starttime).
	return pidText + " (dst) R " + ppid + " 0 0 0 0 0 0 0 0 0 0 0 0 0 20 0 1 0 " + startText + "\n"
}

var _ dstFileBackend = (*dstProcFile)(nil)

type dstProcFile struct {
	mu        isync.KernelMutex
	data      []byte
	name      string
	ident     string
	mnt       *dstVFSMount
	ownerUID  uint32
	ownerGID  uint32
	off       int64
	epoch     uint64
	closed    bool
	closeSync uint64
}

func (f *dstProcFile) coarseStep(write, afterDep bool) {
	if !dstFSActive() {
		return
	}
	if afterDep {
		dstCoarseRecord(uintptr(unsafe.Pointer(f)), write)
		return
	}
	dstCoarseDep(uintptr(unsafe.Pointer(f)), write)
}

func (f *dstProcFile) coarseDep(write bool) {
	f.coarseStep(write, false)
}

func (f *dstProcFile) liveLocked() bool {
	return !f.closed && dstFSActive() && f.epoch != 0 && f.epoch == dstFSEpoch()
}

func (f *dstProcFile) acquireCloseSyncLocked() {
	if f.closed && dstFSActive() && f.epoch == dstFSEpoch() {
		dstKernelRaceAcquire(unsafe.Pointer(&f.closeSync))
	}
}

func (f *dstProcFile) read(b []byte) (n int, err error) {
	return f.readOp(b, false)
}

func (f *dstProcFile) readOp(b []byte, afterDep bool) (n int, err error) {
	f.coarseStep(true, afterDep)
	var kbuf []byte
	err = func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.liveLocked() {
			f.acquireCloseSyncLocked()
			return poll.ErrFileClosing
		}
		if len(b) == 0 {
			return nil
		}
		if f.off >= int64(len(f.data)) {
			return io.EOF
		}
		avail := min(int64(len(b)), int64(len(f.data))-f.off)
		kbuf = f.data[f.off : f.off+avail]
		f.off += avail
		return nil
	}()
	if len(kbuf) > 0 {
		n = copy(b, kbuf)
	}
	return n, err
}

func (f *dstProcFile) pread(b []byte, off int64) (n int, err error) {
	return f.preadOp(b, off, false)
}

func (f *dstProcFile) preadOp(b []byte, off int64, afterDep bool) (n int, err error) {
	f.coarseStep(false, afterDep)
	var kbuf []byte
	err = func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.liveLocked() {
			f.acquireCloseSyncLocked()
			return poll.ErrFileClosing
		}
		if off < 0 {
			return syscall.EINVAL
		}
		if off >= int64(len(f.data)) {
			return io.EOF
		}
		avail := min(int64(len(b)), int64(len(f.data))-off)
		kbuf = f.data[off : off+avail]
		return nil
	}()
	if len(kbuf) > 0 {
		n = copy(b, kbuf)
	}
	return n, err
}

func (f *dstProcFile) write([]byte) (int, error) {
	return f.writeOp(false)
}

func (f *dstProcFile) writeOp(afterDep bool) (int, error) {
	if err := f.closedErrorAfterDep(afterDep); err != nil {
		return 0, err
	}
	return 0, syscall.EBADF
}

func (f *dstProcFile) pwrite([]byte, int64) (int, error) {
	return f.pwriteOp(false)
}

func (f *dstProcFile) pwriteOp(afterDep bool) (int, error) {
	if err := f.closedErrorAfterDep(afterDep); err != nil {
		return 0, err
	}
	return 0, syscall.EBADF
}

func (f *dstProcFile) truncate(int64) error {
	if err := f.closedError(); err != nil {
		return err
	}
	return syscall.EINVAL
}

func (f *dstProcFile) sync() error {
	return f.syncOp(false)
}

func (f *dstProcFile) syncOp(afterDep bool) error {
	if err := f.closedErrorAfterDep(afterDep); err != nil {
		return err
	}
	return syscall.EINVAL
}

func (f *dstProcFile) readdir(int, readdirMode, bool) ([]string, []DirEntry, []FileInfo, error) {
	if err := f.closedError(); err != nil {
		return nil, nil, nil, err
	}
	return nil, nil, nil, syscall.ENOTDIR
}

func (f *dstProcFile) chdirHandle() error {
	if err := f.closedError(); err != nil {
		return err
	}
	return syscall.ENOTDIR
}

func (f *dstProcFile) chmodHandle(FileMode) error {
	if err := f.closedError(); err != nil {
		return err
	}
	return syscall.EPERM
}

func (f *dstProcFile) chownHandle(uid, gid int) error {
	if err := f.closedError(); err != nil {
		return err
	}
	if errno := dstCheckChownCred(f.ownerUID, uid, gid); errno != 0 {
		return errno
	}
	return nil
}

func (f *dstProcFile) closedError() error {
	return f.closedErrorAfterDep(false)
}

func (f *dstProcFile) closedErrorAfterDep(afterDep bool) error {
	f.coarseStep(false, afterDep)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.liveLocked() {
		f.acquireCloseSyncLocked()
		return poll.ErrFileClosing
	}
	return nil
}

func (f *dstProcFile) seek(offset int64, whence int) (int64, error) {
	return f.seekOp(offset, whence, false)
}

func (f *dstProcFile) seekOp(offset int64, whence int, afterDep bool) (int64, error) {
	f.coarseStep(true, afterDep)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.liveLocked() {
		f.acquireCloseSyncLocked()
		return 0, poll.ErrFileClosing
	}
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = f.off
	case io.SeekEnd:
		base = int64(len(f.data))
	default:
		return 0, syscall.EINVAL
	}
	pos := base + offset
	if pos < 0 {
		return 0, syscall.EINVAL
	}
	f.off = pos
	return pos, nil
}

func (f *dstProcFile) stat() (FileInfo, error) {
	return f.statOp(false)
}

func (f *dstProcFile) statOp(afterDep bool) (FileInfo, error) {
	f.coarseStep(false, afterDep)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.liveLocked() {
		f.acquireCloseSyncLocked()
		return nil, poll.ErrFileClosing
	}
	return &dstFileInfo{
		name:  filepathlite.Base(f.name),
		mode:  0o444,
		ident: f.ident,
		nlink: 1,
		uid:   f.ownerUID,
		gid:   f.ownerGID,
	}, nil
}

func (f *dstProcFile) closeFile() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		f.acquireCloseSyncLocked()
		return poll.ErrFileClosing
	}
	f.closed = true
	if dstFSActive() && f.epoch == dstFSEpoch() {
		dstKernelRaceReleaseMerge(unsafe.Pointer(&f.closeSync))
	}
	return nil
}

func (f *dstProcFile) dropClosedMount() {
	f.mu.Lock()
	var mnt *dstVFSMount
	var epoch uint64
	if f.closed && f.mnt != nil {
		mnt = f.mnt
		epoch = f.epoch
		f.mnt = nil
	}
	f.mu.Unlock()
	if mnt == nil {
		return
	}
	dstFS.mu.Lock()
	if dstFS.disks != nil && epoch == dstFSEpoch() {
		mnt.dropOpenRefLocked(false)
	}
	dstFS.mu.Unlock()
}

func (f *dstProcFile) setDeadline(rd, wd bool, t time.Time) error {
	f.coarseDep(false)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.liveLocked() {
		f.acquireCloseSyncLocked()
		return poll.ErrFileClosing
	}
	return poll.ErrNoDeadline
}
