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

package lob

import (
	"context"
	"database/sql"

	"github.com/oracle/go-oracledb/v26/internal/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// NClob is a typed Oracle NCLOB value. Text is read and written as UTF-8.
// Use NClob sequentially on its dedicated connection. Do not copy it after first use.
type NClob struct{ lob }

// NewNClob creates an NCLOB scan destination for conn. Query on the same
// dedicated connection and keep it open while using the locator. Scan
// reports an error if conn is unusable or the locator belongs elsewhere.
//
// Parameters:
//   - conn: dedicated Oracle connection that owns the locator.
//
// Returns:
//   - *NClob: a new NCLOB scan destination.
func NewNClob(conn *sql.Conn) *NClob {
	return &NClob{lob: newLOB(conn, internallob.NCLOB)}
}

// Scan implements sql.Scanner for NClob. SQL NULL resets the value to invalid.
// Non-NULL values must be NCLOB locators from the same connection.
// Before scanning again, call CloseServer on an open locator and Free on
// a temporary LOB. A failed scan leaves the previous value unchanged.
//
// Parameters:
//   - src: driver source value. A nil source clears the destination.
//
// Returns:
//   - error: a connection, locator, or scan destination state error.
func (nclob *NClob) Scan(src any) error {
	if nclob == nil {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", "NCLOB", "nil destination")
	}
	return nclob.scan(src)
}

// ReadAll reads the remaining NCLOB text as UTF-8 into memory. For large
// values, use ReadString or WriteTo to stream the text.
// If a read fails, it returns the data read before the error.
//
// Returns:
//   - string: the NCLOB text read.
//   - error: a read error, if one occurs.
func (nclob *NClob) ReadAll() (string, error) {
	return nclob.ReadAllContext(context.Background())
}

// ReadAllContext reads the remaining NCLOB text as UTF-8 into memory. For large
// values, use ReadStringContext or WriteToContext to stream the text. If a byte
// read left the cursor inside a code point, it returns an error before
// consuming more data.
// If a read fails, it returns the data read before the error.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - string: the NCLOB text read.
//   - error: a read or UTF-8 cursor-boundary error, if one occurs.
func (nclob *NClob) ReadAllContext(ctx context.Context) (string, error) {
	return nclob.readAllText(ctx)
}

// ReadString returns the next NCLOB text chunk of up to maxBytes UTF-8 bytes
// using [context.Background]. See [NClob.ReadStringContext] for the byte limit,
// character boundary, and error semantics.
//
// Parameters:
//   - maxBytes: positive maximum number of UTF-8 bytes to return.
//
// Returns:
//   - string: the next complete UTF-8 text chunk.
//   - error: a read error, io.EOF, or io.ErrShortBuffer when the next rune does not fit.
func (nclob *NClob) ReadString(maxBytes int) (string, error) {
	return nclob.ReadStringContext(context.Background(), maxBytes)
}

// ReadStringContext reads the next NCLOB text chunk. ctx controls cancellation
// and deadlines. maxBytes is the positive limit on returned UTF-8 bytes.
// It returns a nonempty string of complete Unicode code points on success.
// See [Clob.ReadStringContext] for the full chunk, cursor, and error semantics.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - maxBytes: positive maximum number of UTF-8 bytes to return.
//
// Returns:
//   - string: the next complete UTF-8 text chunk.
//   - error: a read error, io.EOF, io.ErrShortBuffer, or a validation error.
func (nclob *NClob) ReadStringContext(ctx context.Context, maxBytes int) (string, error) {
	chunk, err := nclob.readTextChunk(ctx, maxBytes)
	return string(chunk), err
}

// WriteString writes UTF-8 text at the current NCLOB cursor using
// [context.Background]. It returns the number of input bytes written.
//
// Parameters:
//   - text: valid UTF-8 text to write at the current cursor.
//
// Returns:
//   - int: number of input bytes written.
//   - error: a validation, locator, or short-write error.
func (nclob *NClob) WriteString(text string) (int, error) {
	return nclob.WriteStringContext(context.Background(), text)
}

// WriteStringContext writes text at the current NCLOB cursor. Text must be
// valid UTF-8. The result counts input bytes, and the cursor advances in
// UTF-16 code units.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - text: valid UTF-8 text to write at the current cursor.
//
// Returns:
//   - int: number of input bytes written.
//   - error: a validation, locator, cancellation, or short-write error.
func (nclob *NClob) WriteStringContext(ctx context.Context, text string) (int, error) {
	return nclob.WriteContext(ctx, []byte(text))
}

// CreateTemporaryNClob creates a session-duration temporary NCLOB on connection.
// Keep the dedicated [sql.Conn] open and bind the value on that connection.
// Call [NClob.Free] to release the locator early. Returning the connection
// to the pool invalidates any remaining locators. Server-side cleanup
// may be deferred.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - connection: dedicated Oracle connection that owns the temporary LOB.
//
// Returns:
//   - *NClob: the new temporary NCLOB value.
//   - error: a connection, cancellation, or server creation error.
func CreateTemporaryNClob(ctx context.Context, connection *sql.Conn) (*NClob, error) {
	value, err := createTemporaryLOB(ctx, connection, internallob.NCLOB)
	if err != nil {
		return nil, err
	}
	return &NClob{lob: value}, nil
}

var _ sql.Scanner = (*NClob)(nil)
