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

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// columnSecurityEnabled is the column description flag indicating that values
// can carry a security metadata byte before their encoded data.
const columnSecurityEnabled uint32 = 0x01

/*
tTIrxd provides unmarshalling support for TTC RXD protocol messages, which represent plain result set rows
delivered by the network. This struct receives RXD packets, parses columns per protocol (including column-carry logic for BVC),
and retains raw wire bytes or constructed values together with their LOB metadata.
*/
type tTIrxd struct {
	// numberOfColumns is the expected number of columns for each incoming RXD row.
	numberOfColumns driverCommon.UB4
	// codecFactory supplies protocol-matched column unwrap handlers.
	codecFactory codecFactory
	// rowCount is the zero-based index of the row currently being processed/unmarshalled.
	rowCount driverCommon.UB4
	// row holds each value and its optional LOB metadata at the column position.
	row []columnPayload
	// prevRow contains each column's data from the previous unmarshalled row, used for column-carry (BVC logic).
	prevRow []columnPayload
	// refCursorRows retains REF CURSOR values constructed while unmarshalling
	// this message so the statement executor can register their connection ownership.
	refCursorRows []*ttcRowsRefCursor
	// bvcColSent is a BitSet indicating which columns are present in this row (per BVC protocol column-carry rules).
	bvcColSent *driverCommon.BitSet
	// bvcFound is true if BVC/column-carry logic applies to the current row (if bvcColSent has any set columns).
	bvcFound bool

	// Outgoing bind values for TTIRXD bind-row marshalling.
	bindValues []encodedBindValue
	// bindOrder lists bindValues positions in RXD payload serialization order.
	bindOrder      []int
	columnContexts []columnContext

	numberOfReturningPositions int
	isPlSql                    bool // RXD carries a PL/SQL OUT-bind response.
	isDmlReturning             bool

	// session character set
	sessCharSet  driverCommon.UB2
	sessNCharSet driverCommon.UB2
}

// encodedBindValue pairs an encoded bind payload with the metadata used to
// select its encoder and TTC column wrapper.
type encodedBindValue struct {
	payload  driverCommon.B1Array
	metadata bindValueMetadata
}

// Standard and extended bind byte limits for deferring values in RXD order.
const (
	standardBindDeferByteLimit driverCommon.UB4 = 4_000
	extendedBindDeferByteLimit driverCommon.UB4 = 32_767
)

// rxdBindDeferByteLimit returns the 32K threshold when the server advertises
// support for 32K VARCHAR binds, otherwise the standard 4K threshold.
func rxdBindDeferByteLimit(capabilities map[string]driverCommon.Capability) driverCommon.UB4 {
	if capability, ok := capabilities[kpccapRtbTtc32k]; ok && capability.IsSet {
		return extendedBindDeferByteLimit
	}
	return standardBindDeferByteLimit
}

// shouldDeferBind reports whether a bind's input payload is sent after
// ordinary binds. OUT-only binds are never deferred; LONG and LONG RAW input
// binds are always deferred. Other input binds are deferred only for
// non-PL/SQL statements when their tTIoac OAC exceeds maxBindByteSize, except
// VECTOR binds, which retain their original order.
//
// Parameters:
//   - metadata: Normalized bind type and flags, including whether it is OUT-only.
//   - oac: Bind OAC used to inspect the wire type and maximum length.
//   - statementKind: Parsed SQL kind used to determine PL/SQL handling.
//   - maxBindByteSize: Maximum OAC length before an eligible bind is deferred.
//
// Returns:
//   - bool: True if the bind should be sent after ordinary bind values.
func shouldDeferBind(
	metadata bindValueMetadata,
	oac driverCommon.Marshallable,
	statementKind sqlKind,
	maxBindByteSize driverCommon.UB4,
) bool {
	// OUT-only binds have no input payload to defer.
	if metadata.isOutOnly {
		return false
	}

	// Input LONG and LONG RAW binds are sent after ordinary bind values.
	if isLongBindType(metadata.goType) {
		return true
	}

	// PL/SQL binds are not deferred based on size.
	if statementKind == plsql {
		return false
	}

	descriptor, ok := oac.(*tTIoac)
	if !ok || descriptor.maxLength <= maxBindByteSize {
		return false
	}

	// VECTOR binds are not deferred based on size.
	return DtyType(descriptor.dataType) != DtyVec
}

// bindPayloadOrder returns stable RXD wire order with deferred binds after
// ordinary binds. Indices refer to the original placeholder-ordered bind data.
func bindPayloadOrder(
	metadata []bindValueMetadata,
	oacs []driverCommon.Marshallable,
	statementKind sqlKind,
	maxBindByteSize driverCommon.UB4,
) []int {
	order := make([]int, 0, len(metadata))
	deferred := make([]int, 0, len(metadata))
	for i, bindMetadata := range metadata {
		if shouldDeferBind(bindMetadata, oacs[i], statementKind, maxBindByteSize) {
			deferred = append(deferred, i)
		} else {
			order = append(order, i)
		}
	}
	order = append(order, deferred...)
	return order
}

// newTTIrxd instantiates a TTIrxd struct configured to decode plain RXD resultset messages from Oracle's TTC protocol.
func newTTIrxd() driverCommon.Message[driverCommon.MessageType] {
	return &tTIrxd{}
}

// setCodecFactory implements codecFactoryUser by storing the factory used to
// resolve column wire readers. The message factory supplies this dependency
// before RXD unmarshalling begins.
func (rxd *tTIrxd) setCodecFactory(factory codecFactory) {
	rxd.codecFactory = factory
}

func (rxd *tTIrxd) getFactory() codecFactory { return rxd.codecFactory }

// GetMsgCode implements Message.GetMsgCode, returning the TTC RXD message code.
func (rxd *tTIrxd) GetMsgCode() driverCommon.MessageType {
	return TTIRXD
}

// setNumberOfColumns sets the expected column count for RXD row unmarshalling and propagates this to the embedded BVC logic.
func (rxd *tTIrxd) setNumberOfColumns(noOfCols driverCommon.UB4) {
	rxd.numberOfColumns = noOfCols
}

// setRowCount sets the index of the row currently being processed in this RXD unmarshal session.
func (rxd *tTIrxd) setRowCount(rowCount driverCommon.UB4) {
	rxd.rowCount = rowCount
}

func (rxd *tTIrxd) setNumberofReturningArgs(numberofArgs int) {
	rxd.numberOfReturningPositions = numberofArgs
}

// setPrevRow assigns previous column payloads, including LOB metadata, for BVC carry.
func (rxd *tTIrxd) setPrevRow(row []columnPayload) {
	rxd.prevRow = row
}

// setBvcState sets both the BVC protocol state indicator and the column-sent bitset for BVC column-carry logic.
func (rxd *tTIrxd) setBvcState(colSent *driverCommon.BitSet, found bool) {
	rxd.bvcColSent = colSent
	rxd.bvcFound = found
}

func (rxd *tTIrxd) setColumnContexts(columnContexts []columnContext) {
	rxd.columnContexts = columnContexts
}

func (rxd *tTIrxd) setDmlReturning() {
	rxd.isDmlReturning = true
}

// SetSessionNCharacterSet sets session NChar character set
func (rxd *tTIrxd) setSessionNCharacterSet(sessNCharSet driverCommon.UB2) {
	rxd.sessNCharSet = sessNCharSet
}

// SetSessionNCharacterSet sets session character set
func (rxd *tTIrxd) setSessionCharacterSet(sessCharSet driverCommon.UB2) {
	rxd.sessCharSet = sessCharSet
}

/*

setBindValues sets the prepared outgoing bind values for marshalling as an RXD message.

Parameters:
- values: one encoded bind value per bind position for a single row.
- order: bind positions in RXD payload serialization order.
*/

func (rxd *tTIrxd) setBindValues(values []encodedBindValue, order []int) {
	rxd.bindValues = values
	rxd.bindOrder = order
}

/*
MarshalTo writes the RXD bind payload for outgoing messages (single row).
It resolves each encoder from the message's protocol-matched codec factory and
uses that encoder's transport wrapper for the corresponding payload. Large
character, binary, and LONG payloads are deferred until after ordinary values
while preserving placeholder order within each group; OAC descriptors remain
in placeholder order.
*/
func (rxd *tTIrxd) MarshalTo(ctx context.Context, engine driverCommon.Marshaller) error {
	for _, index := range rxd.bindOrder {
		bind := rxd.bindValues[index]
		encoder, err := rxd.getFactory().getEncoderForGoType(bind.metadata)
		if err != nil {
			return err
		}
		if err := encoder.wrapColumn(ctx, engine, bind.payload); err != nil {
			return err
		}
	}
	return nil
}

// UnmarshalFrom reads and decodes either a regular RXD result-set row or a DML/PLSQL
// RETURNING-bind payload from the provided Marshaller per TTC specifications.
// It uses column/row information previously set on the struct and applies BVC
// column-carry to both raw data and LOB metadata when required. After a
// successful call, BVC state is reset and rxd.row contains the unmarshalled row.
func (rxd *tTIrxd) UnmarshalFrom(ctx context.Context, mar driverCommon.Marshaller) error {
	// DML returning case
	if rxd.numberOfReturningPositions > 0 && rxd.isDmlReturning {
		rxd.row = make([]columnPayload, rxd.numberOfReturningPositions)
		for col := 0; col < rxd.numberOfReturningPositions; col++ {
			numberOfRows, err := mar.UnmarshalUB4(ctx)
			if err != nil {
				common.Odl.Error("tTIrxd.UnmarshalFrom: failed to read DML RETURNING row count",
					"error", err, "stage", "dml-returning-row-count", "index", col)
				return common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[rxd.GetMsgCode()])
			}
			for row := 0; row < int(numberOfRows); row++ {
				if err := rxd._unmarshalScalarColumn(ctx, mar, col); err != nil {
					return err
				}
			}
		}
		return nil
	}
	// PL/SQL case
	if rxd.isPlSql && rxd.numberOfReturningPositions > 0 {
		rxd.numberOfColumns = driverCommon.UB4(rxd.numberOfReturningPositions)
	}

	if rxd.numberOfColumns <= 0 {
		common.Odl.Warn("Invalid RXD: column count (DCB.ColCount) must be > 0")
		return common.NewOracleError(oracleErrors.FailUnmarshal, nil, TTCMsgTypeDescription[rxd.GetMsgCode()])
	}
	if len(rxd.columnContexts) != int(rxd.numberOfColumns) {
		common.Odl.Warn("Invalid RXD: column context count mismatch", "contexts", len(rxd.columnContexts), "cols", rxd.numberOfColumns)
		return common.NewOracleError(oracleErrors.FailUnmarshal, nil, TTCMsgTypeDescription[rxd.GetMsgCode()])
	}

	common.Odl.Finest("RXD Unmarshal: starting row",
		"rowNum", rxd.rowCount,
		"bvcFound", rxd.bvcFound)

	// BVC rows carry both raw column data and its aligned LOB metadata from the
	// previous row. Columns marked present are unmarshalled as fresh values.
	// For non-BVC rows, unmarshal all columns as fresh.
	if rxd.bvcFound {
		// BVC carry requires a previous row from the current result set.
		if rxd.prevRow == nil {
			common.Odl.Finest("BVC/column-carry protocol unsupported for first result row")
			return common.NewOracleError(oracleErrors.FailUnmarshal, nil, TTCMsgTypeDescription[rxd.GetMsgCode()])
		}
		// The carried row must remain aligned with the result metadata.
		if len(rxd.prevRow) != int(rxd.numberOfColumns) {
			common.Odl.Warn("Previous row column count mismatch",
				"columns", len(rxd.prevRow), "expected", rxd.numberOfColumns)
			return common.NewOracleError(oracleErrors.FailUnmarshal, nil, TTCMsgTypeDescription[rxd.GetMsgCode()])
		}
		rxd.row = make([]columnPayload, rxd.numberOfColumns)
		for col := 0; col < int(rxd.numberOfColumns); col++ {
			if rxd.bvcColSent != nil && rxd.bvcColSent.Get(col) {
				err := rxd._unmarshalResultColumn(ctx, mar, col)
				if err != nil {
					return err
				}
			} else {
				// Not present: carry the previous value and its matching LOB metadata.
				rxd.row[col] = rxd.prevRow[col].clone()
			}
		}
	} else {
		// Non-BVC: all columns present, unmarshal each as fresh.
		rxd.row = make([]columnPayload, rxd.numberOfColumns)
		for col := 0; col < int(rxd.numberOfColumns); col++ {
			err := rxd._unmarshalResultColumn(ctx, mar, col)
			if err != nil {
				return err
			}
		}
	}
	rxd.bvcFound = false
	common.Odl.Finest("RXD Unmarshal: success",
		"rowNum", rxd.rowCount,
		"rowData", rxd.row)
	return nil
}

func (rxd *tTIrxd) getColumnDataType(col int) DtyType {
	return rxd.columnContexts[col].DataType
}

// _unmarshalResultColumn decodes one result-set column. Oracle can describe
// an untyped NULL/empty expression with a zero buffer length. Such a column
// has no per-row bytes on the wire, so treating the next byte as a CLR length
// would consume the following column and corrupt row framing.
//
// The special wire formats below still have framing bytes even when their
// logical value is NULL, so they must continue through _unmarshalColumn.
func (rxd *tTIrxd) _unmarshalResultColumn(ctx context.Context, mar driverCommon.Marshaller, col int) error {
	column := rxd.columnContexts[col]
	if !rxd.isPlSql && column.Length == 0 && zeroLengthColumnHasNoWireData(column.DataType) {
		rxd.row[col] = columnPayload{}
		return nil
	}
	return rxd._unmarshalColumn(ctx, column.DataType, mar, col)
}

// zeroLengthColumnHasNoWireData reports whether a result column with a
// metadata length of zero has no per-row bytes to consume. Ordinary scalar
// CLR columns use this representation for untyped NULL/empty expressions.
// LONG, LOB, JSON, REF CURSOR, and vector types are excluded because their
// NULL values still use datatype-specific framing on the TTC wire.
func zeroLengthColumnHasNoWireData(dtyType DtyType) bool {
	switch dtyType {
	case DtyLng, DtyLbi,
		DtyClob, DtyDclob,
		DtyBlob, DtyDblob, DtyBFil,
		DtyJSON, DtyDjson,
		DtyCur, DtyRSet, DtyVec:
		return false
	default:
		return true
	}
}

/*
_unmarshalColumn unmarshals a single RXD column according to its Oracle wire type.

Description:

	Dispatches to the LOB-specific or scalar unmarshalling helper based on the TTC datatype.
	Each payload retains its value and optional LOB metadata together. For PL/SQL
	OUT binds, the selected column handler consumes the generic indicator or its
	datatype-specific trailer.

Parameters:
  - ctx: Request context used by the marshaller while reading from the wire.
  - dtyType: Oracle TTC datatype for the target column.
  - mar: Marshaller used to decode bytes from the RXD payload.
  - col: Zero-based column index within the current row.

Returns:
  - error: Non-nil if unmarshalling the selected column fails.

Errors:
  - Propagates errors returned by the delegated column unmarshalling helper.
*/
func (rxd *tTIrxd) _unmarshalColumn(ctx context.Context, dtyType DtyType, mar driverCommon.Marshaller, col int) error {
	// security metadata precedes each fresh protected result value, including NULL.
	// for PL/SQL, we don't have this metadata
	var metadata driverCommon.UB1
	if rxd.numberOfReturningPositions == 0 && rxd.columnContexts[col].ColumnFlags&columnSecurityEnabled != 0 {
		var err error
		if metadata, err = mar.UnmarshalUB1(ctx); err != nil {
			common.Odl.Warn("Failed to read column security metadata", "index", col, "error", err)
			return common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[rxd.GetMsgCode()])
		}
		common.Odl.Fine("RXD column security metadata consumed", "index", col)
	}
	// Preserve CLR framing when the existing decoder lookup has no usable entry.
	handler := unwrapCLRColumn
	if decoder, err := rxd.codecFactory.getDecoder(dtyType); err == nil && decoder != nil && decoder.unwrapColumn != nil {
		handler = decoder.unwrapColumn
	}
	payload, err := handler(ctx, mar, columnUnwrapContext{
		column:       rxd.columnContexts[col],
		index:        col,
		sessCharSet:  rxd.sessCharSet,
		sessNCharSet: rxd.sessNCharSet,
		isPlSql:      rxd.isPlSql,
	})
	if err != nil {
		return err
	}
	// REF CURSOR rows need connection ownership before they are later exposed
	// through connectionWrapper.Fetch. The statement executor registers this
	// per-message list after the full RXD message has been unmarshalled.
	if cursor, ok := payload.data.(*ttcRowsRefCursor); ok && cursor != nil {
		rxd.refCursorRows = append(rxd.refCursorRows, cursor)
	}
	payload.metadata = byte(metadata)
	rxd.row[col] = payload
	return nil
}

// getRefCursorRows returns the REF CURSOR values decoded from this RXD message.
func (rxd *tTIrxd) getRefCursorRows() []*ttcRowsRefCursor {
	return rxd.refCursorRows
}

// _unmarshalScalarColumn decodes a single column's value into rxd.row[col].
// Reads length and value per TTC wire format and consumes the trailing DML
// RETURNING indicator. Returns error on failure.
func (rxd *tTIrxd) _unmarshalScalarColumn(ctx context.Context, mar driverCommon.Marshaller, col int) error {
	payload, err := unwrapCLRColumn(ctx, mar, columnUnwrapContext{index: col})
	if err != nil {
		return err
	}
	rxd.row[col] = payload
	if _, err = mar.UnmarshalSB2(ctx); err != nil {
		common.Odl.Error("tTIrxd._unmarshalScalarColumn: failed to read DML RETURNING indicator",
			"error", err, "stage", "dml-returning-indicator", "index", col)
		return common.NewOracleError(oracleErrors.FailUnmarshal, err, TTCMsgTypeDescription[rxd.GetMsgCode()])
	}
	return nil
}
