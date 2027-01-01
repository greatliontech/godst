// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package conformance holds the differential host-vs-sim conformance
// harness for the deterministic simulation's modeled I/O surfaces:
// pipes, named FIFOs, TCP, UDP, os.Root, and the simulated VFS covering
// owner DAC, Chown, symlinks, mounts, xattrs, virtual FDs, *at metadata
// and namespace traps, statx, and O_PATH/openat2. The
// package carries no library code: everything lives in -tags dst Linux
// test files run by the `test:conformance` Taskfile leg.
//
// Method: in a `-tags dst` binary, code OUTSIDE simulation.Run executes
// the real host paths due to build-mode inertness, so one test binary
// generates a seeded op sequence once, executes it against real Linux
// primitives, executes the SAME sequence inside simulation.Run, and
// diffs the normalized outcomes. Outcome normalization compares error
// identity, returned counts, and op-defined observable state such as
// content hashes and stat fields. Error identity uses a fixed
// errors.Is and errors.As probe chain over curated sentinels,
// syscall.Errno extraction, and PathError, LinkError, or OpError Op
// fields. It never matches error-message strings except for simulation
// fence errors that export no sentinel. Wall-clock-domain values such
// as unset mtimes, addresses, fd numbers, and inode or device numbers
// are excluded from outcomes, while file identity is compared
// relationally via os.SameFile.
//
// Every entry in the harness allowlist records a deliberate
// model-vs-host simplification. A divergence matching no entry fails
// the test with the op sequence as reproducer, and an applicable entry
// that never fires in a sweep fails as stale. Any unrecorded divergence
// is treated as a model fidelity defect to fix in the simulator rather
// than paper over in the allowlist.
//
// Determinism stance: the sim leg must be same-seed stable, enforced by
// a transcript-equality test, while the host leg tolerates legitimate
// host nondeterminism. Grammar sequences are single-goroutine except
// targeted two-goroutine close-while-blocked cases, which compare
// outcome SETS: the host observation and the deterministic sim outcome
// must each be a MEMBER of the host-legal set rather than equal.
// Host-underspecified observables are normalized by the operation
// itself: chunked directory listings compare a sorted union plus
// per-chunk counts because host getdents order is filesystem-defined,
// and wall-domain stat fields never enter outcomes. The partial byte
// count of a deadline-interrupted oversize pipe write depends on the
// host pipe ring and is absorbed by its scoped allowlist entry
// (pipe-ring-byte-exact) rather than by a relaxed comparison mode.
//
// Deliberate scope bounds: crash-tear visibility is structurally
// outside a differential harness because every compared op needs a host
// counterpart leg and host power loss cannot be injected. The sim-side
// tear model is covered directly by the TestDSTFSDurability* and crash
// suites. The accept-backlog-overflow ladder depends on host somaxconn
// tuning and stays in the unit suite. Host /dev/null is probed with
// non-mutating ops only so a root-privileged harness never chmods or
// unlinks the real device. Both the process-cwd os namespace surface
// (fs_test.go) and the capability-scoped os.Root surface (root_test.go)
// run their own differential grammars under the same allowlist
// discipline.
//
// The default sweep is bounded. Set DST_CONFORMANCE_SEEDS=<n> for a
// wider sweep, as configured in Taskfile.yml.
package conformance
