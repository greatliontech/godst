// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	crand "crypto/rand"
	"errors"
	"io/fs"
	"math/rand/v2"
	"os"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
)

type nameiOutcome struct {
	ok          bool
	name        string
	isDir       bool
	op          string
	errPath     string
	errno       syscall.Errno
	escapes     bool
	unsupported bool
	closed      bool
	untyped     bool
}

func classifyNameiResult(fi os.FileInfo, err error) nameiOutcome {
	if err == nil {
		var out nameiOutcome
		out.ok = true
		if fi != nil {
			out.name = fi.Name()
			out.isDir = fi.IsDir()
		}
		return out
	}
	var out nameiOutcome
	var pe *os.PathError
	if errors.As(err, &pe) {
		out.op = pe.Op
		out.errPath = pe.Path
	}
	switch {
	case errors.As(err, &out.errno):
	case errors.Is(err, os.ErrPathEscapes):
		out.escapes = true
	case errors.Is(err, os.DSTErrUnsupportedFS):
		out.unsupported = true
	case errors.Is(err, os.ErrClosed):
		out.closed = true
	default:
		out.untyped = true
	}
	return out
}

// TestDSTNameiRootRestartStepBoundsConformsToHost verifies doInRoot's
// step/restart limits (steps > 255 && restarts > 8 -> ENAMETOOLONG) and
// multi-dotdot prefix rewrites differentially against the host Linux os.Root
// implementation across both read-only lookups and MkdirAll.
func TestDSTNameiRootRestartStepBoundsConformsToHost(t *testing.T) {
	chain35 := strings.TrimSuffix(strings.Repeat("d/", 35), "/")
	pop35 := strings.TrimSuffix(strings.Repeat("../", 35), "/")
	manyStepsEightRestarts := strings.Repeat(chain35+"/"+pop35+"/", 8) + "leaf"
	manyRestartsFewSteps := strings.Repeat("d/../", 10) + "leaf"

	chain27 := strings.TrimSuffix(strings.Repeat("d/", 27), "/")
	pop27 := strings.TrimSuffix(strings.Repeat("../", 27), "/")
	nineRestarts252Steps := strings.Repeat(chain27+"/"+pop27+"/", 9)
	exact255StepsNineRestarts := nineRestarts252Steps + "d/d/leaf"
	exact256StepsNineRestarts := nineRestarts252Steps + "d/d/d/leaf"

	chain18 := strings.TrimSuffix(strings.Repeat("d/", 18), "/")
	pop18 := strings.TrimSuffix(strings.Repeat("../", 18), "/")
	exceedBoth := strings.Repeat(chain18+"/"+pop18+"/", 16) + "leaf"

	cases := []struct {
		label       string
		relPath     string
		mkdir       bool
		wantOK      bool
		wantErrno   syscall.Errno
		wantEscapes bool
	}{
		{"many-steps-8-restarts-stat", manyStepsEightRestarts, false, true, 0, false},
		{"10-restarts-few-steps-stat", manyRestartsFewSteps, false, true, 0, false},
		{"exact-255-steps-9-restarts-stat", exact255StepsNineRestarts, false, true, 0, false},
		{"exact-256-steps-9-restarts-stat", exact256StepsNineRestarts, false, false, syscall.ENAMETOOLONG, false},
		{"exact-255-steps-9-restarts-mkdirall", nineRestarts252Steps + "d/d/mk255", true, true, 0, false},
		{"exact-256-steps-9-restarts-mkdirall", nineRestarts252Steps + "d/d/d/mk256", true, false, syscall.ENAMETOOLONG, false},
		{"exceed-both-stat", exceedBoth, false, false, syscall.ENAMETOOLONG, false},
		{"exceed-both-mkdirall", exceedBoth + "_mk", true, false, syscall.ENAMETOOLONG, false},
		{"collapse-all-to-root-dot", chain35 + "/" + pop35, false, true, 0, false},
		{"escape-after-deep-chain", chain18 + "/" + pop35, false, false, 0, true},
		{"escape-after-deep-chain-mkdirall", chain18 + "/" + pop35 + "/mk", true, false, 0, true},
	}

	eval := func() []nameiOutcome {
		base, err := os.MkdirTemp("", "namei-bounds")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(base)
		if err := os.MkdirAll(base+"/"+chain35, 0o755); err != nil {
			panic(err)
		}
		if err := os.WriteFile(base+"/leaf", []byte("ok"), 0o644); err != nil {
			panic(err)
		}
		if err := os.WriteFile(base+"/d/d/leaf", []byte("ok2"), 0o644); err != nil {
			panic(err)
		}
		r, err := os.OpenRoot(base)
		if err != nil {
			panic(err)
		}
		defer r.Close()
		out := make([]nameiOutcome, len(cases))
		for i, tc := range cases {
			var (
				fi    os.FileInfo
				opErr error
			)
			if tc.mkdir {
				opErr = r.MkdirAll(tc.relPath, 0o755)
			} else {
				fi, opErr = r.Stat(tc.relPath)
			}
			out[i] = classifyNameiResult(fi, opErr)
		}
		return out
	}

	host := eval()
	var sim []nameiOutcome
	simulation.Run(1, func() {
		sim = eval()
	})
	for i, tc := range cases {
		if host[i] != sim[i] {
			t.Errorf("%s: host=%+v, sim=%+v", tc.label, host[i], sim[i])
		}
		if host[i].ok != tc.wantOK || host[i].errno != tc.wantErrno || host[i].escapes != tc.wantEscapes || host[i].untyped {
			t.Errorf("%s: unexpected outcome %+v (want ok=%v errno=%v escapes=%v)",
				tc.label, host[i], tc.wantOK, tc.wantErrno, tc.wantEscapes)
		}
	}
}

// TestDSTNameiCrossSurfaceEquivalence builds a seeded multi-level tree and
// verifies that unrooted os lookups (absolute and cwd-relative), confined
// os.Root lookups, white-box HostFS lookups, and FailFile per-file fault
// targeting all resolve identical inodes and agree differentially with the
// Linux host across all structured outcome fields.
func TestDSTNameiCrossSurfaceEquivalence(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5eed_cafe, 0x1234_5678))
	var generated []string
	atoms := []string{"a", "a/b", "f", "a/g", "missing", ".", ".."}
	for range 120 {
		n := 1 + rng.IntN(5)
		parts := make([]string, n)
		for j := range n {
			parts[j] = atoms[rng.IntN(len(atoms))]
		}
		p := strings.Join(parts, "/")
		if rng.IntN(3) == 0 {
			p += "/"
		}
		generated = append(generated, p)
	}

	evalTree := func(base string) ([]nameiOutcome, []nameiOutcome, nameiOutcome, nameiOutcome) {
		if err := os.MkdirAll(base+"/a/b", 0o755); err != nil {
			panic(err)
		}
		if err := os.WriteFile(base+"/f", []byte("root-f"), 0o644); err != nil {
			panic(err)
		}
		if err := os.WriteFile(base+"/a/g", []byte("nested-g"), 0o644); err != nil {
			panic(err)
		}
		r, err := os.OpenRoot(base)
		if err != nil {
			panic(err)
		}
		defer r.Close()

		unrootedOut := make([]nameiOutcome, len(generated))
		rootedOut := make([]nameiOutcome, len(generated))
		for i, rel := range generated {
			abs := base + "/" + rel
			fi, uErr := os.Stat(abs)
			unrootedOut[i] = classifyNameiResult(fi, uErr)
			if unrootedOut[i].errPath != "" {
				unrootedOut[i].errPath = strings.TrimPrefix(unrootedOut[i].errPath, base+"/")
			}

			rfi, rErr := r.Stat(rel)
			rootedOut[i] = classifyNameiResult(rfi, rErr)
		}
		ufi, uEmptyErr := os.Stat("")
		rfi, rEmptyErr := r.Stat("")
		return unrootedOut, rootedOut, classifyNameiResult(ufi, uEmptyErr), classifyNameiResult(rfi, rEmptyErr)
	}

	hostDir := t.TempDir() + "/work"
	hostUnrooted, hostRooted, hostUEmpty, hostREmpty := evalTree(hostDir)

	var simUnrooted, simRooted []nameiOutcome
	var simUEmpty, simREmpty nameiOutcome
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			simUnrooted, simRooted, simUEmpty, simREmpty = evalTree("/work")

			if err := os.Chdir("/work/a/b"); err != nil {
				t.Fatalf("Chdir: %v", err)
			}
			b, err := os.ReadFile("../../f")
			if err != nil || string(b) != "root-f" {
				t.Fatalf("cwd relative ReadFile(../../f) = %q, %v; want root-f", b, err)
			}
			b, err = os.ReadFile("../../../../../../work/a/g")
			if err != nil || string(b) != "nested-g" {
				t.Fatalf("clamped root ReadFile = %q, %v; want nested-g", b, err)
			}
		})

		hfs := simulation.HostFS("h")
		if b, err := fs.ReadFile(hfs, "work/a/g"); err != nil || string(b) != "nested-g" {
			t.Fatalf("HostFS ReadFile(work/a/g) = %q, %v; want nested-g", b, err)
		}
		if fi, err := fs.Stat(hfs, "."); err != nil || fi.Name() != "." || !fi.IsDir() {
			t.Fatalf("HostFS Stat(.) = %v, %v; want root dir '.'", fi, err)
		}
		if fi, err := fs.Stat(hfs, "work/a"); err != nil || fi.Name() != "a" || !fi.IsDir() {
			t.Fatalf("HostFS Stat(work/a) = %v, %v; want dir 'a'", fi, err)
		}
		if _, err := fs.Stat(hfs, "work/f/sub"); !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("HostFS Stat(work/f/sub) = %v, want ENOTDIR", err)
		}
		if _, err := fs.Stat(hfs, "work/no-such"); !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("HostFS Stat(work/no-such) = %v, want ENOENT", err)
		}

		simulation.FailFile("h", "/work/missing/../f")
		simulation.Host("h", func() {
			if _, err := os.ReadFile("/work/f"); err != nil {
				t.Fatalf("FailFile(/work/missing/../f) faulted /work/f via lexical collapse: %v", err)
			}
		})
		simulation.FailFile("h", "/work/a/../f")
		simulation.Host("h", func() {
			if _, err := os.ReadFile("/work/f"); !errors.Is(err, syscall.EIO) {
				t.Fatalf("FailFile(/work/a/../f) did not fault /work/f: %v", err)
			}
		})
	})

	if hostUEmpty != simUEmpty || simUEmpty.errno != syscall.ENOENT {
		t.Errorf("empty unrooted Stat: host=%+v sim=%+v", hostUEmpty, simUEmpty)
	}
	if hostREmpty != simREmpty || !simREmpty.untyped || simREmpty.op != "statat" || simREmpty.errPath != "" {
		t.Errorf("empty rooted Stat: host=%+v sim=%+v", hostREmpty, simREmpty)
	}
	for i, rel := range generated {
		if hostUnrooted[i].untyped || hostRooted[i].untyped {
			t.Errorf("generated[%d] %q produced untyped error: unrooted=%+v rooted=%+v", i, rel, hostUnrooted[i], hostRooted[i])
		}
		if hostUnrooted[i] != simUnrooted[i] {
			t.Errorf("unrooted[%d] %q: host=%+v sim=%+v", i, rel, hostUnrooted[i], simUnrooted[i])
		}
		if hostRooted[i] != simRooted[i] {
			t.Errorf("rooted[%d] %q: host=%+v sim=%+v", i, rel, hostRooted[i], simRooted[i])
		}
	}
}

// TestDSTNameiInspectionAndNoOpDeterminism verifies that white-box HostFS
// inspection (both post-Mkdir and post-CrashHost), no-op FailFile/HealFile/
// CorruptFile lookups, and empty-path "" calls on untouched hosts never
// materialize live VFS dentries, never materialize untouched host disks, and
// never perturb per-goroutine g.dstrand or shared st_ino allocation streams.
func TestDSTNameiInspectionAndNoOpDeterminism(t *testing.T) {
	// Subtest 1: namei-only white-box operations (HostFS.Stat, FailFile,
	// HealFile, CorruptFile) and all 16 empty-path "" entry points on an
	// untouched host draw ZERO g.dstrand values even on the calling goroutine
	// itself (as well as every child/peer process and st_ino counter).
	t.Run("ZeroMapDrawsOnCallerAndPeers", func(t *testing.T) {
		type transcript struct {
			preBootRand uint64
			p2TempName  string
			p2Rand      uint64
			p3TempName  string
			p3Rand      uint64
			untouchedR  uint64
			driverRand  uint64
			h2Ino       uint64
		}

		run := func(inspect bool) transcript {
			var tr transcript
			simulation.Run(42, func() {
				syncPath := func(p string) {
					f, err := os.Open(p)
					if err != nil {
						t.Fatalf("Open(%s): %v", p, err)
					}
					if err := f.Sync(); err != nil {
						t.Fatalf("Sync(%s): %v", p, err)
					}
					f.Close()
				}

				simulation.Host("h1", func() {
					simulation.Process("p1", func() {
						if err := os.MkdirAll("/sub/nested", 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile("/sub/nested/f", []byte("durable"), 0o644); err != nil {
							t.Fatal(err)
						}
						syncPath("/sub/nested/f")
						syncPath("/sub/nested")
						syncPath("/sub")
						syncPath("/")
					})
				})

				if inspect {
					hfs := simulation.HostFS("h1")
					for _, p := range []string{".", "sub", "sub/nested", "sub/nested/f"} {
						if _, err := fs.Stat(hfs, p); err != nil {
							t.Fatalf("HostFS Stat(%s): %v", p, err)
						}
					}
					simulation.FailFile("h1", "/sub/nested/missing")
					simulation.HealFile("h1", "/sub/nested/missing")
					simulation.CorruptFile("h1", "/sub/nested/missing")

					// Arm SlowDisk on h1 so dstDiskSlow == true globally while an
					// untouched host runs every empty-path entry point.
					simulation.SlowDisk("h1", time.Millisecond)
				}

				simulation.Host("untouched", func() {
					simulation.Process("u", func() {
						if inspect {
							_, _ = os.Stat("")
							_, _ = os.Lstat("")
							_, _ = os.Open("")
							_ = os.Mkdir("", 0o755)
							_ = os.Remove("")
							_ = os.RemoveAll("")
							_ = os.Chmod("", 0o644)
							_ = os.Chtimes("", time.Now(), time.Now())
							_ = os.Chdir("")
							_, _ = os.ReadDir("")
							_, _ = os.OpenRoot("")
							_ = os.Truncate("", 0)
							_ = os.Link("", "")
							_ = os.Rename("", "")
							_, _ = os.Readlink("")
							var stfs syscall.Statfs_t
							_ = syscall.Statfs("", &stfs)
						}
						tr.untouchedR = rand.Uint64()
					})
				})

				if inspect {
					simulation.UnslowDisk("h1")
				}

				simulation.Host("h1", func() {
					simulation.Process("p2", func() {
						if _, err := os.ReadFile("/sub/nested/f"); err != nil {
							t.Fatal(err)
						}
						tf, err := os.CreateTemp("/sub/nested", "p2-*")
						if err != nil {
							t.Fatal(err)
						}
						tr.p2TempName = tf.Name()
						tf.Close()
						tr.p2Rand = rand.Uint64()
					})
				})

				simulation.CrashHost("h1")

				if inspect {
					hfsCold := simulation.HostFS("h1")
					if _, err := fs.Stat(hfsCold, "sub/nested/f"); err != nil {
						t.Fatalf("post-CrashHost HostFS Stat: %v", err)
					}
					simulation.FailFile("h1", "/sub/nested/missing")
				}
				// Sample the caller goroutine's per-g RNG stream BEFORE p3 runs so a
				// dentry map allocation on cold HostFS cannot cancel against p3's walk.
				tr.preBootRand = rand.Uint64()

				simulation.Host("h1", func() {
					simulation.Process("p3", func() {
						if _, err := os.ReadFile("/sub/nested/f"); err != nil {
							t.Fatal(err)
						}
						tf, err := os.CreateTemp("/sub/nested", "p3-*")
						if err != nil {
							t.Fatal(err)
						}
						tr.p3TempName = tf.Name()
						tf.Close()
						tr.p3Rand = rand.Uint64()
					})
				})

				simulation.Host("h2", func() {
					simulation.Process("ino-probe", func() {
						f, err := os.Create("/probe")
						if err != nil {
							t.Fatal(err)
						}
						defer f.Close()
						var st syscall.Stat_t
						if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
							t.Fatal(err)
						}
						tr.h2Ino = st.Ino
					})
				})

				tr.driverRand = rand.Uint64()
			})
			return tr
		}

		clean := run(false)
		inspected := run(true)
		if clean != inspected {
			t.Fatalf("HostFS.Stat / FailFile / empty-path inspection perturbed simulation state:\nclean:     %+v\ninspected: %+v", clean, inspected)
		}
	})

	// Subtest 2: HostFS.Open / fs.ReadFile and fs.ReadDir while a live peer
	// process (separate *g) is already running on h1 must not materialize
	// unpopulated child dentries on h1 or shift the peer's per-g RNG stream.
	t.Run("HostFSReadFilePreservesLivePeerStream", func(t *testing.T) {
		type peerResult struct {
			tempName string
			perGRand uint64
			crandOut [16]byte
		}
		runPeer := func(inspect bool) peerResult {
			var res peerResult
			simulation.Run(77, func() {
				ready := make(chan struct{})
				proceed := make(chan struct{})
				proceedClosed := false
				defer func() {
					if !proceedClosed {
						close(proceed)
					}
				}()
				done := make(chan struct{})
				simulation.Host("h1", func() {
					if err := os.MkdirAll("/sub/nested", 0o755); err != nil {
						t.Fatal(err)
					}
					// Mkdir leaves nested's dentry.children map unallocated until a
					// lookup descends into or resolves leafdir as a directory.
					if err := os.Mkdir("/sub/nested/leafdir", 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile("/sub/nested/leafdir/f", []byte("live-bytes"), 0o644); err != nil {
						t.Fatal(err)
					}
					// Create unreadDir with zero child lookups so leafdir.children stays nil.
					if err := os.Mkdir("/sub/nested/leafdir/unreadDir", 0o755); err != nil {
						t.Fatal(err)
					}
					go simulation.Process("peer", func() {
						close(ready)
						<-proceed
						if _, err := os.Stat("/sub/nested/leafdir/unreadDir"); err != nil {
							t.Errorf("peer Stat: %v", err)
							return
						}
						res.perGRand = rand.Uint64()
						tf, err := os.CreateTemp("/sub/nested", "peer-*")
						if err != nil {
							t.Errorf("peer CreateTemp: %v", err)
							return
						}
						res.tempName = tf.Name()
						tf.Close()
						if _, err := crand.Read(res.crandOut[:]); err != nil {
							t.Errorf("peer crand: %v", err)
						}
						close(done)
					})
				})
				<-ready
				if inspect {
					hfs := simulation.HostFS("h1")
					if b, err := fs.ReadFile(hfs, "sub/nested/leafdir/f"); err != nil || string(b) != "live-bytes" {
						t.Fatalf("HostFS ReadFile: %q, %v", b, err)
					}
					if _, err := fs.Stat(hfs, "sub/nested/leafdir/unreadDir"); err != nil {
						t.Fatalf("HostFS Stat(unreadDir): %v", err)
					}
				}
				proceedClosed = true
				close(proceed)
				<-done
			})
			return res
		}
		if a, b := runPeer(false), runPeer(true); a != b {
			t.Fatalf("HostFS perturbed live peer RNG stream: clean=%+v inspected=%+v", a, b)
		}
	})
}

// TestDSTNameiProcUnifiedWalkConformsToHost verifies that synthetic /proc
// overlay transitions ride the unified dstNameiLocked loop — honoring "/proc/.."
// mount exits back to "/", doInRoot's ENAMETOOLONG step/restart bound ahead of
// /proc interception, physical intermediate ENOTDIR ahead of MkdirAll "/proc"
// refusal, and relative non-root cwd /proc resolution under SlowDisk.
func TestDSTNameiProcUnifiedWalkConformsToHost(t *testing.T) {
	chain18 := strings.TrimSuffix(strings.Repeat("d/", 18), "/")
	pop18 := strings.TrimSuffix(strings.Repeat("../", 18), "/")
	exceedPrefix := strings.Repeat(chain18+"/"+pop18+"/", 16)

	// Host Linux oracle for "/proc/..", "/proc/../tmp", rooted "proc/..",
	// "proc/../tmp", "proc/../proc/self/stat", and Root.MkdirAll("file/../proc").
	hostRoot, err := os.OpenRoot("/")
	if err != nil {
		t.Fatalf("host OpenRoot(/): %v", err)
	}
	defer hostRoot.Close()
	if fi, err := os.Stat("/proc/.."); err != nil || !fi.IsDir() {
		t.Fatalf("host Stat(/proc/..) = %v, %v", fi, err)
	}
	if fi, err := hostRoot.Stat("proc/../tmp"); err != nil || !fi.IsDir() {
		t.Fatalf("host Root.Stat(proc/../tmp) = %v, %v", fi, err)
	}
	if _, err := hostRoot.ReadFile("proc/../proc/self/stat"); err != nil {
		t.Fatalf("host Root.ReadFile(proc/../proc/self/stat): %v", err)
	}

	hostTmp := t.TempDir()
	if err := os.WriteFile(hostTmp+"/file", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hostTmp+"/"+chain18, 0o755); err != nil {
		t.Fatal(err)
	}
	hostTmpRoot, err := os.OpenRoot(hostTmp)
	if err != nil {
		t.Fatal(err)
	}
	defer hostTmpRoot.Close()
	hostFileDotDotProc := classifyNameiResult(nil, hostTmpRoot.MkdirAll("file/../proc", 0o755))
	hostExceedProcStat := classifyNameiResult(nil, func() error {
		_, e := hostTmpRoot.Stat(exceedPrefix + "proc/self/stat")
		return e
	}())
	hostExceedProcMkdir := classifyNameiResult(nil, hostTmpRoot.MkdirAll(exceedPrefix+"proc", 0o755))

	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.WriteFile("/file", []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll("/"+chain18, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll("/a/b/c", 0o755); err != nil {
				t.Fatal(err)
			}

			rootFI, err := os.Stat("/")
			if err != nil {
				t.Fatal(err)
			}
			procDotDotFI, err := os.Stat("/proc/..")
			if err != nil || !os.SameFile(rootFI, procDotDotFI) {
				t.Fatalf("sim Stat(/proc/..) SameFile(/): err=%v", err)
			}
			tmpFI, err := os.Stat("/tmp")
			if err != nil {
				t.Fatal(err)
			}
			procTmpFI, err := os.Stat("/proc/../tmp")
			if err != nil || !os.SameFile(tmpFI, procTmpFI) {
				t.Fatalf("sim Stat(/proc/../tmp) SameFile(/tmp): err=%v", err)
			}

			var stfsTree, stfsProc syscall.Statfs_t
			if err := syscall.Statfs("/proc/../tmp", &stfsTree); err != nil {
				t.Fatalf("Statfs(/proc/../tmp): %v", err)
			}
			if err := syscall.Statfs("/proc/self/stat", &stfsProc); err != nil {
				t.Fatalf("Statfs(/proc/self/stat): %v", err)
			}
			if stfsTree.Type == stfsProc.Type {
				t.Fatalf("Statfs(/proc/../tmp) reported procfs magic %#x instead of disk fs magic", stfsTree.Type)
			}
			if err := syscall.Statfs("/proc/self/not-a-leaf", &stfsProc); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Statfs(/proc/self/not-a-leaf) = %v, want ENOENT", err)
			}
			if err := syscall.Statfs("/proc/self/stat/", &stfsProc); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Statfs(/proc/self/stat/) = %v, want ENOTDIR", err)
			}
			if err := syscall.Statfs("/proc/self/stat", nil); !errors.Is(err, syscall.EFAULT) {
				t.Fatalf("Statfs(/proc/self/stat, nil) = %v, want EFAULT", err)
			}

			r, err := os.OpenRoot("/")
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			if fi, err := r.Stat("proc/.."); err != nil || !os.SameFile(rootFI, fi) {
				t.Fatalf("sim Root.Stat(proc/..): %v", err)
			}
			if fi, err := r.Stat("proc/../tmp"); err != nil || !os.SameFile(tmpFI, fi) {
				t.Fatalf("sim Root.Stat(proc/../tmp): %v", err)
			}
			if _, err := r.ReadFile("proc/../proc/self/stat"); err != nil {
				t.Fatalf("sim Root.ReadFile(proc/../proc/self/stat): %v", err)
			}
			if _, err := r.Stat("proc/../.."); !errors.Is(err, os.ErrPathEscapes) {
				t.Fatalf("sim Root.Stat(proc/../..) = %v, want ErrPathEscapes", err)
			}

			simFileDotDotProc := classifyNameiResult(nil, r.MkdirAll("file/../proc", 0o755))
			if simFileDotDotProc != hostFileDotDotProc {
				t.Fatalf("Root.MkdirAll(file/../proc): host=%+v sim=%+v", hostFileDotDotProc, simFileDotDotProc)
			}

			rfi, rErr := r.Stat(exceedPrefix + "proc/self/stat")
			simExceedProcStat := classifyNameiResult(rfi, rErr)
			if simExceedProcStat != hostExceedProcStat {
				t.Fatalf("Root.Stat(exceed+proc): host=%+v sim=%+v", hostExceedProcStat, simExceedProcStat)
			}

			simExceedProcMkdir := classifyNameiResult(nil, r.MkdirAll(exceedPrefix+"proc", 0o755))
			if simExceedProcMkdir != hostExceedProcMkdir {
				t.Fatalf("Root.MkdirAll(exceed+proc): host=%+v sim=%+v", hostExceedProcMkdir, simExceedProcMkdir)
			}

			if err := r.Chmod(exceedPrefix+"proc/self/stat", 0o600); !errors.Is(err, syscall.ENAMETOOLONG) {
				t.Fatalf("Root.Chmod(exceed+proc) = %v, want ENAMETOOLONG", err)
			}
			if _, err := r.Readlink(exceedPrefix + "proc/self/ns/pid"); !errors.Is(err, syscall.ENAMETOOLONG) {
				t.Fatalf("Root.Readlink(exceed+proc) = %v, want ENAMETOOLONG", err)
			}

			// Trailing "." after every modeled proc leaf fails ENOTDIR, matching Linux namei.
			if _, err := os.ReadFile("/proc/sys/kernel/random/boot_id/."); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("ReadFile(boot_id/.) = %v, want ENOTDIR", err)
			}
			if _, err := os.Readlink("/proc/self/ns/pid/."); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Readlink(ns/pid/.) = %v, want ENOTDIR", err)
			}

			// Every mutating or directory-opening unrooted and rooted surface
			// refuses /proc targets with DSTErrUnsupportedFS (including RemoveAll,
			// which must not silently convert a /proc target into a nil no-op).
			now := time.Now()
			for _, op := range []struct {
				label string
				fn    func() error
			}{
				{"os.Remove", func() error { return os.Remove("/proc/self/stat") }},
				{"os.RemoveAll", func() error { return os.RemoveAll("/proc/self/stat") }},
				{"os.Link-old", func() error { return os.Link("/proc/self/stat", "/link-dst") }},
				{"os.Link-new", func() error { return os.Link("/file", "/proc/self/new") }},
				{"os.Rename-old", func() error { return os.Rename("/proc/self/stat", "/ren-dst") }},
				{"os.Rename-new", func() error { return os.Rename("/file", "/proc/self/new") }},
				{"os.Truncate", func() error { return os.Truncate("/proc/self/stat", 0) }},
				{"os.Chmod", func() error { return os.Chmod("/proc/self/stat", 0o600) }},
				{"os.Chmod-ns-pid", func() error { return os.Chmod("/proc/self/ns/pid", 0o600) }},
				{"os.Chtimes", func() error { return os.Chtimes("/proc/self/stat", now, now) }},
				{"os.Chdir", func() error { return os.Chdir("/proc") }},
				{"os.ReadDir", func() error { _, e := os.ReadDir("/proc"); return e }},
				{"os.OpenRoot", func() error { _, e := os.OpenRoot("/proc"); return e }},
				{"Root.OpenRoot", func() error { _, e := r.OpenRoot("proc"); return e }},
				{"Root.Chmod", func() error { return r.Chmod("proc/self/stat", 0o600) }},
				{"Root.Chtimes", func() error { return r.Chtimes("proc/self/stat", now, now) }},
				{"Root.Mkdir", func() error { return r.Mkdir("proc", 0o755) }},
				{"Root.Remove", func() error { return r.Remove("proc/self/stat") }},
				{"Root.RemoveAll", func() error { return r.RemoveAll("proc/self/stat") }},
				{"Root.Rename-old", func() error { return r.Rename("proc/self/stat", "ren-dst") }},
				{"Root.Rename-new", func() error { return r.Rename("file", "proc/self/new") }},
				{"Root.Link-old", func() error { return r.Link("proc/self/stat", "link-dst") }},
				{"Root.Link-new", func() error { return r.Link("file", "proc/self/new") }},
			} {
				if err := op.fn(); !errors.Is(err, os.DSTErrUnsupportedFS) {
					t.Errorf("%s(/proc) = %v, want DSTErrUnsupportedFS", op.label, err)
				}
			}
			if _, err := r.Stat("proc/self/stat/"); !errors.Is(err, syscall.ENOTDIR) {
				t.Fatalf("Root.Stat(proc/self/stat/) = %v, want ENOTDIR", err)
			}
			if _, err := r.Stat("proc/self/not-a-leaf"); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Root.Stat(proc/self/not-a-leaf) = %v, want ENOENT", err)
			}

			// Relative non-root cwd at depth 18 (> stackBuf[16] crossover) under
			// SlowDisk exercises appendDentryChainLocked across both noDentry=false
			// and noDentry=true, plus empty-path "" on an already-materialized slow
			// disk (dstIsProcPathLocked("") -> false).
			if err := os.WriteFile("/"+chain18+"/deepfile", []byte("deep18"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chdir("/" + chain18); err != nil {
				t.Fatal(err)
			}
			if b, err := os.ReadFile("deepfile"); err != nil || string(b) != "deep18" {
				t.Fatalf("depth-18 cwd ReadFile(deepfile) = %q, %v", b, err)
			}
			if b, err := os.ReadFile(pop18 + "/file"); err != nil || string(b) != "x" {
				t.Fatalf("depth-18 cwd ReadFile(pop18+/file) = %q, %v", b, err)
			}
			simulation.SlowDisk("h", 5*time.Second)
			t0 := time.Now()
			if ns, err := os.Readlink(pop18 + "/proc/self/ns/pid"); err != nil || ns != "pid:[1]" {
				t.Fatalf("depth-18 relative Readlink(/proc/self/ns/pid) = %q, %v", ns, err)
			}
			if _, err := os.ReadFile(pop18 + "/proc/self/stat"); err != nil {
				t.Fatalf("depth-18 relative ReadFile(/proc/self/stat): %v", err)
			}
			if dt := time.Since(t0); dt != 0 {
				t.Fatalf("SlowDisk delayed /proc relative lookups by %v, want 0", dt)
			}
			// Empty path on a materialized slow disk exercises dstIsProcPathLocked("").
			if _, err := os.Stat(""); !errors.Is(err, syscall.ENOENT) {
				t.Fatalf("Stat(\"\") under SlowDisk = %v, want ENOENT", err)
			}
			simulation.UnslowDisk("h")
		})
	})
}

// TestDSTNameiEmitterMatrix exercises paired valid/fault controls across every
// error emitter in dst_namei.go, including Root.MkdirAll on an rmdir'd
// directory and on a capacity-exhausted (ENOSPC) disk.
func TestDSTNameiEmitterMatrix(t *testing.T) {
	nameiErr := os.DSTNameiEmptyUnconfinedPrecondition()
	if !errors.Is(nameiErr, syscall.ENOENT) {
		t.Fatalf("DSTNameiEmptyUnconfinedPrecondition() = %v, want ENOENT", nameiErr)
	}
	// Non-bubble goroutine calling os.Stat(/proc/...) while a simulation run is active
	// exercises dstProcRootEntry's !dstSimGetpid() guard through the public API.
	inBubble := make(chan struct{})
	outsideDone := make(chan error, 1)
	go func() {
		<-inBubble
		_, err := os.Stat("/proc/sys/kernel/random/boot_id")
		outsideDone <- err
	}()
	simulation.Run(99, func() {
		close(inBubble)
		if err := <-outsideDone; !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("non-bubble Stat(/proc/sys/kernel/random/boot_id) = %v, want ENOENT", err)
		}
	})
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			if err := os.MkdirAll("/root/alive", 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("/root/reg", []byte("1234"), 0o644); err != nil {
				t.Fatal(err)
			}
			rRoot, err := os.OpenRoot("/root")
			if err != nil {
				t.Fatal(err)
			}
			defer rRoot.Close()

			rDead, err := os.OpenRoot("/root/alive")
			if err != nil {
				t.Fatal(err)
			}
			defer rDead.Close()
			if err := os.Remove("/root/alive"); err != nil {
				t.Fatal(err)
			}
			err = rDead.MkdirAll("sub/leaf", 0o755)
			var pe *os.PathError
			if !errors.Is(err, syscall.ENOENT) || !errors.As(err, &pe) || pe.Op != "mkdirat" || pe.Path != "sub" {
				t.Fatalf("MkdirAll in dead Root = %#v, want PathError{mkdirat, sub, ENOENT}", err)
			}

			simulation.LimitDisk("h", 4096)
			err = rRoot.MkdirAll("fresh/child", 0o755)
			if !errors.Is(err, syscall.ENOSPC) || !errors.As(err, &pe) || pe.Op != "mkdirat" || pe.Path != "fresh" {
				t.Fatalf("MkdirAll on full disk = %#v, want PathError{mkdirat, fresh, ENOSPC}", err)
			}
			simulation.UnlimitDisk("h")
			if err := rRoot.MkdirAll("fresh/child", 0o755); err != nil {
				t.Fatalf("MkdirAll after UnlimitDisk: %v", err)
			}

			err = rRoot.MkdirAll("fresh/../reg", 0o755)
			if !errors.Is(err, syscall.EEXIST) || !errors.As(err, &pe) || pe.Op != "mkdirat" || pe.Path != "reg" {
				t.Fatalf("MkdirAll final file = %#v, want PathError{mkdirat, reg, EEXIST}", err)
			}
			err = rRoot.MkdirAll("fresh/child/../../reg/under", 0o755)
			if !errors.Is(err, syscall.ENOTDIR) || !errors.As(err, &pe) || pe.Op != "openat" || pe.Path != "reg" {
				t.Fatalf("MkdirAll intermediate file = %#v, want PathError{openat, reg, ENOTDIR}", err)
			}
		})
	})
}

// BenchmarkDSTNamei measures hot-path VFS path lookup scaling across shallow,
// medium, and deep paths for all four lookup modes (unrooted absolute, unrooted
// cwd-relative including >16-frame stackBuf spill, confined os.Root, and
// white-box HostFS) with one simulation setup amortized outside the b.N loop.
func BenchmarkDSTNamei(b *testing.B) {
	for _, depth := range []int{2, 12, 64} {
		dirPath := "/" + strings.TrimSuffix(strings.Repeat("d/", depth), "/")
		relLeaf := strings.TrimPrefix(dirPath, "/") + "/leaf"
		absLeaf := dirPath + "/leaf"
		cwdLevels := min(depth/2, 20)
		cwdPrefix := strings.TrimSuffix(strings.Repeat("d/", cwdLevels), "/")
		cwdDir := "/" + cwdPrefix
		relFromCwd := strings.TrimPrefix(relLeaf, cwdPrefix+"/")

		b.Run("UnrootedAbs/depth="+itoaBench(depth), func(b *testing.B) {
			b.ReportAllocs()
			simulation.Run(1, func() {
				simulation.Host("h", func() {
					if err := os.MkdirAll(dirPath, 0o755); err != nil {
						panic(err)
					}
					if err := os.WriteFile(absLeaf, []byte("x"), 0o644); err != nil {
						panic(err)
					}
					for i := 0; i < b.N; i++ {
						if _, err := os.Stat(absLeaf); err != nil {
							panic(err)
						}
					}
				})
			})
		})

		b.Run("UnrootedRelCwd/depth="+itoaBench(depth), func(b *testing.B) {
			b.ReportAllocs()
			simulation.Run(1, func() {
				simulation.Host("h", func() {
					if err := os.MkdirAll(dirPath, 0o755); err != nil {
						panic(err)
					}
					if err := os.WriteFile(absLeaf, []byte("x"), 0o644); err != nil {
						panic(err)
					}
					if err := os.Chdir(cwdDir); err != nil {
						panic(err)
					}
					for i := 0; i < b.N; i++ {
						if _, err := os.Stat(relFromCwd); err != nil {
							panic(err)
						}
					}
				})
			})
		})

		b.Run("Rooted/depth="+itoaBench(depth), func(b *testing.B) {
			b.ReportAllocs()
			simulation.Run(1, func() {
				simulation.Host("h", func() {
					if err := os.MkdirAll(dirPath, 0o755); err != nil {
						panic(err)
					}
					if err := os.WriteFile(absLeaf, []byte("x"), 0o644); err != nil {
						panic(err)
					}
					r, err := os.OpenRoot("/")
					if err != nil {
						panic(err)
					}
					defer r.Close()
					for i := 0; i < b.N; i++ {
						if _, err := r.Stat(relLeaf); err != nil {
							panic(err)
						}
					}
				})
			})
		})

		b.Run("HostFS/depth="+itoaBench(depth), func(b *testing.B) {
			b.ReportAllocs()
			simulation.Run(1, func() {
				simulation.Host("h", func() {
					if err := os.MkdirAll(dirPath, 0o755); err != nil {
						panic(err)
					}
					if err := os.WriteFile(absLeaf, []byte("x"), 0o644); err != nil {
						panic(err)
					}
				})
				hfs := simulation.HostFS("h")
				for i := 0; i < b.N; i++ {
					if _, err := fs.Stat(hfs, relLeaf); err != nil {
						panic(err)
					}
				}
			})
		})
	}

	b.Run("SymlinkChain4/Unrooted", func(b *testing.B) {
		b.ReportAllocs()
		simulation.Run(1, func() {
			simulation.Host("h", func() {
				if err := os.MkdirAll("/a/b", 0o755); err != nil {
					panic(err)
				}
				if err := os.WriteFile("/a/b/leaf", []byte("x"), 0o644); err != nil {
					panic(err)
				}
				if err := os.Symlink("b/leaf", "/a/s4"); err != nil {
					panic(err)
				}
				if err := os.Symlink("a/s4", "/s3"); err != nil {
					panic(err)
				}
				if err := os.Symlink("s3", "/s2"); err != nil {
					panic(err)
				}
				if err := os.Symlink("s2", "/s1"); err != nil {
					panic(err)
				}
				for i := 0; i < b.N; i++ {
					if _, err := os.Stat("/s1"); err != nil {
						panic(err)
					}
				}
			})
		})
	})

	b.Run("SymlinkChain4/Rooted", func(b *testing.B) {
		b.ReportAllocs()
		simulation.Run(1, func() {
			simulation.Host("h", func() {
				if err := os.MkdirAll("/jail/a/b", 0o755); err != nil {
					panic(err)
				}
				if err := os.WriteFile("/jail/a/b/leaf", []byte("x"), 0o644); err != nil {
					panic(err)
				}
				r, err := os.OpenRoot("/jail")
				if err != nil {
					panic(err)
				}
				defer r.Close()
				if err := r.Symlink("b/leaf", "a/s4"); err != nil {
					panic(err)
				}
				if err := r.Symlink("a/s4", "s3"); err != nil {
					panic(err)
				}
				if err := r.Symlink("s3", "s2"); err != nil {
					panic(err)
				}
				if err := r.Symlink("s2", "s1"); err != nil {
					panic(err)
				}
				for i := 0; i < b.N; i++ {
					if _, err := r.Stat("s1"); err != nil {
						panic(err)
					}
				}
			})
		})
	})
}

func itoaBench(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}
