# Oracle LOB values

Use the following scan destinations from `oracle/datatype/lob`. Choose a
complete in-memory value when the data fits in memory. Choose a typed LOB
to stream the data, update it, or bind its locator.

| Oracle column | Read the complete value | Stream or update the LOB |
| --- | --- | --- |
| BLOB | `var data lob.Bytes` | `data := lob.NewBlob(conn)` |
| CLOB | `var text lob.Text` | `text := lob.NewClob(conn)` |
| NCLOB | `var text lob.Text` | `text := lob.NewNClob(conn)` |

Pass a pointer to a `lob.Bytes` or `lob.Text` variable to `Scan`, as in
`rows.Scan(&data)`. The typed constructors already return pointers, so
pass their results directly, as in `rows.Scan(data)`. The destination type
(`*lob.Blob`, `*lob.Clob`, or `*lob.NClob`) determines which Oracle LOB
family the scan accepts. Use the returned pointer for all LOB operations
and avoid copying the value after first use.

BLOB data is binary. CLOB and NCLOB text is UTF-8. Their sizes, offsets,
and trim lengths use Oracle UTF-16 code units.

## Using LOBs on the same connection

You can use multiple LOBs on one `*sql.Conn`. Finish each LOB operation
before starting another LOB operation or SQL statement on that connection.
This applies to scans, statements that bind a LOB, and streams using
`io.Copy` or `WriteTo`.

A scan into `lob.Bytes` or `lob.Text` can fetch more data from Oracle.
Wait for `Scan` to return before reading a different LOB on the same connection.

For concurrent work, use separate connections. You can share a `*sql.DB`
across goroutines and let the pool manage the connections.

## Read a complete LOB through the pool

Use `lob.Bytes` for BLOBs and `lob.Text` for CLOBs or NCLOBs with a regular
`*sql.DB` query. `Scan` reads the full value while the result is open.
Afterward, the bytes or text are yours to keep, even after the connection
returns to the pool. Use these types as the scan destinations, then convert
them to `[]byte` or `string` as needed. These scanners reject SQL `NULL`.

```go
var binary lob.Bytes
var text lob.Text
if err := db.QueryRowContext(ctx,
	"SELECT payload, body FROM documents WHERE id = :1", id,
).Scan(&binary, &text); err != nil {
	return err
}
```

## Stream a persistent LOB after the result closes

Use `lob.NewBlob(conn)`, `lob.NewClob(conn)`, or `lob.NewNClob(conn)` with the
same dedicated `*sql.Conn` that runs the query. Keep that connection open
until you finish using the LOB. Closing the connection invalidates the
locator, even if the pool later reuses the same Oracle session.

```go
conn, err := db.Conn(ctx)
if err != nil {
	return err
}
defer conn.Close()

payload := lob.NewBlob(conn)
if err := conn.QueryRowContext(ctx,
	"SELECT payload FROM documents WHERE id = :1", id,
).Scan(payload); err != nil {
	return err
}
defer payload.Close()

// Scan closed the query result. conn stays open while dst receives the bytes.
_, err = payload.WriteToContext(ctx, dst)
return err
```

Choose a read method based on how you want to consume the remaining data.
Each method also has a variant without `Context` that uses `context.Background()`.

| Method | Use it to |
|---|---|
| `ReadContext(ctx, buf)` | Fill your byte slice. A read can stop inside a UTF-8 character. |
| `ReadStringContext(ctx, maxBytes)` | Read complete UTF-8 code points from a CLOB or NCLOB. |
| `WriteToContext(ctx, dst)` | Stream the remaining bytes to an `io.Writer` in bounded chunks. |
| `ReadAllContext(ctx)` | Load the remaining value into memory as a BLOB byte slice or a CLOB or NCLOB string. |

Reads and writes share one sequential position. After a successful scan,
reading two bytes from a BLOB containing `abcdef` leaves `cdef` for the next
`ReadAll` or `WriteTo`. Writing `XY` at that position instead produces
`abXYef`, even if the driver already fetched all six bytes.

`WriteToContext` checks cancellation between chunks. A call to `dst.Write`
that is already in progress must return before the LOB can stop streaming.

For a multirow query, call `conn.QueryContext` and scan into destinations
created with the same `conn`. Close `Rows` when you finish iterating. A
successful scan into a reused destination replaces its locator and resets
the cursor. Use a fresh destination for each locator you want to keep.

SQL `NULL` scans leave a typed value invalid. A non-NULL scan must match its
declared LOB family. A query can return a persistent locator or a temporary
or abstract locator that the driver can free. If `IsTemporary()` returns
true, call `Free()` before scanning another value into the same destination.
Closing the rows releases any temporary locators that were never scanned.
See the runnable
[streaming example](../examples/lob/streaming_read.go) for `QueryContext`.

### Read a value-based LOB

For a query such as `SELECT LOB_VALUE(TO_CLOB('hello')) FROM dual`, Oracle
can release the server value when the cursor closes. A typed `Scan` reads
any remaining data before returning, so you can still read the value after
`QueryRowContext(...).Scan(...)`. A quasi locator already includes all the
data. Both forms are read-only and require enough memory for the complete
value. The driver limits materialization to 2,147,483,647 bytes, measured
in UTF-8 for text.

Both forms report `IsTemporary() == true`. Call `Free()` after use.
The driver releases each value independently and handles quasi locators
locally.

To bind a non-quasi value, use `conn.QueryContext` and `rows.Scan`. Execute
the bind on the same connection before advancing or closing the source
rows. The bind uses the Oracle locator. Once it expires, Oracle can return
`ORA-24826` even though the buffered data is still readable in Go.

Quasi locator binds are unsupported. To bind the contents of either form
after closing the rows, pass the bytes or text as an ordinary SQL argument.

## Stream CLOB and NCLOB text as strings

After scanning into `lob.Clob` or `lob.NClob`, call `ReadStringContext(ctx,
maxBytes)` repeatedly to process the text in chunks. `ReadString(maxBytes)` uses
`context.Background()`.

`maxBytes` must be positive and limits the number of UTF-8 bytes in each
string. Every successful call returns one or more complete Unicode code
points. A chunk may be shorter than the limit at the end of the prefetched
data or a locator refill. A limit of at least four bytes allows any single
UTF-8 code point to fit. If the first unread code point cannot fit, the method
returns `io.ErrShortBuffer` and leaves that code point available for a retry.
The method returns `("", io.EOF)` after the last chunk.

```go
for {
	text, err := body.ReadStringContext(ctx, 32*1024)
	if err == io.EOF {
		break
	}
	if err != nil {
		return err
	}
	process(text)
}
```

String reads share the cursor with `Read`, `ReadContext`, and `ReadAll`.
If a byte read stops inside a UTF-8 code point, finish it with the byte API
before using `ReadString`, `ReadAll`, a text write, or `Trim`. These operations
return an error at that position and leave the unread bytes in place.
An overwrite in an existing CLOB or NCLOB must also end at a character boundary
in the stored text.

`WriteContext` and `WriteStringContext` validate the entire text input before
the first write. Each chunk ends at a complete UTF-8 code point. The returned
count is in input bytes, including when a later chunk fails. For example,
writing `A🙂` reports five bytes and advances the Oracle position by three
UTF-16 code units.

## Create and write a temporary LOB

Create, write, and bind a temporary LOB on the same dedicated `*sql.Conn`.
`Free` closes the local handle immediately. If multiple query results refer to
the same temporary LOB, each independent handle keeps it alive. Assigning
the same pointer to another variable or binding it again adds no owner.
When the last owner calls `Free`, the driver retires the LOB immediately.
A later scan cannot revive it. Returning the connection to the pool
invalidates any remaining locators. Server-side cleanup may be deferred.

```go
conn, err := db.Conn(ctx)
if err != nil {
	return err
}
defer conn.Close()

payload, err := lob.CreateTemporaryBlob(ctx, conn)
if err != nil {
	return err
}
defer payload.Free()

if _, err := payload.WriteContext(ctx, []byte("payload")); err != nil {
	return err
}

if _, err := conn.ExecContext(ctx,
	"INSERT INTO documents (id, payload) VALUES (:1, :2)",
	int64(1), payload,
); err != nil {
	return err
}
return payload.FreeContext(ctx)
```

Use `lob.CreateTemporaryClob` or `lob.CreateTemporaryNClob` for text values.
Both accept valid UTF-8 via `Write` and provide `WriteString`. The runnable
[temporary LOB example](../examples/lob/temporary_lob.go) covers all three types.

If you explicitly open a LOB with `Open`, call `CloseServer` before `Close`
or `Free`. `CloseServer` ends the open state and leaves the locator usable.
For temporary LOBs, `Close` leaves cleanup to pool return. Call `Free` to
request earlier cleanup. For persistent LOBs, `Close` and `Free` both
release the Go handle.

The driver handles `Open`, `CloseServer`, and `IsOpen` locally for temporary
and abstract locators and contacts Oracle for persistent locators. For
quasi locators, `Open` and `CloseServer` have no effect and `IsOpen`
returns `false`.

The driver currently validates text LOB behavior with database character set
`AL32UTF8` and national character set `AL16UTF16`. NCLOB locator binds require
the `AL16UTF16` national character set.

## Insert LOB values with SQL binds

When the complete value is already available in Go memory, pass a `[]byte` for
a BLOB or a `string` for a CLOB or NCLOB as an ordinary SQL bind value:

```go
_, err := db.ExecContext(ctx,
	"INSERT INTO documents (id, payload) VALUES (:1, :2)",
	id, blobBytes,
)
if err != nil {
	return err
}
```

For ordinary in-memory LOB bind values, use at most 1 GiB (1,073,741,824
bytes) per value. This is a practical usage limit for keeping application
memory bounded. For larger values, create a typed temporary LOB, write the
source in chunks with `WriteContext` or `WriteStringContext`, and bind its
locator in the `INSERT` or `UPDATE` statement on the same connection.

An ordinary Go bind value is sometimes called an “inline bind.” Oracle's
“inline LOB storage” refers to storing LOB data in the table row and is
controlled separately by the LOB column's storage settings. For Oracle 26ai,
in-row LOB storage can be configured up to 32,000 bytes; the default is 4,000
bytes. See Oracle's [LOB storage documentation](https://docs.oracle.com/en/database/oracle/oracle-database/26/adlob/creating-new-LOB-column.html).

## Configure LOB prefetch

The default prefetch count is 33,554,432. Oracle counts bytes for BLOBs and
UTF-16 code units for CLOBs and NCLOBs. A typed LOB serves prefetched data
first during sequential reads.

To fetch the locator, LOB length, and chunk size without prefetching content,
set the count to zero before creating the connector.

```go
cfg := oracle.NewOracleDriverConfig()
cfg.DriverProperties.DefaultLobPrefetchSize = 0
```

For a typed persistent LOB, the driver fetches content through the locator
as you read. For `lob.Bytes`, `lob.Text`, and typed
[value-based LOBs](#read-a-value-based-lob), the driver loads the complete
value during `Scan`.
