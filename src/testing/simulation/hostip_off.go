// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !dst

package simulation

// HostIP requires building with -tags dst and is only meaningful inside a
// simulation. This stub keeps HostIP referenceable from test files that compile
// untagged and skip at runtime, mirroring Host and Process no-ops when Run is
// not active.
func HostIP(name string) string { return "" }
