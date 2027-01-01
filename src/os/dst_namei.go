// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build dst

package os

import (
	"errors"
	"internal/strconv"
	"internal/stringslite"
	"slices"
	"syscall"
)

// Unified physical component-wise VFS lookup kernel (namei).
//
// Every path-resolving surface over a simulated host disk — unrooted os calls,
// confined (*os.Root) walks, synthetic /proc overlay lookups, VFS sub-mount
// and bind-mount traversals, openat2 RESOLVE_* constraints, white-box HostFS
// inspection, and per-file disk-fault resolution routes through dstNameiLocked
// so directory traversal, "." / ".." evaluation across mount boundaries,
// trailing-slash assertions, confinement ceilings, permission checks, and
// symlink expansion execute in one loop.

var dstErrEmptyPath = errors.New("empty path")

type dstLookupFlags uint32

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

	// dstLookupPreflightEMFILE fails intermediate doInRoot directory opens with
	// EMFILE when the calling process's virtual FD table is full.
	dstLookupPreflightEMFILE

	// dstLookupReadlink fences unmodeled intermediate /proc subpaths with
	// dstErrUnsupportedFS during readlink walks.
	dstLookupReadlink
)

const (
	dstResolveNoXdev       uint8 = 0x01
	dstResolveNoMagiclinks uint8 = 0x02
	dstResolveNoSymlinks   uint8 = 0x04
	dstResolveBeneath      uint8 = 0x08
	dstResolveInRoot       uint8 = 0x10
)

const (
	dstMaxSymlinks     = 40
	dstPathMax         = 4096
	dstRootMaxSteps    = 255
	dstRootMaxRestarts = 8
)

type dstWalkFrame struct {
	mnt       *dstVFSMount // nil when dstLookupNoMounts
	dentry    *dstFSDentry // nil when dstLookupNoDentry or isProc
	node      *dstFSNode   // nil when isProc
	name      string
	procEntry dstProcEntry
	isProc    bool
}

type dstNameiReq struct {
	disk        *dstFSDisk
	start       dstPath      // starting (mnt, dentry) for relative lookups (zero = (disk.rootMnt, disk.rootDentry))
	startProc   *dstProcFile // non-nil when starting dirfd is an open /proc directory
	rootCeiling dstPath      // zero when unconfined, non-zero under os.Root confinement
	maxSymlinks int
	flags       dstLookupFlags
	resolve     uint8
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
	anonPipe           *dstPipe      // non-nil when magic link jumped to an anonymous pipe
	procAbs            string        // non-empty when dstLookupAllowProc resolved inside procfs or nsfs
	parentProcEntry    *dstProcEntry // parent /proc directory entry when procAbs != "" resolved a child component
	procEntry          *dstProcEntry // resolved entry when procAbs != "" (nil only on missing LAST_NORM leaf)
	trailingSlash      bool
	finalDot           bool // true iff resolution terminated at a "." component
	lastNorm           bool // true iff resolution terminated at a normal directory entry component (Linux LAST_NORM)
	isMountpoint       bool // true when dstLookupNoTerminalMount stopped at an active mountpoint entry
	isMountRoot        bool // true when resolved target sits at the root of its vfsmount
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
	preflightEMFILE := req.flags&dstLookupPreflightEMFILE != 0
	readlink := req.flags&dstLookupReadlink != 0
	noMounts := req.flags&dstLookupNoMounts != 0
	noTerminalMount := req.flags&dstLookupNoTerminalMount != 0
	mountpointLookup := req.flags&dstLookupMountpoint != 0
	keepExpiry := req.flags&(dstLookupUmount|dstLookupBypassDAC|dstLookupProbe) != 0
	confined := req.rootCeiling.dentry != nil

	noXdev := req.resolve&dstResolveNoXdev != 0
	noSymlinks := req.resolve&dstResolveNoSymlinks != 0
	noMagiclinks := noSymlinks || req.resolve&dstResolveNoMagiclinks != 0
	beneath := req.resolve&dstResolveBeneath != 0
	inRoot := req.resolve&dstResolveInRoot != 0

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
		partsBuf     [16]string
		stackBuf     [16]dstWalkFrame
		parts        []string
		endsInSlash  bool
		stack        []dstWalkFrame
		startMnt     *dstVFSMount
		procStartIdx = -1
		minProcDepth = 0
	)

	initProcStackFromFile := func(procMnt *dstVFSMount, pf *dstProcFile) {
		if !noMounts && procMnt != nil {
			procMnt.touchLookupLocked(keepExpiry)
		}
		if procMnt == nil || procMnt.detached || procMnt.parent == nil || procMnt.mountpoint == nil {
			stack = stackBuf[:0]
			procStartIdx = 0
		} else {
			stack = append(stackBuf[:0], makeFrame(procMnt.parent, procMnt.mountpoint, procMnt.mountpoint.name))
			procStartIdx = 1
		}
		rootEntry := dstProcStaticDirEntry(procMnt, "/proc")
		stack = append(stack, dstWalkFrame{mnt: procMnt, isProc: true, name: "proc", procEntry: rootEntry})
		switch pf.entryKind {
		case dstProcEntryStaticDir:
			rest := pf.canonicalPath[len("/proc"):]
			prefixLen := len("/proc")
			for len(rest) > 0 {
				rest = rest[1:]
				slash := stringslite.IndexByte(rest, '/')
				seg := rest
				if slash >= 0 {
					seg = rest[:slash]
					rest = rest[slash:]
				} else {
					rest = ""
				}
				prefixLen += 1 + len(seg)
				subPath := pf.canonicalPath[:prefixLen]
				stack = append(stack, dstWalkFrame{mnt: procMnt, isProc: true, name: seg, procEntry: dstProcStaticDirEntry(procMnt, subPath)})
			}
		case dstProcEntryTaskDir:
			taskEntry := dstProcEntryFromFile(pf)
			taskEntry.mnt = procMnt
			stack = append(stack, dstWalkFrame{mnt: procMnt, isProc: true, name: strconv.Itoa(pf.fdDirPID), procEntry: taskEntry})
		case dstProcEntryFDDir, dstProcEntryNSDir:
			taskEntry := dstProcTaskDirEntry(procMnt, pf.fdDirPID, pf.fdDirHost, pf.fdDirProc, pf.taskStart)
			leafName := "fd"
			if pf.entryKind == dstProcEntryNSDir {
				leafName = "ns"
			}
			leafEntry := dstProcEntryFromFile(pf)
			leafEntry.mnt = procMnt
			stack = append(stack,
				dstWalkFrame{mnt: procMnt, isProc: true, name: strconv.Itoa(pf.fdDirPID), procEntry: taskEntry},
				dstWalkFrame{mnt: procMnt, isProc: true, name: leafName, procEntry: leafEntry},
			)
		}
		if !probe && pf.fdDirPID > 0 {
			_ = dstProcObserveTaskAlive(req.disk.host, pf.fdDirPID, pf.fdDirProc)
		}
	}

	if confined {
		var err error
		parts, endsInSlash, err = dstSplitPathInRootJoinInto(name, nil, nil, partsBuf[:0])
		if err != nil {
			return dstNameiRes{}, wrapCreateWhole(err)
		}
		ceil := req.rootCeiling
		stack = append(stackBuf[:0], makeFrame(ceil.mnt, ceil.dentry, ceil.dentry.name))
		startMnt = ceil.mnt
	} else {
		if stringslite.IndexByte(name, 0) >= 0 {
			return dstNameiRes{}, syscall.EINVAL
		}
		if name == "" {
			return dstNameiRes{}, syscall.ENOENT
		}
		parts, endsInSlash = dstFSComponentsInto(name, partsBuf[:0])
		if req.startProc != nil && (name[0] != '/' || inRoot) {
			initProcStackFromFile(req.start.mnt, req.startProc)
			startMnt = stack[procStartIdx].mnt
			if beneath || inRoot {
				minProcDepth = len(stack) - procStartIdx
			}
		} else {
			start := req.start
			if (name[0] == '/' && !inRoot) || start.dentry == nil {
				start = rootPath
			}
			if (inRoot || beneath) && start.dentry != nil {
				rootPath = start
			}
			stack = append(stackBuf[:0], makeFrame(start.mnt, start.dentry, start.dentry.name))
			startMnt = start.mnt
		}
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

	isMntRoot := func(m *dstVFSMount, d *dstFSDentry) bool {
		return m != nil && d != nil && d == m.root
	}

	terminalDir := func(finalDot bool) (dstNameiRes, error) {
		cur := stack[len(stack)-1]
		if cur.isProc {
			return dstNameiRes{
				base:               "..",
				mnt:                cur.mnt,
				trailingSlash:      endsInSlash,
				finalDot:           finalDot,
				isMountRoot:        cur.procEntry.canonicalPath == "/proc",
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
				isMountRoot:        isMntRoot(cur.mnt, cur.dentry),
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
			isMountRoot:        isMntRoot(cur.mnt, cur.dentry),
			touchedDiskSymlink: touchedDiskSymlink,
		}, nil
	}

	steps := 0
	restarts := 0
	symlinks := 0

	expandTarget := func(target string, idx int, last bool) error {
		if noSymlinks {
			return wrapCreateWhole(syscall.ELOOP)
		}
		if beneath && len(target) > 0 && target[0] == '/' {
			return wrapCreateWhole(syscall.EXDEV)
		}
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
		if len(target) > 0 && target[0] == '/' {
			if noXdev && rootPath.mnt != startMnt {
				return wrapCreateWhole(syscall.EXDEV)
			}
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
			procStartIdx = -1
			continue
		}
		if preflightEMFILE && !last {
			return failAt(cur.mnt, cur.isProc, syscall.EMFILE)
		}
		if preflight && last && !endsInSlash {
			return dstNameiRes{mnt: cur.mnt, procAbs: cur.procEntry.canonicalPath, touchedDiskSymlink: touchedDiskSymlink}, nil
		}

		shouldFollow := !last || (!endsInSlash && !noFollow) || (endsInSlash && !noFollowFinalSlash)

		if cur.isProc {
			procFrames := stack[procStartIdx:]
			procMnt := procFrames[0].mnt
			if errno := dstProcMayLookupLocked(cur.procEntry, probe); errno != 0 {
				return failAt(procMnt, true, errno)
			}
			switch part {
			case ".":
				i++
				continue
			case "..":
				if beneath && minProcDepth > 0 && len(procFrames) <= minProcDepth {
					return failAt(procMnt, true, syscall.EXDEV)
				}
				if inRoot && minProcDepth > 0 && len(procFrames) <= minProcDepth {
					i++
					continue
				}
				if len(procFrames) > 1 {
					stack = stack[:len(stack)-1]
					i++
					continue
				}
				// len(procFrames) == 1 (".../proc/.."): exits the proc mount point
				// back to its parent mount via the standard ".." branch below.
			default:
				needFDLinkTarget := readlink || (confined && shouldFollow)
				child, magicTarget, fdTarget, isMagicLink, modeledShape, stepErrno := dstProcLookupChildLocked(req.disk, procMnt, cur.procEntry, part, probe, needFDLinkTarget)
				if stepErrno != 0 {
					if last && allowProc && ((endsInSlash && noFollowFinalSlash) || (stepErrno == syscall.ENOENT && noTerminalMount)) {
						suffix := part
						if endsInSlash {
							suffix += "/"
						}
						parentCopy := cur.procEntry
						return dstNameiRes{
							parentMnt:          procMnt,
							parentProcEntry:    &parentCopy,
							mnt:                procMnt,
							procAbs:            cur.procEntry.canonicalPath + "/" + suffix,
							trailingSlash:      endsInSlash,
							lastNorm:           true,
							touchedDiskSymlink: touchedDiskSymlink,
						}, nil
					}
					if stepErrno == syscall.ENOENT && (!allowProc || (readlink && !modeledShape)) {
						return failAt(procMnt, true, dstErrUnsupportedFS)
					}
					return failAt(procMnt, true, stepErrno)
				}
				if child.kind == dstProcEntrySymlink && shouldFollow {
					if !isMagicLink || confined {
						if err := expandTarget(child.linkTarget, i, last); err != nil {
							return failAt(procMnt, true, err)
						}
						if !confined {
							i = 0
						}
						continue
					}
					symlinks++
					if symlinks > req.maxSymlinks || noMagiclinks {
						return failAt(procMnt, true, syscall.ELOOP)
					}
					if beneath || inRoot {
						return failAt(procMnt, true, syscall.EXDEV)
					}
					if fdTarget == nil {
						if noXdev && magicTarget.mnt != startMnt {
							return failAt(magicTarget.mnt, true, syscall.EXDEV)
						}
						if !last || (assertFinalSlash && endsInSlash) {
							return failAt(magicTarget.mnt, true, syscall.ENOTDIR)
						}
						if !allowProc {
							return failAt(magicTarget.mnt, true, dstErrUnsupportedFS)
						}
						entryCopy := magicTarget
						return dstNameiRes{
							mnt:                magicTarget.mnt,
							procAbs:            magicTarget.canonicalPath,
							procEntry:          &entryCopy,
							trailingSlash:      endsInSlash,
							lastNorm:           true,
							touchedDiskSymlink: touchedDiskSymlink,
						}, nil
					}
					switch target := fdTarget.(type) {
					case *dstFile:
						targetMnt, targetDentry, targetNode := target.mnt, target.dentry, target.node
						if noXdev && targetMnt != startMnt {
							return failAt(targetMnt, false, syscall.EXDEV)
						}
						if !noMounts {
							if errno := checkConnected(targetMnt, last && mountpointLookup); errno != 0 {
								return failAt(targetMnt, false, errno)
							}
							targetMnt.touchLookupLocked(keepExpiry)
						}
						if !last {
							if !targetNode.isDir {
								return failAt(targetMnt, false, syscall.ENOTDIR)
							}
							frameName := "/"
							if targetDentry != nil {
								frameName = targetDentry.name
							}
							stack = append(stack[:0], dstWalkFrame{
								mnt:    targetMnt,
								dentry: targetDentry,
								node:   targetNode,
								name:   frameName,
							})
							procStartIdx = -1
							i++
							continue
						}
						if assertFinalSlash && endsInSlash && !targetNode.isDir {
							return failAt(targetMnt, false, syscall.ENOTDIR)
						}
						baseName := "/"
						if targetDentry != nil {
							baseName = targetDentry.name
						}
						return dstNameiRes{
							base:               baseName,
							mnt:                targetMnt,
							node:               targetNode,
							nodeDentry:         outDentry(targetDentry),
							trailingSlash:      endsInSlash,
							lastNorm:           false,
							isMountRoot:        isMntRoot(targetMnt, targetDentry),
							touchedDiskSymlink: touchedDiskSymlink,
						}, nil
					case *dstPipeEnd:
						if target.p.node != nil {
							targetMnt, targetDentry, targetNode := target.mnt, target.dentry, target.p.node
							if noXdev && targetMnt != startMnt {
								return failAt(targetMnt, false, syscall.EXDEV)
							}
							if !noMounts {
								if errno := checkConnected(targetMnt, last && mountpointLookup); errno != 0 {
									return failAt(targetMnt, false, errno)
								}
								targetMnt.touchLookupLocked(keepExpiry)
							}
							if !last || endsInSlash {
								return failAt(targetMnt, false, syscall.ENOTDIR)
							}
							baseName := "/"
							if targetDentry != nil {
								baseName = targetDentry.name
							}
							return dstNameiRes{
								base:               baseName,
								mnt:                targetMnt,
								node:               targetNode,
								nodeDentry:         outDentry(targetDentry),
								trailingSlash:      endsInSlash,
								lastNorm:           false,
								isMountRoot:        isMntRoot(targetMnt, targetDentry),
								touchedDiskSymlink: touchedDiskSymlink,
							}, nil
						}
						if noXdev {
							return failAt(cur.mnt, true, syscall.EXDEV)
						}
						if !last || endsInSlash {
							return failAt(cur.mnt, true, syscall.ENOTDIR)
						}
						return dstNameiRes{
							mnt:                cur.mnt,
							anonPipe:           target.p,
							trailingSlash:      endsInSlash,
							lastNorm:           false,
							touchedDiskSymlink: touchedDiskSymlink,
						}, nil
					case *dstProcFile:
						targetMnt := target.mnt
						if noXdev && targetMnt != startMnt {
							return failAt(targetMnt, true, syscall.EXDEV)
						}
						if !noMounts && targetMnt != nil {
							targetMnt.touchLookupLocked(keepExpiry)
						}
						if !last {
							if !target.isDir {
								return failAt(targetMnt, true, syscall.ENOTDIR)
							}
							initProcStackFromFile(targetMnt, target)
							i++
							continue
						}
						if assertFinalSlash && endsInSlash && !target.isDir {
							return failAt(targetMnt, true, syscall.ENOTDIR)
						}
						if !allowProc {
							return failAt(targetMnt, true, dstErrUnsupportedFS)
						}
						jumpedEntry := dstProcEntryFromFile(target)
						return dstNameiRes{
							mnt:                targetMnt,
							procAbs:            target.canonicalPath,
							procEntry:          &jumpedEntry,
							trailingSlash:      endsInSlash,
							lastNorm:           false,
							isMountRoot:        target.canonicalPath == "/proc",
							touchedDiskSymlink: touchedDiskSymlink,
						}, nil
					}
				}
				if !last {
					if !child.mode.IsDir() {
						return failAt(child.mnt, true, syscall.ENOTDIR)
					}
					stack = append(stack, dstWalkFrame{mnt: child.mnt, isProc: true, name: part, procEntry: child})
					i++
					continue
				}
				if assertFinalSlash && endsInSlash && !child.mode.IsDir() {
					return failAt(child.mnt, true, syscall.ENOTDIR)
				}
				if !allowProc {
					return failAt(child.mnt, true, dstErrUnsupportedFS)
				}
				parentCopy := cur.procEntry
				entryCopy := child
				return dstNameiRes{
					parentMnt:          procMnt,
					parentProcEntry:    &parentCopy,
					mnt:                child.mnt,
					procAbs:            child.canonicalPath,
					procEntry:          &entryCopy,
					trailingSlash:      endsInSlash,
					lastNorm:           true,
					isMountRoot:        child.canonicalPath == "/proc",
					touchedDiskSymlink: touchedDiskSymlink,
				}, nil
			}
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
				if procStartIdx == 0 {
					i++
					continue
				}
				stack = stack[:len(stack)-1]
				procStartIdx = -1
				top := stack[len(stack)-1]
				if !noMounts && !confined && top.mnt != nil && top.dentry != nil {
					if followed := dstFollowMountLocked(dstPath{mnt: top.mnt, dentry: top.dentry}); followed.mnt != top.mnt {
						stack[len(stack)-1] = makeFrame(followed.mnt, followed.dentry, top.name)
						top = stack[len(stack)-1]
					}
				}
				if noXdev && top.mnt != startMnt {
					return failAt(top.mnt, false, syscall.EXDEV)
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
						top = stack[len(stack)-1]
					}
				}
				if noXdev && top.mnt != startMnt {
					return failAt(top.mnt, false, syscall.EXDEV)
				}
			} else {
				next, stepErrno := dstFollowDotDotLocked(dstPath{mnt: cur.mnt, dentry: cur.dentry}, rootPath, noMounts, !noMounts, beneath)
				if stepErrno != 0 {
					return failAt(cur.mnt, false, stepErrno)
				}
				if noXdev && next.mnt != startMnt {
					return failAt(next.mnt, false, syscall.EXDEV)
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
			if isProcMount && !(allowProc && last && noTerminalMount && !createDirs) {
				if createDirs {
					return failAt(procChildMnt, true, &PathError{Op: "mkdirat", Path: name, Err: dstErrUnsupportedFS})
				}
				if noXdev && procChildMnt != startMnt {
					return failAt(procChildMnt, true, syscall.EXDEV)
				}
				if !noMounts && procChildMnt != nil {
					procChildMnt.touchLookupLocked(keepExpiry)
				}
				rootEntry, rootErrno := dstProcRootEntry(procChildMnt)
				if rootErrno != 0 {
					return failAt(procChildMnt, true, rootErrno)
				}
				procStartIdx = len(stack)
				stack = append(stack, dstWalkFrame{mnt: procChildMnt, isProc: true, name: "proc", procEntry: rootEntry})
				i++
				continue
			}

			child := cur.node.entries[part]
			stepMnt := cur.mnt
			var childDentry *dstFSDentry
			isMP := false

			if isProcMount {
				if child == nil {
					child = req.disk.procMPNode
				}
				isMP = true
			} else if !noMounts && cur.mnt != nil && cur.dentry != nil && child != nil {
				if last && noTerminalMount && !createDirs {
					isMP = req.disk.isLocalMountpointLocked(cur.dentry, part)
				} else if mounted := cur.mnt.topChildAtLocked(cur.dentry, part); mounted != nil && !mounted.sb.isProc {
					if noXdev && mounted != startMnt {
						return failAt(mounted, false, syscall.EXDEV)
					}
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
					var procIsDir bool
					if statErr == nil && statRes.procAbs != "" {
						procIsDir = statRes.procEntry.mode.IsDir()
					} else if statErr == nil && statRes.node == nil {
						statErr = syscall.ENOENT
					}
					switch {
					case statErr == nil && ((statRes.node != nil && statRes.node.isDir) || procIsDir):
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
				if createDirs || shouldFollow {
					if !child.isEphemeralSB() {
						touchedDiskSymlink = true
					}
					if enforceDAC && !probe {
						dstCoarseNodeRecord(child, false)
					}
					target := child.symlinkTarget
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
				if !isProcMount && childDentry == nil && !noDentry && child != nil && (child.isDir || (cur.dentry != nil && cur.dentry.children[part] != nil)) {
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
					isMountRoot:        isMntRoot(stepMnt, childDentry),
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
	if top := stack[len(stack)-1]; top.isProc {
		if !allowProc {
			return failAt(top.mnt, true, dstErrUnsupportedFS)
		}
		lastPart := ""
		if len(parts) > 0 {
			lastPart = parts[len(parts)-1]
		}
		entryCopy := top.procEntry
		return dstNameiRes{
			mnt:                top.mnt,
			procAbs:            top.procEntry.canonicalPath,
			procEntry:          &entryCopy,
			trailingSlash:      endsInSlash,
			finalDot:           lastPart == ".",
			lastNorm:           lastPart != "" && lastPart != "." && lastPart != "..",
			isMountRoot:        top.procEntry.canonicalPath == "/proc",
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
