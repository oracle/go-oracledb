/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, permission is hereby granted to any
** person obtaining a copy of this software, associated documentation and/or data
** (collectively, the "Software"), free of charge and under any and all copyright
** rights in the Software, and under any and all patent rights owned or freely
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
** Software and the Larger Work(s), and to sublicense the foregoing on either
** these or other terms.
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
	"database/sql/driver"
	"errors"
	"testing"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// TestConnection_CreateTemporaryLOB checks temporary locator creation and
// registration for each LOB kind, plus rejected requests and unusable replies.
func TestConnection_CreateTemporaryLOB(t *testing.T) {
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
			shelf, streamer := newLobSessionRPCFixture(t)
			session := shelf.getLobSession()
			conn := &connection{shelf: shelf, sessCtx: newTestSessionContext()}
			if test.invalidSession {
				session.invalidateSession()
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
				if handle != nil || len(session.cleanup) != 0 {
					t.Fatal("failed creation returned a handle or registered cleanup")
				}
				wantActive := !test.invalidSession && !test.badLocator
				if session.Active() != wantActive {
					t.Errorf("session active after create = %t, want %t", session.Active(), wantActive)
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
			if !handle.IsTemporary() || handle.(*lobHandle).kind != test.kind || len(session.cleanup) != 1 {
				t.Fatalf("expected one temporary %v handle with cleanup registered", test.kind)
			}
		})
	}
}

// TestConnection_ValidateLOBHandle distinguishes active handles from missing,
// foreign-session, and closed locators.
func TestConnection_ValidateLOBHandle(t *testing.T) {
	t.Parallel()

	conn := &connection{shelf: newTestShelf()}
	session := conn.shelf.getLobSession()
	other := newTestShelf().getLobSession()
	closed := registerTestLOBHandle(t, session, internallob.BLOB, nil)
	closed.UnregisterLOBHandle()
	tests := []struct {
		name     string
		handle   internallob.LOBHandle
		wantCode oracleErrors.ErrorCode
	}{
		{name: "active session", handle: registerTestLOBHandle(t, session, internallob.BLOB, nil)},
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

// TestConnection_LOBSessionPoolReuse verifies that a successful reset creates
// a fresh session and that neither a reset nor its failure revives old handles.
func TestConnection_LOBSessionPoolReuse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		flushErr error
	}{
		{name: "successful reset installs a new session"},
		{name: "failed reset leaves the old session retired", flushErr: errors.New("flush failed")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			shelf := newTestShelf()
			streamer := &mockStreamer{flushErr: test.flushErr}
			shelf.RegisterMessageStreamer(streamer)
			conn := newTestConnection(shelf, newTestSessionContext(), &mockNetworkSession{})
			old := shelf.getLobSession()
			handle := registerTestLOBHandle(t, old, internallob.BLOB, newTestTemporaryLocator(1))
			if !conn.IsValid() || old.Active() || handle.IsLive() {
				t.Fatal("pool return must retire the LOB session and keep the connection usable")
			}
			if streamer.pushCalled || streamer.pullCalled || !old.hasPendingFrees() {
				t.Fatal("pool return should queue the free without sending a ping")
			}
			requireErrorCode(t, conn.ValidateLOBHandle(handle), oracleErrors.LobValueInvalidated)

			err := conn.ResetSession(t.Context())
			next := shelf.getLobSession()
			if test.flushErr != nil {
				if !errors.Is(err, driver.ErrBadConn) || next != old || old.Active() {
					t.Fatalf("failed reset returned %v, want ErrBadConn and the retired session", err)
				}
				if !old.hasPendingFrees() {
					t.Fatal("failed reset dropped pending temporary LOB frees")
				}
				return
			}
			if err != nil || next == old || !next.Active() || old.Active() {
				t.Fatalf("reset returned %v, want a fresh active LOB session", err)
			}
			if old.hasPendingFrees() || !next.hasPendingFrees() {
				t.Fatal("successful reset did not carry pending frees into the new session")
			}
			if next.blobExecutor == old.blobExecutor || next.clobExecutor == old.clobExecutor {
				t.Fatal("reset reused the previous session's LOB executors")
			}
			requireErrorCode(t, conn.ValidateLOBHandle(handle), oracleErrors.LobValueInvalidated)
			fresh := registerTestLOBHandle(t, next, internallob.BLOB, nil)
			if conn.LOBSession() != fresh.session || conn.ValidateLOBHandle(fresh) != nil {
				t.Fatal("fresh handle does not belong to the current session")
			}
		})
	}
}
