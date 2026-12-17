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

// lobHandle owns a locator for one LOB session. Only the locator changes
// after the handle is handed to the caller.
type lobHandle struct {
	session *lobSession
	// session.mu protects the locator. Local Close and Free clear this
	// reference. The session can still own the locator for pool cleanup.
	locator *locator
	// Value-based and quasi results use row metadata for length and chunk size.
	valueMetadata *lobColumnContext
	kind          internallob.Kind
	temporary     bool
}

var (
	_ internallob.LOBHandle         = (*lobHandle)(nil)
	_ internallob.LOBHandleProvider = (*connection)(nil)
)

// Session returns the LOB session that owns the locator.
func (handle *lobHandle) Session() internallob.LOBSession { return handle.session }

// IsTemporary includes value-based and quasi locators, even when releasing
// the handle requires no server call.
func (handle *lobHandle) IsTemporary() bool { return handle.temporary }

// HandleLive reports whether the locator and its session are still usable.
func (handle *lobHandle) HandleLive() bool {
	handle.session.mu.Lock()
	defer handle.session.mu.Unlock()
	return handle.liveLocked()
}

// liveLocked checks both local closure and pool return under session.mu.
func (handle *lobHandle) liveLocked() bool {
	return handle.session.Active() && handle.locator != nil
}

// -----------------------------------------------------------------------------
// Locator operations
// -----------------------------------------------------------------------------

// locatorSnapshot copies a live locator while pool cleanup is excluded.
// Release session.mu before any TTC call, which can invalidate the session.
func (handle *lobHandle) locatorSnapshot() ([]byte, error) {
	session := handle.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if !handle.liveLocked() {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "LOB locator handle")
	}
	if handle.locator.length() == 0 {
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
// binds and temporary cleanup. An invalidated session stays invalid.
func (handle *lobHandle) finishOperation(loc *locator, err error) error {
	session := handle.session
	if err != nil {
		return session.handleRPCError(err)
	}
	handle.updateLocator(loc)
	return nil
}

// updateLocator publishes a successful RPC or scan while the handle is live.
// A session that ended during the operation cannot be revived.
func (handle *lobHandle) updateLocator(loc *locator) bool {
	session := handle.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if !handle.liveLocked() {
		return false
	}
	// Keep the pointer used by session.cleanup stable. Each operation
	// supplies its own offset, so only the locator bytes carry forward.
	handle.locator.locatorBytes = loc.locatorBytes
	return true
}

// Read returns BLOB bytes or UTF-8 text and the Oracle units consumed.
func (handle *lobHandle) Read(ctx context.Context, offset, amount uint64) ([]byte, uint64, error) {
	loc, err := handle.operationLocator(offset)
	if err != nil {
		return nil, 0, err
	}
	data, units, err := handle.session.read(ctx, handle.kind, loc, driverCommon.UB8(amount), 0)
	return data, uint64(units), handle.finishOperation(loc, err)
}

// Write sends data at a one-based offset and reports Oracle units written.
func (handle *lobHandle) Write(ctx context.Context, offset uint64, data []byte) (uint64, error) {
	loc, err := handle.operationLocator(offset)
	if err != nil {
		return 0, err
	}
	units, err := handle.session.write(ctx, handle.kind, loc, data)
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
	length, err := handle.session.length(ctx, handle.kind, loc)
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
	size, err := handle.session.chunkSize(ctx, handle.kind, loc)
	return uint64(size), handle.finishOperation(loc, err)
}

// Trim shortens the LOB and returns the new length in Oracle units.
func (handle *lobHandle) Trim(ctx context.Context, length uint64) (uint64, error) {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return 0, err
	}
	size, err := handle.session.trim(ctx, handle.kind, loc, driverCommon.UB8(length))
	return uint64(size), handle.finishOperation(loc, err)
}

// Open requests read/write access. Temporary LOBs store the open state locally.
func (handle *lobHandle) Open(ctx context.Context) (bool, error) {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return false, err
	}
	opened, err := handle.session.open(ctx, handle.kind, loc, lobOpenModeReadWrite)
	return opened, handle.finishOperation(loc, err)
}

// CloseServer ends the open state while keeping the locator usable.
func (handle *lobHandle) CloseServer(ctx context.Context) error {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return err
	}
	err = handle.session.close(ctx, handle.kind, loc)
	return handle.finishOperation(loc, err)
}

// IsOpen checks the locator flags or asks Oracle for the open state.
func (handle *lobHandle) IsOpen(ctx context.Context) (bool, error) {
	loc, err := handle.operationLocator(1)
	if err != nil {
		return false, err
	}
	open, err := handle.session.isOpen(ctx, handle.kind, loc)
	return open, handle.finishOperation(loc, err)
}

// -----------------------------------------------------------------------------
// Local close and temporary cleanup
// -----------------------------------------------------------------------------

// UnregisterLOBHandle ends local access. A temporary locator that still
// requires a server free stays in session.cleanup until pool return.
func (handle *lobHandle) UnregisterLOBHandle() {
	handle.session.mu.Lock()
	defer handle.session.mu.Unlock()
	handle.locator = nil
}

// Free releases this temporary owner. Local-only values need no server free.
func (handle *lobHandle) Free() error {
	session := handle.session
	session.mu.Lock()
	defer session.mu.Unlock()
	if !handle.temporary || !handle.liveLocked() {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "temporary LOB handle")
	}
	if entry := session.cleanup[handle.locator]; entry != nil {
		delete(session.cleanup, handle.locator)
		session.releaseTemporaryLocked(entry, handle.locator)
	}
	handle.locator = nil
	return nil
}
