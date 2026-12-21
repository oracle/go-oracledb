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
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// newLobSessionRPCFixture prepares one successful TTC reply. Each operation
// needs its own fixture because the streamer consumes the reply.
func newLobSessionRPCFixture(t *testing.T) (*lobSession, *fakeStreamer) {
	t.Helper()
	session, streamer := newTestStreamedLobSession(t, newLobTestRows())
	appendTestLobResponse(streamer, nil, 0, nil)
	return session, streamer
}

// TestLobSession_InitializesAndCachesExecutors checks lazy initialization.
//
//   - A single caller initializes both executors on first use.
//   - Concurrent callers see the same session and cached executors.
func TestLobSession_InitializesAndCachesExecutors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		callers int
	}{
		{name: "sequential access", callers: 1},
		{name: "concurrent first use", callers: 16},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			shelf := newShelf[common.MessageType]()
			session := shelf.lobState
			if session.isInvalid() || session.blobExecutor != nil || session.clobExecutor != nil {
				t.Fatal("expected a valid session with no executors before first use")
			}

			type result struct {
				session *lobSession
				blob    *blobExecutor
				clob    *clobExecutor
			}
			sessionCtx := newTestSessionContext()
			start := make(chan struct{})
			results := make(chan result, test.callers)
			for range test.callers {
				go func() {
					<-start
					s := lobSessionFor(shelf, sessionCtx)
					results <- result{s, s.blobExecutor, s.clobExecutor}
				}()
			}
			close(start)
			first := <-results
			if first.session != session || first.blob == nil || first.clob == nil {
				t.Fatal("first use did not initialize both executors on the shelf's session")
			}
			for range test.callers - 1 {
				if got := <-results; got != first {
					t.Fatal("concurrent callers received different sessions or executors")
				}
			}
			next := lobSessionFor(shelf, sessionCtx)
			if next != session || next.blobExecutor != first.blob || next.clobExecutor != first.clob {
				t.Fatal("subsequent use did not reuse the session and both executors")
			}
		})
	}
}

// TestLobSession_RejectsNonPersistentLocators verifies that a failed transfer
// leaves the checkout empty.
//
//   - A missing or empty locator has no bytes to register.
//   - Temporary and abstract locators cannot be registered as persistent LOBs.
func TestLobSession_RejectsNonPersistentLocators(t *testing.T) {
	t.Parallel()

	abstract := newLocator(newTestLocator(false), 1)
	abstract.locatorBytes[koll1FlagOffset] |= kolblAbstractLocatorFlag
	tests := []struct {
		name string
		loc  *locator
	}{
		{name: "missing locator"},
		{name: "empty locator", loc: newLocator(nil, 1)},
		{name: "temporary locator", loc: newTestTemporaryLocator(1)},
		{name: "abstract locator", loc: abstract},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := newShelf[common.MessageType]().lobState
			checkout, err := session.currentCheckout()
			if err != nil {
				t.Fatal(err)
			}
			handle, err := session.registerLOBHandle(checkout, internallob.BLOB, test.loc, false)
			requireErrorCode(t, err, oracleErrors.InvalidLobSource)
			if handle != nil || len(session.handles) != 0 {
				t.Fatal("failed registration returned or retained a handle")
			}
		})
	}
}

// TestLobSession_CheckoutLifecycle follows a locator from a row to a typed handle.
//
//   - Pool return retires the handle and reuses the session on a new checkout.
//   - Abandonment discards pending frees and posts one stale-stream event.
func TestLobSession_CheckoutLifecycle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		finish      func(*lobSession)
		wantPending bool
		wantEvents  []eventType
		wantErr     oracleErrors.ErrorCode
	}{
		{
			name:        "pool return preserves queued frees",
			finish:      (*lobSession).endCheckout,
			wantPending: true,
		},
		{
			name:       "unsafe exchange discards queued frees",
			finish:     func(s *lobSession) { abandonLobSession(s.shelf) },
			wantEvents: []eventType{streamerStaleEvent},
			wantErr:    oracleErrors.LobValueInvalidated,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, _ := newTestStreamedLob(t, internallob.BLOB, 1, nil)
			shelf := stream.owner.shelf
			session := shelf.lobState
			checkout, err := session.currentCheckout()
			if err != nil {
				t.Fatal(err)
			}
			value, err := stream.TakeLocator(internallob.BLOB, checkout)
			if err != nil {
				t.Fatal(err)
			}
			if stream.session != session || value.Handle.Checkout() != checkout {
				t.Fatal("transferred locator belongs to a different session or checkout")
			}
			if err := stream.owner.Close(); err != nil {
				t.Fatal(err)
			}

			queueTestTemporaryLOBFree(t, shelf, newTestTemporaryLocator(1))
			recorder := &lobFreeEventRecorder{}
			shelf.getEventService().register(recorder, streamerStaleEvent)
			test.finish(session)
			if checkout.Active() || value.Handle.HandleLive() {
				t.Fatal("retired checkout or handle is still active")
			}
			if got := session.hasPendingFrees(); got != test.wantPending {
				t.Errorf("pending frees = %t, want %t", got, test.wantPending)
			}
			if !slices.Equal(recorder.events, test.wantEvents) {
				t.Errorf("events = %v, want %v", recorder.events, test.wantEvents)
			}

			next, err := session.currentCheckout()
			if test.wantErr != "" {
				requireErrorCode(t, err, test.wantErr)
				if next != nil {
					t.Fatal("abandoned session issued a checkout")
				}
			} else if err != nil || next == nil || next == checkout || next.(*lobCheckout).session != session {
				t.Fatalf("expected a new checkout on the same session, got (%v, %v)", next, err)
			}
		})
	}
}

// TestLobSession_CreateTemporary verifies the request chosen for each LOB kind.
//
//   - BLOB uses the binary form, CLOB the database form, and NCLOB the national form.
//   - A failed flush returns its cause and no locator.
func TestLobSession_CreateTemporary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		kind     internallob.Kind
		wantForm common.UB2
		flushErr error
	}{
		{name: "binary", kind: internallob.BLOB, wantForm: blobFormOfUse},
		{name: "database text", kind: internallob.CLOB, wantForm: FormChar},
		{name: "national text", kind: internallob.NCLOB, wantForm: FormNChar},
		{name: "flush failure", kind: internallob.BLOB, flushErr: errors.New("temporary LOB create flush failed")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, streamer := newLobSessionRPCFixture(t)
			streamer.flushErr = test.flushErr
			var sent lobDefinition
			streamer.onPush = func(def *lobDefinition) { sent = *def }
			loc, err := session.createTemporary(t.Context(), test.kind)
			if test.flushErr != nil {
				if !errors.Is(err, test.flushErr) || loc != nil {
					t.Fatalf("createTemporary = (%v, %v), want nil locator and %v", loc, err, test.flushErr)
				}
				return
			}
			if err != nil || len(loc) == 0 {
				t.Fatalf("createTemporary = (%v, %v), want a locator", loc, err)
			}
			if sent.operation != kplobTmpCreate || sent.lobAmt != durationSession || sent.sourceLocator == nil {
				t.Fatalf("expected a session-duration creation request, got %v", &sent)
			}
			// Temporary creation carries the character set form in the source offset.
			if got := sent.sourceLocator.offset; got != common.UB8(test.wantForm) {
				t.Fatalf("form = %d, want %d", got, test.wantForm)
			}
		})
	}
}

// TestLobSession_Dispatch checks the TTC operation selected for each locator call.
//
//   - BLOB, CLOB and NCLOB send the requested operation.
//   - Open sends read-write mode before the response replaces the amount.
//   - Unknown kinds fail locally without sending a request.
func TestLobSession_Dispatch(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	tests := []struct {
		name string
		want lobOperationCode
		call func(*lobSession, internallob.Kind, *locator) error
	}{
		{"read", kplobRead, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			_, _, err := s.read(ctx, kind, loc, 1, 0)
			return err
		}},
		{"write", kplobWrite, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			_, err := s.write(ctx, kind, loc, []byte("A"))
			return err
		}},
		{"length", kplobGetLength, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			_, err := s.length(ctx, kind, loc)
			return err
		}},
		{"chunk size", kplobPageSize, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			_, err := s.chunkSize(ctx, kind, loc)
			return err
		}},
		{"trim", kplobTrim, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			_, err := s.trim(ctx, kind, loc, 1)
			return err
		}},
		{"open", kplobOpen, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			_, err := s.open(ctx, kind, loc, lobOpenModeReadWrite)
			return err
		}},
		{"close", kplobClose, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			return s.close(ctx, kind, loc)
		}},
		{"is open", kplobIsOpen, func(s *lobSession, kind internallob.Kind, loc *locator) error {
			_, err := s.isOpen(ctx, kind, loc)
			return err
		}},
	}
	kinds := []internallob.Kind{internallob.BLOB, internallob.CLOB, internallob.NCLOB, internallob.Unknown}
	for _, test := range tests {
		for _, kind := range kinds {
			t.Run(test.name+"/"+kind.String(), func(t *testing.T) {
				session, streamer := newLobSessionRPCFixture(t)
				var sent lobDefinition
				streamer.onPush = func(def *lobDefinition) { sent = *def }

				err := test.call(session, kind, newLocator(newTestLocator(false), 1))
				if kind == internallob.Unknown {
					requireErrorCode(t, err, oracleErrors.UnsupportedLobOperation)
					if len(streamer.pushed) != 0 {
						t.Fatal("unsupported kind sent a TTC request")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if sent.operation != test.want {
					t.Fatalf("operation = %v, want %v", sent.operation, test.want)
				}
				if test.want == kplobOpen && (!sent.sendLobAmt || sent.lobAmt != common.UB8(lobOpenModeReadWrite)) {
					t.Fatalf("open request = %v, want read-write mode", &sent)
				}
			})
		}
	}
}

// TestLobSession_RejectsInvalidOptions checks that invalid input never reaches TTC.
//
//   - Binary LOBs reject UTF-16 carry and text prefix decoding.
//   - Open rejects an invalid mode.
//   - Invalid UTF-8 errors identify the requested character LOB kind.
func TestLobSession_RejectsInvalidOptions(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	tests := []struct {
		name     string
		wantCode oracleErrors.ErrorCode
		wantKind string
		call     func(*lobSession, *locator) error
	}{
		{"BLOB read with UTF-16 carry", oracleErrors.InvalidLOBBuffer, "", func(s *lobSession, loc *locator) error {
			_, _, err := s.read(ctx, internallob.BLOB, loc, 1, 0xD83D)
			return err
		}},
		{"BLOB prefix decode", oracleErrors.UnsupportedLobOperation, "", func(s *lobSession, loc *locator) error {
			_, _, _, err := s.decodeTextPrefix(internallob.BLOB, loc, nil)
			return err
		}},
		{"invalid open mode", oracleErrors.UnsupportedLobOperation, "", func(s *lobSession, loc *locator) error {
			_, err := s.open(ctx, internallob.BLOB, loc, lobOpenModeInvalid)
			return err
		}},
		{"invalid CLOB text", oracleErrors.InvalidLOBBuffer, "CLOB", func(s *lobSession, loc *locator) error {
			_, err := s.write(ctx, internallob.CLOB, loc, []byte{0xff})
			return err
		}},
		{"invalid NCLOB text", oracleErrors.InvalidLOBBuffer, "NCLOB", func(s *lobSession, loc *locator) error {
			_, err := s.write(ctx, internallob.NCLOB, loc, []byte{0xff})
			return err
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session, streamer := newLobSessionRPCFixture(t)
			err := test.call(session, newTestTemporaryLocator(1))
			requireErrorCode(t, err, test.wantCode)
			if test.wantKind != "" && !strings.Contains(err.Error(), "("+test.wantKind+")") {
				t.Errorf("error = %v, want LOB kind %s", err, test.wantKind)
			}
			if len(streamer.pushed) != 0 {
				t.Fatal("invalid input sent a TTC request")
			}
		})
	}
}
