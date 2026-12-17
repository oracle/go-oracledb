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
	"io"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleconfig "github.com/oracle/go-oracledb/v26/oracle/config"
	"github.com/oracle/go-oracledb/v26/oracle/datatype/json"
	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// persistentTestLobLocator returns a locator with a complete ID and no temporary flags.
func persistentTestLobLocator() common.B1Array {
	locator := make(common.B1Array, kolbLobIDOffset+kolbLobIDLength)
	for index := 0; index < kolbLobIDLength; index++ {
		locator[kolbLobIDOffset+index] = byte(index + 1)
	}
	return locator
}

// TestRowsResult_StatementOwnership checks that the cursor closes once, after
// both the statement and its last result have been closed.
func TestRowsResult_StatementOwnership(t *testing.T) {
	t.Parallel()

	t.Run("direct query", func(t *testing.T) {
		shelf, _, buf := newExecTestShelf(8192)
		registerTestCodecs(shelf, 20)
		seedPreparedSelectResponse(t, t.Context(), buf)
		conn := newTestConnection(shelf, newTestSessionContext(), &mockNetworkSession{})
		rows, err := conn.QueryContext(t.Context(), "SELECT 1 FROM DUAL", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(shelf.GetStatements()) != 1 {
			t.Fatal("direct query released its statement before Rows.Close")
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if len(shelf.GetStatements()) != 0 {
			t.Fatal("direct query retained its statement after Rows.Close")
		}
	})

	for _, order := range []string{"rows first", "statement first"} {
		t.Run(order, func(t *testing.T) {
			rows := newTTCRows([]columnContext{{DataType: DtyBlob}})
			rows.shelf = newTestShelf()
			wire := &fakeStreamer{}
			rows.shelf.RegisterMessageFactory(NewMessageFactoryForProtocol(24, nil))
			rows.shelf.RegisterMessageStreamer(wire)
			rows.rowData = [][]columnPayload{{{data: common.B1Array("ab"), lob: &lobColumnContext{
				LobLocator: persistentTestLobLocator(), TotalLobLength: 2,
			}}}}
			rows.numOfRows = 1
			stmt := &Statement{shelf: rows.shelf, qualifiedQuery: &qualifiedSQLStatement{cursorID: 17}}
			stmt.shelf.AddStatement(stmt)
			rows.attachStatement(t.Context(), stmt)
			if order == "statement first" {
				other := newTTCRows(nil)
				other.attachStatement(t.Context(), stmt)
				if err := stmt.Close(); err != nil {
					t.Fatal(err)
				}
				if err := other.Close(); err != nil {
					t.Fatal(err)
				}
			}
			dest := make([]driver.Value, 1)
			if err := rows.Next(dest); err != nil {
				t.Fatal(err)
			}
			if data, err := io.ReadAll(internallob.UnwrapRowValue(dest[0])); err != nil || string(data) != "ab" {
				t.Fatalf("read buffered LOB = (%q, %v)", data, err)
			}
			if order == "rows first" {
				if err := rows.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if len(wire.pushed) != 0 || len(stmt.shelf.GetStatements()) != 1 {
				t.Fatal("cursor released too early")
			}
			for range 2 {
				if err := stmt.Close(); err != nil {
					t.Fatal(err)
				}
				if err := rows.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if len(wire.pushed) != 1 || len(stmt.shelf.GetStatements()) != 0 {
				t.Fatalf("queued %d messages, want one close and no registered statement", len(wire.pushed))
			}
			if ids := wire.pushed[0].(*tTIOcca).cursorIDs; len(ids) != 1 || ids[0] != 17 {
				t.Fatalf("closed cursors = %v, want [17]", ids)
			}
		})
	}

	t.Run("deferred cursor close fails", func(t *testing.T) {
		shelf := newTestShelf()
		shelf.RegisterMessageFactory(NewMessageFactoryForProtocol(24, nil))
		pushErr := errors.New("cursor close failed")
		shelf.RegisterMessageStreamer(&fakeStreamer{pushErr: pushErr})
		conn := newTestConnection(shelf, newTestSessionContext(), &mockNetworkSession{})
		stmt := &Statement{shelf: shelf, qualifiedQuery: &qualifiedSQLStatement{cursorID: 17}}
		shelf.AddStatement(stmt)
		rows := newTTCRows(nil)
		rows.attachStatement(t.Context(), stmt)
		if err := stmt.Close(); err != nil {
			t.Fatal(err)
		}
		err := rows.Close()
		requireErrorCode(t, err, oracleErrors.StatementCloseFailed)
		if !errors.Is(err, pushErr) || conn.isValid() || len(shelf.GetStatements()) != 0 {
			t.Fatalf("failed close left the statement or connection usable, err = %v", err)
		}
	})
}

// TestRowsResult_LocatorValueSurvivesRowsNext verifies an unread locator
// remains usable while Rows advances to another row.
func TestRowsResult_LocatorValueSurvivesRowsNext(t *testing.T) {
	t.Parallel()
	rows := newTTCRows([]columnContext{{DataType: DtyBlob}})
	rows.shelf = newTestShelf()
	_, streamer := newTestStreamedLobSession(t, rows)
	appendTestLobResponse(streamer, []byte("rst"), 3, nil)
	rows.rowData = [][]columnPayload{
		{{data: common.B1Array("fi"), lob: &lobColumnContext{LocatorByteLength: 4, TotalLobLength: 5, LobLocator: persistentTestLobLocator()}}},
		{{data: common.B1Array("second"), lob: &lobColumnContext{LocatorByteLength: 4, TotalLobLength: 6, LobLocator: persistentTestLobLocator()}}},
	}
	rows.numOfRows = len(rows.rowData)
	destination := make([]driver.Value, 1)
	if err := rows.Next(destination); err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	first := internallob.UnwrapRowValue(destination[0])
	if first == nil {
		t.Fatalf("missing LOB source for %T", destination[0])
	}
	if err := rows.Next(destination); err != nil {
		t.Fatalf("Next with unread locator = %v", err)
	}
	if len(streamer.pushed) != 0 {
		t.Fatalf("advancing Rows sent %d locator requests, want none", len(streamer.pushed))
	}
	payload, err := io.ReadAll(first)
	if err != nil {
		t.Fatalf("ReadAll after Rows.Next returned error: %v", err)
	}
	if string(payload) != "first" {
		t.Fatalf("payload = %q, want first", payload)
	}
	if len(streamer.pushed) != 1 {
		t.Fatalf("locator refill count = %d, want 1", len(streamer.pushed))
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
}

// TestRowsResult_LOBScanDestinations checks that a non-NULL column has no
// exported methods and still supplies the complete value to Bytes or Text.
// All three prefixes are fully prefetched, so Scan needs no locator read.
func TestRowsResult_LOBScanDestinations(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		dtype    DtyType
		prefix   common.B1Array
		metadata lobColumnContext
		want     string
	}{
		{name: "BLOB bytes", dtype: DtyBlob, prefix: common.B1Array{0, 255},
			metadata: lobColumnContext{TotalLobLength: 2}, want: "\x00\xff"},
		{name: "CLOB database text", dtype: DtyClob, prefix: common.B1Array("é🙂"),
			metadata: lobColumnContext{TotalLobLength: 3, CharsetForm: FormChar}, want: "é🙂"},
		{name: "NCLOB surrogate pair", dtype: DtyClob, prefix: common.B1Array{0xD8, 0x3D, 0xDE, 0x42},
			metadata: lobColumnContext{TotalLobLength: 2, CharsetForm: FormNChar}, want: "🙂"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows := newLobTestRows()
			defer rows.Close()
			_, streamer := newTestStreamedLobSession(t, rows)
			rows.columnContexts = []columnContext{{DataType: test.dtype}}
			test.metadata.LobLocator = persistentTestLobLocator()
			rows.rowData = [][]columnPayload{{{data: test.prefix, lob: &test.metadata}}}
			rows.numOfRows = 1
			dest := make([]driver.Value, 1)
			if err := rows.Next(dest); err != nil {
				t.Fatal(err)
			}
			if typ := reflect.TypeOf(dest[0]); typ == nil || typ.NumMethod() != 0 {
				t.Fatalf("expected an opaque LOB row value, got %v", typ)
			}
			var got string
			if test.dtype == DtyBlob {
				var data lob.Bytes
				if err := data.Scan(dest[0]); err != nil {
					t.Fatal(err)
				}
				got = string(data)
			} else {
				var text lob.Text
				if err := text.Scan(dest[0]); err != nil {
					t.Fatal(err)
				}
				got = string(text)
			}
			if got != test.want || len(streamer.pushed) != 0 {
				t.Fatalf("Scan returned %q with %d requests, want %q with none", got, len(streamer.pushed), test.want)
			}
		})
	}
}

// TestRowsResult_TemporaryOwnership exercises a real SELECT response loop
// with two buffered occurrences of the same ID. Each occurrence must protect
// the server value before Next and release it exactly once after use.
func TestRowsResult_TemporaryOwnership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		dtype        DtyType
		form         common.UB1
		kind         internallob.Kind
		abstract     bool
		invalidFirst bool
	}{
		{name: "temporary BLOB", dtype: DtyBlob, kind: internallob.BLOB},
		{name: "uninitialized first locator still cleans up the second", dtype: DtyBlob, kind: internallob.BLOB, invalidFirst: true},
		{name: "abstract CLOB", dtype: DtyClob, form: FormChar, kind: internallob.CLOB, abstract: true},
		{name: "temporary NCLOB", dtype: DtyClob, form: FormNChar, kind: internallob.NCLOB},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newLobTestRows()
			session, wire := newTestStreamedLobSession(t, fixture)
			loc := newTestTemporaryLocator(21)
			if test.abstract {
				loc.locatorBytes[koll4FlagOffset] &^= kolblTemporaryFlagByte
				loc.locatorBytes[koll1FlagOffset] |= kolblAbstractLocatorFlag
			}
			metadata := &lobColumnContext{LobLocator: loc.locatorBytes, CharsetForm: test.form, TotalLobLength: 1}
			rxd := &tTIrxd{row: []columnPayload{{lob: metadata}}}
			replies := []common.Message[common.MessageType]{rxd, rxd, &mockOer{}}
			if test.invalidFirst {
				invalid := newTestTemporaryLocator(11)
				invalid.locatorBytes[koll2FlagOffset] &^= kolblInitializedFlag
				replies[0] = &tTIrxd{row: []columnPayload{{lob: &lobColumnContext{LobLocator: invalid.locatorBytes}}}}
			}
			wire.pullHook = func(context.Context, ...common.MessageType) (common.Message[common.MessageType], error) {
				next := replies[0]
				replies = replies[1:]
				return next, nil
			}
			exec := newStatementExecutorSelect()
			exec.SetShelf(fixture.shelf)
			exec.SetSessionContext(newTestSessionContext())
			exec.resultMetadata.replace([]columnContext{{DataType: test.dtype}})
			bind := &tTIrxd{bindValues: []encodedBindValue{{metadata: bindValueMetadata{goType: reflect.TypeFor[blobBind]()}}}}
			state, _, err := exec.runQuery(t.Context(), []common.Message[common.MessageType]{newOexfen(), bind})
			if test.invalidFirst {
				requireErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
				if !session.Active() || len(session.pendingFrees) != 1 || len(session.cleanup) != 0 {
					t.Fatal("a rejected result must clean up valid locators and leave the session usable")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wire.pullHook = nil
			rows := state.rows
			defer rows.Close()
			dest := make([]driver.Value, 1)
			take := func() internallob.LOBHandle {
				t.Helper()
				if err := rows.Next(dest); err != nil {
					t.Fatal(err)
				}
				source := internallob.UnwrapRowValue(dest[0])
				value, err := source.TakeLocator(test.kind, session)
				if err != nil || !value.Handle.IsTemporary() {
					t.Fatalf("take temporary locator: %v", err)
				}
				return value.Handle
			}
			// Two independent owners share the ID. Transferring one reuses
			// its read-only row bytes and keeps the same cleanup registration.
			if len(session.cleanup) != 2 || len(session.temporary) != 1 {
				t.Fatal("expected two locators for one temporary LOB")
			}
			buffered := rows.rowData[0][0].lob
			owner := rows.temporaryLOBs[buffered]
			if &owner.locator.locatorBytes[0] != &buffered.LobLocator[0] {
				t.Fatal("retention copied the buffered locator")
			}
			first := take()
			if first != owner || &owner.locator.locatorBytes[0] != &buffered.LobLocator[0] {
				t.Fatal("transfer replaced the owner or copied the locator")
			}
			if err := first.Free(); err != nil || session.hasPendingFrees() {
				t.Fatalf("first Free = %v, unread second row must keep the LOB live", err)
			}
			second := take()
			if err := rows.Close(); err != nil || !second.IsLive() {
				t.Fatalf("Rows.Close = %v, transferred handle must stay live", err)
			}
			data := []byte("x")
			if test.kind == internallob.NCLOB {
				data = []byte{0, 'x'}
			}
			appendTestLobResponse(wire, data, 1, nil)
			got, units, err := second.Read(t.Context(), 1, 1)
			if err != nil || units != 1 || string(got) != "x" {
				t.Fatalf("second read = (%q, %d, %v)", got, units, err)
			}
			if err := second.Free(); err != nil || len(session.pendingFrees) != 1 || len(session.cleanup) != 0 {
				t.Fatalf("last Free = %v, want exactly one pending free and no cleanup entries", err)
			}
		})
	}
}

// TestRowsResult_ImplicitLOBCleanup verifies that discarded results release
// shared LOBs without fetching or closing the cursors that contain them.
func TestRowsResult_ImplicitLOBCleanup(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		exec         bool
		scalar       bool
		invalidFirst bool
		serverCode   common.UB4
		wantCode     oracleErrors.ErrorCode
	}{
		{name: "query shares a LOB across two cursors"},
		{name: "exec releases both LOB owners", exec: true},
		{name: "exec leaves scalar cursors alone", exec: true, scalar: true},
		{name: "server error leaves scalar cursors alone", scalar: true, serverCode: 1, wantCode: "ORA-00001"},
		{name: "server error after prefetch", serverCode: 1, wantCode: "ORA-00001"},
		{name: "query releases valid locator after invalid one", invalidFirst: true, wantCode: oracleErrors.InvalidLOBBuffer},
		{name: "exec reports invalid locator and releases the valid one", exec: true, invalidFirst: true, wantCode: oracleErrors.InvalidLOBBuffer},
		{name: "server error takes precedence over locator error", exec: true, invalidFirst: true, serverCode: 1, wantCode: "ORA-00001"},
	} {
		t.Run(test.name, func(t *testing.T) {
			shelf := newTestShelf()
			shelf.RegisterMessageFactory(NewMessageFactoryForProtocol(24, nil))
			session := shelf.getLobSession()
			loc := newTestTemporaryLocator(31)
			cursors := make([]*ttcRowsRefCursor, 2)
			for i := range cursors {
				dtype := DtyType(DtyChr)
				payload := columnPayload{data: []byte("value")}
				if !test.scalar {
					dtype = DtyBlob
					data := loc.snapshot()
					if i == 0 && test.invalidFirst {
						data[koll2FlagOffset] &^= kolblInitializedFlag
					}
					payload = columnPayload{lob: &lobColumnContext{LobLocator: data, TotalLobLength: 1}}
				}
				cursor := newRefCursorRows(common.SB4(i+1), []columnContext{{DataType: dtype}})
				cursor.rowData = [][]columnPayload{{payload}}
				cursor.numOfRows = 1
				cursor.fetched = true
				cursors[i] = cursor
			}
			stream := &fakeStreamer{events: []common.Message[common.MessageType]{
				&tTIimplres{rows: cursors}, &tTIoer{oerrcd2: test.serverCode},
			}}
			shelf.RegisterMessageStreamer(stream)
			stmt, err := newStatement(shelf, newTestSessionContext(), "BEGIN NULL; END;")
			if err != nil {
				t.Fatal(err)
			}
			if test.exec {
				_, err = stmt.ExecContext(t.Context(), nil)
			} else {
				var rows driver.Rows
				rows, err = stmt.QueryContext(t.Context(), nil)
				if err == nil {
					if err := stmt.Close(); err != nil {
						t.Fatal(err)
					}
					if len(session.cleanup) != 2 || len(session.pendingFrees) != 0 {
						t.Fatal("both implicit cursors must retain the LOB until Rows.Close")
					}
					err = rows.Close()
					if len(shelf.GetStatements()) != 0 {
						t.Fatal("implicit results retained the closed statement")
					}
				} else if rows != nil {
					t.Fatal("failed query returned non-nil rows")
				}
			}
			if test.wantCode != "" {
				requireErrorCode(t, err, test.wantCode)
			} else if err != nil {
				t.Fatal(err)
			}
			if !session.Active() || len(session.cleanup) != 0 {
				t.Fatal("expected no remaining LOB owners and a usable session")
			}
			// Only an explicit Rows.Close should queue cursor closes.
			wantClosed := !test.exec && test.wantCode == ""
			for _, cursor := range cursors {
				if cursor.closed != wantClosed || shelf.hasRefCursor(cursor) == wantClosed {
					t.Fatalf("cursor closed = %t, registered = %t, want closed = %t", cursor.closed, shelf.hasRefCursor(cursor), wantClosed)
				}
			}
			if !wantClosed && len(stream.pushed) != 1 {
				t.Fatalf("sent %d messages, want only the PL/SQL execution", len(stream.pushed))
			}
			if test.scalar {
				if len(session.pendingFrees) != 0 {
					t.Fatal("scalar results queued a LOB free")
				}
				return
			}
			if len(session.pendingFrees) != 1 || !bytes.Equal(session.pendingFrees[0].freeLocator, loc.locatorBytes) {
				t.Fatalf("queued %d frees, want one for the shared locator", len(session.pendingFrees))
			}
		})
	}
}

// TestRowsResult_TemporaryCleanup covers rows that never transfer ownership.
// A failed scan leaves its owner available. Materialization consumes it, and
// Rows.Close releases unread columns and skipped rows without fetching data.
func TestRowsResult_TemporaryCleanup(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		scan   bool
		reject bool
	}{
		{name: "close before Next"},
		{name: "failed transfer", reject: true},
		{name: "materialize first column", scan: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := newLobTestRows()
			session, wire := newTestStreamedLobSession(t, rows)
			rows.columnContexts = []columnContext{{DataType: DtyBlob}, {DataType: DtyBlob}}
			row := make([]columnPayload, 2)
			for i := range row {
				row[i] = columnPayload{data: common.B1Array("x"), lob: &lobColumnContext{
					LobLocator: newTestTemporaryLocator(byte(i)).locatorBytes, TotalLobLength: 1,
				}}
			}
			// Cleanup must clear access flags without modifying buffered bytes.
			open := newLocator(row[0].lob.LobLocator, 1)
			closed := open.snapshot()
			open.markOpen(lobOpenModeReadWrite)
			original := open.snapshot()

			// The skipped row repeats both IDs. Only its first locator needs
			// an independent server free. The quasi value is released locally.
			skippedValue, quasi := newTestTemporaryLocator(0), newTestTemporaryLocator(1)
			skippedValue.locatorBytes[koll1FlagOffset] |= kolblValueBasedLocatorFlag
			quasi.locatorBytes[kolbVersionOffset+1] = quasiLocatorVersion
			quasi.locatorBytes[koll1FlagOffset] |= kolblValueBasedLocatorFlag
			skipped := []columnPayload{
				{lob: &lobColumnContext{LobLocator: skippedValue.locatorBytes, TotalLobLength: 100}},
				{lob: &lobColumnContext{LobLocator: quasi.locatorBytes, TotalLobLength: 1}, data: common.B1Array("q")},
			}
			rows.rowData, rows.numOfRows = [][]columnPayload{row, skipped}, 2
			if err := rows.retainTemporaryLOBs(); err != nil {
				t.Fatal(err)
			}
			if test.scan || test.reject {
				dest := make([]driver.Value, 2)
				if err := rows.Next(dest); err != nil {
					t.Fatal(err)
				}
				if test.reject {
					_, err := internallob.UnwrapRowValue(dest[0]).TakeLocator(internallob.BLOB, &lobSession{})
					requireErrorCode(t, err, oracleErrors.InvalidLobSource)
					if session.hasPendingFrees() {
						t.Fatal("rejected transfer released the row's locator")
					}
				} else {
					var value lob.Bytes
					if err := value.Scan(dest[0]); err != nil || string(value) != "x" || len(session.pendingFrees) != 1 {
						t.Fatalf("Scan = (%q, %v), want one released locator", value, err)
					}
				}
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			if len(session.cleanup) != 0 || len(wire.pushed) != 0 {
				t.Fatal("Rows.Close must release all owners without reading skipped rows")
			}
			session.retireForPoolReturn()
			if !bytes.Equal(row[0].lob.LobLocator, original) {
				t.Fatal("temporary cleanup changed the buffered locator")
			}
			want := map[string]bool{
				string(closed):                    true,
				string(row[1].lob.LobLocator):     true,
				string(skippedValue.locatorBytes): true,
			}
			for _, entry := range session.pendingFrees {
				key := string(entry.freeLocator)
				if !want[key] {
					t.Fatalf("unexpected or repeated free for % X", entry.freeLocator)
				}
				delete(want, key)
			}
			if len(want) != 0 {
				t.Fatalf("missing %d server frees", len(want))
			}
		})
	}
}

// TestRowsResult_ValueLOB verifies that a typed scan owns the complete value
// after Rows.Close. Only a partially prefetched value needs a locator read.
func TestRowsResult_ValueLOB(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		flags      byte
		quasi      bool
		prefix     string
		tail       string
		wantFrees  int
		incomplete bool
		temporary  bool
	}{
		{name: "value without temporary flags", flags: kolblValueBasedLocatorFlag, prefix: "a", tail: "bc"},
		{name: "abstract value", flags: kolblValueBasedLocatorFlag | kolblAbstractLocatorFlag, prefix: "a", tail: "bc", wantFrees: 1},
		{name: "temporary value without prefetch", flags: kolblValueBasedLocatorFlag, temporary: true, tail: "abc", wantFrees: 1},
		{name: "quasi value without temporary flags", flags: kolblValueBasedLocatorFlag, quasi: true, prefix: "abc"},
		{name: "fully prefetched quasi value", flags: kolblValueBasedLocatorFlag | kolblAbstractLocatorFlag, quasi: true, prefix: "abc"},
		{name: "read-only quasi without VBL", quasi: true, prefix: "abc"},
		{name: "truncated quasi data", quasi: true, prefix: "a", incomplete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := newLobTestRows()
			defer rows.Close()
			session, wire := newTestStreamedLobSession(t, rows)
			loc := newTestTemporaryLocator(14).locatorBytes
			if !test.temporary {
				loc[koll4FlagOffset] = 0
			}
			loc[koll1FlagOffset] = test.flags
			if test.quasi {
				loc[kolbVersionOffset+1] = quasiLocatorVersion
				if test.flags == 0 {
					loc[koll3FlagOffset] = kolblReadOnlyFlag
				}
			}
			rows.columnContexts = []columnContext{{DataType: DtyBlob}}
			rows.rowData = [][]columnPayload{{{
				data: common.B1Array(test.prefix),
				lob:  &lobColumnContext{LobLocator: loc, TotalLobLength: 3, PrefetchChunkSize: 8192},
			}}}
			rows.numOfRows = 1
			if err := rows.retainTemporaryLOBs(); err != nil {
				t.Fatal(err)
			}
			dest := make([]driver.Value, 1)
			err := rows.Next(dest)
			if test.incomplete {
				requireErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
				if err := rows.Close(); err != nil || len(session.cleanup) != 0 || session.hasPendingFrees() || len(wire.pushed) != 0 {
					t.Fatalf("incomplete quasi data must release locally, Close = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			wantReads := 0
			if test.tail != "" {
				appendTestLobResponse(wire, []byte(test.tail), common.UB8(len(test.tail)), nil)
				wantReads = 1
			}
			value, err := internallob.UnwrapRowValue(dest[0]).TakeLocator(internallob.BLOB, session)
			if err != nil {
				t.Fatal(err)
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			if !value.Handle.IsTemporary() || !value.Handle.IsLive() || string(value.Pending) != "abc" || value.Offset != 4 {
				t.Fatalf("incomplete transfer after Rows.Close, pending = %q, offset = %d", value.Pending, value.Offset)
			}
			if size, err := value.Handle.Length(t.Context()); err != nil || size != 3 {
				t.Fatalf("Length = (%d, %v)", size, err)
			}
			if chunk, err := value.Handle.ChunkSize(t.Context()); err != nil || chunk != 8192 {
				t.Fatalf("ChunkSize = (%d, %v)", chunk, err)
			}
			// Oracle checks whether a value locator is still valid at execution.
			// Only a quasi locator requires more than the locator bytes.
			bind, err := newLOBBind(rows.shelf, &testLOBBindProvider{handle: value.Handle})
			if test.quasi {
				requireErrorCode(t, err, oracleErrors.UnsupportedLobOperation)
			} else if got, ok := bind.(blobBind); err != nil || !ok || !bytes.Equal(got, loc) {
				t.Fatalf("value bind = (% X, %v), want original locator % X", got, err, loc)
			}
			if err := value.Handle.Free(); err != nil {
				t.Fatal(err)
			}
			if len(wire.pushed) != wantReads || len(session.pendingFrees) != test.wantFrees || len(session.cleanup) != 0 {
				t.Fatalf("got %d reads, %d pending frees and %d cleanup entries", len(wire.pushed), len(session.pendingFrees), len(session.cleanup))
			}
		})
	}
}

// TestRowsResult_DecodeRejectsInvalidLobSource verifies a non-NULL payload
// cannot be decoded without its locator.
func TestRowsResult_DecodeRejectsInvalidLobSource(t *testing.T) {
	t.Parallel()
	rows := newLobTestRows()
	rows.columnContexts = []columnContext{{DataType: DtyBlob}}
	rows.rowData = [][]columnPayload{{{
		data: common.B1Array("pref"),
		lob:  &lobColumnContext{LocatorByteLength: 8, TotalLobLength: 8},
	}}}
	rows.numOfRows = 1
	requireErrorCode(t, rows.Next(make([]driver.Value, 1)), oracleErrors.InvalidLobSource)
}

// TestRowsResult_RejectPartialLobRow verifies that a decoding failure
// invalidates only the LOBs already decoded for this row. Later destination
// slots may still contain valid values from a previous call to Next.
func TestRowsResult_RejectPartialLobRow(t *testing.T) {
	t.Parallel()
	rows := newLobTestRows()
	rows.columnContexts = []columnContext{{DataType: DtyBlob}, {DataType: DtyBlob}}
	valid := columnPayload{data: common.B1Array("ab"), lob: &lobColumnContext{
		TotalLobLength: 2, LobLocator: persistentTestLobLocator(),
	}}
	rows.rowData = [][]columnPayload{{valid, valid.clone()}, {valid.clone(), {data: common.B1Array("bad")}}}
	rows.numOfRows = len(rows.rowData)
	dest := make([]driver.Value, 2)
	if err := rows.Next(dest); err != nil {
		t.Fatal(err)
	}
	previous := internallob.UnwrapRowValue(dest[1])
	requireErrorCode(t, rows.Next(dest), oracleErrors.InvalidLobSource)
	failed := internallob.UnwrapRowValue(dest[0]).(*streamedLob)
	_, err := failed.Read(make([]byte, 1))
	requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
	if failed.pending != nil || failed.locator != nil {
		t.Fatal("partial row retained its LOB data")
	}
	data, err := io.ReadAll(previous)
	if err != nil || string(data) != "ab" {
		t.Fatalf("previous row LOB = (%q, %v), want (ab, nil)", data, err)
	}
}

// TestRowsResult_DecodeNullAndEmptyLobs distinguishes SQL NULL from empty
// non-NULL BLOB, CLOB, and NCLOB locator values.
func TestRowsResult_DecodeNullAndEmptyLobs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		dtype    DtyType
		metadata *lobColumnContext
		wantNull bool
		wantKind internallob.Kind
	}{
		{
			name:     "protocol NULL",
			dtype:    DtyBlob,
			metadata: &lobColumnContext{},
			wantNull: true,
		},
		{
			name:     "protocol NULL CLOB",
			dtype:    DtyClob,
			metadata: &lobColumnContext{},
			wantNull: true,
		},
		{
			name:  "empty BLOB",
			dtype: DtyBlob,
			metadata: &lobColumnContext{
				LocatorByteLength: 4,
				LobLocator:        persistentTestLobLocator(),
			},
			wantKind: internallob.BLOB,
		},
		{
			name:  "empty CLOB",
			dtype: DtyClob,
			metadata: &lobColumnContext{
				LocatorByteLength: 4,
				LobLocator:        persistentTestLobLocator(),
			},
			wantKind: internallob.CLOB,
		},
		{
			name:  "empty NCLOB",
			dtype: DtyClob,
			metadata: &lobColumnContext{
				CharsetForm:       FormNChar,
				LocatorByteLength: 4,
				LobLocator:        persistentTestLobLocator(),
			},
			wantKind: internallob.NCLOB,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rows := newTTCRows([]columnContext{{DataType: tc.dtype}})
			rows.shelf = newTestShelf()
			_, streamer := newTestStreamedLobSession(t, rows)
			rows.rowData = [][]columnPayload{{{lob: tc.metadata}}}
			rows.numOfRows = 1
			destination := make([]driver.Value, 1)
			if err := rows.Next(destination); err != nil {
				t.Fatalf("Next returned error: %v", err)
			}
			if tc.wantNull {
				if destination[0] != nil {
					t.Fatalf("decoded NULL = %#v, want nil", destination[0])
				}
			} else {
				value := internallob.UnwrapRowValue(destination[0])
				if value == nil {
					t.Fatalf("missing LOB source for %T", destination[0])
				}
				if got, _ := value.KindAndLength(); got != tc.wantKind {
					t.Fatalf("LOB kind = %v, want %v", got, tc.wantKind)
				}
				if n, err := value.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
					t.Fatalf("empty LOB Read = (%d, %v), want (0, io.EOF)", n, err)
				}
			}
			if len(streamer.pushed) != 0 {
				t.Fatalf("empty or NULL LOB sent %d TTC requests, want none", len(streamer.pushed))
			}
		})
	}
}

// TestRowsResult_CloseClearsBufferedRowsAndInvalidatesLob verifies closing
// Rows releases its buffered result data and invalidates a decoded locator.
func TestRowsResult_CloseClearsBufferedRowsAndInvalidatesLob(t *testing.T) {
	t.Parallel()
	rows := newTTCRows([]columnContext{{DataType: DtyBlob}})
	rows.shelf = newTestShelf()
	_, streamer := newTestStreamedLobSession(t, rows)
	locator := persistentTestLobLocator()
	rows.rowData = [][]columnPayload{{{data: common.B1Array("pay"), lob: &lobColumnContext{
		LocatorByteLength: 4,
		TotalLobLength:    7,
		LobLocator:        locator,
	}}}}
	rows.numOfRows = len(rows.rowData)
	destination := make([]driver.Value, 1)
	if err := rows.Next(destination); err != nil {
		t.Fatalf("Next returned error: %v", err)
	}
	source := internallob.UnwrapRowValue(destination[0])
	if source == nil {
		t.Fatalf("missing LOB source for %T", destination[0])
	}

	if err := rows.Close(); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
	if rows.rowData != nil {
		t.Fatal("Close retained buffered row data")
	}
	if _, err := source.Read(make([]byte, 1)); err == nil {
		t.Fatal("LOB Read succeeded after Rows.Close")
	} else {
		requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
	}
	if len(streamer.pushed) != 0 {
		t.Fatalf("read after Rows.Close sent %d TTC requests, want none", len(streamer.pushed))
	}
}

// TestRowsResult_QueryContext verifies locator reads survive statement execution
// and stop when the caller cancels the query, including on later implicit results.
func TestRowsResult_QueryContext(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		wrap func(*ttcRows) driver.Rows
	}{
		{"SELECT", func(rows *ttcRows) driver.Rows { return rows }},
		{"REF CURSOR", func(rows *ttcRows) driver.Rows { return newRefCursorResultRows(rows, 0) }},
		{"second implicit result", func(rows *ttcRows) driver.Rows {
			return &ttcRowsRefCursorImplicitFetch{implicitRows: []*ttcRowsRefCursor{
				newRefCursorResultRows(newTTCRows(nil), 0), newRefCursorResultRows(rows, 0),
			}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := newTTCRows([]columnContext{{DataType: DtyBlob}})
			base.shelf = newTestShelf()
			base.rowData = [][]columnPayload{{{data: common.B1Array("ab"), lob: &lobColumnContext{
				LobLocator: persistentTestLobLocator(), TotalLobLength: 2,
			}}}}
			base.numOfRows = len(base.rowData)
			stmt := &Statement{
				shelf: base.shelf,
				queryStatementExecutor: queryContextFunc(func(context.Context, *qualifiedSQLStatement, []driver.NamedValue) (driver.Rows, error) {
					return test.wrap(base), nil
				}),
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			rows, err := stmt.QueryContext(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if results, ok := rows.(driver.RowsNextResultSet); ok {
				if err := results.NextResultSet(); err != nil {
					t.Fatal(err)
				}
			}
			dest := make([]driver.Value, 1)
			if err := rows.Next(dest); err != nil {
				t.Fatal(err)
			}
			stream := internallob.UnwrapRowValue(dest[0])
			var buf [1]byte
			if n, err := stream.Read(buf[:]); n != 1 || err != nil || buf[0] != 'a' {
				t.Fatalf("read after QueryContext = (%d, %v, %q), want (1, nil, a)", n, err, buf)
			}
			cancel()
			_, err = stream.Read(buf[:])
			requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
			if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
				t.Fatalf("Next after cancellation = %v, want context.Canceled", err)
			}
		})
	}
}

// Test_defaultNumericValue verifies numeric defaults for NULL values across
// integer, floating-point sentinel, and arbitrary precision NUMBER columns.
func Test_defaultNumericValue(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		scale int8
		want  any
	}{
		{name: "integer scale -> int64 zero", scale: 0, want: int64(0)},
		{name: "float sentinel -> float64 zero", scale: NumberScaleFloatSentinel, want: float64(0)},
		{name: "other scale -> decimal string", scale: 5, want: "0"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := defaultNumericValue(tc.scale)
			if !ok {
				t.Fatalf("defaultNumericValue returned ok=false for scale %d", tc.scale)
			}
			if !valuesEqual(got, tc.want) {
				t.Fatalf("default numeric value mismatch for scale %d: got %#v (%T), want %#v (%T)", tc.scale, got, got, tc.want, tc.want)
			}
		})
	}
}

// Test_defaultValueForNull exercises the mapping of TTC data types to default
// Go driver values when strict null handling is disabled.
func Test_defaultValueForNull(t *testing.T) {
	t.Parallel()

	zeroTime := time.Time{}
	cases := []struct {
		name  string
		dtype DtyType
		scale int8
		want  any
	}{
		{name: "NUMBER scale 0 -> int64 zero", dtype: DtyNum, scale: 0, want: int64(0)},
		{name: "NUMBER float sentinel -> float64 zero", dtype: DtyNum, scale: NumberScaleFloatSentinel, want: float64(0)},
		{name: "NUMBER default -> string zero", dtype: DtyNum, scale: 3, want: "0"},
		{name: "VARCHAR2 -> empty string", dtype: DtyVCS, want: ""},
		{name: "RAW -> empty byte slice", dtype: DtyBin, want: common.B1Array{}},
		{name: "BOOLEAN -> false", dtype: DtyBol, want: false},
		{name: "DATE -> zero time", dtype: DtyDat, want: zeroTime},
		{name: "TIMESTAMP WITH TZ -> zero time", dtype: DtyTtz, want: zeroTime},
		{name: "INTERVAL YEAR TO MONTH -> 00-00", dtype: DtyIym, want: "00-00"},
		{name: "INTERVAL DAY TO SECOND -> 00 00:00:00.0", dtype: DtyIds, want: "00 00:00:00.0"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := _defaultValueForNull(tc.dtype, tc.scale)
			if !ok {
				t.Fatalf("_defaultValueForNull returned ok=false for dtype=%d scale=%d", tc.dtype, tc.scale)
			}
			if !valuesEqual(got, tc.want) {
				t.Fatalf("NULL default mismatch for dtype=%d scale=%d: got %#v (%T), want %#v (%T)", tc.dtype, tc.scale, got, got, tc.want, tc.want)
			}
		})
	}
}

// Test_defaultValueForNullUnknown verifies that unrecognised TTC datatypes do not provide defaults.
func Test_defaultValueForNullUnknown(t *testing.T) {
	t.Parallel()

	if got, ok := _defaultValueForNull(DtyType(0x7FFF), 0); ok || got != nil {
		t.Fatalf("expected unknown type to return (nil, false), got (%#v, %v)", got, ok)
	}
}

// Test_ttcRows_handleNullStrict validates that strict null handling returns nil values.
func Test_ttcRows_handleNullStrict(t *testing.T) {
	t.Parallel()

	rows := buildTestTTCRows(true, DtyNum, 0, nil)

	val := rows.handleNull(0, DtyNum, 0)
	if val != nil {
		t.Fatalf("strict null handling should return nil, got %#v (%T)", val, val)
	}

	rows = buildTestTTCRows(true, DtyVCS, 0, new(true))
	val = rows.handleNull(0, DtyVCS, 0)
	if val != nil {
		t.Fatalf("strict null handling should return nil when property is true, got %#v (%T)", val, val)
	}
}

// Test_ttcRows_handleNullDefaulting validates that disabling strict null handling surfaces type-specific defaults.
func Test_ttcRows_handleNullDefaulting(t *testing.T) {
	t.Parallel()

	strict := false
	cases := []struct {
		name  string
		dtype DtyType
		scale int8
		want  any
	}{
		{name: "NUMBER int64 default", dtype: DtyNum, scale: 0, want: int64(0)},
		{name: "NUMBER float default", dtype: DtyNum, scale: NumberScaleFloatSentinel, want: float64(0)},
		{name: "VARCHAR2 default", dtype: DtyVCS, want: ""},
		{name: "RAW default", dtype: DtyBin, want: common.B1Array{}},
		{name: "BOOLEAN default", dtype: DtyBol, want: false},
		{name: "TIMESTAMP default", dtype: DtyStamp, want: time.Time{}},
		{name: "INTERVAL YM default", dtype: DtyIym, want: "00-00"},
		{name: "INTERVAL DS default", dtype: DtyIds, want: "00 00:00:00.0"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rows := buildTestTTCRows(true, tc.dtype, tc.scale, &strict)

			val := rows.handleNull(0, tc.dtype, tc.scale)
			if !valuesEqual(val, tc.want) {
				t.Fatalf("defaulted value mismatch: got %#v (%T), want %#v (%T)", val, val, tc.want, tc.want)
			}
		})
	}
}

// TestTTCRowsImplementsColumnTypeInterfaces verifies that ttcRows satisfies
// the optional database/sql Rows column metadata interfaces.
func TestTTCRowsImplementsColumnTypeInterfaces(t *testing.T) {
	t.Parallel()
	var rows any = (*ttcRows)(nil)

	if _, ok := rows.(driver.RowsColumnTypeDatabaseTypeName); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeDatabaseTypeName")
	}
	if _, ok := rows.(driver.RowsColumnTypeLength); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeLength")
	}
	if _, ok := rows.(driver.RowsColumnTypeNullable); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeNullable")
	}
	if _, ok := rows.(driver.RowsColumnTypePrecisionScale); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypePrecisionScale")
	}
	if _, ok := rows.(driver.RowsColumnTypeScanType); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeScanType")
	}
}

// TestTTCRowsColumnTypeLength checks the byte limit and availability reported
// for bounded, unbounded, and fixed-width columns. The NUMBER(20) case guards
// against exposing the TTC buffer size as a SQL column length.
func TestTTCRowsColumnTypeLength(t *testing.T) {
	cases := []struct {
		name   string
		column columnContext
		want   int64
		ok     bool
	}{
		{"VARCHAR2", columnContext{DataType: DtyChr, Length: 100}, 100, true},
		{"NVARCHAR2", columnContext{DataType: DtyChr, CharsetForm: 2, Length: 80}, 80, true},
		{"RAW", columnContext{DataType: DtyBin, Length: 16}, 16, true},
		{"UROWID", columnContext{DataType: DtyBuri, Length: 4000}, 4000, true},
		{"missing length", columnContext{DataType: DtyChr}, 0, false},
		{"NUMBER(20)", columnContext{DataType: DtyNum, Length: 22, Precision: 20}, 0, false},
		{"CHAR", columnContext{DataType: DtyAfc, Length: 10}, 0, false},
		{"DATE", columnContext{DataType: DtyDat, Length: 7}, 0, false},
		{"ROWID", columnContext{DataType: DtyRdd, Length: 10}, 0, false},
		{"LONG RAW", columnContext{DataType: DtyLbi}, math.MaxInt64, true},
		{"CLOB", columnContext{DataType: DtyClob, Length: 112}, math.MaxInt64, true},
		{"JSON", columnContext{DataType: DtyJSON}, math.MaxInt64, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := ttcRows{columnContexts: []columnContext{tc.column}}
			if got, ok := rows.ColumnTypeLength(0); got != tc.want || ok != tc.ok {
				t.Errorf("ColumnTypeLength() = (%d, %t), want (%d, %t)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// buildTestTTCRows constructs a minimal ttcRows populated with the supplied metadata.
func buildTestTTCRows(nullable bool, dtype DtyType, scale int8, strictNull *bool) *ttcRows {
	shelf := newShelf[common.MessageType]()
	if strictNull != nil {
		props := oracleconfig.OracleDriverConfig{}
		props.DriverProperties.StrictNullValueHandling = *strictNull
		shelf.Shelf.UpdateDriverConfig(&props)
	}

	rows := &ttcRows{
		columnContexts: []columnContext{
			{
				Index:    0,
				Name:     common.StringToB1Array("col0"),
				DataType: int16(dtype),
				Scale:    scale,
				Nullable: nullable,
			},
		},
	}
	rows.SetShelf(shelf)
	return rows
}

// valuesEqual compares two driver.Value instances with special handling for slices and times.
func valuesEqual(got, want any) bool {
	switch w := want.(type) {
	case common.B1Array:
		switch gv := got.(type) {
		case common.B1Array:
			return bytes.Equal(gv, w)
		case []byte:
			return bytes.Equal(gv, []byte(w))
		default:
			return false
		}
	case []byte:
		gv, ok := got.([]byte)
		return ok && bytes.Equal(gv, w)
	case time.Time:
		gv, ok := got.(time.Time)
		if !ok {
			return false
		}
		return gv.Equal(w)
	default:
		return reflect.DeepEqual(got, want)
	}
}

// TestTTCRowsColumnTypeScanType verifies scan type mappings for all supported column types.
func TestTTCRowsColumnTypeScanType(t *testing.T) {
	cases := []struct {
		name  string
		dtype DtyType
		scale int8
		want  reflect.Type
	}{
		{name: "NUMBER as INT", dtype: DtyNum, scale: 0, want: reflect.TypeFor[int64]()},
		{name: "NUMBER as FLOAT", dtype: DtyNum, scale: NumberScaleFloatSentinel, want: reflect.TypeFor[float64]()},
		{name: "NUMBER as STRING", dtype: DtyNum, scale: 1, want: reflect.TypeFor[string]()},

		{name: "VARCHAR", dtype: DtyChr, want: reflect.TypeFor[string]()},
		{name: "CHAR", dtype: DtyAfc, want: reflect.TypeFor[string]()},

		{name: "BOOLEAN", dtype: DtyBol, want: reflect.TypeFor[bool]()},

		{name: "BINARY_FLOAT", dtype: DtyIbFloat, want: reflect.TypeFor[float64]()},
		{name: "BINARY_DOUBLE", dtype: DtyIbDouble, want: reflect.TypeFor[float64]()},

		{name: "INTERVAL YEAR TO MONTH", dtype: DtyIym, want: reflect.TypeFor[string]()},
		{name: "extended INTERVAL YEAR TO MONTH", dtype: DtyEiym, want: reflect.TypeFor[string]()},
		{name: "INTERVAL DAY TO SECOND", dtype: DtyIds, want: reflect.TypeFor[string]()},
		{name: "extended INTERVAL DAY TO SECOND", dtype: DtyEids, want: reflect.TypeFor[string]()},

		{name: "DATE", dtype: DtyDat, want: reflect.TypeFor[time.Time]()},
		{name: "extended DATE", dtype: DtyEdate, want: reflect.TypeFor[time.Time]()},

		{name: "TIMESTAMP", dtype: DtyStamp, want: reflect.TypeFor[time.Time]()},
		{name: "extended TIMESTAMP", dtype: DtyEstamp, want: reflect.TypeFor[time.Time]()},
		{name: "TIMESTAMP WITH TIME ZONE", dtype: DtyStz, want: reflect.TypeFor[time.Time]()},
		{name: "extended TIMESTAMP WITH TIME ZONE", dtype: DtyEstz, want: reflect.TypeFor[time.Time]()},
		{name: "TIMESTAMP WITH LOCAL TIME ZONE", dtype: DtySitz, want: reflect.TypeFor[time.Time]()},
		{name: "extended TIMESTAMP WITH LOCAL TIME ZONE", dtype: DtyEsitz, want: reflect.TypeFor[time.Time]()},

		{name: "RAW", dtype: DtyBin, want: reflect.TypeFor[[]byte]()},
		{name: "VECTOR", dtype: DtyVec, want: reflect.TypeFor[any]()},

		{name: "CLOB", dtype: DtyClob, want: reflect.TypeFor[any]()},
		{name: "BLOB", dtype: DtyBlob, want: reflect.TypeFor[any]()},

		{name: "JSON", dtype: DtyJSON, want: reflect.TypeFor[json.JSON]()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := buildTestTTCRows(true, tc.dtype, tc.scale, nil)
			rows.shelf.RegisterCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))

			if got := rows.ColumnTypeScanType(0); got != tc.want {
				t.Fatalf("ColumnTypeScanType() = %v (%s), want %v (%s)",
					got, got.Kind(), tc.want, tc.want.Kind())
			}
		})
	}
}
