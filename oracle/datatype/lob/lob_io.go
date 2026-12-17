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
	"errors"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/oracle/go-oracledb/v26/internal/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// -----------------------------------------------------------------------------
// Buffered reads
// -----------------------------------------------------------------------------

// readByteChunk returns up to maxBytes without aligning to UTF-8 boundaries.
// Check the handle even for an empty request or fully prefetched value.
func (lob *lob) readByteChunk(ctx context.Context, maxBytes int) ([]byte, error) {
	return runOperationWithResult(ctx, lob, func() ([]byte, error) {
		if maxBytes == 0 {
			return nil, nil
		}
		if err := lob.refillReadBuffer(ctx); err != nil {
			return nil, err
		}
		return lob.takeReadBuffer(min(maxBytes, len(lob.readBuffer))), nil
	})
}

// readString returns complete UTF-8 code points within the caller's byte limit.
func (lob *lob) readString(ctx context.Context, maxBytes int) (string, error) {
	if maxBytes <= 0 {
		return "", common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "read", "CLOB/NCLOB", "maxBytes must be positive")
	}
	chunk, err := lob.readTextChunk(ctx, maxBytes)
	return string(chunk), err
}

// readTextChunk leaves the buffer untouched when the next rune does not fit
// or a preceding byte read stopped inside a UTF-8 code point.
func (lob *lob) readTextChunk(ctx context.Context, maxBytes int) ([]byte, error) {
	return runOperationWithResult(ctx, lob, func() ([]byte, error) {
		if lob.kind != internallob.CLOB && lob.kind != internallob.NCLOB {
			return nil, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "text read requires CLOB or NCLOB")
		}
		if err := lob.refillReadBuffer(ctx); err != nil {
			return nil, err
		}
		if err := lob.checkTextBoundary("read"); err != nil {
			return nil, err
		}

		end := completeUTF8PrefixLen(lob.readBuffer, maxBytes)
		if end == 0 {
			return nil, io.ErrShortBuffer
		}
		if !utf8.Valid(lob.readBuffer[:end]) {
			return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "read", "CLOB/NCLOB", "invalid UTF-8 payload")
		}
		return lob.takeReadBuffer(end), nil
	})
}

// refillReadBuffer fetches more data when the read buffer is empty.
// Oracle advances by logical units. The caller can consume the resulting
// bytes across several smaller reads before we need another server call.
func (lob *lob) refillReadBuffer(ctx context.Context) error {
	if len(lob.readBuffer) != 0 {
		return nil
	}
	amount := internallob.ReadAmount(lob.kind, lob.nextReadOffset, lob.length)
	if amount == 0 {
		return io.EOF
	}
	data, logical, err := lob.handle.Read(ctx, lob.nextReadOffset, amount)
	if err != nil {
		return err
	}
	if len(data) == 0 || logical == 0 {
		return io.ErrUnexpectedEOF
	}
	lob.nextReadOffset += logical
	lob.readBuffer = data
	return nil
}

// takeReadBuffer consumes n bytes from the current fetch. Return a read-only
// view with its capacity limited so a writer cannot reslice into unread data.
func (lob *lob) takeReadBuffer(n int) []byte {
	chunk := lob.readBuffer[:n:n]
	lob.readBuffer = lob.readBuffer[n:]
	if len(lob.readBuffer) == 0 {
		lob.readBuffer = nil
	}
	return chunk
}

// checkTextBoundary requires the cursor to be at a UTF-8 code point boundary.
func (lob *lob) checkTextBoundary(operation string) error {
	if lob.kind != internallob.BLOB && len(lob.readBuffer) != 0 && !utf8.RuneStart(lob.readBuffer[0]) {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, operation, "CLOB/NCLOB", "byte cursor is inside a UTF-8 code point")
	}
	return nil
}

// currentOffset subtracts the unread portion of the last fetch. Write and
// Trim use the position the application reached, even after prefetch.
func (lob *lob) currentOffset(operation string) (uint64, error) {
	if err := lob.checkTextBoundary(operation); err != nil {
		return 0, err
	}
	unread := lob.logicalLength(lob.readBuffer)
	if unread >= lob.nextReadOffset {
		return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, operation, "LOB", "buffered data exceeds fetched LOB length")
	}
	return lob.nextReadOffset - unread, nil
}

// -----------------------------------------------------------------------------
// Writes
// -----------------------------------------------------------------------------

// writeChunks writes from the current position under the connection lock.
// The caller sees byte counts even when Oracle reports UTF-16 units.
func (lob *lob) writeChunks(ctx context.Context, data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	// Reject malformed text before any earlier chunk can reach Oracle.
	if lob.kind != internallob.BLOB && !utf8.Valid(data) {
		return 0, common.NewOracleError(oracleErrors.InvalidLobInput, nil, "invalid UTF-8")
	}
	offset, err := lob.currentOffset("write")
	if err != nil {
		return 0, err
	}

	written := 0
	for written < len(data) {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		remaining := data[written:]
		n := min(len(remaining), internallob.DefaultBlobLobChunkBytes)
		if lob.kind != internallob.BLOB {
			// A multibyte character at the boundary belongs to the next chunk.
			n = completeUTF8PrefixLen(remaining, n)
		}
		chunk := remaining[:n]
		units, err := lob.handle.Write(ctx, offset, chunk)
		if err != nil {
			return written, err
		}
		expected := lob.logicalLength(chunk)
		if units == 0 || units > expected {
			return written, io.ErrShortWrite
		}

		// Once Oracle accepts a write, prefetched bytes may be stale. Advance
		// only by the units acknowledged, including on a short write.
		offset += units
		lob.nextReadOffset = offset
		lob.readBuffer = nil
		lob.length = max(lob.length, offset-1)
		if units < expected {
			accepted := int(units)
			if lob.kind != internallob.BLOB {
				accepted = utf8BytesForLogicalPrefix(chunk, units)
			}
			return written + accepted, io.ErrShortWrite
		}
		written += n
	}
	return written, nil
}

// -----------------------------------------------------------------------------
// Byte and UTF-16 unit counts
// -----------------------------------------------------------------------------

// logicalLength counts BLOB bytes or UTF-16 code units for Oracle offsets.
func (lob *lob) logicalLength(data []byte) uint64 {
	if lob.kind == internallob.BLOB {
		return uint64(len(data))
	}

	var length uint64
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		data = data[size:]
		length += uint64(utf16.RuneLen(r))
	}
	return length
}

// utf8BytesForLogicalPrefix counts bytes acknowledged by a short text write.
// A supplementary rune fits only if both of its UTF-16 units were accepted.
func utf8BytesForLogicalPrefix(data []byte, logical uint64) int {
	offset := 0
	for offset < len(data) {
		r, size := utf8.DecodeRune(data[offset:])
		units := uint64(utf16.RuneLen(r))
		if units > logical {
			break
		}
		logical -= units
		offset += size
	}
	return offset
}

// completeUTF8PrefixLen returns the length of the longest prefix within
// maxBytes that ends at a code point boundary. data starts at a boundary.
func completeUTF8PrefixLen(data []byte, maxBytes int) int {
	end := min(maxBytes, len(data))
	for end > 0 && end < len(data) && !utf8.RuneStart(data[end]) {
		end--
	}
	return end
}

// -----------------------------------------------------------------------------
// In-memory reads
// -----------------------------------------------------------------------------

// readAllBytes copies the remaining bytes into caller-owned storage. An empty
// BLOB returns a nil slice. The caller translates the terminal EOF to success.
func (blob *Blob) readAllBytes(ctx context.Context, maxBytes int) ([]byte, error) {
	var result []byte
	for len(result) < maxBytes {
		// Take the available prefix in one copy. Server reads remain bounded
		// by refillReadBuffer even when the in-memory limit is much larger.
		chunk, err := blob.readByteChunk(ctx, maxBytes-len(result))
		if err != nil {
			return result, err
		}
		result = append(result, chunk...)
	}

	// The limit is inclusive. Check for more data without consuming it.
	err := blob.runOperation(ctx, func() error { return blob.refillReadBuffer(ctx) })
	if err == nil {
		err = common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "read", "BLOB", "in-memory size limit exceeded")
	}
	return result, err
}

// readAllText uses the same UTF-8 and cursor checks as ReadString without
// allocating an intermediate string for each chunk.
func (lob *lob) readAllText(ctx context.Context) (string, error) {
	var output strings.Builder
	for {
		chunk, err := lob.readTextChunk(ctx, internallob.DefaultBlobLobChunkBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = nil
			}
			return output.String(), err
		}
		output.Write(chunk)
	}
}
