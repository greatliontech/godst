// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"errors"
	"internal/poll"
	"math"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
	"unsafe"
)

// TestDSTFSVirtualFDFstatIdentity: fstat(2)'s (st_dev, st_ino) pair is the file
// identity inode-keyed SUTs (the SQLite/LMDB per-file lock-dedup pattern) key
// on: distinct files differ, one file reached through two descriptors agrees,
// the identity survives rename, directories report Nlink 2, and two hosts'
// disks report different devices.
func TestDSTFSVirtualFDFstatIdentity(t *testing.T) {
	simulation.Run(1, func() {
		if err := os.WriteFile("/a", []byte("a"), 0o644); err != nil {
			t.Fatalf("WriteFile a: %v", err)
		}
		if err := os.WriteFile("/b", []byte("b"), 0o644); err != nil {
			t.Fatalf("WriteFile b: %v", err)
		}
		statOf := func(name string) syscall.Stat_t {
			f, err := os.Open(name)
			if err != nil {
				t.Fatalf("Open %s: %v", name, err)
			}
			defer f.Close()
			var st syscall.Stat_t
			if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
				t.Fatalf("Fstat %s: %v", name, err)
			}
			return st
		}
		sa, sb := statOf("/a"), statOf("/b")
		if sa.Ino == 0 || sb.Ino == 0 {
			t.Fatalf("zero inode: a=%d b=%d (identity must be nonzero)", sa.Ino, sb.Ino)
		}
		if sa.Dev == 0 {
			t.Fatalf("zero device (identity must be nonzero)")
		}
		if sa.Dev != sb.Dev {
			t.Fatalf("same-disk files report different devices: %d vs %d", sa.Dev, sb.Dev)
		}
		if sa.Ino == sb.Ino {
			t.Fatalf("distinct files share inode %d", sa.Ino)
		}
		if again := statOf("/a"); again.Ino != sa.Ino || again.Dev != sa.Dev {
			t.Fatalf("second open of /a = (%d,%d), want (%d,%d)", again.Dev, again.Ino, sa.Dev, sa.Ino)
		}
		if err := os.Rename("/a", "/moved"); err != nil {
			t.Fatalf("Rename: %v", err)
		}
		if moved := statOf("/moved"); moved.Ino != sa.Ino {
			t.Fatalf("rename moved the inode: %d, want %d", moved.Ino, sa.Ino)
		}
		if err := os.Mkdir("/d", 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if sa.Nlink != 1 {
			t.Fatalf("regular file Nlink = %d, want 1", sa.Nlink)
		}
		sd := statOf("/d")
		if sd.Nlink != 2 {
			t.Fatalf("directory Nlink = %d, want 2", sd.Nlink)
		}
		if sd.Ino == 0 || sd.Ino == sa.Ino || sd.Ino == sb.Ino {
			t.Fatalf("directory inode %d collides or is zero", sd.Ino)
		}

		// uint64() conversions: st_dev's field width is arch-dependent (uint32
		// on mips).
		var h2Dev uint64
		simulation.Host("h2", func() {
			if err := os.WriteFile("/a", []byte("a"), 0o644); err != nil {
				t.Fatalf("h2 WriteFile: %v", err)
			}
			h2Dev = uint64(statOf("/a").Dev)
		})
		if h2Dev == uint64(sa.Dev) {
			t.Fatalf("two hosts' disks share device %d", h2Dev)
		}
	})
}

// TestDSTFSTruncateShrinkUnderLiveMapping: shrinking a file under a live
// mapping is ordinary ftruncate semantics — every entry point (Truncate by
// name, by handle, and O_TRUNC) succeeds, bytes within the new end stay
// readable through the mapping, the partial page's tail zeroes, a whole cut
// page reads zero after a re-growth (never the dropped bytes), and the
// access-side death is pinned by TestDSTFSMappingFaultShapes. The last
// partial page behaves as the kernel page cache: a tail write through a
// writable mapping is visible, and growth exposes it as file content (tmpfs
// semantics — recorded in the spec as non-portable and undurable).
func TestDSTFSTruncateShrinkUnderLiveMapping(t *testing.T) {
	const page = 4096 // the simulated page size
	simulation.Run(1, func() {
		content := make([]byte, 2*page)
		for i := range content {
			content[i] = 'x'
		}
		if err := os.WriteFile("/m", content, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		f, err := os.OpenFile("/m", os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		defer f.Close()
		b, err := syscall.Mmap(int(f.Fd()), 0, 2*page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			t.Fatalf("Mmap: %v", err)
		}
		defer syscall.Munmap(b)

		// Shrink by name, mid-page: succeeds under the live mapping.
		if err := os.Truncate("/m", page/2); err != nil {
			t.Fatalf("shrink under live mapping = %v, want success", err)
		}
		if b[0] != 'x' || b[page/2-1] != 'x' {
			t.Fatalf("bytes within the new end changed: %q %q", b[0], b[page/2-1])
		}
		if b[page/2] != 0 || b[page-1] != 0 {
			t.Fatalf("partial-page tail = %d %d, want zeros (truncate zeroes it)", b[page/2], b[page-1])
		}

		// A tail write through the mapping is visible, and growth exposes it
		// as file content — the kernel page cache's (tmpfs) semantics.
		b[page/2] = 'T'
		if err := f.Truncate(page); err != nil {
			t.Fatalf("grow by handle: %v", err)
		}
		got, err := os.ReadFile("/m")
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if got[page/2] != 'T' {
			t.Fatalf("grown file byte = %q, want the tail write 'T' (page-cache semantics)", got[page/2])
		}

		// Re-grow over the WHOLE cut page: it reads zero, not the dropped 'x's.
		if err := f.Truncate(2 * page); err != nil {
			t.Fatalf("regrow: %v", err)
		}
		if b[page] != 0 || b[2*page-1] != 0 {
			t.Fatalf("re-grown page = %d %d, want zeros: the shrink dropped these bytes", b[page], b[2*page-1])
		}

		// Mprotect over a window that spans past EOF (reservation pages) is
		// legal: protection applies to the mapping, not the file's length.
		if err := os.Truncate("/m", page); err != nil {
			t.Fatalf("shrink for mprotect: %v", err)
		}
		if err := syscall.Mprotect(b, syscall.PROT_READ); err != nil {
			t.Fatalf("Mprotect spanning past EOF = %v, want success", err)
		}

		// O_TRUNC is the third entry point: truncates to zero under the live
		// mapping — the whole mapping is past EOF afterward.
		g, err := os.OpenFile("/m", os.O_RDWR|os.O_TRUNC, 0)
		if err != nil {
			t.Fatalf("O_TRUNC under live mapping = %v, want success", err)
		}
		g.Close()
		if got, _, _, _, _, _, ok := os.DSTFSNodeState("/m"); !ok || len(got) != 0 {
			t.Fatalf("post-O_TRUNC length = %d ok=%v, want 0 true", len(got), ok)
		}
	})
}

// TestDSTFSOpenRootRemovedDirectory: a Root keeps addressing its captured node
// across RENAMES (spec), but once the node is REMOVED the kernel fails entry
// creation in it with ENOENT — openat/mkdirat/renameat in an rmdir'd directory
// never resurrect it.
func TestDSTFSOpenRootRemovedDirectory(t *testing.T) {
	simulation.Run(1, func() {
		if err := os.Mkdir("/d", 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		r, err := os.OpenRoot("/d")
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer r.Close()
		if err := os.Remove("/d"); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if _, err := r.Create("f"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Create in removed root = %v, want ENOENT", err)
		}
		if err := r.Mkdir("sub", 0o755); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Mkdir in removed root = %v, want ENOENT", err)
		}
		if _, err := os.Stat("/d"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("removed dir visible again: Stat = %v, want not-exist", err)
		}

		// The RemoveAll form marks the whole subtree: lookups through a
		// surviving Root find nothing — the host unlinks bottom-up, so the
		// detached children are unreachable (and listings answer ENOENT,
		// the kernel's dead-directory refusal).
		if err := os.MkdirAll("/x/y", 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile("/x/y/f", []byte("data"), 0o644); err != nil {
			t.Fatalf("WriteFile /x/y/f: %v", err)
		}
		ry, err := os.OpenRoot("/x/y")
		if err != nil {
			t.Fatalf("OpenRoot /x/y: %v", err)
		}
		defer ry.Close()
		if err := os.RemoveAll("/x"); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
		if _, err := ry.Create("g"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Create in RemoveAll'd subtree root = %v, want ENOENT", err)
		}
		if _, err := ry.Open("f"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Open of a removed subtree's child through the Root = %v, want not-exist (bottom-up unlink)", err)
		}

		// Rename-over unlinks the replaced (empty) directory. BOTH portable
		// surfaces refuse an existing-directory newname with EEXIST —
		// os.Rename's preamble and os.Root.Rename's (host-probed; see
		// design.md's os.OpenRoot paragraph) — so the dir-over-dir replace
		// is pinned on the internal renameat(2) ladder via the raw hook,
		// and the rooted surface's refusal is pinned alongside it.
		if err := os.Mkdir("/old", 0o755); err != nil {
			t.Fatalf("Mkdir /old: %v", err)
		}
		if err := os.Mkdir("/new", 0o755); err != nil {
			t.Fatalf("Mkdir /new: %v", err)
		}
		rOld, err := os.OpenRoot("/old")
		if err != nil {
			t.Fatalf("OpenRoot /old: %v", err)
		}
		defer rOld.Close()
		rTree, err := os.OpenRoot("/")
		if err != nil {
			t.Fatalf("OpenRoot /: %v", err)
		}
		defer rTree.Close()
		if err := rTree.Rename("new", "old"); !errors.Is(err, syscall.EEXIST) {
			t.Fatalf("rooted Rename onto existing dir = %v, want EEXIST (host os.Root.Rename preamble)", err)
		}
		if err := os.DSTRawRename("/new", "/old"); err != nil {
			t.Fatalf("raw rename over: %v", err)
		}
		if _, err := rOld.Create("f"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Create in renamed-over root = %v, want ENOENT", err)
		}

		// Rename INTO a removed directory fails too.
		if err := os.Mkdir("/live", 0o755); err != nil {
			t.Fatalf("Mkdir /live: %v", err)
		}
		if err := os.WriteFile("/live/f", nil, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		rLive, err := os.OpenRoot("/live")
		if err != nil {
			t.Fatalf("OpenRoot /live: %v", err)
		}
		defer rLive.Close()
		if err := os.Mkdir("/gone", 0o755); err != nil {
			t.Fatalf("Mkdir /gone: %v", err)
		}
		rGone, err := os.OpenRoot("/gone")
		if err != nil {
			t.Fatalf("OpenRoot /gone: %v", err)
		}
		defer rGone.Close()
		if err := os.Remove("/gone"); err != nil {
			t.Fatalf("Remove /gone: %v", err)
		}
		// A root-relative rename cannot cross roots; drive the check through the
		// removed root itself: source resolves (captured node), dest parent is
		// the unlinked node.
		if err := rGone.Mkdir("dst", 0o755); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Mkdir in removed root = %v, want ENOENT", err)
		}
	})
}

// TestDSTFSOpenDirWithOCreateIsEISDIR: open(dir, O_CREAT) is EISDIR on Linux
// even with O_RDONLY — O_CREAT asserts a regular file — on both the named and
// the rooted surface.
func TestDSTFSOpenDirWithOCreateIsEISDIR(t *testing.T) {
	simulation.Run(1, func() {
		if err := os.Mkdir("/d", 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		if _, err := os.OpenFile("/d", os.O_RDONLY|os.O_CREATE, 0o644); !errors.Is(err, syscall.EISDIR) {
			t.Fatalf("named OpenFile(dir, O_RDONLY|O_CREATE) = %v, want EISDIR", err)
		}
		// O_CREAT|O_EXCL: do_open's existence check precedes EISDIR AND the
		// write/O_TRUNC access checks — EEXIST for every access mode.
		for _, extra := range []int{os.O_RDONLY, os.O_WRONLY, os.O_RDWR, os.O_RDONLY | os.O_TRUNC} {
			if _, err := os.OpenFile("/d", extra|os.O_CREATE|os.O_EXCL, 0o644); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("named OpenFile(dir, %#x|O_CREATE|O_EXCL) = %v, want EEXIST", extra, err)
			}
		}
		r, err := os.OpenRoot("/")
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer r.Close()
		if _, err := r.OpenFile("d", os.O_RDONLY|os.O_CREATE, 0o644); !errors.Is(err, syscall.EISDIR) {
			t.Fatalf("rooted OpenFile(dir, O_RDONLY|O_CREATE) = %v, want EISDIR", err)
		}
		for _, extra := range []int{os.O_RDONLY, os.O_WRONLY, os.O_RDWR, os.O_RDONLY | os.O_TRUNC} {
			if _, err := r.OpenFile("d", extra|os.O_CREATE|os.O_EXCL, 0o644); !errors.Is(err, syscall.EEXIST) {
				t.Fatalf("rooted OpenFile(dir, %#x|O_CREATE|O_EXCL) = %v, want EEXIST", extra, err)
			}
		}
		// Plain O_RDONLY on a directory still opens it.
		d, err := os.OpenFile("/d", os.O_RDONLY, 0)
		if err != nil {
			t.Fatalf("OpenFile(dir, O_RDONLY) = %v, want success", err)
		}
		d.Close()
	})
}

// TestDSTFSVirtualFDRawNeverIssuedInRangeFenced: the raw boundary refuses the
// WHOLE reserved virtual-fd range — a number in [base, base+count) that was
// never issued must still fence, exactly like an issued one, so no in-range
// number can ever reach the host.
func TestDSTFSVirtualFDRawNeverIssuedInRangeFenced(t *testing.T) {
	simulation.Run(1, func() {
		neverIssued := uintptr(1<<30 + 999_999)
		if _, _, e := syscall.Syscall(syscall.SYS_READ, neverIssued, 0, 0); e != syscall.EBADF {
			t.Fatalf("Syscall(SYS_READ, neverIssued) = %v, want EBADF", e)
		}
		expectDSTRawSyscallPanic(t, func() {
			syscall.Syscall(syscall.SYS_IOCTL, neverIssued, 0, 0)
		})
		expectDSTRawSyscallPanic(t, func() {
			syscall.RawSyscall(syscall.SYS_WRITE, neverIssued, 0, 0)
		})
	})
}

// TestDSTFSVirtualFDFlockFailedNBConversionLosesLock: Linux's flock conversion
// removes the holder's existing lock BEFORE the conflict scan (fs/locks.c), so
// a failed LOCK_NB conversion has already lost the old lock — EWOULDBLOCK
// leaves the caller holding nothing, and a third process can then take EX even
// while the failed converter's fd is still open. A model that retained the
// lock would produce holder-retains executions no real kernel can.
func TestDSTFSVirtualFDFlockFailedNBConversionLosesLock(t *testing.T) {
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.WriteFile("/lock", []byte("x"), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			locked1 := make(chan error, 1)
			release1 := make(chan struct{})
			locked2 := make(chan error, 1)
			nbRes := make(chan error, 1)
			release2 := make(chan struct{})
			p1done := make(chan error, 1)
			go simulation.Process("p1", func() {
				f, err := os.Open("/lock")
				if err != nil {
					locked1 <- err
					return
				}
				locked1 <- syscall.Flock(int(f.Fd()), syscall.LOCK_SH)
				<-release1
				p1done <- f.Close()
			})
			go simulation.Process("p2", func() {
				f, err := os.Open("/lock")
				if err != nil {
					locked2 <- err
					return
				}
				locked2 <- syscall.Flock(int(f.Fd()), syscall.LOCK_SH)
				// p1's SH conflicts with EX: the nonblocking upgrade fails —
				// and drops p2's own SH on the way, per the kernel.
				nbRes <- syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
				<-release2 // keep the fd OPEN: the lock is gone, the fd is not
				f.Close()
			})
			if err := <-locked1; err != nil {
				t.Fatalf("p1 SH: %v", err)
			}
			if err := <-locked2; err != nil {
				t.Fatalf("p2 SH: %v", err)
			}
			if err := <-nbRes; !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatalf("p2 EX|NB while p1 shared = %v, want EWOULDBLOCK", err)
			}
			close(release1)
			if err := <-p1done; err != nil {
				t.Fatalf("p1 Close: %v", err)
			}
			simulation.Process("p3", func() {
				f, err := os.Open("/lock")
				if err != nil {
					t.Fatalf("p3 Open: %v", err)
				}
				defer f.Close()
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Fatalf("p3 EX|NB after p1 release = %v, want success (p2's failed conversion lost its SH; its open fd holds nothing)", err)
				}
			})
			close(release2)
		})
	})
}

// TestDSTRawFcntlFenced pins that a numeric real fd carries no capability,
// regardless of whether the fcntl command probes or mints a descriptor.
func TestDSTRawFcntlFenced(t *testing.T) {
	simulation.Run(1, func() {
		expectDSTRawSyscallPanic(t, func() {
			syscall.Syscall(syscall.SYS_FCNTL, 1, syscall.F_DUPFD, 0)
		})
		expectDSTRawSyscallPanic(t, func() {
			syscall.Syscall(syscall.SYS_FCNTL, 1, syscall.F_DUPFD_CLOEXEC, 0)
		})
		expectDSTRawSyscallPanic(t, func() {
			syscall.RawSyscall(syscall.SYS_FCNTL, 1, syscall.F_DUPFD, 0)
		})
		expectDSTRawSyscallPanic(t, func() {
			syscall.Syscall(syscall.SYS_FCNTL, 1, syscall.F_GETFD, 0)
		})
	})
}

// TestDSTFSVirtualFDMmapSubrangeAlignment: mprotect/madvise on a subrange
// whose FILE offset is not page-aligned is EINVAL (the deterministic analog of
// the kernel's page-aligned-address requirement); aligned subranges work.
func TestDSTFSVirtualFDMmapSubrangeAlignment(t *testing.T) {
	simulation.Run(1, func() {
		const page = 4096
		if err := os.WriteFile("/m", make([]byte, page*2), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		f, err := os.OpenFile("/m", os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		defer f.Close()
		b, err := syscall.Mmap(int(f.Fd()), 0, page*2, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			t.Fatalf("Mmap: %v", err)
		}
		defer syscall.Munmap(b)
		if err := syscall.Mprotect(b[page:], syscall.PROT_READ); err != nil {
			t.Fatalf("aligned subrange Mprotect: %v", err)
		}
		if err := syscall.Mprotect(b[1:], syscall.PROT_READ); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("unaligned subrange Mprotect = %v, want EINVAL", err)
		}
		if err := syscall.Madvise(b[page:], syscall.MADV_HUGEPAGE); err != nil {
			t.Fatalf("aligned subrange Madvise: %v", err)
		}
		if err := syscall.Madvise(b[3:], syscall.MADV_HUGEPAGE); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("unaligned subrange Madvise = %v, want EINVAL", err)
		}
	})
}

// TestDSTFSVirtualFDMmapLeakedAcrossRunsInert: a mapping leaked out of its run
// is dead residue in the next run — the registry rolls with the epoch, so the
// stale slice is not a mapping there (Munmap answers the deterministic EINVAL)
// and the same file range maps freshly.
func TestDSTFSVirtualFDMmapLeakedAcrossRunsInert(t *testing.T) {
	var leaked []byte
	simulation.Run(1, func() {
		if err := os.WriteFile("/m", make([]byte, 8), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		f, err := os.OpenFile("/m", os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		defer f.Close()
		leaked, err = syscall.Mmap(int(f.Fd()), 0, 8, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			t.Fatalf("Mmap: %v", err)
		}
	})
	simulation.Run(1, func() {
		if err := os.WriteFile("/m", make([]byte, 8), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		f, err := os.OpenFile("/m", os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		defer f.Close()
		b, err := syscall.Mmap(int(f.Fd()), 0, 8, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			t.Fatalf("fresh-run Mmap: %v", err)
		}
		if err := syscall.Munmap(b); err != nil {
			t.Fatalf("fresh-run Munmap: %v", err)
		}
		if err := syscall.Munmap(leaked); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("Munmap of prior run's leaked mapping = %v, want EINVAL", err)
		}
	})
}

// TestDSTProcessExitReleasesResources: a Process body's return is the process's
// EXIT — its flocks release (a restart re-acquires where it would EWOULDBLOCK),
// its virtual fd numbers die (EBADF for the restart), its writable mappings
// write back (page cache persists) WITHOUT committing the durable image, and
// unregister (the leaked slice is not a mapping; the restart maps the range
// fresh).
func TestDSTProcessExitReleasesResources(t *testing.T) {
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.WriteFile("/db", make([]byte, 8), 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			var oldFD int
			var leakedMap []byte
			simulation.Process("p", func() {
				f, err := os.OpenFile("/db", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("p OpenFile: %v", err)
				}
				oldFD = int(f.Fd())
				if err := syscall.Flock(oldFD, syscall.LOCK_EX); err != nil {
					t.Fatalf("p Flock: %v", err)
				}
				leakedMap, err = syscall.Mmap(oldFD, 0, 8, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
				if err != nil {
					t.Fatalf("p Mmap: %v", err)
				}
				leakedMap[0] = 'Z'
				// Exit with the lock held, the fd open, and the mapping dirty.
			})

			// The dirty mapped byte was written back to the (shared, surviving)
			// file state — page cache belongs to the kernel, not the process...
			cur, synced, _, _, _, _, ok := os.DSTFSNodeState("/db")
			if !ok {
				t.Fatalf("DSTFSNodeState missing /db")
			}
			if cur[0] != 'Z' {
				t.Fatalf("post-exit file byte = %q, want 'Z' (write-back on exit)", cur[0])
			}
			// ...but never committed durably: exit moves no durability boundary.
			if len(synced) != 0 {
				t.Fatalf("exit write-back advanced the durable image: %q, want empty", synced)
			}

			simulation.Process("p", func() {
				// The exited invocation's fd number is dead capital before this new
				// process allocates its own lowest-free virtual descriptor.
				var buf [1]byte
				if _, err := syscall.Pread(oldFD, buf[:], 0); !errors.Is(err, syscall.EBADF) {
					t.Fatalf("Pread on exited invocation's fd = %v, want EBADF", err)
				}
				f, err := os.OpenFile("/db", os.O_RDWR, 0)
				if err != nil {
					t.Fatalf("restart OpenFile: %v", err)
				}
				defer f.Close()
				// The exited invocation's lock is gone (kernel releases on exit).
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
					t.Fatalf("restart Flock = %v, want success (exit released the lock)", err)
				}
				// Its mapping is unregistered; the range maps fresh.
				b, err := syscall.Mmap(int(f.Fd()), 0, 8, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
				if err != nil {
					t.Fatalf("restart Mmap: %v", err)
				}
				if b[0] != 'Z' {
					t.Fatalf("restart mapping byte = %q, want 'Z'", b[0])
				}
				if err := syscall.Munmap(b); err != nil {
					t.Fatalf("restart Munmap: %v", err)
				}
				if err := syscall.Munmap(leakedMap); !errors.Is(err, syscall.EINVAL) {
					t.Fatalf("Munmap of exited invocation's mapping = %v, want EINVAL", err)
				}
			})
		})
	})
}

// TestDSTProcStatEdgeIdentity: procfs edge shapes — a trailing slash on a proc
// leaf is ENOTDIR (the leaf exists, is not a directory), a zero-padded pid is
// not a procfs name (Linux name_to_int rejects leading zeros), and
// /proc/self/stat is the SAME FILE as /proc/<own-pid>/stat.
func TestDSTProcStatEdgeIdentity(t *testing.T) {
	simulation.RunWith(1, simulation.Options{PID: 42}, func() {
		if _, err := os.Open("/proc/self/stat/"); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("Open(/proc/self/stat/) = %v, want ENOTDIR", err)
		}
		if _, err := os.Open("/proc/042/stat"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Open(/proc/042/stat) = %v, want not-exist (leading zero)", err)
		}
		selfInfo, err := os.Stat("/proc/self/stat")
		if err != nil {
			t.Fatalf("Stat self: %v", err)
		}
		pidInfo, err := os.Stat("/proc/42/stat")
		if err != nil {
			t.Fatalf("Stat pid: %v", err)
		}
		if !os.SameFile(selfInfo, pidInfo) {
			t.Fatalf("SameFile(/proc/self/stat, /proc/42/stat) = false, want true")
		}
	})
}

// TestDSTFSOpenRootSubtreeHasNoProc: the procfs overlay exists only at the
// TREE root — a Root of a subdirectory must not serve proc/<pid>/stat from a
// relative path (the guard keys on the captured node being the disk root).
func TestDSTFSOpenRootSubtreeHasNoProc(t *testing.T) {
	simulation.Run(1, func() {
		if err := os.Mkdir("/sub", 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		r, err := os.OpenRoot("/sub")
		if err != nil {
			t.Fatalf("OpenRoot: %v", err)
		}
		defer r.Close()
		if _, err := r.Open("proc/self/stat"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sub-root proc/self/stat = %v, want not-exist (no procfs below the tree root)", err)
		}
		// And the ROOT root does serve it (the guard's positive leg).
		rr, err := os.OpenRoot("/")
		if err != nil {
			t.Fatalf("OpenRoot /: %v", err)
		}
		defer rr.Close()
		f, err := rr.Open("proc/self/stat")
		if err != nil {
			t.Fatalf("root proc/self/stat: %v", err)
		}
		f.Close()
	})
}

// TestDSTFSTruncateRegrowReadsZeros: bytes a truncate dropped must not
// resurrect when the file grows back over them. The page cache makes this a
// real hazard: the memfd holds pages, and a shrink that failed to ftruncate
// would leave the old bytes waiting under the re-grown range.
func TestDSTFSTruncateRegrowReadsZeros(t *testing.T) {
	simulation.Run(1, func() {
		if err := os.WriteFile("/f", []byte("abcd"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Truncate("/f", 0); err != nil {
			t.Fatalf("Truncate down: %v", err)
		}
		if err := os.Truncate("/f", 4); err != nil {
			t.Fatalf("Truncate up: %v", err)
		}
		got, err := os.ReadFile("/f")
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if string(got) != "\x00\x00\x00\x00" {
			t.Fatalf("re-grown file reads %q, want four zero bytes: truncation dropped these", got)
		}
	})
}

// TestDSTFSStaleHandleFromDeadRunRefused: a *File leaked out of one run and
// used in the next answers "file already closed" — its run's nodes were
// released with the run (their page caches are gone), and before the epoch
// gate this dereferenced them. The virtual-fd front door has the same gate
// (EBADF); this pins the File-method door.
func TestDSTFSStaleHandleFromDeadRunRefused(t *testing.T) {
	var leaked *os.File
	simulation.Run(1, func() {
		f, err := os.Create("/f")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if _, err := f.WriteString("live"); err != nil {
			t.Fatalf("Write in owning run: %v", err)
		}
		leaked = f
	})
	simulation.Run(2, func() {
		if _, err := leaked.WriteString("stale"); err == nil {
			t.Fatalf("a dead run's handle accepted a write")
		} else if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("a dead run's handle failed with %v, want ErrClosed", err)
		}
		if _, err := leaked.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("a dead run's handle Stat = %v, want ErrClosed", err)
		}
	})
}

// TestDSTFSWriteAtHugeOffsetIsEFBIG verifies Linux rw_verify_area vs
// generic_write_checks at the int64 boundary: writes whose end stays within
// MaxInt64 hit s_maxbytes EFBIG, while writes whose end overflows int64 return
// EINVAL from rw_verify_area.
func TestDSTFSWriteAtHugeOffsetIsEFBIG(t *testing.T) {
	simulation.Run(1, func() {
		f, err := os.Create("/f")
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		defer f.Close()
		if _, err := f.WriteAt([]byte("xx"), math.MaxInt64-2); !errors.Is(err, syscall.EFBIG) {
			t.Fatalf("WriteAt at MaxInt64-2 (end == MaxInt64) = %v, want EFBIG", err)
		}
		if _, err := f.WriteAt([]byte("xx"), math.MaxInt64-1); !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("WriteAt at MaxInt64-1 (end == MaxInt64+1) = %v, want EINVAL", err)
		}
	})
}

func TestDSTFSInodeCwdRootChdirRenameAndUnlink(t *testing.T) {
	simulation.Run(1, func() {
		// 1. (*os.File).Chdir() on directories opened via relative or uncleaned os.Root paths.
		if err := os.MkdirAll("/a/b/c", 0o755); err != nil {
			t.Fatalf("MkdirAll /a/b/c: %v", err)
		}
		if err := os.Chdir("/a"); err != nil {
			t.Fatalf("Chdir /a: %v", err)
		}
		rb, err := os.OpenRoot("b")
		if err != nil {
			t.Fatalf("OpenRoot(b): %v", err)
		}
		defer rb.Close()
		dfc, err := rb.Open("c")
		if err != nil {
			t.Fatalf("rb.Open(c): %v", err)
		}
		if err := dfc.Chdir(); err != nil {
			t.Fatalf("dfc.Chdir: %v", err)
		}
		_ = dfc.Close()
		if wd, err := os.Getwd(); err != nil || wd != "/a/b/c" {
			t.Fatalf("Getwd after Root-opened File.Chdir = %q, %v; want /a/b/c", wd, err)
		}
		if err := os.WriteFile("here", []byte("ok"), 0o644); err != nil {
			t.Fatalf("WriteFile relative in /a/b/c: %v", err)
		}
		if got, err := os.ReadFile("/a/b/c/here"); err != nil || string(got) != "ok" {
			t.Fatalf("ReadFile /a/b/c/here = %q, %v; want ok", got, err)
		}

		rab, err := os.OpenRoot("/a/b")
		if err != nil {
			t.Fatalf("OpenRoot(/a/b): %v", err)
		}
		defer rab.Close()
		dfDotDot, err := rab.Open("c/..")
		if err != nil {
			t.Fatalf("rab.Open(c/..): %v", err)
		}
		if err := dfDotDot.Chdir(); err != nil {
			t.Fatalf("dfDotDot.Chdir: %v", err)
		}
		_ = dfDotDot.Close()
		if wd, err := os.Getwd(); err != nil || wd != "/a/b" {
			t.Fatalf("Getwd after Root.Open(c/..).Chdir = %q, %v; want /a/b", wd, err)
		}

		// 2. Renaming an ancestor of cwd updates Getwd, relative creates, and relative /proc walks.
		if err := os.Chdir("/a/b/c"); err != nil {
			t.Fatalf("Chdir /a/b/c: %v", err)
		}
		if err := os.Rename("/a/b", "/a/moved"); err != nil {
			t.Fatalf("Rename /a/b -> /a/moved: %v", err)
		}
		if wd, err := os.Getwd(); err != nil || wd != "/a/moved/c" {
			t.Fatalf("Getwd after ancestor Rename = %q, %v; want /a/moved/c", wd, err)
		}
		if err := os.WriteFile("after-move", []byte("tracked"), 0o644); err != nil {
			t.Fatalf("WriteFile after-move: %v", err)
		}
		if got, err := os.ReadFile("/a/moved/c/after-move"); err != nil || string(got) != "tracked" {
			t.Fatalf("ReadFile /a/moved/c/after-move = %q, %v", got, err)
		}
		if bootID, err := os.ReadFile("../../../proc/sys/kernel/random/boot_id"); err != nil || len(bytes.TrimSpace(bootID)) == 0 {
			t.Fatalf("relative /proc read from renamed cwd = %q, %v", bootID, err)
		}

		// 3. Unlinked cwd (and unlinked parent chain): Getwd + creators fail ENOENT with Linux precedence,
		// recreating the old path never teleports the process, and Chdir("..") walks up to live "/".
		if err := os.MkdirAll("/dead/inner", 0o755); err != nil {
			t.Fatalf("MkdirAll /dead/inner: %v", err)
		}
		rDead, err := os.OpenRoot("/dead/inner")
		if err != nil {
			t.Fatalf("OpenRoot /dead/inner: %v", err)
		}
		defer rDead.Close()
		if err := os.Chdir("/dead/inner"); err != nil {
			t.Fatalf("Chdir /dead/inner: %v", err)
		}
		if err := os.RemoveAll("/dead"); err != nil {
			t.Fatalf("RemoveAll /dead: %v", err)
		}

		if _, err := os.Getwd(); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Getwd on unlinked cwd = %v, want ENOENT", err)
		}
		// Recreate /dead/inner/reborn: process still on dead inode must NOT see it.
		if err := os.MkdirAll("/dead/inner", 0o755); err != nil {
			t.Fatalf("recreate /dead/inner: %v", err)
		}
		if err := os.WriteFile("/dead/inner/reborn", []byte("new"), 0o644); err != nil {
			t.Fatalf("WriteFile reborn: %v", err)
		}
		if _, err := os.Stat("reborn"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Stat(reborn) from unlinked cwd = %v, want ENOENT (teleported into recreated path)", err)
		}

		// Creator error-precedence checks on dead directory (host-probed on Linux).
		if _, err := os.OpenFile("created", os.O_CREATE|os.O_RDWR, 0o644); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("OpenFile(O_CREATE) in dead cwd = %v, want ENOENT", err)
		}
		if _, err := os.OpenFile("created/", os.O_CREATE|os.O_RDWR, 0o644); !errors.Is(err, syscall.EISDIR) {
			t.Fatalf("OpenFile(created/, O_CREATE) in dead cwd = %v, want EISDIR", err)
		}
		if err := os.Mkdir("sub", 0o755); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Mkdir in dead cwd = %v, want ENOENT", err)
		}
		if err := os.Link("/a/moved/c/here", "lnk"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Link into dead cwd = %v, want ENOENT", err)
		}
		if err := os.Rename("/a/moved/c/here", "moved-into-dead"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Rename into dead cwd = %v, want ENOENT", err)
		}
		if err := os.Rename("/a/moved/c/here", "moved-into-dead/"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Rename(file, dst/) into dead cwd = %v, want ENOENT", err)
		}
		if err := os.WriteFile("/a/moved/c/rsrc", []byte("r"), 0o644); err != nil {
			t.Fatalf("WriteFile rsrc: %v", err)
		}
		rRoot, err := os.OpenRoot("/")
		if err != nil {
			t.Fatalf("OpenRoot /: %v", err)
		}
		defer rRoot.Close()
		// Root.Link into an unlinked target directory must also fail ENOENT.
		if err := rDead.Link("missing", "dst"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("rDead.Link = %v, want ENOENT", err)
		}
		if err := os.Mkdir("/rlink", 0o755); err != nil {
			t.Fatalf("Mkdir /rlink: %v", err)
		}
		if err := os.WriteFile("/rlink/src", []byte("s"), 0o644); err != nil {
			t.Fatalf("WriteFile /rlink/src: %v", err)
		}
		if err := os.Mkdir("/rlink/sub", 0o755); err != nil {
			t.Fatalf("Mkdir /rlink/sub: %v", err)
		}
		rLinkRoot, err := os.OpenRoot("/rlink")
		if err != nil {
			t.Fatalf("OpenRoot /rlink: %v", err)
		}
		defer rLinkRoot.Close()
		if fi, err := os.Stat("."); err != nil || !fi.IsDir() {
			t.Fatalf("Stat(.) in dead cwd = %v", err)
		}
		if err := os.Chmod(".", 0o700); err != nil {
			t.Fatalf("Chmod(.) in dead cwd = %v", err)
		}
		// Walk up retained d_parent chain: dead inner -> dead /dead -> live /.
		if err := os.Chdir(".."); err != nil {
			t.Fatalf("first Chdir(..) from dead inner: %v", err)
		}
		if _, err := os.Getwd(); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Getwd on dead parent /dead = %v, want ENOENT", err)
		}
		if err := os.Chdir(".."); err != nil {
			t.Fatalf("second Chdir(..) to /: %v", err)
		}
		if wd, err := os.Getwd(); err != nil || wd != "/" {
			t.Fatalf("Getwd after escaping dead chain = %q, %v; want /", wd, err)
		}
	})
}

func TestDSTFSFlockBlockingCloseWithLiveSharedMmap(t *testing.T) {
	simulation.Run(1, func() {
		if err := os.WriteFile("/lock", make([]byte, 4096), 0o644); err != nil {
			t.Fatalf("WriteFile /lock: %v", err)
		}

		fA, err := os.OpenFile("/lock", os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("Open fA: %v", err)
		}
		defer fA.Close()
		if err := syscall.Flock(int(fA.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatalf("fA LOCK_EX: %v", err)
		}

		fB, err := os.OpenFile("/lock", os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("Open fB: %v", err)
		}
		fdB := int(fB.Fd())
		mB, err := syscall.Mmap(fdB, 0, 4096, syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			t.Fatalf("Mmap fB: %v", err)
		}

		bLocked := make(chan error, 1)
		started := make(chan struct{})
		go func() {
			close(started)
			bLocked <- syscall.Flock(fdB, syscall.LOCK_EX)
		}()
		<-started
		// Advance virtual time so the goroutine is durably parked inside dstFDFlock's wait loop.
		time.Sleep(time.Millisecond)

		// Close fB while Flock is blocked; mB still holds a live MAP_SHARED reference to fB's description.
		if err := fB.Close(); err != nil {
			t.Fatalf("fB.Close: %v", err)
		}
		// Release fA's lock so fB's blocked Flock wakes and receives the grant.
		if err := syscall.Flock(int(fA.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatalf("fA LOCK_UN: %v", err)
		}
		if err := <-bLocked; err != nil {
			t.Fatalf("blocked Flock after concurrent Close + live MAP_SHARED = %v, want nil", err)
		}

		// A third open description must observe the lock still held until mB is unmapped.
		fC, err := os.OpenFile("/lock", os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("Open fC: %v", err)
		}
		defer fC.Close()
		if err := syscall.Flock(int(fC.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("contender LOCK_EX|LOCK_NB while mB live = %v, want EWOULDBLOCK", err)
		}

		if err := syscall.Munmap(mB); err != nil {
			t.Fatalf("Munmap mB: %v", err)
		}
		if err := syscall.Flock(int(fC.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatalf("contender LOCK_EX|LOCK_NB after Munmap(mB) = %v, want nil", err)
		}
	})
}

func TestDSTFSLeakedProcAndTreeHandlesAcrossRuns(t *testing.T) {
	var (
		leakedTree     *os.File
		leakedProc     *os.File
		leakedRootProc *os.File
		leakedRoot     *os.Root
	)
	simulation.Run(1, func() {
		tf, err := os.Create("/tree")
		if err != nil {
			t.Fatalf("Create /tree: %v", err)
		}
		if _, err := tf.WriteString("run1"); err != nil {
			t.Fatalf("Write /tree: %v", err)
		}
		leakedTree = tf

		pf, err := os.Open("/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatalf("Open boot_id: %v", err)
		}
		leakedProc = pf

		r, err := os.OpenRoot("/")
		if err != nil {
			t.Fatalf("OpenRoot /: %v", err)
		}
		rpf, err := r.Open("proc/self/stat")
		if err != nil {
			t.Fatalf("Root.Open proc/self/stat: %v", err)
		}
		leakedRootProc = rpf
		leakedRoot = r
	})

	// Post-run: Fd() returns ^uintptr(0) (never panics, never mints) and I/O fails with ErrClosed.
	for name, f := range map[string]*os.File{
		"tree":      leakedTree,
		"proc":      leakedProc,
		"root-proc": leakedRootProc,
	} {
		if got := f.Fd(); got != ^uintptr(0) {
			t.Fatalf("post-run %s.Fd() = %d, want ^uintptr(0)", name, got)
		}
		var buf [8]byte
		if _, err := f.Read(buf[:]); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("post-run %s.Read = %v, want ErrClosed", name, err)
		}
		if _, err := f.ReadAt(buf[:], 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("post-run %s.ReadAt = %v, want ErrClosed", name, err)
		}
		if _, err := f.Seek(0, 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("post-run %s.Seek = %v, want ErrClosed", name, err)
		}
		if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("post-run %s.Stat = %v, want ErrClosed", name, err)
		}
		if err := f.SetDeadline(time.Now()); !errors.Is(err, poll.ErrFileClosing) {
			t.Fatalf("post-run %s.SetDeadline = %v, want poll.ErrFileClosing", name, err)
		}
	}
	if _, err := leakedRoot.Stat("tree"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("post-run leakedRoot.Stat = %v, want ErrClosed", err)
	}
	if err := leakedRoot.Chown("tree", 0, 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("post-run leakedRoot.Chown = %v, want ErrClosed", err)
	}
	if err := leakedRoot.Lchown("tree", 0, 0); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("post-run leakedRoot.Lchown = %v, want ErrClosed", err)
	}

	// Run 2: leaked handles still return ^uintptr(0) on Fd() without consuming Run 2's virtual FD sequence,
	// fail all I/O with ErrClosed (and SetDeadline with unwrapped poll.ErrFileClosing), and return nil on their first Close().
	simulation.Run(2, func() {
		for name, f := range map[string]*os.File{
			"tree":      leakedTree,
			"proc":      leakedProc,
			"root-proc": leakedRootProc,
		} {
			if got := f.Fd(); got != ^uintptr(0) {
				t.Fatalf("run2 %s.Fd() = %d, want ^uintptr(0)", name, got)
			}
			var buf [8]byte
			if _, err := f.Read(buf[:]); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("run2 %s.Read = %v, want ErrClosed", name, err)
			}
			if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("run2 %s.Stat = %v, want ErrClosed", name, err)
			}
			if err := f.SetDeadline(time.Now()); !errors.Is(err, poll.ErrFileClosing) {
				t.Fatalf("run2 %s.SetDeadline = %v, want poll.ErrFileClosing", name, err)
			}
		}
		if _, err := leakedRoot.Stat("tree"); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("run2 leakedRoot.Stat = %v, want ErrClosed", err)
		}
		if err := leakedRoot.Chown("tree", 0, 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("run2 leakedRoot.Chown = %v, want ErrClosed", err)
		}
		if err := leakedRoot.Lchown("tree", 0, 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("run2 leakedRoot.Lchown = %v, want ErrClosed", err)
		}

		fresh, err := os.Create("/fresh")
		if err != nil {
			t.Fatalf("Create /fresh: %v", err)
		}
		defer fresh.Close()
		if got := fresh.Fd(); got != 1<<30 {
			t.Fatalf("fresh Run 2 file Fd() = %d, want %d (leaked Fd() minted in Run 2)", got, 1<<30)
		}

		for name, f := range map[string]*os.File{
			"tree":      leakedTree,
			"proc":      leakedProc,
			"root-proc": leakedRootProc,
		} {
			if err := f.Close(); err != nil {
				t.Fatalf("first Close() on leaked %s = %v, want nil", name, err)
			}
			if err := f.Close(); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("second Close() on leaked %s = %v, want ErrClosed", name, err)
			}
		}
		if err := leakedRoot.Close(); err != nil {
			t.Fatalf("first Close() on leakedRoot = %v, want nil", err)
		}
	})
}

func TestDSTFSStatfsMadviseAndPreRunHostRootFence(t *testing.T) {
	hostDir := t.TempDir()
	if err := os.WriteFile(hostDir+"/host.txt", []byte("host-bytes"), 0o644); err != nil {
		t.Fatalf("host WriteFile: %v", err)
	}
	hostRoot, err := os.OpenRoot(hostDir)
	if err != nil {
		t.Fatalf("host OpenRoot: %v", err)
	}
	defer hostRoot.Close()

	const (
		ext4Magic        = 0xef53
		procMagic        = 0x9fa0
		madvCold         = 20
		madvPopulateRead = 22
	)

	var fsH1, fsH2 syscall.Statfs_t
	simulation.Run(1, func() {
		// 1. Pre-run host *os.Root is fenced across Close, Stat, Open, and RemoveAll without mutating host state.
		for name, err := range map[string]error{
			"Close":          hostRoot.Close(),
			"RemoveAll(.)":   hostRoot.RemoveAll("."),
			"RemoveAll(txt)": hostRoot.RemoveAll("host.txt"),
		} {
			if err == nil || !strings.Contains(err.Error(), "unsupported under deterministic simulation") {
				t.Fatalf("in-bubble hostRoot.%s = %v, want unsupported-under-simulation error", name, err)
			}
		}
		if _, err := hostRoot.Stat("host.txt"); err == nil || !strings.Contains(err.Error(), "unsupported under deterministic simulation") {
			t.Fatalf("in-bubble hostRoot.Stat = %v, want unsupported-under-simulation error", err)
		}
		if _, err := hostRoot.Open("host.txt"); err == nil || !strings.Contains(err.Error(), "unsupported under deterministic simulation") {
			t.Fatalf("in-bubble hostRoot.Open = %v, want unsupported-under-simulation error", err)
		}

		// 2. Statfs / Fstatfs (named and raw Syscall) across hosts, LimitDisk, and /proc.
		simulation.Host("h1", func() {
			simulation.LimitDisk("h1", 64<<10) // 16 * 4096 B blocks
			f, err := os.OpenFile("/data", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
			if err != nil {
				t.Fatalf("Create /data: %v", err)
			}
			if _, err := f.Write(make([]byte, 12<<10)); err != nil { // 3 blocks
				t.Fatalf("Write /data: %v", err)
			}
			if err := syscall.Fstatfs(int(f.Fd()), &fsH1); err != nil {
				t.Fatalf("Fstatfs(/data): %v", err)
			}
			if fsH1.Type != ext4Magic || fsH1.Bsize != 4096 || fsH1.Frsize != 4096 || fsH1.Namelen != 255 {
				t.Fatalf("Fstatfs metadata = %+v", fsH1)
			}
			if fsH1.Blocks != 16 || fsH1.Bfree != 13 || fsH1.Bavail != 13 {
				t.Fatalf("capped Fstatfs blocks = (%d, %d, %d), want (16, 13, 13)", fsH1.Blocks, fsH1.Bfree, fsH1.Bavail)
			}

			var byPath syscall.Statfs_t
			if err := syscall.Statfs("/data", &byPath); err != nil || byPath != fsH1 {
				t.Fatalf("Statfs(/data) = %+v, %v; want %+v", byPath, err, fsH1)
			}
			// Raw Syscall(SYS_FSTATFS, fd, &buf, 0) path (used by golang.org/x/sys/unix.Fstatfs on 64-bit Linux).
			var byRaw syscall.Statfs_t
			if _, _, errno := syscall.Syscall(syscall.SYS_FSTATFS, f.Fd(), uintptr(unsafe.Pointer(&byRaw)), 0); errno != 0 || byRaw != fsH1 {
				t.Fatalf("raw SYS_FSTATFS = %+v, errno=%v", byRaw, errno)
			}
			if err := syscall.Fstatfs(int(f.Fd()), nil); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("Fstatfs(nil) = %v, want EFAULT", err)
			}
			if err := syscall.Statfs("/no-such-file", &byPath); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Statfs(missing) = %v, want ENOENT", err)
			}

			simulation.LimitDisk("h1", 0)
			var zeroCap syscall.Statfs_t
			if err := syscall.Fstatfs(int(f.Fd()), &zeroCap); err != nil || zeroCap.Blocks != 0 || zeroCap.Bfree != 0 {
				t.Fatalf("LimitDisk(0) Fstatfs = %+v, %v; want Blocks=0 Bfree=0", zeroCap, err)
			}
			simulation.UnlimitDisk("h1")
			var uncapped syscall.Statfs_t
			if err := syscall.Fstatfs(int(f.Fd()), &uncapped); err != nil || uncapped.Blocks <= 16 || uncapped.Bfree == 0 {
				t.Fatalf("UnlimitDisk Fstatfs = %+v, %v; want uncapped blocks", uncapped, err)
			}

			// 3. Madvise accepts MADV_NORMAL, MADV_RANDOM, MADV_SEQUENTIAL, MADV_WILLNEED alongside existing hints.
			m, err := syscall.Mmap(int(f.Fd()), 0, 8192, syscall.PROT_READ, syscall.MAP_SHARED)
			if err != nil {
				t.Fatalf("Mmap: %v", err)
			}
			for _, adv := range []int{
				syscall.MADV_NORMAL,
				syscall.MADV_RANDOM,
				syscall.MADV_SEQUENTIAL,
				syscall.MADV_WILLNEED,
				syscall.MADV_HUGEPAGE,
				madvPopulateRead,
				madvCold,
			} {
				if err := syscall.Madvise(m, adv); err != nil {
					t.Fatalf("Madvise(%d) = %v, want nil", adv, err)
				}
			}
			if err := syscall.Madvise(m[1:], syscall.MADV_WILLNEED); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("unaligned Madvise = %v, want EINVAL", err)
			}
			if err := syscall.Madvise(m, 9999); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("unsupported Madvise = %v, want EINVAL", err)
			}
			_ = syscall.Munmap(m)

			deadFD := int(f.Fd())
			_ = f.Close()
			if err := syscall.Fstatfs(deadFD, &byPath); !errors.Is(err, syscall.EBADF) {
				t.Fatalf("closed Fstatfs = %v, want EBADF", err)
			}

			// /proc Statfs and Fstatfs report PROC_SUPER_MAGIC and zero f_fsid.
			var procSt, procFst syscall.Statfs_t
			if err := syscall.Statfs("/proc/sys/kernel/random/boot_id", &procSt); err != nil {
				t.Fatalf("Statfs(/proc/boot_id): %v", err)
			}
			pf, err := os.Open("/proc/sys/kernel/random/boot_id")
			if err != nil {
				t.Fatalf("Open(/proc/boot_id): %v", err)
			}
			if err := syscall.Fstatfs(int(pf.Fd()), &procFst); err != nil {
				t.Fatalf("Fstatfs(/proc/boot_id): %v", err)
			}
			_ = pf.Close()
			if procSt.Type != procMagic || procFst != procSt || procSt.Fsid != (syscall.Fsid{}) {
				t.Fatalf("proc Statfs/Fstatfs = %+v / %+v", procSt, procFst)
			}
		})

		simulation.Host("h2", func() {
			if err := syscall.Statfs("/tmp", &fsH2); err != nil {
				t.Fatalf("h2 Statfs(/tmp): %v", err)
			}
		})
		if fsH1.Fsid == fsH2.Fsid {
			t.Fatalf("distinct hosts reported identical f_fsid %+v", fsH1.Fsid)
		}
	})

	// Post-run: hostRoot was never closed or mutated by the fenced in-bubble calls.
	gotHost, err := hostRoot.ReadFile("host.txt")
	if err != nil || string(gotHost) != "host-bytes" {
		t.Fatalf("post-run hostRoot.ReadFile(host.txt) = %q, %v; want host-bytes", gotHost, err)
	}
}

func TestDSTFSDualAliasDirCrashRecoveryCwdAndRemove(t *testing.T) {
	syncDirPath := func(t *testing.T, p string) {
		t.Helper()
		d, err := os.Open(p)
		if err != nil {
			t.Fatalf("Open(%s): %v", p, err)
		}
		if err := d.Sync(); err != nil {
			_ = d.Close()
			t.Fatalf("Sync(%s): %v", p, err)
		}
		_ = d.Close()
	}

	t.Run("RemoveAllPreservesSurvivingAliasAndDentryCwd", func(t *testing.T) {
		simulation.Run(1, func() {
			simulation.Host("h", func() {
				if err := os.MkdirAll("/a/dir/sub", 0o755); err != nil {
					t.Fatalf("MkdirAll /a/dir/sub: %v", err)
				}
				if err := os.MkdirAll("/b", 0o755); err != nil {
					t.Fatalf("MkdirAll /b: %v", err)
				}
				f, err := os.Create("/a/dir/sub/f")
				if err != nil {
					t.Fatalf("Create f: %v", err)
				}
				_, _ = f.WriteString("payload")
				_ = f.Sync()
				_ = f.Close()
				for _, d := range []string{"/a/dir/sub", "/a/dir", "/a", "/b", "/"} {
					syncDirPath(t, d)
				}

				// Rename /a/dir -> /b/dir and sync /b ONLY so crash recovery restores both /a/dir and /b/dir aliases.
				if err := os.Rename("/a/dir", "/b/dir"); err != nil {
					t.Fatalf("Rename /a/dir -> /b/dir: %v", err)
				}
				syncDirPath(t, "/b")
			})

			simulation.CrashHost("h")
			simulation.Host("h", func() {
				fiA, err := os.Stat("/a/dir")
				if err != nil {
					t.Fatalf("Stat /a/dir: %v", err)
				}
				fiB, err := os.Stat("/b/dir")
				if err != nil {
					t.Fatalf("Stat /b/dir: %v", err)
				}
				if !os.SameFile(fiA, fiB) {
					t.Fatalf("/a/dir and /b/dir did not recover to the same directory inode")
				}

				// Path-based Chdir, File.Chdir, Root.Open(".").Chdir, "..", and relative /proc walk distinguish /b/dir from /a/dir.
				if err := os.Chdir("/b/dir"); err != nil {
					t.Fatalf("Chdir /b/dir: %v", err)
				}
				if wd, err := os.Getwd(); err != nil || wd != "/b/dir" {
					t.Fatalf("Getwd() at /b/dir = %q, %v; want /b/dir", wd, err)
				}
				pf, err := os.Open("../../proc/self/stat")
				if err != nil {
					t.Fatalf("Open ../../proc/self/stat from /b/dir: %v", err)
				}
				_ = pf.Close()
				if err := os.Chdir(".."); err != nil {
					t.Fatalf("Chdir .. from /b/dir: %v", err)
				}
				if wd, err := os.Getwd(); err != nil || wd != "/b" {
					t.Fatalf("Getwd() after .. from /b/dir = %q, %v; want /b", wd, err)
				}

				df, err := os.Open("/b/dir")
				if err != nil {
					t.Fatalf("Open /b/dir: %v", err)
				}
				if err := df.Chdir(); err != nil {
					t.Fatalf("df.Chdir(): %v", err)
				}
				_ = df.Close()
				if wd, err := os.Getwd(); err != nil || wd != "/b/dir" {
					t.Fatalf("Getwd() after df.Chdir() = %q, %v; want /b/dir", wd, err)
				}

				if err := os.Chdir("/"); err != nil {
					t.Fatalf("Chdir /: %v", err)
				}
				r, err := os.OpenRoot("/b/dir")
				if err != nil {
					t.Fatalf("OpenRoot /b/dir: %v", err)
				}
				rf, err := r.Open(".")
				if err != nil {
					t.Fatalf("Root.Open(.): %v", err)
				}
				if err := rf.Chdir(); err != nil {
					t.Fatalf("rf.Chdir(): %v", err)
				}
				_ = rf.Close()
				_ = r.Close()
				if wd, err := os.Getwd(); err != nil || wd != "/b/dir" {
					t.Fatalf("Getwd() after Root.Open(.).Chdir() = %q, %v; want /b/dir", wd, err)
				}

				// RemoveAll("/a/dir") empties shared children and unlinks /a/dir while /b/dir stays live!
				if err := os.RemoveAll("/a/dir"); err != nil {
					t.Fatalf("RemoveAll /a/dir: %v", err)
				}
				if _, err := os.Stat("/a/dir"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("Stat /a/dir after RemoveAll = %v, want ErrNotExist", err)
				}
				if wd, err := os.Getwd(); err != nil || wd != "/b/dir" {
					t.Fatalf("Getwd() at surviving /b/dir after RemoveAll(/a/dir) = %q, %v; want /b/dir", wd, err)
				}
				ents, err := os.ReadDir("/b/dir")
				if err != nil || len(ents) != 0 {
					t.Fatalf("ReadDir /b/dir = %v, %v; want empty live dir", ents, err)
				}
				nf, err := os.Create("/b/dir/after")
				if err != nil {
					t.Fatalf("Create /b/dir/after on surviving alias: %v", err)
				}
				_ = nf.Close()
			})
		})
	})

	t.Run("SingleRemoveAndCrossRenameCycleGuard", func(t *testing.T) {
		simulation.Run(2, func() {
			simulation.Host("h", func() {
				if err := os.MkdirAll("/a/empty", 0o755); err != nil {
					t.Fatalf("MkdirAll /a/empty: %v", err)
				}
				if err := os.MkdirAll("/b", 0o755); err != nil {
					t.Fatalf("MkdirAll /b: %v", err)
				}
				if err := os.MkdirAll("/x/p/c", 0o755); err != nil {
					t.Fatalf("MkdirAll /x/p/c: %v", err)
				}
				if err := os.MkdirAll("/y", 0o755); err != nil {
					t.Fatalf("MkdirAll /y: %v", err)
				}
				for _, d := range []string{"/a/empty", "/a", "/b", "/x/p/c", "/x/p", "/x", "/y", "/"} {
					syncDirPath(t, d)
				}

				if err := os.Rename("/a/empty", "/b/empty"); err != nil {
					t.Fatalf("Rename /a/empty -> /b/empty: %v", err)
				}
				syncDirPath(t, "/b")

				// Unsynced cross-rename sequence that would form a p <-> c cycle if both edges restored blindly.
				if err := os.Rename("/x/p/c", "/y/c"); err != nil {
					t.Fatalf("Rename /x/p/c -> /y/c: %v", err)
				}
				if err := os.Rename("/x/p", "/y/c/p"); err != nil {
					t.Fatalf("Rename /x/p -> /y/c/p: %v", err)
				}
				syncDirPath(t, "/y/c")
				syncDirPath(t, "/y")
			})

			simulation.CrashHost("h")
			simulation.Host("h", func() {
				if err := os.Chdir("/a/empty"); err != nil {
					t.Fatalf("Chdir /a/empty: %v", err)
				}
				if err := os.Remove("/a/empty"); err != nil {
					t.Fatalf("Remove /a/empty: %v", err)
				}
				// Cwd at unlinked /a/empty is dead (ENOENT on Getwd/Create), while .. walks to /a and /b/empty stays live.
				if _, err := os.Getwd(); !errors.Is(err, syscall.ENOENT) {
					t.Fatalf("Getwd() on unlinked /a/empty dentry = %v, want ENOENT", err)
				}
				if _, err := os.Create("dead"); !errors.Is(err, syscall.ENOENT) {
					t.Fatalf("Create in unlinked /a/empty dentry = %v, want ENOENT", err)
				}
				if err := os.Chdir(".."); err != nil {
					t.Fatalf("Chdir .. from unlinked /a/empty: %v", err)
				}
				if wd, err := os.Getwd(); err != nil || wd != "/a" {
					t.Fatalf("Getwd() after .. from unlinked /a/empty = %q, %v; want /a", wd, err)
				}
				nf, err := os.Create("/b/empty/still-live")
				if err != nil {
					t.Fatalf("Create in surviving /b/empty: %v", err)
				}
				_ = nf.Close()

				// Verify cross-rename recovery remained acyclic and RemoveAll terminates cleanly.
				if err := os.Chdir("/"); err != nil {
					t.Fatalf("Chdir /: %v", err)
				}
				if err := os.RemoveAll("/x"); err != nil {
					t.Fatalf("RemoveAll /x: %v", err)
				}
				if err := os.RemoveAll("/y"); err != nil {
					t.Fatalf("RemoveAll /y: %v", err)
				}
			})
		})
	})
}
