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
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

const lobRegistryTestBufferSize = 4096

// newLobRegistryTestStreamer connects a real TTC streamer and marshaller to an
// in-memory transport so tests can inspect writes and control flush failures.
func newLobRegistryTestStreamer(buffer *ArrayBasedDataBuffer) *MessageStreamer {
	shelf := newShelf[common.MessageType]()
	marshaller := NewMarshalEngine(buffer, common.BIG_ENDIAN, [5]byte{Native, Universal, Universal, Universal, Universal})
	shelf.RegisterMarshaller(marshaller)
	streamer := NewMessageStreamer(shelf)
	shelf.RegisterMessageStreamer(streamer)
	return streamer
}

// lobRegistryFailingFunction uses a real TTC function header with a failing
// marshaller so Flush reaches the failure after writing the free piggyback.
type lobRegistryFailingFunction struct{ ttiFunHeader }

// MarshalTo simulates a failure while encoding the function carrying a free.
func (*lobRegistryFailingFunction) MarshalTo(context.Context, common.Marshaller) error {
	return errors.New("test marshal failure after LOB free")
}

// lobRegistryEventRecorder records stale-stream events.
type lobRegistryEventRecorder struct{ events []eventType }

// notify records an event posted during Flush.
func (recorder *lobRegistryEventRecorder) notify(event eventType, _ eventData) {
	recorder.events = append(recorder.events, event)
}

// TestLobReferenceRegistry_LastReleasePiggybacksBeforeNextFunction verifies the
// lifecycle of two TTC locators for the same temporary LOB.
//
// Checks:
//   - The first release clears only that locator's flags. With an alias still
//     live, the next TTC function queues without a free.
//   - The final release clears the last locator's flags and schedules cleanup
//     without an immediate TTC write. Repeated release succeeds.
//   - The next TTC function carries the array-free piggyback, which uses the
//     last locator's bytes as they were before its flags were cleared.
func TestLobReferenceRegistry_LastReleasePiggybacksBeforeNextFunction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	buffer := NewArrayDataBuffer(lobRegistryTestBufferSize)
	streamer := newLobRegistryTestStreamer(buffer)
	registry := streamer.shelf.lobState.lobReferenceRegistry
	firstAlias := newTestLobReferenceLocator(17)
	lastAlias := newTestLobReferenceLocator(17)
	firstReference := retainTestLob(t, registry, firstAlias)
	lastReference := retainTestLob(t, registry, lastAlias)

	if err := firstReference.Release(); err != nil {
		t.Fatalf("Release first alias: %v", err)
	}
	if firstAlias.isTemporaryLocator() || !lastAlias.isTemporaryLocator() {
		t.Fatal("first release should clear only the first alias's temporary flag")
	}
	pingWhileLive := newPing()
	if err := streamer.Push(ctx, pingWhileLive); err != nil {
		t.Fatalf("Push PING with a live alias: %v", err)
	}
	if got := streamer.outgoingMessages.Len(); got != 1 || streamer.outgoingMessages.Front().Value != pingWhileLive {
		t.Fatalf("with a live alias, outgoing queue has %d messages, want only PING", got)
	}

	// TTIRPA can refresh locator metadata between retain and release.
	lastAlias.locatorBytes[kolbLobIDOffset-1] = 0xA5
	wantLocator := lastAlias.Snapshot()
	if err := lastReference.Release(); err != nil {
		t.Fatalf("Release last alias: %v", err)
	}
	if lastAlias.isTemporaryLocator() {
		t.Fatal("last released alias still appears temporary")
	}
	if err := lastReference.Release(); err != nil {
		t.Fatalf("Repeat release of last alias: %v", err)
	}
	if streamer.outgoingMessages.Len() != 1 || buffer.currentWritePosition != 0 || buffer.hasBeenFlushed {
		t.Fatal("final release should leave the free pending until the next TTC function")
	}

	ordinary := newPing()
	if err := streamer.Push(ctx, ordinary); err != nil {
		t.Fatalf("Push PING after the final release: %v", err)
	}
	if got := streamer.outgoingMessages.Len(); got != 3 {
		t.Fatalf("outgoing queue has %d messages, want the earlier PING, the free, and the next PING", got)
	}
	next := streamer.outgoingMessages.Front().Next().Value
	piggyback, ok := next.(*tTIlob)
	if !ok {
		t.Fatalf("second message = %T, want a LOB-free piggyback", next)
	}
	if piggyback.GetMsgCode() != TTIPFN || piggyback.lobPayloadDefinition.operation != kplobArrayTmpFree {
		t.Fatalf("free message code/operation = %v/%v, want TTIPFN/kplobArrayTmpFree",
			piggyback.GetMsgCode(), piggyback.lobPayloadDefinition.operation)
	}
	if got := piggyback.lobPayloadDefinition.sourceLocator.locatorBytes; !bytes.Equal(got, wantLocator) {
		t.Fatalf("free locator = % X, want latest locator % X", got, wantLocator)
	}
	if streamer.outgoingMessages.Back().Value != ordinary {
		t.Fatal("next PING should follow the LOB-free piggyback")
	}
}

// TestLobReferenceRegistry_ArrayPiggybackMarshalsWithOrdinaryFunction verifies
// the streamer sends cleanup and its carrying function in the same flush.
//
// Checks:
//   - One batch is reserved after Push and cleared after Flush.
//   - The bytes written to the transport contain the free piggyback and its
//     locator, followed by a PING function header.
func TestLobReferenceRegistry_ArrayPiggybackMarshalsWithOrdinaryFunction(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	buffer := NewArrayDataBuffer(lobRegistryTestBufferSize)
	streamer := newLobRegistryTestStreamer(buffer)
	registry := streamer.shelf.lobState.lobReferenceRegistry
	loc := newTestLobReferenceLocator(71)
	wantLocator := loc.Snapshot()
	if err := registry.QueueFree(loc); err != nil {
		t.Fatalf("QueueFree: %v", err)
	}
	if err := streamer.Push(ctx, newPing()); err != nil {
		t.Fatalf("Push PING: %v", err)
	}
	if got := len(streamer.lobFreeBatches); got != 1 {
		t.Fatalf("tracked free batches before Flush = %d, want 1", got)
	}

	if err := streamer.Flush(ctx); err != nil {
		t.Fatalf("Flush free piggyback and PING: %v", err)
	}
	if got := len(streamer.lobFreeBatches); got != 0 {
		t.Fatalf("tracked free batches after Flush = %d, want 0", got)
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

// TestLobReferenceRegistry_PiggybackBatchesPendingLocators verifies batching
// when two different LOBs are pending a free.
//
// Checks:
//   - The next TTC function carries one array-free piggyback for both LOBs.
//   - Each locator appears exactly once, in either order.
func TestLobReferenceRegistry_PiggybackBatchesPendingLocators(t *testing.T) {
	t.Parallel()

	streamer := newLobRegistryTestStreamer(NewArrayDataBuffer(lobRegistryTestBufferSize))
	registry := streamer.shelf.lobState.lobReferenceRegistry
	first := newTestLobReferenceLocator(111)
	second := newTestLobReferenceLocator(112)
	firstSnapshot := first.Snapshot()
	secondSnapshot := second.Snapshot()
	for _, loc := range []*locator{first, second} {
		if err := registry.QueueFree(loc); err != nil {
			t.Fatalf("QueueFree: %v", err)
		}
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

// TestLobReferenceRegistry_DrainBeforeMarshalRestoresPendingFree verifies
// draining an unflushed queue makes its free eligible for retry.
//
// Checks:
//   - Retain rejects another alias while the free piggyback is queued.
//   - Drain removes both queued messages and leaves the session usable.
//   - The next TTC function reserves and queues the same free again.
func TestLobReferenceRegistry_DrainBeforeMarshalRestoresPendingFree(t *testing.T) {
	ctx := context.Background()
	streamer := newLobRegistryTestStreamer(NewArrayDataBuffer(lobRegistryTestBufferSize))
	state := streamer.shelf.lobState
	registry := state.lobReferenceRegistry
	const lobSeed = 120
	loc := newTestLobReferenceLocator(lobSeed)
	wantLocator := loc.Snapshot()
	if err := registry.QueueFree(loc); err != nil {
		t.Fatalf("QueueFree: %v", err)
	}
	if err := streamer.Push(ctx, newPing()); err != nil {
		t.Fatalf("Push PING: %v", err)
	}
	ref, err := registry.Retain(newTestLobReferenceLocator(lobSeed))
	requireErrorCode(t, err, oracleErrors.InternalError)
	if ref != nil {
		t.Fatalf("Retain during reservation returned reference %v", ref)
	}
	if got := streamer.outgoingMessages.Len(); got != 2 {
		t.Fatalf("outgoing queue after rejected Retain has %d messages, want the free and PING", got)
	}

	_, drained := streamer.Drain(ctx, common.OUT)
	if drained != 2 || streamer.outgoingMessages.Len() != 0 || len(streamer.lobFreeBatches) != 0 {
		t.Fatalf("Drain removed %d messages and left %d messages and %d batches, want 2 removed and none left",
			drained, streamer.outgoingMessages.Len(), len(streamer.lobFreeBatches))
	}
	if state.isInvalid() {
		t.Fatal("draining an unflushed queue invalidated the session")
	}
	if err := streamer.Push(ctx, newPing()); err != nil {
		t.Fatalf("Push PING after Drain: %v", err)
	}
	front := streamer.outgoingMessages.Front()
	if got := streamer.outgoingMessages.Len(); got != 2 {
		t.Fatalf("outgoing queue after retry has %d messages, want the restored free and PING", got)
	}
	batch := streamer.lobFreeBatches[front]
	if len(streamer.lobFreeBatches) != 1 || batch == nil || !bytes.Equal(batch.Payload(), wantLocator) {
		t.Fatalf("retry should track one free batch for the original locator % X, got %v", wantLocator, batch)
	}
}

// TestLobReferenceRegistry_FlushFailureDiscardsFrees verifies an uncertain
// write invalidates the LOB session, reports a stale stream, and drops the
// queued messages and tracked free so Drain cannot restore it.
//
// Cases:
//   - The buffer rejects the first byte of the piggyback header.
//   - The header is written, then encoding the free itself fails.
//   - The free is encoded, then encoding the carrying function fails.
//   - Both messages are encoded, then the transport flush fails.
func TestLobReferenceRegistry_FlushFailureDiscardsFrees(t *testing.T) {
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
			bufferSize:          lobRegistryTestBufferSize,
			failFunctionMarshal: true,
			wantBufferedLocator: true,
		},
		{
			name:                "transport flush",
			bufferSize:          lobRegistryTestBufferSize,
			failTransportFlush:  true,
			wantBufferedLocator: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			buffer := NewArrayDataBuffer(test.bufferSize)
			buffer.returnFlushError = test.failTransportFlush
			streamer := newLobRegistryTestStreamer(buffer)
			shelf := streamer.shelf
			registry := shelf.lobState.lobReferenceRegistry
			recorder := &lobRegistryEventRecorder{}
			shelf.getEventService().register(recorder, streamerStaleEvent)

			loc := newTestLobReferenceLocator(121)
			wantLocator := loc.Snapshot()
			if err := registry.QueueFree(loc); err != nil {
				t.Fatalf("QueueFree: %v", err)
			}
			ordinary := newPing()
			if test.failFunctionMarshal {
				ordinary = &lobRegistryFailingFunction{ttiFunHeader: ttiFunHeader{_funcType: ping}}
			}
			if err := streamer.Push(ctx, ordinary); err != nil {
				t.Fatalf("Push carrying function: %v", err)
			}

			requireErrorCode(t, streamer.Flush(ctx), oracleErrors.StreamerWriteError)
			encoded := buffer.bytes[:buffer.currentWritePosition]
			if got := bytes.Contains(encoded, wantLocator); got != test.wantBufferedLocator {
				t.Fatalf("buffered locator = %t, want %t (buffer % X)", got, test.wantBufferedLocator, encoded)
			}
			if buffer.hasBeenFlushed != test.failTransportFlush {
				t.Fatalf("transport flush attempted = %t, want %t", buffer.hasBeenFlushed, test.failTransportFlush)
			}
			if !shelf.lobState.isInvalid() {
				t.Fatal("failed flush left the LOB session usable")
			}
			if len(recorder.events) != 1 || recorder.events[0] != streamerStaleEvent {
				t.Fatalf("events = %v, want one stale-stream event", recorder.events)
			}
			if len(streamer.lobFreeBatches) != 0 || streamer.outgoingMessages.Len() != 0 {
				t.Fatal("failed flush left outgoing messages or tracked free batches")
			}
			streamer.Drain(ctx, common.OUT)
			if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
				t.Fatalf("ReserveFrees after failure and Drain = (%v, %v), want no pending free", batch, err)
			}
		})
	}
}

// TestLobReferenceRegistry_PiggybackIsNotRestoredAfterMainResponseFailure
// verifies that reading the ordinary function's response does not affect a
// free whose transport flush already succeeded.
//
// Checks:
//   - A successful flush removes the free's reservation before reading.
//   - A read failure leaves no free eligible for retry.
func TestLobReferenceRegistry_PiggybackIsNotRestoredAfterMainResponseFailure(t *testing.T) {
	ctx := context.Background()
	buffer := NewArrayDataBuffer(lobRegistryTestBufferSize)
	streamer := newLobRegistryTestStreamer(buffer)
	registry := streamer.shelf.lobState.lobReferenceRegistry
	if err := registry.QueueFree(newTestLobReferenceLocator(123)); err != nil {
		t.Fatalf("QueueFree: %v", err)
	}
	if err := streamer.Push(ctx, newPing()); err != nil {
		t.Fatalf("Push PING: %v", err)
	}
	if err := streamer.Flush(ctx); err != nil {
		t.Fatalf("Flush free and PING: %v", err)
	}
	if len(registry.entries) != 0 {
		t.Fatal("successful flush left a registry entry for the freed LOB")
	}

	// Skip the outbound bytes to simulate EOF before the PING response arrives.
	buffer.currentReadPosition = buffer.currentWritePosition
	_, err := streamer.Pull(ctx, TTIOER)
	requireErrorCode(t, err, oracleErrors.StreamerReadError)
	if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
		t.Fatalf("ReserveFrees after response failure = (%v, %v), want no pending free", batch, err)
	}
}

// TestLobReferenceRegistry_PiggybackPreservesExistingPiggybackOrdering verifies
// an existing cursor-close piggyback keeps its place in the outgoing queue.
//
// Checks:
//   - Queueing the cursor-close piggyback leaves the LOB free pending.
//   - The next TTC function appends the LOB-free piggyback and then PING.
func TestLobReferenceRegistry_PiggybackPreservesExistingPiggybackOrdering(t *testing.T) {
	ctx := context.Background()
	streamer := newLobRegistryTestStreamer(NewArrayDataBuffer(lobRegistryTestBufferSize))
	registry := streamer.shelf.lobState.lobReferenceRegistry
	if err := registry.QueueFree(newTestLobReferenceLocator(125)); err != nil {
		t.Fatalf("QueueFree: %v", err)
	}
	cursorClose := newOcca().(*tTIOcca)
	cursorClose.setCursorIDs([]common.UB4{1})
	if err := streamer.Push(ctx, cursorClose); err != nil {
		t.Fatalf("Push cursor-close piggyback: %v", err)
	}
	if got := streamer.outgoingMessages.Len(); got != 1 || len(streamer.lobFreeBatches) != 0 {
		t.Fatalf("after cursor close, outgoing queue has %d messages and %d free batches, want 1 message and no free batch",
			got, len(streamer.lobFreeBatches))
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

// TestLobReferenceRegistry_LogoffDiscardsFrees verifies LOGOFF drops local
// LOB cleanup and invalidates the LOB session.
//
// Cases:
//   - A pending free is discarded, leaving LOGOFF as the only queued message.
//   - A queued free is removed before the overflow check can flush it. The
//     earlier ordinary functions stay in order ahead of LOGOFF.
func TestLobReferenceRegistry_LogoffDiscardsFrees(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		queuedFunctions int
	}{
		{name: "pending free"},
		{name: "queued free above overflow limit", queuedFunctions: outgoingMessagesListMaxLength},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			buffer := NewArrayDataBuffer(lobRegistryTestBufferSize)
			streamer := newLobRegistryTestStreamer(buffer)
			state := streamer.shelf.lobState
			registry := state.lobReferenceRegistry
			if err := registry.QueueFree(newTestLobReferenceLocator(89)); err != nil {
				t.Fatalf("QueueFree: %v", err)
			}
			ordinary := make([]common.Message[common.MessageType], test.queuedFunctions)
			for i := range ordinary {
				ordinary[i] = newPing()
				if err := streamer.Push(ctx, ordinary[i]); err != nil {
					t.Fatalf("Push PING %d: %v", i+1, err)
				}
			}
			if test.queuedFunctions > 0 && streamer.outgoingMessages.Len() != outgoingMessagesListMaxLength+1 {
				t.Fatal("queue must be one message above the limit before LOGOFF")
			}

			logoff := newLogOff()
			if err := streamer.Push(ctx, logoff); err != nil {
				t.Fatalf("Push LOGOFF: %v", err)
			}
			if buffer.hasBeenFlushed || buffer.currentWritePosition != 0 {
				t.Fatal("queue wrote to the transport while pushing LOGOFF")
			}
			if got, want := streamer.outgoingMessages.Len(), len(ordinary)+1; got != want {
				t.Fatalf("outgoing queue after LOGOFF has %d messages, want %d", got, want)
			}
			queued := streamer.outgoingMessages.Front()
			for _, want := range ordinary {
				if queued.Value != want {
					t.Fatal("LOGOFF changed the order of queued ordinary functions")
				}
				queued = queued.Next()
			}
			if queued.Value != logoff {
				t.Fatal("LOGOFF should be the last queued message")
			}
			if len(streamer.lobFreeBatches) != 0 || !state.isInvalid() {
				t.Fatal("LOGOFF should clear tracked free batches and invalidate the LOB session")
			}
			if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
				t.Fatalf("ReserveFrees after LOGOFF = (%v, %v), want no pending free", batch, err)
			}
		})
	}
}
