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
	"testing"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleconfig "github.com/oracle/go-oracledb/v26/oracle/config"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	"golang.org/x/text/language"
)

// execContextFunc adapts a function literal into ExecWithContext for focused
// Statement.ExecContext tests.
type execContextFunc func(context.Context, *qualifiedSQLStatement, []driver.NamedValue) (driver.Result, error)

// ExecContext calls the wrapped function literal.
func (f execContextFunc) ExecContext(ctx context.Context, query *qualifiedSQLStatement, args []driver.NamedValue) (driver.Result, error) {
	return f(ctx, query, args)
}

// queryContextFunc adapts a function literal into QueryWithContext for focused
// Statement.QueryContext tests.
type queryContextFunc func(context.Context, *qualifiedSQLStatement, []driver.NamedValue) (driver.Rows, error)

// QueryContext calls the wrapped function literal.
func (f queryContextFunc) QueryContext(ctx context.Context, query *qualifiedSQLStatement, args []driver.NamedValue) (driver.Rows, error) {
	return f(ctx, query, args)
}

// TestConnection_cancelCurrentExecution verifies cancellation responses, error
// handling, timeout behavior, and connection validity.
func TestConnection_cancelCurrentExecution(t *testing.T) {
	t.Parallel()
	pullError := errors.New("mock pull error")

	tests := []struct {
		name                string
		timeout             int
		noProperties        bool
		cancelErr           error
		pullErr             error
		responseErr         error
		callerCancelled     bool
		wantErr             error
		wantErrorCode       string
		wantCancelCalls     int32
		wantDisconnectCalls int32
		wantPullCalled      bool
		wantInvalid         bool
	}{
		{
			name:            "server cancellation response",
			timeout:         100,
			responseErr:     common.NewOERMessageError("ORA-01013", "user requested cancel of current operation"),
			wantErrorCode:   "ORA-01013",
			wantCancelCalls: 1,
			wantPullCalled:  true,
		},
		{
			name:            "cancel with error",
			timeout:         100,
			cancelErr:       errors.New("mock cancel error"),
			wantErrorCode:   string(oracleErrors.CancelOperationError),
			wantCancelCalls: 1,
			wantInvalid:     true,
		},
		{
			name:            "pull error",
			timeout:         100,
			pullErr:         pullError,
			wantErr:         pullError,
			wantCancelCalls: 1,
			wantPullCalled:  true,
			wantInvalid:     true,
		},
		{
			name:            "caller cancellation does not interrupt configured cancellation",
			timeout:         100,
			callerCancelled: true,
			responseErr:     common.NewOERMessageError("ORA-01013", "user requested cancel of current operation"),
			wantErrorCode:   "ORA-01013",
			wantCancelCalls: 1,
			wantPullCalled:  true,
		},
		{
			name:            "unexpected empty cancellation response",
			timeout:         100,
			wantErrorCode:   string(oracleErrors.ProtocolViolation),
			wantCancelCalls: 1,
			wantPullCalled:  true,
			wantInvalid:     true,
		},
		{
			name:            "zero timeout returns caller context error after background cancellation",
			timeout:         0,
			callerCancelled: true,
			wantErr:         context.Canceled,
			wantCancelCalls: 1,
			wantPullCalled:  true,
			wantInvalid:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockStr := &mockStreamer{
				pullMsg: &mockOer{err: tt.responseErr},
				pullErr: tt.pullErr,
			}
			shelf := newShelf[driverCommon.MessageType]()
			if !tt.noProperties {
				conf := oracleconfig.NewOracleDriverConfig()
				conf.DriverProperties.StatementCancellationTimeout = tt.timeout
				shelf.UpdateDriverConfig(conf)
			}
			shelf.RegisterMessageStreamer(mockStr)

			ns := &mockNetworkSession{
				disconnectErr: nil,
				sleepDuration: 0,
				cancelErr:     tt.cancelErr,
			}
			ns.disconnectCalls.Store(0)
			conn := newTestConnection(shelf, nil, ns)

			ctx := context.Background()
			if tt.callerCancelled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			err := conn.cancelCurrentExecution(ctx)
			// A cancellation that reaches the configured timeout returns to the
			// caller while its cleanup continues in the background. Wait for that
			// cleanup before inspecting mock calls and connection validity.
			conn.waitForCancellation(common.BackgroundContext)

			if got := ns.cancelCalls.Load(); got != tt.wantCancelCalls {
				t.Errorf("CancelOperation calls = %d, want %d", got, tt.wantCancelCalls)
			}
			if got := ns.disconnectCalls.Load(); got != tt.wantDisconnectCalls {
				t.Errorf("Disconnect calls = %d, want %d", got, tt.wantDisconnectCalls)
			}
			if mockStr.pullCalled != tt.wantPullCalled {
				t.Errorf("Pull called = %v, want %v", mockStr.pullCalled, tt.wantPullCalled)
			}
			if tt.wantErrorCode != "" {
				if err == nil {
					t.Fatal("cancelCurrentExecution() error = nil, want a SQL error")
				}
				sqlError, ok := err.(oracleErrors.SQLError)
				if !ok {
					t.Fatalf("Expected error to be SQLError, got %T", err)
				}
				if sqlError.ErrorCode() != tt.wantErrorCode {
					t.Errorf("Error code = %s, want %s", sqlError.ErrorCode(), tt.wantErrorCode)
				}
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Errorf("cancelCurrentExecution() error = %v, want error matching %v", err, tt.wantErr)
			}
			if tt.cancelErr != nil && err != nil {
				sqlError, ok := err.(oracleErrors.SQLError)
				if !ok {
					t.Fatalf("Expected error to be SQLError, got %T", err)
				}
				cause := errors.Unwrap(sqlError)
				if cause == nil {
					t.Fatal("Expected error to have a cause")
				}
				if !errors.Is(cause, tt.cancelErr) {
					t.Error("Expected cause to be cancelErr")
				}
			}
			if got := conn.currentState() == valid; got != !tt.wantInvalid {
				t.Errorf("connection state = %v, want valid = %v", conn.currentState(), !tt.wantInvalid)
			}
		})
	}
}

// TestStatementCheckConnectionState verifies statements report the matching
// Oracle error for cancellingExecution, invalid, and closed connection states.
func TestStatementCheckConnectionState(t *testing.T) {
	t.Parallel()
	shelf := newShelf[driverCommon.MessageType]()
	shelf.RegisterLocalizationService(common.NewLocalizationService(language.English))
	tests := []struct {
		name     string
		state    connectionState
		wantCode string
	}{
		{name: "valid", state: valid},
		{name: "cancellingExecution", state: cancellingExecution, wantCode: string(oracleErrors.ConnectionUnavailable)},
		{name: "invalid", state: invalid, wantCode: string(oracleErrors.ConnectionInvalid)},
		{name: "closed", state: closed, wantCode: string(oracleErrors.ConnectionClosed)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stmt := &Statement{shelf: shelf, _connectionState: tt.state}
			err := stmt.checkConnectionState()
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("checkConnectionState() = %v, want nil", err)
				}
				return
			}
			var sqlErr oracleErrors.SQLError
			if !errors.As(err, &sqlErr) {
				t.Fatalf("checkConnectionState() = %T (%v), want an Oracle SQL error", err, err)
			}
			if got := sqlErr.ErrorCode(); got != tt.wantCode {
				t.Errorf("error code = %s, want %s", got, tt.wantCode)
			}
		})
	}
}

// TestStatementExecutorExecRunExecReturnsPullCancellation verifies a canceled
// pull is returned through the normal RunExecError path.
func TestStatementExecutorExecRunExecReturnsPullCancellation(t *testing.T) {
	t.Parallel()
	mockStr := &mockStreamer{pullErr: context.Canceled}
	shelf := newShelf[driverCommon.MessageType]()
	shelf.RegisterMessageStreamer(mockStr)
	cancelExecutionCalled := false
	shelf.registerCancelExecution(func(ctx context.Context) error {
		cancelExecutionCalled = true
		return nil
	})
	exec := &statementExecutorExec{}
	exec.SetShelf(shelf)
	exec.logger = &common.Odl
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	exec.runExec(ctx, []driverCommon.Message[driverCommon.MessageType]{newOall18()})
	if !cancelExecutionCalled {
		t.Fatal("runExec did not cancel the execution")
	}
}

// TestStatementExecutorSelectRunQueryReturnsPullCancellation verifies a
// canceled query pull is returned through the normal RunQueryError path.
func TestStatementExecutorSelectRunQueryReturnsPullCancellation(t *testing.T) {
	t.Parallel()
	mockStr := &mockStreamer{pullErr: context.Canceled}
	shelf := newShelf[driverCommon.MessageType]()
	shelf.RegisterMessageStreamer(mockStr)
	cancelExecutionCalled := false
	shelf.registerCancelExecution(func(ctx context.Context) error {
		cancelExecutionCalled = true
		return nil
	})
	exec := &statementExecutorSelect{}
	exec.SetShelf(shelf)
	exec.logger = &common.Odl
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	exec.runQuery(ctx, []driverCommon.Message[driverCommon.MessageType]{newOall18()})
	if !cancelExecutionCalled {
		t.Fatal("runQuery did not cancel the execution")
	}
}

// TestStatementExecContextTransactionCancellationBeforeSetup verifies a
// transaction cancellation cannot race an uninitialized statement cancel func.
func TestStatementExecContextTransactionCancellationBeforeSetup(t *testing.T) {
	t.Parallel()
	shelf := newShelf[driverCommon.MessageType]()
	shelf.RegisterMessageStreamer(&mockStreamer{})
	shelf.registerCancelExecution(func(context.Context) error { return nil })
	txCtx, cancelTx := context.WithCancel(context.Background())
	cancelTx()
	shelf.registerTransaction(newTransaction(&connection{shelf: shelf}, txCtx))
	defer shelf.unregisterTransaction()

	query, err := newQualifiedSQLStatement("insert into t values(1)")
	if err != nil {
		t.Fatalf("newQualifiedSQLStatement failed: %v", err)
	}
	stmt := &Statement{
		shelf:          shelf,
		qualifiedQuery: query,
		execStatementExecutor: execContextFunc(func(ctx context.Context, _ *qualifiedSQLStatement, _ []driver.NamedValue) (driver.Result, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
				return nil, errors.New("timed out waiting for transaction cancellation")
			}
		}),
	}

	_, err = stmt.ExecContext(context.Background(), nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecContext error = %v, want context.Canceled", err)
	}
}

// TestStatementQueryContextLocalization verifies query-level errors are
// localized before the error leaves the statement boundary.
func TestStatementQueryContextLocalization(t *testing.T) {
	t.Parallel()

	mockStr := &mockStreamer{}

	shelf := newShelf[driverCommon.MessageType]()
	shelf.RegisterLocalizationService(common.NewLocalizationService(language.French))
	shelf.RegisterMessageStreamer(mockStr)

	stmt := &Statement{
		shelf: shelf,
		queryStatementExecutor: queryContextFunc(func(context.Context, *qualifiedSQLStatement, []driver.NamedValue) (driver.Rows, error) {
			return nil, common.NewOracleError(oracleErrors.InternalError, nil)
		}),
	}

	_, err := stmt.QueryContext(context.Background(), nil)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if sqle, ok := err.(oracleErrors.SQLError); !ok {
		t.Fatalf("expected SQLError, got %T", err)
	} else if sqle.ErrorCode() != string(oracleErrors.InternalError) {
		t.Fatalf("expected error code %s, got %s", oracleErrors.InternalError, sqle.ErrorCode())
	}
	if got, want := err.Error(), "OGD-00062 - une erreur interne s'est produite."; got != want {
		t.Fatalf("unexpected localized error %q, want %q", got, want)
	}
}

func seedPreparedSelectResponse(t *testing.T, ctx context.Context, dbuf *ArrayBasedDataBuffer) {
	t.Helper()

	stream := Oall8Payload(validSelectPreparedDump)
	if len(stream) == 0 {
		t.Fatal("validSelectPreparedDump decode returned empty")
	}
	if err := dbuf.WriteByteWithContext(ctx, byte(TTIDCB)); err != nil {
		t.Fatalf("write TTIDCB header failed: %v", err)
	}
	if err := dbuf.WriteBytesWithContext(ctx, stream); err != nil {
		t.Fatalf("write validSelectPreparedDump stream failed: %v", err)
	}
}

func runSeededStatementQuery(t *testing.T, query string, args []driver.NamedValue) {
	t.Helper()

	ctx := context.Background()
	shelf, _, dbuf := newExecTestShelf(8192)
	registerTestCodecs(shelf, 20)
	seedPreparedSelectResponse(t, ctx, dbuf)

	stmt, err := newStatement(shelf, driverCommon.NewSessionContext(), query)
	if err != nil {
		t.Fatalf("newStatement failed: %v", err)
	}

	rows, err := stmt.QueryContext(ctx, args)
	if err != nil {
		t.Fatalf("QueryContext failed: %v", err)
	}
	if rows == nil {
		t.Fatal("expected rows, got nil")
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close failed: %v", err)
	}
}

func TestStatement_QueryContext_JSONConstructor_NamedBindAfterQuotedKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		query string
	}{
		{
			name:  "bind after quoted key with space",
			query: `select json { '_id' : any_value("DUMMY"),  :bind value count(1) } from dual group by 1`,
		},
		{
			name:  "bind after quoted key without extra space",
			query: `select json { '_id':any_value("DUMMY"), :bind value count(1) } from dual group by 1`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runSeededStatementQuery(t, tt.query, []driver.NamedValue{
				{Name: "bind", Value: "payload"},
			})
		})
	}
}

func TestStatement_QueryContext_JSONConstructor_AdditionalNamedBindShapes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		query string
		args  []driver.NamedValue
	}{
		{
			name:  "named bind as json value",
			query: `SELECT JSON {'key' VALUE :bind} FROM dual`,
			args: []driver.NamedValue{
				{Name: "bind", Value: "abc"},
			},
		},
		{
			name:  "named bind as json key",
			query: `SELECT JSON {:auto VALUE 'value'} FROM dual`,
			args: []driver.NamedValue{
				{Name: "auto", Value: "auto"},
			},
		},
		{
			name:  "named bind as json key before n tick literal",
			query: `SELECT JSON {:company VALUE N'Oracle'} FROM dual`,
			args: []driver.NamedValue{
				{Name: "company", Value: "name"},
			},
		},
		{
			name:  "named bind as json key before q tick literal",
			query: `SELECT JSON {:equilibrium VALUE Q'<Oracle''s>'} FROM dual`,
			args: []driver.NamedValue{
				{Name: "equilibrium", Value: "Bind Value"},
			},
		},
		{
			name:  "named bind as json key before u tick literal",
			query: "SELECT JSON {:auto VALUE U'👍'} FROM dual",
			args: []driver.NamedValue{
				{Name: "auto", Value: "Thumbs Up"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runSeededStatementQuery(t, tt.query, tt.args)
		})
	}
}
