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
	"errors"
	"testing"

	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// testReferenceLocator supplies stable identity and mutable locator bytes for
// registry state-transition tests.
type testReferenceLocator struct {
	identity string
	bytes    []byte
	released bool
	err      error
}

// Snapshot returns a copy of the test locator's current bytes.
func (locator *testReferenceLocator) Snapshot() []byte {
	return append([]byte(nil), locator.bytes...)
}

// MarkReleased records local release without changing the test locator bytes.
func (locator *testReferenceLocator) MarkReleased() { locator.released = true }

// LOBID returns the test identity or its configured error.
func (locator *testReferenceLocator) LOBID() (lobID, error) {
	return testLobID(locator.identity), locator.err
}

// testLobID uses a short label to make registry test fixtures readable.
func testLobID(label string) lobID {
	var id lobID
	copy(id[:], label)
	return id
}

// retainTestLob retains a locator needed to set up a registry test.
func retainTestLob(t *testing.T, registry *lobReferenceRegistry, loc trackedLobLocator) *lobReference {
	t.Helper()
	reference, err := registry.Retain(loc)
	if err != nil || reference == nil {
		t.Fatalf("Retain = (%v, %v), want a reference", reference, err)
	}
	return reference
}

// reserveTestLobFrees reserves a batch when the test expects pending frees.
func reserveTestLobFrees(t *testing.T, registry *lobReferenceRegistry) *lobFreeBatch {
	t.Helper()
	batch, err := registry.ReserveFrees()
	if err != nil || batch == nil {
		t.Fatalf("ReserveFrees = (%v, %v), want a batch", batch, err)
	}
	return batch
}

// TestLobReferenceRegistry_RejectsInvalidLocators verifies Retain leaves the
// registry empty when a locator cannot supply its ID.
//
// Cases:
//   - Reject a nil *locator.
//   - Propagate a locator's LOBID error to the caller.
func TestLobReferenceRegistry_RejectsInvalidLocators(t *testing.T) {
	t.Parallel()

	identityErr := errors.New("identity unavailable")
	tests := []struct {
		name      string
		locator   trackedLobLocator
		wantError error
	}{
		{name: "typed nil locator", locator: (*locator)(nil)},
		{name: "identity error", locator: &testReferenceLocator{identity: "bad", err: identityErr}, wantError: identityErr},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := newLobReferenceRegistry()
			reference, err := registry.Retain(test.locator)
			if reference != nil {
				t.Fatalf("Retain returned reference %v for an invalid locator", reference)
			}
			if test.wantError == nil {
				requireErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			} else if !errors.Is(err, test.wantError) {
				t.Fatalf("Retain error = %v, want %v", err, test.wantError)
			}
			if len(registry.entries) != 0 || registry.unreservedFreeCount != 0 {
				t.Fatal("invalid locator changed registry state")
			}
		})
	}
}

// TestLobReferenceRegistry_Discard verifies discarding a registry clears its
// entries and rejects future retains.
//
// Cases:
//   - An active reference returns LobValueInvalidated on its first release.
//   - An already released reference can be released again, and its pending
//     free is dropped.
func TestLobReferenceRegistry_Discard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		releaseBeforeDiscard bool
	}{
		{name: "active reference"},
		{name: "pending free", releaseBeforeDiscard: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			registry := newLobReferenceRegistry()
			reference := retainTestLob(t, registry, &testReferenceLocator{identity: "owned", bytes: []byte("locator")})
			if test.releaseBeforeDiscard {
				if err := reference.Release(); err != nil {
					t.Fatalf("Release before discard: %v", err)
				}
			}

			registry.Discard()
			err := reference.Release()
			if !test.releaseBeforeDiscard {
				requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
			} else if err != nil {
				t.Fatalf("Repeat release after discard: %v", err)
			}
			ref, err := registry.Retain(&testReferenceLocator{identity: "owned", bytes: []byte("locator")})
			requireErrorCode(t, err, oracleErrors.LobValueInvalidated)
			if ref != nil {
				t.Fatalf("Retain after discard returned reference %v", ref)
			}
			if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
				t.Fatalf("ReserveFrees after discard = (%v, %v), want no pending free", batch, err)
			}
			if len(registry.entries) != 0 {
				t.Fatal("Discard left registry entries")
			}
		})
	}
}

// TestLobReferenceRegistry_IgnoresStaleBatches verifies a restored batch loses
// ownership of the entries it reserved.
//
// Cases:
//   - A live alias stays usable after late completion or restore.
//   - A newer reservation can still be restored after a stale batch is handled.
//   - Late completion or restore after a successful flush leaves the registry empty.
func TestLobReferenceRegistry_IgnoresStaleBatches(t *testing.T) {
	t.Parallel()

	registry := newLobReferenceRegistry()
	reference := retainTestLob(t, registry, &testReferenceLocator{identity: "owned", bytes: []byte("locator")})
	if err := reference.Release(); err != nil {
		t.Fatalf("Release initial reference: %v", err)
	}
	staleBatch := reserveTestLobFrees(t, registry)
	registry.RestoreFrees(staleBatch)

	alias := retainTestLob(t, registry, &testReferenceLocator{identity: "owned", bytes: []byte("alias")})
	registry.RemoveFlushedFrees(staleBatch)
	registry.RestoreFrees(staleBatch)
	if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
		t.Fatalf("ReserveFrees with live alias = (%v, %v), want no pending free", batch, err)
	}
	if err := alias.Release(); err != nil {
		t.Fatalf("Release live alias: %v", err)
	}

	newBatch := reserveTestLobFrees(t, registry)
	registry.RemoveFlushedFrees(staleBatch)
	registry.RestoreFrees(staleBatch)
	if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
		t.Fatalf("ReserveFrees after stale restore = (%v, %v), want newer batch to stay reserved", batch, err)
	}
	registry.RestoreFrees(newBatch)
	flushBatch := reserveTestLobFrees(t, registry)
	registry.RemoveFlushedFrees(flushBatch)

	registry.RemoveFlushedFrees(staleBatch)
	registry.RestoreFrees(staleBatch)
	if len(registry.entries) != 0 || registry.unreservedFreeCount != 0 {
		t.Fatal("Stale batch changed registry state after the free was flushed")
	}
}

// TestLobReferenceRegistry_ReferenceCountDefersFreeUntilLastAlias verifies a free
// is deferred until the final owner releases the LOB.
//
// Checks:
//   - Releasing the first alias leaves the second live and queues no free.
//   - The final release schedules a free using the alias's latest locator bytes.
//   - Completing that batch leaves no pending free.
func TestLobReferenceRegistry_ReferenceCountDefersFreeUntilLastAlias(t *testing.T) {
	registry := newLobReferenceRegistry()
	first := &testReferenceLocator{identity: "same-lob", bytes: []byte("first-locator")}
	second := &testReferenceLocator{identity: "same-lob", bytes: []byte("second-locator")}
	firstReference := retainTestLob(t, registry, first)
	secondReference := retainTestLob(t, registry, second)

	if err := firstReference.Release(); err != nil {
		t.Fatalf("release first: %v", err)
	}
	if !first.released || second.released {
		t.Fatal("release did not invalidate only the released alias")
	}
	if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
		t.Fatalf("reserve after first release = %v, %v; want no pending free", batch, err)
	}

	second.bytes = []byte("latest-locator")
	if err := secondReference.Release(); err != nil {
		t.Fatalf("release second: %v", err)
	}
	if !second.released {
		t.Fatal("last released alias was not invalidated")
	}
	batch := reserveTestLobFrees(t, registry)
	if got := batch.Payload(); !bytes.Equal(got, second.bytes) {
		t.Fatalf("free payload = %q, want %q", got, second.bytes)
	}
	registry.RemoveFlushedFrees(batch)
	if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
		t.Fatalf("reserve after completing the batch = %v, %v; want no pending free", batch, err)
	}
}

// TestLobReferenceRegistry_RestoreAllowsRetryAndRetain verifies a restored free
// can be canceled by a new owner.
//
// Checks:
//   - Retain rejects a locator while its free is reserved.
//   - Restoring the batch lets a new alias retain the LOB and cancel the free.
//   - Releasing that alias schedules a new free with its locator bytes.
func TestLobReferenceRegistry_RestoreAllowsRetryAndRetain(t *testing.T) {
	registry := newLobReferenceRegistry()
	reference := retainTestLob(t, registry, &testReferenceLocator{identity: "retry", bytes: []byte("locator")})
	if err := reference.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	batch := reserveTestLobFrees(t, registry)
	newAlias := &testReferenceLocator{identity: "retry", bytes: []byte("new-locator")}
	ref, err := registry.Retain(newAlias)
	requireErrorCode(t, err, oracleErrors.InternalError)
	if ref != nil {
		t.Fatalf("retain during reservation returned reference %v", ref)
	}

	registry.RestoreFrees(batch)
	newReference := retainTestLob(t, registry, newAlias)
	if batch, err := registry.ReserveFrees(); err != nil || batch != nil {
		t.Fatalf("reserve after new alias = %v, %v; want no pending free", batch, err)
	}
	if err := newReference.Release(); err != nil {
		t.Fatalf("release new alias: %v", err)
	}
	batch = reserveTestLobFrees(t, registry)
	if got := batch.Payload(); !bytes.Equal(got, newAlias.bytes) {
		t.Fatalf("free payload after new alias release = %q, want %q", got, newAlias.bytes)
	}
}

// TestLobReferenceRegistry_ReleaseUsesOwningRegistry verifies that a reference
// can release only its own registry's LOB.
//
// Checks:
//   - The free appears in the issuing registry even when another registry
//     holds the same LOB ID.
//   - Repeating the release succeeds and leaves the reservation intact.
func TestLobReferenceRegistry_ReleaseUsesOwningRegistry(t *testing.T) {
	owner := newLobReferenceRegistry()
	other := newLobReferenceRegistry()
	reference := retainTestLob(t, owner, &testReferenceLocator{identity: "owned", bytes: []byte("locator")})
	otherReference := retainTestLob(t, other, &testReferenceLocator{identity: "owned", bytes: []byte("other locator")})

	if err := reference.Release(); err != nil {
		t.Fatalf("owner release: %v", err)
	}
	batch := reserveTestLobFrees(t, owner)
	if batch, err := other.ReserveFrees(); err != nil || batch != nil {
		t.Fatalf("other registry pending frees = %v, %v, want none", batch, err)
	}
	if err := reference.Release(); err != nil {
		t.Fatalf("idempotent release: %v", err)
	}
	if entry := owner.entries[reference.id]; entry == nil || entry.reservedFreeBatch != batch {
		t.Fatal("repeated release changed the original reservation")
	}
	if err := otherReference.Release(); err != nil {
		t.Fatalf("release in other registry: %v", err)
	}
}

// TestLobReferenceRegistry_FreeBatchPayloadReturnsCopy verifies callers cannot mutate the stored
// locator bytes through the payload accessor.
func TestLobReferenceRegistry_FreeBatchPayloadReturnsCopy(t *testing.T) {
	batch := &lobFreeBatch{payload: []byte("locator")}
	payload := batch.Payload()
	payload[0] = 'X'
	if !bytes.Equal(batch.Payload(), []byte("locator")) {
		t.Fatalf("stored payload mutated through accessor: %q", batch.Payload())
	}
}
