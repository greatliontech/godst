// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux && (386 || arm)

package os

import "syscall"

func dstSetStatIno32(stat *syscall.Stat_t, ino uint64) {
	stat.X__st_ino = uint32(ino)
}
