# godst — Deterministic Simulation Testing Toolchain for Go

`godst` is upstream Go plus a deterministic simulation substrate (`testing/simulation`) **built
directly on Go's `testing/synctest` goroutine bubble** — extending `synctest`'s virtual clock and
durable-quiescence model across the runtime, compiler, and standard library so **unmodified**
concurrent and distributed Go programs execute as a **pure, reproducible function of a `uint64`
seed**, while untagged builds (`go build`, `go test`) remain **zero-deviation stock Go** suitable
for use as your daily primary `go` toolchain.

Because every simulation run *is* a `synctest` bubble, tests drive virtual time with standard
`time.Sleep` and `synctest.Wait()` while multi-node network clusters, storage engines, `mmap`
B+trees, and lock-contended services execute inside a single OS process in microseconds of
wall-clock time — with every failure replayable down to the exact goroutine switch, packet drop,
clock skew, or power-loss page tear.

## Capabilities at a Glance

- **Zero-deviation primary toolchain:** Untagged compilations produce identical runtime/stdlib type
  shapes and instruction-identical `.text` code to stock upstream Go (enforced across releases on
  `amd64` and `arm64`). Simulation hooks compile in only under `-tags dst` and stay inert outside
  `simulation.Run`.
- **Load-immune causality & seeded scheduling:** Application-observable randomness (`select` case
  polling, value-keyed map iteration, `math/rand`, `math/rand/v2`, `hash/maphash`, `crypto/rand`)
  derives from a per-goroutine splitmix64 RNG tree (`g.dstrand`) isolated from OS thread (`M`)
  churn, while goroutine scheduling draws from a dedicated per-bubble scheduler stream
  (`dstSchedRand`) and `sync.Mutex` starvation handoffs flip deterministically on contention depth
  (lost-wakeup count `> 64`).
- **Virtual time & per-host clocks:** Built atop `testing/synctest` virtual time (`0ns` non-blocking
  execution, advancing chronologically at durable quiescence) extended with per-host static/seeded
  clock skew, crystal drift, and mid-run NTP steps.
- **In-memory TCP & UDP network + link faults:** Per-host loopback and routable `10.0.0.<id>`
  full-mesh TCP and UDP (`Listen`, `Dial`, `ListenPacket`, `ListenUDP`, `DialUDP`, `SO_REUSEPORT`,
  TCP backpressure, half-close, keepalive, `TCP_USER_TIMEOUT`) with configurable latency, jitter,
  bandwidth caps, UDP packet loss/duplication/reorder, network partitions, and connection resets.
- **Crash-faithful storage, `mmap` & process isolation:** Per-host 4 KiB page-cache filesystems
  (`os`, `os.Root`), `MAP_SHARED` file and `MAP_PRIVATE | MAP_ANON` anonymous `mmap` (`PROT_NONE`
  and `MADV_DONTNEED` included), `flock` & OFD byte-range locks, shared `futex`, per-`(host, boot)`
  PID spaces (`/proc/<pid>/stat`, `boot_id`), deterministic STW garbage collection with bubble-owned
  finalizer/`AddCleanup` drain, and power-loss durability tears (`CrashHost` + `CrashTear`,
  `fsyncgate`, `ENOSPC`, platter bit-rot).
- **Systematic schedule exploration (DPOR + `-race`):** Random and `PCT` strategies plus
  compiler-assisted shared-memory-access preemption driving stateless **Dynamic Partial-Order
  Reduction (`DPOR`)** (`ExploreTest` → pinned `Replay`) paired with Go's `-race` detector as a
  happens-before data-race oracle.
- **Fail-closed interception fences & Linux conformance:** Unmodeled host escapes fail closed
  deterministically inside simulation bubbles (returning `"unsupported under deterministic
  simulation"` errors on `os/exec`, `os.StartProcess`, `syscall.ForkExec`, and `os.Executable` or
  `EBADF` on raw host-fd `close`, and panicking on errorless/raw surfaces like `cgo`, `os/signal`,
  `(*os.File).Fd()` on simulated pipes or `InheritFile` capabilities, ungranted host `*os.File` I/O,
  and unmodeled raw `syscall` traps), while `testing/simulation/conformance` continuously diffs
  modeled pipes, TCP, UDP, `os`, and `os.Root` against the real Linux kernel.

## Build Modes

`testing/simulation` exports the **identical public API** in untagged and `-tags dst` builds, so
simulation tests compile cleanly in every mode without requiring `//go:build dst` headers.

| Command | Behavior | Typical Use |
| --- | --- | --- |
| `go build ./...` / `go test ./...` | **Stock upstream Go.** All runtime/stdlib DST hooks compile out completely. Calling `simulation.Run` / `Test` / `World` / `Explore` / `Replay` panics naming `-tags dst`. | Production builds, standard unit tests, benchmarks. |
| `go test -tags dst ./...` | **Deterministic simulation enabled** (Linux on `amd64`, `arm64`, `386`, `arm`, `ppc64`, `ppc64le`, `riscv64`, `s390x`). Virtual clocks, deterministic scheduler, simulated TCP/UDP/FS/identity, and fault injection active inside simulation runs. | Pinned-seed regression gates (`Test`, `WorldTest`) and multi-seed `Random`/`PCT` sweeps. |
| `go test -tags dst -race ./...` | **Simulation + `-race` oracle + access-level DPOR.** Preserves same-seed determinism while checking happens-before races and enabling memory-access yield points for `ExploreTest` / `Replay`. | Race-checked simulation gates and systematic `DPOR` exploration. |

## Quick Install

Prebuilt Linux `amd64` and `arm64` release archives are published on
[GitHub Releases](https://github.com/greatliontech/godst/releases) (tags follow `goX.Y.Z-dst.N`,
valid `cmd/go` toolchain versions under `GOTOOLCHAIN=local`).

To build, validate, and install from source (requires `task` and a Go bootstrap toolchain):

```sh
task install
```

This installs the packaged distribution under `~/.local/godst/<version>` (symlinked at
`~/.local/godst/current`), writes a `~/.local/bin/go` launcher with `GOTOOLCHAIN=local` baked in
and ambient `GOROOT` cleared, and symlinks `~/.local/bin/gofmt`. When invoking an unpacked tarball
directly, pin both `GOROOT=/path/to/godst` and `GOTOOLCHAIN=local`.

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

- **[Architecture Overview (`docs/architecture.md`)](docs/architecture.md)** — How `godst` works:
  how `testing/simulation` extends the `testing/synctest` bubble across the runtime, compiler, and
  OS surfaces, the zero-deviation toolchain contract, the per-goroutine RNG tree, access-granularity
  DPOR, multi-host kernel/network modeling, differential Linux conformance, and mechanical upstream
  Go porting.
- **[User Manual & Complete API Reference (`docs/README.md`)](docs/README.md)** — Installation,
  canonical test patterns (`TestWith`, `WorldTest`, `ExploreTest` + `Replay`), virtual-time control,
  full `testing/simulation` API reference, modeled syscall matrix, and determinism rules.
- **[Normative Subsystem Specifications (`docs/dst/`)](docs/dst/)** — Governing invariants and
  mechanism contracts:
  - [`docs/dst/design.md`](docs/dst/design.md) — Top-tier soundness/inertness contracts, runtime hooks, I/O models, and interception fences.
  - [`docs/dst/exploration.md`](docs/dst/exploration.md) — `Random` / `PCT` scheduling strategies and memory-access DPOR + `-race` oracle.
  - [`docs/dst/faults.md`](docs/dst/faults.md) — `Universe` / `Host` / `Process` distributed isolation model and fault injection axes.
  - [`docs/dst/gc.md`](docs/dst/gc.md) — Deterministic stop-the-world GC and bubble-owned finalizer/cleanup drain.
  - [`docs/dst/releases.md`](docs/dst/releases.md) — Upstream `golang/go` tag porting, release verification, and versioning.

## License & Upstream Attribution

`godst` tracks official release tags of [The Go Programming Language](https://go.googlesource.com/go)
(`https://github.com/golang/go`) and is distributed under upstream Go's **BSD-3-Clause** license —
see [`LICENSE`](LICENSE) and [`PATENTS`](PATENTS).
