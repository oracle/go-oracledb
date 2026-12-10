/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, permission is hereby granted to any
** person obtaining a copy of this software, associated documentation and/or data
** (collectively, the "Software"), free of charge and under any and all copyright
** rights and any and all patent rights owned or freely
** licensable by each licensor hereunder covering either (i) the unmodified
** Software as contributed to or provided by such licensor, or (ii) the Larger
** Works (as defined below),
** to deal in both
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
** a minimum a reference to the UPL must be included in all copies or substantial
** portions of the Software.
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
	"encoding/base64"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/oracle/datatype/json"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	"github.com/oracle/go-oracledb/v26/oracle/providers"
	osql "github.com/oracle/go-oracledb/v26/oracle/sql"
)

// ddsTestProvider supplies a replaceable context and records provider calls.
type ddsTestProvider struct {
	selected osql.EndUserSecurityContext
	err      error
	calls    int
	ctx      context.Context
}

// EndUserSecurityContext returns the configured context for the current request.
func (p *ddsTestProvider) EndUserSecurityContext(ctx context.Context) (osql.EndUserSecurityContext, error) {
	p.calls++
	p.ctx = ctx
	return p.selected, p.err
}

// ddsTestConnection builds a connection with a configurable transport and server capability.
func ddsTestConnection(tls, supported bool) (*connection, *endUserSecCtxManager) {
	shelf := newShelf[driverCommon.MessageType]()
	conn := &connection{shelf: shelf, ns: &mockNetworkSession{tls: tls}, _isValid: true}
	dds := &endUserSecCtxManager{connection: conn}
	shelf._endUserSecCtxManager = dds
	shelf.RegisterCapabilities(map[string]driverCommon.Capability{kpccapCtbBackportFeature1Xsctx: {IsSet: supported}})
	shelf.RegisterMessageFactory(NewMessageFactoryForProtocol(MinTTCProtocolVersion, nil))
	_createAndRegisterMessageStreamer(shelf)
	return conn, dds
}

// ddsAssertError checks the public driver error code.
func ddsAssertError(t *testing.T, err error, code oracleErrors.ErrorCode) {
	t.Helper()
	var sqlErr oracleErrors.SQLError
	if !errors.As(err, &sqlErr) || sqlErr.ErrorCode() != string(code) {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

// ddsAssertPayload decodes a context and checks the fields seen by the database.
func ddsAssertPayload(t *testing.T, msg *ttiOXSCTX, want map[string]any) {
	t.Helper()
	if msg == nil || len(msg.pairs) != 1 || string(msg.pairs[0].key.value) != "ORCL_XS_AUTHZ_CONTEXT" {
		t.Fatalf("unexpected context message: %#v", msg)
	}
	var document json.JSON
	if err := document.Scan([]byte(msg.pairs[0].binaryValue.value)); err != nil {
		t.Fatal(err)
	}
	got, err := document.GetValue()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %#v, error = %v, want %#v", got, err, want)
	}
}

// TestDDSSecurityContextValidation checks identity rules and token expiration.
func TestDDSSecurityContextValidation(t *testing.T) {
	t.Parallel()
	jwt := func(claims string) string { return "a." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".b" }
	for _, tc := range []struct {
		name  string
		value osql.EndUserSecurityContext
		valid bool
	}{
		{name: "missing database token"},
		{name: "application identity", value: osql.EndUserSecurityContext{DatabaseAccessToken: "opaque"}, valid: true},
		{name: "named identity", value: osql.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: osql.NamedEndUser{Username: "user", LookupKey: "key"}}, valid: true},
		{name: "conflicting identities", value: osql.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "user", NamedUser: osql.NamedEndUser{Username: "user"}}},
		{name: "key without name", value: osql.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: osql.NamedEndUser{LookupKey: "key"}}},
		{name: "expired database token", value: osql.EndUserSecurityContext{DatabaseAccessToken: jwt(`{"exp":1}`)}},
		{name: "expired user token", value: osql.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: jwt(`{"exp":1}`)}},
		{name: "unknown expiration", value: osql.EndUserSecurityContext{DatabaseAccessToken: jwt(`{"sub":"user"}`), EndUserToken: "opaque"}, valid: true},
		{name: "future expiration", value: osql.EndUserSecurityContext{DatabaseAccessToken: jwt(`{"exp":9999999999}`)}, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// a rejected replacement must not change the active identity
			conn, state := ddsTestConnection(true, true)
			previous := osql.EndUserSecurityContext{DatabaseAccessToken: "previous"}
			if err := conn.SetEndUserSecurityContext(previous); err != nil {
				t.Fatal(err)
			}
			err := conn.SetEndUserSecurityContext(tc.value)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			ddsAssertError(t, err, oracleErrors.InvalidEndUserSecurityContext)
			if !reflect.DeepEqual(state.context, previous) {
				t.Fatal("rejected context replaced the active context")
			}
		})
	}
}

// TestDDSProviderAndReset checks context precedence, refresh, and pool reuse.
func TestDDSProviderAndReset(t *testing.T) {
	t.Parallel()
	ctx := context.WithValue(context.Background(), struct{}{}, "request")
	conn, state := ddsTestConnection(true, true)
	conn.sessCtx = driverCommon.NewSessionContext()
	conn.shelf.RegisterMarshaller(NewMarshalEngine(NewArrayDataBuffer(256), driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal}))
	streamer := conn.shelf.GetMessageStreamer().(*piggybackStreamer)
	provider := &ddsTestProvider{selected: osql.EndUserSecurityContext{DatabaseAccessToken: "provider-one"}}
	registry := common.NewSafeRegistry[providers.Provider]()
	registry.Register(provider)
	conn.shelf.registerProviderRegistry(registry)

	// an explicit context wins without calling the provider
	if err := conn.SetEndUserSecurityContext(osql.EndUserSecurityContext{DatabaseAccessToken: "explicit"}); err != nil {
		t.Fatal(err)
	}
	if msg, err := state.piggybackToPrepend(ctx); msg != nil || err != nil || provider.calls != 0 {
		t.Fatalf("prepend message = %v, error = %v, provider calls = %d", msg != nil, err, provider.calls)
	}
	ddsAssertPayload(t, state.pending, map[string]any{"ver": "1.0", "database_access_token": "explicit"})

	// the transport is checked again before an already selected context is sent
	conn.ns.(*mockNetworkSession).tls = false
	if msg, err := state.piggybackToPrepend(ctx); msg != nil {
		t.Fatal("insecure transport prepared a context")
	} else {
		ddsAssertError(t, err, oracleErrors.DeepDataSecurityRequiresTLS)
	}
	// should be an error since conn is not secure
	err := conn.SetEndUserSecurityContext(osql.EndUserSecurityContext{DatabaseAccessToken: "other"})
	ddsAssertError(t, err, oracleErrors.DeepDataSecurityRequiresTLS)
	conn.ns.(*mockNetworkSession).tls = true
	if len(streamer.piggybacksQueue) != 1 || streamer.piggybacksQueue[0] != state.pending {
		t.Fatal("rejected replacement changed the pending context")
	}

	// reset clears the prior borrower and the provider can refresh between calls
	if err := conn.ResetSession(ctx); err != nil {
		t.Fatal(err)
	}
	if len(streamer.piggybacksQueue) != 0 || state.pending != nil {
		t.Fatal("reset left a pending context")
	}
	for _, token := range []string{"provider-one", "provider-two"} {
		provider.selected.DatabaseAccessToken = token
		msg, err := state.piggybackToPrepend(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ddsAssertPayload(t, msg, map[string]any{"ver": "1.0", "database_access_token": token})
	}
	if provider.calls != 2 || provider.ctx != ctx {
		t.Fatalf("provider calls = %d, request context = %v", provider.calls, provider.ctx == ctx)
	}
	provider.err = common.NewOracleError(oracleErrors.InternalError, nil)
	if msg, err := state.piggybackToPrepend(ctx); msg != nil || !errors.Is(err, provider.err) {
		t.Fatalf("message = %v, error = %v", msg, err)
	}
}

// TestDDSExecution verifies that DDS runs only when a function is queued and
// that a preparation error leaves pending piggybacks untouched.
func TestDDSExecution(t *testing.T) {
	t.Parallel()
	valid := osql.EndUserSecurityContext{DatabaseAccessToken: "db"}
	for _, tc := range []struct {
		name     string
		provider *ddsTestProvider
		wantErr  oracleErrors.ErrorCode
	}{
		{name: "provider runs for each function", provider: &ddsTestProvider{selected: valid}},
		{name: "no provider sends only the pending piggyback and function"},
		{name: "insecure transport blocks the request", provider: &ddsTestProvider{selected: valid}, wantErr: oracleErrors.DeepDataSecurityRequiresTLS},
		{name: "unsupported server blocks the request", provider: &ddsTestProvider{selected: valid}, wantErr: oracleErrors.DeepDataSecurityNotSupported},
		{name: "invalid context blocks the request", provider: &ddsTestProvider{}, wantErr: oracleErrors.InvalidEndUserSecurityContext},
		{name: "provider error blocks the request", provider: &ddsTestProvider{err: common.NewOracleError(oracleErrors.InternalError, nil)}, wantErr: oracleErrors.InternalError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _ := ddsTestConnection(tc.wantErr != oracleErrors.DeepDataSecurityRequiresTLS, tc.wantErr != oracleErrors.DeepDataSecurityNotSupported)
			streamer := conn.shelf.GetMessageStreamer().(*piggybackStreamer)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.provider != nil {
				registry := common.NewSafeRegistry[providers.Provider]()
				registry.Register(tc.provider)
				conn.shelf.registerProviderRegistry(registry)
			}

			// neither a piggyback nor a non-function message should call the provider
			pending := &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: occa}
			if err := streamer.Push(ctx, pending); err != nil {
				t.Fatal(err)
			}
			if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIRXD}); err != nil {
				t.Fatal(err)
			}
			if tc.provider != nil && tc.provider.calls != 0 {
				t.Fatal("provider called before a function was queued")
			}
			streamer.MessageStreamer.Drain(ctx, driverCommon.OUT)

			function := &mockMarshalOnlyMessage{msgType: TTIFUN, funcType: oAll8}
			err := streamer.Push(ctx, function)
			if tc.wantErr != "" {
				// a failed preparation keeps the original piggyback pending
				ddsAssertError(t, err, tc.wantErr)
				if streamer.outgoingMessages.Len() != 0 || len(streamer.piggybacksQueue) != 1 || streamer.piggybacksQueue[0] != pending {
					t.Fatal("failed preparation changed the queues")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}

			// a successful request ends with the original piggyback and its function
			last := streamer.outgoingMessages.Back()
			if last == nil || last.Value != function || last.Prev() == nil || last.Prev().Value != pending || len(streamer.piggybacksQueue) != 0 {
				t.Fatal("request did not end with the piggyback followed by its function")
			}
			if tc.provider == nil {
				if streamer.outgoingMessages.Len() != 2 {
					t.Fatal("request without a provider queued an unexpected message")
				}
				return
			}
			if streamer.outgoingMessages.Len() != 3 {
				t.Fatal("request with a provider did not queue three messages")
			}
			oxsctxMsg, _ := streamer.outgoingMessages.Front().Value.(*ttiOXSCTX)
			ddsAssertPayload(t, oxsctxMsg, map[string]any{"ver": "1.0", "database_access_token": "db"})

			// the next function consults the provider again using the request context
			if err := streamer.Push(ctx, function); err != nil {
				t.Fatal(err)
			}
			if tc.provider.calls != 2 || tc.provider.ctx != ctx {
				t.Fatal("provider did not receive the context for each function")
			}
		})
	}
}

// TestDDSOrdering verifies that a new context follows API call order, a
// retained context goes first, and replacing, clearing, or draining a queued
// context does not send a stale OXSCTX.
func TestDDSOrdering(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{
		"new context keeps its position and retained context goes first",
		"replacement removes the old message and keeps the new position",
		"clear removes the pending context and falls back to the provider",
		"outgoing drain discards the pending message and retains the context",
		"incoming drain preserves the pending message and its position",
		"failed revalidation keeps the original queue intact",
	} {
		t.Run(scenario, func(t *testing.T) {
			conn, manager := ddsTestConnection(true, true)
			streamer := conn.shelf.GetMessageStreamer().(*piggybackStreamer)
			ctx := context.Background()
			provider := &ddsTestProvider{selected: osql.EndUserSecurityContext{DatabaseAccessToken: "provider"}}
			registry := common.NewSafeRegistry[providers.Provider]()
			registry.Register(provider)
			conn.shelf.registerProviderRegistry(registry)

			before := &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: occa}
			after := &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: oSessState}
			function := &mockMarshalOnlyMessage{msgType: TTIFUN, funcType: oAll8}
			push := func(msg driverCommon.Message[driverCommon.MessageType]) {
				t.Helper()
				if err := streamer.Push(ctx, msg); err != nil {
					t.Fatal(err)
				}
			}
			set := func(token string) {
				t.Helper()
				if err := conn.SetEndUserSecurityContext(osql.EndUserSecurityContext{DatabaseAccessToken: token}); err != nil {
					t.Fatal(err)
				}
			}
			assertOrder := func(token string, want ...driverCommon.Message[driverCommon.MessageType]) {
				t.Helper()
				if streamer.outgoingMessages.Len() != len(want) {
					t.Fatalf("outgoing messages = %d, want %d", streamer.outgoingMessages.Len(), len(want))
				}
				entry := streamer.outgoingMessages.Front()
				for i, expected := range want {
					// nil marks the expected position of the context message
					if expected == nil {
						oxsctxMsg, _ := entry.Value.(*ttiOXSCTX)
						ddsAssertPayload(t, oxsctxMsg, map[string]any{"ver": "1.0", "database_access_token": token})
					} else if entry.Value != expected {
						t.Fatalf("wrong message at position %d", i)
					}
					entry = entry.Next()
				}
			}

			// bracket the setter with two piggybacks so changes in order are visible
			push(before)
			set("explicit")
			push(after)
			if manager.euscState != euscPending || len(streamer.piggybacksQueue) != 3 || streamer.piggybacksQueue[1] != manager.pending {
				t.Fatal("setter did not queue the new context in API call order")
			}

			switch scenario {
			case "new context keeps its position and retained context goes first":
				push(function)
				assertOrder("explicit", before, nil, after, function)
				if manager.euscState != euscActive || manager.pending != nil {
					t.Fatal("first request did not retain the explicit context")
				}
				streamer.Drain(ctx, driverCommon.OUT)

				// the retained context must apply to the very first piggyback
				push(before)
				push(function)
				assertOrder("explicit", nil, before, function)
			case "replacement removes the old message and keeps the new position":
				set("replacement")
				push(function)
				assertOrder("replacement", before, after, nil, function)
			case "clear removes the pending context and falls back to the provider":
				conn.ClearEndUserSecurityContext()
				push(function)
				assertOrder("provider", nil, before, after, function)
				if manager.euscState != euscUnset || manager.pending != nil || provider.calls != 1 {
					t.Fatal("clear did not restore provider fallback")
				}
				return
			case "outgoing drain discards the pending message and retains the context":
				streamer.Drain(ctx, driverCommon.OUT)
				push(function)
				assertOrder("explicit", nil, function)
			case "incoming drain preserves the pending message and its position":
				streamer.Drain(ctx, driverCommon.IN)
				push(function)
				assertOrder("explicit", before, nil, after, function)
			case "failed revalidation keeps the original queue intact":
				// make the transport insecure after the setter has queued the context
				conn.ns.(*mockNetworkSession).tls = false
				ddsAssertError(t, streamer.Push(ctx, function), oracleErrors.DeepDataSecurityRequiresTLS)
				if streamer.outgoingMessages.Len() != 0 || manager.euscState != euscPending {
					t.Fatal("failed revalidation moved the request or changed the selection")
				}
				conn.ns.(*mockNetworkSession).tls = true
				push(function)
				assertOrder("explicit", before, nil, after, function)
			}
			if provider.calls != 0 {
				t.Fatal("provider called despite an explicit selection")
			}
		})
	}
}

// TestDDSPayload checks the context fields and stable role and attribute encoding.
func TestDDSPayload(t *testing.T) {
	t.Parallel()
	attributes := make(map[string]json.JSONObject)
	for _, name := range []string{"Z.CONTEXT", "A.CONTEXT"} {
		doc, err := json.NewJSON(map[string]any{"value": name})
		if err != nil {
			t.Fatal(err)
		}
		attributes[name], err = doc.AsJSONObject()
		if err != nil {
			t.Fatal(err)
		}
	}
	conn, state := ddsTestConnection(true, true)
	selected := osql.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: osql.NamedEndUser{Username: "user", LookupKey: "key"}, DataRoles: []string{"z", "a", "a"}, Attributes: attributes}
	if err := conn.SetEndUserSecurityContext(selected); err != nil {
		t.Fatal(err)
	}
	// caller changes must not alter the selected roles or attributes
	selected.DataRoles[0] = "changed"
	delete(attributes, "A.CONTEXT")
	ddsAssertPayload(t, state.pending, map[string]any{
		"ver": "1.0", "database_access_token": "db", "end_user_name": "user", "end_user_contextid": "key",
		"data_roles": []any{"a", "z"},
		"attributes": []any{map[string]any{"name": "A.CONTEXT", "values": map[string]any{"value": "A.CONTEXT"}}, map[string]any{"name": "Z.CONTEXT", "values": map[string]any{"value": "Z.CONTEXT"}}},
	})

	// a token principal is encoded without a named identity
	if err := conn.SetEndUserSecurityContext(osql.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "user-token"}); err != nil {
		t.Fatal(err)
	}
	ddsAssertPayload(t, state.pending, map[string]any{"ver": "1.0", "database_access_token": "db", "end_user_token": "user-token"})
}

// TestDDSOXSCTXWire checks protocol framing and rejects oversized values before writing.
func TestDDSOXSCTXWire(t *testing.T) {
	t.Parallel()
	for _, version := range []int{MinTTCProtocolVersion, 18} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			// compare the complete piggyback against the expected ttc bytes
			factory := &SimpleFactory{ttcVersion: int8(version), funcregistry: FunctionRegistry}
			message, err := factory.GetMessageForFunction(TTIPFN, oXsctx)
			if err != nil {
				t.Fatal(err)
			}
			msg := message.(*ttiOXSCTX)
			msg.pairs = []*keywordValuePairWithName{newKeywordValuePairWithName("K", "T", []byte("BC"), 7)}
			buf := NewArrayDataBuffer(256)
			engine := NewMarshalEngine(buf, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
			shelf := newShelf[driverCommon.MessageType]()
			shelf.RegisterMarshaller(engine)
			streamer := _createAndRegisterMessageStreamer(shelf)
			if err := streamer.Push(context.Background(), msg); err != nil {
				t.Fatal(err)
			}
			if err := streamer.Push(context.Background(), &mockMarshalOnlyMessage{msgType: TTIFUN, funcType: oAll8}); err != nil {
				t.Fatal(err)
			}
			if err := streamer.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			want := []byte{0x11, 0xcd, 1}
			if version >= 18 {
				want = append(want, 0)
			}
			want = append(want, 1, 1, 1, 1, 1, 1, 7, 1, 1, 1, 'K', 1, 1, 1, 'T', 1, 2, 2, 'B', 'C', byte(TTIFUN), byte(oAll8))
			if got := buf.bytes[:buf.currentWritePosition]; !bytes.Equal(got, want) {
				t.Fatalf("wire = % X, want % X", got, want)
			}
		})
	}
	// the hash and context must be written as two ordered pairs
	t.Run("two pairs", func(t *testing.T) {
		msg := newOXSCTX().(*ttiOXSCTX)
		msg.pairs = []*keywordValuePairWithName{
			newKeywordValuePairWithName("H", "h", nil, 0),
			newKeywordValuePairWithName("C", "", []byte("P"), 0),
		}
		buf := NewArrayDataBuffer(256)
		engine := NewMarshalEngine(buf, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
		shelf := newShelf[driverCommon.MessageType]()
		shelf.RegisterMarshaller(engine)
		streamer := NewMessageStreamer(shelf)
		if err := streamer.Push(context.Background(), msg); err != nil {
			t.Fatal(err)
		}
		if err := streamer.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		want := []byte{0x11, 0xcd, 1, 1, 1, 1, 1, 2,
			0, 1, 1, 1, 'H', 1, 1, 1, 'h', 0,
			0, 1, 1, 1, 'C', 0, 1, 1, 1, 'P'}
		if got := buf.bytes[:buf.currentWritePosition]; !bytes.Equal(got, want) {
			t.Fatalf("wire = % X, want % X", got, want)
		}
	})

	// each field accepts its limit and rejects overflow before writing
	for _, field := range []string{"key", "text", "binary"} {
		for _, delta := range []int{0, 1} {
			t.Run(field+"/"+strconv.Itoa(delta), func(t *testing.T) {
				limit := maxXsctxValueLength
				if field == "key" {
					limit = maxXsctxKeyLength
				}
				value := strings.Repeat("x", limit+delta)
				key, text := "K", ""
				var binary []byte
				switch field {
				case "key":
					key = value
				case "text":
					text = value
				case "binary":
					binary = []byte(value)
				}
				msg := newOXSCTX().(*ttiOXSCTX)
				msg.pairs = []*keywordValuePairWithName{newKeywordValuePairWithName(key, text, binary, 0)}
				buf := NewArrayDataBuffer(140000)
				engine := NewMarshalEngine(buf, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
				err := msg.MarshalTo(context.Background(), engine)
				if delta == 0 {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				ddsAssertError(t, err, oracleErrors.FailMarshal)
				if buf.currentWritePosition != 0 {
					t.Fatal("oversized value wrote a partial header")
				}
			})
		}
	}
}

// TestDDSHashNegotiation checks the authentication flag used to enable hashing.
func TestDDSHashNegotiation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		value any
		want  bool
	}{
		{name: "absent"},
		{name: "disabled", value: driverCommon.B1Array("2")},
		{name: "enabled", value: "3", want: true},
		{name: "invalid", value: "bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := &connection{sessCtx: driverCommon.NewSessionContext()}
			if tc.value != nil {
				conn.sessCtx.GetSessionProperties().SetProperty("AUTH_CLIENT_EUSC_FLAG", tc.value)
			}
			dds := newEndUserSecCtxManager(conn)
			// reset may clear session properties after the flag is captured
			conn.sessCtx.GetSessionProperties().Reset()
			if dds.hashSupported != tc.want {
				t.Fatalf("hash support = %v, want %v", dds.hashSupported, tc.want)
			}
		})
	}
}

// TestDDSHashVectors checks token order, role normalization, and byte lengths.
func TestDDSHashVectors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		context osql.EndUserSecurityContext
		want    string
	}{
		{name: "database token only", context: osql.EndUserSecurityContext{DatabaseAccessToken: "db"}, want: "e9wl0WlO+YR4Khb28XEMHGvIO6ehMbUVuvUyvqAh0BE="},
		{name: "token and roles", context: osql.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "user", DataRoles: []string{"reader", "admin", "admin"}}, want: "6obRaUlghHiYSs8+duqfcTdN0ysH2PcuyW52xppckWM="},
		{name: "multibyte role", context: osql.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "u", DataRoles: []string{"é"}}, want: "3Tmlfugsj+PdZWX87yHCe5J+jWr/syJwqgAC2BsvJCg="},
		{name: "supplementary role order", context: osql.EndUserSecurityContext{DatabaseAccessToken: "db", DataRoles: []string{"\ue000", "\U00010000"}}, want: "JrqBb0blF4f1GVJoFJ65yv98cd2eNlUzWmuXYUExnf8="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// fixed vectors make the encoded hash independent of the implementation
			roles := slices.Clone(tc.context.DataRoles)
			if got := secCtxHash(tc.context); got != tc.want {
				t.Fatalf("hash = %q, want %q", got, tc.want)
			}
			if !reflect.DeepEqual(roles, tc.context.DataRoles) {
				t.Fatal("hash calculation modified the caller roles")
			}
		})
	}
}

// ddsAssertHashMessage checks the hash pair and decodes the accompanying context.
func ddsAssertHashMessage(t *testing.T, msg *ttiOXSCTX, hash string, payload map[string]any) {
	t.Helper()
	if msg == nil || len(msg.pairs) != 2 || string(msg.pairs[0].key.value) != "ORCL_XS_AUTH_HASH" || string(msg.pairs[0].textValue.value) != hash || len(msg.pairs[0].binaryValue.value) != 0 {
		t.Fatalf("unexpected hash pair: %#v", msg)
	}
	ddsAssertPayload(t, &ttiOXSCTX{pairs: msg.pairs[1:]}, payload)
}

// ddsMockStreamer exercises piggyback Push while retaining controllable mock responses.
type ddsMockStreamer struct {
	*mockStreamer
	piggybacks *piggybackStreamer
}

// Push routes messages through the real piggyback wrapper before recording them.
func (s *ddsMockStreamer) Push(ctx context.Context, msg driverCommon.Message[driverCommon.MessageType]) error {
	if err := s.piggybacks.Push(ctx, msg); err != nil {
		return err
	}
	for entry := s.piggybacks.outgoingMessages.Front(); entry != nil; entry = s.piggybacks.outgoingMessages.Front() {
		s.piggybacks.outgoingMessages.Remove(entry)
		if err := s.mockStreamer.Push(ctx, entry.Value.(driverCommon.Message[driverCommon.MessageType])); err != nil {
			s.piggybacks.Drain(ctx, driverCommon.OUT)
			return err
		}
	}
	return nil
}

// TestDDSHashRoundTrips verifies that query and exec send the full context
// with its hash on first use, reuse, identity changes, and retries.
func TestDDSHashRoundTrips(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"query", "exec"} {
		t.Run(operation, func(t *testing.T) {
			conn, state := ddsTestConnection(true, true)
			state.hashSupported = true
			conn.sessCtx = driverCommon.NewSessionContext()
			provider := &ddsTestProvider{selected: osql.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "user", DataRoles: []string{"reader", "admin"}}}
			registry := common.NewSafeRegistry[providers.Provider]()
			registry.Register(provider)
			conn.shelf.registerProviderRegistry(registry)
			streamer := &mockStreamer{pullMsg: &mockOer{}}
			conn.shelf.RegisterMessageStreamer(&ddsMockStreamer{
				mockStreamer: streamer,
				piggybacks:   _createAndRegisterMessageStreamer(conn.shelf),
			})
			query := newStatementExecutorSelect()
			query.SetShelf(conn.shelf)
			query.resultMetadata.replace([]columnContext{{DataType: DtyVCS}})
			exec := newStatementExecutorDML()
			exec.SetShelf(conn.shelf)
			runCtx := context.Background()
			run := func() (*ttiOXSCTX, error) {
				streamer.pushedMsg.Init()
				messages := []driverCommon.Message[driverCommon.MessageType]{&dummyMsg{}}
				var err error
				if operation == "query" {
					_, _, err = query.runQuery(runCtx, messages)
				} else {
					_, err = exec.runExec(runCtx, messages)
				}
				entry := streamer.pushedMsg.Front()
				if entry == nil {
					return nil, err
				}
				msg, _ := (*entry.Value.(*driverCommon.Message[driverCommon.MessageType])).(*ttiOXSCTX)
				return msg, err
			}
			expectedHash := "6obRaUlghHiYSs8+duqfcTdN0ysH2PcuyW52xppckWM="
			full := map[string]any{"ver": "1.0", "database_access_token": "db", "end_user_token": "user", "data_roles": []any{"admin", "reader"}}
			// the first successful use sends the hash with the full identity
			msg, err := run()
			if err != nil {
				t.Fatal(err)
			}
			ddsAssertHashMessage(t, msg, expectedHash, full)
			// repeated use still sends the full context with the hash
			msg, err = run()
			if err != nil {
				t.Fatal(err)
			}
			ddsAssertHashMessage(t, msg, expectedHash, full)

			// a change to attributes updates the payload even when the hash stays the same
			doc, err := json.NewJSON(map[string]any{"department": "sales"})
			if err != nil {
				t.Fatal(err)
			}
			object, err := doc.AsJSONObject()
			if err != nil {
				t.Fatal(err)
			}
			provider.selected.Attributes = map[string]json.JSONObject{"APP.CTX": object}
			full["attributes"] = []any{map[string]any{"name": "APP.CTX", "values": map[string]any{"department": "sales"}}}
			msg, err = run()
			if err != nil {
				t.Fatal(err)
			}
			ddsAssertHashMessage(t, msg, expectedHash, full)

			// a refreshed token must replace the full context and its hash
			provider.selected.EndUserToken = "refreshed"
			refreshed := make(map[string]any, len(full))
			for key, value := range full {
				refreshed[key] = value
			}
			refreshed["end_user_token"] = "refreshed"
			msg, err = run()
			if err != nil {
				t.Fatal(err)
			}
			ddsAssertHashMessage(t, msg, "3PaRW5VTTL4OFKoX4jnsTkEO6uzp0UWxpLzgzAQGxsk=", refreshed)
			provider.selected.EndUserToken = "user"

			// changed roles must be included in a new full context
			provider.selected.DataRoles = []string{"manager", "admin"}
			changedRoles := make(map[string]any, len(full))
			for key, value := range full {
				changedRoles[key] = value
			}
			changedRoles["data_roles"] = []any{"admin", "manager"}
			msg, err = run()
			if err != nil {
				t.Fatal(err)
			}
			ddsAssertHashMessage(t, msg, "JXsAmQHfJ1xp1wNMZHZBP+zIs7S/ubKu5uEgrOEvtJM=", changedRoles)
			provider.selected.DataRoles = []string{"reader", "admin"}

			// a failed call is followed by another full context
			for _, stage := range []string{"flush", "pull", "server"} {
				failure := common.NewOracleError(oracleErrors.InternalError, nil)
				switch stage {
				case "flush":
					streamer.flushErr = failure
				case "pull":
					streamer.pullErr = failure
				case "server":
					streamer.pullMsg = &mockOer{err: failure}
				}
				if _, err = run(); err == nil {
					t.Fatalf("%s failure returned unexpected error: %v", stage, err)
				}
				streamer.flushErr, streamer.pullErr = nil, nil
				streamer.pullMsg = &mockOer{}
				msg, err = run()
				if err != nil {
					t.Fatal(err)
				}
				ddsAssertHashMessage(t, msg, expectedHash, full)
			}

			// a no data response is followed by another full context
			if operation == "query" {
				streamer.pullMsg = &mockOer{err: common.NewOracleError(oracleErrors.NoDataFound, nil)}
				if _, err = run(); !isNoDataFoundError(err) {
					t.Fatalf("unexpected no data error: %v", err)
				}
				streamer.pullMsg = &mockOer{}
				msg, err = run()
				if err != nil {
					t.Fatal(err)
				}
				ddsAssertHashMessage(t, msg, expectedHash, full)
			}

			// named users and servers without hash support receive only full context
			provider.selected = osql.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: osql.NamedEndUser{Username: "emma"}}
			msg, err = run()
			if err != nil {
				t.Fatal(err)
			}
			ddsAssertPayload(t, msg, map[string]any{"ver": "1.0", "database_access_token": "db", "end_user_name": "emma"})
			state.hashSupported = false
			provider.selected = osql.EndUserSecurityContext{DatabaseAccessToken: "db"}
			msg, err = run()
			if err != nil {
				t.Fatal(err)
			}
			ddsAssertPayload(t, msg, map[string]any{"ver": "1.0", "database_access_token": "db"})
		})
	}
}
