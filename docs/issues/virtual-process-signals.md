# Deterministic virtual process signals (`os/signal`, `SignalProcess`, and `syscall.Kill(pid, sig)`)

**Lands:** chunk 18 of [../plans/dst-20-posix-vfs.md](../plans/dst-20-posix-vfs.md).
This chunk lands ahead of L4 fault orchestration so graceful-termination signals
compose with future `Options.Faults` and `FaultPolicy` timelines alongside
`CrashProcess` and `CrashHost`.

## Context

`godst` currently fences all `os/signal` operations (`Notify`, `NotifyContext`,
`Stop`, `Ignore`, `Reset`, `Ignored`) and non-zero `syscall.Kill(pid, sig)` calls
inside simulation bubbles (`docs/dst/design.md`, "The interception boundary"),
because subscribing to real OS signals exposes the bubble to unseeded wall-clock
events and mutates process-global host signal dispositions via `rt_sigaction`.

Consequently, `godst` tests abrupt `SIGKILL` (`CrashProcess`) and power loss
(`CrashHost`), but cannot test graceful `SIGTERM` / `SIGINT` server drain,
leader step-down on shutdown, WAL checkpoint-on-exit, `SIGHUP` configuration
reload, or Kubernetes-style `SIGTERM → grace window → SIGKILL/CrashHost` races
against in-flight client traffic.

## Scope

1. **Per-`(host, procSlot)` virtual signal tables (`src/os/signal/`, `src/runtime/`):**
   - Route in-bubble `signal.Notify`, `NotifyContext`, `Stop`, `Ignore`, `Reset`,
     and `Ignored` exclusively to a simulated per-process-invocation signal table
     keyed by `(g.dstHost, g.dstProcSlot)` — issuing **zero** host `rt_sigaction`
     syscalls and leaving non-bubble harness signal handling untouched.
   - Automatically tear down a process invocation's signal registrations and
     `NotifyContext` watchers on normal `Process` exit, `CrashProcess`, or
     `CrashHost`.
2. **Deterministic signal injection (`simulation.SignalProcess` and `syscall.Kill` / `SYS_KILL`):**
   - Add `simulation.SignalProcess(host, proc string, sig syscall.Signal)` (with
     fail-loud victim validation matching `CrashProcess`) and unfence in-bubble
     `syscall.Kill(pid, sig)` plus raw `SYS_KILL` / `SYS_TGKILL` scoped to the
     caller's `(host, boot, PIDNamespace)` (`ESRCH` across hosts, reboots, or
     sibling PID namespaces — noting `golang.org/x/sys/unix.Kill` is a `//sysnb`
     wrapper entering `RawSyscall`, so raw signal interception must operate via
     a `//go:nosplit`-safe `RawSyscall` hook alongside `Syscall`).
   - Model standard POSIX/Go delivery semantics for catchable signals (`SIGTERM`,
     `SIGINT`, `SIGHUP`, `SIGUSR1`, `SIGUSR2`, `SIGQUIT`):
     - If one or more `signal.Notify` channels subscribe to `sig`, perform Go
       `os/signal`'s non-blocking send (`select { case c <- sig: default: }`) in
       deterministic registration order and record an off-heap causal-timeline
       event.
     - If `sig` is explicitly `Ignore`d, drop it as a deterministic no-op.
     - If `sig` is neither subscribed nor ignored (default disposition `SIG_DFL`
       for terminating signals `SIGTERM`/`SIGINT`/`SIGHUP`/`SIGQUIT`), terminate
       the target process invocation via process-crash teardown (`SIGUSR1` /
       `SIGUSR2` terminate by default per Linux `signal(7)`).
     - `SIGKILL` is uncaught/unignorable and always executes immediate
       `CrashProcess` teardown.

## References

- [../dst/design.md](../dst/design.md) — "Deterministic process identity" (`syscall.Kill(pid, 0)` and `PIDNamespace`) and "The interception boundary" ("Signals").
- [../dst/faults.md](../dst/faults.md) — "Crash / restart faults" (`CrashProcess` teardown substrate).
