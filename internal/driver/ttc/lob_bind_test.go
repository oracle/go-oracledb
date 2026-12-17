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
	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

type testLOBBindProvider struct {
	handle internallob.LOBHandle
	err    error
}

func (provider *testLOBBindProvider) LocatorForBind() (internallob.BindToken, error) {
	return internallob.NewBindToken(provider.handle), provider.err
}

// registerLOBBindTestHandle registers a persistent handle for bind validation.
func registerLOBBindTestHandle(t *testing.T, shelf *ttiShelf[driverCommon.MessageType], kind internallob.Kind) *lobHandle {
	t.Helper()
	return registerTestLOBHandle(t, shelf.getLobSession(), kind, nil)
}

// TestLobBindPipeline_CheckNamedValueAcceptsLocator verifies that the connection
// converts typed LOBs and reports invalid inputs during argument checking.
func TestLobBindPipeline_CheckNamedValueAcceptsLocator(t *testing.T) {
	t.Parallel()

	shelf := newTestShelf()
	conn := &connection{shelf: shelf}
	handle := registerLOBBindTestHandle(t, shelf, internallob.BLOB)
	nv := driver.NamedValue{Ordinal: 1, Value: &testLOBBindProvider{handle: handle}}
	if err := conn.CheckNamedValue(&nv); err != nil {
		t.Fatal(err)
	}
	if _, ok := nv.Value.(blobBind); !ok {
		t.Fatalf("checked value = %T, want blobBind", nv.Value)
	}
	if err := conn.CheckNamedValue(&driver.NamedValue{Ordinal: 1, Value: handle}); err != driver.ErrSkip {
		t.Fatalf("CheckNamedValue(bare handle) = %v, want driver.ErrSkip", err)
	}

	providerErr := errors.New("locator unavailable")
	provider := &testLOBBindProvider{err: providerErr}
	nv.Value = provider
	if err := conn.CheckNamedValue(&nv); !errors.Is(err, providerErr) {
		t.Fatalf("CheckNamedValue = %v, want %v", err, providerErr)
	}
	if nv.Value != provider {
		t.Fatal("CheckNamedValue replaced the argument on failure")
	}

	var nilBlob *lob.Blob
	nv.Value = nilBlob
	requireErrorCode(t, conn.CheckNamedValue(&nv), oracleErrors.InvalidLobSource)
}

// TestLobBindPipeline_PrepareTypedLOBLocatorBinds checks that each bind owns
// an unchanged copy of the locator, including the server's CLOB width flag.
func TestLobBindPipeline_PrepareTypedLOBLocatorBinds(t *testing.T) {
	t.Parallel()

	stmt := &Statement{shelf: newTestShelf()}
	session := stmt.shelf.getLobSession()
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
			nv := driver.NamedValue{Name: "value", Ordinal: 1, Value: provider}
			if err := stmt.CheckNamedValue(&nv); err != nil {
				t.Fatal(err)
			}
			if nv.Name != "value" || nv.Ordinal != 1 {
				t.Fatalf("CheckNamedValue changed the placeholder: %+v", nv)
			}

			if got := reflect.TypeOf(nv.Value); got != test.bindType {
				t.Fatalf("prepared bind type = %v, want %v", got, test.bindType)
			}
			snapshot := reflect.ValueOf(nv.Value).Bytes()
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

	shelf := newTestShelf()
	unsupportedNChar := newTestSessionContext()
	unsupportedNChar.SetSessionCharacterSets(al32Utf8CharSet, utf8CharSet)
	shelf.registerLobSession(newLobSession(shelf, unsupportedNChar))
	foreign := registerLOBBindTestHandle(t, newTestShelf(), internallob.BLOB)
	nclob := registerLOBBindTestHandle(t, shelf, internallob.NCLOB)
	testCases := []struct {
		name     string
		handle   internallob.LOBHandle
		wantCode oracleErrors.ErrorCode
	}{
		{name: "foreign session", handle: foreign, wantCode: oracleErrors.InvalidLobSource},
		{name: "unsupported NCLOB character set", handle: nclob, wantCode: oracleErrors.UnsupportedCharacterSet},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := newLOBBind(shelf, &testLOBBindProvider{handle: test.handle})
			requireErrorCode(t, err, test.wantCode)
		})
	}
}

// TestLobBindPipeline_InvalidatesHandlesAcrossCheckouts verifies that a new
// checkout on the same shelf accepts only its own registered locators.
func TestLobBindPipeline_InvalidatesHandlesAcrossCheckouts(t *testing.T) {
	t.Parallel()
	shelf := newTestShelf()
	sessionContext := newTestSessionContext()
	first := &testLOBBindProvider{handle: registerLOBBindTestHandle(t, shelf, internallob.BLOB)}
	released := registerLOBBindTestHandle(t, shelf, internallob.BLOB)

	released.UnregisterLOBHandle()
	_, err := newLOBBind(shelf, &testLOBBindProvider{handle: released})
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
	if _, err := newLOBBind(shelf, first); err != nil {
		t.Fatalf("bind unreleased handle: %v", err)
	}

	shelf.getLobSession().retireForPoolReturn()
	shelf.registerLobSession(newLobSession(shelf, sessionContext))
	next := &testLOBBindProvider{handle: registerLOBBindTestHandle(t, shelf, internallob.BLOB)}
	_, err = newLOBBind(shelf, first)
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
	if _, err := newLOBBind(shelf, next); err != nil {
		t.Fatalf("bind handle on new checkout: %v", err)
	}

	shelf.getLobSession().invalidateSession()
	_, err = newLOBBind(shelf, next)
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
}

// TestLobBindPipeline_CheckNamedValueSkipsOrdinaryValues verifies that ordinary
// arguments still use database/sql conversion without a registered LOB session.
func TestLobBindPipeline_CheckNamedValueSkipsOrdinaryValues(t *testing.T) {
	t.Parallel()

	stmt := &Statement{shelf: newShelf[driverCommon.MessageType]()}
	nv := driver.NamedValue{Ordinal: 1, Value: int64(7)}
	if err := stmt.CheckNamedValue(&nv); err != driver.ErrSkip || nv.Value != int64(7) {
		t.Fatalf("ordinary bind = (%v, %v), want (7, driver.ErrSkip)", nv.Value, err)
	}
}

// TestLobBindPipeline_LocalBindErrorKeepsSession checks that a placeholder
// error leaves the locator valid because no request has been sent.
func TestLobBindPipeline_LocalBindErrorKeepsSession(t *testing.T) {
	t.Parallel()

	shelf := newTestShelf()
	sessionContext := newTestSessionContext()
	provider := &testLOBBindProvider{handle: registerLOBBindTestHandle(t, shelf, internallob.BLOB)}
	arg := driver.NamedValue{Name: "wrong_name", Ordinal: 1, Value: provider}

	exec, err := newStatement(shelf, sessionContext, "INSERT INTO sample (payload) VALUES (:payload)")
	if err != nil {
		t.Fatal(err)
	}
	args := []driver.NamedValue{arg}
	if err := exec.CheckNamedValue(&args[0]); err != nil {
		t.Fatal(err)
	}
	_, err = exec.ExecContext(context.Background(), args)
	requireErrorCode(t, err, oracleErrors.StatementParsingNameNotFound)
	if !shelf.getLobSession().Active() {
		t.Fatal("local exec bind error invalidated the LOB session")
	}

	query, err := newStatement(shelf, sessionContext, "SELECT :payload FROM DUAL")
	if err != nil {
		t.Fatal(err)
	}
	args[0] = arg
	if err := query.CheckNamedValue(&args[0]); err != nil {
		t.Fatal(err)
	}
	_, err = query.QueryContext(context.Background(), args)
	requireErrorCode(t, err, oracleErrors.StatementParsingNameNotFound)
	if !shelf.getLobSession().Active() {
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
			// Model a prepared statement with a cursor from an earlier execution.
			stmt.qualifiedQuery.cursorID = 17
			if err := stmt.CheckNamedValue(&args[0]); err != nil {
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
			if got := handle.IsLive(); got != test.wantValid {
				t.Errorf("handle live = %t, want %t", got, test.wantValid)
			}
			beforeClose := len(streamer.pushed)
			if err := stmt.Close(); err != nil {
				t.Fatal(err)
			}
			if queued := len(streamer.pushed) > beforeClose; test.wantCode != "" && queued != test.wantValid {
				t.Errorf("queued cursor close = %t, want %t", queued, test.wantValid)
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

	previous := newTTIOacClob()
	current := newTTIOacNClob()
	processor := statementProcessor{previousOacs: []driverCommon.Marshallable{previous}}

	if !processor.needToSendOACs([]driverCommon.Marshallable{current}) {
		t.Fatal("needToSendOACs = false, want resend when LOB character-set form changes")
	}
}

// TestLobBindPipeline_RejectsFreedTemporaryLocator verifies that a prepared
// statement rechecks the same temporary LOB on each execution.
func TestLobBindPipeline_RejectsFreedTemporaryLocator(t *testing.T) {
	t.Parallel()

	stmt := &Statement{shelf: newTestShelf()}
	loc := newTestTemporaryLocator(101)
	handle := registerTemporaryLOBForTest(t, stmt.shelf, loc)
	provider := &testLOBBindProvider{handle: handle}
	nv := driver.NamedValue{Ordinal: 1, Value: provider}
	if err := stmt.CheckNamedValue(&nv); err != nil {
		t.Fatalf("bind live temporary locator: %v", err)
	}
	if err := handle.Free(); err != nil {
		t.Fatalf("free temporary locator: %v", err)
	}
	nv.Value = provider
	requireErrorCode(t, stmt.CheckNamedValue(&nv), oracleErrors.LobValueInvalidated)
}
