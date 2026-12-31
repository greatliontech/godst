// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import _ "unsafe" // for go:linkname

//go:linkname dstSetProcessTeardownHook runtime.dstSetProcessTeardownHook
func dstSetProcessTeardownHook(fn func(proc uint32))

//go:linkname dstSetProcessStateTeardownHook runtime.dstSetProcessStateTeardownHook
func dstSetProcessStateTeardownHook(fn func(proc uint32))

//go:linkname dstSetProcessHasResourcesHook runtime.dstSetProcessHasResourcesHook
func dstSetProcessHasResourcesHook(fn func(proc uint32) bool)

//go:linkname dstEnvSlotTeardown syscall.dstEnvSlotTeardown
func dstEnvSlotTeardown(slot uint32)

//go:linkname dstEnvHostTeardown syscall.dstEnvHostTeardown
func dstEnvHostTeardown(host uint32)

func init() {
	dstSetProcessTeardownHook(dstApplyProcessTeardown)
	dstSetProcessStateTeardownHook(dstApplyProcessStateTeardown)
	dstSetProcessHasResourcesHook(dstHasProcResources)
}

func dstHasProcResources(proc uint32) bool {
	if !dstFSActive() {
		return false
	}
	return dstHasProcFDs(proc) ||
		dstHasOpenProcFiles(proc) ||
		dstHasProcOpenPins(proc) ||
		dstHasOpenProcRoots(proc) ||
		dstMMapHasMountOrFlockForProc(proc) ||
		dstFSCwdHasMountRefForProc(proc) ||
		dstFutexHasWaitersForProc(proc)
}

func dstApplyProcessTeardown(proc uint32) {
	if !dstFSActive() {
		return
	}
	dstKernelSectionEnter()
	defer dstKernelSectionExit()
	dstCloseProcFiles(proc)
	dstReleaseProcFDs(proc)
	dstReleaseProcOpenPins(proc)
	dstMMapReleaseProc(proc)
	dstFutexTeardownProc(proc)
	dstApplyProcessStateTeardown(proc)
}

func dstApplyProcessStateTeardown(proc uint32) {
	dstFS.mu.Lock()
	dstFSRoll()
	for key, cwd := range dstFS.cwds {
		if key[1] == proc {
			cwd.mnt.dropCwdRefLocked()
			if cwd.dentry != nil && cwd.dentry.node != nil && cwd.dentry.node.openFiles > 0 {
				cwd.dentry.node.openFiles--
				dstNodeNotifyPinDropLocked(cwd.dentry.node)
			}
			delete(dstFS.cwds, key)
		}
	}
	dstFS.mu.Unlock()
	dstEnvSlotTeardown(proc)
}
