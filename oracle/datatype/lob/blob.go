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
	"io"
	"math"

	"github.com/oracle/go-oracledb/v26/internal/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// Blob is a typed Oracle BLOB value.
// Use Blob sequentially on its dedicated connection. Do not copy it after first use.
type Blob struct{ lob }

// NewBlob creates a BLOB scan destination for conn. Query on the same
// dedicated connection and keep it open while using the locator. Scan
// reports an error if conn is unusable or the locator belongs elsewhere.
//
// Parameters:
//   - conn: dedicated Oracle connection that owns the locator.
//
// Returns:
//   - *Blob: a new BLOB scan destination.
func NewBlob(conn *sql.Conn) *Blob {
	return &Blob{lob: newLOB(conn, internallob.BLOB)}
}

// Scan implements sql.Scanner for Blob. SQL NULL resets the value to invalid.
// Non-NULL values must be BLOB locators from the same connection.
// Before scanning again, call CloseServer on an open locator and Free on
// a temporary LOB. A failed scan leaves the previous value unchanged.
//
// Parameters:
//   - src: driver source value. A nil source clears the destination.
//
// Returns:
//   - error: a connection, locator, or scan destination state error.
func (blob *Blob) Scan(src any) error {
	if blob == nil {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", "BLOB", "nil destination")
	}
	return blob.scan(src)
}

// ReadAll reads the remaining BLOB bytes into memory. For large values, use
// Read or WriteTo to stream the data.
// If a read fails, it returns the data read before the error.
// An empty BLOB returns a nil byte slice and a nil error.
//
// Returns:
//   - []byte: the BLOB bytes read.
//   - error: a read error, if one occurs.
func (blob *Blob) ReadAll() ([]byte, error) {
	return blob.ReadAllContext(context.Background())
}

// ReadAllContext reads the remaining BLOB bytes into memory. For large values,
// use ReadContext or WriteToContext to stream the data.
// If a read fails, it returns the data read before the error.
// An empty BLOB returns a nil byte slice and a nil error.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//
// Returns:
//   - []byte: the BLOB bytes read.
//   - error: a read error, if one occurs.
func (blob *Blob) ReadAllContext(ctx context.Context) ([]byte, error) {
	data, err := blob.readAllBytes(ctx, math.MaxInt)
	if err == io.EOF {
		err = nil
	}
	return data, err
}

// CreateTemporaryBlob creates a session-duration temporary BLOB on connection.
// Keep the dedicated [sql.Conn] open and bind the value on that connection.
// Call [Blob.Free] to release the locator early. Returning the connection
// to the pool invalidates any remaining locators. Server-side cleanup
// may be deferred.
//
// Parameters:
//   - ctx: context used for cancellation and deadlines.
//   - connection: dedicated Oracle connection that owns the temporary LOB.
//
// Returns:
//   - *Blob: the new temporary BLOB value.
//   - error: a connection, cancellation, or server creation error.
func CreateTemporaryBlob(ctx context.Context, connection *sql.Conn) (*Blob, error) {
	value, err := createTemporaryLOB(ctx, connection, internallob.BLOB)
	if err != nil {
		return nil, err
	}
	return &Blob{lob: value}, nil
}

var _ sql.Scanner = (*Blob)(nil)
