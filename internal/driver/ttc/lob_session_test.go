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
	"bytes"
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"
	"time"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// TestLobSession_NewRejectsInvalidatedSession verifies that NewLOBSession
// returns a nil session and LobValueInvalidated for an unusable connection.
func TestLobSession_NewRejectsInvalidatedSession(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	shelf.lobState.markInvalid()
	conn := &connection{shelf: shelf, sessCtx: newTestSessionContext()}
	session, err := conn.NewLOBSession()
	if session != nil {
		t.Fatal("LOB session returned for an invalidated connection")
	}
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
}

// TestLobSession_RejectsUnavailableLease covers two ways an existing LOB
// session becomes unusable.
//
//   - The physical connection is invalidated.
//   - The connection lease ends while the physical connection stays usable.
//
// Both cases return LobValueInvalidated, yield no release function, and skip
// the manager callback. The lease error also takes precedence over an empty
// locator.
func TestLobSession_RejectsUnavailableLease(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		endLease func(*lobSessionState)
	}{
		{name: "invalidated connection", endLease: (*lobSessionState).markInvalid},
		{name: "expired lease", endLease: (*lobSessionState).revokeLeases},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			shelf := newShelf[driverCommon.MessageType]()
			session, err := newLobSession(shelf, newTestSessionContext())
			if err != nil {
				t.Fatalf("create LOB session: %v", err)
			}
			test.endLease(shelf.lobState)
			requireErrorCode(t, session.ValidateLOBLease(), oracleErrors.LobValueInvalidated)

			release, err := session.AcquireLOBLease()
			if release != nil {
				release()
				t.Fatal("AcquireLOBLease returned a release function for an unavailable lease")
			}
			requireErrorCode(t, err, oracleErrors.LobValueInvalidated)

			ctx := context.Background()
			err = session.executeLobOperation(ctx, func(context.Context, *lobManager) error {
				t.Fatal("manager callback ran for an unavailable lease")
				return nil
			})
			requireErrorCode(t, err, oracleErrors.LobValueInvalidated)

			_, _, err = session.LobRead(ctx, internallob.BLOB, nil, 1, 1)
			requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
		})
	}
}

// TestLobSession_PoolReturnWaitsForLeasePin verifies the lease lifecycle
// when a connection returns to the pool with a pinned LOB operation.
//
//   - While pinned, the lease stays valid and pool validation waits before
//     accessing the network.
//   - After release, the old lease expires and a new LOB session on the same
//     physical connection has a valid lease.
func TestLobSession_PoolReturnWaitsForLeasePin(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	sessionContext := newTestSessionContext()
	network := &lobSessionTestNetwork{inbandChecked: make(chan struct{}, 1)}
	physicalConnection := &connection{
		shelf:    shelf,
		sessCtx:  sessionContext,
		ns:       network,
		_isValid: true,
	}
	session, err := physicalConnection.NewLOBSession()
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}

	releaseOperation, err := session.AcquireLOBLease()
	if err != nil {
		t.Fatalf("acquire LOB operation lease: %v", err)
	}
	release := sync.OnceFunc(releaseOperation)
	defer release()

	validationDone := make(chan bool, 1)
	go func() { validationDone <- physicalConnection.IsValid() }()

	waitForLobLeaseRevocation(t, shelf.lobState)
	if err := session.ValidateLOBLease(); err != nil {
		t.Fatalf("pool validation expired the pinned lease: %v", err)
	}
	select {
	case <-network.inbandChecked:
		t.Fatal("pool validation accessed the network while a LOB operation held its lease")
	default:
	}

	release()
	if valid := <-validationDone; !valid {
		t.Fatal("connection was invalidated while returning it to the pool")
	}
	requireErrorCode(t, session.ValidateLOBLease(), oracleErrors.LobValueInvalidated)

	nextSession, err := physicalConnection.NewLOBSession()
	if err != nil {
		t.Fatalf("create LOB session after pool return: %v", err)
	}
	if err := nextSession.ValidateLOBLease(); err != nil {
		t.Fatalf("LOB session for the next lease is invalid: %v", err)
	}
}

// waitForLobLeaseRevocation waits until a lifecycle transition is blocked by
// the lease pin held by the calling test.
func waitForLobLeaseRevocation(t *testing.T, state *lobSessionState) {
	t.Helper()
	// Wait until the validator is queued for the lease write lock. TryRLock
	// fails once that writer is waiting, making the blocked-state assertion
	// independent of scheduler timing.
	queueTimer := time.NewTimer(time.Second)
	defer queueTimer.Stop()
	for {
		if !state.leaseMu.TryRLock() {
			return
		}
		state.leaseMu.RUnlock()
		select {
		case <-queueTimer.C:
			t.Fatal("lifecycle transition did not wait on the active LOB operation")
		default:
			runtime.Gosched()
		}
	}
}

type lobSessionTestNetwork struct {
	mockNetworkSession
	inbandChecked chan struct{}
}

func (ns *lobSessionTestNetwork) CheckInbandNotification() bool {
	ns.inbandChecked <- struct{}{}
	return false
}

// TestLobSession_TrimErrorHandling verifies trim errors and connection reuse.
//
// Cases:
//   - A complete Oracle rejection preserves its error code and allows another trim.
//   - A failed response read preserves the cause and invalidates the connection.
//   - A complete response that requests connection draining preserves its Oracle
//     error and invalidates the connection.
func TestLobSession_TrimErrorHandling(t *testing.T) {
	t.Parallel()

	const trimTooLong oracleErrors.ErrorCode = "ORA-22926"
	tests := []struct {
		name       string
		response   *tTIoer
		readErr    error
		wantCode   oracleErrors.ErrorCode
		wantUsable bool
	}{
		{
			name:       "Oracle rejects oversized trim",
			response:   &tTIoer{oerrcd2: 22926},
			wantCode:   trimTooLong,
			wantUsable: true,
		},
		{
			name:     "response read fails",
			readErr:  errors.New("TTC response read failed"),
			wantCode: oracleErrors.LobExecError,
		},
		{
			name: "Oracle rejection requests connection drain",
			response: &tTIoer{
				oerrcd2:                  22926,
				_supportsEndOfCallStatus: true,
				eocStatus: &endOfCallStatus{
					endOfCallStatusFlags: driverCommon.UB4(ttiEocfDropWhenReturned),
				},
			},
			wantCode: trimTooLong,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager, streamer := newLobManagerRPCFixture(t)
			conn := &connection{shelf: manager.shelf, sessCtx: manager.sessionCtx, _isValid: true}
			conn.registerEventListeners(conn.shelf.getEventService())
			conn._registerHandleEndOfCallStatus()
			if test.response != nil {
				// Follow the rejection with a complete response for a retry.
				streamer.events = []driverCommon.Message[driverCommon.MessageType]{test.response, streamer.events[0], &tTIoer{}}
			} else {
				streamer.events = nil
				streamer.pullErr = test.readErr
			}

			session, err := conn.NewLOBSession()
			if err != nil {
				t.Fatalf("create LOB session: %v", err)
			}
			pinTestLobSession(t, session)
			ctx := context.Background()
			loc := newTestLobReferenceLocator(1).Snapshot()
			_, err = session.LobTrim(ctx, internallob.BLOB, loc, 20)
			requireErrorCode(t, err, test.wantCode)
			if test.readErr != nil && errors.Unwrap(err) != test.readErr {
				t.Fatalf("trim error = %v, want one wrapper around %v", err, test.readErr)
			}
			if stateInvalid := conn.shelf.lobState.isInvalid(); conn._isValid != test.wantUsable || stateInvalid == test.wantUsable {
				t.Fatalf("connection valid = %t, LOB state invalid = %t, want connection usable = %t",
					conn._isValid, stateInvalid, test.wantUsable)
			}

			length, err := session.LobTrim(ctx, internallob.BLOB, loc, 0)
			if !test.wantUsable {
				requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
			} else if err != nil || length != 0 {
				t.Fatalf("trim after Oracle rejection = (%d, %v), want (0, nil)", length, err)
			}
		})
	}
}

// TestLobSession_OpenClosePreserveLocatorOwnership verifies local open and
// close for a temporary LOB.
//
//   - Open returns updated flags and preserves the input locator.
//   - Close clears those flags and preserves the locator returned by Open.
func TestLobSession_OpenClosePreserveLocatorOwnership(t *testing.T) {
	t.Parallel()

	session, err := newLobSession(newShelf[driverCommon.MessageType](), newTestSessionContext())
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}
	pinTestLobSession(t, session)

	ctx := context.Background()
	locator := newTestLobReferenceLocator(1)
	original := locator.Snapshot()
	wantOpenLocator := bytes.Clone(original)
	wantOpenLocator[koll4FlagOffset] |= kolblOpenFlagByte | kolblReadWriteFlagByte
	opened, openLocator, err := session.LobOpen(ctx, internallob.BLOB, locator.locatorBytes, uint8(lobOpenModeReadWrite))
	if err != nil || !opened {
		t.Fatalf("LobOpen() opened = %t, error = %v, want true, nil", opened, err)
	}
	if !bytes.Equal(openLocator, wantOpenLocator) {
		t.Fatalf("open locator = % X, want % X", openLocator, wantOpenLocator)
	}
	if !bytes.Equal(locator.locatorBytes, original) {
		t.Fatal("LobOpen() changed the input locator")
	}

	closedLocator, err := session.LobClose(ctx, internallob.BLOB, openLocator)
	if err != nil {
		t.Fatalf("LobClose() error = %v", err)
	}
	if !bytes.Equal(closedLocator, original) {
		t.Fatalf("closed locator = % X, want % X", closedLocator, original)
	}
	if !bytes.Equal(openLocator, wantOpenLocator) {
		t.Fatal("LobClose() changed the input locator")
	}
}

// TestLobSession_LobFreeQueuesTemporaryLocator verifies local cleanup for a
// temporary LOB with no other registered owner.
//
//   - The registry reserves the expected LOB ID for a later free piggyback.
//   - Free preserves the caller's locator bytes.
func TestLobSession_LobFreeQueuesTemporaryLocator(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	session, err := newLobSession(shelf, newTestSessionContext())
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}
	pinTestLobSession(t, session)

	loc := newTestLobReferenceLocator(81)
	originalLocator := loc.Snapshot()
	wantID, err := loc.LOBID()
	if err != nil {
		t.Fatalf("read temporary locator ID: %v", err)
	}
	if err := session.LobFree(context.Background(), loc.locatorBytes); err != nil {
		t.Fatalf("LobFree: %v", err)
	}
	if !bytes.Equal(loc.locatorBytes, originalLocator) {
		t.Fatal("LobFree() changed the input locator")
	}
	batch, err := shelf.lobState.lobReferenceRegistry.ReserveFrees()
	if err != nil || batch == nil {
		t.Fatalf("pending free = %v, %v; want queued temporary locator", batch, err)
	}
	if len(batch.lobIDs) != 1 || batch.lobIDs[0] != wantID {
		t.Fatalf("pending LOB IDs = %v, want [%v]", batch.lobIDs, wantID)
	}
}

// TestLobSession_LocatorOperationsRejectEmptyLocator verifies every
// locator-based LOB operation returns InvalidLOBBuffer for an empty locator
// before any TTC exchange.
func TestLobSession_LocatorOperationsRejectEmptyLocator(t *testing.T) {
	t.Parallel()

	session, err := newLobSession(newShelf[driverCommon.MessageType](), newTestSessionContext())
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}
	pinTestLobSession(t, session)

	ctx := context.Background()
	tests := []struct {
		name string
		call func() error
	}{
		{
			name: "read",
			call: func() error {
				_, _, err := session.LobRead(ctx, internallob.BLOB, nil, 1, 1)
				return err
			},
		},
		{
			name: "write",
			call: func() error {
				_, err := session.LobWrite(ctx, internallob.BLOB, nil, 1, nil)
				return err
			},
		},
		{
			name: "length",
			call: func() error {
				_, err := session.LobLength(ctx, internallob.BLOB, nil)
				return err
			},
		},
		{
			name: "chunk size",
			call: func() error {
				_, err := session.LobChunkSize(ctx, internallob.BLOB, nil)
				return err
			},
		},
		{
			name: "trim",
			call: func() error {
				_, err := session.LobTrim(ctx, internallob.BLOB, nil, 0)
				return err
			},
		},
		{
			name: "open",
			call: func() error {
				_, _, err := session.LobOpen(ctx, internallob.BLOB, nil, uint8(lobOpenModeReadOnly))
				return err
			},
		},
		{
			name: "close",
			call: func() error {
				_, err := session.LobClose(ctx, internallob.BLOB, nil)
				return err
			},
		},
		{
			name: "is open",
			call: func() error {
				_, err := session.LobIsOpen(ctx, internallob.BLOB, nil)
				return err
			},
		},
		{
			name: "free",
			call: func() error { return session.LobFree(ctx, nil) },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requireErrorCode(t, test.call(), oracleErrors.InvalidLOBBuffer)
		})
	}
}

// TestLobSession_ReadWriteRejectZeroOffset verifies both operations return
// InvalidLOBBuffer when given a locator and a zero offset.
func TestLobSession_ReadWriteRejectZeroOffset(t *testing.T) {
	t.Parallel()

	session, err := newLobSession(newShelf[driverCommon.MessageType](), newTestSessionContext())
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}
	pinTestLobSession(t, session)

	ctx := context.Background()
	locatorBytes := newTestLobReferenceLocator(1).locatorBytes
	tests := []struct {
		name string
		call func() error
	}{
		{
			name: "read",
			call: func() error {
				_, _, err := session.LobRead(ctx, internallob.BLOB, locatorBytes, 0, 1)
				return err
			},
		},
		{
			name: "write",
			call: func() error {
				_, err := session.LobWrite(ctx, internallob.BLOB, locatorBytes, 0, []byte("data"))
				return err
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requireErrorCode(t, test.call(), oracleErrors.InvalidLOBBuffer)
		})
	}
}

// TestLobSession_ReadReturnsPayloadAndLogicalAmount verifies a successful
// BLOB read through the session.
//
//   - Read returns the payload and logical byte count from the TTC response.
//   - A locator update in the response leaves the caller's locator intact.
func TestLobSession_ReadReturnsPayloadAndLogicalAmount(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	want := driverCommon.B1Array{0x00, 0xff, 0x10, 0x80, 0x41}
	loc := newTestLobReferenceLocator(1)
	loc.locatorBytes[koll1FlagOffset] |= kolblBlobFlag
	originalLocator := loc.Snapshot()
	responseLocator := loc.Snapshot()
	responseLocator[koll3FlagOffset] |= kolblReadOnlyFlag

	manager, streamer := newLobManagerRPCFixture(t)
	streamer.events = append([]driverCommon.Message[driverCommon.MessageType]{newTTIlobd()}, streamer.events...)
	streamer.lobdPayloads = [][]byte{want}
	streamer.lobRpaAmounts = []driverCommon.UB8{driverCommon.UB8(len(want))}
	streamer.postHooks[TTIRPA] = func(msg driverCommon.Message[driverCommon.MessageType], _ error) (bool, error) {
		rpa := msg.(*ttiLobRpa)
		copy(rpa.lobDefinition.sourceLocator.locatorBytes, responseLocator)
		return true, nil
	}
	session, err := newLobSession(manager.shelf, manager.sessionCtx)
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}
	pinTestLobSession(t, session)

	got, logical, err := session.LobRead(ctx, internallob.BLOB, loc.locatorBytes, 1, uint64(len(want)))
	if err != nil {
		t.Fatalf("LobRead() error = %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("LobRead() payload = % X, want % X", got, want)
	}
	if logical != uint64(len(want)) {
		t.Fatalf("LobRead() logical amount = %d, want %d", logical, len(want))
	}
	if gotLocator := streamer.definition.sourceLocator.locatorBytes; !bytes.Equal(gotLocator, responseLocator) {
		t.Fatalf("operation locator = % X, want response locator % X", gotLocator, responseLocator)
	}
	if !bytes.Equal(loc.locatorBytes, originalLocator) {
		t.Fatalf("LobRead() changed locator bytes: got % X, want % X", loc.locatorBytes, originalLocator)
	}
}

// TestLobSession_CreateRejectsUnknownKind verifies LobCreate surfaces the
// manager's UnsupportedLobOperation error for an unknown LOB family.
func TestLobSession_CreateRejectsUnknownKind(t *testing.T) {
	t.Parallel()

	session, err := newLobSession(newShelf[driverCommon.MessageType](), newTestSessionContext())
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}
	pinTestLobSession(t, session)

	_, err = session.LobCreate(context.Background(), internallob.Unknown)
	requireErrorCode(t, err, oracleErrors.UnsupportedLobOperation)
}

// TestLobSession_LobSessionKeyReturnsPhysicalSession verifies the session
// key identifies the physical shelf that owns the LOB locator.
func TestLobSession_LobSessionKeyReturnsPhysicalSession(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	session, err := newLobSession(shelf, newTestSessionContext())
	if err != nil {
		t.Fatalf("create LOB session: %v", err)
	}
	if got := session.LobSessionKey(); got != shelf {
		t.Fatalf("LobSessionKey() = %p, want %p", got, shelf)
	}
}

// pinTestLobSession holds a lease pin until the test finishes.
func pinTestLobSession(t *testing.T, session internallob.LOBSession) {
	t.Helper()
	release, err := session.AcquireLOBLease()
	if err != nil {
		t.Fatalf("acquire LOB lease: %v", err)
	}
	t.Cleanup(release)
}
