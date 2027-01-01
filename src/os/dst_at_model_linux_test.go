// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst && linux

package os_test

import (
	"errors"
	"math/rand/v2"
	"os"
	"slices"
	"syscall"
	"testing"
	"testing/simulation"
	"unsafe"
)

type atModelKind uint8

const (
	atKindReg atModelKind = iota + 1
	atKindDir
	atKindSym
	atKindFIFO
)

type atModelNode struct {
	id        int
	kind      atModelKind
	perm      uint32
	nlink     int
	size      int64
	mtimeSec  int64
	mtimeNsec int64
	target    string
	parent    *atModelNode
	name      string
	entries   map[string]*atModelNode
	unlinked  bool
}

type atModelHandle struct {
	fd    int
	opath bool
	node  *atModelNode
}

type atModel struct {
	t       *testing.T
	seed    uint64
	rng     *rand.Rand
	nextID  int
	baseDir *atModelNode
	dirs    []*atModelNode
	handles []*atModelHandle
	cwd     *atModelNode
}

func (m *atModel) dirPath(d *atModelNode) (string, bool) {
	if d.unlinked {
		return "", false
	}
	if d == m.baseDir {
		return "/tmp/at_model", true
	}
	var parts []string
	for cur := d; cur != nil && cur != m.baseDir; cur = cur.parent {
		if cur.unlinked || cur.parent == nil || cur.parent.entries[cur.name] != cur {
			return "", false
		}
		parts = append(parts, cur.name)
	}
	p := "/tmp/at_model"
	for i := len(parts) - 1; i >= 0; i-- {
		p += "/" + parts[i]
	}
	return p, true
}

func (m *atModel) pickAnchorDir() (dfd int, dir *atModelNode) {
	var dirHandles []*atModelHandle
	for _, h := range m.handles {
		if h.node.kind == atKindDir && !h.node.unlinked {
			dirHandles = append(dirHandles, h)
		}
	}
	if len(dirHandles) > 0 && m.rng.IntN(4) != 0 {
		h := dirHandles[m.rng.IntN(len(dirHandles))]
		return h.fd, h.node
	}
	return testATFdCwd, m.cwd
}

func (m *atModel) pickLeafName() string {
	names := []string{"n0", "n1", "n2", "n3", "n4", "s0", "d0", "d1"}
	return names[m.rng.IntN(len(names))]
}

func (m *atModel) stepCreateOrOpen() {
	dfd, dir := m.pickAnchorDir()
	if dir.unlinked {
		return
	}
	leaf := m.pickLeafName()
	existing := dir.entries[leaf]

	if existing == nil {
		kindChoice := genOneOf(m.rng,
			func(*rand.Rand) int { return 0 },
			func(*rand.Rand) int { return 1 },
			func(*rand.Rand) int { return 2 },
			func(*rand.Rand) int { return 3 },
		)
		switch kindChoice {
		case 0: // regular file via openat + write
			perm := uint32(0o640)
			if m.rng.IntN(2) == 1 {
				perm = 0o6755
			}
			fd, err := rawOpenatCall(dfd, mustCStr(leaf), syscall.O_CREAT|syscall.O_EXCL|syscall.O_RDWR, perm)
			if err != nil {
				m.t.Fatalf("seed %d openat create(%s): %v", m.seed, leaf, err)
			}
			payloadLen := m.rng.IntN(33)
			if payloadLen > 0 {
				buf := make([]byte, payloadLen)
				for i := range buf {
					buf[i] = byte(i + 1)
				}
				if _, err := syscall.Write(fd, buf); err != nil {
					m.t.Fatalf("seed %d write(%s): %v", m.seed, leaf, err)
				}
			}
			m.nextID++
			nd := &atModelNode{
				id:       m.nextID,
				kind:     atKindReg,
				perm:     perm,
				nlink:    1,
				size:     int64(payloadLen),
				mtimeSec: 946684800,
			}
			dir.entries[leaf] = nd
			dir.mtimeSec, dir.mtimeNsec = 946684800, 0
			m.handles = append(m.handles, &atModelHandle{fd: fd, opath: false, node: nd})
		case 1: // mkdirat
			if err := rawMkdiratCall(dfd, mustCStr(leaf), 0o755); err != nil {
				m.t.Fatalf("seed %d mkdirat(%s): %v", m.seed, leaf, err)
			}
			m.nextID++
			nd := &atModelNode{
				id:       m.nextID,
				kind:     atKindDir,
				perm:     0o755,
				nlink:    2,
				mtimeSec: 946684800,
				parent:   dir,
				name:     leaf,
				entries:  make(map[string]*atModelNode),
			}
			dir.entries[leaf] = nd
			dir.mtimeSec, dir.mtimeNsec = 946684800, 0
			m.dirs = append(m.dirs, nd)
		case 2: // symlinkat targeting a direct non-symlink leaf name
			tgt := "n0"
			if err := rawSymlinkatCall(mustCStr(tgt), dfd, mustCStr(leaf)); err != nil {
				m.t.Fatalf("seed %d symlinkat(%s -> %s): %v", m.seed, leaf, tgt, err)
			}
			m.nextID++
			nd := &atModelNode{
				id:       m.nextID,
				kind:     atKindSym,
				perm:     0o777,
				nlink:    1,
				size:     int64(len(tgt)),
				mtimeSec: 946684800,
				target:   tgt,
			}
			dir.entries[leaf] = nd
			dir.mtimeSec, dir.mtimeNsec = 946684800, 0
		default: // mknodat FIFO
			if err := rawMknodAt(dfd, mustCStr(leaf), syscall.S_IFIFO|0o600, 0); err != nil {
				m.t.Fatalf("seed %d mknodat(%s): %v", m.seed, leaf, err)
			}
			m.nextID++
			nd := &atModelNode{
				id:       m.nextID,
				kind:     atKindFIFO,
				perm:     0o600,
				nlink:    1,
				mtimeSec: 946684800,
			}
			dir.entries[leaf] = nd
			dir.mtimeSec, dir.mtimeNsec = 946684800, 0
		}
		return
	}

	// Existing entry: open O_PATH|O_NOFOLLOW handle onto it.
	if len(m.handles) >= 24 {
		return
	}
	flags := testOPath | syscall.O_NOFOLLOW
	if existing.kind == atKindDir {
		flags |= syscall.O_DIRECTORY
	}
	fd, err := rawOpenatCall(dfd, mustCStr(leaf), flags, 0)
	if err != nil {
		m.t.Fatalf("seed %d openat(O_PATH, %s): %v", m.seed, leaf, err)
	}
	m.handles = append(m.handles, &atModelHandle{fd: fd, opath: true, node: existing})
}

func (m *atModel) stepMetadataMutate() {
	if len(m.handles) == 0 {
		return
	}
	h := m.handles[m.rng.IntN(len(m.handles))]
	nd := h.node

	switch m.rng.IntN(4) {
	case 0: // fchmod or fchmodat2(AT_EMPTY_PATH)
		newPerm := genOneOf(m.rng,
			func(*rand.Rand) uint32 { return 0o600 },
			func(*rand.Rand) uint32 { return 0o644 },
			func(*rand.Rand) uint32 { return 0o6755 },
			func(*rand.Rand) uint32 { return 0o2744 },
		)
		if nd.kind == atKindDir {
			newPerm = 0o755
		}
		if m.rng.IntN(2) == 0 {
			_, _, e := syscall.Syscall(syscall.SYS_FCHMOD, uintptr(h.fd), uintptr(newPerm), 0)
			if h.opath {
				if e != syscall.EBADF {
					m.t.Fatalf("seed %d fchmod(O_PATH) = %v, want EBADF", m.seed, e)
				}
				return
			}
			if e != 0 {
				m.t.Fatalf("seed %d fchmod(non-O_PATH) = %v", m.seed, e)
			}
			nd.perm = newPerm
			return
		}
		err := rawFchmodat2Call(h.fd, mustCStr(""), newPerm, atFlagEmptyPath)
		if nd.kind == atKindSym {
			if !errors.Is(err, syscall.EOPNOTSUPP) {
				m.t.Fatalf("seed %d fchmodat2(O_PATH sym) = %v, want EOPNOTSUPP", m.seed, err)
			}
			return
		}
		if err != nil {
			m.t.Fatalf("seed %d fchmodat2(AT_EMPTY_PATH) = %v", m.seed, err)
		}
		nd.perm = newPerm

	case 1: // fchown or fchownat(AT_EMPTY_PATH)
		if m.rng.IntN(2) == 0 {
			_, _, fchownTrap, _, _, _ := atTrapChownFamily()
			_, _, e := syscall.Syscall(fchownTrap, uintptr(h.fd), ^uintptr(0), ^uintptr(0))
			if h.opath {
				if e != syscall.EBADF {
					m.t.Fatalf("seed %d fchown(O_PATH) = %v, want EBADF", m.seed, e)
				}
				return
			}
			if e != 0 {
				m.t.Fatalf("seed %d fchown = %v", m.seed, e)
			}
		} else {
			if err := rawFchownatCall(h.fd, mustCStr(""), -1, -1, atFlagEmptyPath); err != nil {
				m.t.Fatalf("seed %d fchownat(AT_EMPTY_PATH) = %v", m.seed, err)
			}
		}
		if nd.kind != atKindDir {
			nd.perm &^= 0o4000
			if nd.perm&0o0010 != 0 {
				nd.perm &^= 0o2000
			}
		}

	case 2: // utimensat (futimens or AT_EMPTY_PATH)
		sec := int64(1701000000 + m.rng.IntN(100000))
		nsec := int64(m.rng.IntN(1_000_000_000))
		ts := [2]syscall.Timespec{atMakeTimespec(sec, nsec), atMakeTimespec(sec, nsec)}
		if m.rng.IntN(2) == 0 {
			err := rawUtimensatCall(h.fd, nil, &ts, 0)
			if h.opath {
				if !errors.Is(err, syscall.EBADF) {
					m.t.Fatalf("seed %d futimens(O_PATH) = %v, want EBADF", m.seed, err)
				}
				return
			}
			if err != nil {
				m.t.Fatalf("seed %d futimens = %v", m.seed, err)
			}
		} else {
			if err := rawUtimensatCall(h.fd, mustCStr(""), &ts, atFlagEmptyPath); err != nil {
				m.t.Fatalf("seed %d utimensat(AT_EMPTY_PATH) = %v", m.seed, err)
			}
		}
		nd.mtimeSec = sec
		nd.mtimeNsec = nsec

	default: // faccessat2 + readlinkat(fd, "")
		wantW := (nd.perm & 0o200) != 0
		errW := rawFaccessat2Call(h.fd, mustCStr(""), 2, atFlagEmptyPath)
		if (errW == nil) != wantW {
			m.t.Fatalf("seed %d faccessat2(W_OK, perm=%#o) = %v, wantOK=%v", m.seed, nd.perm, errW, wantW)
		}
		var buf [64]byte
		n, rerr := rawReadlinkatCall(h.fd, mustCStr(""), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if nd.kind == atKindSym {
			if rerr != nil || string(buf[:n]) != nd.target {
				m.t.Fatalf("seed %d readlinkat(O_PATH sym, \"\") = (%d, %q, %v), want %q", m.seed, n, buf[:max(n, 0)], rerr, nd.target)
			}
		} else if !errors.Is(rerr, syscall.ENOENT) {
			m.t.Fatalf("seed %d readlinkat(non-sym, \"\") = %v, want ENOENT", m.seed, rerr)
		}
	}
}

func (m *atModel) stepNamespaceMutate() {
	dfd1, d1 := m.pickAnchorDir()
	dfd2, d2 := m.pickAnchorDir()
	if d1.unlinked || d2.unlinked {
		return
	}
	l1 := m.pickLeafName()
	l2 := m.pickLeafName()

	switch m.rng.IntN(4) {
	case 0: // linkat without follow (avoid symlink follow indirection in model ground truth)
		src := d1.entries[l1]
		dst := d2.entries[l2]
		err := rawLinkatCall(dfd1, mustCStr(l1), dfd2, mustCStr(l2), 0)
		switch {
		case src == nil:
			if !errors.Is(err, syscall.ENOENT) {
				m.t.Fatalf("seed %d linkat missing src = %v, want ENOENT", m.seed, err)
			}
		case dst != nil:
			if !errors.Is(err, syscall.EEXIST) {
				m.t.Fatalf("seed %d linkat existing dst = %v, want EEXIST", m.seed, err)
			}
		case src.kind == atKindDir:
			if !errors.Is(err, syscall.EPERM) {
				m.t.Fatalf("seed %d linkat dir = %v, want EPERM", m.seed, err)
			}
		default:
			if err != nil {
				m.t.Fatalf("seed %d linkat valid = %v", m.seed, err)
			}
			d2.entries[l2] = src
			d2.mtimeSec, d2.mtimeNsec = 946684800, 0
			src.nlink++
		}

	case 1: // renameat2(RENAME_NOREPLACE) on non-directory or leaf directory
		src := d1.entries[l1]
		dst := d2.entries[l2]
		if src != nil && src.kind == atKindDir {
			// Avoid moving an ancestor into a descendant in this step.
			for cur := d2; cur != nil; cur = cur.parent {
				if cur == src {
					return
				}
			}
		}
		err := rawRenameat2Call(dfd1, mustCStr(l1), dfd2, mustCStr(l2), atRenameNoreplace)
		switch {
		case src == nil:
			if !errors.Is(err, syscall.ENOENT) {
				m.t.Fatalf("seed %d renameat2 missing = %v, want ENOENT", m.seed, err)
			}
		case dst != nil:
			if !errors.Is(err, syscall.EEXIST) {
				m.t.Fatalf("seed %d renameat2 noreplace existing = %v, want EEXIST", m.seed, err)
			}
		default:
			if err != nil {
				m.t.Fatalf("seed %d renameat2 valid = %v", m.seed, err)
			}
			delete(d1.entries, l1)
			d2.entries[l2] = src
			d1.mtimeSec, d1.mtimeNsec = 946684800, 0
			d2.mtimeSec, d2.mtimeNsec = 946684800, 0
			if src.kind == atKindDir {
				src.parent = d2
				src.name = l2
			}
		}

	case 2: // unlinkat / rmdir
		target := d1.entries[l1]
		rmDir := m.rng.IntN(2) == 0
		fl := 0
		if rmDir {
			fl = atFlagRemoveDir
		}
		err := rawUnlinkatCall(dfd1, mustCStr(l1), fl)
		if target == nil {
			if !errors.Is(err, syscall.ENOENT) {
				m.t.Fatalf("seed %d unlinkat missing = %v, want ENOENT", m.seed, err)
			}
			return
		}
		if rmDir {
			if target.kind != atKindDir {
				if !errors.Is(err, syscall.ENOTDIR) {
					m.t.Fatalf("seed %d rmdir non-dir = %v, want ENOTDIR", m.seed, err)
				}
				return
			}
			if len(target.entries) > 0 {
				if !errors.Is(err, syscall.ENOTEMPTY) {
					m.t.Fatalf("seed %d rmdir non-empty = %v, want ENOTEMPTY", m.seed, err)
				}
				return
			}
			if err != nil {
				m.t.Fatalf("seed %d rmdir empty dir = %v", m.seed, err)
			}
			delete(d1.entries, l1)
			d1.mtimeSec, d1.mtimeNsec = 946684800, 0
			target.unlinked = true
			target.parent = nil
			return
		}
		if target.kind == atKindDir {
			if !errors.Is(err, syscall.EISDIR) {
				m.t.Fatalf("seed %d unlink dir = %v, want EISDIR", m.seed, err)
			}
			return
		}
		if err != nil {
			m.t.Fatalf("seed %d unlink non-dir = %v", m.seed, err)
		}
		delete(d1.entries, l1)
		d1.mtimeSec, d1.mtimeNsec = 946684800, 0
		target.nlink--
		if target.nlink == 0 {
			target.unlinked = true
		}

	default: // fchdir + getcwd or close handle
		if len(m.handles) > 0 && m.rng.IntN(2) == 0 {
			idx := m.rng.IntN(len(m.handles))
			h := m.handles[idx]
			if h.node.kind == atKindDir {
				if err := syscall.Fchdir(h.fd); err != nil {
					m.t.Fatalf("seed %d fchdir(dirFD) = %v", m.seed, err)
				}
				m.cwd = h.node
				return
			}
			if err := syscall.Fchdir(h.fd); !errors.Is(err, syscall.ENOTDIR) {
				m.t.Fatalf("seed %d fchdir(non-dir) = %v, want ENOTDIR", m.seed, err)
			}
			return
		}
		if len(m.handles) > 4 {
			idx := m.rng.IntN(len(m.handles))
			fd := m.handles[idx].fd
			m.handles = slices.Delete(m.handles, idx, idx+1)
			if err := syscall.Close(fd); err != nil {
				m.t.Fatalf("seed %d close(%d) = %v", m.seed, fd, err)
			}
		}
	}
}

func (m *atModel) verifyOracle() {
	// 1. Verify getcwd <==> m.dirPath(m.cwd).
	wantWD, wantAlive := m.dirPath(m.cwd)
	gotWD, wdErr := syscall.Getwd()
	if !wantAlive {
		if !errors.Is(wdErr, syscall.ENOENT) {
			m.t.Fatalf("seed %d Getwd on unlinked cwd = (%q, %v), want ENOENT", m.seed, gotWD, wdErr)
		}
	} else if wdErr != nil || gotWD != wantWD {
		m.t.Fatalf("seed %d Getwd = (%q, %v), want (%q, nil)", m.seed, gotWD, wdErr, wantWD)
	}

	// 2. Verify every open handle via fstatat(AT_EMPTY_PATH) and statx(AT_EMPTY_PATH).
	for _, h := range m.handles {
		var st syscall.Stat_t
		if err := rawFstatatCall(h.fd, mustCStr(""), &st, atFlagEmptyPath); err != nil {
			m.t.Fatalf("seed %d fstatat(fd=%d, \"\") = %v", m.seed, h.fd, err)
		}
		var sx atStatx
		if err := rawStatxCall(h.fd, mustCStr(""), atFlagEmptyPath, atStatxBasicAndMnt, &sx); err != nil {
			m.t.Fatalf("seed %d statx(fd=%d, \"\") = %v", m.seed, h.fd, err)
		}
		assertStatMatchesStatx(m.t, "handle-oracle", st, sx, false)
		nd := h.node
		if uint32(st.Mode)&0o7777 != nd.perm {
			m.t.Fatalf("seed %d mode = %#o, want %#o", m.seed, st.Mode&0o7777, nd.perm)
		}
		if nd.kind != atKindDir && int(st.Nlink) != nd.nlink {
			m.t.Fatalf("seed %d nlink = %d, want %d", m.seed, st.Nlink, nd.nlink)
		}
		if nd.kind != atKindDir && st.Size != nd.size {
			m.t.Fatalf("seed %d size = %d, want %d", m.seed, st.Size, nd.size)
		}
		if sx.Mtime.Sec != nd.mtimeSec || int64(sx.Mtime.Nsec) != nd.mtimeNsec {
			m.t.Fatalf("seed %d mtime = (%d,%d), want (%d,%d)", m.seed, sx.Mtime.Sec, sx.Mtime.Nsec, nd.mtimeSec, nd.mtimeNsec)
		}
	}
}

func TestDSTAtConstructiveStateMachineModel(t *testing.T) {
	for seed := uint64(1); seed <= 12; seed++ {
		simulation.Run(seed, func() {
			simulation.Host("h", func() {
				if err := os.MkdirAll("/tmp/at_model", 0o755); err != nil {
					t.Fatal(err)
				}
				baseF, err := os.OpenFile("/tmp/at_model", testOPath|syscall.O_DIRECTORY, 0)
				if err != nil {
					t.Fatal(err)
				}
				defer baseF.Close()
				if err := syscall.Fchdir(int(baseF.Fd())); err != nil {
					t.Fatal(err)
				}

				baseNode := &atModelNode{
					id:       1,
					kind:     atKindDir,
					perm:     0o755,
					nlink:    2,
					mtimeSec: 946684800,
					entries:  make(map[string]*atModelNode),
				}
				m := &atModel{
					t:       t,
					seed:    seed,
					rng:     rand.New(rand.NewPCG(seed, seed^0x517cc1b727220a95)),
					nextID:  1,
					baseDir: baseNode,
					dirs:    []*atModelNode{baseNode},
					handles: []*atModelHandle{{fd: int(baseF.Fd()), opath: true, node: baseNode}},
					cwd:     baseNode,
				}
				for range 90 {
					switch m.rng.IntN(3) {
					case 0:
						m.stepCreateOrOpen()
					case 1:
						m.stepMetadataMutate()
					default:
						m.stepNamespaceMutate()
					}
					m.verifyOracle()
				}
				for _, h := range m.handles {
					if h.fd != int(baseF.Fd()) {
						_ = syscall.Close(h.fd)
					}
				}
			})
		})
	}
}
