// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux && (386 || arm)

package syscall_test

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	_ "unsafe" // for go:linkname
)

//go:linkname dstSeekEntry syscall.seek
func dstSeekEntry(fd int, offset int64, whence int) (int64, syscall.Errno)

//go:linkname dstLlseekErrOffset syscall.dstLlseekErrOffset
func dstLlseekErrOffset(arch string) int64

func TestDSTSeekEntryRequiresCapability(t *testing.T) {
	if got := dstLlseekErrOffset("arm"); got != 0 {
		t.Fatalf("dstLlseekErrOffset(arm) = %d, want 0", got)
	}
	if got := dstLlseekErrOffset("386"); got != -1 {
		t.Fatalf("dstLlseekErrOffset(386) = %d, want -1", got)
	}

	host, err := os.CreateTemp("", "dst-seek-entry")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(host.Name())
	defer host.Close()

	if off, err := syscall.Seek(int(host.Fd()), 0, 0); err != nil || off != 0 {
		t.Fatalf("outside-bubble syscall.Seek(host) = (%d, %v), want (0, nil)", off, err)
	}
	if off, err := syscall.Seek(-1, 0, 0); err != syscall.EBADF || off != 0 {
		t.Fatalf("outside-bubble syscall.Seek(-1) = (%d, %v), want (0, EBADF)", off, err)
	}

	var panicValue, seekPanicValue any
	simulation.Run(1, func() {
		if off, err := syscall.Seek(-1, 0, 0); err != syscall.EBADF || off != 0 {
			t.Fatalf("in-bubble syscall.Seek(-1) = (%d, %v), want (0, EBADF)", off, err)
		}
		inh, ierr := simulation.InheritFile(host)
		if ierr != nil {
			t.Fatalf("InheritFile: %v", ierr)
		}
		defer inh.Close()
		if off, err := inh.Seek(4, 0); err != nil || off != 4 {
			t.Fatalf("InheritFile.Seek(4, 0) = (%d, %v), want (4, nil)", off, err)
		}
		if _, err := inh.Seek(-1, 0); err == nil {
			t.Fatal("InheritFile.Seek(-1, 0) succeeded, want EINVAL")
		}
		func() {
			defer func() { seekPanicValue = recover() }()
			_, _ = syscall.Seek(int(host.Fd()), 0, 0)
		}()
		defer func() { panicValue = recover() }()
		dstSeekEntry(int(host.Fd()), 0, 0)
	})
	if seekPanicValue == nil || !strings.Contains(seekPanicValue.(string), "unsupported under deterministic simulation") {
		t.Fatalf("syscall.Seek(host) panic = %v, want the fence shape", seekPanicValue)
	}
	if panicValue == nil || !strings.Contains(panicValue.(string), "unsupported under deterministic simulation") {
		t.Fatalf("syscall.seek panic = %v, want the fence shape", panicValue)
	}
}

func TestDSTSeekEntryDispatchesVirtualFD(t *testing.T) {
	simulation.Run(2, func() {
		f, err := os.Open("/tmp")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fd := int(f.Fd())
		const far int64 = 0x1_8000_0123
		got, errno := dstSeekEntry(fd, far, 0)
		if errno != 0 || got != far {
			t.Fatalf("dstSeekEntry(SEEK_SET) = (%#x, %v), want (%#x, 0)", got, errno, far)
		}
		cur, errno := dstSeekEntry(fd, 0, 1)
		if errno != 0 || cur != far {
			t.Fatalf("dstSeekEntry(SEEK_CUR) = (%#x, %v), want (%#x, 0)", cur, errno, far)
		}
		if gotSeek, err := syscall.Seek(fd, far+5, 0); err != nil || gotSeek != far+5 {
			t.Fatalf("syscall.Seek(SEEK_SET) = (%#x, %v), want (%#x, nil)", gotSeek, err, far+5)
		}
		if badOff, err := syscall.Seek(fd, -1, 0); err != syscall.EINVAL || badOff != 0 {
			t.Fatalf("syscall.Seek(-1, SEEK_SET) = (%d, %v), want (0, EINVAL)", badOff, err)
		}
		if badEntryOff, badEntryErrno := dstSeekEntry(fd, -1, 0); badEntryErrno != syscall.EINVAL || badEntryOff != dstLlseekErrOffset("386") && badEntryOff != 0 {
			t.Fatalf("dstSeekEntry(-1, SEEK_SET) = (%d, %v)", badEntryOff, badEntryErrno)
		}
	})
}
