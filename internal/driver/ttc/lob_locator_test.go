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
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// newTestTemporaryLocator returns an initialized temporary locator with a
// deterministic ten-byte LOB ID for distinguishing frees in tests.
func newTestTemporaryLocator(seed byte) *locator {
	data := make(common.B1Array, kolbLobIDOffset+kolbLobIDLength)
	data[koll2FlagOffset] = kolblInitializedFlag
	data[koll4FlagOffset] = kolblTemporaryFlagByte
	for index := 0; index < kolbLobIDLength; index++ {
		data[kolbLobIDOffset+index] = seed + byte(index)
	}
	return newLocator(data, 1)
}

// TestLobLocator_TemporaryID checks which locators can share cleanup
// by ID. Only initialized temporary or abstract locators with a
// complete LOB ID qualify. Quasi and value-based locators are excluded.
func TestLobLocator_TemporaryID(t *testing.T) {
	t.Parallel()

	short := newTestTemporaryLocator(1)
	short.locatorBytes = short.locatorBytes[:kolbLobIDOffset+kolbLobIDLength-1]
	quasi := newTestTemporaryLocator(2)
	quasi.locatorBytes[kolbVersionOffset+1] = quasiLocatorVersion
	valueBased := newTestTemporaryLocator(3)
	valueBased.locatorBytes[koll1FlagOffset] |= kolblValueBasedLocatorFlag
	uninitialized := newTestTemporaryLocator(4)
	uninitialized.locatorBytes[koll2FlagOffset] &^= kolblInitializedFlag
	persistent := newTestTemporaryLocator(5)
	persistent.locatorBytes[koll4FlagOffset] &^= kolblTemporaryFlagByte
	abstract := newTestTemporaryLocator(6)
	abstract.locatorBytes[koll4FlagOffset] &^= kolblTemporaryFlagByte
	abstract.locatorBytes[koll1FlagOffset] |= kolblAbstractLocatorFlag

	tests := []struct {
		name    string
		loc     *locator
		counted bool
	}{
		{"temporary locator", newTestTemporaryLocator(7), true},
		{"abstract locator without temporary flag", abstract, true},
		{"empty locator payload", newLocator(nil, 1), false},
		{"last LOB ID byte missing", short, false},
		{"quasi locator version", quasi, false},
		{"value-based locator", valueBased, false},
		{"uninitialized temporary locator", uninitialized, false},
		{"persistent locator", persistent, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			id, err := test.loc.temporaryID()
			if !test.counted {
				requireErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			} else if err != nil {
				t.Fatalf("temporaryID() = %v", err)
			} else if !bytes.Equal(id[:], test.loc.locatorBytes[10:20]) {
				t.Fatalf("unexpected LOB ID %x", id)
			}
		})
	}
}

func TestLobLocator_Snapshot(t *testing.T) {
	t.Parallel()

	if got := newLocator(nil, 1).snapshot(); got != nil {
		t.Fatal("snapshot of a missing locator should be nil")
	}
	if got := newLocator(common.B1Array{}, 1).snapshot(); got == nil || len(got) != 0 {
		t.Fatal("snapshot should preserve a present empty locator")
	}

	data := common.B1Array{1, 2, 3}
	snapshot := newLocator(data, 1).snapshot()
	snapshot[0] = 9
	if data[0] != 1 {
		t.Fatal("snapshot shares the original locator bytes")
	}
}

// TestLobLocator_FlagBoundaries checks each flag at the shortest valid
// length. Missing bytes, zero bytes and unrelated bits must read as unset.
func TestLobLocator_FlagBoundaries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		offset int
		value  byte
		other  byte
		check  func(*locator) bool
	}{
		{"quasi version", kolbVersionOffset + 1, quasiLocatorVersion, 3, (*locator).isQuasiLocator},
		{"value based", koll1FlagOffset, kolblValueBasedLocatorFlag, kolblAbstractLocatorFlag, (*locator).isValueBasedLocator},
		{"abstract", koll1FlagOffset, kolblAbstractLocatorFlag, kolblValueBasedLocatorFlag, (*locator).isAbstractLocator},
		{"read only", koll3FlagOffset, kolblReadOnlyFlag, kolblVaryingWidthFlag, (*locator).isReadOnlyLocator},
		{"variable width", koll3FlagOffset, kolblVaryingWidthFlag, kolblReadOnlyFlag, (*locator).isLobCharsetVariableWidth},
		{"little endian", koll4FlagOffset, kolblVaryingWidthLittleEndianFlag, kolblTemporaryFlagByte, (*locator).isLobCharsetLittleEndian},
		{"temporary", koll4FlagOffset, kolblTemporaryFlagByte, kolblOpenFlagByte, (*locator).isTemporaryLocator},
		{"open", koll4FlagOffset, kolblOpenFlagByte, kolblTemporaryFlagByte, (*locator).isOpenLocator},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data := make(common.B1Array, test.offset+1)
			if test.check(newLocator(data[:test.offset], 1)) {
				t.Error("missing flag byte reported as set")
			}
			loc := newLocator(data, 1)
			if test.check(loc) {
				t.Error("zero flag byte reported as set")
			}
			data[test.offset] = test.other
			if test.check(loc) {
				t.Errorf("byte %#x incorrectly matched %#x", test.other, test.value)
			}
			data[test.offset] = test.value
			if !test.check(loc) {
				t.Errorf("flag byte %#x reported as unset", test.value)
			}
		})
	}

	t.Run("version 4 read-only locator", func(t *testing.T) {
		loc := newLocator(common.B1Array{
			kolbVersionOffset + 1: quasiLocatorVersion,
			koll3FlagOffset:       kolblReadOnlyFlag,
		}, 1)
		if !loc.isQuasiLocator() || !loc.isReadOnlyLocator() || loc.isValueBasedLocator() {
			t.Error("expected a read-only quasi locator with the value-based flag clear")
		}
	})
}

// TestLobLocator_AccessState verifies that opening and closing preserve the
// temporary, local and byte-order flags and leave a truncated locator untouched.
func TestLobLocator_AccessState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		mode      lobOpenMode
		truncated bool
		wantFlags byte
	}{
		{name: "read only", mode: lobOpenModeReadOnly, wantFlags: kolblOpenFlagByte},
		{name: "read write", mode: lobOpenModeReadWrite, wantFlags: kolblOpenFlagByte | kolblReadWriteFlagByte},
		{name: "missing access byte", mode: lobOpenModeReadWrite, truncated: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			loc := newTestTemporaryLocator(1)
			loc.locatorBytes[koll4FlagOffset] |= kolblLocalLobFlag | kolblVaryingWidthLittleEndianFlag
			if test.truncated {
				loc.locatorBytes = loc.locatorBytes[:koll4FlagOffset]
			}
			before := loc.snapshot()
			want := bytes.Clone(before)
			if !test.truncated {
				want[koll4FlagOffset] |= test.wantFlags
			}
			loc.markOpen(test.mode)
			if !bytes.Equal(loc.locatorBytes, want) {
				t.Errorf("open locator = % X, want % X", loc.locatorBytes, want)
			}
			loc.clearAccessState()
			if !bytes.Equal(loc.locatorBytes, before) {
				t.Errorf("closed locator = % X, want % X", loc.locatorBytes, before)
			}
		})
	}
}
