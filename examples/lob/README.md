# Oracle LOB examples

The LOB examples demonstrate temporary LOB binding and materialized reads,
persistent typed locator streaming, and temporary BLOB, CLOB, and NCLOB
lifecycle operations.

For API details, ownership rules, text lengths, and cleanup, see the
[LOB guide](../../documentation/lob.md).

## Requirements

- Go and an Oracle Database user that can create and drop tables.
- Database character set `AL32UTF8` and national character set `AL16UTF16` for
  the CLOB and NCLOB scenarios.
- Set `ORACLE_DSN` to `user/password@host:port/service`.

## Cases

| Case | Description |
| --- | --- |
| `lobBind` | Creates, writes, and binds temporary values for one BLOB, one CLOB, and one NCLOB column, then scans them into `lob.Bytes` and `lob.Text`. |
| `streaming` | Uses one BLOB, one CLOB, and one NCLOB column. Inserts persistent values larger than the prefetch count, scans them into `lob.Bytes` and `lob.Text`, then reads typed locators after `Rows.Close`; checks each read against the inserted values. |
| `temporary` | Creates and writes temporary BLOB, CLOB, and NCLOB values, verifies their temporary status and sizes, and demonstrates open, close, trim, and free on a BLOB. |
| `all` | Runs the three examples in the order shown above. |

## Run examples

From the repository root, set `ORACLE_DSN` and run one of these commands. Each
command is an alternative; `all` runs every case. Omitting `-case` runs
`lobBind`:

```shell
export ORACLE_DSN='user/password@host:port/service'
go run ./examples/lob -case lobBind
go run ./examples/lob -case streaming
go run ./examples/lob -case temporary
go run ./examples/lob -case all
```

The `streaming` case uses a 64 KiB prefetch count by default. Set
`-streaming-prefetch` to change it. Oracle interprets the count as bytes for
BLOBs and UTF-16 code units for CLOBs and NCLOBs:

```shell
go run ./examples/lob -case streaming -streaming-prefetch 131072
```

The `ORACLE_LOB_STREAMING_PREFETCH_SIZE` environment variable can set the
default for `-streaming-prefetch`; an explicit flag value takes precedence.

Each streaming payload exceeds the selected count by at least 32 KiB, so large
counts require more memory.

## Source files

- [main.go](main.go) — command-line case selection and scenario dispatch.
- [helpers.go](helpers.go) — payload, prefetch, and table setup helpers.
- [lob_bind.go](lob_bind.go) — temporary LOB creation, write, bind, and materialized read.
- [streaming_read.go](streaming_read.go) — persistent BLOB/CLOB/NCLOB materialized and typed locator reads.
- [temporary_lob.go](temporary_lob.go) — temporary LOB lifecycle.
