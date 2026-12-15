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
	"math"
	"sync"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// maxLobFreePayloadBytes bounds the combined locator bytes in one array-free
// piggyback. OLOBOPS encodes the payload length as a signed 32-bit integer.
const maxLobFreePayloadBytes = math.MaxInt32

// trackedLobLocator defines the locator operations the registry uses to track
// temporary and abstract LOBs on a physical session.
type trackedLobLocator interface {
	// Snapshot returns a copy of the current locator bytes for a server free.
	Snapshot() []byte
	// MarkReleased clears the local flags that permit further locator use.
	MarkReleased()
	// LOBID returns the stable server ID of a locator eligible for tracking.
	LOBID() (lobID, error)
}

// lobID holds the fixed-length ID of one Oracle LOB within its physical session.
type lobID [kolbLobIDLength]byte

// lobReference represents one private Go wrapper or bind owner referring
// to a temporary or abstract Oracle LOB. released is protected by the owning
// registry mutex, making release idempotent without exposing synchronization to
// streamedLob or bind cleanup code.
type lobReference struct {
	// registry issued this reference and handles its release.
	registry *lobReferenceRegistry
	// ownerLocator is this owner's locator. Release clears its local flags and
	// uses its latest bytes if this is the final owner.
	ownerLocator trackedLobLocator
	// id is the stable identity used to find the shared reference entry.
	id lobID
	// released prevents the same reference from decrementing its entry twice.
	released bool
}

// Release decrements the count in the registry that issued this reference.
// It requires a reference returned by a successful Retain.
// The final release schedules its locator for the next kplobArrayTmpFree piggyback.
// Releasing the same reference again succeeds even after registry discard.
//
// Returns:
//   - error: nil on success, LobValueInvalidated on a first release after
//     discard.
func (reference *lobReference) Release() error {
	registry := reference.registry
	registry.mu.Lock()
	defer registry.mu.Unlock()
	// A second release of the same owner must not decrement the shared count.
	if reference.released {
		return nil
	}
	if registry.discarded {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "LOB reference registry")
	}
	// An unreleased reference keeps its registry entry live until discard.
	entry := registry.entries[reference.id]
	reference.released = true
	entry.referenceCount--
	if entry.referenceCount == 0 {
		// Locator RPCs may refresh mutable locator metadata or signatures. Free the
		// latest bytes held by the last wrapper before clearing its local flags.
		// The registry key remains the stable LOB ID captured at retain time.
		entry.freeLocatorBytes = driverCommon.B1Array(reference.ownerLocator.Snapshot())
		registry.unreservedFreeCount++
	}
	reference.ownerLocator.MarkReleased()
	return nil
}

// lobFreeBatch groups the frees reserved for one array-free piggyback.
type lobFreeBatch struct {
	// lobIDs identify the Oracle LOBs whose frees are reserved by this batch.
	lobIDs []lobID
	// payload contains the concatenated locator bytes for kplobArrayTmpFree.
	payload driverCommon.B1Array
}

// Payload returns a copy of the combined locator bytes for this array-free batch.
//
// Returns:
//   - []byte: copied locator payload for the array-free piggyback.
func (batch *lobFreeBatch) Payload() []byte {
	return append([]byte(nil), batch.payload...)
}

// lobReferenceEntry stores the number of live local wrappers. The final
// release makes its locator pending for an array-free piggyback; a successful
// transport flush removes the entry.
type lobReferenceEntry struct {
	// referenceCount is the number of active local owners. A zero count means
	// the entry is waiting for its free to be flushed.
	referenceCount uint64
	// reservedFreeBatch identifies the batch carrying the free for this LOB.
	reservedFreeBatch *lobFreeBatch
	// freeLocatorBytes is the last owner's locator snapshot for the server free.
	freeLocatorBytes driverCommon.B1Array
}

// lobReferenceRegistry is owned by one physical Oracle session. It groups local
// wrappers for temporary and abstract Oracle LOBs by their stable server ID
// and schedules a free after the final local reference is released.
type lobReferenceRegistry struct {
	// mu protects mutable registry state and each reference's released flag.
	mu sync.Mutex
	// entries groups local references by the stable identity embedded in each locator.
	entries map[lobID]*lobReferenceEntry
	// discarded prevents new ownership after physical session teardown.
	discarded bool
	// unreservedFreeCount permits an O(1) no-work check before TTC functions.
	unreservedFreeCount int
}

// newLobReferenceRegistry creates an empty registry for one physical session.
//
// Returns:
//   - *lobReferenceRegistry: initialized registry with no retained LOBs.
func newLobReferenceRegistry() *lobReferenceRegistry {
	return &lobReferenceRegistry{}
}

// Retain registers one local owner. A new owner cancels an unreserved pending
// free for the same LOB ID. It rejects a retain after the free is reserved
// because the corresponding TTC piggyback can no longer be canceled here.
//
// Parameters:
//   - loc: temporary or abstract locator owned by the caller, passed as a
//     concrete locator implementation.
//
// Returns:
//   - *lobReference: local reference. Call Release on it when done.
//   - error: invalid locator, discarded session, or already-reserved free.
func (registry *lobReferenceRegistry) Retain(loc trackedLobLocator) (*lobReference, error) {
	// Validate before changing counts. LOBID also rejects locators
	// that cannot own a server-side temporary or abstract LOB.
	id, err := loc.LOBID()
	if err != nil {
		return nil, err
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.discarded {
		return nil, common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "LOB reference registry")
	}
	if registry.entries == nil {
		registry.entries = make(map[lobID]*lobReferenceEntry)
	}
	entry := registry.entries[id]
	switch {
	case entry == nil:
		entry = &lobReferenceEntry{}
		registry.entries[id] = entry
	case entry.reservedFreeBatch != nil:
		// A reserved piggyback may already have reached the server.
		return nil, common.NewOracleError(oracleErrors.InternalError, nil, "LOB free already reserved")
	case entry.referenceCount == 0:
		// A new alias cancels a pending free that has not been reserved.
		registry.unreservedFreeCount--
		entry.freeLocatorBytes = nil
	}
	entry.referenceCount++
	return &lobReference{registry: registry, id: id, ownerLocator: loc}, nil
}

// QueueFree releases a locator locally. When no local owners remain, the
// registry schedules a server free for a later TTC function.
//
// Parameters:
//   - loc: temporary or abstract locator without a retained reference. Its
//     local flags are cleared on success.
//
// Returns:
//   - error: nil on success, or an error if the locator is invalid, the
//     registry was discarded, or the free is already reserved.
func (registry *lobReferenceRegistry) QueueFree(loc trackedLobLocator) error {
	reference, err := registry.Retain(loc)
	if err != nil {
		return err
	}
	return reference.Release()
}

// ReserveFrees reserves pending frees for one TTIPFN kplobArrayTmpFree message.
// It skips frees already reserved by another batch and enforces OLOBOPS'
// signed 32-bit locator length limit. The caller removes the reserved entries
// with RemoveFlushedFrees after a successful flush.
//
// Returns:
//   - *lobFreeBatch: reserved frees, or nil when no frees are available to reserve.
//   - error: InvalidLOBBuffer when the array-free payload exceeds OLOBOPS' limit.
func (registry *lobReferenceRegistry) ReserveFrees() (*lobFreeBatch, error) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if registry.unreservedFreeCount == 0 {
		return nil, nil
	}

	// Check the complete payload size before reserving any entry, so an
	// oversized array leaves all pending frees untouched.
	payloadBytes := 0
	for _, entry := range registry.entries {
		if entry.referenceCount != 0 || entry.reservedFreeBatch != nil {
			continue
		}
		if len(entry.freeLocatorBytes) > maxLobFreePayloadBytes-payloadBytes {
			return nil, common.NewOracleError(
				oracleErrors.InvalidLOBBuffer,
				nil,
				"temporary-lob-free",
				"lob",
				"array-free payload too large",
			)
		}
		payloadBytes += len(entry.freeLocatorBytes)
	}

	// Reserve and copy the payload under the same lock. A later release cannot
	// change the bytes of this batch while the streamer queues its piggyback.
	batch := &lobFreeBatch{}
	batch.lobIDs = make([]lobID, 0, registry.unreservedFreeCount)
	batch.payload = make(driverCommon.B1Array, 0, payloadBytes)
	for id, entry := range registry.entries {
		if entry.referenceCount != 0 || entry.reservedFreeBatch != nil {
			continue
		}
		entry.reservedFreeBatch = batch
		batch.lobIDs = append(batch.lobIDs, id)
		batch.payload = append(batch.payload, entry.freeLocatorBytes...)
	}
	registry.unreservedFreeCount = 0
	return batch, nil
}

// RemoveFlushedFrees removes entries owned by a successfully flushed array-free
// piggyback. Entries discarded or reserved again by another batch are untouched.
//
// Parameters:
//   - batch: non-nil reserved batch whose enclosing TTC flush succeeded.
func (registry *lobReferenceRegistry) RemoveFlushedFrees(batch *lobFreeBatch) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for _, id := range batch.lobIDs {
		entry := registry.entries[id]
		// The batch identity prevents a late completion from deleting an entry
		// that was restored and reserved again by a newer piggyback.
		if entry != nil && entry.reservedFreeBatch == batch {
			delete(registry.entries, id)
		}
	}
}

// RestoreFrees makes a reserved batch eligible for a later piggyback.
// Call it only when the batch's piggyback was never sent.
//
// Parameters:
//   - batch: non-nil reserved batch whose piggyback was never sent.
func (registry *lobReferenceRegistry) RestoreFrees(batch *lobFreeBatch) {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	for _, id := range batch.lobIDs {
		entry := registry.entries[id]
		// Restore only entries still owned by this reservation. A stale batch
		// cannot make a newer reservation pending twice.
		if entry != nil && entry.reservedFreeBatch == batch {
			entry.reservedFreeBatch = nil
			registry.unreservedFreeCount++
		}
	}
}

// Discard permanently closes the registry and drops local counts and pending
// frees. Physical session teardown reclaims the server resources.
func (registry *lobReferenceRegistry) Discard() {
	registry.mu.Lock()
	registry.discarded = true
	registry.entries = nil
	registry.unreservedFreeCount = 0
	registry.mu.Unlock()
}
