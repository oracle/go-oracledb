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
	"testing"
	"time"

	common2 "github.com/oracle/go-oracledb/v26/internal/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
)

func TestConnectionCloser_Close(t *testing.T) {
	t.Parallel()
	mockFac := &mockFactory{
		returnMsg: newOall18(),
		logger:    &common2.Odl,
	}
	mockStr := &mockStreamer{}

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
	checkout, err := connection.LOBCheckout()
	if err != nil {
		t.Fatalf("get checkout identity: %v", err)
	}
	handle := registerLOBBindTestHandle(t, shelf, internallob.BLOB)
	if err := connection.Close(); err != nil {
		t.Errorf("expected no error, got %v", err)
	}
	if checkout.Active() || handle.HandleLive() {
		t.Fatal("connection close retained live LOB state")
	}
	if handle, err := connection.CreateTemporaryLOB(t.Context(), internallob.BLOB); handle != nil || err == nil {
		t.Fatal("closed connection offered a new LOB session")
	}

	if !mockFac.getMsgForFuncCalled {
		t.Error("GetMessageForFunction not called")
	}
	if mockFac.msgType != TTIFUN || mockFac.funcType != logOff {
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

func TestConnectionCloser_CloseWithTimeout(t *testing.T) {
	t.Parallel()
	mockFac := &mockFactory{
		returnMsg: newOall18(),
		logger:    &common2.Odl,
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
	mockNs.sleepDuration, _ = time.ParseDuration("60s")

	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageFactory(mockFac)
	shelf.RegisterMessageStreamer(mockStr)

	connection := newTestConnection(shelf, nil, mockNs)

	// Clean error message so that connection close succeeds
	mockStr.pullMsg = &mockOer{}
	err := connection.Close()
	if err == nil {
		t.Fatalf("Expected timeout error")
	}

	if !mockFac.getMsgForFuncCalled {
		t.Error("GetMessageForFunction not called")
	}
	if mockFac.msgType != TTIFUN || mockFac.funcType != logOff {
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
	if mockNs.disconnectCalls.Load() == 0 {
		t.Errorf("Disconnect not called")
	}

}

// TestConnectionCloser_CloseUngracefully verifies that an ungraceful close
// skips TTC logoff, requests an NSFIMM network disconnect, and marks the
// connection closed.
func TestConnectionCloser_CloseUngracefully(t *testing.T) {
	t.Parallel()
	mockFac := &mockFactory{returnMsg: newOall18()}
	mockStr := &mockStreamer{}
	mockNs := &mockNetworkSession{}

	shelf := newShelf[common.MessageType]()
	shelf.RegisterMessageFactory(mockFac)
	shelf.RegisterMessageStreamer(mockStr)
	connection := newTestConnection(shelf, nil, mockNs)

	if err := connection.close(false); err != nil {
		t.Fatalf("close(false) error = %v, want nil", err)
	}

	if got := mockNs.disconnectCalls.Load(); got != 1 {
		t.Errorf("Disconnect calls = %d, want 1", got)
	}
	if got := mockNs.disconnectFlags.Load(); got != int32(common.NSFIMM) {
		t.Errorf("Disconnect flags = %#x, want %#x", got, common.NSFIMM)
	}
	if !connection._isClosed {
		t.Error("connection was not marked closed")
	}
	if mockFac.getMsgForFuncCalled || mockStr.pushCalled || mockStr.pullCalled {
		t.Error("ungraceful close performed TTC logoff")
	}
}
