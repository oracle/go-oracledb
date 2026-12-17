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

package oracle

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// deferTableCleanup schedules a table drop even if the functional test fails.
// The drop has its own timeout because the test context is canceled before cleanup.
func deferTableCleanup(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := dropTable(ctx, db, table); err != nil {
			t.Errorf("drop table %s: %v", table, err)
		}
	})
}

// assertLOBErrorCode asserts that err is the requested Oracle error.
func assertLOBErrorCode(t *testing.T, want oracleErrors.ErrorCode, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %s, got nil", want)
	}
	var sqlErr oracleErrors.SQLError
	if !errors.As(err, &sqlErr) {
		t.Fatalf("expected SQL error %s, got %T: %v", want, err, err)
	}
	if got := sqlErr.ErrorCode(); got != string(want) {
		t.Fatalf("error code = %s, want %s (error: %v)", got, want, err)
	}
}

const lobTestReadBufferSize = 32 * 1024

// readTypedLOBContents reads a typed LOB through successive 32 KiB buffers.
func readTypedLOBContents(t *testing.T, ctx context.Context, read func(context.Context, []byte) (int, error)) []byte {
	t.Helper()
	var output bytes.Buffer
	buffer := make([]byte, lobTestReadBufferSize)
	for {
		n, err := read(ctx, buffer)
		if n > 0 {
			_, _ = output.Write(buffer[:n])
		}
		if err == io.EOF {
			return output.Bytes()
		}
		if err != nil {
			t.Fatalf("read typed LOB: %v", err)
		}
	}
}

// compareTypedLOBContents compares a streamed LOB with expected in bounded
// chunks and reports the zero-based byte offset of the first difference.
func compareTypedLOBContents(ctx context.Context, read func(context.Context, []byte) (int, error), expected io.Reader) error {
	got := make([]byte, lobTestReadBufferSize)
	want := make([]byte, lobTestReadBufferSize)
	var offset int
	for {
		n, readErr := read(ctx, got)
		if n < 0 || n > len(got) {
			return fmt.Errorf("LOB read returned %d bytes into a %d-byte buffer", n, len(got))
		}

		m, err := io.ReadFull(expected, want[:n])
		if !bytes.Equal(got[:m], want[:m]) {
			i := 0
			for got[i] == want[i] {
				i++
			}
			return fmt.Errorf("LOB content mismatch at byte %d: got 0x%02x, want 0x%02x", offset+i, got[i], want[i])
		}
		offset += m
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return fmt.Errorf("LOB has extra data at byte %d", offset)
		}
		if err != nil {
			return fmt.Errorf("read expected LOB: %w", err)
		}

		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("read LOB: %w", readErr)
		}
		if n == 0 {
			return fmt.Errorf("read LOB: %w", io.ErrNoProgress)
		}
	}

	// Both streams must end at the same byte.
	if _, err := io.ReadFull(expected, want[:1]); err == nil {
		return fmt.Errorf("LOB ended early at byte %d", offset)
	} else if err != io.EOF {
		return fmt.Errorf("read expected LOB: %w", err)
	}
	return nil
}

// openLOBFunctionalDBWithPrefetch opens a functional *sql.DB with the requested
// LOB prefetch size and limits its pool to one open connection.
func openLOBFunctionalDBWithPrefetch(t *testing.T, lobPrefetchSize int) *sql.DB {
	t.Helper()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}
	dsn := TestingConfig.GetConnectionString()
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	dsn += fmt.Sprintf("%soracle.go.DriverProperties.DefaultLobPrefetchSize=%d", separator, lobPrefetchSize)
	db, err := sql.Open(TestingConfig.Driver.Name, dsn)
	if err != nil {
		t.Fatalf("open test DB: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := db.PingContext(context.Background()); err != nil {
		t.Fatalf("ping test DB: %v", err)
	}
	return db
}

// functionalLOBBytes builds reproducible data that varies across chunks.
// Seeding by size also gives different-sized BLOBs distinct prefixes.
func functionalLOBBytes(size int) []byte {
	var seed [32]byte
	binary.LittleEndian.PutUint64(seed[:], uint64(size))
	payload := make([]byte, size)
	_, _ = rand.NewChaCha8(seed).Read(payload)
	return payload
}

// functionalLOBText builds UTF-8 text with single- and multi-unit characters.
func functionalLOBText(minCharacters int) string {
	return strings.Repeat("A", minCharacters) + "Go Oracle LOB functional test: Aé中🙂\n"
}

// functionalLOBTextSize returns the length of value in UTF-16 code units.
func functionalLOBTextSize(value string) int64 {
	var size int64
	for _, character := range value {
		size += int64(utf16.RuneLen(character))
	}
	return size
}

// writeTemporaryBlob creates a temporary BLOB and writes payload through its
// public WriteContext API. It registers fallback cleanup; conn must remain open
// until the value is freed.
func writeTemporaryBlob(t *testing.T, ctx context.Context, conn *sql.Conn, payload []byte) *lob.Blob {
	t.Helper()
	value, err := lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary BLOB: %v", err)
	}
	t.Cleanup(func() {
		if value.Valid() {
			if err := value.Free(); err != nil {
				t.Errorf("free temporary BLOB: %v", err)
			}
		}
	})
	if n, err := value.WriteContext(ctx, payload); err != nil || n != len(payload) {
		t.Fatalf("write temporary BLOB = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	return value
}

// writeTemporaryClob creates a temporary CLOB and writes UTF-8 text through
// its public WriteStringContext API. It registers fallback cleanup; conn must
// remain open until the value is freed.
func writeTemporaryClob(t *testing.T, ctx context.Context, conn *sql.Conn, payload string) *lob.Clob {
	t.Helper()
	value, err := lob.CreateTemporaryClob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary CLOB: %v", err)
	}
	t.Cleanup(func() {
		if value.Valid() {
			if err := value.Free(); err != nil {
				t.Errorf("free temporary CLOB: %v", err)
			}
		}
	})
	if n, err := value.WriteStringContext(ctx, payload); err != nil || n != len(payload) {
		t.Fatalf("write temporary CLOB = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	return value
}

// writeTemporaryNClob creates a temporary NCLOB and writes UTF-8 text through
// its public WriteStringContext API. It registers fallback cleanup; conn must
// remain open until the value is freed.
func writeTemporaryNClob(t *testing.T, ctx context.Context, conn *sql.Conn, payload string) *lob.NClob {
	t.Helper()
	value, err := lob.CreateTemporaryNClob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary NCLOB: %v", err)
	}
	t.Cleanup(func() {
		if value.Valid() {
			if err := value.Free(); err != nil {
				t.Errorf("free temporary NCLOB: %v", err)
			}
		}
	})
	if n, err := value.WriteStringContext(ctx, payload); err != nil || n != len(payload) {
		t.Fatalf("write temporary NCLOB = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	return value
}
