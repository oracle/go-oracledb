# Oracle LOB examples

Run `basic` to see a complete insert and materialized read through `*sql.DB`.
Run `streaming` to see how a dedicated `*sql.Conn` keeps locators usable after
`Rows.Close`. Run `temporary` to see when to call `CloseServer` and `Free`.

For API details, ownership rules, text lengths, and cleanup, see the
[LOB guide](../../documentation/lob.md).

## Requirements

- Go and an Oracle Database user that can create and drop tables.
- Database character set `AL32UTF8` and national character set `AL16UTF16` for
  the CLOB and NCLOB scenarios.
- Set `ORACLE_DSN` to `user/password@host:port/service`.

## Run one case

From the repository root:

```shell
export ORACLE_DSN='user/password@host:port/service'
go run ./examples/lob
```

That runs the basic case. Choose another case with `-case`:

| Case | What it demonstrates |
| --- | --- |
| `basic` | Write and bind temporary BLOB and CLOB values, then use `lob.Bytes` and `lob.Text` with `db.QueryRowContext`. This is the default. |
| `streaming` | Scan typed BLOB and CLOB locators with `conn.QueryContext`, close `Rows`, and stream on the open connection. |
| `temporary` | Create, write, inspect, open, trim, and free temporary BLOB, CLOB, and NCLOB values. |
| `persistent` | Use `conn.QueryRowContext` to scan persistent BLOB and CLOB locators, then read them after `Scan` closes the result. |
| `multiple` | Create, write, bind, and scan six LOB columns: two BLOBs, two CLOBs, and two NCLOBs. Uses an 8 MiB prefetch count by default. |
| `multiple-low` | Run the same six-column case with a 32 KiB prefetch count. |
| `boundary-low` | Compare materialized and streaming reads with a 32 KiB prefetch count. |
| `boundary-high` | Run the boundary scenario with a 40 MiB prefetch count. This large case is intended for focused testing. |
| `all` | Run every case, including the large boundary case. This can take a long time and allocate large payloads. |

For example, run the streaming case by itself:

```shell
go run ./examples/lob -case streaming
```

Run temporary and persistent LOB flows separately:

```shell
go run ./examples/lob -case temporary
go run ./examples/lob -case persistent
```

The six-column case accepts a prefetch override. Oracle interprets the count as
bytes for BLOBs and characters for CLOBs and NCLOBs:

```shell
go run ./examples/lob -case multiple -multiple-prefetch 4194304
```

The `ORACLE_LOB_MULTIPLE_PREFETCH_SIZE` environment variable is also accepted
as the default for `-multiple-prefetch`. Payloads exceed the selected count by
at least 65,536 units, so large overrides require substantial memory.

## Source files

- [main.go](main.go) — command-line case selection and scenario dispatch.
- [helpers.go](helpers.go) — database/table setup and shared payload helpers.
- [basic_bind_read.go](basic_bind_read.go) — temporary LOB creation, write, bind, and materialized read.
- [streaming_read.go](streaming_read.go) — typed locator streaming after row close.
- [temporary_lob.go](temporary_lob.go) — temporary LOB lifecycle.
- [persistent_lob.go](persistent_lob.go) — persistent typed LOB query flow.
- [multiple_columns.go](multiple_columns.go) — six LOB columns in one row.
- [prefetch_boundary.go](prefetch_boundary.go) — larger prefetch boundary scenario.
