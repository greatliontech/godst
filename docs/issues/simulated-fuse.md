# Simulated `/dev/fuse` character device and Linux FUSE wire-protocol bridge

**Lands:** pending feature — `godst` simulated-FUSE track (builds on the per-host
VFS `(vfsmount, dentry)` mount table, `dstMountBackend` seam, `SYS_MOUNT` /
`SYS_UMOUNT2`, `/proc/self/mounts` + `/proc/self/mountinfo`, virtual file
descriptors + `(*os.File).SyscallConn()`, `SYS_OPENAT2`, `FACCESSAT*`,
`SYS_GETDENTS64`, `xattrs`, and special VFS nodes; zero changes to
`testing/simulation`'s exported API).

## Context

Once `godst` models the per-`(host, boot)` VFS `(vfsmount, dentry)` mount tree,
`/proc/self/mounts` + `/proc/self/mountinfo`, `SYS_MOUNT` (`tmpfs`, `MS_BIND`,
`MS_REMOUNT`/`MS_RDONLY` + `"ro"`/`"rw"` superblock options), refcounted
`SYS_UMOUNT2` (`0` -> `EBUSY` vs. `MNT_DETACH` lazy detach), and virtual-FD
`(*os.File).SyscallConn()`, the remaining kernel boundary needed to run
unmodified Linux FUSE servers such as `ocifs` (`mount/mount_linux.go` using
`github.com/hanwen/go-fuse/v2` with `DirectMount: true`) inside
`testing/simulation` bubbles is the **`/dev/fuse` character device** and the
binary **Linux FUSE kernel/userspace wire protocol** (`<linux/fuse.h>` API
`7.x`).

Modeling `/dev/fuse` requires zero edits to `api/go1-godst.txt`,
`/proc/self/mounts` + `/proc/self/mountinfo`, or `SYS_UMOUNT2` refcounting and
lazy-detach machinery: `dstMountBackend` and VFS/`namei`/`os.Root` dispatch
extend to drop `dstFS.mu` across blocking FUSE upcalls (so in-bubble
`go-fuse/v2` worker goroutines can execute root-disk VFS syscalls such as
blob/upper opens, `Lstat`, and `O_PATH` inode pins without lock recursion),
translating VFS operations inside a FUSE `vfsmount` into binary `fuse_in_header`
frames queued on the simulated `/dev/fuse` descriptor inside the same
deterministic `synctest` bubble.

## Scope

1. **Virtual `/dev/fuse` character device, `SYS_MOUNT("fuse" / "fuse.<subtype>", ...)`, `FUSE_INIT` `7.12` splice-free negotiation, and `WaitMount` poll readiness:**
   - Pre-seed `/dev/fuse` (`S_IFCHR | 0o666`, major `10`, minor `229`) alongside
     `/dev/null` on each simulated host disk; opening `/dev/fuse` (`O_RDWR`)
     mints a process-owned virtual descriptor backed by a fresh in-kernel FUSE
     connection queue (`dstFuseConn`) usable through `os.NewFile` and
     `(*os.File).SyscallConn()`.
   - Extend `SYS_MOUNT` for `fstype == "fuse"` and `"fuse.<subtype>"` (matching
     `go-fuse/v2` `DirectMount: true` with `MS_NOSUID|MS_NODEV|MS_NOEXEC|MS_RDONLY`
     flags and `fd=<vfd>,rootmode=<octal>,user_id=<uid>,group_id=<gid>,max_read=<n>`
     plus optional `ro`/`rw` — setting/clearing superblock `SB_RDONLY` `EROFS`
     on the mount — `default_permissions`, `allow_other`, `blksize=<n>`, and
     `subtype=<s>`, validating that `fd` names a live unmounted `/dev/fuse`
     description in the calling process and that `rootmode` matches the target
     mountpoint type, attaching a `fuse` `dstVFSMount` with `FUSE_SUPER_MAGIC`
     `0x65735546` and a distinct synthetic `st_dev` visible in `/proc/mounts`,
     `/proc/self/mounts`, and `/proc/self/mountinfo`, and queueing `FUSE_INIT`).
   - Negotiate `FUSE_INIT` at **`Major: 7, Minor: 12`** (`go-fuse/v2`'s minimum
     supported minor version and the exact threshold below `Minor >= 13` where
     `go-fuse/v2` keeps `Server.canSplice == false` even when `DisableSplice` is
     unset): this prevents `go-fuse/v2/splice` from ever touching its unexported
     process-global `splicePool` (`sync.Mutex`) or `devNullFDOnce` (`sync.Once`)
     across `ExploreTest(DPOR)` prefix replays, multi-host `World` runs, and
     run-epoch rollovers (routing both `ReadResultData` and `ReadResultFd`
     deterministically through `Pread` + `writev`), while still negotiating all
     low-32-bit `InitOut.Flags` (`CAP_ASYNC_READ`, `CAP_BIG_WRITES`,
     `CAP_FILE_OPS`, `CAP_READDIRPLUS`, `CAP_PARALLEL_DIROPS`,
     `CAP_AUTO_INVAL_DATA`, `CAP_FLOCK_LOCKS`, `CAP_POSIX_LOCKS`,
     `CAP_CACHE_SYMLINKS`), supporting `NOTIFY_INVAL_INODE` /
     `NOTIFY_INVAL_ENTRY`, and dispatching all `7.x` opcodes below.
   - Support `/dev/fuse` `read` / `write` / `writev` (`uio` scatter-gather reply
     headers + payloads used by `go-fuse/v2`), `/dev/fuse` virtual-FD `SYS_IOCTL`
     (`FUSE_DEV_IOC_BACKING_OPEN` / `FUSE_DEV_IOC_BACKING_CLOSE` returning
     `syscall.EPERM` so `go-fuse/v2` disables passthrough backing files cleanly,
     and unknown `/dev/fuse` ioctls returning `syscall.ENOTTY`), blocking dequeue
     on the bubble virtual clock, `/dev/fuse` `read` returning `syscall.ENODEV`
     upon unmount teardown (`dstMountBackend.onUnmount` / final superblock drain,
     matching Linux `fuse_dev_do_read` so `go-fuse/v2` `Server.loop` and
     `Unmount`/`Wait` terminate cleanly), `FUSE_INTERRUPT` on request
     cancellation, and `FUSE_NOTIFY_INVAL_INODE` / `FUSE_NOTIFY_INVAL_ENTRY`
     notify writes.
   - Dispatch virtual-FD `SYS_POLL`, `SYS_PPOLL`, and 32-bit `SYS_PPOLL_TIME64`
     together with `FUSE_POLL` (`opcode 40`, caching `no_poll` on `ENOSYS` and
     returning default readiness while permitting `NodeId == ^uint64(0)` in
     `FUSE_LOOKUP` for `go-fuse/v2`'s `WaitMount` `.go-fuse-epoll-hack` probe).

2. **Lock-free-upcall VFS-to-FUSE opcode translation (`<linux/fuse.h>` `7.x`):**
   - Drop `dstFS.mu` while awaiting FUSE request replies over `dstFuseConn`
     (re-validating mount/dentry liveness on resume) across unrooted `os`,
     confined `os.Root`, and raw `*at` lookups and file operations:
     - Lifecycle & superblock: `FUSE_INIT`, `FUSE_DESTROY`, `FUSE_STATFS`,
       `FUSE_FORGET` / `FUSE_BATCH_FORGET`.
     - Namespace & metadata: `FUSE_LOOKUP`, `FUSE_GETATTR`, `FUSE_STATX`
       (`opcode 52`, caching `no_statx` on `ENOSYS` and falling back to
       `FUSE_GETATTR`), `FUSE_SETATTR` (`chmod`, `chown`, `truncate`,
       `utimens`), `FUSE_READLINK`, `FUSE_SYMLINK`, `FUSE_MKNOD`, `FUSE_MKDIR`,
       `FUSE_UNLINK`, `FUSE_RMDIR`, `FUSE_RENAME` / `FUSE_RENAME2`, `FUSE_LINK`,
       `FUSE_ACCESS` (`!default_permissions` bypassing kernel `rwx` DAC on VFS
       lookups/opens and sending `FUSE_ACCESS` only for
       `access`/`faccessat*`/`chdir` while caching `no_access` on `ENOSYS`;
       `default_permissions` enforcing full `(uid, gid)` owner/group/other `rwx`
       DAC against caller `7777:7777`, directory `S_ISVTX` sticky-bit
       unlink/rename checks, and `Attr.Uid == 7777` `setattr_prepare` `EPERM`
       checks on `chmod`, `chown`, and explicit-timestamp `utimens`).
     - Open file & directory descriptions: `FUSE_OPEN`, `FUSE_CREATE`,
       `FUSE_READ`, `FUSE_WRITE`, `FUSE_FLUSH`, `FUSE_FSYNC`, `FUSE_RELEASE`,
       `FUSE_OPENDIR`, `FUSE_READDIR` / `FUSE_READDIRPLUS`, `FUSE_FSYNCDIR`,
       `FUSE_RELEASEDIR`, `FUSE_POLL`, `FUSE_LSEEK`, `FUSE_FALLOCATE`, and
       virtual-FD `SYS_COPY_FILE_RANGE` / `FUSE_COPY_FILE_RANGE` (cross-mount
       `EXDEV` and `ENOSYS` fallback respected).
     - Extended attributes & advisory locks: `FUSE_SETXATTR`, `FUSE_GETXATTR`,
       `FUSE_LISTXATTR`, `FUSE_REMOVEXATTR`, `FUSE_GETLK`, `FUSE_SETLK`,
       `FUSE_SETLKW`, and `FUSE_FLOCK` (when negotiated in `FUSE_INIT`).

3. **Synchronous `FUSE_FLUSH` vs. asynchronous `FUSE_RELEASE` / `FUSE_RELEASEDIR` and `Unmount() -> EBUSY` under DPOR:**
   - Match Linux `fs/fuse/file.c` (`fuse_flush` and `fuse_release_common`): each
     `close(2)` of an open regular-file descriptor sends `FUSE_FLUSH`
     synchronously before `close(2)` returns (directory descriptors have no
     `FUSE_FLUSH`), whereas when the **last reference to an open file or
     directory description** drops (after all duplicated FDs close and any
     `MAP_SHARED` mappings unmap), `FUSE_RELEASE` / `FUSE_RELEASEDIR` is enqueued
     asynchronously onto `dstFuseConn` while **continuing to hold an active
     reference on the owning `dstVFSMount`** until the FUSE server goroutine
     writes the `FUSE_RELEASE` reply (or the connection aborts).
   - Consequently, a user-space `f.Close()` followed immediately by
     `unix.Unmount(mp, 0)` (or `srv.Unmount()`) deterministically races the
     server's `FUSE_RELEASE` handler under `ExploreTest(DPOR)` — surfacing
     `EBUSY` retry, mount-claim retention, and GC race bugs in FUSE lifecycle
     managers (`ocifs` `ImageMount.Unmount` / `Wait`).

4. **Server `CrashProcess` / `/dev/fuse` abort (`ECONNABORTED` / `ENOTCONN`) and `LOOKUP_MOUNTPOINT` `MNT_DETACH` reaping:**
   - Match Linux `fs/fuse/dev.c` `fuse_dev_release`: when the process holding the
     last open `/dev/fuse` file description crashes (`CrashProcess`) or closes
     `/dev/fuse` without unmounting, fail requests already queued or in flight at
     abort time with `syscall.ECONNABORTED` and fail all subsequent VFS
     operations and non-terminal path traversals into that `dstVFSMount` with
     `syscall.ENOTCONN` ("transport endpoint is not connected"), while keeping
     the dead mount entry visible in `/proc/mounts`, `/proc/self/mounts`, and
     `/proc/self/mountinfo` and addressable as a terminal `LOOKUP_MOUNTPOINT`
     target of `SYS_UMOUNT2(mp, 0 | MNT_DETACH)` (until unmounted or `CrashHost`
     resets the host's ephemeral mount table).
   - Verify differential Linux conformance (re-execing the host-Linux oracle in
     a `CLONE_NEWUSER | CLONE_NEWNS` helper subprocess mapping container
     `7777:7777` to host `uid:gid` with
     `SysProcAttr.AmbientCaps = []uintptr{CAP_SYS_ADMIN}` — so `execve` retains
     only `CAP_SYS_ADMIN` for `mount`/`umount2` while clearing
     `CAP_DAC_OVERRIDE`, `CAP_DAC_READ_SEARCH`, `CAP_FOWNER`, `CAP_CHOWN`, and
     `CAP_MKNOD` — over a fresh userns-owned `tmpfs` scratch root free of
     inherited `MNT_LOCK_*` flags, matching `godst`'s unprivileged `7777:7777`
     DAC model and keeping host FUSE globals isolated vs. in-process
     `simulation.Run`) across unmodified `hanwen/go-fuse/v2` read-only, writable
     copy-up, and loopback FUSE trees, async `FUSE_RELEASE` vs. `Unmount()`
     `EBUSY` schedules under `ExploreTest(DPOR)`, and server
     `CrashProcess -> ECONNABORTED / ENOTCONN -> ReclaimDeadMounts / ReapMounts`
     (`MNT_DETACH`) recovery.
