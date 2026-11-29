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
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sync"
	"testing"

	"github.com/cloudfra/ufs/drivers/types"
	"github.com/cloudfra/ufs/internal/pathutil"
	ufsTesting "github.com/cloudfra/ufs/testing"
)

// tempMountTestURI opens a tempMountFS. It is served by a driver that only
// these tests register, see common_driver_test.go: a tempMountFS has no URI of
// its own.
const tempMountTestURI = "test-tempmount:"

type fsTestCase struct {
	name       string
	createFS   func(tb testing.TB) types.WriteFS
	wantString string
}

var (
	readWriteFSTestCaseList = []fsTestCase{
		{
			name: "localFS",
			createFS: func(tb testing.TB) types.WriteFS {
				fsys := mustBaseFS(tb, tb.TempDir())
				tb.Cleanup(func() {
					if err := fsys.Close(); err != nil {
						tb.Errorf("Close() = %v", err)
					}
				})
				return fsys
			},
			wantString: "file://" + pathutil.TempDir(),
		},
		{
			name: "tempMountFS",
			createFS: func(tb testing.TB) types.WriteFS {
				fsys := mustBaseFS(tb, tempMountTestURI)
				tb.Cleanup(func() {
					if err := fsys.Close(); err != nil {
						tb.Errorf("Close() = %v", err)
					}
				})
				return fsys
			},
			wantString: "test:",
		},
		{
			name: "memFS",
			createFS: func(tb testing.TB) types.WriteFS {
				fsys := mustBaseFS(tb, "memory:")
				tb.Cleanup(func() {
					if err := fsys.Close(); err != nil {
						tb.Errorf("Close() = %v", err)
					}
				})
				return fsys
			},
			wantString: "memory:",
		},
	}

	readOnlyFSTestCaseList = []fsTestCase{
		{
			name: "nullFS",
			createFS: func(tb testing.TB) types.WriteFS {
				fsys := mustBaseFS(tb, "null:")
				tb.Cleanup(func() {
					if err := fsys.Close(); err != nil {
						tb.Errorf("Close() = %v", err)
					}
				})
				return fsys
			},
			wantString: "null:",
		},
	}
)

func getAllExceptAngryTestCaseList() []fsTestCase {
	return appendNestFSTestCase(append(readOnlyFSTestCaseList, readWriteFSTestCaseList...))
}

func appendNestFSTestCase(tcl []fsTestCase) []fsTestCase {
	ctx := context.Background()
	result := make([]fsTestCase, len(tcl)*2)
	for idx, tc := range tcl {
		result[idx*2] = tc
		result[idx*2+1] = fsTestCase{
			name: "nestFS." + tc.name,
			createFS: func(tb testing.TB) types.WriteFS {
				return makeNestFS(ctx, tc.createFS(tb))
			},
		}
	}
	return result
}

// mustBaseFS opens name as a base file system: the file system of the
// registered driver that matches name, as is. The types.WriteFS it returns is not
// wrapped in a nestFS, so it has no mounts and no archive directories; use
// mustNestFS for the file system that New returns.
func mustBaseFS(tb testing.TB, name string) types.WriteFS {
	tb.Helper()
	return mustFS(tb, newBaseFS, name)
}

// mustNestFS opens name as New does: the base file system for name wrapped
// in a nestFS. It returns an FS, which only a nestFS implements, where
// mustBaseFS returns a types.WriteFS.
func mustNestFS(tb testing.TB, name string) FS {
	tb.Helper()
	fsys, err := newNestFS(tb.Context(), name)
	if err != nil {
		tb.Fatalf("FileSystem %q has an error, %s", name, err)
	}
	return fsys
}

func mustFS(tb testing.TB, newFSFunc func(context.Context, string) (types.WriteFS, error), name string) types.WriteFS {
	tb.Helper()

	fsys, err := newFSFunc(tb.Context(), name)
	if err != nil {
		tb.Fatalf("FileSystem %q has an error, %s", name, err)
	}
	if fsys == nil {
		tb.Fatalf("FileSystem %q is nil", name)
	}

	return fsys
}

// writeTestFile writes data to name in fsys, closing the file it creates.
func writeTestFile(tb testing.TB, fsys types.WriteFS, name string, data []byte) {
	tb.Helper()
	f, err := fsys.Create(name)
	if err != nil {
		tb.Fatalf("Create(%q) = %v", name, err)
	}
	if _, err := f.Write(data); err != nil {
		tb.Fatalf("Write(%q) = %v", name, err)
	}
	ufsTesting.Must(tb, f.Close())
}

func assertFileContent(tb testing.TB, fsys fs.FS, name, want string) {
	tb.Helper()
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		tb.Errorf("types.ReadFile(%q) = %v, want nil", name, err)
		return
	}
	if string(data) != want {
		tb.Errorf("types.ReadFile(%q) = %q, want %q", name, data, want)
	}
}

func assertNotExist(tb testing.TB, fsys fs.FS, name string) {
	tb.Helper()
	if _, err := fs.Stat(fsys, name); !errors.Is(err, fs.ErrNotExist) {
		tb.Errorf("Stat(%q) = %v, want %v", name, err, fs.ErrNotExist)
	}
}

// recordingFS is a memFS that also answers the optional interfaces nestFS
// passes through, writing down each call with the names it was given, so a
// test can see that a call reached the file system holding the name, with the
// name as that file system sees it.
type recordingFS struct {
	types.WriteFS
	mu    sync.Mutex
	calls []string
}

func newRecordingFS(t *testing.T) *recordingFS {
	t.Helper()
	return &recordingFS{WriteFS: mustBaseFS(t, "memory://")}
}

func (r *recordingFS) record(format string, a ...any) error {
	r.mu.Lock()
	r.calls = append(r.calls, fmt.Sprintf(format, a...))
	r.mu.Unlock()
	return nil
}

func (r *recordingFS) Chmod(name string, mode fs.FileMode) error {
	return r.record("chmod %s %o", name, mode)
}

func (r *recordingFS) Chown(name string, uid int, gid int) error {
	return r.record("chown %s %d %d", name, uid, gid)
}

func (r *recordingFS) Lchown(name string, uid int, gid int) error {
	return r.record("lchown %s %d %d", name, uid, gid)
}

func (r *recordingFS) Symlink(oldname string, newname string) error {
	return r.record("symlink %s %s", oldname, newname)
}

func (r *recordingFS) Link(oldname string, newname string) error {
	return r.record("link %s %s", oldname, newname)
}

func (r *recordingFS) Mkdir(name string, perm fs.FileMode) error {
	return r.record("mkdir %s %o", name, perm)
}

func (r *recordingFS) CopyFile(src string, dst string) error {
	return r.record("copy %s %s", src, dst)
}

// IsSame reports whether other is this recording file system. memFS's own
// IsSame, which recordingFS would otherwise inherit, compares the memFS inside
// rather than the wrapper, so one recordingFS mounted at two places would not
// be the same as itself.
func (r *recordingFS) IsSame(other fs.FS) bool {
	o, ok := other.(*recordingFS)
	return ok && o == r
}

func (r *recordingFS) took() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// passesThrough calls call on a nest with inner mounted at "m" and checks that
// inner received exactly want, which names the call and the mount-relative
// paths it carried.
func passesThrough(t *testing.T, call func(fsys FS) error, want string) {
	t.Helper()
	inner := newRecordingFS(t)
	fsys, err := NewFSBuilder("memory://").MountFS("m", inner).Build(t.Context())
	if err != nil {
		t.Fatalf("Build = %v", err)
	}
	t.Cleanup(ufsTesting.ValidateClose(t, fsys))
	if err := call(fsys); err != nil {
		t.Errorf("%s through the nest = %v, want nil", want, err)
	}
	if got := inner.took(); !slices.Equal(got, []string{want}) {
		t.Errorf("the mounted file system received %q, want %q", got, []string{want})
	}
}

// refusedWhenClosed calls call on a closed nest and checks that it reports
// fs.ErrClosed without reaching the file system below.
func refusedWhenClosed(t *testing.T, call func(fsys FS) error) {
	t.Helper()
	inner := newRecordingFS(t)
	fsys := WrapNestFS(t.Context(), inner)
	if err := fsys.Close(); err != nil {
		t.Fatal(err)
	}
	if err := call(fsys); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("after Close = %v, want fs.ErrClosed", err)
	}
	if calls := inner.took(); len(calls) != 0 {
		t.Errorf("a closed nest passed on %q", calls)
	}
}
