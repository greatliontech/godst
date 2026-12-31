// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package simulation

import (
	"io/fs"
	_ "unsafe" // for go:linkname
)

//go:linkname dstHostFSFor os.dstHostFSFor
func dstHostFSFor(host uint32) fs.FS

// HostFS returns a read-only fs.FS view of host name's simulated root disk,
// also implementing fs.StatFS, fs.ReadDirFS, and fs.ReadLinkFS, so test
// harnesses can assert on a node's persisted state from outside that node
// without running code inside it. A process reading its OWN disk uses ordinary
// os calls inside its Host or Process body just as real recovery code does.
// Because the returned handle is a read-only fs.FS, it can never act as a
// cross-host write channel. It reflects host name's live physical root-disk
// tree during the active simulation run (bypassing /proc and dynamic
// sub-mounts), starting from the empty baseline with /dev and /tmp when no
// files have been written. Post-run or cross-run operations on a returned fs.FS
// fail with fs.ErrClosed, and calling HostFS during an active run from outside
// the run's bubble panics.
func HostFS(name string) fs.FS {
	var out fs.FS
	withBubbleInspectCaller("HostFS", func() {
		out = dstHostFSFor(lookupHost(name))
	})
	return out
}
