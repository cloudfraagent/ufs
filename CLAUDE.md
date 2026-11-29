# CLAUDE.md

This project is a go library to provide a unified virtual file system to go applications that's compatible with the fs.FS interface.

It provides features such as:

* Multiple File System interfaces: Local, Cloud Storage, Archive, Git, in-memory, embedded files, etc.
* Nested mounting
* Fault injection
* FUSE and ProjFS mounting

## Design Priorities

1. **Correctness** — every code path must be correct before anything else matters. Verify behavior against the `fs.FS` contract and edge cases (empty archives, implicit directories, symlinks, concurrent access).
2. **Minimize memory allocations** — prefer reusing buffers, avoiding unnecessary copies, and reducing per-operation heap pressure. Profile with `go test -benchmem` to validate.
3. **Performance through minimizing work** — the fastest code is code that doesn't run. Prefer lazy initialization, short-circuit returns, and caching over micro-optimization. Do not trade correctness or allocation discipline for throughput.

## Development

**Always use `make` to build, test, and validate.** Do not run individual `go test` commands or filter builds manually — the Makefile handles cross-platform builds, test asset generation, race detection, and linting in the correct order. Skipping `make` risks missing platform-specific issues (especially `_windows.go` files) and test asset dependencies.

```bash
# Build
make build -j$(nproc)

# Test (includes race detection)
make test

# Linting
make lint

# Full validation before creating or updating a PR
make presubmit
```

Run `make test` and `make lint` during development. Run `make presubmit` before creating or updating a pull request — it is the same check CI runs.

## Architecture

`ufs` is a Go library providing a unified virtual file system abstraction. The module
is github.com/cloudfra/ufs.

### Core interfaces (`drivers/types/types.go`, package `types`)

| Interface     | What it wraps / adds                                                                           |
| :------------ | :--------------------------------------------------------------------------------------------- |
| FileInfo      | Name, Size, Mode, ModTime, IsDir, Type, Sys                                                    |
| ReadFile      | Read-only file; wraps fs.File                                                                  |
| File          | Read-write; extends ReadFile with ReaderAt, Seek, StringWriter                                 |
| ReadFS        | Read-only FS; adds Close, ListFilenames, ForEachIterators                                      |
| WriteFS       | Read-write; extends ReadFS with Create, MkdirAll, Remove, RemoveAll                            |
| FS            | ufs.FS — extends types.WriteFS with Rename (RenameFS); what nestFS and most backends implement |
| Watcher       | Optional; recursive directory change notifications via Watch                                   |
| BatchCreateFS | Optional; writes several whole files atomically via BatchCreate                                |

### Factory

```go
func New(ctx context.Context, name string) (types.WriteFS, error)
```

Dispatches to the appropriate implementation based on URI scheme:

| Scheme      | Implementation  | Struct    | Type | Status | Behavior                                                                                                                                                                                                     |
| :---------- | :-------------- | :-------- | :--- | :----- | :----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| null://     | drivers/core/   | nullFS    | ro   | Impl.  | /dev/null — writes discarded, reads return empty                                                                                                                                                             |
| memory:     | drivers/core/   | memFS     | rw   | Impl.  | In-memory storage; lost when process exits                                                                                                                                                                   |
| file:///... | drivers/core/   | localFS   | rw   | Impl.  | Local disk via os.OpenRoot; rejects paths outside root                                                                                                                                                       |
| gs://...    | drivers/gcsfs/  | gcsFS     | rw   | Impl.  | Google Cloud Storage bucket as a virtual FS (blank-import drivers/gcsfs)                                                                                                                                     |
| git://...   | drivers/gitfs/  | --        | rw   | Impl.  | Contents of a git repo (clones on first open; writes go to the temporary clone; blank-import drivers/gitfs)                                                                                                  |
| archive://  | drivers/core/   | archiveFS | ro   | Impl.  | Reads archives (zip, tar, 7z) as virtual FSs                                                                                                                                                                 |
| bolt:...    | drivers/boltfs/ | boltFS    | rw   | Impl.  | Single BoltDB file; registered by importing the package; `ufs.nosync`, `ufs.nofreelistsync`, `ufs.nostatistics`, `ufs.readonly`, `ufs.timeout` query params set bolt.Options (parsed with httputil.ParseURI) |

### Layering / nesting

```go
func CreateURI(baseName string, nested map[string]string) (string, error)
```

Creates a URI that mounts additional file systems at specific paths inside a base FS.
The result is nestFS (nestfs.go) which dispatches reads/writes based on mount path
prefix.

A temporary local-mount wrapper (tempMountFS in drivers/core/tempmountfs.go, created with core.NewTempMountFS) provides writable
scratch space on top of any read-only FS for implementations that need it.

### Decorators (`drivers/decorators/` subpackages)

Decorators wrap an existing FS to change its behavior. Like drivers, they live
outside the base package, import `ufs` (never the reverse) and register
themselves in `init()` via `ufs.RegisterDecorator`; callers blank-import the
package to enable its option.

```go
func NewDecorator[T any](name string, createFunc func(context.Context, WriteFS, T) (WriteFS, error)) Decorator
func DecodeOptions[T any](raw any) (T, error)
func uri.AppendOption(u *url.URL, name string, config any) (*url.URL, error)
```

`MountSpec.Options` is an ordered list (`[]MountOption`, which is `uri.Option`);
each entry is a single-key mapping of a decorator name to that decorator's
configuration:

```yaml
options:
  - readOnly: true
  - fault:
      errorRate: 0.25
```

Names are lower camelCase, validated and checked for collisions at register
time, and matched by an exact (case-sensitive) map lookup. `registrar.decorate()`
(register.go) fails on an entry with no registered decorator or one listed
twice, decodes each entry into the decorator's options type `T` via
`DecodeOptions` (YAML struct tags; `T` may implement `yaml.Unmarshaler` to
accept several shapes), and applies the decorators in list order: the first
wraps the source, the last is the outermost layer.

A decorator's `URI()` must call `uri.AppendOption` on the URI of the FS it
wraps. That records the decorator in the reserved `ufs.options` query
parameter (the same list in YAML flow form, e.g.
`ufs.options=[{readOnly: true}]`), which `New` reads back to re-apply the
decorators in order, so the URI round-trips. The parameter name, its records
and the add/remove helpers live in `drivers/uri` (`uri.OptionsParam`,
`uri.Option`, `uri.AppendOption`, `uri.RemoveOptions`) rather than in the base
package, because a decorator must be able to record itself without importing
`ufs`. Every parameter ufs or a driver owns is named with the `ufs.` prefix
(`ufs.ro`, `ufs.options`, `ufs.checksum`, `ufs.readonly`); a query parameter
written without that prefix is a mount point inside the FS, so the prefixed
names stay with the base URI and are not usable as a mount point.

nestFS passes the optional interfaces (Chmod, Chown, Lchown, Chtimes,
Symlink, Link, Mkdir, CopyFile, WriteFile, OpenFile) through to the file
system holding the name via `drivers/polyfills`, so a native method below a
mount stays reachable; one the file system lacks comes back wrapping
`errors.ErrUnsupported`. It refuses a hard link across two mounts as
unsupported. CopyFile resolves both paths through every nested mount
(including a nestFS mounted with `FSBuilder.MountFS` and archive content) as
Rename does, and groups the copy by the two inner file systems: one holding
both ends (or mounted at both) copies within itself via `polyfills.CopyFile`,
two copy between them via `ops.Copy`, and a partial destination is removed.
Archive auto-mounts are the nest's own view, not mounts, so they do not count
as taking a name. It refuses a destination that is taken (mount points and
mount-only directories included), inside archive content, or an archive name
whose `.d` directory exists, and a source that is not a regular file.

The fstab `ro` option and the implicit read-only null root both map to the
`readOnly` option, so they need `drivers/decorators/readonlyfs` imported.

| Option    | Package                        | Options type                                            | Behavior                                                                                         |
| :-------- | :----------------------------- | :------------------------------------------------------ | :----------------------------------------------------------------------------------------------- |
| readOnly  | drivers/decorators/readonlyfs  | readonlyfs.Options (bare bool or `enabled:`)            | Returns fs.ErrPermission for all write ops; also readonlyfs.New(inner)                           |
| fault     | drivers/decorators/faultfs     | faultfs.Options                                         | Injects configurable latency and random errors                                                   |
| telemetry | drivers/decorators/telemetryfs | telemetryfs.Options (bare bool or `traces:`/`metrics:`) | Reports an OpenTelemetry span and a duration histogram per FS operation via the global providers |

The decorators pass the optional interfaces (Chmod, Chown, Lchown, Chtimes,
Symlink, Link, Mkdir, CopyFile, WriteFile, OpenFile) through to the file
system they wrap via `drivers/polyfills`, and readOnlyFS refuses every one
that writes with `fs.ErrPermission`. A decorator claims `Watch` only when the
file system it wraps watches (a separate `watch…FS` type).

### Host mount (`host` subpackage)

```go
package host // github.com/cloudfra/ufs/host

func Mount(ctx context.Context, fsys types.ReadFS, mountPath string) (MountServer, error)
```

Mounts a virtual FS at a host directory so the OS can access it like a regular
file system. On Linux this uses FUSE via go-fuse/v2; on Windows it uses ProjFS.
Returns an unimplemented error on other platforms. The subpackage imports `ufs`
(never the reverse) and only uses its exported API (e.g. `ufs.CwdPath`).

FUSE file handles go through `syncfs.NewFile`, because go-fuse reads and
writes one handle from several goroutines; `Unmount` waits for the requests
in flight, so the caller may close the FS once `MountServer.Close` returns. ProjFS
opens a handle per callback, guards each directory enumeration's cursor with
its own mutex (callbacks run on a thread pool), and `PrjStopVirtualizing`
waits for running callbacks.

Writes are enabled when the mounted FS is a `types.WriteFS` (not `ufs.FS`, so
drivers without a native Rename stay writable). Renames go through
`ops.Rename`: FUSE replaces an existing destination as rename(2) does (moving
it aside first, not atomic) unless RENAME_NOREPLACE is set, and FUSE nodes take
their path from the inode tree so they follow renames. A writable ProjFS
mount applies PRE_RENAME and PRE_DELETE to the backing FS first (its error
denies the host operation), creates files and directories on
NEW_FILE_CREATED / FILE_OVERWRITTEN and copies a file's host content back on
FILE_HANDLE_CLOSED_FILE_MODIFIED; a read-only one denies deletes, renames
and FILE_PRE_CONVERT_TO_FULL (writes to projected files), but cannot stop a
new file or directory from being created on the host alone. Hard links are
refused, and symlinks are projected as their targets. ProjFS sends no
notifications for the provider process's own I/O, so tests delete, rename,
write and mkdir through a mount with `hostRemove`/`hostRename`/
`hostWriteFile`/`hostMkdir`, which run
the operation in a child process on Windows (in-process elsewhere: a fork on
Linux briefly holds the parent's open files and makes FUSE unmounts EBUSY). ProjFS asks for file data by the name a
placeholder had when created, so file placeholders carry an ID (ContentID)
mapped to their current path; it cannot rename a partial (projected)
directory at all (ERROR_NOT_SUPPORTED, no notification). The ProjFS tests only run when
`UFS_ENABLE_PROJFS_TEST` is set (the `desktop-experience` Windows runners);
elsewhere they skip.

| File (in host/)          | Purpose                                                                   |
| :----------------------- | :------------------------------------------------------------------------ |
| host.go                  | Platform-agnostic MountServer interface and Mount function                |
| host_other.go            | Stub returning "not implemented" on non-Linux/Windows platforms           |
| fuse_linux.go            | FUSE adapter — bridges types.ReadFS / ufs.FS to go-fuse InodeEmbedder     |
| mount_windows.go         | ProjFS mount server                                                       |
| projfs.go                | Portable ProjFS logic: placeholder IDs, write-back; tested on every OS    |
| projfs_windows.go        | ProjFS syscall bindings                                                   |
| projfs_errors_windows.go | projfsError: ProjFS HRESULTs as errors with a likely cause and resolution |
| math.go                  | Integer clamping helpers for FUSE/ProjFS conversions                      |

### Drivers (`drivers/` subpackages)

Drivers outside the base package import `ufs` (never the reverse) and register
themselves in `init()` via `ufs.Register`; callers blank-import the package to
enable its scheme. They may use `internal/` packages.

| Path                       | Purpose                                                                                                                                                 |
| :------------------------- | :------------------------------------------------------------------------------------------------------------------------------------------------------ |
| drivers/boltfs/            | bolt: driver backed by go.etcd.io/bbolt (stub on GOARCH=wasm)                                                                                           |
| drivers/common/buffile/    | Exported fully-buffered file handle for drivers (depends on ufs)                                                                                        |
| drivers/core/              | Built-in backends; registers file://, archive://, http(s):// archives, memory:, null: and angry: on import. The base package registers no driver itself |
| drivers/embedfs/           | Wraps a Go embed.FS as a read-only FS via embedfs.New; not URI-dispatched (no scheme registration)                                                      |
| drivers/gcsfs/             | Google Cloud Storage FS; registers gs:// on import. gcsfs.New / gcsfs.NewWithClient                                                                     |
| drivers/gitfs/             | Git repository FS (clone into a tempMountFS); registers URIs ending in .git on import. gitfs.New; stub on GOOS=aix and wasip1                           |
| drivers/grpcfs/            | FS service of proto/ufs.proto: grpcfs.NewServer serves a types.WriteFS over the wire; grpcfs.New reaches one, registering grpc:// and grpcs://          |
| drivers/polyfills/         | Best-effort standins for optional interfaces a file system lacks; used by the base package, so it must not import ufs                                   |
| drivers/testing/eventtest/ | Generic EventCollector for Watcher tests; stdlib-only so core's own tests can import it                                                                 |
| drivers/uri/               | Byte-preserving URI query-parameter add/remove helpers and the decorator option list, used by the base package and by drivers                           |
| drivers/wrappers/syncfs/   | Concurrency guards for code that serves an FS: syncfs.NewFile shares one handle between goroutines, syncfs.Lifetime drains rpcs before Close            |

Shared driver code that depends on `ufs` types goes in `drivers/common/`;
code with no `ufs` dependency goes in `internal/`. `drivers/polyfills/` and
`drivers/uri/` are the exceptions: the base package imports them, so they must
not import `ufs` itself, and they stay under `drivers/` because their callers
include driver authors, whom `internal/` cannot reach.

`drivers/grpcfs` carries `types.FS` and the optional interfaces that can
cross a wire (Rename, CopyFile, Mkdir, Chmod, Chown/Lchown, Chtimes, Symlink,
Link, ClosestParent, Watch) as one rpc each. The server answers an optional rpc
through `drivers/polyfills`, so an emulation runs beside the data and a method
the served FS lacks comes back as `errors.ErrUnsupported`
(`ufserrors.NewUnimplemented` wraps it, and it travels as
`codes.Unimplemented`). BatchCreate has no rpc: a client cannot know when it is
built whether the served FS keeps the all-or-none promise. Hosts put
`grpcfs.ServerOptions()` on their `grpc.Server` (message ceiling, keepalive
policy) and call `Server.Shutdown` before `GracefulStop`, since Watch streams
otherwise keep it waiting; `grpcfs.DialOptions()` is the matching client side
for `NewWithClient`.

### Supporting files

| File                  | Purpose                                                                                  |
| :-------------------- | :--------------------------------------------------------------------------------------- |
| info.go               | fsInfo — concrete fs.FileInfo implementation                                             |
| path.go, path_test.go | CwdPath and ExternalPath (resolves a virtual path to a host path)                        |
| ops/                  | High-level ops — Rsync, Copy, List, ListFiles, ForEach*, Walk, Remove, RemoveAll, Rename |
| internal/osutil/      | Path-cleaning wrappers around package os, temp dir/delete helpers                        |
| internal/archive/     | archive.New opens archives as fs.FS; only mholt/archives importer                        |
| internal/httputil/    | SSRF-hardened file download used by remote archives                                      |
| internal/hashutil/    | New creates a hash by algorithm name; Checksum verifies digests                          |
| internal/pathutil/    | Path helpers: Validate, RemovePrefix, Split, IsCwd, etc.                                 |
| internal/ufserrors/   | Error helpers: Join, NewPathError, ErrDirNotEmpty                                        |
| internal/notify/      | Prefix-matching change-event bus for in-process Watcher impls                            |
| internal/globutil/    | GlobFS — fs.Glob for any FS that only provides ReadDir                                   |
| testing_test.go       | Shared test harness used by each backend                                                 |
| assets_test.go        | Test asset loading helpers                                                               |

### Rename (`ops/rename.go`)

```go
func Rename(fsys WriteFS, oldPath, newPath string) error
```

`RenameFS` is optional for drivers; `ops.Rename` calls it when present and
otherwise copies and removes (not atomic, loses modes). `pathutil.ValidateRename`
holds the shared argument checks, and errors other than an invalid path are
`*os.LinkError`. localFS (and tempMountFS) use `os.Root.Rename`, memFS moves
its nodes, boltFS moves buckets in one transaction, and read-only drivers and
`readOnly` return `fs.ErrPermission`; gcsFS uses the copy fallback. nestFS
resolves both paths through every mount level (including a nestFS mounted with
`FSBuilder.MountFS`) down to the backing FS, renames within one with
`ops.Rename` and across two by `ops.RenameByCopy` (so mounts and archive
content are never copied), refuses to move or replace a mount point or change archive content,
refuses an archive name whose `.d` directory exists, and unmounts archives at
or below `oldPath` and stale ones at `newPath`. New drivers are covered by
`Rename` in `drivers/testing`.

### BatchCreate (`batch.go`)

```go
func BatchCreate(fsys WriteFS, files ...BatchFile) error
```

`BatchCreateFS` is optional and only for file systems that can write a batch
atomically (all files or none, readers never see part of it), such as one
database transaction; implementations may commit concurrent batches together.
`ufs.BatchCreate` calls it when present and otherwise checks the names with
`types.ValidateBatchFiles` before writing, then writes each file with
MkdirAll + Create (not atomic, Perm ignored). Writing one file this way is the
single-operation WriteFile. New drivers are covered by `BatchCreate` in
`drivers/testing`.

### Concurrency

A file system is safe for concurrent operations, but an open handle belongs to
one goroutine at a time (`fs.File` promises nothing more), and closing a file
system that is still in use is the caller's to avoid. Drivers do not guard
handle cursors or wait out in-flight operations in Close; they only keep Close
from racing: fields every operation reads stay immutable after construction,
and closedness is an `atomic.Bool` claimed with CompareAndSwap, so an
operation that starts afterwards reports `fs.ErrClosed`; `CloseDuringOperations`
in `drivers/testing` checks both for every driver. The code that serves a
file system concurrently pays for the guarantees once, with
`drivers/wrappers/syncfs`: the FUSE mount wraps its handles with
`syncfs.NewFile`, and `grpcfs.Server` admits each rpc through a
`syncfs.Lifetime` so `Server.Shutdown` waits for them. nestFS is the exception:
it closes archive mounts it opened itself (on Release, or when the archive
disappears) while a request may be using them, so it keeps a per-nest RWMutex
that each use of a base FS holds for reading and Close holds for writing.

### Conventions

* Keep structs private; expose construction via the public New() factory.
* Factory name arg follows a URI scheme: null://, file:///..., memory:, gs://..., git://..., archive://...
* All path operations call pathutil.Validate first — returns fs.PathError for invalid paths.
* Packages under internal/ must not import the base ufs package.
* Each backend has its own file, its own tests, and runs the shared fstest.TestFS harness via testFileSystem.
