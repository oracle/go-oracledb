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
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// TestLOB_UTF16PrefixByteAccounting checks that partial text writes count
// only complete UTF-8 characters when Oracle reports accepted UTF-16 units.
func TestLOB_UTF16PrefixByteAccounting(t *testing.T) {
	tests := []struct {
		name, text       string
		length, accepted uint64
		prefix           string
	}{
		{name: "empty input"},
		{name: "no units accepted", text: "abc", length: 3},
		{name: "one multibyte character", text: "é中", length: 2, accepted: 1, prefix: "é"},
		{name: "inside surrogate pair", text: "é😀b", length: 4, accepted: 2, prefix: "é"},
		{name: "complete surrogate pair", text: "a😀b", length: 4, accepted: 3, prefix: "a😀"},
		{name: "entire value", text: "🙂🙂", length: 4, accepted: 4, prefix: "🙂🙂"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data := []byte(test.text)
			value := lob{kind: internallob.CLOB}
			if _, got := value.measurePrefix(data, math.MaxUint64); got != test.length {
				t.Fatalf("UTF-16 length of %q = %d, want %d", test.text, got, test.length)
			}
			n, units := value.measurePrefix(data, test.accepted)
			wantUnits := testUTF16Length([]byte(test.prefix))
			if n != len(test.prefix) || units != wantUnits {
				t.Fatalf("prefix of %q for %d units = (%d bytes, %d units), want (%d, %d)", test.text, test.accepted, n, units, len(test.prefix), wantUnits)
			}
		})
	}
}

// TestLOB_ReadAllBytesRespectsMaxSize verifies the BLOB reader accepts
// exactly the limit and rejects additional data while preserving the prefix.
func TestLOB_ReadAllBytesRespectsMaxSize(t *testing.T) {
	testCases := []struct {
		name      string
		input     string
		want      string
		wantLimit bool
		prefix    string
	}{
		{name: "empty value"},
		{name: "below limit", input: "abc", want: "abc"},
		// An input exactly at the limit is returned with EOF after all bytes are read.
		{name: "exact limit", input: "data", want: "data"},
		// Data beyond the limit returns the allowed prefix and an InvalidLOBBuffer error.
		{name: "data past limit", input: "data!", want: "data", wantLimit: true},
		{name: "limit inside prefetch", input: "data!?", prefix: "data!?", want: "data", wantLimit: true},
		{name: "limit at end of prefetch", input: "data!", prefix: "data", want: "data", wantLimit: true},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.BLOB, test.input, test.prefix)
			blob := NewBlob(openTestLOBConnection(t, session))
			if err := blob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			data, err := blob.readAllBytes(t.Context(), 4)
			if test.wantLimit {
				requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			} else if err != io.EOF {
				t.Fatalf("readAllBytes error = %v, want EOF", err)
			}
			if string(data) != test.want {
				t.Fatalf("readAllBytes returned %q, want %q", data, test.want)
			}
			if len(data) > 0 {
				data[0] ^= 0xff
				if string(source.locator.Pending) != test.prefix {
					t.Fatal("ReadAll returned a slice backed by the prefetched bytes")
				}
			}
			wantRest := test.input[len(test.want):]
			if rest, err := blob.ReadAll(); err != nil || string(rest) != wantRest {
				t.Fatalf("remaining bytes = (%q, %v), want (%q, nil)", rest, err, wantRest)
			}
		})
	}
}

// TestLOB_ReadAllRetry checks that a failed fetch returns the prefetched
// prefix once and a retry resumes at the first unread byte.
func TestLOB_ReadAllRetry(t *testing.T) {
	readErr := errors.New("fetch failed")
	tests := []struct {
		name    string
		data    string
		readErr error
		wantErr error
	}{
		{name: "driver rejects fetch", data: "abcdef", readErr: readErr, wantErr: readErr},
		{name: "empty fetch before declared end", data: "abc", wantErr: io.ErrUnexpectedEOF},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blob, session := scanTestBlob(t, "abcdef", "abc")
			session.data, session.readErr = []byte(test.data), test.readErr
			if got, err := blob.ReadAll(); string(got) != "abc" || !errors.Is(err, test.wantErr) {
				t.Fatalf("first read = (%q, %v), want (abc, %v)", got, err, test.wantErr)
			}
			session.data, session.readErr = []byte("abcdef"), nil
			if got, err := blob.ReadAll(); string(got) != "def" || err != nil {
				t.Fatalf("retry = (%q, %v), want (def, nil)", got, err)
			}
		})
	}
}

// TestLOB_InvalidReadState checks that the shared I/O helpers reject
// incompatible input before consuming bytes or modifying the locator.
func TestLOB_InvalidReadState(t *testing.T) {
	tests := []struct {
		name     string
		offset   uint64
		call     func(*Blob) error
		wantCode oracleErrors.ErrorCode
	}{
		{
			name: "text read on a binary locator", offset: 4,
			call:     func(b *Blob) error { _, err := b.readTextChunk(t.Context(), 1); return err },
			wantCode: oracleErrors.UnsupportedLobOperation,
		},
		{
			name: "write would start at offset zero", offset: 3,
			call:     func(b *Blob) error { _, err := b.Write([]byte("x")); return err },
			wantCode: oracleErrors.InvalidLOBBuffer,
		},
		{
			name: "trim would underflow the offset", offset: 2,
			call:     func(b *Blob) error { return b.Trim(1) },
			wantCode: oracleErrors.InvalidLOBBuffer,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.BLOB, "abc", "abc")
			// Three buffered bytes require a next-fetch offset of at least four.
			source.locator.Offset = test.offset
			blob := NewBlob(openTestLOBConnection(t, session))
			if err := blob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			requireLOBErrorCode(t, test.call(blob), test.wantCode)
			if string(session.data) != "abc" || string(blob.readBuffer) != "abc" || blob.nextReadOffset != test.offset {
				t.Fatal("rejected operation changed the locator data or read position")
			}
		})
	}
}

type lobWriterFunc func([]byte) (int, error)

func (write lobWriterFunc) Write(p []byte) (int, error) { return write(p) }

// TestLOB_WriteToChunkBoundaries checks bounded writes outside the connection
// lock and byte-exact retries, even when a UTF-8 rune spans chunks.
func TestLOB_WriteToChunkBoundaries(t *testing.T) {
	const limit = internallob.DefaultLobChunkBytes
	payload := strings.Repeat("x", limit-1) + "🙂end"
	tests := []struct {
		name      string
		kind      internallob.Kind
		cancel    bool
		stopAfter int
	}{
		{name: "prefetched binary", kind: internallob.BLOB},
		{name: "UTF-8 across byte chunks", kind: internallob.CLOB},
		{name: "cancel after first chunk", kind: internallob.NCLOB, cancel: true},
		{name: "short first chunk with more prefetched data", kind: internallob.CLOB, stopAfter: limit - 2},
		{name: "short second chunk inside a UTF-8 rune", kind: internallob.NCLOB, stopAfter: limit + 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(test.kind, payload, payload)
			conn := openTestLOBConnection(t, session)
			lob := newLOB(conn, test.kind)
			if err := lob.scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var output strings.Builder
			writer := lobWriterFunc(func(chunk []byte) (int, error) {
				if len(chunk) == 0 || len(chunk) > limit || cap(chunk) != len(chunk) {
					t.Fatalf("writer received len=%d cap=%d", len(chunk), cap(chunk))
				}
				// Probe the connection lock without executing SQL. Bound the wait
				// so a lock regression fails the test instead of blocking indefinitely.
				done := make(chan error, 1)
				go func() { done <- conn.Raw(func(any) error { return nil }) }()
				select {
				case err := <-done:
					if err != nil {
						return 0, err
					}
				case <-time.After(5 * time.Second):
					t.Fatal("WriteTo held the connection lock while calling the writer")
				}
				if test.cancel {
					cancel()
				}
				if test.stopAfter > 0 && output.Len()+len(chunk) > test.stopAfter {
					return output.Write(chunk[:test.stopAfter-output.Len()])
				}
				return output.Write(chunk)
			})
			n, err := lob.WriteToContext(ctx, writer)
			want := payload
			var wantErr error
			if test.cancel {
				want, wantErr = payload[:limit], context.Canceled
			} else if test.stopAfter > 0 {
				want, wantErr = payload[:test.stopAfter], io.ErrShortWrite
			}
			if !errors.Is(err, wantErr) || n != int64(len(want)) || output.String() != want {
				t.Fatalf("WriteTo = (%d, %v), want %d matching bytes and %v", n, err, len(want), wantErr)
			}
			if rest, err := lob.WriteTo(&output); err != nil || rest != int64(len(payload)-len(want)) || output.String() != payload {
				t.Fatalf("retry after streaming copied %d bytes, total=%d err=%v", rest, output.Len(), err)
			}
		})
	}
}

// TestLOB_WriteTextChunks verifies that a rune crossing the byte limit is
// sent whole and the next write starts at the correct UTF-16 offset.
func TestLOB_WriteTextChunks(t *testing.T) {
	const limit = internallob.DefaultLobChunkBytes
	prefix := "é" + strings.Repeat("x", limit-3)
	tests := []struct {
		name      string
		suffix    string
		cancel    bool
		wantCalls int
	}{
		{name: "emoji starts next chunk", suffix: "🙂z", wantCalls: 2},
		{name: "cancel after prefix", suffix: "🙂z", cancel: true, wantCalls: 1},
		{name: "invalid final byte prevents all writes", suffix: "🙂\xff", wantCalls: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			session := &testLOBSession{valid: true}
			clob, err := CreateTemporaryClob(ctx, openTestLOBConnection(t, session))
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			session.onWrite = func(offset uint64, data []byte) (uint64, error) {
				wantOffset, wantChunk := uint64(1), prefix
				if calls > 0 {
					wantOffset, wantChunk = uint64(limit-1), test.suffix
				}
				if offset != wantOffset || !utf8.Valid(data) || string(data) != wantChunk {
					t.Fatalf("chunk %d: offset=%d bytes=%d, want offset=%d and %d matching bytes", calls, offset, len(data), wantOffset, len(wantChunk))
				}
				calls++
				if test.cancel {
					cancel()
				}
				return testUTF16Length(data), nil
			}
			n, err := clob.WriteStringContext(ctx, prefix+test.suffix)
			if calls != test.wantCalls {
				t.Fatalf("driver writes = %d, want %d", calls, test.wantCalls)
			}
			switch {
			case test.wantCalls == 0:
				requireLOBErrorCode(t, err, oracleErrors.InvalidLobInput)
				if n != 0 {
					t.Fatalf("invalid text wrote %d bytes", n)
				}
			case test.cancel:
				if !errors.Is(err, context.Canceled) || n != len(prefix) {
					t.Fatalf("canceled write = (%d, %v), want (%d, context.Canceled)", n, err, len(prefix))
				}
			case err != nil || n != len(prefix)+len(test.suffix):
				t.Fatalf("write = (%d, %v), want all bytes and nil", n, err)
			}
		})
	}
}

// TestLOB_WriteAcknowledgedBytes checks that short writes report input bytes
// and that a failed first write keeps previously fetched data available.
func TestLOB_WriteAcknowledgedBytes(t *testing.T) {
	writeErr := errors.New("driver write failed")
	tests := []struct {
		name      string
		kind      internallob.Kind
		units     uint64
		driverErr error
		wantBytes int
		wantErr   error
	}{
		{name: "binary byte count", kind: internallob.BLOB, units: 2, wantBytes: 2, wantErr: io.ErrShortWrite},
		{name: "supplementary character", kind: internallob.NCLOB, units: 2, wantBytes: 4, wantErr: io.ErrShortWrite},
		{name: "inside surrogate pair", kind: internallob.CLOB, units: 1, wantErr: io.ErrShortWrite},
		{name: "no progress", kind: internallob.CLOB, wantErr: io.ErrShortWrite},
		{name: "invalid server count", kind: internallob.CLOB, units: 4, wantErr: io.ErrShortWrite},
		{name: "first write rejected", kind: internallob.BLOB, driverErr: writeErr, wantErr: writeErr},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(test.kind, "abcdef", "abcdef")
			lob := newLOB(openTestLOBConnection(t, session), test.kind)
			if err := lob.scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			session.onWrite = func(uint64, []byte) (uint64, error) { return test.units, test.driverErr }
			n, err := lob.Write([]byte("🙂z"))
			if n != test.wantBytes || !errors.Is(err, test.wantErr) {
				t.Fatalf("Write = (%d, %v), want (%d, %v)", n, err, test.wantBytes, test.wantErr)
			}
			if n == 0 {
				session.beforeRead = func() { t.Fatal("failed write discarded prefetch") }
			}
			want := "abcdef"
			if n > 0 {
				want = want[test.units:]
			}
			if data, err := io.ReadAll(&lob); err != nil || string(data) != want {
				t.Fatalf("remaining data = (%q, %v), want (%q, nil)", data, err, want)
			}
		})
	}
}

// BenchmarkLOB_BlobReads isolates the cost of consuming prefetched bytes.
// The same in-memory locator is reused so the measurement excludes setup and TTC.
func BenchmarkLOB_BlobReads(b *testing.B) {
	payload := strings.Repeat("x", 4*internallob.DefaultLobChunkBytes)
	source, session := newTestLocatorSource(internallob.BLOB, payload, payload)
	blob := NewBlob(openTestLOBConnection(b, session))
	if err := blob.Scan(internallob.NewRowValue(source)); err != nil {
		b.Fatal(err)
	}
	b.Run("WriteTo", func(b *testing.B) {
		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		for b.Loop() {
			blob.readBuffer = source.locator.Pending
			if n, err := blob.WriteTo(io.Discard); err != nil || n != int64(len(payload)) {
				b.Fatalf("WriteTo = (%d, %v)", n, err)
			}
		}
	})
	b.Run("ReadAll", func(b *testing.B) {
		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		for b.Loop() {
			blob.readBuffer = source.locator.Pending
			if data, err := blob.ReadAll(); err != nil || len(data) != len(payload) {
				b.Fatalf("ReadAll = (%d bytes, %v)", len(data), err)
			}
		}
	})
}
