// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package simulation

// Network partition targeting. These imperative calls cut and restore links in
// the simulated network during a run so a SUT can test how it tolerates
// partitions. They name hosts declared with Host, resolve each name to the host
// id used by net, and relay the partition through runtime's always-linked
// passthrough into net without a direct package import. Partitioning acts at
// flow granularity. The default Partition is symmetric and blackholes: a cut
// link drops new TCP SYNs so dials block until the link heals or the dial's
// context, deadline, or retransmit horizon expires, holds established TCP
// connections so reads block after draining delivered bytes and writes buffer
// up to SendBuffer then block until HealLink resumes in-order FIFO delivery,
// and drops mid-flight and post-cut cross-host UDP datagrams. Two variants
// refine link cuts: PartitionRefuse fails new TCP dials immediately with
// ECONNREFUSED and pends 1-RTT connected-UDP refusals, while PartitionOneWay
// cuts a single direction (from -> to) while the reverse direction still flows.
// Calls outside a run or in binaries that do not link net are no-ops. During an
// active run, calling from a goroutine outside the run's bubble panics.

// Net-fault op codes must match net's dst_partition.go.
const (
	partOpPartition uint32 = iota + 1
	partOpHeal
	partOpIsolate
	partOpHealHost
	partOpResetPair
	partOpResetProc
	partOpPartitionOneWay
	partOpPartitionRefuse
	partOpCloseProcListeners
	partOpCloseProcConns
	partOpResetHost
	partOpCloseHostListeners
	partOpHostDown
	partOpHostUp
	partOpCrashProcConns
)

// Link-policy op codes must match net's dst_partition.go.
const (
	linkOpSetBoth uint32 = iota + 1
	linkOpSetOneWay
	linkOpClearBoth
)

// Partition cuts the network link between hosts a and b symmetrically. Traffic
// between them in either direction is blackholed and new dials across the cut
// block until HealLink(a, b) or UnisolateHost restores connectivity. Like every
// victim-naming fault API, Partition panics during a run on an undeclared host
// name and is a no-op outside a run.
func Partition(a, b string) {
	withBubbleFaultCaller("Partition", func() { dstNetPartitionOp(partOpPartition, lookupHost(a), lookupHost(b)) })
}

// HealLink restores the link between hosts a and b cut by Partition,
// PartitionOneWay, or PartitionRefuse.
func HealLink(a, b string) {
	withBubbleFaultCaller("HealLink", func() { dstNetPartitionOp(partOpHeal, lookupHost(a), lookupHost(b)) })
}

// IsolateHost cuts host from every other host at once, modeling a full network
// partition of one node until UnisolateHost(host) restores it.
func IsolateHost(host string) {
	withBubbleFaultCaller("IsolateHost", func() { dstNetPartitionOp(partOpIsolate, lookupHost(host), 0) })
}

// UnisolateHost restores a host isolated by IsolateHost.
func UnisolateHost(host string) {
	withBubbleFaultCaller("UnisolateHost", func() { dstNetPartitionOp(partOpHealHost, lookupHost(host), 0) })
}

// PartitionOneWay cuts ONLY the direction from -> to asymmetrically: outbound
// traffic from from never reaches to and dials across the cut time out because
// TCP handshakes require both directions, while to -> from traffic still
// delivers. This models asymmetric routing or one-way firewall drops.
// HealLink(from, to) clears cuts in both directions. Follows the same
// victim-naming rules as Partition.
func PartitionOneWay(from, to string) {
	withBubbleFaultCaller("PartitionOneWay", func() { dstNetPartitionOp(partOpPartitionOneWay, lookupHost(from), lookupHost(to)) })
}

// PartitionRefuse cuts the link between hosts a and b symmetrically in REFUSE
// mode: a new TCP Dial across the cut fails immediately with ECONNREFUSED as if
// the peer answered RST, and connected UDP sends pend a 1-RTT one-shot
// ECONNREFUSED, whereas Partition blackholes the traffic instead. Established
// TCP connections behave as under Partition, blocking reads after delivered
// bytes drain and buffering writes up to SendBuffer. HealLink(a, b) restores
// the link. If the pair is ALSO isolated or blackhole-cut, blackhole drop
// dominates and new dials block rather than returning ECONNREFUSED.
func PartitionRefuse(a, b string) {
	withBubbleFaultCaller("PartitionRefuse", func() { dstNetPartitionOp(partOpPartitionRefuse, lookupHost(a), lookupHost(b)) })
}

// ConfigureLink installs cfg symmetrically on both directions (a -> b and
// b -> a) between hosts a and b, overriding Options.Network.CrossHost for that
// pair. Within cfg, zero fields specify 0 delay, 0 jitter, unlimited bandwidth,
// and lossless in-order delivery, enabling fast intra-AZ links inside a slow
// WAN baseline as well as slow or lossy links inside a fast baseline. Overrides
// take effect dynamically on new TCP Dial handshakes, subsequent outbound TCP
// segments (Write, CloseWrite, and graceful Close FIN), and outbound cross-host
// UDP datagrams, and survive both HealLink and CrashHost until cleared by
// UnconfigureLink or run end. Same-host pairs (a == b) validate host names and
// cfg bounds while remaining instant and lossless. Invalid LinkConfig fields or
// Latency+(Jitter-1) overflow panic before mutating state, and valid calls
// outside a run are no-ops.
func ConfigureLink(a, b string, cfg LinkConfig) {
	withBubbleFaultCaller("ConfigureLink", func() {
		lat, jit, bw, loss, dup, reorder := validateLinkConfig("ConfigureLink", cfg)
		ha, hb := lookupHost(a), lookupHost(b)
		dstNetLinkConfigOp(linkOpSetBoth, ha, hb, lat, jit, bw, loss, dup, reorder)
	})
}

// ConfigureLinkOneWay installs cfg only on the directed link from→to, leaving
// the reverse direction to→from untouched. UnconfigureLink(from, to) clears
// overrides in both directions. Same validation, dynamic application, and
// outside-run rules as ConfigureLink.
func ConfigureLinkOneWay(from, to string, cfg LinkConfig) {
	withBubbleFaultCaller("ConfigureLinkOneWay", func() {
		lat, jit, bw, loss, dup, reorder := validateLinkConfig("ConfigureLinkOneWay", cfg)
		hf, ht := lookupHost(from), lookupHost(to)
		dstNetLinkConfigOp(linkOpSetOneWay, hf, ht, lat, jit, bw, loss, dup, reorder)
	})
}

// UnconfigureLink removes any per-link LinkConfig overrides in both directions
// between hosts a and b so both a→b and b→a revert to Options.Network.CrossHost.
// Same host-validation and outside-run rules as Partition.
func UnconfigureLink(a, b string) {
	withBubbleFaultCaller("UnconfigureLink", func() {
		ha, hb := lookupHost(a), lookupHost(b)
		dstNetLinkConfigOp(linkOpClearBoth, ha, hb, 0, 0, 0, 0, 0, false)
	})
}

// ResetLinkConns injects ECONNRESET on every active TCP connection between
// hosts a and b in either direction, modeling a transient middlebox or router
// RST that tears those flows down. Both endpoints survive and observe real
// kernel RST behavior: each drains bytes already delivered to its receive
// queue, then reads fail with ECONNRESET and writes fail immediately while
// in-flight buffered bytes are dropped. Per-link LinkConfig overrides are
// unaffected and can be cleared with UnconfigureLink.
func ResetLinkConns(a, b string) {
	withBubbleFaultCaller("ResetLinkConns", func() { dstNetPartitionOp(partOpResetPair, lookupHost(a), lookupHost(b)) })
}

// ResetProcessConns injects ECONNRESET on every active TCP connection owned by
// any live invocation of process proc on host, modeling socket teardown as a
// lighter-weight precursor to CrashProcess. Pass host == "" for a process
// declared on the unnamed root host. The process itself stays alive, so both
// endpoints drain already-delivered bytes before failing with ECONNRESET while
// in-flight bytes are dropped.
func ResetProcessConns(host, proc string) {
	withBubbleFaultCaller("ResetProcessConns", func() {
		var hid uint32
		if host != "" {
			hid = lookupHost(host)
			if hid == 0 {
				return
			}
		}
		p := lookupProc(hid, proc)
		if p == 0 {
			return
		}
		for _, slot := range activeProcSlotsForReset(hid, p) {
			dstNetPartitionOp(partOpResetProc, slot, 0)
		}
	})
}
