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
	"slices"
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

const lobFreeTestBufferSize = 4096

// newLobFreeTestStreamer connects a real TTC streamer and marshaller to an
// in-memory transport so tests can inspect writes and control flush failures.
func newLobFreeTestStreamer(buffer *ArrayBasedDataBuffer) *MessageStreamer {
	shelf := newTestShelf()
	marshaller := NewMarshalEngine(buffer, common.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
	shelf.RegisterMarshaller(marshaller)
	streamer := NewMessageStreamer(shelf)
	shelf.RegisterMessageStreamer(streamer)
	return streamer
}

// lobFreeFailingFunction fails during marshaling after the free piggyback
// has been written.
type lobFreeFailingFunction struct{ ttiFunHeader }

// MarshalTo simulates a failure while encoding the function carrying a free.
func (*lobFreeFailingFunction) MarshalTo(context.Context, common.Marshaller) error {
	return errors.New("test marshal failure after LOB free")
}

// lobFreeEventRecorder records stale-stream events.
type lobFreeEventRecorder struct{ events []eventType }

// notify records an event posted by the streamer.
func (recorder *lobFreeEventRecorder) notify(event eventType, _ eventData) {
	recorder.events = append(recorder.events, event)
}

func queueTestTemporaryLOBFree(t *testing.T, shelf *ttiShelf[common.MessageType], loc *locator) {
	t.Helper()
	handle := registerTemporaryLOBForTest(t, shelf, loc)
	if err := handle.Free(); err != nil {
		t.Fatalf("queue temporary free: %v", err)
	}
}

// TestLobFree_SharedOwners checks that only the last owner can queue a
// free. Local Close retains an owner until pool return. Repeated binds and
// a second checkout cleanup must never add another owner or free.
func TestLobFree_SharedOwners(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		closeFirst  bool
		leaveSecond bool
	}{
		{name: "explicit releases"},
		{name: "locally closed and explicitly freed", closeFirst: true},
		{name: "locally closed and still live", closeFirst: true, leaveSecond: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
			session := streamer.shelf.getLobSession()
			first := registerTemporaryLOBForTest(t, streamer.shelf, newTestTemporaryLocator(15))
			loc := newTestTemporaryLocator(15)
			// A different flag is outside the ID and must not split ownership.
			loc.locatorBytes[koll3FlagOffset] |= kolblReadOnlyFlag
			want := loc.snapshot()
			second := registerTemporaryLOBForTest(t, streamer.shelf, loc)
			if test.closeFirst {
				first.UnregisterLOBHandle()
			} else if err := first.Free(); err != nil {
				t.Fatal(err)
			}
			if first.IsLive() || !second.IsLive() || session.hasPendingFrees() {
				t.Fatal("first release changed the remaining owner's lifetime")
			}
			provider := &testLOBBindProvider{handle: second}
			for range 2 {
				if _, err := newLOBBind(streamer.shelf, provider); err != nil {
					t.Fatal(err)
				}
			}
			if !test.leaveSecond {
				if err := second.Free(); err != nil {
					t.Fatal(err)
				}
			}
			if wantPending := !test.closeFirst; session.hasPendingFrees() != wantPending {
				t.Fatal("only the final explicit release should have queued a free")
			}
			session.retireForPoolReturn()
			if err := streamer.Push(t.Context(), newPing()); err != nil {
				t.Fatal(err)
			}
			if streamer.outgoingMessages.Len() != 2 || len(session.inFlightFrees) != 1 {
				t.Fatal("expected one locator in a single piggyback before PING")
			}
			payload := streamer.outgoingMessages.Front().Value.(*tTIlob).lobPayloadDefinition.sourceLocator.locatorBytes
			if len(payload) != len(want) || (!test.closeFirst && !bytes.Equal(payload, want)) {
				t.Fatalf("unexpected final free payload % X", payload)
			}
			if err := streamer.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			session.retireForPoolReturn()
			if session.hasPendingFrees() || len(session.temporary) != 0 {
				t.Fatal("pool return retained or repeated a flushed free")
			}
		})
	}
}

// TestLobFree_UncountedOwners checks two occurrences with identical ID bytes.
// Free releases the first and pool return releases the second. Each eligible
// locator must appear independently in the piggyback.
func TestLobFree_UncountedOwners(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		version       byte
		flags         byte
		temporary     bool
		uninitialized bool
		serverFree    bool
	}{
		{name: "value only", flags: kolblValueBasedLocatorFlag},
		{name: "uninitialized abstract value", flags: kolblValueBasedLocatorFlag | kolblAbstractLocatorFlag, uninitialized: true},
		{name: "temporary value", flags: kolblValueBasedLocatorFlag, temporary: true, serverFree: true},
		{name: "abstract value", flags: kolblValueBasedLocatorFlag | kolblAbstractLocatorFlag, serverFree: true},
		{name: "read-only quasi", version: quasiLocatorVersion},
		{name: "temporary quasi", version: quasiLocatorVersion, temporary: true},
		{name: "temporary quasi value", version: quasiLocatorVersion, flags: kolblValueBasedLocatorFlag, temporary: true},
		{name: "abstract quasi value", version: quasiLocatorVersion, flags: kolblValueBasedLocatorFlag | kolblAbstractLocatorFlag},
	} {
		t.Run(test.name, func(t *testing.T) {
			streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
			session := streamer.shelf.getLobSession()
			loc := newTestTemporaryLocator(8)
			loc.locatorBytes[kolbVersionOffset+1] = test.version
			loc.locatorBytes[koll1FlagOffset] = test.flags
			if test.uninitialized {
				loc.locatorBytes[koll2FlagOffset] &^= kolblInitializedFlag
			}
			if !test.temporary {
				loc.locatorBytes[koll4FlagOffset] = 0
			}
			if !loc.isValueBasedLocator() {
				loc.locatorBytes[koll3FlagOffset] |= kolblReadOnlyFlag
			}
			first := registerTemporaryLOBForTest(t, streamer.shelf, loc)
			second := registerTemporaryLOBForTest(t, streamer.shelf, newLocator(loc.snapshot(), 1))
			if !first.IsTemporary() || !second.IsTemporary() || len(session.temporary) != 0 {
				t.Fatal("expected temporary owners outside the shared ID map")
			}
			if _, registered := session.cleanup[loc]; registered != test.serverFree {
				t.Fatalf("cleanup registration = %t, want %t", registered, test.serverFree)
			}
			if err := first.Free(); err != nil || session.hasPendingFrees() != test.serverFree {
				t.Fatalf("first Free = %v, expected server cleanup = %t", err, test.serverFree)
			}
			if !first.IsTemporary() || first.IsLive() {
				t.Fatal("Free must preserve temporary classification and end local access")
			}
			requireErrorCode(t, first.Free(), oracleErrors.LobValueInvalidated)
			second.UnregisterLOBHandle()
			session.retireForPoolReturn()
			if err := streamer.Push(t.Context(), newPing()); err != nil {
				t.Fatal(err)
			}
			if !test.serverFree {
				if streamer.outgoingMessages.Len() != 1 || session.hasPendingFrees() {
					t.Fatal("local release queued a server free")
				}
				return
			}
			if len(session.inFlightFrees) != 2 || len(session.temporary) != 0 {
				t.Fatal("independent frees must preserve both locators without reserving IDs")
			}
			payload := streamer.outgoingMessages.Front().Value.(*tTIlob).lobPayloadDefinition.sourceLocator.locatorBytes
			if !bytes.Equal(payload, bytes.Repeat(loc.locatorBytes, 2)) {
				t.Fatalf("payload = % X, want two independent copies of the locator", payload)
			}
			if err := streamer.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			if session.hasPendingFrees() || len(session.inFlightFrees) != 0 || len(session.temporary) != 0 {
				t.Fatal("flush left a pending release or reserved ID")
			}
		})
	}
}

// TestLobFree_RejectsRetiredOwner checks that a retired shared LOB cannot
// acquire a new owner. A value-based locator with the same ID is independent.
func TestLobFree_RejectsRetiredOwner(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		queued bool
	}{
		{name: "pending free"},
		{name: "queued piggyback", queued: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
			session := streamer.shelf.getLobSession()
			loc := newTestTemporaryLocator(7)
			owner := registerTemporaryLOBForTest(t, streamer.shelf, loc)
			if err := owner.Free(); err != nil {
				t.Fatal(err)
			}
			value := newTestTemporaryLocator(7)
			value.locatorBytes[koll1FlagOffset] |= kolblValueBasedLocatorFlag
			queueTestTemporaryLOBFree(t, streamer.shelf, value)
			if test.queued {
				if err := streamer.Push(t.Context(), newPing()); err != nil {
					t.Fatal(err)
				}
			}

			h, err := session.registerLOBHandle(internallob.BLOB, newTestTemporaryLocator(7), true)
			requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
			if h != nil || len(session.cleanup) != 0 {
				t.Fatal("a retired LOB acquired a new owner")
			}
			if !test.queued {
				if err := streamer.Push(t.Context(), newPing()); err != nil {
					t.Fatal(err)
				}
			}
			if len(session.inFlightFrees) != 2 {
				t.Fatalf("queued %d frees, want one shared and one value-based", len(session.inFlightFrees))
			}
			payload := streamer.outgoingMessages.Front().Value.(*tTIlob).lobPayloadDefinition.sourceLocator.locatorBytes
			if bytes.Count(payload, loc.locatorBytes) != 1 || bytes.Count(payload, value.locatorBytes) != 1 {
				t.Fatalf("expected each locator exactly once in % X", payload)
			}
			if err := streamer.Flush(t.Context()); err != nil {
				t.Fatal(err)
			}
			if owner.IsLive() || session.hasPendingFrees() || len(session.temporary) != 0 {
				t.Fatal("flush revived the old handle or retained cleanup state")
			}
		})
	}
}

// TestLobFree_ArrayPiggybackMarshalsWithOrdinaryFunction verifies
// the streamer sends cleanup and its carrying function in the same flush.
//
// Checks:
//   - One batch is in flight after Push and cleared after Flush.
//   - The bytes written to the transport contain the free piggyback and its
//     locator, followed by a PING function header.
func TestLobFree_ArrayPiggybackMarshalsWithOrdinaryFunction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	buffer := NewArrayDataBuffer(lobFreeTestBufferSize)
	streamer := newLobFreeTestStreamer(buffer)
	session := streamer.shelf.getLobSession()
	loc := newTestTemporaryLocator(71)
	wantLocator := loc.snapshot()
	queueTestTemporaryLOBFree(t, streamer.shelf, loc)
	if err := streamer.Push(ctx, newPing()); err != nil {
		t.Fatalf("Push PING: %v", err)
	}
	if got := len(session.inFlightFrees); got != 1 {
		t.Fatalf("locators in flight before Flush = %d, want 1", got)
	}

	if err := streamer.Flush(ctx); err != nil {
		t.Fatalf("Flush free piggyback and PING: %v", err)
	}
	if got := len(session.inFlightFrees); got != 0 {
		t.Fatalf("locators in flight after Flush = %d, want 0", got)
	}
	encoded := buffer.bytes[:buffer.currentWritePosition]
	freeHeader := []byte{byte(TTIPFN), byte(oLobOps)}
	if !buffer.hasBeenFlushed || !bytes.HasPrefix(encoded, freeHeader) {
		t.Fatalf("flushed TTC bytes = % X, want the LOB piggyback first", encoded)
	}
	// The trailing PING consists of the message code, function code and sequence byte.
	const pingHeaderSize = 3
	pingStart := len(encoded) - pingHeaderSize
	if pingStart < len(freeHeader) || !bytes.HasPrefix(encoded[pingStart:], []byte{byte(TTIFUN), byte(ping)}) {
		t.Fatalf("flushed TTC bytes = % X, want PING after the piggyback", encoded)
	}
	if !bytes.Contains(encoded[len(freeHeader):pingStart], wantLocator) {
		t.Fatalf("flushed piggyback = % X, want locator % X", encoded[:pingStart], wantLocator)
	}
}

// TestLobFree_LogoffCarriesPendingFrees verifies graceful teardown keeps queued
// locator bytes available for its final TTC function.
func TestLobFree_LogoffCarriesPendingFrees(t *testing.T) {
	t.Parallel()

	buffer := NewArrayDataBuffer(lobFreeTestBufferSize)
	streamer := newLobFreeTestStreamer(buffer)
	loc := newTestTemporaryLocator(72)
	wantLocator := loc.snapshot()
	queueTestTemporaryLOBFree(t, streamer.shelf, loc)
	streamer.shelf.getLobSession().invalidateSession()

	if err := streamer.Push(t.Context(), newLogOff()); err != nil {
		t.Fatalf("push LOGOFF: %v", err)
	}
	if err := streamer.Flush(t.Context()); err != nil {
		t.Fatalf("flush LOGOFF: %v", err)
	}
	encoded := buffer.bytes[:buffer.currentWritePosition]
	if !bytes.HasPrefix(encoded, []byte{byte(TTIPFN), byte(oLobOps)}) || !bytes.Contains(encoded, wantLocator) {
		t.Fatalf("LOGOFF output = % X, want pending locator % X first", encoded, wantLocator)
	}
}

// TestLobFree_PiggybackBatchesPendingLocators verifies batching
// when two different LOBs are pending a free.
//
// Checks:
//   - The next TTC function carries one array-free piggyback for both LOBs.
//   - Each locator appears exactly once, in either order.
func TestLobFree_PiggybackBatchesPendingLocators(t *testing.T) {
	t.Parallel()

	streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
	first := newTestTemporaryLocator(111)
	second := newTestTemporaryLocator(112)
	firstSnapshot := first.snapshot()
	secondSnapshot := second.snapshot()
	for _, loc := range []*locator{first, second} {
		queueTestTemporaryLOBFree(t, streamer.shelf, loc)
	}

	ordinary := newPing()
	if err := streamer.Push(context.Background(), ordinary); err != nil {
		t.Fatalf("Push PING: %v", err)
	}
	if got := streamer.outgoingMessages.Len(); got != 2 {
		t.Fatalf("outgoing queue has %d messages, want one piggyback and PING", got)
	}
	if streamer.outgoingMessages.Back().Value != ordinary {
		t.Fatal("PING should follow the batched free")
	}
	message := streamer.outgoingMessages.Front().Value
	piggyback, ok := message.(*tTIlob)
	if !ok {
		t.Fatalf("first message = %T, want a LOB-free piggyback", message)
	}
	payload := piggyback.lobPayloadDefinition.sourceLocator.locatorBytes
	forward := append(bytes.Clone(firstSnapshot), secondSnapshot...)
	reverse := append(bytes.Clone(secondSnapshot), firstSnapshot...)
	if !bytes.Equal(payload, forward) && !bytes.Equal(payload, reverse) {
		t.Fatalf("array-free locator bytes = % X, want both locators once", payload)
	}
}

// TestLobFree_Drain checks that only a discarded LOB piggyback abandons
// the session. A cursor close alone leaves pending frees for the next request.
func TestLobFree_Drain(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		queueFree   bool
		overflow    bool
		wantDrained int
	}{
		{name: "cursor close with pending free", wantDrained: 1},
		{name: "queued free before marshaling", queueFree: true, wantDrained: 2},
		{name: "marshaled and queued frees after overflow", queueFree: true, overflow: true, wantDrained: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			buffer := NewArrayDataBuffer(lobFreeTestBufferSize)
			streamer := newLobFreeTestStreamer(buffer)
			session := streamer.shelf.getLobSession()
			recorder := &lobFreeEventRecorder{}
			streamer.shelf.getEventService().register(recorder, streamerStaleEvent)

			loc := newTestTemporaryLocator(120)
			want := loc.snapshot()
			queueTestTemporaryLOBFree(t, streamer.shelf, loc)
			if test.queueFree {
				if err := streamer.Push(ctx, newPing()); err != nil {
					t.Fatal(err)
				}
			} else {
				cursorClose := newOcca().(*tTIOcca)
				cursorClose.setCursorIDs([]common.UB4{1})
				if err := streamer.Push(ctx, cursorClose); err != nil {
					t.Fatal(err)
				}
			}
			if test.overflow {
				for range outgoingMessagesListMaxLength {
					if err := streamer.Push(ctx, newPing()); err != nil {
						t.Fatal(err)
					}
				}
				if !bytes.Contains(buffer.bytes[:buffer.currentWritePosition], want) || buffer.hasBeenFlushed || len(session.inFlightFrees) != 1 {
					t.Fatal("overflow must marshal the first free and keep its reservation until flush")
				}
				queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(121))
				if err := streamer.Push(ctx, newPing()); err != nil {
					t.Fatal(err)
				}
			}

			_, drained := streamer.Drain(ctx, common.OUT)
			if drained != test.wantDrained || streamer.outgoingMessages.Len() != 0 || len(session.inFlightFrees) != 0 {
				t.Fatalf("Drain removed %d messages, want %d and no remaining messages or frees in flight", drained, test.wantDrained)
			}
			if !test.queueFree {
				if !session.Active() || !session.hasPendingFrees() || len(recorder.events) != 0 {
					t.Fatal("draining a cursor close affected a pending LOB free or invalidated the session")
				}
				return
			}
			if session.Active() || session.hasPendingFrees() || len(session.temporary) != 0 {
				t.Fatal("discarding a queued free left a usable session, a pending free or a reserved ID")
			}
			if len(recorder.events) != 1 || recorder.events[0] != streamerStaleEvent {
				t.Fatalf("events = %v, want one stale-stream event", recorder.events)
			}
		})
	}
}

// TestLobFree_QueueOverflowFailure verifies that Push returns the marshal error
// and the subsequent drain neither retries the free nor posts a second event.
func TestLobFree_QueueOverflowFailure(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
	session := streamer.shelf.getLobSession()
	recorder := &lobFreeEventRecorder{}
	streamer.shelf.getEventService().register(recorder, streamerStaleEvent)
	queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(120))
	failing := &lobFreeFailingFunction{ttiFunHeader: ttiFunHeader{_funcType: ping}}
	if err := streamer.Push(ctx, failing); err != nil {
		t.Fatal(err)
	}
	// The free and its carrying function already occupy two slots.
	// Push checks for overflow before adding the next message.
	for range outgoingMessagesListMaxLength - 1 {
		if err := streamer.Push(ctx, newPing()); err != nil {
			t.Fatal(err)
		}
	}
	requireErrorCode(t, streamer.Push(ctx, newPing()), oracleErrors.StreamerWriteError)
	if session.Active() || session.hasPendingFrees() {
		t.Fatal("overflow failure left the session usable or a free pending")
	}
	if len(session.inFlightFrees) != 0 || streamer.outgoingMessages.Len() != 0 {
		t.Fatal("overflow failure left outgoing messages or frees in flight")
	}
	if len(recorder.events) != 1 || recorder.events[0] != streamerStaleEvent {
		t.Fatalf("events = %v, want one stale-stream event", recorder.events)
	}
}

// TestLobFree_FlushFailureDiscardsFrees verifies that a failed write
// invalidates the session and discards all queued messages and LOB frees.
//
// Cases:
//   - The buffer rejects the first byte of the piggyback header.
//   - The header is written, then encoding the free itself fails.
//   - The free is encoded, then encoding the carrying function fails.
//   - Both messages are encoded, then the transport flush fails.
func TestLobFree_FlushFailureDiscardsFrees(t *testing.T) {
	tests := []struct {
		name                string
		bufferSize          int
		failFunctionMarshal bool
		failTransportFlush  bool
		wantBufferedLocator bool
	}{
		{name: "piggyback header write", bufferSize: 0},
		{name: "piggyback marshal", bufferSize: 1},
		{
			name:                "carrying function marshal",
			bufferSize:          lobFreeTestBufferSize,
			failFunctionMarshal: true,
			wantBufferedLocator: true,
		},
		{
			name:                "transport flush",
			bufferSize:          lobFreeTestBufferSize,
			failTransportFlush:  true,
			wantBufferedLocator: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			buffer := NewArrayDataBuffer(test.bufferSize)
			buffer.returnFlushError = test.failTransportFlush
			streamer := newLobFreeTestStreamer(buffer)
			shelf := streamer.shelf
			session := shelf.getLobSession()
			recorder := &lobFreeEventRecorder{}
			shelf.getEventService().register(recorder, streamerStaleEvent)

			loc := newTestTemporaryLocator(121)
			wantLocator := loc.snapshot()
			queueTestTemporaryLOBFree(t, streamer.shelf, loc)
			ordinary := newPing()
			if test.failFunctionMarshal {
				ordinary = &lobFreeFailingFunction{ttiFunHeader: ttiFunHeader{_funcType: ping}}
			}
			if err := streamer.Push(ctx, ordinary); err != nil {
				t.Fatalf("Push carrying function: %v", err)
			}

			// A later release must also be discarded when the session is lost.
			queueTestTemporaryLOBFree(t, shelf, newTestTemporaryLocator(122))
			requireErrorCode(t, streamer.Flush(ctx), oracleErrors.StreamerWriteError)
			encoded := buffer.bytes[:buffer.currentWritePosition]
			if got := bytes.Contains(encoded, wantLocator); got != test.wantBufferedLocator {
				t.Fatalf("buffered locator = %t, want %t (buffer % X)", got, test.wantBufferedLocator, encoded)
			}
			if buffer.hasBeenFlushed != test.failTransportFlush {
				t.Fatalf("transport flush attempted = %t, want %t", buffer.hasBeenFlushed, test.failTransportFlush)
			}
			if session.Active() {
				t.Fatal("failed flush left the LOB session usable")
			}
			if len(recorder.events) != 1 || recorder.events[0] != streamerStaleEvent {
				t.Fatalf("events = %v, want one stale-stream event", recorder.events)
			}
			if len(session.inFlightFrees) != 0 || streamer.outgoingMessages.Len() != 0 {
				t.Fatal("failed flush left outgoing messages or tracked free batches")
			}
			if session.hasPendingFrees() {
				t.Fatal("failed flush left a free pending for retry")
			}
		})
	}
}

// TestLobFree_PiggybackIsNotRestoredAfterMainResponseFailure
// verifies that reading the ordinary function's response does not affect a
// free whose transport flush already succeeded.
//
// Checks:
//   - A successful flush clears the in-flight batch before reading.
//   - A read failure leaves no free eligible for retry.
func TestLobFree_PiggybackIsNotRestoredAfterMainResponseFailure(t *testing.T) {
	ctx := context.Background()
	buffer := NewArrayDataBuffer(lobFreeTestBufferSize)
	streamer := newLobFreeTestStreamer(buffer)
	session := streamer.shelf.getLobSession()
	queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(123))
	if err := streamer.Push(ctx, newPing()); err != nil {
		t.Fatalf("Push PING: %v", err)
	}
	if err := streamer.Flush(ctx); err != nil {
		t.Fatalf("Flush free and PING: %v", err)
	}
	if len(session.inFlightFrees) != 0 {
		t.Fatal("successful flush left a batch in flight")
	}

	// Skip the outbound bytes to simulate EOF before the PING response arrives.
	buffer.currentReadPosition = buffer.currentWritePosition
	_, err := streamer.Pull(ctx, TTIOER)
	requireErrorCode(t, err, oracleErrors.StreamerReadError)
	if session.hasPendingFrees() {
		t.Fatal("response failure restored a flushed free")
	}
}

// TestLobFree_PiggybackPreservesExistingPiggybackOrdering verifies
// an existing cursor-close piggyback keeps its place in the outgoing queue.
//
// Checks:
//   - Queueing the cursor-close piggyback leaves the LOB free pending.
//   - The next TTC function appends the LOB-free piggyback and then PING.
func TestLobFree_PiggybackPreservesExistingPiggybackOrdering(t *testing.T) {
	ctx := context.Background()
	streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
	session := streamer.shelf.getLobSession()
	queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(125))
	cursorClose := newOcca().(*tTIOcca)
	cursorClose.setCursorIDs([]common.UB4{1})
	if err := streamer.Push(ctx, cursorClose); err != nil {
		t.Fatalf("Push cursor-close piggyback: %v", err)
	}
	if got := streamer.outgoingMessages.Len(); got != 1 || len(session.inFlightFrees) != 0 {
		t.Fatalf("after cursor close, outgoing queue has %d messages and %d frees in flight, want 1 message and no free batch",
			got, len(session.inFlightFrees))
	}

	ordinary := newPing()
	if err := streamer.Push(ctx, ordinary); err != nil {
		t.Fatalf("Push PING: %v", err)
	}
	if got := streamer.outgoingMessages.Len(); got != 3 {
		t.Fatalf("outgoing queue has %d messages, want cursor close, LOB free, and PING", got)
	}
	first := streamer.outgoingMessages.Front()
	if first.Value != cursorClose {
		t.Fatalf("first message = %T, want cursor-close piggyback", first.Value)
	}
	second := first.Next().Value
	free, ok := second.(*tTIlob)
	if !ok || free.lobPayloadDefinition.operation != kplobArrayTmpFree {
		t.Fatalf("second message = %v, want a LOB-free piggyback", second)
	}
	if streamer.outgoingMessages.Back().Value != ordinary {
		t.Fatal("PING should follow the LOB-free piggyback")
	}
}

// TestLobFree_FlushBatches verifies that a flush completes every queued
// piggyback and leaves later releases pending for the next request.
func TestLobFree_FlushBatches(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		batches int
	}{
		{name: "one piggyback", batches: 1},
		{name: "two piggybacks in one flush", batches: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
			session := streamer.shelf.getLobSession()
			for i := range test.batches {
				queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(byte(i)))
				if err := streamer.Push(ctx, newPing()); err != nil {
					t.Fatal(err)
				}
			}
			sent := session.inFlightFrees
			if len(sent) != test.batches {
				t.Fatalf("got %d frees in flight, want %d", len(sent), test.batches)
			}
			// This release happened after the final Push.
			queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(123))
			later := session.pendingFrees[0]
			if err := streamer.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			for _, entry := range sent {
				if _, found := session.temporary[entry.id]; found || entry.freeLocator != nil {
					t.Fatal("flush retained a sent locator or its ID")
				}
			}
			if len(session.inFlightFrees) != 0 || len(session.pendingFrees) != 1 {
				t.Fatalf("after flush got %d frees in flight and %d pending, want 0 and 1",
					len(session.inFlightFrees), len(session.pendingFrees))
			}
			if session.pendingFrees[0] != later || session.temporary[later.id] != later || later.freeLocator == nil {
				t.Fatal("flush did not preserve the later release")
			}
			if err := streamer.Push(ctx, newPing()); err != nil {
				t.Fatal(err)
			}
			if err := streamer.Flush(ctx); err != nil {
				t.Fatal(err)
			}
			if session.hasPendingFrees() || len(session.inFlightFrees) != 0 || len(session.temporary) != 0 {
				t.Fatal("the second flush left unfinished cleanup")
			}
		})
	}
}

// TestLobFree_BuildFailureKeepsPending verifies that an oversized batch
// stays pending without disturbing an earlier piggyback in the same request.
func TestLobFree_BuildFailureKeepsPending(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	streamer := newLobFreeTestStreamer(NewArrayDataBuffer(lobFreeTestBufferSize))
	session := streamer.shelf.getLobSession()
	queueTestTemporaryLOBFree(t, streamer.shelf, newTestTemporaryLocator(42))
	if err := streamer.Push(ctx, newPing()); err != nil {
		t.Fatal(err)
	}
	first := session.inFlightFrees[0]

	// Reuse one buffer to exceed the signed 32-bit payload limit without
	// allocating 2 GiB of locator data.
	entry := &tempLOB{ownership: lobTemporaryPerLocator, freeLocator: make([]byte, 1<<16)}
	batch := slices.Repeat([]*tempLOB{entry}, 1<<15)
	session.pendingFrees = batch
	requireErrorCode(t, streamer.Push(ctx, newPing()), oracleErrors.InvalidLOBBuffer)
	if !session.Active() || !slices.Equal(session.pendingFrees, batch) || streamer.outgoingMessages.Len() != 2 {
		t.Fatal("failed construction changed the session, pending frees or outgoing queue")
	}
	if len(session.inFlightFrees) != 1 || session.inFlightFrees[0] != first {
		t.Fatal("failed construction changed the earlier batch")
	}
}
