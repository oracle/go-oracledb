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
	"maps"
	"time"
	"weak"

	internalCommon "github.com/oracle/go-oracledb/v26/internal/common"
	common "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	"github.com/oracle/go-oracledb/v26/oracle/errors"
	"github.com/oracle/go-oracledb/v26/oracle/providers"
)

// ttiShelfUser declares a dependency on a TTC shelf.
// Implementors receive the shared TTC shelf to execute their actions.
type ttiShelfUser interface {
	// SetShelf injects the TTC shelf used by the implementor to perform operations.
	SetShelf(shelf *ttiShelf[common.MessageType])
}

// StmtCancellationFunction function that cancel the current statement execution
// by triggering the break/reset protocol
type StmtCancellationFunction func(ctx context.Context) error

// ttiShelf wraps common.Shelf with TTC-specific registries.
// In addition to the base Shelf, it maintains a codecFactory that selects
// encoders/decoders/OAC makers for the negotiated TTC protocol version.
type ttiShelf[T any] struct {
	*common.Shelf[T]
	codecFactory               codecFactory
	_providerRegistry          internalCommon.Registry[providers.Provider]
	_statements                map[*Statement]weak.Pointer[Statement]
	_refCursors                map[*ttcRowsRefCursor]struct{}
	_currentTransaction        oracleTx
	_cancelExecutionFunction   StmtCancellationFunction
	_serverTimeZoneDuration    time.Duration
	_serverTimeZoneDurationSet bool
	_eventService              *eventService
	_validatorRegistry         internalCommon.Registry[stateValidator]
	_lobSession                *lobSession
}

// newShelf creates a new TTC shelf wrapping a fresh common.Shelf[T].
// TTC-specific registries (codecs and OAC makers) are initialized to nil and
// can be populated via RegisterCodecs and RegisterOacs.
func newShelf[T any]() *ttiShelf[T] {
	base := common.NewShelf[T]()
	return &ttiShelf[T]{
		Shelf:              base,
		codecFactory:       nil,
		_statements:        make(map[*Statement]weak.Pointer[Statement]),
		_refCursors:        make(map[*ttcRowsRefCursor]struct{}),
		_eventService:      newEventService(),
		_validatorRegistry: internalCommon.NewRegistry[stateValidator](),
	}
}

// addRefCursor records a REF CURSOR opened on this shelf's connection. Cursor
// IDs are scoped to a server session, so object identity is required to prove
// that a cursor belongs to this physical connection.
func (s *ttiShelf[T]) addRefCursor(cursor *ttcRowsRefCursor) {
	if cursor == nil || cursor.cursorID == 0 {
		return
	}
	s._refCursors[cursor] = struct{}{}
}

// hasRefCursor reports whether this exact REF CURSOR instance belongs to the
// shelf's connection and has not yet been closed.
func (s *ttiShelf[T]) hasRefCursor(cursor *ttcRowsRefCursor) bool {
	_, ok := s._refCursors[cursor]
	return ok
}

// removeRefCursor forgets a REF CURSOR after its OCCA close has been queued.
func (s *ttiShelf[T]) removeRefCursor(cursor *ttcRowsRefCursor) {
	delete(s._refCursors, cursor)
}

// RegisterCodecFactory registers a codecFactory for the negotiated TTC protocol version.
// Any previously registered factory is replaced. Returns the shelf to allow call chaining.
func (s *ttiShelf[T]) RegisterCodecFactory(factory codecFactory) *ttiShelf[T] {
	s.codecFactory = factory
	return s
}

// GetCodecFactory returns the registered codecFactory, or nil if none was registered.
func (s *ttiShelf[T]) GetCodecFactory() codecFactory {
	return s.codecFactory
}

// registerProviderRegistry stores the provider registry associated with this shelf.
//
// Parameters:
//   - providerRegistry: the provider registry to store on the shelf.
func (s *ttiShelf[T]) registerProviderRegistry(providerRegistry internalCommon.Registry[providers.Provider]) {
	s._providerRegistry = providerRegistry
}

// getProviderRegistry returns the provider registry stored on this shelf.
//
// Returns:
//   - the provider registry registered on the shelf, or nil if none was registered.
func (s *ttiShelf[T]) getProviderRegistry() internalCommon.Registry[providers.Provider] {
	return s._providerRegistry
}

// isInTransaction reports whether a transaction is in progress.
//
// Returns:
//   - bool: True if a transaction is registered; otherwise false.
func (s *ttiShelf[T]) isInTransaction() bool {
	if s.getTransaction() == nil {
		return false
	}
	sessionlessTx, ok := s.getTransaction().(*sessionlessTransaction)
	if ok && sessionlessTx.currentTransactionState() == transactionPrepared {
		return false
	}
	return true
}

// registerTransaction registers the current transaction.
//
// Parameters:
//   - t: Transaction to register.
func (s *ttiShelf[T]) registerTransaction(t oracleTx) {
	internalCommon.Odl.Fine("Transaction registered")
	s._currentTransaction = t
}

// unregisterTransaction unregisters the current transaction.
func (s *ttiShelf[T]) unregisterTransaction() {
	internalCommon.Odl.Fine("Transaction unregistered")
	s._currentTransaction = nil
}

// getTransaction returns the current transaction.
//
// Returns:
//   - oracleTx: Current transaction, or nil if none is registered.
func (s *ttiShelf[T]) getTransaction() oracleTx {
	return s._currentTransaction
}

// registerCancelFunction registers the cancel function used to cancel current
// statement execution
//
// Parameters:
//   - cancelExecutionFunction the cancel function
func (s *ttiShelf[T]) registerCancelExecution(cancelExecutionFunction StmtCancellationFunction) {
	s._cancelExecutionFunction = cancelExecutionFunction
}

func (s *ttiShelf[T]) cancelExecution(ctx context.Context) error {
	return s._cancelExecutionFunction(ctx)
}

// registerServerTimeZoneDuration stores the server's timezone offset and marks
// it as initialized.
func (s *ttiShelf[T]) registerServerTimeZoneDuration(serverTimeZoneDuration time.Duration) {
	s._serverTimeZoneDuration = serverTimeZoneDuration
	s._serverTimeZoneDurationSet = true
}

// getServerTimeZoneDuration returns the stored server timezone offset. It is
// zero when no duration has been registered.
func (s *ttiShelf[T]) getServerTimeZoneDuration() time.Duration {
	return s._serverTimeZoneDuration
}

// hasServerTimeZoneDuration reports whether a server timezone duration has
// been registered, including when its value is zero.
func (s *ttiShelf[T]) hasServerTimeZoneDuration() bool {
	return s._serverTimeZoneDurationSet
}

func (s *ttiShelf[T]) getEventService() *eventService {
	return s._eventService
}

// stateValidator reports whether a TTC component is still in a valid state.
// Validators are checked before an operation completes so stale or otherwise
// invalid protocol state can invalidate the operation.
type stateValidator interface {
	// isValid reports whether the associated TTC component is in a valid
	// state.
	isValid(context.Context) bool
}

// registerStateValidator adds a validator to the shelf's connection
// validation chain.
func (s *ttiShelf[T]) registerStateValidator(validator stateValidator) {
	s._validatorRegistry.Register(validator)
}

// checkCurrentState runs all validators registered on the shelf.
//
// Returns an internal error when any validator reports that the state is
// invalid; otherwise it returns nil.
func (s *ttiShelf[T]) checkCurrentState(ctx context.Context) error {
	for _, item := range s._validatorRegistry.GetAll() {
		if item != nil && !item.isValid(ctx) {
			return s.LocalizeError(internalCommon.NewOracleError(errors.InternalError, nil))
		}
	}
	return nil
}

// GetStatements gets all opened statements
//
//	returns a slice of statements
func (s *ttiShelf[T]) GetStatements() []*Statement {
	ss := make([]*Statement, len(s._statements))
	var i = 0
	for v := range maps.Values(s._statements) {
		if v.Value() != nil {
			ss[i] = v.Value()
			i++
		}
	}
	return ss[:i]
}

// AddStatement adds a statement to this shelf
// parameter:
//
//	statement the statement to be added
func (s *ttiShelf[T]) AddStatement(statement *Statement) {
	s._statements[statement] = weak.Make(statement)
}

// RemoveStatement removes a statement from this shelf
// parameter:
//
//	statement the statement to be removed
func (s *ttiShelf[T]) RemoveStatement(statement *Statement) {
	delete(s._statements, statement)
}

// registerLobSession installs the initial LOB session or its replacement on pool reuse.
func (s *ttiShelf[T]) registerLobSession(session *lobSession) {
	s._lobSession = session
}

// getLobSession returns the connection's LOB session, or nil before registration.
func (s *ttiShelf[T]) getLobSession() *lobSession {
	return s._lobSession
}

// lobHandleForSession checks the handle's immutable session identity.
// The caller checks handle state with HandleLive or locatorSnapshot.
func (s *ttiShelf[T]) lobHandleForSession(value internallob.LOBHandle) (*lobHandle, error) {
	handle, _ := value.(*lobHandle)
	switch {
	case handle == nil || handle.session == nil:
		return nil, internalCommon.NewOracleError(errors.InvalidLobSource, nil, "missing LOB handle")
	case !handle.session.Active():
		return nil, internalCommon.NewOracleError(errors.LobValueInvalidated, nil, "LOB session ended")
	case handle.session != s.getLobSession():
		return nil, internalCommon.NewOracleError(errors.InvalidLobSource, nil, "LOB locator connection")
	}
	return handle, nil
}
