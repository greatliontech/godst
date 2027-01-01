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
	"io/fs"
	"syscall"
	"time"
	"unsafe" // go:linkname + coarse handle identities
)

//go:linkname dstPidStarttime runtime.dstPidStarttime
func dstPidStarttime(pid int32, observe bool) (start uint64, slot uint32, ok bool)

//go:linkname dstSlotAlive runtime.dstSlotAlive
func dstSlotAlive(slot uint32) bool

//go:linkname dstPidAlive runtime.dstPidAlive
func dstPidAlive(host uint32, pid int32) bool

//go:linkname dstHostBootIdent runtime.dstHostBootIdent
func dstHostBootIdent() (hi, lo uint64, host uint32, boot uint64, ok bool)

//go:linkname dstTaskPidNS runtime.dstTaskPidNS
func dstTaskPidNS(host uint32, pid int32, slot uint32, observe bool) (ns uint32, ok bool)

//go:linkname dstNoteSlotObserved runtime.dstNoteSlotObserved
func dstNoteSlotObserved(slot uint32)

//go:linkname dstNoteSelfPidQueried runtime.dstNoteSelfPidQueried
func dstNoteSelfPidQueried()

// dstProcBootIDPath is the per-boot host identity leaf: a UUID constant within
// one boot of the calling goroutine's host, shared by its processes, and
// regenerated when the machine boots (first declaration, or Host re-declaration
// after CrashHost) — the cross-boot epoch discriminator. Derived
// deterministically from (run seed, host, boot count) in the runtime.
const dstProcBootIDPath = "/proc/sys/kernel/random/boot_id"

type dstProcEntryKind uint8

const (
	dstProcEntryStaticDir dstProcEntryKind = iota + 1
	dstProcEntryTaskDir
	dstProcEntryNSDir
	dstProcEntryFDDir
	dstProcEntrySymlink
	dstProcEntrySeqFile
	dstProcEntryBootID
	dstProcEntryNsfsFile
)

type dstProcEntry struct {
	kind          dstProcEntryKind
	mnt           *dstVFSMount
	canonicalPath string
	ident         string
	mode          FileMode
	permMode      FileMode
	size          int64
	ownerUID      uint32
	ownerGID      uint32
	immutable     bool
	linkTarget    string
	fdDirPID      int
	fdDirHost     uint32
	fdDirProc     uint32
	fdLinkVFD     int
	isFDLink      bool
	taskStart     uint64
	seqLeaf       string
}

func dstProcTaskAlive(host uint32, pid int, slot uint32) bool {
	if slot != 0 {
		return dstSlotAlive(slot)
	}
	return dstPidAlive(host, int32(pid))
}

func dstProcObserveTaskAlive(host uint32, pid int, slot uint32) bool {
	dstCoarseRecord(dstCoarseProcTaskFDIDFor(host, pid), false)
	if !dstProcTaskAlive(host, pid, slot) {
		return false
	}
	dstNoteSlotObserved(slot)
	return true
}

func dstProcCheckTaskAlive(host uint32, pid int, slot uint32, probe bool) bool {
	if probe {
		return dstProcTaskAlive(host, pid, slot)
	}
	return dstProcObserveTaskAlive(host, pid, slot)
}

func dstProcParseDecimalFD(fdText string) (int, bool) {
	if len(fdText) == 0 || fdText[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(fdText); i++ {
		if fdText[i] < '0' || fdText[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(fdText, 10, 32)
	if err != nil {
		return 0, false
	}
	fd := int(n)
	if !dstFDInVirtualRange(fd) {
		return 0, false
	}
	return fd, true
}

func dstProcParseDecimalPID(pidText string) (int, bool) {
	if len(pidText) == 0 || pidText[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(pidText); i++ {
		if pidText[i] < '0' || pidText[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(pidText, 10, 32)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

func dstProcDescTIDMode(desc dstOpenDesc) FileMode {
	switch b := desc.(type) {
	case *dstFile:
		if b.opath || (!b.rd && !b.wr) {
			return 0
		}
		if b.rd && b.wr {
			return 0o700
		}
		if b.rd {
			return 0o500
		}
		return 0o300
	case *dstPipeEnd:
		if b.opath || (!b.canRead && !b.canWrite) {
			return 0
		}
		if b.canRead && b.canWrite {
			return 0o700
		}
		if b.canRead {
			return 0o500
		}
		return 0o300
	default:
		pf := desc.(*dstProcFile)
		if pf.opath || !pf.rd {
			return 0
		}
		return 0o500
	}
}

func dstProcStaticIdent(tag string) string {
	_, _, host, boot, _ := dstHostBootIdent()
	return tag + "#e" + strconv.FormatUint(dstFSEpoch(), 10) + "#h" + strconv.Itoa(int(host)) + "#b" + strconv.FormatUint(boot, 10)
}

func dstProcTaskIdent(pid int, start uint64, slot uint32, suffix string) string {
	_, _, host, boot, _ := dstHostBootIdent()
	return "/proc/" + strconv.Itoa(pid) + suffix + "#e" + strconv.FormatUint(dstFSEpoch(), 10) + "#h" + strconv.Itoa(int(host)) + "#b" + strconv.FormatUint(boot, 10) + "#s" + strconv.Itoa(int(slot)) + "#t" + strconv.FormatUint(start, 10)
}

func dstProcFDEntryIdent(pid int, start uint64, slot uint32, vfd int) string {
	return dstProcTaskIdent(pid, start, slot, "/fd/"+strconv.Itoa(vfd))
}

func dstProcFDDirPermMode(fdDirHost, fdDirProc uint32) FileMode {
	host, curProc := dstFSCurrentNode()
	if fdDirHost == host && fdDirProc == curProc {
		return ModeDir | 0o700
	}
	return ModeDir | 0o500
}

func dstProcStaticDirEntry(procMnt *dstVFSMount, canonicalPath string) dstProcEntry {
	return dstProcEntry{
		kind:          dstProcEntryStaticDir,
		mnt:           procMnt,
		canonicalPath: canonicalPath,
		ident:         dstProcStaticIdent(canonicalPath),
		mode:          ModeDir | 0o555,
		permMode:      ModeDir | 0o555,
	}
}

func dstProcRootEntry(procMnt *dstVFSMount) (dstProcEntry, syscall.Errno) {
	if _, ok := dstSimGetpid(); !ok {
		return dstProcEntry{}, syscall.ENOENT
	}
	return dstProcStaticDirEntry(procMnt, "/proc"), 0
}

func dstProcTaskDirEntry(procMnt *dstVFSMount, pid int, host, slot uint32, start uint64) dstProcEntry {
	return dstProcEntry{
		kind:          dstProcEntryTaskDir,
		mnt:           procMnt,
		canonicalPath: "/proc/" + strconv.Itoa(pid),
		ident:         dstProcTaskIdent(pid, start, slot, ""),
		mode:          ModeDir | 0o555,
		permMode:      ModeDir | 0o555,
		ownerUID:      dstSimUID,
		ownerGID:      dstSimGID,
		immutable:     true,
		fdDirPID:      pid,
		fdDirHost:     host,
		fdDirProc:     slot,
		taskStart:     start,
	}
}

func dstProcEntryFromFile(pf *dstProcFile) dstProcEntry {
	permMode := pf.fileMode
	if pf.isFDDir {
		permMode = dstProcFDDirPermMode(pf.fdDirHost, pf.fdDirProc)
	}
	linkTarget := pf.linkTarget
	if pf.isFDLink {
		linkTarget = ""
	}
	return dstProcEntry{
		kind:          pf.entryKind,
		mnt:           pf.mnt,
		canonicalPath: pf.canonicalPath,
		ident:         pf.ident,
		mode:          pf.fileMode,
		permMode:      permMode,
		size:          pf.fileSize,
		ownerUID:      pf.ownerUID,
		ownerGID:      pf.ownerGID,
		immutable:     pf.immutable,
		linkTarget:    linkTarget,
		fdDirPID:      pf.fdDirPID,
		fdDirHost:     pf.fdDirHost,
		fdDirProc:     pf.fdDirProc,
		fdLinkVFD:     pf.fdLinkVFD,
		isFDLink:      pf.isFDLink,
		taskStart:     pf.taskStart,
		seqLeaf:       pf.seqLeaf,
	}
}

func dstProcFormatDescTargetLocked(disk *dstFSDisk, desc dstOpenDesc, probe bool) string {
	switch target := desc.(type) {
	case *dstFile:
		return dstFormatFDPathLocked(disk, dstPath{mnt: target.mnt, dentry: target.dentry})
	case *dstPipeEnd:
		if target.p.node == nil {
			return "pipe:[" + strconv.FormatUint(target.p.ino, 10) + "]"
		}
		return dstFormatFDPathLocked(disk, dstPath{mnt: target.mnt, dentry: target.dentry})
	default:
		pf := desc.(*dstProcFile)
		p := dstFormatProcFDPathLocked(disk, pf.mnt, pf.canonicalPath)
		if pf.entryKind == dstProcEntryTaskDir && !dstProcCheckTaskAlive(pf.fdDirHost, pf.fdDirPID, pf.fdDirProc, probe) {
			p += " (deleted)"
		}
		return p
	}
}

// dstProcMayLookupLocked enforces Linux fs/namei.c proc_pid_permission on a
// /proc/<pid> task directory frame before stepping into ".", "..", or a child.
func dstProcMayLookupLocked(cur dstProcEntry, probe bool) syscall.Errno {
	if cur.kind == dstProcEntryTaskDir && !dstProcCheckTaskAlive(cur.fdDirHost, cur.fdDirPID, cur.fdDirProc, probe) {
		return syscall.ESRCH
	}
	return 0
}

// dstProcLookupChildLocked resolves one normal child component inside cur under
// dstFS.mu, returning the child entry (a symlink entry for non-magic and magic
// links), plus any magic-link target (magicTarget for nsfs or fdTarget for
// /proc/<pid>/fd/<n>).
func dstProcLookupChildLocked(disk *dstFSDisk, procMnt *dstVFSMount, cur dstProcEntry, part string, probe, needFDLinkTarget bool) (child, magicTarget dstProcEntry, fdTarget dstOpenDesc, isMagicLink, modeledShape bool, errno syscall.Errno) {
	switch cur.kind {
	case dstProcEntryStaticDir:
		switch cur.canonicalPath {
		case "/proc":
			switch part {
			case "sys":
				return dstProcStaticDirEntry(procMnt, "/proc/sys"), dstProcEntry{}, nil, false, true, 0
			case "mounts":
				return dstProcEntry{
					kind:          dstProcEntrySymlink,
					mnt:           procMnt,
					canonicalPath: "/proc/mounts",
					ident:         dstProcStaticIdent("/proc/mounts"),
					mode:          ModeSymlink | ModePerm,
					permMode:      ModeSymlink | ModePerm,
					size:          int64(len("self/mounts")),
					linkTarget:    "self/mounts",
				}, dstProcEntry{}, nil, false, true, 0
			case "self", "thread-self":
				if !probe {
					dstNoteSelfPidQueried()
				}
				pid, _ := dstSimGetpid()
				canonical := "/proc/" + part
				return dstProcEntry{
					kind:          dstProcEntrySymlink,
					mnt:           procMnt,
					canonicalPath: canonical,
					ident:         dstProcStaticIdent(canonical),
					mode:          ModeSymlink | ModePerm,
					permMode:      ModeSymlink | ModePerm,
					linkTarget:    strconv.Itoa(pid),
				}, dstProcEntry{}, nil, false, true, 0
			default:
				pid, ok := dstProcParseDecimalPID(part)
				if !ok {
					return dstProcEntry{}, dstProcEntry{}, nil, false, false, syscall.ENOENT
				}
				var host uint32
				if disk != nil {
					host = disk.host
				}
				if !probe {
					dstCoarseRecord(dstCoarseProcTaskFDIDFor(host, pid), false)
				}
				start, slot, live := dstPidStarttime(int32(pid), !probe)
				if !live {
					return dstProcEntry{}, dstProcEntry{}, nil, false, true, syscall.ENOENT
				}
				_, _, identHost, _, _ := dstHostBootIdent()
				return dstProcTaskDirEntry(procMnt, pid, identHost, slot, start), dstProcEntry{}, nil, false, true, 0
			}
		case "/proc/sys":
			if part == "kernel" {
				return dstProcStaticDirEntry(procMnt, "/proc/sys/kernel"), dstProcEntry{}, nil, false, true, 0
			}
			return dstProcEntry{}, dstProcEntry{}, nil, false, false, syscall.ENOENT
		case "/proc/sys/kernel":
			if part == "random" {
				return dstProcStaticDirEntry(procMnt, "/proc/sys/kernel/random"), dstProcEntry{}, nil, false, true, 0
			}
			return dstProcEntry{}, dstProcEntry{}, nil, false, false, syscall.ENOENT
		default:
			if part != "boot_id" {
				return dstProcEntry{}, dstProcEntry{}, nil, false, false, syscall.ENOENT
			}
			hi, lo, host, boot, _ := dstHostBootIdent()
			_, ident := dstProcBootIDContents(hi, lo, host, boot)
			return dstProcEntry{
				kind:          dstProcEntryBootID,
				mnt:           procMnt,
				canonicalPath: dstProcBootIDPath,
				ident:         ident,
				mode:          0o444,
				permMode:      0o444,
			}, dstProcEntry{}, nil, false, true, 0
		}
	case dstProcEntryTaskDir:
		switch part {
		case "ns":
			return dstProcEntry{
				kind:          dstProcEntryNSDir,
				mnt:           procMnt,
				canonicalPath: cur.canonicalPath + "/ns",
				ident:         dstProcTaskIdent(cur.fdDirPID, cur.taskStart, cur.fdDirProc, "/ns"),
				mode:          ModeDir | 0o511,
				permMode:      ModeDir | 0o511,
				ownerUID:      dstSimUID,
				ownerGID:      dstSimGID,
				fdDirPID:      cur.fdDirPID,
				fdDirHost:     cur.fdDirHost,
				fdDirProc:     cur.fdDirProc,
				taskStart:     cur.taskStart,
			}, dstProcEntry{}, nil, false, true, 0
		case "fd":
			return dstProcEntry{
				kind:          dstProcEntryFDDir,
				mnt:           procMnt,
				canonicalPath: cur.canonicalPath + "/fd",
				ident:         dstProcTaskIdent(cur.fdDirPID, cur.taskStart, cur.fdDirProc, "/fd"),
				mode:          ModeDir | 0o500,
				permMode:      dstProcFDDirPermMode(cur.fdDirHost, cur.fdDirProc),
				ownerUID:      dstSimUID,
				ownerGID:      dstSimGID,
				fdDirPID:      cur.fdDirPID,
				fdDirHost:     cur.fdDirHost,
				fdDirProc:     cur.fdDirProc,
				taskStart:     cur.taskStart,
			}, dstProcEntry{}, nil, false, true, 0
		case "stat", "mounts", "mountinfo":
			return dstProcEntry{
				kind:          dstProcEntrySeqFile,
				mnt:           procMnt,
				canonicalPath: cur.canonicalPath + "/" + part,
				ident:         dstProcTaskIdent(cur.fdDirPID, cur.taskStart, cur.fdDirProc, "/"+part),
				mode:          0o444,
				permMode:      0o444,
				ownerUID:      dstSimUID,
				ownerGID:      dstSimGID,
				fdDirPID:      cur.fdDirPID,
				fdDirHost:     cur.fdDirHost,
				fdDirProc:     cur.fdDirProc,
				taskStart:     cur.taskStart,
				seqLeaf:       part,
			}, dstProcEntry{}, nil, false, true, 0
		default:
			return dstProcEntry{}, dstProcEntry{}, nil, false, false, syscall.ENOENT
		}
	case dstProcEntryNSDir:
		modeled := part == "pid" || stringslite.HasPrefix(part, "pid:[")
		if part != "pid" {
			return dstProcEntry{}, dstProcEntry{}, nil, false, modeled, syscall.ENOENT
		}
		if !probe {
			dstCoarseRecord(dstCoarseProcTaskFDIDFor(cur.fdDirHost, cur.fdDirPID), false)
		}
		ns, nsOK := dstTaskPidNS(cur.fdDirHost, int32(cur.fdDirPID), cur.fdDirProc, !probe)
		if !nsOK {
			return dstProcEntry{}, dstProcEntry{}, nil, false, true, syscall.ENOENT
		}
		nsText := "pid:[" + strconv.Itoa(int(ns)) + "]"
		nsMnt := procMnt
		if disk != nil && disk.nsMnt != nil {
			nsMnt = disk.nsMnt
		}
		sym := dstProcEntry{
			kind:          dstProcEntrySymlink,
			mnt:           procMnt,
			canonicalPath: cur.canonicalPath + "/pid",
			ident:         dstProcTaskIdent(cur.fdDirPID, cur.taskStart, cur.fdDirProc, "/ns/pid#lnk"),
			mode:          ModeSymlink | ModePerm,
			permMode:      ModeSymlink | ModePerm,
			ownerUID:      dstSimUID,
			ownerGID:      dstSimGID,
			linkTarget:    nsText,
		}
		nsFile := dstProcEntry{
			kind:          dstProcEntryNsfsFile,
			mnt:           nsMnt,
			canonicalPath: nsText,
			ident:         dstProcStaticIdent(nsText),
			mode:          0o444,
			permMode:      0o444,
			immutable:     true,
		}
		return sym, nsFile, nil, true, true, 0
	default:
		if !dstProcCheckTaskAlive(cur.fdDirHost, cur.fdDirPID, cur.fdDirProc, probe) {
			return dstProcEntry{}, dstProcEntry{}, nil, false, true, syscall.ENOENT
		}
		vfd, fdOK := dstProcParseDecimalFD(part)
		if !fdOK {
			return dstProcEntry{}, dstProcEntry{}, nil, false, true, syscall.ENOENT
		}
		var host uint32
		if disk != nil {
			host = disk.host
		}
		if !probe {
			dstCoarseRecord(dstCoarseFDIDFor(host, cur.fdDirProc, vfd), false)
		}
		desc, openOK := dstFDLookupProcSlot(host, cur.fdDirProc, vfd, !probe)
		if !openOK {
			return dstProcEntry{}, dstProcEntry{}, nil, false, true, syscall.ENOENT
		}
		tidMode := ModeSymlink | dstProcDescTIDMode(desc)
		var target string
		if needFDLinkTarget {
			target = dstProcFormatDescTargetLocked(disk, desc, probe)
		}
		sym := dstProcEntry{
			kind:          dstProcEntrySymlink,
			mnt:           procMnt,
			canonicalPath: cur.canonicalPath + "/" + strconv.Itoa(vfd),
			ident:         dstProcFDEntryIdent(cur.fdDirPID, cur.taskStart, cur.fdDirProc, vfd),
			mode:          tidMode,
			permMode:      tidMode,
			size:          64,
			ownerUID:      dstSimUID,
			ownerGID:      dstSimGID,
			linkTarget:    target,
			fdDirPID:      cur.fdDirPID,
			fdDirHost:     host,
			fdDirProc:     cur.fdDirProc,
			fdLinkVFD:     vfd,
			isFDLink:      true,
			taskStart:     cur.taskStart,
		}
		return sym, dstProcEntry{}, desc, true, true, 0
	}
}

// dstProcBuildOpenBackendLocked constructs a *dstProcFile for normal and O_PATH
// opens inside /proc and nsfs. Caller holds dstFS.mu.
func dstProcBuildOpenBackendLocked(disk *dstFSDisk, displayPath string, res dstNameiRes, flag int, inRoot bool) (*dstProcFile, error) {
	opath := flag&dstOPath != 0

	if !opath && !inRoot && flag&O_CREATE != 0 && res.lastNorm && res.trailingSlash {
		return nil, syscall.EISDIR
	}
	entry := *res.procEntry

	if opath {
		if flag&syscall.O_DIRECTORY != 0 && !entry.mode.IsDir() {
			return nil, syscall.ENOTDIR
		}
		return &dstProcFile{
			entryKind:     entry.kind,
			hostDisk:      disk,
			immutable:     entry.immutable,
			name:          displayPath,
			ident:         entry.ident,
			mnt:           entry.mnt,
			ownerUID:      entry.ownerUID,
			ownerGID:      entry.ownerGID,
			opath:         true,
			openFlags:     flag & (dstOPath | syscall.O_DIRECTORY | syscall.O_NOFOLLOW),
			isDir:         entry.mode.IsDir(),
			isSymlink:     entry.kind == dstProcEntrySymlink,
			isFDDir:       entry.kind == dstProcEntryFDDir,
			fdDirPID:      entry.fdDirPID,
			fdDirHost:     entry.fdDirHost,
			fdDirProc:     entry.fdDirProc,
			fdLinkVFD:     entry.fdLinkVFD,
			isFDLink:      entry.isFDLink,
			taskStart:     entry.taskStart,
			seqLeaf:       entry.seqLeaf,
			fileMode:      entry.mode,
			fileSize:      entry.size,
			linkTarget:    entry.linkTarget,
			canonicalPath: entry.canonicalPath,
		}, nil
	}

	switch entry.kind {
	case dstProcEntrySymlink:
		if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
			return nil, syscall.EEXIST
		}
		if flag&syscall.O_DIRECTORY != 0 {
			return nil, syscall.ENOTDIR
		}
		return nil, syscall.ELOOP
	case dstProcEntryStaticDir, dstProcEntryTaskDir, dstProcEntryNSDir, dstProcEntryFDDir:
		if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
			return nil, syscall.EEXIST
		}
		if flag&(O_WRONLY|O_RDWR|O_TRUNC|O_CREATE) != 0 || flag&0x3 == 0x3 {
			return nil, syscall.EISDIR
		}
		if entry.kind == dstProcEntryTaskDir && !dstProcObserveTaskAlive(entry.fdDirHost, entry.fdDirPID, entry.fdDirProc) {
			return nil, syscall.ESRCH
		}
		if flag&syscall.O_NOATIME != 0 && entry.ownerUID != dstSimUID {
			return nil, syscall.EPERM
		}
		if flag&syscall.O_DIRECT != 0 {
			return nil, syscall.EINVAL
		}
		if entry.kind != dstProcEntryFDDir {
			return nil, dstErrUnsupportedFS
		}
		return &dstProcFile{
			entryKind:     entry.kind,
			hostDisk:      disk,
			name:          displayPath,
			ident:         entry.ident,
			mnt:           entry.mnt,
			ownerUID:      entry.ownerUID,
			ownerGID:      entry.ownerGID,
			rd:            true,
			app:           flag&O_APPEND != 0,
			nonblock:      flag&syscall.O_NONBLOCK != 0,
			noatime:       flag&syscall.O_NOATIME != 0,
			openFlags:     flag,
			isDir:         true,
			isFDDir:       true,
			fdDirPID:      entry.fdDirPID,
			fdDirHost:     entry.fdDirHost,
			fdDirProc:     entry.fdDirProc,
			fdLinkVFD:     entry.fdLinkVFD,
			isFDLink:      entry.isFDLink,
			taskStart:     entry.taskStart,
			fileMode:      entry.mode,
			canonicalPath: entry.canonicalPath,
		}, nil
	default:
		if flag&(O_CREATE|O_EXCL) == O_CREATE|O_EXCL {
			return nil, syscall.EEXIST
		}
		if flag&syscall.O_DIRECTORY != 0 {
			return nil, syscall.ENOTDIR
		}
		if flag&(O_WRONLY|O_RDWR|O_TRUNC) != 0 || flag&0x3 == 0x3 {
			if entry.immutable {
				return nil, syscall.EPERM
			}
			return nil, syscall.EACCES
		}
		if flag&syscall.O_NOATIME != 0 && entry.ownerUID != dstSimUID {
			return nil, syscall.EPERM
		}
		if flag&syscall.O_DIRECT != 0 {
			return nil, syscall.EINVAL
		}
		if entry.kind == dstProcEntryNsfsFile {
			return nil, dstErrUnsupportedFS
		}
		var initData []byte
		if entry.kind == dstProcEntryBootID {
			if hi, lo, host, boot, ok := dstHostBootIdent(); ok {
				initData, _ = dstProcBootIDContents(hi, lo, host, boot)
			}
		} else if entry.seqLeaf == "mounts" || entry.seqLeaf == "mountinfo" {
			if !dstProcObserveTaskAlive(entry.fdDirHost, entry.fdDirPID, entry.fdDirProc) {
				return nil, syscall.EINVAL
			}
		}
		return &dstProcFile{
			entryKind:     entry.kind,
			hostDisk:      disk,
			immutable:     entry.immutable,
			data:          initData,
			name:          displayPath,
			ident:         entry.ident,
			mnt:           entry.mnt,
			ownerUID:      entry.ownerUID,
			ownerGID:      entry.ownerGID,
			rd:            true,
			app:           flag&O_APPEND != 0,
			nonblock:      flag&syscall.O_NONBLOCK != 0,
			noatime:       flag&syscall.O_NOATIME != 0,
			openFlags:     flag,
			taskStart:     entry.taskStart,
			fdDirPID:      entry.fdDirPID,
			fdDirHost:     entry.fdDirHost,
			fdDirProc:     entry.fdDirProc,
			seqLeaf:       entry.seqLeaf,
			fileMode:      entry.mode,
			canonicalPath: entry.canonicalPath,
		}, nil
	}
}

func dstProcStatInfoValResLocked(displayBase string, res dstNameiRes) (dstFileInfo, error) {
	entry := *res.procEntry
	if entry.kind == dstProcEntryFDDir && !dstProcObserveTaskAlive(entry.fdDirHost, entry.fdDirPID, entry.fdDirProc) {
		return dstFileInfo{}, syscall.ENOENT
	}
	isDir := entry.mode.IsDir()
	nlink := 1
	if isDir {
		nlink = 2
	}
	return dstFileInfo{
		name:  displayBase,
		size:  entry.size,
		mode:  entry.mode,
		isDir: isDir,
		ident: entry.ident,
		nlink: nlink,
		uid:   entry.ownerUID,
		gid:   entry.ownerGID,
	}, nil
}

func dstProcStatInfoResLocked(displayBase string, res dstNameiRes) (FileInfo, error) {
	fi, err := dstProcStatInfoValResLocked(displayBase, res)
	if err != nil {
		return nil, err
	}
	return &fi, nil
}

func dstProcCheckEntryPerm(entry dstProcEntry, wantRWX uint32) syscall.Errno {
	if entry.immutable && wantRWX&dstAccessWrite != 0 {
		return syscall.EPERM
	}
	switch entry.kind {
	case dstProcEntryTaskDir:
		if !dstProcObserveTaskAlive(entry.fdDirHost, entry.fdDirPID, entry.fdDirProc) {
			return syscall.ESRCH
		}
		if wantRWX == 0 {
			return 0
		}
		return dstCheckModeDAC(entry.ownerUID, entry.permMode, wantRWX)
	case dstProcEntryFDDir:
		if wantRWX == 0 {
			return 0
		}
		permMode := FileMode(ModeDir | 0o500)
		host, curProc := dstFSCurrentNode()
		if entry.fdDirHost == host && entry.fdDirProc == curProc && dstProcObserveTaskAlive(entry.fdDirHost, entry.fdDirPID, entry.fdDirProc) {
			permMode = ModeDir | 0o700
		}
		return dstCheckModeDAC(entry.ownerUID, permMode, wantRWX)
	default:
		if wantRWX == 0 {
			return 0
		}
		return dstCheckModeDAC(entry.ownerUID, entry.permMode, wantRWX)
	}
}

func dstProcChownRes(res dstNameiRes, uid, gid int) error {
	entry := *res.procEntry
	if entry.immutable && (uint32(uid) != dstNoChangeID || uint32(gid) != dstNoChangeID) {
		return syscall.EPERM
	}
	if errno := dstCheckChownCred(entry.ownerUID, uid, gid); errno != 0 {
		return errno
	}
	return nil
}

func dstFormatProcFDPathLocked(disk *dstFSDisk, mnt *dstVFSMount, canonicalPath string) string {
	if !stringslite.HasPrefix(canonicalPath, "/proc") || mnt == nil {
		return canonicalPath
	}
	suffix := canonicalPath[len("/proc"):]
	if mnt.detached || mnt.parent == nil || mnt.mountpoint == nil {
		if suffix == "" {
			return "/"
		}
		return suffix
	}
	mpName := mnt.mountpointName
	parentPath := dstFormatFDPathLocked(disk, dstPath{mnt: mnt.parent, dentry: mnt.mountpoint})
	if parentPath == "/" {
		return "/" + mpName + suffix
	}
	return parentPath + "/" + mpName + suffix
}

func dstProcReadlinkEntryLocked(disk *dstFSDisk, entry *dstProcEntry, notSymErr syscall.Errno) (string, syscall.Errno) {
	if entry == nil || entry.kind != dstProcEntrySymlink {
		return "", notSymErr
	}
	target := entry.linkTarget
	if entry.isFDLink && target == "" {
		if !dstProcObserveTaskAlive(entry.fdDirHost, entry.fdDirPID, entry.fdDirProc) {
			return "", syscall.ENOENT
		}
		dstCoarseRecord(dstCoarseFDIDFor(entry.fdDirHost, entry.fdDirProc, entry.fdLinkVFD), false)
		desc, openOK := dstFDLookupProcSlot(entry.fdDirHost, entry.fdDirProc, entry.fdLinkVFD, true)
		if !openOK {
			return "", syscall.ENOENT
		}
		target = dstProcFormatDescTargetLocked(disk, desc, false)
	}
	if len(target) >= 4096 {
		return "", syscall.ENAMETOOLONG
	}
	return target, 0
}

func dstProcReadlinkRes(res dstNameiRes) (string, error) {
	target, errno := dstProcReadlinkEntryLocked(dstFSDiskHere(), res.procEntry, syscall.EINVAL)
	if errno != 0 {
		return "", errno
	}
	return target, nil
}

// dstProcBootIDContents renders the boot_id leaf: the canonical lowercase
// 8-4-4-4-12 UUID text plus newline, exactly the host kernel's shape, with RFC
// 4122 version-4 and variant bits set over the deterministic 128-bit material.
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

func dstProcStatContents(pid int, start uint64) string {
	pidText := strconv.Itoa(pid)
	startText := strconv.FormatUint(start, 10)
	ppid := "1"
	if p, ok := dstSimGetppid(); ok {
		ppid = strconv.Itoa(p)
	}
	return pidText + " (dst) R " + ppid + " 0 0 0 0 0 0 0 0 0 0 0 0 0 20 0 1 0 " + startText + "\n"
}

var _ dstOpenDesc = (*dstProcFile)(nil)

type dstProcFile struct {
	mu            isync.KernelMutex
	entryKind     dstProcEntryKind
	hostDisk      *dstFSDisk
	immutable     bool
	seqLeaf       string
	taskStart     uint64
	data          []byte
	name          string
	ident         string
	mnt           *dstVFSMount
	mntReleased   bool // guarded by dstFS.mu
	openRefs      int  // guarded by dstFDRegistry.mu
	ownerUID      uint32
	ownerGID      uint32
	off           int64
	epoch         uint64
	openFlags     int
	rd            bool
	app           bool
	nonblock      bool
	noatime       bool
	opath         bool
	isDir         bool
	isSymlink     bool
	isFDDir       bool
	fdDirPID      int
	fdDirHost     uint32
	fdDirProc     uint32
	fdLinkVFD     int
	isFDLink      bool
	fileMode      FileMode
	fileSize      int64
	linkTarget    string
	canonicalPath string
	closed        bool
	closeSync     uint64
}

func (f *dstProcFile) permModeLocked() (ownerUID uint32, mode FileMode) {
	if f.isFDDir {
		return f.ownerUID, dstProcFDDirPermMode(f.fdDirHost, f.fdDirProc)
	}
	return f.ownerUID, f.fileMode
}

func (f *dstProcFile) enterMount() error {
	f.mu.Lock()
	if !f.liveLocked() {
		f.acquireCloseSyncLocked()
		f.mu.Unlock()
		return poll.ErrFileClosing
	}
	dstFS.mu.Lock()
	return nil
}

func (f *dstProcFile) leaveMount() {
	dstFS.mu.Unlock()
	f.mu.Unlock()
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

func (f *dstProcFile) enter() error {
	f.mu.Lock()
	if !f.liveLocked() {
		f.acquireCloseSyncLocked()
		f.mu.Unlock()
		return poll.ErrFileClosing
	}
	return nil
}

func (f *dstProcFile) leave() {
	f.mu.Unlock()
}

func (f *dstProcFile) checkLiveForState(s *dstFileState, write, afterDep, allowOPath bool) error {
	f.coarseStep(write, afterDep)
	if err := s.closedErr(); err != nil {
		return err
	}
	if err := f.enter(); err != nil {
		return err
	}
	f.leave()
	if !allowOPath && f.opath {
		return syscall.EBADF
	}
	return nil
}

func (f *dstProcFile) refreshSeqDataLocked() ([]byte, error) {
	switch f.seqLeaf {
	case "mounts", "mountinfo":
		disk := f.hostDisk
		dstCoarseRecord(dstCoarseNamespaceForHost(disk.host), false)
		dstFS.mu.Lock()
		var out []byte
		if f.seqLeaf == "mounts" {
			out = dstRenderProcMountsLocked(disk)
		} else {
			out = dstRenderProcMountinfoLocked(disk)
		}
		dstFS.mu.Unlock()
		return out, nil
	default:
		if !dstProcObserveTaskAlive(f.fdDirHost, f.fdDirPID, f.fdDirProc) {
			return nil, syscall.ESRCH
		}
		return []byte(dstProcStatContents(f.fdDirPID, f.taskStart)), nil
	}
}

func (f *dstProcFile) readPreparedLocked(maxBytes int, verifyLen uint64, off int64, usePos, faultOnAvail bool, scratch []byte) (kbuf []byte, efault bool, err error) {
	pos := f.off
	if usePos {
		pos = off
	}
	const maxInt64 = uint64(1<<63 - 1)
	if uint64(pos) > maxInt64-verifyLen {
		return nil, false, syscall.EINVAL
	}
	data := f.data
	if f.entryKind == dstProcEntrySeqFile && (usePos || data == nil || f.off == 0) {
		refreshed, seqErr := f.refreshSeqDataLocked()
		if seqErr != nil {
			return nil, false, seqErr
		}
		data = refreshed
		if !usePos || f.data == nil || off == 0 {
			f.data = refreshed
		}
	}
	if pos >= int64(len(data)) {
		return nil, false, io.EOF
	}
	if faultOnAvail {
		return nil, true, nil
	}
	avail := int(min(int64(maxBytes), int64(len(data))-pos))
	if avail > 0 {
		kbuf = append(scratch[:0], data[pos:pos+int64(avail)]...)
		if !usePos {
			f.off = pos + int64(avail)
		}
	}
	return kbuf, false, nil
}

func (f *dstProcFile) readForState(s *dstFileState, b []byte) (n int, err error) {
	f.coarseDep(true)
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	if err := f.enter(); err != nil {
		return 0, err
	}
	var stackBuf [dstPageSize]byte
	var kbuf []byte
	if len(b) > 0 {
		if f.opath || !f.rd {
			err = syscall.EBADF
		} else if f.isDir {
			err = syscall.EISDIR
		} else {
			kbuf, _, err = f.readPreparedLocked(len(b), uint64(len(b)), 0, false, false, stackBuf[:0])
		}
	}
	f.leave()
	if len(kbuf) > 0 {
		n = copy(b, kbuf)
	}
	return n, err
}

func (f *dstProcFile) preadForState(s *dstFileState, b []byte, off int64) (n int, err error) {
	f.coarseDep(false)
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	if err := f.enter(); err != nil {
		return 0, err
	}
	var stackBuf [dstPageSize]byte
	var kbuf []byte
	if off < 0 {
		err = syscall.EINVAL
	} else if f.opath || !f.rd {
		err = syscall.EBADF
	} else if f.isDir {
		err = syscall.EISDIR
	} else if len(b) > 0 {
		kbuf, _, err = f.readPreparedLocked(len(b), uint64(len(b)), off, true, false, stackBuf[:0])
	}
	f.leave()
	if len(kbuf) > 0 {
		n = copy(b, kbuf)
	}
	return n, err
}

func (f *dstProcFile) writeForState(s *dstFileState) (int, error) {
	if err := f.checkLiveForState(s, false, false, false); err != nil {
		return 0, err
	}
	return 0, syscall.EBADF
}

func (f *dstProcFile) pwriteForState(s *dstFileState, off int64) (int, error) {
	if err := f.checkLiveForState(s, false, false, true); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, syscall.EINVAL
	}
	if f.opath {
		return 0, syscall.EBADF
	}
	if !f.isDir && f.canonicalPath != dstProcBootIDPath {
		return 0, syscall.ESPIPE
	}
	return 0, syscall.EBADF
}

func (f *dstProcFile) truncateForState(s *dstFileState, size int64, afterDep bool) error {
	if err := f.checkLiveForState(s, false, afterDep, true); err != nil {
		return err
	}
	if size < 0 {
		return syscall.EINVAL
	}
	if f.opath {
		return syscall.EBADF
	}
	return syscall.EINVAL
}

func (f *dstProcFile) syncForState(s *dstFileState, afterDep bool) error {
	if err := f.checkLiveForState(s, false, afterDep, false); err != nil {
		return err
	}
	return syscall.EINVAL
}

func (f *dstProcFile) readdirForState(s *dstFileState, n int, mode readdirMode, inRoot bool) ([]string, []DirEntry, []FileInfo, error) {
	if err := f.checkLiveForState(s, true, false, false); err != nil {
		return nil, nil, nil, err
	}
	if !f.isDir {
		return nil, nil, nil, syscall.ENOTDIR
	}
	dstCoarseRecord(dstCoarseProcFDTableIDFor(f.fdDirHost, f.fdDirProc), false)
	if !dstProcObserveTaskAlive(f.fdDirHost, f.fdDirPID, f.fdDirProc) {
		return nil, nil, nil, syscall.ENOENT
	}
	start := f.taskStart
	all := dstFDListProc(f.fdDirHost, f.fdDirProc)
	if err := f.enter(); err != nil {
		return nil, nil, nil, err
	}
	childIdx := len(all)
	if f.off <= 2 {
		childIdx = 0
	} else if f.off-2 < int64(len(all)) {
		childIdx = int(f.off - 2)
	}
	rest := all[childIdx:]
	if n > 0 {
		if len(rest) == 0 {
			if f.off < int64(2+childIdx) {
				f.off = int64(2 + childIdx)
			}
			f.leave()
			return nil, nil, nil, io.EOF
		}
		if len(rest) > n {
			rest = rest[:n]
		}
	}
	if len(rest) > 0 || f.off < int64(2+childIdx) {
		f.off = int64(2 + childIdx + len(rest))
	}
	f.leave()

	for _, e := range rest {
		dstCoarseRecord(dstCoarseFDIDFor(f.fdDirHost, f.fdDirProc, e.fd), false)
	}
	if mode == readdirName {
		names := make([]string, len(rest))
		for i, e := range rest {
			names[i] = strconv.Itoa(e.fd)
		}
		return names, nil, nil, nil
	}
	if mode == readdirDirEntry && !inRoot {
		parentName := f.name
		if s != nil {
			parentName = s.name
		}
		dirents := make([]DirEntry, len(rest))
		for i, e := range rest {
			dirents[i] = &unixDirent{
				parent: parentName,
				name:   strconv.Itoa(e.fd),
				typ:    ModeSymlink,
			}
		}
		return nil, dirents, nil, nil
	}
	var dirents []DirEntry
	var infos []FileInfo
	if mode == readdirDirEntry {
		dirents = make([]DirEntry, 0, len(rest))
	} else {
		infos = make([]FileInfo, 0, len(rest))
	}
	for _, e := range rest {
		name := strconv.Itoa(e.fd)
		fi := &dstFileInfo{
			name:  name,
			size:  64,
			mode:  ModeSymlink | dstProcDescTIDMode(e.desc),
			ident: dstProcFDEntryIdent(f.fdDirPID, start, f.fdDirProc, e.fd),
			nlink: 1,
			uid:   dstSimUID,
			gid:   dstSimGID,
		}
		if mode == readdirDirEntry {
			dirents = append(dirents, fs.FileInfoToDirEntry(fi))
		} else {
			infos = append(infos, fi)
		}
	}
	return nil, dirents, infos, nil
}

func (f *dstProcFile) chdirForState(s *dstFileState, afterDep bool) error {
	if err := f.checkLiveForState(s, false, afterDep, true); err != nil {
		return err
	}
	if !f.isDir {
		return syscall.ENOTDIR
	}
	if f.entryKind == dstProcEntryTaskDir && !dstProcObserveTaskAlive(f.fdDirHost, f.fdDirPID, f.fdDirProc) {
		return syscall.ESRCH
	}
	return dstErrUnsupportedFS
}

func (f *dstProcFile) chmodForState(s *dstFileState, _ FileMode, afterDep bool) error {
	if err := f.checkLiveForState(s, false, afterDep, false); err != nil {
		return err
	}
	return syscall.EPERM
}

func (f *dstProcFile) chownForState(s *dstFileState, uid, gid int, afterDep bool) error {
	if err := f.checkLiveForState(s, false, afterDep, false); err != nil {
		return err
	}
	if f.immutable && (uint32(uid) != dstNoChangeID || uint32(gid) != dstNoChangeID) {
		return syscall.EPERM
	}
	if errno := dstCheckChownCred(f.ownerUID, uid, gid); errno != 0 {
		return errno
	}
	return nil
}

func (f *dstProcFile) seekForState(s *dstFileState, offset int64, whence int, afterDep bool) (int64, error) {
	f.coarseStep(true, afterDep)
	if err := s.closedErr(); err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.liveLocked() {
		f.acquireCloseSyncLocked()
		return 0, poll.ErrFileClosing
	}
	if f.opath {
		return 0, syscall.EBADF
	}
	const (
		maxInt64         = 1<<63 - 1
		dstProcMaxNonLFS = 0x7fffffff // Linux proc_fill_super sets s_maxbytes = MAX_NON_LFS.
	)
	isSeqFile := !f.isDir && f.canonicalPath != dstProcBootIDPath
	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = f.off
	case io.SeekEnd:
		if isSeqFile {
			return 0, syscall.EINVAL
		}
		base = f.fileSize
	case dstSeekData, dstSeekHole:
		if isSeqFile {
			return 0, syscall.EINVAL
		}
		return 0, syscall.ENXIO
	default:
		return 0, syscall.EINVAL
	}
	if offset > 0 && base > maxInt64-offset {
		return 0, syscall.EINVAL
	}
	pos := base + offset
	if pos < 0 || (f.isDir && pos > dstProcMaxNonLFS) {
		return 0, syscall.EINVAL
	}
	f.off = pos
	return pos, nil
}

func (f *dstProcFile) statValForState(s *dstFileState, afterDep bool) (dstFileInfo, error) {
	if err := f.checkLiveForState(s, false, afterDep, true); err != nil {
		return dstFileInfo{}, err
	}
	if f.isFDDir && !dstProcObserveTaskAlive(f.fdDirHost, f.fdDirPID, f.fdDirProc) {
		return dstFileInfo{}, syscall.ENOENT
	}
	nlink := 1
	if f.isDir {
		nlink = 2
	}
	var baseName string
	if s != nil {
		baseName = filepathlite.Base(s.name)
	}
	return dstFileInfo{
		name:  baseName,
		size:  f.fileSize,
		mode:  f.fileMode,
		isDir: f.isDir,
		ident: f.ident,
		nlink: nlink,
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
	dstFS.mu.Lock()
	if !f.mntReleased {
		f.mntReleased = true
		if f.mnt != nil && dstFS.disks != nil && f.epoch == dstFSEpoch() {
			f.mnt.dropOpenRefLocked(false)
		}
		f.mnt = nil
	}
	dstFS.mu.Unlock()
	f.mu.Unlock()
}

func (f *dstProcFile) setDeadlineForState(s *dstFileState, _, _ bool, _ time.Time) error {
	if err := f.checkLiveForState(s, false, false, true); err != nil {
		return err
	}
	return poll.ErrNoDeadline
}
