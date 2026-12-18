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
	"strings"
	"testing"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// TestPasswordAuthenticator_doOAuth_Golden
// 1) Build an oSesskeyRPA by unmarshalling the golden dump.
// 2) Seed the incoming wire with TTIRPA + golden oAuth RPA payload.
// 3) Run _doOAuth to assert marshalling/unmarshalling works end-to-end.
func TestPasswordAuthenticator_doOAuth_Golden(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, login, client string }{
		{"ordinary", "username_test", ""},
		{"proxy", "username_test[HR]", "HR"},
		{"quoted user", `"username_test"[HR]`, "HR"},
		{"quoted client", `username_test["Hr Smith"]`, `"Hr Smith"`},
		{"both quoted", `"username_test"["Hr Smith"]`, `"Hr Smith"`},
		{"literal brackets", `"username_test[HR]"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPasswordAuthenticatorOAuthPacket(t, tc.login, tc.client, "", "")
		})
	}
	for _, tc := range []struct{ name, purity, want string }{
		{"pooled default", "", "2"},
		{"pooled new", "NEW", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPasswordAuthenticatorOAuthPacket(t, "username_test", "", tc.purity, tc.want)
		})
	}
}

// testPasswordAuthenticatorOAuthPacket checks the OAUTH keys for the supplied login and optional proxy client.
func testPasswordAuthenticatorOAuthPacket(t *testing.T, login, proxyClient, purity, wantWirePurity string) {
	t.Helper()
	ctx := context.Background()

	// Build oSesskeyRPA input for _doOAuth from the golden payload.
	osrpaMsg := newOSesskeyRPA()
	rpaBuf := NewArrayDataBuffer(8192)
	if err := rpaBuf.WriteBytesWithContext(ctx, makeOSesskeyRPAPayload()); err != nil {
		t.Fatalf("write oSesskeyRPA payload to temp buffer failed: %v", err)
	}
	rpaEngine := NewMarshalEngine(rpaBuf, driverCommon.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
	unmarshallable, _ := osrpaMsg.(driverCommon.Unmarshallable)
	if err := unmarshallable.UnmarshalFrom(ctx, rpaEngine); err != nil {
		t.Fatalf("UnmarshalFrom(oSesskeyRPA) failed: %v", err)
	}

	// Wire up authenticator shelf for oAuth.
	shelf, _, buf := newAuthTestShelf(1 << 16)

	if wantWirePurity != "" {
		props := &shelf.GetDriverConfig().ConnectionProperties
		props.ServerType = "POOLED"
		props.Drcp.ClassName = "APP"
		props.Drcp.Purity = purity
	}

	// Pre-seed incoming wire with: [TTIWRN][TTIRPA][golden oAuth RPA payload]
	writeAuthWarning(t, ctx, buf, 28002, "ORA-28002: the password will expire within 7 days", 0x05)
	if err := buf.WriteByteWithContext(ctx, byte(TTIRPA)); err != nil {
		t.Fatalf("write TTIRPA header failed: %v", err)
	}
	if err := buf.WriteBytesWithContext(ctx, makeOauthRPAPayload()); err != nil {
		t.Fatalf("write oAuth RPA payload failed: %v", err)
	}

	pa := newPasswordAuthenticator(
		login,
		"username_test",
		0,
		"(DESCRIPTION=(ADDRESS=(HOST=localhost)(PORT=1521)(PROTOCOL=tcp))(CONNECT_DATA=(SERVICE_NAME=freepdb1)))").passwordAuthenticatorCommon
	pa.SetShelf(shelf)
	pa.SetSessionContext(driverCommon.NewSessionContext())
	pa._sessionContext.UpdateSessionProperties(osrpaMsg.(*oSesskeyRPA).connectionValues)
	requestStart := buf.currentWritePosition
	if err := pa._doOAuth(ctx); err != nil {
		sqlError, ok := err.(oracleErrors.SQLError)
		if !ok {
			t.Fatalf("expected error to be SQLError")
		}
		if sqlError.ErrorCode() != string(oracleErrors.AuthenticatorError) {
			t.Fatalf("Expected error %s, but got %s", oracleErrors.AuthenticatorError, sqlError.ErrorCode())
		}
	}

	request := buf.bytes[requestStart:buf.currentWritePosition]
	if len(request) == 0 || request[0] != byte(TTIFUN) {
		t.Fatal("OAUTH request was not emitted")
	}
	packet := parseAuthPacketDump(t, request[1:])
	// Use wire literals so incorrect production constants cannot mask a regression.
	// This fixture does not negotiate O7LMR support or select an edition.
	expectedKeys := map[string]bool{
		"AUTH_PASSWORD":              false,
		"AUTH_SESSKEY":               false,
		"AUTH_TERMINAL":              false,
		"AUTH_CONNECT_STRING":        false,
		"AUTH_PROGRAM_NM":            false,
		"AUTH_MACHINE":               false,
		"AUTH_PID":                   false,
		"AUTH_ACL":                   false,
		"AUTH_CLIENT_CAPABILITIES":   false,
		"AUTH_ALTER_SESSION":         false,
		"SESSION_CLIENT_DRIVER_NAME": false,
		"SESSION_CLIENT_VERSION":     false,
	}
	if proxyClient != "" {
		expectedKeys["PROXY_CLIENT_NAME"] = false
	}
	if wantWirePurity != "" {
		expectedKeys["AUTH_KPPL_CONN_CLASS"] = false
		expectedKeys["AUTH_KPPL_PURITY"] = false
	}
	for _, pair := range packet.keyValues {
		key := string(pair.Key)
		seen, expected := expectedKeys[key]
		if !expected {
			t.Fatalf("OAUTH emitted unexpected key %q", key)
		}
		if seen {
			t.Fatalf("OAUTH emitted duplicate key %q", key)
		}
		expectedKeys[key] = true
		if key == "AUTH_KPPL_CONN_CLASS" && string(pair.Value) != "APP" {
			t.Errorf("DRCP class = %q, want APP", pair.Value)
		}
		if key == "AUTH_KPPL_PURITY" && string(pair.Value) != wantWirePurity {
			t.Errorf("DRCP purity = %q, want %q", pair.Value, wantWirePurity)
		}
		if key == "PROXY_CLIENT_NAME" {
			if string(pair.Value) != proxyClient || pair.Flag != 0 {
				t.Fatalf("proxy key value = %q, flag = %d; want %q, 0", pair.Value, pair.Flag, proxyClient)
			}
		}
	}
	for key, seen := range expectedKeys {
		if !seen {
			t.Errorf("OAUTH omitted expected key %q", key)
		}
	}
}

// TestPasswordAuthenticatorValidatePasswordLength checks passwords at and just above the byte limit.
func TestPasswordAuthenticatorValidatePasswordLength(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		length  int
		wantErr bool
	}{
		{"AtLimit", maxPasswordBytes, false},
		{"OverLimit", maxPasswordBytes + 1, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pa := newPasswordAuthenticator("user", strings.Repeat("a", tc.length), 0, "connect").passwordAuthenticatorCommon
			err := pa.validatePasswordLength()
			if (err != nil) != tc.wantErr {
				t.Fatalf("validatePasswordLength error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
