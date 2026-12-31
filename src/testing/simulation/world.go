// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

import (
	"fmt"
	"strings"
	"testing"
)

// Declarative topology layer: a World is a declared set of hosts, each carrying
// the Boot function its machine runs at initial power-on and at every reboot,
// plus one driver script goroutine that orchestrates message exchanges, fault
// injection, and assertions through a Ctl handle.
//
// This layer composes existing imperative primitives directly: each declaration
// invokes HostWith, a reboot re-declares the host and re-runs its Boot, faults
// use the package-level fault APIs from the scheduled script goroutine, and
// ending the world powers every machine off via CrashHost so long-lived server
// accept loops and ticker goroutines exit without custom shutdown channels.
// Anything the declarative layer does not express can drop down to Host and
// Process directly with identical semantics.
//
// World runs a self-contained simulation and WorldTest integrates with
// testing.T. StartWorld and Ctl.End compose the same declared topology inside
// an already-running simulation such as an Explore SUT so discovery sweeps and
// pinned-seed regressions can share one cluster declaration.

// A HostDecl declares one host of a World: its name, its configuration, and
// the Boot function its machine runs at power-on. Boot serves as the host's
// Host body: it runs inline at declaration to start processes and spawn
// long-lived background work before returning, and runs AGAIN on every
// Ctl.RestartHost so reboots start the same software against whatever the
// host's durable disk image preserved.
type HostDecl struct {
	Name   string
	Config HostConfig
	Boot   func()
}

// Ctl is the script's handle on a running world.
type Ctl struct {
	decls []HostDecl
	ended bool
}

// World runs a declared topology under seed. Every host is declared and booted
// in slice order, script runs as the experiment's driver goroutine, and when
// script returns every machine powers off in reverse declaration order so
// long-lived SUT goroutines terminate with their machines and the run exits
// cleanly. Place assertions inside script or in state it captures, because the
// world is torn down before World returns.
//
// Package-level fault APIs such as Partition, CrashHost, and FailDisk are
// called directly from script, while Ctl provides RestartHost to power-cycle a
// host and re-run its declared Boot.
func World(seed uint64, opts Options, hosts []HostDecl, script func(*Ctl)) {
	RunWith(seed, opts, func() {
		ctl := StartWorld(hosts)
		defer ctl.End()
		script(ctl)
	})
}

// WorldTest is World integrated with testing.T: failures report through t and
// script receives the bubble-scoped *testing.T for assertions.
func WorldTest(t *testing.T, seed uint64, opts Options, hosts []HostDecl, script func(*testing.T, *Ctl)) {
	TestWith(t, seed, opts, func(t *testing.T) {
		ctl := StartWorld(hosts)
		defer ctl.End()
		script(t, ctl)
	})
}

// StartWorld declares and boots hosts inside an already-running simulation
// such as a Run, Test, or Explore body and returns the world's Ctl handle. The
// caller owns teardown: defer ctl.End() from OUTSIDE any declared host's Host
// body so all machines power off when the driver returns. Calling End from
// inside a declared host's own Host body panics under CrashHost's self-driver
// refusal, whereas World and WorldTest run their deferred End after every Host
// body has popped. Call StartWorld from a scheduled bubble goroutine.
func StartWorld(hosts []HostDecl) *Ctl {
	seen := make(map[string]bool, len(hosts))
	for _, d := range hosts {
		if d.Boot == nil {
			panic("testing/simulation: HostDecl " + d.Name + " has no Boot")
		}
		if seen[d.Name] {
			// A duplicate would run its Boot on an already-up machine with no
			// power-on edge, so refuse at declaration loudly.
			panic("testing/simulation: duplicate HostDecl " + d.Name)
		}
		seen[d.Name] = true
		HostWith(d.Name, d.Config, d.Boot)
	}
	return &Ctl{decls: append([]HostDecl(nil), hosts...)}
}

// RestartHost power-cycles the named declared host via CrashHost followed by
// HostWith(d.Name, d.Config, d.Boot). The machine comes back up with its
// filesystem restored to its durable image and re-runs its declared Boot
// against what disk durability preserved. The host need not have crashed first.
// RestartHost panics on an undeclared host name and must be called from outside
// the target host's own Host body.
func (c *Ctl) RestartHost(name string) {
	for _, d := range c.decls {
		if d.Name == name {
			CrashHost(name) // power loss first if live, or a no-op if already down
			HostWith(d.Name, d.Config, d.Boot)
			return
		}
	}
	panic("testing/simulation: RestartHost of undeclared host " + name)
}

// End powers off every declared machine in reverse declaration order so
// long-lived SUT goroutines terminate with their machines and the surrounding
// run exits cleanly without manual teardown plumbing. End is idempotent, and
// World and WorldTest call it automatically.
func (c *Ctl) End() {
	if c.ended {
		return
	}
	c.ended = true
	dstCausalSuppressEnter()
	defer dstCausalSuppressExit()
	for i := len(c.decls) - 1; i >= 0; i-- {
		CrashHost(c.decls[i].Name)
	}
}

// ExploreTest runs sut under systematic schedule exploration with opts and
// reports every discovered failure as a replayable Replay call through t. It
// skips automatically under -short so fast test gates run pinned-seed Test,
// TestWith, or Replay regressions while non-short runs perform discovery
// sweeps. Truncated coverage from schedule budgets, trace overflow,
// uninstrumented mutexes, or foreign goroutines is logged via t.Log so coverage
// limits are always visible.
func ExploreTest(t *testing.T, seed uint64, opts ExploreOptions, sut func() error) {
	t.Helper()
	if testing.Short() {
		t.Skip("exploration sweep: discovery is off the -short path (pin failing seeds as Test regressions)")
	}
	r := ExploreWith(seed, opts, sut)
	failures, notes := formatExploreReport(seed, r)
	for _, msg := range failures {
		t.Errorf("%s", msg)
	}
	for _, n := range notes {
		t.Logf("%s", n)
	}
}

// formatExploreReport renders an ExploreResult for ExploreTest: one replayable
// Failure literal per failure carrying Schedule, AccessForces, Options, trace
// capacities, and ForeignSched for prefix-divergence attribution, plus one note
// per coverage or oracle condition so no budget cap or dropped signal is
// silent.
func formatExploreReport(seed uint64, r ExploreResult) (failures, notes []string) {
	for i, f := range r.Failures {
		kind := "assertion"
		switch {
		case f.Race:
			kind = "data race"
		case f.Panic != "":
			kind = "panic: " + f.Panic
		case f.Deadlock != "":
			kind = "deadlock: " + f.Deadlock
		case f.Err != "":
			kind = "assertion: " + f.Err
		}
		extraFields := ""
		if f.Options != (Options{}) {
			extraFields += ", Options: " + formatOptionsLiteral(f.Options)
		}
		if f.MaxSteps != 0 {
			extraFields += fmt.Sprintf(", MaxSteps: %d", f.MaxSteps)
		}
		if f.MaxAccesses != 0 {
			extraFields += fmt.Sprintf(", MaxAccesses: %d", f.MaxAccesses)
		}
		if f.MaxEdges != 0 {
			extraFields += fmt.Sprintf(", MaxEdges: %d", f.MaxEdges)
		}
		msg := fmt.Sprintf("explore seed %d failure %d/%d (%s): replay with\n\tsimulation.Replay(%d, simulation.Failure{Schedule: %#v, AccessForces: %#v, ForeignSched: %v%s}, sut)",
			seed, i+1, len(r.Failures), kind, seed, f.Schedule, f.AccessForces, f.ForeignSched, extraFields)
		if f.diagnostics != "" {
			msg += "\n" + f.diagnostics
		}
		failures = append(failures, msg)
	}
	if r.Exhausted {
		notes = append(notes, fmt.Sprintf("explore seed %d: exhausted, %d schedules", seed, r.Schedules))
	} else {
		notes = append(notes, fmt.Sprintf("explore seed %d: %d schedules, coverage NOT exhausted", seed, r.Schedules))
	}
	if r.BudgetHit {
		notes = append(notes, fmt.Sprintf("explore seed %d: schedule budget hit — coverage bounded by ExploreOptions", seed))
	}
	if r.Overflow {
		notes = append(notes, fmt.Sprintf("explore seed %d: per-run trace budget overflow — coverage incomplete", seed))
	}
	if r.Uninstrumented {
		notes = append(notes, fmt.Sprintf("explore seed %d: outcome-relevant dependencies may be invisible to DPOR (Uninstrumented) — coverage claim downgraded", seed))
	}
	if r.ForeignSched {
		notes = append(notes, fmt.Sprintf("explore seed %d: foreign goroutines were scheduled — completeness downgraded (see ExploreResult.ForeignSched)", seed))
	}
	if r.UnattributedRaces > 0 {
		notes = append(notes, fmt.Sprintf("explore seed %d: %d race report(s) could not be attributed to a replayable schedule (UnattributedRaces) — real oracle signals, not represented in Failures", seed, r.UnattributedRaces))
	}
	return failures, notes
}

func formatOptionsLiteral(o Options) string {
	var parts []string
	if o.Strategy != 0 {
		if o.Strategy == PCT {
			parts = append(parts, "Strategy: simulation.PCT")
		} else {
			parts = append(parts, fmt.Sprintf("Strategy: simulation.Strategy(%d)", o.Strategy))
		}
	}
	if o.Depth != 0 {
		parts = append(parts, fmt.Sprintf("Depth: %d", o.Depth))
	}
	if o.Steps != 0 {
		parts = append(parts, fmt.Sprintf("Steps: %d", o.Steps))
	}
	if o.Hostname != "" {
		parts = append(parts, fmt.Sprintf("Hostname: %q", o.Hostname))
	}
	if o.PID != 0 {
		parts = append(parts, fmt.Sprintf("PID: %d", o.PID))
	}
	if o.PIDMax != 0 {
		parts = append(parts, fmt.Sprintf("PIDMax: %d", o.PIDMax))
	}
	if o.NumCPU != 0 {
		parts = append(parts, fmt.Sprintf("NumCPU: %d", o.NumCPU))
	}
	if o.MemoryLimit != 0 {
		parts = append(parts, fmt.Sprintf("MemoryLimit: %d", o.MemoryLimit))
	}
	if o.Network != (NetworkConfig{}) {
		var netParts []string
		if o.Network.CrossHost != (LinkConfig{}) {
			var linkParts []string
			if o.Network.CrossHost.Latency != 0 {
				linkParts = append(linkParts, fmt.Sprintf("Latency: %d", o.Network.CrossHost.Latency))
			}
			if o.Network.CrossHost.Jitter != 0 {
				linkParts = append(linkParts, fmt.Sprintf("Jitter: %d", o.Network.CrossHost.Jitter))
			}
			if o.Network.CrossHost.Bandwidth != 0 {
				linkParts = append(linkParts, fmt.Sprintf("Bandwidth: %d", o.Network.CrossHost.Bandwidth))
			}
			netParts = append(netParts, "CrossHost: simulation.LinkConfig{"+strings.Join(linkParts, ", ")+"}")
		}
		if o.Network.SendBuffer != 0 {
			netParts = append(netParts, fmt.Sprintf("SendBuffer: %d", o.Network.SendBuffer))
		}
		if o.Network.RetransmitTimeout != 0 {
			netParts = append(netParts, fmt.Sprintf("RetransmitTimeout: %d", o.Network.RetransmitTimeout))
		}
		parts = append(parts, "Network: simulation.NetworkConfig{"+strings.Join(netParts, ", ")+"}")
	}
	if o.CrashTear {
		parts = append(parts, "CrashTear: true")
	}
	if o.WedgeDecisionLimit != 0 {
		parts = append(parts, fmt.Sprintf("WedgeDecisionLimit: %d", o.WedgeDecisionLimit))
	}
	if o.WedgeWallLimit != 0 {
		parts = append(parts, fmt.Sprintf("WedgeWallLimit: %d", o.WedgeWallLimit))
	}
	return "simulation.Options{" + strings.Join(parts, ", ") + "}"
}
