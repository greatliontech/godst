# Simulated local IPC: Unix domain sockets (`unix` / `unixpacket` / `unixgram`), named FIFO (`S_IFIFO`) stream I/O, and pipe virtual FDs

**Lands:** pending feature — `godst` local-IPC track (follows the POSIX VFS
expansion introducing per-host VFS `S_IFSOCK` and `S_IFIFO` metadata inodes,
symlink-resolving `namei` path lookup, and raw virtual-FD dispatch; zero changes
to `testing/simulation`'s exported API).

## Context

`godst` currently models anonymous `os.Pipe()` streams (`src/os/dst_pipe.go`),
while fencing `"unix"`, `"unixgram"`, and `"unixpacket"` in `src/net/` and
fencing `(*os.File).Fd()` on simulated pipes as well as raw `SYS_PIPE` /
`SYS_PIPE2`; once the POSIX VFS track introduces `S_IFIFO` and `S_IFSOCK`
metadata nodes, FIFO data-stream opens and `AF_UNIX` socket binds remain to be
wired onto those inodes. Supporting full host-local IPC over VFS socket and FIFO
inodes unblocks `AF_UNIX` daemon/systemd-notify workloads (`"unixgram"`
`NOTIFY_SOCKET` in `spinedns`, `"unix"`/`"unixpacket"` local control planes in
`mycelium`), unifies pipe descriptors with the `[2^30, 2^30+2^20)` virtual-FD
table (retiring `pipe-fd-fenced` from `testing/simulation/conformance`), and
requires zero changes to `api/go1-godst.txt`.

## Scope

1. **Per-host VFS `AF_UNIX` sockets (`"unix"`, `"unixpacket"`, `"unixgram"` in `src/net/` + `src/os/`):**
   - Binding a `"unix"` (`SOCK_STREAM`), `"unixpacket"` (`SOCK_SEQPACKET`), or
     `"unixgram"` (`SOCK_DGRAM`) listener/endpoint creates or binds an
     `fs.ModeSocket` (`S_IFSOCK`) entry in the calling goroutine's host VFS tree
     (honoring intermediate symlink traversal, DAC, `cwd`, and Linux `sun_path`
     `108`-byte bounds), failing with `syscall.EADDRINUSE` if the path already
     exists.
   - Closing a listener/bound endpoint stops accepting dials/datagrams
     (`ECONNREFUSED` on stale socket inodes) while matching `net.UnixListener`'s
     unlink-on-close semantics, and `os.Remove` unlinks the VFS entry without
     severing already-established connections.
   - On `CrashHost`, unsynced `S_IFSOCK` directory entries revert with parent
     directory durability, while durable `S_IFSOCK` entries survive as dead
     socket files (`ECONNREFUSED` until `os.Remove` + re-bind).
2. **`AF_UNIX` transport and host-local isolation:**
   - Reuse `dstWireEnd` for `"unix"` byte streams, preserve message/record
     boundaries and `EMSGSIZE` / bounded receive queues for `"unixpacket"` and
     `"unixgram"` (`DialUnix`, `ListenUnix`, `ListenUnixgram`), and enforce
     strict host-local isolation (`DST-NODE-ISOLATION`, unaffected by inter-host
     `Partition` or `IsolateHost`).
3. **Named FIFO (`S_IFIFO`) stream I/O and pipe virtual FDs (`src/os/` + `src/syscall/`):**
   - Wire non-`O_PATH` opens of `S_IFIFO` VFS nodes onto a per-inode host-local
     `dstPipe` buffer implementing POSIX reader/writer open rendezvous (blocking
     `O_RDONLY` until a writer opens and `O_WRONLY` until a reader opens on the
     bubble virtual clock; `O_RDONLY|O_NONBLOCK` succeeding immediately;
     `O_WRONLY|O_NONBLOCK` with no reader returning `syscall.ENXIO`; `O_RDWR`
     succeeding without blocking per Linux), resetting buffered in-flight FIFO
     bytes on `CrashHost` while synced `S_IFIFO` dirents survive.
   - Mint virtual FDs in `[2^30, 2^30+2^20)` for `*dstPipeEnd` handles on
     `(*os.File).Fd()` and intercept `syscall.Pipe`/`syscall.Pipe2` as well as
     raw `SYS_PIPE`/`SYS_PIPE2` (`O_CLOEXEC`, `O_NONBLOCK` — noting both
     `syscall.pipe2` and `golang.org/x/sys/unix.Pipe2` are `//sysnb` wrappers
     entering `RawSyscall` rather than `Syscall`, so interception must respect
     the `RawSyscall` `//go:nosplit` / named-wrapper boundary), retiring
     `pipe-fd-fenced` from `conformance`.
