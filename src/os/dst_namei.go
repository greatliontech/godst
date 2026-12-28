// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"errors"
	"internal/stringslite"
	"slices"
	"syscall"
)

// Unified physical component-wise VFS lookup kernel (namei).
//
// Every path-resolving surface over a simulated host disk — unrooted os calls,
// confined (*os.Root) walks, synthetic /proc overlay lookups, white-box HostFS
// inspection, and per-file disk-fault resolution — routes through
// dstNameiLocked so directory traversal, "." / ".." evaluation, trailing-slash
// assertions, confinement ceilings, /proc mount transitions, and (in upper
// increments) permission checks and symlink expansion execute in one loop.

var dstErrEmptyPath = errors.New("empty path")

type dstLookupFlags uint16

const (
	// dstLookupAssertFinalSlash asserts that when the path ends in '/', an
	// existing final VFS target must be a directory (ENOTDIR otherwise).
	dstLookupAssertFinalSlash dstLookupFlags = 1 << iota

	// dstLookupCreateDirs creates missing intermediate and final directories
	// with dstNameiReq.createPerm (Root.MkdirAll's openDirFunc/mkdirat walk),
	// wrapping component errors with cleaned relative *PathError{"openat"|
	// "mkdirat", ...} and whole-path errors with *PathError{"mkdirat", name}.
	dstLookupCreateDirs

	// dstLookupBypassDAC marks white-box harness / fault-injection lookups
	// (HostFS, FailFile/HealFile/CorruptFile) that inspect disk state outside
	// unprivileged user-process DAC enforcement.
	dstLookupBypassDAC

	// dstLookupNoDentry traverses node.entries without materializing live
	// dstFSDentry.children maps or dstFSNode.dentries slices (zero map
	// allocations, zero g.dstrand draws, zero live VFS mutations).
	dstLookupNoDentry

	// dstLookupAllowProc permits a lookup ending inside the synthetic /proc
	// mount at disk.root to succeed with dstNameiRes.procAbs populated (used by
	// read-only /proc consumers: OpenFile, Stat/Lstat, Readlink, Statfs, and
	// SlowDisk /proc exemption probes). When neither dstLookupAllowProc nor
	// dstLookupNoProc is set, lookups ending inside /proc fail with
	// dstErrUnsupportedFS (while paths traversing "/proc/.." back out to "/"
	// continue resolving on disk).
	dstLookupAllowProc

	// dstLookupNoProc disables synthetic /proc overlay interception at
	// disk.root altogether (HostFS and disk-fault lookups inspect only on-disk
	// VFS nodes).
	dstLookupNoProc

	// dstLookupNoFollow stops on a terminal symbolic link instead of expanding
	// it, unless the path ends in '/' and dstLookupNoFollowFinalSlash is unset.
	dstLookupNoFollow

	// dstLookupNoFollowFinalSlash suppresses trailing-'/' expansion of a
	// terminal symbolic link when combined with dstLookupNoFollow.
	dstLookupNoFollowFinalSlash

	// dstLookupDoInRootPreflight executes doInRoot's pre-callback walk when the
	// terminal syscall will fail upfront on flag validation (such as openat with
	// O_CREAT|O_DIRECTORY): intermediate components, ".." rewrites, and
	// per-component NUL checks run normally; an unslashed final component stops
	// before parent MAY_EXEC and child lookup; a slashed final component runs
	// doInRoot's terminal-slash symlink expansion and directory assertion.
	dstLookupDoInRootPreflight
)

const (
	dstMaxSymlinks     = 40
	dstPathMax         = 4096
	dstRootMaxSteps    = 255
	dstRootMaxRestarts = 8
)

type dstWalkFrame struct {
	dentry *dstFSDentry // nil when dstLookupNoDentry or isProc
	node   *dstFSNode   // nil when isProc
	name   string
	isProc bool
}

type dstNameiReq struct {
	disk        *dstFSDisk
	startDentry *dstFSDentry // starting directory for relative lookups (cwd, dirfd, or rootCeiling; nil = disk.rootDentry)
	rootCeiling *dstFSDentry // nil = unconfined (clamps ".." at disk.rootDentry); non-nil = os.Root confinement
	maxSymlinks int          // symlink traversal budget (wired in symlink increment)
	flags       dstLookupFlags
	createPerm  FileMode // directory creation mode when dstLookupCreateDirs is set
}

type dstNameiRes struct {
	parentDentry  *dstFSDentry
	parentNode    *dstFSNode // nil iff resolved to starting root ("/" unconfined, "." confined) or procAbs != ""
	base          string
	node          *dstFSNode
	nodeDentry    *dstFSDentry
	procAbs       string // non-empty ("/proc" or "/proc/...") when dstLookupAllowProc resolved inside procfs
	trailingSlash bool
	finalDot      bool // true iff resolution terminated at a "." component (including confined ".." collapsing to root)
	lastNorm      bool // true iff resolution terminated at a normal directory entry component (Linux LAST_NORM)
}

// dstNameiLocked resolves name component-by-component under dstFS.mu.
//
// When req.rootCeiling == nil (unconfined walk):
//   - Empty name fails with ENOENT.
//   - Leading '/' starts at req.disk.rootDentry; relative names start at
//     req.startDentry's live dentry chain from req.disk.rootDentry.
//   - ".." pops toward req.disk.rootDentry and clamps there (POSIX "/.." == "/"),
//     including "/proc/.." returning cleanly to "/".
//   - Root-resolving paths report parentNode == nil, parentDentry == nil, base == "/".
//
// When req.rootCeiling != nil (confined os.Root walk):
//   - name is parsed via dstSplitPathInRootInto ("" -> dstErrEmptyPath,
//     leading '/' -> errPathEscapes), starting at req.rootCeiling.
//   - ".." runs (outside deeper /proc subtrees) rewrite the traversed prefix
//     and restart from req.rootCeiling just as doInRoot does, failing with
//     errPathEscapes if ".." crosses above req.rootCeiling and with
//     ENAMETOOLONG when steps > 255 && restarts > 8.
//   - Root-resolving paths report parentNode == nil, parentDentry == nil, base == ".".
func dstNameiLocked(name string, req dstNameiReq) (dstNameiRes, error) {
	createDirs := req.flags&dstLookupCreateDirs != 0
	assertFinalSlash := req.flags&dstLookupAssertFinalSlash != 0
	enforceDAC := req.flags&dstLookupBypassDAC == 0
	noDentry := req.flags&dstLookupNoDentry != 0
	interceptProc := req.flags&dstLookupNoProc == 0
	allowProc := req.flags&dstLookupAllowProc != 0
	noFollow := req.flags&dstLookupNoFollow != 0
	noFollowFinalSlash := req.flags&dstLookupNoFollowFinalSlash != 0
	preflight := req.flags&dstLookupDoInRootPreflight != 0
	wrapCreateWhole := func(e error) error {
		if createDirs {
			return &PathError{Op: "mkdirat", Path: name, Err: e}
		}
		return e
	}

	rootFrame := func(d *dstFSDentry) dstWalkFrame {
		if noDentry {
			return dstWalkFrame{node: d.node, name: d.name}
		}
		return dstWalkFrame{dentry: d, node: d.node, name: d.name}
	}

	var (
		partsBuf    [16]string
		stackBuf    [16]dstWalkFrame
		parts       []string
		endsInSlash bool
		stack       []dstWalkFrame
	)
	if req.rootCeiling != nil {
		var err error
		parts, endsInSlash, err = dstSplitPathInRootJoinInto(name, nil, nil, partsBuf[:0])
		if err != nil {
			return dstNameiRes{}, wrapCreateWhole(err)
		}
		stack = append(stackBuf[:0], rootFrame(req.rootCeiling))
	} else {
		if stringslite.IndexByte(name, 0) >= 0 {
			return dstNameiRes{}, syscall.EINVAL
		}
		if name == "" {
			return dstNameiRes{}, syscall.ENOENT
		}
		parts, endsInSlash = dstFSComponentsInto(name, partsBuf[:0])
		rootDentry := req.disk.rootDentry
		if name[0] == '/' || req.startDentry == nil || req.startDentry == rootDentry {
			stack = append(stackBuf[:0], rootFrame(rootDentry))
		} else {
			stack = appendDentryChainLocked(stackBuf[:0], req.startDentry, rootDentry, noDentry)
		}
	}

	terminalDir := func(finalDot bool) (dstNameiRes, error) {
		cur := stack[len(stack)-1]
		if len(stack) == 1 {
			base := "/"
			if req.rootCeiling != nil {
				base = "."
			}
			return dstNameiRes{
				base:          base,
				node:          cur.node,
				nodeDentry:    cur.dentry,
				trailingSlash: endsInSlash,
				finalDot:      finalDot,
			}, nil
		}
		prev := stack[len(stack)-2]
		return dstNameiRes{
			parentDentry:  prev.dentry,
			parentNode:    prev.node,
			base:          cur.name,
			node:          cur.node,
			nodeDentry:    cur.dentry,
			trailingSlash: endsInSlash,
			finalDot:      finalDot,
		}, nil
	}

	steps := 0
	restarts := 0
	symlinks := 0
	procInvalid := false
	for i := 0; i < len(parts); {
		if req.rootCeiling != nil {
			steps++
			if steps > dstRootMaxSteps && restarts > dstRootMaxRestarts {
				return dstNameiRes{}, wrapCreateWhole(syscall.ENAMETOOLONG)
			}
		}
		part := parts[i]
		last := i == len(parts)-1
		cur := stack[len(stack)-1]
		if req.rootCeiling != nil && stringslite.IndexByte(part, 0) >= 0 {
			if createDirs {
				op := "openat"
				if last {
					op = "mkdirat"
				}
				return dstNameiRes{}, &PathError{Op: op, Path: dstJoinPartsSlash(parts[:i+1]), Err: syscall.EINVAL}
			}
			return dstNameiRes{}, syscall.EINVAL
		}
		if preflight && last && !endsInSlash && part != ".." {
			return dstNameiRes{}, nil
		}

		if cur.isProc {
			if procInvalid {
				stack = append(stack, dstWalkFrame{isProc: true, name: part})
				i++
				continue
			}
			switch part {
			case ".":
				if dstProcFramesIsLeaf(stack[1:]) {
					procInvalid = true
					stack = append(stack, dstWalkFrame{isProc: true, name: "."})
				}
				i++
				continue
			case "..":
				if len(stack) > 2 {
					// Deeper inside /proc/... (e.g. /proc/self/not-a-dir/..): unmodeled
					// procfs entries are not traversable directories, so taint the proc
					// path rather than collapsing lexically onto a sibling leaf.
					procInvalid = true
					stack = append(stack, dstWalkFrame{isProc: true, name: ".."})
					i++
					continue
				}
				// len(stack) == 2 ("/proc/.."): exits the /proc mount point back to
				// disk.root via the standard ".." branch below.
			default:
				stack = append(stack, dstWalkFrame{isProc: true, name: part})
				i++
				continue
			}
		}

		if part == ".." && req.rootCeiling != nil {
			restarts++
			end := i + 1
			for end < len(parts) && parts[end] == ".." {
				end++
			}
			count := end - i
			if count > i {
				return dstNameiRes{}, wrapCreateWhole(errPathEscapes)
			}
			parts = slices.Delete(parts, i-count, end)
			if len(parts) == 0 {
				parts = append(parts[:0], ".")
			}
			i = 0
			stack = stack[:1]
			procInvalid = false
			continue
		}

		if enforceDAC && !cur.isProc {
			if errno := cur.node.checkPermLocked(dstPermExec); errno != 0 {
				if createDirs {
					op := "openat"
					if last {
						op = "mkdirat"
					}
					return dstNameiRes{}, &PathError{Op: op, Path: dstJoinPartsSlash(parts[:i+1]), Err: errno}
				}
				return dstNameiRes{}, errno
			}
		}

		switch part {
		case ".":
			if last {
				return terminalDir(true)
			}
			i++
		case "..":
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
			if last {
				return terminalDir(false)
			}
			i++
		default:
			if interceptProc && cur.node == req.disk.root && part == "proc" {
				if createDirs {
					return dstNameiRes{}, &PathError{Op: "mkdirat", Path: name, Err: dstErrUnsupportedFS}
				}
				procInvalid = false
				stack = append(stack, dstWalkFrame{isProc: true, name: "proc"})
				i++
				continue
			}
			child := cur.node.entries[part]
			if child != nil && child.isSymlink() {
				if createDirs && last {
					// In Root.MkdirAll, a terminal symlink is never expanded to
					// create a missing target; instead doInRoot stats fullname
					// to accept an existing directory, reject a non-directory
					// with ENOTDIR, report a missing target as EEXIST, and
					// surface any other lookup error (ELOOP, escape, EACCES).
					relPath := dstJoinPartsSlash(parts[:i+1])
					statRes, statErr := dstNameiLocked(name, dstNameiReq{
						disk:        req.disk,
						startDentry: req.rootCeiling,
						rootCeiling: req.rootCeiling,
						maxSymlinks: req.maxSymlinks,
						flags:       dstLookupAssertFinalSlash | dstLookupAllowProc | (req.flags & (dstLookupBypassDAC | dstLookupNoDentry | dstLookupNoProc)),
					})
					if statErr == nil && statRes.procAbs != "" {
						_, _, procErrno := dstProcStatDataAbs(statRes.procAbs)
						if procErrno != 0 {
							statErr = procErrno
						}
					} else if statErr == nil && statRes.node == nil {
						statErr = syscall.ENOENT
					}
					switch {
					case statErr == nil && statRes.node != nil && statRes.node.isDir:
						return dstNameiRes{
							parentDentry:  cur.dentry,
							parentNode:    cur.node,
							base:          part,
							node:          statRes.node,
							nodeDentry:    statRes.nodeDentry,
							trailingSlash: endsInSlash,
							lastNorm:      true,
						}, nil
					case statErr == nil:
						return dstNameiRes{}, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.ENOTDIR}
					case statErr == syscall.ENOENT:
						return dstNameiRes{}, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.EEXIST}
					default:
						return dstNameiRes{}, &PathError{
							Op:   "mkdirat",
							Path: relPath,
							Err:  &PathError{Op: "statat", Path: name, Err: statErr},
						}
					}
				}
				if createDirs || !last || (!endsInSlash && !noFollow) || (endsInSlash && !noFollowFinalSlash) {
					if enforceDAC {
						dstCoarseNodeRecord(child, false)
					}
					symlinks++
					if symlinks > req.maxSymlinks {
						return dstNameiRes{}, wrapCreateWhole(syscall.ELOOP)
					}
					target := child.symlinkTarget
					if req.rootCeiling != nil {
						newParts, newEndsInSlash, err := dstSplitPathInRootJoinInto(target, parts[:i], parts[i+1:], parts[:0])
						if err != nil {
							return dstNameiRes{}, wrapCreateWhole(err)
						}
						if last && newEndsInSlash {
							endsInSlash = true
						}
						parts = newParts
						continue
					}
					var subBuf [16]string
					subParts, subSlash := dstFSComponentsInto(target, subBuf[:0])
					if last && subSlash {
						endsInSlash = true
					}
					if target[0] == '/' {
						stack = append(stack[:0], rootFrame(req.disk.rootDentry))
						procInvalid = false
					}
					rem := parts[i+1:]
					var remBuf [16]string
					if len(rem) == 0 {
						parts = append(parts[:0], subParts...)
					} else if len(rem) <= len(remBuf) && len(subParts)+len(rem) <= cap(parts) {
						saved := append(remBuf[:0], rem...)
						parts = append(parts[:0], subParts...)
						parts = append(parts, saved...)
					} else {
						next := make([]string, 0, len(subParts)+len(rem))
						next = append(next, subParts...)
						next = append(next, rem...)
						parts = next
					}
					i = 0
					continue
				}
			}
			if !createDirs && last {
				if assertFinalSlash && endsInSlash && child != nil && !child.isDir {
					return dstNameiRes{}, syscall.ENOTDIR
				}
				var childDentry *dstFSDentry
				if !noDentry && child != nil && child.isDir {
					childDentry = cur.dentry.childLocked(part, child)
				}
				return dstNameiRes{
					parentDentry:  cur.dentry,
					parentNode:    cur.node,
					base:          part,
					node:          child,
					nodeDentry:    childDentry,
					trailingSlash: endsInSlash,
					lastNorm:      true,
				}, nil
			}
			if child == nil {
				if !createDirs {
					return dstNameiRes{}, syscall.ENOENT
				}
				relPath := dstJoinPartsSlash(parts[:i+1])
				if cur.dentry.isDeadLocked(req.disk.rootDentry) {
					return dstNameiRes{}, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.ENOENT}
				}
				if enforceDAC {
					if errno := cur.node.checkPermLocked(dstPermWrite); errno != 0 {
						return dstNameiRes{}, &PathError{Op: "mkdirat", Path: relPath, Err: errno}
					}
				}
				if req.disk.diskFullForCreate() {
					dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpMkdir, 0, 0, 0, 0, relPath)
					return dstNameiRes{}, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.ENOSPC}
				}
				child = dstFSNewNode(req.disk, ModeDir, req.createPerm)
				cur.node.attachEntryLocked(part, child)
				cur.node.touchModTimeLocked()
			} else if !child.isDir {
				if !createDirs {
					return dstNameiRes{}, syscall.ENOTDIR
				}
				relPath := dstJoinPartsSlash(parts[:i+1])
				if last {
					return dstNameiRes{}, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.EEXIST}
				}
				return dstNameiRes{}, &PathError{Op: "openat", Path: relPath, Err: syscall.ENOTDIR}
			}
			if !last && req.rootCeiling != nil && enforceDAC {
				if errno := child.checkPermLocked(dstPermRead); errno != 0 {
					if createDirs {
						return dstNameiRes{}, &PathError{Op: "openat", Path: dstJoinPartsSlash(parts[:i+1]), Err: errno}
					}
					return dstNameiRes{}, errno
				}
			}
			var childDentry *dstFSDentry
			if !noDentry {
				childDentry = cur.dentry.childLocked(part, child)
			}
			stack = append(stack, dstWalkFrame{dentry: childDentry, node: child, name: part})
			i++
		}
	}
	if stack[len(stack)-1].isProc {
		if !allowProc {
			return dstNameiRes{}, dstErrUnsupportedFS
		}
		lastName := stack[len(stack)-1].name
		return dstNameiRes{
			procAbs:       dstFormatProcFrames(stack[1:], endsInSlash),
			trailingSlash: endsInSlash,
			lastNorm:      lastName != "." && lastName != "..",
		}, nil
	}
	return terminalDir(false)
}

// dstSplitPathInRootJoinInto splits a Linux os.Root-relative path and joins it
// between prefix and suffix into dst without heap-allocating when the combined
// component count fits dst's capacity, matching splitPathInRoot on Linux
// ("" -> dstErrEmptyPath, leading '/' -> errPathEscapes, intermediate "."
// components dropped except a final "." when suffix is empty).
func dstSplitPathInRootJoinInto(s string, prefix, suffix, dst []string) (parts []string, endsInSlash bool, err error) {
	if len(s) == 0 {
		return nil, false, dstErrEmptyPath
	}
	if IsPathSeparator(s[0]) {
		return nil, false, errPathEscapes
	}
	var suffixBuf [16]string
	if len(suffix) > 0 {
		if len(suffix) <= len(suffixBuf) {
			suffix = append(suffixBuf[:0], suffix...)
		} else {
			suffix = slices.Clone(suffix)
		}
	}
	parts = append(dst[:0], prefix...)
	i, j := 0, 1
	for {
		if j < len(s) && !IsPathSeparator(s[j]) {
			j++
			continue
		}
		parts = append(parts, s[i:j])
		partEnd := j
		for j < len(s) && IsPathSeparator(s[j]) {
			j++
		}
		if j == len(s) {
			if partEnd < len(s) {
				endsInSlash = true
			}
			break
		}
		if parts[len(parts)-1] == "." {
			parts = parts[:len(parts)-1]
		}
		i = j
	}
	if len(suffix) > 0 && len(parts) > 0 && parts[len(parts)-1] == "." {
		parts = parts[:len(parts)-1]
	}
	parts = append(parts, suffix...)
	return parts, endsInSlash, nil
}

// appendDentryChainLocked appends the ancestor dentry chain [root, ..., cur]
// into dst in two allocation-free pointer passes. When noDentry is true, frame
// dentry pointers are omitted so later descent never touches live dentries.
func appendDentryChainLocked(dst []dstWalkFrame, cur, root *dstFSDentry, noDentry bool) []dstWalkFrame {
	depth := 0
	for p := cur; p != nil && p != root; p = p.parent {
		depth++
	}
	if noDentry {
		dst = append(dst, dstWalkFrame{node: root.node, name: root.name})
	} else {
		dst = append(dst, dstWalkFrame{dentry: root, node: root.node, name: root.name})
	}
	baseIdx := len(dst)
	for range depth {
		dst = append(dst, dstWalkFrame{})
	}
	i := baseIdx + depth - 1
	for p := cur; p != nil && p != root; p = p.parent {
		if noDentry {
			dst[i] = dstWalkFrame{node: p.node, name: p.name}
		} else {
			dst[i] = dstWalkFrame{dentry: p, node: p.node, name: p.name}
		}
		i--
	}
	return dst
}

func dstProcFramesIsLeaf(frames []dstWalkFrame) bool {
	if len(frames) == 3 && frames[0].name == "proc" && frames[2].name == "stat" {
		return true
	}
	if len(frames) == 5 && frames[0].name == "proc" && frames[1].name == "sys" && frames[2].name == "kernel" && frames[3].name == "random" && frames[4].name == "boot_id" {
		return true
	}
	return len(frames) == 4 && frames[0].name == "proc" && frames[1].name == "self" && frames[2].name == "ns" && frames[3].name == "pid"
}

func dstFormatProcFrames(frames []dstWalkFrame, trailingSlash bool) string {
	n := 0
	for _, f := range frames {
		n += 1 + len(f.name)
	}
	if trailingSlash {
		n++
	}
	b := make([]byte, 0, n)
	for _, f := range frames {
		b = append(b, '/')
		b = append(b, f.name...)
	}
	if trailingSlash {
		b = append(b, '/')
	}
	return string(b)
}

// dstFSComponentsInto splits name into path components WITHOUT collapsing "."
// or ".." (those are resolved physically by dstNameiLocked) — only redundant
// slashes are dropped. It reports whether a non-root path had a trailing slash.
func dstFSComponentsInto(name string, dst []string) (comps []string, trailingSlash bool) {
	trailingSlash = len(name) > 1 && name[len(name)-1] == '/'
	comps = dst
	start := 0
	for i := 0; i <= len(name); i++ {
		if i == len(name) || name[i] == '/' {
			if i > start {
				comps = append(comps, name[start:i])
			}
			start = i + 1
		}
	}
	return comps, trailingSlash
}

// dstJoinPartsSlash joins non-empty path components with '/' without importing
// strings (os sits below strings in go/build's stdlib dependency policy).
func dstJoinPartsSlash(parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	n := len(parts) - 1
	for _, p := range parts {
		n += len(p)
	}
	buf := make([]byte, 0, n)
	for i, p := range parts {
		if i > 0 {
			buf = append(buf, '/')
		}
		buf = append(buf, p...)
	}
	return string(buf)
}
