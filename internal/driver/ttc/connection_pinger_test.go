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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/driver/common"
)

func TestConnectionPinger_Ping(t *testing.T) {
	t.Parallel()
	mockFac := &mockFactory{
		returnMsg: NewOall18(),
	}
	mockStr := &mockStreamer{
		pullMsg: &mockOer{err: nil},
	}

	mockNs := &mockNetworkSession{
		disconnectErr: nil,
		sleepDuration: 0,
		cancelErr:     nil,
	}
	mockNs.disconnectCalls.Store(0)
	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageFactory(mockFac)
	shelf.RegisterMessageStreamer(mockStr)

	connection := newTestConnection(shelf, nil, mockNs)

	// Clean error message so that connection close succeeds
	mockStr.pullMsg = &mockOer{}
	err := connection.Ping(context.Background())
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	if !mockFac.getMsgForFuncCalled {
		t.Error("GetMessageForFunction not called")
	}
	if mockFac.msgType != TTIFUN || mockFac.funcType != ping {
		t.Errorf("GetMessageForFunction called with wrong params: got %v, %v want TTIFUN, logOff", mockFac.msgType, mockFac.funcType)
	}

	if !mockStr.pushCalled {
		t.Error("Push not called")
	}
	msg := *(mockStr.pushedMsg.Front().Value.(*common.Message[common.MessageType]))
	if msg != mockFac.returnMsg {
		t.Error("Push called with wrong message")
	}

	if !mockStr.pullCalled {
		t.Error("Pull not called")
	}
	if len(mockStr.pullTypes) != 2 || (mockStr.pullTypes[0] != TTIOER && mockStr.pullTypes[1] != TTISTA) {
		t.Errorf("Pull called with wrong types: got %v want [TTIOER, TTISTA]", mockStr.pullTypes)
	}

}

func TestConnectionPinger_IsValid(t *testing.T) {
	t.Parallel()
	mockFac := &mockFactory{
		returnMsg: NewOall18(),
	}
	mockStr := &mockStreamer{
		pullMsg: &mockOer{err: nil},
	}

	mockNs := &mockNetworkSession{
		disconnectErr: nil,
		sleepDuration: 0,
		cancelErr:     nil,
		inband:        false,
	}
	mockNs.disconnectCalls.Store(0)
	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageFactory(mockFac)
	shelf.RegisterMessageStreamer(mockStr)

	connection := newTestConnection(shelf, nil, mockNs)

	isValid := connection.IsValid()
	if !isValid {
		t.Errorf("Connection should be valid")
	}
	if got := mockStr.pushedMsg.Len(); got != 0 {
		t.Errorf("pushed message count = %d, want 0 when session-state operations are unsupported", got)
	}

}

// TestConnectionPinger_IsValidWaitsForCancellation verifies that IsValid waits
// for statement cancellation to finish before running request-end callbacks.
func TestConnectionPinger_IsValidWaitsForCancellation(t *testing.T) {
	t.Parallel()
	const completionDelay = 10 * time.Millisecond
	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageStreamer(&mockStreamer{})
	connection := newTestConnection(shelf, nil, &mockNetworkSession{})
	done := make(chan struct{})
	connection._cancelDone = done
	go func() {
		time.Sleep(completionDelay)
		close(done)
	}()

	connection._requestEndCallbacks = []*requestBoundaryCallback{{
		description: "verify cancellation has completed",
		function: func(context.Context) error {
			select {
			case <-done:
				return nil
			default:
				return errors.New("request-end callback ran before cancellation completed")
			}
		},
	}}
	if !connection.IsValid() {
		t.Fatal("IsValid() = false, want true after cancellation completes")
	}
}

// TestConnectionPinger_IsValidTimesOutWaitingForCancellation verifies that
// IsValid returns false without running callbacks if cancellation never ends.
func TestConnectionPinger_IsValidTimesOutWaitingForCancellation(t *testing.T) {
	t.Parallel()
	done := make(chan struct{})
	defer close(done)
	conn := &connection{_state: valid, _cancelDone: done}
	callbackCalled := false
	conn._requestEndCallbacks = []*requestBoundaryCallback{{
		description: "must not run after cancellation timeout",
		function: func(context.Context) error {
			callbackCalled = true
			return nil
		},
	}}

	result := make(chan bool, 1)
	go func() {
		result <- conn.isValidWithTimeout(10 * time.Millisecond)
	}()
	select {
	case valid := <-result:
		if valid {
			t.Fatal("IsValid() = true while cancellation is still active, want false")
		}
	case <-time.After(time.Second):
		t.Fatal("IsValid() did not return after its timeout")
	}
	if callbackCalled {
		t.Fatal("request-end callback ran even though cancellation timed out")
	}
}

// TestConnectionPinger_IsValidPushesRequestEnd verifies that IsValid queues the
// end-request boundary and rejects the connection if queuing fails.
func TestConnectionPinger_IsValidPushesRequestEnd(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                   string
		explicitBoundSupported bool
		pushErr                error
		wantValid              bool
		wantFlags              common.UB8
	}{
		{
			name:                   "explicit bound supported",
			explicitBoundSupported: true,
			wantValid:              true,
			wantFlags:              common.UB8(sessionStateExplBound | sessionStateRequestEnd),
		},
		{
			name:      "explicit bound unsupported",
			wantValid: true,
			wantFlags: common.UB8(sessionStateRequestEnd),
		},
		{
			name:                   "push failure invalidates connection",
			explicitBoundSupported: true,
			pushErr:                fmt.Errorf("push failed"),
			wantValid:              false,
			wantFlags:              common.UB8(sessionStateExplBound | sessionStateRequestEnd),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			connection, streamer := newSessionStateTestConnection(18, common.Capability{IsSet: true}, tt.explicitBoundSupported)
			streamer.pushErr = tt.pushErr

			if got := connection.IsValid(); got != tt.wantValid {
				t.Fatalf("IsValid() = %t, want %t", got, tt.wantValid)
			}
			got := pushedSessionStateFlags(t, streamer)
			if len(got) != 1 || got[0] != tt.wantFlags {
				t.Fatalf("pushed flags = %v, want [%d]", got, tt.wantFlags)
			}
		})
	}
}

func TestConnectionPinger_IsValidWithInband(t *testing.T) {
	t.Parallel()
	mockFac := &mockFactory{
		returnMsg: NewOall18(),
	}
	mockStr := &mockStreamer{
		pullMsg: &mockOer{err: fmt.Errorf("an error occurred")},
	}

	mockNs := &mockNetworkSession{
		disconnectErr: nil,
		sleepDuration: 0,
		cancelErr:     nil,
		inband:        true,
	}
	mockNs.disconnectCalls.Store(0)
	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageFactory(mockFac)
	shelf.RegisterMessageStreamer(mockStr)

	connection := newTestConnection(shelf, nil, mockNs)

	isValid := connection.IsValid()
	if isValid {
		t.Errorf("Connection should be invalid")
	}

}

// TestConnectionValidator_RollsBackActiveTransaction verifies that IsValid runs
// the request-end rollback callback for a transaction reported as active by the
// server without unregistering it until an end-of-call status confirms it ended.
func TestConnectionValidator_RollsBackActiveTransaction(t *testing.T) {
	t.Parallel()

	streamer := &mockStreamer{pullMsg: &mockOer{}}
	connection := newTransactionTestConnection(streamer)
	connection.sessCtx = common.NewSessionContext()
	connection.ns = &mockNetworkSession{
		inband: false,
	}
	callbacks := buildRequestBoundaryCallbacks(connection)
	connection.initializeRequestBoundaryCallbacks(callbacks.requestStartCallbacks, callbacks.requestEndCallbacks)
	transaction := newTransaction(connection, context.Background())
	transaction.transactionState(transactionStartedServer)
	connection.shelf.registerTransaction(transaction)

	if !connection.IsValid() {
		t.Fatalf("IsValid should have returned true")
	}

	assertTransactionFunction(t, streamer, common.SB4(otxenAbort), k2cmdAbort)
	if !connection.shelf.isInTransaction() {
		t.Fatal("rollback without end-of-call status unregistered the transaction")
	}
}

// TestConnectionValidator_RollbackFailureInvalidatesConnection verifies that a
// failed rollback prevents a connection from being returned to the pool.
func TestConnectionValidator_RollbackFailureInvalidatesConnection(t *testing.T) {
	t.Parallel()

	streamer := &mockStreamer{pullMsg: &mockOer{err: errors.New("rollback failed")}}
	connection := newTransactionTestConnection(streamer)
	connection.sessCtx = common.NewSessionContext()
	connection.ns = &mockNetworkSession{
		inband: false,
	}
	callbacks := buildRequestBoundaryCallbacks(connection)
	connection.initializeRequestBoundaryCallbacks(callbacks.requestStartCallbacks, callbacks.requestEndCallbacks)
	transaction := newTransaction(connection, context.Background())
	transaction.transactionState(transactionStartedServer)
	connection.shelf.registerTransaction(transaction)

	if connection.IsValid() {
		t.Fatalf("IsValid should be false")
	}
}
