# UFS URI-Parameter Registrar — Design Spec

Status: design only, no implementation. Written against `main` at `00f35e1`
("Run the driver conformance suite over a memory to FUSE to localFS chain
(#829)"), and answers [issue #694](https://github.com/cloudfra/ufs/issues/694).
It replaces the 745-line spec that first stood here, which planned against a
`main` whose `drivers/uri` has since been rewritten.

## Goal

A driver says which `ufs.`-prefixed URI query parameters are its own, and
construction takes every registered parameter out of the name before a driver
sees it, so that a driver is never handed a parameter it cannot interpret and a
parameter nobody owns is refused where it is written rather than at the last
layer.

## The gap on main

A query parameter addressed to ufs or to one of its drivers carries the `ufs.`
prefix (`construct.go:42-47`); one written without it names a file system mounted
inside the base at a path equal to the parameter's name (`construct.go:227-234`).
So the prefix is the whole difference between a setting and a mount point, and
every layer that reads a name has to know which prefixed names exist.

Nothing on main knows that as a set. `newDecoratedFS`
(`construct.go:562-592`) takes out the two parameters the base package happens to
own — `ufs.options` through `splitURIOptions` (`construct.go:568`,
`uri.go:33-35`) and `ufs.ro` through `uri.RemoveParameter`
(`construct.go:579`, `uri.go:51-70`) — and hands the name straight to the driver
(`construct.go:583`). Every other prefixed pair travels all the way to the driver,
which has to deal with it. The three names ufs owns today are declared in three
packages: `uri.OptionsParam` (`drivers/uri/uri.go:167-173`), `roQueryParam`
(`construct.go:49-54`, unexported), and `ufs.URLQueryParamChecksum`
(`const.go:20-27`, from `internal/httputil/httputil.go:40-44`).

Each driver therefore re-implements the claim, differently:

- localFS keeps its names in `localFSParams`
  (`drivers/core/localfs_options.go:78-85`), claims them with
  `uri.RemoveParameter` (`:97-101`) and rejects any query left over (`:120-122`).
- boltFS claims its names with `httputil.ParseURI`
  (`drivers/boltfs/boltfs.go:129-145`, `internal/httputil/httputil.go:409-416`),
  which takes out *every* prefixed pair, and then rejects each one it does not
  know (`:155-156`).

Two ways to spell one rule, then, and two naming conventions for one namespace:
localFS owns `ufs.localfs.trash` and `ufs.localfs.trashUnavailable`
(`drivers/core/localfs_options.go:32,37`), boltFS owns the driver-less
`ufs.nosync`, `ufs.nofreelistsync`, `ufs.nostatistics`, `ufs.readonly` and
`ufs.timeout` (`drivers/boltfs/constants.go:28-42`), one of which reads as a
sibling of the `ufs.ro` the base package owns. So the set cannot grow in one
place: a parameter ufs itself consumes means an edit to the strip list and to
every driver's unknown-parameter check, and boltFS answers a name it was never
meant to read with its own parse error.

## What main already provides

This design uses these as they are, and does not redesign them.

- `uri.Params` is the decoded parameter map, keyed by full name, with a
  value-less pair reading as `"true"` (`drivers/uri/uri.go:44-49`).
- `uri.RemoveParameter` and `uri.AddParameter` take one out of a name and put one
  back without re-sorting or re-encoding the rest, which is what a URI signed
  over its exact query string needs (`drivers/uri/uri.go:51-70,107-128`).
- `uri.OptionsParam` carries the decorator list of a file system, written and
  read by `uri.AppendOption` and `uri.RemoveOptions`
  (`drivers/uri/uri.go:167-173,224-237,274`). A decorator configures itself
  through that list rather than a parameter of its own, and
  `ufs.RegisterDecorator` and `DecodeOptions` apply it (`register.go:40-52,98-136`).
- `httputil.ParseURI` already walks a query pair by pair and separates the
  prefixed names from the rest (`internal/httputil/httputil.go:409-416`).
- `uri.FuzzParameterRoundTrip` and `uri.FuzzOptionsRoundTrip`
  (`drivers/uri/uri_fuzz_test.go:23,59`) already check that adding a parameter and
  taking it back leaves a name byte for byte as it was.

## The registrar

One table, in the root package next to the driver map that fills it
(`register.go:178-197`): parameter name to owner, unexported. The only addition
to the API is the field a driver sets where it declares everything else:

```go
// Driver is the driver configuration for a file system driver.
type Driver struct {
    Name string

    // Params are the URI query parameters this driver owns, each spelled with
    // the "ufs." prefix and an owner segment inside it, such as
    // "ufs.localfs.trash" for the file driver. A parameter no URI can set is
    // not listed here.
    Params []string
    ...
}
```

`NewDriver` (`register.go:83-92`) takes the names as trailing variadic
arguments, so the eleven registrations that own no parameter
(`drivers/core/memfs.go:55` and its siblings, `drivers/yamlfs/yamlfs_driver.go:46`,
`drivers/grpcfs/grpcfs_client.go:60-61`, and the rest) are unchanged; the three
that do pass them (`drivers/core/localfs.go:47`, `drivers/boltfs/boltfs.go:187`,
`drivers/boltfs/boltfs_wasm.go:37`). `registerDriver` (`register.go:178-197`,
which already rejects an empty name and a duplicate driver) validates the names
as it registers them:

- a name must carry the `ufs.` prefix, so it cannot be mistaken for a mount
  point;
- a name must have an owner segment after the prefix — `ufs.localfs.trash`, not
  `ufs.nosync` — and all of one driver's parameters share it, which is what ends
  the naming split at the next rename;
- that segment may not be another driver's scheme name or one another driver has
  claimed, and a name claimed twice is an error naming both owners, the same way
  a duplicate driver name is (`register.go:193`).

Registration runs from the driver package's `init()`, so the table is complete
before the first `New` call, exactly as the driver map is. The base package
registers `ufs.options`, `ufs.ro` and `ufs.checksum` as its own, and a driver
cannot take them.

No values and no types: the table holds names and owners only. What a value
means stays with the owner — localFS reads its choice parameter as a name out of
a map (`drivers/core/localfs_options.go:111-118`), boltFS its timeout as a
duration (`drivers/boltfs/boltfs.go:158-162`) — because a table of value types
would be a second schema to keep in step with the option types that already
decide those shapes.

## Consuming every parameter

The taking is already written: `httputil.ParseURI`, in the list above, returns
the values of every `ufs.` pair keyed by full name, a value-less pair reading as
`"true"` and a repeated pair taken by its first value, with the name reduced and
the rest of the query untouched (`internal/httputil/httputil.go:416-452`).
boltFS is its only caller today (`drivers/boltfs/boltfs.go:139`), and it
immediately rejects what it cannot read.

One unexported function in the root package does the same and adds what is
missing:

```go
// claimParams returns name without every query pair whose parameter the table
// registers, with the values of the pairs registered to owner. A prefixed pair
// that no one owns, or that another owner owns, is an error naming the parameter
// and its owner: a parameter addressed to one file system says nothing to the
// file system being opened. Pairs written without the prefix, which name mount
// points, are left alone.
func claimParams(name, owner string) (reduced string, params uri.Params, err error)
```

It walks the query once with `httputil.SplitQueryParts` and writes the reduced
name back with `httputil.JoinQuery`, the two helpers `uri.RemoveParameter` is
built from (`drivers/uri/uri.go:70-105`), so the byte-for-byte rule that the
`ufs.ro` removal already honors (`construct.go:579`) is not a new promise.

The call goes in `newBaseFS` (`construct.go:415-421`), where the matched driver
and its owner name are already in hand, and it replaces the hardcoded `ufs.ro`
removal of `newDecoratedFS` (`construct.go:579`), so `registrar.create`
(`register.go:271`) is handed a name with no prefixed pair left in it.
`ufs.options` is still read where it is read today (`construct.go:568`), because
its value is the decorator list the base applies itself (`construct.go:587`) and
no driver has a use for it. What a driver declared reaches it through the
constructor:

```go
// CreateFunc is invoked when creating an instance of the file system driver.
// params holds the driver's own URI query parameters, keyed by their full name,
// as taken out of name: CreateFunc never sees a ufs. parameter and never has to
// reject one.
CreateFunc func(context.Context, string, uri.Params) (types.WriteFS, error)
```

That is the one breaking signature in this design: the type at `register.go:60`,
the fourteen driver registrations that reach it (the eleven built through
`NewDriver`, and the three written as a struct literal at
`drivers/boltfs/boltfs.go:187`, `drivers/boltfs/boltfs_wasm.go:37` and
`drivers/core/archivefs.go:49`), and each driver's `New`. It is mechanical: a
driver that owns no parameter ignores the argument.

localFS and boltFS get smaller. localFS drops `localFSParams`, the
`uri.RemoveParameter` call and the "only ufs. parameters are accepted" check
(`drivers/core/localfs_options.go:83-85,97-101,120-122`) and keeps the decoding
loop (`:102-119`), reading `params` instead of `claimed`. boltFS drops
`httputil.ParseURI` and its two rejections
(`drivers/boltfs/boltfs.go:139-145,155-156`) and keeps its decoding loop
(`:146-163`). The "parameter is not a bool" and "is not one of these choices"
errors, which only the owner can write, keep their wording.

What is left in the name after the claim is a query the driver still explains for
itself: an un-prefixed pair that `New` did not turn into a mount point
(`construct.go:277-283`) is not a setting of the driver, and localFS's and
boltFS's leftover checks stay.

The error for a parameter nobody owns moves from the driver to construction and
says who owns it. The three `now` lines were run against `main` at `00f35e1`:

```text
bolt://db.bolt?ufs.checksum=sha256-0000
  now   unknown parameter "ufs.checksum", invalid argument
file:///srv?ufs.nosync=true
  now   unknown parameters "ufs.nosync=true", only ufs. parameters are accepted
bolt://db.bolt?ufs.localfs.trash=true
  now   unknown parameter "ufs.localfs.trash", invalid argument
  then  parameter "ufs.localfs.trash" belongs to the local file system
```

The first two are names the namespace has already sold — `ufs.checksum` belongs
to the download path (`const.go:20-27`), `ufs.nosync` to boltFS
(`drivers/boltfs/constants.go:28`) — and each reaches a driver that has never
heard of it because `newDecoratedFS` only knows `ufs.ro` and `ufs.options`. The
third is what the table answers. The message also moves with the claim, out of
the driver's parse wrapper (`drivers/boltfs/boltfs.go:605`,
`drivers/core/localfs.go:93`) into the construction wrapper that already sits
there (`construct.go:421-423`).

The way back out does not change: a driver reports its options by writing the
parameters that differ from its defaults, as `localFSOptions.query` already does
(`drivers/core/localfs_options.go:126-136`) for `localFS.URI`
(`drivers/core/localfs_urigetfs.go:28`). The table holds no defaults, so the fuzz
round trip in step 5 is what keeps the two directions meeting, since writing a
claimed value back with `uri.AddParameter` (`drivers/uri/uri.go:107-128`) has to
give the name it came from.

## Renames

boltFS's five names move into its own segment — `ufs.nosync` to
`ufs.boltfs.nosync` and so on — which is what the owner-prefix rule asks for and
removes the `ufs.readonly` next door to `ufs.ro`. This is the only user-visible
break: a URI written with the old names stops opening. It is the last step and
can be dropped, at the cost of a weaker rule that leaves the namespace open to
collisions.

The decorator name `readOnly` (`drivers/decorators/readonlyfs/readonlyfs.go:45`)
is the other candidate, and this design does not need it: the decorator is named
through `ufs.options`, not through a parameter, so its name is a different
namespace from the one the table governs. Left alone.

## Steps

1. `register.go`: the table and its owner lookup, unexported, unit-tested in
   `register_test.go`. Nothing calls them yet.
2. `register.go`: `Driver.Params`, the variadic `NewDriver` argument, and the
   three registration checks. `drivers/core/localfs_options.go` and
   `drivers/boltfs/constants.go` declare their names. No behavior change: each
   driver still claims its own parameters.
3. new root file `params.go`: `claimParams`, unit-tested for the order and
   escaping guarantee against `uri.RemoveParameter`, and for the two shapes of
   error.
4. `register.go`, `construct.go` and every driver: the `CreateFunc` signature and
   the one call in `newBaseFS`. localFS and boltFS lose their claim and reject
   code. Root package tests: a table over `bolt://` and `file://` names covering a
   parameter of the right owner, a parameter of another owner, and a parameter of
   nobody.
5. `params_fuzz_test.go`: the round trip `FuzzParameterRoundTrip`
   (`drivers/uri/uri_fuzz_test.go:23-32`) already models, one layer up — add a
   registered parameter, claim it, and check that the map holds the value and the
   reduced name is the input minus that pair byte for byte.
6. The boltFS renames, and the package comment's list of parameters
   (`construct.go:227-234`) and each driver's own doc.

Steps 1 to 3 merge against `main` with no consumer affected; 4 is the one that
changes behavior.

## Out of scope

- A decorator owning a URI parameter. Construction reads the name before any
  decorator is applied (`construct.go:583-587`), so a decorator's parameter could
  not be read; decorator configuration travels in `ufs.options`, and no decorator
  on main owns a parameter.
- Parameters of `host` mount URIs, and any change to the mount-point rule that an
  un-prefixed parameter names a nested mount.
- A suite case in `drivers/testing`. Parameters belong to construction, not to a
  file operation, so a driver's conformance test cannot see them; steps 4 and 5
  cover them at the URI layer.
- Decoding values into option structs, or merging the parameter table with the
  mount-spec `Options` sections that name decorators.
