---
icon: material/sitemap-outline
---

# How it works

A Go command-line tool that runs [jq](https://jqlang.github.io/jq/) filters
against NoSQL databases. The URI scheme chooses the backend. The query
core is driver-agnostic, so further backends slot in behind the same port.
Two schemes can share one adapter. OpenSearch uses the Elasticsearch adapter, and Valkey uses the
Redis adapter.

The filter is both the transform and the key selector. Its top-level paths name the keys to
fetch, so a normal query reads a bounded set of keys. A `.[]`-rooted filter streams the
keyspace in pages. A filter that collapses the keyspace into one value materializes only behind
`--unbounded`. `iq` normalizes fetched values to JSON. The filter then runs entirely
client-side, so its semantics are identical for every backend.

The CLI and `iq mcp` are two thin delivery mechanisms over that one core. The MCP server
exposes the CLI's own operations as tools, resolves the same saved sources, and runs the same
engine. As a result, it adds no port and changes no classification. It adds only its own bounds,
a tool set fixed at startup by `--allow`, per-result item and byte caps, and the CLI's redacted
error shape.

`iq` is inspired by [sq](https://github.com/neilotoole/sq). Much of its command
set (the `<source>.<collection>` addressing along with many subcommands and
flags) deliberately follows sq's to make the tool feel familiar.

The `jq` semantics are identical for any future backend.
[gojq](https://github.com/itchyny/gojq) (pure Go, no CGO) provides `jq`, keeps `iq` a
single static binary, and exposes the AST the key selector walks.

## Read strategies

The shape of the filter decides how much `iq` reads. Every filter takes one of
three routes:

1. **Bounded reads** (with explicit keys) only read the specified subset of
   items from the source. The keys you asked for bound the cost, never
   the size of the database.
2. **Streaming scans** (a filter rooted at `.[]`, for example `.[]`, `.[] | select()`,
   `.[].title`) process each value independently. They walk the keyspace
   in pages, run the filter page by page, and emit as they go. Memory stays
   constant and results appear progressively.
3. **Materialized scans** (a filter that collapses the collection into one
   value, `.`, `keys`, `length`, `map()`, `group_by`, `sort_by`, aggregates)
   read all items into memory in batches before applying the filter.

```mermaid
graph LR
  Q1[".[#quot;1#quot;]"] -->|names a key| T1["bounded read"] --> R1["{ #quot;title#quot;: #quot;The Go…#quot; }<br/>one value"]
  Q2[".[]"] -->|iterates values| T2["streaming scan"] --> R2["{ … } then { … } then …<br/>each value, streamed"]
  Q3["."] -->|whole root| T3["materialized scan<br/>(needs --unbounded)"] --> R3["{ #quot;1#quot;: {…}, #quot;2#quot;: {…} }<br/>one object, every key"]
  classDef bounded fill:#e6f4ea,stroke:#137333,color:#0b3d1f;
  classDef streaming fill:#fef7e0,stroke:#8a5a00,color:#5c3d00;
  classDef materialized fill:#fce8e6,stroke:#c5221f,color:#5c0f0a;
  class T1 bounded;
  class T2 streaming;
  class T3 materialized;
```

On a streaming scan, **pushdown** compiles what it can of the filter's
`select()` into a backend-neutral predicate. Pushdown then hands the predicate
to the driver. This shrinks how much data is transferred or decoded.

The predicate is deliberately weaker than the filter, so the engine re-runs the
full filter per page to drop the extra matches it admits.

Pushdown reads only the `select()` stages that test each item itself: the stages
after `.[]` up to the first stage that changes the item, such as `.b`, `map(...)`
or an object construction. A `select()` after such a stage tests a derived value,
so pushdown leaves it to the client-side filter.

Pushdown never pushes a number literal at or above 2^53 (9007199254740992) in
magnitude, such as `9007199254740993` or `1e20`. From that bound up, a `float64`
does not hold every integer: it rounds `9007199254740993` to
`9007199254740992`, and a server would compare the rounded value and miss
records. Such a test stays in the client-side filter, and jq compares it
exactly. A smaller literal, such as `0.1`, is pushed as the same `float64` that
jq uses. The `--explain` output
shows this test as `not compiled: not a pushable comparison`. The same bound
applies to the client prefilter of a dump file.

A driver can decode a stored number to a jq string. This happens for a
fractional number under `--format.decimal=string`. It also happens for a number
that `float64` cannot hold, such as `1e999`. The server and the prefilter still
see a number. So a driver does not prefilter a test that jq answers
differently for that string. The client-side filter decides these records.
Under `--format.decimal=string`, the CouchDB, Couchbase, and Neo4j drivers
leave some tests out of the server filter. The tests are an equality with a
number text, a lower bound (`>` or `>=`), and a regex. The `--explain` output
shows this as `not pushed: declined by backend translator`.

One case stays pushed in the CouchDB, Couchbase, and Neo4j drivers. In the other
modes, a lower bound or a regex on a number that `float64` cannot hold, such as
`1e999`, can still drop a record that jq keeps. The driver cannot see the stored
literal, so it cannot leave this test out.

A MongoDB Decimal128 and a DynamoDB fractional `N` decode to a string in auto and
string mode, but the server still compares them as numbers. The MongoDB and
DynamoDB drivers keep the affected tests in the server filter and widen each one,
so that the decimal values come back. MongoDB adds an `$or` branch with
`$type: "decimal"` to an equality with a number text, a lower bound, and a regex.
DynamoDB adds `OR attribute_type(<attribute>, "N")` to an equality with a number
text. The DynamoDB driver pushes no lower bound and no regex. The widened filter
can return extra rows, and the client-side filter drops them. Under
`--format.decimal=number`, the DynamoDB filter does not change.

Under `--format.decimal=number`, a MongoDB Decimal128 decodes to a `float64`.
MongoDB does not equate the Decimal128 `9.99` with the double `9.99`. So the
MongoDB driver also adds the `$type: "decimal"` branch to an equality with a
number and to each comparison with a number (`>`, `>=`, `<`, `<=`).

Some drivers show a native value as a string. A binary value becomes base64,
and a date or a duration becomes its text. The server does not equate such a
value with a string, so each driver widens a pushed string equality. The DynamoDB
driver adds a match on the binary value that the base64 text decodes to. The
HBase driver does the same for an undeclared column, and pushes no string
equality on a declared number or bool column. The Neo4j driver adds every
property that is not a string. The client-side filter drops the extra rows.

!!! tip "Check the strategy of a query"

    Before you execute a query, use `--explain` to see which strategy `iq`
    will use for it.

!!! note "Cost"

    A *bounded filter* runs client-side over only the named keys, so its cost is
    `O(keys requested)`.

    A *streamable scan* runs in `O(page)` memory.

!!! note "Unbounded queries"

    `--unbounded` means "permit loading the whole dataset into memory".

    The flag names the cost property (loading everything), not any one store's
    mechanism, so it will mean the same thing for all backends.

    You can also pass it on a streaming filter. It then switches that filter
    from batched streaming to a single materialized pass. The result is
    key-sorted output and a consistent snapshot instead of scan order.

!!! note "Streaming data"

    Streamed output is *best-effort*. Values arrive in scan order (not
    key-sorted). If the keyspace is resized mid-scan, an element can repeat.
    This is the price of never holding more than one page.

    If you need sorted, exactly-once output, use `--unbounded`.


!!! note "Progress"

    A scan has no reliable upfront total (for example Redis `SCAN`, Mongo
    cursor). For this reason, `iq` shows an animated spinner with a running
    `N scanned` count on *stderr*. As a result, a sparse `.[] | select()` over
    a large keyspace is never silent.

    When a backend can supply a cheap approximate total (for example MongoDB's
    `estimatedDocumentCount` for an unfiltered whole-collection scan, Redis's
    `DBSIZE` for its whole-keyspace `MATCH *` scan), `iq` shows the count against
    that total as `N scanned (~M est)`.

    The tilde marks the estimate as a hint. The estimate comes from cached
    metadata and drifts under concurrent writes. As a result, the scan can
    exceed the estimate, and the estimate never becomes a percentage bar.

    `iq` shows no total for a pushed-down filtered scan (it walks a subset) or
    for a cross-source scan (a per-source estimate misleads the
    aggregate).

## Query routes

The **selector** classifies a jq filter. `iq` optionally **decomposes** a scan
into a native predicate. Each backend then maps that predicate its own way.

Regardless of pushdown, the full jq re-runs client-side. As a result, the pushed
predicate is only ever a conservative pre-filter, and results are identical with
or without it.

```mermaid
graph TD
  F["jq filter (CLI)"] --> SEL["selector.Keys<br/>(AST analysis)"]
  SEL -->|bounded| GET["KVStore.Get(keys)"]
  SEL -->|"streamable scan"| CMP{"FilteredScanner?<br/>(pushdown on)"}
  SEL -->|"holistic scan"| MAT["materialize<br/>(--unbounded)"]

  CMP -->|yes| PD["pushdown.Compile → predicate.Node<br/>(adapter pre-filters server-side)"]
  CMP -->|no| RS["KVStore.ScanBatches<br/>(full scan, no pushdown)"]

  GET --> JQ["run full jq<br/>client-side, per batch"]
  MAT --> JQ
  PD --> JQ
  RS --> JQ
  F -->|"--native"| NAT["NativeReader.NativeScan<br/>(typed JSON, no pushdown)"]
  NAT --> JQ
  JQ --> OUT["format renderer<br/>→ output"]
```

With `--native`, the filter does not take these routes. `iq` reads the source through its
optional `NativeReader` port, which returns records in the typed JSON form of the driver
(`Record.Form`). It never pushes a predicate down, and the filter must start with `.[]`.

A scan emits per-page progress to a stderr spinner (CLI only, off unless
attached to a terminal). An unfiltered scan can also fetch a cheap up-front total
estimate (where the backend metadata makes it possible).

## Write routes

Writes ride the query command. There is no separate copy tool. Items arrive
from `--src` (a live source or a `file://` dump) or piped stdin. `iq` reads
each item as a typed record, so the native type survives the trip.

The `jq` filter transforms each item with its key preserved. This transform is
the one place where a filter runs per item rather than over the whole keyspace.
Iteration is implicit, and you do not write `.[]`.

```mermaid
graph TD
  MV["iq --insert / --typed (CLI)"] --> MSRC["source: --src (live or file:// dump) / stdin → TypedScan<br/>(--native: NativeScan)"]
  MSRC --> TX["per-item jq transform + re-key"]
  TX --> DST{"--insert or --typed?"}
  DST -->|--insert| PUT["Putter.Put (upsert / insert-only)"]
  DST -->|--typed| ENC["emit {key,type,value} → jsonl / json / jsona / yaml"]
  PUT --> BW["backend adapter:<br/>type-aware native writes<br/>(refuses a Record.Form it does not own)"]
  LF["iq data clear / drop / delete (CLI)"] --> CAP["Clearer.Clear / Dropper.Drop / Deleter.Delete (capability-gated)"]
```

The transformed stream then takes one of two exits.

- **`--insert <source>`** hands each record to the destination's `Putter`.
  Existing keys are overwritten (upsert) unless `--no-overwrite` makes the run
  insert-only. `--replace` empties the destination first (with
  confirmation, or `--force`). The backend adapter translates each typed value
  into its native write, so a Redis hash lands as a hash again, not as a JSON
  blob.
- **`--typed`** skips the store and emits the same records as
  `{"key", "type":…, "value":…}` envelopes in the chosen format (`--jsonl`
  by default). The dump re-imports through a `file://` source or a piped
  `--insert`, which closes the loop back into the diagram's source node.

Each record has a `Form`, the dialect of its value. The default, `FormJSON`, is the
normalized JSON that every read produces. A native form holds typed JSON, such as DynamoDB
JSON, MongoDB canonical Extended JSON, or HBase raw bytes in base64. A `Putter` writes `FormJSON`
and the one native form that it owns, and it refuses any other form with an error that names the key and both forms. A form names a dialect and not a driver, so
drivers that share a dialect share a form. The `--typed` envelope holds a non-default form in an
optional `form` field. `--native` selects the native scan of the source (see
[Native form](write-data.md#native-form-native)).

Destructive operations are a separate entry point, not a filter outcome. The
`iq data clear / drop / delete` subcommands call their own capability-gated
ports. As a result, a backend that has no native drop refuses rather than
emulating one. For the same reason, no query ever deletes as a side effect.

See the full flag tables and key-mapping rules in
[Write data](write-data.md).

## Null vs. Missing

Modern query standards treat an *absent* field and an explicit *null* as
distinct values.

[PartiQL](https://partiql.org/) has both `NULL` and `MISSING`, and `MISSING`
drops out of a projection where `NULL` is carried through.
[SQL++](https://arxiv.org/abs/1405.3631) makes missing a value of its own and
documents real divergence. The same path returns `null` in AsterixDB, `missing`
in Couchbase, and an error in SQL.
[RFC 9535](https://www.rfc-editor.org/rfc/rfc9535) (JSONPath) models absence as
`Nothing`, again distinct from `null`. `iq` takes a deliberate, layered
position in that vocabulary rather than one blanket rule.

- **The jq layer reads missing as `null`.** gojq evaluates entirely
  client-side. As a result, `.a` on a document without `a` yields `null`, the
  same on every backend. This is the uniform semantics that the whole tool
  promises. A filter behaves identically whether the field is absent, stored as
  `null`, or the source has no such field at all.
- **The schema layer preserves the distinction.** `iq schema` tracks
  *parent-relative presence*. A field observed on some documents but not others
  is optional, separate from a field that is present-and-nullable. As a result,
  the inferred shape measures logical structure, not the jq layer's collapse.
- **Drivers decline pushes whose backend semantics diverge.** A conjunct
  is pushed only when the backend reproduces `jq`'s answer for every input
  including missing and null. Elasticsearch `== null` (which no single term
  matches as absent-or-null) is declined and re-filtered client-side rather
  than pushed with the wrong meaning. The per-driver push/not-push tables
  record each call.

So the collapse is a query-layer convenience, not a loss. `iq` keeps the
distinction where it carries information (schema inference, pushdown safety).
It hides the distinction where uniformity matters more (the query layer).
