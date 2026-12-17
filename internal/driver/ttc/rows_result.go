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
	"database/sql/driver"
	"io"
	"math"
	"reflect"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

/*
lobColumnContext captures LOB-specific metadata needed to decode pre-fetched
LOB payloads and locator-backed values.

Description:

	LOB columns carry metadata beyond the generic columnContext fields. It
	provides character-set information and locators for streamed BLOB/CLOB values,
	plus RXD prefetch fields used by JSON values.

Fields:
  - CharsetForm: Oracle character set form for the LOB payload (for example, database or national character set).
  - CharsetID: Oracle character set identifier used to decode textual LOB payloads.
  - LobLength: RXD length field used by the JSON payload path.
  - PrefetchLength: Prefetched JSON byte length.
  - PrefetchChunkSize: Chunk size in bytes returned with the LOB or JSON value.
  - LobLocator: Opaque server locator used for follow-up reads.
  - LocatorByteLength: BLOB/CLOB/NCLOB locator byte length encoded in RXD.
  - TotalLobLength: Logical content length reported by the server (BLOB bytes; CLOB/NCLOB UTF-16 units).
*/
type lobColumnContext struct {
	CharsetForm       driverCommon.UB1
	CharsetID         driverCommon.UB2
	LobLength         driverCommon.UB4
	PrefetchLength    driverCommon.UB8
	PrefetchChunkSize driverCommon.UB4
	LobLocator        driverCommon.B1Array
	// LocatorByteLength is the locator representation length encoded in RXD.
	LocatorByteLength driverCommon.UB4
	// TotalLobLength is the server-reported logical length of the LOB.
	TotalLobLength driverCommon.UB8
}

// columnContext aggregates the metadata required to interpret a column's value
// at runtime. The TTC protocol delivers column descriptors separately from row
// payloads. Query contexts come from DCB descriptors; OUT-bind contexts come
// from bind OACs.
//
// Only the fields required by the decode helpers are surfaced here. Additional
// metadata can be appended without impacting existing decode helpers because
// the struct is passed by value.
type columnContext struct {
	Index                  int
	Name                   driverCommon.B1Array
	SchemaName             driverCommon.B1Array
	DBTypeName             driverCommon.B1Array
	ScanType               *reflect.Type
	Length                 int64
	DataType               DtyType
	isOutBind              bool // True when this context represents an OUT bind position.
	lobMetadataOnly        bool // The LOB define requested length and chunk size without a data prefix.
	Precision              int64
	Scale                  int8
	KernelPosition         int
	ColumnFlags            uint32
	CharsetForm            uint8
	CharsetID              uint16
	Nullable               bool
	LobContext             *lobColumnContext
	serverTimeZoneDuration time.Duration
}

// rowsLifecycle groups the state that controls whether Rows and its
// locator-backed values may continue to use the physical session.
type rowsLifecycle struct {
	// closed makes Close idempotent and invalidates child locators.
	closed bool
	// ctx is the caller's query context. Locator reads can outlive the
	// statement's execution context and still need the caller's deadline.
	ctx context.Context
	// statement keeps its cursor open until this result is released.
	statement *Statement
}

// ttcRows implements database/sql/driver.Rows and optional ColumnType* interfaces.
// It buffers row data as raw protocol B1Array slices and exposes column metadata
// via the RowsColumnType* methods. Closing Rows invalidates its streams.
// Locators transferred to typed LOBs remain usable on their owning connection.
//
// Implemented interfaces:
//   - driver.Rows
//   - RowsColumnTypeDatabaseTypeName
//   - RowsColumnTypeLength
//   - RowsColumnTypeNullable
//   - RowsColumnTypePrecisionScale
//   - RowsColumnTypeScanType
type ttcRows struct {
	// lifecycle tracks query ownership and cancellation.
	lifecycle rowsLifecycle

	// row buffer
	rowData [][]columnPayload
	// Each buffered temporary column owns a handle until a typed scan takes
	// it or the stream or result closes. Repeated IDs share session cleanup.
	temporaryLOBs map[*lobColumnContext]*lobHandle
	currentRowIdx int
	numOfRows     int

	// metadata caches for ColumnType* interfaces
	columnContexts []columnContext
	shelf          *ttiShelf[driverCommon.MessageType]

	strictNullHandlingValue bool
}

// SetShelf injects the shared TTC shelf instance used to resolve codecs and
// connection-level properties during row decoding.
func (r *ttcRows) SetShelf(shelf *ttiShelf[driverCommon.MessageType]) {
	r.shelf = shelf
	r.strictNullHandlingValue = true
	if r.shelf.Shelf.GetDriverConfig() != nil {
		r.strictNullHandlingValue = r.shelf.Shelf.GetDriverConfig().DriverProperties.IsStrictNullValueHandling()
	}
}

// Columns returns the column names for use by sql/database
// Columns implements driver.Rows.Columns. It returns the column names prepared
// during construction (newTTCRows) based on decoded column metadata.
func (r *ttcRows) Columns() []string {
	res := make([]string, len(r.columnContexts))
	for i, colCtx := range r.columnContexts {
		res[i] = driverCommon.B1ArrayToString(colCtx.Name)
	}
	// TODO : shall we cache this ?
	return res
}

// retainTemporaryLOBs registers buffered locators before any row can escape.
// A later row can refer to the same LOB as an earlier one, even when Oracle
// omitted its bytes and the driver copied them from the previous row.
func (r *ttcRows) retainTemporaryLOBs() error {
	var firstErr error
	for index, column := range r.columnContexts {
		if column.DataType != DtyBlob && column.DataType != DtyClob {
			continue
		}
		for _, row := range r.rowData {
			metadata := row[index].lob
			if metadata == nil {
				continue
			}
			ownership := newLocator(metadata.LobLocator, 1).ownership()
			if ownership == lobPersistent {
				continue
			}
			session := r.shelf.getLobSession()
			// Each owner has a distinct locator for cleanup. The buffered
			// bytes stay read-only.
			loc := newLocator(metadata.LobLocator, 1)
			handle, err := session.registerLOBHandle(metadata.kind(column.DataType), loc, true)
			if err != nil {
				// Even on a rejected result, later columns may need cleanup.
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if ownership != lobTemporaryShared {
				// These read-only values can outlive their server locator.
				// Keep their size metadata with the transferred handle.
				handle.valueMetadata = metadata
			}
			if r.temporaryLOBs == nil {
				r.temporaryLOBs = make(map[*lobColumnContext]*lobHandle)
			}
			r.temporaryLOBs[metadata] = handle
		}
	}
	return firstErr
}

// releaseTemporaryLOBs releases only the owners still held by these rows.
// Free queues local cleanup, and an ended session has already retired its handles.
func (r *ttcRows) releaseTemporaryLOBs() {
	for _, handle := range r.temporaryLOBs {
		_ = handle.Free()
	}
	r.temporaryLOBs = nil
}

// kind resolves the LOB family of a BLOB or CLOB result column.
func (m *lobColumnContext) kind(dtype DtyType) internallob.Kind {
	if dtype == DtyBlob {
		return internallob.BLOB
	}
	if m.CharsetForm == FormNChar {
		return internallob.NCLOB
	}
	return internallob.CLOB
}

// Next implements driver.Rows.Next. It advances only after decoding the entire row.
func (r *ttcRows) Next(dest []driver.Value) error {
	if r.lifecycle.closed {
		return io.EOF
	}
	if err := r.lifecycle.ctx.Err(); err != nil {
		return err
	}
	if r.currentRowIdx >= r.numOfRows {
		return io.EOF
	}
	rawRow := r.rowData[r.currentRowIdx]
	for i := range rawRow {
		val, err := r.decodeColumnPayload(rawRow, i)
		if err != nil {
			invalidateStreamedLobs(dest[:i])
			return r.shelf.LocalizeError(err)
		}
		dest[i] = val
	}
	r.currentRowIdx++
	return nil
}

// decodeColumnPayload returns the decoded driver.Value for columnIndex in rawRow.
//
// Behaviour:
//   - Handlers normalize Oracle NULL payloads to nil.
//   - Non-NULL LOBs return a wrapped stream for materialization or locator transfer.
//   - Constructed values pass through without byte decoding.
//   - When a decoder is available for the column's TTC datatype, it is invoked; otherwise
//     the raw protocol bytes are surfaced unchanged.
//
// Errors:
//   - Invalid LOB metadata, locator, or prefetched data.
//   - Any error propagated from the registered TTC codec for the column's datatype.
func (r *ttcRows) decodeColumnPayload(rawRow []columnPayload, columnIndex int) (driver.Value, error) {
	// Fast-path locals to minimize repeated bounds checks and lookups
	colCtx := r.columnContexts[columnIndex]
	dtype := colCtx.DataType
	scale := colCtx.Scale
	payload := rawRow[columnIndex]
	colCtx.LobContext = payload.lob
	colCtx.serverTimeZoneDuration = r.shelf.getServerTimeZoneDuration()
	if dtype == DtyBlob || dtype == DtyClob {
		return r.decodeLOBColumn(dtype, payload)
	}
	// Handle Oracle SQL NULL (typically raw length zero is NULL).
	if payload.data == nil {
		return r.handleNull(columnIndex, dtype, scale), nil
	}

	data, raw := payload.data.(driverCommon.B1Array)
	if !raw {
		return payload.data, nil
	}

	decoder, err := r.shelf.GetCodecFactory().getDecoder(dtype)
	if err != nil || decoder == nil {
		// Preserve unknown types as raw bytes
		return data, nil
	}

	val, err := decoder.decodeToType(colCtx, data)
	if err != nil {
		// Preserve the decoder error for localization.
		return nil, r.shelf.LocalizeError(err)
	}

	return val, nil
}

// decodeLOBColumn returns nil for SQL NULL or wraps the locator and prefetched
// data for a BLOB, CLOB, or NCLOB scan.
func (r *ttcRows) decodeLOBColumn(dtype DtyType, payload columnPayload) (driver.Value, error) {
	metadata := payload.lob
	if metadata == nil {
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "row metadata")
	}
	if len(metadata.LobLocator) == 0 {
		// RXD sends only a zero locator length for SQL NULL. An empty LOB
		// still has a locator, even when no data was prefetched.
		if metadata.LocatorByteLength == 0 && payload.data == nil {
			return nil, nil
		}
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "LOB locator")
	}

	prefix, ok := payload.data.(driverCommon.B1Array)
	if !ok && payload.data != nil {
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "LOB prefix")
	}
	stream, err := newStreamedLob(r, dtype, prefix, metadata)
	if err != nil {
		return nil, err
	}
	return internallob.NewRowValue(stream), nil
}

// invalidateStreamedLobs discards only the columns decoded for this row.
// Reuse the destination slice so successful rows need no extra bookkeeping.
func invalidateStreamedLobs(values []driver.Value) {
	for _, value := range values {
		if lob, ok := internallob.UnwrapRowValue(value).(*streamedLob); ok {
			lob.invalidate()
		}
	}
}

// lobContext returns the query context while both Rows and the LOB session are active.
func (r *ttcRows) lobContext(session *lobSession) (context.Context, error) {
	if !session.Active() {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "LOB session")
	}
	if r.lifecycle.closed {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "Rows closed")
	}
	ctx := r.lifecycle.ctx
	if err := ctx.Err(); err != nil {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, err, "query context")
	}
	return ctx, nil
}

// invalidateAfterUnsafeLobRPC closes Rows and reports an unsafe locator exchange.
func (r *ttcRows) invalidateAfterUnsafeLobRPC(session *lobSession) {
	// The failed exchange makes it unsafe to queue a cursor close.
	if stmt := r.lifecycle.statement; stmt != nil {
		stmt.resetCursor()
	}
	_ = r.Close()
	// A failed flush carrying a temporary free already reported the stale stream.
	if session.Active() {
		session.events.post(streamerStaleEvent, nil)
	}
}

// handleNull determines the driver.Value to surface for a NULL result-set column.
//
// Preconditions:
//   - Column nullability is checked by decodeColumnPayload before this helper is invoked.
//
// Inputs:
//   - i: zero-based column index within the current row buffer.
//   - dtype: TTC datatype negotiated for the column.
//   - scale: TTC scale metadata used for numeric default evaluation.
//
// Outputs:
//   - driver.Value representing the NULL substitution (for example 0, "", time.Time{}),
//     or nil when no specific default applies.
func (r *ttcRows) handleNull(i int, dtype DtyType, scale int8) driver.Value {
	if !r.strictNullHandlingValue {
		if val, ok := _defaultValueForNull(dtype, scale); ok {
			return val
		}
	}
	// Fallback to nil when the type is unrecognised; behaviour matches legacy default.
	return nil
}

// _defaultValueForNull returns the driver.Value substitution that should be used
// for a NULL column based on its negotiated TTC datatype metadata.
//
// Inputs:
//   - dtype: TTC datatype negotiated for the column being read.
//   - scale: numeric scale metadata used to refine NUMBER defaults.
//
// Outputs:
//   - driver.Value providing the default representation for the NULL column.
//   - bool flag indicating whether a default was found. When false, callers
//     should surface a nil value.
//
// Errors:
//   - This helper does not return errors; defaults are mapped deterministically.
//
// Numeric defaults consider scale to decide between integer, floating-point, or
// decimal string representations.
func _defaultValueForNull(dtype DtyType, scale int8) (driver.Value, bool) {
	if resolver, ok := defaultNullValueResolvers[dtype]; ok {
		return resolver(scale)
	}

	return nil, false
}

// defaultNullValueResolver resolves the default substitution for a TTC datatype.
// Implementations may inspect the column scale (for numbers). The bool return
// indicates whether the resolver produced a value.
type defaultNullValueResolver func(scale int8) (driver.Value, bool)

// constantDefaultNullValue returns a resolver that always yields the provided
// driver.Value, regardless of scale metadata.
func constantDefaultNullValue(value driver.Value) defaultNullValueResolver {
	return func(int8) (driver.Value, bool) {
		return value, true
	}
}

// defaultNullValueResolvers defines the default substitution for TTC datatypes when
// strict null handling is disabled. Numeric types are handled separately because the
// default representation depends on scale metadata.
var defaultNullValueResolvers = map[DtyType]defaultNullValueResolver{
	DtyNum:      defaultNumericValue,
	DtyVnu:      defaultNumericValue,
	DtyInt:      defaultNumericValue,
	DtyPdn:      defaultNumericValue,
	DtyUin:      defaultNumericValue,
	DtySls:      defaultNumericValue,
	DtyIbFloat:  constantDefaultNullValue(float64(0)),
	DtyIbDouble: constantDefaultNullValue(float64(0)),
	DtyChr:      constantDefaultNullValue(""),
	DtyStr:      constantDefaultNullValue(""),
	DtyVCS:      constantDefaultNullValue(""),
	DtyLng:      constantDefaultNullValue(""),
	DtyAfc:      constantDefaultNullValue(""),
	DtyAvc:      constantDefaultNullValue(""),
	DtyBin:      constantDefaultNullValue(driverCommon.B1Array{}),
	DtyVbi:      constantDefaultNullValue(driverCommon.B1Array{}),
	DtyLbi:      constantDefaultNullValue(driverCommon.B1Array{}),
	DtyBlob:     constantDefaultNullValue(driverCommon.B1Array{}),
	DtyDblob:    constantDefaultNullValue(driverCommon.B1Array{}),
	DtyBol:      constantDefaultNullValue(false),
	DtyDat:      constantDefaultNullValue(time.Time{}),
	DtyEdate:    constantDefaultNullValue(time.Time{}),
	DtyStamp:    constantDefaultNullValue(time.Time{}),
	DtyEstamp:   constantDefaultNullValue(time.Time{}),
	DtyStz:      constantDefaultNullValue(time.Time{}),
	DtyEstz:     constantDefaultNullValue(time.Time{}),
	DtySitz:     constantDefaultNullValue(time.Time{}),
	DtyEsitz:    constantDefaultNullValue(time.Time{}),
	DtyTime:     constantDefaultNullValue(time.Time{}),
	DtyEtime:    constantDefaultNullValue(time.Time{}),
	DtyTtz:      constantDefaultNullValue(time.Time{}),
	DtyEttz:     constantDefaultNullValue(time.Time{}),
	DtyIym:      constantDefaultNullValue("00-00"),
	DtyEiym:     constantDefaultNullValue("00-00"),
	DtyIds:      constantDefaultNullValue("00 00:00:00.0"),
	DtyEids:     constantDefaultNullValue("00 00:00:00.0"),
}

// defaultNumericValue calculates the default driver.Value to surface for
// numeric TTC datatypes when the column value is NULL.
//
// Inputs:
//   - scale: TTC scale metadata used to discriminate between integer,
//     floating-point, and arbitrary-precision defaults.
//
// Outputs:
//   - driver.Value representing the numeric default (int64, float64, or
//     decimal string).
//   - bool indicating whether the resolver produced a value. This allows the
//     method to be used directly as a defaultNullValueResolver implementation.
//
// Errors:
//   - This helper does not return errors; the mapping is deterministic.
func defaultNumericValue(scale int8) (driver.Value, bool) {
	switch scale {
	case 0:
		return int64(0), true
	case NumberScaleFloatSentinel:
		return float64(0), true
	default:
		return "0", true
	}
}

// Close invalidates row-backed streams, releases unread temporary LOBs and
// detaches the result from its statement.
func (r *ttcRows) Close() error {
	if r.lifecycle.closed {
		return nil
	}
	common.Odl.Fine("closing rows")
	stmt := r.lifecycle.statement
	r.lifecycle = rowsLifecycle{closed: true}
	// Escaped Lob values retain their small Rows owner to observe invalidation.
	// Drop buffered result payloads here so one closed Lob cannot retain the
	// complete query result in memory.
	r.rowData = nil
	r.releaseTemporaryLOBs()
	if stmt != nil {
		return stmt.detachRows()
	}
	return nil
}

// attachStatement retains the statement cursor and caller's query context for Rows.
func (r *ttcRows) attachStatement(ctx context.Context, stmt *Statement) {
	if !r.lifecycle.closed {
		r.lifecycle.ctx = ctx
		r.lifecycle.statement = stmt
		stmt.openRows++
	}
}

// newTTCRows constructs a ttcRows instance from decoded column metadata.
func newTTCRows(columnContexts []columnContext) *ttcRows {
	n := len(columnContexts)
	rows := &ttcRows{
		strictNullHandlingValue: true,
		lifecycle: rowsLifecycle{
			ctx: context.Background(),
		},
	}
	if n == 0 {
		return rows
	}

	rows.columnContexts = make([]columnContext, n)
	for i := 0; i < n; i++ {
		rows.columnContexts[i] = columnContexts[i]
	}
	return rows
}

// ColumnTypeDatabaseTypeName implements RowsColumnTypeDatabaseTypeName.
// It returns the database-specific type name (e.g., VARCHAR2, NUMBER).
func (r *ttcRows) ColumnTypeDatabaseTypeName(index int) string {
	// inline translation here waiting for refactor of our type registry
	switch r.columnContexts[index].DataType {
	case DtyChr:
		if r.columnContexts[index].CharsetForm == 2 {
			return "NVARCHAR2"
		}
		return "VARCHAR2"
	case DtyNum, DtyVnu:
		if r.columnContexts[index].Precision != 0 && r.columnContexts[index].Precision == -127 {
			return "FLOAT"
		}
		return "NUMBER"
	case DtyLng:
		return "LONG"
	case DtyDat:
		return "DATE"
	case DtyBin:
		return "RAW"
	case DtyLbi:
		return "LONG RAW"
	case DtyAfc:
		if r.columnContexts[index].CharsetForm == 2 {
			return "NCHAR"
		}
		return "CHAR"
	case DtyIbFloat:
		return "BINARY_FLOAT"
	case DtyIbDouble:
		return "BINARY_DOUBLE"
	case DtyCur:
		return "REFCURSOR"
	case DtyRdd, DtyBuri:
		return "ROWID"
	case DtyINty:
		return "Internal Named Type" // enough for now
	case DtyIref:
		return "Internal Named Type" // enough for now
	case DtyClob:
		if r.columnContexts[index].CharsetForm == 2 {
			return "NCLOB"
		}
		return "CLOB"
	case DtyBlob:
		return "BLOB"
	case DtyBFil:
		return "BFILE"
	case DtyJSON:
		return "JSON"
	case DtyVec:
		return "VECTOR"
	case DtyStamp:
		return "TIMESTAMP"
	case DtyStz:
		return "TIMESTAMP WITH TIME ZONE"
	case DtyIym:
		return "INTERVALYM"
	case DtyIds:
		return "INTERVALDS"
	case DtySitz:
		return "TIMESTAMP WITH LOCAL TIME ZONE"
	case DtyBol:
		return "BOOLEAN"
	default:
		common.Odl.Warn("Do not have name mapping", "type", r.columnContexts[index].DataType)
		return ""
	}
}

// ColumnTypeLength implements RowsColumnTypeLength. It returns the byte length
// for variable-length types when available.
func (r *ttcRows) ColumnTypeLength(index int) (int64, bool) {
	if index < 0 || index >= len(r.columnContexts) {
		return 0, false
	}
	column := r.columnContexts[index]
	switch column.DataType {
	case DtyChr, DtyBin, DtyBuri: // VARCHAR2/NVARCHAR2, RAW, UROWID
		if column.Length > 0 {
			return column.Length, true
		}
	case DtyLng, DtyLbi, DtyClob,
		DtyBlob, DtyBFil, DtyJSON, DtyVec:
		// These types have no declared byte length. A type with locator
		// does not describe the maximum length of the value.
		return math.MaxInt64, true
	}
	// for other types, the length is fixed, hence 0.
	return 0, false
}

// ColumnTypeNullable implements RowsColumnTypeNullable. It returns whether the
// column may be NULL and whether the information is available.
func (r *ttcRows) ColumnTypeNullable(index int) (bool, bool) {
	return r.columnContexts[index].Nullable, true
}

// ColumnTypePrecisionScale implements RowsColumnTypePrecisionScale. It should return
// the precision and scale for decimal types. If not applicable, ok should be false.
func (r *ttcRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	dty := r.columnContexts[index].DataType
	if dty == DtyNum || dty == DtyVnu {
		return r.columnContexts[index].Precision, int64(r.columnContexts[index].Scale), true
	}

	return 0, 0, false
}

// ColumnTypeScanType implements RowsColumnTypeScanType. It returns the Go type
// into which database values will be scanned. LOB columns use any for their
// locator-backed values.
func (r *ttcRows) ColumnTypeScanType(index int) reflect.Type {
	dtype := r.columnContexts[index].DataType
	if dtype == DtyBlob || dtype == DtyClob {
		return reflect.TypeFor[any]()
	}
	if r.columnContexts[index].ScanType == nil {
		decoder, err := r.shelf.GetCodecFactory().getDecoder(dtype)
		if err != nil {
			common.Odl.Warn("Do not have decode mapping", "type", r.columnContexts[index].DataType)
			return reflect.TypeOf([]byte(nil))
		}
		r.columnContexts[index].ScanType = new(decoder.getScanType(r.columnContexts[index]))
	}
	return *r.columnContexts[index].ScanType
}

// ttcRowsRefCursor owns state specific to an already-open server REF CURSOR.
type ttcRowsRefCursor struct {
	*ttcRows
	cursorID       driverCommon.SB4
	cursorExecutor *refCursorExecutor
	fetched        bool
	closed         bool
	closeErr       error
}

// ttcRowsRefCursorImplicitFetch exposes ordered implicit cursors as result sets.
type ttcRowsRefCursorImplicitFetch struct {
	implicitRows     []*ttcRowsRefCursor
	currentResultSet int
	closed           bool
	closeErr         error
	// statement is the Statement that produced these implicit result sets.
	statement *Statement
}

// newRefCursorResultRows adds REF CURSOR ownership and cleanup to base rows.
func newRefCursorResultRows(rows *ttcRows, cursorID driverCommon.SB4) *ttcRowsRefCursor {
	return &ttcRowsRefCursor{ttcRows: rows, cursorID: cursorID}
}

// newRefCursorRows creates a REF CURSOR rows object and associates its fetch
// executor. The rows object owns the executor so a cursor has one fetch path.
func newRefCursorRows(cursorID driverCommon.SB4, columns []columnContext) *ttcRowsRefCursor {
	rows := newRefCursorResultRows(newTTCRows(columns), cursorID)
	rows.cursorExecutor = newRefCursorExecutor(cursorID, columns)
	return rows
}

// attachShelf supplies the shelf for row decoding, cursor cleanup, and fetching.
func (r *ttcRowsRefCursor) attachShelf(shelf *ttiShelf[driverCommon.MessageType]) {
	r.ttcRows.SetShelf(shelf)
	r.cursorExecutor.SetShelf(shelf)
}

// attachSessionContext configures the cursor's fetch executor.
func (r *ttcRowsRefCursor) attachSessionContext(sessCtx *driverCommon.SessionContext) {
	r.cursorExecutor.SetSessionContext(sessCtx)
}

// Next delegates row decoding to the common rows implementation.
func (r *ttcRowsRefCursor) Next(dest []driver.Value) error {
	if r.closed {
		return io.EOF
	}
	return r.ttcRows.Next(dest)
}

// Close queues server cleanup after closing nested cursor values.
func (r *ttcRowsRefCursor) Close() error {
	if r.closed {
		return r.closeErr
	}
	r.closed = true
	for _, row := range r.rowData {
		for _, payload := range row {
			if child, ok := payload.data.(*ttcRowsRefCursor); ok && child != nil {
				if err := child.Close(); err != nil && r.closeErr == nil {
					r.closeErr = err
				}
			}
		}
	}
	if err := r.ttcRows.Close(); err != nil && r.closeErr == nil {
		r.closeErr = err
	}
	if r.cursorID != 0 && r.shelf != nil {
		if err := r.closeServerCursor(); err != nil && r.closeErr == nil {
			r.closeErr = err
		}
	}
	return r.closeErr
}

// closeServerCursor queues the OCCA for the next round trip.
func (r *ttcRowsRefCursor) closeServerCursor() error {
	msg, err := r.shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIPFN, occa)
	if err != nil {
		return err
	}
	msg.(*tTIOcca).setCursorIDs([]driverCommon.UB4{driverCommon.UB4(r.cursorID)})
	if err = r.shelf.GetMessageStreamer().Push(context.Background(), msg); err != nil {
		return err
	}
	r.shelf.removeRefCursor(r)
	r.cursorID = 0
	return nil
}

// Fetch obtains data for an opened REF CURSOR exactly once.
func (r *ttcRowsRefCursor) Fetch(ctx context.Context) error {
	if r.fetched {
		return nil
	}
	if !r.shelf.hasRefCursor(r) {
		return common.NewOracleError(oracleErrors.RefCursorConnectionMismatch, nil)
	}
	if err := r.cursorExecutor.Fetch(ctx, r); err != nil {
		return err
	}
	r.fetched = true
	return nil
}

// retainPrefetchedLOBs registers all owners before any shared LOB can be
// released. Later cursors still need cleanup if an earlier locator is invalid.
func retainPrefetchedLOBs(resultSets []*ttcRowsRefCursor) error {
	var firstErr error
	for _, resultSet := range resultSets {
		if resultSet != nil && resultSet.fetched {
			if err := resultSet.retainTemporaryLOBs(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// releaseImplicitLOBs releases buffered LOBs when no rows reach the caller.
// It leaves cursor ownership and server cursor cleanup unchanged.
func releaseImplicitLOBs(resultSets []*ttcRowsRefCursor) {
	for _, cursor := range resultSets {
		if cursor != nil && cursor.fetched {
			cursor.releaseTemporaryLOBs()
		}
	}
}

// newImplicitResultRows prepares the implicit cursors for Rows.NextResultSet.
// Deferred fetches register their own LOBs through runQuery.
func newImplicitResultRows(ctx context.Context, resultSets []*ttcRowsRefCursor) (driver.RowsNextResultSet, error) {
	if err := retainPrefetchedLOBs(resultSets); err != nil {
		releaseImplicitLOBs(resultSets)
		return nil, err
	}
	for _, resultSet := range resultSets {
		if resultSet != nil && !resultSet.fetched {
			if err := resultSet.Fetch(ctx); err != nil {
				releaseImplicitLOBs(resultSets)
				return nil, err
			}
		}
	}
	return &ttcRowsRefCursorImplicitFetch{implicitRows: resultSets}, nil
}

// getActive returns the implicit result set selected by currentResultSet. It
// returns nil after the final result set has been consumed.
func (r *ttcRowsRefCursorImplicitFetch) getActive() *ttcRowsRefCursor {
	if r.currentResultSet < len(r.implicitRows) {
		return r.implicitRows[r.currentResultSet]
	}
	return nil
}

// Columns returns the column names of the active implicit result set. It
// returns nil when there is no active result set.
func (r *ttcRowsRefCursorImplicitFetch) Columns() []string {
	if rows := r.getActive(); rows != nil {
		return rows.Columns()
	}
	return nil
}

// ColumnTypeDatabaseTypeName returns the Oracle type in the active result set.
func (r *ttcRowsRefCursorImplicitFetch) ColumnTypeDatabaseTypeName(index int) string {
	return r.getActive().ColumnTypeDatabaseTypeName(index)
}

// ColumnTypeLength returns the column length in the active result set.
func (r *ttcRowsRefCursorImplicitFetch) ColumnTypeLength(index int) (int64, bool) {
	return r.getActive().ColumnTypeLength(index)
}

// ColumnTypeNullable reports whether the active column accepts SQL NULL.
func (r *ttcRowsRefCursorImplicitFetch) ColumnTypeNullable(index int) (bool, bool) {
	return r.getActive().ColumnTypeNullable(index)
}

// ColumnTypePrecisionScale returns numeric metadata for the active result set.
func (r *ttcRowsRefCursorImplicitFetch) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	return r.getActive().ColumnTypePrecisionScale(index)
}

// ColumnTypeScanType returns the Go scan type for the active result set.
func (r *ttcRowsRefCursorImplicitFetch) ColumnTypeScanType(index int) reflect.Type {
	return r.getActive().ColumnTypeScanType(index)
}

// Next reads the next row from the active implicit result set. It returns
// io.EOF when this wrapper is closed, there is no active result set, or the
// active result set has no more rows.
func (r *ttcRowsRefCursorImplicitFetch) Next(dest []driver.Value) error {
	if r.closed {
		return io.EOF
	}
	if rows := r.getActive(); rows != nil {
		return rows.Next(dest)
	}
	return io.EOF
}

// HasNextResultSet reports whether another implicit result set follows the
// currently active result set.
func (r *ttcRowsRefCursorImplicitFetch) HasNextResultSet() bool {
	return r.currentResultSet+1 < len(r.implicitRows)
}

// NextResultSet advances to the next implicit result set. It returns io.EOF
// when the active result set is already the last one.
func (r *ttcRowsRefCursorImplicitFetch) NextResultSet() error {
	if !r.HasNextResultSet() {
		return io.EOF
	}
	r.currentResultSet++
	return nil
}

// attachStatement records the Statement on the wrapper and shares the caller's
// query context with each implicit result set for subsequent locator reads.
//
// Parameters:
//   - ctx: caller's query context.
//   - stmt: statement that produced the implicit result sets.
func (r *ttcRowsRefCursorImplicitFetch) attachStatement(ctx context.Context, stmt *Statement) {
	if r.closed {
		return
	}
	r.statement = stmt
	stmt.openRows++
	for _, rows := range r.implicitRows {
		if rows != nil && rows.ttcRows != nil {
			rows.lifecycle.ctx = ctx
		}
	}
}

// Close closes every implicit result set, retaining the first close error for
// later calls. Closing this wrapper more than once is idempotent.
func (r *ttcRowsRefCursorImplicitFetch) Close() error {
	if r.closed {
		return r.closeErr
	}
	r.closed = true
	stmt := r.statement
	r.statement = nil
	for _, rows := range r.implicitRows {
		if rows != nil {
			if err := rows.Close(); err != nil && r.closeErr == nil {
				r.closeErr = err
			}
		}
	}
	if stmt != nil {
		if r.closeErr != nil {
			// A failed child cursor close leaves the stream unsafe for more requests.
			stmt.resetCursor()
			stmt.shelf.getEventService().post(streamerStaleEvent, nil)
		}
		if err := stmt.detachRows(); r.closeErr == nil {
			r.closeErr = err
		}
	}
	return r.closeErr
}

// ttcResult implements database/sql/driver.Result, used for DML or exec results.
type ttcResult struct {
	rowsAffected int64
	shelf        *ttiShelf[driverCommon.MessageType]
}

// RowsAffected returns the number of rows affected by the last exec.
func (r *ttcResult) RowsAffected() (int64, error) {
	return r.rowsAffected, nil
}

// LastInsertId reports that Oracle does not support retrieving a last insert ID
// through this driver path and returns a shelf-localized error.
func (r *ttcResult) LastInsertId() (int64, error) {
	return 0, r.shelf.LocalizeError(common.NewOracleError(oracleErrors.UnsupportedFeature, nil, "LastInsertId"))
}
