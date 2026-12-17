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
	"bytes"
	"errors"
	"io"
	"math"
	"testing"

	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// scanTestSource can return the final payload and its terminal error together.
type scanTestSource struct {
	internallob.LOBSource // Materialized scans must never take the locator.
	kind                  internallob.Kind
	data                  []byte
	offset                int
	reads                 int
	readSize              int
	closes                int
	readErr               error
	length                uint64
	closeErr              error
	noProgress            bool
}

func (source *scanTestSource) Read(dst []byte) (int, error) {
	source.reads++
	source.readSize = len(dst)
	if source.noProgress {
		return 0, nil
	}
	n := copy(dst, source.data[source.offset:])
	source.offset += n
	if source.offset == len(source.data) {
		if source.readErr != nil {
			return n, source.readErr
		}
		return n, io.EOF
	}
	return n, nil
}

func (source *scanTestSource) Close() error {
	source.closes++
	return source.closeErr
}

func (source *scanTestSource) KindAndLength() (internallob.Kind, uint64) {
	if source.length != 0 {
		return source.kind, source.length
	}
	return source.kind, uint64(len(source.data))
}

// TestLOB_Materialized_BytesReadsAndCloses checks bounded reads for small and
// multi-chunk BLOBs, including the final bytes returned alongside EOF.
func TestLOB_Materialized_BytesReadsAndCloses(t *testing.T) {
	tests := []struct {
		name         string
		data         []byte
		wantReadSize int
	}{
		{name: "empty BLOB", wantReadSize: 1},
		{name: "binary data", data: []byte{0, 1, 2, 255}, wantReadSize: 4},
		{name: "one byte past a chunk", data: bytes.Repeat([]byte{0xab}, internallob.DefaultBlobLobChunkBytes+1), wantReadSize: internallob.DefaultBlobLobChunkBytes},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := &scanTestSource{kind: internallob.BLOB, data: test.data}
			var value Bytes
			if err := value.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			if value == nil || !bytes.Equal(value, test.data) {
				t.Fatalf("Bytes.Scan returned %d bytes (nil=%t), want %d matching bytes", len(value), value == nil, len(test.data))
			}
			if source.readSize != test.wantReadSize {
				t.Errorf("read buffer size = %d, want %d", source.readSize, test.wantReadSize)
			}
			if source.closes != 1 {
				t.Fatalf("Close calls = %d, want 1", source.closes)
			}
		})
	}
}

// TestLOB_Materialized_TextReadsCharacterKindsAndCloses verifies Text materializes
// CLOB and NCLOB data and closes their sources.
func TestLOB_Materialized_TextReadsCharacterKindsAndCloses(t *testing.T) {
	testCases := []struct {
		name string
		kind internallob.Kind
	}{
		// CLOB data uses the database character set and is materialized as UTF-8.
		{name: "CLOB", kind: internallob.CLOB},
		// NCLOB data uses the national character set and is also returned as UTF-8.
		{name: "NCLOB", kind: internallob.NCLOB},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			// Five UTF-16 code units produce ten UTF-8 bytes.
			source := &scanTestSource{kind: test.kind, data: []byte("Aé中🙂"), length: 5}
			var value Text
			if err := value.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatalf("Text.Scan: %v", err)
			}
			if string(value) != "Aé中🙂" {
				t.Fatalf("Text = %q", value)
			}
			if source.closes != 1 {
				t.Fatalf("Close calls = %d, want 1", source.closes)
			}
		})
	}
}

// TestLOB_Materialized_RejectsInvalidSources checks that Bytes and Text
// reject invalid inputs. A wrong-kind source must close without being read,
// and a close failure must preserve the original scan error.
func TestLOB_Materialized_RejectsInvalidSources(t *testing.T) {
	closeErr := errors.New("close failed")
	tests := []struct {
		name  string
		scan  func(any) error
		input any
	}{
		{name: "Bytes rejects NULL", scan: new(Bytes).Scan},
		{name: "Text rejects NULL", scan: new(Text).Scan},
		{name: "raw bytes lack a locator", scan: new(Bytes).Scan, input: []byte("data")},
		{name: "raw string lacks a locator", scan: new(Text).Scan, input: "text"},
		{name: "typed nil source", scan: new(Bytes).Scan, input: internallob.NewRowValue((*scanTestSource)(nil))},
		{name: "Bytes rejects CLOB", scan: new(Bytes).Scan, input: &scanTestSource{kind: internallob.CLOB}},
		{name: "Bytes rejects NCLOB even if close fails", scan: new(Bytes).Scan, input: &scanTestSource{kind: internallob.NCLOB, closeErr: closeErr}},
		{name: "Text rejects BLOB even if close fails", scan: new(Text).Scan, input: &scanTestSource{kind: internallob.BLOB, closeErr: closeErr}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := test.input
			source, _ := input.(*scanTestSource)
			if source != nil {
				input = internallob.NewRowValue(source)
			}
			err := test.scan(input)
			requireLOBErrorCode(t, err, oracleErrors.InvalidLobSource)
			if source == nil {
				return
			}
			if source.reads != 0 || source.closes != 1 {
				t.Fatalf("wrong-kind source: reads=%d closes=%d, want 0 and 1", source.reads, source.closes)
			}
			if source.closeErr != nil && !errors.Is(err, source.closeErr) {
				t.Fatalf("scan lost the close error: %v", err)
			}
		})
	}
}

// TestLOB_Materialized_ScanSizeErrors verifies that an oversized BLOB is
// closed before any read, even when its length would overflow a signed int64.
func TestLOB_Materialized_ScanSizeErrors(t *testing.T) {
	tests := []struct {
		name   string
		length uint64
	}{
		{name: "one byte above the limit", length: math.MaxInt32 + 1},
		{name: "above the signed range", length: math.MaxInt64 + 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := &scanTestSource{kind: internallob.BLOB, length: test.length}
			value := Bytes("old")
			err := value.Scan(internallob.NewRowValue(source))
			requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			if source.reads != 0 || source.closes != 1 || string(value) != "old" {
				t.Fatalf("rejected size: reads=%d closes=%d value=%q, want 0, 1 and old", source.reads, source.closes, value)
			}
		})
	}
}

// repeatedTextSource streams a repeated UTF-8 chunk without allocating the
// full text. An odd final byte is an ASCII character in place of the last é.
type repeatedTextSource struct {
	*scanTestSource
	remaining int64
}

func (source *repeatedTextSource) Read(dst []byte) (int, error) {
	n := copy(dst, source.data[:min(int64(len(source.data)), source.remaining)])
	source.remaining -= int64(n)
	if source.remaining == 0 {
		if n%2 != 0 {
			dst[n-1] = 'a'
		}
		return n, io.EOF
	}
	return n, nil
}

// TestLOB_Materialized_TextByteLimit checks the decoded byte limit. Both
// values have the same UTF-16 length, but only one fits in MaxInt32 bytes.
func TestLOB_Materialized_TextByteLimit(t *testing.T) {
	tests := []struct {
		name    string
		size    int64
		wantErr bool
	}{
		{name: "exact limit", size: math.MaxInt32},
		{name: "one extra UTF-8 byte", size: math.MaxInt32 + 1, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := &repeatedTextSource{
				scanTestSource: &scanTestSource{
					kind: internallob.CLOB, length: 1 << 30,
					data: bytes.Repeat([]byte("é"), internallob.DefaultBlobLobChunkBytes/2),
				},
				remaining: test.size,
			}
			err := materializeLOB(internallob.NewRowValue(source), io.Discard, internallob.CLOB)
			if test.wantErr {
				requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			} else if err != nil {
				t.Fatal(err)
			}
			if source.remaining != 0 || source.closes != 1 {
				t.Fatalf("remaining bytes = %d, closes = %d, want 0 and 1", source.remaining, source.closes)
			}
		})
	}
}

// TestLOB_Materialized_WriteErrors verifies that a failed or short write
// stops the scan and closes the source even when Close also fails.
func TestLOB_Materialized_WriteErrors(t *testing.T) {
	writeErr := errors.New("write failed")
	closeErr := errors.New("close failed")
	tests := []struct {
		name     string
		writeErr error
		closeErr error
		wantErr  error
	}{
		{name: "short write without error", wantErr: io.ErrShortWrite},
		{name: "write and close failure", writeErr: writeErr, closeErr: closeErr, wantErr: writeErr},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := &scanTestSource{kind: internallob.BLOB, data: []byte("data"), closeErr: test.closeErr}
			writer := lobWriterFunc(func(p []byte) (int, error) { return len(p) - 1, test.writeErr })
			err := materializeLOB(internallob.NewRowValue(source), writer, internallob.BLOB)
			if !errors.Is(err, test.wantErr) || (test.closeErr != nil && !errors.Is(err, test.closeErr)) {
				t.Fatalf("error = %v, want write error %v and close error %v", err, test.wantErr, test.closeErr)
			}
			if source.reads != 1 || source.closes != 1 {
				t.Fatalf("reads = %d, closes = %d, want one of each", source.reads, source.closes)
			}
		})
	}
}

// TestLOB_Materialized_ScanErrors checks that failed scans keep the old
// destination, even when Read returns data and an error together. Close
// must run once and its error must survive alongside a read failure.
func TestLOB_Materialized_ScanErrors(t *testing.T) {
	t.Parallel()

	readErr := errors.New("read failed")
	closeErr := errors.New("close failed")
	tests := []struct {
		name    string
		source  *scanTestSource
		wantErr error
	}{
		{"partial BLOB", &scanTestSource{kind: internallob.BLOB, data: []byte("partial"), readErr: readErr}, readErr},
		{"partial CLOB", &scanTestSource{kind: internallob.CLOB, data: []byte("partial"), readErr: readErr}, readErr},
		{"partial NCLOB and close failure", &scanTestSource{kind: internallob.NCLOB, data: []byte("partial"), readErr: readErr, closeErr: closeErr}, readErr},
		{"BLOB close fails after EOF", &scanTestSource{kind: internallob.BLOB, data: []byte("data"), closeErr: closeErr}, closeErr},
		{"no progress", &scanTestSource{kind: internallob.BLOB, noProgress: true}, io.ErrNoProgress},
		{"read and close fail", &scanTestSource{kind: internallob.BLOB, readErr: readErr, closeErr: closeErr}, readErr},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			src := test.source
			row := internallob.NewRowValue(src)
			var err error
			var got string
			if src.kind == internallob.BLOB {
				value := Bytes("old")
				err = value.Scan(row)
				got = string(value)
			} else {
				value := Text("old")
				err = value.Scan(row)
				got = string(value)
			}
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("scan error = %v, want %v", err, test.wantErr)
			}
			if src.closeErr != nil && !errors.Is(err, src.closeErr) {
				t.Fatalf("scan lost the close error: %v", err)
			}
			if got != "old" || src.closes != 1 {
				t.Fatalf("value=%q closes=%d, want old and one close", got, src.closes)
			}
		})
	}
}
