// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"bytes"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"testing/simulation"
)

func TestDSTPerProcessFDTableAndSharedOFDModel(t *testing.T) {
	type modelDesc struct {
		fileIdx  int
		pos      int64
		app      bool
		nonblock bool
		opath    bool
		rd       bool
		wr       bool
		openRefs int
		flocked  bool
	}
	type modelSlot struct {
		desc    *modelDesc
		cloexec bool
	}

	for seed := uint64(1); seed <= 6; seed++ {
		simulation.Run(seed, func() {
			simulation.Host("h", func() {
				rng := rand.New(rand.NewPCG(seed, 0xFD0FD0))
				const numFiles = 3
				paths := [numFiles]string{"/tmp/m0", "/tmp/m1", "/tmp/m2"}
				contents := [numFiles][]byte{[]byte("init0"), []byte("init1"), []byte("init2")}
				var lockedBy [numFiles]*modelDesc
				for i, p := range paths {
					if err := os.WriteFile(p, slices.Clone(contents[i]), 0o644); err != nil {
						t.Fatalf("seed %d write %s: %v", seed, p, err)
					}
				}

				slots := make(map[int]*modelSlot)
				allocLowest := func(minFD int) int {
					fd := max(minFD, testVirtualFDBase)
					for slots[fd] != nil {
						fd++
					}
					return fd
				}
				dropSlot := func(fd int) {
					sl := slots[fd]
					if sl == nil {
						return
					}
					delete(slots, fd)
					sl.desc.openRefs--
					if sl.desc.openRefs == 0 && sl.desc.flocked {
						lockedBy[sl.desc.fileIdx] = nil
						sl.desc.flocked = false
					}
				}

				for step := 0; step < 120; step++ {
					var openFDs []int
					for fd := range slots {
						openFDs = append(openFDs, fd)
					}
					slices.Sort(openFDs)

					// Verify /proc/self/fd sorted entries match model slots 1-to-1 every 15 steps.
					if step%15 == 0 {
						ents, err := os.ReadDir("/proc/self/fd")
						if err != nil {
							t.Fatalf("seed %d step %d ReadDir(/proc/self/fd): %v", seed, step, err)
						}
						// ReadDir opens a temporary directory FD during listing!
						var gotFDs []int
						for _, e := range ents {
							v, perr := strconv.Atoi(e.Name())
							if perr != nil {
								t.Fatalf("bad /proc/self/fd name %q: %v", e.Name(), perr)
							}
							if slots[v] != nil {
								gotFDs = append(gotFDs, v)
							}
						}
						if !slices.Equal(gotFDs, openFDs) {
							t.Fatalf("seed %d step %d /proc/self/fd live slots = %v, want %v", seed, step, gotFDs, openFDs)
						}
					}

					op := rng.IntN(8)
					if len(openFDs) == 0 {
						op = 0
					}
					switch op {
					case 0: // openat / openat2
						if len(openFDs) >= 16 {
							fd := openFDs[rng.IntN(len(openFDs))]
							if err := syscall.Close(fd); err != nil {
								t.Fatalf("Close(%d): %v", fd, err)
							}
							dropSlot(fd)
							continue
						}
						fi := rng.IntN(numFiles)
						opath := rng.IntN(4) == 0
						cloexec := rng.IntN(2) == 0
						app := !opath && rng.IntN(3) == 0
						nb := !opath && rng.IntN(3) == 0
						flag := syscall.O_RDWR
						if opath {
							flag = testOPath
						}
						if cloexec {
							flag |= syscall.O_CLOEXEC
						}
						if app {
							flag |= syscall.O_APPEND
						}
						if nb {
							flag |= syscall.O_NONBLOCK
						}
						wantFD := allocLowest(testVirtualFDBase)
						var gotFD int
						var err error
						if rng.IntN(2) == 0 {
							gotFD, err = rawOpenatCall(testATFdCwd, mustCStr(paths[fi]), flag, 0)
						} else {
							gotFD, err = rawOpenat2Call(testATFdCwd, paths[fi], testOpenHow{Flags: uint64(flag)})
						}
						if err != nil || gotFD != wantFD {
							t.Fatalf("seed %d step %d open(%s, %#x) = (%d, %v), want (%d, nil)", seed, step, paths[fi], flag, gotFD, err, wantFD)
						}
						d := &modelDesc{
							fileIdx:  fi,
							app:      app,
							nonblock: nb,
							opath:    opath,
							rd:       !opath,
							wr:       !opath,
							openRefs: 1,
						}
						slots[gotFD] = &modelSlot{desc: d, cloexec: cloexec}

					case 1: // dup / fcntl F_DUPFD*
						srcFD := openFDs[rng.IntN(len(openFDs))]
						src := slots[srcFD]
						sub := rng.IntN(3)
						minFD := testVirtualFDBase + rng.IntN(8)
						var gotFD int
						var err error
						var clo bool
						switch sub {
						case 0:
							minFD = testVirtualFDBase
							gotFD, err = rawDupCall(srcFD)
						case 1:
							gotFD, err = rawFcntlCall(srcFD, syscall.F_DUPFD, minFD)
						default:
							clo = true
							gotFD, err = rawFcntlCall(srcFD, syscall.F_DUPFD_CLOEXEC, minFD)
						}
						wantFD := allocLowest(minFD)
						if err != nil || gotFD != wantFD {
							t.Fatalf("seed %d step %d dup(%d) = (%d, %v), want (%d, nil)", seed, step, srcFD, gotFD, err, wantFD)
						}
						src.desc.openRefs++
						slots[gotFD] = &modelSlot{desc: src.desc, cloexec: clo}

					case 2: // dup2 / dup3
						srcFD := openFDs[rng.IntN(len(openFDs))]
						dstFD := testVirtualFDBase + rng.IntN(10)
						clo := rng.IntN(2) == 0
						isDup3 := rng.IntN(2) == 0
						if isDup3 {
							fl := 0
							if clo {
								fl = syscall.O_CLOEXEC
							}
							gotFD, err := rawDup3Call(srcFD, dstFD, fl)
							if srcFD == dstFD {
								if !errors.Is(err, syscall.EINVAL) {
									t.Fatalf("dup3 same fd = %v, want EINVAL", err)
								}
								continue
							}
							if err != nil || gotFD != dstFD {
								t.Fatalf("dup3(%d,%d) = (%d,%v)", srcFD, dstFD, gotFD, err)
							}
							srcDesc := slots[srcFD].desc
							dropSlot(dstFD)
							srcDesc.openRefs++
							slots[dstFD] = &modelSlot{desc: srcDesc, cloexec: clo}
						} else {
							gotFD, err := rawDup2Call(srcFD, dstFD)
							if err != nil || gotFD != dstFD {
								t.Fatalf("dup2(%d,%d) = (%d,%v)", srcFD, dstFD, gotFD, err)
							}
							if srcFD != dstFD {
								srcDesc := slots[srcFD].desc
								dropSlot(dstFD)
								srcDesc.openRefs++
								slots[dstFD] = &modelSlot{desc: srcDesc, cloexec: false}
							}
						}

					case 3: // F_GETFD / F_SETFD / F_GETFL / F_SETFL
						fd := openFDs[rng.IntN(len(openFDs))]
						sl := slots[fd]
						gotClo, err := rawFcntlCall(fd, syscall.F_GETFD, 0)
						wantClo := 0
						if sl.cloexec {
							wantClo = syscall.FD_CLOEXEC
						}
						if err != nil || gotClo != wantClo {
							t.Fatalf("F_GETFD(%d) = (%d, %v), want %d", fd, gotClo, err, wantClo)
						}
						newClo := rng.IntN(2) == 0
						arg := 0
						if newClo {
							arg = syscall.FD_CLOEXEC
						}
						if _, err := rawFcntlCall(fd, syscall.F_SETFD, arg); err != nil {
							t.Fatalf("F_SETFD: %v", err)
						}
						sl.cloexec = newClo

						fl, err := rawFcntlCall(fd, syscall.F_GETFL, 0)
						if err != nil {
							t.Fatalf("F_GETFL: %v", err)
						}
						if sl.desc.opath {
							if fl != testOPath {
								t.Fatalf("O_PATH F_GETFL = %#x, want %#x", fl, testOPath)
							}
							if _, serr := rawFcntlCall(fd, syscall.F_SETFL, syscall.O_APPEND); !errors.Is(serr, syscall.EBADF) {
								t.Fatalf("O_PATH F_SETFL = %v, want EBADF", serr)
							}
						} else {
							if (fl&syscall.O_APPEND != 0) != sl.desc.app || (fl&syscall.O_NONBLOCK != 0) != sl.desc.nonblock {
								t.Fatalf("F_GETFL(%#x) mismatch model app=%v nb=%v", fl, sl.desc.app, sl.desc.nonblock)
							}
							na, nnb := rng.IntN(2) == 0, rng.IntN(2) == 0
							sarg := 0
							if na {
								sarg |= syscall.O_APPEND
							}
							if nnb {
								sarg |= syscall.O_NONBLOCK
							}
							if _, serr := rawFcntlCall(fd, syscall.F_SETFL, sarg); serr != nil {
								t.Fatalf("F_SETFL: %v", serr)
							}
							sl.desc.app = na
							sl.desc.nonblock = nnb
						}

					case 4: // write via raw fd or os.NewFile
						fd := openFDs[rng.IntN(len(openFDs))]
						sl := slots[fd]
						payload := []byte{byte('a' + rng.IntN(26)), byte('0' + rng.IntN(10))}
						n, err := syscall.Write(fd, payload)
						if sl.desc.opath {
							if !errors.Is(err, syscall.EBADF) {
								t.Fatalf("O_PATH Write = %v, want EBADF", err)
							}
							continue
						}
						if err != nil || n != len(payload) {
							t.Fatalf("Write(%d) = (%d, %v)", fd, n, err)
						}
						cur := contents[sl.desc.fileIdx]
						pos := int(sl.desc.pos)
						if sl.desc.app {
							pos = len(cur)
						}
						if pos+len(payload) > len(cur) {
							grown := make([]byte, pos+len(payload))
							copy(grown, cur)
							cur = grown
						}
						copy(cur[pos:], payload)
						contents[sl.desc.fileIdx] = cur
						sl.desc.pos = int64(pos + len(payload))

					case 5: // seek + read via os.NewFile without closing unless last check
						fd := openFDs[rng.IntN(len(openFDs))]
						sl := slots[fd]
						if sl.desc.opath {
							if _, serr := syscall.Seek(fd, 0, io.SeekStart); !errors.Is(serr, syscall.EBADF) {
								t.Fatalf("O_PATH Seek = %v, want EBADF", serr)
							}
							continue
						}
						cur := contents[sl.desc.fileIdx]
						newPos := int64(0)
						if len(cur) > 0 {
							newPos = int64(rng.IntN(len(cur) + 1))
						}
						gotPos, serr := syscall.Seek(fd, newPos, io.SeekStart)
						if serr != nil || gotPos != newPos {
							t.Fatalf("Seek(%d, %d) = (%d, %v)", fd, newPos, gotPos, serr)
						}
						sl.desc.pos = newPos
						buf := make([]byte, 4)
						rn, rerr := syscall.Read(fd, buf)
						if rerr != nil {
							t.Fatalf("Read(%d): %v", fd, rerr)
						}
						wantSlice := cur[min(int(newPos), len(cur)):min(int(newPos)+4, len(cur))]
						if !bytes.Equal(buf[:rn], wantSlice) {
							t.Fatalf("Read(%d) = %q, want %q", fd, buf[:rn], wantSlice)
						}
						sl.desc.pos += int64(rn)

					case 6: // flock shared-OFD semantics
						fd := openFDs[rng.IntN(len(openFDs))]
						sl := slots[fd]
						err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
						if sl.desc.opath {
							if !errors.Is(err, syscall.EBADF) {
								t.Fatalf("O_PATH Flock = %v, want EBADF", err)
							}
							continue
						}
						holder := lockedBy[sl.desc.fileIdx]
						if holder != nil && holder != sl.desc {
							if !errors.Is(err, syscall.EWOULDBLOCK) {
								t.Fatalf("conflicting Flock = %v, want EWOULDBLOCK", err)
							}
						} else {
							if err != nil {
								t.Fatalf("compatible Flock = %v, want nil", err)
							}
							lockedBy[sl.desc.fileIdx] = sl.desc
							sl.desc.flocked = true
						}

					case 7: // close via syscall.Close or os.NewFile.Close
						fd := openFDs[rng.IntN(len(openFDs))]
						if rng.IntN(2) == 0 {
							if err := syscall.Close(fd); err != nil {
								t.Fatalf("syscall.Close(%d): %v", fd, err)
							}
						} else {
							nf := os.NewFile(uintptr(fd), paths[slots[fd].desc.fileIdx])
							if err := nf.Close(); err != nil {
								t.Fatalf("NewFile.Close(%d): %v", fd, err)
							}
						}
						dropSlot(fd)
					}
				}
				for fd := range slots {
					_ = syscall.Close(fd)
				}
			})
		})
	}
}
