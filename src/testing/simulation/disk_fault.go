// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

import "time"

// Disk faults over the per-host filesystem seam, serving as the storage-axis
// counterpart to network fault targeting. Each fault names a host declared with
// Host, plus a host-absolute path for per-file faults, resolves the host to the
// id used by os, and relays the operation through runtime into os without a
// direct package import. Every disk fault models a real storage outcome: EIO
// fires only at media-touching read, write, or fsync calls rather than
// pure-memory calls such as seek, and a failed fsync never advances the durable
// image. ENOSPC fires only when allocating blocks or creating entries exceeds
// the quota, filling remaining free blocks first and reclaiming space when
// files are deleted or truncated. EIO, writeback, ENOSPC, and latency faults
// are explicit toggles that consume no fault RNG, while CorruptFile draws only
// at injection from the isolated fault RNG so identical seeds and fault
// schedules replay identically. Each fault affects only the named host's disk,
// or the single target file for FailFile, leaving every other host and file
// untouched. Calls outside a run or in binaries without os linked are no-ops.
// Call them from within a Run.

// Disk-fault op codes must match os's dst_disk_fault.go.
const (
	diskOpFailDisk uint32 = iota + 1
	diskOpHealDisk
	diskOpFailFile
	diskOpHealFile
	diskOpLimit
	diskOpUnlimit
	diskOpSlow
	diskOpCorruptFile
	diskOpFailWriteback
	diskOpHealWriteback
	diskOpUnslow
)

// Victim-naming rule for every fault below: an undeclared host name panics
// during a run so typo'd victims fail loudly, while calls outside a run are
// no-ops.
//
// FailDisk makes every read, write, and fsync on the named host's disk fail with
// EIO until HealDisk(host) restores it. All-syscall EIO models a forced
// filesystem shutdown, such as an XFS abort or a disconnected block device,
// where the kernel fails every call including reads that sit in the page cache.
// To model a failing storage medium beneath a live page cache where buffered
// reads and writes keep succeeding and only writeback fails, use FailWriteback
// instead. FailDisk targets only the named host's disk, leaving other hosts and
// pure metadata operations untouched. In-memory file content is preserved and
// HealDisk resumes normal I/O, except that any data sync that failed under the
// fault drops the file's dirty pages from the writeback set, matching Linux
// >= 4.13 fsyncgate semantics. A retried sync after HealDisk therefore succeeds
// without persisting those pages, and only pages rewritten after the failure
// reach the durable image. Recovery code must rewrite affected data before
// retrying fsync to survive a subsequent power loss.
func FailDisk(host string) {
	withBubbleFaultCaller("FailDisk", func() { dstDiskFaultOp(diskOpFailDisk, lookupHost(host), 0, "") })
}

// FailWriteback makes writeback on the named host's disk fail. Every fsync and
// fdatasync fails with EIO and drops the file's dirty pages from the writeback
// set under the Linux fsyncgate model, just as under FailDisk. An O_SYNC,
// O_DSYNC, RWF_SYNC, or RWF_DSYNC write applies its bytes to the page cache,
// fails its synchronous writeback, and returns EIO without advancing the stream
// file offset, matching the Linux kernel's generic_write_sync and ksys_write
// path. Buffered reads and writes keep SUCCEEDING from the non-evicting page
// cache without touching the failing medium, modeling media failure beneath a
// live kernel rather than FailDisk's full filesystem shutdown.
// HealWriteback(host) restores writeback, while dirty pages dropped by failed
// syncs remain unpersisted until rewritten. The fault survives CrashHost
// because broken hardware stays broken across a power cycle, and it composes
// independently with FailDisk and FailFile so healing one does not clear the
// others.
func FailWriteback(host string) {
	withBubbleFaultCaller("FailWriteback", func() { dstDiskFaultOp(diskOpFailWriteback, lookupHost(host), 0, "") })
}

// HealWriteback clears the writeback fault set by FailWriteback so sync calls
// on the host succeed again. Faults set by FailDisk or FailFile are unaffected.
func HealWriteback(host string) {
	withBubbleFaultCaller("HealWriteback", func() { dstDiskFaultOp(diskOpHealWriteback, lookupHost(host), 0, "") })
}

// HealDisk clears the host-wide EIO fault set by FailDisk so reads, writes,
// and fsyncs on the host succeed again. Per-file faults set by FailFile are
// unaffected.
func HealDisk(host string) {
	withBubbleFaultCaller("HealDisk", func() { dstDiskFaultOp(diskOpHealDisk, lookupHost(host), 0, "") })
}

// FailFile makes reads, writes, and fsyncs of one regular file on the named
// host fail with EIO, modeling a bad sector on that file's blocks while the
// rest of the host's disk continues working until HealFile restores it. path is
// host-absolute. The fault keys on the underlying inode rather than its path,
// so it follows the file across renames and continues failing on unlinked open
// handles. Faulting a missing path or a directory is a no-op.
func FailFile(host, path string) {
	withBubbleFaultCaller("FailFile", func() { dstDiskFaultOp(diskOpFailFile, lookupHost(host), 0, path) })
}

// HealFile clears the per-file EIO fault set by FailFile on the named host's file.
func HealFile(host, path string) {
	withBubbleFaultCaller("HealFile", func() { dstDiskFaultOp(diskOpHealFile, lookupHost(host), 0, path) })
}

// LimitDisk caps the named host's disk at bytes/4096 allocated 4 KB regular-file
// blocks, modeling a full or filling disk. Sparse Truncate growth allocates 0
// blocks, and in-place overwrites of already-allocated 4 KB pages consume 0 new
// blocks. Writes into sparse holes or past EOF fill remaining free 4 KB blocks
// and fail the remainder at the 4 KB boundary with ENOSPC. fallocate mode 0
// checks unallocated 4 KB blocks in its span atomically, failing with ENOSPC
// without mutating file size or blocks, and creating a new file or directory on
// a disk with 0 free 4 KB blocks fails with ENOSPC. Non-zero pages dirtied
// through a PROT_WRITE mapping count against the same 4 KB block total, while
// reads and mmap stores of 0x00 into an existing sparse hole allocate 0 blocks.
// Space in use is summed on demand across live reachable inodes, so deleting or
// truncating a file frees blocks immediately. Setting a cap below current usage
// is permitted and causes new block allocations and creates to fail until
// usage drops below the cap. bytes must be >= 0. UnlimitDisk removes the cap.
// Call from within a Run.
func LimitDisk(host string, bytes int64) {
	withBubbleFaultCaller("LimitDisk", func() {
		if bytes < 0 {
			panic("testing/simulation: LimitDisk bytes must be >= 0")
		}
		dstDiskFaultOp(diskOpLimit, lookupHost(host), bytes, "")
	})
}

// UnlimitDisk removes the capacity cap set by LimitDisk on the named host's
// disk so writes and creates stop failing with ENOSPC.
func UnlimitDisk(host string) {
	withBubbleFaultCaller("UnlimitDisk", func() { dstDiskFaultOp(diskOpUnlimit, lookupHost(host), 0, "") })
}

// SlowDisk adds perOp of virtual latency to every disk-touching filesystem
// operation on the named host, covering read, write, fsync, open, stat, mkdir,
// remove, rename, readdir, truncate, chmod, and chtimes. Pure in-memory
// operations such as seek, Getwd, and open-handle File.Stat are unaffected. The
// delay applies only to the calling goroutine so a slow disk on one host never
// stalls another host's filesystem, and it consumes no fault RNG so identical
// seeds and schedules replay identically. Because the delay is charged per
// backend operation, composite helpers pay once per underlying disk op:
// os.Rename pays for its internal stat plus the rename, and os.ReadFile or
// os.WriteFile pays for open plus read or write while close is free. A perOp of
// 0 removes the latency, and negative perOp panics. Call from within a Run.
func SlowDisk(host string, perOp time.Duration) {
	withBubbleFaultCaller("SlowDisk", func() {
		if perOp < 0 {
			panic("testing/simulation: SlowDisk perOp must be >= 0")
		}
		dstDiskFaultOp(diskOpSlow, lookupHost(host), int64(perOp), "")
	})
}

// UnslowDisk clears the per-operation latency set by SlowDisk on the named
// host's disk.
func UnslowDisk(host string) {
	withBubbleFaultCaller("UnslowDisk", func() { dstDiskFaultOp(diskOpUnslow, lookupHost(host), 0, "") })
}

// CorruptFile flips one bit of one byte in the named host file's DURABLE image,
// modeling silent media corruption (bit rot) that checksums must detect, as
// distinct from FailFile's explicit EIO sector error. The byte offset and bit
// are drawn from the seeded fault RNG as a deterministic function of the run
// seed and fault schedule. Repeated calls accumulate independent XOR flips so a
// repeat hitting the same offset and bit restores the original platter byte.
// path is host-absolute.
//
// The flip lands on the durable platter rather than in the live page cache.
// Reads while the host stays up continue serving cached bytes until the platter
// is read back, either after CrashHost(host) and a Host reboot or on Linux when
// fadvise64 with POSIX_FADV_DONTNEED reloads clean synced 4 KB pages from disk,
// testing both cold-recovery and live cache-drop integrity checks. Dirty pages
// stay resident in memory across POSIX_FADV_DONTNEED and keep their pending
// platter flips. Writeback heals rot page by page: a successful sync clears
// flips in every page whose committed bytes changed, whereas pages not modified
// since the last commit retain their flips so rot in a write-once header
// survives later appends and syncs elsewhere in the file. A byte-identical
// rewrite leaves existing platter flips in place because content diffing tracks
// page dirtiness.
//
// Corrupting a missing path, a directory or device, or a file whose durable
// image is empty is a no-op that consumes zero draws from the fault RNG,
// preserving downstream fault streams. Call from within a Run.
func CorruptFile(host, path string) {
	withBubbleFaultCaller("CorruptFile", func() { dstDiskFaultOp(diskOpCorruptFile, lookupHost(host), 0, path) })
}
