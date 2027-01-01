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
	"runtime"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"testing/simulation"
	"unsafe"
)

type rawFileOracle struct {
	data   []byte
	synced []byte
	blocks map[int64]bool
	fpos   int64
	append bool
}

func newRawFileOracle(isAppend bool) *rawFileOracle {
	return &rawFileOracle{
		blocks: make(map[int64]bool),
		append: isAppend,
	}
}

func (m *rawFileOracle) write(payload []byte, off int64, usePos, rwfAppend, rwfNoappend, rwfSync, rwfDsync bool) {
	effAppend := rwfAppend || (m.append && !rwfNoappend)
	pos := m.fpos
	if usePos {
		pos = off
	}
	if effAppend {
		pos = int64(len(m.data))
	}
	if len(payload) > 0 {
		end := pos + int64(len(payload))
		if end > int64(len(m.data)) {
			grown := make([]byte, end)
			copy(grown, m.data)
			m.data = grown
		}
		copy(m.data[pos:end], payload)
		for pg := pos / 4096; pg <= (end-1)/4096; pg++ {
			m.blocks[pg] = true
		}
		if !usePos {
			m.fpos = end
		}
	}
	if rwfSync || rwfDsync {
		m.sync()
	}
}

func (m *rawFileOracle) read(reqLen int, off int64, usePos bool) []byte {
	pos := m.fpos
	if usePos {
		pos = off
	}
	if pos >= int64(len(m.data)) || reqLen <= 0 {
		return nil
	}
	avail := int(min(int64(reqLen), int64(len(m.data))-pos))
	out := append([]byte(nil), m.data[pos:pos+int64(avail)]...)
	if !usePos {
		m.fpos = pos + int64(avail)
	}
	return out
}

func (m *rawFileOracle) truncate(newSize int64) {
	if newSize < int64(len(m.data)) {
		m.data = m.data[:newSize]
		keepFrom := (newSize + 4095) / 4096
		for pg := range m.blocks {
			if pg >= keepFrom {
				delete(m.blocks, pg)
			}
		}
	} else if newSize > int64(len(m.data)) {
		grown := make([]byte, newSize)
		copy(grown, m.data)
		m.data = grown
	}
}

func (m *rawFileOracle) sync() {
	m.synced = append([]byte(nil), m.data...)
}

func (m *rawFileOracle) crash() {
	m.data = append([]byte(nil), m.synced...)
	clear(m.blocks)
	maxPg := (int64(len(m.data)) + 4095) / 4096
	for pg := int64(0); pg < maxPg; pg++ {
		start := pg * 4096
		end := min(start+4096, int64(len(m.data)))
		for _, b := range m.data[start:end] {
			if b != 0 {
				m.blocks[pg] = true
				break
			}
		}
	}
}

func (m *rawFileOracle) seekDataHole(off int64, whence int) (int64, error) {
	sz := int64(len(m.data))
	if off < 0 || off >= sz {
		return -1, syscall.ENXIO
	}
	pg := off / 4096
	maxPg := (sz + 4095) / 4096
	if whence == rawSeekData {
		if m.blocks[pg] {
			m.fpos = off
			return off, nil
		}
		for p := pg + 1; p < maxPg; p++ {
			if m.blocks[p] {
				m.fpos = p * 4096
				return m.fpos, nil
			}
		}
		return -1, syscall.ENXIO
	}
	if !m.blocks[pg] {
		m.fpos = off
		return off, nil
	}
	for p := pg + 1; p < maxPg; p++ {
		if !m.blocks[p] {
			m.fpos = p * 4096
			return m.fpos, nil
		}
	}
	m.fpos = sz
	return sz, nil
}

func verifyRawFileOracleMatchesVFS(t *testing.T, step int, fd int, path string, m *rawFileOracle) {
	t.Helper()
	gotPos, err := rawLseekCall(fd, 0, io.SeekCurrent)
	if err != nil || gotPos != m.fpos {
		t.Fatalf("step %d: f_pos = (%d, %v), want %d", step, gotPos, err, m.fpos)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Size() != int64(len(m.data)) {
		var sz int64 = -1
		if fi != nil {
			sz = fi.Size()
		}
		t.Fatalf("step %d: Stat size=%d err=%v, want %d", step, sz, err, len(m.data))
	}
	gotData, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(gotData, m.data) {
		t.Fatalf("step %d: ReadFile len=%d err=%v, want len=%d", step, len(gotData), err, len(m.data))
	}
	_, _ = rawLseekCall(fd, gotPos, io.SeekStart)

	// Verify SEEK_DATA / SEEK_HOLE across page boundaries and live SEEK_CUR cursor fidelity.
	savedPos := m.fpos
	for _, probe := range []int64{0, 2048, 4096, 8192, 12288, int64(len(m.data))} {
		for _, wh := range []int{rawSeekData, rawSeekHole} {
			wantOff, wantErr := m.seekDataHole(probe, wh)
			gotOff, gotErr := rawLseekCall(fd, probe, wh)
			if wantErr != nil {
				if !errors.Is(gotErr, wantErr) {
					t.Fatalf("step %d: seek(probe=%d, wh=%d) err = %v, want %v", step, probe, wh, gotErr, wantErr)
				}
			} else if gotErr != nil || gotOff != wantOff {
				t.Fatalf("step %d: seek(probe=%d, wh=%d) = (%d, %v), want %d", step, probe, wh, gotOff, gotErr, wantOff)
			}
			curAfter, curErr := rawLseekCall(fd, 0, io.SeekCurrent)
			if curErr != nil || curAfter != m.fpos {
				t.Fatalf("step %d: SEEK_CUR after seek(probe=%d, wh=%d) = (%d, %v), want %d", step, probe, wh, curAfter, curErr, m.fpos)
			}
		}
	}
	m.fpos = savedPos
	_, _ = rawLseekCall(fd, savedPos, io.SeekStart)
}

func TestDSTRawIOConstructiveFileStateMachineModel(t *testing.T) {
	for _, seed := range []uint64{101, 202, 303} {
		rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		simulation.Run(seed, func() {
			const path = "/model_raw"
			isAppend := seed == 202
			m := newRawFileOracle(isAppend)

			openModelFD := func() (*os.File, int) {
				fl := os.O_CREATE | os.O_RDWR
				if isAppend {
					fl |= os.O_APPEND
				}
				f, err := os.OpenFile(path, fl, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				return f, int(f.Fd())
			}

			var curFile *os.File
			var curFD int
			simulation.Host("h", func() {
				curFile, curFD = openModelFD()
				_ = curFile.Sync()
				rootDir, err := os.Open("/")
				if err != nil {
					t.Fatal(err)
				}
				_ = rootDir.Sync()
				_ = rootDir.Close()
			})

			for step := range 90 {
				if step == 45 {
					simulation.Host("h", func() { _ = curFile.Close() })
					simulation.CrashHost("h")
					m.crash()
					m.fpos = 0
					simulation.Host("h", func() {
						curFile, curFD = openModelFD()
						verifyRawFileOracleMatchesVFS(t, step, curFD, path, m)
					})
					continue
				}

				opKind := rng.IntN(6)
				simulation.Host("h", func() {
					switch opKind {
					case 0: // multi-iov vectored write crossing 8-segment stackSegs -> heap crossover
						nSeg := 1 + rng.IntN(12)
						segs := make([][]byte, nSeg)
						iovs := make([]syscall.Iovec, nSeg)
						var flat []byte
						for i := range nSeg {
							seg := make([]byte, rng.IntN(300))
							for j := range seg {
								seg[j] = byte(1 + (step+i+j)%250)
							}
							segs[i] = seg
							iovs[i] = rawMakeIovec(seg)
							flat = append(flat, seg...)
						}
						usePos := rng.IntN(2) == 1
						off := int64(rng.IntN(20000))
						var flags int
						switch rng.IntN(5) {
						case 1:
							flags = rawRWFAppend
						case 2:
							flags = rawRWFNoappend
						case 3:
							flags = rawRWFSync
						case 4:
							flags = rawRWFDsync
						}
						wireOff := int64(-1)
						if usePos {
							wireOff = off
						}
						nw, err := rawPwritev2Call(curFD, rawIovsPtr(iovs), len(iovs), wireOff, flags)
						runtime.KeepAlive(segs)
						if err != nil || nw != len(flat) {
							t.Fatalf("step %d: pwritev2 = (%d, %v), want %d", step, nw, err, len(flat))
						}
						m.write(flat, off, usePos, flags&rawRWFAppend != 0, flags&rawRWFNoappend != 0, flags&rawRWFSync != 0, flags&rawRWFDsync != 0)

					case 1: // multi-iov vectored read crossing 8-segment crossover
						nSeg := 1 + rng.IntN(11)
						bufs := make([][]byte, nSeg)
						iovs := make([]syscall.Iovec, nSeg)
						reqTotal := 0
						for i := range nSeg {
							sz := rng.IntN(400)
							bufs[i] = make([]byte, sz)
							iovs[i] = rawMakeIovec(bufs[i])
							reqTotal += sz
						}
						usePos := rng.IntN(2) == 1
						off := int64(rng.IntN(20000))
						wireOff := int64(-1)
						if usePos {
							wireOff = off
						}
						nr, err := rawPreadv2Call(curFD, rawIovsPtr(iovs), len(iovs), wireOff, rawRWFHipri)
						runtime.KeepAlive(bufs)
						if err != nil {
							t.Fatalf("step %d: preadv2 = %v", step, err)
						}
						want := m.read(reqTotal, off, usePos)
						var got []byte
						rem := nr
						for _, b := range bufs {
							take := min(len(b), rem)
							got = append(got, b[:take]...)
							rem -= take
						}
						if !bytes.Equal(got, want) {
							t.Fatalf("step %d: preadv2 bytes len=%d want len=%d", step, len(got), len(want))
						}

					case 2: // scalar PWRITE64 / WRITE
						sz := rng.IntN(1500)
						payload := make([]byte, sz)
						for i := range payload {
							payload[i] = byte('A' + (step+i)%26)
						}
						usePos := rng.IntN(2) == 1
						off := int64(rng.IntN(18000))
						var addr uintptr
						if sz > 0 {
							addr = uintptr(unsafe.Pointer(&payload[0]))
						}
						var nw int
						var err error
						if usePos {
							nw, err = rawPwrite64Call(curFD, addr, uintptr(sz), off)
						} else {
							nw, err = rawWriteCall(curFD, addr, uintptr(sz))
						}
						runtime.KeepAlive(payload)
						if err != nil || nw != sz {
							t.Fatalf("step %d: scalar write = (%d, %v)", step, nw, err)
						}
						m.write(payload, off, usePos, false, false, false, false)

					case 3: // TRUNCATE or FTRUNCATE
						newSz := int64(rng.IntN(24000))
						if rng.IntN(2) == 0 {
							if err := rawFtruncateCall(curFD, newSz); err != nil {
								t.Fatalf("step %d: ftruncate(%d) = %v", step, newSz, err)
							}
						} else {
							if err := rawTruncateCall(mustCStr(path), newSz); err != nil {
								t.Fatalf("step %d: truncate(%d) = %v", step, newSz, err)
							}
						}
						m.truncate(newSz)

					case 4: // LSEEK SET / CUR / END
						switch rng.IntN(3) {
						case 0:
							target := int64(rng.IntN(20000))
							if pos, err := rawLseekCall(curFD, target, io.SeekStart); err != nil || pos != target {
								t.Fatalf("step %d: lseek SET = (%d, %v)", step, pos, err)
							}
							m.fpos = target
						case 1:
							delta := int64(rng.IntN(1000)) - 200
							if m.fpos+delta >= 0 {
								if pos, err := rawLseekCall(curFD, delta, io.SeekCurrent); err != nil || pos != m.fpos+delta {
									t.Fatalf("step %d: lseek CUR = (%d, %v)", step, pos, err)
								}
								m.fpos += delta
							}
						default:
							target := int64(len(m.data)) + int64(rng.IntN(512))
							delta := target - int64(len(m.data))
							if pos, err := rawLseekCall(curFD, delta, io.SeekEnd); err != nil || pos != target {
								t.Fatalf("step %d: lseek END = (%d, %v)", step, pos, err)
							}
							m.fpos = target
						}

					default: // explicit Sync
						if err := curFile.Sync(); err != nil {
							t.Fatal(err)
						}
						m.sync()
					}
					verifyRawFileOracleMatchesVFS(t, step, curFD, path, m)
				})
			}
			simulation.Host("h", func() { _ = curFile.Close() })
		})
	}
}

func TestDSTRawIODirectoryCursorInterleavingAndMmapSparseSeek(t *testing.T) {
	simulation.Run(404, func() {
		simulation.Host("h", func() {
			// 1. Unified 0 = ".", 1 = "..", 2+i = child[i] cursor across GETDENTS64, Readdir*, and LSEEK.
			const dpath = "/tmp/model_dir"
			if err := os.MkdirAll(dpath, 0o755); err != nil {
				t.Fatal(err)
			}
			children := []string{"c0", "c1", "c2", "c3"}
			for _, name := range children {
				if err := os.WriteFile(dpath+"/"+name, []byte(name), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			df, err := os.OpenFile(dpath, os.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer df.Close()
			dfd := int(df.Fd())

			// SEEK_END on VFS directory equals 2 + len(children) == 6.
			if endPos, err := rawLseekCall(dfd, 0, io.SeekEnd); err != nil || endPos != 6 {
				t.Fatalf("VFS dir SEEK_END = (%d, %v), want 6", endPos, err)
			}
			_, _ = rawLseekCall(dfd, 0, io.SeekStart)

			// Emit "." via 24-byte GETDENTS64 (cursor 0 -> 1).
			var b24 [24]byte
			n1, err := rawGetdents64Call(dfd, uintptr(unsafe.Pointer(&b24[0])), 24)
			if err != nil || n1 != 24 {
				t.Fatalf("getdents64 #1 = (%d, %v)", n1, err)
			}
			r1, ok := rawParseDirents64(b24[:n1])
			if !ok || r1[0].Name != "." || r1[0].Off != 1 {
				t.Fatalf("rec #1 = %+v", r1)
			}

			// Readdirnames(2) from cursor 1 skips ".." and yields ["c0", "c1"], advancing cursor to 4.
			names2, err := df.Readdirnames(2)
			if err != nil || !slices.Equal(names2, []string{"c0", "c1"}) {
				t.Fatalf("Readdirnames(2) from cursor 1 = (%v, %v)", names2, err)
			}
			if cur, err := rawLseekCall(dfd, 0, io.SeekCurrent); err != nil || cur != 4 {
				t.Fatalf("cursor after Readdirnames(2) = (%d, %v), want 4", cur, err)
			}

			// GETDENTS64 from cursor 4 yields ["c2", "c3"] with Off 5 and 6.
			var b128 [128]byte
			nRest, err := rawGetdents64Call(dfd, uintptr(unsafe.Pointer(&b128[0])), len(b128))
			if err != nil {
				t.Fatal(err)
			}
			rRest, ok := rawParseDirents64(b128[:nRest])
			if !ok || len(rRest) != 2 || rRest[0].Name != "c2" || rRest[0].Off != 5 || rRest[1].Name != "c3" || rRest[1].Off != 6 {
				t.Fatalf("remaining getdents64 = %+v", rRest)
			}

			// Seek back to cursor 1 emits "..", "c0", "c1", "c2", "c3".
			_, _ = rawLseekCall(dfd, 1, io.SeekStart)
			nFrom1, err := rawGetdents64Call(dfd, uintptr(unsafe.Pointer(&b128[0])), len(b128))
			runtime.KeepAlive(&b24)
			runtime.KeepAlive(&b128)
			if err != nil {
				t.Fatal(err)
			}
			rFrom1, _ := rawParseDirents64(b128[:nFrom1])
			if len(rFrom1) != 5 || rFrom1[0].Name != ".." || rFrom1[1].Name != "c0" {
				t.Fatalf("getdents64 from cursor 1 = %+v", rFrom1)
			}

			// Same interleaving on /proc/self/fd directory handle (where SEEK_END == 0).
			pf, err := os.OpenFile("/proc/self/fd", os.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer pf.Close()
			pfd := int(pf.Fd())
			if endProc, err := rawLseekCall(pfd, 0, io.SeekEnd); err != nil || endProc != 0 {
				t.Fatalf("/proc/self/fd SEEK_END = (%d, %v), want 0", endProc, err)
			}
			if _, err := rawGetdents64Call(pfd, uintptr(unsafe.Pointer(&b24[0])), 24); err != nil {
				t.Fatal(err)
			}
			pNames1, err := pf.Readdirnames(1)
			if err != nil || len(pNames1) != 1 {
				t.Fatalf("/proc/self/fd Readdirnames(1) = (%v, %v)", pNames1, err)
			}
			if curProc, err := rawLseekCall(pfd, 0, io.SeekCurrent); err != nil || curProc != 3 {
				t.Fatalf("/proc/self/fd cursor after Readdirnames(1) = (%d, %v), want 3", curProc, err)
			}
			// Seeking /proc/self/fd past EOF (100) must neither fail getdents64(cnt=0) nor rewind on Readdirnames(1).
			if _, err := rawLseekCall(pfd, 100, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			if nEOF0, err := rawGetdents64Call(pfd, 0, 0); err != nil || nEOF0 != 0 {
				t.Fatalf("/proc/self/fd getdents64(0, 0) at past-EOF = (%d, %v), want (0, nil)", nEOF0, err)
			}
			if _, err := pf.Readdirnames(1); !errors.Is(err, io.EOF) {
				t.Fatalf("/proc/self/fd Readdirnames(1) at past-EOF = %v, want io.EOF", err)
			}
			if curPast, err := rawLseekCall(pfd, 0, io.SeekCurrent); err != nil || curPast != 100 {
				t.Fatalf("/proc/self/fd cursor after past-EOF Readdirnames(1) = (%d, %v), want 100", curPast, err)
			}

			// 4 KiB+ GETDENTS64 buffer crossover (>32 entries and >4096 packed dirent bytes in one call).
			const wideDir = "/tmp/model_wide_dir"
			if err := os.MkdirAll(wideDir, 0o755); err != nil {
				t.Fatal(err)
			}
			const wideCount = 120
			for i := range wideCount {
				name := wideDir + "/entry_crossover_long_name_" + strconv.Itoa(100+i)
				if err := os.WriteFile(name, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			wdf, err := os.OpenFile(wideDir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer wdf.Close()
			bigDirentBuf := make([]byte, 16384)
			nWide, err := rawGetdents64Call(int(wdf.Fd()), uintptr(unsafe.Pointer(&bigDirentBuf[0])), len(bigDirentBuf))
			runtime.KeepAlive(bigDirentBuf)
			if err != nil || nWide <= 4096 {
				t.Fatalf("wide getdents64 = (%d, %v), want >4096 packed bytes", nWide, err)
			}
			wideRecs, ok := rawParseDirents64(bigDirentBuf[:nWide])
			if !ok || len(wideRecs) != 2+wideCount {
				t.Fatalf("wide getdents64 recs = (%d, ok=%v), want %d", len(wideRecs), ok, 2+wideCount)
			}

			// 2. MAP_SHARED PROT_WRITE dirtying a sparse hole updates raw LSEEK SEEK_DATA/SEEK_HOLE immediately.
			spF, err := os.OpenFile("/tmp/mmap_sparse", os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer spF.Close()
			spFD := int(spF.Fd())
			if err := rawFtruncateCall(spFD, 12288); err != nil {
				t.Fatal(err)
			}
			if _, err := rawLseekCall(spFD, 0, rawSeekData); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("all-hole SEEK_DATA = %v, want ENXIO", err)
			}
			mapped, err := syscall.Mmap(spFD, 0, 12288, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Munmap(mapped)
			mapped[4100] = 0x7f
			if dOff, err := rawLseekCall(spFD, 0, rawSeekData); err != nil || dOff != 4096 {
				t.Fatalf("after mmap store, SEEK_DATA(0) = (%d, %v), want 4096", dOff, err)
			}
			if hOff, err := rawLseekCall(spFD, 4096, rawSeekHole); err != nil || hOff != 8192 {
				t.Fatalf("after mmap store, SEEK_HOLE(4096) = (%d, %v), want 8192", hOff, err)
			}
		})
	})
}

func TestDSTRawIOFadviseDontNeedCorruptFilePlatterModel(t *testing.T) {
	dontNeed, _, _ := rawFadviseConsts()
	simulation.RunWith(505, simulation.Options{
		CrashTear: true,
	}, func() {
		const walPath = "/wal.log"
		var origHeader, origMid, origTail []byte
		simulation.Host("h", func() {
			// 3 pages: page 0 [0..4096) clean WAL header, page 1 [4096..8192) dirty page,
			// page 2 [8192..9000) partial-EOF clean page.
			origHeader = bytes.Repeat([]byte{0x11}, 4096)
			origMid = bytes.Repeat([]byte{0x22}, 4096)
			origTail = bytes.Repeat([]byte{0x33}, 808)
			full := append(append(append([]byte(nil), origHeader...), origMid...), origTail...)
			f, err := os.OpenFile(walPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(full); err != nil {
				t.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
			rootDir, err := os.Open("/")
			if err != nil {
				t.Fatal(err)
			}
			_ = rootDir.Sync()
			_ = rootDir.Close()
		})

		// Inject multiple CorruptFile platter flips until all 3 pages carry rot.
		for range 48 {
			simulation.CorruptFile("h", walPath)
		}

		var rottedHeader, rottedTail []byte
		simulation.Host("h", func() {
			rotBefore, ok := os.DSTFSNodePendingRotCount(walPath)
			if !ok || rotBefore == 0 {
				t.Fatalf("expected pending rot > 0, got (%d, %v)", rotBefore, ok)
			}

			// Warm page cache STILL serves uncorrupted bytes before FADV_DONTNEED!
			liveBefore, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(liveBefore[:4096], origHeader) || !bytes.Equal(liveBefore[8192:], origTail) {
				t.Fatal("warm page cache changed before FADV_DONTNEED or reboot")
			}

			f, err := os.OpenFile(walPath, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			fd := int(f.Fd())

			// Dirty page 1 [4096..8192) WITHOUT syncing so page 1 is dirty while page 0 and page 2 stay clean.
			dirtyByte := [1]byte{0x99}
			if _, err := rawPwrite64Call(fd, uintptr(unsafe.Pointer(&dirtyByte[0])), 1, 4100); err != nil {
				t.Fatal(err)
			}

			// Sub-page unaligned FADV_DONTNEED(100, 3000) rounds startPg up to 1 and endPg down to 0 -> empty page interval!
			if err := rawFadvise64Call(fd, 100, 3000, dontNeed); err != nil {
				t.Fatal(err)
			}
			afterSubpage, _ := os.ReadFile(walPath)
			if !bytes.Equal(afterSubpage[:4096], origHeader) {
				t.Fatal("sub-page FADV_DONTNEED evicted partial non-EOF page")
			}

			// Full-file FADV_DONTNEED(0, 0) reloads clean page 0 and clean partial-EOF page 2,
			// while leaving dirty page 1 untouched in memory (with page 1's platter rot retained).
			if err := rawFadvise64Call(fd, 0, 0, dontNeed); err != nil {
				t.Fatal(err)
			}
			afterDontNeed1, _ := os.ReadFile(walPath)
			rottedHeader = append([]byte(nil), afterDontNeed1[:4096]...)
			rottedTail = append([]byte(nil), afterDontNeed1[8192:]...)
			if bytes.Equal(rottedHeader, origHeader) && bytes.Equal(rottedTail, origTail) {
				t.Fatal("FADV_DONTNEED failed to reload platter bit-rot on clean pages")
			}
			if !bytes.Equal(afterDontNeed1[4096:4100], origMid[:4]) || afterDontNeed1[4100] != 0x99 || !bytes.Equal(afterDontNeed1[4101:8192], origMid[5:4096]) {
				t.Fatal("FADV_DONTNEED corrupted dirty page 1 in page cache")
			}

			// Repeated FADV_DONTNEED(0, 0) MUST be idempotent because rot masks on clean pages were consumed once.
			rotMid, _ := os.DSTFSNodePendingRotCount(walPath)
			if err := rawFadvise64Call(fd, 0, 0, dontNeed); err != nil {
				t.Fatal(err)
			}
			afterDontNeed2, _ := os.ReadFile(walPath)
			rotMid2, _ := os.DSTFSNodePendingRotCount(walPath)
			if !bytes.Equal(afterDontNeed2, afterDontNeed1) || rotMid2 != rotMid {
				t.Fatalf("FADV_DONTNEED was not idempotent: rot %d -> %d", rotMid, rotMid2)
			}

			// Syncing dirty page 1 rewrites page 1 sectors and heals page 1 rot so pending rot drops to 0.
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			rotAfterSync, _ := os.DSTFSNodePendingRotCount(walPath)
			if rotAfterSync != 0 {
				t.Fatalf("pending rot after rewriting & syncing dirty page = %d, want 0", rotAfterSync)
			}
		})

		// CrashHost under CrashTear=true with 0 pending rot preserves durable bytes including reloaded rot.
		simulation.CrashHost("h")
		simulation.Host("h", func() {
			afterCrash, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(afterCrash[:4096], rottedHeader) || !bytes.Equal(afterCrash[8192:], rottedTail) || afterCrash[4100] != 0x99 {
				t.Fatal("post-CrashHost durable image diverged from reloaded platter state")
			}
		})

		// Sparse-hole vs allocated zero-block rot invariants across FADV_DONTNEED and Sync:
		// Sequence A: unsynced Truncate(0)+Truncate(4096) turns a synced zero-filled block into
		// an unallocated live sparse hole; FADV_DONTNEED must NOT resurrect platter rot into the
		// live hole (SEEK_DATA stays ENXIO, st_blocks == 0), while CrashHost rolls back the
		// unsynced truncate to the durable allocated block with its platter rot intact.
		const holeA = "/zero_to_hole_unsynced"
		simulation.Host("h", func() {
			if err := os.WriteFile(holeA, make([]byte, 4096), 0o600); err != nil {
				t.Fatal(err)
			}
			fa, err := os.OpenFile(holeA, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			_ = fa.Sync()
			_ = fa.Close()
			rd, _ := os.Open("/")
			_ = rd.Sync()
			_ = rd.Close()
		})
		simulation.CorruptFile("h", holeA)
		simulation.Host("h", func() {
			fa, err := os.OpenFile(holeA, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fa.Close()
			faFD := int(fa.Fd())
			if err := rawFtruncateCall(faFD, 0); err != nil {
				t.Fatal(err)
			}
			if err := rawFtruncateCall(faFD, 4096); err != nil {
				t.Fatal(err)
			}
			if err := rawFadvise64Call(faFD, 0, 0, dontNeed); err != nil {
				t.Fatal(err)
			}
			liveHole, err := os.ReadFile(holeA)
			if err != nil || !bytes.Equal(liveHole, make([]byte, 4096)) {
				t.Fatal("FADV_DONTNEED resurrected platter rot into unsynced sparse hole")
			}
			if _, err := rawLseekCall(faFD, 0, rawSeekData); !errors.Is(err, syscall.ENXIO) {
				t.Fatalf("unsynced sparse hole SEEK_DATA after FADV_DONTNEED = %v, want ENXIO", err)
			}
			var stA syscall.Stat_t
			if err := syscall.Fstat(faFD, &stA); err != nil || stA.Blocks != 0 {
				t.Fatalf("unsynced sparse hole Blocks = (%d, %v), want 0", stA.Blocks, err)
			}
		})
		simulation.CrashHost("h")
		simulation.Host("h", func() {
			restoredA, err := os.ReadFile(holeA)
			if err != nil || bytes.Equal(restoredA, make([]byte, 4096)) {
				t.Fatal("unsynced truncate hole should roll back to rotted durable block on CrashHost")
			}
		})

		// Sequence B: synced Truncate(0)+Truncate(4096)+Sync frees the durable allocated block
		// into a durable sparse hole, clearing pending rot so CrashHost preserves an all-zero hole.
		const holeB = "/zero_to_hole_synced"
		simulation.Host("h", func() {
			if err := os.WriteFile(holeB, make([]byte, 4096), 0o600); err != nil {
				t.Fatal(err)
			}
			fb, err := os.OpenFile(holeB, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			_ = fb.Sync()
			_ = fb.Close()
			rd, _ := os.Open("/")
			_ = rd.Sync()
			_ = rd.Close()
		})
		simulation.CorruptFile("h", holeB)
		simulation.Host("h", func() {
			fb, err := os.OpenFile(holeB, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			fbFD := int(fb.Fd())
			_ = rawFtruncateCall(fbFD, 0)
			_ = rawFtruncateCall(fbFD, 4096)
			if err := fb.Sync(); err != nil {
				t.Fatal(err)
			}
			_ = fb.Close()
			if rotB, ok := os.DSTFSNodePendingRotCount(holeB); !ok || rotB != 0 {
				t.Fatalf("synced sparse hole retained pending rot = (%d, %v), want 0", rotB, ok)
			}
		})
		simulation.CrashHost("h")
		simulation.Host("h", func() {
			restoredB, err := os.ReadFile(holeB)
			if err != nil || !bytes.Equal(restoredB, make([]byte, 4096)) {
				t.Fatal("synced sparse hole materialized stale platter rot on CrashHost")
			}
			var stB syscall.Stat_t
			if err := syscall.Stat(holeB, &stB); err != nil || stB.Blocks != 0 {
				t.Fatalf("post-crash synced sparse hole Blocks = (%d, %v), want 0", stB.Blocks, err)
			}
		})
	})
}
