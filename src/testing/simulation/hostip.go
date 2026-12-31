// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package simulation

import _ "unsafe" // for go:linkname

//go:linkname dstHostRoutableIPString net.dstHostRoutableIPString
func dstHostRoutableIPString(host uint32) string

// HostIP returns host name's deterministic routable IPv4 address in
// dotted-decimal form within the simulation, letting a process address a peer
// host without external DNS, which is unsupported under simulation:
//
//	c, err := net.Dial("tcp", simulation.HostIP("n2")+":8080")
//
// Under the per-host network, loopback (127.0.0.1) is host-private, so a
// process reaches another host only by that host's routable IP. A host
// listening on a wildcard or its own routable IP is reachable at this address
// from any host. During an active run HostIP panics on an undeclared host name
// or a caller outside the run's bubble. It returns a string rather than a
// net.IP so this package does not import net.
func HostIP(name string) string {
	var out string
	withBubbleInspectCaller("HostIP", func() {
		out = dstHostRoutableIPString(lookupHost(name))
	})
	return out
}
