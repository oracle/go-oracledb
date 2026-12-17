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

package ttc

import (
	"context"
	"io"
	"math"
	"slices"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// streamedLob owns a query column until a scanner reads and closes it or
// transfers its locator to a typed LOB in the same LOB session.
// Scanners use the stream sequentially while its Rows remain open.
type streamedLob struct {
	owner   *ttcRows
	session *lobSession
	// temporary identifies the buffered column whose handle Rows still owns.
	temporary *lobColumnContext
	kind      internallob.Kind

	// The locator offset points past the buffered data. A nil locator means
	// the stream was closed or transferred to a typed LOB.
	locator     *locator
	totalLength driverCommon.UB8 // BLOB bytes or UTF-16 units from the row
	pending     []byte           // unread BLOB bytes or UTF-8 text

	// A text prefix can end halfway through a supplementary character.
	pendingHighSurrogate uint16
	invalidated          bool
}

// Only the internal scanners receive the stream. Rows.Next returns a row
// value that keeps these cross-package methods private to the driver.
var _ internallob.LOBSource = (*streamedLob)(nil)

// newStreamedLob decodes the prefetched portion of a non-NULL LOB without
// contacting Oracle. Rows has already validated the locator and copied the
// prefix out of the protocol buffer.
func newStreamedLob(owner *ttcRows, dtype DtyType, prefix driverCommon.B1Array, metadata *lobColumnContext) (*streamedLob, error) {
	// The stream owns its offset and shares the read-only row bytes.
	// readMore takes a snapshot before TTC can change them.
	loc := newLocator(metadata.LobLocator, 1)
	var temporary *lobColumnContext
	if loc.ownership() != lobPersistent {
		if owner.temporaryLOBs[metadata] == nil {
			return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "unowned LOB")
		}
		temporary = metadata
	}
	lob := &streamedLob{
		owner:       owner,
		kind:        metadata.kind(dtype),
		session:     owner.shelf.getLobSession(),
		locator:     loc,
		temporary:   temporary,
		totalLength: metadata.TotalLobLength,
	}
	var units driverCommon.UB8
	switch dtype {
	case DtyBlob:
		// The row's binary prefix can be read directly without another copy.
		lob.pending = prefix
		units = driverCommon.UB8(len(prefix))
	case DtyClob:
		var err error
		lob.pending, units, lob.pendingHighSurrogate, err = lob.session.decodeTextPrefix(lob.kind, loc, prefix)
		if err != nil {
			return nil, err
		}
	default:
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "unsupported type")
	}

	if units > lob.totalLength {
		return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "decode", "lob", "inline prefix exceeds declared length")
	}
	if loc.isQuasiLocator() && units != lob.totalLength {
		return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "decode", "lob", "incomplete quasi locator data")
	}
	if lob.pendingHighSurrogate != 0 && units == lob.totalLength {
		return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "decode", "clob", "invalid UTF-16 surrogate pair")
	}
	loc.offset += units
	return lob, nil
}

// KindAndLength reads immutable row metadata. Only a BLOB's length is
// also its byte count in the destination buffer.
func (lob *streamedLob) KindAndLength() (internallob.Kind, uint64) {
	return lob.kind, uint64(lob.totalLength)
}

// TakeLocator transfers the locator and unread data to a typed LOB. A value
// LOB must finish reading before the cursor closes. A failed transfer leaves
// cleanup with Rows.
func (lob *streamedLob) TakeLocator(kind internallob.Kind, session internallob.LOBSession) (internallob.QueryLocator, error) {
	ctx, err := lob.queryContext()
	if err != nil {
		return internallob.QueryLocator{}, err
	}
	if kind != lob.kind {
		return internallob.QueryLocator{}, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "kind mismatch")
	}
	if session != lob.session {
		return internallob.QueryLocator{}, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "wrong connection")
	}

	var handle *lobHandle
	if lob.temporary != nil {
		// Move the existing owner. A failed scan leaves the row responsible
		// for it, and a successful scan does not increment the count twice.
		rows := lob.owner
		handle = rows.temporaryLOBs[lob.temporary]
		if handle.valueMetadata != nil && lob.locator.offset <= lob.totalLength {
			if err := lob.bufferValue(ctx); err != nil {
				return internallob.QueryLocator{}, err
			}
			// The query may have been canceled while buffering the value.
			if _, err := rows.lobContext(lob.session); err != nil {
				return internallob.QueryLocator{}, err
			}
		}
		if !handle.updateLocator(lob.locator) {
			return internallob.QueryLocator{}, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "session ended")
		}
		delete(rows.temporaryLOBs, lob.temporary)
	} else {
		handle, err = lob.session.registerLOBHandle(kind, lob.locator, false)
		if err != nil {
			return internallob.QueryLocator{}, err
		}
	}
	offset := lob.locator.offset
	if lob.pendingHighSurrogate != 0 {
		// The typed reader receives complete UTF-8 characters. Start its next
		// read at the high surrogate so it can fetch the whole pair.
		offset--
	}
	result := internallob.QueryLocator{
		Handle:  handle,
		Length:  uint64(lob.totalLength),
		Pending: lob.pending,
		Offset:  uint64(offset),
	}
	lob.release()
	return result, nil
}

// bufferValue preserves a partially prefetched value-based LOB for
// reads after Rows.Close. Apply the same byte limit as Text and Bytes scans.
func (lob *streamedLob) bufferValue(ctx context.Context) error {
	if lob.totalLength > math.MaxInt32 {
		return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", "LOB", "value exceeds MaxInt32")
	}
	// Appending must not overwrite another column in the row buffer.
	lob.pending = slices.Clip(lob.pending)
	for lob.locator.offset <= lob.totalLength {
		data, err := lob.readMore(ctx)
		if err != nil {
			return err
		}
		if len(data) > math.MaxInt32-len(lob.pending) {
			lob.invalidate()
			return common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "scan", "LOB", "value exceeds MaxInt32")
		}
		lob.pending = append(lob.pending, data...)
	}
	return nil
}

// Read serves buffered bytes first. A fully prefetched column needs no TTC
// requests, including the read that reports EOF.
func (lob *streamedLob) Read(dst []byte) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	ctx, err := lob.queryContext()
	if err != nil {
		return 0, err
	}
	if len(lob.pending) == 0 {
		data, err := lob.readMore(ctx)
		if err != nil {
			return 0, err
		}
		lob.pending = data
	}
	return lob.copyPending(dst), nil
}

// readMore fetches one bounded chunk using the query context.
func (lob *streamedLob) readMore(ctx context.Context) ([]byte, error) {
	offset := lob.locator.offset
	request := driverCommon.UB8(internallob.ReadAmount(lob.kind, uint64(offset), uint64(lob.totalLength)))
	if request == 0 {
		return nil, io.EOF
	}

	// The reply can update locator bytes before the terminal status arrives.
	// Publish that locator only after a successful read so an Oracle rejection
	// leaves the stream at the same position for a retry.
	readLocator := newLocator(lob.locator.snapshot(), offset)
	payload, units, err := lob.session.read(ctx, lob.kind, readLocator, request, lob.pendingHighSurrogate)
	if err != nil && (!lob.session.Active() || isUnsafeLobRPCError(err)) {
		lob.invalidate()
		lob.owner.invalidateAfterUnsafeLobRPC(lob.session)
		return nil, err
	}

	// The query may have been canceled while Oracle was responding.
	if _, stateErr := lob.queryContext(); stateErr != nil {
		return nil, stateErr
	}
	if err != nil {
		// A complete Oracle rejection leaves the original locator usable.
		// A local decoding failure invalidates only this value.
		if !isTerminalOracleError(err) {
			lob.invalidate()
		}
		return nil, err
	}
	if len(payload) == 0 || units == 0 {
		lob.invalidate()
		return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "read", "LOB", "invalid response")
	}
	// A text read may consume one more unit to complete a surrogate pair.
	// The complete pair must still fit within the length reported by the row.
	maxUnits := request
	if lob.kind != internallob.BLOB {
		maxUnits++
	}
	if units > maxUnits || units > lob.totalLength-offset+1 {
		lob.invalidate()
		return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "read", "lob", "logical amount exceeds request or remaining length")
	}

	readLocator.offset += units
	lob.locator = readLocator
	lob.pendingHighSurrogate = 0
	return payload, nil
}

// copyPending consumes bytes without moving the Oracle offset a second time.
// Release the backing array when the caller has drained the buffer.
func (lob *streamedLob) copyPending(dst []byte) int {
	n := copy(dst, lob.pending)
	lob.pending = lob.pending[n:]
	if len(lob.pending) == 0 {
		lob.pending = nil
	}
	return n
}

// Close releases this stream's temporary ownership after materialization.
// A transferred locator remains usable after the result closes.
func (lob *streamedLob) Close() error {
	if lob.temporary != nil {
		rows := lob.owner
		if handle := rows.temporaryLOBs[lob.temporary]; handle != nil {
			handle.updateLocator(lob.locator)
			_ = handle.Free()
			delete(rows.temporaryLOBs, lob.temporary)
		}
	}
	lob.release()
	return nil
}

// invalidate releases the stream and preserves the invalidation error
// even after a subsequent Close.
func (lob *streamedLob) invalidate() {
	lob.invalidated = true
	lob.release()
}

// release drops the stream's references after close, transfer or invalidation.
func (lob *streamedLob) release() {
	lob.temporary = nil
	lob.locator = nil
	lob.pending = nil
	lob.pendingHighSurrogate = 0
}

// queryContext returns the query context while both Rows and the stream are usable.
// Query or session invalidation takes precedence over a local Close.
func (lob *streamedLob) queryContext() (context.Context, error) {
	if lob.invalidated {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "Rows closed")
	}
	ctx, err := lob.owner.lobContext(lob.session)
	if err != nil {
		lob.invalidate()
		return nil, err
	}
	if lob.locator == nil {
		return nil, common.NewOracleError(oracleErrors.LobValueClosed, nil, "after Close")
	}
	return ctx, nil
}
