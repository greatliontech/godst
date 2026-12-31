// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !race

package simulation

// dstRaceErrors returns 0 in a non-race build because the happens-before
// data-race oracle is only available under -race, where runtime.RaceErrors
// exists. Explore still enumerates interleavings and reports SUT assertion,
// panic, and deadlock failures, recording no data-race failures.
func dstRaceErrors() int { return 0 }
