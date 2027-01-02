# Issue docs

Tracked follow-ups and **pending features**. Each entry carries a `Lands:` trigger
(a chunk number when an active plan exists, a self-contained condition,
"pending feature" for planned roadmap work, or an explicit user-authorized
trigger when deferred until a downstream consumer begins active development). At
close-out, lasting rationale is promoted into a kept-current artifact and the
resolved entry is deleted.

## Open

- **remaining L3 fault primitives: `OOM`, `Straggle*`, `PauseProcess`/`PauseHost`, stream `ShortRead`, `SlowDiskJitter`, and `EvictCache`/`EvictCacheFile`**:
  Lands: chunks 19 and 20 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md),
  ahead of L4 fault orchestration. Completes per-invocation allocation-budget
  `OOM` self-crash (`ProcessConfig.MemoryLimit` and `LimitProcessMemory`),
  `StraggleProcess`/`StraggleHost` runnable-priority floor, virtual-time
  process/host freeze (`PauseProcess` / `PauseHost` advancing universe virtual
  time across the pause), seeded TCP/`AF_UNIX`/pipe stream read-boundary
  splitting (`Options.ShortRead`), seeded `SlowDiskJitter` tail-latency draws,
  and spontaneous clean page-cache eviction (`EvictCache` / `EvictCacheFile`)
  surfacing `CorruptFile` platter bit-rot on live hosts. See
  [l3-gray-and-resource-faults.md](l3-gray-and-resource-faults.md).
- **declarative fault orchestration, seeded `FaultPolicy` exploration, `Reached` non-vacuity gates, and `WitnessLog` (`Options.Faults`, `Options.FaultPolicy`, `Failure.Faults`)** —
  Lands: pending feature (`godst` L4 fault-orchestration track; follows
  [virtual-process-signals.md](virtual-process-signals.md) and
  [l3-gray-and-resource-faults.md](l3-gray-and-resource-faults.md)). Adds
  declarative `{Kind, Victim, Activation}` fault sets across
  `RunWith`/`TestWith`/`World`/`WorldTest`/`ExploreWith`/`ExploreTest`,
  `HostConfig.Zone` and group/zone targeting sugar, seeded `Options.FaultPolicy`
  exploration with per-scenario `Swarm` fault-kind masking driven by
  stream-isolated `dstFaultRand`, unified `Failure.Faults` capture/replay (plus
  the `Options` comparability audit), off-heap `Reached` + `RequireReached` /
  `RequireCoverage` campaign non-vacuity assertions, and a crash-safe,
  TSan/DPOR-neutral `WitnessLog`. See
  [declarative-faults-and-policy-exploration.md](declarative-faults-and-policy-exploration.md).
- **failure shrinking for fault sets and schedules (`Explore` / `Replay` minimization)** —
  Lands: pending feature (`godst` L4 fault-orchestration track; follows
  [declarative-faults-and-policy-exploration.md](declarative-faults-and-policy-exploration.md)).
  Adds an internal abort-tolerant structured shrink runner using 3-stage slice
  reduction (`shrinkSliceLen`), a 5-tier lexicographic `Failure` comparator with
  visited-digest memoization and `acceptedIncumbents` cycle prevention, two-step
  `tr.aborted` / `tr.procs` schedule re-recording, `verdictKey` failure-class
  pinning with deferred final diagnostics, sound `-race` TSan boundaries, and
  deterministic `MaxShrinkTrials` convergence reporting. See
  [failure-shrinking.md](failure-shrinking.md).
- **deterministic virtual process signals: `os/signal`, `SignalProcess`, and `syscall.Kill(pid, sig)`**:
  Lands: chunk 18 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md).
  Models per-`(host, procSlot)` virtual signal tables for in-bubble `os/signal`
  without mutating host `rt_sigaction` state, plus `simulation.SignalProcess`
  and namespace-scoped `syscall.Kill(pid, sig)` / `SYS_KILL` / `SYS_TGKILL` for
  graceful `SIGTERM`/`SIGINT`/`SIGHUP` drain vs. `SIGKILL`/`CrashHost` races.
  See [virtual-process-signals.md](virtual-process-signals.md).
- **simulated `/dev/fuse` character device and Linux FUSE wire-protocol bridge (`hanwen/go-fuse/v2` `DirectMount`, async `FUSE_RELEASE` vs. `Unmount` `EBUSY`, `CrashProcess -> ECONNABORTED` / `ENOTCONN`)** —
  Lands: pending feature (`godst` simulated-FUSE track; builds on the POSIX VFS
  `(vfsmount, dentry)` mount table, `dstMountBackend` seam, `SYS_MOUNT` /
  `SYS_UMOUNT2`, `/proc/self/mounts` + `mountinfo`, virtual FDs +
  `(*os.File).SyscallConn()`, `SYS_OPENAT2`, `SYS_GETDENTS64`, `xattrs`, and
  special VFS nodes). Models `/dev/fuse` (`S_IFCHR`, `10:229`) and the
  `<linux/fuse.h>` `7.x` binary request/reply protocol (negotiating `FUSE_INIT`
  at `7.12` to keep `go-fuse/v2/splice`'s process-global singletons inert across
  DPOR and multi-host runs, dropping `dstFS.mu` across blocking upcalls, waking
  `/dev/fuse` readers with `ENODEV` on unmount, and handling `/dev/fuse`
  `SYS_IOCTL` + `FUSE_POLL`) so unmodified `hanwen/go-fuse/v2` servers (`ocifs`
  read-only and writable mounts) run deterministically inside
  `testing/simulation` bubbles, including async `FUSE_RELEASE`/`FUSE_RELEASEDIR`
  holding `vfsmount` refcounts across `close(fd)` under DPOR and server
  `CrashProcess -> ECONNABORTED / ENOTCONN` recovery via `MNT_DETACH`. See
  [simulated-fuse.md](simulated-fuse.md).
- **simulated local IPC: `AF_UNIX` `unix` / `unixpacket` / `unixgram`, `@abstract`, `SO_PEERCRED`, `SCM_RIGHTS`, `socketpair`, named FIFO `S_IFIFO` stream I/O, and pipe virtual FDs**:
  Lands: chunks 7, 16, and 17 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md).
  Models stream, seqpacket, and datagram Unix domain sockets returning concrete
  `*net.UnixConn`/`*net.UnixListener` over per-host VFS `ModeSocket` entries and
  abstract `@name` namespaces (plus `SO_PEERCRED`, `SCM_RIGHTS`, and
  `socketpair`), POSIX reader/writer rendezvous stream I/O on `ModeNamedPipe`
  VFS entries, and pipe virtual FDs (`(*os.File).Fd()` + `SYS_PIPE`/`SYS_PIPE2`,
  retiring `pipe-fd-fenced`). See [unix-domain-sockets.md](unix-domain-sockets.md).
- **network fidelity and `Sim-DNS`: `*net.TCPConn`, post-`FIN` delayed `RST`, `MSG_PEEK`, `x/net/quic` UDP OOB, and declared-host DNS**:
  Lands: chunks 10 through 14 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md).
  Attaches simulated TCP state out-of-line on `netFD` to return concrete
  `*net.TCPConn`/`*net.TCPListener` (`DialTCP`/`ListenTCP`), models 1-RTT
  post-`FIN` `RST` delivery (retiring `net-first-write-after-fin`), adds
  `MSG_PEEK|MSG_DONTWAIT` and `*net.UDPConn` `x/net/quic` OOB/dual-stack support,
  and resolves declared `Host` names via `Sim-DNS`. See
  [network-fidelity-and-sim-dns.md](network-fidelity-and-sim-dns.md).
- **raw and zoned block devices (`S_IFBLK`, `BLK*` ioctls, `O_DIRECT`, ZNS/SMR, `io_uring`)** —
  Lands: deferred until triggered by user if a v2 storage workload targets raw
  `/dev/nvme*` or ZNS block devices (`dataport` v1 standardized on buffered
  `pread`/`pwrite` + `fdatasync` + `FADV_DONTNEED`; user-authorized deferral;
  zero retrofit to existing `testing/simulation` signatures or filesystem
  consumers). See [raw-and-zoned-block-devices.md](raw-and-zoned-block-devices.md).
- **declarative sub-host process UTS and root-directory overrides (`ProcessConfig.Hostname` / `RootDir`)**:
  Lands: chunk 15 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md),
  ahead of `AF_UNIX` so filesystem `S_IFSOCK` sockets inherit per-invocation
  `RootDir` `RESOLVE_IN_ROOT` confinement on pass 1. Adds optional
  `ProcessConfig.Hostname` and `ProcessConfig.RootDir` overrides for co-pod
  multi-container workloads sharing a simulated `Host` filesystem and loopback.
  See [sub-host-process-uts-and-rootdir.md](sub-host-process-uts-and-rootdir.md).
