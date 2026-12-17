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
	"errors"
	"sync"
	"sync/atomic"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// tempLOB tracks a temporary locator's lifetime. Only shared locators use
// id and refs. A value-based or quasi locator has its own entry per result.
type tempLOB struct {
	ownership   lobOwnership
	id          lobID
	refs        int
	freeLocator driverCommon.B1Array
}

// lobSession owns TTC dispatch and LOB resources for one physical connection.
// Row-scoped streams and checkout-bound handles share its executors.
type lobSession struct {
	invalid atomic.Bool

	// checkoutMu protects checkout identity, handle state, and pending frees.
	// Scan and local Close can change this state outside the database/sql lock.
	checkoutMu sync.Mutex
	checkout   *lobCheckout
	// handles contains usable handles and temporary handles retained for cleanup.
	handles map[*lobHandle]struct{}
	// A nil entry reserves the ID while its free is in the TTC streamer.
	temporary map[lobID]*tempLOB
	// Key by entry so independent value-based frees never collide by ID.
	pendingFrees map[*tempLOB]struct{}

	// The shelf and executors are configured once with the negotiated session.
	initOnce     sync.Once
	shelf        *ttiShelf[driverCommon.MessageType]
	blobExecutor *blobExecutor
	clobExecutor *clobExecutor
}

// lobCheckout identifies a single use of a pooled Oracle connection.
type lobCheckout struct{ session *lobSession }

// Active reports whether the checkout still owns its physical session.
func (checkout *lobCheckout) Active() bool {
	session := checkout.session
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	return session.checkout == checkout
}

// lobSessionFor initializes the shared executors on first use. Each locator,
// offset and buffer remains owned by its caller.
func lobSessionFor(shelf *ttiShelf[driverCommon.MessageType], sessionCtx *driverCommon.SessionContext) *lobSession {
	session := shelf.lobState
	session.initOnce.Do(func() {
		session.shelf = shelf
		session.blobExecutor = newBlobExecutor()
		session.blobExecutor.SetShelf(shelf.Shelf)
		session.clobExecutor = newClobExecutor()
		session.clobExecutor.SetSessionContext(sessionCtx)
		session.clobExecutor.SetShelf(shelf.Shelf)
	})
	return session
}

// markInvalid makes the physical session unusable and invalidates its handles.
func (session *lobSession) markInvalid() {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	session.invalid.Store(true)
	session.checkout = nil
	session.invalidateHandlesLocked(false)
	// Preserve only pending frees for a possible graceful LOGOFF.
	for id, entry := range session.temporary {
		if entry == nil || entry.refs != 0 {
			delete(session.temporary, id)
		}
	}
}

// isInvalid reports whether the physical session can no longer carry out LOB operations.
func (session *lobSession) isInvalid() bool {
	return session.invalid.Load()
}

// currentCheckout gets or creates the identity of the current checkout.
func (session *lobSession) currentCheckout() (internallob.LOBCheckout, error) {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	if session.isInvalid() {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "typed LOB connection")
	}
	if session.checkout == nil {
		session.checkout = &lobCheckout{session: session}
	}
	return session.checkout, nil
}

// endCheckout invalidates all handles and queues any remaining temporary frees.
func (session *lobSession) endCheckout() {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	session.checkout = nil
	session.invalidateHandlesLocked(true)
}

// invalidateHandlesLocked invalidates registered handles and optionally queues
// temporary locators for cleanup when a checkout ends. The caller holds
// checkoutMu. A physically invalid session skips queuing because it cannot send
// another cleanup request.
func (session *lobSession) invalidateHandlesLocked(queueTemporaryFrees bool) {
	for handle := range session.handles {
		if queueTemporaryFrees && handle.IsTemporary() {
			session.releaseTemporaryLocked(handle.temporary, handle.locator)
		}
		handle.state = lobHandleInvalid
		handle.locator = nil
	}
	clear(session.handles)
}

// registerLOBHandle takes ownership of loc only after verifying the checkout.
// A failed Scan must leave the locator with the row that supplied it.
func (session *lobSession) registerLOBHandle(owner internallob.LOBCheckout, kind internallob.Kind, loc *locator, temporary bool) (*lobHandle, error) {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	checkout, _ := owner.(*lobCheckout)
	if checkout == nil || checkout.session != session {
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "LOB locator connection")
	}
	if session.checkout != checkout {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "typed LOB checkout ended")
	}
	var entry *tempLOB
	if temporary {
		var err error
		entry, err = session.retainTemporaryLocked(loc)
		if err != nil {
			return nil, err
		}
	} else if loc == nil || loc.length() == 0 || loc.ownership() != lobPersistent {
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "persistent locator required")
	}
	if session.handles == nil {
		session.handles = make(map[*lobHandle]struct{})
	}
	handle := &lobHandle{
		checkout:  checkout,
		kind:      kind,
		locator:   loc,
		temporary: entry,
		state:     lobHandleLive,
	}
	session.handles[handle] = struct{}{}
	return handle, nil
}

// retainTemporaryLocked acquires one owner. A pending free can be canceled
// until its locator has been handed to the streamer. The caller holds checkoutMu.
func (session *lobSession) retainTemporaryLocked(loc *locator) (*tempLOB, error) {
	ownership := loc.ownership()
	if ownership == lobIndividualTemporary || ownership == lobLocalTemporary {
		return &tempLOB{ownership: ownership}, nil
	}
	id, err := loc.temporaryID()
	if err != nil {
		return nil, err
	}
	entry, found := session.temporary[id]
	switch {
	case !found:
		if session.temporary == nil {
			session.temporary = make(map[lobID]*tempLOB)
		}
		entry = &tempLOB{ownership: ownership, id: id}
		session.temporary[id] = entry
	case entry == nil:
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "temporary LOB free in progress")
	case entry.refs == 0:
		entry.freeLocator = nil
		delete(session.pendingFrees, entry)
	}
	entry.refs++
	return entry, nil
}

// releaseTemporaryLocked queues an eligible locator once its last owner
// releases it. The caller holds checkoutMu and retires the handle.
func (session *lobSession) releaseTemporaryLocked(entry *tempLOB, loc *locator) {
	switch entry.ownership {
	case lobLocalTemporary:
		return
	case lobSharedTemporary:
		entry.refs--
		if entry.refs != 0 {
			return
		}
	}
	loc.clearAccessState()
	entry.freeLocator = loc.locatorBytes
	if session.pendingFrees == nil {
		session.pendingFrees = make(map[*tempLOB]struct{})
	}
	session.pendingFrees[entry] = struct{}{}
}

// hasPendingFrees reports whether pool return needs to send a cleanup request.
func (session *lobSession) hasPendingFrees() bool {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	return len(session.pendingFrees) != 0
}

// reservePendingFrees prevents a new owner from canceling a free after the
// streamer has taken its locator. No network operation holds checkoutMu.
func (session *lobSession) reservePendingFrees() []*tempLOB {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	frees := session.takePendingFrees()
	for _, entry := range frees {
		if entry.ownership == lobSharedTemporary {
			session.temporary[entry.id] = nil
		}
	}
	return frees
}

// takePendingFrees drains the pending set into one TTC batch. The caller
// holds checkoutMu until the streamer has reserved the shared IDs.
func (session *lobSession) takePendingFrees() []*tempLOB {
	if len(session.pendingFrees) == 0 {
		return nil
	}
	frees := make([]*tempLOB, 0, len(session.pendingFrees))
	for entry := range session.pendingFrees {
		frees = append(frees, entry)
	}
	clear(session.pendingFrees)
	return frees
}

// finishFrees releases the streamer's reservations. Only a batch discarded
// before marshaling can be returned to the pending queue.
func (session *lobSession) finishFrees(frees []*tempLOB, restore bool) {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	restore = restore && !session.isInvalid()
	for _, entry := range frees {
		if entry.ownership == lobSharedTemporary {
			if restore {
				session.temporary[entry.id] = entry
			} else {
				delete(session.temporary, entry.id)
			}
		}
		if restore {
			session.pendingFrees[entry] = struct{}{}
		} else {
			entry.freeLocator = nil
		}
	}
}

// discardPendingFrees drops cleanup work when the physical session ends.
func (session *lobSession) discardPendingFrees() {
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	session.temporary = nil
	session.pendingFrees = nil
}

// executorForKind returns the cached base executor for operations shared by all
// supported LOB kinds.
//
// Parameters:
//   - kind: BLOB, CLOB, or NCLOB family to dispatch.
//
// Returns:
//   - *lobExecutor: the base executor for kind, or nil on error.
//   - error: UnsupportedLobOperation for an unsupported kind, or nil on success.
func (session *lobSession) executorForKind(kind internallob.Kind) (*lobExecutor, error) {
	switch kind {
	case internallob.BLOB:
		return session.blobExecutor.lobExecutor, nil
	case internallob.CLOB, internallob.NCLOB:
		return session.clobExecutor.lobExecutor, nil
	default:
		return nil, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
}

// createTemporary creates a session-duration locator for kind.
//
// Parameters:
//   - ctx: context for the create RPC.
//   - kind: BLOB, CLOB, or NCLOB locator family to create.
//
// Returns:
//   - driverCommon.B1Array: newly created locator bytes owned by the caller.
//   - error: unsupported kind or create failure, or nil on success.
func (session *lobSession) createTemporary(ctx context.Context, kind internallob.Kind) (driverCommon.B1Array, error) {
	switch kind {
	case internallob.BLOB:
		return session.blobExecutor.createTemporaryLob(ctx, false, durationSession)
	case internallob.CLOB:
		return session.clobExecutor.createTemporaryLob(ctx, false, durationSession, FormChar)
	case internallob.NCLOB:
		return session.clobExecutor.createTemporaryLob(ctx, false, durationSession, FormNChar)
	default:
		return nil, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
}

// read dispatches a bounded locator read and returns data with the Oracle
// logical-unit count consumed from loc.
//
// Parameters:
//   - ctx: context for the read RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator to read without changing its caller-owned offset.
//   - amount: maximum for the initial request, in BLOB bytes or UTF-16 code units.
//   - prefixHighSurrogate: high surrogate carried from a prefetched text
//     prefix, or zero when there is no carry. Pass zero for BLOB reads.
//
// Returns:
//   - []byte: read BLOB bytes or UTF-8 character-LOB bytes.
//   - driverCommon.UB8: units consumed by the read. A text read may consume one
//     extra unit to complete a surrogate pair.
//   - error: validation, read, or decoding error, or nil on success.
func (session *lobSession) read(
	ctx context.Context,
	kind internallob.Kind,
	loc *locator,
	amount driverCommon.UB8,
	prefixHighSurrogate uint16,
) ([]byte, driverCommon.UB8, error) {
	switch kind {
	case internallob.BLOB:
		if prefixHighSurrogate != 0 {
			return nil, 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "read", "BLOB", "UTF-16 carry")
		}
		return session.blobExecutor.read(ctx, loc, amount)
	case internallob.CLOB, internallob.NCLOB:
		return session.clobExecutor.read(ctx, loc, amount, kind == internallob.NCLOB, prefixHighSurrogate)
	default:
		return nil, 0, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
}

// write dispatches data to the type-specific locator writer and returns the
// Oracle logical-unit count acknowledged by the server.
//
// Parameters:
//   - ctx: context for the write RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator to update at its caller-owned offset.
//   - data: BLOB bytes or UTF-8 character-LOB bytes.
//
// Returns:
//   - driverCommon.UB8: BLOB bytes or UTF-16 code units acknowledged by Oracle.
//   - error: validation, encoding, or write error, or nil on success.
func (session *lobSession) write(ctx context.Context, kind internallob.Kind, loc *locator, data []byte) (driverCommon.UB8, error) {
	switch kind {
	case internallob.BLOB:
		return session.blobExecutor.write(ctx, loc, data)
	case internallob.CLOB, internallob.NCLOB:
		return session.clobExecutor.write(ctx, loc, kind == internallob.NCLOB, data)
	default:
		return 0, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
}

// decodeTextPrefix converts an inline CLOB or NCLOB payload to UTF-8 without a TTC
// exchange. It returns the decoded bytes, Oracle character units consumed,
// and a trailing UTF-16 high surrogate to join with a later locator read.
// An inline prefix may end halfway through a surrogate pair, so the trailing
// high surrogate is retained for that continuation read.
//
// Parameters:
//   - kind: CLOB or NCLOB family of loc.
//   - loc: locator supplying the character encoding flags.
//   - payload: encoded prefix from the row.
//
// Returns:
//   - []byte: decoded UTF-8 prefix.
//   - driverCommon.UB8: Oracle UTF-16 code units consumed from the prefix.
//   - uint16: trailing high surrogate, or zero if the prefix ends on a character boundary.
//   - error: unsupported kind or decoding error, or nil on success.
func (session *lobSession) decodeTextPrefix(kind internallob.Kind, loc *locator, payload []byte) ([]byte, driverCommon.UB8, uint16, error) {
	if kind != internallob.CLOB && kind != internallob.NCLOB {
		return nil, 0, 0, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
	return session.clobExecutor.decodeReadPayload(loc, kind == internallob.NCLOB, payload, 0, true)
}

// length returns the server logical length for loc in the units of kind.
//
// Parameters:
//   - ctx: context for the length RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator to inspect.
//
// Returns:
//   - driverCommon.UB8: bytes for BLOB or UTF-16 units for CLOB and NCLOB.
//   - error: unsupported kind or length lookup failure, or nil on success.
func (session *lobSession) length(ctx context.Context, kind internallob.Kind, loc *locator) (driverCommon.UB8, error) {
	executor, err := session.executorForKind(kind)
	if err != nil {
		return 0, err
	}
	return executor.getLength(ctx, loc)
}

// chunkSize returns Oracle's storage chunk size for loc.
//
// Parameters:
//   - ctx: context for the chunk-size RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator to inspect.
//
// Returns:
//   - driverCommon.UB8: server storage chunk size in bytes.
//   - error: unsupported kind or chunk-size lookup failure, or nil on success.
func (session *lobSession) chunkSize(ctx context.Context, kind internallob.Kind, loc *locator) (driverCommon.UB8, error) {
	executor, err := session.executorForKind(kind)
	if err != nil {
		return 0, err
	}
	return executor.getChunkSize(ctx, loc)
}

// trim truncates the LOB to length logical units and returns the server result.
//
// Parameters:
//   - ctx: context for the trim RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator of the LOB to trim.
//   - length: target length in the logical units of kind, at most the current length.
//
// Returns:
//   - driverCommon.UB8: server-reported resulting logical length.
//   - error: validation or trim failure, or nil on success.
func (session *lobSession) trim(ctx context.Context, kind internallob.Kind, loc *locator, length driverCommon.UB8) (driverCommon.UB8, error) {
	executor, err := session.executorForKind(kind)
	if err != nil {
		return 0, err
	}
	return executor.trim(ctx, loc, length)
}

// open opens loc in the requested mode. Temporary and abstract locators store
// open state in local flags. Persistent locators use a TTC request, and
// version 4 (quasi) locators need no open operation.
//
// Parameters:
//   - ctx: context for the open RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator to open.
//   - mode: read-only or read-write mode.
//
// Returns:
//   - bool: true when the locator was opened.
//   - error: invalid kind or mode, an already open local locator, or a server
//     open failure. Nil on success.
func (session *lobSession) open(ctx context.Context, kind internallob.Kind, loc *locator, mode lobOpenMode) (bool, error) {
	if !internallob.ValidKind(kind) {
		return false, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
	if mode != lobOpenModeReadOnly && mode != lobOpenModeReadWrite {
		return false, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB open mode")
	}
	if kind == internallob.BLOB {
		return session.blobExecutor.open(ctx, loc, mode)
	}
	return session.clobExecutor.open(ctx, loc, mode)
}

// close clears the local open state for temporary and abstract locators and
// sends a TTC close request for persistent locators. Version 4 (quasi) locators
// need no close operation.
//
// Parameters:
//   - ctx: context for the close RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator to close.
//
// Returns:
//   - error: unsupported kind, an already closed local locator, or a server
//     close failure. Nil on success.
func (session *lobSession) close(ctx context.Context, kind internallob.Kind, loc *locator) error {
	executor, err := session.executorForKind(kind)
	if err != nil {
		return err
	}
	return executor.close(ctx, loc)
}

// isOpen reports the open state from local flags for temporary and abstract
// locators or from a TTC response for persistent locators.
//
// Parameters:
//   - ctx: context for the state RPC.
//   - kind: BLOB, CLOB, or NCLOB family of loc.
//   - loc: locator to inspect.
//
// Returns:
//   - bool: current open state. Version 4 (quasi) locators return false.
//   - error: unsupported kind or state lookup failure, or nil on success.
func (session *lobSession) isOpen(ctx context.Context, kind internallob.Kind, loc *locator) (bool, error) {
	executor, err := session.executorForKind(kind)
	if err != nil {
		return false, err
	}
	return executor.isOpen(ctx, loc)
}

// handleRPCError preserves the original error and abandons an unsafe session.
func (session *lobSession) handleRPCError(err error) error {
	if !session.isInvalid() && isUnsafeLobRPCError(err) {
		abandonLobSession(session.shelf)
	}
	return err
}

// isUnsafeLobRPCError covers incomplete exchanges and the Oracle errors that
// JDBC Thin treats as fatal even after receiving a complete response.
func isUnsafeLobRPCError(err error) bool {
	var sqlErr oracleErrors.SQLError
	if !errors.As(err, &sqlErr) {
		return false
	}
	switch oracleErrors.ErrorCode(sqlErr.ErrorCode()) {
	case oracleErrors.LobExecError, oracleErrors.ConnectionLost,
		"ORA-00028", "ORA-00600", "ORA-01012", "ORA-01041", "ORA-03114":
		return true
	default:
		return false
	}
}

// abandonLobSession discards session-local LOB state and posts a stale-stream
// event when the physical connection cannot safely be reused.
//
// Parameters:
//   - shelf: TTC shelf for the affected physical session.
func abandonLobSession(shelf *ttiShelf[driverCommon.MessageType]) {
	invalidateAndDiscardLobSession(shelf)
	shelf.getEventService().post(streamerStaleEvent, nil)
}

// invalidateAndDiscardLobSession marks LOB state invalid and drops its reference
// records and pending frees. Physical session teardown reclaims session-duration
// LOBs on the server.
//
// Parameters:
//   - shelf: TTC shelf for the closing or unusable physical session.
func invalidateAndDiscardLobSession(shelf *ttiShelf[driverCommon.MessageType]) {
	shelf.lobState.markInvalid()
	shelf.lobState.discardPendingFrees()
}
