// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os

import (
	"cmp"
	isync "internal/sync"
	"slices"
	"syscall"
	"unsafe"
)

const (
	dstMadvCold         = 20
	dstMadvPopulateRead = 22
)

// dstMMapPageSize is the SIMULATED page size: a fixed constant, not the host's
// syscall.Getpagesize(), so a seed accepts exactly the same offsets on a
// 4K-page x86 machine and a 16K-page arm64 one — page geometry is machine
// state, and validating against it would make run outcomes machine-dependent.
// 4096 is the ubiquitous value; every 16K-aligned offset is also 4K-aligned,
// so host-derived offsets stay valid.
const dstMMapPageSize = 4096

//go:linkname dstSetMmapHook syscall.dstSetMmapHook
func dstSetMmapHook(func(fd int, offset int64, length int, prot int, flags int) (data []byte, err syscall.Errno, handled bool))

//go:linkname dstSetMunmapHook syscall.dstSetMunmapHook
func dstSetMunmapHook(func(data []byte) (err syscall.Errno, handled bool))

//go:linkname dstSetMprotectHook syscall.dstSetMprotectHook
func dstSetMprotectHook(func(data []byte, prot int) (err syscall.Errno, handled bool))

//go:linkname dstSetMadviseHook syscall.dstSetMadviseHook
func dstSetMadviseHook(func(data []byte, advice int) (err syscall.Errno, handled bool))

func init() {
	dstSetMmapHook(dstFDMmap)
	dstSetMunmapHook(dstMunmap)
	dstSetMprotectHook(dstMprotect)
	dstSetMadviseHook(dstMadvise)
}

type dstMMapEntry struct {
	// data is the window the system under test holds: a slice of the real
	// mapping, starting at file offset off. mapBase/mapLen are the mapping
	// itself, which always starts at file offset 0 (see dstPageCacheMap), so
	// data's first byte is mapBase+off.
	data    []byte
	mapBase uintptr
	mapLen  uintptr
	node    *dstFSNode
	// file is the open file description the mapping was taken through:
	// on Linux a shared mapping references the description, so advisory locks
	// it holds outlive its descriptors' close until the mapping is gone
	// (finishReleaseLocked, dstMMapReleaseFileLocked).
	file  *dstFile
	mnt   *dstVFSMount
	seq   uint64
	epoch uint64
	host  uint32
	proc  uint32
	off   int64
	// writable is the map-time prot's write bit; fdWritable is the backing
	// descriptor's access mode at map time — the model's VM_MAYWRITE, which
	// caps what mprotect may grant later (an O_RDWR-backed read-only mapping
	// may upgrade to PROT_READ|PROT_WRITE; an O_RDONLY-backed one may not).
	writable   bool
	fdWritable bool
}

var dstMMapRegistry struct {
	mu      isync.KernelMutex
	epoch   uint64
	nextSeq uint64
	maps    map[*byte][]*dstMMapEntry
}

func dstMMapRollLocked() {
	if e := dstFSEpoch(); e != dstMMapRegistry.epoch || dstMMapRegistry.maps == nil {
		dstMMapRegistry.epoch = e
		dstMMapRegistry.nextSeq = 0
		dstMMapRegistry.maps = make(map[*byte][]*dstMMapEntry)
	}
}

func dstMMapKey(data []byte) (*byte, syscall.Errno) {
	if len(data) == 0 || len(data) != cap(data) {
		return nil, syscall.EINVAL
	}
	return &data[cap(data)-1], 0
}

func dstMMapRange(data []byte) (uintptr, uintptr, syscall.Errno) {
	if len(data) == 0 {
		return 0, 0, syscall.EINVAL
	}
	start := uintptr(unsafe.Pointer(&data[0]))
	end := start + uintptr(len(data))
	if end < start {
		return 0, 0, syscall.EINVAL
	}
	return start, end, 0
}

func dstMMapAlignedLen(n uintptr) uintptr {
	if n > ^uintptr(0)-(dstMMapPageSize-1) {
		return n
	}
	return (n + dstMMapPageSize - 1) &^ (dstMMapPageSize - 1)
}

func dstMMapProtValid(prot int) bool {
	return prot == syscall.PROT_NONE || prot == syscall.PROT_READ || prot == syscall.PROT_READ|syscall.PROT_WRITE
}

func dstAnonMmap(offset int64, length int, prot int, flags int) ([]byte, syscall.Errno, bool) {
	if !dstFSActive() {
		return nil, 0, false
	}
	if length <= 0 {
		return nil, syscall.EINVAL, true
	}
	// Linux ksys_mmap_pgoff requires offset_in_page(offset) == 0 before
	// ignoring pgoff and fd on MAP_ANONYMOUS.
	if offset&(dstMMapPageSize-1) != 0 {
		return nil, syscall.EINVAL, true
	}
	if flags&^syscall.MAP_NORESERVE != syscall.MAP_PRIVATE|syscall.MAP_ANON {
		return nil, syscall.EINVAL, true
	}
	if !dstMMapProtValid(prot) {
		return nil, syscall.EACCES, true
	}
	writable := prot&syscall.PROT_WRITE != 0
	host, proc := dstFSCurrentNode()

	// Roll the filesystem epoch before carving from dstMapRegion: dstFSRoll
	// resets the shared mapping region whenever a run's first filesystem
	// operation sees dstFS.disks == nil, so an anonymous mapping taken before
	// any file operation must initialize the run's dstFS epoch first or the
	// later file operation would reset dstMapRegion on top of the live slice.
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstFSRoll()

	dstMMapRegistry.mu.Lock()
	mapLen := uintptr(length)
	mapBase := dstPageCacheMapAnon(mapLen, int32(prot))
	if mapBase == 0 {
		dstMMapRegistry.mu.Unlock()
		return nil, syscall.ENOMEM, true
	}
	data := unsafe.Slice((*byte)(unsafe.Pointer(mapBase)), length)
	dstMMapRollLocked()
	key, errno := dstMMapKey(data)
	if errno != 0 {
		dstPageCacheUnmap(mapBase, mapLen, dstSpanRetired)
		dstMMapRegistry.mu.Unlock()
		return nil, errno, true
	}
	dstMMapRegistry.nextSeq++
	dstMMapRegistry.maps[key] = append(dstMMapRegistry.maps[key], &dstMMapEntry{
		data:       data,
		mapBase:    mapBase,
		mapLen:     mapLen,
		seq:        dstMMapRegistry.nextSeq,
		epoch:      dstFSEpoch(),
		host:       host,
		proc:       proc,
		writable:   writable,
		fdWritable: true,
	})
	dstMMapRegistry.mu.Unlock()
	return data, 0, true
}

func dstFDMmap(fd int, offset int64, length int, prot int, flags int) ([]byte, syscall.Errno, bool) {
	if flags&syscall.MAP_ANON != 0 {
		return dstAnonMmap(offset, length, prot, flags)
	}
	if fd >= 0 && !dstFDInVirtualRange(fd) {
		return nil, 0, false
	}
	if !dstFSActive() {
		return nil, syscall.EBADF, true
	}
	if length <= 0 || offset&(dstMMapPageSize-1) != 0 {
		return nil, syscall.EINVAL, true
	}
	entry, handled, errno := dstFDLookup(fd)
	if !handled || errno != 0 {
		return nil, errno, handled
	}
	if offset < 0 {
		return nil, syscall.EINVAL, true
	}
	if !dstMMapProtValid(prot) {
		return nil, syscall.EACCES, true
	}
	writable := prot&syscall.PROT_WRITE != 0
	if pe, isPipe := entry.backend.(*dstPipeEnd); isPipe {
		if flags != syscall.MAP_SHARED && flags != syscall.MAP_PRIVATE {
			return nil, syscall.EINVAL, true
		}
		pe.coarseStateStep(nil, false, true)
		if err := pe.enter(); err != nil {
			return nil, dstFDErr(err), true
		}
		defer pe.p.mu.Unlock()
		if cerr := pe.checkMountConnectedLocked(); cerr != 0 {
			return nil, cerr, true
		}
		if !pe.canRead || (flags == syscall.MAP_SHARED && writable && !pe.canWrite) {
			return nil, syscall.EACCES, true
		}
		return nil, syscall.ENODEV, true
	}
	if flags != syscall.MAP_SHARED {
		return nil, syscall.EINVAL, true
	}
	file, ok := entry.backend.(*dstFile)
	if !ok {
		return nil, syscall.ENODEV, true
	}

	file.coarseRecordAfterDep(false, writable)
	file.diskDelay()
	if err := file.enter(); err != nil {
		return nil, dstFDErr(err), true
	}
	defer file.leave()
	if file.node == nil || !file.node.isRegular() {
		// Non-regular VFS nodes (directories, character devices, special nodes)
		// have no page-cache memfd to map and return ENODEV.
		return nil, syscall.ENODEV, true
	}
	if !file.rd || writable && !file.wr {
		return nil, syscall.EACCES, true
	}
	if err := file.diskEIOOp(dstFSOpMmap); err != nil {
		return nil, dstFDErr(err), true
	}
	host, proc := dstFSCurrentNode()
	// enter() above holds dstFS.mu until leave(): node reads here are under the
	// tree lock, and the registry lock nests inside it — the same order
	// dstMunmap and the release paths use.
	//
	// The window may extend past the file's end — a RESERVATION, the shape a
	// database maps its data file with: pages wholly past EOF trap on access
	// (the process dies, as under production SIGBUS) and become readable when
	// the file grows over them, with no remapping. No bound is checked here:
	// offset and length are each int64-bounded, so their uintptr sum cannot
	// wrap on the 64-bit hosts mappings require, and a window the region
	// cannot hold is the carve's deterministic ENOMEM below.

	dstMMapRegistry.mu.Lock()
	// The mapping starts at file offset 0 and runs to the end of the window the
	// caller asked for; the caller's window is the tail of it. Pages past the
	// file's end are mapped but not backed: they trap on access, exactly as a
	// reservation over a short file does in production.
	mapLen := uintptr(offset) + uintptr(length)
	mapBase := dstPageCacheMap(file.node.pc.fd, mapLen, int32(prot))
	if mapBase == 0 {
		// The region is exhausted — deterministically: the bump pointer is a
		// pure function of the run's mapping sequence. Production's mmap says
		// ENOMEM when the address space cannot hold the mapping.
		dstMMapRegistry.mu.Unlock()
		return nil, syscall.ENOMEM, true
	}
	data := unsafe.Slice((*byte)(unsafe.Pointer(mapBase+uintptr(offset))), length)

	dstMMapRollLocked()
	key, errno := dstMMapKey(data)
	if errno != 0 {
		dstPageCacheUnmap(mapBase, mapLen, dstSpanRetired)
		dstMMapRegistry.mu.Unlock()
		return nil, errno, true
	}
	dstMMapRegistry.nextSeq++
	dstMMapRegistry.maps[key] = append(dstMMapRegistry.maps[key], &dstMMapEntry{
		data:       data,
		mapBase:    mapBase,
		mapLen:     mapLen,
		node:       file.node,
		file:       file,
		mnt:        file.mnt,
		seq:        dstMMapRegistry.nextSeq,
		epoch:      dstFSEpoch(),
		host:       host,
		proc:       proc,
		off:        offset,
		writable:   writable,
		fdWritable: file.wr,
	})
	file.node.liveMaps++
	file.mnt.addOpenRefLocked(file.wr)
	if writable {
		file.node.ensureWritebackSnapLocked()
		file.node.everMappedWrite.Store(true)
	}
	dstMMapRegistry.mu.Unlock()
	return data, 0, true
}

func dstMMapLookupRangeLocked(start, end uintptr, host, proc uint32) (*dstMMapEntry, syscall.Errno, bool) {
	dstMMapRollLocked()
	var foundOther bool
	for _, bucket := range dstMMapRegistry.maps {
		for _, candidate := range bucket {
			mapStart, mapEnd, errno := dstMMapRange(candidate.data)
			if errno != 0 || start < mapStart || end > mapEnd {
				continue
			}
			if candidate.epoch == dstFSEpoch() && candidate.host == host && candidate.proc == proc {
				return candidate, 0, true
			}
			if candidate.epoch == dstFSEpoch() {
				foundOther = true
			}
		}
	}
	if foundOther {
		return nil, syscall.EINVAL, true
	}
	return nil, 0, false
}

func dstMMapLookupRange(data []byte) (*dstMMapEntry, syscall.Errno, bool) {
	start, end, errno := dstMMapRange(data)
	if errno != 0 {
		return nil, errno, true
	}
	host, proc := dstFSCurrentNode()
	dstMMapRegistry.mu.Lock()
	entry, errno, handled := dstMMapLookupRangeLocked(start, end, host, proc)
	dstMMapRegistry.mu.Unlock()
	return entry, errno, handled
}

// dstMMapLiveThroughLocked counts this run's live mappings taken through
// file's description. The mapping registry's lock is held.
func dstMMapLiveThroughLocked(file *dstFile) int {
	if file == nil {
		return 0
	}
	n := 0
	for _, bucket := range dstMMapRegistry.maps {
		for _, entry := range bucket {
			if entry.file == file && entry.epoch == dstFSEpoch() {
				n++
			}
		}
	}
	return n
}

// dstMMapReleaseFileLocked is the description's side of an unmap: when the
// dropped mapping was the last one through its description and that
// description's descriptor already closed holding a flock, the lock's
// release is now due. Returns it for the caller to perform once the locks
// are dropped (the release announces to the explorer, which yields). The
// mapping registry's lock is held; the decision is atomic against
// finishReleaseLocked, which records the pending release under the same lock.
func dstMMapReleaseFileLocked(file *dstFile) *dstFlockPending {
	if file == nil || dstMMapLiveThroughLocked(file) > 0 || (!file.mntReleased && file.refs > 0) {
		return nil
	}
	return file.flockPending.Swap(nil)
}

func dstMunmap(data []byte) (syscall.Errno, bool) {
	if len(data) > 0 && dstFSActive() {
		dstCoarseRangeDep(uintptr(unsafe.Pointer(&data[0])), dstMMapAlignedLen(uintptr(len(data))), true)
	}
	return dstMunmapLocked(data)
}

func dstMunmapLocked(data []byte) (syscall.Errno, bool) {
	key, errno := dstMMapKey(data)
	if errno != 0 {
		return errno, true
	}
	start, end, errno := dstMMapRange(data)
	if errno != 0 {
		return errno, true
	}
	host, proc := dstFSCurrentNode()
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	errno, handled, pending := dstMunmapRegistryLocked(data, key, start, end, host, proc)
	dstFlockReleasePendingLocked(pending)
	return errno, handled
}

func dstMunmapRegistryLocked(data []byte, key *byte, start, end uintptr, host, proc uint32) (syscall.Errno, bool, *dstFlockPending) {
	dstMMapRegistry.mu.Lock()
	defer dstMMapRegistry.mu.Unlock()
	dstMMapRollLocked()
	bucket := dstMMapRegistry.maps[key]
	for i := len(bucket) - 1; i >= 0; i-- {
		entry := bucket[i]
		if entry.epoch == dstFSEpoch() && entry.host == host && entry.proc == proc && len(entry.data) == len(data) && len(entry.data) != 0 && &entry.data[0] == &data[0] {
			dstPageCacheUnmap(entry.mapBase, entry.mapLen, dstSpanUnmapped)
			entry.mnt.dropOpenRefLocked(entry.fdWritable)
			if entry.node != nil {
				entry.node.liveMaps--
				dstNodeNotifyPinDropLocked(entry.node)
			}
			bucket = append(bucket[:i], bucket[i+1:]...)
			if len(bucket) == 0 {
				delete(dstMMapRegistry.maps, key)
			} else {
				dstMMapRegistry.maps[key] = bucket
			}
			return 0, true, dstMMapReleaseFileLocked(entry.file)
		}
	}
	for _, entry := range bucket {
		if entry.epoch == dstFSEpoch() && len(entry.data) == len(data) && len(entry.data) != 0 && &entry.data[0] == &data[0] {
			return syscall.EINVAL, true, nil
		}
	}
	for _, bucket := range dstMMapRegistry.maps {
		for _, entry := range bucket {
			mapStart, mapEnd, errno := dstMMapRange(entry.data)
			if errno != 0 {
				continue
			}
			if start >= mapStart && end <= mapEnd && entry.epoch == dstFSEpoch() {
				return syscall.EINVAL, true, nil
			}
		}
	}
	return 0, false, nil
}

// dstMMapReleaseHost unmaps every mapping made on host. The host/process crash
// split no longer lives here: a mapping's bytes ARE the page cache's, so a
// dying process leaves its dirty MAP_SHARED pages exactly where the kernel
// leaves them, visible to survivors and to a restart. A dying HOST loses them
// instead, and dstRestoreHostDiskFor is what rewinds the page cache to the
// durable image — this function only gives back the address space.
func dstMMapReleaseHost(host uint32) {
	dstMMapReleaseWhere(func(e *dstMMapEntry) bool { return e.host == host })
}

func dstMMapReleaseProc(proc uint32) {
	dstMMapReleaseWhere(func(e *dstMMapEntry) bool { return e.proc == proc })
}

func dstMMapHasMountOrFlockForProc(proc uint32) bool {
	epoch := dstFSEpoch()
	dstMMapRegistry.mu.Lock()
	empty := dstMMapRegistry.maps == nil || dstMMapRegistry.epoch != epoch
	dstMMapRegistry.mu.Unlock()
	if empty {
		return false
	}
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstMMapRegistry.mu.Lock()
	defer dstMMapRegistry.mu.Unlock()
	if dstMMapRegistry.maps == nil || dstMMapRegistry.epoch != epoch {
		return false
	}
	for _, bucket := range dstMMapRegistry.maps {
		for _, entry := range bucket {
			if entry.epoch != epoch || entry.proc != proc {
				continue
			}
			if (entry.mnt != nil && (entry.fdWritable || entry.mnt.parent != nil || entry.mnt.detached)) ||
				(entry.file != nil && entry.file.flockPending.Load() != nil) {
				return true
			}
		}
	}
	return false
}

// dstMMapReleaseWhere unmaps every mapping of this run that match selects
// (a crashed process's or host's) and releases any deferred advisory locks
// whose last mapping reference just dropped, all within one dstFS.mu critical
// section.
func dstMMapReleaseWhere(match func(*dstMMapEntry) bool) {
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	for _, p := range dstMMapReleaseRegistryLocked(match) {
		dstFlockReleasePendingLocked(p)
	}
}

func dstMMapReleaseRegistryLocked(match func(*dstMMapEntry) bool) []*dstFlockPending {
	dstMMapRegistry.mu.Lock()
	defer dstMMapRegistry.mu.Unlock()
	dstMMapRollLocked()
	var matched []*dstMMapEntry
	for key, bucket := range dstMMapRegistry.maps {
		out := bucket[:0]
		for _, entry := range bucket {
			if entry.epoch == dstFSEpoch() && match(entry) {
				matched = append(matched, entry)
				continue
			}
			out = append(out, entry)
		}
		if len(out) == 0 {
			delete(dstMMapRegistry.maps, key)
		} else {
			dstMMapRegistry.maps[key] = out
		}
	}
	slices.SortFunc(matched, func(a, b *dstMMapEntry) int {
		return cmp.Compare(a.seq, b.seq)
	})
	var pendings []*dstFlockPending
	for _, entry := range matched {
		dstPageCacheUnmap(entry.mapBase, entry.mapLen, dstSpanCrashed)
		entry.mnt.dropOpenRefLocked(entry.fdWritable)
		if entry.node != nil {
			entry.node.liveMaps--
			dstNodeNotifyPinDropLocked(entry.node)
		}
		if p := dstMMapReleaseFileLocked(entry.file); p != nil {
			pendings = append(pendings, p)
		}
	}
	return pendings
}

func dstMprotect(data []byte, prot int) (syscall.Errno, bool) {
	start, end, errno := dstMMapRange(data)
	if errno != 0 {
		return errno, true
	}
	if dstFSActive() {
		dstCoarseRangeDep(start, dstMMapAlignedLen(end-start), true)
	}
	host, proc := dstFSCurrentNode()
	dstFS.mu.Lock()
	defer dstFS.mu.Unlock()
	dstMMapRegistry.mu.Lock()
	dstMMapRollLocked()
	var foundCurrent, foundOther, misaligned bool
	fdWritable := true // all matched current mappings must be fd-writable for a write upgrade
	var writeNodes []*dstFSNode
	for _, bucket := range dstMMapRegistry.maps {
		for _, entry := range bucket {
			mapStart, mapEnd, errno := dstMMapRange(entry.data)
			if errno != 0 || start < mapStart || end > mapEnd || entry.epoch != dstFSEpoch() {
				continue
			}
			// mprotect(2) requires a page-aligned start address. The model's
			// deterministic analog is the FILE offset the subrange starts at
			// (base[0] is file byte 0, so it is the same for every containing
			// entry) — heap addresses would vary run to run.
			if (entry.off+(int64(start)-int64(mapStart)))%dstMMapPageSize != 0 {
				misaligned = true
			}
			if entry.host == host && entry.proc == proc {
				foundCurrent = true
				fdWritable = fdWritable && entry.fdWritable
				if prot&syscall.PROT_WRITE != 0 && entry.node != nil {
					writeNodes = append(writeNodes, entry.node)
				}
			} else {
				foundOther = true
			}
		}
	}
	dstMMapRegistry.mu.Unlock()
	if (foundCurrent || foundOther) && misaligned {
		return syscall.EINVAL, true
	}
	if foundCurrent {
		// A mapping may not gain a permission its backing never had: on file
		// mappings VM_MAYWRITE follows the fd's access mode at map time, not
		// the map-time prot — so an O_RDWR-backed read-only or PROT_NONE
		// mapping may upgrade to PROT_READ|PROT_WRITE, while an O_RDONLY-backed
		// one may not; private anonymous mappings always carry VM_MAYWRITE, and
		// PROT_NONE is always permitted. Only PROT_NONE, PROT_READ, and
		// PROT_READ|PROT_WRITE are modeled (as at map time).
		if !dstMMapProtValid(prot) {
			return syscall.EACCES, true
		}
		if prot&syscall.PROT_WRITE != 0 && !fdWritable {
			return syscall.EACCES, true
		}
		for _, n := range writeNodes {
			n.ensureWritebackSnapLocked()
		}
		if !dstPageCacheProtect(start, end-start, int32(prot)) {
			return syscall.EINVAL, true
		}
		for _, n := range writeNodes {
			n.everMappedWrite.Store(true)
		}
		return 0, true
	}
	if foundOther {
		return syscall.EINVAL, true
	}
	return 0, false
}

func dstMadvise(data []byte, advice int) (syscall.Errno, bool) {
	start, end, errno := dstMMapRange(data)
	if errno != 0 {
		return errno, true
	}
	if advice == syscall.MADV_DONTNEED && dstFSActive() {
		if pre, e, ok := dstMMapLookupRange(data); ok && e == 0 && pre.node == nil {
			dstCoarseRangeDep(start, dstMMapAlignedLen(end-start), true)
		}
	}
	host, proc := dstFSCurrentNode()
	dstMMapRegistry.mu.Lock()
	defer dstMMapRegistry.mu.Unlock()
	entry, errno, handled := dstMMapLookupRangeLocked(start, end, host, proc)
	if !handled || errno != 0 {
		return errno, handled
	}
	// madvise(2) requires a page-aligned start address; the deterministic
	// analog is the subrange's mapping offset (see dstMprotect).
	entryStart, _, errno := dstMMapRange(entry.data)
	if errno != 0 {
		return errno, true
	}
	if (entry.off+(int64(start)-int64(entryStart)))%dstMMapPageSize != 0 {
		return syscall.EINVAL, true
	}
	switch advice {
	case syscall.MADV_NORMAL, syscall.MADV_RANDOM, syscall.MADV_SEQUENTIAL, syscall.MADV_WILLNEED,
		dstMadvPopulateRead, syscall.MADV_HUGEPAGE, dstMadvCold:
		return 0, true
	case syscall.MADV_DONTNEED:
		if entry.node == nil {
			if !dstPageCacheDontNeed(start, dstMMapAlignedLen(end-start)) {
				return syscall.EINVAL, true
			}
		}
		return 0, true
	}
	return syscall.EINVAL, true
}
