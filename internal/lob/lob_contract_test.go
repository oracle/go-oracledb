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

package lob

import (
	"math"
	"reflect"
	"testing"
)

// TestLobContract_Kinds checks the supported kinds and their diagnostic
// names, including the fallback for absent and unknown kind codes.
func TestLobContract_Kinds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		kind  Kind
		valid bool
		want  string
	}{
		{"zero value", Unknown, false, "UNKNOWN"},
		{"binary", BLOB, true, "BLOB"},
		{"database character set", CLOB, true, "CLOB"},
		{"national character set", NCLOB, true, "NCLOB"},
		{"out of range", Kind(255), false, "UNKNOWN"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ValidKind(test.kind); got != test.valid {
				t.Errorf("ValidKind(%d) = %t, want %t", test.kind, got, test.valid)
			}
			if got := test.kind.String(); got != test.want {
				t.Errorf("Kind(%d).String() = %q, want %q", test.kind, got, test.want)
			}
		})
	}
}

// TestLobContract_ReadAmount checks one-based offsets, the last partial
// chunk, and the byte and character limits shared by both locator readers.
func TestLobContract_ReadAmount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name                 string
		kind                 Kind
		offset, length, want uint64
	}{
		{name: "empty value", kind: BLOB, offset: 1},
		{name: "zero offset", kind: CLOB, length: 8},
		{name: "after last unit", kind: NCLOB, offset: 9, length: 8},
		{name: "last byte", kind: BLOB, offset: 8, length: 8, want: 1},
		{name: "after prefetch", kind: CLOB, offset: 6, length: 8, want: 3},
		{name: "BLOB byte limit", kind: BLOB, offset: 1, length: math.MaxUint64, want: DefaultBlobLobChunkBytes},
		{name: "CLOB unit limit", kind: CLOB, offset: 2, length: DefaultCharacterLobChunkChars + 2, want: DefaultCharacterLobChunkChars},
		{name: "NCLOB exact chunk", kind: NCLOB, offset: 2, length: DefaultCharacterLobChunkChars + 1, want: DefaultCharacterLobChunkChars},
		{name: "last representable offset", kind: BLOB, offset: math.MaxUint64, length: math.MaxUint64, want: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ReadAmount(test.kind, test.offset, test.length); got != test.want {
				t.Errorf("ReadAmount(%v, %d, %d) = %d, want %d", test.kind, test.offset, test.length, got, test.want)
			}
		})
	}
}

// TestLobContract_RowValue verifies that only a wrapped, non-nil source can
// be recovered from a row. The row itself must expose no public methods.
func TestLobContract_RowValue(t *testing.T) {
	t.Parallel()

	type source struct{ LOBSource }
	original := &source{}
	row := NewRowValue(original)
	if n := reflect.TypeOf(row).NumMethod(); n != 0 {
		t.Fatalf("row exposes %d exported methods, want none", n)
	}

	tests := []struct {
		name  string
		value any
		want  LOBSource
	}{
		{name: "wrapped source preserves identity", value: row, want: original},
		{name: "SQL NULL", value: nil},
		{name: "wrapped nil pointer", value: NewRowValue((*source)(nil))},
		{name: "unwrapped source", value: original},
		{name: "ordinary byte column", value: []byte("data")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := SourceFromRow(test.value); got != test.want {
				t.Errorf("SourceFromRow(%T) = %p, want %p", test.value, got, test.want)
			}
		})
	}
}
