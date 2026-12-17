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
	"math"
	"slices"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// columnPayload holds raw wire bytes or an already constructed value (for example
// driver.Rows), with its optional LOB metadata. Non-LOB byte payloads still use the
// type decoder; constructed values pass through unchanged. Handlers normalize NULL to nil.
type columnPayload struct {
	data any               // Raw B1Array bytes or a constructed value; nil represents SQL NULL.
	lob  *lobColumnContext // Optional LOB metadata.
}

/*
clone copies a column payload for row buffering or BVC carry.

Description:

	Copies raw B1Array and LOB locator bytes into independent buffers while retaining
	the identity of constructed values such as cursor rows. The LOB context is copied
	so its locator does not refer to the RXD message buffer.

Returns:
  - columnPayload: A payload with detached raw and locator bytes and shared constructed values.
*/
func (p columnPayload) clone() columnPayload {
	if data, ok := p.data.(driverCommon.B1Array); ok {
		p.data = slices.Clone(data)
	}
	if p.lob != nil {
		lob := *p.lob
		lob.LobLocator = append(driverCommon.B1Array(nil), lob.LobLocator...)
		p.lob = &lob
	}
	return p
}

// columnUnwrapContext supplies the column metadata, session character sets,
// and PL/SQL mode needed to decode one RXD column.
type columnUnwrapContext struct {
	column       columnContext    // Metadata for the column being unwrapped.
	index        int              // Zero-based column position used in diagnostics.
	sessCharSet  driverCommon.UB2 // Session database character set used when the LOB omits its charset ID.
	sessNCharSet driverCommon.UB2 // Session national character set used for the NCLOB charset fallback.
	isPlSql      bool             // Current RXD operation carries PL/SQL OUT-bind results.
}

/*
columnUnwrapFunc defines the wire reader for one RXD column.

Description:

	Implementations consume exactly one column's wire representation and return its
	raw bytes or constructed value together with optional LOB metadata. They normalize
	SQL NULL data to nil, consume any applicable PL/SQL OUT-bind indicator, and leave
	row storage to the caller.

Parameters:
  - ctx: Request context used while reading from the wire.
  - mar: Marshaller positioned at the beginning of the column payload.
  - unwrapCtx: Column metadata and position, session character sets, and PL/SQL mode.

Returns:
  - columnPayload: Column data and optional LOB metadata on success.
  - error: Non-nil if the column cannot be unwrapped.

Errors:
  - Implementations propagate or wrap wire-reading errors and return an empty payload.
*/
type columnUnwrapFunc func(context.Context, driverCommon.Marshaller, columnUnwrapContext) (columnPayload, error)

// consumePlSqlOutBindIndicator consumes the generic indicator after a PL/SQL OUT bind.
func consumePlSqlOutBindIndicator(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext, payload columnPayload) (columnPayload, error) {
	if !unwrapCtx.isPlSql || !unwrapCtx.column.isOutBind {
		return payload, nil
	}
	if _, err := mar.UnmarshalSB2(ctx); err != nil {
		common.Odl.Error("consumePlSqlOutBindIndicator: failed to read PL/SQL OUT-bind indicator",
			"error", err, "stage", "plsql-out-bind-indicator", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	return payload, nil
}

// unwrapRefCursorColumn decodes a REF CURSOR using the protocol-specific DCB
// supplied by its registered versioned unwrap handler.
func unwrapRefCursorColumn(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext, dcb *tTIdcb) (columnPayload, error) {
	if err := dcb.unmarshalFromRefCursor(ctx, mar); err != nil {
		return columnPayload{}, err
	}
	cursorID, err := mar.UnmarshalUB4(ctx)
	if err != nil {
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if dcb.numUDS == 0 {
		if cursorID != 0 {
			return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, nil, TTCMsgTypeDescription[TTIRXD])
		}
		return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, columnPayload{})
	}
	if cursorID == 0 {
		return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, columnPayload{})
	}
	columns, err := dcb.getColumnContexts()
	if err != nil {
		return columnPayload{}, err
	}
	return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, columnPayload{data: newRefCursorRows(driverCommon.SB4(cursorID), columns)})
}

// unwrapRefCursorColumn12 decodes REF CURSOR metadata for TTC versions 12-16.
func unwrapRefCursorColumn12(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	return unwrapRefCursorColumn(ctx, mar, unwrapCtx, newTTIdcb().(*tTIdcb))
}

// unwrapRefCursorColumn17 decodes REF CURSOR metadata for TTC versions 17-19.
func unwrapRefCursorColumn17(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	return unwrapRefCursorColumn(ctx, mar, unwrapCtx, newTTIdcb17().(*tTIdcb))
}

// unwrapRefCursorColumn20 decodes REF CURSOR metadata for TTC versions 20-23.
func unwrapRefCursorColumn20(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	return unwrapRefCursorColumn(ctx, mar, unwrapCtx, newTTIdcb20().(*tTIdcb))
}

// unwrapRefCursorColumn24 decodes REF CURSOR metadata for TTC version 24 and later.
func unwrapRefCursorColumn24(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	return unwrapRefCursorColumn(ctx, mar, unwrapCtx, newTTIdcb24().(*tTIdcb))
}

/*
unwrapCLRColumn reads a column encoded using TTC CLR framing.

Description:

	Reads the length-prefixed bytes and normalizes an empty value to SQL NULL.
	The payload contains no LOB metadata. Conversion of non-NULL bytes to a Go
	value remains the responsibility of the datatype decoder.

Parameters:
  - ctx: Request context used while reading from the wire.
  - mar: Marshaller positioned at the column's CLR length indicator.
  - unwrapCtx: Column position and PL/SQL OUT-bind status.

Returns:
  - columnPayload: Raw bytes, or nil data for SQL NULL, without LOB metadata.
  - error: Non-nil if the CLR value or a required OUT-bind indicator cannot be read.

Errors:
  - Returns FailUnmarshal with the underlying read error.
*/
func unwrapCLRColumn(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	var payload columnPayload

	colData, length, err := mar.UnmarshalCLRColumnData(ctx)
	if err != nil {
		common.Odl.Warn("Failed to unwrap column data column", "index", unwrapCtx.index, "error", err)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	common.Odl.Fine("RXD Unwrap: column data decoded",
		"col", unwrapCtx.index,
		"length", length,
		"data", colData)
	payload = byteColumnPayload(colData)
	return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, payload)
}

/*
unwrapVectorColumn reads the prefetched VECTOR envelope.

Description:

	Reads the locator length, prefetch metadata, complete VECTOR bytes, and the
	trailing locator. The fixed VECTOR prefetch size covers every supported dense
	VECTOR, so the locator is consumed only to keep the RXD stream aligned.

Parameters:
  - ctx: Request context used while reading from the wire.
  - mar: Marshaller positioned at the VECTOR locator length.
  - unwrapCtx: Column position for diagnostics.

Returns:
  - columnPayload: Complete raw VECTOR envelope, or nil data for SQL NULL.
  - error: Non-nil if the envelope cannot be read or is incomplete.

Errors:
  - Returns FailUnmarshal when a VECTOR envelope field is invalid or cannot be read.
*/
func unwrapVectorColumn(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	logger := common.OdlT("unwrapVectorColumn")
	locatorLength, err := mar.UnmarshalUB4(ctx)
	if err != nil {
		logger.Error("failed to read locator length", "error", err, "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if locatorLength == 0 {
		logger.Debug("NULL VECTOR column", "index", unwrapCtx.index)
		return columnPayload{}, nil
	}

	totalLen, err := mar.UnmarshalUB8(ctx)
	if err != nil {
		logger.Error("failed to read prefetch length", "error", err, "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if _, err = mar.UnmarshalUB4(ctx); err != nil {
		logger.Error("failed to read prefetch chunk size", "error", err, "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}

	prefetchedData, prefetchedLength, err := mar.UnmarshalCLRColumnData(ctx)
	if err != nil {
		logger.Error("failed to read prefetched data", "error", err, "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if _, _, err = mar.UnmarshalCLRColumnData(ctx); err != nil {
		logger.Error("failed to read locator", "error", err, "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if totalLen > driverCommon.UB8(math.MaxInt) || prefetchedLength != int(totalLen) {
		logger.Error("incomplete prefetch", "prefetchedBytes", prefetchedLength, "totalBytes", totalLen, "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, nil, TTCMsgTypeDescription[TTIRXD])
	}

	logger.Debug("fully prefetched payload", "totalBytes", totalLen)
	return byteColumnPayload(prefetchedData), nil
}

/*
unwrapClobColumn reads a CLOB or NCLOB column.

Description:

	Reads the locator byte length, logical LOB length, chunk size, optional
	character set fields and prefetched data, and locator. At zero prefetch,
	the column description supplies the character set form and ID. A zero
	locator byte length returns NULL data without reading the remaining LOB fields.

Parameters:
  - ctx: Request context used while reading from the wire.
  - mar: Marshaller positioned at the text LOB locator length field.
  - unwrapCtx: Column position, LOB prefetch mode, PL/SQL OUT-bind status,
    and character set information from the column and session.

Returns:
  - columnPayload: LOB metadata and prefetched bytes. Data is nil for SQL NULL
    and a non-nil empty slice for a non-NULL LOB without a prefetched prefix.
  - error: Non-nil if a required LOB field or OUT-bind indicator cannot be read.

Errors:
  - Returns FailUnmarshal with the underlying read error and an empty payload.
*/
func unwrapClobColumn(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	// Read the locator byte length.
	lob := &lobColumnContext{}
	var err error
	if lob.LocatorByteLength, err = mar.UnmarshalUB4(ctx); err != nil {
		common.Odl.Error("unwrapClobColumn: failed to read LOB locator length",
			"error", err, "stage", "locator-byte-length", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if lob.LocatorByteLength == 0 {
		return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, columnPayload{lob: lob})
	}

	// The length and chunk size are present even for metadata-only prefetch.
	if lob.TotalLobLength, err = mar.UnmarshalUB8(ctx); err != nil {
		common.Odl.Error("unwrapClobColumn: failed to read total LOB length",
			"error", err, "stage", "total-lob-length", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	// prefetched chunk size
	if lob.PrefetchChunkSize, err = mar.UnmarshalUB4(ctx); err != nil {
		common.Odl.Error("unwrapClobColumn: failed to read prefetch chunk size",
			"error", err, "stage", "prefetch-chunk-size", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	// At zero prefetch, use the column description to distinguish CLOB from NCLOB.
	if unwrapCtx.column.lobMetadataOnly {
		lob.CharsetForm = driverCommon.UB1(unwrapCtx.column.CharsetForm)
		lob.CharsetID = driverCommon.UB2(unwrapCtx.column.CharsetID)
	} else {
		dbVaryFlag, err := mar.UnmarshalUB1(ctx)
		if err != nil {
			common.Odl.Error("unwrapClobColumn: failed to read dbVary flag",
				"error", err, "stage", "db-vary", "index", unwrapCtx.index)
			return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
		}
		if dbVaryFlag == 1 {
			if lob.CharsetID, err = mar.UnmarshalUB2(ctx); err != nil {
				common.Odl.Error("unwrapClobColumn: failed to read charset ID",
					"error", err, "stage", "charset-id", "index", unwrapCtx.index)
				return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
			}
		}

		if lob.CharsetForm, err = mar.UnmarshalUB1(ctx); err != nil {
			common.Odl.Error("unwrapClobColumn: failed to read charset form",
				"error", err, "stage", "charset-form", "index", unwrapCtx.index)
			return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
		}
	}
	// Fall back to the session character set if the ID is missing.
	if lob.CharsetID == 0 {
		if lob.CharsetForm == FormNChar {
			lob.CharsetID = unwrapCtx.sessNCharSet
		} else {
			lob.CharsetID = unwrapCtx.sessCharSet
		}
	}

	return unwrapLOBPrefixAndLocator(ctx, mar, unwrapCtx, lob)
}

/*
unwrapBlobColumn reads a BLOB column.

Description:

	Reads the locator byte length, logical LOB length, chunk size, optional
	prefetched data, and locator. A zero locator byte length returns NULL data
	without reading the remaining LOB fields.

Parameters:
  - ctx: Request context used while reading from the wire.
  - mar: Marshaller positioned at the binary LOB locator length field.
  - unwrapCtx: Column position, LOB prefetch mode, and PL/SQL OUT-bind status.

Returns:
  - columnPayload: LOB metadata and prefetched bytes. Data is nil for SQL NULL
    and a non-nil empty slice for a non-NULL LOB without a prefetched prefix.
  - error: Non-nil if a required LOB field or OUT-bind indicator cannot be read.

Errors:
  - Returns FailUnmarshal with the underlying read error and an empty payload.
*/
func unwrapBlobColumn(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	// Read the locator byte length.
	lob := &lobColumnContext{}
	var err error
	if lob.LocatorByteLength, err = mar.UnmarshalUB4(ctx); err != nil {
		common.Odl.Error("unwrapBlobColumn: failed to read LOB locator length",
			"error", err, "stage", "locator-byte-length", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if lob.LocatorByteLength == 0 {
		return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, columnPayload{lob: lob})
	}

	// The length and chunk size are present even for metadata-only prefetch.
	if lob.TotalLobLength, err = mar.UnmarshalUB8(ctx); err != nil {
		common.Odl.Error("unwrapBlobColumn: failed to read total LOB length",
			"error", err, "stage", "total-lob-length", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	// prefetched chunk size
	if lob.PrefetchChunkSize, err = mar.UnmarshalUB4(ctx); err != nil {
		common.Odl.Error("unwrapBlobColumn: failed to read prefetch chunk size",
			"error", err, "stage", "prefetch-chunk-size", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}

	return unwrapLOBPrefixAndLocator(ctx, mar, unwrapCtx, lob)
}

// unwrapLOBPrefixAndLocator reads the optional data prefix, the locator,
// and any required PL/SQL OUT-bind indicator.
// At zero prefetch, the locator follows the chunk size without an empty data CLR.
func unwrapLOBPrefixAndLocator(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext, lob *lobColumnContext) (columnPayload, error) {
	var prefix driverCommon.B1Array
	var err error
	if !unwrapCtx.column.lobMetadataOnly {
		prefix, _, err = mar.UnmarshalCLRColumnData(ctx)
		if err != nil {
			common.Odl.Error("failed to read prefetched column data",
				"error", err, "stage", "prefetched-data", "index", unwrapCtx.index)
			return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
		}
		common.Odl.Fine("RXD Unwrap: column data decoded", "col", unwrapCtx.index, "length", len(prefix), "data", prefix)
	}
	if lob.LobLocator, _, err = mar.UnmarshalCLRColumnData(ctx); err != nil {
		common.Odl.Error("failed to read LOB locator",
			"error", err, "stage", "lob-locator", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	payload := lobColumnPayload(prefix)
	payload.lob = lob
	return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, payload)
}

/*
unwrapJSONColumn reads a prefetched OSON payload and its LOB metadata.

Description:

	Reads the LOB length, prefetch metadata, OSON bytes, and locator independently
	of the BLOB reader. A zero LOB length returns NULL data with its LOB context.
	For PL/SQL OUT binds, the generic indicator follows the JSON fields.

Parameters:
  - ctx: Request context used while reading from the wire.
  - mar: Marshaller positioned at the JSON LOB length field.
  - unwrapCtx: Column position and PL/SQL OUT-bind status.

Returns:
  - columnPayload: Prefetched JSON bytes and LOB metadata, or nil data for SQL NULL.
  - error: Non-nil if a required JSON field or OUT-bind indicator cannot be read.

Errors:
  - Returns FailUnmarshal with the underlying read error and an empty payload.
*/
func unwrapJSONColumn(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	var payload columnPayload
	lob := &lobColumnContext{}
	var err error

	if lob.LobLength, err = mar.UnmarshalUB4(ctx); err != nil {
		common.Odl.Error("unwrapJSONColumn: failed to read LOB length",
			"error", err, "stage", "lob-length", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if lob.LobLength == 0 {
		payload.lob = lob
		return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, payload)
	}

	if lob.PrefetchLength, err = mar.UnmarshalUB8(ctx); err != nil {
		common.Odl.Error("unwrapJSONColumn: failed to read prefetch length",
			"error", err, "stage", "prefetch-length", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if lob.PrefetchChunkSize, err = mar.UnmarshalUB4(ctx); err != nil {
		common.Odl.Error("unwrapJSONColumn: failed to read prefetch chunk size",
			"error", err, "stage", "prefetch-chunk-size", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}

	colData, length, err := mar.UnmarshalCLRColumnData(ctx)
	if err != nil {
		common.Odl.Error("unwrapJSONColumn: failed to read prefetched column data",
			"error", err, "stage", "prefetched-data", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	common.Odl.Fine("RXD Unwrap: JSON column data decoded",
		"col", unwrapCtx.index,
		"length", length,
		"data", colData)
	payload = byteColumnPayload(colData)

	if lob.LobLocator, _, err = mar.UnmarshalCLRColumnData(ctx); err != nil {
		common.Odl.Error("unwrapJSONColumn: failed to read LOB locator",
			"error", err, "stage", "lob-locator", "index", unwrapCtx.index)
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}

	payload.lob = lob
	return consumePlSqlOutBindIndicator(ctx, mar, unwrapCtx, payload)
}

/*
byteColumnPayload wraps raw column bytes and normalizes SQL NULL.

Description:

	Returns an empty payload for nil or zero-length input. Non-empty bytes are
	retained without copying and carry no LOB metadata. Call clone when an
	independent byte buffer is required for row storage or BVC carry.

Parameters:
  - data: Raw bytes extracted from the column's wire representation.

Returns:
  - columnPayload: Raw bytes for non-empty input, or nil data for SQL NULL.
*/
func byteColumnPayload(data driverCommon.B1Array) columnPayload {
	if len(data) == 0 {
		return columnPayload{}
	}
	return columnPayload{data: data}
}

// lobColumnPayload wraps the prefetched bytes of a non-NULL LOB.
//
// Parameters:
//   - data: Prefetched LOB bytes. A nil slice represents zero prefetched bytes.
//
// Returns:
//   - columnPayload: A payload containing data, with nil input represented by
//     a non-nil empty B1Array.
func lobColumnPayload(data driverCommon.B1Array) columnPayload {
	if data == nil {
		data = driverCommon.B1Array{}
	}
	return columnPayload{data: data}
}

// unwrapLongColumn reads a LONG or LONG RAW value in CLR format and consumes
// the trailing fields for a SQL result row or a PL/SQL OUT bind.
func unwrapLongColumn(ctx context.Context, mar driverCommon.Marshaller, unwrapCtx columnUnwrapContext) (columnPayload, error) {
	data, _, err := mar.UnmarshalCLRColumnData(ctx)
	if err != nil {
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}

	if unwrapCtx.isPlSql && unwrapCtx.column.isOutBind {
		if len(data) == 0 {
			// A NULL LONG OUT value has an SB2 indicator followed by a UB4 return code.
			if _, err := mar.UnmarshalSB2(ctx); err != nil {
				return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
			}
			if _, err := mar.UnmarshalUB4(ctx); err != nil {
				return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
			}
			return columnPayload{}, nil
		}

		// A non-NULL PL/SQL LONG OUT value has one trailing UB2 before the
		// next TTC message. Reading a second one consumes that message header.
		if _, err := mar.UnmarshalUB2(ctx); err != nil {
			return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
		}
		return byteColumnPayload(data), nil
	}

	// LONG/LONG RAW carry two trailing SB2 fields after the CLR value, including
	// NULL and short values. They are not part of the value payload.
	if _, err := mar.UnmarshalSB2(ctx); err != nil {
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	if _, err := mar.UnmarshalSB2(ctx); err != nil {
		return columnPayload{}, common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[TTIRXD])
	}
	return byteColumnPayload(data), nil
}
