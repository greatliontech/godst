// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"internal/strconv"
	"internal/stringslite"
	"slices"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// Per-(host, boot) VFS (vfsmount, dentry) mount table, synthetic
// /proc/{,self,thread-self,<pid>}/{mounts,mountinfo} renderers, and split-safe
// SYS_MOUNT / SYS_UMOUNT2 kernel operations.

const (
	dstStatfsExt4Magic  = 0xef53     // EXT4_SUPER_MAGIC
	dstStatfsProcMagic  = 0x9fa0     // PROC_SUPER_MAGIC
	dstStatfsNsfsMagic  = 0x6e736673 // NSFS_MAGIC
	dstStatfsTmpfsMagic = 0x01021994 // TMPFS_MAGIC

	// Linux mount(2) flags (include/uapi/linux/mount.h).
	dstMSRdonly      uintptr = 1 << 0
	dstMSNosuid      uintptr = 1 << 1
	dstMSNodev       uintptr = 1 << 2
	dstMSNoexec      uintptr = 1 << 3
	dstMSRemount     uintptr = 1 << 5
	dstMSNoatime     uintptr = 1 << 10
	dstMSNodiratime  uintptr = 1 << 11
	dstMSBind        uintptr = 1 << 12
	dstMSRec         uintptr = 1 << 14
	dstMSSilent      uintptr = 1 << 15
	dstMSRelatime    uintptr = 1 << 21
	dstMSStrictatime uintptr = 1 << 24
	dstMSLazytime    uintptr = 1 << 25

	dstMSMgcMask uintptr = 0xffff0000
	dstMSMgcVal  uintptr = 0xc0ed0000

	dstModeledMountFlags = dstMSRdonly | dstMSNosuid | dstMSNodev | dstMSNoexec |
		dstMSRemount | dstMSNoatime | dstMSNodiratime |
		dstMSBind | dstMSRec | dstMSSilent | dstMSRelatime | dstMSStrictatime |
		dstMSLazytime

	// Per-vfsmount flags (MNT_* / ST_* bit positions match statfs f_flags).
	dstMntReadonly    uint32 = 0x0001
	dstMntNosuid      uint32 = 0x0002
	dstMntNodev       uint32 = 0x0004
	dstMntNoexec      uint32 = 0x0008
	dstMntValid       uint32 = 0x0020 // ST_VALID in statfs.f_flags
	dstMntNoatime    uint32 = 0x0400
	dstMntNodiratime uint32 = 0x0800
	dstMntRelatime   uint32 = 0x1000

	// Linux umount2(2) flags.
	dstMntForce       = 0x1
	dstMntDetach      = 0x2
	dstMntExpire      = 0x4
	dstUmountNoFollow = 0x8
)

// dstPath is a (vfsmount, dentry) location in a simulated host's VFS mount
// namespace (Linux struct path).
type dstPath struct {
	mnt    *dstVFSMount
	dentry *dstFSDentry
}

// dstMountBackend is the extension seam for non-page-cache superblocks (such as
// future /dev/fuse mounts). Built-in ext4 root, tmpfs, and procfs superblocks
// leave backend nil. Caller holds dstFS.mu across all methods.
type dstMountBackend interface {
	superOptionsLocked() string
	statfsLocked() (bsize, blocks, bfree, bavail, files, ffree uint64, errno syscall.Errno)
	busyRefsLocked() int
	disconnectedLocked() bool
	onUnmountLocked(lazy bool)
	onFinalDrainLocked()
}

const dstTmpfsInlineSymlinkMax = 127 // Linux mm/shmem.c SHMEM_SYMLINK_INLINE_LEN - 1

// dstSuperblock models one mounted filesystem instance (Linux struct super_block).
// Multiple vfsmounts (via MS_BIND / MS_REC) may share one dstSuperblock.
type dstSuperblock struct {
	disk            *dstFSDisk
	fstype          string
	devMajor        uint32
	devMinor        uint32
	magic           int64
	root            *dstFSNode
	rootDentry      *dstFSDentry
	tmpfsNodes      []*dstFSNode
	readonly        bool // SB_RDONLY
	lazytime        bool // SB_LAZYTIME
	isTmpfs         bool
	isProc          bool
	hasSizeCap      atomic.Bool
	sizeCapPages    uint64 // tmpfs size= option in 4 KiB pages (0 = unlimited)
	hasInodeCap     atomic.Bool
	inodeCap        uint64   // tmpfs nr_inodes= option (0 = unlimited; >0 hard inode ceiling)
	modeOpt         FileMode // tmpfs root mode (defaults to ModeSticky | 0o777)
	writers         int      // sum of mnt.writers across all vfsmounts of this superblock
	attachedMounts  int      // vfsmounts currently attached in the host's mount namespace (!mnt.detached)
	activeMountRefs int      // vfsmounts still attached or holding openRefs/cwdRefs > 0
	backend         dstMountBackend
}

// dstVFSMount models one mount attachment in a host's mount tree (Linux struct mount).
type dstVFSMount struct {
	id             int
	sb             *dstSuperblock
	root           *dstFSDentry
	parent         *dstVFSMount
	mountpoint     *dstFSDentry // dentry in parent where attached (nil for "/" and synthetic "/proc")
	mountpointName string       // non-empty ("proc") only for synthetic overlay mounts without a parent dirent
	children       []*dstVFSMount
	source         string
	flags          uint32
	detached       bool
	expiring       bool
	sbRefHeld      bool
	openRefs       int // open *dstFile + *dstRoot + live MAP_SHARED references
	cwdRefs        int // live process working directories on this mount
	writers        int // open writable regular *dstFile + fdWritable MAP_SHARED references
}

// dstEncodeDev encodes (major, minor) into 64-bit Linux makedev format
// (matching glibc gnu_dev_makedev and golang.org/x/sys/unix.Mkdev across all
// 32 bits of major and minor, and reducing to minor when major == 0 &&
// minor < 256 so host 0's root disk 0:1 has st_dev == 1).
func dstEncodeDev(major, minor uint32) uint64 {
	return (uint64(major&0x00000fff) << 8) |
		(uint64(major&0xfffff000) << 32) |
		uint64(minor&0x000000ff) |
		(uint64(minor&0xffffff00) << 12)
}

func (disk *dstFSDisk) allocSubDevMinorLocked() uint32 {
	disk.nextSubDev++
	return 4096*disk.nextSubDev + disk.host + 1
}

func (disk *dstFSDisk) allocMountIDLocked() int {
	disk.nextMountID++
	return disk.nextMountID
}

func dstNewVFSMountLocked(disk *dstFSDisk, sb *dstSuperblock, rootDentry *dstFSDentry, parent *dstVFSMount, mpDentry *dstFSDentry, mpName, source string, flags uint32) *dstVFSMount {
	mnt := &dstVFSMount{
		id:             disk.allocMountIDLocked(),
		sb:             sb,
		root:           rootDentry,
		parent:         parent,
		mountpoint:     mpDentry,
		mountpointName: mpName,
		source:         source,
		flags:          flags,
		sbRefHeld:      true,
	}
	sb.attachedMounts++
	sb.activeMountRefs++
	if rootDentry != nil && rootDentry.node != nil {
		rootDentry.node.mountRefs++
	}
	if parent != nil {
		parent.children = append(parent.children, mnt)
	}
	disk.mounts = append(disk.mounts, mnt)
	return mnt
}

// initMountsLocked initializes (or resets on CrashHost reboot) the host's per-boot
// VFS mount table to "/" (ext4 root disk) and "/proc" (procfs). Caller holds dstFS.mu.
func (disk *dstFSDisk) initMountsLocked() {
	disk.nextMountID = 0
	disk.nextSubDev = 0
	disk.mounts = nil

	rootSB := &dstSuperblock{
		disk:       disk,
		fstype:     "ext4",
		devMajor:   0,
		devMinor:   disk.host + 1,
		magic:      dstStatfsExt4Magic,
		root:       disk.root,
		rootDentry: disk.rootDentry,
	}
	disk.rootSB = rootSB
	var assignSB func(*dstFSNode)
	seen := make(map[*dstFSNode]bool)
	assignSB = func(n *dstFSNode) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		n.sb = rootSB
		for _, c := range n.entries {
			assignSB(c)
		}
		for _, c := range n.syncedEntries {
			assignSB(c)
		}
	}
	assignSB(disk.root)

	rootMnt := dstNewVFSMountLocked(disk, rootSB, disk.rootDentry, nil, nil, "", "/dev/root", dstMntRelatime)

	procSB := &dstSuperblock{
		disk:     disk,
		fstype:   "proc",
		devMajor: 0,
		devMinor: disk.allocSubDevMinorLocked(),
		magic:    dstStatfsProcMagic,
		isProc:   true,
	}
	procMnt := dstNewVFSMountLocked(disk, procSB, nil, rootMnt, disk.rootDentry, "proc", "proc", dstMntNosuid|dstMntNodev|dstMntNoexec|dstMntRelatime)

	nsSB := &dstSuperblock{
		disk:     disk,
		fstype:   "nsfs",
		devMajor: 0,
		devMinor: disk.allocSubDevMinorLocked(),
		magic:    dstStatfsNsfsMagic,
		isProc:   true,
	}
	nsMnt := &dstVFSMount{
		id:     disk.allocMountIDLocked(),
		sb:     nsSB,
		source: "nsfs",
		flags:  dstMntNosuid | dstMntNodev | dstMntNoexec | dstMntRelatime,
	}

	disk.rootMnt = rootMnt
	disk.procMnt = procMnt
	disk.nsMnt = nsMnt
	disk.pipeMntID = disk.allocMountIDLocked()
	disk.procMPNode = &dstFSNode{
		disk:  disk,
		sb:    rootSB,
		isDir: true,
		mode:  ModeDir | 0o755,
		uid:   dstSimUID,
		gid:   dstSimGID,
	}
}

func (mnt *dstVFSMount) isReadonlyLocked() bool {
	return mnt != nil && (mnt.flags&dstMntReadonly != 0 || (mnt.sb != nil && mnt.sb.readonly))
}

func (mnt *dstVFSMount) checkWriteLocked() syscall.Errno {
	if mnt != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
		if mnt.sb != nil {
			dstCoarseRecord(uintptr(unsafe.Pointer(mnt.sb)), false)
		}
	}
	if mnt.isReadonlyLocked() {
		return syscall.EROFS
	}
	return 0
}

func (mnt *dstVFSMount) isDisconnectedLocked(allowTerminalMountpoint bool) syscall.Errno {
	if !allowTerminalMountpoint && mnt != nil && mnt.sb != nil && mnt.sb.backend != nil && mnt.sb.backend.disconnectedLocked() {
		return syscall.ENOTCONN
	}
	return 0
}

func (mnt *dstVFSMount) checkConnectedLocked(allowTerminalMountpoint bool) syscall.Errno {
	if mnt == nil || mnt.sb == nil || mnt.sb.backend == nil {
		return 0
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt.sb)), false)
	return mnt.isDisconnectedLocked(allowTerminalMountpoint)
}

func (mnt *dstVFSMount) checkDeviceOpenLocked() syscall.Errno {
	if mnt == nil {
		return 0
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
	if mnt.flags&dstMntNodev != 0 {
		return syscall.EACCES
	}
	return 0
}

func (mnt *dstVFSMount) touchLookupLocked(keepExpiry bool) {
	if mnt != nil && !keepExpiry {
		mnt.expiring = false
	}
}

func (mnt *dstVFSMount) statfsFlagsLocked() int64 {
	if mnt != nil {
		dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
		dstCoarseRecord(uintptr(unsafe.Pointer(mnt.sb)), false)
	}
	f := dstMntValid | (mnt.flags & (dstMntReadonly | dstMntNosuid | dstMntNodev | dstMntNoexec | dstMntNoatime | dstMntNodiratime | dstMntRelatime))
	if mnt.isReadonlyLocked() {
		f |= dstMntReadonly
	}
	return int64(f)
}

func (mnt *dstVFSMount) addOpenRefLocked(writable bool) {
	if mnt == nil {
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
	mnt.openRefs++
	if writable {
		mnt.writers++
		if mnt.sb != nil {
			dstCoarseRecord(uintptr(unsafe.Pointer(mnt.sb)), false)
			mnt.sb.writers++
		}
	}
}

func (mnt *dstVFSMount) dropOpenRefLocked(writable bool) {
	if mnt == nil {
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
	if writable {
		if mnt.writers > 0 {
			mnt.writers--
		}
		if mnt.sb != nil {
			dstCoarseRecord(uintptr(unsafe.Pointer(mnt.sb)), false)
			if mnt.sb.writers > 0 {
				mnt.sb.writers--
			}
		}
	}
	if mnt.openRefs > 0 {
		mnt.openRefs--
	}
	mnt.maybeReleaseSBRefLocked()
}

func (mnt *dstVFSMount) addCwdRefLocked() {
	if mnt == nil {
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
	mnt.cwdRefs++
}

func (mnt *dstVFSMount) dropCwdRefLocked() {
	if mnt == nil {
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), false)
	if mnt.cwdRefs > 0 {
		mnt.cwdRefs--
	}
	mnt.maybeReleaseSBRefLocked()
}

func (mnt *dstVFSMount) maybeReleaseSBRefLocked() {
	if !mnt.sbRefHeld || !mnt.detached || mnt.openRefs > 0 || mnt.cwdRefs > 0 {
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), true)
	mnt.sbRefHeld = false
	if mnt.root != nil && mnt.root.node != nil && mnt.root.node.mountRefs > 0 {
		mnt.root.node.mountRefs--
		dstNodeNotifyPinDropLocked(mnt.root.node)
	}
	sb := mnt.sb
	dstCoarseRecord(uintptr(unsafe.Pointer(sb)), sb.activeMountRefs <= 1)
	if sb.activeMountRefs > 0 {
		sb.activeMountRefs--
	}
	if sb.activeMountRefs == 0 {
		if sb.isTmpfs || sb.backend != nil {
			dstDestroyTmpfsSuperblockLocked(sb)
		}
		if sb.backend != nil {
			sb.backend.onFinalDrainLocked()
		}
	}
}

func (mnt *dstVFSMount) isBusyLocked() bool {
	if mnt.openRefs > 0 || mnt.cwdRefs > 0 || len(mnt.children) > 0 {
		return true
	}
	if mnt.sb != nil && mnt.sb.isProc && mnt.sb.disk != nil && mnt == mnt.sb.disk.procMnt {
		return true
	}
	if mnt.sb != nil && mnt.sb.backend != nil && mnt.sb.attachedMounts <= 1 && mnt.sb.backend.busyRefsLocked() > 0 {
		return true
	}
	return false
}

// dstDestroyTmpfsSuperblockLocked releases all directory links and backed
// regular-file page caches belonging to an unmounted tmpfs superblock once its
// last vfsmount reference drains. Caller holds dstFS.mu.
func dstDestroyTmpfsSuperblockLocked(sb *dstSuperblock) {
	seen := make(map[*dstFSNode]bool)
	var drop func(n *dstFSNode)
	drop = func(n *dstFSNode) {
		if n == nil || seen[n] {
			return
		}
		seen[n] = true
		if n.isDir {
			entries := n.entries
			synced := n.syncedEntries
			n.entries = nil
			n.syncedEntries = nil
			n.dentries = nil
			n.dirLinks = 0
			n.durableRefs = 0
			n.mountRefs = 0
			n.unlinked = true
			for _, c := range entries {
				drop(c)
			}
			for _, c := range synced {
				drop(c)
			}
			return
		}
		n.nlink = 0
		n.durableRefs = 0
		n.mountRefs = 0
		n.fifo = nil
		if n.isRegular() {
			dstNodeMaybeReleaseLocked(n)
		}
	}
	drop(sb.root)
	for _, n := range sb.tmpfsNodes {
		drop(n)
	}
	sb.tmpfsNodes = nil
}

// dstFollowMountLocked advances p to the topmost active VFS mount stacked on p
// (Linux fs/namei.c follow_mount).
func dstFollowMountLocked(p dstPath) dstPath {
	for p.mnt != nil && p.dentry != nil {
		var next *dstVFSMount
		for i := len(p.mnt.children) - 1; i >= 0; i-- {
			c := p.mnt.children[i]
			if c.mountpointName == "" && c.mountpoint == p.dentry {
				next = c
				break
			}
		}
		if next == nil {
			break
		}
		p = dstPath{mnt: next, dentry: next.root}
	}
	return p
}

// topChildAtLocked returns the topmost active child mount stacked on child
// component name inside (mnt, parentDentry), or nil if unmounted.
func (mnt *dstVFSMount) topChildAtLocked(parentDentry *dstFSDentry, name string) *dstVFSMount {
	if mnt == nil || parentDentry == nil || len(mnt.children) == 0 {
		return nil
	}
	childDentry := parentDentry.children[name]
	var cur *dstVFSMount
	for i := len(mnt.children) - 1; i >= 0; i-- {
		c := mnt.children[i]
		if c.mountpointName != "" {
			if c.mountpoint == parentDentry && c.mountpointName == name {
				cur = c
				break
			}
			continue
		}
		if childDentry != nil && c.mountpoint == childDentry {
			cur = c
			break
		}
	}
	if cur == nil {
		return nil
	}
	return dstFollowMountLocked(dstPath{mnt: cur, dentry: cur.root}).mnt
}

// isLocalMountpointLocked reports whether the directory entry at
// (parentDentry.node, base) is an active mountpoint on ANY live mount in disk's
// mount namespace (Linux fs/mount.h __is_local_mountpoint), governing EBUSY on
// unlink, rmdir, and rename across bind views and CrashTear dual-linked
// directory aliases while keeping sibling file hardlinks unlinkable.
func (disk *dstFSDisk) isLocalMountpointLocked(parentDentry *dstFSDentry, base string) bool {
	if disk == nil || parentDentry == nil || parentDentry.node == nil {
		return false
	}
	parentNode := parentDentry.node
	for _, m := range disk.mounts {
		if m.detached || m.mountpoint == nil || m.mountpoint.unlinked {
			continue
		}
		if m.mountpointName != "" {
			if m.mountpoint.node == parentNode && m.mountpointName == base {
				return true
			}
			continue
		}
		if m.mountpoint.parent != nil && m.mountpoint.parent.node == parentNode && m.mountpoint.name == base {
			return true
		}
	}
	return false
}

// dstPathConnectedLocked reports whether d lies within mnt.root's subtree
// (Linux fs/namei.c path_connected, guarding against bind-mount subdirectories
// renamed outside mnt.root).
func dstPathConnectedLocked(mnt *dstVFSMount, d *dstFSDentry) bool {
	if mnt == nil || mnt.root == nil || (mnt.sb != nil && mnt.root == mnt.sb.rootDentry) {
		return true
	}
	return dstDentryDescendsFrom(d, mnt.root)
}

// dstFollowDotDotLocked executes Linux fs/namei.c follow_dotdot from cur under
// root ceiling: ascending mounted roots up to ceiling (or a detached/root mount
// with parent == nil), stepping one physical parent dentry when not at a mount
// root (failing ENOENT when d.parent has escaped mnt.root via rename), and
// crossing any mounts stacked over the resulting directory when followMount is
// true.
func dstFollowDotDotLocked(cur, ceiling dstPath, noMounts, followMount, beneath bool) (dstPath, syscall.Errno) {
	if noMounts || cur.mnt == nil {
		d := cur.dentry
		if d == nil || d == ceiling.dentry || d.parent == nil {
			if beneath {
				return dstPath{}, syscall.EXDEV
			}
			return cur, 0
		}
		return dstPath{dentry: d.parent}, 0
	}
	mnt, d := cur.mnt, cur.dentry
	for {
		if mnt == ceiling.mnt && d == ceiling.dentry {
			if beneath {
				return dstPath{}, syscall.EXDEV
			}
			break
		}
		if d != mnt.root {
			if d == nil || d.parent == nil || !dstPathConnectedLocked(mnt, d.parent) {
				return dstPath{}, syscall.ENOENT
			}
			d = d.parent
			break
		}
		if mnt.parent == nil {
			if beneath {
				return dstPath{}, syscall.EXDEV
			}
			break
		}
		d = mnt.mountpoint
		mnt = mnt.parent
	}
	out := dstPath{mnt: mnt, dentry: d}
	if followMount {
		out = dstFollowMountLocked(out)
	}
	return out, 0
}

// dstFormatMountPathLocked formats p as an absolute path from the host's root
// mount (disk.rootMnt, disk.rootDentry) following Linux fs/d_path.c
// __prepend_path, returning ("", false) if p lies on a detached mount or
// inside an unlinked directory.
func dstFormatMountPathLocked(disk *dstFSDisk, p dstPath) (string, bool) {
	if p.mnt == nil || p.dentry == nil {
		return "", false
	}
	root := dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}
	var revBuf [16]string
	rev := revBuf[:0]
	cur := p
	for cur != root {
		if cur.dentry == cur.mnt.root {
			if cur.mnt.parent == nil {
				return "", false
			}
			cur = dstPath{mnt: cur.mnt.parent, dentry: cur.mnt.mountpoint}
			continue
		}
		if cur.dentry.unlinked || cur.dentry.node == nil || cur.dentry.node.unlinked || cur.dentry.parent == nil || cur.dentry.parent.node.entries[cur.dentry.name] != cur.dentry.node {
			return "", false
		}
		rev = append(rev, cur.dentry.name)
		cur = dstPath{mnt: cur.mnt, dentry: cur.dentry.parent}
	}
	if len(rev) == 0 {
		return "/", true
	}
	n := 0
	for _, s := range rev {
		n += 1 + len(s)
	}
	b := make([]byte, 0, n)
	for i := len(rev) - 1; i >= 0; i-- {
		b = append(b, '/')
		b = append(b, rev[i]...)
	}
	return string(b), true
}

// dstFormatFDPathLocked formats p as Linux fs/d_path.c d_path renders
// /proc/<pid>/fd/<n>: walking upward across parent mounts up to disk.rootMnt or
// a detached mount root (mnt.parent == nil), preserving unlinked dentry names,
// and appending " (deleted)" when p.dentry has been unlinked or its directory
// removed. Caller holds dstFS.mu.
func dstFormatFDPathLocked(disk *dstFSDisk, p dstPath) string {
	if p.mnt == nil || p.dentry == nil {
		return "/"
	}
	root := dstPath{mnt: disk.rootMnt, dentry: disk.rootDentry}
	var revBuf [16]string
	rev := revBuf[:0]
	cur := p
	for cur != root {
		if cur.mnt != nil && cur.dentry == cur.mnt.root {
			if cur.mnt.parent == nil || cur.mnt.mountpoint == nil {
				break
			}
			cur = dstPath{mnt: cur.mnt.parent, dentry: cur.mnt.mountpoint}
			continue
		}
		if cur.dentry == nil || cur.dentry.parent == nil {
			break
		}
		rev = append(rev, cur.dentry.name)
		cur = dstPath{mnt: cur.mnt, dentry: cur.dentry.parent}
	}
	deleted := p.dentry.isDeadLocked()
	if len(rev) == 0 {
		if deleted {
			return "/ (deleted)"
		}
		return "/"
	}
	n := 0
	for _, s := range rev {
		n += 1 + len(s)
	}
	if deleted {
		n += len(" (deleted)")
	}
	b := make([]byte, 0, n)
	for i := len(rev) - 1; i >= 0; i-- {
		b = append(b, '/')
		b = append(b, rev[i]...)
	}
	if deleted {
		b = append(b, " (deleted)"...)
	}
	return string(b)
}

func dstFormatSyntheticMountPointLocked(disk *dstFSDisk, mnt *dstVFSMount) (string, bool) {
	if mnt.mountpointName == "" {
		return dstFormatMountPathLocked(disk, dstPath{mnt: mnt, dentry: mnt.root})
	}
	base, ok := dstFormatMountPathLocked(disk, dstPath{mnt: mnt.parent, dentry: mnt.mountpoint})
	if !ok {
		return "", false
	}
	if base == "/" {
		return "/" + mnt.mountpointName, true
	}
	return base + "/" + mnt.mountpointName, true
}

func dstFormatDentryRelSBRootLocked(sb *dstSuperblock, d *dstFSDentry) string {
	if sb == nil || d == nil || d == sb.rootDentry {
		return "/"
	}
	var revBuf [16]string
	rev := revBuf[:0]
	for p := d; p != nil && p != sb.rootDentry; p = p.parent {
		rev = append(rev, p.name)
	}
	deleted := d.isDeadLocked()
	n := 0
	for _, s := range rev {
		n += 1 + len(s)
	}
	if deleted {
		n += len("//deleted")
	}
	b := make([]byte, 0, n)
	for i := len(rev) - 1; i >= 0; i-- {
		b = append(b, '/')
		b = append(b, rev[i]...)
	}
	if deleted {
		b = append(b, "//deleted"...)
	}
	return string(b)
}

func dstOctalEscape(dst []byte, s string, escapeHash bool) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\\' || (escapeHash && c == '#') {
			dst = append(dst, '\\',
				byte('0'+(c>>6)&7),
				byte('0'+(c>>3)&7),
				byte('0'+c&7))
			continue
		}
		dst = append(dst, c)
	}
	return dst
}

func dstAppendMntFlagTokens(dst []byte, flags uint32) []byte {
	if flags&dstMntNosuid != 0 {
		dst = append(dst, ",nosuid"...)
	}
	if flags&dstMntNodev != 0 {
		dst = append(dst, ",nodev"...)
	}
	if flags&dstMntNoexec != 0 {
		dst = append(dst, ",noexec"...)
	}
	if flags&dstMntNoatime != 0 {
		dst = append(dst, ",noatime"...)
	}
	if flags&dstMntNodiratime != 0 {
		dst = append(dst, ",nodiratime"...)
	}
	if flags&dstMntRelatime != 0 {
		dst = append(dst, ",relatime"...)
	}
	return dst
}

func dstAppendMntOptions(dst []byte, flags uint32) []byte {
	if flags&dstMntReadonly != 0 {
		dst = append(dst, "ro"...)
	} else {
		dst = append(dst, "rw"...)
	}
	return dstAppendMntFlagTokens(dst, flags)
}

func dstAppendSBOptsLocked(dst []byte, sb *dstSuperblock) []byte {
	if sb.lazytime {
		dst = append(dst, ",lazytime"...)
	}
	return dst
}

func dstAppendFSOptionsLocked(dst []byte, sb *dstSuperblock) []byte {
	if sb.isTmpfs {
		if sb.hasSizeCap.Load() {
			dst = append(dst, ",size="...)
			kib := sb.sizeCapPages * (dstPageSize / 1024)
			dst = append(dst, strconv.FormatUint(kib, 10)...)
			dst = append(dst, 'k')
		}
		if sb.hasInodeCap.Load() {
			dst = append(dst, ",nr_inodes="...)
			dst = append(dst, strconv.FormatUint(sb.inodeCap, 10)...)
		}
		if sb.modeOpt != ModeSticky|0o777 {
			dst = append(dst, ",mode="...)
			dst = dstAppendOctalMode(dst, sb.modeOpt)
		}
		dst = append(dst, ",uid=7777,gid=7777"...)
	} else if sb.backend != nil {
		if extra := sb.backend.superOptionsLocked(); extra != "" {
			dst = append(dst, ',')
			dst = append(dst, extra...)
		}
	}
	return dst
}

func dstAppendSuperOptionsLocked(dst []byte, sb *dstSuperblock) []byte {
	if sb.readonly {
		dst = append(dst, "ro"...)
	} else {
		dst = append(dst, "rw"...)
	}
	dst = dstAppendSBOptsLocked(dst, sb)
	return dstAppendFSOptionsLocked(dst, sb)
}

func dstAppendOctalMode(dst []byte, mode FileMode) []byte {
	m := syscallMode(mode)
	if m > 0o777 {
		return append(dst,
			byte('0'+(m>>9)&7),
			byte('0'+(m>>6)&7),
			byte('0'+(m>>3)&7),
			byte('0'+m&7))
	}
	return append(dst,
		byte('0'+(m>>6)&7),
		byte('0'+(m>>3)&7),
		byte('0'+m&7))
}

func dstFileModeFromPOSIX(u uint32) FileMode {
	m := FileMode(u & 0o777)
	if u&syscall.S_ISUID != 0 {
		m |= ModeSetuid
	}
	if u&syscall.S_ISGID != 0 {
		m |= ModeSetgid
	}
	if u&syscall.S_ISVTX != 0 {
		m |= ModeSticky
	}
	return m
}

// dstRenderProcMountsLocked renders /proc/{,self,thread-self,<pid>}/mounts
// (Linux fs/proc_namespace.c show_vfsmnt: 6 columns). Caller holds dstFS.mu.
func dstRenderProcMountsLocked(disk *dstFSDisk) []byte {
	var out []byte
	for _, mnt := range disk.mounts {
		mp, ok := dstFormatSyntheticMountPointLocked(disk, mnt)
		if !ok {
			continue
		}
		out = dstOctalEscape(out, mnt.source, true)
		out = append(out, ' ')
		out = dstOctalEscape(out, mp, false)
		out = append(out, ' ')
		out = dstOctalEscape(out, mnt.sb.fstype, true)
		out = append(out, ' ')
		if mnt.isReadonlyLocked() {
			out = append(out, "ro"...)
		} else {
			out = append(out, "rw"...)
		}
		out = dstAppendSBOptsLocked(out, mnt.sb)
		out = dstAppendMntFlagTokens(out, mnt.flags)
		out = dstAppendFSOptionsLocked(out, mnt.sb)
		out = append(out, " 0 0\n"...)
	}
	return out
}

// dstRenderProcMountinfoLocked renders /proc/{self,thread-self,<pid>}/mountinfo
// (Linux fs/proc_namespace.c show_mountinfo: 10 space-separated columns on
// private mounts with zero optional tagged fields). Caller holds dstFS.mu.
func dstRenderProcMountinfoLocked(disk *dstFSDisk) []byte {
	var out []byte
	for _, mnt := range disk.mounts {
		mp, ok := dstFormatSyntheticMountPointLocked(disk, mnt)
		if !ok {
			continue
		}
		parentID := mnt.id
		if mnt.parent != nil {
			parentID = mnt.parent.id
		}
		rootRel := "/"
		if !mnt.sb.isProc {
			rootRel = dstFormatDentryRelSBRootLocked(mnt.sb, mnt.root)
		}
		out = append(out, strconv.Itoa(mnt.id)...)
		out = append(out, ' ')
		out = append(out, strconv.Itoa(parentID)...)
		out = append(out, ' ')
		out = append(out, strconv.FormatUint(uint64(mnt.sb.devMajor), 10)...)
		out = append(out, ':')
		out = append(out, strconv.FormatUint(uint64(mnt.sb.devMinor), 10)...)
		out = append(out, ' ')
		out = dstOctalEscape(out, rootRel, false)
		out = append(out, ' ')
		out = dstOctalEscape(out, mp, false)
		out = append(out, ' ')
		out = dstAppendMntOptions(out, mnt.flags)
		out = append(out, " - "...)
		out = dstOctalEscape(out, mnt.sb.fstype, true)
		out = append(out, ' ')
		out = dstOctalEscape(out, mnt.source, true)
		out = append(out, ' ')
		out = dstAppendSuperOptionsLocked(out, mnt.sb)
		out = append(out, '\n')
	}
	return out
}

// Superblock capacity & space accounting (unifying physical root disk LimitDisk
// and tmpfs size= caps). Caller holds dstFS.mu (except recordCapDepLocked,
// which reads atomic hasSizeCap / disk.capped before taking dstFS.mu).
func (sb *dstSuperblock) hasExplicitSizeCap() bool {
	if sb.isTmpfs {
		return sb.hasSizeCap.Load()
	}
	return sb.disk.capped.Load()
}

func (sb *dstSuperblock) isCapped() bool {
	if sb.isTmpfs {
		return sb.hasSizeCap.Load() && sb.sizeCapPages > 0
	}
	return sb.disk.capped.Load()
}

func (sb *dstSuperblock) capPagesLocked() uint64 {
	if sb.isTmpfs {
		return sb.sizeCapPages
	}
	if sb.disk.capacity <= 0 {
		return 0
	}
	return uint64(sb.disk.capacity / dstPageSize)
}

func (sb *dstSuperblock) usageLocked(recordDep bool) (pages, inodes uint64) {
	if sb.isTmpfs {
		w := 0
		for _, n := range sb.tmpfsNodes {
			if !n.isTmpfsLiveLocked() {
				continue
			}
			sb.tmpfsNodes[w] = n
			w++
			inodes++
			if !n.isDir {
				if recordDep {
					dstCoarseNodeRecord(n, false)
				}
				pages += uint64(n.allocatedPagesLocked())
			}
		}
		clear(sb.tmpfsNodes[w:])
		sb.tmpfsNodes = sb.tmpfsNodes[:w]
		return pages, inodes
	}
	seen := make(map[*dstFSNode]bool)
	var walk func(n *dstFSNode)
	walk = func(n *dstFSNode) {
		if seen[n] {
			return
		}
		seen[n] = true
		inodes++
		if n.isDir {
			for _, c := range n.entries {
				walk(c)
			}
			return
		}
		if recordDep {
			dstCoarseNodeRecord(n, false)
		}
		pages += uint64(n.allocatedPagesLocked())
	}
	walk(sb.root)
	return pages, inodes
}

func (sb *dstSuperblock) freeBlocksLocked() int64 {
	capPages := sb.capPagesLocked()
	if capPages == 0 {
		return 0
	}
	usedPages, _ := sb.usageLocked(false)
	if usedPages >= capPages {
		return 0
	}
	return int64(capPages - usedPages)
}

func (sb *dstSuperblock) diskFullForCreate(needPages int64) bool {
	if !sb.isTmpfs {
		return sb.isCapped() && sb.freeBlocksLocked() == 0
	}
	if sb.hasInodeCap.Load() && sb.inodeCap > 0 {
		_, usedInodes := sb.usageLocked(false)
		if usedInodes >= sb.inodeCap {
			return true
		}
	}
	return needPages > 0 && sb.isCapped() && sb.freeBlocksLocked() < needPages
}

func (sb *dstSuperblock) recordCapDepLocked(write bool) {
	if sb.isTmpfs {
		dstCoarseRecord(uintptr(unsafe.Pointer(sb)), write && (sb.hasSizeCap.Load() || sb.hasInodeCap.Load()))
		return
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(sb.disk)), write && sb.disk.capped.Load())
}

const dstMntAtimeMask = dstMntNoatime | dstMntNodiratime | dstMntRelatime

func dstComputeMntFlags(flags uintptr, prevFlags uint32, remount bool) uint32 {
	var mf uint32
	if flags&dstMSRdonly != 0 {
		mf |= dstMntReadonly
	}
	if flags&dstMSNosuid != 0 {
		mf |= dstMntNosuid
	}
	if flags&dstMSNodev != 0 {
		mf |= dstMntNodev
	}
	if flags&dstMSNoexec != 0 {
		mf |= dstMntNoexec
	}
	if remount && flags&(dstMSNoatime|dstMSNodiratime|dstMSRelatime|dstMSStrictatime) == 0 {
		return mf | (prevFlags & dstMntAtimeMask)
	}
	if flags&dstMSNodiratime != 0 {
		mf |= dstMntNodiratime
	}
	if flags&dstMSNoatime != 0 {
		mf |= dstMntNoatime
	} else {
		mf |= dstMntRelatime
	}
	if flags&dstMSStrictatime != 0 {
		mf &^= dstMntRelatime | dstMntNoatime
	}
	return mf
}

const dstTmpfsMaxInodes = (^uint64(0)) / 1024 // Linux mm/shmem.c ULONG_MAX / BOGO_INODE_SIZE

type dstParsedMountOpts struct {
	sawRO       bool
	readonly    bool
	hasSizeCap  bool
	sizePages   uint64
	hasInodeCap bool
	inodes      uint64
	hasMode     bool
	mode        FileMode
}

func dstParseMountData(data string, allowTmpfs bool) (dstParsedMountOpts, syscall.Errno) {
	var out dstParsedMountOpts
	for len(data) > 0 {
		var tok string
		if idx := stringslite.IndexByte(data, ','); idx >= 0 {
			tok = data[:idx]
			data = data[idx+1:]
		} else {
			tok = data
			data = ""
		}
		if tok == "" {
			continue
		}
		switch {
		case tok == "ro":
			out.sawRO = true
			out.readonly = true
		case tok == "rw":
			out.sawRO = true
			out.readonly = false
		case allowTmpfs && stringslite.HasPrefix(tok, "mode="):
			u, ok := dstParseKstrtou32(tok[len("mode="):], 8)
			if !ok {
				return out, syscall.EINVAL
			}
			out.hasMode = true
			out.mode = dstFileModeFromPOSIX(u & 0o7777)
		case allowTmpfs && stringslite.HasPrefix(tok, "size="):
			sz, ok := dstMemparse(tok[len("size="):])
			if !ok {
				return out, syscall.EINVAL
			}
			out.hasSizeCap = true
			out.sizePages = 0
			if sz > 0 && sz <= ^uint64(0)-(dstPageSize-1) {
				out.sizePages = (sz + dstPageSize - 1) / dstPageSize
			}
		case allowTmpfs && stringslite.HasPrefix(tok, "uid="):
			u, ok := dstParseKstrtou32(tok[len("uid="):], 0)
			if !ok || u != dstSimUID {
				return out, syscall.EINVAL
			}
		case allowTmpfs && stringslite.HasPrefix(tok, "gid="):
			g, ok := dstParseKstrtou32(tok[len("gid="):], 0)
			if !ok || g != dstSimGID {
				return out, syscall.EINVAL
			}
		case allowTmpfs && tok == "inode64":
			// Accepted unprivileged tmpfs option.
		case allowTmpfs && stringslite.HasPrefix(tok, "nr_inodes="):
			cnt, ok := dstMemparse(tok[len("nr_inodes="):])
			if !ok || cnt > dstTmpfsMaxInodes {
				return out, syscall.EINVAL
			}
			out.hasInodeCap = true
			out.inodes = cnt
		default:
			return out, syscall.EINVAL
		}
	}
	return out, 0
}

// dstParseKstrtou32 matches Linux lib/kstrtox.c kstrtouint(s, base, &u32),
// supporting base 8 (fsparam_u32oct) and base 0 (fsparam_uid / fsparam_gid).
func dstParseKstrtou32(s string, base uint64) (uint32, bool) {
	if len(s) > 0 && s[len(s)-1] == '\n' {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[0] == '+' {
		s = s[1:]
	}
	if s == "" {
		return 0, false
	}
	if base == 0 {
		base = 10
		if s[0] == '0' {
			base = 8
			if len(s) >= 2 && (s[1] == 'x' || s[1] == 'X') {
				base = 16
				s = s[2:]
				if s == "" {
					return 0, false
				}
			}
		}
	}
	var acc uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			return 0, false
		}
		if d >= base {
			return 0, false
		}
		acc = acc*base + d
		if acc > 0xffffffff {
			return 0, false
		}
	}
	return uint32(acc), true
}

// dstMemparse matches Linux lib/cmdline.c memparse (simple_strtoull + [kKmMgGtTpPeE]
// saturating uint64) requiring full token consumption (*rest == '\0').
func dstMemparse(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	var shift uint
	switch s[len(s)-1] {
	case 'e', 'E':
		shift = 60
	case 'p', 'P':
		shift = 50
	case 't', 'T':
		shift = 40
	case 'g', 'G':
		shift = 30
	case 'm', 'M':
		shift = 20
	case 'k', 'K':
		shift = 10
	}
	if shift != 0 {
		s = s[:len(s)-1]
		if s == "" {
			return 0, false
		}
	}
	base := uint64(10)
	if s[0] == '0' {
		base = 8
		if len(s) >= 2 && (s[1] == 'x' || s[1] == 'X') {
			base = 16
			s = s[2:]
			if s == "" {
				return 0, false
			}
		}
	}
	var val uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		var d uint64
		switch {
		case c >= '0' && c <= '9':
			d = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			d = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			d = uint64(c-'A') + 10
		default:
			return 0, false
		}
		if d >= base {
			return 0, false
		}
		if val > (^uint64(0)-d)/base {
			val = ^uint64(0)
		} else {
			val = val*base + d
		}
	}
	if shift != 0 {
		if val > (^uint64(0))>>shift {
			val = ^uint64(0)
		} else {
			val <<= shift
		}
	}
	return val, true
}

func dstIsUnmodeledKernelFSType(fstype string) bool {
	if stringslite.HasPrefix(fstype, "fuse.") {
		return true
	}
	switch fstype {
	case "fuse", "overlay", "ext2", "ext3", "ext4", "xfs", "btrfs", "proc",
		"sysfs", "devtmpfs", "devpts", "cgroup", "cgroup2", "mqueue", "hugetlbfs",
		"ramfs", "securityfs", "tracefs", "debugfs", "bpf", "nsfs", "sockfs", "pipefs":
		return true
	}
	return false
}

// dstDentryDescendsFrom reports whether d equals or is a physical descendant of
// ancestor within the same superblock dentry tree.
func dstDentryDescendsFrom(d, ancestor *dstFSDentry) bool {
	for p := d; p != nil; p = p.parent {
		if p == ancestor {
			return true
		}
	}
	return false
}

// dstSysMount implements split-safe SYS_MOUNT inside a simulation bubble.
// handled=false refuses unmodeled flags or kernel filesystem types at the raw
// syscall fence (dstSyscallRefuse).
func dstSysMount(source string, hasSrc bool, target string, fstype string, hasFS bool, flags uintptr, data string) (syscall.Errno, bool) {
	if flags&dstMSMgcMask == dstMSMgcVal {
		flags &^= dstMSMgcMask
	}
	if flags&^dstModeledMountFlags != 0 {
		return 0, false
	}
	if flags&(dstMSBind|dstMSRemount) == dstMSBind {
		dstCoarsePathDep2(source, target, true)
		dstDiskDelayCheck(func(d *dstFSDisk) bool {
			tgtRes, tgtErr, tgtNonDisk := dstProbePathLocked(d, target, dstLookupAssertFinalSlash)
			if !tgtNonDisk {
				return false
			}
			if tgtErr != nil || tgtRes.procAbs != "" || tgtRes.node == nil || !hasSrc || source == "" {
				return true
			}
			_, _, srcNonDisk := dstProbePathLocked(d, source, dstLookupAssertFinalSlash)
			return srcNonDisk
		})
	} else {
		dstCoarsePathDep(target, true)
		dstDiskDelayPathFlags(target, dstLookupAssertFinalSlash)
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()

	if target == "" {
		return syscall.ENOENT, true
	}

	disk := dstFSDiskHere()
	res, errno := dstFSNameiHereFlagsLocked(target, dstLookupAssertFinalSlash|dstLookupAllowProc)
	if errno != nil {
		return errno.(syscall.Errno), true
	}
	if res.procAbs != "" || res.anonPipe != nil {
		return 0, false
	}
	if res.node == nil {
		return syscall.ENOENT, true
	}

	// 1. Remount (MS_REMOUNT, with or without MS_BIND).
	if flags&dstMSRemount != 0 {
		targetDentry := res.nodeDentry
		if targetDentry == nil && res.parentDentry != nil {
			targetDentry = res.parentDentry.children[res.base]
		}
		if res.mnt == nil || res.mnt.detached || targetDentry == nil || targetDentry != res.mnt.root {
			return syscall.EINVAL, true
		}
		dstCoarseRecord(uintptr(unsafe.Pointer(res.mnt)), true)
		if flags&dstMSBind != 0 {
			if flags&dstMSRdonly != 0 && res.mnt.flags&dstMntReadonly == 0 && res.mnt.writers > 0 {
				return syscall.EBUSY, true
			}
			res.mnt.flags = dstComputeMntFlags(flags, res.mnt.flags, true)
			return 0, true
		}
		if res.mnt.sb != nil {
			dstCoarseRecord(uintptr(unsafe.Pointer(res.mnt.sb)), true)
		}
		opts, optErrno := dstParseMountData(data, res.mnt.sb.isTmpfs)
		if optErrno != 0 {
			return optErrno, true
		}
		if res.mnt.sb.isTmpfs && opts.hasSizeCap && opts.sizePages > 0 {
			if res.mnt.sb.hasSizeCap.Load() && res.mnt.sb.sizeCapPages == 0 {
				return syscall.EINVAL, true
			}
			usedPages, _ := res.mnt.sb.usageLocked(true)
			if usedPages > opts.sizePages {
				return syscall.EINVAL, true
			}
		}
		if res.mnt.sb.isTmpfs && opts.hasInodeCap && opts.inodes > 0 {
			if res.mnt.sb.hasInodeCap.Load() && res.mnt.sb.inodeCap == 0 {
				return syscall.EINVAL, true
			}
			_, usedInodes := res.mnt.sb.usageLocked(true)
			if usedInodes > opts.inodes {
				return syscall.EINVAL, true
			}
		}
		wantSBRO := flags&dstMSRdonly != 0
		if opts.sawRO {
			wantSBRO = opts.readonly
		}
		if wantSBRO && res.mnt.sb.writers > 0 {
			return syscall.EBUSY, true
		}
		res.mnt.sb.readonly = wantSBRO
		res.mnt.sb.lazytime = flags&dstMSLazytime != 0
		if res.mnt.sb.isTmpfs && opts.hasSizeCap {
			res.mnt.sb.sizeCapPages = opts.sizePages
			res.mnt.sb.hasSizeCap.Store(true)
		}
		if res.mnt.sb.isTmpfs && opts.hasInodeCap {
			res.mnt.sb.inodeCap = opts.inodes
			res.mnt.sb.hasInodeCap.Store(true)
		}
		res.mnt.flags = dstComputeMntFlags(flags, res.mnt.flags, true)
		return 0, true
	}

	// 2. Bind mount (MS_BIND / MS_BIND|MS_REC).
	if flags&dstMSBind != 0 {
		if !hasSrc || source == "" {
			return syscall.EINVAL, true
		}
		srcRes, srcErr := dstFSNameiHereFlagsLocked(source, dstLookupAssertFinalSlash|dstLookupAllowProc)
		if srcErr != nil {
			return srcErr.(syscall.Errno), true
		}
		if srcRes.procAbs != "" || srcRes.anonPipe != nil {
			return 0, false
		}
		if srcRes.node == nil {
			return syscall.ENOENT, true
		}
		srcDentry := srcRes.nodeDentry
		if srcDentry == nil && srcRes.parentDentry != nil {
			srcDentry = srcRes.parentDentry.childLocked(srcRes.base, srcRes.node)
		}
		dstDentry := res.nodeDentry
		if dstDentry == nil && res.parentDentry != nil {
			dstDentry = res.parentDentry.childLocked(res.base, res.node)
		}
		targetPath := dstFollowMountLocked(dstPath{mnt: res.mnt, dentry: dstDentry})
		if targetPath.mnt == nil || targetPath.mnt.detached || targetPath.dentry == nil || targetPath.dentry.isDeadLocked() {
			return syscall.ENOENT, true
		}
		if srcRes.mnt == nil || srcRes.mnt.detached {
			return syscall.EINVAL, true
		}
		if srcRes.node.isDir != targetPath.dentry.node.isDir {
			return syscall.ENOTDIR, true
		}
		if srcDentry == nil || srcDentry.isDeadLocked() {
			return syscall.ENOENT, true
		}
		dstAttachBindMountLocked(disk, srcRes.mnt, srcDentry, targetPath.mnt, targetPath.dentry, flags&dstMSRec != 0)
		return 0, true
	}

	// 3. New filesystem mount (Linux path_mount ignores MS_REC on do_new_mount).
	if !hasFS {
		return syscall.EINVAL, true
	}
	if dstIsUnmodeledKernelFSType(fstype) {
		return 0, false
	}
	if fstype != "tmpfs" {
		return syscall.ENODEV, true
	}
	opts, optErrno := dstParseMountData(data, true)
	if optErrno != 0 {
		return optErrno, true
	}
	dstDentry := res.nodeDentry
	if dstDentry == nil && res.parentDentry != nil {
		dstDentry = res.parentDentry.childLocked(res.base, res.node)
	}
	targetPath := dstFollowMountLocked(dstPath{mnt: res.mnt, dentry: dstDentry})
	if targetPath.mnt == nil || targetPath.mnt.detached || targetPath.dentry == nil || targetPath.dentry.isDeadLocked() {
		return syscall.ENOENT, true
	}
	if !targetPath.dentry.node.isDir {
		return syscall.ENOTDIR, true
	}

	sbRO := flags&dstMSRdonly != 0
	if opts.sawRO {
		sbRO = opts.readonly
	}
	rootPerm := ModeSticky | 0o777
	if opts.hasMode {
		rootPerm = opts.mode
	}
	sb := &dstSuperblock{
		disk:         disk,
		fstype:       "tmpfs",
		devMajor:     0,
		devMinor:     disk.allocSubDevMinorLocked(),
		magic:        dstStatfsTmpfsMagic,
		readonly:     sbRO,
		lazytime:     flags&dstMSLazytime != 0,
		isTmpfs:      true,
		sizeCapPages: opts.sizePages,
		inodeCap:     opts.inodes,
		modeOpt:      rootPerm,
	}
	if opts.hasSizeCap {
		sb.hasSizeCap.Store(true)
	}
	if opts.hasInodeCap {
		sb.hasInodeCap.Store(true)
	}
	rootNode := dstFSNewNodeWithSB(disk, sb, ModeDir, rootPerm)
	rootNode.durableRefs = 1
	rootNode.dirLinks = 1
	sb.root = rootNode
	sb.rootDentry = &dstFSDentry{node: rootNode, name: "/"}

	srcName := "none"
	if hasSrc {
		srcName = dstCloneKernelString(source)
	}
	dstNewVFSMountLocked(disk, sb, sb.rootDentry, targetPath.mnt, targetPath.dentry, "", srcName, dstComputeMntFlags(flags, 0, false))
	return 0, true
}

func dstCloneSingleMountLocked(disk *dstFSDisk, srcMnt *dstVFSMount, rootDentry *dstFSDentry, parentMnt *dstVFSMount, mpDentry *dstFSDentry, mpName string) *dstVFSMount {
	return dstNewVFSMountLocked(disk, srcMnt.sb, rootDentry, parentMnt, mpDentry, mpName, srcMnt.source, srcMnt.flags)
}

func dstAttachBindMountLocked(disk *dstFSDisk, srcMnt *dstVFSMount, srcDentry *dstFSDentry, dstParentMnt *dstVFSMount, dstDentry *dstFSDentry, recursive bool) {
	if !recursive {
		dstCloneSingleMountLocked(disk, srcMnt, srcDentry, dstParentMnt, dstDentry, "")
		return
	}
	// Snapshot the pre-attach child mounts in the source subtree first so
	// self-binding an ancestor onto its own descendant terminates cleanly.
	type childSpec struct {
		orig     *dstVFSMount
		children []int
	}
	var specs []childSpec
	var collect func(m *dstVFSMount, minRoot *dstFSDentry) []int
	collect = func(m *dstVFSMount, minRoot *dstFSDentry) []int {
		var idxs []int
		for _, c := range m.children {
			if minRoot != nil && !dstDentryDescendsFrom(c.mountpoint, minRoot) {
				continue
			}
			sub := collect(c, nil)
			idx := len(specs)
			specs = append(specs, childSpec{orig: c, children: sub})
			idxs = append(idxs, idx)
		}
		return idxs
	}
	topChildren := collect(srcMnt, srcDentry)
	newTop := dstCloneSingleMountLocked(disk, srcMnt, srcDentry, dstParentMnt, dstDentry, "")
	var instantiate func(newParent *dstVFSMount, idxs []int)
	instantiate = func(newParent *dstVFSMount, idxs []int) {
		for _, idx := range idxs {
			sp := specs[idx]
			cloned := dstCloneSingleMountLocked(disk, sp.orig, sp.orig.root, newParent, sp.orig.mountpoint, sp.orig.mountpointName)
			instantiate(cloned, sp.children)
		}
	}
	instantiate(newTop, topChildren)
}

// dstSysUmount2 implements split-safe SYS_UMOUNT2 / SYS_UMOUNT inside a
// simulation bubble. Unknown flag bits outside 0xf are rejected upfront in
// dstRawDispatch (matching Linux ksys_umount before user_path_at).
func dstSysUmount2(target string, flags int) (syscall.Errno, bool) {
	var delayFlags dstLookupFlags
	if flags&dstUmountNoFollow != 0 {
		delayFlags = dstLookupNoFollow
	}
	dstCoarsePathDep(target, true)
	dstDiskDelayPathFlags(target, delayFlags)
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()

	if target == "" {
		return syscall.ENOENT, true
	}
	lookupFlags := dstLookupAllowProc | dstLookupMountpoint | dstLookupUmount | dstLookupAssertFinalSlash | delayFlags
	disk := dstFSDiskHere()
	res, errno := dstFSNameiHereFlagsLocked(target, lookupFlags)
	if errno != nil {
		return errno.(syscall.Errno), true
	}
	var mnt *dstVFSMount
	if res.anonPipe != nil {
		return syscall.EINVAL, true
	}
	if res.procAbs != "" {
		if res.procAbs != "/proc" {
			return syscall.EINVAL, true
		}
		mnt = res.mnt
		if mnt == nil || mnt.parent == nil || mnt.detached {
			return syscall.EINVAL, true
		}
	} else {
		if res.node == nil {
			return syscall.ENOENT, true
		}
		targetDentry := res.nodeDentry
		if targetDentry == nil && res.parentDentry != nil {
			targetDentry = res.parentDentry.children[res.base]
		}
		targetPath := dstFollowMountLocked(dstPath{mnt: res.mnt, dentry: targetDentry})
		mnt = targetPath.mnt
		if mnt == nil || targetPath.dentry == nil || targetPath.dentry != mnt.root || mnt.parent == nil || mnt.detached {
			return syscall.EINVAL, true
		}
	}
	dstCoarseRecord(uintptr(unsafe.Pointer(mnt)), true)

	if flags&dstMntExpire != 0 && flags&(dstMntDetach|dstMntForce) != 0 {
		return syscall.EINVAL, true
	}
	if flags&dstMntDetach != 0 {
		dstDetachMountSubtreeLocked(disk, mnt, true)
		return 0, true
	}
	if mnt.isBusyLocked() {
		mnt.expiring = false
		return syscall.EBUSY, true
	}
	if flags&dstMntExpire != 0 && !mnt.expiring {
		mnt.expiring = true
		return syscall.EAGAIN, true
	}
	dstDetachMountSubtreeLocked(disk, mnt, false)
	return 0, true
}

func dstDetachMountSubtreeLocked(disk *dstFSDisk, rootMnt *dstVFSMount, lazy bool) {
	if p := rootMnt.parent; p != nil {
		p.children = slices.DeleteFunc(p.children, func(c *dstVFSMount) bool { return c == rootMnt })
	}
	var detachRec func(m *dstVFSMount)
	detachRec = func(m *dstVFSMount) {
		dstCoarseRecord(uintptr(unsafe.Pointer(m)), true)
		children := m.children
		m.children = nil
		m.detached = true
		m.expiring = false
		m.parent = nil
		m.mountpoint = nil
		for _, c := range children {
			detachRec(c)
		}
		if m.sb != nil {
			if m.sb.backend != nil {
				dstCoarseRecord(uintptr(unsafe.Pointer(m.sb)), m.sb.attachedMounts <= 1)
			}
			if m.sb.attachedMounts > 0 {
				m.sb.attachedMounts--
			}
			if m.sb.attachedMounts == 0 && m.sb.backend != nil {
				m.sb.backend.onUnmountLocked(lazy)
			}
		}
		m.maybeReleaseSBRefLocked()
	}
	detachRec(rootMnt)
	disk.mounts = slices.DeleteFunc(disk.mounts, func(m *dstVFSMount) bool { return m.detached })
}
