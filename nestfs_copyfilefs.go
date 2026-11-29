// Copyright 2026 Cloudfra
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package ufs

// CopyFile is [types.CopyFileFS]: it walks both paths down through every
// nested mount to the inner file systems that hold them, and copies within one
// of them with polyfills.CopyFile or between two with ops.Copy.

import (
	"errors"
	"fmt"
	"io/fs"
	"reflect"

	"github.com/cloudfra/ufs/drivers/polyfills"
	"github.com/cloudfra/ufs/drivers/types"
	"github.com/cloudfra/ufs/internal/archive"
	"github.com/cloudfra/ufs/internal/pathutil"
	"github.com/cloudfra/ufs/internal/ufserrors"
	"github.com/cloudfra/ufs/ops"
)

var _ types.CopyFileFS = (*nestFS)(nil)

// CopyFile copies the regular file at srcPath to dstPath, which must not
// exist.
//
// Both paths are resolved the way Rename resolves them: through every mount,
// including a nestFS mounted as a file system (as [FSBuilder.MountFS]
// allows) and the content of an auto-mounted archive, down to the inner file
// system that holds each one, and the copy is grouped by those two. When one
// file system holds both ends, or is mounted at both, the paths are aware of
// each other there and the copy is [polyfills.CopyFile] within it, so a native
// copy (a reflink, a server-side copy) keeps its efficiency. When two hold
// them, the paths share nothing below the nest and the copy is [ops.Copy]
// between the two, after which a destination that did not all arrive is
// removed.
//
// CopyFile copies one file, so one mount holds each end. A tree that spans
// mounts is copied file by file by [ops.Rsync], or moved by Rename, each file
// through this method or the file system's own. An archive's auto-mounted
// content is the nest's view of the archive file, so copying the archive
// copies the file and its content comes with it, and copying out of the
// content is allowed.
//
// The destination is refused, as Rename refuses it:
//   - with fs.ErrExist when it is taken, including by a mount point or by a
//     directory that is there only because a mount is below it (an archive's
//     auto-mount is not a mount for this, as it is not for Rename);
//   - with fs.ErrPermission inside the content of a mounted archive, which
//     is read-only;
//   - with fs.ErrExist when it is an archive name whose content directory
//     (name plus ".d") already exists, which the archive would hide.
//
// The source must be a regular file: a directory, a mount point included,
// reports fs.ErrInvalid. Either path being the root reports fs.ErrPermission.
func (fsys *nestFS) CopyFile(srcPath string, dstPath string) error {
	for _, name := range []string{srcPath, dstPath} {
		if err := fsys.validPath(types.OpCopy, name); err != nil {
			return err
		}
		if pathutil.IsCwd(name) {
			return ufserrors.NewPathError(types.OpCopy, name, fs.ErrPermission)
		}
	}
	src, err := fsys.renameLevels(srcPath)
	if err != nil {
		return err
	}
	dst, err := fsys.renameLevels(dstPath)
	if err != nil {
		return err
	}
	srcLeaf, dstLeaf := src[len(src)-1], dst[len(dst)-1]
	if err := fsys.checkCopySource(srcPath); err != nil {
		return err
	}
	if err := fsys.checkCopyDestination(dstPath, dst); err != nil {
		return err
	}
	// The copy is grouped by the inner file systems its two ends resolve to.
	// One file system holding both, or one mounted at both, copies within
	// itself through polyfills.CopyFile, natively where it can; two copy
	// between them through ops.Copy.
	srcFS, dstFS := srcLeaf.fsys.fsys, dstLeaf.fsys.fsys
	sameFS := srcLeaf.fsys == dstLeaf.fsys || types.SameFS(srcFS, dstFS)
	err = withLeaves(srcLeaf.fsys, dstLeaf.fsys, func() error {
		if sameFS {
			return polyfills.CopyFile(dstFS, srcLeaf.name, dstLeaf.name)
		}
		if err := ops.Copy(srcFS, srcLeaf.name, dstFS, dstLeaf.name); err != nil {
			// ops.Copy can leave part of the file behind when the stream
			// fails (#567). The destination was checked to be free, so what
			// is there now is only that part, and it goes.
			return ufserrors.Join(err, removeIfPresent(dstFS, dstLeaf.name))
		}
		return nil
	})
	return copyPathError(err, srcPath, srcLeaf.name, dstPath, dstLeaf.name)
}

// removeIfPresent removes name from fsys, a name that is already gone being no
// error.
func removeIfPresent(fsys types.WriteFS, name string) error {
	if err := fsys.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// checkCopySource refuses a source that is not a regular file, following a
// symbolic link to what it names as the copy does.
func (fsys *nestFS) checkCopySource(srcPath string) error {
	info, err := fsys.Stat(srcPath)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ufserrors.NewPathError(types.OpCopy, srcPath, fmt.Errorf("%q is not a regular file, %w", srcPath, fs.ErrInvalid))
	}
	return nil
}

// checkCopyDestination refuses a destination the nest cannot create a file at:
// one that is taken, by a node or by the mounts the nest shows there, one
// inside an archive's read-only content, and an archive name whose content
// directory the archive would hide. levels is dstPath resolved by
// renameLevels.
func (fsys *nestFS) checkCopyDestination(dstPath string, levels []renameLevel) error {
	leaf := levels[len(levels)-1]
	if leaf.fsys.inArchive {
		return ufserrors.NewPathError(types.OpCopy, dstPath, fmt.Errorf("archive content cannot be changed, %w", fs.ErrPermission))
	}
	for _, level := range levels {
		if pathutil.IsCwd(level.name) {
			// dstPath is the root of a mount, which is a directory.
			return ufserrors.NewPathError(types.OpCopy, dstPath, fmt.Errorf("%q is a mount point, %w", dstPath, fs.ErrExist))
		}
		for _, mounted := range level.fsys.mounts.mountsUnder(level.name) {
			// An archive's auto-mount is the nest's own view of a file the
			// file system holds, not a mount anyone made: it says nothing
			// about whether the name is free, which the lookup below answers.
			if !isArchiveMountPath(mounted) {
				return ufserrors.NewPathError(types.OpCopy, dstPath, fmt.Errorf("%q is mounted below it, %w", mounted, fs.ErrExist))
			}
		}
	}
	if archive.IsMountablePath(leaf.name) {
		if _, err := fsys.Lstat(dstPath + archiveDirExt); err == nil {
			return ufserrors.NewPathError(types.OpCopy, dstPath,
				fmt.Errorf("%q would hide the existing directory %q, %w", dstPath, dstPath+archiveDirExt, fs.ErrExist))
		}
	}
	if _, err := fsys.Lstat(dstPath); err == nil {
		return ufserrors.NewPathError(types.OpCopy, dstPath, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// withLeaves runs call inside the read sections of the one or two nests that
// hold the copy's two ends, so neither nest's Close takes its file system away
// during the copy. Two nests are always locked in the same order, by address,
// so two copies running the opposite way cannot each hold one lock while a
// Close waits on the other.
func withLeaves(a *nestFS, b *nestFS, call func() error) error {
	first, second := a, b
	if reflect.ValueOf(b).Pointer() < reflect.ValueOf(a).Pointer() {
		first, second = b, a
	}
	first.mu.RLock()
	defer first.mu.RUnlock()
	if second != first {
		second.mu.RLock()
		defer second.mu.RUnlock()
	}
	if first.closed.Load() || second.closed.Load() {
		return ufserrors.NewPathError(types.OpCopy, "", fs.ErrClosed)
	}
	return call()
}

// copyPathError puts the nest's path back into a *fs.PathError from the file
// system that copied, naming srcPath when the error is about the source and
// dstPath otherwise: the file system reports each end by the name it knows it
// by, srcSub or dstSub.
func copyPathError(err error, srcPath string, srcSub string, dstPath string, dstSub string) error {
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) {
		return err
	}
	switch pathErr.Path {
	case srcSub:
		return &fs.PathError{Op: pathErr.Op, Path: srcPath, Err: pathErr.Err}
	case dstSub, "":
		return &fs.PathError{Op: pathErr.Op, Path: dstPath, Err: pathErr.Err}
	}
	return err
}
