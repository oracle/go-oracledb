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
	"encoding/binary"
	"fmt"
	"log/slog"
	"sync"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// clobExecutor orchestrates CLOB operations on top of the shared lobExecutor while capturing
// session-specific charset metadata required for payload conversion.
type clobExecutor struct {
	*lobExecutor
	policy lobCharacterSetPolicy
}

// lobCharacterSetPolicy holds negotiated character sets used solely to select
// CLOB and NCLOB payload encodings. It does not affect Oracle LOB offsets or
// amounts, which always use UCS-2 units.
type lobCharacterSetPolicy struct {
	driverCS driverCommon.UB2
	ncharCS  driverCommon.UB2
}

// bytesPerUTF16CodeUnit is the number of bytes consumed by a UTF-16 code unit.
const bytesPerUTF16CodeUnit = 2

// clobWriteBufferSize fits a full public write chunk. ASCII expands to two
// bytes per UTF-8 input byte, which is the largest UTF-16 output for that chunk.
const clobWriteBufferSize = bytesPerUTF16CodeUnit * internallob.DefaultBlobLobChunkBytes

// clobWriteBuffers reuses wire storage across CLOB and NCLOB write requests.
var clobWriteBuffers = sync.Pool{New: func() any { return new([clobWriteBufferSize]byte) }}

// boundedClobReadAmount converts a public refill request to a safe CLOB
// character request.
//
// Parameters:
//   - requested: requested refill capacity in UTF-16 code units.
//
// Returns:
//   - driverCommon.UB8: character amount capped at the driver's CLOB read
//     limit. A supplementary code point can require four bytes in both TTC
//     UTF-16 and returned UTF-8.
func boundedClobReadAmount(requested driverCommon.UB8) driverCommon.UB8 {
	maximum := driverCommon.UB8(internallob.DefaultCharacterLobChunkChars)
	if requested > maximum {
		return maximum
	}
	return requested
}

// newClobExecutor wires a clobExecutor with the default base executor. The
// message shelf and negotiated session context are injected after construction
// through ShelfUser and SessionContextUser.
//
// Returns:
//   - *clobExecutor: executor backed by the shared lobExecutor.
func newClobExecutor() *clobExecutor {
	return &clobExecutor{lobExecutor: newLobExecutor()}
}

// SetSessionContext configures the character sets used to decode CLOB and
// NCLOB payloads.
//
// Parameters:
//   - sessionCtx: negotiated session metadata containing the database and national character sets.
func (c *clobExecutor) SetSessionContext(sessionCtx *driverCommon.SessionContext) {
	c.policy = lobCharacterSetPolicy{
		driverCS: sessionCtx.DriverCharacterSet(),
		ncharCS:  sessionCtx.SessionNCharCharacterSet(),
	}
}

// open invokes the shared open helper with the supplied locator and mode, ensuring the mode is
// correctly translated to the expected lobMarshalingMode for the base executor.
//
// Parameters:
//   - ctx: request-scoped context for cancellation and deadlines.
//   - locator: locator to open on the server.
//   - mode: desired LOB open mode (read/write or read-only).
//
// Returns:
//   - bool: true when the locator was opened by the server, false when already open.
//
// Errors:
//   - Returns UnsupportedLobOperation when attempting to open with BFILE-only read mode.
//   - Propagates failures from the underlying lobExecutor open call.
func (c *clobExecutor) open(ctx context.Context, lobLocator *locator, mode lobOpenMode) (bool, error) {
	if mode == bfileOpenModeReadOnly {
		err := common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "BFILE open")
		common.Odl.Error("clobExecutor.open: invalid open mode", "mode", mode, "error", err)
		return false, err
	}

	return c.lobExecutor.open(ctx, lobLocator, mode)
}

// createTemporaryLob provisions a temporary CLOB/NCLOB locator
//
// Parameters:
//   - ctx: request-scoped context for cancellation and deadlines.
//   - cache: specifies if LOB should be read into buffer cache or not.
//   - duration: duration hint for the temporary LOB lifecycle.
//   - formOfUse: character form (char vs nchar) requested by the caller.
//
// Returns:
//   - driverCommon.B1Array: locator representing the newly created temporary LOB.
//   - error: nil on success.
//
// Errors:
//   - Propagates execution errors from the underlying lobExecutor.
//
// Note:
//   - Temporary CLOBs are always created first and then assigned to table columns, at which point
//     the database promotes them to persistent LOBs.
func (c *clobExecutor) createTemporaryLob(ctx context.Context, cache bool, duration driverCommon.UB4, formOfUse driverCommon.UB2) (driverCommon.B1Array, error) {
	tempSize := kolllTempWithSignature

	// FormChar LOBs use the driver's configured database-character-set policy. The
	// current supported and validated profile is AL32UTF8.
	charsetID := c.policy.driverCS
	if formOfUse != FormChar {
		// FormNChar LOBs use the configured national-character-set policy. The
		// current supported and validated profile is AL16UTF16.
		charsetID = c.policy.ncharCS
	}

	def := newLobDefinitionForTemporaryCreate(tempSize, formOfUse, driverCommon.UB8(DtyClob), duration, cache, charsetID)

	if common.Odl.Enabled(ctx, slog.LevelDebug) {
		common.Odl.Debug(
			"clobExecutor.createTemporaryLob: before execute",
			"cache", cache,
			"duration", duration,
			"formOfUse", formOfUse,
			"tempSize", tempSize,
			"destinationLength", def.destinationLength,
			"lobAmt", def.lobAmt,
			"charsetID", def.charsetID,
			"lobscn", def.lobscn,
			"lobscnl", def.lobscnl,
			"nullO2U", def.nullO2U,
			"operation", def.operation,
		)
	}

	if err := c.lobExecutor.execute(ctx, def); err != nil {
		common.Odl.Error("clobExecutor.createTemporaryLob: execute failed",
			"error", err,
			"operation", def.operation,
		)
		return nil, err
	}

	return def.sourceLocator.locatorBytes, nil
}

// write converts CLOB and NCLOB input directly to UTF-16 in the locator's
// byte order, then sends the encoded bytes through the shared LOB executor.
//
// Parameters:
//   - ctx: request-scoped context for cancellation and deadlines.
//   - locator: destination locator to write into.
//   - isNCLOB: indicates whether the locator represents an NCLOB.
//   - inBuffer: UTF-8 bytes to write.
//
// Returns:
//   - driverCommon.UB8: number of UTF-16 code units reported written to the LOB.
//   - error: nil on success.
//
// Errors:
//   - Propagates validation failures from validateLobOperation.
//   - Returns InvalidLOBBuffer for malformed UTF-8.
//   - Propagates execution errors from the underlying lobExecutor.
//
// Assumptions:
//   - Callers hand over locators that are eligible for writes. The defensive guard remains until
//     higher-level APIs enforce capability screening, and surfacing InvalidLOBBuffer early when
//     a read-only or value-based locator bypasses those layers.
func (c *clobExecutor) write(
	ctx context.Context,
	lobLocator *locator,
	isNCLOB bool,
	inBuffer []byte,
) (driverCommon.UB8, error) {
	// validateLobOperation ensures mutating operations honor locator capabilities.
	if err := validateLobOperation(lobLocator, kplobWrite); err != nil {
		common.Odl.Error("clobExecutor.write: validateLobOperation failed",
			"error", err,
		)
		return 0, err
	}

	scratch := clobWriteBuffers.Get().(*[clobWriteBufferSize]byte)
	wire, valid := appendLobUTF16(scratch[:0], inBuffer, lobLocator.isLobCharsetLittleEndian())
	if !valid {
		clobWriteBuffers.Put(scratch)
		lobKind := "CLOB"
		if isNCLOB {
			lobKind = "NCLOB"
		}
		return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "write", lobKind, "invalid UTF-8")
	}

	// Oracle defines CLOB and NCLOB LOB-operation amounts in UCS-2 units,
	// independent of the negotiated character set and payload encoding.
	lobAmt := driverCommon.UB8(len(wire) / bytesPerUTF16CodeUnit)

	def := newLobDefinitionForWriteOperation(lobLocator, lobAmt)

	if common.Odl.Enabled(ctx, slog.LevelDebug) {
		common.Odl.Debug(
			"clobExecutor.write: prepared definition",
			"offset", lobLocator.offset,
			"isNCLOB", isNCLOB,
			"bytesConverted", len(wire),
			"lobAmt", lobAmt,
			"sendLobAmt", true,
		)
	}

	if err := c.lobExecutor.executeWrite(ctx, def, wire); err != nil {
		// A failed flush can leave TTILOBD queued with a reference to wire.
		// Keep that buffer out of the pool so another write cannot overwrite it.
		common.Odl.Error("clobExecutor.write: executeWrite failed",
			"error", err,
			"offset", lobLocator.offset,
			"isNCLOB", isNCLOB,
			"lobAmt", lobAmt,
		)
		return 0, err
	}
	clobWriteBuffers.Put(scratch)

	if common.Odl.Enabled(ctx, slog.LevelDebug) {
		common.Odl.Debug(
			"clobExecutor.write: completed",
			"offset", lobLocator.offset,
			"isNCLOB", isNCLOB,
			"charsWritten", def.lobAmt,
		)
	}

	return def.lobAmt, nil
}

// read fetches a TTC CLOB or NCLOB response and converts it to UTF-8. Oracle
// may split a supplementary character between responses, including between a
// prefetched RXD prefix and the first locator read. This method carries a
// prefix surrogate or performs one extra one-unit read to return only complete
// UTF-8 characters. It may therefore consume one logical unit beyond numUnits.
//
//	CLOB read:
//	  #1 When the database character set is fixed width, LOB data is sent in the network character
//	     set (UTF-8) and converted to UCS2.
//	  #2 When the database character set is variable width, LOB data is sent as a UB2 slice; each
//	     element represents a UCS2 character so no conversion is required.
//
//	NCLOB read:
//	  #1 When the database character set is fixed width, LOB data is sent in the server NCHAR
//	     character set and converted to UCS2.
//	  #2 When the database character set is variable width, LOB data is sent as a UB2 slice; each
//	     element represents a UCS2 character so no conversion is required.
//
// Parameters:
//   - ctx: request-scoped context for cancellation and deadlines.
//   - locator: source locator to read from.
//   - numUnits: maximum Oracle UCS-2/UTF-16 units to read.
//   - isNCLOB: indicates whether the locator represents an NCLOB.
//   - prefixHighSurrogate: high surrogate already consumed from a prefetched
//     prefix, or zero when no carry is pending.
//
// Returns:
//   - []byte: UTF-8 payload decoded from the locator response.
//   - driverCommon.UB8: Oracle logical units consumed, expressed as UTF-16
//     code units for both CLOB and NCLOB. It can be numUnits+1 only when an
//     extra unit was needed to complete a supplementary character.
//   - error: nil on success.
//
// Errors:
//   - Propagates read errors from the underlying lobExecutor.
//   - Propagates decoding errors from decodeReadPayload.
func (c *clobExecutor) read(
	ctx context.Context,
	lobLocator *locator,
	numUnits driverCommon.UB8,
	isNCLOB bool,
	prefixHighSurrogate uint16,
) ([]byte, driverCommon.UB8, error) {
	numUnits = boundedClobReadAmount(numUnits)
	// now see if variable length character set.
	variableWidth := lobLocator.isLobCharsetVariableWidth()
	// Calculate how many bytes we need for the byte buffer:
	bufferSize := getByteBufferSizeForConversion(variableWidth, int(numUnits))
	binaryReadBuffer := make(driverCommon.B1Array, bufferSize)

	common.Odl.Debug(
		"clobExecutor.read: initiating read",
		"offset", lobLocator.offset,
		"numUnits", numUnits,
		"isNCLOB", isNCLOB,
	)

	bytesTransferred, serverUnits, err := c.lobExecutor.read(ctx, lobLocator, numUnits, binaryReadBuffer)
	if err != nil {
		common.Odl.Error("clobExecutor.read: base read failed",
			"error", err,
			"offset", lobLocator.offset,
			"numUnits", numUnits,
		)
		return nil, 0, err
	}
	if serverUnits > numUnits {
		common.Odl.Error("clobExecutor.read: server amount exceeds request",
			"serverUnits", serverUnits,
			"numUnits", numUnits,
		)
		return nil, 0, common.NewOracleError(
			oracleErrors.InvalidLOBBuffer,
			nil,
			"read",
			"clob",
			"lobAmt exceeds requested amount",
		)
	}

	payload, derivedUnits, trailingHighSurrogate, err := c.decodeReadPayload(
		lobLocator,
		isNCLOB,
		binaryReadBuffer[:bytesTransferred],
		prefixHighSurrogate,
		true,
	)
	if err != nil {
		common.Odl.Error("clobExecutor.read: payload decoding failed",
			"error", err,
			"bytesTransferred", bytesTransferred,
			"isNCLOB", isNCLOB,
		)
		return nil, 0, err
	}
	if derivedUnits != serverUnits {
		common.Odl.Error("clobExecutor.read: lobAmt mismatch",
			"serverUnits", serverUnits,
			"derivedUnits", derivedUnits,
		)
		return nil, 0, common.NewOracleError(
			oracleErrors.InvalidLOBBuffer,
			nil,
			"read",
			"clob",
			"lobAmt mismatch",
		)
	}
	if trailingHighSurrogate != 0 {
		// A bounded Oracle read can end after the high half of a supplementary
		// character. Fetch its low half at the next logical offset before
		// returning UTF-8, so callers never need conversion state across reads.
		continuationLocator := *lobLocator
		continuationLocator.offset += serverUnits
		continuationBuffer := make(driverCommon.B1Array, bytesPerUTF16CodeUnit*2)
		continuationBytes, continuationUnits, err := c.lobExecutor.read(
			ctx,
			&continuationLocator,
			1,
			continuationBuffer,
		)
		if err != nil {
			return nil, 0, err
		}
		if continuationUnits > 1 {
			return nil, 0, common.NewOracleError(
				oracleErrors.InvalidLOBBuffer,
				nil,
				"read",
				"clob",
				"surrogate continuation exceeds requested amount",
			)
		}
		continuationPayload, decodedContinuationUnits, _, err := c.decodeReadPayload(
			lobLocator,
			isNCLOB,
			continuationBuffer[:continuationBytes],
			trailingHighSurrogate,
			false,
		)
		if err != nil {
			return nil, 0, err
		}
		if decodedContinuationUnits != continuationUnits {
			return nil, 0, common.NewOracleError(
				oracleErrors.InvalidLOBBuffer,
				nil,
				"read",
				"clob",
				"surrogate continuation amount mismatch",
			)
		}
		payload = append(payload, continuationPayload...)
		serverUnits += continuationUnits
	}

	if common.Odl.Enabled(ctx, slog.LevelDebug) {
		common.Odl.Debug(
			"clobExecutor.read: completed",
			"offset", lobLocator.offset,
			"numUnitsRequested", numUnits,
			"logicalUnits", serverUnits,
		)
	}

	return payload, serverUnits, nil
}

// decodeReadPayload converts a TTC CLOB/NCLOB payload to UTF-8 and reports its
// Oracle UTF-16 logical-unit count. If allowTrailingHighSurrogate is false, the
// payload must contain complete characters. If it is true, a trailing high
// surrogate may be returned separately for the next locator read.
//
// Parameters:
//   - lobLocator: locator whose character set determines how payload is decoded.
//   - isNCLOB: whether the locator refers to an NCLOB.
//   - payload: encoded character data returned by TTC.
//   - prefixHighSurrogate: high surrogate carried from the preceding payload, or zero.
//   - allowTrailingHighSurrogate: whether a final high surrogate may be returned as carry.
//
// Returns:
//   - []byte: UTF-8 payload. When the input is UTF-8, this is the input slice.
//   - driverCommon.UB8: Oracle UTF-16 logical-unit count for this payload.
//   - uint16: trailing high surrogate to carry into the next read, or zero.
//   - error: decoding error, including malformed or incomplete character data.
func (c *clobExecutor) decodeReadPayload(
	lobLocator *locator,
	isNCLOB bool,
	payload []byte,
	prefixHighSurrogate uint16,
	allowTrailingHighSurrogate bool,
) ([]byte, driverCommon.UB8, uint16, error) {
	if len(payload) == 0 {
		if prefixHighSurrogate != 0 {
			// A carried high surrogate requires a low surrogate in this payload.
			err := common.NewOracleError(
				oracleErrors.InvalidLOBBuffer,
				nil,
				"read",
				"clob",
				"invalid UTF-16 surrogate pair",
			)
			common.Odl.Error("clobExecutor.decodeReadPayload: missing surrogate continuation",
				"prefixHighSurrogate", prefixHighSurrogate,
				"isNCLOB", isNCLOB,
				"error", err,
			)
			return nil, 0, 0, err
		}
		return nil, 0, 0, nil
	}
	variableWidth := lobLocator.isLobCharsetVariableWidth()
	if variableWidth || isNCLOB {
		return decodeUTF16Payload(
			payload,
			lobLocator.isLobCharsetLittleEndian(),
			prefixHighSurrogate,
			allowTrailingHighSurrogate,
		)
	}
	if prefixHighSurrogate != 0 {
		// A carried UTF-16 surrogate is only valid for UTF-16 encoded payloads.
		err := common.NewOracleError(
			oracleErrors.InvalidLOBBuffer,
			nil,
			"read",
			"clob",
			"invalid UTF-16 surrogate pair",
		)
		common.Odl.Error("clobExecutor.decodeReadPayload: surrogate carry for non-UTF-16 CLOB",
			"prefixHighSurrogate", prefixHighSurrogate,
			"isNCLOB", isNCLOB,
			"variableWidth", variableWidth,
			"error", err,
		)
		return nil, 0, 0, err
	}
	var logical driverCommon.UB8
	for remaining := payload; len(remaining) > 0; {
		r, size := utf8.DecodeRune(remaining)
		if r == utf8.RuneError && size == 1 {
			err := common.NewOracleError(
				oracleErrors.InvalidLOBBuffer,
				nil,
				"read",
				"clob",
				"invalid UTF-8 payload",
			)
			common.Odl.Error("clobExecutor.decodeReadPayload: invalid UTF-8 payload",
				"payloadBytes", len(payload),
				"error", err,
			)
			return nil, 0, 0, err
		}
		logical += driverCommon.UB8(utf16.RuneLen(r))
		remaining = remaining[size:]
	}
	return payload, logical, 0, nil
}

// decodeUTF16Payload decodes a UTF-16 payload while optionally joining a high
// surrogate retained from an earlier payload. If allowTrailingHighSurrogate
// is true, a trailing high surrogate is returned separately for the next read.
// The logical-unit count includes only code units in payload because the
// carried prefix unit was already counted by the caller's LOB offset.
//
// Parameters:
//   - payload: UTF-16 encoded data to decode.
//   - littleEndian: whether each UTF-16 code unit is little-endian.
//   - prefixHighSurrogate: high surrogate carried from the preceding payload, or zero.
//   - allowTrailingHighSurrogate: whether to return a final high surrogate as carry.
//
// Returns:
//   - []byte: decoded UTF-8 payload.
//   - driverCommon.UB8: number of UTF-16 code units in payload.
//   - uint16: trailing high surrogate to carry into the next read, or zero.
//   - error: decoding error if the payload contains an incomplete code unit or invalid surrogate pair.
func decodeUTF16Payload(
	payload []byte,
	littleEndian bool,
	prefixHighSurrogate uint16,
	allowTrailingHighSurrogate bool,
) ([]byte, driverCommon.UB8, uint16, error) {
	units, err := readUTF16CodeUnits(payload, littleEndian)
	if err != nil {
		// The byte payload must contain complete UTF-16 code units.
		common.Odl.Error("clobExecutor.decodeUTF16Payload: invalid UTF-16 code units",
			"payloadBytes", len(payload),
			"littleEndian", littleEndian,
			"error", err,
		)
		return nil, 0, 0, err
	}
	logical := driverCommon.UB8(len(units))
	if prefixHighSurrogate != 0 {
		if !isUTF16HighSurrogate(prefixHighSurrogate) || len(units) == 0 || !isUTF16LowSurrogate(units[0]) {
			// The prefix must be a high surrogate followed by a low surrogate here.
			err := common.NewOracleError(
				oracleErrors.InvalidLOBBuffer,
				nil,
				"read",
				"clob",
				"invalid UTF-16 surrogate pair",
			)
			common.Odl.Error("clobExecutor.decodeUTF16Payload: invalid carried surrogate pair",
				"prefixHighSurrogate", prefixHighSurrogate,
				"payloadUnits", len(units),
				"error", err,
			)
			return nil, 0, 0, err
		}
		joined := make([]uint16, 0, len(units)+1)
		joined = append(joined, prefixHighSurrogate)
		joined = append(joined, units...)
		units = joined
	}

	var nextHighSurrogate uint16
	if allowTrailingHighSurrogate && len(units) > 0 && isUTF16HighSurrogate(units[len(units)-1]) {
		nextHighSurrogate = units[len(units)-1]
		units = units[:len(units)-1]
	}
	byteLen, err := utf8LenOfUTF16(units)
	if err != nil {
		// Any unpaired surrogate left after handling the optional carry is invalid.
		common.Odl.Error("clobExecutor.decodeUTF16Payload: incomplete surrogate pair",
			"payloadUnits", len(units),
			"allowTrailingHighSurrogate", allowTrailingHighSurrogate,
			"error", err,
		)
		return nil, 0, 0, err
	}
	output := make([]byte, 0, byteLen)
	for i := 0; i < len(units); i++ {
		r := rune(units[i])
		if isUTF16HighSurrogate(units[i]) {
			r = utf16.DecodeRune(r, rune(units[i+1]))
			i++
		}
		output = utf8.AppendRune(output, r)
	}
	return output, logical, nextHighSurrogate, nil
}

// isUTF16HighSurrogate reports whether unit is in the UTF-16 high-surrogate range.
//
// Parameters:
//   - unit: UTF-16 code unit to check.
//
// Returns:
//   - bool: true when unit is a high surrogate.
func isUTF16HighSurrogate(unit uint16) bool {
	return unit >= 0xD800 && unit <= 0xDBFF
}

// isUTF16LowSurrogate reports whether unit is in the UTF-16 low-surrogate range.
//
// Parameters:
//   - unit: UTF-16 code unit to check.
//
// Returns:
//   - bool: true when unit is a low surrogate.
func isUTF16LowSurrogate(unit uint16) bool {
	return unit >= 0xDC00 && unit <= 0xDFFF
}

// validateCompleteUTF16Payload rejects a partial code unit or surrogate pair
// before conversion can replace it with U+FFFD.
//
// Parameters:
//   - payload: UTF-16 encoded bytes to validate.
//   - littleEndian: whether each UTF-16 code unit is little-endian.
//
// Returns:
//   - error: decoding error for an odd byte count or unpaired surrogate; otherwise nil.
func validateCompleteUTF16Payload(payload []byte, littleEndian bool) error {
	units, err := readUTF16CodeUnits(payload, littleEndian)
	if err != nil {
		return err
	}
	_, err = utf8LenOfUTF16(units)
	return err
}

// utf8LenOfUTF16 validates the surrogate pairs and returns the encoded UTF-8 length.
func utf8LenOfUTF16(units []uint16) (int, error) {
	var byteLen int
	for index := 0; index < len(units); index++ {
		unit := units[index]
		switch {
		case isUTF16HighSurrogate(unit):
			if index+1 >= len(units) || !isUTF16LowSurrogate(units[index+1]) {
				return 0, common.NewOracleError(
					oracleErrors.InvalidLOBBuffer,
					nil,
					"read",
					"clob",
					"invalid UTF-16 surrogate pair",
				)
			}
			byteLen += utf8.UTFMax
			index++
		case isUTF16LowSurrogate(unit):
			return 0, common.NewOracleError(
				oracleErrors.InvalidLOBBuffer,
				nil,
				"read",
				"clob",
				"invalid UTF-16 surrogate pair",
			)
		default:
			byteLen += utf8.RuneLen(rune(unit))
		}
	}
	return byteLen, nil
}

// getByteBufferSizeForConversion sizes the TTC character LOB read buffer.
// A supplementary rune may require four bytes in UTF-8 or UTF-16.
//
// Parameters:
//   - variableWidth: true when the locator uses variable-width storage.
//   - numChars: number of characters slated for conversion.
//
// Returns:
//   - int: buffer length in bytes
//
// Errors:
//   - None.
func getByteBufferSizeForConversion(variableWidth bool, numChars int) int {
	if numChars <= 0 {
		return 0
	}
	// Keep the width argument in the helper signature because callers derive it from locator
	// metadata and future charset-aware converters may size these representations differently.
	_ = variableWidth
	return numChars * utf8.UTFMax
}

// appendLobUTF16 decodes UTF-8 directly into the UTF-16 wire buffer. It
// appends both units of a supplementary character in the locator's byte
// order, and reports malformed UTF-8 before the caller sends any bytes.
func appendLobUTF16(dst, src []byte, littleEndian bool) ([]byte, bool) {
	var order binary.AppendByteOrder = binary.BigEndian
	if littleEndian {
		order = binary.LittleEndian
	}
	for len(src) > 0 {
		r, size := utf8.DecodeRune(src)
		if r == utf8.RuneError && size == 1 {
			return nil, false
		}
		src = src[size:]
		if r <= 0xFFFF {
			dst = order.AppendUint16(dst, uint16(r))
		} else {
			hi, lo := utf16.EncodeRune(r)
			dst = order.AppendUint16(dst, uint16(hi))
			dst = order.AppendUint16(dst, uint16(lo))
		}
	}
	return dst, true
}

// readUTF16CodeUnits interprets TTC payload bytes as UTF-16 code units.
//
// Description:
//
//	Validates that the payload length is even (two bytes per UTF-16 code unit) before assembling the
//	resulting slice. The caller-provided littleEndian flag controls byte ordering so the helper can
//	service both AL16UTF16 and AL16UTF16LE encodings without duplicating logic.
//
// Parameters:
//   - data: UTF-16 encoded byte payload.
//   - littleEndian: toggles byte ordering when constructing code units.
//
// Returns:
//   - []uint16: decoded UTF-16 code units.
//   - error: non-nil when data length is not divisible by two.
func readUTF16CodeUnits(data []byte, littleEndian bool) ([]uint16, error) {
	if len(data)%bytesPerUTF16CodeUnit != 0 {
		return nil, common.NewOracleError(
			oracleErrors.InvalidLOBBuffer,
			nil,
			"read",
			"clob",
			fmt.Sprintf("invalid UTF-16 byte length: %d", len(data)),
		)
	}
	codeUnits := make([]uint16, len(data)/bytesPerUTF16CodeUnit)
	for i := 0; i < len(codeUnits); i++ {
		base := i * bytesPerUTF16CodeUnit
		if littleEndian {
			codeUnits[i] = uint16(data[base]) | (uint16(data[base+1]) << 8)
		} else {
			codeUnits[i] = (uint16(data[base]) << 8) | uint16(data[base+1])
		}
	}
	return codeUnits, nil
}
