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
	"fmt"

	internalCommon "github.com/oracle/go-oracledb/v26/internal/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// lobOwnership determines whether a locator needs server cleanup and whether
// independent handles can share that cleanup by LOB ID.
type lobOwnership uint8

const (
	// lobPersistent requires no temporary LOB cleanup.
	lobPersistent lobOwnership = iota
	// lobTemporaryShared needs one server free for all owners of the same LOB ID.
	lobTemporaryShared
	// lobTemporaryPerLocator needs a separate server free for each value-based locator.
	lobTemporaryPerLocator
	// lobTemporaryLocalOnly needs only local cleanup, as for an inline quasi LOB.
	lobTemporaryLocalOnly
)

// lobAccessFlags are the locator bits cleared on close and before a server free.
const lobAccessFlags = kolblOpenFlagByte | kolblReadWriteFlagByte

// lobID identifies one server LOB within a physical Oracle session.
type lobID [kolbLobIDLength]byte

// locator packages the raw TTC locator bytes alongside metadata used for marshaling
// LOB operations. The structure is shared between read and write definitions and can
// represent both source and destination locators.
type locator struct {
	locatorBytes common.B1Array
	// offset holds the TTC offset field. Reads and writes use a 1-based position.
	// Temporary LOB creation uses the field for the character set form or LOB type.
	offset common.UB8
}

// newLocator retains the supplied locator bytes without copying them.
func newLocator(bytes common.B1Array, offset common.UB8) *locator {
	return &locator{locatorBytes: bytes, offset: offset}
}

// length reports the number of raw bytes present in the locator payload.
func (l *locator) length() int {
	return len(l.locatorBytes)
}

// String returns a concise description of the locator for logs and debugging.
// It is safe to call on a nil locator.
//
// Returns:
//   - string: locator offset and byte length, or "<nil>" for a nil receiver.
func (l *locator) String() string {
	if l == nil {
		return "<nil>"
	}
	return fmt.Sprintf("locator{offset:%d, length:%d}", l.offset, len(l.locatorBytes))
}

// hasBytes reports whether TTC should send a locator pointer. A non-nil
// slice indicates a present locator even when its length is zero.
func (l *locator) hasBytes() bool {
	return l.locatorBytes != nil
}

// hasFlag reports whether the flag bit is set at the given byte offset.
// A missing flag byte is treated as unset.
func (l *locator) hasFlag(offset int, flag byte) bool {
	return len(l.locatorBytes) > offset && l.locatorBytes[offset]&flag != 0
}

// isTemporaryLocator reports whether the temporary LOB flag is set.
func (l *locator) isTemporaryLocator() bool {
	return l.hasFlag(koll4FlagOffset, kolblTemporaryFlagByte)
}

// isValueBasedLocator reports whether the value-based LOB flag (KOLBLVBL) is set.
func (l *locator) isValueBasedLocator() bool {
	return l.hasFlag(koll1FlagOffset, kolblValueBasedLocatorFlag)
}

// isReadOnlyLocator reports whether the read-only flag (KOLBLRDO) is set.
func (l *locator) isReadOnlyLocator() bool {
	return l.hasFlag(koll3FlagOffset, kolblReadOnlyFlag)
}

// isAbstractLocator reports whether the locator is marked as an abstract LOB.
func (l *locator) isAbstractLocator() bool {
	return l.hasFlag(koll1FlagOffset, kolblAbstractLocatorFlag)
}

// isOpenLocator reports the local open state of a temporary or abstract LOB.
// Persistent LOBs require a server request to determine their open state.
func (l *locator) isOpenLocator() bool {
	return l.hasFlag(koll4FlagOffset, kolblOpenFlagByte)
}

// isQuasiLocator reports whether the locator is version 4. A version 4
// locator can be value-based or read-only.
func (l *locator) isQuasiLocator() bool {
	if len(l.locatorBytes) <= kolbVersionOffset+1 {
		return false
	}

	return l.locatorBytes[kolbVersionOffset+1] == quasiLocatorVersion
}

// isLobCharsetVariableWidth reports whether the supplied locator describes a variable-width
// character set.
//
// Description:
//
//	KOLBLVAR in the third flag byte (KOLL3FLG) describes the character set
//	associated with the CLOB or NCLOB, even when Oracle stores the value as Unicode.
//
// Returns:
//   - bool: true when the kolblVaryingWidthFlag is set, false otherwise.
func (l *locator) isLobCharsetVariableWidth() bool {
	return l.hasFlag(koll3FlagOffset, kolblVaryingWidthFlag)
}

// isLobCharsetLittleEndian reports whether the locator indicates little-endian UTF-16 storage.
//
// Description:
//
//	Examines the fourth flag byte (KOLL4FLG) for the kolblVaryingWidthLittleEndianFlag used to
//	detect AL16UTF16LE storage so downstream conversions can emit or consume bytes in the proper
//	order.
//
// Returns:
//   - bool: true when little-endian encoding is advertised, false otherwise.
func (l *locator) isLobCharsetLittleEndian() bool {
	return l.hasFlag(koll4FlagOffset, kolblVaryingWidthLittleEndianFlag)
}

// clearAccessState resets the open and read/write state bits in the locator, marking it closed
// and removing any previously set access mode.
func (l *locator) clearAccessState() {
	if len(l.locatorBytes) <= koll4FlagOffset {
		return
	}
	l.locatorBytes[koll4FlagOffset] &^= lobAccessFlags
}

// snapshot copies the locator bytes so TTC can update them independently.
//
// Returns:
//   - []byte: independent copy of the current locator bytes.
func (l *locator) snapshot() []byte {
	if l.locatorBytes == nil {
		return nil
	}
	snapshot := make([]byte, len(l.locatorBytes))
	copy(snapshot, l.locatorBytes)
	return snapshot
}

// ownership classifies the original query locator. Version 4 carries the
// complete value inline, even when Oracle also sets the abstract or VBL flag.
func (l *locator) ownership() lobOwnership {
	if l.isQuasiLocator() {
		return lobTemporaryLocalOnly
	}
	temporary := l.isTemporaryLocator() || l.isAbstractLocator()
	if l.isValueBasedLocator() {
		if temporary && l.hasFlag(koll2FlagOffset, kolblInitializedFlag) {
			return lobTemporaryPerLocator
		}
		return lobTemporaryLocalOnly
	}
	if temporary {
		return lobTemporaryShared
	}
	return lobPersistent
}

// temporaryID returns the stable ID of a reference-counted temporary LOB.
// Other locator fields can change during a successful LOB operation.
func (l *locator) temporaryID() (lobID, error) {
	if l.length() < kolbLobIDOffset+kolbLobIDLength {
		return lobID{}, internalCommon.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "lob-reference", "lob", "missing complete LOB ID")
	}
	if l.ownership() != lobTemporaryShared {
		return lobID{}, internalCommon.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "lob-reference", "lob", "locator cannot share a LOB ID")
	}
	if !l.hasFlag(koll2FlagOffset, kolblInitializedFlag) {
		return lobID{}, internalCommon.NewOracleError(oracleErrors.InvalidLOBBuffer, nil, "lob-reference", "lob", "uninitialized locator")
	}
	return lobID(l.locatorBytes[kolbLobIDOffset:]), nil
}

// markOpen records the open state and access mode of a temporary
// or abstract LOB without changing unrelated locator flags.
func (l *locator) markOpen(mode lobOpenMode) {
	if len(l.locatorBytes) <= koll4FlagOffset {
		return
	}

	l.locatorBytes[koll4FlagOffset] |= kolblOpenFlagByte
	if mode == lobOpenModeReadWrite {
		l.locatorBytes[koll4FlagOffset] |= kolblReadWriteFlagByte
	}
}

// bytesForFree returns a closed locator for server cleanup. Copy only when
// clearing access flags, since the original bytes can still belong to Rows.
func (l *locator) bytesForFree() common.B1Array {
	if !l.hasFlag(koll4FlagOffset, lobAccessFlags) {
		return l.locatorBytes
	}
	closed := newLocator(l.snapshot(), l.offset)
	closed.clearAccessState()
	return closed.locatorBytes
}
