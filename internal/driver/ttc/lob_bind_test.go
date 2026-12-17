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
	"database/sql/driver"
	"errors"
	"reflect"
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	publiclob "github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

type testLOBBindProvider struct {
	handle internallob.LOBHandle
	err    error
}

func (provider *testLOBBindProvider) LocatorForBind() (internallob.LOBHandle, error) {
	return provider.handle, provider.err
}

// registerLOBBindTestHandle registers a persistent handle for bind validation.
func registerLOBBindTestHandle(t *testing.T, shelf *ttiShelf[driverCommon.MessageType], kind internallob.Kind) *lobHandle {
	t.Helper()
	return registerTestLOBHandle(t, lobSessionFor(shelf, newTestSessionContext()), kind, nil)
}

// TestLobBindPipeline_CheckNamedValueAcceptsLocator verifies database/sql
// preserves typed locator providers and that preparation reports provider errors.
func TestLobBindPipeline_CheckNamedValueAcceptsLocator(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	handle := registerLOBBindTestHandle(t, shelf, internallob.BLOB)
	namedValue := &driver.NamedValue{Ordinal: 1, Value: &testLOBBindProvider{handle: handle}}
	if err := checkNamedValue(namedValue); err != nil {
		t.Fatalf("checkNamedValue(locator provider) returned error: %v", err)
	}
	if _, ok := namedValue.Value.(*testLOBBindProvider); !ok {
		t.Fatalf("checkNamedValue changed locator provider to %T", namedValue.Value)
	}
	if err := checkNamedValue(&driver.NamedValue{Ordinal: 1, Value: handle}); err != driver.ErrSkip {
		t.Fatalf("checkNamedValue(bare handle) = %v, want driver.ErrSkip", err)
	}

	providerErr := errors.New("locator unavailable")
	namedValue = &driver.NamedValue{Ordinal: 1, Value: &testLOBBindProvider{err: providerErr}}
	if err := checkNamedValue(namedValue); err != nil {
		t.Fatalf("checkNamedValue(locator provider error) = %v, want nil until preparation", err)
	}
	if _, err := prepareLOBBinds(shelf, newTestSessionContext(), []driver.NamedValue{*namedValue}); !errors.Is(err, providerErr) {
		t.Fatalf("prepareLOBBinds(locator provider error) = %v, want %v", err, providerErr)
	}

	var nilBlob *publiclob.Blob
	_, err := prepareLOBBinds(shelf, newTestSessionContext(), []driver.NamedValue{{Ordinal: 1, Value: nilBlob}})
	requireErrorCode(t, err, oracleErrors.InvalidLobSource)
}

// TestLobBindPipeline_PrepareTypedLOBLocatorBinds checks that each bind owns
// an unchanged copy of the locator, including the server's CLOB width flag.
func TestLobBindPipeline_PrepareTypedLOBLocatorBinds(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	sessionContext := newTestSessionContext()
	session := lobSessionFor(shelf, sessionContext)
	tests := []struct {
		name      string
		kind      internallob.Kind
		bindType  reflect.Type
		temporary *locator
		flags     byte
	}{
		{name: "BLOB", kind: internallob.BLOB, bindType: reflect.TypeFor[blobBind]()},
		{
			name: "persistent CLOB with width flag clear", kind: internallob.CLOB,
			bindType: reflect.TypeFor[clobBind](), flags: kolblReadOnlyFlag,
		},
		{
			name: "persistent CLOB with width flag set", kind: internallob.CLOB,
			bindType: reflect.TypeFor[clobBind](), flags: kolblReadOnlyFlag | kolblVaryingWidthFlag,
		},
		{
			name: "temporary CLOB with width flag clear", kind: internallob.CLOB,
			bindType: reflect.TypeFor[clobBind](), temporary: newTestTemporaryLocator(1),
		},
		{
			name: "temporary CLOB with width flag set", kind: internallob.CLOB,
			bindType: reflect.TypeFor[clobBind](), temporary: newTestTemporaryLocator(2), flags: kolblVaryingWidthFlag,
		},
		{name: "persistent NCLOB", kind: internallob.NCLOB, bindType: reflect.TypeFor[nclobBind]()},
		{
			name: "temporary NCLOB", kind: internallob.NCLOB,
			bindType: reflect.TypeFor[nclobBind](), temporary: newTestTemporaryLocator(3),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handle := registerTestLOBHandle(t, session, test.kind, test.temporary)
			locator := handle.locator.locatorBytes
			locator[koll3FlagOffset] = test.flags
			want := bytes.Clone(locator)
			provider := &testLOBBindProvider{handle: handle}
			args := []driver.NamedValue{{Name: "value", Ordinal: 1, Value: provider}}
			prepared, err := prepareLOBBinds(shelf, sessionContext, args)
			if err != nil {
				t.Fatalf("prepareLOBBinds returned error: %v", err)
			}
			if args[0].Value != provider || prepared[0].Name != args[0].Name || prepared[0].Ordinal != args[0].Ordinal {
				t.Fatalf("original argument or placeholder changed: args = %v, prepared = %v", args, prepared)
			}

			bind := prepared[0].Value
			if got := reflect.TypeOf(bind); got != test.bindType {
				t.Fatalf("prepared bind type = %v, want %v", got, test.bindType)
			}
			snapshot := reflect.ValueOf(bind).Bytes()
			if !bytes.Equal(snapshot, want) {
				t.Fatalf("bound locator = % X, want % X", snapshot, want)
			}
			if &snapshot[0] == &locator[0] {
				t.Fatal("prepared bind shares the handle's locator bytes")
			}
			if !bytes.Equal(handle.locator.locatorBytes, want) {
				t.Fatal("bind preparation changed the handle's locator")
			}
		})
	}
}

// TestLobBindPipeline_RejectsInvalidLocatorMetadata checks session ownership
// and the NCLOB character set before encoding.
func TestLobBindPipeline_RejectsInvalidLocatorMetadata(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	sessionContext := newTestSessionContext()
	foreign := registerLOBBindTestHandle(t, newShelf[driverCommon.MessageType](), internallob.BLOB)
	nclob := registerLOBBindTestHandle(t, shelf, internallob.NCLOB)
	unsupportedNChar := newTestSessionContext()
	unsupportedNChar.SetSessionCharacterSets(al32Utf8CharSet, utf8CharSet)
	testCases := []struct {
		name     string
		handle   internallob.LOBHandle
		session  *driverCommon.SessionContext
		wantCode oracleErrors.ErrorCode
	}{
		{name: "foreign session", handle: foreign, session: sessionContext, wantCode: oracleErrors.InvalidLobSource},
		{name: "unsupported NCLOB character set", handle: nclob, session: unsupportedNChar, wantCode: oracleErrors.UnsupportedCharacterSet},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := newLOBBind(shelf, test.session, test.handle)
			requireErrorCode(t, err, test.wantCode)
		})
	}
}

// TestLobBindPipeline_InvalidatesHandlesAcrossCheckouts verifies that a new
// checkout on the same shelf accepts only its own registered locators.
func TestLobBindPipeline_InvalidatesHandlesAcrossCheckouts(t *testing.T) {
	t.Parallel()
	shelf := newShelf[driverCommon.MessageType]()
	sessionContext := newTestSessionContext()
	first := registerLOBBindTestHandle(t, shelf, internallob.BLOB)
	released := registerLOBBindTestHandle(t, shelf, internallob.BLOB)

	released.UnregisterLOBHandle()
	_, err := newLOBBind(shelf, sessionContext, released)
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
	if _, err := newLOBBind(shelf, sessionContext, first); err != nil {
		t.Fatalf("bind unreleased handle: %v", err)
	}

	shelf.lobState.endCheckout()
	next := registerLOBBindTestHandle(t, shelf, internallob.BLOB)
	_, err = newLOBBind(shelf, sessionContext, first)
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
	if _, err := newLOBBind(shelf, sessionContext, next); err != nil {
		t.Fatalf("bind handle on new checkout: %v", err)
	}

	shelf.lobState.markInvalid()
	_, err = newLOBBind(shelf, sessionContext, next)
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
}

// TestLobBindPipeline_PrepareLOBLocatorBindsSkipsOrdinaryValues verifies
// ordinary statements keep their original argument slice and need no work.
func TestLobBindPipeline_PrepareLOBLocatorBindsSkipsOrdinaryValues(t *testing.T) {
	t.Parallel()

	args := []driver.NamedValue{{Ordinal: 1, Value: int64(7)}}
	prepared, err := prepareLOBBinds(newShelf[driverCommon.MessageType](), newTestSessionContext(), args)
	if err != nil || &prepared[0] != &args[0] {
		t.Fatalf("ordinary bind preparation = (%v, %v), want original args", prepared, err)
	}
}

// TestLobBindPipeline_LocalBindErrorKeepsSession checks that a placeholder
// error leaves the locator valid because no request has been sent.
func TestLobBindPipeline_LocalBindErrorKeepsSession(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	sessionContext := newTestSessionContext()
	provider := &testLOBBindProvider{handle: registerLOBBindTestHandle(t, shelf, internallob.BLOB)}
	args := []driver.NamedValue{{Name: "wrong_name", Ordinal: 1, Value: provider}}

	exec, err := newStatement(shelf, sessionContext, "INSERT INTO sample (payload) VALUES (:payload)")
	if err != nil {
		t.Fatal(err)
	}
	_, err = exec.ExecContext(context.Background(), args)
	requireErrorCode(t, err, oracleErrors.StatementParsingNameNotFound)
	if shelf.lobState.isInvalid() {
		t.Fatal("local exec bind error invalidated the LOB session")
	}

	query, err := newStatement(shelf, sessionContext, "SELECT :payload FROM DUAL")
	if err != nil {
		t.Fatal(err)
	}
	_, err = query.QueryContext(context.Background(), args)
	requireErrorCode(t, err, oracleErrors.StatementParsingNameNotFound)
	if shelf.lobState.isInvalid() {
		t.Fatal("local query bind error invalidated the LOB session")
	}
}

// TestLobBindPipeline_HandleLOBBindError checks the connection and
// locator after a statement returns. A complete Oracle response can still
// report a fatal error. A failed pull leaves the exchange incomplete.
func TestLobBindPipeline_HandleLOBBindError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		kind       internallob.Kind
		query      bool
		serverCode driverCommon.UB4
		pullErr    error
		wantCode   oracleErrors.ErrorCode
		wantValid  bool
	}{
		{name: "successful execution", kind: internallob.BLOB, wantValid: true},
		{
			name: "ordinary SQL error", kind: internallob.CLOB,
			serverCode: 1, wantCode: "ORA-00001", wantValid: true,
		},
		{
			name: "fatal ExecContext response", kind: internallob.BLOB,
			serverCode: 3113, wantCode: oracleErrors.ConnectionLost,
		},
		{
			name: "fatal QueryContext response", kind: internallob.NCLOB, query: true,
			serverCode: 3113, wantCode: oracleErrors.ConnectionLost,
		},
		{
			name: "transport failure", kind: internallob.NCLOB,
			pullErr: errors.New("EOF"), wantCode: oracleErrors.RunExecError,
		},
		{
			name: "failed pull wrapping an Oracle error", kind: internallob.BLOB,
			pullErr: common.NewOracleError("ORA-00001", nil), wantCode: oracleErrors.RunExecError,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			shelf, _, _ := newExecTestShelf(8192)
			streamer := &fakeStreamer{pullErr: test.pullErr}
			if test.pullErr == nil {
				streamer.events = []driverCommon.Message[driverCommon.MessageType]{&tTIoer{oerrcd2: test.serverCode}}
			}
			shelf.RegisterMessageStreamer(streamer)
			sessionContext := newTestSessionContext()
			conn := newTestConnection(shelf, sessionContext, &mockNetworkSession{})
			handle := registerLOBBindTestHandle(t, shelf, test.kind)
			args := []driver.NamedValue{{Ordinal: 1, Value: &testLOBBindProvider{handle: handle}}}

			sql := "INSERT INTO sample (payload) VALUES (:1)"
			if test.query {
				sql = "SELECT :1 FROM DUAL"
			}
			stmt, err := newStatement(shelf, sessionContext, sql)
			if err != nil {
				t.Fatal(err)
			}
			if test.query {
				_, err = stmt.QueryContext(t.Context(), args)
			} else {
				_, err = stmt.ExecContext(t.Context(), args)
			}
			if test.wantCode != "" {
				requireErrorCode(t, err, test.wantCode)
			} else if err != nil {
				t.Fatal(err)
			}
			if got := conn.isValid(); got != test.wantValid {
				t.Errorf("connection valid = %t, want %t", got, test.wantValid)
			}
			if got := handle.HandleLive(); got != test.wantValid {
				t.Errorf("handle live = %t, want %t", got, test.wantValid)
			}
		})
	}
}

// TestLobBindPipeline_UsesBindCodecRegistry verifies that the encoder reuses
// the locator snapshot and each bind gets its own Oracle descriptor.
func TestLobBindPipeline_UsesBindCodecRegistry(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	registerTestCodecs(shelf, 20)
	processor := statementProcessor{shelf: shelf}
	locator := driverCommon.B1Array("locator")
	tests := []struct {
		name        string
		value       driver.Value
		dataType    DtyType
		charsetForm driverCommon.UB1
		charsetID   driverCommon.UB2
	}{
		{name: "BLOB", value: blobBind(locator), dataType: DtyBlob},
		{name: "CLOB", value: clobBind(locator), dataType: DtyClob, charsetForm: FormChar, charsetID: al32Utf8CharSet},
		{name: "NCLOB", value: nclobBind(locator), dataType: DtyClob, charsetForm: FormNChar, charsetID: al16Utf16CharSet},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, metadata, oacs, err := prepareBindDataForTest(&processor, []driver.Value{test.value})
			if err != nil {
				t.Fatalf("prepare LOB bind: %v", err)
			}
			payload := rows[0][0]
			if len(payload) != len(locator) || &payload[0] != &locator[0] {
				t.Fatal("bind encoder did not reuse the locator snapshot")
			}
			encoder, err := shelf.GetCodecFactory().getEncoderForGoType(metadata[0])
			if err != nil {
				t.Fatalf("get LOB encoder: %v", err)
			}

			buffer, marshaller := newMarshalEngine(driverCommon.BIG_ENDIAN, B4, Native, 128)
			if err := encoder.wrapColumn(context.Background(), marshaller, payload); err != nil {
				t.Fatalf("wrap LOB locator: %v", err)
			}
			wire := buffer.bytes[:buffer.currentWritePosition]
			// The UB4 locator length precedes the short CLR length and bytes.
			length := byte(len(locator))
			want := append([]byte{0, 0, 0, length, length}, locator...)
			if !bytes.Equal(wire, want) {
				t.Fatalf("LOB locator wire bytes = %v, want %v", wire, want)
			}

			oac := oacs[0].(*tTIoac)
			if DtyType(oac.dataType) != test.dataType || oac.characterSetForm != test.charsetForm || oac.characterSetID != test.charsetID {
				t.Fatalf("LOB bind OAC = %+v, want type=%v form=%d charset=%d", oac, test.dataType, test.charsetForm, test.charsetID)
			}
		})
	}
}

// TestLobBindPipeline_ResendsOACWhenLOBCharsetChanges checks a prepared
// statement resends bind metadata when a CLOB bind changes to an NCLOB bind.
func TestLobBindPipeline_ResendsOACWhenLOBCharsetChanges(t *testing.T) {
	t.Parallel()

	previous := newTTIOacClobBind()
	current := newTTIOacNClobBind()
	processor := statementProcessor{previousOacs: []driverCommon.Marshallable{previous}}

	if !processor.needToSendOACs([]driverCommon.Marshallable{current}) {
		t.Fatal("needToSendOACs = false, want resend when LOB character-set form changes")
	}
}

// TestLobBindPipeline_RejectsFreedTemporaryLocator verifies that a temporary
// handle obtained before Free cannot be bound after it is released.
func TestLobBindPipeline_RejectsFreedTemporaryLocator(t *testing.T) {
	t.Parallel()

	shelf := newShelf[driverCommon.MessageType]()
	loc := newTestTemporaryLocator(101)
	handle := registerTemporaryLOBForTest(t, shelf, loc)
	if err := handle.Free(); err != nil {
		t.Fatalf("free temporary locator: %v", err)
	}
	_, err := newLOBBind(shelf, newTestSessionContext(), handle)
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
}
