# Remaining L3 fault axes: `OOM`, `Straggle`, `Pause*` virtual-time freeze, stream short-reads, and storage gray failures

**Lands:** pending feature — `godst` L3 fault-primitives completion track (lands
ahead of [declarative-faults-and-policy-exploration.md](declarative-faults-and-policy-exploration.md)
so L4's declarative `Fault` / `FaultPolicy` algebra and shrinker cover the
complete L3 fault vocabulary in one `api/go1-godst.txt` addition).

## Context

`godst` has landed most L3 distributed fault axes (network partitions, link
latency/jitter/bandwidth/UDP datagram faults, TCP resets, disk `EIO` /
`fsyncgate` / `ENOSPC` / constant `SlowDisk` / `CorruptFile` bit-rot,
`CrashProcess`, `CrashHost` + `CrashTear`, clock skew/drift/steps, and inline
`Sometimes`). Completing the remaining L3 fault primitives before freezing L4
orchestration closes five real-world degrees of freedom:

1. **`OOM` and `Straggle` (`docs/dst/faults.md`):** Allocation-budget-triggered
   process death and runnable-priority degradation are already specified in
   `faults.md` over landed per-process allocation counters (`dstProcAllocBytes`)
   and `dstSchedSelect`.
2. **Virtual-time process/host freeze (`PauseProcess` / `PauseHost`):** Under
   `godst`'s `0ns`-execution virtual clock, `Straggle` only reorders
   *simultaneously runnable* goroutines — once peers park on timers or I/O, a
   straggled process becomes the sole runnable candidate and executes in `0ns`
   of virtual time, so its leases and timeouts never expire mid-step. Real VM
   live-migration freezes, major page-fault stalls, and multi-second GC STW
   pauses freeze a live process across real virtual-time advancement `[t, t+d]`
   while peers elect a new leader, then resume the stale leader at `t+d` with
   open sockets, memory, and local state intact.
3. **Stream read-boundary fragmentation (`ShortRead`):** `0ns` execution
   frequently coalesces buffered writes so `Read(buf)` returns whole application
   frames, masking missing-`io.ReadFull` framing bugs noted in
   `docs/dst/design.md` ("a future read-boundary exploration axis splits reads
   deliberately").
4. **Storage tail-latency spikes & spontaneous clean-page eviction:** `SlowDisk`
   currently injects a constant per-op delay rather than tail-latency spikes
   (where a single `fsync` stalls 200ms while election timers advance), and
   live background scrubbers need spontaneous clean page-cache eviction (complementing
   explicit `posix_fadvise(FADV_DONTNEED)`) to surface `CorruptFile` platter
   bit-rot without requiring a `CrashHost` reboot.

## Scope

1. **Allocation-triggered `OOM` kill (`OOM` / process allocation budget):**
   - Trigger an organic `CrashProcess` self-crash when a simulated `(host, proc)`
     crosses a configured cumulative (or per-invocation) byte allocation budget
     in `dstProcAllocBytes` (above the sub-observable allocator noise band,
     `DST-MEMALLOC-DET`).
2. **Scheduling straggler (`StraggleProcess` / `StraggleHost` + `Unstraggle*`):**
   - Pin a victim `(host, proc)`'s or `host`'s runnable goroutines to a floor
     priority at `dstSchedSelect` (`DST-SCHED-1` sound: reorders only already-runnable
     goroutines).
3. **Virtual-time process/host freeze (`PauseProcess(host, proc, d)` / `PauseHost(host, d)`):**
   - Park all goroutines belonging to the victim `(host, proc)` or `host` across
     a universe base-virtual-time barrier `[now, now + d]` without closing open
     FDs/sockets, releasing locks, or discarding memory, allowing virtual timers,
     peer elections, and network/retransmit horizons to advance across the pause
     before the victim's goroutines become runnable again at `now + d` (unless
     killed earlier by `CrashProcess` / `CrashHost`).
4. **Stream read-boundary fragmentation (`ReadSplit` / `ShortRead` policy):**
   - When enabled on `Options` / `NetworkConfig`, draw seeded `1..avail` read
     chunk boundaries from stream-isolated `dstFaultRand` on `dstWireEnd` (TCP)
     and `dstPipeEnd` (pipes), preserving FIFO byte order (`DST-NET-FIFO`) and
     `PIPE_BUF` write atomicity while exercising partial-read framing paths.
5. **Storage tail-latency jitter & clean page-cache eviction (`EvictCache`):**
   - Extend per-host `SlowDisk` policy with seeded `[0, jitter)` virtual delay
     draws from `dstFaultRand` (mirroring `LinkConfig.Jitter`).
   - Add `EvictCache(host)` (and per-file form) evicting clean synced 4 KiB
     pages so any pending `CorruptFile` platter bit-rot (`node.rot`) reloads
     into live `node.data` without requiring a `CrashHost` reboot, while leaving
     dirty unsynced pages untouched (`DST-FAULT-SOUND`).

## References

- [../dst/faults.md](../dst/faults.md) — "Per-process identity and memory accounting" (`DST-MEMALLOC-DET`), "Crash / restart faults" ("OOM"), "Scheduling faults" ("Straggler"), and "Disk faults" (`CorruptFile`, `SlowDisk`).
- [../dst/design.md](../dst/design.md) — "In-memory deterministic network" (read-boundary splitting note).
- [declarative-faults-and-policy-exploration.md](declarative-faults-and-policy-exploration.md) — L4 declarative `Fault` and `FaultPolicy` consumer of the complete L3 vocabulary.
