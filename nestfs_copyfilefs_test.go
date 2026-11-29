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

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/cloudfra/ufs/drivers/types"
	ufsTesting "github.com/cloudfra/ufs/testing"
)

// copyTree is a nest with every kind of level a copy can cross:
//
//	m        a recording file system, mounted directly
//	n        a nestFS mounted as a file system, with its own base and
//	n/deep   a recording file system mounted inside it
//	p/q      a mount whose parent p exists only because of it
//	s1, s2   one recording file system mounted at two places
//	data.zip an archive in the base, auto-mounted at data.zip.d
type copyTree struct {
	fsys   FS
	m      *recordingFS
	deep   *recordingFS
	shared *recordingFS
}

func newCopyTree(t *testing.T) copyTree {
	t.Helper()
	tree := copyTree{m: newRecordingFS(t), deep: newRecordingFS(t), shared: newRecordingFS(t)}
	inner, err := NewFSBuilder("memory://").MountFS("deep", tree.deep).Build(t.Context())
	ufsTesting.Must(t, err)
	tree.fsys, err = NewFSBuilder("memory://").
		MountFS("m", tree.m).
		MountFS("n", inner).
		MountFS("p/q", newRecordingFS(t)).
		MountFS("s1", tree.shared).
		MountFS("s2", tree.shared).
		Build(t.Context())
	ufsTesting.Must(t, err)
	t.Cleanup(ufsTesting.ValidateClose(t, tree.fsys))
	for name, content := range map[string]string{
		"m/a.txt": "a", "n/deep/x.txt": "x", "n/top.txt": "top", "s1/f.txt": "f", "root.txt": "root",
	} {
		writeTestFile(t, tree.fsys, name, []byte(content))
	}
	writeTestFile(t, tree.fsys, "data.zip", makeTestZip(t, "in"))
	return tree
}

func copyFile(fsys FS, src string, dst string) error {
	return fsys.(types.CopyFileFS).CopyFile(src, dst)
}

// copiedNatively checks that rec received exactly the one native copy want,
// named the way that file system names its own paths.
func copiedNatively(t *testing.T, rec *recordingFS, want string) {
	t.Helper()
	var copies []string
	for _, call := range rec.took() {
		if len(call) > 5 && call[:5] == "copy " {
			copies = append(copies, call)
		}
	}
	if !slices.Equal(copies, []string{want}) {
		t.Errorf("native copies received %q, want %q", copies, []string{want})
	}
}

// TestNestFSCopyFileNative checks the copies whose two ends one file system
// holds: within a mount, within a mount nested inside a mounted nestFS, and
// between two mount points of one file system. Each is that file system's own
// copy, made with the names it knows the paths by.
func TestNestFSCopyFileNative(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, src, dst string
		rec            func(copyTree) *recordingFS
		want           string
	}{
		{"WithinAMount", "m/a.txt", "m/c.txt", func(c copyTree) *recordingFS { return c.m }, "copy a.txt c.txt"},
		{"WithinANestedMount", "n/deep/x.txt", "n/deep/y.txt", func(c copyTree) *recordingFS { return c.deep }, "copy x.txt y.txt"},
		{"BetweenTwoMountsOfOneFS", "s1/f.txt", "s2/g.txt", func(c copyTree) *recordingFS { return c.shared }, "copy f.txt g.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tree := newCopyTree(t)
			if err := copyFile(tree.fsys, tc.src, tc.dst); err != nil {
				t.Fatalf("CopyFile(%q, %q) = %v, want nil", tc.src, tc.dst, err)
			}
			copiedNatively(t, tc.rec(tree), tc.want)
		})
	}
}

// TestNestFSCopyFileAcrossLevels copies between ends no one file system holds:
// out of a nested mount into another mount, into the base of the nest, and
// into the base of the mounted nestFS, and out of an archive's content. The
// content is streamed through the nest, so it arrives without any native copy.
func TestNestFSCopyFileAcrossLevels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, src, dst, want string }{
		{"NestedMountToMount", "n/deep/x.txt", "m/x.txt", "x"},
		{"NestedMountToBase", "n/deep/x.txt", "x.txt", "x"},
		{"MountToNestedBase", "m/a.txt", "n/a.txt", "a"},
		{"BaseToNestedMount", "root.txt", "n/deep/root.txt", "root"},
		{"OutOfAnArchive", "data.zip.d/in.txt", "m/in.txt", "in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tree := newCopyTree(t)
			if err := copyFile(tree.fsys, tc.src, tc.dst); err != nil {
				t.Fatalf("CopyFile(%q, %q) = %v, want nil", tc.src, tc.dst, err)
			}
			assertFileContent(t, tree.fsys, tc.dst, tc.want)
			assertFileContent(t, tree.fsys, tc.src, tc.want)
			for _, rec := range []*recordingFS{tree.m, tree.deep, tree.shared} {
				for _, call := range rec.took() {
					if len(call) > 5 && call[:5] == "copy " {
						t.Errorf("a copy across file systems was handed to one of them as %q", call)
					}
				}
			}
		})
	}
}

// TestNestFSCopyFileKeepsMode checks that a copy streamed across two mounts
// gives the destination the source's permission bits, where the destination
// keeps them.
func TestNestFSCopyFileKeepsMode(t *testing.T) {
	t.Parallel()
	fsys, err := NewFSBuilder("memory://").MountFS("a", mustBaseFS(t, "memory://")).MountFS("b", mustBaseFS(t, "memory://")).Build(t.Context())
	ufsTesting.Must(t, err)
	t.Cleanup(ufsTesting.ValidateClose(t, fsys))
	if err := fsys.(types.WriteFileFS).WriteFile("a/secret.txt", []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(fsys, "a/secret.txt", "b/secret.txt"); err != nil {
		t.Fatalf("CopyFile across mounts = %v, want nil", err)
	}
	if info, err := fsys.Stat("b/secret.txt"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode of the copy = %v, %v, want 0600", info.Mode().Perm(), err)
	}
}

// TestNestFSCopyFileRefusals checks each destination and source the nest
// refuses, and that a refused copy leaves nothing behind.
func TestNestFSCopyFileRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, src, dst string
		setup          func(t *testing.T, tree copyTree)
		want           error
	}{
		{"DestinationTaken", "m/a.txt", "root.txt", nil, fs.ErrExist},
		{"DestinationTakenInAnotherMount", "root.txt", "m/a.txt", nil, fs.ErrExist},
		{"DestinationIsAMountPoint", "root.txt", "m", nil, fs.ErrExist},
		{"DestinationIsANestedMountPoint", "root.txt", "n/deep", nil, fs.ErrExist},
		{"DestinationExistsOnlyForAMount", "root.txt", "p", nil, fs.ErrExist},
		{"DestinationInsideAnArchive", "root.txt", "data.zip.d/new.txt", nil, fs.ErrPermission},
		{"DestinationIsTheArchive", "root.txt", "data.zip", nil, fs.ErrExist},
		{"DestinationWouldHideAContentDirectory", "root.txt", "other.zip", func(t *testing.T, tree copyTree) {
			if err := tree.fsys.MkdirAll("other.zip.d", fs.ModePerm); err != nil {
				t.Fatal(err)
			}
		}, fs.ErrExist},
		{"SourceIsADirectory", "n", "copy", nil, fs.ErrInvalid},
		{"SourceIsAMountPoint", "n/deep", "copy", nil, fs.ErrInvalid},
		{"SourceIsArchiveContentDirectory", "data.zip.d", "copy", nil, fs.ErrInvalid},
		{"SourceMissing", "n/deep/missing.txt", "copy", nil, fs.ErrNotExist},
		{"SourceIsTheRoot", ".", "copy", nil, fs.ErrPermission},
		{"DestinationIsTheRoot", "root.txt", ".", nil, fs.ErrPermission},
		{"InvalidPath", "../root.txt", "copy", nil, fs.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tree := newCopyTree(t)
			if tc.setup != nil {
				tc.setup(t, tree)
			}
			err := copyFile(tree.fsys, tc.src, tc.dst)
			var pathErr *fs.PathError
			if !errors.Is(err, tc.want) || !errors.As(err, &pathErr) {
				t.Errorf("CopyFile(%q, %q) = %v, want a *fs.PathError wrapping %v", tc.src, tc.dst, err, tc.want)
			}
			if tc.dst == "copy" {
				assertNotExist(t, tree.fsys, "copy")
			}
			// A directory is refused before anything is created, not by a
			// copy that fails once it has made the destination.
			if tc.want == fs.ErrInvalid && tc.src != "../root.txt" && !strings.Contains(err.Error(), "is not a regular file") {
				t.Errorf("CopyFile(%q, %q) = %v, want the source refused as not a regular file", tc.src, tc.dst, err)
			}
		})
	}
}

// TestNestFSCopyFileClosed checks that a closed nest refuses a copy.
func TestNestFSCopyFileClosed(t *testing.T) {
	t.Parallel()
	refusedWhenClosed(t, func(fsys FS) error { return copyFile(fsys, "a", "b") })
}

// failingWriteFS is a memory file system whose new files take one byte and
// then fail, standing in for a destination that breaks in the middle of a
// copy, after the file was created.
type failingWriteFS struct{ types.WriteFS }

func (f failingWriteFS) Create(name string) (types.File, error) {
	file, err := f.WriteFS.Create(name)
	if err != nil {
		return nil, err
	}
	return &failAfterFirstByte{File: file}, nil
}

type failAfterFirstByte struct {
	types.File
	written bool
}

func (f *failAfterFirstByte) Write(p []byte) (int, error) {
	if f.written || len(p) > 1 {
		if !f.written && len(p) > 0 {
			f.written = true
			n, _ := f.File.Write(p[:1]) //nolint:errcheck // the byte that lands before the failure
			return n, errors.New("the destination broke in the middle of the copy")
		}
		return 0, errors.New("the destination broke in the middle of the copy")
	}
	f.written = true
	return f.File.Write(p)
}

// TestNestFSCopyFileRemovesAPartialCopy breaks the destination in the middle
// of a copy streamed across two mounts, after it was created and took part of
// the file, and checks that it is removed rather than left holding a part.
func TestNestFSCopyFileRemovesAPartialCopy(t *testing.T) {
	t.Parallel()
	broken := failingWriteFS{mustBaseFS(t, "memory://")}
	fsys, err := NewFSBuilder("memory://").MountFS("a", mustBaseFS(t, "memory://")).MountFS("broken", broken).Build(t.Context())
	ufsTesting.Must(t, err)
	t.Cleanup(ufsTesting.ValidateClose(t, fsys))
	writeTestFile(t, fsys, "a/big.txt", []byte("more than one byte"))
	if err := copyFile(fsys, "a/big.txt", "broken/big.txt"); err == nil {
		t.Fatal("CopyFile into a destination that breaks = nil, want the error")
	}
	assertNotExist(t, fsys, "broken/big.txt")
}
