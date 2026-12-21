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
	"errors"
	"slices"
	"testing"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// TestLobHandle_CreateTemporaryLOB checks registration for all three LOB
// kinds. If the server returns an unusable locator after creation, the
// session must be discarded because the driver cannot queue a safe free.
func TestLobHandle_CreateTemporaryLOB(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		kind           internallob.Kind
		invalidSession bool
		badLocator     bool
		wantCode       oracleErrors.ErrorCode
	}{
		{name: "binary", kind: internallob.BLOB},
		{name: "database text", kind: internallob.CLOB},
		{name: "national text", kind: internallob.NCLOB},
		{name: "unsupported kind", kind: internallob.Unknown, wantCode: oracleErrors.UnsupportedLobOperation},
		{name: "invalidated session", kind: internallob.BLOB, invalidSession: true, wantCode: oracleErrors.LobValueInvalidated},
		{name: "incomplete locator returned", kind: internallob.BLOB, badLocator: true, wantCode: oracleErrors.InvalidLOBBuffer},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, streamer := newLobSessionRPCFixture(t)
			conn := &connection{shelf: session.shelf, sessCtx: newTestSessionContext()}
			if test.invalidSession {
				session.markInvalid()
			}
			streamer.postHooks[TTIRPA] = func(msg driverCommon.Message[driverCommon.MessageType], _ error) (bool, error) {
				loc := newTestTemporaryLocator(1)
				if test.badLocator {
					loc.locatorBytes = loc.locatorBytes[:kolbLobIDOffset]
				}
				msg.(*ttiLobRpa).lobDefinition.sourceLocator = loc
				return true, nil
			}

			handle, err := conn.CreateTemporaryLOB(t.Context(), test.kind)
			if test.wantCode != "" {
				requireErrorCode(t, err, test.wantCode)
				if handle != nil || len(session.handles) != 0 {
					t.Fatal("failed creation returned or registered a handle")
				}
				if session.isInvalid() != (test.invalidSession || test.badLocator) {
					t.Errorf("unexpected session state after create, invalid = %t", session.isInvalid())
				}
				if !test.badLocator && len(streamer.pushed) != 0 {
					t.Error("invalid request reached the server")
				}
				return
			}
			if err != nil || handle == nil {
				t.Fatalf("CreateTemporaryLOB() = (%v, %v)", handle, err)
			}
			if err := conn.ValidateLOBHandle(handle); err != nil {
				t.Fatalf("new handle failed validation: %v", err)
			}
			if !handle.IsTemporary() || handle.(*lobHandle).kind != test.kind || len(session.handles) != 1 {
				t.Fatalf("expected one registered temporary %v handle", test.kind)
			}
		})
	}
}

// TestLobHandle_ValidateLOBHandle distinguishes a missing or foreign
// locator from a handle that belonged to this checkout and was closed.
func TestLobHandle_ValidateLOBHandle(t *testing.T) {
	t.Parallel()

	session, _ := newLobSessionRPCFixture(t)
	other, _ := newLobSessionRPCFixture(t)
	conn := &connection{shelf: session.shelf}
	closed := registerTestLOBHandle(t, session, internallob.BLOB, nil)
	closed.UnregisterLOBHandle()
	tests := []struct {
		name     string
		handle   internallob.LOBHandle
		wantCode oracleErrors.ErrorCode
	}{
		{name: "active checkout", handle: registerTestLOBHandle(t, session, internallob.BLOB, nil)},
		{name: "missing handle", wantCode: oracleErrors.InvalidLobSource},
		{name: "another session", handle: registerTestLOBHandle(t, other, internallob.BLOB, nil), wantCode: oracleErrors.InvalidLobSource},
		{name: "closed handle", handle: closed, wantCode: oracleErrors.LobValueInvalidated},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := conn.ValidateLOBHandle(test.handle)
			if test.wantCode != "" {
				requireErrorCode(t, err, test.wantCode)
			} else if err != nil {
				t.Fatalf("ValidateLOBHandle() = %v", err)
			}
		})
	}
}

// TestLobHandle_PoolReturnEndsCheckout verifies that the validator retires
// both the checkout identity and its live locator handles before reuse.
func TestLobHandle_PoolReturnEndsCheckout(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	conn := &connection{
		shelf:    shelf,
		sessCtx:  newTestSessionContext(),
		ns:       &mockNetworkSession{},
		_isValid: true,
	}
	old, err := conn.LOBCheckout()
	if err != nil {
		t.Fatalf("get initial checkout identity: %v", err)
	}
	handle := registerTestLOBHandle(t, shelf.lobState, internallob.BLOB, nil)
	if !old.Active() || handle.Checkout() != old {
		t.Fatal("initial locator does not belong to the active checkout")
	}

	if !conn.IsValid() {
		t.Fatal("connection became unusable during pool return")
	}
	if old.Active() || handle.HandleLive() {
		t.Fatal("pool return retained the checkout or one of its locators")
	}
	requireErrorCode(t, conn.ValidateLOBHandle(handle), oracleErrors.LobValueInvalidated)
	// A late bind must not recover the old locator after pool return.
	snapshot, err := handle.locatorSnapshot()
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
	if snapshot != nil {
		t.Fatal("retired handle exposed a locator snapshot")
	}

	next, err := conn.LOBCheckout()
	if err != nil || next == old || !next.Active() {
		t.Fatalf("expected a fresh active checkout, got (%v, %v)", next, err)
	}

	tests := []struct {
		name     string
		owner    internallob.LOBCheckout
		wantCode oracleErrors.ErrorCode
	}{
		{name: "previous checkout stays retired", owner: old, wantCode: oracleErrors.LobValueInvalidated},
		{name: "new checkout accepts the locator", owner: next},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := shelf.lobState.registerLOBHandle(test.owner, internallob.BLOB, newTestTemporaryLocator(1), true)
			if test.wantCode != "" {
				requireErrorCode(t, err, test.wantCode)
			} else if err != nil || got == nil || !got.HandleLive() {
				t.Fatalf("register on fresh checkout = (%v, %v), want a live handle", got, err)
			}
		})
	}
}

// TestLobHandle_WriteAndMetadata checks the operation and offset sent to
// Oracle and the amount returned to the caller for each successful reply.
func TestLobHandle_WriteAndMetadata(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	tests := []struct {
		name           string
		call           func(*lobHandle) (uint64, error)
		operation      lobOperationCode
		offset, amount driverCommon.UB8
	}{
		{"write at byte five", func(h *lobHandle) (uint64, error) { return h.Write(ctx, 5, []byte("abc")) }, kplobWrite, 5, 3},
		{"length in bytes", func(h *lobHandle) (uint64, error) { return h.Length(ctx) }, kplobGetLength, 1, 19},
		{"storage chunk size", func(h *lobHandle) (uint64, error) { return h.ChunkSize(ctx) }, kplobPageSize, 1, 8192},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, streamer := newLobSessionRPCFixture(t)
			handle := registerTestLOBHandle(t, session, internallob.BLOB, nil)
			streamer.lobRpaAmounts[0] = test.amount
			got, err := test.call(handle)
			if err != nil || got != uint64(test.amount) {
				t.Fatalf("result = (%d, %v), want (%d, nil)", got, err, test.amount)
			}
			def := streamer.definition
			if def == nil || def.operation != test.operation {
				t.Fatalf("request = %+v, want operation %#x", def, test.operation)
			}
			loc := def.sourceLocator
			if loc == nil || !loc.hasBytes() || loc.offset != test.offset {
				t.Fatalf("source locator = %v, want locator bytes at offset %d", loc, test.offset)
			}
		})
	}
}

// TestLobHandle_TrimErrorHandling verifies trim errors and connection reuse.
//
// Cases:
//   - A complete Oracle rejection preserves its error code and allows another trim.
//   - A failed response read preserves the cause and invalidates the connection.
//   - A complete response that requests connection draining preserves its Oracle
//     error and invalidates the connection.
func TestLobHandle_TrimErrorHandling(t *testing.T) {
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
			session, streamer := newLobSessionRPCFixture(t)
			conn := newTestConnection(session.shelf, newTestSessionContext(), nil)
			if test.response != nil {
				// Follow the rejection with a complete response for a retry.
				streamer.events = []driverCommon.Message[driverCommon.MessageType]{test.response, streamer.events[0], &tTIoer{}}
			} else {
				streamer.events = nil
				streamer.pullErr = test.readErr
			}

			handle := registerTestLOBHandle(t, session, internallob.BLOB, newTestTemporaryLocator(1))

			ctx := t.Context()
			_, err := handle.Trim(ctx, 20)
			requireErrorCode(t, err, test.wantCode)
			if test.readErr != nil && errors.Unwrap(err) != test.readErr {
				t.Fatalf("trim error = %v, want one wrapper around %v", err, test.readErr)
			}
			if stateInvalid := conn.shelf.lobState.isInvalid(); conn._isValid != test.wantUsable || stateInvalid == test.wantUsable {
				t.Fatalf("connection valid = %t, LOB state invalid = %t, want connection usable = %t",
					conn._isValid, stateInvalid, test.wantUsable)
			}

			err = conn.ValidateLOBHandle(handle)
			if !test.wantUsable {
				requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
				return
			}
			if err != nil {
				t.Fatalf("validate handle after Oracle rejection: %v", err)
			}
			length, err := handle.Trim(ctx, 0)
			if err != nil || length != 0 {
				t.Fatalf("trim after Oracle rejection = (%d, %v), want (0, nil)", length, err)
			}
		})
	}
}

// TestLobHandle_OpenAndCloseServerPreserveLocatorOwnership checks that
// successful and rejected operations leave prior locator snapshots intact.
func TestLobHandle_OpenAndCloseServerPreserveLocatorOwnership(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		initiallyOpen bool
		open          bool
		wantCode      oracleErrors.ErrorCode
	}{
		{name: "open closed locator", open: true},
		{name: "reject second open", initiallyOpen: true, open: true, wantCode: oracleErrors.LobOpen},
		{name: "close open locator", initiallyOpen: true},
		{name: "reject second close", wantCode: oracleErrors.LobClosed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			loc := newTestTemporaryLocator(1)
			closed := loc.snapshot()
			opened := bytes.Clone(closed)
			opened[koll4FlagOffset] |= kolblOpenFlagByte | kolblReadWriteFlagByte
			if test.initiallyOpen {
				copy(loc.locatorBytes, opened)
			}
			original := loc.snapshot()
			handle := registerTemporaryLOBForTest(t, newShelf[driverCommon.MessageType](), loc)
			before, err := handle.locatorSnapshot()
			if err != nil {
				t.Fatal(err)
			}

			want := closed
			if test.open {
				want = opened
				var didOpen bool
				didOpen, err = handle.Open(t.Context())
				if didOpen != (test.wantCode == "") {
					t.Fatalf("Open returned didOpen=%t, err=%v", didOpen, err)
				}
			} else {
				err = handle.CloseServer(t.Context())
			}
			if test.wantCode != "" {
				requireErrorCode(t, err, test.wantCode)
			} else if err != nil {
				t.Fatal(err)
			}
			if open, err := handle.IsOpen(t.Context()); err != nil || open != test.open {
				t.Fatalf("IsOpen = (%t, %v), want (%t, nil)", open, err, test.open)
			}
			if !bytes.Equal(handle.locator.locatorBytes, want) || !bytes.Equal(before, original) {
				t.Fatalf("locator before and after = % X, % X, want % X, % X", before, handle.locator.locatorBytes, original, want)
			}
		})
	}
}

// TestLobHandle_CheckoutCleanup checks that pool return queues each
// outstanding temporary locator once, including locally closed and open
// locators. A lost connection must discard both pending and live resources.
func TestLobHandle_CheckoutCleanup(t *testing.T) {
	t.Parallel()

	// Each seed identifies one locator, including its original access flags.
	const explicit, closed, opened = 81, 82, 83
	tests := []struct {
		name string
		sent bool
		lost bool
		want []byte
	}{
		{name: "explicit free already sent", sent: true, want: []byte{closed, opened}},
		{name: "explicit free still queued", want: []byte{explicit, closed, opened}},
		{name: "lost connection with queued and live locators", lost: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			shelf := newShelf[driverCommon.MessageType]()
			session := shelf.lobState
			freed := registerTemporaryLOBForTest(t, shelf, newTestTemporaryLocator(explicit))
			local := registerTemporaryLOBForTest(t, shelf, newTestTemporaryLocator(closed))
			live := registerTemporaryLOBForTest(t, shelf, newTestTemporaryLocator(opened))
			local.UnregisterLOBHandle()
			if local.HandleLive() {
				t.Fatal("local Close left the handle live")
			}
			if ok, err := live.Open(t.Context()); err != nil || !ok {
				t.Fatalf("Open = (%t, %v), want (true, nil)", ok, err)
			}
			// Cleanup clears access flags on the queued locator only.
			snapshot, err := live.locatorSnapshot()
			if err != nil {
				t.Fatal(err)
			}
			if err := freed.Free(); err != nil {
				t.Fatal(err)
			}
			if freed.HandleLive() {
				t.Fatal("Free left the handle live")
			}
			requireErrorCode(t, freed.Free(), oracleErrors.LobValueInvalidated)
			if test.sent {
				frees := session.takePendingFrees()
				if len(frees) != 1 || !bytes.Equal(frees[0].freeLocator, newTestTemporaryLocator(explicit).locatorBytes) {
					t.Fatalf("expected only the explicit free before pool return, got %v", frees)
				}
			}
			if test.lost {
				invalidateAndDiscardLobSession(shelf)
			}
			session.endCheckout()
			frees := session.takePendingFrees()
			if len(frees) != len(test.want) {
				t.Fatalf("queued %d frees, want %d", len(frees), len(test.want))
			}
			// The handle map has no iteration order. Match each complete locator
			// to include its flags and detect duplicate or missing releases.
			for _, seed := range test.want {
				want := newTestTemporaryLocator(seed).locatorBytes
				if !slices.ContainsFunc(frees, func(entry *tempLOB) bool { return bytes.Equal(entry.freeLocator, want) }) {
					t.Errorf("missing locator % X in queued frees %v", want, frees)
				}
			}
			if !newLocator(snapshot, 1).isOpenLocator() {
				t.Fatal("cleanup modified the earlier open locator snapshot")
			}
			if live.HandleLive() || len(session.handles) != 0 {
				t.Fatal("checkout retained a temporary handle")
			}
			// Late Close and a second pool return cannot queue another free.
			for _, h := range []*lobHandle{freed, local, live} {
				h.UnregisterLOBHandle()
			}
			if len(session.handles) != 0 {
				t.Fatal("late Close registered a retired locator")
			}
			session.endCheckout()
			if session.hasPendingFrees() {
				t.Fatal("repeated pool return queued more frees")
			}
		})
	}
}

// registerTemporaryLOBForTest attaches a synthetic temporary locator to the shelf.
func registerTemporaryLOBForTest(t *testing.T, shelf *ttiShelf[driverCommon.MessageType], loc *locator) *lobHandle {
	t.Helper()
	return registerTestLOBHandle(t, lobSessionFor(shelf, newTestSessionContext()), internallob.BLOB, loc)
}

// registerTestLOBHandle registers a synthetic locator for the current checkout.
func registerTestLOBHandle(t *testing.T, session *lobSession, kind internallob.Kind, temporary *locator) *lobHandle {
	t.Helper()
	checkout, err := session.currentCheckout()
	if err != nil {
		t.Fatalf("get checkout: %v", err)
	}
	loc := temporary
	if loc == nil {
		loc = newLocator(newTestLocator(false), 1)
	}
	handle, err := session.registerLOBHandle(checkout, kind, loc, temporary != nil)
	if err != nil {
		t.Fatalf("register LOB locator: %v", err)
	}
	return handle
}

// TestLobHandle_RejectsInvalidLocatorOperations checks that an empty
// locator or a zero read/write offset is rejected before any TTC exchange.
func TestLobHandle_RejectsInvalidLocatorOperations(t *testing.T) {
	t.Parallel()

	session, streamer := newLobSessionRPCFixture(t)
	empty := registerTestLOBHandle(t, session, internallob.BLOB, nil)
	empty.locator.locatorBytes = nil
	valid := registerTestLOBHandle(t, session, internallob.BLOB, nil)
	ctx := t.Context()
	tests := []struct {
		name string
		call func() error
	}{
		{"empty locator on read", func() error { _, _, err := empty.Read(ctx, 1, 1); return err }},
		{"empty locator on write", func() error { _, err := empty.Write(ctx, 1, []byte("x")); return err }},
		{"empty locator on length", func() error { _, err := empty.Length(ctx); return err }},
		{"empty locator on chunk size", func() error { _, err := empty.ChunkSize(ctx); return err }},
		{"empty locator on trim", func() error { _, err := empty.Trim(ctx, 0); return err }},
		{"empty locator on open", func() error { _, err := empty.Open(ctx); return err }},
		{"empty locator on close", func() error { return empty.CloseServer(ctx) }},
		{"empty locator on open check", func() error { _, err := empty.IsOpen(ctx); return err }},
		{"zero read offset", func() error { _, _, err := valid.Read(ctx, 0, 1); return err }},
		{"zero write offset", func() error { _, err := valid.Write(ctx, 0, []byte("x")); return err }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requireErrorCode(t, test.call(), oracleErrors.InvalidLOBBuffer)
			if len(streamer.pushed) != 0 {
				t.Fatal("invalid operation sent a TTC request")
			}
		})
	}
}

// TestLobHandle_ReadLocatorUpdates checks when a reply may replace the live
// locator. A successful read publishes the refreshed bytes. If the final
// status rejects the read, binds and cleanup must still see the old locator.
func TestLobHandle_ReadLocatorUpdates(t *testing.T) {
	t.Parallel()
	rejected := errors.New("read rejected")
	for _, test := range []struct {
		name   string
		status error
	}{
		{"successful read", nil},
		{"locator followed by rejection", rejected},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, streamer := newLobSessionRPCFixture(t)
			loc := newTestTemporaryLocator(1)
			loc.locatorBytes[koll1FlagOffset] |= kolblBlobFlag
			original := loc.snapshot()
			updated := loc.snapshot()
			updated[koll3FlagOffset] |= kolblReadOnlyFlag
			handle := registerTestLOBHandle(t, session, internallob.BLOB, loc)
			// Retiring a second owner must leave this locator usable for an RPC.
			alias := registerTestLOBHandle(t, session, internallob.BLOB, newLocator(loc.snapshot(), 1))
			if err := alias.Free(); err != nil || alias.HandleLive() || session.hasPendingFrees() {
				t.Fatalf("first Free = %v, want only the first handle retired", err)
			}
			before, err := handle.locatorSnapshot()
			if err != nil {
				t.Fatal(err)
			}

			payload := []byte{0, 0xff, 0x10, 0x80, 0x41}
			streamer.events = []driverCommon.Message[driverCommon.MessageType]{newTTIlobd(), streamer.events[0], &mockOer{err: test.status}}
			streamer.lobdPayloads = [][]byte{payload}
			streamer.lobRpaAmounts = []driverCommon.UB8{driverCommon.UB8(len(payload))}
			streamer.postHooks[TTIRPA] = func(msg driverCommon.Message[driverCommon.MessageType], _ error) (bool, error) {
				copy(msg.(*ttiLobRpa).lobDefinition.sourceLocator.locatorBytes, updated)
				return true, nil
			}

			got, units, err := handle.Read(t.Context(), 1, uint64(len(payload)))
			if !errors.Is(err, test.status) {
				t.Fatalf("Read error = %v, want %v", err, test.status)
			}
			want := updated
			if test.status != nil {
				want = original
				if len(got) != 0 || units != 0 {
					t.Fatalf("failed read returned %d bytes and %d units", len(got), units)
				}
			} else if !bytes.Equal(got, payload) || units != uint64(len(payload)) {
				t.Fatalf("Read = (% X, %d), want (% X, %d)", got, units, payload, len(payload))
			}

			after, err := handle.locatorSnapshot()
			if err != nil || !bytes.Equal(after, want) || !bytes.Equal(before, original) {
				t.Fatalf("locator snapshots = (% X, % X, %v), want (% X, % X, nil)", before, after, err, original, want)
			}
			if err := handle.Free(); err != nil {
				t.Fatal(err)
			}
			if frees := session.takePendingFrees(); len(frees) != 1 || !bytes.Equal(frees[0].freeLocator, want) {
				t.Fatalf("queued frees = %v, want one locator % X", frees, want)
			}
		})
	}
}
