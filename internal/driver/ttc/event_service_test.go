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
)

// testEventListener records received events for event service tests.
type testEventListener struct {
	events []eventType
	data   []eventData
}

type noopEventListener struct{}

func (*noopEventListener) notify(eventType, eventData) {}

// notify appends the received event to the listener history.
//
// Parameters:
//   - event: the event type posted by the event service.
//
// Returns: none.
func (l *testEventListener) notify(event eventType, e eventData) {
	l.events = append(l.events, event)
	l.data = append(l.data, e)
}

// TestEventServiceRegisterAndPost verifies that the event service notifies only
// listeners registered for the posted event type.
//
// Parameters:
//   - t: the active test handle.
//
// Returns: none.
func TestEventServiceRegisterAndPost(t *testing.T) {
	t.Parallel()

	service := newEventService()
	listener := &testEventListener{}

	service.register(listener, connectionStateChangedEvent)
	service.post(streamerStaleEvent, nil)
	if len(listener.events) != 0 {
		t.Fatalf("listener received unregistered event: %v", listener.events)
	}

	service.post(connectionStateChangedEvent, cancellingExecution)
	if len(listener.events) != 1 || listener.events[0] != connectionStateChangedEvent {
		t.Fatalf("listener events = %v, want [%v]", listener.events, connectionStateChangedEvent)
	}
	if got, ok := listener.data[0].(connectionState); !ok || got != cancellingExecution {
		t.Fatalf("listener state = %v, want %v", listener.data[0], cancellingExecution)
	}
}

// TestEventServicePostPreservesData verifies that posted event data reaches
// the registered listener unchanged.
func TestEventServicePostPreservesData(t *testing.T) {
	t.Parallel()

	service := newEventService()
	listener := &testEventListener{}
	marker := &struct{}{}

	service.register(listener, sessionPropertiesUpdateEvent)
	service.post(sessionPropertiesUpdateEvent, marker)

	if len(listener.data) != 1 || listener.data[0] != marker {
		t.Fatalf("listener data = %v, want marker", listener.data)
	}
}

// TestEventServiceUnregister verifies that unregister removes the target
// listener without affecting other listeners or event types.
func TestEventServiceUnregister(t *testing.T) {
	t.Parallel()

	service := newEventService()
	listener := &testEventListener{}
	otherListener := &testEventListener{}

	service.register(listener, connectionStateChangedEvent)
	service.register(otherListener, connectionStateChangedEvent)
	service.register(listener, sessionPropertiesUpdateEvent)
	service.unregister(listener, connectionStateChangedEvent)

	service.post(connectionStateChangedEvent, cancellingExecution)
	service.post(sessionPropertiesUpdateEvent, nil)

	if len(listener.events) != 1 || listener.events[0] != sessionPropertiesUpdateEvent {
		t.Fatalf("unregistered listener events = %v, want [%v]", listener.events, sessionPropertiesUpdateEvent)
	}
	if len(otherListener.events) != 1 || otherListener.events[0] != connectionStateChangedEvent {
		t.Fatalf("other listener events = %v, want [%v]", otherListener.events, connectionStateChangedEvent)
	}
}

// TestEventServiceUnregisterRemovesDuplicates verifies that unregister removes
// every matching registration in one call.
func TestEventServiceUnregisterRemovesDuplicates(t *testing.T) {
	t.Parallel()

	service := newEventService()
	listener := &testEventListener{}
	otherListener := &testEventListener{}

	service.register(listener, connectionStateChangedEvent)
	service.register(listener, connectionStateChangedEvent)
	service.register(otherListener, connectionStateChangedEvent)
	service.register(listener, connectionStateChangedEvent)
	service.unregister(listener, connectionStateChangedEvent)
	service.post(connectionStateChangedEvent, cancellingExecution)

	if len(listener.events) != 0 {
		t.Fatalf("listener received event after unregister removed all registrations: %v", listener.events)
	}
	if len(otherListener.events) != 1 || otherListener.events[0] != connectionStateChangedEvent {
		t.Fatalf("other listener events = %v, want [%v]", otherListener.events, connectionStateChangedEvent)
	}
}

// TestEventServiceUnregisterNoopCases verifies that unregister is safe when
// given a nil listener, an unregistered listener, or an event with no listeners.
func TestEventServiceUnregisterNoopCases(t *testing.T) {
	t.Parallel()

	service := newEventService()
	listener := &testEventListener{}
	otherListener := &testEventListener{}

	service.register(listener, connectionStateChangedEvent)
	service.unregister(nil, connectionStateChangedEvent)
	service.unregister(otherListener, connectionStateChangedEvent)
	service.unregister(listener, streamerStaleEvent)
	service.post(connectionStateChangedEvent, cancellingExecution)

	if len(listener.events) != 1 || listener.events[0] != connectionStateChangedEvent {
		t.Fatalf("registered listener events after no-op unregister calls = %v, want [%v]", listener.events, connectionStateChangedEvent)
	}
	if len(otherListener.events) != 0 {
		t.Fatalf("unregistered listener received event: %v", otherListener.events)
	}
}

// TestEventServiceUnregisterLastListener verifies that removing the last
// registration deletes the event entry and that repeated removal is safe.
func TestEventServiceUnregisterLastListener(t *testing.T) {
	t.Parallel()

	service := newEventService()
	listener := &testEventListener{}

	service.register(listener, connectionStateChangedEvent)
	service.unregister(listener, connectionStateChangedEvent)
	service.unregister(listener, connectionStateChangedEvent)

	if _, ok := service.listeners[connectionStateChangedEvent]; ok {
		t.Fatal("event entry remains after removing its last listener")
	}
	service.post(connectionStateChangedEvent, cancellingExecution)
	if len(listener.events) != 0 {
		t.Fatalf("listener received event after unregister: %v", listener.events)
	}
}
