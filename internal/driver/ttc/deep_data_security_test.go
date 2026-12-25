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
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/oracle/config"
	"github.com/oracle/go-oracledb/v26/oracle/datatype/json"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	"github.com/oracle/go-oracledb/v26/oracle/providers"
)

// TestSecurityContextProviderRejectsSetAndClear verifies that an application provider cannot be replaced or cleared.
func TestSecurityContextProviderRejectsSetAndClear(t *testing.T) {
	t.Parallel()
	// create a supported connection with an application provider
	provider := &testSecurityContextProvider{}
	conn, streamer := newSecurityContextTestConnection(t, true, true, provider)
	if streamer == nil {
		t.Fatal("connection did not install the provider")
	}
	// both operations must reject the provider without replacing it
	assertSecurityContextError(t, conn.SetEndUserSecurityContext(common.EndUserSecurityContext{DatabaseAccessToken: "db"}), oracleErrors.EndUserSecurityContextProviderRegistered)
	assertSecurityContextError(t, conn.ClearEndUserSecurityContext(), oracleErrors.EndUserSecurityContextProviderRegistered)
	if conn.shelf.GetMessageStreamer() != streamer {
		t.Fatal("Set or Clear replaced the provider's streamer")
	}
}

// TestSecurityContextSetAndClearRejectLateProvider verifies that a later provider registration prevents Set and Clear.
func TestSecurityContextSetAndClearRejectLateProvider(t *testing.T) {
	t.Parallel()
	// select a context before registering an application provider
	conn, _ := newSecurityContextTestConnection(t, true, true, nil)
	securityContext := common.EndUserSecurityContext{DatabaseAccessToken: "db"}
	if err := conn.SetEndUserSecurityContext(securityContext); err != nil {
		t.Fatalf("initial Set failed: %v", err)
	}
	conn.shelf.getProviderRegistry().Register(&testSecurityContextProvider{})
	// subsequent Set and Clear calls should reject the registered provider
	t.Run("set", func(t *testing.T) {
		assertSecurityContextError(t, conn.SetEndUserSecurityContext(securityContext), oracleErrors.EndUserSecurityContextProviderRegistered)
	})
	t.Run("clear", func(t *testing.T) {
		assertSecurityContextError(t, conn.ClearEndUserSecurityContext(), oracleErrors.EndUserSecurityContextProviderRegistered)
	})
}

// TestSecurityContextSetAndClearRestoresStreamer verifies that Set wraps the streamer and Clear restores it.
func TestSecurityContextSetAndClearRestoresStreamer(t *testing.T) {
	t.Parallel()
	// create a supported connection without an application provider
	conn, _ := newSecurityContextTestConnection(t, true, true, nil)
	original := conn.shelf.GetMessageStreamer()

	// setting a context wraps the original streamer
	securityContext := common.EndUserSecurityContext{DatabaseAccessToken: "db"}
	if err := conn.SetEndUserSecurityContext(securityContext); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	streamer, ok := conn.shelf.GetMessageStreamer().(*securityContextStreamer)
	if !ok || streamer.MessageStreamer != original {
		t.Fatal("Set did not wrap the original streamer")
	}

	// clearing the context restores the same original streamer
	if err := conn.ClearEndUserSecurityContext(); err != nil {
		t.Fatalf("Clear failed: %v", err)
	}
	if conn.shelf.GetMessageStreamer() != original {
		t.Fatal("Clear did not restore the original streamer")
	}
}

// TestSecurityContextPoolReturnCleansUpSelection verifies that returning a connection removes its selected context.
// set by SetEndUserSecurityContext.
func TestSecurityContextPoolReturnCleansUpSelection(t *testing.T) {
	t.Parallel()
	// select a context on a connection without an application provider
	conn, _ := newSecurityContextTestConnection(t, true, true, nil)
	original := conn.shelf.GetMessageStreamer()
	securityContext := common.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: common.NamedEndUser{Username: "user"}}
	if err := conn.SetEndUserSecurityContext(securityContext); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	streamer := conn.shelf.GetMessageStreamer().(*securityContextStreamer)
	provider := streamer.provider.(*internalProvider)
	if streamer.freshOxsctxMsg == nil || streamer.outgoingMessages.Len() != 1 {
		t.Fatal("Set did not queue the security context")
	}

	// returning the connection removes the selected context and its pending message
	if !conn.IsValid() {
		t.Fatal("connection was rejected by the pool")
	}
	if conn.shelf.GetMessageStreamer() != original {
		t.Fatal("pool return did not restore the original streamer")
	}
	if !reflect.DeepEqual(provider.selected, common.EndUserSecurityContext{}) || streamer.freshOxsctxMsg != nil || streamer.outgoingMessages.Len() != 0 {
		t.Fatal("pool return did not clear the selected context and pending message")
	}
}

// TestSecurityContextPoolReturnPreservesProvider verifies that pool return keeps an application provider installed.
func TestSecurityContextPoolReturnPreservesProvider(t *testing.T) {
	t.Parallel()
	// create a connection using an application provider
	provider := &testSecurityContextProvider{}
	conn, streamer := newSecurityContextTestConnection(t, true, true, provider)
	if streamer == nil {
		t.Fatal("connection did not install the provider")
	}

	// returning the connection must preserve the provider for the next borrower
	if !conn.IsValid() {
		t.Fatal("connection was rejected by the pool")
	}
	if conn.shelf.GetMessageStreamer() != streamer || streamer.provider != provider {
		t.Fatal("pool return removed the application provider")
	}
}

// TestSecurityContextPiggybackOrder verifies the serialized order for fresh, retained, and provider contexts.
func TestSecurityContextPiggybackOrder(t *testing.T) {
	t.Parallel()

	t.Run("fresh context keeps its position between piggybacks", func(t *testing.T) {
		// arrange a supported connection and the context to send
		ctx := context.Background()
		selected := common.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: common.NamedEndUser{Username: "user"}}
		conn, _ := newSecurityContextTestConnection(t, true, true, nil)
		// capture serialized messages in memory instead of using a database
		buffer := NewArrayDataBuffer(4096)
		conn.shelf.RegisterMarshaller(NewMarshalEngine(buffer, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal}))

		// queue piggyback 21 before selecting the fresh context
		if err := conn.shelf.GetMessageStreamer().Push(ctx, &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: 21}); err != nil {
			t.Fatal(err)
		}
		// set queues the security message at this exact position
		if err := conn.SetEndUserSecurityContext(selected); err != nil {
			t.Fatal(err)
		}
		// fetch the streamer installed by set and queue piggyback 22 after the context
		streamer := conn.shelf.GetMessageStreamer()
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: 22}); err != nil {
			t.Fatal(err)
		}
		// request 42 triggers serialization of the context and queued piggybacks
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIFUN, funcType: 42}); err != nil {
			t.Fatal(err)
		}
		if err := streamer.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		// build the expected security bytes separately from the streamer's ordering logic
		securityMessage, err := conn.buildOXSCTXMessage(selected)
		if err != nil {
			t.Fatal(err)
		}
		expectedBuffer := NewArrayDataBuffer(4096)
		marshaller := NewMarshalEngine(expectedBuffer, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
		// the security message consists of a piggyback header followed by its payload
		header := messageHeader{messageType: TTIPFN}
		if err := header.MarshalTo(ctx, marshaller); err != nil {
			t.Fatal(err)
		}
		if err := securityMessage.MarshalTo(ctx, marshaller); err != nil {
			t.Fatal(err)
		}
		securityBytes := expectedBuffer.bytes[:expectedBuffer.currentWritePosition]

		// expect piggyback 21, security context, piggyback 22, request 42
		want := slices.Concat([]byte{byte(TTIPFN), 21}, securityBytes, []byte{byte(TTIPFN), 22}, []byte{byte(TTIFUN), 42})
		// compare only written bytes to catch missing, extra, or reordered messages
		if got := buffer.bytes[:buffer.currentWritePosition]; !slices.Equal(got, want) {
			t.Fatalf("serialized order = %x, want %x", got, want)
		}
	})

	t.Run("retained context precedes all queued piggybacks", func(t *testing.T) {
		// arrange a supported connection and the context to send
		ctx := context.Background()
		selected := common.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: common.NamedEndUser{Username: "user"}}
		conn, _ := newSecurityContextTestConnection(t, true, true, nil)
		// capture serialized messages in memory instead of using a database
		buffer := NewArrayDataBuffer(4096)
		conn.shelf.RegisterMarshaller(NewMarshalEngine(buffer, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal}))

		// send an initial request so the selection becomes retained rather than fresh
		if err := conn.SetEndUserSecurityContext(selected); err != nil {
			t.Fatal(err)
		}
		streamer := conn.shelf.GetMessageStreamer()
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIFUN, funcType: 42}); err != nil {
			t.Fatal(err)
		}
		if err := streamer.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		// discard the first request's bytes while preserving the selected context
		buffer = NewArrayDataBuffer(4096)
		conn.shelf.RegisterMarshaller(NewMarshalEngine(buffer, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal}))

		// queue two distinguishable piggybacks for the next request
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: 21}); err != nil {
			t.Fatal(err)
		}
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: 22}); err != nil {
			t.Fatal(err)
		}
		// request 42 triggers serialization of the context and queued piggybacks
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIFUN, funcType: 42}); err != nil {
			t.Fatal(err)
		}
		if err := streamer.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		// build the expected security bytes separately from the streamer's ordering logic
		securityMessage, err := conn.buildOXSCTXMessage(selected)
		if err != nil {
			t.Fatal(err)
		}
		expectedBuffer := NewArrayDataBuffer(4096)
		marshaller := NewMarshalEngine(expectedBuffer, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
		// the security message consists of a piggyback header followed by its payload
		header := messageHeader{messageType: TTIPFN}
		if err := header.MarshalTo(ctx, marshaller); err != nil {
			t.Fatal(err)
		}
		if err := securityMessage.MarshalTo(ctx, marshaller); err != nil {
			t.Fatal(err)
		}
		securityBytes := expectedBuffer.bytes[:expectedBuffer.currentWritePosition]

		// expect security context, piggyback 21, piggyback 22, request 42
		want := slices.Concat(securityBytes, []byte{byte(TTIPFN), 21}, []byte{byte(TTIPFN), 22}, []byte{byte(TTIFUN), 42})
		// compare only written bytes to catch missing, extra, or reordered messages
		if got := buffer.bytes[:buffer.currentWritePosition]; !slices.Equal(got, want) {
			t.Fatalf("serialized order = %x, want %x", got, want)
		}
	})

	t.Run("provider context precedes all queued piggybacks", func(t *testing.T) {
		// arrange a supported connection and the context to send
		ctx := context.Background()
		selected := common.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: common.NamedEndUser{Username: "user"}}
		// the application provider supplies the context when the request arrives
		provider := &testSecurityContextProvider{selected: selected}
		conn, _ := newSecurityContextTestConnection(t, true, true, provider)
		// capture serialized messages in memory instead of using a database
		buffer := NewArrayDataBuffer(4096)
		conn.shelf.RegisterMarshaller(NewMarshalEngine(buffer, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal}))

		// queue two distinguishable piggybacks before the request triggers context selection
		streamer := conn.shelf.GetMessageStreamer()
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: 21}); err != nil {
			t.Fatal(err)
		}
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIPFN, funcType: 22}); err != nil {
			t.Fatal(err)
		}
		// request 42 triggers serialization of the context and queued piggybacks
		if err := streamer.Push(ctx, &mockMarshalOnlyMessage{msgType: TTIFUN, funcType: 42}); err != nil {
			t.Fatal(err)
		}
		if err := streamer.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		// build the expected security bytes separately from the streamer's ordering logic
		securityMessage, err := conn.buildOXSCTXMessage(selected)
		if err != nil {
			t.Fatal(err)
		}
		expectedBuffer := NewArrayDataBuffer(4096)
		marshaller := NewMarshalEngine(expectedBuffer, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
		// the security message consists of a piggyback header followed by its payload
		header := messageHeader{messageType: TTIPFN}
		if err := header.MarshalTo(ctx, marshaller); err != nil {
			t.Fatal(err)
		}
		if err := securityMessage.MarshalTo(ctx, marshaller); err != nil {
			t.Fatal(err)
		}
		securityBytes := expectedBuffer.bytes[:expectedBuffer.currentWritePosition]

		// expect security context, piggyback 21, piggyback 22, request 42
		want := slices.Concat(securityBytes, []byte{byte(TTIPFN), 21}, []byte{byte(TTIPFN), 22}, []byte{byte(TTIFUN), 42})
		// compare only written bytes to catch missing, extra, or reordered messages
		if got := buffer.bytes[:buffer.currentWritePosition]; !slices.Equal(got, want) {
			t.Fatalf("serialized order = %x, want %x", got, want)
		}
	})
}

// TestSecurityContextRejectsUnsupportedConnections checks that DDS requires server support and TLS.
func TestSecurityContextRejectsUnsupportedConnections(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		tls, supported bool
		want           oracleErrors.ErrorCode
	}{
		{"server does not support dds", true, false, oracleErrors.DeepDataSecurityNotSupported},
		{"connection does not use tls", false, true, oracleErrors.DeepDataSecurityRequiresTLS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// an unavailable feature must not activate the registered provider
			provider := &testSecurityContextProvider{}
			conn, streamer := newSecurityContextTestConnection(t, tc.tls, tc.supported, provider)
			if streamer != nil {
				t.Fatal("unsupported connection installed a security context streamer")
			}
			assertSecurityContextError(t, conn.SetEndUserSecurityContext(common.EndUserSecurityContext{DatabaseAccessToken: "db"}), tc.want)
			assertSecurityContextError(t, conn.ClearEndUserSecurityContext(), tc.want)
			if provider.calls != 0 {
				t.Fatal("unsupported connection called the provider")
			}
		})
	}
}

// TestSecurityContextHashNegotiation checks that hashing requires both the negotiated capability and authentication flag.
func TestSecurityContextHashNegotiation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		capability bool
		value      any
		want       bool
	}{
		{name: "hash capability disabled", value: "3"},
		{name: "authentication flag absent", capability: true},
		{name: "hash flag disabled", capability: true, value: driverCommon.B1Array("2")},
		{name: "hash flag enabled", capability: true, value: "3", want: true},
		{name: "authentication flag invalid", capability: true, value: "bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// negotiate using the server capability and authentication response
			conn := &connection{sessCtx: driverCommon.NewSessionContext(), shelf: newShelf[driverCommon.MessageType](), ns: &mockNetworkSession{tls: true}}
			capabilities := map[string]driverCommon.Capability{kpccapCtbBackportFeature1Xsctx: {IsSet: true}}
			capabilities[kpccapCtbBackportFeature1XsctxHash] = driverCommon.Capability{IsSet: tc.capability}
			conn.shelf.RegisterCapabilities(capabilities)
			if tc.value != nil {
				conn.sessCtx.GetSessionProperties().SetProperty("AUTH_CLIENT_EUSC_FLAG", tc.value)
			}
			if err := conn.initializeSecurityContextSupport(); err != nil {
				t.Fatal(err)
			}
			// reset may clear session properties after the flag is captured
			conn.sessCtx.GetSessionProperties().Reset()
			if conn.securityContextSupport.supportsHash != tc.want {
				t.Fatalf("hash support = %v, want %v", conn.securityContextSupport.supportsHash, tc.want)
			}
		})
	}
}

// TestSecurityContextHashCalculation checks token order, role normalization, and byte lengths.
func TestSecurityContextHashCalculation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		context common.EndUserSecurityContext
		want    string
	}{
		{name: "attributes excluded from hash", context: common.EndUserSecurityContext{DatabaseAccessToken: "db", Attributes: map[string]map[string]any{"APP.CTX": {"department": "sales"}}}, want: "e9wl0WlO+YR4Khb28XEMHGvIO6ehMbUVuvUyvqAh0BE="},
		{name: "database token only", context: common.EndUserSecurityContext{DatabaseAccessToken: "db"}, want: "e9wl0WlO+YR4Khb28XEMHGvIO6ehMbUVuvUyvqAh0BE="},
		{name: "token order and distinct sorted roles", context: common.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "user", DataRoles: []string{"reader", "admin", "admin"}}, want: "6obRaUlghHiYSs8+duqfcTdN0ysH2PcuyW52xppckWM="},
		{name: "role length counts utf8 bytes", context: common.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "u", DataRoles: []string{"é"}}, want: "3Tmlfugsj+PdZWX87yHCe5J+jWr/syJwqgAC2BsvJCg="},
		{name: "roles use utf16 sort order", context: common.EndUserSecurityContext{DatabaseAccessToken: "db", DataRoles: []string{"\ue000", "\U00010000"}}, want: "JrqBb0blF4f1GVJoFJ65yv98cd2eNlUzWmuXYUExnf8="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// compare against known hashes without recalculating the expected values
			roles := slices.Clone(tc.context.DataRoles)
			if got := securityContextHash(tc.context); got != tc.want {
				t.Fatalf("hash = %q, want %q", got, tc.want)
			}
			if !reflect.DeepEqual(roles, tc.context.DataRoles) {
				t.Fatal("hash calculation modified the caller roles")
			}
		})
	}
}

// TestSecurityContextHashInclusion checks that only supported token identities include a hash.
func TestSecurityContextHashInclusion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		supportsHash bool
		selected     common.EndUserSecurityContext
		want         map[string]any
		wantHash     string
	}{
		{
			name: "token identity with hash support", supportsHash: true,
			selected: common.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "user"},
			want:     map[string]any{"ver": "1.0", "database_access_token": "db", "end_user_token": "user"},
			wantHash: "z4Y1PaDXsVRPOJh6kNA0E4D61dwxywOJbuo4BpCXgRc=",
		},
		{
			name:     "token identity without hash support",
			selected: common.EndUserSecurityContext{DatabaseAccessToken: "db", EndUserToken: "user"},
			want:     map[string]any{"ver": "1.0", "database_access_token": "db", "end_user_token": "user"},
		},
		{
			name: "named identity with hash support", supportsHash: true,
			selected: common.EndUserSecurityContext{DatabaseAccessToken: "db", NamedUser: common.NamedEndUser{Username: "user"}},
			want:     map[string]any{"ver": "1.0", "database_access_token": "db", "end_user_name": "user"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, _ := newSecurityContextTestConnection(t, true, true, nil)
			conn.securityContextSupport.supportsHash = tc.supportsHash
			// build the context with the connection's negotiated hash support
			msg, err := conn.buildOXSCTXMessage(tc.selected)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantHash != "" {
				assertHashedContext(t, msg, tc.wantHash, tc.want)
				return
			}
			assertSecurityContextPayload(t, msg, tc.want)
		})
	}
}

/*
 * ==============================
 *       common test setup
 * ==============================
 */

// testSecurityContextProvider records provider calls.
type testSecurityContextProvider struct {
	calls    int
	selected common.EndUserSecurityContext
}

// EndUserSecurityContext records the call and returns the selected security context.
func (p *testSecurityContextProvider) EndUserSecurityContext(context.Context) (common.EndUserSecurityContext, error) {
	p.calls++
	return p.selected, nil
}

// newSecurityContextTestConnection builds a connection with a configurable transport and server capability.
func newSecurityContextTestConnection(t *testing.T, tls, supported bool, provider *testSecurityContextProvider) (*connection, *securityContextStreamer) {
	t.Helper()
	registry := common.NewSafeRegistry[providers.Provider]()
	if provider != nil {
		registry.Register(provider)
	}
	shelf := newShelf[driverCommon.MessageType]()
	shelf.UpdateDriverConfig(config.NewOracleDriverConfig())
	shelf.registerServerTimeZoneDuration(0)
	shelf.registerProviderRegistry(registry)
	shelf.RegisterCapabilities(map[string]driverCommon.Capability{kpccapCtbBackportFeature1Xsctx: {IsSet: supported}})
	shelf.RegisterMessageFactory(NewMessageFactoryForProtocol(MinTTCProtocolVersion, nil))
	shelf.RegisterMarshaller(NewMarshalEngine(NewArrayDataBuffer(4096), driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal}))
	_createAndRegisterMessageStreamer(shelf)
	conn, err := newConnection(context.Background(), shelf, driverCommon.NewSessionContext(), &mockNetworkSession{tls: tls})
	if err != nil {
		t.Fatal(err)
	}
	contextStreamer, _ := shelf.GetMessageStreamer().(*securityContextStreamer)
	return conn, contextStreamer
}

// assertSecurityContextError checks the public driver error code.
func assertSecurityContextError(t *testing.T, err error, code oracleErrors.ErrorCode) {
	t.Helper()
	var sqlErr oracleErrors.SQLError
	if !errors.As(err, &sqlErr) || sqlErr.ErrorCode() != string(code) {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

// assertSecurityContextPayload decodes a context and checks the fields seen by the database.
func assertSecurityContextPayload(t *testing.T, oxsctxMsg *ttiOXSCTX, want map[string]any) {
	t.Helper()
	if oxsctxMsg == nil || len(oxsctxMsg.pairs) != 1 || string(oxsctxMsg.pairs[0].key.value) != "ORCL_XS_AUTHZ_CONTEXT" {
		t.Fatalf("unexpected context message: %#v", oxsctxMsg)
	}
	var document json.JSON
	if err := document.Scan([]byte(oxsctxMsg.pairs[0].binaryValue.value)); err != nil {
		t.Fatal(err)
	}
	got, err := document.GetValue()
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("payload = %#v, error = %v, want %#v", got, err, want)
	}
}

// assertHashedContext checks the hash pair and decodes the accompanying context.
func assertHashedContext(t *testing.T, msg *ttiOXSCTX, hash string, payload map[string]any) {
	t.Helper()
	if msg == nil || len(msg.pairs) != 2 || string(msg.pairs[0].key.value) != "ORCL_XS_AUTH_HASH" || string(msg.pairs[0].textValue.value) != hash || len(msg.pairs[0].binaryValue.value) != 0 {
		t.Fatalf("unexpected hash pair: %#v", msg)
	}
	assertSecurityContextPayload(t, &ttiOXSCTX{pairs: msg.pairs[1:]}, payload)
}
