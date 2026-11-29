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
// nested mount to the file systems that hold them, copies natively where one
// file system holds both, and streams through the nest where none does.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"reflect"

	"github.com/cloudfra/ufs/drivers/polyfills"
	"github.com/cloudfra/ufs/drivers/types"
	"github.com/cloudfra/ufs/internal/archive"
	"github.com/cloudfra/ufs/internal/pathutil"
	"github.com/cloudfra/ufs/internal/ufserrors"
)

var _ types.CopyFileFS = (*nestFS)(nil)

// CopyFile copies the regular file at srcPath to dstPath, which must not
// exist.
//
// Both paths are resolved the way Rename resolves them: through every mount,
// including a nestFS mounted as a file system (as [FSBuilder.MountFS]
// allows) and the content of an auto-mounted archive, down to the file system
// that holds each one. Paths that end in one file system are aware of each
// other there, so the copy is that file system's own (a native copy, a
// reflink or a server-side copy keeps its efficiency), and that holds as well
// for two mount points of one file system. Paths that end in two file systems
// share nothing below the nest, so the content is streamed from one to the
// other through it, created exclusively and with the source's permission bits
// where the destination keeps them, and a partial destination is removed if
// the stream fails.
//
// The destination is refused, as Rename refuses it:
//   - with fs.ErrExist when it is taken, including by a mount point or by a
//     directory that is there only because a mount is below it;
//   - with fs.ErrPermission inside the content of a mounted archive, which
//     is read-only;
//   - with fs.ErrExist when it is an archive name whose content directory
//     (name plus ".d") already exists, which the archive would hide.
//
// The source must be a regular file: a directory, a mount point included,
// reports fs.ErrInvalid. Copying out of an archive's content is allowed.
// Either path being the root reports fs.ErrPermission.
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
	if srcLeaf.fsys == dstLeaf.fsys || sameLeaf(srcLeaf.fsys.fsys, dstLeaf.fsys.fsys) {
		err := withLeaves(srcLeaf.fsys, dstLeaf.fsys, func() error {
			return polyfills.CopyFile(dstLeaf.fsys.fsys, srcLeaf.name, dstLeaf.name)
		})
		return copyPathError(err, srcPath, srcLeaf.name, dstPath, dstLeaf.name)
	}
	return fsys.streamCopy(srcPath, dstPath)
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
		if mounted := level.fsys.mounts.mountsUnder(level.name); len(mounted) > 0 {
			return ufserrors.NewPathError(types.OpCopy, dstPath, fmt.Errorf("%q is mounted below it, %w", mounted[0], fs.ErrExist))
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

// sameLeaf reports whether two mounts hold one set of data: the same file
// system value mounted twice, or two that say they are the same through
// [types.ComparableFS]. The value is compared first and by its pointer, so a
// wrapper whose IsSame answers for the file system it wraps rather than for
// itself still counts as itself, and a value of a type that cannot be compared
// with == does not panic.
func sameLeaf(a types.WriteFS, b types.WriteFS) bool {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	if va.Kind() == reflect.Pointer && vb.Kind() == reflect.Pointer && va.Type() == vb.Type() && va.Pointer() == vb.Pointer() {
		return true
	}
	return types.SameFS(a, b)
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

// streamCopy copies srcPath to dstPath through this nest, for two ends that no
// one file system holds. The destination is created exclusively, which closes
// the window between the check that it is free and its creation, and with the
// source's permission bits where its file system keeps them. A destination
// whose content did not all arrive is removed.
func (fsys *nestFS) streamCopy(srcPath string, dstPath string) (err error) {
	in, err := fsys.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { err = ufserrors.Join(err, in.Close()) }()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := fsys.OpenFile(dstPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		err = ufserrors.Join(ufserrors.NewPathError(types.OpCopy, dstPath, ufserrors.Join(copyErr, closeErr)), fsys.Remove(dstPath))
		return err
	}
	return nil
}
