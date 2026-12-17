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

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// Statement represents a SQL statement bound to a connection and query text.
type Statement struct {
	shelf                  *ttiShelf[driverCommon.MessageType]
	qualifiedQuery         *qualifiedSQLStatement
	queryStatementExecutor QueryWithContext
	execStatementExecutor  ExecWithContext
	_rows                  driver.Rows // reference on created Rows.
	closed                 bool
	sessionContext         *driverCommon.SessionContext
}

/*
newStatement constructs a Statement for a given SQL text.

It performs the one-time parsing/classification work needed by subsequent executions:
  - classifies the SQL text into a sqlKind (SELECT, DML, PL/SQL, etc.)
  - parses and records bind placeholders (positional and/or named)
  - selects the appropriate query/exec executors for the sqlKind and injects the shelf when supported

The returned Statement is safe to hand to database/sql as a driver.Stmt. Each
execution inherits the caller's context through its execution sub-context.

Parameters:
  - shelf: the per-connection TTC shelf used by downstream executor implementations.
  - sessionCtx: the session context used to get the session character set
  - query: the SQL text for this statement.

Returns:
  - (*Statement, nil) on success, or (nil, error) if SQL classification or placeholder parsing fails.
*/
func newStatement(
	shelf *ttiShelf[driverCommon.MessageType],
	sessionCtx *driverCommon.SessionContext,
	query string,
) (*Statement, error) {
	classifiedQ, err := newQualifiedSQLStatement(query)
	if err != nil {
		return nil, err
	}

	queryExecutor := getQueryStatementExecutorFor(classifiedQ)
	execExecutor := getExecStatementExecutorFor(classifiedQ)
	if su, ok := queryExecutor.(ttiShelfUser); ok {
		su.SetShelf(shelf)
	}
	if scu, ok := queryExecutor.(SessionContextUser); ok {
		scu.SetSessionContext(sessionCtx)
	}
	if su, ok := execExecutor.(ttiShelfUser); ok {
		su.SetShelf(shelf)
	}
	if scu, ok := execExecutor.(SessionContextUser); ok {
		scu.SetSessionContext(sessionCtx)
	}
	stmt := &Statement{
		shelf:                  shelf,
		sessionContext:         sessionCtx,
		qualifiedQuery:         classifiedQ,
		queryStatementExecutor: queryExecutor,
		execStatementExecutor:  execExecutor,
		_rows:                  nil,
	}

	// register event listener for session changed
	//shelf.getEventService().register(stmt, sessionChangedEvent)

	// register event listener for session changed
	listener, _ := queryExecutor.(eventListener)
	if listener != nil {
		shelf.getEventService().register(listener, drcpAttachedSessionChangedEvent)
	}
	// register event listener for session changed
	listener, _ = execExecutor.(eventListener)
	if listener != nil {
		shelf.getEventService().register(listener, drcpAttachedSessionChangedEvent)
	}

	// register myself to the shelf so connection close can garbage me.
	stmt.shelf.AddStatement(stmt)

	return stmt, nil
}

/*
QueryContext executes the statement as a query and returns a streaming Rows.

It is the primary entry point used by database/sql when the driver implements
driver.StmtQueryContext.

Implementation details:
  - Validates args against the parsed bind placeholders (count and names).
  - Converts caller-owned typed LOB locators to TTC bind values.
  - Creates an execution context derived from the caller's context.
  - Delegates execution to the queryStatementExecutor, which performs the TTC
    pipeline and returns a driver.Rows implementation.
  - Discards the session after an incomplete exchange or fatal Oracle error involving a LOB bind.

Callers must fully consume and Close the returned Rows.
*/
func (s *Statement) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	preparedArgs, err := prepareLOBBinds(s.shelf, s.sessionContext, args)
	if err != nil {
		return nil, s.shelf.LocalizeError(err)
	}
	subContext, cancelSubContext := context.WithCancel(ctx)
	defer cancelSubContext()

	if s.shelf.isInTransaction() {
		// if in a transaction, add an after function on the transaction context
		// that will cancel the statements context if the transaction context is
		// cancelled triggering the break/reset protocol
		stopTransAfterFunction := context.AfterFunc(s.shelf.getTransaction().transactionContext(), func() {
			cancelSubContext()
		})
		defer stopTransAfterFunction()
	}
	selectedRows, executionErr := s.queryStatementExecutor.QueryContext(subContext, s.qualifiedQuery, preparedArgs)
	if executionErr != nil && selectedRows != nil {
		_ = selectedRows.Close()
		selectedRows = nil
	}
	if executionErr == nil {
		// Attach the caller's Rows lifetime before cleanup cancels the exchange
		// context, which is too short-lived for later locator reads.
		switch rows := selectedRows.(type) {
		case *ttcRows:
			// Locator-backed values outlive this exchange, so derive their lifetime
			// from the original query context.
			rows.setContext(ctx)
			rows.attachStatement(s)
			s._rows = rows
		case *ttcRowsRefCursor:
			// REF CURSOR wrapper queries return Rows already owned by the originating
			// connection and do not attach to this wrapper Statement.
			rows.ttcRows.setContext(ctx)
		case *ttcRowsRefCursorImplicitFetch:
			// Implicit results are owned and closed through their wrapper. Rebind its
			// child cursor rows to the public query context before the exchange
			// context is canceled, then attach the wrapper itself to the Statement.
			rows.setContext(ctx)
			rows.attachStatement(s)
			s._rows = rows
		}
	}

	if err := s.shelf.checkCurrentState(ctx); err != nil {
		if selectedRows != nil {
			_ = selectedRows.Close()
		}
		return nil, err
	}

	if executionErr != nil {
		return nil, s.shelf.LocalizeError(executionErr)
	}
	return selectedRows, nil
}

// resetCursor reset the cursor to its original state
func (s *Statement) resetCursor() {
	// nothing more for now.
	s.qualifiedQuery.cursorID = 0
}

// _closeCursor closes the statement cursorID if not 0
func (s *Statement) _closeCursor() error {
	if s.qualifiedQuery.cursorID == 0 {
		return nil
	}
	msg, err := s.shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIPFN, occa)
	if err != nil {
		common.Odl.Error("Statement.Close: GetMessageForFunction(TTIPFN,occa) failed", "error", err)
		return s.shelf.LocalizeError(err)
	}

	common.Odl.Debug("Closing cursorID", "ID", s.qualifiedQuery.cursorID)
	occaMsg := msg.(*tTIOcca)
	occaMsg.setCursorIDs([]driverCommon.UB4{driverCommon.UB4(s.qualifiedQuery.cursorID)})

	// Push (no flush; keep existing previous behavior).
	stmr := s.shelf.GetMessageStreamer().(MessageStreamerInterface)
	if err := stmr.Push(common.BackgroundContext, occaMsg); err != nil {
		common.Odl.Error("Statement.Close: Push(OCCA) failed", "error", err)
		return s.shelf.LocalizeError(err)
	}
	s.resetCursor()
	return nil
}

// Close implements driver.Stmt.Close. It closes attached Rows, queues cursor
// cleanup when Rows cleanup succeeds, and unregisters the statement. Rows that
// own this Statement call closeFromStatement to avoid recursive Close calls.
func (s *Statement) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	rows := s._rows
	s._rows = nil

	var finalErr error

	// Mark associated Rows closed without allowing it to recursively close this
	// Statement. The cursor is closed below exactly once.
	if rows != nil {
		switch typedRows := rows.(type) {
		case *ttcRows:
			finalErr = typedRows.closeFromStatement(s)
		case *ttcRowsRefCursorImplicitFetch:
			finalErr = typedRows.closeFromStatement(s)
		default:
			finalErr = rows.Close()
		}
		if finalErr != nil {
			common.Odl.Debug("Failed to close rows", "error", finalErr)
			s.shelf.getEventService().post(streamerStaleEvent, nil)
			finalErr = s.shelf.LocalizeError(common.NewOracleError(oracleErrors.RowsCloseFailed, finalErr))
		}
	}
	// If Rows cleanup failed, its cursor-close requests may have left the TTC
	// stream in an uncertain state. Connection teardown will release this cursor.
	if finalErr == nil {
		err := s._closeCursor()
		if err != nil {
			common.Odl.Debug("Failed to close statement", "error", err)
			// The cursor-close exchange did not complete. Do not allow database/sql to
			// reuse a session whose outgoing TTC state may be ambiguous.
			s.shelf.getEventService().post(streamerStaleEvent, nil)
			finalErr = s.shelf.LocalizeError(common.NewOracleError(oracleErrors.StatementCloseFailed, err))
		}
	}
	s.shelf.RemoveStatement(s)
	return finalErr
}

// detachRows clears only the matching result, allowing a prepared Statement to
// remain open and reusable after its Rows close.
//
// Parameters:
//   - rows: result being detached.
func (s *Statement) detachRows(rows driver.Rows) {
	if s._rows == rows {
		s._rows = nil
	}
}

// NumInput implements driver.Stmt.NumInput. -1 indicates unknown/variadic.
func (s *Statement) NumInput() int {
	return len(s.qualifiedQuery.binds.bindNames)
}

// CheckNamedValue preserves driver-specific bind values for prepared statements.
func (s *Statement) CheckNamedValue(nv *driver.NamedValue) error {
	return s.shelf.LocalizeError(checkNamedValue(nv))
}

/*
ExecContext executes the statement as a non-query (DML/DDL/PLSQL) and returns a Result.

It is the primary entry point used by database/sql when the driver implements
driver.StmtExecContext.

Implementation details:
  - Validates args against the parsed bind placeholders (count and names).
  - Converts caller-owned typed LOB locators to TTC bind values.
  - Creates an execution context derived from the caller's context.
  - Delegates execution to the execStatementExecutor, which performs the TTC
    operations and returns a driver.Result.
  - Discards the session after an incomplete exchange or fatal Oracle error involving a LOB bind.

The returned Result may expose rows-affected metadata when the server provides it.
*/
func (s *Statement) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	preparedArgs, err := prepareLOBBinds(s.shelf, s.sessionContext, args)
	if err != nil {
		return nil, s.shelf.LocalizeError(err)
	}
	subContext, cancelSubContext := context.WithCancel(ctx)
	defer cancelSubContext()

	if s.shelf.isInTransaction() {
		// if in a transaction, add an after function on the transaction context
		// that will cancel the statements context if the transaction context is
		// cancelled triggering the break/reset protocol
		stopTransAfterFunction := context.AfterFunc(s.shelf.getTransaction().transactionContext(), func() {
			cancelSubContext()
		})
		defer stopTransAfterFunction()
	}

	result, err := s.execStatementExecutor.ExecContext(subContext, s.qualifiedQuery, preparedArgs)
	if err := s.shelf.checkCurrentState(ctx); err != nil {
		return nil, err
	}
	return result, s.shelf.LocalizeError(err)
}

/*
Exec implements driver.Stmt.Exec.

database/sql calls this legacy method when context-aware execution is not used.
The implementation adapts positional []driver.Value to []driver.NamedValue
(1-based Ordinal) and delegates to ExecContext with context.Background().
*/
func (s *Statement) Exec(args []driver.Value) (driver.Result, error) {
	nvs := make([]driver.NamedValue, len(args))
	for i, v := range args {
		nvs[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.ExecContext(context.Background(), nvs)
}

/*
Query implements driver.Stmt.Query.

database/sql calls this legacy method when context-aware execution is not used.
The implementation adapts positional []driver.Value to []driver.NamedValue
(1-based Ordinal) and delegates to QueryContext with context.Background().
*/
func (s *Statement) Query(args []driver.Value) (driver.Rows, error) {
	nvs := make([]driver.NamedValue, len(args))
	for i, v := range args {
		nvs[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return s.QueryContext(context.Background(), nvs)
}
