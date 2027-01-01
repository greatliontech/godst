# godst: Deterministic Simulation Testing Toolchain for Go

`godst` is upstream Go plus a deterministic simulation substrate (`testing/simulation`) **built
directly on Go's `testing/synctest` goroutine bubble**. It extends `synctest`'s virtual clock and
durable-quiescence model across the runtime, compiler, and standard library so **unmodified**
concurrent and distributed Go programs execute as a **pure, reproducible function of a `uint64`
seed**, while untagged builds (`go build`, `go test`) remain **zero-deviation stock Go** suitable
for use as your daily primary `go` toolchain.

Because every simulation run *is* a `synctest` bubble, tests drive virtual time with standard
`time.Sleep` and `synctest.Wait()` while multi-node network clusters, storage engines, `mmap`
B+trees, and lock-contended services execute inside a single OS process in microseconds of
wall-clock time. Every failure replays down to the exact goroutine switch, packet drop, clock skew,
or power-loss page tear.

## Capabilities at a Glance

- **Zero-deviation primary toolchain:** Untagged compilations produce identical runtime and stdlib
  type shapes and instruction-identical `.text` code to stock upstream Go, verified across releases
  on `amd64` and `arm64`. Simulation hooks compile in only under `-tags dst` and stay inert outside
  `simulation.Run`.
- **Load-immune causality & seeded scheduling:** Application-observable randomness across `select`
  case polling, value-keyed map iteration, `math/rand`, `math/rand/v2`, `hash/maphash`, and
  `crypto/rand` derives from a per-goroutine splitmix64 RNG tree (`g.dstrand`) isolated from OS
  thread (`M`) churn. Goroutine scheduling draws from a dedicated per-bubble scheduler stream
  (`dstSchedRand`), and `sync.Mutex` starvation handoffs flip deterministically on contention depth
  when lost wakeups exceed 64.
- **Virtual time & per-host clocks:** Built atop `testing/synctest` virtual time with `0ns`
  non-blocking execution that advances chronologically at durable quiescence, extended with
  per-host static or seeded clock skew, crystal drift, and mid-run NTP steps.
- **In-memory TCP & UDP network + link faults:** Per-host loopback and routable `10.0.0.<id>`
  full-mesh TCP and UDP supporting `Listen`, `Dial`, `ListenPacket`, `ListenUDP`, `DialUDP`,
  `SO_REUSEPORT`, TCP backpressure, half-close, keepalive, and `TCP_USER_TIMEOUT`, with
  configurable latency, jitter, bandwidth caps, UDP packet loss/duplication/reorder, network
  partitions, and connection resets.
- **Crash-faithful VFS, mounts, virtual FDs, `mmap` & process isolation:** Per-host 4 KiB
  page-cache VFS (`os`, `os.Root`) modeling owner `rwx` permissions, `Chown*`, populated
  `*syscall.Stat_t`, symlinks, `xattrs`, `MKNOD`/`MKNODAT` special nodes with named FIFO
  (`S_IFIFO`) stream I/O, and per-`(host, boot)` mount trees supporting `tmpfs`, `MS_BIND`/`MS_REC`,
  `MS_REMOUNT`, and `/proc/self/mountinfo`. Processes own isolated virtual FD tables in
  `[2^30, 2^30+2^20)` over refcounted open descriptions across VFS files, `/proc` handles,
  anonymous pipes (`os.Pipe`, `syscall.Pipe`, `syscall.Pipe2`), and named FIFOs, supporting
  `OPENAT`/`OPENAT2`/`O_PATH`, `os.NewFile`, `(*os.File).Fd()`, `SyscallConn()`, `DUP*`, `fcntl`,
  `/proc/self/fd`, raw virtual-FD data and vectored I/O covering `read*`, `write*`, `pread*`,
  `pwrite*`, `getdents64`, `lseek`/`_llseek`, `*truncate*`, and `fadvise64*`, and virtual-`dirfd` `*at` metadata
  and namespace traps covering `*stat*`/`statx`, `faccessat*`, `fchdir`/`getcwd`, `fchmodat*`,
  `utimensat*`, `fchownat*`, `link*`, `symlink*`, `readlink*`, `rename*`, `unlink*`/`rmdir`, and
  `mkdir*`, alongside `MAP_SHARED` file and `MAP_PRIVATE | MAP_ANON` anonymous `mmap` (`PROT_NONE`,
  `MADV_DONTNEED`), `flock` and OFD locks, shared `futex`, per-`(host, boot)` PID
  spaces, and deterministic STW GC with bubble-owned finalizer/`AddCleanup` drain. Storage faults
  cover power-loss tears (`CrashHost` + `CrashTear`), `fsyncgate` drops, `ENOSPC` quotas, and
  platter bit-rot reloaded on reboot or clean `FADV_DONTNEED`.
- **Systematic schedule exploration (DPOR + `-race`):** Random and `PCT` strategies plus
  compiler-assisted shared-memory-access preemption driving stateless **Dynamic Partial-Order
  Reduction (`DPOR`)** from `ExploreTest` discovery to pinned `Replay`, paired with Go's `-race`
  detector as a happens-before data-race oracle.
- **Fail-closed interception fences & Linux conformance:** Unmodeled host escapes fail closed
  deterministically inside simulation bubbles. Error-returning calls such as `os/exec`,
  `os.StartProcess`, `syscall.ForkExec`, `os.Executable`, and `(*os.File).SyscallConn()` on
  `InheritFile` capabilities return `"unsupported under deterministic simulation"` errors, and raw
  host-fd `close` returns `EBADF`. Errorless or raw trap surfaces panic loudly, including `cgo`,
  `os/signal`, `(*os.File).Fd()` on `InheritFile` capabilities, ungranted host `*os.File` I/O, and
  unmodeled raw `syscall` traps. Meanwhile, `testing/simulation/conformance` continuously diffs
  modeled pipes, named FIFOs, TCP, UDP, `os` VFS, and `os.Root` against the real Linux kernel.

## Build Modes

`testing/simulation` exports the **identical public API** in untagged and `-tags dst` builds, so
simulation tests compile cleanly in every mode without requiring `//go:build dst` headers.

| Command | Behavior | Typical Use |
| --- | --- | --- |
| `go build ./...` / `go test ./...` | **Stock upstream Go.** All runtime/stdlib DST hooks compile out completely. Calling `simulation.Run` / `Test` / `World` / `Explore` / `Replay` panics naming `-tags dst`. | Production builds, standard unit tests, benchmarks. |
| `go test -tags dst ./...` | **Deterministic simulation enabled** on Linux across `amd64`, `arm64`, `386`, `arm`, `ppc64`, `ppc64le`, `riscv64`, and `s390x`. Virtual clocks, deterministic scheduler, simulated TCP/UDP/VFS/identity, and fault injection active inside simulation runs. | Pinned-seed regression gates (`Test`, `WorldTest`) and multi-seed `Random`/`PCT` sweeps. |
| `go test -tags dst -race ./...` | **Simulation + `-race` oracle + access-level DPOR.** Preserves same-seed determinism while checking happens-before races and enabling memory-access yield points for `ExploreTest` / `Replay`. | Race-checked simulation gates and systematic `DPOR` exploration. |

## Quick Install

Prebuilt Linux `amd64` and `arm64` release archives are published on
[GitHub Releases](https://github.com/greatliontech/godst/releases). Release tags follow
`goX.Y.Z-dst.N`, which `cmd/go` recognizes as valid toolchain versions under `GOTOOLCHAIN=local`.

To build, validate, and install from source using `task` and a Go bootstrap toolchain:

```sh
task install
```

This installs the packaged distribution under `~/.local/godst/<version>`, updates the
`~/.local/godst/current` symlink, writes a `~/.local/bin/go` launcher with `GOTOOLCHAIN=local`
baked in and ambient `GOROOT` cleared, and symlinks `~/.local/bin/gofmt`. When invoking an unpacked
tarball directly, pin both `GOROOT=/path/to/godst` and `GOTOOLCHAIN=local`.

## Taste Example: Power-Loss WAL Recovery

Unmodified `os` file and directory durability calls execute against the simulated host's page cache
and torn-writeback platter:

```go
func TestWALPowerLoss(t *testing.T) {
	opts := simulation.Options{CrashTear: true} // explore torn/unsynced page & dirent writeback
	for seed := uint64(1); seed <= 64; seed++ {
		simulation.TestWith(t, seed, opts, func(t *testing.T) {
			ready := make(chan struct{})
			simulation.Host("db", func() {
				go simulation.Process("writer", func() {
					f, _ := os.OpenFile("/wal.log", os.O_CREATE|os.O_RDWR, 0o644)
					_, _ = f.Write([]byte("committed\n"))
					_ = f.Sync()
					dir, _ := os.Open("/") // make the "/wal.log" directory entry durable too
					_ = dir.Sync()
					_ = dir.Close()
					_, _ = f.Write([]byte("unsynced-tail\n")) // may tear or vanish
					close(ready)
					select {}
				})
			})

			<-ready
			simulation.CrashHost("db") // abrupt power loss: no defers run, page cache tears

			snap, err := fs.ReadFile(simulation.HostFS("db"), "wal.log")
			if err != nil || !bytes.HasPrefix(snap, []byte("committed\n")) {
				t.Fatalf("seed %d: durable prefix lost: %q (err=%v)", seed, snap, err)
			}
		})
	}
}
```

## Documentation

- **[Architecture Overview (`docs/architecture.md`)](docs/architecture.md):** How `godst` works,
  covering how `testing/simulation` extends the `testing/synctest` bubble across the runtime,
  compiler, and OS surfaces, zero-deviation toolchain parity, the per-goroutine RNG tree,
  access-granularity DPOR, multi-host kernel and network modeling, differential Linux conformance,
  and mechanical upstream Go porting.
- **[User Manual & Complete API Reference (`docs/README.md`)](docs/README.md):** Installation,
  canonical test patterns covering `TestWith`, `WorldTest`, and `ExploreTest` with `Replay`,
  virtual-time control, full `testing/simulation` API reference, modeled syscall matrix, and
  determinism rules.

## License & Upstream Attribution

`godst` tracks official release tags of [The Go Programming Language](https://go.googlesource.com/go)
(`https://github.com/golang/go`) and is distributed under upstream Go's **BSD-3-Clause** license.
See [`LICENSE`](LICENSE) and [`PATENTS`](PATENTS).
