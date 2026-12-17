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
	"bytes"
	"database/sql"
	"errors"
	"io"
	"math"
	"slices"
	"strings"

	"github.com/oracle/go-oracledb/v26/internal/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// -----------------------------------------------------------------------------
// Materializing scan destinations
// -----------------------------------------------------------------------------

// Bytes is a BLOB scan destination that materializes the complete value in
// memory. SQL NULL and values larger than MaxInt32 bytes are rejected.
type Bytes []byte

// Scan implements sql.Scanner for a BLOB query column returned by go-oracledb.
// It reads the locator-backed source completely and closes it before returning.
//
// Parameters:
//   - input: driver query result containing a BLOB source.
//
// Returns:
//   - error: a source, size, read, or close error. On failure the destination is unchanged.
func (value *Bytes) Scan(input any) error {
	if value == nil {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", "BLOB", "nil destination")
	}
	var output bytes.Buffer
	if err := materializeLOB(input, &output, internallob.BLOB); err != nil {
		return err
	}
	data := output.Bytes()
	if data == nil {
		// Keep an empty BLOB distinct from a nil byte slice.
		data = make([]byte, 0)
	}
	*value = Bytes(data)
	return nil
}

// Text is a CLOB or NCLOB scan destination that materializes the complete
// UTF-8 value in memory. SQL NULL and values larger than MaxInt32 bytes are
// rejected.
type Text string

// Scan implements sql.Scanner for a CLOB or NCLOB query column returned by
// go-oracledb. It reads the locator-backed source completely and closes it
// before returning.
//
// Parameters:
//   - input: driver query result containing a CLOB or NCLOB source.
//
// Returns:
//   - error: a source, size, read, or close error. On failure the destination is unchanged.
func (value *Text) Scan(input any) error {
	if value == nil {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", "CLOB/NCLOB", "nil destination")
	}
	var output strings.Builder
	if err := materializeLOB(input, &output, internallob.CLOB, internallob.NCLOB); err != nil {
		return err
	}
	*value = Text(output.String())
	return nil
}

var (
	_ sql.Scanner = (*Bytes)(nil)
	_ sql.Scanner = (*Text)(nil)
)

// -----------------------------------------------------------------------------
// Source validation and materializing reads
// -----------------------------------------------------------------------------

// materializeLOB validates the column and reads it into a private buffer.
// The scanner publishes the value only after both reading and closing succeed.
//
// Parameters:
//   - input: driver row value passed to Scan.
//   - output: buffer for BLOB bytes or UTF-8 text.
//   - allowed: LOB kinds accepted by the scan destination.
//
// Returns:
//   - error: a validation, copy, or close error, or nil on success.
func materializeLOB(input any, output io.Writer, allowed ...internallob.Kind) (err error) {
	if input == nil {
		return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "SQL NULL")
	}
	source := internallob.UnwrapRowValue(input)
	if source == nil {
		return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "source type")
	}
	// A rejected column must also release its prefetched data.
	defer func() {
		if closeErr := source.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	kind, length := source.KindAndLength()
	if !slices.Contains(allowed, kind) {
		return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "LOB kind")
	}
	// BLOB length is in bytes. For CLOBs and NCLOBs, the UTF-16 unit
	// count is a lower bound on the number of UTF-8 bytes.
	if length > math.MaxInt32 {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", kind.String(), "value exceeds MaxInt32")
	}

	bufferSize := length
	if kind != internallob.BLOB {
		// One UTF-16 unit needs at most three UTF-8 bytes. A surrogate
		// pair needs four bytes for two units.
		bufferSize *= 3
	}
	// Even an empty LOB needs a non-empty read to report EOF or an error.
	bufferSize = max(1, min(bufferSize, internallob.DefaultLobChunkBytes))
	buffer := make([]byte, bufferSize)

	// Check the byte count as we copy each chunk. UTF-8 text can exceed
	// the limit even when its UTF-16 length fits.
	remaining := math.MaxInt32
	for {
		n, readErr := source.Read(buffer)
		if n > remaining {
			return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", kind.String(), "value exceeds MaxInt32")
		}
		// Read may return the final bytes and EOF together.
		if n > 0 {
			written, writeErr := output.Write(buffer[:n])
			if writeErr != nil {
				return writeErr
			}
			if written != n {
				return io.ErrShortWrite
			}
			remaining -= n
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
