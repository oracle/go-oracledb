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
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"reflect"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/oracle/datatype"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// connectionState identifies the lifecycle state of a physical connection.
type connectionState uint8

const (
	// valid indicates that the connection can be used.
	valid connectionState = iota
	// cancellingExecution indicates that the connection is completing a
	// cancellation.
	cancellingExecution
	// invalid indicates that the connection cannot be reused.
	invalid
	// closed indicates that the connection has been closed.
	closed
)

// connection implements database/sql/driver.Conn and holds negotiated session
// artifacts.
type connection struct {
	shelf   *ttiShelf[driverCommon.MessageType]
	sessCtx *driverCommon.SessionContext
	ns      driverCommon.NetworkSession
	// _requestStartCallbacks contains callbacks run when the connection is
	// borrowed from the pool (ResetSession).
	_requestStartCallbacks []*requestBoundaryCallback
	// _requestEndCallbacks contains callbacks run when the connection is
	// returned to the pool (IsValid).
	_requestEndCallbacks []*requestBoundaryCallback
	// _state is the connection lifecycle state. State transitions are made
	// through setState so interested listeners receive the corresponding event.
	_state connectionState
	// _cancelDone is closed when statement cancellation has completed. The
	// cancellation result is stored in a local variable inside
	// cancelCurrentExecution.
	_cancelDone chan struct{}
	// _connectionStateMu protects the connection state and cancellation
	// completion channel.
	_connectionStateMu sync.Mutex

	// _drcpState keeps track of the configured DRCP pooling mode.
	_drcpState drcpState

	_logger *common.OracleLogger
}

type drcpState int

const (
	_drcpDisabled drcpState = iota // DRCP not used
	_drcpEnabled                   // DRCP  used
)

// cancellationInProgress reports whether cancellation is still using the
// connection's message stream.
func (c *connection) cancellationInProgress() bool {
	c._connectionStateMu.Lock()
	defer c._connectionStateMu.Unlock()
	if c._state == cancellingExecution {
		return true
	}
	if c._cancelDone == nil {
		return false
	}
	select {
	case <-c._cancelDone:
		return false
	default:
		return true
	}
}

// waitForCancellation waits for the current statement cancellation to finish.
// The context bounds how long the caller waits; if it is canceled first, this
// method returns ctx.Err() while statement cancellation continues in the
// background. It returns immediately if no cancellation is in progress.
func (c *connection) waitForCancellation(ctx context.Context) error {
	c._connectionStateMu.Lock()
	done := c._cancelDone
	if done == nil {
		c._connectionStateMu.Unlock()
		return nil
	}
	c._connectionStateMu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// currentState returns the connection's current lifecycle state.
func (c *connection) currentState() connectionState {
	c._connectionStateMu.Lock()
	defer c._connectionStateMu.Unlock()
	return c._state
}

// stateError returns a localized error if the connection's current state does
// not allow it to be used.
func (c *connection) stateError() error {
	err := stateError(c.currentState())
	if err != nil {
		return c.shelf.LocalizeError(err)
	}
	return nil
}

// stateError returns the error appropriate for using the connection in its
// current state.
func stateError(state connectionState) error {
	switch state {
	case valid:
		return nil
	case cancellingExecution:
		return common.NewOracleError(oracleErrors.ConnectionUnavailable, nil)
	case invalid:
		return common.NewOracleError(oracleErrors.ConnectionInvalid, driver.ErrBadConn)
	case closed:
		return common.NewOracleError(oracleErrors.ConnectionClosed, driver.ErrBadConn)
	default:
		return common.NewOracleError(oracleErrors.InternalError, nil)
	}
}

// setState updates the connection lifecycle state and raises a
// connectionStateChangedEvent carrying the new state.
func (c *connection) setState(state connectionState) {
	c._connectionStateMu.Lock()
	previousState := c._state
	if previousState == state {
		c._connectionStateMu.Unlock()
		return
	}
	c._state = state
	c._connectionStateMu.Unlock()

	c.shelf.getEventService().post(connectionStateChangedEvent, state)

}

// newConnection constructs a new Oracle connection wrapping negotiated state.
// It returns an error when the server timezone cannot be initialized.
//
// Parameters:
//   - ctx: Context used while initializing the connection.
//   - shelf: TTC message, capability, and event state for the connection.
//   - sessCtx: Session context negotiated with the server.
//   - ns: Network session used by the connection.
//
// Returns:
//   - *connection: Initialized connection.
//   - error: Error if connection initialization fails.
func newConnection(
	ctx context.Context,
	shelf *ttiShelf[driverCommon.MessageType],
	sessCtx *driverCommon.SessionContext,
	ns driverCommon.NetworkSession,
) (*connection, error) {
	conn := &connection{
		shelf:      shelf,
		sessCtx:    sessCtx,
		ns:         ns,
		_state:     valid,
		_drcpState: _drcpDisabled,
	}

	var id = sessCtx.GetClientProperties().GetProperty(driverCommon.SessionUuid)
	if id != nil {
		conn._logger = common.OdlT(sessCtx.GetClientProperties().GetProperty(driverCommon.SessionUuid).(string))
	} else {
		conn._logger = common.OdlT("N/A")
	}

	if shelf.Shelf.GetDriverConfig().ConnectionProperties.ServerType == common.ServerTypePooled {
		conn._drcpState = _drcpEnabled
	}

	conn.registerEventListeners(conn.shelf.getEventService())
	conn._registerHandleEndOfCallStatus()
	conn.shelf.registerCancelExecution(conn.cancelCurrentExecution)
	if !conn.shelf.hasServerTimeZoneDuration() {
		if err := conn._registerServerTimezoneDuration(ctx); err != nil {
			return nil, err
		}
	}
	return conn, nil
}

// initializeRequestBoundaryCallbacks installs request-boundary callbacks on
// the connection.
func (c *connection) initializeRequestBoundaryCallbacks(requestStartCallbacks []*requestBoundaryCallback, requestEndCallbacks []*requestBoundaryCallback) {
	c._requestStartCallbacks = requestStartCallbacks
	c._requestEndCallbacks = requestEndCallbacks
}

/*
Prepare creates a new statement for the provided SQL query. This function is deprecated.
It is preferred to call Conn.PrepareContext(context, query)

Description:
  - Implements database/sql/driver.Conn.Prepare by delegating to PrepareContext
    with a background context.

Parameters:
- query: SQL text to prepare.

Output:
  - driver.Stmt: Statement bound to this connection and query.
  - error: Non-nil if the connection is closed/invalid or statement creation fails
    (propagated from PrepareContext).
*/
func (c *connection) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(common.BackgroundContext, query)
}

/*
PrepareContext creates a new statement for the provided SQL query using the supplied context.

Description:
  - Validates the connection is open and usable; if closed or invalid, returns an Oracle error.
  - Creates a TTC statement bound to this connection and returns it. The provided context is
    accepted for API symmetry and cancellation/deadline propagation for future extensions.

Parameters:
- ctx: Context for the prepare operation (cancellation, deadlines).
- query: SQL text to prepare.

Returns:
- driver.Stmt: Prepared statement bound to this connection and query.
- error: Non-nil if the connection is closed/invalid.
*/
func (c *connection) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.stateError(); err != nil {
		return nil, err
	}
	c._logger.Fine("Connection.PrepareContext: creating statement...")
	stmt, err := newStatement(c.shelf, c.sessCtx, query)
	if err != nil {
		return nil, c.shelf.LocalizeError(err)
	}
	return stmt, nil
}

// ExecContext implements driver.ExecerContext.
// It creates a TTC Statement and delegates the execution.
func (c *connection) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.stateError(); err != nil {
		return nil, err
	}
	c._logger.Fine("Connection.ExecContext: creating statement...")
	stmt, err := newStatement(c.shelf, c.sessCtx, query)
	if err != nil {
		return nil, c.shelf.LocalizeError(err)
	}
	defer func() {
		err := stmt.Close()
		if err != nil {
			common.Odl.Warn("Connection.ExecContext: failed to close statement", "error", err)
		}
	}()
	result, execErr := stmt.ExecContext(ctx, args)
	return result, c.shelf.LocalizeError(execErr)
}

// QueryContext implements driver.QueryerContext.
// It creates a TTC Statement and delegates the query.
func (c *connection) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.stateError(); err != nil {
		return nil, err
	}
	c._logger.Fine("Connection.QueryContext: creating statement...")
	stmt, err := newStatement(c.shelf, c.sessCtx, query)
	if err != nil {
		return nil, c.shelf.LocalizeError(err)
	}
	defer func() {
		err := stmt.Close()
		if err != nil {
			common.Odl.Warn("Connection.ExecContext: failed to close statement", "error", err)
		}
	}()
	result, err := stmt.QueryContext(ctx, args)
	if err != nil {
		return nil, c.shelf.LocalizeError(err)
	}
	return result, nil
}

// GetRows fetches an already-decoded REF CURSOR on its owning connection.
// It is called by oracle.connectionWrapper before the cursor is exposed as
// standard database/sql rows.
func (c *connection) GetRows(ctx context.Context, rows driver.Rows) error {
	cursor, _ := rows.(*ttcRowsRefCursor)
	// Check ownership before setting any fetch dependencies. Doing this after
	// injection would let a cursor returned by another physical connection be claimed.
	if !c.shelf.hasRefCursor(cursor) {
		common.Odl.Error("REF CURSOR fetch rejected because cursor belongs to another connection", "cursorID", cursor.cursorID)
		return common.NewOracleError(oracleErrors.RefCursorConnectionMismatch, nil)
	}
	// Configure the rows with their owning connection's dependencies.
	cursor.attachShelf(c.shelf)
	cursor.attachSessionContext(c.sessCtx)
	err := cursor.Fetch(ctx)
	if err != nil {
		common.Odl.Error("REF CURSOR fetch failed", "error", err)
		return err
	}
	return nil
}

// cancelCurrentExecution sends a request to the database to cancel the current
// operation
func (c *connection) cancelCurrentExecution(ctx context.Context) error {
	common.Odl.Debug("context canceled; starting statement cancellation")

	properties := c.shelf.GetDriverConfig().DriverProperties
	statementCancellationTimeout := time.Duration(properties.StatementCancellationTimeout) * time.Second
	// If the context was canceled because its deadline expired, continue
	// cancellation in the background.
	if ctx.Err() == context.DeadlineExceeded {
		statementCancellationTimeout = 0 * time.Second
	}
	// This context ensures the caller does not wait indefinitely for statement
	// cancellation.
	cancelContext, cancel := context.WithTimeout(common.BackgroundContext, statementCancellationTimeout)
	defer cancel()

	// Create a completion channel to synchronize statement cancellation.
	c._connectionStateMu.Lock()
	c._cancelDone = make(chan struct{})
	done := c._cancelDone
	c._connectionStateMu.Unlock()

	// Set the state to cancellingExecution so the connection cannot be used
	// until cancellation completes.
	c.setState(cancellingExecution)

	var cancelErr error
	// Start a goroutine to cancel the statement in the background.
	go func() {
		// Run the background statement cancellation.
		cancelErr = cancelCurrentOperation(c, common.BackgroundContext, ctx.Err())
		// Publish the result before closing the completion channel. Closing the
		// channel provides a broadcast notification to all waiters.
		c._connectionStateMu.Lock()
		close(done)
		c._connectionStateMu.Unlock()
		// If cancellation succeeds and the connection has not been invalidated,
		// restore its state to valid.
		if c.currentState() == cancellingExecution {
			c.setState(valid)
		}
	}()

	select {
	case <-done:
		common.Odl.Debug("statement cancellation finished before cancellation context timeout")
		// Return the error from background cancellation.
		return cancelErr
	case <-cancelContext.Done():
		common.Odl.Debug("cancellation context timed out; cancellation is still running in the background")
		// Return the original context error and let cancellation continue in
		// the background.
		return ctx.Err()
	}

}

// cancelCurrentOperation cancels the current database operation and
// reads the server's cancellation response. It invalidates the connection if
// cancellation fails or the response is invalid, and returns the cancellation
// error to the statement.
func cancelCurrentOperation(c *connection, cancelContext context.Context, originalError error) error {
	if err := c.ns.CancelOperation(cancelContext); err != nil {
		// If an error occurs during cancellation, mark the connection as
		// invalid so that it will be dropped from the pool.
		common.Odl.Debug("Statement cancellation failed; invalidating connection")
		c.setState(invalid)
		e := common.NewOracleError(oracleErrors.CancelOperationError, err, nil)
		return c.shelf.LocalizeError(e)
	}

	msg, err := c.shelf.GetMessageStreamer().Pull(cancelContext, TTIOER)
	if err != nil {
		// If an error occurs while retrieving the response, mark the
		// connection as invalid so that it will be dropped from the pool.
		c.setState(invalid)
		if errors.Is(err, cancelContext.Err()) {
			common.Odl.Debug("The cancellation timed out before a result was received; the connection was invalidated")
			// If the context was canceled, return the original context
			// cancellation error.
			return originalError
		} else {
			// Return the error.
			common.Odl.Debug("An error occurred while reading the statement cancellation result; the connection was invalidated")
			return c.shelf.LocalizeError(err)
		}
	}
	// Extract and return the error produced by the canceled operation.
	err = msg.(tTIOerIface).getError()
	if err == nil {
		common.Odl.Debug("TTIOER message received after statement cancellation was not an error; the connection was invalidated")
		// A TTIOER message after statement cancellation should contain an error.
		// Otherwise, return a protocol violation and invalidate the connection.
		c.setState(invalid)
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.ProtocolViolation, originalError))
	}
	// Return the error to the calling statement
	common.Odl.Debug("TTIOER message received after statement cancellation; returning it to the statement for handling")
	return c.shelf.LocalizeError(err)
}

// connectionStatusProvider is implemented by messages that may receive
// end-of-call status, such as TTIOER and TTISTA.
//
// An end-of-call status message contains information about the current
// connection, such as whether it is being drained or has an active
// transaction. Messages that implement this interface are handled by the
// connection to update its status.
type connectionStatusProvider interface {
	// isBeingDrained returns true if the connection should be dropped due to a
	// planned-down; otherwise, it returns false.
	//
	// Returns:
	//   - bool: Whether the connection should be dropped.
	isBeingDrained() bool
	// transactionState returns the End-of-Call transaction status reported by the server
	//
	// Returns:
	//   - endOfCallStatusTransactionState: the status reported by the server
	transactionState() endOfCallStatusTransactionState
}

// _registerHandleEndOfCallStatus registers post-unmarshal callbacks that
// handle end-of-call status messages.
//
// Parameters:
//   - shelf: TTC shelf whose message streamer receives the callbacks.
//   - connection: Connection whose validity is updated by the callbacks.
//
// Returns:
//   - None. The callbacks are registered on the message streamer.
func (c *connection) _registerHandleEndOfCallStatus() {
	messageStreamer := c.shelf.GetMessageStreamer().(MessageStreamerInterface)
	messageStreamer.RegisterPostUnmarshallCallback(TTIOER, c._handleEndOfCallStatus)
	messageStreamer.RegisterPostUnmarshallCallback(TTISTA, c._handleEndOfCallStatus)
}

// _handleEndOfCallStatus is a post-unmarshal callback that handles end-of-call
// messages. It can invalidate connections that should be dropped, or update the
// connection's active transaction status. Messages are kept in the queue to be
// handled by the caller.
//
// Parameters:
//   - msg: Message containing end-of-call status.
//   - _: Previous unmarshalling error, ignored by this callback.
//
// Returns:
//   - bool: Always true so the message remains available to the caller.
//   - error: Always nil.
func (c *connection) _handleEndOfCallStatus(msg driverCommon.Message[driverCommon.MessageType], _ error) (bool, error) {
	// If the connectionShouldBeDropped flag was received in TTISTA or TTIOER, it means
	// that the connection is being drained and it should be closed and not
	// released to the connection pool.
	if msg.(connectionStatusProvider).isBeingDrained() {
		c.setState(invalid)
	}
	// check for active transaction
	transactionState := msg.(connectionStatusProvider).transactionState()
	currentTransaction := c.shelf.getTransaction()
	switch transactionState {
	case active:
		common.Odl.Finest("There is an active transaction")
		// The state is received on all round-trips, the state is only
		// updated if it is still at transactionStartedClient.
		if currentTransaction != nil && currentTransaction.currentTransactionState() == transactionStartedClient {
			common.Odl.Fine("Transaction started on server")
			// Standard transactions are acknowledged through End-of-Call
			// status. Sessionless transactions use the SESSIONLESS_GTRID
			// session-property event instead.
			currentTransaction.transactionState(transactionStartedServer)
		}
	case inactive:
		common.Odl.Finest("There is no active transaction")
		if currentTransaction != nil {
			common.Odl.Fine("Transaction ended on server")
			// The server no longer has a standard transaction that was
			// registered locally.
			currentTransaction.endTransaction()
		}
	}
	// return always true, the incoming message should be kept
	return true, nil
}

// String implements the Stringer interface.
//
// Returns:
//   - string: Human-readable connection state.
func (c *connection) String() string {
	state := c.currentState()
	var id = c.sessCtx.GetClientProperties().GetProperty(driverCommon.SessionUuid)
	if id == nil {
		id = "N/A"
	} else {
		id = id.(string)
	}
	return fmt.Sprintf("Connection { id: %v, state: %v }",
		id,
		state)
}

// registerEventListeners registers connection handlers for connection and
// session-property events.
//
// Parameters:
//   - service: Event service receiving the connection handlers.
//
// Returns:
//   - None. The listeners are registered on service.
func (c *connection) registerEventListeners(service *eventService) {
	service.register(c, streamerStaleEvent)
	service.register(c, streamerOverFlowEvent)
	service.register(c, sessionPropertiesUpdateEvent)
}

// notify implements eventListener.
//
// Parameters:
//   - event: Event received by the connection.
//
// Returns:
//   - None. Connection state and transaction state may be updated in place.
func (c *connection) notify(event eventType, e eventData) {
	switch event {
	case streamerStaleEvent:
		c._logger.Fine("Connection.notify: streamer stale received")
		c.setState(invalid)
	case streamerOverFlowEvent:
		c._logger.Fine("Connection.notify: streamer overflow received")
		c.setState(invalid)
	case sessionPropertiesUpdateEvent:
		common.Odl.Debug("Connection.notify: session properties changed")
		c.handleSessionPropertyChange(e)
	default:
		common.Odl.Fine("Connection.notify: received", "evt", event)
	}
}

// CheckNamedValue handles binds that need driver-specific conversion.
func (c *connection) CheckNamedValue(nv *driver.NamedValue) error {
	return c.shelf.LocalizeError(checkNamedValue(nv))
}

// checkNamedValue preserves driver-native bind values, validates sql.Out
// destinations, and returns Oracle errors for invalid output binds.
func checkNamedValue(nv *driver.NamedValue) error {
	if nv == nil {
		return driver.ErrSkip
	}
	// Preserve named driver values that require a registered encoder. Add future
	// native bind types here instead of giving each type its own checker.
	switch nv.Value.(type) {
	case datatype.VectorFloat64, datatype.VectorFloat32,
		datatype.VectorInt8, datatype.VectorBinary, datatype.Long, datatype.LongRaw, driver.Rows:
		return nil
	}
	if out, ok := nv.Value.(sql.Out); ok {
		if isRefCursorDestination(out.Dest) {
			return nil
		}
		// REF CURSOR OUT binds must use *datatype.Cursor, not the driver.Rows
		// protocol interface.
		if _, ok := out.Dest.(*driver.Rows); ok {
			return common.NewOracleError(oracleErrors.InvalidRefCursorOutParameter, nil)
		}
		// Destination must be provided for output binding.
		if out.Dest == nil {
			return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, errors.New("nil destination"))
		}

		destInfo := reflect.ValueOf(out.Dest)
		// Destination must be a pointer so the driver can write back the value.
		if destInfo.Kind() != reflect.Ptr {
			return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, errors.New("non pointer"))
		}

		// Destination pointer must not be nil.
		if destInfo.IsNil() {
			return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, errors.New("nil pointer"))
		}

		pointedValue := reflect.Indirect(destInfo)
		// Pointer-to-pointer is not supported; only pointer-to-value is allowed.
		if pointedValue.Kind() == reflect.Ptr {
			return common.NewOracleError(oracleErrors.InvalidSqlOutParameter, errors.New("double pointer"))
		}

		_, err := driver.DefaultParameterConverter.ConvertValue(out.Dest)
		return err
	}
	// Keep unsigned values that database/sql cannot fit in int64.
	for value := reflect.ValueOf(nv.Value); value.IsValid(); value = value.Elem() {
		if _, ok := value.Interface().(driver.Valuer); ok {
			return driver.ErrSkip
		}
		switch value.Kind() {
		case reflect.Pointer:
			continue
		case reflect.Uint, reflect.Uint64:
			if u := value.Uint(); u > math.MaxInt64 {
				nv.Value = u
				return nil
			}
		}
		break
	}
	return driver.ErrSkip
}

// isRefCursorDestination reports whether v is a destination pointer for a REF CURSOR OUT bind.
func isRefCursorDestination(v any) bool {
	_, ok := v.(*datatype.Cursor)
	return ok
}

func (c *connection) _registerServerTimezoneDuration(ctx context.Context) error {
	// DBTIMEZONE can return either a region name or an offset; TZ_OFFSET normalizes
	// both forms to the +/-HH:MM format expected by parseTimeZone.
	rows, err := c.QueryContext(ctx, "SELECT TZ_OFFSET(DBTIMEZONE) FROM SYS.DUAL", nil)
	if err != nil {
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.ServerTimeZoneError, err, "query"))
	}
	defer func() {
		err := rows.Close()
		if err != nil {
			c._logger.Warn("_registerServerTimezoneOffset: failed to close rows", "error", err)
		}
	}()
	values := make([]driver.Value, 1)
	var serverTimeZone string
	values[0] = &serverTimeZone
	if err := rows.Next(values); err != nil {
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.ServerTimeZoneError, err, "retrieve"))
	}
	serverTimeZoneValue := values[0].(string)
	serverTimeZoneDuration, err := parseTimeZone(serverTimeZoneValue)
	if err != nil {
		return err
	}
	c.shelf.registerServerTimeZoneDuration(serverTimeZoneDuration)
	return nil
}

// parseTimeZone parses an Oracle-style timezone string such as "+05:30" or "-08:15".
//
// Parameters:
//   - timezone: The timezone string to parse.
//
// Returns:
//   - duration: The parsed signed timezone offset.
//   - err: An error describing why parsing failed, or nil on success.
func parseTimeZone(timezone string) (time.Duration, error) {
	var sign int = 1
	trimmedTimezone := timezone
	if strings.HasPrefix(trimmedTimezone, "-") {
		sign = -1
		trimmedTimezone = trimmedTimezone[1:]
	} else if strings.HasPrefix(trimmedTimezone, "+") {
		trimmedTimezone = trimmedTimezone[1:]
	}

	items := strings.Split(trimmedTimezone, ":")
	if len(items) != 2 {
		return 0, common.NewOracleError(oracleErrors.ServerTimeZoneError, nil, "parse")
	}

	TZH, err := strconv.Atoi(items[0])
	if err != nil {
		return 0, common.NewOracleError(oracleErrors.ServerTimeZoneError, err, "parse")
	}
	TZM, err := strconv.Atoi(items[1])
	if err != nil {
		return 0, common.NewOracleError(oracleErrors.ServerTimeZoneError, err, "parse")
	}

	duration, err := time.ParseDuration(strconv.Itoa(TZH) + "h" + strconv.Itoa(TZM) + "m")
	if err != nil {
		return 0, common.NewOracleError(oracleErrors.ServerTimeZoneError, err, "parse")
	}
	if sign < 0 {
		duration = -duration
	}
	return duration, nil
}

// handleSessionPropertyChange applies a sessionless transaction state change
// reported through the SESSIONLESS_GTRID session property.
func (c *connection) handleSessionPropertyChange(eventData eventData) {
	updateEventData, _ := eventData.(sessionPropertiesUpdateEventData)
	newValue := updateEventData.sessionProperties().GetProperty(sessionlessGlobalTransactionIDProperty)
	sync, ok := newValue.(*sessionlessGlobalTransactionIDSync)
	if !ok || sync == nil {
		common.Odl.Finest("Session properties have been updated, but it did not contain SESSIONLESS_GTRID property")
		return
	}

	switch {
	case sync.isSet() && sync.isStartSuspendClient():
		// the client transaction has started on the server
		common.Odl.Fine("Client transaction started", "global transaction ID", hex.EncodeToString(sync.globalTransactionID))
		if sessionlessTx, ok := c.shelf.getTransaction().(*sessionlessTransaction); ok {
			if !slices.Equal(sessionlessTx.globalTransactionID, sync.GlobalTransactionID()) {
				sessionlessTx.globalTransactionID = sync.GlobalTransactionID()
			}
			common.Odl.Fine("Setting transaction state to started on server")
			sessionlessTx.transactionState(transactionStartedServer)
		}
	case sync.isUnset() && sync.isStartSuspendClient():
		// the client transaction has been suspended on the server
		common.Odl.Fine("Client transaction suspended", "global transaction ID", hex.EncodeToString(sync.globalTransactionID))
		if sessionlessTx, ok := c.shelf.getTransaction().(*sessionlessTransaction); ok {
			common.Odl.Fine("Transaction suspended on server, ending transaction")
			sessionlessTx.endTransaction()
		}
	case sync.isUnset() && sync.isEnded():
		// the client transaction has ended on the server
		common.Odl.Fine("Transaction ended", "global transaction ID", hex.EncodeToString(sync.globalTransactionID))
		if sessionlessTx, ok := c.shelf.getTransaction().(*sessionlessTransaction); ok {
			common.Odl.Fine("Transaction ended on server, ending transaction")
			sessionlessTx.endTransaction()
		}
	case sync.isSet() && sync.isStartSuspendServer():
		common.Odl.Finest("Server transaction started", "global transaction ID", hex.EncodeToString(sync.globalTransactionID))
	case sync.isUnset() && sync.isStartSuspendServer():
		common.Odl.Finest("Server transaction suspended", "global transaction ID", hex.EncodeToString(sync.globalTransactionID))
	}
}

// detachFromResidentPool detaches the connection from the DRCP pool
//
//	parameter:
//	 - ctx the context to use
//	returns:
//	  error : if detach failed.
func (c *connection) detachFromResidentPool(ctx context.Context) error {
	c._logger.Debug("detaching the connection from remote DRCP pool")

	function, err := c.shelf.Shelf.GetMessageFactory().GetMessageForFunction(TTIONEWAYFN, ocsessrls)
	if err != nil {
		return common.NewOracleError(oracleErrors.DRCPDettachFailed, err)
	}

	relMsg := function.(*ttiOCSessrel)

	err = c.shelf.GetMessageStreamer().Push(ctx, relMsg)
	if err != nil {
		c._logger.Debug("Connection.DetachFromResidentPool failed to send detach request")
		return common.NewOracleError(oracleErrors.DRCPDettachFailed, err)
	}
	err = c.shelf.GetMessageStreamer().Flush(ctx)
	if err != nil {
		c._logger.Debug("Connection.DetachFromResidentPool failed to flush detach request")
		return common.NewOracleError(oracleErrors.DRCPDettachFailed, err)
	}

	c._logger.Debug("DRCP detach done")

	return nil
}
