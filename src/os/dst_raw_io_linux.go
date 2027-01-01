// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"internal/byteorder"
	"internal/goarch"
	"internal/strconv"
	"runtime"
	"slices"
	"syscall"
	"unsafe"
)

const (
	dstMaxRWCountInt = 0x7ffff000
	dstUioMaxIov     = 1024

	dstRWFHipri     = 0x00000001
	dstRWFDsync     = 0x00000002
	dstRWFSync      = 0x00000004
	dstRWFNowait    = 0x00000008
	dstRWFAppend    = 0x00000010
	dstRWFNoappend  = 0x00000020
	dstRWFAtomic    = 0x00000040
	dstRWFDontcache = 0x00000080
	dstRWFNosignal  = 0x00000100
	dstRWFSupported = 0x000001ff
)

//go:nocheckptr
func dstIovecSlice(base *byte, n int) []byte {
	return unsafe.Slice(base, n)
}

func dstGatherBytes(buf []byte, iovs []syscall.Iovec, isVec bool, limit int, scratch []byte) []byte {
	if !isVec {
		return append(scratch[:0], buf[:limit]...)
	}
	out := scratch[:0]
	rem := limit
	for i := range iovs {
		iv := iovs[i]
		segLen := int(iv.Len)
		if segLen == 0 {
			continue
		}
		take := min(segLen, rem)
		out = append(out, dstIovecSlice(iv.Base, take)...)
		rem -= take
		if rem == 0 {
			break
		}
	}
	return out
}

func dstScatterBytes(buf []byte, iovs []syscall.Iovec, isVec bool, src []byte) int {
	if !isVec {
		return copy(buf, src)
	}
	pos := 0
	for i := range iovs {
		if pos >= len(src) {
			break
		}
		iv := iovs[i]
		segLen := int(iv.Len)
		if segLen == 0 {
			continue
		}
		take := min(segLen, len(src)-pos)
		copy(dstIovecSlice(iv.Base, take), src[pos:pos+take])
		pos += take
	}
	return pos
}

func dstValidateIovecs(iovs []syscall.Iovec, hasIovPtr bool, iovcnt int) (total, validPrefix int, faultAfterPrefix bool, errno syscall.Errno) {
	if iovcnt < 0 || iovcnt > dstUioMaxIov {
		return 0, 0, false, syscall.EINVAL
	}
	if iovcnt == 0 {
		return 0, 0, false, 0
	}
	if !hasIovPtr {
		return 0, 0, false, syscall.EFAULT
	}
	for i := 0; i < iovcnt; i++ {
		iv := iovs[i]
		segLen := int(iv.Len)
		if segLen < 0 {
			return 0, 0, false, syscall.EINVAL
		}
		if iv.Base != nil && uintptr(segLen) > ^uintptr(0)-uintptr(unsafe.Pointer(iv.Base)) {
			return 0, 0, false, syscall.EFAULT
		}
		clamped := min(segLen, dstMaxRWCountInt-total)
		total += clamped
		if clamped > 0 && !faultAfterPrefix {
			if iv.Base == nil {
				faultAfterPrefix = true
			} else {
				validPrefix += clamped
			}
		}
	}
	return total, validPrefix, faultAfterPrefix, 0
}

func dstPreflightOpenMode(desc dstOpenDesc, isWrite, usePos bool) syscall.Errno {
	switch b := desc.(type) {
	case *dstFile:
		if isWrite {
			if !b.wr {
				return syscall.EBADF
			}
		} else if !b.rd {
			return syscall.EBADF
		}
		return 0
	case *dstPipeEnd:
		if usePos {
			return syscall.ESPIPE
		}
		if isWrite {
			if !b.canWrite {
				return syscall.EBADF
			}
		} else if !b.canRead {
			return syscall.EBADF
		}
		return 0
	default:
		pf := desc.(*dstProcFile)
		if isWrite {
			if usePos && !pf.isDir && pf.canonicalPath != dstProcBootIDPath {
				return syscall.ESPIPE
			}
			return syscall.EBADF
		}
		return 0
	}
}

func dstValidateRWFFlagsTarget(isDir, isPipe, isProc, isDev, ephem, isWrite bool, flags int) syscall.Errno {
	if isDir {
		if flags&^dstRWFHipri != 0 {
			return syscall.EOPNOTSUPP
		}
		return 0
	}
	if flags&^dstRWFSupported != 0 {
		return syscall.EOPNOTSUPP
	}
	if flags&(dstRWFAppend|dstRWFNoappend) == dstRWFAppend|dstRWFNoappend {
		return syscall.EINVAL
	}
	if flags&dstRWFAtomic != 0 {
		return syscall.EOPNOTSUPP
	}
	if flags&dstRWFNowait != 0 {
		switch {
		case isPipe, isDev:
			return 0
		case isProc, ephem, isWrite:
			return syscall.EOPNOTSUPP
		}
	}
	return 0
}

func dstRunFileIO(d *dstFile, buf []byte, iovs []syscall.Iovec, isVec bool, total, validPrefix int, verifyLen uint64, faultAfterPrefix bool, off int64, flags int, isWrite, usePos, isV2 bool) (int, syscall.Errno, bool) {
	d.coarseRecordAfterDep(!usePos, isWrite)
	d.diskDelay()
	var rwfErr syscall.Errno
	if isV2 {
		rwfErr = dstValidateRWFFlagsTarget(d.isDir, false, false, d.isDev, d.isEphem, isWrite, flags)
	}
	var stackBuf [dstPageSize]byte
	var writeBuf []byte
	if isWrite && validPrefix > 0 && !d.isDev && rwfErr == 0 {
		take := int(min(int64(validPrefix), dstSMaxBytes))
		writeBuf = dstGatherBytes(buf, iovs, isVec, take, stackBuf[:0])
	}

	if err := d.enter(); err != nil {
		return -1, dstFDErr(err), true
	}
	if rwfErr != 0 {
		d.leave()
		return -1, rwfErr, true
	}
	if !isWrite && d.isDir {
		d.leave()
		return -1, syscall.EISDIR, true
	}
	if d.isDev {
		d.leave()
		if isWrite {
			return total, 0, true
		}
		return 0, 0, true
	}
	if total == 0 {
		fsOp := dstFSOpRead
		if isWrite {
			fsOp = dstFSOpWrite
			if usePos {
				fsOp = dstFSOpPwrite
			}
		} else if usePos {
			fsOp = dstFSOpPread
		}
		err := d.diskEIOOp(fsOp)
		d.leave()
		if err != nil {
			return -1, dstFDErr(err), true
		}
		return 0, 0, true
	}
	if isWrite {
		n, err := d.writePreparedLocked(
			writeBuf,
			total,
			validPrefix,
			verifyLen,
			off,
			usePos,
			flags&dstRWFAppend != 0,
			flags&dstRWFNoappend != 0,
			flags&dstRWFSync != 0,
			flags&dstRWFDsync != 0,
			faultAfterPrefix,
			false,
		)
		d.leave()
		return dstFDCountResult(n, err)
	}
	kbuf, efault, err := d.readPreparedLocked(validPrefix, verifyLen, off, usePos, validPrefix == 0 && faultAfterPrefix, stackBuf[:0])
	d.leave()
	if errno := dstFDErr(err); errno != 0 {
		return -1, errno, true
	}
	if efault {
		return -1, syscall.EFAULT, true
	}
	if len(kbuf) == 0 {
		return 0, 0, true
	}
	return dstScatterBytes(buf, iovs, isVec, kbuf), 0, true
}

func dstRunPipeIO(pe *dstPipeEnd, buf []byte, iovs []syscall.Iovec, isVec bool, total, validPrefix int, faultAfterPrefix bool, flags int, isWrite, usePos, isV2 bool) (int, syscall.Errno, bool) {
	pe.coarseStateStep(nil, isWrite || !usePos, true)
	if isV2 {
		if ferr := dstValidateRWFFlagsTarget(false, true, false, false, false, isWrite, flags); ferr != 0 {
			return -1, ferr, true
		}
	}
	if total == 0 {
		if err := pe.enterConnected(); err != nil {
			return -1, dstFDErr(err), true
		}
		pe.p.mu.Unlock()
		return 0, 0, true
	}
	forceNonblock := flags&dstRWFNowait != 0
	if isWrite {
		if validPrefix == 0 && faultAfterPrefix {
			n, err := pe.writeStreamForState(nil, nil, total, true, forceNonblock, true)
			return dstFDCountResult(n, err)
		}
		var stackBuf [dstPageSize]byte
		kbuf := dstGatherBytes(buf, iovs, isVec, validPrefix, stackBuf[:0])
		n, err := pe.writeStreamForState(nil, kbuf, len(kbuf), false, forceNonblock, true)
		return dstFDCountResult(n, err)
	}
	if validPrefix == 0 && faultAfterPrefix {
		_, err := pe.peekOrReadStreamForState(nil, 0, true, forceNonblock, true)
		if err != nil {
			return dstFDCountResult(0, err)
		}
		return -1, syscall.EFAULT, true
	}
	kbuf, err := pe.peekOrReadStreamForState(nil, validPrefix, false, forceNonblock, true)
	if len(kbuf) > 0 {
		return dstScatterBytes(buf, iovs, isVec, kbuf), 0, true
	}
	return dstFDCountResult(0, err)
}

func dstRunProcIO(pf *dstProcFile, buf []byte, iovs []syscall.Iovec, isVec bool, total, validPrefix int, verifyLen uint64, faultAfterPrefix bool, off int64, flags int, usePos, isV2 bool) (int, syscall.Errno, bool) {
	pf.coarseStep(!usePos, true)
	if isV2 {
		if ferr := dstValidateRWFFlagsTarget(pf.isDir, false, true, false, false, false, flags); ferr != 0 {
			return -1, ferr, true
		}
	}
	if err := pf.enter(); err != nil {
		return -1, dstFDErr(err), true
	}
	if pf.isDir {
		pf.leave()
		return -1, syscall.EISDIR, true
	}
	if total == 0 {
		pf.leave()
		return 0, 0, true
	}
	var stackBuf [dstPageSize]byte
	kbuf, efault, err := pf.readPreparedLocked(validPrefix, verifyLen, off, usePos, validPrefix == 0 && faultAfterPrefix, stackBuf[:0])
	pf.leave()
	if errno := dstFDErr(err); errno != 0 {
		return -1, errno, true
	}
	if efault {
		return -1, syscall.EFAULT, true
	}
	if len(kbuf) == 0 {
		return 0, 0, true
	}
	return dstScatterBytes(buf, iovs, isVec, kbuf), 0, true
}

func dstDispatchBackendIO(desc dstOpenDesc, buf []byte, iovs []syscall.Iovec, isVec bool, total, validPrefix int, verifyLen uint64, faultAfterPrefix bool, off int64, flags int, isWrite, usePos, isV2 bool) (int, syscall.Errno, bool) {
	switch b := desc.(type) {
	case *dstFile:
		return dstRunFileIO(b, buf, iovs, isVec, total, validPrefix, verifyLen, faultAfterPrefix, off, flags, isWrite, usePos, isV2)
	case *dstPipeEnd:
		return dstRunPipeIO(b, buf, iovs, isVec, total, validPrefix, faultAfterPrefix, flags, isWrite, usePos, isV2)
	default:
		return dstRunProcIO(desc.(*dstProcFile), buf, iovs, isVec, total, validPrefix, verifyLen, faultAfterPrefix, off, flags, usePos, isV2)
	}
}

func dstSysScalarIO(fd int, buf []byte, hasBuf, accessOk bool, reqCount uintptr, off int64, isWrite, isPos bool) (int, syscall.Errno, bool) {
	if !dstSimHandledFD(fd) {
		return -1, 0, false
	}
	if isPos && off < 0 {
		return -1, syscall.EINVAL, true
	}
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if merr := dstPreflightOpenMode(entry.backend, isWrite, isPos); merr != 0 {
		return -1, merr, true
	}
	if !accessOk {
		return -1, syscall.EFAULT, true
	}
	clamped := int(min(reqCount, uintptr(dstMaxRWCountInt)))
	validPrefix := 0
	faultAfterPrefix := false
	if clamped > 0 {
		if hasBuf {
			validPrefix = clamped
		} else {
			faultAfterPrefix = true
		}
	}
	return dstDispatchBackendIO(entry.backend, buf, nil, false, clamped, validPrefix, uint64(reqCount), faultAfterPrefix, off, 0, isWrite, isPos, false)
}

func dstSysVecIO(fd int, iovs []syscall.Iovec, hasIovPtr bool, iovcnt int, off int64, flags int, isWrite, isPos, isV2 bool) (int, syscall.Errno, bool) {
	if isPos {
		if (!isV2 && off < 0) || (isV2 && off < -1) {
			return -1, syscall.EINVAL, true
		}
	}
	usePos := isPos && (!isV2 || off >= 0)
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	if merr := dstPreflightOpenMode(entry.backend, isWrite, usePos); merr != 0 {
		return -1, merr, true
	}
	total, validPrefix, faultAfterPrefix, errno := dstValidateIovecs(iovs, hasIovPtr, iovcnt)
	if errno != 0 {
		return -1, errno, true
	}
	if total == 0 {
		return 0, 0, true
	}
	return dstDispatchBackendIO(entry.backend, nil, iovs, true, total, validPrefix, uint64(total), faultAfterPrefix, off, flags, isWrite, usePos, isV2)
}

// ---------------------------------------------------------------------------
// SYS_GETDENTS64.

type dstDirent64Item struct {
	ino   uint64
	off   int64
	dtype uint8
	name  string
}

func dstDirent64Reclen(name string) int {
	return (19 + len(name) + 1 + 7) &^ 7
}

func dstModeToDirentType(mode FileMode) uint8 {
	switch {
	case mode.IsDir():
		return syscall.DT_DIR
	case mode&ModeSymlink != 0:
		return syscall.DT_LNK
	case mode&ModeCharDevice != 0:
		return syscall.DT_CHR
	case mode&ModeNamedPipe != 0:
		return syscall.DT_FIFO
	case mode&ModeSocket != 0:
		return syscall.DT_SOCK
	default:
		return syscall.DT_REG
	}
}

//go:linkname dstPutNativeDirent64Header
func dstPutNativeDirent64Header(rec []byte, bigEndian bool, ino uint64, off int64, reclen uint16) {
	if bigEndian {
		byteorder.BEPutUint64(rec[0:8], ino)
		byteorder.BEPutUint64(rec[8:16], uint64(off))
		byteorder.BEPutUint16(rec[16:18], reclen)
		return
	}
	byteorder.LEPutUint64(rec[0:8], ino)
	byteorder.LEPutUint64(rec[8:16], uint64(off))
	byteorder.LEPutUint16(rec[16:18], reclen)
}

func dstPackDirent64Items(items []dstDirent64Item, hasBuf bool, maxBytes, rawCnt int, scratch []byte) (kbuf []byte, nextOff int64, errno syscall.Errno) {
	firstLen := dstDirent64Reclen(items[0].name)
	if firstLen > rawCnt {
		return nil, 0, syscall.EINVAL
	}
	if !hasBuf {
		return nil, 0, syscall.EFAULT
	}
	totalBytes := 0
	fit := 0
	for _, it := range items {
		reclen := dstDirent64Reclen(it.name)
		if totalBytes+reclen > maxBytes {
			break
		}
		totalBytes += reclen
		fit++
	}
	if totalBytes <= cap(scratch) {
		kbuf = scratch[:totalBytes]
		clear(kbuf)
	} else {
		kbuf = make([]byte, totalBytes)
	}
	pos := 0
	for _, it := range items[:fit] {
		reclen := dstDirent64Reclen(it.name)
		rec := kbuf[pos : pos+reclen]
		dstPutNativeDirent64Header(rec, goarch.BigEndian, it.ino, it.off, uint16(reclen))
		rec[18] = it.dtype
		copy(rec[19:], it.name)
		nextOff = it.off
		pos += reclen
	}
	return kbuf, nextOff, 0
}

func dstSysGetdents64(fd int, out []byte, hasBuf bool, cnt int) (int, syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return -1, errno, handled
	}
	maxBytes := cnt
	if hasBuf && len(out) < maxBytes {
		maxBytes = len(out)
	}
	switch b := entry.backend.(type) {
	case *dstPipeEnd:
		b.coarseStateStep(nil, false, true)
		if err := b.enterConnected(); err != nil {
			return -1, dstFDErr(err), true
		}
		b.p.mu.Unlock()
		return -1, syscall.ENOTDIR, true
	case *dstFile:
		b.coarseRecordAfterDep(true, false)
		dstCoarseRecord(dstCoarseNamespaceID(), false)
		b.diskDelay()
		if err := b.enter(); err != nil {
			return -1, dstFDErr(err), true
		}
		var stackNames [32]string
		var stackItems [34]dstDirent64Item
		var stackBuf [dstPageSize]byte
		var kbuf []byte
		var perr syscall.Errno
		if !b.node.isDir {
			perr = syscall.ENOTDIR
		} else if b.node.unlinked {
			perr = syscall.ENOENT
		} else {
			all := dstSortedEntryNamesMapIntoLocked(b.node.entries, stackNames[:0])
			total := 2 + len(all)
			if b.dirpos < int64(total) {
				cur := int(max(int64(0), b.dirpos))
				parentIno := b.node.ino
				if b.dentry != nil && b.dentry.parent != nil && b.dentry.parent.node != nil {
					parentIno = b.dentry.parent.node.ino
				}
				items := stackItems[:0]
				for idx := cur; idx < total; idx++ {
					switch idx {
					case 0:
						items = append(items, dstDirent64Item{
							ino:   b.node.ino,
							off:   1,
							dtype: syscall.DT_DIR,
							name:  ".",
						})
					case 1:
						items = append(items, dstDirent64Item{
							ino:   parentIno,
							off:   2,
							dtype: syscall.DT_DIR,
							name:  "..",
						})
					default:
						name := all[idx-2]
						child := b.node.entries[name]
						dstCoarseNodeRecord(child, false)
						items = append(items, dstDirent64Item{
							ino:   child.ino,
							off:   int64(idx + 1),
							dtype: dstModeToDirentType(child.mode),
							name:  name,
						})
					}
				}
				var nextOff int64
				kbuf, nextOff, perr = dstPackDirent64Items(items, hasBuf, maxBytes, cnt, stackBuf[:0])
				if perr == 0 {
					b.dirpos = nextOff
				}
			}
		}
		b.leave()
		if perr != 0 {
			return -1, perr, true
		}
		if len(kbuf) == 0 {
			return 0, 0, true
		}
		return copy(out, kbuf), 0, true
	default:
		pf := entry.backend.(*dstProcFile)
		pf.coarseStep(true, true)
		if !pf.isDir {
			return -1, syscall.ENOTDIR, true
		}
		dstCoarseRecord(dstCoarseProcFDTableIDFor(pf.fdDirHost, pf.fdDirProc), false)
		if !dstProcObserveTaskAlive(pf.fdDirHost, pf.fdDirPID, pf.fdDirProc) {
			return -1, syscall.ENOENT, true
		}
		all := dstFDListProc(pf.fdDirHost, pf.fdDirProc)
		var stackItems [34]dstDirent64Item
		var stackUsed [32]int
		var stackBuf [dstPageSize]byte
		var kbuf []byte
		usedFDs := stackUsed[:0]
		var perr syscall.Errno
		if err := pf.enter(); err != nil {
			return -1, dstFDErr(err), true
		}
		total := int64(2 + len(all))
		cur := max(int64(0), pf.off)
		if cur < total {
			items := stackItems[:0]
			for idx := int(cur); idx < int(total); idx++ {
				switch idx {
				case 0:
					items = append(items, dstDirent64Item{
						ino:   1,
						off:   1,
						dtype: syscall.DT_DIR,
						name:  ".",
					})
				case 1:
					items = append(items, dstDirent64Item{
						ino:   2,
						off:   2,
						dtype: syscall.DT_DIR,
						name:  "..",
					})
				default:
					e := all[idx-2]
					usedFDs = append(usedFDs, e.fd)
					items = append(items, dstDirent64Item{
						ino:   uint64(e.fd),
						off:   int64(idx + 1),
						dtype: dstModeToDirentType(ModeSymlink),
						name:  strconv.Itoa(e.fd),
					})
				}
			}
			var nextOff int64
			kbuf, nextOff, perr = dstPackDirent64Items(items, hasBuf, maxBytes, cnt, stackBuf[:0])
			if perr == 0 {
				pf.off = nextOff
			}
		}
		pf.leave()
		for _, ufd := range usedFDs {
			dstCoarseRecord(dstCoarseFDIDFor(pf.fdDirHost, pf.fdDirProc, ufd), false)
		}
		if perr != 0 {
			return -1, perr, true
		}
		if len(kbuf) == 0 {
			return 0, 0, true
		}
		return copy(out, kbuf), 0, true
	}
}

// ---------------------------------------------------------------------------
// TRUNCATE* and FTRUNCATE*.

func dstSysTruncate(path string, pathErr syscall.Errno, length int64) (syscall.Errno, bool) {
	return dstFDErr(dstTruncatePath(path, pathErr, length, dstLookupAssertFinalSlash|dstLookupAllowProc)), true
}

func dstSysFtruncate(fd int, length int64) (syscall.Errno, bool) {
	if length < 0 {
		return syscall.EINVAL, true
	}
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstFile:
		return dstFDErr(b.truncateForState(nil, length, true)), true
	case *dstPipeEnd:
		return dstFDErr(b.truncateForState(nil, length, true)), true
	default:
		return dstFDErr(entry.backend.(*dstProcFile).truncateForState(nil, length, true)), true
	}
}

// ---------------------------------------------------------------------------
// FADVISE64* and CorruptFile platter bit-rot reload on clean FADV_DONTNEED.

//go:linkname dstValidateFadviseAdvice
func dstValidateFadviseAdvice(arch string, advice int) (isDontNeed, ok bool) {
	switch advice {
	case 0, 1, 2, 3:
		return false, true
	}
	if arch == "s390x" {
		switch advice {
		case 6:
			return true, true
		case 7:
			return false, true
		default:
			return false, false
		}
	}
	switch advice {
	case 4:
		return true, true
	case 5:
		return false, true
	default:
		return false, false
	}
}

func (node *dstFSNode) reloadCleanRotLocked(offset, length int64) {
	curSize := int64(len(node.data))
	if curSize == 0 || len(node.rot) == 0 || offset >= curSize {
		return
	}
	const maxInt64 = 1<<63 - 1
	startPg := (offset + dstPageSize - 1) / dstPageSize
	var endPg int64
	if length == 0 || offset > maxInt64-length || offset+length >= curSize {
		endPg = (curSize + dstPageSize - 1) / dstPageSize
	} else {
		endPg = (offset + length) / dstPageSize
	}
	if startPg >= endPg {
		return
	}
	if node.everMappedWrite.Load() {
		node.syncMmapBlocksLocked()
	}

	var offs []int64
	for off := range node.rot {
		pg := off / dstPageSize
		if pg >= startPg && pg < endPg {
			offs = append(offs, off)
		}
	}
	if len(offs) == 0 {
		return
	}
	slices.Sort(offs)

	reloaded := false
	for i := 0; i < len(offs); {
		pg := offs[i] / dstPageSize
		j := i + 1
		for j < len(offs) && offs[j]/dstPageSize == pg {
			j++
		}
		pStart := pg * dstPageSize
		curValid := int(min(int64(dstPageSize), curSize-pStart))
		durValid := int(max(0, min(int64(dstPageSize), node.synced.size-pStart)))
		if curValid > 0 && curValid == durValid && !node.isPageDroppedLocked(pg) &&
			dstBlocksSpanEndAt(node.blocks, pg) > pg && dstBlocksSpanEndAt(node.synced.blocks, pg) > pg &&
			dstDurablePageMatchesSlice(node.synced.pages[pg], node.data[pStart:pStart+int64(curValid)]) {
			var buf [dstPageSize]byte
			if old := node.synced.pages[pg]; old != nil {
				buf = *old
			}
			for _, off := range offs[i:j] {
				mask := node.rot[off]
				node.data[off] ^= mask
				buf[off%dstPageSize] ^= mask
				delete(node.rot, off)
			}
			if dstBytesAllZero(buf[:]) {
				delete(node.synced.pages, pg)
			} else {
				if node.synced.pages == nil {
					node.synced.pages = make(map[int64]dstDurablePage)
				}
				node.synced.pages[pg] = &buf
			}
			reloaded = true
		}
		i = j
	}
	if len(node.rot) == 0 {
		node.rot = nil
	}
	if reloaded {
		dstCoarseNodeRecord(node, true)
		dstKernelRaceReleaseMerge(unsafe.Pointer(&node.dataSync))
	}
}

func dstSysFadvise64(fd int, offset, length int64, advice int) (syscall.Errno, bool) {
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return errno, handled
	}
	switch b := entry.backend.(type) {
	case *dstPipeEnd:
		b.coarseStateStep(nil, false, true)
		if err := b.enterConnected(); err != nil {
			return dstFDErr(err), true
		}
		b.p.mu.Unlock()
		return syscall.ESPIPE, true
	case *dstProcFile:
		b.coarseStep(false, true)
		if _, ok := dstValidateFadviseAdvice(runtime.GOARCH, advice); !ok || offset < 0 || length < 0 {
			return syscall.EINVAL, true
		}
		return 0, true
	default:
		d := entry.backend.(*dstFile)
		isDontNeed, adviceOK := dstValidateFadviseAdvice(runtime.GOARCH, advice)
		validArgs := adviceOK && offset >= 0 && length >= 0
		isReg := !d.isDir && !d.isDev
		d.coarseRecordAfterDep(false, isDontNeed && validArgs && isReg)
		if isDontNeed && validArgs && isReg {
			d.diskDelay()
		}
		if err := d.enter(); err != nil {
			return dstFDErr(err), true
		}
		defer d.leave()
		if !validArgs {
			return syscall.EINVAL, true
		}
		if isDontNeed && d.node.isRegular() {
			d.node.reloadCleanRotLocked(offset, length)
		}
		return 0, true
	}
}
