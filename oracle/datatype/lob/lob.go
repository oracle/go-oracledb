/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, permission is hereby granted to any
** person obtaining a copy of this software, associated documentation and/or data
** (collectively the "Software"), free of charge and under any and all copyright
** rights in the Software, and any and all patent rights owned or freely
** licensable by each licensor hereunder covering either (i) the unmodified
** Software as contributed to or provided by such licensor, or (ii) the Larger
** Works (as defined below), to deal in both
**
** (a) the Software, and
** (b) any piece of software and/or hardware listed in the lrgrwrks.txt file if
** one is included with the Software (each a "Larger Work" to which the Software
** is contributed by such licensors),
**
** without restriction, including without limitation the rights to copy, create
** derivative works of, display, perform, and distribute the Software and make,
** use, sell, offer for sale, import, export, have made, and have sold the
** Software and the Larger Work(s), and to sublicense the foregoing rights on
** either these or other terms.
**
** This license is subject to the following condition:
** The above copyright notice and either this complete permission notice or at
** a minimum a reference to the UPL must be included in all copies or
** substantial portions of the Software.
**
** THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
** IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
** FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
** AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
** LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
** OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
** SOFTWARE.
 */

// Package lob provides scan destinations for Oracle BLOB, CLOB, and NCLOB columns.
//
// To read a complete value into memory, pass a pointer to [Bytes] for a BLOB
// or [Text] for a CLOB or NCLOB to Scan.
//
// To stream or update a LOB, pass the pointer returned by [NewBlob], [NewClob],
// or [NewNClob] directly to Scan. Run the query on the same dedicated [sql.Conn].
// The LOB remains usable after [sql.Rows.Close]. Keep the connection open
// and use it for all operations, including binds. If [LOB.IsTemporary]
// returns true, call [LOB.Free] before reusing that scan destination.
//
// Value-based and quasi query results are read-only. Scan buffers their
// complete contents in memory so reads can continue after [sql.Rows.Close].
// Bind a non-quasi value on the same connection before advancing or closing
// its source rows. Oracle can return ORA-24826 after the locator expires.
// Quasi locator binds are unsupported.
//
// Run LOB operations sequentially on each connection. While a LOB operation
// is in progress, do not start another LOB or SQL operation on that connection.
// This includes scans into [Bytes] or [Text]. Use separate connections for
// concurrent work.
//
// [Bytes] and [Text] reject SQL NULL. Scanning NULL into a typed LOB clears
// the locator and makes [LOB.Valid] return false. CLOB and NCLOB data is
// exposed as UTF-8. Their sizes and trim lengths count UTF-16 code units.
//
// Read, ReadString, and ReadAll share one position. [LOB.WriteTo] streams
// the remaining bytes to a writer. Use ReadAll only when the remaining value
// fits in memory. Writes start at the position reached by the caller, even
// when the driver has already fetched additional data.
package lob

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"math"

	"github.com/oracle/go-oracledb/v26/internal/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// -----------------------------------------------------------------------------
// Public types
// -----------------------------------------------------------------------------

// LOB provides the shared locator operations of Blob, Clob, and NClob.
// Create scan destinations with the typed constructors.
//
// Finish each scan, bind, or stream (including [io.Copy]) before starting
// another LOB or SQL operation on the same connection. This applies even
// when the operations use different LOBs.
//
// A LOB must not be copied after first use. LOB values contain a byte slice
// and cannot be compared. Use the constructor's pointer for identity and
// [LOB.Valid] to check whether the locator is usable.
type LOB struct {
	// kind is the declared family, including when the last scan returned NULL.
	kind Kind
	// conn is the dedicated connection that owns this locator.
	conn *sql.Conn
	// checkout lets Scan verify ownership without locking the open result again.
	checkout internallob.LOBCheckout
	// initErr preserves the setup error for Scan and later operations.
	initErr error

	// handle owns the Oracle locator and its checkout registration.
	handle internallob.LOBHandle
	// opened records whether Open requires a matching CloseServer.
	opened bool
	// closed distinguishes a released value from an empty scan destination.
	closed bool

	// length is measured in bytes for BLOBs and UTF-16 units for text.
	length uint64
	// nextReadOffset is the one-based Oracle position after readBuffer.
	// Consuming buffered bytes leaves this position unchanged.
	nextReadOffset uint64
	// readBuffer holds unread bytes from prefetch or the last read.
	// Character data here is UTF-8, even though Oracle offsets use UTF-16.
	readBuffer []byte
}

// Kind identifies an Oracle LOB family: BLOB, CLOB, NCLOB, or Unknown.
type Kind = internallob.Kind

const (
	// Unknown is the zero value for an untyped LOB.
	Unknown Kind = internallob.Unknown
	// BLOB identifies binary LOB data.
	BLOB Kind = internallob.BLOB
	// CLOB identifies database-character-set LOB data.
	CLOB Kind = internallob.CLOB
	// NCLOB identifies national-character-set LOB data.
	NCLOB Kind = internallob.NCLOB
)

// -----------------------------------------------------------------------------
// Connection access
// -----------------------------------------------------------------------------

// withDriverConn runs an operation under the database/sql connection lock.
func withDriverConn(ctx context.Context, conn *sql.Conn, operation func(internallob.LOBHandleProvider) error) error {
	if conn == nil {
		return common.NewOracleError(oracleErrors.InvalidConnection, nil)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := conn.Raw(func(raw any) error {
		// The context may have expired while Raw waited for the connection lock.
		if err := ctx.Err(); err != nil {
			return err
		}
		provider, ok := raw.(internallob.LOBHandleProvider)
		if !ok {
			return common.NewOracleError(oracleErrors.InvalidConnection, nil, "Oracle LOB connection required")
		}
		return operation(provider)
	})
	if errors.Is(err, sql.ErrConnDone) {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, err, "typed LOB connection checkout ended")
	}
	return err
}

// -----------------------------------------------------------------------------
// Connection-bound construction
// -----------------------------------------------------------------------------

// newLOB captures the checkout so Scan can verify ownership without acquiring
// the connection lock while the query result is still open.
func newLOB(conn *sql.Conn, kind Kind) LOB {
	value := LOB{kind: kind, conn: conn}
	value.initErr = withDriverConn(context.Background(), conn, func(provider internallob.LOBHandleProvider) error {
		var err error
		value.checkout, err = provider.LOBCheckout()
		return err
	})
	if value.initErr == nil && value.checkout == nil {
		value.initErr = common.NewOracleError(oracleErrors.InvalidConnection, nil, "LOB session capability unavailable")
	}
	return value
}

// createTemporaryLOB creates and registers a locator under the connection lock.
func createTemporaryLOB(ctx context.Context, conn *sql.Conn, kind Kind) (LOB, error) {
	var value LOB
	err := withDriverConn(ctx, conn, func(provider internallob.LOBHandleProvider) error {
		handle, err := provider.CreateTemporaryLOB(ctx, kind)
		if err != nil {
			return err
		}
		value = LOB{
			kind:           kind,
			conn:           conn,
			checkout:       handle.Checkout(),
			handle:         handle,
			nextReadOffset: 1,
		}
		return nil
	})
	return value, err
}

// -----------------------------------------------------------------------------
// Scan source validation and locator handoff
// -----------------------------------------------------------------------------

// scan takes a locator from its query result. A nil source resets
// the destination to represent SQL NULL.
func (lob *LOB) scan(src any, kind Kind) error {
	if lob.initErr != nil {
		return lob.initErr
	}
	if lob.checkout == nil {
		return common.NewOracleError(oracleErrors.InvalidConnection, nil, "use NewBlob, NewClob, or NewNClob to scan a locator")
	}
	if !lob.checkout.Active() {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "typed LOB connection checkout ended")
	}
	if lob.IsTemporary() {
		return common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "free temporary LOB before scanning")
	}
	// Check before taking the source. A transfer consumes the row's locator.
	if lob.opened {
		return common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "close server-open LOB before scanning")
	}

	var value internallob.QueryLocator
	if src != nil {
		source := internallob.SourceFromRow(src)
		if source == nil {
			return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "no query locator")
		}
		var err error
		value, err = source.TakeLocator(kind, lob.checkout)
		if err != nil {
			return err
		}
		if value.Handle == nil {
			return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "missing LOB handle")
		}
	}

	// The source is valid. Release the old handle only now so a rejected
	// transfer leaves the previous value usable. SQL NULL clears the buffer.
	if lob.handle != nil {
		lob.handle.UnregisterLOBHandle()
	}
	lob.kind = kind
	lob.closed = false
	lob.handle = value.Handle
	lob.nextReadOffset = max(1, value.Offset)
	lob.length = value.Length
	lob.readBuffer = value.Pending
	return nil
}

// -----------------------------------------------------------------------------
// LOB kind and handle state
// -----------------------------------------------------------------------------

// Kind reports the declared LOB family, or Unknown for a zero-value LOB.
func (lob *LOB) Kind() Kind {
	return lob.kind
}

// Valid reports whether the locator is registered on a live checkout.
func (lob *LOB) Valid() bool {
	return lob.handle != nil && lob.handle.HandleLive()
}

// IsTemporary reports whether the LOB has a live temporary, abstract,
// value-based or quasi locator.
func (lob *LOB) IsTemporary() bool {
	return lob.handle != nil && lob.handle.IsTemporary() && lob.handle.HandleLive()
}

// -----------------------------------------------------------------------------
// Read operations
// -----------------------------------------------------------------------------

// Read implements [io.Reader] using [context.Background].
// See [LOB.ReadContext] for byte and character boundaries.
func (lob *LOB) Read(dst []byte) (int, error) { return lob.ReadContext(context.Background(), dst) }

// ReadContext reads the next bytes from the LOB. A read can split a UTF-8
// code point. Use [Clob.ReadStringContext] or [NClob.ReadStringContext] for
// chunks that always end at a code point boundary.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - dst: buffer that receives the next bytes or UTF-8 text.
//
// Returns:
//   - int: number of bytes copied into dst.
//   - error: a read error, including io.EOF when the LOB is exhausted.
func (lob *LOB) ReadContext(ctx context.Context, dst []byte) (int, error) {
	chunk, err := lob.readByteChunk(ctx, len(dst))
	return copy(dst, chunk), err
}

// WriteTo implements [io.WriterTo] using [context.Background].
// [io.Copy] uses it to stream the remaining bytes of the LOB.
func (lob *LOB) WriteTo(writer io.Writer) (int64, error) {
	return lob.WriteToContext(context.Background(), writer)
}

// WriteToContext copies the remaining value to writer in bounded chunks.
// The writer is called outside the database/sql connection lock. Cancellation
// is checked between chunks and cannot interrupt a call to writer.Write.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - writer: destination for the remaining LOB bytes.
//
// Returns:
//   - int64: number of bytes copied to writer.
//   - error: a read, write, cancellation, or short-write error.
func (lob *LOB) WriteToContext(ctx context.Context, writer io.Writer) (int64, error) {
	if writer == nil {
		return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "nil LOB writer")
	}
	var total int64
	for {
		chunk, err := lob.readByteChunk(ctx, internallob.DefaultBlobLobChunkBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return total, nil
			}
			return total, err
		}

		// readByteChunk has released the connection lock. An io.Writer must
		// neither modify nor retain the slice, so no scratch buffer is needed.
		n, err := writer.Write(chunk)
		total += int64(n)
		if err != nil {
			return total, err
		}
		if n != len(chunk) {
			return total, io.ErrShortWrite
		}
	}
}

// -----------------------------------------------------------------------------
// Write operations
// -----------------------------------------------------------------------------

// Write implements [io.Writer] using [context.Background].
// See [LOB.WriteContext] for input and cursor semantics.
func (lob *LOB) Write(data []byte) (int, error) {
	return lob.WriteContext(context.Background(), data)
}

// WriteContext writes data at the current cursor. BLOBs accept arbitrary bytes.
// For CLOBs and NCLOBs, each call must contain valid UTF-8. The complete
// input is validated before the first chunk is sent to Oracle.
// A nonempty text write requires the cursor to be at a UTF-8 code point
// boundary. Finish a partial code point with Read before writing.
// Oracle also requires the end of an overwrite to be on a character boundary
// in the stored text.
//
// WriteContext returns the number of input bytes written and an error if it
// writes fewer than len(data) bytes. The cursor advances in bytes for BLOBs
// and in UTF-16 code units for CLOBs and NCLOBs.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - data: bytes to write at the current cursor.
//
// Returns:
//   - int: number of input bytes written.
//   - error: a validation, locator, cancellation, or short-write error.
func (lob *LOB) WriteContext(ctx context.Context, data []byte) (int, error) {
	return runOperationWithResult(ctx, lob, func() (int, error) {
		return lob.writeChunks(ctx, data)
	})
}

// -----------------------------------------------------------------------------
// Size and locator operations
// -----------------------------------------------------------------------------

// Size returns bytes for BLOBs and UTF-16 logical units for CLOBs and NCLOBs.
//
// Returns:
//   - int64: current length in the LOB family's logical units.
//   - error: a locator or length-overflow error.
func (lob *LOB) Size() (int64, error) { return lob.SizeContext(context.Background()) }

// SizeContext returns the current logical LOB length.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - int64: current length in bytes for BLOBs or UTF-16 units for text LOBs.
//   - error: a locator, cancellation, or length-overflow error.
func (lob *LOB) SizeContext(ctx context.Context) (int64, error) {
	return runOperationWithResult(ctx, lob, func() (int64, error) {
		length, err := lob.handle.Length(ctx)
		if err != nil {
			return 0, err
		}
		if length > math.MaxInt64 {
			return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "LOB length overflow")
		}
		lob.length = length
		return int64(length), nil
	})
}

// ChunkSize returns Oracle's storage chunk size in bytes.
//
// Returns:
//   - int64: Oracle's storage chunk size in bytes.
//   - error: a locator or size-overflow error.
func (lob *LOB) ChunkSize() (int64, error) { return lob.ChunkSizeContext(context.Background()) }

// ChunkSizeContext returns Oracle's storage chunk size in bytes.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - int64: Oracle's storage chunk size in bytes.
//   - error: a locator, cancellation, or size-overflow error.
func (lob *LOB) ChunkSizeContext(ctx context.Context) (int64, error) {
	return runOperationWithResult(ctx, lob, func() (int64, error) {
		size, err := lob.handle.ChunkSize(ctx)
		if err != nil {
			return 0, err
		}
		if size > math.MaxInt64 {
			return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "LOB chunk size overflow")
		}
		return int64(size), nil
	})
}

// Trim changes the server-side LOB length using a background context.
//
// Parameters:
//   - length: target bytes for BLOBs or UTF-16 units for CLOBs and NCLOBs.
//
// Returns:
//   - error: a validation, locator, or server error.
func (lob *LOB) Trim(length int64) error { return lob.TrimContext(context.Background(), length) }

// TrimContext changes the server-side LOB length. Length is bytes for BLOBs
// and UTF-16 logical units for CLOBs and NCLOBs. A text cursor must be at a
// complete UTF-8 code point boundary before trimming.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - length: target bytes for BLOBs or UTF-16 units for CLOBs and NCLOBs.
//
// Returns:
//   - error: a validation, locator, cancellation, or server error.
func (lob *LOB) TrimContext(ctx context.Context, length int64) error {
	if length < 0 {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "negative LOB length")
	}
	return lob.runOperation(ctx, func() error {
		offset, err := lob.currentOffset("trim")
		if err != nil {
			return err
		}
		result, err := lob.handle.Trim(ctx, uint64(length))
		if err != nil {
			return err
		}
		// A trim invalidates prefetched bytes. Resume where the caller stopped,
		// or at the new end if the trim removed that position.
		lob.length = result
		lob.nextReadOffset = min(offset, result+1)
		lob.readBuffer = nil
		return nil
	})
}

// -----------------------------------------------------------------------------
// Open, close, and cleanup lifecycle
// -----------------------------------------------------------------------------

// Open opens the locator for read and write access using a background context.
//
// Returns:
//   - error: a locator or server error.
func (lob *LOB) Open() error { return lob.OpenContext(context.Background()) }

// OpenContext opens the locator for read and write access.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - error: a locator, cancellation, or server error.
func (lob *LOB) OpenContext(ctx context.Context) error {
	return lob.runOperation(ctx, func() error {
		opened, err := lob.handle.Open(ctx)
		if err == nil && opened {
			lob.opened = true
		}
		return err
	})
}

// CloseServer closes an explicitly opened locator on the Oracle server.
//
// Returns:
//   - error: a locator or server error.
func (lob *LOB) CloseServer() error { return lob.CloseServerContext(context.Background()) }

// CloseServerContext closes an explicitly opened locator on the Oracle server.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - error: a locator, cancellation, or server error.
func (lob *LOB) CloseServerContext(ctx context.Context) error {
	return lob.runOperation(ctx, func() error {
		err := lob.handle.CloseServer(ctx)
		if err == nil {
			lob.opened = false
		}
		return err
	})
}

// IsOpen reports the Oracle server-side open state using a background context.
//
// Returns:
//   - bool: whether Oracle reports the locator as open.
//   - error: a locator or server error.
func (lob *LOB) IsOpen() (bool, error) { return lob.IsOpenContext(context.Background()) }

// IsOpenContext reports the Oracle server-side open state.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - bool: whether Oracle reports the locator as open.
//   - error: a locator, cancellation, or server error.
func (lob *LOB) IsOpenContext(ctx context.Context) (bool, error) {
	return runOperationWithResult(ctx, lob, func() (bool, error) {
		return lob.handle.IsOpen(ctx)
	})
}

// Close releases local state and any buffered data. Call [LOB.CloseServer]
// first if [LOB.Open] opened the locator. For a temporary LOB, Close leaves
// cleanup to pool return. Call [LOB.Free] instead to queue cleanup early.
//
// Returns:
//   - error: an error if the locator remains open on the Oracle server.
func (lob *LOB) Close() error {
	if lob.handle == nil {
		return nil
	}
	if lob.opened && lob.handle.HandleLive() {
		return common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "close server-open LOB before local Close")
	}
	lob.handle.UnregisterLOBHandle()
	lob.resetAfterClose()
	return nil
}

// Free releases a temporary locator or the local state for a persistent
// locator using a background context. Later calls after a successful Free
// return nil.
//
// Returns:
//   - error: a locator or server error for temporary LOB cleanup.
func (lob *LOB) Free() error { return lob.FreeContext(context.Background()) }

// FreeContext releases one owner of a temporary LOB. For shared locators,
// the last owner queues a server free for the next request. Value-based
// locators are released independently. Quasi locators need only local cleanup.
// For a persistent locator, FreeContext releases local state like [LOB.Close].
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - error: a locator, cancellation, or server cleanup error.
func (lob *LOB) FreeContext(ctx context.Context) error {
	if lob.handle == nil || !lob.handle.IsTemporary() {
		return lob.Close()
	}
	return lob.runOperation(ctx, func() error {
		if lob.opened {
			return common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "close server-open LOB before Free")
		}
		if err := lob.handle.Free(); err != nil {
			return err
		}
		lob.resetAfterClose()
		return nil
	})
}

// resetAfterClose drops buffered data but keeps the checkout for another Scan.
func (lob *LOB) resetAfterClose() {
	lob.handle = nil
	lob.closed = true
	lob.opened = false
	lob.readBuffer = nil
	lob.length = 0
	lob.nextReadOffset = 0
}

// -----------------------------------------------------------------------------
// Driver binding integration
// -----------------------------------------------------------------------------

// LocatorForBind supplies the driver with a handle for SQL binding. The driver
// checks that the handle is live and belongs to the statement's connection.
// Applications should pass the typed LOB directly to ExecContext or QueryContext.
func (lob *LOB) LocatorForBind() (internallob.LOBHandle, error) {
	if lob.handle == nil {
		return nil, lob.missingHandleError()
	}
	return lob.handle, nil
}

// -----------------------------------------------------------------------------
// Internal LOB operation helpers
// -----------------------------------------------------------------------------

// missingHandleError distinguishes setup failures, closed values, and missing locators.
func (lob *LOB) missingHandleError() error {
	if lob.initErr != nil {
		return lob.initErr
	}
	if lob.closed {
		return common.NewOracleError(oracleErrors.LobValueClosed, nil, "after Close or Free")
	}
	return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "no LOB locator")
}

// runOperation validates the handle and runs the operation under the connection lock.
func (lob *LOB) runOperation(ctx context.Context, operation func() error) error {
	if lob.handle == nil {
		return lob.missingHandleError()
	}
	return withDriverConn(ctx, lob.conn, func(provider internallob.LOBHandleProvider) error {
		if err := provider.ValidateLOBHandle(lob.handle); err != nil {
			return err
		}
		return operation()
	})
}

// runOperationWithResult runs a validated LOB operation that also returns a value.
func runOperationWithResult[T any](ctx context.Context, lob *LOB, operation func() (T, error)) (T, error) {
	var result T
	err := lob.runOperation(ctx, func() error {
		var err error
		result, err = operation()
		return err
	})
	return result, err
}

// -----------------------------------------------------------------------------
// Interface assertions
// -----------------------------------------------------------------------------

var (
	_ io.Reader                = (*LOB)(nil)
	_ io.Writer                = (*LOB)(nil)
	_ io.WriterTo              = (*LOB)(nil)
	_ io.Closer                = (*LOB)(nil)
	_ internallob.BindProvider = (*LOB)(nil)
)
