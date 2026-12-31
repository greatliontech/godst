// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build race

package simulation

import "runtime"

// dstRaceErrors returns the process-global count of data races reported by the
// race detector so far via runtime.RaceErrors. The Explore loop reads it before
// and after each scheduled run and attributes any new race report to that run's
// schedule. Because TSan deduplicates reports by signature, the delta is
// nonzero only on the FIRST schedule exhibiting each distinct race, yielding
// one reproducing schedule per race.
func dstRaceErrors() int { return runtime.RaceErrors() }
