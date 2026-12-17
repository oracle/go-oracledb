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
	"database/sql"
	"database/sql/driver"
	sqldriver "database/sql/driver"
	"errors"
	"reflect"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// Internal AL8I4 flags used in oall8Options[9]
const (
	_al8exGetPidmlrc                 driverCommon.UB4 = 0x4000   // per Iter DML Row Count mode
	_al8exImplResultsClient          driverCommon.UB4 = 0x8000   // client for implicit results
	_al8exPrefetchEachImplicitCursor driverCommon.UB4 = 0x400000 // for pl/sql enable implicit cursor fetch if the server supports it.
)

/*
QueryWithContext executes a read-only SQL query and returns a streaming
database/sql/driver.Rows.

Implementations:
  - Must honor ctx cancellation and deadlines; network I/O and server work should
    be aborted promptly when ctx is done.
  - Interpret args as positional bind values aligned with placeholders in query.
    Values should already be convertible to database/sql/driver.Value by the caller.
  - Typical TTC-based implementations build and push an OALL8/OEXFEN request, push TTIRXD
    rows for bind payloads when present, flush the stream, and pull TTIDCB/TTIBVC/
    TTIRXD messages until completion.

Contract:
  - The returned Rows streams result data; callers must iterate to completion and
    call Close to release resources.
  - The passed query host the request cursor Id that would be updated after round-trips

Parameters:
- ctx: request-scoped context for cancellation and timeouts.
- query: SQL qualified query
- args: named values ([]driver.NamedValue); may be empty.

Returns:
- driver.Rows on success (the caller must Close it).
- error on failure (e.g., factory/push/flush/pull issues or server-side errors).
*/
type QueryWithContext interface {
	// QueryContext defines the ability to execute a query with context and positional args.
	// returns:
	//   - the selected rows
	//   - the cursor ID for this request
	//   - error if request has failed
	QueryContext(ctx context.Context, query *qualifiedSQLStatement, args []driver.NamedValue) (driver.Rows, error)
}

/*
ExecWithContext executes a non-query SQL statement and returns a
database/sql/driver.Result.

Implementations:
  - Must honor ctx cancellation and deadlines; underlying operations should stop
    promptly when ctx is done.
  - Interpret args as positional bind values aligned with placeholders in query.
  - Typical TTC-based implementations build and push an OALL8 request, push TTIRXD
    rows if binds exist, flush the stream, and pull TTIOER to detect completion.
    For DML, implementations may expose rows-affected metadata when available.

Contract:
- Intended for DML/DDL/PL/SQL statements that do not produce a result set.
- Should return a Result that may include RowsAffected when provided by the server.
- The passed query host the request cursor Id that would be updated after round-trips

Parameters:
- ctx: request-scoped context for cancellation and timeouts.
- query: SQL qualified query.
- args: named values ([]driver.NamedValue); may be empty.

Returns:
- driver.Result on success.
- error on failure (e.g., factory/push/flush/pull issues or server-side errors).
*/
type ExecWithContext interface {
	// ExecContext defines the ability to execute a statement with context and positional args.
	ExecContext(ctx context.Context, query *qualifiedSQLStatement, args []driver.NamedValue) (driver.Result, error)
}

// statementProcessor provides common state shared by all statement executors
// (SELECT, DML, OTHER, PL/SQL), including shelf reference, OALL8 options and flags.
type statementProcessor struct {
	shelf        *ttiShelf[driverCommon.MessageType] // Message shelf used to get factory/streamer/marshaller/codec-factory for statement execution.
	sessCtx      *driverCommon.SessionContext        // The session context used to get the session character set
	opts         driverCommon.UB4                    // OALL8 option bitmask (parse/execute/commit/no-PLSQL/binds-present flags etc).
	al8i4        []driverCommon.UB4                  // AL8I4 options vector attached to OALL8 (iterations, select flag, extra protocol flags).
	previousOacs []driverCommon.Marshallable         // Cached OACs from previous execution of the statement.
	logger       *common.OracleLogger
}

func (e *statementProcessor) notify(event eventType, data eventData) {
	common.Odl.Fine("statementProcessor.notify", "evt", event)
	if event == drcpAttachedSessionChangedEvent {
		// remote session have changed. all open cursors are now invalid
		// next execution of this statement should start over.
		common.Odl.Fine("adding statementParsedByServer flag")
		e.opts |= statementParsedByServer
	}
}

// SetShelf injects the message shelf used by the SELECT executor.
func (e *statementProcessor) SetShelf(s *ttiShelf[driverCommon.MessageType]) { e.shelf = s }

// SetSessionContext injects the session context used by the executor.
func (e *statementProcessor) SetSessionContext(sessCtx *driverCommon.SessionContext) {
	e.sessCtx = sessCtx
}

// statementExecutorSelect implements queries and statements for SELECTs.
type statementExecutorSelect struct {
	statementProcessor
	resultMetadata selectResultMetadata
}

// selectResultMetadata owns the column descriptors for a SELECT statement.
// Oracle may omit DCB metadata on OEXFEN re-execution, so these descriptors are
// retained across executions of the statement.
type selectResultMetadata struct {
	columns []columnContext
}

// columnCount returns the number of columns described by the cached metadata.
// Deriving the count from the slice keeps both values consistent.
func (m selectResultMetadata) columnCount() driverCommon.UB4 {
	return driverCommon.UB4(len(m.columns))
}

// replace updates the cached result metadata from a newly received DCB
// description. It copies the top-level slice so later changes to the source
// slice cannot alter the cache.
func (m *selectResultMetadata) replace(columns []columnContext) {
	m.columns = append(m.columns[:0], columns...)
}

// queryRunState contains state whose lifetime is one runQuery invocation. BVC
// carry data, LOB metadata, and rows must never be reused by a later protocol
// round trip.
type queryRunState struct {
	rowCount   driverCommon.UB4
	bvcColSent *driverCommon.BitSet
	bvcFound   bool
	// prevRow retains complete column payloads for BVC carry.
	prevRow []columnPayload
	rows    *ttcRows
}

// newQueryRunState creates clean row and BVC state for one runQuery invocation.
// When result metadata is already cached, it also creates a fresh rows object
// so an OEXFEN response can be decoded without receiving another DCB message.
func (e *statementExecutorSelect) newQueryRunState() *queryRunState {
	if len(e.resultMetadata.columns) == 0 {
		return &queryRunState{}
	}
	rows := newTTCRows(e.resultMetadata.columns)
	rows.SetShelf(e.shelf)
	return &queryRunState{rows: rows}
}

// newStatementExecutorSelect constructs a SELECT executor with server-parse and execute flags,
// initializes AL8I4 for SELECT, and disables PL/SQL mode.
func newStatementExecutorSelect() *statementExecutorSelect {
	return &statementExecutorSelect{
		statementProcessor: statementProcessor{logger: common.OdlT("ExecutorSelect")},
	}
}

// refCursorExecutor fetches rows for an already-open server REF CURSOR.
type refCursorExecutor struct {
	selectExecutor *statementExecutorSelect
	cursorID       driverCommon.SB4
}

// newRefCursorExecutor constructs a cursor fetch executor. Dependencies are injected after construction.
func newRefCursorExecutor(cursorID driverCommon.SB4, columns []columnContext) *refCursorExecutor {
	executor := &refCursorExecutor{selectExecutor: newStatementExecutorSelect(), cursorID: cursorID}
	executor.selectExecutor.resultMetadata = selectResultMetadata{columns: append([]columnContext(nil), columns...)}
	return executor
}

// SetShelf injects the connection shelf and records this cursor as connection-owned.
func (e *refCursorExecutor) SetShelf(shelf *ttiShelf[driverCommon.MessageType]) {
	e.selectExecutor.SetShelf(shelf)
}

// SetSessionContext injects the session context used by the fetch execution.
func (e *refCursorExecutor) SetSessionContext(session *driverCommon.SessionContext) {
	e.selectExecutor.SetSessionContext(session)
}

// Fetch reads the opened server cursor through the normal SELECT protocol path
// and stores the returned data in rows.
func (e *refCursorExecutor) Fetch(ctx context.Context, rows *ttcRowsRefCursor) error {
	// The statement is already executed, the next operation is fetch only.
	e.selectExecutor.opts = fetchRows | noPLSQLMode
	e.selectExecutor.al8i4 = buildAl8i4(_maxfetchSize, true, 0, 0)
	// LOB decoders expect prefetch metadata even when the payload is empty.
	// Define these cursors just as a SELECT would before its first fetch.
	config := executionMessageConfig{functionType: oAll8}
	for _, column := range e.selectExecutor.resultMetadata.columns {
		if column.DataType == DtyBlob || column.DataType == DtyClob {
			e.selectExecutor.opts |= defineColumnsProvided
			config.defineOACs = e.selectExecutor.buildDefineOACs()
			break
		}
	}
	messages, err := e.selectExecutor.createMessages(
		&qualifiedSQLStatement{cursorID: e.cursorID}, nil, config,
	)
	if err != nil {
		return common.NewOracleError(oracleErrors.RunQueryError, err, "create-messages")
	}
	// Fetch the rows. The ignored argument is the cursor ID, which won't be resent.
	state, _, err := e.selectExecutor.runQuery(ctx, messages)
	if err != nil && !isNoDataFoundError(err) {
		return err
	}
	if state != nil && state.rows != nil {
		rows.rowData = state.rows.rowData
		rows.temporaryLOBs = state.rows.temporaryLOBs
		rows.numOfRows = state.rows.numOfRows
	}
	return nil
}

// refCursorRowsExecutor returns an already-decoded REF CURSOR through the query path.
type refCursorRowsExecutor struct{}

// newRefCursorRowsExecutor creates the internal query executor that returns an
// already-decoded REF CURSOR through database/sql's normal rows path.
func newRefCursorRowsExecutor() *refCursorRowsExecutor { return &refCursorRowsExecutor{} }

// QueryContext validates and returns the single driver.Rows argument supplied
// by the REF CURSOR wrapper query. No SQL is sent because the cursor was
// already fetched on its owning connection.
func (*refCursorRowsExecutor) QueryContext(_ context.Context, _ *qualifiedSQLStatement, args []driver.NamedValue) (driver.Rows, error) {
	if len(args) != 1 {
		return nil, common.NewOracleError(oracleErrors.StatementParsingInvalidArgCount, nil, len(args), 1)
	}
	rows, ok := args[0].Value.(driver.Rows)
	if !ok || rows == nil {
		return nil, common.NewOracleError(oracleErrors.InvalidRefCursorArgument, nil)
	}
	return rows, nil
}

// statementExecutorExec executes the statement.
type statementExecutorExec struct {
	statementProcessor
	_currentRank        driverCommon.UB4 // currentRank represents current row in processing, incremented at each execution
	numberOfInOutParams int              // Number of IN OUT bind positions detected for the current execution.
	outDestPtrs         []any            // Destination pointers that receive decoded OUT or RETURNING values.
	outColumnContexts   []columnContext  // Decoder contexts derived from bind OAC metadata for returned values.
}

// runExecResult contains the statement cursor, execution result, and implicit
// result sets returned by one execution.
type runExecResult struct {
	cursorID     driverCommon.SB4
	result       driver.Result
	implicitRows []*ttcRowsRefCursor
}

// freePrefetchedLOBs accounts for shared locators across all prefetched
// results before releasing them, even if one locator was invalid.
func (r *runExecResult) freePrefetchedLOBs() error {
	err := retainPrefetchedLOBs(r.implicitRows)
	releaseImplicitLOBs(r.implicitRows)
	return err
}

// initializeImplicitResultRows attaches REF CURSORs decoded by TTIIMPLRES to
// the current physical connection after unmarshalling. This keeps connection
// services out of the message decoder while ensuring rows, deferred fetch
// executors, and nested REF CURSORs use the connection that returned them.
func (e *statementExecutorExec) initializeImplicitResultRows(implres *tTIimplres) {
	for _, cursor := range implres.getRefCursorRows() {
		if cursor == nil {
			continue
		}
		cursor.attachShelf(e.shelf)
		cursor.attachSessionContext(e.sessCtx)
		e.shelf.addRefCursor(cursor)
	}
}

/*
initExecRunner resets and rebuilds the DML execution state related to OUT, IN OUT,
and RETURNING binds for the current execution.

Description:
  - Clears counters and cached slices that store per-execution RETURNING/OUT bind state.
  - Scans the provided bind arguments for sql.Out values and records their destination
    pointers, IN OUT status, and codec-derived column metadata.
  - Enables the protocol options required for DML RETURNING when at least one OUT bind
    is present so the server returns the IOV vector and treats the statement as capable
    of returning bind values.

Parameters:
  - args: ordered bind values for the current execution.

Notes:
  - Metadata extraction from getBindOac is best-effort; if it fails, the execution
    still proceeds without populating the corresponding output column context.
*/
func (e *statementExecutorExec) initExecRunner(args []sqldriver.Value) {
	// Reset per-execution counters and cached destinations before inspecting new binds.
	// the pointer type to an outDestPtrs may change during re-execution. Reset and
	// rebuild the contexts and pointers
	e.numberOfInOutParams = 0
	e.outDestPtrs = e.outDestPtrs[:0]
	e.outColumnContexts = e.outColumnContexts[:0]

	codecFactory := e.shelf.GetCodecFactory()
	for outIndex, arg := range args {
		// Only sql.Out binds participate in DML RETURNING / OUT parameter handling.
		if outArg, ok := arg.(sql.Out); ok {
			e.outDestPtrs = append(e.outDestPtrs, outArg.Dest)
			if outArg.In {
				e.numberOfInOutParams++
			}

			// Capture decoder-relevant metadata from the bind OAC when it is available.
			bindOac, err := codecFactory.getBindOac(extractBindValueMetadata(outArg), 0)
			if err == nil {
				if oac, ok := bindOac.(*tTIoac); ok {
					e.outColumnContexts = append(e.outColumnContexts, columnContext{
						Index:       outIndex,
						DataType:    int16(oac.dataType),
						isOutBind:   true,
						Precision:   int64(oac.precision),
						Scale:       int8(oac.scale),
						CharsetForm: uint8(oac.characterSetForm),
						CharsetID:   uint16(oac.characterSetID),
					})
				}
			}
			continue
		}
	}

	// DML with OUT/RETURNING binds must request the IOV vector and disable noPLSQLMode.
	if len(e.outDestPtrs) > 0 {
		e.opts &= ^noPLSQLMode
		e.opts = e.opts | returnIOVVector
	}
}

// statementExecutorDML implements queries and statements for DMLs.
type statementExecutorDML struct {
	statementExecutorExec
}

// newStatementExecutorDML constructs a DML executor with server-parse, execute and
// commit-after-execution flags, and initializes AL8I4 for DML.
func newStatementExecutorDML() *statementExecutorDML {
	return &statementExecutorDML{
		statementExecutorExec: statementExecutorExec{
			statementProcessor: statementProcessor{
				opts:   driverCommon.UB4(statementParsedByServer | executeStatement | commitAfterExecution | noPLSQLMode),
				al8i4:  buildAl8i4(1, false, _al8exImplResultsClient|_al8exGetPidmlrc, 1),
				logger: common.OdlT("ExecutorDML"),
			},
			_currentRank: 1,
		},
	}
}

// statementExecutorOthers implements queries and statements for other statement types (DDL/other).
type statementExecutorOthers struct {
	statementExecutorExec
}

// newStatementExecutorOthers constructs an executor for DDL/OTHER statements with
// commit-after-execution and initializes AL8I4 for non-SELECT/PLSQL flows.
func newStatementExecutorOthers() *statementExecutorOthers {
	return &statementExecutorOthers{
		statementExecutorExec: statementExecutorExec{
			statementProcessor: statementProcessor{
				opts:   driverCommon.UB4(statementParsedByServer | executeStatement | commitAfterExecution | noPLSQLMode),
				al8i4:  buildAl8i4(1, false, _al8exImplResultsClient, 1),
				logger: common.OdlT("ExecutorOthers"),
			},
			_currentRank: 1,
		},
	}
}

// statementExecutorPlSql implements execution for PL/SQL calls (BEGIN/DECLARE/CALL).
// Unlike DML/Others, it does NOT set the noPLSQLMode flag in opts.
type statementExecutorPlSql struct {
	statementExecutorExec
}

func newStatementExecutorPlSql() *statementExecutorPlSql {
	return &statementExecutorPlSql{
		statementExecutorExec: statementExecutorExec{
			statementProcessor: statementProcessor{
				opts:   driverCommon.UB4(statementParsedByServer | executeStatement | commitAfterExecution),
				al8i4:  buildAl8i4(1, false, _al8exImplResultsClient, 1),
				logger: common.OdlT("ExecutorPlSql"),
			},
			_currentRank: 1,
		},
	}
}

// QueryContext executes PL/SQL that returns implicit result sets through
// DBMS_SQL.RETURN_RESULT. database/sql exposes those cursors through its normal
// Rows.NextResultSet API.
func (e *statementExecutorPlSql) QueryContext(ctx context.Context, query *qualifiedSQLStatement, args []driver.NamedValue) (sqldriver.Rows, error) {
	// Resolve arguments against the unique PL/SQL bind names, including OUT binds.
	binds, err := extractInputBindValuesForPlSql(query.binds, args)
	if err != nil {
		return nil, err
	}
	// Rebuild bind state for this execution.
	e.initExecRunner(binds)
	// Set the prefetch option before building OALL8 when the server supports it.
	prefetchEnabled := e.enableImplicitResultPrefetch()
	e.initForTransaction()
	config := executionMessageConfig{functionType: oAll8}
	if prefetchEnabled {
		rowsToFetchCount := driverCommon.UB4(implicitResultPrefetchRowCount)
		config.rowsToFetchCount = rowsToFetchCount
	}
	messages, err := e.createMessages(query, binds, config)
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.RunExecError, err, "create-messages")
	}
	// Execute the block, assign OUT binds, and collect its implicit result cursors.
	e.registerPlSqlCallbacks(ctx, len(binds))
	execResult, err := e.runExec(ctx, messages)
	// Remove PL/SQL callbacks before fetching the returned cursors as SELECTs.
	e.unregisterPlSqlCallbacks()
	if err != nil {
		return nil, err
	}
	// Retain the PL/SQL statement cursor for subsequent executions.
	query.cursorID = execResult.cursorID
	// Fetch cursors that were not prefetched and expose the ordered result sets.
	return newImplicitResultRows(ctx, execResult.implicitRows)
}

// isNoDataFoundError reports whether err is Oracle's end-of-fetch signal.
// NoDataFound is handled as a completed query round trip rather than a fatal
// execution error because the returned state may contain valid rows.
func isNoDataFoundError(err error) bool {
	if err == nil {
		return false
	}
	sqlErr, ok := err.(oracleErrors.SQLError)
	return ok && sqlErr.ErrorCode() == string(oracleErrors.NoDataFound)
}

// QueryContext builds and submits an OALL8 request for SELECT statements and
// runs the TTC pipeline to fetch rows.
func (e *statementExecutorSelect) QueryContext(ctx context.Context, query *qualifiedSQLStatement, namedValues []driver.NamedValue) (sqldriver.Rows, error) {
	var err error
	// validate the arguments against the parsed bind placeholders.
	args, err := extractInputBindValues(query.binds, namedValues)
	if err != nil {
		return nil, err
	}
	e.opts = e.buildOAll8Options(false)
	e.al8i4 = buildAl8i4(0, true, _al8exImplResultsClient, e.opts&statementParsedByServer)
	messages, err := e.createMessages(query, args, executionMessageConfig{functionType: oExfen})
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.RunQueryError, err, "create-messages")
	}
	state, cursorID, err := e.runQuery(ctx, messages)
	// if the server returned any error other than common.NoDataFound
	// return it back to the user.
	if err != nil && !isNoDataFoundError(err) {
		return nil, err
	}
	if _, usesOALL8 := messages[0].(*tTIOall); usesOALL8 {
		query.cursorID = cursorID
	}
	// If rows were returned, or the server reported NoDataFound, this execution
	// is complete and no define/fetch round trip is required.
	if err != nil || (state.rows != nil && state.rows.numOfRows > 0) {
		return state.rows, nil
	}
	// define needs to be sent in other cases
	e.opts = e.buildOAll8Options(true)
	e.al8i4 = buildAl8i4(_maxfetchSize, true, 0, e.opts&statementParsedByServer)
	messages, err = e.createMessages(query, nil, executionMessageConfig{
		functionType: oAll8,
		defineOACs:   e.buildDefineOACs(),
	})
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.RunQueryError, err, "create-messages")
	}
	state, _, err = e.runQuery(ctx, messages)
	// if the server returned any error other than common.NoDataFound
	// return it back to the user.
	if err != nil && !isNoDataFoundError(err) {
		return nil, err
	}
	return state.rows, nil
}

// executionMessageConfig carries OALL8 settings applied while a request is
// constructed. A zero rowsToFetchCount retains OALL8's normal fetch setup.
type executionMessageConfig struct {
	functionType     driverCommon.FunctionType
	currentRank      driverCommon.UB4
	rowsToFetchCount driverCommon.UB4
	defineOACs       []driverCommon.Marshallable
}

// createMessages builds all TTC messages for one execution in wire order: the
// OALL8 or OEXFEN request first, followed by one TTIRXD message per bind row.
// It builds bind OACs only when input values are supplied; follow-up requests
// such as SELECT define/fetch carry only the metadata in config.
func (e *statementProcessor) createMessages(query *qualifiedSQLStatement, args []sqldriver.Value, config executionMessageConfig) ([]driverCommon.Message[driverCommon.MessageType], error) {
	var (
		metadata []bindValueMetadata
		rows     [][]driverCommon.B1Array
		oacs     []driverCommon.Marshallable
	)
	if len(args) > 0 {
		var err error
		metadata = extractBindMetadata(args)
		rows, err = e.encodeBindValues(args, metadata)
		if err != nil {
			return nil, err
		}
		oacs, err = e.prepareOACs(rows, metadata)
		if err != nil {
			return nil, err
		}
	}
	// Executing without a cursor requires the SQL text for a fresh parse.
	// no cursor ID can be for first execution or when DRCP is used (see IsValid()).
	if query.cursorID == 0 && e.opts&executeStatement != 0 {
		e.opts |= statementParsedByServer
	}

	sendOACs := query.cursorID == 0 || e.needToSendOACs(oacs)
	functionType := config.functionType
	if sendOACs {
		functionType = oAll8
	}

	var (
		message driverCommon.Message[driverCommon.MessageType]
		err     error
	)
	if functionType == oAll8 {
		message, err = e.createOAll8Message(query, oacs, sendOACs, config)
	} else {
		message, err = e.createOexfenMessage(query)
	}
	if err != nil {
		return nil, err
	}
	// The negotiated threshold is shared by every bind in this message batch.
	maxBindByteSize := rxdBindDeferByteLimit(e.shelf.GetCapabilities())
	// Build the ordinary-then-deferred wire order once; bind metadata and OACs
	// are shared by every row.
	bindOrder := bindPayloadOrder(metadata, oacs, query.kind, maxBindByteSize)
	messages := []driverCommon.Message[driverCommon.MessageType]{message}
	for _, row := range rows {
		bindMessage, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIRXD)
		if err != nil {
			return nil, err
		}
		bindValues := make([]encodedBindValue, len(row))
		for i, payload := range row {
			bindValues[i] = encodedBindValue{payload: payload, metadata: metadata[i]}
		}
		bindMessage.(*tTIrxd).setBindValues(bindValues, bindOrder)
		messages = append(messages, bindMessage)
	}
	return messages, nil
}

// createOAll8Message constructs an OALL8 request. It includes bind OACs only
// when they must be sent and includes define OACs for a SELECT define/fetch.
func (e *statementProcessor) createOAll8Message(query *qualifiedSQLStatement, oacs []driverCommon.Marshallable, sendOACs bool, config executionMessageConfig) (driverCommon.Message[driverCommon.MessageType], error) {
	e.logger.Fine("createOAll8Message: called", "stmt", query)
	message, err := e.shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIFUN, oAll8)
	if err != nil {
		e.logger.Error("createOAll8Message: GetMessageForFunction failed", "error", err, "stage", "get-oall8")
		return nil, err
	}

	oall := message.(*tTIOall)
	oall.setOptions(e.opts)
	oall.setMaxLength(maxLength)
	oall.setRowsToFetch()
	oall.setDefCols(0)
	if e.opts&statementParsedByServer != 0 {
		oall.setSQL(query.query)
	}
	oall.setOall8Options(e.al8i4)
	oall.setCursorID(query.cursorID)
	if oacs != nil {
		oall.setNumberOfBindPositions(driverCommon.SB4(len(oacs)))
		if sendOACs {
			oall.setBindOACs(oacs)
			oall.setOptions(e.opts | bindValuesPresent)
		}
		e.previousOacs = oacs
	}
	oall.setCurrentRank(config.currentRank)
	if config.rowsToFetchCount != 0 {
		oall.setRowsToFetchCount(config.rowsToFetchCount)
	}
	if config.defineOACs != nil {
		// Define/fetch carries descriptors for the columns discovered in the
		// initial DCB response. Reset the initial request's rows-to-fetch setup
		// so this OALL8 performs the define/fetch round trip.
		oall.setDefCols(driverCommon.SB4(len(config.defineOACs)))
		oall.setDefineOACs(config.defineOACs)
		oall.resetRowsToFetch()
	}
	return message, nil
}

// createOexfenMessage constructs an OEXFEN request that reuses the server
// cursor and previously established bind metadata.
func (e *statementProcessor) createOexfenMessage(query *qualifiedSQLStatement) (driverCommon.Message[driverCommon.MessageType], error) {
	e.logger.Fine("createOexfenMessage: called", "stmt", query)
	message, err := e.shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIFUN, oExfen)
	if err != nil {
		e.logger.Error("createOexfenMessage: GetMessageForFunction failed", "error", err, "stage", "get-oexfen")
		return nil, err
	}
	oexfen := message.(*tTIOexfen)
	oexfen.setOptions(e.opts)
	oexfen.setFetchSize()
	oexfen.setCursorID(query.cursorID)
	return message, nil
}

/*
buildOAll8Options returns the OALL8 option bitmask for the current SELECT phase.

Description:
  - During the initial parse/execute round-trip, the executor requests server-side
    parse and statement execution without sending defines.
  - During the follow-up define/fetch round-trip, the executor switches to fetch mode
    and indicates that column define metadata is included in the OALL8 payload.
  - Both paths force noPLSQLMode because this executor only handles SELECT statements.

Parameters:
  - isDefine: true when building the follow-up fetch request that carries define OACs;
    false for the initial parse/execute request.

Returns:
  - common.UB4: OALL8 options appropriate for either parse/execute or define/fetch.
*/
func (e *statementExecutorSelect) buildOAll8Options(isDefine bool) driverCommon.UB4 {
	if isDefine {
		return fetchRows | defineColumnsProvided | noPLSQLMode
	}
	return statementParsedByServer | executeStatement | noPLSQLMode
}

// buildDefineOACs creates descriptors for the SELECT define/fetch round trip
// from column metadata received in the initial DCB response. Connection
// properties provide the LOB prefetch size used by define builders.
func (e *statementExecutorSelect) buildDefineOACs() []driverCommon.Marshallable {
	defines := make([]driverCommon.Marshallable, len(e.resultMetadata.columns))
	drvConfig := e.shelf.GetDriverConfig()
	for i, colContext := range e.resultMetadata.columns {
		defines[i] = e.shelf.GetCodecFactory().getDefineOac(colContext.DataType, colContext, drvConfig)
		// Retain the actual define mode for later fetches and prepared re-execution.
		if colContext.DataType == DtyBlob || colContext.DataType == DtyClob {
			oac, ok := defines[i].(*tTIoac)
			e.resultMetadata.columns[i].lobMetadataOnly = ok && oac.flagsContinuation&uacflsz != 0 && oac.codepointLengthLimit == 0
		}
	}
	return defines
}

// ExecContext executes a DML statement (INSERT/UPDATE/DELETE). It builds an OALL8 request,
func (e *statementExecutorDML) ExecContext(ctx context.Context, query *qualifiedSQLStatement, namedValues []driver.NamedValue) (sqldriver.Result, error) {
	// validate the arguments against the parsed bind placeholders.
	args, err := extractInputBindValues(query.binds, namedValues)
	if err != nil {
		return nil, err
	}

	if query.cursorID == 0 {
		// A new cursor needs the SQL and its bind descriptors.
		// entering that method with cursorID == 0 may denote two situation
		//  - we are here for the first time
		//  - we are preforming further execution with DRCP enabled. When DRCP is on, we have to clear
		//    cursor IDs when the connection goest back to the pool (see IsValid() method).
		//    When that's done we have to  ensure that statement execution (parsing etc.. )
		//    will start over.
		e._currentRank = 1
	}

	e.initExecRunner(args)
	e.initForTransaction()
	rank := e._currentRank
	messages, err := e.createMessages(query, args, executionMessageConfig{
		functionType: oAll8,
		currentRank:  rank,
	})
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.RunExecError, err, "create-messages")
	}

	e._currentRank++

	e.registerDMLCallbacks(ctx, len(args))
	defer e.unregisterDMLCallbacks()
	execResult, err := e.runExec(ctx, messages)
	if err != nil {
		return nil, err
	}
	query.cursorID = execResult.cursorID
	return execResult.result, nil
}

// unregisterDMLCallbacks removes the DML-specific TTC callbacks registered for statement execution.
func (e *statementExecutorDML) unregisterDMLCallbacks() {
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	stmr.UnRegisterPreUnmarshallCallback(TTIRPA)
	stmr.UnRegisterPreUnmarshallCallback(TTIRXD)
	stmr.UnRegisterPreUnmarshallCallback(TTIIOV)
	stmr.UnRegisterPostUnmarshallCallback(TTIIOV)
}

// initForTransaction when in a transaction it removes the auto-commit flag of
// the statement execution message
func (e *statementProcessor) initForTransaction() {
	if e.shelf.isInTransaction() {
		e.opts &= ^commitAfterExecution
	}
}

/*
buildAl8i4 creates the AL8I4 options vector used by the OALL8 request.

Description:
  - Populates the 13-element AL8I4 array with server-parse indicator, iteration count,
    SCN placeholders, SELECT flag, and additional bit flags.

Parameters:
- iterations: Number of iterations (rows of binds) to execute.
- selectStmt: Whether the statement is a SELECT (affects AL8I4[7]).
- flags: Bitmask of AL8I4 extra flags (stored in AL8I4[9]).

Returns:
- []common.UB4: Fully initialized AL8I4 vector.
*/
func buildAl8i4(iterations driverCommon.UB4, selectStmt bool, flags driverCommon.UB4, parseOption driverCommon.UB4) []driverCommon.UB4 {
	common.Odl.Fine("buildAl8i4: called",
		"iterations", iterations, "select", selectStmt, "flags", flags)
	al := make([]driverCommon.UB4, 13)
	al[0] = parseOption // server needs to parse
	al[1] = iterations
	al[5] = 0 // SCN lo
	al[6] = 0 // SCN hi
	if selectStmt {
		al[7] = 1
	}
	al[9] = flags
	al[11] = 0
	return al
}

// extractBindMetadata returns normalized metadata for the ordered bind values.

func extractBindMetadata(args []sqldriver.Value) []bindValueMetadata {
	metadata := make([]bindValueMetadata, len(args))
	for i, value := range args {
		metadata[i] = extractBindValueMetadata(value)
	}
	return metadata
}

// encodeBindValues encodes one bind row from raw values and their normalized metadata.
func (e *statementProcessor) encodeBindValues(args []sqldriver.Value, metadata []bindValueMetadata) ([][]driverCommon.B1Array, error) {
	rows := make([][]driverCommon.B1Array, 1)
	rows[0] = make([]driverCommon.B1Array, len(args))
	for i, value := range args {
		encoder, err := e.shelf.GetCodecFactory().getEncoderForGoType(metadata[i])
		if err != nil {
			return nil, err
		}
		_, normalizedValue := normalizeBindValue(value)
		payload, err := encoder.encodeToType(normalizedValue)
		if err != nil {
			return nil, err
		}
		rows[0][i] = payload
	}
	return rows, nil
}

// prepareOACs creates one bind OAC per normalized position using the largest
// encoded payload length across the supplied rows.
func (e *statementProcessor) prepareOACs(rows [][]driverCommon.B1Array, metadata []bindValueMetadata) ([]driverCommon.Marshallable, error) {
	oacs := make([]driverCommon.Marshallable, len(metadata))
	for col, normalized := range metadata {
		maxLength := 0
		for _, row := range rows {
			if len(row[col]) > maxLength {
				maxLength = len(row[col])
			}
		}
		var err error
		oacs[col], err = e.shelf.GetCodecFactory().getBindOac(
			normalized,
			e.getMaxLengthForOac(col, maxLength),
		)
		if err != nil {
			return nil, err
		}
	}
	return oacs, nil
}

/*
pushBindRows pushes prebuilt TTIRXD rows for bind data when binds are present.

Description:
  - If the OALL8 request indicates bind values are present, iterates over encoded rows and
    pushes a TTIRXD message per row with the row's bind payloads set.
  - Intended to be invoked between pushing OALL8 and flushing the streamer.

Parameters:
- ctx: Context used while pushing rows to the MessageStreamer.
- messages: Prepared TTIRXD messages.
- caller: String used for logging context.
- errCode: Error code to wrap underlying push/get failures.

Returns:
- error: Non-nil on push failures; nil otherwise.
*/
func (e *statementProcessor) pushBindRows(
	ctx context.Context,
	messages []driverCommon.Message[driverCommon.MessageType],
	caller string,
	errCode oracleErrors.ErrorCode,
) error {
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	for _, msg := range messages {
		if err := stmr.Push(ctx, msg); err != nil {
			e.logger.Error(caller+": Push RXD failed", "error", err, "stage", "push", "msgCode", msg.GetMsgCode())
			return common.NewOracleError(errCode, err, "push")
		}
	}
	return nil
}

// needToSendOACs reports whether OACs must accompany the request. An empty
// OAC list deliberately forces OALL8 because it cannot reuse bind metadata.
func (e *statementProcessor) needToSendOACs(currentOacs []driverCommon.Marshallable) bool {
	if len(currentOacs) == 0 {
		return true
	}
	if len(currentOacs) != len(e.previousOacs) {
		return true
	}
	for position := 0; position < len(currentOacs); position++ {
		previous := e.previousOacs[position].(*tTIoac)
		current := currentOacs[position].(*tTIoac)
		if previous.dataType != current.dataType || previous.maxLength < current.maxLength ||
			(current.dataType == driverCommon.UB1(DtyClob) &&
				(previous.characterSetForm != current.characterSetForm || previous.characterSetID != current.characterSetID)) {
			return true
		}
	}
	return false
}

/*
getMaxLengthForOac computes the maxLength to use for the current bind OAC at the given position.
It preserves the previous OAC's maxLength when it is larger than the currently encoded value length,
ensuring the declared size is monotonic non-decreasing across executions (to avoid unnecessary
redefinitions/reallocations on the server).

Parameters:
  - position:   zero-based bind position whose previous OAC (if any) is considered.
  - currLength: byte length of the currently encoded value for that bind.

Returns:
  - common.UB4: the maximum of the previous OAC maxLength (if present) and the current value length.
*/
func (e *statementProcessor) getMaxLengthForOac(position int, currLength int) driverCommon.UB4 {
	if e.previousOacs == nil || len(e.previousOacs) <= position {
		return driverCommon.UB4(currLength)
	}
	return max(e.previousOacs[position].(*tTIoac).maxLength, driverCommon.UB4(currLength))
}

// runQuery executes one TTC push/flush/pull round trip. It owns a fresh
// queryRunState, registers callbacks that capture that state, and returns the
// completed state so QueryContext can inspect or return its rows. Fatal errors
// return a nil state; NoDataFound retains state because it marks end-of-fetch.
func (e *statementExecutorSelect) runQuery(ctx context.Context, messages []driverCommon.Message[driverCommon.MessageType]) (_ *queryRunState, _ driverCommon.SB4, err error) {
	message := messages[0]
	bindMessages := messages[1:]
	e.logger.Fine("runQuery: start", "msgCode", message.GetMsgCode())
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	defer func() { handleLOBBindError(e.shelf, bindMessages, err) }()

	if err = stmr.Push(ctx, message); err != nil {
		// map push failure -> OGD-00053 RunQueryError("push")
		e.logger.Error("runQuery: Push failed", "error", err, "stage", "push", "msgCode", message.GetMsgCode())
		return nil, -1, common.NewOracleError(oracleErrors.RunQueryError, err, "push")
	}

	// If binds exist and we are not sending defines, encode and push RXD rows before flushing
	if len(bindMessages) > 0 && (e.opts&defineColumnsProvided == 0) {
		if err = e.pushBindRows(ctx, bindMessages, "runQuery", oracleErrors.RunQueryError); err != nil {
			return nil, -1, err
		}
	}
	// flush Streamer
	e.logger.Fine("runQuery: flushing streamer")
	if err = stmr.Flush(ctx); err != nil {
		// map flush failure -> OGD-00053 RunQueryError("flush")
		e.logger.Error("runQuery: Flush failed", "error", err, "stage", "flush", "msgCode", message.GetMsgCode())
		return nil, -1, common.NewOracleError(oracleErrors.RunQueryError, err, "flush")
	}
	e.logger.Fine("runQuery: streamer flushed")

	// Response state is only needed after the request has been submitted.
	state := e.newQueryRunState()
	e.registerRunQueryCallbacks(state)
	defer unregisterRunQueryCallbacks(stmr)

	oerFound := false
	var returnedCursorID driverCommon.SB4
	var msg driverCommon.Message[driverCommon.MessageType]
	for {
		msg, err = stmr.Pull(ctx,
			TTIOER, TTIDCB, TTIBVC, TTIRXD, TTIRPA,
		)
		// map pull failure -> OGD-00053 RunQueryError("pull")
		if err != nil {
			e.logger.Error("runQuery: Pull failed", "error", err, "stage", "pull")
			if errors.Is(err, ctx.Err()) {
				// The context has been cancelled, cancel current execution and return
				// error
				return nil, -1, e.shelf.cancelExecution(ctx)
			}
			return nil, -1, common.NewOracleError(oracleErrors.RunQueryError, err, "pull")
		}
		e.logger.Fine("runQuery: Pulled message", "msgCode", msg.GetMsgCode())
		switch msg.GetMsgCode() {
		case TTIDCB:
			e.logger.Fine("runQuery: TTIDCB (column metadata) received")
			if err := e.handleDCB(state, msg); err != nil {
				return nil, -1, err
			}
		case TTIBVC:
			e.logger.Fine("runQuery: TTIBVC (column presence vector) received")
			state.handleBVC(msg)
		case TTIRXD:
			common.Odl.Fine("runQuery: TTIRXD (row data) received", "rowNum", state.rowCount)
			// Register cursors before row results can escape this statement. Cursor
			// IDs are connection-scoped, so this preserves physical-connection ownership.
			for _, cursor := range msg.(*tTIrxd).getRefCursorRows() {
				e.shelf.addRefCursor(cursor)
			}
			state.handleRXDRow(msg)
		case TTIRPA:
			returnedCursorID = msg.(*ttioallrpa).getCursorID()
			e.logger.Fine("runQuery: TTIRPA received", "cursorID", returnedCursorID)
		case TTIOER:
			e.logger.Fine("runQuery: TTIOER (error) received")
			err = msg.(tTIOerIface).getError()
			if err == nil && state.rows == nil {
				e.logger.Fine("runQuery: successful TTIOER received before TTIDCB metadata")
				return nil, -1, common.NewOracleError(oracleErrors.ProtocolViolation, nil)
			}
			oerFound = true
		default:
			e.logger.Warn("Unexpected msg received", "message", msg)
			return nil, -1, common.NewOracleError(oracleErrors.InternalError, nil)
		}
		if oerFound {
			e.logger.Fine("runQuery: OER found, breaking")
			break
		}
	}
	e.logger.Fine("runQuery: End of function")
	if state.rows != nil {
		state.rows.numOfRows = len(state.rows.rowData)
		lobErr := state.rows.retainTemporaryLOBs()
		if err != nil && !isNoDataFoundError(err) {
			_ = state.rows.Close()
		} else if lobErr != nil {
			_ = state.rows.Close()
			// The bind exchange completed successfully. The deferred bind
			// error handler must not abandon the session for a local row error.
			bindMessages = nil
			return nil, -1, lobErr
		}
	}
	return state, returnedCursorID, err
}

// ExecContext executes DDLs/Others.
func (e *statementExecutorExec) ExecContext(ctx context.Context, query *qualifiedSQLStatement, namedValues []driver.NamedValue) (sqldriver.Result, error) {
	// validate the arguments against the parsed bind placeholders.
	args, err := extractInputBindValues(query.binds, namedValues)
	if err != nil {
		return nil, err
	}
	e.initForTransaction()
	messages, err := e.createMessages(query, args, executionMessageConfig{functionType: oAll8})
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.RunExecError, err, "create-messages")
	}
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	registerOallRpaCallbacks(stmr, e.shelf)
	defer stmr.UnRegisterPreUnmarshallCallback(TTIRPA)
	execResult, err := e.runExec(ctx, messages)
	if err != nil {
		return nil, err
	}
	query.cursorID = execResult.cursorID
	return execResult.result, nil
}

// ExecContext executes PL/SQL (BEGIN/DECLARE/CALL). Does not set noPLSQLMode.
func (e *statementExecutorPlSql) ExecContext(ctx context.Context, query *qualifiedSQLStatement, namedValues []driver.NamedValue) (sqldriver.Result, error) {
	// validate the arguments against the parsed bind placeholders.
	args, err := extractInputBindValuesForPlSql(query.binds, namedValues)
	if err != nil {
		return nil, err
	}
	e.initExecRunner(args)
	prefetchEnabled := e.enableImplicitResultPrefetch()
	e.initForTransaction()
	config := executionMessageConfig{functionType: oAll8}
	if prefetchEnabled {
		rowsToFetchCount := driverCommon.UB4(implicitResultPrefetchRowCount)
		config.rowsToFetchCount = rowsToFetchCount
	}
	messages, err := e.createMessages(query, args, config)
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.RunExecError, err, "create-messages")
	}
	e.registerPlSqlCallbacks(ctx, len(args))
	defer e.unregisterPlSqlCallbacks()
	execResult, err := e.runExec(ctx, messages)
	if err != nil {
		return nil, err
	}
	query.cursorID = execResult.cursorID
	if err := execResult.freePrefetchedLOBs(); err != nil {
		return nil, err
	}
	return execResult.result, nil
}

// unregisterPlSqlCallbacks removes the TTC callbacks registered for PL/SQL OUT and IN OUT bind handling.
func (e *statementExecutorPlSql) unregisterPlSqlCallbacks() {
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	stmr.UnRegisterPreUnmarshallCallback(TTIRPA)
	stmr.UnRegisterPreUnmarshallCallback(TTIRXD)
	stmr.UnRegisterPreUnmarshallCallback(TTIIOV)
	stmr.UnRegisterPostUnmarshallCallback(TTIIOV)
}

/*
registerPlSqlCallbacks registers the TTC callbacks required for PL/SQL execution
that may return OUT or IN OUT bind values.

Description:
  - Registers a TTIRXD pre-unmarshal callback that allocates and configures RXD
    messages for decoding returned PL/SQL bind values.
  - Reuses the shared IOV callback registration so TTIIOV messages are prepared
    and consumed correctly when the server returns bind metadata for OUT-style
    parameters.
  - Limits the registration scope to the active PL/SQL execution and relies on
    unregisterPlSqlCallbacks to remove the callbacks afterward.

Parameters:
  - ctx: execution context associated with the current PL/SQL execution. It is
    forwarded to the shared IOV callback registration flow.

Notes:
  - Both PL/SQL ExecContext and QueryContext use these callbacks. The message
    factory selects the TTIIMPLRES decoder using negotiated capabilities.
*/
func (e *statementExecutorPlSql) registerPlSqlCallbacks(ctx context.Context, numberOfBindPositions int) {
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	stmr.RegisterPreUnmarshallCallback(TTIRXD, e.createRXD)
	registerOallRpaCallbacks(stmr, e.shelf)
	e.registerIOVCallbacks(ctx, numberOfBindPositions)
}

// enableImplicitResultPrefetch requests first-round-trip data for every
// implicit cursor when the server advertised the required capability.
func (e *statementExecutorPlSql) enableImplicitResultPrefetch() bool {
	if capability, ok := e.shelf.GetCapabilities()[kpccapCtbImplresPrefetch]; ok && capability.IsSet {
		e.logger.Fine("Enabling implicit-result prefetch")
		e.al8i4[9] |= _al8exPrefetchEachImplicitCursor
		return true
	}
	return false
}

func (e *statementExecutorPlSql) createRXD(t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
	msg, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIRXD)
	// map factory failure -> OGD-00073 CallbackFactoryError("get-rxd")
	if err != nil {
		e.logger.Error("createRXD: GetMessage(TTIRXD) failed", "error", err, "stage", "get-rxd")
		return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "createRXD failed")
	}
	rxd := msg.(*tTIrxd)
	rxd.setNumberofReturningArgs(len(e.outDestPtrs))
	rxd.setColumnContexts(e.outColumnContexts)
	rxd.isPlSql = true
	return rxd, nil
}

/*
runExec sends one OALL8 execution and collects its result, statement cursor,
and implicit result sets. Callers register statement-specific callbacks before
execution.

Parameters:
  - ctx: controls the execution lifetime.
  - messages: an ordered message list whose first element is OALL8 and whose
    remaining elements are prepared TTIRXD bind rows.

Returns:
  - *runExecResult: the execution result, statement cursor ID, and any
    implicit REF CURSOR result sets.
  - error: non-nil if sending, receiving, or processing the execution fails.
*/
func (e *statementExecutorExec) runExec(ctx context.Context, messages []driverCommon.Message[driverCommon.MessageType]) (_ *runExecResult, err error) {
	message := messages[0]
	bindMessages := messages[1:]
	var rowsAffected int64
	execResult := &runExecResult{}
	e.logger.Finest("runExec: start", "msg", message)
	e.logger.Finest("runExec: start", "binds", bindMessages)
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	defer func() {
		if err != nil {
			// Preserve the execution error if a prefetched locator is also invalid.
			_ = execResult.freePrefetchedLOBs()
			handleLOBBindError(e.shelf, bindMessages, err)
		}
	}()

	if err := stmr.Push(ctx, message); err != nil {
		e.logger.Error("runExec: Push failed", "error", err, "stage", "push", "msgCode", message.GetMsgCode())
		return nil, common.NewOracleError(oracleErrors.RunExecError, err, "push")
	}
	// Push prebuilt RXD rows before flushing.
	if len(bindMessages) > 0 {
		e.logger.Finest("runExec: start", "binds", bindMessages)
		if err := e.pushBindRows(ctx, bindMessages, "runExec", oracleErrors.RunExecError); err != nil {
			return nil, err
		}
	}

	if err := stmr.Flush(ctx); err != nil {
		e.logger.Error("runExec: Flush failed", "error", err, "stage", "flush", "msgCode", message.GetMsgCode())
		return nil, common.NewOracleError(oracleErrors.RunExecError, err, "flush")
	}

	oerFound := false
	for {
		msg, err := stmr.Pull(ctx, TTIOER, TTIRPA, TTIIOV, TTIRXD, TTIFOB, TTIIMPLRES)
		// map pull failure -> OGD-00060 RunExecError("pull")
		if err != nil {
			if errors.Is(err, ctx.Err()) {
				return nil, e.shelf.cancelExecution(ctx)
			}
			return nil, common.NewOracleError(oracleErrors.RunExecError, err, "pull")
		}
		e.logger.Fine("runExec: Pulled message", "msgCode", msg.GetMsgCode())

		switch msg.GetMsgCode() {
		case TTIIMPLRES:
			implres := msg.(*tTIimplres)
			e.initializeImplicitResultRows(implres)
			execResult.implicitRows = append(execResult.implicitRows, implres.getRefCursorRows()...)
		case TTIRXD:
			// Associate each REF CURSOR OUT value with this execution's shelf before
			// assigning it to the caller's destination.
			for _, cursor := range msg.(*tTIrxd).getRefCursorRows() {
				e.shelf.addRefCursor(cursor)
			}
			if err := e.handleRXDRow(msg); err != nil {
				return nil, err
			}
		case TTIOER:
			ttioer := msg.(tTIOerIface)
			err = ttioer.getError()
			if err != nil {
				e.logger.Fine("runExec: TTIOER error", "error", err, "stage", ttioer)
				return nil, err
			}
			oerFound = true
			// If we are here it means that first execution of a statement has been done
			//  We clear the flag to indicate that parsing should be skipped and the cursor be used.
			e.opts &^= statementParsedByServer
		case TTIRPA:
			execResult.cursorID = msg.(*ttioallrpa).getCursorID()
			e.logger.Fine("runExec: TTIRPA received", "cursorID", execResult.cursorID)
			rowsAffected = int64(msg.(*ttioallrpa).getTotalAffectedRowsCount())
		case TTIIOV:
			// The registered post-unmarshal callback normally consumes IOV.
		case TTIFOB:
			if err := stmr.Push(ctx, msg); err != nil {
				e.logger.Error("StatementExecutorDML.ExecContext: TTIFOB push failed",
					"error", err, "stage", "ttifob-push")
				return nil, common.NewOracleError(oracleErrors.RunExecError, err, "ttifob-push")
			}
			if err := stmr.Flush(ctx); err != nil {
				e.logger.Error("StatementExecutorDML.ExecContext: TTIFOB flush failed",
					"error", err, "stage", "ttifob-flush")
				return nil, common.NewOracleError(oracleErrors.RunExecError, err, "ttifob-flush")
			}
		default:
			e.logger.Warn("Unexpected msg received", "message", msg)
			return nil, common.NewOracleError(oracleErrors.InternalError, nil)
		}
		if oerFound {
			e.logger.Fine("runExec: OER found, breaking")
			break
		}

	}

	e.logger.Fine("runExec: End of function", "rowsAffected", rowsAffected)
	execResult.result = &ttcResult{rowsAffected: rowsAffected, shelf: e.shelf}
	return execResult, nil
}

// handleDCB refreshes the SELECT statement's result metadata and creates a
// fresh rows container for the current execution. Later OEXFEN executions reuse
// the cached descriptors when Oracle does not send another DCB message.
func (e *statementExecutorSelect) handleDCB(state *queryRunState, msg driverCommon.Message[driverCommon.MessageType]) error {
	dcb := msg.(*tTIdcb)
	columns, err := dcb.getColumnContexts()
	// column metadata extraction failure -> OGD-00053 RunQueryError("column-meta")
	if err != nil {
		e.logger.Error("runQuery: populateColumnMetaData failed", "error", err, "stage", "column-meta")
		return common.NewOracleError(oracleErrors.RunQueryError, err, "column-meta")
	}
	e.resultMetadata.replace(columns)
	rows := newTTCRows(columns)
	rows.SetShelf(e.shelf)
	state.rows = rows
	return nil
}

// createBVC allocates a BVC message for the pre-unmarshal callback and sets its
// column count from the cached result metadata.
func (e *statementExecutorSelect) createBVC(t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
	msg, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIBVC)
	// map factory failure -> OGD-00073 CallbackFactoryError("get-bvc")
	if err != nil {
		e.logger.Error("createBVC: GetMessage(TTIBVC) failed", "error", err, "stage", "get-bvc")
		return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "createBVC failed")
	}
	bvc := msg.(*tTIbvc)
	bvc.SetNumberOfColumns(e.resultMetadata.columnCount())
	return bvc, nil
}

// handleBVC records the column-presence vector for the next row in the current
// execution. handleRXDRow clears the flag after that row has been consumed.
func (s *queryRunState) handleBVC(msg driverCommon.Message[driverCommon.MessageType]) {
	bvc := msg.(*tTIbvc)
	s.bvcFound = bvc.bvcFound
	s.bvcColSent = bvc.bvcColSent
}

// createRXD allocates an RXD message for the pre-unmarshal callback. Cached
// result metadata configures column decoding, while state supplies only the
// current execution's row number and BVC carry information.
func (e *statementExecutorSelect) createRXD(state *queryRunState, t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
	msg, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIRXD)
	// map factory failure -> OGD-00073 CallbackFactoryError("get-rxd")
	if err != nil {
		e.logger.Error("createRXD: GetMessage(TTIRXD) failed", "error", err, "stage", "get-rxd")
		return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "createRXD failed")
	}
	rxd := msg.(*tTIrxd)

	// supply BVC state and previous row for RXD decoding (delta/continuation)
	rxd.setBvcState(state.bvcColSent, state.bvcFound)
	rxd.setRowCount(state.rowCount)
	rxd.setNumberOfColumns(e.resultMetadata.columnCount())
	// Reuse the existing column metadata slice to avoid per-row datatype allocations.
	rxd.setColumnContexts(e.resultMetadata.columns)
	if state.prevRow != nil {
		rxd.setPrevRow(state.prevRow)
	}
	// Pass the character set to RXD so that it can be set in lobContext if
	// no character set is returned
	rxd.setSessionNCharacterSet(e.sessCtx.SessionNCharCharacterSet())
	rxd.setSessionCharacterSet(e.sessCtx.DriverCharacterSet())
	state.rowCount++
	return rxd, nil
}

/*
createRXD builds a TTIRXD message for DML execution flows that use RETURNING binds.

Description:
  - Allocates a fresh TTIRXD instance from the message factory for use by the
    pre-unmarshal callback registered during DML execution.
  - Marks the RXD as a DML RETURNING payload when sql.Out binds were detected so
    unmarshalling follows the RETURNING row format instead of regular query-row decoding.
  - Sets the number of returning arguments to the number of OUT bind positions so
    the decoder can extract and populate those returned values correctly.

Parameters:
  - t: incoming message header for the TTIRXD frame. It is currently unused and is
    provided to satisfy the pre-unmarshal callback signature.

Returns:
  - common.Message[common.MessageType]: the initialized *tTIrxd instance.
  - error: non-nil if the message factory cannot allocate TTIRXD.
*/
func (e *statementExecutorDML) createRXD(t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
	msg, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIRXD)
	// map factory failure -> OGD-00073 CallbackFactoryError("get-rxd")
	if err != nil {
		e.logger.Error("createRXD: GetMessage(TTIRXD) failed", "error", err, "stage", "get-rxd")
		return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "createRXD failed")
	}
	rxd := msg.(*tTIrxd)
	rxd.setNumberofReturningArgs(len(e.outDestPtrs))
	rxd.setDmlReturning()
	return rxd, nil
}

/*
handleRXDRow decodes a TTIRXD row for DML/PLSQL OUT or RETURNING binds and writes
the decoded values into the registered destination pointers.

Description:
  - Asserts the incoming TTC message to *tTIrxd and iterates over the RETURNING/OUT
    values carried in the row payload.
  - Uses the stored output column contexts to select the appropriate type decoder for
    each returned value.
  - Decodes each wire value into a Go value and assigns it into the corresponding
    destination pointer when the decoded type is assignable or convertible.

Parameters:
  - msg: the TTIRXD message received during statement execution.

Returns:
  - error: non-nil if decoder lookup or value decoding fails; otherwise nil.

Notes:
  - Nil destinations and out-of-range returned values are skipped. A nil decoded
    value is passed to sql.Scanner destinations so they can clear reused values;
    it is skipped for direct assignment.
  - Assignment is best-effort and only occurs for non-nil pointer destinations whose
    target type can accept the decoded value directly or via conversion.
*/
func (e *statementExecutorExec) handleRXDRow(msg driverCommon.Message[driverCommon.MessageType]) error {
	// TTIRXD carries the returned row values for OUT and DML RETURNING binds.
	rxd := msg.(*tTIrxd)
	codecFactory := e.shelf.GetCodecFactory()

	for i, dest := range e.outDestPtrs {
		// Skip destinations that have no matching returned value.
		if i >= len(rxd.row) {
			continue
		}
		if dest == nil {
			continue
		}

		// Use captured OAC-derived metadata when available to choose the correct decoder.
		columnContext := columnContext{}
		if i < len(e.outColumnContexts) {
			columnContext = e.outColumnContexts[i]
		}

		columnContext.LobContext = rxd.row[i].lob
		columnContext.serverTimeZoneDuration = e.shelf.getServerTimeZoneDuration()
		value, err := decodeOutColumn(codecFactory, columnContext, rxd.row[i])
		if err != nil {
			return err
		}

		// If the destination implements sql.Scanner, delegate the decoded value to it.
		// This deliberately includes nil: Scanner implementations use Scan(nil) to
		// clear a reused OUT-bind destination, including datatype.Cursor.
		if scanner, ok := dest.(sql.Scanner); ok {
			if err := scanner.Scan(value); err != nil {
				return err
			}
			continue
		}
		if value == nil {
			continue
		}

		// Assign directly when types match, otherwise fall back to conversion when allowed.
		decodedValue := reflect.ValueOf(value)
		target := reflect.ValueOf(dest).Elem()
		if !decodedValue.IsValid() {
			continue
		}
		if decodedValue.Type().AssignableTo(target.Type()) {
			target.Set(decodedValue)
			continue
		}
		if decodedValue.Type().ConvertibleTo(target.Type()) {
			target.Set(decodedValue.Convert(target.Type()))
		}
	}

	return nil
}

/*
registerDMLCallbacks uses the TTC callbacks required to execute DML statements
that may return OUT, IN OUT, or RETURNING bind values.

Description:
  - Registers a TTIRXD pre-unmarshal callback that allocates and configures RXD
    messages for DML RETURNING payloads.
  - Registers a TTIIOV pre-unmarshal callback that prepares the IOV container and
    nested RXH state needed for returned bind metadata.
  - Registers a TTIRPA post-unmarshal callback that consumes optional per-iteration
    DML row count data appended after the normal OALL8 response.
  - Registers a dropper callback for TTIIOV so the message streamer treats that
    message as handled even though execution logic does not switch on it directly.

Parameters:
  - ctx: execution context used when unmarshalling trailing DML row-count metadata
    from the TTIRPA callback.

Notes:
  - All callbacks registered here must be removed by unregisterDMLCallbacks to avoid
    leaking DML-specific behavior into subsequent executions.
*/
func (e *statementExecutorDML) registerDMLCallbacks(ctx context.Context, numberOfBindPositions int) {
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	stmr.RegisterPreUnmarshallCallback(TTIRXD, e.createRXD)

	stmr.RegisterPreUnmarshallCallback(TTIRPA, func(t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
		msg, err := e.shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIRPA, oAll8)
		if err != nil {
			e.logger.Error("registerOallRpaCallback: GetMessageForFunction(TTIRPA,oAll8) failed", "error", err, "stage", "get-oallrpa")
			return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "registerOallRpaCallback failed")
		}
		msg.(*ttioallrpa).enableUnmarshalRowCounts()
		return msg, nil
	})
	e.registerIOVCallbacks(ctx, numberOfBindPositions)
}

/*
registerIOVCallbacks registers TTC callbacks for the IOV message sequence used by
OUT, IN OUT, and DML RETURNING bind handling.

Description:
  - Registers a TTIIOV pre-unmarshal callback that allocates a fresh IOV message
    instance from the message factory for each incoming frame.
  - Initializes the nested RXH message required by TTIIOV unmarshalling and sets
    the number of bind positions so the IOV decoder can size its internal state
    for the current execution.
  - Registers a TTIIOV post-unmarshal callback that marks the message as handled
    without surfacing it to the main execution loop, since the relevant state is
    consumed during unmarshalling.

Parameters:
  - ctx: execution context associated with the current statement execution. It is
    currently unused in this helper but kept to align with the surrounding callback
    registration flow.

Notes:
  - Callers must unregister the TTIIOV callbacks after execution completes to avoid
    leaking IOV-specific unmarshalling behavior into subsequent statements.
*/
func (e *statementExecutorExec) registerIOVCallbacks(ctx context.Context, numberOfBindPositions int) {
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	stmr.RegisterPreUnmarshallCallback(TTIIOV, func(t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
		msg, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIIOV)
		// map factory failure -> OGD-00073 CallbackFactoryError("get-rxd")
		if err != nil {
			e.logger.Error("createRXD: GetMessage(TTIIOV) failed", "error", err, "stage", "get-rxd")
			return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "createRXD failed")
		}
		ttiiov := msg.(*tTIiov)

		rxh, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIRXH)
		ttiiov.rxh = rxh.(*tTIrxh)
		ttiiov.numberOfBindPositions = numberOfBindPositions
		return ttiiov, nil
	})
	// Post-unmarshal dropper for unhandled messages in query Pull.
	dropUnhandled := func(msg driverCommon.Message[driverCommon.MessageType], prevErr error) (bool, error) {
		if prevErr != nil {
			return false, prevErr
		}
		return false, nil
	}
	stmr.RegisterPostUnmarshallCallback(TTIIOV, dropUnhandled)
}

// handleRXDRow processes an RXD row message and retains its aligned data and
// LOB metadata for possible BVC carry into the next row.
func (s *queryRunState) handleRXDRow(msg driverCommon.Message[driverCommon.MessageType]) {
	if rxd, ok := msg.(*tTIrxd); ok && rxd != nil {
		currRow := make([]columnPayload, len(rxd.row))
		for i := range rxd.row {
			currRow[i] = rxd.row[i].clone()
		}
		s.rows.rowData = append(s.rows.rowData, currRow)
		s.prevRow = currRow
		common.Odl.Fine("handleRXDRow: appended RXD row", "len", len(rxd.row))
	}
	s.bvcColSent = nil
	s.bvcFound = false
}

// createRXD creates an RXD decoder for implicit-result prefetch data using
// the factory that created the enclosing TTIIMPLRES message.
func (s *queryRunState) createRXD(columns []columnContext, factory Factory) (*tTIrxd, error) {
	msg, err := factory.GetMessage(TTIRXD)
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "createRXD failed")
	}
	rxd := msg.(*tTIrxd)
	rxd.setBvcState(s.bvcColSent, s.bvcFound)
	rxd.setRowCount(s.rowCount)
	rxd.setNumberOfColumns(driverCommon.UB4(len(columns)))
	rxd.setColumnContexts(columns)
	rxd.setPrevRow(s.prevRow)
	s.rowCount++
	return rxd, nil
}

// registerRunQueryCallbacks sets up all required pre-unmarshal callbacks for a query context.
func (e *statementExecutorSelect) registerRunQueryCallbacks(state *queryRunState) {
	e.logger.Fine("registerRunQueryCallbacks: starting")
	// Registers pre-unmarshal callback for TTIRXD message
	stmr := e.shelf.GetMessageStreamer().(MessageStreamerInterface)
	stmr.RegisterPreUnmarshallCallback(TTIRXD, func(t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
		return e.createRXD(state, t)
	})
	stmr.RegisterPreUnmarshallCallback(TTIBVC, e.createBVC)
	registerOallRpaCallbacks(stmr, e.shelf)
	// Post-unmarshal dropper for unhandled messages in query Pull.
	dropUnhandled := func(msg driverCommon.Message[driverCommon.MessageType], prevErr error) (bool, error) {
		if prevErr != nil {
			return false, prevErr
		}
		return false, nil
	}
	// In runQuery Pull: TTIOER, TTIDCB, TTIBVC, TTIRXD
	// Unhandled in switch: TTIRPA, TTIRXH
	// todo: when we need the flags from RPA, BVC when more types
	// todo: are added, remove it from here and add them to pull and handle them.
	stmr.RegisterPostUnmarshallCallback(TTIRXH, dropUnhandled)
}

// unregisterRunQueryCallbacks removes query context pre-unmarshal callbacks.
func unregisterRunQueryCallbacks(stmr MessageStreamerInterface) {
	stmr.UnRegisterPreUnmarshallCallback(TTIRXD)
	stmr.UnRegisterPreUnmarshallCallback(TTIBVC)
	stmr.UnRegisterPreUnmarshallCallback(TTIRPA)

	// Unregister post-unmarshal droppers for unhandled query messages.
	stmr.UnRegisterPostUnmarshallCallback(TTIRPA)
	stmr.UnRegisterPostUnmarshallCallback(TTIRXH)
}

// registerOallRpaCallbacks registers OALLRPA for TTIRPA (used in both query and exec contexts).
func registerOallRpaCallbacks(stmr MessageStreamerInterface, shelf *ttiShelf[driverCommon.MessageType]) {
	common.Odl.Fine("registerOallRpaCallback: registering II-RPA callback")
	// map factory failure -> OGD-00073 CallbackFactoryError("get-oallrpa")
	stmr.RegisterPreUnmarshallCallback(TTIRPA, func(t *messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
		msg, err := shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIRPA, oAll8)
		if err != nil {
			common.Odl.Error("registerOallRpaCallback: GetMessageForFunction(TTIRPA,oAll8) failed", "error", err, "stage", "get-oallrpa")
			return nil, common.NewOracleError(oracleErrors.CallbackFactoryError, err, "registerOallRpaCallback failed")
		}
		return msg, nil
	})
}

// EXECUTORS FOR ERROR CASES

// statementExecutorOperationNotSupported implements queries and exec that return errors
type statementExecutorOperationNotSupported struct {
	kind sqlKind
}

/*
ExecContext implements common.ExecWithContext for the "operation not supported" executor.

This method is used when a statement was classified as a query (row-producing, e.g. SELECT)
but database/sql attempts to execute it via an Exec path.

Why this can happen:
  - Caller uses Exec/ExecContext on a prepared statement that the driver classified as a query.
  - database/sql may choose an exec path in some edge cases depending on the interfaces a Stmt exposes.

Behavior:
  - Logs an error indicating the kind mismatch.
  - Returns a driver-level error (StatementExecutionFailed) describing the unsupported operation.

Notes:
  - The provided ctx/query/args are intentionally ignored because no wire round-trip is performed.
*/
func (s statementExecutorOperationNotSupported) ExecContext(_ context.Context, _ *qualifiedSQLStatement, _ []driver.NamedValue) (driver.Result, error) {
	common.Odl.Error("QueryStatement: unsupported type for Exec",
		"unsupported sqlKind", s.kind)
	return nil, common.NewOracleError(oracleErrors.StatementExecutionFailed, nil,
		s.kind.String(), "Exec")
}

/*
QueryContext implements common.QueryWithContext for the "operation not supported" executor.

This method is used when a statement was classified as a non-query (non row-producing,
e.g. INSERT/UPDATE/DELETE/DDL/PLSQL) but database/sql attempts to execute it via a Query path.

Why this can happen:
  - Caller uses Query/QueryContext on a prepared statement that the driver classified as exec.
  - database/sql may call Query even for exec statements depending on which Stmt interfaces are used.

Behavior:
  - Logs an error indicating the kind mismatch.
  - Returns a driver-level error (StatementExecutionFailed) describing the unsupported operation.

Notes:
  - The provided ctx,query/args are intentionally ignored because no wire round-trip is performed.
*/
func (s statementExecutorOperationNotSupported) QueryContext(_ context.Context, _ *qualifiedSQLStatement, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
	common.Odl.Error("ExecStatement: unsupported type for Query",
		"unsupported sqlKind", s.kind)
	return nil, common.NewOracleError(oracleErrors.StatementExecutionFailed, nil,
		s.kind.String(), "Query")
}

// decodeOutColumn preserves constructed values and decodes only wire images.
func decodeOutColumn(factory codecFactory, column columnContext, payload columnPayload) (sqldriver.Value, error) {
	data, raw := payload.data.(driverCommon.B1Array)
	if !raw {
		return payload.data, nil
	}
	decoder, err := factory.getDecoder(column.DataType)
	if err != nil {
		return nil, err
	}
	return decoder.decodeToType(column, data)
}
