# Network fidelity and `Sim-DNS`: concrete `*net.TCPConn`, post-`FIN` delayed `RST`, `MSG_PEEK`, `x/net/quic` UDP polish, and declared-host DNS

**Lands:** chunks 10 through 14 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md).
Zero changes to `api/go1-godst.txt` are required. Retires `net-first-write-after-fin`
and `udp-file-fenced` from conformance and removes remaining downstream
`//go:build ... !dst` network shims.

## Context

`godst`'s simulated network already models full-mesh TCP and UDP, per-link
`LinkConfig` policies, partitions, resets, keepalive, `TCP_USER_TIMEOUT`, and
`SO_REUSEPORT`. Four bounded fidelity gaps remain across `src/net/` and
downstream consumers (`spinedns`, `dns/doq`, `tugboat`, `herald`):

1. **Concrete `*net.TCPConn` / `*net.TCPListener` (`DialTCP` / `ListenTCP`):**
   Simulated UDP attaches `*dstUDPSock` out-of-line on `net.netFD`
   (`dstUDPStates`) to return genuine `*net.UDPConn`, whereas simulated TCP
   returns `*dstConn` (`net.Conn`) and fences `net.DialTCP` / `net.ListenTCP` —
   breaking callers that type-assert `*net.TCPConn` or `*net.TCPListener`.
2. **Post-`FIN` first-write delayed-`RST` round-trip (`docs/dst/design.md`):**
   Today the first write after a peer's full `Close()` fails immediately with
   `ECONNRESET` (`net-first-write-after-fin` in `tcpAllowlist()`), whereas real
   Linux accepts the write into the send buffer (since `FIN` only half-closed the
   peer's send direction) and surfaces the elicited `RST` after 1 RTT on a
   subsequent operation.
3. **`SyscallConn` `MSG_PEEK|MSG_DONTWAIT` & `*net.UDPConn` `x/net/quic` OOB/dual-stack polish:**
   `spinedns` (`cluster/conn_liveness_unix.go`) currently maintains a `!dst`
   shim for idle pooled-TCP liveness checks (`Recvfrom(fd, buf, MSG_PEEK|MSG_DONTWAIT)`
   expecting `EAGAIN` when idle/alive and `0` on peer `FIN`), and `dns/doq`
   (`packetconn_dst.go`) wraps simulated `*net.UDPConn` because `golang.org/x/net/quic`
   exercises `SyscallConn` + `ReadMsgUDPAddrPort`/`WriteMsgUDPAddrPort` packet-info
   OOB options and unmapped IPv4 `netip.AddrPort` addresses.
4. **`Sim-DNS` (`docs/dst/design.md`):** Only `"localhost"` resolves today;
   dialing or resolving declared `Host` names (`"n1"` or `HostConfig.Hostname`)
   is fenced with `dstUnsupportedDNSLookup`.

## Scope

1. **Concrete `*net.TCPConn` and `*net.TCPListener` over out-of-line `netFD` state and unified virtual FDs:**
   - Attach simulated TCP connection and listener state to `net.netFD` out of
     line (generalizing `dstUDPStates` into `dstNetFDStateTable[S]` while
     preserving `INV-VANILLA` / `INV-TYPESHAPE`), unify simulated socket
     descriptors onto `os`'s per-process `[2^30, 2^30+2^20)` virtual-FD and
     refcounted shared-description table (so `(*netFD).Close()`, `(*os.File).Close()`,
     `SYS_CLOSE`, `Process` exit, and `CrashProcess` drop only that handle/process's
     references while keeping the underlying socket/listener live until its last
     `*netFD`, `*os.File`, and virtual-FD slot closes; retiring `dstVirtualSockFDBase`
     and `udp-file-fenced`; dispatching `setsockopt`/`getsockopt` via direct
     `dstSys*`, `socketcall`, and `386`/`s390x` `dstRawDispatch` `SYS_SOCKETCALL`
     with `ENOTSOCK` on non-socket virtual FDs; and unfencing `(*conn).File()`,
     `(*TCPListener).File()`, `net.FileConn`, `net.FilePacketConn`, and
     `net.FileListener` while intercepting all in-bubble `*os.File` arguments
     before `newFileFD` / `poll.DupCloseOnExec` / `runtime.fcntl`), unfence
     `net.DialTCP`, `(*net.Dialer).DialTCP`, and `net.ListenTCP`, wire
     `(*TCPConn).CloseRead`, `CloseWrite`, `SetNoDelay`, `SetKeepAlive`,
     `SetKeepAlivePeriod`, `SetKeepAliveConfig`, `SetLinger`,
     `SetReadBuffer`/`SetWriteBuffer` (`SO_RCVBUF`/`SO_SNDBUF`), and
     `SyscallConn`, hook `(fd *netFD) writeBuffers` (`src/net/writev_unix.go`),
     and gate simulated `netFD`s in Linux `sendFile` / `spliceFrom` / `spliceTo`
     (in-memory copy fallback) and `(*TCPConn).MultipathTCP()` (`(false, nil)`
     without touching host `mptcpOnce`).
2. **Delayed post-`FIN` `RST` delivery (`retiring net-first-write-after-fin`):**
   - Model TCP `CLOSE_WAIT` vs. full-close peer `RST` generation on `dstStream`:
     accept writes after a peer's `Close()` into the send buffer and deliver the
     resulting `RST` back across the directional link RTT (`0ns` on loopback /
     same-host, `LinkConfig` delay cross-host, swallowed by return-path blackhole
     cuts), retiring `net-first-write-after-fin` from `conformance/tcp_test.go`.
3. **Non-blocking `MSG_PEEK|MSG_DONTWAIT` and `*net.UDPConn` `x/net/quic` OOB support:**
   - Support `RawConn.Read` + virtual-socket `dstSysRecvfrom(..., MSG_PEEK|MSG_DONTWAIT)`
     (plus `386`/`s390x` `socketcall(_RECVFROM)` and `dstRawDispatch`
     `SYS_SOCKETCALL` `_RECVFROM` preserving return byte count `n` and `ENOTSOCK`
     on non-socket virtual FDs) on simulated TCP descriptors (`EAGAIN` when open
     with empty recv buffer, peeking delivered bytes without consuming when
     non-empty, `0` at `FIN`, or pending `sk_err`) and model
     `IP_PKTINFO` / `IPV6_RECVPKTINFO` / ECN / PMTUD sockopts +
     `ReadMsgUDPAddrPort` / `WriteMsgUDPAddrPort` on `*dstUDPSock` so
     `golang.org/x/net/quic` runs directly over simulated `*net.UDPConn`.
4. **Declared-host `Sim-DNS` resolution:**
   - Wire a `testing/simulation` -> `runtime` -> `net` `//go:linkname` `Sim-DNS`
     lookup relay resolving declared live/registered `Host` names,
     `HostConfig.Hostname` aliases, and root-host `Options.Hostname`
     deterministically to their assigned `10.<a>.<b>.<c>` routable IPv4 addresses
     across `Dial`, `Listen`, `ListenPacket`, `LookupHost`, `LookupIP`,
     `LookupIPAddr`, `LookupNetIP`, `ResolveIPAddr`, `ResolveTCPAddr`, and
     `ResolveUDPAddr`, returning deterministic NXDOMAIN
     `*net.DNSError{IsNotFound: true}` for unknown names without touching host
     `/etc/hosts` or `/etc/resolv.conf`.

## References

- [../dst/design.md](../dst/design.md) — "In-memory deterministic network" and "Pending features" ("Net-model increments: FIN/RST first-write shape, Sim-DNS").
- [../dst/faults.md](../dst/faults.md) — "Per-host network address space".
