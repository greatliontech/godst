// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package conformance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"testing/simulation"
	"time"
)

func fifoAllowlist() []allowEntry {
	return nil
}

func fifoOpenModesAndDACPart(baseDir string, addPart func(string, string)) {
	const flagMask = 0x3 | syscall.O_NONBLOCK | syscall.O_APPEND

	dirF, err := os.OpenFile(baseDir, confOPath|syscall.O_DIRECTORY, 0)
	if err != nil {
		addPart("dir", errClass(err))
		return
	}
	defer dirF.Close()

	f1 := baseDir + "/f1"
	mk1 := syscall.Mknod(f1, syscall.S_IFIFO|0o600, 0)
	_ = os.Chmod(f1, 0o600)
	mkDup := syscall.Mknod(f1, syscall.S_IFIFO|0o600, 0)
	mkAt := syscall.Mknodat(int(dirF.Fd()), "f_at", syscall.S_IFIFO|0o600, 0)
	_ = os.Chmod(baseDir+"/f_at", 0o600)
	mkMiss := syscall.Mknod(baseDir+"/no_dir/f", syscall.S_IFIFO|0o600, 0)
	addPart("mknod", fmt.Sprintf("%s/%s/%s/%s", errClass(mk1), errClass(mkDup), errClass(mkAt), errClass(mkMiss)))

	// O_WRONLY|O_NONBLOCK without readers returns ENXIO via OpenFile and raw openat.
	_, enxioOpen := os.OpenFile(f1, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	_, enxioRaw := confRawOpenat(int(dirF.Fd()), "f1", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	addPart("enxio", errClass(enxioOpen)+"/"+errClass(enxioRaw))

	// Invalid flag combinations on existing FIFO nodes.
	_, acc3Err := os.OpenFile(f1, 0x3|syscall.O_NONBLOCK, 0)
	_, odirErr := os.OpenFile(f1, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECT, 0)
	_, dirFlagErr := os.OpenFile(f1, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	_, exclErr := os.OpenFile(f1, os.O_RDONLY|syscall.O_NONBLOCK|os.O_CREATE|os.O_EXCL, 0o600)
	addPart("badflags", fmt.Sprintf("acc3:%s,odir:%s,dir:%s,excl:%s",
		errClass(acc3Err), errClass(odirErr), errClass(dirFlagErr), errClass(exclErr)))

	// O_PATH on S_IFIFO does not count as a stream reader or writer.
	opF, opErr := os.OpenFile(f1, confOPath, 0)
	if opErr != nil {
		addPart("opath", errClass(opErr))
		return
	}
	opFD := int(opF.Fd())
	_, enxioWhileOPath := os.OpenFile(f1, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	mkOnFifoErr := syscall.Mknodat(opFD, "child", syscall.S_IFIFO|0o600, 0)
	var dirStfs, fifoStfs syscall.Statfs_t
	_ = syscall.Fstatfs(int(dirF.Fd()), &dirStfs)
	opStfsErr := syscall.Fstatfs(opFD, &fifoStfs)
	var b4 [4]byte
	_, opRdErr := opF.Read(b4[:])
	opFlkErr := syscall.Flock(opFD, syscall.LOCK_EX|syscall.LOCK_NB)
	_ = opF.Close()
	addPart("opath", fmt.Sprintf("enxio:%s,mkat:%s,fs:%s/%v/%v,rd:%s,flk:%s",
		errClass(enxioWhileOPath), errClass(mkOnFifoErr), errClass(opStfsErr),
		fifoStfs.Type == dirStfs.Type, fifoStfs.Type != 0x50495045,
		errClass(opRdErr), errClass(opFlkErr)))

	// O_RDONLY|O_NONBLOCK succeeds with 0 writers, reads immediate EOF, and admits O_WRONLY|O_NONBLOCK.
	roF, roErr := os.OpenFile(f1, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if roErr != nil {
		addPart("ronb", errClass(roErr))
		return
	}
	roN, roRdErr := roF.Read(b4[:])
	woF, woErr := os.OpenFile(f1, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	var roFL, woFL int
	if woF != nil {
		_, _ = woF.Write([]byte("ok"))
		rcR, _ := roF.SyscallConn()
		_ = rcR.Control(func(fd uintptr) { roFL, _ = confRawFcntl(int(fd), syscall.F_GETFL, 0) })
		rcW, _ := woF.SyscallConn()
		_ = rcW.Control(func(fd uintptr) { woFL, _ = confRawFcntl(int(fd), syscall.F_GETFL, 0) })
		_ = woF.Close()
	}
	roN2, roRd2 := roF.Read(b4[:])
	_ = roF.Close()
	addPart("ronb", fmt.Sprintf("eof:%d/%s,wo:%s,fl:%#x/%#x,got:%d:%s/%s",
		roN, errClass(roRdErr), errClass(woErr), roFL&flagMask, woFL&flagMask,
		roN2, string(b4[:max(roN2, 0)]), errClass(roRd2)))

	// O_RDWR succeeds with 0 prior peers without blocking or ENXIO.
	rwF, rwErr := os.OpenFile(f1, os.O_RDWR, 0)
	if rwF != nil {
		_, _ = rwF.Write([]byte("rw!"))
		n, rerr := rwF.Read(b4[:])
		_ = rwF.Close()
		addPart("rdwr", fmt.Sprintf("open:%s,got:%d:%s/%s", errClass(rwErr), n, string(b4[:max(n, 0)]), errClass(rerr)))
	} else {
		addPart("rdwr", errClass(rwErr))
	}

	// DAC EACCES precedence (runs ahead of ENXIO) and O_TRUNC write-permission check.
	if !hostIsRoot {
		_ = os.Chmod(f1, 0o000)
		_, d0R := os.OpenFile(f1, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		_, d0W := os.OpenFile(f1, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		_, d0RW := os.OpenFile(f1, os.O_RDWR|syscall.O_NONBLOCK, 0)
		d0OP, d0OPErr := os.OpenFile(f1, confOPath, 0)
		if d0OP != nil {
			_ = d0OP.Close()
		}
		_ = os.Chmod(f1, 0o400)
		d4R, d4RErr := os.OpenFile(f1, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		_, d4RTrunc := os.OpenFile(f1, os.O_RDONLY|syscall.O_NONBLOCK|os.O_TRUNC, 0)
		_, d4W := os.OpenFile(f1, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		_ = os.Chmod(f1, 0o600)
		d6W, _ := os.OpenFile(f1, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		_, _ = d6W.Write([]byte("keep"))
		_ = d6W.Close()
		_ = os.Chmod(f1, 0o200)
		d2WT, d2WTErr := os.OpenFile(f1, os.O_WRONLY|syscall.O_NONBLOCK|os.O_TRUNC, 0)
		if d2WT != nil {
			_, _ = d2WT.Write([]byte("!"))
			_ = d2WT.Close()
		}
		var keepBuf [8]byte
		kn, kerr := d4R.Read(keepBuf[:])
		_ = d4R.Close()
		_ = os.Chmod(f1, 0o600)
		addPart("dac", fmt.Sprintf("000:%s/%s/%s/%s,400:%s/%s/%s,200trunc:%s/%s:%s",
			errClass(d0R), errClass(d0W), errClass(d0RW), errClass(d0OPErr),
			errClass(d4RErr), errClass(d4RTrunc), errClass(d4W),
			errClass(d2WTErr), string(keepBuf[:max(kn, 0)]), errClass(kerr)))
	}
}

func fifoGenerationsLinksLocksAndProcFDPart(baseDir string, addPart func(string, string)) {
	fg := baseDir + "/fgen"
	_ = syscall.Mknod(fg, syscall.S_IFIFO|0o600, 0)
	_ = os.Chmod(fg, 0o600)

	// Multi-generation buffer retention:
	// 1) writers 1 -> 0 -> 1 while reader stays open keeps buffered bytes and resumes reading.
	r1, _ := os.OpenFile(fg, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	w1, _ := os.OpenFile(fg, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	_, _ = w1.Write([]byte("gen1-tail"))
	_ = w1.Close()
	var b4 [4]byte
	n1, e1 := r1.Read(b4[:])
	part1 := string(b4[:max(n1, 0)])
	w2, w2Err := os.OpenFile(fg, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	_, _ = w2.Write([]byte("+gen2"))
	var b16 [16]byte
	n2, e2 := r1.Read(b16[:])
	part2 := string(b16[:max(n2, 0)])

	// 2) readers 1 -> 0 while w2 stays open: w2 gets EPIPE while readers == 0,
	// buffered bytes stay live, and opening r2 reads them and re-enables w2 writes.
	_, _ = w2.Write([]byte("held-across-zero-readers"))
	_ = r1.Close()
	_, epipeWhileNoReader := w2.Write([]byte("!"))
	zN, zErr := w2.Write(nil)
	r2, r2Err := os.OpenFile(fg, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	var b32 [32]byte
	n3, e3 := r2.Read(b32[:])
	part3 := string(b32[:max(n3, 0)])
	_, resumeWErr := w2.Write([]byte("resume"))
	n4, e4 := r2.Read(b32[:])
	part4 := string(b32[:max(n4, 0)])

	// 3) Dropping BOTH readers and writers to 0 discards unread buffered bytes.
	_, _ = w2.Write([]byte("discarded-on-full-close"))
	_ = r2.Close()
	_ = w2.Close()
	r3, _ := os.OpenFile(fg, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	n5, e5 := r3.Read(b32[:])
	_ = r3.Close()
	addPart("retention", fmt.Sprintf("w01:%s/%s/%s/%s/%s,r01:%s/%d:%s/%s/%s/%s/%s/%s:%s,drop00:%d/%s",
		part1, errClass(e1), errClass(w2Err), part2, errClass(e2),
		errClass(epipeWhileNoReader), zN, errClass(zErr), errClass(r2Err), part3, errClass(e3),
		errClass(resumeWErr), part4, errClass(e4), n5, errClass(e5)))

	// Hardlinks share one FIFO node and stream, nlink=2.
	fgHard := baseDir + "/fgen_hard"
	lkErr := os.Link(fg, fgHard)
	fiA, _ := os.Stat(fg)
	fiB, _ := os.Stat(fgHard)
	var nlinkA uint64
	if st, ok := fiA.Sys().(*syscall.Stat_t); ok && st != nil {
		nlinkA = uint64(st.Nlink)
	}
	hr, _ := os.OpenFile(fg, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	hw, _ := os.OpenFile(fgHard, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	_, _ = hw.Write([]byte("via-hardlink"))
	hn, herr := hr.Read(b32[:])

	// Flock and F_OFD_*LK across the two paths, plus Fstatfs, xattr, mmap, fallocate.
	hrFD := int(hr.Fd())
	hwFD := int(hw.Fd())
	flkA := syscall.Flock(hrFD, syscall.LOCK_EX|syscall.LOCK_NB)
	flkB := syscall.Flock(hwFD, syscall.LOCK_EX|syscall.LOCK_NB)
	_ = syscall.Flock(hrFD, syscall.LOCK_UN)
	ofdA := syscall.FcntlFlock(uintptr(hrFD), confFOfdSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 8})
	ofdB := syscall.FcntlFlock(uintptr(hwFD), confFOfdSetlk, &syscall.Flock_t{Type: syscall.F_WRLCK, Start: 0, Len: 8})
	_ = syscall.FcntlFlock(uintptr(hrFD), confFOfdSetlk, &syscall.Flock_t{Type: syscall.F_UNLCK, Start: 0, Len: 0})
	xSet := rawSetxattrPath(fg, "user.k", []byte("v"), 0, false)
	_, xGet := rawGetxattrPath(fg, "user.k", b16[:], len(b16), false)
	xListN, xListErr := rawListxattrPath(fg, b16[:], len(b16), false)
	xRm := rawRemovexattrPath(fg, "user.k", false)
	_, mmWriteRO := syscall.Mmap(hrFD, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	_, mmReadRO := syscall.Mmap(hrFD, 0, 4096, syscall.PROT_READ, syscall.MAP_PRIVATE)
	faRO := syscall.Fallocate(hrFD, 0, 0, 4)
	faWO := syscall.Fallocate(hwFD, 0, 0, 4)
	_ = hr.Close()
	_ = hw.Close()
	addPart("hardlink.meta", fmt.Sprintf("lk:%s,same:%v,nl:%d,io:%s/%s,flk:%s/%s,ofd:%s/%s,x:%s/%s/%d:%s/%s,mm:%s/%s,fa:%s/%s",
		errClass(lkErr), os.SameFile(fiA, fiB), nlinkA, string(b32[:max(hn, 0)]), errClass(herr),
		errClass(flkA), errClass(flkB), errClass(ofdA), errClass(ofdB),
		errClass(xSet), errClass(xGet), xListN, errClass(xListErr), errClass(xRm),
		errClass(mmWriteRO), errClass(mmReadRO), errClass(faRO), errClass(faWO)))

	// /proc/self/fd tid_fd_mode (0000, 0500, 0300, 0700) and linked + unlinked reopen.
	fu := baseDir + "/funlink"
	_ = syscall.Mknod(fu, syscall.S_IFIFO|0o600, 0)
	_ = os.Chmod(fu, 0o600)
	fOP, _ := os.OpenFile(fu, confOPath, 0)
	fRO, _ := os.OpenFile(fu, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	fWO, _ := os.OpenFile(fu, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	fRW, _ := os.OpenFile(fu, os.O_RDWR|syscall.O_NONBLOCK, 0)
	lmOP, _ := os.Lstat(fmt.Sprintf("/proc/self/fd/%d", fOP.Fd()))
	lmRO, _ := os.Lstat(fmt.Sprintf("/proc/self/fd/%d", fRO.Fd()))
	lmWO, _ := os.Lstat(fmt.Sprintf("/proc/self/fd/%d", fWO.Fd()))
	lmRW, _ := os.Lstat(fmt.Sprintf("/proc/self/fd/%d", fRW.Fd()))
	_ = fWO.Close()
	_ = fRW.Close()

	// Unlink the FIFO dirent while fOP and fRO keep the node open, then reopen
	// a writer through /proc/self/fd/<fOP.Fd()> and stream bytes to fRO.
	_ = os.Remove(fu)
	opLink := fmt.Sprintf("/proc/self/fd/%d", fOP.Fd())
	rlUnlinked, rlErr := os.Readlink(opLink)
	reopenW, reopenErr := os.OpenFile(opLink, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	var unlinkedGot string
	if reopenW != nil {
		_, _ = reopenW.Write([]byte("unlinked-stream"))
		_ = reopenW.Close()
		un, _ := fRO.Read(b32[:])
		unlinkedGot = string(b32[:max(un, 0)])
	}
	_ = fRO.Close()
	// With all stream handles closed, O_WRONLY|O_NONBLOCK via O_PATH magic link sees ENXIO.
	_, unlinkedENXIO := os.OpenFile(opLink, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	_ = fOP.Close()
	addPart("procfd", fmt.Sprintf("lm:%04o/%04o/%04o/%04o,rl:%s/%v,re:%s/%s,enxio:%s",
		lmOP.Mode().Perm(), lmRO.Mode().Perm(), lmWO.Mode().Perm(), lmRW.Mode().Perm(),
		errClass(rlErr), strings.Contains(rlUnlinked, "funlink"),
		errClass(reopenErr), unlinkedGot, errClass(unlinkedENXIO)))
}

func fifoCoverageProbe(label string) op {
	return op{
		name: fmt.Sprintf("fifo-coverage-probe(%q)", label),
		run: func(w *world) outcome {
			baseDir := w.path("_fifo_cov")
			_ = os.RemoveAll(baseDir)
			if err := os.MkdirAll(baseDir, 0o755); err != nil {
				return outcome{Err: errClass(err), N: -1}
			}
			defer os.RemoveAll(baseDir)

			var parts []string
			addPart := func(k, v string) {
				parts = append(parts, k+"="+v)
			}
			fifoOpenModesAndDACPart(baseDir, addPart)
			fifoGenerationsLinksLocksAndProcFDPart(baseDir, addPart)
			return outcome{N: -1, State: strings.Join(parts, " ")}
		},
	}
}

func fifoMknodOp(rel string, perm uint32) op {
	return op{
		name: fmt.Sprintf("fifo-mknod(%q, %04o)", rel, perm),
		run: func(w *world) outcome {
			p := w.path(rel)
			if err := syscall.Mknod(p, syscall.S_IFIFO|perm, 0); err != nil {
				return outcome{Err: errClass(err), N: -1}
			}
			return outcome{Err: errClass(os.Chmod(p, os.FileMode(perm))), N: -1}
		},
	}
}

func fifoOpenSlotOp(rel string, flag int) op {
	return op{
		name: fmt.Sprintf("fifo-open(%q, %#x)", rel, flag),
		run: func(w *world) outcome {
			f, err := os.OpenFile(w.path(rel), flag, 0)
			w.files = append(w.files, f)
			return outcome{Err: errClass(err), N: -1}
		},
	}
}

func fifoReopenViaProcOp(slot int, flag int) op {
	return op{
		name: fmt.Sprintf("fifo-reopen-procfd(slot %d, %#x)", slot, flag),
		run: func(w *world) outcome {
			src := slotFile(w, slot)
			if src == nil {
				w.files = append(w.files, nil)
				return outcome{Err: nilSlot, N: -1}
			}
			f, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", src.Fd()), flag, 0)
			w.files = append(w.files, f)
			return outcome{Err: errClass(err), N: -1}
		},
	}
}

type fifoNodeModel struct {
	names    []string
	buffered int
	rSlots   []int
	wSlots   []int
	rwSlots  []int
	opSlots  []int
}

func (m *fifoNodeModel) readers() int { return len(m.rSlots) + len(m.rwSlots) }
func (m *fifoNodeModel) writers() int { return len(m.wSlots) + len(m.rwSlots) }

type fifoGen struct {
	rng    *rand.Rand
	ops    []op
	nSlots int
	nodes  []fifoNodeModel
	seq    int
}

func (g *fifoGen) add(o op) { g.ops = append(g.ops, o) }

func (g *fifoGen) nextName(prefix string) string {
	g.seq++
	return fmt.Sprintf("%s_%d", prefix, g.seq)
}

func (g *fifoGen) newFIFO() {
	name := g.nextName("fifo")
	g.add(fifoMknodOp(name, 0o600))
	g.nodes = append(g.nodes, fifoNodeModel{names: []string{name}})
}

func (g *fifoGen) pickName(m *fifoNodeModel) string {
	return m.names[g.rng.IntN(len(m.names))]
}

func (g *fifoGen) step() {
	if len(g.nodes) == 0 {
		g.newFIFO()
		return
	}
	m := &g.nodes[g.rng.IntN(len(g.nodes))]
	r := g.rng.IntN(100)
	switch {
	case r < 18: // open a new reader, writer, rdwr, or O_PATH handle
		name := g.pickName(m)
		switch g.rng.IntN(4) {
		case 0:
			g.add(fifoOpenSlotOp(name, os.O_RDONLY|syscall.O_NONBLOCK))
			m.rSlots = append(m.rSlots, g.nSlots)
			g.nSlots++
		case 1:
			g.add(fifoOpenSlotOp(name, os.O_WRONLY|syscall.O_NONBLOCK))
			if m.readers() > 0 {
				m.wSlots = append(m.wSlots, g.nSlots)
			}
			g.nSlots++
		case 2:
			g.add(fifoOpenSlotOp(name, os.O_RDWR|syscall.O_NONBLOCK))
			m.rwSlots = append(m.rwSlots, g.nSlots)
			g.nSlots++
		default:
			g.add(fifoOpenSlotOp(name, confOPath))
			m.opSlots = append(m.opSlots, g.nSlots)
			g.nSlots++
		}
	case r < 44: // write on a writer or rdwr handle
		var slot int
		switch {
		case len(m.wSlots) > 0 && (len(m.rwSlots) == 0 || g.rng.IntN(2) == 0):
			slot = m.wSlots[g.rng.IntN(len(m.wSlots))]
		case len(m.rwSlots) > 0:
			slot = m.rwSlots[g.rng.IntN(len(m.rwSlots))]
		default:
			g.add(fifoOpenSlotOp(g.pickName(m), os.O_WRONLY|syscall.O_NONBLOCK))
			if m.readers() > 0 {
				m.wSlots = append(m.wSlots, g.nSlots)
			}
			g.nSlots++
			return
		}
		sz := 1 + g.rng.IntN(1024)
		if g.rng.IntN(8) == 0 {
			sz = pipeBuf + 1 + g.rng.IntN(1024)
		}
		if g.rng.IntN(10) == 0 {
			sz = 0
		}
		if m.readers() == 0 {
			// EPIPE on >0 write, (0, nil) on 0-byte write.
			g.add(pipeWrite(slot, pat(sz, byte(g.rng.IntN(256))), 0))
			return
		}
		if m.buffered+sz <= pipeCap {
			g.add(pipeWrite(slot, pat(sz, byte(g.rng.IntN(256))), 0))
			m.buffered += sz
		}
	case r < 70: // read on a reader or rdwr handle
		var slot int
		switch {
		case len(m.rSlots) > 0 && (len(m.rwSlots) == 0 || g.rng.IntN(2) == 0):
			slot = m.rSlots[g.rng.IntN(len(m.rSlots))]
		case len(m.rwSlots) > 0:
			slot = m.rwSlots[g.rng.IntN(len(m.rwSlots))]
		default:
			g.add(fifoOpenSlotOp(g.pickName(m), os.O_RDONLY|syscall.O_NONBLOCK))
			m.rSlots = append(m.rSlots, g.nSlots)
			g.nSlots++
			return
		}
		n := 1 + g.rng.IntN(1024)
		if g.rng.IntN(10) == 0 {
			n = 0
		}
		switch {
		case n == 0:
			g.add(pipeRead(slot, 0, 0))
		case m.buffered > 0:
			g.add(pipeRead(slot, n, 0))
			m.buffered -= min(n, m.buffered)
		case m.writers() == 0:
			g.add(pipeRead(slot, n, 0)) // EOF
		default:
			g.add(pipeRead(slot, n, guardBlock))
		}
	case r < 82: // close one open handle (testing multi-generation 1->0->1 and 0&&0 discard)
		switch {
		case len(m.rSlots) > 0 && g.rng.IntN(3) == 0:
			idx := g.rng.IntN(len(m.rSlots))
			g.add(fsClose(m.rSlots[idx]))
			m.rSlots = append(m.rSlots[:idx], m.rSlots[idx+1:]...)
		case len(m.wSlots) > 0 && g.rng.IntN(2) == 0:
			idx := g.rng.IntN(len(m.wSlots))
			g.add(fsClose(m.wSlots[idx]))
			m.wSlots = append(m.wSlots[:idx], m.wSlots[idx+1:]...)
		case len(m.rwSlots) > 0:
			idx := g.rng.IntN(len(m.rwSlots))
			g.add(fsClose(m.rwSlots[idx]))
			m.rwSlots = append(m.rwSlots[:idx], m.rwSlots[idx+1:]...)
		case len(m.opSlots) > 0:
			idx := g.rng.IntN(len(m.opSlots))
			g.add(fsClose(m.opSlots[idx]))
			m.opSlots = append(m.opSlots[:idx], m.opSlots[idx+1:]...)
		default:
			g.newFIFO()
			return
		}
		if m.readers() == 0 && m.writers() == 0 {
			m.buffered = 0
		}
	case r < 90: // hardlink or /proc/self/fd reopen
		if len(m.opSlots) > 0 && g.rng.IntN(2) == 0 {
			opSlot := m.opSlots[g.rng.IntN(len(m.opSlots))]
			g.add(fifoReopenViaProcOp(opSlot, os.O_RDONLY|syscall.O_NONBLOCK))
			m.rSlots = append(m.rSlots, g.nSlots)
			g.nSlots++
		} else if len(m.names) < 3 {
			alias := g.nextName("fifo_ln")
			g.add(fsLink(g.pickName(m), alias))
			m.names = append(m.names, alias)
		} else {
			g.add(fsLstat(g.pickName(m), false))
		}
	default: // stat / seek / samefile / create additional FIFO
		if len(g.nodes) < 4 && g.rng.IntN(3) == 0 {
			g.newFIFO()
		} else if len(m.rSlots) > 0 {
			slot := m.rSlots[0]
			if g.rng.IntN(2) == 0 {
				g.add(pipeStatFull(slot))
			} else {
				g.add(fsSeek(slot, 0, io.SeekStart))
			}
		} else {
			g.add(fsLstat(g.pickName(m), false))
		}
	}
}

func genFIFOOps(seed uint64, n int) []op {
	g := &fifoGen{rng: rand.New(rand.NewPCG(seed, 0xF1F0))}
	g.add(fifoCoverageProbe("base"))
	g.newFIFO()
	for range n {
		g.step()
	}
	return g.ops
}

func TestDSTConformanceFIFOs(t *testing.T) {
	allow := fifoAllowlist()
	fired := make(map[string]int)
	for _, seed := range sweepSeeds(t) {
		ops := genFIFOOps(seed, 120)
		host := runOpsHost(t, ops)
		sim := runOpsSim(t, seed, ops)
		if d := diffOutcomes(ops, host, sim, allow, fired); d != nil {
			reportDivergence(t, "fifos", seed, ops, d)
			return
		}
	}
	checkAllowlistCoverage(t, allow, fired)
}

func runFIFORendezvousScenario(dir, kind string) string {
	p := dir + "/rv_" + kind
	if err := syscall.Mknod(p, syscall.S_IFIFO|0o600, 0); err != nil {
		return "mknod:" + errClass(err)
	}
	_ = os.Chmod(p, 0o600)

	switch kind {
	case "reader-waits-for-writer":
		done := make(chan string, 1)
		go func() {
			time.Sleep(30 * time.Millisecond)
			w, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				done <- "wopen:" + errClass(err)
				return
			}
			_, werr := w.Write([]byte("hello-rv"))
			_ = w.Close()
			done <- "w:" + errClass(werr)
		}()
		r, err := os.OpenFile(p, os.O_RDONLY, 0)
		if err != nil {
			return "ropen:" + errClass(err)
		}
		data, rerr := io.ReadAll(r)
		_ = r.Close()
		return fmt.Sprintf("r:%s/%s,%s", string(data), errClass(rerr), <-done)

	case "writer-waits-for-reader":
		done := make(chan string, 1)
		go func() {
			time.Sleep(30 * time.Millisecond)
			r, err := os.OpenFile(p, os.O_RDONLY, 0)
			if err != nil {
				done <- "ropen:" + errClass(err)
				return
			}
			data, rerr := io.ReadAll(r)
			_ = r.Close()
			done <- fmt.Sprintf("r:%s/%s", string(data), errClass(rerr))
		}()
		w, err := os.OpenFile(p, os.O_WRONLY, 0)
		if err != nil {
			return "wopen:" + errClass(err)
		}
		_, werr := w.Write([]byte("writer-first"))
		_ = w.Close()
		return fmt.Sprintf("w:%s,%s", errClass(werr), <-done)

	case "rapid-writer-open-write-close":
		wClosed := make(chan struct{})
		go func() {
			defer close(wClosed)
			time.Sleep(30 * time.Millisecond)
			w, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err == nil {
				_, _ = w.Write([]byte("flash"))
				_ = w.Close()
			}
		}()
		r, err := os.OpenFile(p, os.O_RDONLY, 0)
		if err != nil {
			<-wClosed
			return "ropen:" + errClass(err)
		}
		data, rerr := io.ReadAll(r)
		_ = r.Close()
		<-wClosed
		return fmt.Sprintf("r:%s/%s", string(data), errClass(rerr))

	case "rapid-reader-open-close":
		rClosed := make(chan struct{})
		go func() {
			defer close(rClosed)
			time.Sleep(30 * time.Millisecond)
			r, err := os.OpenFile(p, os.O_RDONLY, 0)
			if err == nil {
				_ = r.Close()
			}
		}()
		w, err := os.OpenFile(p, os.O_WRONLY, 0)
		<-rClosed
		if err != nil {
			return "wopen:" + errClass(err)
		}
		_, werr := w.Write([]byte("late"))
		_ = w.Close()
		return "w:" + errClass(werr)
	}
	return "unknown"
}

func TestDSTConformanceFIFORendezvousAndBlocking(t *testing.T) {
	for _, kind := range []string{
		"reader-waits-for-writer",
		"writer-waits-for-reader",
		"rapid-writer-open-write-close",
		"rapid-reader-open-close",
	} {
		t.Run(kind, func(t *testing.T) {
			hostDir := t.TempDir()
			hostRes := runFIFORendezvousScenario(hostDir, kind)
			var simRes string
			simulation.Run(1, func() {
				_ = os.MkdirAll("/tmp/rv", 0o755)
				simRes = runFIFORendezvousScenario("/tmp/rv", kind)
			})
			if hostRes != simRes {
				t.Fatalf("%s mismatch:\n  host: %s\n   sim: %s", kind, hostRes, simRes)
			}
		})
	}
}

func runFIFOReadonlyMountScenario(base string) []string {
	var rows []string
	add := func(k, v string) { rows = append(rows, k+"="+v) }

	mnt := base + "/mnt"
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		return []string{"mkdir:" + errClass(err)}
	}
	if err := syscall.Mount("tmpfs", mnt, "tmpfs", 0, ""); err != nil {
		return []string{"mount:" + errClass(err)}
	}
	defer syscall.Unmount(mnt, syscall.MNT_DETACH)

	fifoPath := mnt + "/ipc.fifo"
	if err := syscall.Mknod(fifoPath, syscall.S_IFIFO|0o600, 0); err != nil {
		return []string{"mknod:" + errClass(err)}
	}
	_ = os.Chmod(fifoPath, 0o600)
	fixedT := time.Unix(1700000555, 0)
	_ = os.Chtimes(fifoPath, fixedT, fixedT)

	// Open O_RDWR and O_WRONLY BEFORE MS_REMOUNT|MS_RDONLY: FIFO handles never
	// increment superblock/vfsmount writer counts, so remounting read-only succeeds.
	preRW, preRWErr := os.OpenFile(fifoPath, os.O_RDWR|syscall.O_NONBLOCK, 0)
	preW, preWErr := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	add("pre.open", errClass(preRWErr)+"/"+errClass(preWErr))

	remountErr := syscall.Mount("", mnt, "", syscall.MS_REMOUNT|syscall.MS_RDONLY, "")
	add("remount.ro", errClass(remountErr))

	// Metadata mutations on MS_RDONLY fail with EROFS, whereas opening and
	// streaming through an existing S_IFIFO (even with O_TRUNC) succeeds and
	// leaves the frozen MS_RDONLY mtime untouched.
	add("ro.mknod", errClass(syscall.Mknod(mnt+"/new.fifo", syscall.S_IFIFO|0o600, 0)))
	add("ro.chmod", errClass(os.Chmod(fifoPath, 0o644)))

	roR, roRErr := os.OpenFile(fifoPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	roW, roWErr := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK|os.O_TRUNC, 0)
	var got string
	if roR != nil && roW != nil {
		_, werr := roW.Write([]byte("ro-fifo-ipc"))
		var buf [32]byte
		rn, rerr := roR.Read(buf[:])
		got = fmt.Sprintf("%s/%s:%s", errClass(werr), string(buf[:max(rn, 0)]), errClass(rerr))
	}
	if roR != nil {
		_ = roR.Close()
	}
	if roW != nil {
		_ = roW.Close()
	}
	if preW != nil {
		_ = preW.Close()
	}
	if preRW != nil {
		_ = preRW.Close()
	}
	fiAfter, stErr := os.Stat(fifoPath)
	mtimeFrozen := stErr == nil && fiAfter.ModTime().Unix() == fixedT.Unix()
	add("ro.ipc", fmt.Sprintf("open:%s/%s,io:%s,frozen:%v", errClass(roRErr), errClass(roWErr), got, mtimeFrozen))
	return rows
}

func TestDSTConformanceFIFOReadonlyMount(t *testing.T) {
	const capSysAdmin uintptr = 21
	if os.Getenv("DST_FIFO_RO_MOUNT_HELPER") == "1" {
		base, err := os.MkdirTemp("", "dst-fifo-ro-*")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		defer os.RemoveAll(base)
		rows := runFIFOReadonlyMountScenario(base)
		enc, err := json.Marshal(rows)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		_, _ = os.Stdout.Write(append([]byte("DST_FIFO_RO_ROWS:"), append(enc, '\n')...))
		return
	}

	cmd := exec.Command("/proc/self/exe", "-test.run=^TestDSTConformanceFIFOReadonlyMount$")
	cmd.Env = append(os.Environ(), "DST_FIFO_RO_MOUNT_HELPER=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 7777, HostID: os.Getgid(), Size: 1}},
		AmbientCaps: []uintptr{capSysAdmin},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EACCES) {
			t.Skipf("unprivileged CLONE_NEWUSER|CLONE_NEWNS unavailable on host: %v", err)
		}
		t.Fatalf("host mount helper failed: %v\n%s", err, out)
	}
	var hostRows []string
	for _, line := range bytes.Split(out, []byte("\n")) {
		if after, ok := bytes.CutPrefix(line, []byte("DST_FIFO_RO_ROWS:")); ok {
			if err := json.Unmarshal(after, &hostRows); err != nil {
				t.Fatalf("Unmarshal host rows: %v", err)
			}
			break
		}
	}
	if len(hostRows) == 0 {
		t.Fatalf("host helper produced zero rows:\n%s", out)
	}

	var simRows []string
	simulation.Run(1, func() {
		simulation.Host("h", func() {
			simRows = runFIFOReadonlyMountScenario("/tmp/ro_fifo")
		})
	})

	if len(hostRows) != len(simRows) {
		t.Fatalf("row count mismatch: host=%v sim=%v", hostRows, simRows)
	}
	for i := range hostRows {
		if hostRows[i] != simRows[i] {
			t.Errorf("row %d mismatch:\n  host: %s\n   sim: %s", i, hostRows[i], simRows[i])
		}
	}
}
