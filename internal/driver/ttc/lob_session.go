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

// tempLOB tracks a server free. Owners of a shared LOB use one entry per
// ID. Independently freed value-based locators each have their own entry.
type tempLOB struct {
	ownership   lobOwnership
	id          lobID                // Stable key for removing a shared LOB after flush.
	refs        int                  // Zero retires a shared LOB until its free is flushed.
	freeLocator driverCommon.B1Array // Supplied by the final owner on release.
}

// lobSession owns the LOB resources for one use of a pooled connection.
// Row streams and typed handles share its executors until pool return.
type lobSession struct {
	ended atomic.Bool

	// mu protects handle locators, temporary LOB reference counts, and free queues.
	// Scan, Valid, and local Close can access handles without the database/sql
	// connection lock. Holding mu prevents pool return from retiring the session
	// between checking a handle and reading or updating its locator.
	mu sync.Mutex
	// cleanup retains each locator that needs a server free, even after
	// local Close. Multiple locators can refer to the same temporary LOB.
	cleanup map[*locator]*tempLOB
	// Shared LOBs with zero references stay retired until their free is flushed.
	temporary map[lobID]*tempLOB
	// Each final release adds one entry, including independent value-based LOBs.
	pendingFrees []*tempLOB
	// Frees included in piggybacks awaiting the final transport flush.
	// Queue overflow can marshal these messages before the flush.
	inFlightFrees []*tempLOB

	// Unsafe LOB exchanges notify the connection through its event service.
	events       *eventService
	blobExecutor *blobExecutor
	clobExecutor *clobExecutor
}

// newLobSession configures the LOB executors with the negotiated character sets.
func newLobSession(shelf *ttiShelf[driverCommon.MessageType], sessionCtx *driverCommon.SessionContext) *lobSession {
	blob := newBlobExecutor()
	blob.SetShelf(shelf.Shelf)

	clob := newClobExecutor()
	clob.SetShelf(shelf.Shelf)
	clob.SetSessionContext(sessionCtx)

	return &lobSession{
		events:       shelf.getEventService(),
		blobExecutor: blob,
		clobExecutor: clob,
	}
}

// Active reports whether the session still accepts LOB operations.
// A retired session is never reused, even on the same physical connection.
func (session *lobSession) Active() bool {
	return !session.ended.Load()
}

// retireForPoolReturn ends the checkout's LOB session, invalidates its handles,
// and queues temporary LOB frees for pool-return cleanup.
func (session *lobSession) retireForPoolReturn() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.ended.Store(true)
	for loc, entry := range session.cleanup {
		session.releaseTemporaryLocked(entry, loc)
	}
	session.cleanup = nil
}

// transferPendingFreesTo carries unsent frees into the next checkout's session.
func (session *lobSession) transferPendingFreesTo(next *lobSession) {
	if session == next {
		return
	}
	session.mu.Lock()
	pending := session.pendingFrees
	session.pendingFrees = nil
	session.mu.Unlock()

	if len(pending) == 0 {
		return
	}
	next.mu.Lock()
	next.pendingFrees = append(next.pendingFrees, pending...)
	next.mu.Unlock()
}

// invalidateSession ends LOB use when the physical connection is closing or unsafe.
func (session *lobSession) invalidateSession() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.ended.Store(true)
	session.cleanup = nil
	// Pending frees carry their own locators for a possible graceful LOGOFF.
	session.temporary = nil
}

// registerLOBHandle takes ownership of loc while the session is active.
// Only temporary locators requiring a server free enter the cleanup map.
func (session *lobSession) registerLOBHandle(kind internallob.Kind, loc *locator, temporary bool) (*lobHandle, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.Active() {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "session ended")
	}
	if temporary {
		if err := session.retainTemporaryLocked(loc); err != nil {
			return nil, err
		}
	} else if loc == nil || loc.length() == 0 || loc.ownership() != lobPersistent {
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "persistent locator")
	}
	return &lobHandle{
		session:   session,
		locator:   loc,
		kind:      kind,
		temporary: temporary,
	}, nil
}

// resolveHandle returns the handle if it belongs to this active LOB session.
// The caller checks handle state with IsLive or locatorSnapshot.
func (session *lobSession) resolveHandle(value internallob.LOBHandle) (*lobHandle, error) {
	handle, _ := value.(*lobHandle)
	switch {
	case handle == nil || handle.session == nil:
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "missing handle")
	case !handle.session.Active():
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "session ended")
	case handle.session != session:
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "wrong connection")
	}
	return handle, nil
}

// retainTemporaryLocked registers one owner for server cleanup. The caller
// holds session.mu. A shared LOB stays retired until its free is flushed.
func (session *lobSession) retainTemporaryLocked(loc *locator) error {
	ownership := loc.ownership()
	if ownership == lobTemporaryLocalOnly {
		return nil
	}

	var entry *tempLOB
	if ownership == lobTemporaryPerLocator {
		entry = &tempLOB{ownership: ownership}
	} else {
		id, err := loc.temporaryID()
		if err != nil {
			return err
		}
		if session.temporary == nil {
			session.temporary = make(map[lobID]*tempLOB)
		}
		entry = session.temporary[id]
		if entry == nil {
			entry = &tempLOB{ownership: ownership, id: id}
			session.temporary[id] = entry
		} else if entry.refs == 0 {
			return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "already released")
		}
		entry.refs++
	}
	if session.cleanup == nil {
		session.cleanup = make(map[*locator]*tempLOB)
	}
	session.cleanup[loc] = entry
	return nil
}

// releaseTemporaryLocked queues a server free when the last owner releases
// its locator. The caller holds session.mu and removes the cleanup entry.
func (session *lobSession) releaseTemporaryLocked(entry *tempLOB, loc *locator) {
	if entry.ownership == lobTemporaryShared {
		entry.refs--
		if entry.refs != 0 {
			return
		}
	}
	entry.freeLocator = loc.bytesForFree()
	session.pendingFrees = append(session.pendingFrees, entry)
}

// hasPendingFrees reports whether pool return needs to send a cleanup request.
func (session *lobSession) hasPendingFrees() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return len(session.pendingFrees) != 0
}

// prepareFreePiggyback builds the next batch before moving any frees out of
// the pending queue. A construction error leaves the batch available for retry.
func (session *lobSession) prepareFreePiggyback() (*tTIlob, error) {
	session.mu.Lock()
	defer session.mu.Unlock()
	if len(session.pendingFrees) == 0 {
		return nil, nil
	}
	msg, err := newLobFreePiggyback(session.pendingFrees)
	if err != nil {
		return nil, err
	}
	// Reuse the first batch's slice. More piggybacks may share this flush.
	if len(session.inFlightFrees) == 0 {
		session.inFlightFrees = session.pendingFrees
	} else {
		session.inFlightFrees = append(session.inFlightFrees, session.pendingFrees...)
	}
	session.pendingFrees = nil
	return msg, nil
}

// finishFrees releases only the locators included in a successful flush.
// Later releases remain pending for the next request.
func (session *lobSession) finishFrees() {
	session.mu.Lock()
	defer session.mu.Unlock()
	for _, entry := range session.inFlightFrees {
		if entry.ownership == lobTemporaryShared {
			delete(session.temporary, entry.id)
		}
		entry.freeLocator = nil
	}
	session.inFlightFrees = nil
}

// abortFrees abandons the session if a failed send or drain discarded a LOB
// free. It returns true when the streamer must discard the rest of the request.
func (session *lobSession) abortFrees() bool {
	session.mu.Lock()
	inFlight := len(session.inFlightFrees) != 0
	session.inFlightFrees = nil
	session.mu.Unlock()
	if inFlight {
		// The connection's event handler can reenter the session.
		session.abandon()
	}
	return inFlight
}

// discardQueuedFrees drops queued cleanup work when the physical session ends.
func (session *lobSession) discardQueuedFrees() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.pendingFrees = nil
	session.inFlightFrees = nil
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
	if _, err := session.executorForKind(kind); err != nil {
		return false, err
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
	if session.Active() && isUnsafeLobRPCError(err) {
		session.abandon()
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

// abandon discards session-local LOB state and posts a stale-stream
// event when the physical connection cannot safely be reused.
func (session *lobSession) abandon() {
	session.invalidateAndDiscard()
	session.events.post(streamerStaleEvent, nil)
}

// invalidateAndDiscard marks LOB state invalid and drops its reference
// records and cleanup batches. Physical session teardown reclaims session-duration
// LOBs on the server.
func (session *lobSession) invalidateAndDiscard() {
	session.invalidateSession()
	session.discardQueuedFrees()
}
