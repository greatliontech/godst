# Declarative sub-host process UTS and root-directory overrides (`ProcessConfig.Hostname` / `RootDir`)

**Lands:** chunk 15 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md).
This chunk lands ahead of `AF_UNIX` in chunk 16 so filesystem `S_IFSOCK` socket
binds and connects inherit per-invocation `RootDir` confinement on pass 1.

## Architectural stance: why kernel namespace syscalls stay out of scope

A single Go runtime shares one address space and cannot `fork(2)` or `clone(2)`
real OS processes inside a deterministic `synctest` bubble (`os/exec` and
`syscall.Unshare` / `Setns` / `Chroot` are fenced by design; `design.md`). Instead,
`godst` already models the **observable resource boundaries** that Linux namespaces
provide:

| Linux Namespace | Observable Resource | `godst` Modeling Primitive |
|---|---|---|
| `CLONE_NEWNET` | Private `lo`, routable IP, port space, interfaces | `simulation.Host` / `HostWith` |
| `CLONE_NEWNS` | Isolated filesystem tree + page cache | `simulation.Host` / `HostWith` |
| `CLONE_NEWUTS` | `os.Hostname()` | `HostConfig.Hostname` |
| `CLONE_NEWTIME` | Wall skew, NTP steps, crystal drift, boot uptime | `HostConfig.Clock`, `StepClock`, `DriftClock` |
| `CLONE_NEWPID` | Isolated `Getpid`, `Kill(pid, 0)`, `/proc/<pid>/stat`, `/proc/self/ns/pid` | Per-`(host, boot)` PID table + `ProcessConfig.PIDNamespace` |
| `CLONE_NEWIPC` | Advisory `flock`, `MAP_SHARED` coherence, `futex` | Per-host / per-process-slot tables |

Therefore:
- **Separate containers on separate volumes/IPs** are already modeled with 100%
  fidelity as distinct `simulation.Host` declarations.
- **Co-pod sidecar containers sharing a host volume and network** while isolated in
  PID visibility are already modeled via co-located `ProcessWith` declarations on
  one `Host` using distinct `ProcessConfig.PIDNamespace` values.
- Simulating imperative `unix.Unshare`, `unix.Setns`, or `unix.Chroot` syscalls
  (and per-process mount-namespace / peer-group propagation) inside one Go process
  would add substantial namespace-cloning complexity while serving container
  runtimes (`runc`/`kubelet`) rather than distributed systems under test, and
  remains deliberately out of scope (per-host VFS mount tables are modeled at the
  enclosing `Host` boundary).

## Scope

Co-located processes on the **same** `Host` (sharing a volume or loopback) that
require distinct UTS hostnames or container-private root views configure
`ProcessConfig` declaratively rather than calling kernel namespace syscalls:

1. **`ProcessConfig.Hostname string`:** Optional per-process-invocation UTS override
   returned by `os.Hostname()` for goroutines in that invocation (`""` inherits the
   enclosing `Host`'s hostname, preserving current behavior while keeping `Sim-DNS`
   scoped to host-level network identities).
2. **`ProcessConfig.RootDir string`:** Optional host-absolute existing directory on
   the enclosing `Host` acting as `/` (`RESOLVE_IN_ROOT` `(vfsmount, dentry)`
   confinement ceiling in `dstNameiLocked` and initial `cwd`) for all VFS and
   filesystem `AF_UNIX` path operations inside that process invocation, reporting
   root-relative paths from `Getwd()`, `/proc/<pid>/fd/<vfd>` `readlink`, and
   `/proc/<pid>/mounts` & `mountinfo` while sharing underlying inode durability and
   `CrashHost` power-loss fate with the enclosing `Host`.
