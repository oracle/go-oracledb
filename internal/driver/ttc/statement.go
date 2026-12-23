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
	"errors"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// Statement represents a SQL statement bound to a connection and query text.
type Statement struct {
	shelf *ttiShelf[driverCommon.MessageType]
	// _connectionState is the latest connection state received from the shelf.
	_connectionState       connectionState
	qualifiedQuery         *qualifiedSQLStatement
	queryStatementExecutor QueryWithContext
	execStatementExecutor  ExecWithContext
	_rows                  driver.Rows // reference on created Rows.
}

/*
newStatement constructs a Statement for a given SQL text.

It performs the one-time parsing/classification work needed by subsequent executions:
  - classifies the SQL text into a sqlKind (SELECT, DML, PL/SQL, etc.)
  - parses and records bind placeholders (positional and/or named)
  - selects the appropriate query/exec executors for the sqlKind and injects the shelf when supported

The returned Statement is safe to hand to database/sql as a driver.Stmt; cancellation
support is provided by an after-function installed on per-execution sub-contexts
(see createSubContextWithCancelAfterfunction).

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
		_connectionState:       valid,
		qualifiedQuery:         classifiedQ,
		queryStatementExecutor: queryExecutor,
		execStatementExecutor:  execExecutor,
		_rows:                  nil,
	}
	shelf.getEventService().register(stmt, connectionStateChangedEvent)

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

// notify updates the statement's cached connection state.
func (s *Statement) notify(event eventType, data eventData) {
	if event != connectionStateChangedEvent {
		return
	}
	if state, ok := data.(connectionState); ok {
		s._connectionState = state
	}
}

// checkConnectionState returns an error when the statement's connection is not
// available for use.
func (s *Statement) checkConnectionState() error {
	err := stateError(s._connectionState)
	if err != nil {
		return s.shelf.LocalizeError(err)
	}
	return nil
}

/*
QueryContext executes the statement as a query and returns a streaming Rows.

It is the primary entry point used by database/sql when the driver implements
driver.StmtQueryContext.

Implementation details:
  - Validates args against the parsed bind placeholders (count and names).
  - Creates a child context with a cancellation after-function that can attempt
    a server-side break/reset when ctx is canceled or times out.
  - Delegates execution to the queryStatementExecutor, which performs the TTC
    pipeline and returns a driver.Rows implementation.

Callers must fully consume and Close the returned Rows.
*/
func (s *Statement) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.checkConnectionState(); err != nil {
		return nil, err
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
	selectedRows, e := s.queryStatementExecutor.QueryContext(subContext, s.qualifiedQuery, args)
	if e == nil {
		s._rows = selectedRows
	}

	if err := s.shelf.checkCurrentState(ctx); err != nil {
		return nil, err
	}

	return selectedRows, s.shelf.LocalizeError(e)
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

// Close implements driver.Stmt.Close.
func (s *Statement) Close() error {
	// unregister the listener
	s.shelf.getEventService().unregister(s, connectionStateChangedEvent)

	// return an error if the connection is invalid
	if err := s.checkConnectionState(); err != nil && errors.Is(err, driver.ErrBadConn) {
		return err
	}

	// close cursors
	var finalErr oracleErrors.SQLError
	err := s._closeCursor()
	if err != nil {
		common.Odl.Debug("Failed to close statement", "error", err)
		finalErr = s.shelf.LocalizeError(common.NewOracleError(oracleErrors.StatementCloseFailed, err)).(oracleErrors.SQLError)
	}
	s.shelf.RemoveStatement(s)
	return finalErr
}

// NumInput implements driver.Stmt.NumInput. -1 indicates unknown/variadic.
func (s *Statement) NumInput() int {
	return len(s.qualifiedQuery.binds.bindNames)
}

// CheckNamedValue handles binds that need driver-specific conversion.
func (s *Statement) CheckNamedValue(nv *driver.NamedValue) error {
	if err := s.checkConnectionState(); err != nil {
		return err
	}
	return s.shelf.LocalizeError(checkNamedValue(nv))
}

/*
ExecContext executes the statement as a non-query (DML/DDL/PLSQL) and returns a Result.

It is the primary entry point used by database/sql when the driver implements
driver.StmtExecContext.

Implementation details:
  - Validates args against the parsed bind placeholders (count and names).
  - Creates a child context with a cancellation after-function that can attempt
    a server-side break/reset when ctx is canceled or times out.
  - Delegates execution to the execStatementExecutor, which performs the TTC
    operations and returns a driver.Result.

The returned Result may expose rows-affected metadata when the server provides it.
*/
func (s *Statement) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.checkConnectionState(); err != nil {
		return nil, err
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
	result, err := s.execStatementExecutor.ExecContext(subContext, s.qualifiedQuery, args)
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
