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
// confined (*os.Root) walks, synthetic /proc overlay lookups, VFS sub-mount and
// bind-mount traversals, white-box HostFS inspection, and per-file disk-fault
// resolution — routes through dstNameiLocked so directory traversal, "." / ".."
// evaluation across mount boundaries, trailing-slash assertions, confinement
// ceilings, permission checks, and symlink expansion execute in one loop.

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
	// mount at disk.root to succeed with dstNameiRes.procAbs populated.
	dstLookupAllowProc

	// dstLookupNoProc disables synthetic /proc overlay interception altogether
	// (HostFS and disk-fault lookups inspect only on-disk VFS nodes).
	dstLookupNoProc

	// dstLookupNoFollow stops on a terminal symbolic link instead of expanding
	// it, unless the path ends in '/' and dstLookupNoFollowFinalSlash is unset.
	dstLookupNoFollow

	// dstLookupNoFollowFinalSlash suppresses trailing-'/' expansion of a
	// terminal symbolic link when combined with dstLookupNoFollow.
	dstLookupNoFollowFinalSlash

	// dstLookupDoInRootPreflight executes doInRoot's pre-callback walk when the
	// terminal syscall will fail upfront on flag validation (such as openat with
	// O_CREAT|O_DIRECTORY).
	dstLookupDoInRootPreflight

	// dstLookupNoMounts bypasses dynamic VFS sub-mounts and bind mounts so
	// white-box HostFS and physical root-disk fault injection inspect the host's
	// root disk directly.
	dstLookupNoMounts

	// dstLookupNoTerminalMount stops at (parentMnt, parentDentry, base) on a
	// final LAST_NORM component without crossing a child mount attached to that
	// entry (Linux filename_parentat / filename_create for Mkdir, Symlink,
	// Link newname, Remove, and Rename), reporting res.isMountpoint when the
	// entry is an active local mountpoint anywhere in the host's mount namespace.
	dstLookupNoTerminalMount

	// dstLookupMountpoint permits terminal resolution of a disconnected
	// dstMountBackend root without failing ENOTCONN (Linux LOOKUP_MOUNTPOINT
	// for SYS_UMOUNT2).
	dstLookupMountpoint

	// dstLookupUmount suppresses clearing dstVFSMount.expiring during
	// SYS_UMOUNT2's own path lookup.
	dstLookupUmount

	// dstLookupProbe executes a side-effect-free preflight lookup (for SlowDisk
	// mount-locality checks): enforcing unprivileged DAC and superblock EROFS
	// identically to real execution while skipping dentry allocation,
	// MNT_EXPIRE expiry clearing, and DPOR coarse dependency recording.
	dstLookupProbe
)

const (
	dstMaxSymlinks     = 40
	dstPathMax         = 4096
	dstRootMaxSteps    = 255
	dstRootMaxRestarts = 8
)

type dstWalkFrame struct {
	mnt    *dstVFSMount // nil when dstLookupNoMounts or isProc
	dentry *dstFSDentry // nil when dstLookupNoDentry or isProc
	node   *dstFSNode   // nil when isProc
	name   string
	isProc bool
}

type dstNameiReq struct {
	disk        *dstFSDisk
	start       dstPath // starting (mnt, dentry) for relative lookups (zero = (disk.rootMnt, disk.rootDentry))
	rootCeiling dstPath // zero (dentry == nil) = unconfined; non-zero = os.Root confinement
	maxSymlinks int
	flags       dstLookupFlags
	createPerm  FileMode
}

type dstNameiRes struct {
	parentMnt          *dstVFSMount
	parentDentry       *dstFSDentry
	parentNode         *dstFSNode // nil iff resolved to starting root ("/" unconfined, "." confined) or procAbs != ""
	base               string
	mnt                *dstVFSMount
	node               *dstFSNode
	nodeDentry         *dstFSDentry
	procAbs            string // non-empty ("/proc" or "/proc/...") when dstLookupAllowProc resolved inside procfs
	trailingSlash      bool
	finalDot           bool // true iff resolution terminated at a "." component
	lastNorm           bool // true iff resolution terminated at a normal directory entry component (Linux LAST_NORM)
	isMountpoint       bool // true when dstLookupNoTerminalMount stopped at an active mountpoint entry
	touchedDiskSymlink bool // true if resolution expanded at least one physical root-disk VFS symlink
}

// dirMnt returns the directory vfsmount Linux filename_parentat yields for r:
// parentMnt on LAST_NORM lookups, and mnt on LAST_ROOT / LAST_DOT / LAST_DOTDOT.
func (r dstNameiRes) dirMnt() *dstVFSMount {
	if !r.lastNorm {
		return r.mnt
	}
	return r.parentMnt
}

// dstNameiLocked resolves name component-by-component under dstFS.mu.
func dstNameiLocked(name string, req dstNameiReq) (dstNameiRes, error) {
	createDirs := req.flags&dstLookupCreateDirs != 0
	assertFinalSlash := req.flags&dstLookupAssertFinalSlash != 0
	probe := req.flags&dstLookupProbe != 0
	enforceDAC := req.flags&dstLookupBypassDAC == 0
	noDentry := req.flags&(dstLookupNoDentry|dstLookupProbe) != 0
	interceptProc := req.flags&dstLookupNoProc == 0
	allowProc := req.flags&dstLookupAllowProc != 0
	noFollow := req.flags&dstLookupNoFollow != 0
	noFollowFinalSlash := req.flags&dstLookupNoFollowFinalSlash != 0
	preflight := req.flags&dstLookupDoInRootPreflight != 0
	noMounts := req.flags&dstLookupNoMounts != 0
	noTerminalMount := req.flags&dstLookupNoTerminalMount != 0
	mountpointLookup := req.flags&dstLookupMountpoint != 0
	keepExpiry := req.flags&(dstLookupUmount|dstLookupBypassDAC|dstLookupProbe) != 0
	confined := req.rootCeiling.dentry != nil

	checkPerm := func(n *dstFSNode, want FileMode) syscall.Errno {
		if probe {
			return n.hasPermLocked(want)
		}
		return n.checkPermLocked(want)
	}
	checkConnected := func(m *dstVFSMount, allowTermMP bool) syscall.Errno {
		if probe {
			return m.isDisconnectedLocked(allowTermMP)
		}
		return m.checkConnectedLocked(allowTermMP)
	}

	wrapCreateWhole := func(e error) error {
		if createDirs {
			return &PathError{Op: "mkdirat", Path: name, Err: e}
		}
		return e
	}

	makeFrame := func(mnt *dstVFSMount, d *dstFSDentry, frameName string) dstWalkFrame {
		if !noMounts && mnt != nil {
			mnt.touchLookupLocked(keepExpiry)
		}
		if noMounts {
			mnt = nil
		}
		return dstWalkFrame{mnt: mnt, dentry: d, node: d.node, name: frameName}
	}

	rootPath := dstPath{dentry: req.disk.rootDentry}
	if !noMounts && req.disk.rootMnt != nil {
		rootPath.mnt = req.disk.rootMnt
	}

	var (
		partsBuf    [16]string
		stackBuf    [16]dstWalkFrame
		parts       []string
		endsInSlash bool
		stack       []dstWalkFrame
	)
	if confined {
		var err error
		parts, endsInSlash, err = dstSplitPathInRootJoinInto(name, nil, nil, partsBuf[:0])
		if err != nil {
			return dstNameiRes{}, wrapCreateWhole(err)
		}
		ceil := req.rootCeiling
		stack = append(stackBuf[:0], makeFrame(ceil.mnt, ceil.dentry, ceil.dentry.name))
	} else {
		if stringslite.IndexByte(name, 0) >= 0 {
			return dstNameiRes{}, syscall.EINVAL
		}
		if name == "" {
			return dstNameiRes{}, syscall.ENOENT
		}
		parts, endsInSlash = dstFSComponentsInto(name, partsBuf[:0])
		start := req.start
		if name[0] == '/' || start.dentry == nil {
			start = rootPath
		}
		stack = append(stackBuf[:0], makeFrame(start.mnt, start.dentry, start.dentry.name))
	}

	outDentry := func(d *dstFSDentry) *dstFSDentry {
		if noDentry {
			return nil
		}
		return d
	}

	touchedDiskSymlink := false

	failAt := func(m *dstVFSMount, isProc bool, e error) (dstNameiRes, error) {
		var pa string
		if isProc {
			pa = "/proc"
		}
		return dstNameiRes{mnt: m, procAbs: pa, touchedDiskSymlink: touchedDiskSymlink}, e
	}

	terminalDir := func(finalDot bool) (dstNameiRes, error) {
		cur := stack[len(stack)-1]
		if cur.isProc {
			return dstNameiRes{
				base:               "..",
				mnt:                cur.mnt,
				trailingSlash:      endsInSlash,
				finalDot:           finalDot,
				touchedDiskSymlink: touchedDiskSymlink,
			}, nil
		}
		if !noMounts && cur.mnt != nil {
			if errno := checkConnected(cur.mnt, mountpointLookup); errno != 0 {
				return failAt(cur.mnt, false, wrapCreateWhole(errno))
			}
		}
		if len(stack) == 1 {
			base := "/"
			if confined {
				base = "."
			}
			return dstNameiRes{
				base:               base,
				mnt:                cur.mnt,
				node:               cur.node,
				nodeDentry:         outDentry(cur.dentry),
				trailingSlash:      endsInSlash,
				finalDot:           finalDot,
				touchedDiskSymlink: touchedDiskSymlink,
			}, nil
		}
		prev := stack[len(stack)-2]
		return dstNameiRes{
			parentMnt:          prev.mnt,
			parentDentry:       outDentry(prev.dentry),
			parentNode:         prev.node,
			base:               cur.name,
			mnt:                cur.mnt,
			node:               cur.node,
			nodeDentry:         outDentry(cur.dentry),
			trailingSlash:      endsInSlash,
			finalDot:           finalDot,
			touchedDiskSymlink: touchedDiskSymlink,
		}, nil
	}

	steps := 0
	restarts := 0
	symlinks := 0
	procInvalid := false
	procStartIdx := -1

	expandTarget := func(target string, idx int, last bool) error {
		symlinks++
		if symlinks > req.maxSymlinks {
			return wrapCreateWhole(syscall.ELOOP)
		}
		if confined {
			newParts, newEndsInSlash, err := dstSplitPathInRootJoinInto(target, parts[:idx], parts[idx+1:], parts[:0])
			if err != nil {
				return wrapCreateWhole(err)
			}
			if last && newEndsInSlash {
				endsInSlash = true
			}
			parts = newParts
			return nil
		}
		var subBuf [16]string
		subParts, subSlash := dstFSComponentsInto(target, subBuf[:0])
		if last && subSlash {
			endsInSlash = true
		}
		if target[0] == '/' {
			stack = append(stack[:0], makeFrame(rootPath.mnt, rootPath.dentry, rootPath.dentry.name))
			procStartIdx = -1
		}
		rem := parts[idx+1:]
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
		return nil
	}

	for i := 0; i < len(parts); {
		cur := stack[len(stack)-1]
		if confined {
			steps++
			if steps > dstRootMaxSteps && restarts > dstRootMaxRestarts {
				return failAt(cur.mnt, cur.isProc, wrapCreateWhole(syscall.ENAMETOOLONG))
			}
		}
		part := parts[i]
		last := i == len(parts)-1
		if confined && stringslite.IndexByte(part, 0) >= 0 {
			if createDirs {
				op := "openat"
				if last {
					op = "mkdirat"
				}
				return failAt(cur.mnt, cur.isProc, &PathError{Op: op, Path: dstJoinPartsSlash(parts[:i+1]), Err: syscall.EINVAL})
			}
			return failAt(cur.mnt, cur.isProc, syscall.EINVAL)
		}
		if preflight && last && !endsInSlash && part != ".." {
			return dstNameiRes{mnt: cur.mnt, touchedDiskSymlink: touchedDiskSymlink}, nil
		}

		if cur.isProc {
			procFrames := stack[procStartIdx:]
			if procInvalid {
				stack = append(stack, dstWalkFrame{isProc: true, name: part})
				i++
				continue
			}
			switch part {
			case ".":
				if dstProcFramesIsLeaf(procFrames) {
					procInvalid = true
					stack = append(stack, dstWalkFrame{isProc: true, name: "."})
				}
				i++
				continue
			case "..":
				if len(procFrames) > 1 {
					procInvalid = true
					stack = append(stack, dstWalkFrame{isProc: true, name: ".."})
					i++
					continue
				}
				// len(procFrames) == 1 (".../proc/.."): exits the proc mount point
				// back to its parent mount via the standard ".." branch below.
			case "mounts":
				if len(procFrames) == 1 && (!last || (!endsInSlash && !noFollow) || (endsInSlash && !noFollowFinalSlash)) {
					if err := expandTarget("self/mounts", i, last); err != nil {
						return failAt(procFrames[0].mnt, true, err)
					}
					if !confined {
						i = 0
					}
					continue
				}
				stack = append(stack, dstWalkFrame{isProc: true, name: part})
				i++
				continue
			case "self", "thread-self":
				if len(procFrames) == 1 && (!last || (!endsInSlash && !noFollow) || (endsInSlash && !noFollowFinalSlash)) {
					symlinks++
					if symlinks > req.maxSymlinks {
						return failAt(procFrames[0].mnt, true, wrapCreateWhole(syscall.ELOOP))
					}
				}
				stack = append(stack, dstWalkFrame{isProc: true, name: part})
				i++
				continue
			default:
				stack = append(stack, dstWalkFrame{isProc: true, name: part})
				i++
				continue
			}
		}

		if part == ".." && confined {
			restarts++
			end := i + 1
			for end < len(parts) && parts[end] == ".." {
				end++
			}
			count := end - i
			if count > i {
				return failAt(cur.mnt, cur.isProc, wrapCreateWhole(errPathEscapes))
			}
			parts = slices.Delete(parts, i-count, end)
			if len(parts) == 0 {
				parts = append(parts[:0], ".")
			}
			i = 0
			stack = stack[:1]
			procInvalid = false
			procStartIdx = -1
			continue
		}

		if !noMounts && cur.mnt != nil && !cur.isProc {
			if errno := checkConnected(cur.mnt, false); errno != 0 {
				if createDirs {
					op := "openat"
					if last {
						op = "mkdirat"
					}
					return failAt(cur.mnt, false, &PathError{Op: op, Path: dstJoinPartsSlash(parts[:i+1]), Err: errno})
				}
				return failAt(cur.mnt, false, errno)
			}
		}

		if enforceDAC && !cur.isProc {
			if errno := checkPerm(cur.node, dstPermExec); errno != 0 {
				if createDirs {
					op := "openat"
					if last {
						op = "mkdirat"
					}
					return failAt(cur.mnt, false, &PathError{Op: op, Path: dstJoinPartsSlash(parts[:i+1]), Err: errno})
				}
				return failAt(cur.mnt, false, errno)
			}
		}

		switch part {
		case ".":
			if last {
				return terminalDir(true)
			}
			i++
		case "..":
			if last && noTerminalMount && !createDirs {
				return terminalDir(false)
			}
			if cur.isProc {
				stack = stack[:len(stack)-1]
				procStartIdx = -1
				top := stack[len(stack)-1]
				if !noMounts && !confined && top.mnt != nil && top.dentry != nil {
					if followed := dstFollowMountLocked(dstPath{mnt: top.mnt, dentry: top.dentry}); followed.mnt != top.mnt {
						stack[len(stack)-1] = makeFrame(followed.mnt, followed.dentry, top.name)
					}
				}
			} else if cur.dentry == nil {
				k := len(stack) - 2
				for k > 0 && stack[k].dentry == nil {
					k--
				}
				if !noMounts && cur.mnt != nil && !dstPathConnectedLocked(cur.mnt, stack[k].dentry) {
					return failAt(cur.mnt, false, syscall.ENOENT)
				}
				stack = stack[:len(stack)-1]
				top := stack[len(stack)-1]
				if !noMounts && top.mnt != nil && top.dentry != nil {
					if followed := dstFollowMountLocked(dstPath{mnt: top.mnt, dentry: top.dentry}); followed.mnt != top.mnt {
						stack[len(stack)-1] = makeFrame(followed.mnt, followed.dentry, top.name)
					}
				}
			} else {
				next, stepErrno := dstFollowDotDotLocked(dstPath{mnt: cur.mnt, dentry: cur.dentry}, rootPath, noMounts, !noMounts)
				if stepErrno != 0 {
					return failAt(cur.mnt, false, stepErrno)
				}
				stack = append(stack[:0], makeFrame(next.mnt, next.dentry, next.dentry.name))
			}
			if last {
				return terminalDir(false)
			}
			i++
		default:
			isProcMount := false
			var procChildMnt *dstVFSMount
			if interceptProc && part == "proc" && cur.mnt != nil && cur.dentry != nil {
				if c := cur.mnt.topChildAtLocked(cur.dentry, "proc"); c != nil && c.sb != nil && c.sb.isProc {
					isProcMount = true
					procChildMnt = c
				}
			}
			if isProcMount {
				if createDirs {
					return failAt(procChildMnt, true, &PathError{Op: "mkdirat", Path: name, Err: dstErrUnsupportedFS})
				}
				if !noMounts && procChildMnt != nil {
					procChildMnt.touchLookupLocked(keepExpiry)
				}
				procInvalid = false
				procStartIdx = len(stack)
				stack = append(stack, dstWalkFrame{mnt: procChildMnt, isProc: true, name: "proc"})
				i++
				continue
			}

			child := cur.node.entries[part]
			stepMnt := cur.mnt
			var childDentry *dstFSDentry
			isMP := false

			if !noMounts && cur.mnt != nil && cur.dentry != nil && child != nil {
				if last && noTerminalMount && !createDirs {
					isMP = req.disk.isLocalMountpointLocked(cur.dentry, part)
				} else if mounted := cur.mnt.topChildAtLocked(cur.dentry, part); mounted != nil && !mounted.sb.isProc {
					allowTermMP := last && mountpointLookup
					if errno := checkConnected(mounted, allowTermMP); errno != 0 {
						if createDirs {
							if last {
								mounted.touchLookupLocked(keepExpiry)
								return failAt(mounted, false, &PathError{Op: "mkdirat", Path: dstJoinPartsSlash(parts[:i+1]), Err: syscall.EEXIST})
							}
							return failAt(mounted, false, &PathError{Op: "openat", Path: dstJoinPartsSlash(parts[:i+1]), Err: errno})
						}
						return failAt(mounted, false, errno)
					}
					mounted.touchLookupLocked(keepExpiry)
					stepMnt = mounted
					childDentry = mounted.root
					child = mounted.root.node
				}
			}

			if child != nil && child.isSymlink() {
				if createDirs && last {
					relPath := dstJoinPartsSlash(parts[:i+1])
					statRes, statErr := dstNameiLocked(name, dstNameiReq{
						disk:        req.disk,
						start:       req.rootCeiling,
						rootCeiling: req.rootCeiling,
						maxSymlinks: req.maxSymlinks,
						flags:       dstLookupAssertFinalSlash | dstLookupAllowProc | (req.flags & (dstLookupBypassDAC | dstLookupProbe | dstLookupNoDentry | dstLookupNoProc | dstLookupNoMounts)),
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
							parentMnt:          cur.mnt,
							parentDentry:       outDentry(cur.dentry),
							parentNode:         cur.node,
							base:               part,
							mnt:                statRes.mnt,
							node:               statRes.node,
							nodeDentry:         outDentry(statRes.nodeDentry),
							trailingSlash:      endsInSlash,
							lastNorm:           true,
							touchedDiskSymlink: touchedDiskSymlink || statRes.touchedDiskSymlink,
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
					if !child.isEphemeralSB() {
						touchedDiskSymlink = true
					}
					if enforceDAC && !probe {
						dstCoarseNodeRecord(child, false)
					}
					target := child.symlinkTarget
					if !confined && len(target) > 0 && target[0] == '/' {
						procInvalid = false
					}
					if err := expandTarget(target, i, last); err != nil {
						return failAt(stepMnt, false, err)
					}
					if !confined {
						i = 0
					}
					continue
				}
			}
			if !createDirs && last {
				if assertFinalSlash && endsInSlash && child != nil && !child.isDir {
					return failAt(stepMnt, false, syscall.ENOTDIR)
				}
				if childDentry == nil && !noDentry && child != nil && (child.isDir || (cur.dentry != nil && cur.dentry.children[part] != nil)) {
					childDentry = cur.dentry.childLocked(part, child)
				}
				return dstNameiRes{
					parentMnt:          cur.mnt,
					parentDentry:       outDentry(cur.dentry),
					parentNode:         cur.node,
					base:               part,
					mnt:                stepMnt,
					node:               child,
					nodeDentry:         outDentry(childDentry),
					trailingSlash:      endsInSlash,
					lastNorm:           true,
					isMountpoint:       isMP,
					touchedDiskSymlink: touchedDiskSymlink,
				}, nil
			}
			if child == nil {
				if !createDirs {
					return failAt(stepMnt, false, syscall.ENOENT)
				}
				relPath := dstJoinPartsSlash(parts[:i+1])
				if !noMounts && cur.mnt != nil {
					if errno := cur.mnt.checkWriteLocked(); errno != 0 {
						return failAt(cur.mnt, false, &PathError{Op: "mkdirat", Path: relPath, Err: errno})
					}
				}
				if cur.dentry.isDeadLocked() {
					return failAt(cur.mnt, false, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.ENOENT})
				}
				if enforceDAC {
					if errno := cur.node.checkPermLocked(dstPermWrite); errno != 0 {
						return failAt(cur.mnt, false, &PathError{Op: "mkdirat", Path: relPath, Err: errno})
					}
				}
				sb := req.disk.rootSB
				if cur.mnt != nil && cur.mnt.sb != nil {
					sb = cur.mnt.sb
				}
				sb.recordCapDepLocked(false)
				if sb.diskFullForCreate(0) {
					dstRecordCausalCaller(dstCausalFSENOSPC, dstFSOpMkdir, 0, 0, 0, 0, relPath)
					return failAt(cur.mnt, false, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.ENOSPC})
				}
				child = dstFSNewNodeWithSB(req.disk, sb, ModeDir, req.createPerm)
				cur.node.attachEntryLocked(part, child)
				cur.node.touchModTimeLocked()
			} else if !child.isDir {
				if !createDirs {
					return failAt(stepMnt, false, syscall.ENOTDIR)
				}
				relPath := dstJoinPartsSlash(parts[:i+1])
				if last {
					return failAt(stepMnt, false, &PathError{Op: "mkdirat", Path: relPath, Err: syscall.EEXIST})
				}
				return failAt(stepMnt, false, &PathError{Op: "openat", Path: relPath, Err: syscall.ENOTDIR})
			}
			if !last && confined && enforceDAC {
				if errno := checkPerm(child, dstPermRead); errno != 0 {
					if createDirs {
						return failAt(stepMnt, false, &PathError{Op: "openat", Path: dstJoinPartsSlash(parts[:i+1]), Err: errno})
					}
					return failAt(stepMnt, false, errno)
				}
			}
			if childDentry == nil {
				if !noDentry {
					childDentry = cur.dentry.childLocked(part, child)
				} else if cur.dentry != nil {
					if c := cur.dentry.children[part]; c != nil && !c.unlinked && c.node == child {
						childDentry = c
					}
				}
			}
			stack = append(stack, dstWalkFrame{mnt: stepMnt, dentry: childDentry, node: child, name: part})
			i++
		}
	}
	if stack[len(stack)-1].isProc {
		procFrames := stack[procStartIdx:]
		if !allowProc {
			return failAt(procFrames[0].mnt, true, dstErrUnsupportedFS)
		}
		lastPart := parts[len(parts)-1]
		return dstNameiRes{
			mnt:                procFrames[0].mnt,
			procAbs:            dstFormatProcFrames(procFrames, endsInSlash),
			trailingSlash:      endsInSlash,
			finalDot:           lastPart == ".",
			lastNorm:           lastPart != "." && lastPart != "..",
			touchedDiskSymlink: touchedDiskSymlink,
		}, nil
	}
	return terminalDir(false)
}

// dstSplitPathInRootJoinInto splits a Linux os.Root-relative path and joins it
// between prefix and suffix into dst without heap-allocating when the combined
// component count fits dst's capacity.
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

func dstProcFramesIsLeaf(frames []dstWalkFrame) bool {
	if len(frames) == 3 && frames[0].name == "proc" {
		switch frames[2].name {
		case "stat", "mounts", "mountinfo":
			return true
		}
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
