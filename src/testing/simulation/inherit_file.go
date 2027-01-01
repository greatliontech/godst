// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

import (
	"os"
	_ "unsafe" // for go:linkname
)

//go:linkname dstInheritFile os.dstInheritFile
func dstInheritFile(*os.File) (*os.File, error)

// dstFSRunTeardown eagerly releases a completed run's filesystem host residue,
// including page-cache memfds and the mapping region. Called from runLocked's
// teardown so a run leaves the host descriptor table as it found it.
//
//go:linkname dstFSRunTeardown os.dstFSRunTeardown
func dstFSRunTeardown()

// InheritFile grants a Linux simulation explicit access to a host file. It
// must be called from the root simulation body with a host-backed file. Host
// and Process bodies cannot grant host files because that would bypass node
// isolation.
//
// The returned file owns a hidden duplicate and must be closed, while closing
// it does not close file. Inside a simulation, its Fd method panics and its
// SyscallConn method returns an unsupported-operation error because authority
// is carried by the returned File capability rather than by a numeric
// descriptor, unlike simulated VFS, /proc, pipe, and FIFO handles which expose
// per-process virtual FDs. The capability supports Read, ReadAt, Write, WriteAt,
// Seek, Stat, Sync, Truncate, Chmod, Readdir, deadlines, and Close, while other
// methods retain simulated-file unsupported behavior. Other operating systems
// return an error until they provide the same numeric-fd fence.
func InheritFile(file *os.File) (*os.File, error) {
	return dstInheritFile(file)
}
