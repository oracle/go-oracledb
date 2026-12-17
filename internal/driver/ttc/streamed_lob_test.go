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
	"io"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// newLobTestRows gives a stream an open result with negotiated character sets.
func newLobTestRows() *ttcRows {
	rows := newTTCRows(nil)
	rows.shelf = newTestShelf()
	rows.setContext(context.Background())
	return rows
}

// newTestStreamedLobSession uses the real LOB executors with scripted TTC replies.
func newTestStreamedLobSession(t *testing.T, rows *ttcRows) (*lobSession, *fakeStreamer) {
	t.Helper()
	fixture, _, _ := newLobTestShelf(8192)
	if rows.shelf == nil {
		t.Fatal("missing TTC shelf for the LOB query")
	}
	rows.shelf.RegisterMessageFactory(fixture.GetMessageFactory())
	streamer := &fakeStreamer{
		preHooks:  make(map[driverCommon.MessageType]StreamerPreUnmarshallCallback),
		postHooks: make(map[driverCommon.MessageType]StreamerPostUnmarshallCallback),
	}
	rows.shelf.RegisterMessageStreamer(streamer)
	return rows.shelf.getLobSession(), streamer
}

// newTestStreamedLob builds a non-NULL column from its wire prefix.
// BLOBs contain raw bytes, CLOBs use AL32UTF8 and NCLOBs use AL16UTF16.
func newTestStreamedLob(t *testing.T, kind internallob.Kind, length driverCommon.UB8, prefix []byte) (*streamedLob, *fakeStreamer) {
	t.Helper()
	rows := newLobTestRows()
	_, streamer := newTestStreamedLobSession(t, rows)
	var dtype DtyType = DtyBlob
	metadata := lobColumnContext{TotalLobLength: length, LobLocator: newTestLocator(false)}
	switch kind {
	case internallob.CLOB:
		dtype, metadata.CharsetForm = DtyClob, FormChar
	case internallob.NCLOB:
		dtype, metadata.CharsetForm = DtyClob, FormNChar
	}
	stream, err := newStreamedLob(rows, dtype, prefix, &metadata)
	if err != nil {
		t.Fatalf("create %v stream: %v", kind, err)
	}
	return stream, streamer
}

// appendTestLobResponse queues the payload, Oracle unit count and terminal status
// for one locator request.
func appendTestLobResponse(streamer *fakeStreamer, payload []byte, units driverCommon.UB8, terminalErr error) {
	if payload != nil {
		streamer.events = append(streamer.events, newTTIlobd())
		streamer.lobdPayloads = append(streamer.lobdPayloads, payload)
	}
	streamer.events = append(streamer.events, newTTILobRPA(), &mockOer{err: terminalErr})
	streamer.lobRpaAmounts = append(streamer.lobRpaAmounts, units)
}

// TestStreamedLob_PrefetchedValues verifies that a complete prefix can be
// read through EOF without a locator request. KindAndLength must still report
// the original column length after all buffered bytes have been consumed.
func TestStreamedLob_PrefetchedValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		kind   internallob.Kind
		prefix []byte
		length driverCommon.UB8
		want   string
	}{
		{name: "empty BLOB with a locator", kind: internallob.BLOB},
		{name: "BLOB preserves binary bytes", kind: internallob.BLOB, prefix: []byte{0, 0xff}, length: 2, want: "\x00\xff"},
		{name: "CLOB counts the emoji as two units", kind: internallob.CLOB, prefix: []byte("A🙂"), length: 3, want: "A🙂"},
		{name: "NCLOB decodes a surrogate pair", kind: internallob.NCLOB, prefix: []byte{0xD8, 0x3D, 0xDE, 0x42}, length: 2, want: "🙂"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, test.kind, test.length, test.prefix)
			got, err := io.ReadAll(stream)
			if err != nil || string(got) != test.want {
				t.Fatalf("ReadAll = (%q, %v), want (%q, nil)", got, err, test.want)
			}
			kind, length := stream.KindAndLength()
			if kind != test.kind || length != uint64(test.length) {
				t.Fatalf("KindAndLength = (%v, %d), want (%v, %d)", kind, length, test.kind, test.length)
			}
			if stream.pending != nil || len(wire.pushed) != 0 {
				t.Fatal("fully prefetched stream retained data or sent a TTC request")
			}
		})
	}
}

// TestStreamedLob_RejectsInvalidSource checks that an unsupported locator,
// malformed text or inconsistent length never yields a usable stream.
func TestStreamedLob_RejectsInvalidSource(t *testing.T) {
	t.Parallel()
	persistent := newTestLocator(false)
	abstract := newTestLocator(false)
	abstract[koll1FlagOffset] = kolblAbstractLocatorFlag
	tests := []struct {
		name    string
		dtype   DtyType
		form    driverCommon.UB1
		locator driverCommon.B1Array
		prefix  []byte
		length  driverCommon.UB8
		want    oracleErrors.ErrorCode
	}{
		{name: "non-LOB column", dtype: DtyNum, locator: persistent, want: oracleErrors.InvalidLobSource},
		{name: "unowned temporary locator", dtype: DtyBlob, locator: newTestTemporaryLocator(1).locatorBytes, want: oracleErrors.InvalidLobSource},
		{name: "unowned abstract locator", dtype: DtyBlob, locator: abstract, want: oracleErrors.InvalidLobSource},
		{
			name: "BLOB prefix exceeds byte length", dtype: DtyBlob, locator: persistent,
			prefix: []byte("ab"), length: 1, want: oracleErrors.InvalidLOBBuffer,
		},
		{
			name: "invalid UTF-8 in CLOB", dtype: DtyClob, form: FormChar, locator: persistent,
			prefix: []byte{0xff}, length: 1, want: oracleErrors.InvalidLOBBuffer,
		},
		{
			name: "CLOB prefix exceeds UTF-16 length", dtype: DtyClob, form: FormChar, locator: persistent,
			prefix: []byte("🙂"), length: 1, want: oracleErrors.InvalidLOBBuffer,
		},
		{
			name: "NCLOB prefix exceeds UTF-16 length", dtype: DtyClob, form: FormNChar, locator: persistent,
			prefix: []byte{0xD8, 0x3D, 0xDE, 0x42}, length: 1, want: oracleErrors.InvalidLOBBuffer,
		},
		{
			name: "NCLOB ends with an unmatched high surrogate", dtype: DtyClob, form: FormNChar, locator: persistent,
			prefix: []byte{0xD8, 0x3D}, length: 1, want: oracleErrors.InvalidLOBBuffer,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, err := newStreamedLob(newLobTestRows(), test.dtype, test.prefix, &lobColumnContext{
				CharsetForm: test.form, LobLocator: test.locator, TotalLobLength: test.length,
			})
			requireErrorCode(t, err, test.want)
			if stream != nil {
				t.Fatal("invalid column returned a stream")
			}
		})
	}
}

// TestStreamedLob_ReadRefill verifies that Read drains the prefix before
// requesting the remaining bytes or UTF-16 units. A one-byte destination
// exercises partial reads from both the prefix and the decoded refill.
func TestStreamedLob_ReadRefill(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		kind         internallob.Kind
		prefix, tail []byte
		length       driverCommon.UB8
		wantOffset   driverCommon.UB8
		wantAmount   driverCommon.UB8
		want         string
	}{
		{
			name: "BLOB starts with a locator read", kind: internallob.BLOB,
			tail: []byte("abcd"), length: 4, wantOffset: 1, wantAmount: 4, want: "abcd",
		},
		{
			name: "BLOB continues after two bytes", kind: internallob.BLOB,
			prefix: []byte("ab"), tail: []byte("cdef"), length: 6, wantOffset: 3, wantAmount: 4, want: "abcdef",
		},
		{
			name: "CLOB offset counts UTF-16 units", kind: internallob.CLOB,
			prefix: []byte("A🙂"), tail: []byte("🙂"), length: 5, wantOffset: 4, wantAmount: 2, want: "A🙂🙂",
		},
		{
			name: "NCLOB continues after a complete pair", kind: internallob.NCLOB,
			prefix: []byte{0xD8, 0x3D, 0xDE, 0x42}, tail: []byte{0, 'z'}, length: 3, wantOffset: 3, wantAmount: 1, want: "🙂z",
		},
		{
			name: "NCLOB joins a pair split by prefetch", kind: internallob.NCLOB,
			prefix: []byte{0xD8, 0x3D}, tail: []byte{0xDE, 0x42}, length: 2, wantOffset: 2, wantAmount: 1, want: "🙂",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, test.kind, test.length, test.prefix)
			wire.onPush = func(def *lobDefinition) {
				if def.sourceLocator.offset != test.wantOffset || def.lobAmt != test.wantAmount {
					t.Fatalf("request = (offset %d, amount %d), want (%d, %d)",
						def.sourceLocator.offset, def.lobAmt, test.wantOffset, test.wantAmount)
				}
			}
			appendTestLobResponse(wire, test.tail, test.wantAmount, nil)
			if n, err := stream.Read(nil); err != nil || n != 0 || len(wire.pushed) != 0 {
				t.Fatalf("Read(nil) = (%d, %v), requests = %d, want (0, nil) and no requests", n, err, len(wire.pushed))
			}
			// Decoded text can occupy more bytes than Oracle's unit count.
			prefixBytes := len(stream.pending)
			var buf [1]byte
			for i := 0; i < len(test.want); i++ {
				n, err := stream.Read(buf[:])
				if i < prefixBytes && len(wire.pushed) != 0 {
					t.Fatal("read fetched more data before draining the prefix")
				}
				if n != 1 || err != nil || buf[0] != test.want[i] {
					t.Fatalf("byte %d: Read = (%d, %v, %x), want (1, nil, %x)", i, n, err, buf[0], test.want[i])
				}
			}
			if n, err := stream.Read(buf[:]); n != 0 || err != io.EOF {
				t.Fatalf("final Read = (%d, %v), want (0, EOF)", n, err)
			}
			if len(wire.pushed) != 1 || stream.pending != nil || stream.pendingHighSurrogate != 0 {
				t.Fatal("expected one refill and no buffered data after EOF")
			}
		})
	}
}

// TestStreamedLob_ReadSurrogateAtChunkBoundary checks the one extra UTF-16
// unit needed to finish a character at the read limit. That unit must still
// fit in the length declared by the row.
func TestStreamedLob_ReadSurrogateAtChunkBoundary(t *testing.T) {
	t.Parallel()
	const chunk = internallob.DefaultCharacterLobChunkChars
	tests := []struct {
		name    string
		length  driverCommon.UB8
		wantErr oracleErrors.ErrorCode
	}{
		{name: "low surrogate completes the final character", length: chunk + 1},
		{name: "low surrogate exceeds the declared length", length: chunk, wantErr: oracleErrors.InvalidLOBBuffer},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, internallob.NCLOB, test.length, nil)
			var offsets []driverCommon.UB8
			wire.onPush = func(def *lobDefinition) {
				offsets = append(offsets, def.sourceLocator.offset)
			}
			// Oracle returns the high surrogate at the end of the first chunk.
			first := bytes.Repeat([]byte{0, 'A'}, chunk-1)
			appendTestLobResponse(wire, append(first, 0xD8, 0x3D), chunk, nil)
			appendTestLobResponse(wire, []byte{0xDE, 0x42}, 1, nil)
			got, err := io.ReadAll(stream)
			if !slices.Equal(offsets, []driverCommon.UB8{1, chunk + 1}) {
				t.Fatalf("read offsets = %v, want [1 %d]", offsets, chunk+1)
			}
			if test.wantErr != "" {
				requireErrorCode(t, err, test.wantErr)
				if len(got) != 0 {
					t.Fatalf("invalid refill returned %d bytes", len(got))
				}
				_, err = stream.Read(make([]byte, 1))
				requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
				return
			}
			want := append(bytes.Repeat([]byte("A"), chunk-1), []byte("🙂")...)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("ReadAll returned %d bytes and %v, want %d matching bytes", len(got), err, len(want))
			}
		})
	}
}

// TestStreamedLob_ReadRejectsEmptyRefill checks that a premature empty
// response invalidates the stream. A retry must not send another request.
func TestStreamedLob_ReadRejectsEmptyRefill(t *testing.T) {
	t.Parallel()
	for _, kind := range []internallob.Kind{internallob.BLOB, internallob.CLOB, internallob.NCLOB} {
		t.Run(kind.String(), func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, kind, 1, nil)
			appendTestLobResponse(wire, nil, 0, nil)
			var buf [1]byte
			n, err := stream.Read(buf[:])
			requireErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			if n != 0 || stream.locator != nil || stream.pending != nil {
				t.Fatal("empty refill returned data or retained stream state")
			}
			if stream.owner.lifecycle.closed || !stream.session.Active() {
				t.Fatal("invalid LOB payload made the physical session unusable")
			}
			_, err = stream.Read(buf[:])
			requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
			if len(wire.pushed) != 1 {
				t.Fatalf("requests = %d, want 1", len(wire.pushed))
			}
		})
	}
}

// TestStreamedLob_TakeLocator verifies that typed scans take the
// locator and prefix without copying them. After Rows.Close the handle must
// resume at the first unread Oracle unit, including a split surrogate pair.
func TestStreamedLob_TakeLocator(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		kind        internallob.Kind
		dtype       DtyType
		form        driverCommon.UB1
		prefix      []byte
		tail        []byte
		wantPending string
		wantOffset  uint64
		wantTail    string
	}{
		{
			name: "BLOB continues after the prefix", kind: internallob.BLOB, dtype: DtyBlob,
			prefix: []byte("ab"), tail: []byte("c"), wantPending: "ab", wantOffset: 3, wantTail: "c",
		},
		{
			name: "CLOB refetches a split pair", kind: internallob.CLOB, dtype: DtyClob, form: FormChar,
			prefix: []byte{0, 'A', 0xD8, 0x3D}, tail: []byte{0xD8, 0x3D, 0xDE, 0x42},
			wantPending: "A", wantOffset: 2, wantTail: "🙂",
		},
		{
			name: "NCLOB refetches a split pair", kind: internallob.NCLOB, dtype: DtyClob, form: FormNChar,
			prefix: []byte{0, 'A', 0xD8, 0x3D}, tail: []byte{0xD8, 0x3D, 0xDE, 0x42},
			wantPending: "A", wantOffset: 2, wantTail: "🙂",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows := newLobTestRows()
			session, wire := newTestStreamedLobSession(t, rows)
			buffered := newTestLocator(test.dtype == DtyClob)
			stream, err := newStreamedLob(rows, test.dtype, test.prefix, &lobColumnContext{
				TotalLobLength: 3, CharsetForm: test.form, LobLocator: buffered,
			})
			if err != nil {
				t.Fatal(err)
			}
			prefix, loc := stream.pending, stream.locator
			got, err := stream.TakeLocator(test.kind, session)
			if err != nil {
				t.Fatal(err)
			}
			if string(got.Pending) != test.wantPending || got.Offset != test.wantOffset || got.Length != 3 {
				t.Fatalf("transfer = (%q, %d, %d), want (%q, %d, 3)", got.Pending, got.Offset, got.Length, test.wantPending, test.wantOffset)
			}
			handle, ok := got.Handle.(*lobHandle)
			if !ok || handle == nil || handle.locator != loc || &got.Pending[0] != &prefix[0] {
				t.Fatal("transfer copied the prefix or locator")
			}
			if &loc.locatorBytes[0] != &buffered[0] || len(session.cleanup) != 0 {
				t.Fatal("persistent locator was copied or registered for cleanup")
			}
			if stream.locator != nil || stream.pending != nil || stream.pendingHighSurrogate != 0 {
				t.Fatal("row retained data after transfer")
			}
			_, err = stream.Read(make([]byte, 1))
			requireErrorCode(t, err, oracleErrors.LobValueClosed)
			_, err = stream.TakeLocator(test.kind, session)
			requireErrorCode(t, err, oracleErrors.LobValueClosed)
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}

			// The typed handle can read independently of Rows.
			remaining := got.Length - got.Offset + 1
			appendTestLobResponse(wire, test.tail, driverCommon.UB8(remaining), nil)
			data, units, err := got.Handle.Read(t.Context(), got.Offset, remaining)
			if err != nil || string(data) != test.wantTail || units != remaining {
				t.Fatalf("read after Rows.Close = (%q, %d, %v), want (%q, %d, nil)", data, units, err, test.wantTail, remaining)
			}
			session.retire()
			if got.Handle.HandleLive() {
				t.Fatal("pool return kept the transferred locator alive")
			}
		})
	}
}

// TestStreamedLob_ValueTransferFailure verifies that a failed typed scan
// never publishes a partial value. A complete Oracle rejection can be
// retried from the last successful UTF-16 offset while Rows remains open.
func TestStreamedLob_ValueTransferFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		length    driverCommon.UB8
		setup     func(*ttcRows, *fakeStreamer)
		wantCode  oracleErrors.ErrorCode
		wantReads int
		closed    bool
		invalid   bool
		retry     bool
	}{
		{
			name: "reject oversized value before reading", length: math.MaxInt32 + 1,
			wantCode: oracleErrors.InvalidLOBBuffer,
		},
		{
			name: "rows close before reply", length: 4, closed: true,
			wantCode: oracleErrors.LobValueInvalidated, wantReads: 1,
			setup: func(rows *ttcRows, wire *fakeStreamer) {
				wire.onFlush = func() { _ = rows.Close() }
				appendTestLobResponse(wire, []byte{0xDE, 0x42, 0, 'B'}, 2, nil)
			},
		},
		{
			name: "transport failure discards cleanup", length: 4, closed: true, invalid: true,
			wantCode: oracleErrors.LobExecError, wantReads: 1,
			setup: func(_ *ttcRows, wire *fakeStreamer) {
				wire.flushErr = errors.New("transport stopped")
			},
		},
		{
			name: "retry after completing a split surrogate", length: 4, retry: true,
			wantCode: "ORA-22926", wantReads: 2,
			setup: func(_ *ttcRows, wire *fakeStreamer) {
				appendTestLobResponse(wire, []byte{0xDE, 0x42}, 1, nil)
				appendTestLobResponse(wire, nil, 0, common.NewOERMessageError("ORA-22926", "locator rejected"))
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := newLobTestRows()
			defer rows.Close()
			session, wire := newTestStreamedLobSession(t, rows)
			conn := &connection{shelf: rows.shelf, _isValid: true, _logger: &common.Odl}
			conn.registerEventListeners(rows.shelf.getEventService())
			loc := newTestTemporaryLocator(10)
			loc.locatorBytes[koll1FlagOffset] |= kolblValueBasedLocatorFlag
			meta := &lobColumnContext{LobLocator: loc.locatorBytes, TotalLobLength: test.length, CharsetForm: FormNChar}
			rows.columnContexts = []columnContext{{DataType: DtyClob}}
			rows.rowData = [][]columnPayload{{{lob: meta}}}
			if err := rows.retainTemporaryLOBs(); err != nil {
				t.Fatal(err)
			}
			// The prefix ends after the high surrogate in A🙂B.
			stream, err := newStreamedLob(rows, DtyClob, []byte{0, 'A', 0xD8, 0x3D}, meta)
			if err != nil {
				t.Fatal(err)
			}
			if test.setup != nil {
				test.setup(rows, wire)
			}
			value, err := stream.TakeLocator(internallob.NCLOB, session)
			requireErrorCode(t, err, test.wantCode)
			if value.Handle != nil || value.Pending != nil || len(wire.pushed) != test.wantReads {
				t.Fatalf("failed transfer returned a partial result or sent unexpected reads, got %d reads", len(wire.pushed))
			}
			invalid := !session.Active()
			if rows.lifecycle.closed != test.closed || invalid != test.invalid {
				t.Fatalf("rows closed = %t, session invalid = %t", rows.lifecycle.closed, invalid)
			}
			if !test.closed && rows.temporaryLOBs[meta] == nil {
				t.Fatal("failed transfer lost the row's owner")
			}
			if test.retry {
				wire.onPush = func(def *lobDefinition) {
					if def.sourceLocator.offset != 4 || def.lobAmt != 1 {
						t.Fatalf("retry offset = %d, amount = %d, want 4 and 1", def.sourceLocator.offset, def.lobAmt)
					}
				}
				appendTestLobResponse(wire, []byte{0, 'B'}, 1, nil)
				value, err = stream.TakeLocator(internallob.NCLOB, session)
				if err != nil || string(value.Pending) != "A🙂B" || value.Offset != 5 {
					t.Fatalf("retry = (%q, offset %d, %v)", value.Pending, value.Offset, err)
				}
				if err := value.Handle.Free(); err != nil {
					t.Fatal(err)
				}
			}
			wantFrees := 1
			if test.invalid {
				wantFrees = 0
			}
			if err := rows.Close(); err != nil || len(session.cleanup) != 0 || len(session.pendingFrees) != wantFrees {
				t.Fatalf("cleanup = %v, got %d owners and %d pending frees", err, len(session.cleanup), len(session.pendingFrees))
			}
		})
	}
}

// TestStreamedLob_RejectsInvalidTransfer checks that a mismatched destination
// cannot consume the locator. A subsequent scan on the owning session must
// still receive the original prefix and offset.
func TestStreamedLob_RejectsInvalidTransfer(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		kind    internallob.Kind
		foreign bool
	}{
		{name: "CLOB destination for a BLOB", kind: internallob.CLOB},
		{name: "BLOB destination on another connection", kind: internallob.BLOB, foreign: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, internallob.BLOB, 3, []byte("ab"))
			session := stream.session
			if test.foreign {
				session = &lobSession{}
			}
			rejected, err := stream.TakeLocator(test.kind, session)
			requireErrorCode(t, err, oracleErrors.InvalidLobSource)
			if rejected.Handle != nil || len(stream.session.cleanup) != 0 {
				t.Fatal("rejected transfer returned a handle or registered cleanup")
			}
			got, err := stream.TakeLocator(internallob.BLOB, stream.session)
			if err != nil || got.Handle == nil || string(got.Pending) != "ab" || got.Offset != 3 {
				t.Fatalf("retry returned prefix %q, offset %d, error %v", got.Pending, got.Offset, err)
			}
			if len(wire.pushed) != 0 {
				t.Fatal("locator transfer sent a TTC request")
			}
		})
	}
}

// TestStreamedLob_RejectsUnavailableSource checks that neither a read nor
// a typed scan can use a closed or invalidated source, even with data buffered.
// Closing just the stream leaves Rows open. A discarded row stays invalidated.
func TestStreamedLob_RejectsUnavailableSource(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		setup func(*streamedLob) error
		want  oracleErrors.ErrorCode
	}{
		{
			name: "local close is idempotent", want: oracleErrors.LobValueClosed,
			setup: func(s *streamedLob) error { return errors.Join(s.Close(), s.Close()) },
		},
		{
			name: "rejected row stays invalid after close", want: oracleErrors.LobValueInvalidated,
			setup: func(s *streamedLob) error {
				s.invalidate()
				return s.Close()
			},
		},
		{
			name: "result set closed", want: oracleErrors.LobValueInvalidated,
			setup: func(s *streamedLob) error { return s.owner.Close() },
		},
		{
			name: "buffered stream from a previous session", want: oracleErrors.LobValueInvalidated,
			setup: func(s *streamedLob) error {
				s.session.retire()
				shelf := s.owner.shelf
				shelf.registerLobSession(newLobSession(shelf, newTestSessionContext()))
				return nil
			},
		},
		{
			name: "physical session invalidated", want: oracleErrors.LobValueInvalidated,
			setup: func(s *streamedLob) error {
				s.session.markInvalid()
				return nil
			},
		},
		{
			name: "query canceled", want: oracleErrors.LobValueInvalidated,
			setup: func(s *streamedLob) error {
				ctx, cancel := context.WithCancel(t.Context())
				s.owner.setContext(ctx)
				cancel()
				return nil
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, internallob.BLOB, 2, []byte("a"))
			if err := test.setup(stream); err != nil {
				t.Fatal(err)
			}
			n, err := stream.Read(make([]byte, 1))
			requireErrorCode(t, err, test.want)
			got, err := stream.TakeLocator(internallob.BLOB, stream.session)
			requireErrorCode(t, err, test.want)
			if n != 0 || got.Handle != nil || len(wire.pushed) != 0 {
				t.Fatal("unavailable source returned data, transferred a locator or sent a request")
			}
			if stream.locator != nil || stream.pending != nil {
				t.Fatal("unavailable source retained its locator or prefetch buffer")
			}
			if test.want == oracleErrors.LobValueClosed && stream.owner.lifecycle.closed {
				t.Fatal("closing one LOB closed the result set")
			}
		})
	}
}

// TestStreamedLob_ReadRPCFailure checks that a failed exchange or fatal Oracle error
// closes Rows and sends a single stale-stream event. The original failure must
// reach the caller even when a transport error is wrapped by the executor.
func TestStreamedLob_ReadRPCFailure(t *testing.T) {
	t.Parallel()
	transportErr := errors.New("transport stopped")
	serverErr := common.NewOERMessageError(string(oracleErrors.ConnectionLost), "connection lost")
	tests := []struct {
		name  string
		setup func(*fakeStreamer)
		want  error
	}{
		{
			name: "transport fails before the reply", want: transportErr,
			setup: func(wire *fakeStreamer) { wire.pullErr = transportErr },
		},
		{
			name: "server returns a fatal error", want: serverErr,
			setup: func(wire *fakeStreamer) { appendTestLobResponse(wire, nil, 0, serverErr) },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, internallob.BLOB, 1, nil)
			listener := &testEventListener{}
			stream.owner.shelf.getEventService().register(listener, streamerStaleEvent)
			test.setup(wire)
			n, err := stream.Read(make([]byte, 1))
			if n != 0 || !errors.Is(err, test.want) {
				t.Fatalf("Read = (%d, %v), want (0, %v)", n, err, test.want)
			}
			if !stream.owner.lifecycle.closed || !slices.Equal(listener.events, []eventType{streamerStaleEvent}) {
				t.Fatalf("Rows closed = %t, events = %v, want closed and one stale event", stream.owner.lifecycle.closed, listener.events)
			}
		})
	}
}

// TestStreamedLob_ReadFlushFailure checks that a failed read closes Rows and
// reports one stale stream, even when the same flush carries a temporary free.
func TestStreamedLob_ReadFlushFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		withFree bool
	}{
		{name: "read alone"},
		{name: "read with a temporary free", withFree: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, streamer, buffer := newLobTestShelf(lobFreeTestBufferSize)
			buffer.returnFlushError = true
			listener := &testEventListener{}
			streamer.shelf.getEventService().register(listener, streamerStaleEvent)
			if test.withFree {
				queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(1))
			}

			rows := newTTCRows(nil)
			rows.SetShelf(streamer.shelf)
			rows.setContext(t.Context())
			stream, err := newStreamedLob(rows, DtyBlob, nil, &lobColumnContext{
				TotalLobLength: 1, LobLocator: newTestLocator(false),
			})
			if err != nil {
				t.Fatal(err)
			}
			n, err := stream.Read(make([]byte, 1))
			if n != 0 || err == nil || !buffer.hasBeenFlushed || !rows.lifecycle.closed {
				t.Fatalf("Read = (%d, %v), flushed = %t, Rows closed = %t", n, err, buffer.hasBeenFlushed, rows.lifecycle.closed)
			}
			if !slices.Equal(listener.events, []eventType{streamerStaleEvent}) {
				t.Fatalf("events = %v, want one stale-stream event", listener.events)
			}
		})
	}
}

// TestStreamedLob_ReadTerminalOracleErrorCanRetry verifies that a rejected read
// leaves the original locator and offset available for the next read.
func TestStreamedLob_ReadTerminalOracleErrorCanRetry(t *testing.T) {
	t.Parallel()
	stream, wire := newTestStreamedLob(t, internallob.BLOB, 1, nil)
	original := stream.locator.snapshot()
	rejection := common.NewOERMessageError("ORA-22926", "locator rejected")
	appendTestLobResponse(wire, nil, 0, rejection)
	appendTestLobResponse(wire, []byte("a"), 1, nil)

	// Oracle can return an updated locator before reporting the error.
	wire.postHooks[TTIRPA] = func(msg driverCommon.Message[driverCommon.MessageType], _ error) (bool, error) {
		msg.(*ttiLobRpa).lobDefinition.sourceLocator.locatorBytes[koll3FlagOffset] |= kolblReadOnlyFlag
		return true, nil
	}
	var buf [1]byte
	if n, err := stream.Read(buf[:]); n != 0 || !errors.Is(err, rejection) {
		t.Fatalf("Read = (%d, %v), want (0, %v)", n, err, rejection)
	}
	if stream.locator == nil || stream.locator.offset != 1 || !bytes.Equal(stream.locator.locatorBytes, original) {
		t.Fatal("rejected read changed the locator or offset")
	}
	if n, err := stream.Read(buf[:]); n != 1 || err != nil || buf[0] != 'a' {
		t.Fatalf("retry Read = (%d, %v), data = %q", n, err, buf)
	}
}

// TestStreamedLob_CloseDuringRead verifies that Rows.Close can interrupt a
// stalled read. Neither a late reply nor a transport failure can publish data
// after the result closes.
func TestStreamedLob_CloseDuringRead(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		flushErr error
		want     oracleErrors.ErrorCode
	}{
		{name: "reply arrives after close", want: oracleErrors.LobValueInvalidated},
		{name: "transport fails after close", flushErr: errors.New("transport stopped"), want: oracleErrors.LobExecError},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stream, wire := newTestStreamedLob(t, internallob.BLOB, 1, nil)
			appendTestLobResponse(wire, []byte("a"), 1, nil)
			entered, release := make(chan struct{}), make(chan struct{})
			wire.onFlush = func() { close(entered); <-release }
			wire.flushErr = test.flushErr

			var dst [1]byte
			var n int
			done := make(chan error, 1)
			go func() {
				var err error
				n, err = stream.Read(dst[:])
				done <- err
			}()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("Read returned before sending its request: %v", err)
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("Read never reached the transport")
			}

			closeRowsBeforeRelease(t, stream.owner, release)
			requireErrorCode(t, <-done, test.want)
			if n != 0 || dst[0] != 0 {
				t.Fatalf("Read after close returned %d bytes and left %x in the destination", n, dst)
			}
		})
	}
}

// closeRowsBeforeRelease keeps the transport blocked until Rows.Close returns.
// Always release it on failure so the reader can exit.
func closeRowsBeforeRelease(t *testing.T, rows *ttcRows, release chan struct{}) {
	t.Helper()
	defer close(release)
	done := make(chan error, 1)
	go func() { done <- rows.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Rows.Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Rows.Close waited for a stalled locator request")
	}
}
