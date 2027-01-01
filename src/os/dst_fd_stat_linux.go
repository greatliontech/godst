// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import "syscall"

const dstStatfsTotalFiles = 1 << 20

// dstStatDev converts the simulated host id to the arch's st_dev field width
// (uint64 on most Linux arches, uint32 on mips) without per-arch files: the
// zero-valued field pins T. Host ids are small; +1 keeps device 0 unused.
func dstStatNlink[T ~uint32 | ~uint64](_ T, n int) T { return T(n) }

func dstStatDev[T ~uint32 | ~uint64](_ T, dev uint64) T {
	return T(dev)
}

func dstStatfsVal[T ~int32 | ~uint32 | ~int64](_ T, v int64) T {
	return T(v)
}

func dstTimespecVal[T ~int32 | ~int64](_ T, v int64) T {
	return T(v)
}

func dstFDFstat(fd int, stat *syscall.Stat_t) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookupMode(fd, true)
	if !handled || errno != 0 {
		return errno, handled
	}
	var dfi dstFileInfo
	var err error
	switch b := entry.backend.(type) {
	case *dstFile:
		dfi, err = b.statValForState(nil, true)
	case *dstPipeEnd:
		dfi, err = b.statValForState(nil, true)
	default:
		dfi, err = entry.backend.(*dstProcFile).statValForState(nil, true)
	}
	if errno := dstFDErr(err); errno != 0 {
		return errno, true
	}
	if stat == nil {
		return syscall.EFAULT, true
	}
	dstFillStatFromInfo(stat, &dfi)
	return 0, true
}

func dstFillStatFromInfo(stat *syscall.Stat_t, dfi *dstFileInfo) {
	*stat = syscall.Stat_t{}
	stat.Size = dfi.size
	stat.Nlink = dstStatNlink(stat.Nlink, max(dfi.nlink, 1))
	stat.Blksize = 4096
	stat.Uid = dfi.uid
	stat.Gid = dfi.gid
	if dfi.hasTree {
		// (st_dev, st_ino) is the file-identity pair inode-keyed SUTs require.
		// VFS nodes and anonymous pipefs pipes populate synthetic device and
		// inode numbers, whereas /proc overlay entries keep (dev, ino) zero.
		stat.Dev = dstStatDev(stat.Dev, dstEncodeDev(0, dfi.devMinor))
		stat.Ino = dfi.ino
		dstSetStatIno32(stat, dfi.ino)
		stat.Blocks = dfi.blocks
		if !dfi.isDir {
			// The live hard-link count; 0 for an unlinked-but-open file,
			// as fstat(2) reports. Nlink's width is per-arch.
			stat.Nlink = dstStatNlink(stat.Nlink, dfi.nlink)
		}
	}
	stat.Mode = syscallMode(dfi.mode)
	switch {
	case dfi.isDir:
		stat.Mode |= syscall.S_IFDIR
		// A directory's link count is at least 2 ("." and its parent's entry);
		// per-subdirectory increments are not modeled (recorded in the spec).
		stat.Nlink = 2
	case dfi.mode&ModeCharDevice != 0:
		// The simulated /dev/null. st_rdev is the DEVICE's identity, fixed by
		// Linux at (major 1, minor 3) — machine-independent, unlike st_dev
		// (host-verified rdev shape; minor lives in the low byte, major in
		// the next twelve bits for small numbers).
		stat.Mode |= syscall.S_IFCHR
		stat.Rdev = 1<<8 | 3
	case dfi.mode&ModeSymlink != 0:
		stat.Mode |= syscall.S_IFLNK
	case dfi.mode&ModeNamedPipe != 0:
		stat.Mode |= syscall.S_IFIFO
	case dfi.mode&ModeSocket != 0:
		stat.Mode |= syscall.S_IFSOCK
	default:
		stat.Mode |= syscall.S_IFREG
	}
	if !dfi.modTime.IsZero() {
		// Proc-overlay entries keep zero timestamps so a synthetic zero
		// time.Time never turns into a negative epoch offset, while extreme
		// 64-bit timestamps convert via Unix and Nanosecond without int64
		// UnixNano overflow.
		var ts syscall.Timespec
		ts.Sec = dstTimespecVal(ts.Sec, dfi.modTime.Unix())
		ts.Nsec = dstTimespecVal(ts.Nsec, int64(dfi.modTime.Nanosecond()))
		stat.Mtim = ts
		stat.Atim = ts
		stat.Ctim = ts
	}
}

func (fi *dstFileInfo) Sys() any {
	var st syscall.Stat_t
	dstFillStatFromInfo(&st, fi)
	return &st
}

func dstFillSuperblockStatfsLocked(buf *syscall.Statfs_t, host uint32, mnt *dstVFSMount, sb *dstSuperblock) syscall.Errno {
	if sb.backend != nil {
		bsize, blocks, bfree, bavail, files, ffree, errno := sb.backend.statfsLocked()
		if errno != 0 {
			return errno
		}
		if bsize == 0 {
			bsize = dstPageSize
		}
		*buf = syscall.Statfs_t{}
		buf.Type = dstStatfsVal(buf.Type, sb.magic)
		buf.Bsize = dstStatfsVal(buf.Bsize, int64(bsize))
		buf.Frsize = dstStatfsVal(buf.Frsize, int64(bsize))
		buf.Namelen = dstStatfsVal(buf.Namelen, 255)
		buf.Flags = dstStatfsVal(buf.Flags, mnt.statfsFlagsLocked())
		buf.Blocks = blocks
		buf.Bfree = bfree
		buf.Bavail = bavail
		buf.Files = files
		buf.Ffree = ffree
		buf.Fsid.X__val[0] = int32(host) + 1
		buf.Fsid.X__val[1] = int32(sb.devMinor)
		return 0
	}

	usedPages, usedInodes := sb.usageLocked(true)
	var totalPages, freePages uint64
	if sb.hasExplicitSizeCap() {
		totalPages = sb.capPagesLocked()
		if usedPages < totalPages {
			freePages = totalPages - usedPages
		}
	} else {
		defPages := uint64(1) << 25
		if dstSMaxBytes > 0 {
			defPages = uint64(dstSMaxBytes / dstPageSize)
		}
		totalPages = max(usedPages, defPages)
		freePages = totalPages - usedPages
	}
	var totalFiles, freeFiles uint64
	if sb.isTmpfs && sb.hasInodeCap.Load() {
		totalFiles = sb.inodeCap
		if usedInodes < totalFiles {
			freeFiles = totalFiles - usedInodes
		}
	} else {
		totalFiles = max(usedInodes, uint64(dstStatfsTotalFiles))
		freeFiles = totalFiles - usedInodes
	}

	*buf = syscall.Statfs_t{}
	buf.Type = dstStatfsVal(buf.Type, sb.magic)
	buf.Bsize = dstStatfsVal(buf.Bsize, dstPageSize)
	buf.Frsize = dstStatfsVal(buf.Frsize, dstPageSize)
	buf.Namelen = dstStatfsVal(buf.Namelen, 255)
	buf.Flags = dstStatfsVal(buf.Flags, mnt.statfsFlagsLocked())
	buf.Blocks = totalPages
	buf.Bfree = freePages
	buf.Bavail = freePages
	buf.Files = totalFiles
	buf.Ffree = freeFiles
	buf.Fsid.X__val[0] = int32(host) + 1
	if sb != nil && sb.disk != nil && sb != sb.disk.rootSB {
		buf.Fsid.X__val[1] = int32(sb.devMinor)
	}
	return 0
}

func dstFillProcStatfsLocked(buf *syscall.Statfs_t, mnt *dstVFSMount) {
	*buf = syscall.Statfs_t{}
	magic := int64(dstStatfsProcMagic)
	if mnt != nil && mnt.sb != nil && mnt.sb.magic != 0 {
		magic = mnt.sb.magic
	}
	buf.Type = dstStatfsVal(buf.Type, magic)
	buf.Bsize = dstStatfsVal(buf.Bsize, dstPageSize)
	buf.Frsize = dstStatfsVal(buf.Frsize, dstPageSize)
	buf.Namelen = dstStatfsVal(buf.Namelen, 255)
	flags := int64(dstMntValid | dstMntNosuid | dstMntNodev | dstMntNoexec | dstMntRelatime)
	if mnt != nil {
		flags = mnt.statfsFlagsLocked()
	}
	buf.Flags = dstStatfsVal(buf.Flags, flags)
}

func dstFillPipefsStatfs(buf *syscall.Statfs_t, host uint32) {
	*buf = syscall.Statfs_t{}
	buf.Type = dstStatfsVal(buf.Type, dstStatfsPipefsMagic)
	buf.Bsize = dstStatfsVal(buf.Bsize, dstPageSize)
	buf.Frsize = dstStatfsVal(buf.Frsize, dstPageSize)
	buf.Namelen = dstStatfsVal(buf.Namelen, 255)
	buf.Flags = dstStatfsVal(buf.Flags, int64(dstMntValid))
	buf.Fsid.X__val[0] = int32(host) + 1
	buf.Fsid.X__val[1] = int32(dstPipefsDevMinor(host))
}

func dstStatfs(path string, buf *syscall.Statfs_t) (syscall.Errno, bool) {
	dstCoarsePathDep(path, false)
	dstDiskDelayPath(path)
	var kbuf syscall.Statfs_t
	errno := func() syscall.Errno {
		dstFS.mu.Lock()
		defer dstFS.mu.Unlock()
		dstFSRoll()
		res, nameiErr := dstFSNameiHereFlagsLocked(path, dstLookupAssertFinalSlash|dstLookupAllowProc|dstLookupNoDentry)
		if nameiErr != nil {
			return nameiErr.(syscall.Errno)
		}
		if res.anonPipe != nil {
			if buf == nil {
				return syscall.EFAULT
			}
			dstFillPipefsStatfs(&kbuf, res.anonPipe.host)
			return 0
		}
		if res.procAbs != "" {
			if buf == nil {
				return syscall.EFAULT
			}
			dstFillProcStatfsLocked(&kbuf, res.procEntry.mnt)
			return 0
		}
		node := res.node
		if node == nil {
			return syscall.ENOENT
		}
		if buf == nil {
			return syscall.EFAULT
		}
		host, _ := dstFSCurrentNode()
		sb := node.sb
		if res.mnt != nil && res.mnt.sb != nil {
			sb = res.mnt.sb
		}
		sb.recordCapDepLocked(false)
		return dstFillSuperblockStatfsLocked(&kbuf, host, res.mnt, sb)
	}()
	if errno != 0 {
		return errno, true
	}
	*buf = kbuf
	return 0, true
}

func dstFDFstatfs(fd int, buf *syscall.Statfs_t) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookupMode(fd, true)
	if !handled || errno != 0 {
		return errno, handled
	}
	var kbuf syscall.Statfs_t
	switch b := entry.backend.(type) {
	case *dstFile:
		b.coarseRecordAfterDep(false, false)
		dstCoarseRecord(dstCoarseNamespaceForHost(entry.host), false)
		errno = func() syscall.Errno {
			if err := b.enter(); err != nil {
				return dstFDErr(err)
			}
			defer b.leave()
			if buf == nil {
				return syscall.EFAULT
			}
			sb := b.node.sb
			if b.mnt != nil && b.mnt.sb != nil {
				sb = b.mnt.sb
			}
			sb.recordCapDepLocked(false)
			return dstFillSuperblockStatfsLocked(&kbuf, entry.host, b.mnt, sb)
		}()
		if errno != 0 {
			return errno, true
		}
		*buf = kbuf
		return 0, true
	case *dstPipeEnd:
		b.coarseStateStep(nil, false, true)
		dstCoarseRecord(dstCoarseNamespaceForHost(entry.host), false)
		errno = func() syscall.Errno {
			if err := b.enter(); err != nil {
				return dstFDErr(err)
			}
			defer b.p.mu.Unlock()
			if b.p.node == nil {
				if buf == nil {
					return syscall.EFAULT
				}
				dstFillPipefsStatfs(&kbuf, b.p.host)
				return 0
			}
			dstFS.mu.Lock()
			defer dstFS.mu.Unlock()
			if cerr := b.mnt.checkConnectedLocked(false); cerr != 0 {
				return cerr
			}
			if buf == nil {
				return syscall.EFAULT
			}
			sb := b.p.node.sb
			if b.mnt != nil && b.mnt.sb != nil {
				sb = b.mnt.sb
			}
			sb.recordCapDepLocked(false)
			return dstFillSuperblockStatfsLocked(&kbuf, entry.host, b.mnt, sb)
		}()
		if errno != 0 {
			return errno, true
		}
		*buf = kbuf
		return 0, true
	default:
		pf := entry.backend.(*dstProcFile)
		pf.coarseStep(false, true)
		dstCoarseRecord(dstCoarseNamespaceForHost(entry.host), false)
		if err := pf.enterMount(); err != nil {
			return dstFDErr(err), true
		}
		if buf == nil {
			pf.leaveMount()
			return syscall.EFAULT, true
		}
		dstFillProcStatfsLocked(&kbuf, pf.mnt)
		pf.leaveMount()
		*buf = kbuf
		return 0, true
	}
}
