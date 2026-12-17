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

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// lobHandle owns a persistent or temporary locator for one connection checkout.
// The checkout, kind and temporary ownership are fixed at registration.
type lobHandle struct {
	checkout  *lobCheckout
	kind      internallob.Kind
	temporary *tempLOB
	// Only value-based and quasi query results use immutable row metadata.
	valueMetadata *lobColumnContext

	// state and locator are protected by checkoutMu. Pool cleanup uses the last
	// successful locator, including after a temporary handle is locally closed.
	state   lobHandleState
	locator *locator
}

// lobHandleState describes whether a handle can be used and whether its
// locator is still registered for temporary cleanup.
type lobHandleState uint8

const (
	// lobHandleInvalid is the zero state and covers freed or invalidated handles.
	lobHandleInvalid lobHandleState = iota
	// lobHandleLive can be used by the caller.
	lobHandleLive
	// lobHandleCleanupPending is locally closed but retained for pool cleanup.
	lobHandleCleanupPending
)

var (
	_ internallob.LOBHandle         = (*lobHandle)(nil)
	_ internallob.LOBHandleProvider = (*connection)(nil)
)

// -----------------------------------------------------------------------------
// Connection ownership
// -----------------------------------------------------------------------------

// LOBCheckout returns the identity captured by a new scan destination.
func (c *connection) LOBCheckout() (internallob.LOBCheckout, error) {
	return c.shelf.lobState.currentCheckout()
}

// CreateTemporaryLOB creates and registers a session-duration locator while
// the caller holds the database/sql connection lock.
func (c *connection) CreateTemporaryLOB(ctx context.Context, kind internallob.Kind) (internallob.LOBHandle, error) {
	checkout, err := c.LOBCheckout()
	if err != nil {
		return nil, err
	}
	session := lobSessionFor(c.shelf, c.sessCtx)
	locatorBytes, err := session.createTemporary(ctx, kind)
	if err != nil {
		return nil, session.handleRPCError(err)
	}
	handle, err := session.registerLOBHandle(checkout, kind, newLocator(locatorBytes, 1), true)
	if err != nil {
		// Oracle has created the resource, but local cleanup could not be registered.
		abandonLobSession(c.shelf)
		return nil, err
	}
	return handle, nil
}

// ValidateLOBHandle checks physical session ownership and checkout membership.
func (c *connection) ValidateLOBHandle(value internallob.LOBHandle) error {
	handle, err := c.shelf.lobHandleForSession(value)
	if err != nil {
		return err
	}
	if !handle.HandleLive() {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "LOB locator handle")
	}
	return nil
}

// lobHandleForSession checks the handle's immutable session identity.
// The caller checks checkout membership with HandleLive or locatorSnapshot.
func (s *ttiShelf[T]) lobHandleForSession(value internallob.LOBHandle) (*lobHandle, error) {
	handle, _ := value.(*lobHandle)
	if handle == nil || handle.checkout == nil || handle.checkout.session != s.lobState {
		return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "LOB locator connection")
	}
	return handle, nil
}

// Checkout returns this locator's checkout identity.
func (handle *lobHandle) Checkout() internallob.LOBCheckout { return handle.checkout }

// IsTemporary includes value-based and quasi locators, even when releasing
// the handle requires no server call.
func (handle *lobHandle) IsTemporary() bool { return handle.temporary != nil }

// HandleLive reports whether the checkout still permits use of this handle.
// A locally closed temporary locator stays registered only for cleanup.
func (handle *lobHandle) HandleLive() bool {
	session := handle.checkout.session
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	return handle.state == lobHandleLive
}

// -----------------------------------------------------------------------------
// Locator operations
// -----------------------------------------------------------------------------

// locatorSnapshot copies a live locator while pool cleanup is excluded.
// Release checkoutMu before any TTC call, which can invalidate the session.
func (handle *lobHandle) locatorSnapshot() ([]byte, error) {
	session := handle.checkout.session
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	if handle.state != lobHandleLive {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "LOB locator handle")
	}
	if handle.locator == nil || handle.locator.length() == 0 {
		return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "typed-lob", "lob", "empty locator")
	}
	return handle.locator.snapshot(), nil
}

// operationLocator gives TTC a private copy because a reply can update the
// locator before Oracle sends the final status.
func (handle *lobHandle) operationLocator(offset uint64) (*locator, error) {
	if offset == 0 {
		return nil, common.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "typed-lob", "lob", "offset must be 1-based")
	}
	data, err := handle.locatorSnapshot()
	if err != nil {
		return nil, err
	}
	return newLocator(data, driverCommon.UB8(offset)), nil
}

// finishOperation publishes the last successful locator for subsequent calls,
// binds and temporary cleanup. An invalidated checkout stays invalid.
func (handle *lobHandle) finishOperation(loc *locator, err error) error {
	session := handle.checkout.session
	if err != nil {
		return session.handleRPCError(err)
	}
	handle.updateLocator(loc)
	return nil
}

// updateLocator publishes a successful RPC or scan while the handle is live.
// A checkout that ended during the operation cannot be revived.
func (handle *lobHandle) updateLocator(loc *locator) bool {
	session := handle.checkout.session
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	if handle.state != lobHandleLive {
		return false
	}
	handle.locator = loc
	return true
}

// Read returns BLOB bytes or UTF-8 text and the Oracle units consumed.
func (handle *lobHandle) Read(ctx context.Context, offset, amount uint64) ([]byte, uint64, error) {
	loc, err := handle.operationLocator(offset)
	if err != nil {
		return nil, 0, err
	}
	data, units, err := handle.checkout.session.read(ctx, handle.kind, loc, driverCommon.UB8(amount), 0)
	return data, uint64(units), handle.finishOperation(loc, err)
}

// Write sends data at a one-based offset and reports Oracle units written.
func (handle *lobHandle) Write(ctx context.Context, offset uint64, data []byte) (uint64, error) {
	loc, err := handle.operationLocator(offset)
	if err != nil {
		return 0, err
	}
	units, err := handle.checkout.session.write(ctx, handle.kind, loc, data)
	return uint64(units), handle.finishOperation(loc, err)
}

// Length returns the length in bytes for BLOBs or UTF-16 units for text.
func (handle *lobHandle) Length(ctx context.Context) (uint64, error) {
	if handle.valueMetadata != nil && handle.HandleLive() {
		return uint64(handle.valueMetadata.TotalLobLength), nil
	}
	loc, err := handle.operationLocator(1)
	if err != nil {
		return 0, err
	}
	length, err := handle.checkout.session.length(ctx, handle.kind, loc)
	return uint64(length), handle.finishOperation(loc, err)
}

// ChunkSize returns the storage chunk size in bytes.
func (handle *lobHandle) ChunkSize(ctx context.Context) (uint64, error) {
	if handle.valueMetadata != nil && handle.HandleLive() {
		return uint64(handle.valueMetadata.PrefetchChunkSize), nil
	}
	loc, err := handle.operationLocator(1)
	if err != nil {
		return 0, err
	}
	size, err := handle.checkout.session.chunkSize(ctx, handle.kind, loc)
	return uint64(size), handle.finishOperation(loc, err)
}

// Trim shortens the LOB and returns the new length in Oracle units.
func (handle *lobHandle) Trim(ctx context.Context, length uint64) (uint64, error) {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return 0, err
	}
	size, err := handle.checkout.session.trim(ctx, handle.kind, loc, driverCommon.UB8(length))
	return uint64(size), handle.finishOperation(loc, err)
}

// Open requests read/write access. Temporary LOBs store the open state locally.
func (handle *lobHandle) Open(ctx context.Context) (bool, error) {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return false, err
	}
	opened, err := handle.checkout.session.open(ctx, handle.kind, loc, lobOpenModeReadWrite)
	return opened, handle.finishOperation(loc, err)
}

// CloseServer ends the open state while keeping the locator usable.
func (handle *lobHandle) CloseServer(ctx context.Context) error {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return err
	}
	err = handle.checkout.session.close(ctx, handle.kind, loc)
	return handle.finishOperation(loc, err)
}

// IsOpen checks the locator flags or asks Oracle for the open state.
func (handle *lobHandle) IsOpen(ctx context.Context) (bool, error) {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return false, err
	}
	open, err := handle.checkout.session.isOpen(ctx, handle.kind, loc)
	return open, handle.finishOperation(loc, err)
}

// -----------------------------------------------------------------------------
// Local close and temporary cleanup
// -----------------------------------------------------------------------------

// UnregisterLOBHandle ends local access to the locator without a server call.
func (handle *lobHandle) UnregisterLOBHandle() {
	session := handle.checkout.session
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	if _, registered := session.handles[handle]; !registered {
		return
	}
	if handle.IsTemporary() && handle.temporary.ownership != lobLocalTemporary {
		// Keep the locator registered for pool cleanup, but prevent further use.
		handle.state = lobHandleCleanupPending
		return
	}
	handle.state = lobHandleInvalid
	handle.locator = nil
	delete(session.handles, handle)
}

// Free retires this handle and queues server cleanup when required.
// Removing the handle prevents pool return from releasing it twice.
func (handle *lobHandle) Free() error {
	session := handle.checkout.session
	session.checkoutMu.Lock()
	defer session.checkoutMu.Unlock()
	if !handle.IsTemporary() || handle.state != lobHandleLive {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "temporary LOB handle")
	}
	session.releaseTemporaryLocked(handle.temporary, handle.locator)
	handle.state = lobHandleInvalid
	handle.locator = nil
	delete(session.handles, handle)
	return nil
}
