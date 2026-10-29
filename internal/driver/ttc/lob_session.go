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

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// lobSession implements LOBSession for one borrow of a physical connection
// from the database/sql pool. It uses the lobSessionState shared by that
// connection across leases.
type lobSession struct {
	// manager routes LOB operations through the owning physical session.
	manager lobManager
	// leaseGeneration is the connection's lease number when this session is created.
	leaseGeneration uint64
}

var _ internallob.LOBSession = (*lobSession)(nil)
var _ internallob.LOBSessionProvider = (*connection)(nil)

// newLobSession creates a LOB session for the current connection lease.
//
// Parameters:
//   - shelf: initialized TTC shelf for the physical session.
//   - sessionCtx: negotiated context for that physical session.
//
// Returns:
//   - *lobSession: session for the current lease, or nil on failure.
//   - error: LobValueInvalidated when the physical session is unusable.
func newLobSession(
	shelf *ttiShelf[driverCommon.MessageType],
	sessionCtx *driverCommon.SessionContext,
) (*lobSession, error) {
	if shelf.lobState.isInvalid() {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "typed LOB connection")
	}
	return &lobSession{
		manager:         lobManager{shelf: shelf, sessionCtx: sessionCtx},
		leaseGeneration: shelf.lobState.currentLeaseGeneration(),
	}, nil
}

// NewLOBSession implements LOBSessionProvider for the public typed LOB
// constructors. The returned session can be used after the sql.Conn.Raw callback ends
// and expires when database/sql returns the connection to the pool.
//
// Returns:
//   - internallob.LOBSession: session for the current lease, or nil on failure.
//   - error: LobValueInvalidated if the physical session is unusable.
func (c *connection) NewLOBSession() (internallob.LOBSession, error) {
	session, err := newLobSession(c.shelf, c.sessCtx)
	if err != nil {
		return nil, err
	}
	return session, nil
}

// ValidateLOBLease checks that the physical session is usable and that the
// saved lease number still matches. It can be used for buffered reads without
// a TTC request.
//
// Returns:
//   - error: LobValueInvalidated if the physical session is unusable or the
//     lease has ended, otherwise nil.
func (session *lobSession) ValidateLOBLease() error {
	state := session.manager.shelf.lobState
	if state.isInvalid() || state.currentLeaseGeneration() != session.leaseGeneration {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "typed LOB connection lease ended")
	}
	return nil
}

// AcquireLOBLease pins the connection lease for a complete LOB operation. Pool
// return and physical close wait for the pin to be released before using the
// TTC stream.
//
// Returns:
//   - func(): releases the pin; call it after the operation finishes.
//   - error: LobValueInvalidated if the physical session is unusable or the
//     lease has ended.
func (session *lobSession) AcquireLOBLease() (func(), error) {
	state := session.manager.shelf.lobState
	state.leaseMu.RLock()
	if err := session.ValidateLOBLease(); err != nil {
		state.leaseMu.RUnlock()
		return nil, err
	}
	return state.leaseMu.RUnlock, nil
}

// LobCreate creates a session-duration temporary locator for kind.
//
// Parameters:
//   - ctx: context for the create RPC.
//   - kind: internal BLOB, CLOB, or NCLOB discriminator.
//
// Returns:
//   - []byte: locator bytes owned by the caller.
//   - error: nil on success.
func (session *lobSession) LobCreate(ctx context.Context, kind internallob.Kind) ([]byte, error) {
	var locatorBytes driverCommon.B1Array
	err := session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		locatorBytes, err = manager.createTemporary(ctx, kind)
		return err
	})
	return locatorBytes, err
}

// LobSessionKey returns the opaque identity used to check that an adopted
// persistent locator belongs to the same physical session.
//
// Returns:
//   - any: identity of the underlying physical session.
func (session *lobSession) LobSessionKey() any { return session.manager.shelf }

// LobRead reads BLOB bytes or UTF-8 CLOB/NCLOB data from offset. A text read
// may fetch one extra UTF-16 code unit to complete a surrogate pair.
//
// Parameters:
//   - ctx: context for the read RPC.
//   - kind: internal BLOB, CLOB, or NCLOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//   - offset: 1-based Oracle logical read position.
//   - amount: maximum logical units in the initial read request.
//
// Returns:
//   - []byte: BLOB bytes or UTF-8 CLOB/NCLOB data.
//   - uint64: bytes read for BLOBs or UTF-16 code units consumed for text LOBs.
//   - error: nil on success.
func (session *lobSession) LobRead(ctx context.Context, kind internallob.Kind, locatorBytes []byte, offset, amount uint64) ([]byte, uint64, error) {
	loc, err := session.newOperationLocator(locatorBytes, offset)
	if err != nil {
		return nil, 0, err
	}
	var data []byte
	var unitsRead driverCommon.UB8
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		data, unitsRead, err = manager.read(ctx, kind, loc, driverCommon.UB8(amount), 0)
		return err
	})
	return data, uint64(unitsRead), err
}

// LobWrite writes BLOB bytes or UTF-8 CLOB/NCLOB text at offset.
//
// Parameters:
//   - ctx: context for the write RPC.
//   - kind: internal BLOB, CLOB, or NCLOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//   - offset: 1-based Oracle logical write position.
//   - data: BLOB bytes or UTF-8 CLOB/NCLOB text.
//
// Returns:
//   - uint64: bytes written for BLOBs or UTF-16 code units written for text LOBs.
//   - error: nil on success.
func (session *lobSession) LobWrite(ctx context.Context, kind internallob.Kind, locatorBytes []byte, offset uint64, data []byte) (uint64, error) {
	loc, err := session.newOperationLocator(locatorBytes, offset)
	if err != nil {
		return 0, err
	}
	var unitsWritten driverCommon.UB8
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		unitsWritten, err = manager.write(ctx, kind, loc, data)
		return err
	})
	return uint64(unitsWritten), err
}

// LobLength returns the logical LOB content length for kind.
//
// Parameters:
//   - ctx: context for the length RPC.
//   - kind: internal BLOB, CLOB, or NCLOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//
// Returns:
//   - uint64: bytes for BLOBs or UTF-16 code units for CLOBs and NCLOBs.
//   - error: nil on success.
func (session *lobSession) LobLength(ctx context.Context, kind internallob.Kind, locatorBytes []byte) (uint64, error) {
	loc, err := session.newOperationLocator(locatorBytes, 1)
	if err != nil {
		return 0, err
	}
	var length driverCommon.UB8
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		length, err = manager.length(ctx, kind, loc)
		return err
	})
	return uint64(length), err
}

// LobChunkSize returns the server storage chunk size for kind.
//
// Parameters:
//   - ctx: context for the chunk-size RPC.
//   - kind: internal BLOB, CLOB, or NCLOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//
// Returns:
//   - uint64: server storage chunk size in bytes.
//   - error: nil on success.
func (session *lobSession) LobChunkSize(ctx context.Context, kind internallob.Kind, locatorBytes []byte) (uint64, error) {
	loc, err := session.newOperationLocator(locatorBytes, 1)
	if err != nil {
		return 0, err
	}
	var chunkSize driverCommon.UB8
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		chunkSize, err = manager.chunkSize(ctx, kind, loc)
		return err
	})
	return uint64(chunkSize), err
}

// LobTrim truncates the LOB and returns the server-reported length.
//
// Parameters:
//   - ctx: context for the trim RPC.
//   - kind: internal LOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//   - length: target logical length, at most the current length.
//
// Returns:
//   - uint64: resulting logical length.
//   - error: nil on success.
func (session *lobSession) LobTrim(ctx context.Context, kind internallob.Kind, locatorBytes []byte, length uint64) (uint64, error) {
	loc, err := session.newOperationLocator(locatorBytes, 1)
	if err != nil {
		return 0, err
	}
	var trimmedLength driverCommon.UB8
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		trimmedLength, err = manager.trim(ctx, kind, loc, driverCommon.UB8(length))
		return err
	})
	return uint64(trimmedLength), err
}

// LobOpen opens the locator with the requested access mode. Temporary and
// abstract locators store open state locally. Persistent locators use TTC.
//
// Parameters:
//   - ctx: context for the open RPC.
//   - kind: internal LOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//   - mode: TTC read-only or read-write open mode.
//
// Returns:
//   - bool: true when the locator was opened.
//   - []byte: caller-owned locator bytes reflecting any updates from the operation.
//   - error: nil on success.
func (session *lobSession) LobOpen(ctx context.Context, kind internallob.Kind, locatorBytes []byte, mode uint8) (bool, []byte, error) {
	loc, err := session.newOperationLocator(locatorBytes, 1)
	if err != nil {
		return false, nil, err
	}
	var opened bool
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		opened, err = manager.open(ctx, kind, loc, lobOpenMode(mode))
		return err
	})
	if err != nil {
		// A failed marshal may leave the locator referenced by a queued request.
		return opened, loc.Snapshot(), err
	}
	return opened, loc.locatorBytes, nil
}

// LobClose clears local open state for temporary and abstract locators or sends
// a TTC close request for a persistent locator.
//
// Parameters:
//   - ctx: context for the close RPC.
//   - kind: internal LOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//
// Returns:
//   - []byte: caller-owned locator bytes reflecting any updates from the operation.
//   - error: nil on success.
func (session *lobSession) LobClose(ctx context.Context, kind internallob.Kind, locatorBytes []byte) ([]byte, error) {
	loc, err := session.newOperationLocator(locatorBytes, 1)
	if err != nil {
		return nil, err
	}
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		return manager.close(ctx, kind, loc)
	})
	if err != nil {
		// A failed marshal may leave the locator referenced by a queued request.
		return loc.Snapshot(), err
	}
	return loc.locatorBytes, nil
}

// LobIsOpen reports open state from local locator flags for temporary and
// abstract locators or from the server for persistent locators.
//
// Parameters:
//   - ctx: context for the state RPC.
//   - kind: internal LOB discriminator.
//   - locatorBytes: caller-owned locator bytes.
//
// Returns:
//   - bool: current open state.
//   - error: nil on success.
func (session *lobSession) LobIsOpen(ctx context.Context, kind internallob.Kind, locatorBytes []byte) (bool, error) {
	loc, err := session.newOperationLocator(locatorBytes, 1)
	if err != nil {
		return false, err
	}
	var open bool
	err = session.executeLobOperation(ctx, func(ctx context.Context, manager *lobManager) error {
		var err error
		open, err = manager.isOpen(ctx, kind, loc)
		return err
	})
	return open, err
}

// LobFree releases a temporary or abstract locator on the owning session.
// Once all local owners have released it, the server free is queued for a
// later TTC function request. The caller must stop using the locator after
// a successful release.
//
// Parameters:
//   - ctx: operation context; no RPC is performed.
//   - locatorBytes: caller-owned locator bytes.
//
// Returns:
//   - error: locator, ownership, or lease error, or nil on success.
func (session *lobSession) LobFree(ctx context.Context, locatorBytes []byte) error {
	loc, err := session.newOperationLocator(locatorBytes, 1)
	if err != nil {
		return err
	}
	return session.executeLobOperation(ctx, func(_ context.Context, manager *lobManager) error {
		return manager.queueFree(loc)
	})
}

// executeLobOperation validates the connection lease and runs the manager
// operation. It abandons the session if a TTC exchange may be incomplete.
//
// Parameters:
//   - ctx: context passed to the manager operation.
//   - operation: callback that runs with the caller's lease pin held.
//
// Returns:
//   - error: lease or operation error, or nil on success.
func (session *lobSession) executeLobOperation(ctx context.Context, operation func(context.Context, *lobManager) error) error {
	if err := session.ValidateLOBLease(); err != nil {
		return err
	}
	err := operation(ctx, &session.manager)
	if err == nil {
		return nil
	}
	var sqlErr oracleErrors.SQLError
	if errors.As(err, &sqlErr) && sqlErr.ErrorCode() == string(oracleErrors.LobExecError) {
		// LobExecError indicates the TTC stream may be out of sync. The
		// executor returns fully consumed Oracle errors with their own codes.
		abandonLobSession(session.manager.shelf)
	}
	return err
}

// newOperationLocator checks the connection lease and prepares a private
// locator copy for the operation.
//
// Parameters:
//   - locatorBytes: caller-owned locator bytes.
//   - offset: 1-based Oracle logical position.
//
// Returns:
//   - *locator: operation-local wrapper with its own locator bytes.
//   - error: LobValueInvalidated for an unusable lease, or InvalidLOBBuffer
//     for an empty locator or zero offset.
func (session *lobSession) newOperationLocator(locatorBytes []byte, offset uint64) (*locator, error) {
	if err := session.ValidateLOBLease(); err != nil {
		return nil, err
	}
	if len(locatorBytes) == 0 {
		return nil, common.NewOracleError(
			oracleErrors.InvalidLOBBuffer,
			nil,
			"typed-lob",
			"lob",
			"empty locator",
		)
	}
	if offset == 0 {
		return nil, common.NewOracleError(
			oracleErrors.InvalidLOBBuffer,
			nil,
			"typed-lob",
			"lob",
			"offset must be 1-based",
		)
	}
	return newLocator(append(driverCommon.B1Array(nil), locatorBytes...), driverCommon.UB8(offset)), nil
}
