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
	"unicode/utf8"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// lobManager dispatches LOB operations to the cached TTC executors and forwards
// releases to the registry for one physical session. Callers pass non-nil
// locators, serialize TTC operations on the session, and handle cancellation
// and session invalidation.
type lobManager struct {
	shelf      *ttiShelf[driverCommon.MessageType]
	sessionCtx *driverCommon.SessionContext
}

// newLobManager binds a LOB manager to a physical TTC session.
//
// Parameters:
//   - shelf: initialized TTC shelf for the physical session.
//   - sessionCtx: negotiated context for that physical session.
//
// Returns:
//   - *lobManager: manager bound to the supplied session.
func newLobManager(shelf *ttiShelf[driverCommon.MessageType], sessionCtx *driverCommon.SessionContext) *lobManager {
	return &lobManager{
		shelf:      shelf,
		sessionCtx: sessionCtx,
	}
}

// getBlobExecutor retrieves or initializes the session's BLOB executor.
//
// Returns:
//   - *blobExecutor: configured executor shared by managers on this session.
func (m *lobManager) getBlobExecutor() *blobExecutor {
	return m.shelf.lobState.getBlobExecutor(m.shelf.Shelf)
}

// getClobExecutor retrieves or initializes the session's CLOB/NCLOB executor.
//
// Returns:
//   - *clobExecutor: executor configured with the session's character sets.
func (m *lobManager) getClobExecutor() *clobExecutor {
	return m.shelf.lobState.getClobExecutor(m.shelf.Shelf, m.sessionCtx)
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
func (m *lobManager) executorForKind(kind internallob.Kind) (*lobExecutor, error) {
	switch kind {
	case internallob.BLOB:
		return m.getBlobExecutor().lobExecutor, nil
	case internallob.CLOB, internallob.NCLOB:
		return m.getClobExecutor().lobExecutor, nil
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
func (m *lobManager) createTemporary(ctx context.Context, kind internallob.Kind) (driverCommon.B1Array, error) {
	var bytes driverCommon.B1Array
	var err error
	switch kind {
	case internallob.BLOB:
		bytes, err = m.getBlobExecutor().createTemporaryLob(ctx, false, durationSession)
	case internallob.CLOB:
		bytes, err = m.getClobExecutor().createTemporaryLob(ctx, false, durationSession, FormChar)
	case internallob.NCLOB:
		bytes, err = m.getClobExecutor().createTemporaryLob(ctx, false, durationSession, FormNChar)
	default:
		return nil, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
	if err != nil {
		return nil, err
	}
	return append(driverCommon.B1Array(nil), bytes...), nil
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
func (m *lobManager) read(
	ctx context.Context,
	kind internallob.Kind,
	loc *locator,
	amount driverCommon.UB8,
	prefixHighSurrogate uint16,
) ([]byte, driverCommon.UB8, error) {
	if err := validateTTCLobKind(kind); err != nil {
		return nil, 0, err
	}
	if kind == internallob.BLOB {
		if prefixHighSurrogate != 0 {
			return nil, 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "read", "BLOB", "UTF-16 carry")
		}
		return m.getBlobExecutor().read(ctx, loc, amount)
	}
	return m.getClobExecutor().read(ctx, loc, amount, kind == internallob.NCLOB, prefixHighSurrogate)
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
func (m *lobManager) write(ctx context.Context, kind internallob.Kind, loc *locator, data []byte) (driverCommon.UB8, error) {
	if err := validateTTCLobKind(kind); err != nil {
		return 0, err
	}
	if kind == internallob.BLOB {
		return m.getBlobExecutor().write(ctx, loc, data)
	}
	if !utf8.Valid(data) {
		return 0, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "write", kind, "invalid UTF-8")
	}
	runes := []rune(string(data))
	return m.getClobExecutor().write(ctx, loc, kind == internallob.NCLOB, runes, len(runes))
}

// decodeTextPrefix converts an inline CLOB or NCLOB payload to UTF-8 without a TTC
// exchange. It returns the decoded bytes, Oracle character units consumed,
// and a trailing UTF-16 high surrogate to join with a later locator read.
//
// Parameters:
//   - kind: CLOB or NCLOB family of loc.
//   - loc: locator supplying the character encoding flags.
//   - payload: encoded prefix from the row.
//   - allowTrailingHighSurrogate: whether the prefix can end in half a surrogate pair.
//
// Returns:
//   - []byte: decoded UTF-8 prefix.
//   - driverCommon.UB8: Oracle UTF-16 code units consumed from the prefix.
//   - uint16: trailing high surrogate, or zero if the prefix ends on a character boundary.
//   - error: unsupported kind or decoding error, or nil on success.
func (m *lobManager) decodeTextPrefix(kind internallob.Kind, loc *locator, payload []byte, allowTrailingHighSurrogate bool) ([]byte, driverCommon.UB8, uint16, error) {
	if kind != internallob.CLOB && kind != internallob.NCLOB {
		return nil, 0, 0, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
	data, logical, carry, err := m.getClobExecutor().decodeReadPayload(loc, kind == internallob.NCLOB, payload, 0, allowTrailingHighSurrogate)
	return data, logical, carry, err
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
func (m *lobManager) length(ctx context.Context, kind internallob.Kind, loc *locator) (driverCommon.UB8, error) {
	executor, err := m.executorForKind(kind)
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
func (m *lobManager) chunkSize(ctx context.Context, kind internallob.Kind, loc *locator) (driverCommon.UB8, error) {
	executor, err := m.executorForKind(kind)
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
func (m *lobManager) trim(ctx context.Context, kind internallob.Kind, loc *locator, length driverCommon.UB8) (driverCommon.UB8, error) {
	executor, err := m.executorForKind(kind)
	if err != nil {
		return 0, err
	}
	return executor.trim(ctx, loc, length)
}

// open opens loc in the requested mode. Temporary and abstract locators store
// open state in local flags. Persistent locators use a TTC request, and
// value-based locators need no open operation.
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
func (m *lobManager) open(ctx context.Context, kind internallob.Kind, loc *locator, mode lobOpenMode) (bool, error) {
	if err := validateTTCLobKind(kind); err != nil {
		return false, err
	}
	if mode != lobOpenModeReadOnly && mode != lobOpenModeReadWrite {
		return false, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB open mode")
	}
	if kind == internallob.BLOB {
		return m.getBlobExecutor().open(ctx, loc, mode)
	}
	return m.getClobExecutor().open(ctx, loc, mode)
}

// close clears the local open state for temporary and abstract locators and
// sends a TTC close request for persistent locators. Value-based locators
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
func (m *lobManager) close(ctx context.Context, kind internallob.Kind, loc *locator) error {
	executor, err := m.executorForKind(kind)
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
//   - bool: current open state. Value-based locators return false.
//   - error: unsupported kind or state lookup failure, or nil on success.
func (m *lobManager) isOpen(ctx context.Context, kind internallob.Kind, loc *locator) (bool, error) {
	executor, err := m.executorForKind(kind)
	if err != nil {
		return false, err
	}
	return executor.isOpen(ctx, loc)
}

// queueFree releases the caller's locator and schedules its free for a
// later TTC request once all local owners release it.
//
// Parameters:
//   - loc: temporary or abstract locator without a retained reference.
//
// Returns:
//   - error: locator validation or registry error, or nil on successful release.
func (m *lobManager) queueFree(loc *locator) error {
	return m.shelf.lobState.lobReferenceRegistry.QueueFree(loc)
}

// abandonLobSession discards session-local LOB state and posts a stale-stream
// event after an exchange whose terminal response may not have been consumed.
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
	shelf.lobState.lobReferenceRegistry.Discard()
}

// validateTTCLobKind rejects LOB kinds that have no TTC executor.
//
// Parameters:
//   - kind: LOB kind to validate.
//
// Returns:
//   - error: UnsupportedLobOperation for an unsupported kind, or nil on success.
func validateTTCLobKind(kind internallob.Kind) error {
	if !internallob.ValidKind(kind) {
		return common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "LOB kind")
	}
	return nil
}
