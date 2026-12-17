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
	"fmt"
	"testing"

	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// TestDriver_TypedLOBQueryRowScans
// What it does: Scans BLOB, CLOB and NCLOB columns with QueryRowContext on a dedicated
// connection and reads each value with ReadContext.
// Expectation: Each typed LOB is valid and matches its input. Scanning SQL NULL into the same
// destinations clears all three locators.
// Notes:
//   - The values fit within a prefetch of 128 bytes for BLOBs or 128 UTF-16 code units for
//     text.
//   - Scanning the CLOB into a BLOB destination must report InvalidLobSource.
func TestDriver_TypedLOBQueryRowScans(t *testing.T) {
	t.Parallel()
	const prefetchSize = 128
	db := openLOBFunctionalDBWithPrefetch(t, prefetchSize)
	ctx := context.Background()
	table := createObjectName("lob_query")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	blobWant := []byte{0, 1, 127, 128, 254, 255}
	clobWant := "CLOB café 🙂"
	nclobWant := "NCLOB नमस्ते 🌏"
	// Keep these fixtures below the prefetch size so this case exercises reads
	// entirely from the prefetched values.
	if len(blobWant) >= prefetchSize ||
		functionalLOBTextSize(clobWant) >= prefetchSize ||
		functionalLOBTextSize(nclobWant) >= prefetchSize {
		t.Fatalf("test fixtures must be smaller than the configured prefetch size of %d", prefetchSize)
	}

	// Pin one Oracle session for inserts and the locator reads below.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	insert := fmt.Sprintf("INSERT INTO %s (id, bin, txt, ntxt) VALUES (:1, :2, :3, :4)", table)
	if _, err := conn.ExecContext(ctx, insert, int64(1), blobWant, clobWant, nclobWant); err != nil {
		t.Fatalf("insert typed LOBs: %v", err)
	}
	insertNull := fmt.Sprintf("INSERT INTO %s (id, bin, txt, ntxt) VALUES (:1, NULL, NULL, NULL)", table)
	if _, err := conn.ExecContext(ctx, insertNull, int64(2)); err != nil {
		t.Fatalf("insert SQL NULL LOBs: %v", err)
	}

	blob := lob.NewBlob(conn)
	clob := lob.NewClob(conn)
	nclob := lob.NewNClob(conn)
	t.Cleanup(func() { _ = blob.Close() })
	t.Cleanup(func() { _ = clob.Close() })
	t.Cleanup(func() { _ = nclob.Close() })
	query := fmt.Sprintf("SELECT bin, txt, ntxt FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(blob, clob, nclob); err != nil {
		t.Fatalf("QueryRow.Scan typed LOBs: %v", err)
	}
	// Case 1: Scan and read non-NULL BLOB, CLOB, and NCLOB values.
	testCases := []struct {
		name         string
		valid        func() bool
		read         func(context.Context, []byte) (int, error)
		wantContents []byte
	}{
		{"BLOB", blob.Valid, blob.ReadContext, blobWant},
		{"CLOB", clob.Valid, clob.ReadContext, []byte(clobWant)},
		{"NCLOB", nclob.Valid, nclob.ReadContext, []byte(nclobWant)},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if !testCase.valid() {
				t.Fatal("expected a valid LOB after Scan")
			}
			got := readTypedLOBContents(t, ctx, testCase.read)
			if !bytes.Equal(got, testCase.wantContents) {
				t.Fatalf("QueryRow %s = %q, want %q", testCase.name, got, testCase.wantContents)
			}
		})
	}

	// Case 2: Scanning SQL NULL clears the locators from the first row.
	if err := conn.QueryRowContext(ctx, query, int64(2)).Scan(blob, clob, nclob); err != nil {
		t.Fatalf("QueryRow.Scan SQL NULL LOBs: %v", err)
	}
	if blob.Valid() || clob.Valid() || nclob.Valid() {
		t.Fatal("a typed LOB destination remained valid after scanning SQL NULL")
	}

	// Case 3: A CLOB locator cannot be scanned into a BLOB destination.
	wrongKind := lob.NewBlob(conn)
	t.Cleanup(func() { _ = wrongKind.Close() })
	wrongKindQuery := fmt.Sprintf("SELECT txt FROM %s WHERE id = :1", table)
	err = conn.QueryRowContext(ctx, wrongKindQuery, int64(1)).Scan(wrongKind)
	assertLOBErrorCode(t, oracleErrors.InvalidLobSource, err)
}

// typedLOBGetterCase holds a typed LOB and its expected metadata.
type typedLOBGetterCase struct {
	name  string
	value interface {
		Valid() bool
		IsTemporary() bool
		IsOpen() (bool, error)
		IsOpenContext(context.Context) (bool, error)
		Size() (int64, error)
		SizeContext(context.Context) (int64, error)
		ChunkSize() (int64, error)
		ChunkSizeContext(context.Context) (int64, error)
	}
	size      int64
	temporary bool
}

// checkTypedLOBGetterAPIs calls the public getters shared by typed LOB values.
func checkTypedLOBGetterAPIs(t *testing.T, ctx context.Context, testCases []typedLOBGetterCase) {
	t.Helper()
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			valid, temporary := testCase.value.Valid(), testCase.value.IsTemporary()
			if !valid || temporary != testCase.temporary {
				t.Fatalf("metadata = (valid %t, temporary %t), want (true, %t)",
					valid, temporary, testCase.temporary)
			}
			if open, err := testCase.value.IsOpen(); err != nil || open {
				t.Fatalf("IsOpen() = (%t, %v), want (false, nil)", open, err)
			}
			if open, err := testCase.value.IsOpenContext(ctx); err != nil || open {
				t.Fatalf("IsOpenContext() = (%t, %v), want (false, nil)", open, err)
			}
			if size, err := testCase.value.Size(); err != nil || size != testCase.size {
				t.Fatalf("Size() = (%d, %v), want (%d, nil)", size, err, testCase.size)
			}
			if size, err := testCase.value.SizeContext(ctx); err != nil || size != testCase.size {
				t.Fatalf("SizeContext() = (%d, %v), want (%d, nil)", size, err, testCase.size)
			}
			chunkSize, err := testCase.value.ChunkSize()
			if err != nil || chunkSize <= 0 {
				t.Fatalf("ChunkSize() = (%d, %v), want a positive size", chunkSize, err)
			}
			if got, err := testCase.value.ChunkSizeContext(ctx); err != nil || got != chunkSize {
				t.Fatalf("ChunkSizeContext() = (%d, %v), want (%d, nil)", got, err, chunkSize)
			}
		})
	}
}

// TestDriver_TypedLOBPersistentGetterAPIs
// What it does: Inserts binary and Unicode data into BLOB, CLOB and NCLOB columns and scans the
// row into typed LOBs on a dedicated connection.
// Expectation: Each locator is valid, persistent and initially closed. Both forms of Size and
// ChunkSize must agree.
// Notes:
//   - Size counts bytes for the BLOB and UTF-16 code units for the CLOB and NCLOB.
//   - The chunk size must be positive. Both IsOpen and IsOpenContext must return false.
func TestDriver_TypedLOBPersistentGetterAPIs(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 8)
	ctx := context.Background()
	table := createObjectName("lob_getters")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	blobWant := []byte("persistent BLOB")
	clobWant := "persistent CLOB café 🙂"
	nclobWant := "persistent NCLOB नमस्ते 🌏"
	insert := fmt.Sprintf("INSERT INTO %s (id, bin, txt, ntxt) VALUES (:1, :2, :3, :4)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), blobWant, clobWant, nclobWant); err != nil {
		t.Fatalf("insert persistent LOBs: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	persistentBlob := lob.NewBlob(conn)
	persistentClob := lob.NewClob(conn)
	persistentNclob := lob.NewNClob(conn)
	t.Cleanup(func() { _ = persistentBlob.Close() })
	t.Cleanup(func() { _ = persistentClob.Close() })
	t.Cleanup(func() { _ = persistentNclob.Close() })
	query := fmt.Sprintf("SELECT bin, txt, ntxt FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(persistentBlob, persistentClob, persistentNclob); err != nil {
		t.Fatalf("scan persistent LOBs: %v", err)
	}

	testCases := []typedLOBGetterCase{
		{"persistent BLOB", persistentBlob, int64(len(blobWant)), false},
		{"persistent CLOB", persistentClob, functionalLOBTextSize(clobWant), false},
		{"persistent NCLOB", persistentNclob, functionalLOBTextSize(nclobWant), false},
	}
	checkTypedLOBGetterAPIs(t, ctx, testCases)
}

// TestDriver_TypedLOBTemporaryGetterAPIs
// What it does: Creates a temporary BLOB, CLOB and NCLOB on one connection and writes binary
// and Unicode data before checking their metadata.
// Expectation: All three locators are valid, temporary and closed. Each size matches the input
// and each chunk size is positive.
// Notes:
//   - WriteContext writes the BLOB. WriteStringContext writes the CLOB and NCLOB.
//   - Both forms of each getter must agree. Text sizes count UTF-16 code units, including two
//     for each emoji.
func TestDriver_TypedLOBTemporaryGetterAPIs(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 8)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	blobWant := []byte("temporary BLOB")
	clobWant := "temporary CLOB café 🙂"
	nclobWant := "temporary NCLOB नमस्ते 🌏"

	temporaryBlob := writeTemporaryBlob(t, ctx, conn, blobWant)
	temporaryClob := writeTemporaryClob(t, ctx, conn, clobWant)
	temporaryNclob := writeTemporaryNClob(t, ctx, conn, nclobWant)

	testCases := []typedLOBGetterCase{
		{"temporary BLOB", temporaryBlob, int64(len(blobWant)), true},
		{"temporary CLOB", temporaryClob, functionalLOBTextSize(clobWant), true},
		{"temporary NCLOB", temporaryNclob, functionalLOBTextSize(nclobWant), true},
	}
	checkTypedLOBGetterAPIs(t, ctx, testCases)
}

// TestDriver_TypedLOBTemporaryOpenCloseTrim
// What it does: Writes a temporary BLOB, CLOB and NCLOB, then opens, closes, trims and frees
// each value on the same connection.
// Expectation: Both IsOpen variants follow the local open state. SizeContext reports the
// trimmed length and Valid returns false after FreeContext.
// Notes:
//   - Write and WriteStringContext report bytes written. Trimming removes the final '!' using a
//     byte count for the BLOB and UTF-16 code units for text.
//   - Each text value ends with an emoji followed by '!', so the trim preserves the full
//     surrogate pair.
func TestDriver_TypedLOBTemporaryOpenCloseTrim(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}
	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("open dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Trim the trailing '!' from each payload, keeping both emoji intact.
	blobPayload := []byte("temporary BLOB!")
	clobPayload := "café 🙂!"
	nclobPayload := "नमस्ते 🌏!"

	blob, err := lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary BLOB: %v", err)
	}
	t.Cleanup(func() {
		if blob.Valid() {
			if err := blob.FreeContext(ctx); err != nil {
				t.Errorf("free temporary BLOB: %v", err)
			}
		}
	})

	clob, err := lob.CreateTemporaryClob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary CLOB: %v", err)
	}
	t.Cleanup(func() {
		if clob.Valid() {
			if err := clob.FreeContext(ctx); err != nil {
				t.Errorf("free temporary CLOB: %v", err)
			}
		}
	})

	nclob, err := lob.CreateTemporaryNClob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary NCLOB: %v", err)
	}
	t.Cleanup(func() {
		if nclob.Valid() {
			if err := nclob.FreeContext(ctx); err != nil {
				t.Errorf("free temporary NCLOB: %v", err)
			}
		}
	})

	testCases := []struct {
		name  string
		value interface {
			OpenContext(context.Context) error
			IsOpen() (bool, error)
			IsOpenContext(context.Context) (bool, error)
			CloseServerContext(context.Context) error
			TrimContext(context.Context, int64) error
			SizeContext(context.Context) (int64, error)
			FreeContext(context.Context) error
			Valid() bool
		}
		write          func() (int, error)
		wantWriteBytes int
		trimSize       int64
	}{
		{
			name:           "BLOB",
			value:          blob,
			write:          func() (int, error) { return blob.Write(blobPayload) },
			wantWriteBytes: len(blobPayload),
			trimSize:       int64(len(blobPayload) - 1),
		},
		{
			name:           "CLOB",
			value:          clob,
			write:          func() (int, error) { return clob.WriteStringContext(ctx, clobPayload) },
			wantWriteBytes: len(clobPayload),
			trimSize:       functionalLOBTextSize(clobPayload) - 1,
		},
		{
			name:           "NCLOB",
			value:          nclob,
			write:          func() (int, error) { return nclob.WriteStringContext(ctx, nclobPayload) },
			wantWriteBytes: len(nclobPayload),
			trimSize:       functionalLOBTextSize(nclobPayload) - 1,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if n, err := testCase.write(); err != nil || n != testCase.wantWriteBytes {
				t.Fatalf("write temporary %s = (%d, %v), want (%d, nil)", testCase.name, n, err, testCase.wantWriteBytes)
			}
			if err := testCase.value.OpenContext(ctx); err != nil {
				t.Fatalf("open temporary %s: %v", testCase.name, err)
			}
			if open, err := testCase.value.IsOpen(); err != nil || !open {
				t.Fatalf("%s IsOpen() = (%t, %v), want (true, nil)", testCase.name, open, err)
			}
			if open, err := testCase.value.IsOpenContext(ctx); err != nil || !open {
				t.Fatalf("%s IsOpenContext() = (%t, %v), want (true, nil)", testCase.name, open, err)
			}
			if err := testCase.value.CloseServerContext(ctx); err != nil {
				t.Fatalf("close temporary %s: %v", testCase.name, err)
			}
			if open, err := testCase.value.IsOpen(); err != nil || open {
				t.Fatalf("%s IsOpen() after close = (%t, %v), want (false, nil)", testCase.name, open, err)
			}
			if open, err := testCase.value.IsOpenContext(ctx); err != nil || open {
				t.Fatalf("%s IsOpenContext() after close = (%t, %v), want (false, nil)", testCase.name, open, err)
			}
			if err := testCase.value.TrimContext(ctx, testCase.trimSize); err != nil {
				t.Fatalf("trim temporary %s: %v", testCase.name, err)
			}
			if size, err := testCase.value.SizeContext(ctx); err != nil || size != testCase.trimSize {
				t.Fatalf("%s SizeContext() after trim = (%d, %v), want (%d, nil)", testCase.name, size, err, testCase.trimSize)
			}
			if err := testCase.value.FreeContext(ctx); err != nil {
				t.Fatalf("free temporary %s: %v", testCase.name, err)
			}
			if testCase.value.Valid() {
				t.Fatalf("%s Valid() = true after FreeContext()", testCase.name)
			}
		})
	}
}
