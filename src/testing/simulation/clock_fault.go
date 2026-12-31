// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

import "time"

// Clock faults over the per-host clock seam. A step is a sudden wall-clock jump
// modeling an NTP slew or correction injected during a run, serving as the
// clock-axis counterpart to network fault targeting. It names a host declared
// with Host, resolves it to the host id used by the per-host clock table, and
// drives the step through the always-linked runtime package without extra
// dependencies. A step shifts only what time.Now reads across every process and
// goroutine on that host. Relative timer deadlines (time.After, time.NewTimer,
// and context deadlines) read the base clock and still fire at the same base
// time. Calls outside a run are no-ops.

// StepClock applies an instantaneous wall-clock step to the named host's clock,
// modeling an NTP slew or correction during the run. A positive delta jumps the
// host's time.Now forward and a negative delta jumps it backward, making
// wall-time arithmetic on the host move backward to test hybrid logical clocks
// and wall-time callers. The step shifts only what time.Now reads across all
// processes and goroutines on the host, not the rate of time: relative timers
// and deadlines such as time.After and context.WithTimeout are unaffected
// because an NTP step corrects the wall clock rather than the oscillator,
// whereas Drift and DriftClock perturb the rate. Subtracting two wall readings
// via time.Since across the step reflects the wall jump just as on real
// hardware, so step-immune deadlines should use a timer or context.
//
// Steps accumulate. StepClock panics during a run if host has not been
// established by a Host declaration, ensuring a typo'd victim fails loudly, and
// panics if the step would move the host's wall clock before the Unix epoch,
// matching settimeofday's rejection of pre-epoch wall times. Calls outside a
// run are no-ops. Call from within a Run.
func StepClock(host string, delta time.Duration) {
	withBubbleFaultCaller("StepClock", func() {
		if !dstStepHostClock(lookupHost(host), int64(delta)) {
			panic("testing/simulation: StepClock takes the host's wall clock before the epoch (no real kernel accepts a pre-epoch wall clock)")
		}
	})
}

// DriftClock changes the named host's clock rate to a departure of ppb
// parts-per-billion (rate 1 + ppb/1e9) mid-run, complementing declared Drift.
// A host can start drifting at one point and re-sync via DriftClock(host, 0) at
// another, modeling crystal error over a window or NTP rate discipline. From
// the change instant the host's wall advances at the new rate and its relative
// timers convert at the new rate. The wall clock stays continuous across the
// change with no jump, and every pending timer on the host is re-mapped so it
// still fires after the host-perceived duration it was set for. ppb must be in
// (-1e9, 1e9], keeping the rate in (0, 2], and DriftClock panics otherwise
// because a non-positive rate is not valid oscillator drift. DriftClock affects
// only the named host and panics during a run on an undeclared host name. Calls
// outside a run are no-ops. Call from within a Run.
func DriftClock(host string, ppb int64) {
	withBubbleFaultCaller("DriftClock", func() {
		if ppb <= -driftPPBBase || ppb > maxDriftPPB {
			panic("testing/simulation: DriftClock ppb out of range (-1e9, 1e9]; rate must be in (0, 2]")
		}
		dstDriftHostClock(lookupHost(host), ppb)
	})
}
