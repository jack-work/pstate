# pstate

`pstate` is a small, dependency-free persistent JSON state store for scheduled jobs and services. It began as the immutable state core in [`prangl`](https://github.com/jack-work/prangl) and is designed for independent [angl](https://github.com/jack-work/angl) heartbeat invocations that need to share durable, queryable state without operating a database server.

- **Untyped:** keys are strings; values are arbitrary JSON.
- **Deterministic:** values are compacted, object keys and query results are ordered, and queries have explicit JSON semantics.
- **Durable:** writes use same-directory temporary files, file flushes, atomic replacement, and directory flushes on Unix.
- **Process-safe:** each transaction locks a sidecar `<store>.lock`, reloads the latest revision, and commits once. Concurrent jobs do not overwrite one another.
- **Snapshot-friendly:** the Go package includes an immutable AVL tree with structural sharing and a lock-free CAS model whose background writer coalesces snapshots.
- **Portable:** Windows and Unix implementations use only the Go standard library.

## Install

```powershell
go install github.com/jack-work/pstate/cmd/pstate@latest
```

For a Go module:

```powershell
go get github.com/jack-work/pstate@latest
```

## CLI

Choose a state file explicitly for each job, or set `PSTATE_FILE`. If neither is set, the default is `<user-config>/pstate/state.json`.

```powershell
$state = "$env:LOCALAPPDATA\pstate\deployments.json"

pstate --file $state set jobs/orchard '{"state":"running","attempts":2,"owner":"orchard"}'
pstate --file $state get jobs/orchard
pstate --file $state query 'key ^= "jobs/" && .state == "running"'
pstate --file $state query --keys '.attempts >= 2'
pstate --file $state delete jobs/orchard
```

`get` emits the JSON value. `query` emits a JSON array of `{key,value}` objects sorted by key. Use `--jsonl` for one object per line or `--keys` for plain keys. Successful mutations are quiet, making them safe in angl logs. Diagnostics go to stderr.

Apply several edits in one durable transaction:

```powershell
@'
[
  {"op":"set","key":"jobs/a","value":{"state":"ready"}},
  {"op":"set","key":"jobs/b","value":[1,2,3]},
  {"op":"delete","key":"jobs/old"}
]
'@ | pstate --file $state apply -
```

Exit statuses are `0` for success, `1` for operational/query errors, `2` for usage errors, and `3` when `get` cannot find its key.

Run `pstate --help` for the complete command guide.

## Query language

The query language is deliberately small and deterministic:

```text
key ^= "jobs/" && .state == "failed"
.attempts >= 3 && (.owner == "orchard" || !.owner)
.runs[0].status == "timed-out"
value["odd key"] *= "needle"
```

### Selectors

| Selector | Meaning |
|---|---|
| `key` | Entry key as a string |
| `value` | Entire JSON value |
| `.field`, `value.field` | Object field |
| `.runs[0]` | Array index |
| `value["odd key"]` | Quoted object field |

A bare selector tests existence. Missing paths are false for every comparison, including `!=`; therefore `!.owner` means “owner is absent.”

### Operators

| Operators | Types / meaning |
|---|---|
| `==`, `!=` | JSON equality; numbers compare by exact mathematical value (`3 == 3.0`) |
| `<`, `<=`, `>`, `>=` | Exact numbers or ordinal strings; mixed types do not match |
| `^=`, `$=`, `*=` | String prefix, suffix, or substring |
| `!`, `&&`, `\|\|`, `( )` | Negation, short-circuit conjunction/disjunction, grouping |

Literals use JSON syntax. There are no timestamps, environment interpolation, regex engines, locale-dependent comparisons, or implicit string/number conversions.

## Go package

Use `Store` when separate processes may touch the same file:

```go
package main

import (
    "log"

    "github.com/jack-work/pstate"
)

func main() {
    store, err := pstate.Open(`C:\state\job.json`)
    if err != nil { log.Fatal(err) }

    value, err := pstate.EncodeValue(map[string]any{
        "state": "ready",
        "attempts": 1,
    })
    if err != nil { log.Fatal(err) }

    snapshot, err := store.Apply(pstate.Patch{}.
        Set("jobs/a", value).
        Delete("jobs/old"))
    if err != nil { log.Fatal(err) }

    log.Printf("revision %d contains %d keys", snapshot.Version(), snapshot.Len())
}
```

`Tree` and `Snapshot` are immutable and safe to retain while newer roots are published. `Model` is for one long-lived process that wants lock-free reads and coalesced asynchronous serialization:

```go
model := pstate.NewModel(initialTree, pstate.WriterFunc(func(s pstate.Snapshot) error {
    // Serialize this immutable point-in-time snapshot.
    return nil
}))
defer model.Close()
```

A `Model` coordinates goroutines in one process; a `Store` coordinates transactions between processes. Do not use an independently loaded `Model` as a multi-process read-modify-write mechanism.

## File format and recovery

The store is human-readable JSON:

```json
{
  "schema": 1,
  "revision": 2,
  "entries": [
    {"key": "jobs/a", "value": {"state": "ready"}}
  ]
}
```

Entries are serialized in lexical key order. A mutation that makes no net change does not rewrite the file or increment `revision`. The `.lock` file is intentionally persistent and contains no state. A failed or interrupted replacement leaves the preceding complete snapshot readable; temporary files may be removed safely when no writer is active.

## Development

```powershell
go test ./...
go test -race ./...
go vet ./...
```

The test suite covers AVL invariants and structural sharing, immutable snapshots, CAS concurrency, writer coalescing and failures, durable file round trips, overlapping transactions, query parsing/evaluation, and CLI streams/exit statuses.

## License

MIT
