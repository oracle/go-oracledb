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
// and use it for all operations, including binds. If IsTemporary
// returns true, call Free before reusing that scan destination.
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
// Do not copy a [Blob], [Clob], or [NClob] after first use. These values
// contain a byte slice and cannot be compared. Use the constructor's pointer
// for identity and Valid to check whether the locator is usable.
//
// [Bytes] and [Text] reject SQL NULL. Scanning NULL into a typed LOB clears
// the locator and makes Valid return false. CLOB and NCLOB data is
// exposed as UTF-8. Their sizes and trim lengths count UTF-16 code units.
//
// Read, ReadString, and ReadAll share one position. WriteTo streams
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
// Shared locator state
// -----------------------------------------------------------------------------

// lob holds the locator state and shared operations for Blob, Clob, and NClob.
type lob struct {
	// kind is the declared family, including when the last scan returned NULL.
	kind internallob.Kind
	// conn is the dedicated connection that owns this locator.
	conn *sql.Conn
	// session lets Scan verify ownership without locking the open result again.
	session internallob.LOBSession
	// initErr preserves the setup error for Scan and later operations.
	initErr error

	// handle owns the Oracle locator for the current value.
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
			return common.NewOracleError(oracleErrors.InvalidConnection, nil)
		}
		return operation(provider)
	})
	if errors.Is(err, sql.ErrConnDone) {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, err, "session ended")
	}
	return err
}

// -----------------------------------------------------------------------------
// Connection-bound construction
// -----------------------------------------------------------------------------

// newLOB captures the session so Scan can verify ownership without acquiring
// the connection lock while the query result is still open.
func newLOB(conn *sql.Conn, kind internallob.Kind) lob {
	value := lob{kind: kind, conn: conn}
	value.initErr = withDriverConn(context.Background(), conn, func(provider internallob.LOBHandleProvider) error {
		value.session = provider.LOBSession()
		if value.session == nil {
			return common.NewOracleError(oracleErrors.InvalidConnection, nil)
		}
		return nil
	})
	return value
}

// createTemporaryLOB creates and registers a locator under the connection lock.
func createTemporaryLOB(ctx context.Context, conn *sql.Conn, kind internallob.Kind) (lob, error) {
	var value lob
	err := withDriverConn(ctx, conn, func(provider internallob.LOBHandleProvider) error {
		handle, err := provider.CreateTemporaryLOB(ctx, kind)
		if err != nil {
			return err
		}
		value = lob{
			kind:           kind,
			conn:           conn,
			session:        provider.LOBSession(),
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
func (lob *lob) scan(src any) error {
	if lob.initErr != nil {
		return lob.initErr
	}
	if lob.session == nil {
		return common.NewOracleError(oracleErrors.InvalidConnection, nil)
	}
	if !lob.session.Active() {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "session ended")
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
		source := internallob.UnwrapRowValue(src)
		if source == nil {
			return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "missing locator")
		}
		var err error
		value, err = source.TakeLocator(lob.kind, lob.session)
		if err != nil {
			return err
		}
		if value.Handle == nil {
			return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "missing handle")
		}
	}

	// The source is valid. Release the old handle only now so a rejected
	// transfer leaves the previous value usable. SQL NULL clears the buffer.
	if lob.handle != nil {
		lob.handle.UnregisterLOBHandle()
	}
	lob.closed = false
	lob.handle = value.Handle
	lob.nextReadOffset = max(1, value.Offset)
	lob.length = value.Length
	lob.readBuffer = value.Pending
	return nil
}

// -----------------------------------------------------------------------------
// LOB handle state
// -----------------------------------------------------------------------------

// Valid reports whether the locator and its session are still usable.
func (lob *lob) Valid() bool {
	return lob.handle != nil && lob.handle.IsLive()
}

// IsTemporary reports whether the LOB has a live temporary, abstract,
// value-based or quasi locator.
func (lob *lob) IsTemporary() bool {
	return lob.handle != nil && lob.handle.IsTemporary() && lob.handle.IsLive()
}

// -----------------------------------------------------------------------------
// Read operations
// -----------------------------------------------------------------------------

// Read implements [io.Reader] using [context.Background].
// See ReadContext for byte and character boundaries.
func (lob *lob) Read(dst []byte) (int, error) {
	return lob.ReadContext(context.Background(), dst)
}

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
func (lob *lob) ReadContext(ctx context.Context, dst []byte) (int, error) {
	chunk, err := lob.readByteChunk(ctx, len(dst))
	return copy(dst, chunk), err
}

// WriteTo implements [io.WriterTo] using [context.Background].
// [io.Copy] uses it to stream the remaining bytes of the LOB.
func (lob *lob) WriteTo(writer io.Writer) (int64, error) {
	return lob.WriteToContext(context.Background(), writer)
}

// WriteToContext copies the remaining value to writer in bounded chunks.
// After a partial write, Read or WriteTo resumes at the first unwritten byte,
// even if it falls inside a UTF-8 code point.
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
func (lob *lob) WriteToContext(ctx context.Context, writer io.Writer) (int64, error) {
	if writer == nil {
		return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "write", lob.kind.String(), "nil writer")
	}
	var total int64
	for {
		err := lob.runOperation(ctx, func() error {
			return lob.refillReadBuffer(ctx)
		})
		if err != nil {
			if err == io.EOF {
				return total, nil
			}
			return total, err
		}

		// Limit the writer's view to this chunk and consume only accepted bytes.
		size := min(len(lob.readBuffer), internallob.DefaultLobChunkBytes)
		n, err := writer.Write(lob.readBuffer[:size:size])
		if n > 0 && n <= size {
			lob.takeReadBuffer(n)
			total += int64(n)
		}
		if err != nil {
			return total, err
		}
		if n != size {
			return total, io.ErrShortWrite
		}
	}
}

// -----------------------------------------------------------------------------
// Write operations
// -----------------------------------------------------------------------------

// Write implements [io.Writer] using [context.Background].
// See WriteContext for input and cursor semantics.
func (lob *lob) Write(data []byte) (int, error) {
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
func (lob *lob) WriteContext(ctx context.Context, data []byte) (int, error) {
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
func (lob *lob) Size() (int64, error) {
	return lob.SizeContext(context.Background())
}

// SizeContext returns the current logical LOB length.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - int64: current length in bytes for BLOBs or UTF-16 units for text LOBs.
//   - error: a locator, cancellation, or length-overflow error.
func (lob *lob) SizeContext(ctx context.Context) (int64, error) {
	return runOperationWithResult(ctx, lob, func() (int64, error) {
		length, err := lob.handle.Length(ctx)
		if err != nil {
			return 0, err
		}
		if length > math.MaxInt64 {
			return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "size", lob.kind.String(), "length overflow")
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
func (lob *lob) ChunkSize() (int64, error) {
	return lob.ChunkSizeContext(context.Background())
}

// ChunkSizeContext returns Oracle's storage chunk size in bytes.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - int64: Oracle's storage chunk size in bytes.
//   - error: a locator, cancellation, or size-overflow error.
func (lob *lob) ChunkSizeContext(ctx context.Context) (int64, error) {
	return runOperationWithResult(ctx, lob, func() (int64, error) {
		size, err := lob.handle.ChunkSize(ctx)
		if err != nil {
			return 0, err
		}
		if size > math.MaxInt64 {
			return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "chunk size", lob.kind.String(), "size overflow")
		}
		return int64(size), nil
	})
}

// Trim shortens the LOB to length using a background context.
//
// Parameters:
//   - length: target bytes for BLOBs or UTF-16 units for CLOBs and NCLOBs.
//
// Returns:
//   - error: a validation, locator, or server error.
func (lob *lob) Trim(length int64) error {
	return lob.TrimContext(context.Background(), length)
}

// TrimContext shortens the LOB to length. For text, the cursor must be
// at a UTF-8 code point boundary before trimming.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - length: target bytes for BLOBs or UTF-16 units for CLOBs and NCLOBs.
//
// Returns:
//   - error: a validation, locator, cancellation, or server error.
func (lob *lob) TrimContext(ctx context.Context, length int64) error {
	if length < 0 {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "trim", lob.kind.String(), "negative length")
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

// Open requests read and write access using a background context.
// Call CloseServer when finished with an explicitly opened locator.
//
// Returns:
//   - error: a locator or server error.
func (lob *lob) Open() error {
	return lob.OpenContext(context.Background())
}

// OpenContext requests read and write access. The driver tracks the open
// state locally for temporary and abstract locators and asks Oracle to open
// persistent locators. OpenContext has no effect on quasi locators.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - error: a locator, cancellation, or server error.
func (lob *lob) OpenContext(ctx context.Context) error {
	return lob.runOperation(ctx, func() error {
		opened, err := lob.handle.Open(ctx)
		if err == nil && opened {
			lob.opened = true
		}
		return err
	})
}

// CloseServer ends an explicit Open and leaves the locator usable.
// Call Free separately to release a temporary LOB.
//
// Returns:
//   - error: a locator or server error.
func (lob *lob) CloseServer() error {
	return lob.CloseServerContext(context.Background())
}

// CloseServerContext ends an explicit Open and leaves the locator usable.
// It clears the open state locally for temporary and abstract locators
// and asks Oracle to close persistent locators. It has no effect on quasi
// locators.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - error: a locator, cancellation, or server error.
func (lob *lob) CloseServerContext(ctx context.Context) error {
	return lob.runOperation(ctx, func() error {
		err := lob.handle.CloseServer(ctx)
		if err == nil {
			lob.opened = false
		}
		return err
	})
}

// IsOpen reports whether the locator is open.
//
// Returns:
//   - bool: true if the locator is open.
//   - error: a locator or server error.
func (lob *lob) IsOpen() (bool, error) {
	return lob.IsOpenContext(context.Background())
}

// IsOpenContext reports whether the locator is open. It checks temporary
// and abstract locators locally and asks Oracle about persistent locators.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - bool: true if the locator is open. Quasi locators always report false.
//   - error: a locator, cancellation, or server error.
func (lob *lob) IsOpenContext(ctx context.Context) (bool, error) {
	return runOperationWithResult(ctx, lob, func() (bool, error) {
		return lob.handle.IsOpen(ctx)
	})
}

// Close releases local state and any buffered data. Call CloseServer
// first for an explicitly opened locator. For a temporary LOB, Close leaves
// cleanup to pool return. Call Free instead to queue cleanup early.
//
// Returns:
//   - error: an error if the locator still requires a matching CloseServer.
func (lob *lob) Close() error {
	if lob.handle == nil {
		return nil
	}
	if lob.opened && lob.handle.IsLive() {
		return common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "close server-open LOB before local Close")
	}
	lob.handle.UnregisterLOBHandle()
	lob.resetAfterClose()
	return nil
}

// Free releases a temporary locator or the local state for a persistent
// locator using a background context. Server-side cleanup may be deferred.
// Repeated calls after a successful Free return nil.
//
// Returns:
//   - error: a connection or locator error.
func (lob *lob) Free() error {
	return lob.FreeContext(context.Background())
}

// FreeContext releases one owner of a temporary LOB. Server-side cleanup
// may be deferred. A shared temporary LOB is eligible for cleanup once
// the last owner releases it. Value-based locators are released independently.
// Quasi locators need only local cleanup.
// For a persistent locator, FreeContext releases local state like Close.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - error: a connection, locator, or cancellation error.
func (lob *lob) FreeContext(ctx context.Context) error {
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

// resetAfterClose drops buffered data but keeps the session for another Scan.
func (lob *lob) resetAfterClose() {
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

// LocatorForBind supplies the driver with an opaque token for SQL binding.
// Applications should pass the typed LOB directly to ExecContext or QueryContext.
func (lob *lob) LocatorForBind() (internallob.BindToken, error) {
	if lob.handle == nil {
		return internallob.BindToken{}, lob.missingHandleError()
	}
	return internallob.NewBindToken(lob.handle), nil
}

// -----------------------------------------------------------------------------
// Internal LOB operation helpers
// -----------------------------------------------------------------------------

// missingHandleError distinguishes setup failures, closed values, and missing locators.
func (lob *lob) missingHandleError() error {
	if lob.initErr != nil {
		return lob.initErr
	}
	if lob.closed {
		return common.NewOracleError(oracleErrors.LobValueClosed, nil, "already closed")
	}
	return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "no locator")
}

// runOperation validates the handle and runs the operation under the connection lock.
func (lob *lob) runOperation(ctx context.Context, operation func() error) error {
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
func runOperationWithResult[T any](ctx context.Context, lob *lob, operation func() (T, error)) (T, error) {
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
	_ io.Reader                = (*lob)(nil)
	_ io.Writer                = (*lob)(nil)
	_ io.WriterTo              = (*lob)(nil)
	_ io.Closer                = (*lob)(nil)
	_ internallob.BindProvider = (*lob)(nil)
)
