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
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// -----------------------------------------------------------------------------
// Row data structures
// -----------------------------------------------------------------------------

type textLOBRowData struct {
	id   int64
	name string
	text string
}

type blobRowData struct {
	id   int64
	name string
	data []byte
}

// -----------------------------------------------------------------------------
// Prepared INSERT tests
// -----------------------------------------------------------------------------

// TestDriver_Prepared_Insert_Clob_Small ensures the driver can bind and transmit
// CLOB payloads up to 32 KiB via prepared statements. It exercises INSERT
// execution and verifies the RowsAffected metadata returned by the driver.
func TestDriver_Prepared_Insert_Clob_Small(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	rows := []textLOBRowData{
		{
			id:   1,
			name: "aaa",
			text: "hello prepared",
		},
		{
			id:   2,
			name: "bbb",
			text: strings.Repeat("a", 4_000),
		},
		{
			id:   3,
			name: "ccc",
			text: strings.Repeat("b", 20_000),
		},
		{
			id:   4,
			name: "ddd",
			text: strings.Repeat("c", 32*1024),
		},
	}

	runPreparedInsertTextLOB(t, createObjectName("clob1_small"), rows, "CLOB")
}

// TestDriver_Prepared_Insert_Clob_Large covers CLOB payloads larger than 32 KiB to
// ensure the driver can stream large data through prepared statements.
func TestDriver_Prepared_Insert_Clob_Large(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	rows := []textLOBRowData{
		{
			id:   5,
			name: "eee",
			text: strings.Repeat("o", 11*1024*1024), // 11 MiB
		},
		{
			id:   6,
			name: "fff",
			text: strings.Repeat("m", 32*1024*1024), // 32 MiB
		},
		{
			id:   7,
			name: "ggg",
			text: strings.Repeat("t", 40*1024*1024), // 40 MiB
		},
	}

	runPreparedInsertTextLOB(t, createObjectName("clob1_large"), rows, "CLOB")
}

// TestDriver_Prepared_Insert_Nclob_Small
// What it does: Reuses a prepared INSERT with named binds to store four Unicode strings in an
// NCLOB column.
// Expectation: Each execution affects one row and scanning the NCLOB into lob.Text reproduces
// the original UTF-8 string.
// Notes:
//   - The inputs include Japanese, Chinese, Arabic and emoji sequences.
//   - The test requires AL32UTF8 as the database character set and AL16UTF16 as the national
//     character set.
func TestDriver_Prepared_Insert_Nclob_Small(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	rows := []textLOBRowData{
		{
			id:   1,
			name: "aaa",
			text: "hello nclob 山田太郎",
		},
		{
			id:   2,
			name: "bbb",
			text: strings.Repeat("李小龙", 2_000),
		},
		{
			id:   3,
			name: "ccc",
			text: strings.Repeat("مرحبا", 4_000),
		},
		{
			id:   4,
			name: "ddd",
			text: strings.Repeat("👨‍💻🖥️", 1_500),
		},
	}

	runPreparedInsertTextLOB(t, createObjectName("nclob1_small"), rows, "NCLOB")
}

// TestDriver_Prepared_Insert_Blob_Small mirrors the CLOB small insertion test
// but uses BLOB columns bound from Go []byte values (RAW bind type).
func TestDriver_Prepared_Insert_Blob_Small(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	rows := []blobRowData{
		{
			id:   1,
			name: "aaa",
			data: []byte("hello prepared"),
		},
		{
			id:   2,
			name: "bbb",
			data: bytes.Repeat([]byte{0xAB}, 4_000),
		},
		{
			id:   3,
			name: "ccc",
			data: bytes.Repeat([]byte{0xBC}, 20_000),
		},
		{
			id:   4,
			name: "ddd",
			data: bytes.Repeat([]byte{0xCD}, 32*1024),
		},
	}

	runPreparedInsertBlob(t, createObjectName("blob1_small"), rows)
}

// TestDriver_Prepared_Insert_Blob_Large verifies prepared inserts and readback
// for BLOBs larger than 32 KiB.
func TestDriver_Prepared_Insert_Blob_Large(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	rows := []blobRowData{
		{
			id:   5,
			name: "eee",
			data: bytes.Repeat([]byte{0xDE}, 11*1024*1024), // 11 MiB
		},
		{
			id:   6,
			name: "fff",
			data: bytes.Repeat([]byte{0xEF}, 32*1024*1024), // 32 MiB
		},
		{
			id:   7,
			name: "ggg",
			data: bytes.Repeat([]byte{0xFA}, 40*1024*1024), // 40 MiB
		},
	}

	runPreparedInsertBlob(t, createObjectName("blob1_large"), rows)
}

// TestDriver_Prepared_Insert_Blob_1GiB
// What it does: Binds a 1 GiB byte slice to a prepared INSERT and scans the stored value into a
// typed BLOB on the same connection.
// Expectation: The statement affects one row and ReadContext returns the complete input byte
// for byte.
// Notes:
//   - The functional suite runs this memory-intensive test exclusively.
//   - The comparison reads the result in chunks to avoid a second 1 GiB allocation.
func TestDriver_Prepared_Insert_Blob_1GiB(t *testing.T) {
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	table := createObjectName("blob1_gib")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB",
	}); err != nil {
		t.Fatalf("create BLOB table: %v", err)
	}
	deferTableCleanup(t, db, table)

	blobWant := functionalLOBBytes(1 << 30)

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated BLOB connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	insert := fmt.Sprintf("INSERT INTO %s (id, bin) VALUES (:1, :2)", table)
	stmt, err := conn.PrepareContext(ctx, insert)
	if err != nil {
		t.Fatalf("prepare 1 GiB BLOB insert: %v", err)
	}
	t.Cleanup(func() { _ = stmt.Close() })
	result, err := stmt.ExecContext(ctx, int64(1), blobWant)
	if err != nil {
		t.Fatalf("insert 1 GiB BLOB: %v", err)
	}
	if affected, err := result.RowsAffected(); err != nil || affected != 1 {
		t.Fatalf("inserted rows = (%d, %v), want (1, nil)", affected, err)
	}

	got := lob.NewBlob(conn)
	t.Cleanup(func() { _ = got.Close() })
	query := fmt.Sprintf("SELECT bin FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(got); err != nil {
		t.Fatalf("scan inserted BLOB locator: %v", err)
	}
	if err := compareTypedLOBContents(ctx, got.ReadContext, bytes.NewReader(blobWant)); err != nil {
		t.Fatalf("1 GiB BLOB readback differs from inserted value: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Bind ordering tests
// -----------------------------------------------------------------------------

// TestDriver_Insert_BlobPayloadBindOrdering verifies that a large BLOB payload
// stays paired with its named placeholder when its column appears before or
// after the key column. The named arguments are supplied in the opposite order.
func TestDriver_Insert_BlobPayloadBindOrdering(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	ctx := context.Background()
	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	table := createObjectName("blob_payload_bind_order")
	if err := createTable(ctx, db, table, map[string]string{
		"record_key":   "VARCHAR2(40) PRIMARY KEY",
		"blob_payload": "BLOB",
	}); err != nil {
		t.Fatalf("failed to create BLOB bind-order table: %v", err)
	}
	deferTableCleanup(t, db, table)

	payload := functionalLOBBytes(1 << 20)
	payloadArg := sql.Named("blob_payload", payload)
	firstKey := sql.Named("record_key", "payload-column-first")
	secondKey := sql.Named("record_key", "key-column-first")
	selectSQL := fmt.Sprintf("SELECT blob_payload FROM %s WHERE record_key = :record_key", table)

	for _, tc := range []struct {
		name      string
		insertSQL string
		args      []any
		recordKey sql.NamedArg
	}{
		{
			name:      "payload_column_first",
			insertSQL: "INSERT INTO " + table + " (blob_payload, record_key) VALUES (:blob_payload, :record_key)",
			args:      []any{firstKey, payloadArg},
			recordKey: firstKey,
		},
		{
			name:      "key_column_first",
			insertSQL: "INSERT INTO " + table + " (record_key, blob_payload) VALUES (:record_key, :blob_payload)",
			args:      []any{payloadArg, secondKey},
			recordKey: secondKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.ExecContext(ctx, tc.insertSQL, tc.args...); err != nil {
				t.Fatalf("insert with %s order failed: %v", tc.name, err)
			}

			var got lob.Bytes
			if err := db.QueryRowContext(ctx, selectSQL, tc.recordKey).Scan(&got); err != nil {
				t.Fatalf("select inserted BLOB for %s failed: %v", tc.name, err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("BLOB bytes differ for %s: got %d bytes, want %d", tc.name, len(got), len(payload))
			}
		})
	}
}

// TestDriver_Insert_ClobPayloadBindOrdering verifies that a large CLOB string
// stays paired with its named placeholder when its column appears before or
// after the key column. The named arguments are supplied in the opposite order.
func TestDriver_Insert_ClobPayloadBindOrdering(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	ctx := context.Background()
	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	table := createObjectName("clob_payload_bind_order")
	if err := createTable(ctx, db, table, map[string]string{
		"record_key":   "VARCHAR2(40) PRIMARY KEY",
		"clob_payload": "CLOB",
	}); err != nil {
		t.Fatalf("failed to create CLOB bind-order table: %v", err)
	}
	deferTableCleanup(t, db, table)

	payload := strings.Repeat("x", 1<<20)
	payloadArg := sql.Named("clob_payload", payload)
	firstKey := sql.Named("record_key", "payload-column-first")
	secondKey := sql.Named("record_key", "key-column-first")
	selectSQL := fmt.Sprintf("SELECT clob_payload FROM %s WHERE record_key = :record_key", table)

	for _, tc := range []struct {
		name      string
		insertSQL string
		args      []any
		recordKey sql.NamedArg
	}{
		{
			name:      "payload_column_first",
			insertSQL: "INSERT INTO " + table + " (clob_payload, record_key) VALUES (:clob_payload, :record_key)",
			args:      []any{firstKey, payloadArg},
			recordKey: firstKey,
		},
		{
			name:      "key_column_first",
			insertSQL: "INSERT INTO " + table + " (record_key, clob_payload) VALUES (:record_key, :clob_payload)",
			args:      []any{payloadArg, secondKey},
			recordKey: secondKey,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := db.ExecContext(ctx, tc.insertSQL, tc.args...); err != nil {
				t.Fatalf("insert with %s order failed: %v", tc.name, err)
			}

			var got lob.Text
			if err := db.QueryRowContext(ctx, selectSQL, tc.recordKey).Scan(&got); err != nil {
				t.Fatalf("select inserted CLOB for %s failed: %v", tc.name, err)
			}
			if string(got) != payload {
				t.Fatalf("CLOB text differs for %s: got %d bytes, want %d", tc.name, len(got), len(payload))
			}
		})
	}
}

// TestDriver_Insert_MixedTypeBindOrdering checks named-bind association for a
// mixed-type INSERT.
//
// Case:
//   - SQL column and placeholder order: large_clob_text (40 KiB),
//     short_varchar (19 bytes), blob_payload (64 KiB), small_clob_text
//     (16 KiB), national_text (3 characters), amount (987654), record_id (17).
//   - Named arguments are supplied in this order: national_text,
//     small_clob_text, record_id, blob_payload, short_varchar, amount,
//     large_clob_text.
//
// Expected:
//   - At the 4,000-byte threshold, ordinary binds are sent first in placeholder
//     order, followed by deferred binds in placeholder order:
//     short_varchar, national_text, amount, record_id, large_clob_text,
//     blob_payload, small_clob_text.
//   - At the 32,767-byte threshold, small_clob_text remains with ordinary
//     binds: short_varchar, small_clob_text, national_text, amount, record_id,
//     large_clob_text, blob_payload.
//   - Selecting the row returns each value in its matching column.
func TestDriver_Insert_MixedTypeBindOrdering(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	ctx := context.Background()
	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	table := createObjectName("mixed_type_bind_order")
	if err := createTable(ctx, db, table, map[string]string{
		"record_id":       "NUMBER PRIMARY KEY",
		"large_clob_text": "CLOB",
		"short_varchar":   "VARCHAR2(64)",
		"blob_payload":    "BLOB",
		"small_clob_text": "CLOB",
		"national_text":   "NVARCHAR2(32)",
		"amount":          "NUMBER",
	}); err != nil {
		t.Fatalf("failed to create mixed-type bind-order table: %v", err)
	}
	deferTableCleanup(t, db, table)

	// Each run uses the RXD threshold negotiated with the server. Only the
	// 16 KiB CLOB falls between the two possible thresholds.
	largeClobText := strings.Repeat("v", 40*1024)
	shortVarchar := "short varchar value"
	blobPayload := functionalLOBBytes(64 * 1024)
	smallClobText := strings.Repeat("c", 16*1024)
	nationalText := "日本語"
	recordID := int64(17)
	amount := int64(987654)

	// SQL column order defines placeholder order; named arguments use a
	// different order to check that each name stays paired with its value.
	columns := "large_clob_text, short_varchar, blob_payload, " +
		"small_clob_text, national_text, amount, record_id"
	placeholders := ":large_clob_text, :short_varchar, :blob_payload, " +
		":small_clob_text, :national_text, :amount, :record_id"
	insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, columns, placeholders)
	if _, err := db.ExecContext(ctx, insertSQL,
		sql.Named("national_text", nationalText),
		sql.Named("small_clob_text", smallClobText),
		sql.Named("record_id", recordID),
		sql.Named("blob_payload", blobPayload),
		sql.Named("short_varchar", shortVarchar),
		sql.Named("amount", amount),
		sql.Named("large_clob_text", largeClobText),
	); err != nil {
		t.Fatalf("insert with mixed-type named binds failed: %v", err)
	}

	selectSQL := fmt.Sprintf(
		"SELECT large_clob_text, short_varchar, blob_payload, "+
			"small_clob_text, national_text, amount FROM %s WHERE record_id = :record_id",
		table,
	)
	var (
		gotLargeClobText, gotSmallClobText lob.Text
		gotBlobPayload                     lob.Bytes
		gotShortVarchar, gotNationalText   string
		gotAmount                          int64
	)
	if err := db.QueryRowContext(ctx, selectSQL, sql.Named("record_id", recordID)).Scan(
		&gotLargeClobText,
		&gotShortVarchar,
		&gotBlobPayload,
		&gotSmallClobText,
		&gotNationalText,
		&gotAmount,
	); err != nil {
		t.Fatalf("select inserted mixed-type row failed: %v", err)
	}

	if string(gotLargeClobText) != largeClobText {
		t.Errorf("large CLOB text differs: got %d bytes, want %d", len(gotLargeClobText), len(largeClobText))
	}
	if gotShortVarchar != shortVarchar {
		t.Errorf("short VARCHAR2 value differs: got %q, want %q", gotShortVarchar, shortVarchar)
	}
	if !bytes.Equal(gotBlobPayload, blobPayload) {
		t.Errorf("BLOB payload differs: got %d bytes, want %d", len(gotBlobPayload), len(blobPayload))
	}
	if string(gotSmallClobText) != smallClobText {
		t.Errorf("small CLOB text differs: got %d bytes, want %d", len(gotSmallClobText), len(smallClobText))
	}
	if gotNationalText != nationalText {
		t.Errorf("NVARCHAR2 value differs: got %q, want %q", gotNationalText, nationalText)
	}
	if gotAmount != amount {
		t.Errorf("NUMBER value differs: got %d, want %d", gotAmount, amount)
	}
}

// -----------------------------------------------------------------------------
// Temporary LOB tests
// -----------------------------------------------------------------------------

// TestDriver_LOBBindLargeAndEmptyValues
// What it does: Inserts large temporary BLOB, CLOB and NCLOB values, frees the source locators
// and updates the row with zero-length LOBs.
// Expectation: The inserted values match the original data. After the update, all three columns
// contain empty, non-NULL LOBs.
// Notes:
//   - The first read checks binary data and multibyte text using lob.Bytes and lob.Text.
//   - The prepared update binds newly created empty LOBs. IS NULL, DBMS_LOB.GETLENGTH and a second
//     scan check the stored values.
func TestDriver_LOBBindLargeAndEmptyValues(t *testing.T) {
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
	requireUnicodeLOBCharsets(t, ctx, db)

	table := createObjectName("lob_bind")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	blobWant := bytes.Repeat([]byte{0x00, 0x41, 0x80, 0xff}, 32*1024+1) // 128 KiB + 4 bytes
	clobWant := strings.Repeat("CLOB Aé中🙂 ", 16*1024)                   // 256 KiB UTF-8
	nclobWant := strings.Repeat("NCLOB Aé中🙂 ", 16*1024)                 // 272 KiB UTF-8
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated LOB connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	temporaryBlob := writeTemporaryBlob(t, ctx, conn, blobWant)
	temporaryClob := writeTemporaryClob(t, ctx, conn, clobWant)
	temporaryNclob := writeTemporaryNClob(t, ctx, conn, nclobWant)

	// Case 1: Insert large temporary LOB objects and verify their contents.
	insert := fmt.Sprintf("INSERT INTO %s (id, bin, txt, ntxt) VALUES (:1, :2, :3, :4)", table)
	if _, err := conn.ExecContext(ctx, insert, int64(1), temporaryBlob, temporaryClob, temporaryNclob); err != nil {
		t.Fatalf("insert large temporary LOBs: %v", err)
	}
	if err := temporaryBlob.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary BLOB: %v", err)
	}
	if err := temporaryClob.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary CLOB: %v", err)
	}
	if err := temporaryNclob.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary NCLOB: %v", err)
	}

	var blobGot lob.Bytes
	var clobGot, nclobGot lob.Text
	selectValues := fmt.Sprintf("SELECT bin, txt, ntxt FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, selectValues, int64(1)).Scan(&blobGot, &clobGot, &nclobGot); err != nil {
		t.Fatalf("scan inserted values: %v", err)
	}
	if !bytes.Equal(blobGot, blobWant) {
		t.Fatalf("large BLOB round trip mismatch: got %d bytes, want %d", len(blobGot), len(blobWant))
	}
	if got := string(clobGot); got != clobWant {
		t.Fatalf("large CLOB round trip mismatch: got %d bytes, want %d", len(got), len(clobWant))
	}
	if got := string(nclobGot); got != nclobWant {
		t.Fatalf("large NCLOB round trip mismatch: got %d bytes, want %d", len(got), len(nclobWant))
	}

	// Case 2: Update each column with a zero-length temporary LOB object.
	emptyBlob := writeTemporaryBlob(t, ctx, conn, nil)
	emptyClob := writeTemporaryClob(t, ctx, conn, "")
	emptyNclob := writeTemporaryNClob(t, ctx, conn, "")

	update := fmt.Sprintf("UPDATE %s SET bin = :1, txt = :2, ntxt = :3 WHERE id = :4", table)
	stmt, err := conn.PrepareContext(ctx, update)
	if err != nil {
		t.Fatalf("prepare LOB update: %v", err)
	}
	defer stmt.Close()
	if _, err := stmt.ExecContext(ctx, emptyBlob, emptyClob, emptyNclob, int64(1)); err != nil {
		t.Fatalf("update with empty temporary LOBs: %v", err)
	}
	var binNull, txtNull, nclobNull int
	var binLength, txtLength, nclobLength int64
	emptyState := fmt.Sprintf(`SELECT
		CASE WHEN bin IS NULL THEN 1 ELSE 0 END, DBMS_LOB.GETLENGTH(bin),
		CASE WHEN txt IS NULL THEN 1 ELSE 0 END, DBMS_LOB.GETLENGTH(txt),
		CASE WHEN ntxt IS NULL THEN 1 ELSE 0 END, DBMS_LOB.GETLENGTH(ntxt)
		FROM %s WHERE id = :1`, table)
	if err := conn.QueryRowContext(ctx, emptyState, int64(1)).Scan(
		&binNull, &binLength, &txtNull, &txtLength, &nclobNull, &nclobLength,
	); err != nil {
		t.Fatalf("query empty LOB state: %v", err)
	}
	// The SQL values must be non-NULL and have length zero.
	testCases := []struct {
		name     string
		nullFlag int
		length   int64
	}{
		{"BLOB", binNull, binLength},
		{"CLOB", txtNull, txtLength},
		{"NCLOB", nclobNull, nclobLength},
	}
	for _, testCase := range testCases {
		if testCase.nullFlag != 0 || testCase.length != 0 {
			t.Fatalf("empty %s state = (NULL %d, length %d), want (NULL 0, length 0)",
				testCase.name, testCase.nullFlag, testCase.length)
		}
	}

	// Scanning the empty LOBs should return empty public values.
	if err := conn.QueryRowContext(ctx, selectValues, int64(1)).Scan(&blobGot, &clobGot, &nclobGot); err != nil {
		t.Fatalf("scan empty marker values: %v", err)
	}
	if blobGot == nil || len(blobGot) != 0 {
		t.Fatal("expected a non-nil empty BLOB")
	}
	if clobGot != "" || nclobGot != "" {
		t.Fatal("expected empty CLOB and NCLOB values")
	}
}

// TestDriver_TemporaryLOBObjectBindInsert
// What it does: Writes binary and Unicode payloads to temporary LOBs and binds all three typed
// values in one INSERT on their owning connection.
// Expectation: The stored BLOB, CLOB and NCLOB match the inputs. Each source locator remains
// valid and temporary after the insert.
// Notes:
//   - Each payload exceeds a single write chunk. The test checks the byte count returned by
//     WriteContext or WriteStringContext.
//   - The caller frees the temporary LOBs during cleanup.
func TestDriver_TemporaryLOBObjectBindInsert(t *testing.T) {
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
	requireUnicodeLOBCharsets(t, ctx, db)

	table := createObjectName("lob_obj_bind")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Case 1: Stream multiple binary chunks into a temporary BLOB.
	blobWant := bytes.Repeat([]byte{0x00, 0x01, 0x7f, 0x80, 0xff}, 24*1024)
	temporaryBlob := writeTemporaryBlob(t, ctx, conn, blobWant)

	// Case 2: Stream multiple chunks of multibyte UTF-8 text into a
	// temporary CLOB.
	clobWant := strings.Repeat("CLOB café 中 🙂 ", 8*1024)
	temporaryClob := writeTemporaryClob(t, ctx, conn, clobWant)

	// Case 3: Stream multiple chunks of supplementary Unicode text into a
	// temporary NCLOB.
	nclobWant := strings.Repeat("NCLOB नमस्ते 🌏🙂 ", 8*1024)
	temporaryNclob := writeTemporaryNClob(t, ctx, conn, nclobWant)

	// Case 4: Bind the typed temporary LOB objects directly, then verify the
	// permanent table values and confirm the source locators remain caller-owned.
	insert := fmt.Sprintf("INSERT INTO %s (id, bin, txt, ntxt) VALUES (:1, :2, :3, :4)", table)
	if _, err := conn.ExecContext(ctx, insert, int64(1), temporaryBlob, temporaryClob, temporaryNclob); err != nil {
		t.Fatalf("insert temporary LOB objects: %v", err)
	}
	if !temporaryBlob.Valid() || !temporaryBlob.IsTemporary() ||
		!temporaryClob.Valid() || !temporaryClob.IsTemporary() ||
		!temporaryNclob.Valid() || !temporaryNclob.IsTemporary() {
		t.Fatal("binding changed caller-owned temporary LOB state")
	}

	var blobGot lob.Bytes
	var clobGot, nclobGot lob.Text
	query := fmt.Sprintf("SELECT bin, txt, ntxt FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(&blobGot, &clobGot, &nclobGot); err != nil {
		t.Fatalf("scan inserted LOB values: %v", err)
	}
	if !bytes.Equal(blobGot, blobWant) {
		t.Fatalf("inserted BLOB = %d bytes, want %d", len(blobGot), len(blobWant))
	}
	if got := string(clobGot); got != clobWant {
		t.Fatalf("inserted CLOB = %d bytes, want %d", len(got), len(clobWant))
	}
	if got := string(nclobGot); got != nclobWant {
		t.Fatalf("inserted NCLOB = %d bytes, want %d", len(got), len(nclobWant))
	}
}

// TestDriver_TemporaryLOBFileBindInsert
// What it does: Copies a 120 KiB binary file into a temporary BLOB with io.Copy and binds the
// BLOB directly to an INSERT.
// Expectation: The copied byte count matches the file size and the stored lob.Bytes value
// matches the original file contents.
// Notes:
//   - The file contains zero and high-bit bytes. The test closes it before inserting the
//     temporary BLOB on its owning connection.
func TestDriver_TemporaryLOBFileBindInsert(t *testing.T) {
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
	table := createObjectName("lob_file_bind")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	blobWant := bytes.Repeat([]byte{0x00, 0x01, 0x7f, 0x80, 0xff}, 24*1024)
	blobFilePath := filepath.Join(t.TempDir(), "blob-payload.bin")
	if err := os.WriteFile(blobFilePath, blobWant, 0o600); err != nil {
		t.Fatalf("write BLOB source file: %v", err)
	}
	blobFile, err := os.Open(blobFilePath)
	if err != nil {
		t.Fatalf("open BLOB source file: %v", err)
	}

	temporaryBlob, err := lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		_ = blobFile.Close()
		t.Fatalf("create temporary BLOB: %v", err)
	}
	t.Cleanup(func() {
		if err := temporaryBlob.FreeContext(ctx); err != nil {
			t.Errorf("free temporary BLOB: %v", err)
		}
	})

	written, copyErr := io.Copy(temporaryBlob, blobFile)
	closeErr := blobFile.Close()
	if copyErr != nil {
		t.Fatalf("stream BLOB source file into temporary LOB: %v", copyErr)
	}
	if closeErr != nil {
		t.Fatalf("close BLOB source file: %v", closeErr)
	}
	if written != int64(len(blobWant)) {
		t.Fatalf("file bytes copied to temporary BLOB = %d, want %d", written, len(blobWant))
	}

	insert := fmt.Sprintf("INSERT INTO %s (id, bin) VALUES (:1, :2)", table)
	if _, err := conn.ExecContext(ctx, insert, int64(1), temporaryBlob); err != nil {
		t.Fatalf("insert temporary BLOB locator: %v", err)
	}

	var got lob.Bytes
	query := fmt.Sprintf("SELECT bin FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(&got); err != nil {
		t.Fatalf("read inserted BLOB: %v", err)
	}
	if !bytes.Equal(got, blobWant) {
		t.Fatalf("file-backed BLOB readback = %d bytes, want matching %d-byte payload", len(got), len(blobWant))
	}
}

// -----------------------------------------------------------------------------
// Shared helpers
// -----------------------------------------------------------------------------

// requireUnicodeLOBCharsets skips Unicode LOB tests unless the database uses
// AL32UTF8 and the national character set is AL16UTF16.
func requireUnicodeLOBCharsets(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()

	dbCharset, err := fetchNLSCharacterSet(ctx, db)
	if err != nil {
		t.Fatalf("fetch NLS_CHARACTERSET: %v", err)
	}
	if dbCharset != "AL32UTF8" {
		t.Skipf("expected NLS_CHARACTERSET AL32UTF8, got %s", dbCharset)
	}

	ncharCharset, err := fetchNLSNcharCharacterSet(ctx, db)
	if err != nil {
		t.Fatalf("fetch NLS_NCHAR_CHARACTERSET: %v", err)
	}
	if ncharCharset != "AL16UTF16" {
		t.Skipf("expected NLS_NCHAR_CHARACTERSET AL16UTF16, got %s", ncharCharset)
	}
}

// runPreparedInsertTextLOB inserts CLOB or NCLOB rows and verifies their
// affected-row counts and readback.
func runPreparedInsertTextLOB(t *testing.T, table string, rows []textLOBRowData, sqlType string) {
	t.Helper()

	if sqlType != "CLOB" && sqlType != "NCLOB" {
		t.Fatalf("unsupported text LOB type: %s", sqlType)
	}
	column := strings.ToLower(sqlType)

	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	if sqlType == "NCLOB" {
		requireUnicodeLOBCharsets(t, ctx, db)
	}

	cols := map[string]string{
		"id":   "NUMBER PRIMARY KEY",
		"name": "VARCHAR2(20)",
	}
	cols[column] = sqlType

	if err := createTable(ctx, db, table, cols); err != nil {
		t.Fatalf("create %s table: %v", sqlType, err)
	}
	deferTableCleanup(t, db, table)

	insSQL := fmt.Sprintf("INSERT INTO %s (id, name, %s) ", table, column) +
		"VALUES (:id, :n, :c)"
	insStmt, err := db.PrepareContext(ctx, insSQL)
	if err != nil {
		t.Fatalf("prepare insert failed: %v", err)
	}
	defer func() { _ = insStmt.Close() }()

	selectSQL := fmt.Sprintf("SELECT %s FROM %s WHERE id = :1", column, table)
	for _, rr := range rows {
		result, err := insStmt.ExecContext(ctx,
			sql.Named("id", rr.id),
			sql.Named("n", rr.name),
			sql.Named("c", rr.text),
		)

		if err != nil {
			t.Fatalf("exec insert failed for id=%d: %v", rr.id, err)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			t.Fatalf("fetch RowsAffected failed for id=%d: %v", rr.id, err)
		}
		if affected != 1 {
			t.Fatalf("unexpected rows affected for id=%d: got %d want 1", rr.id, affected)
		}

		var gotText lob.Text
		if err := db.QueryRowContext(ctx, selectSQL, rr.id).Scan(&gotText); err != nil {
			t.Fatalf("select inserted row failed for id=%d: %v", rr.id, err)
		}
		if string(gotText) != rr.text {
			t.Fatalf("%s mismatch for id=%d: got %d bytes, want %d", sqlType, rr.id, len(gotText), len(rr.text))
		}
	}
}

// runPreparedInsertBlob executes the prepared BLOB inserts and verifies their
// affected-row counts and readback for payloads within the materialization cap.
func runPreparedInsertBlob(t *testing.T, table string, rows []blobRowData) {
	t.Helper()

	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	cols := map[string]string{
		"id":   "NUMBER PRIMARY KEY",
		"name": "VARCHAR2(20)",
		"blob": "BLOB",
	}

	if err := createTable(ctx, db, table, cols); err != nil {
		t.Fatalf("create BLOB table: %v", err)
	}
	deferTableCleanup(t, db, table)

	insSQL := "INSERT INTO " + table + " (id, name, blob) " +
		"VALUES (:id, :n, :b)"
	insStmt, err := db.PrepareContext(ctx, insSQL)
	if err != nil {
		t.Fatalf("prepare insert failed: %v", err)
	}
	defer func() { _ = insStmt.Close() }()

	selectSQL := fmt.Sprintf("SELECT blob FROM %s WHERE id = :1", table)
	for _, rr := range rows {
		result, err := insStmt.ExecContext(ctx,
			sql.Named("id", rr.id),
			sql.Named("n", rr.name),
			sql.Named("b", rr.data),
		)

		if err != nil {
			t.Fatalf("exec insert failed for id=%d: %v", rr.id, err)
		}

		affected, err := result.RowsAffected()
		if err != nil {
			t.Fatalf("fetch RowsAffected failed for id=%d: %v", rr.id, err)
		}
		if affected != 1 {
			t.Fatalf("unexpected rows affected for id=%d: got %d want 1", rr.id, affected)
		}

		var gotBlob lob.Bytes
		if err := db.QueryRowContext(ctx, selectSQL, rr.id).Scan(&gotBlob); err != nil {
			t.Fatalf("select inserted row failed for id=%d: %v", rr.id, err)
		}
		if !bytes.Equal(gotBlob, rr.data) {
			t.Fatalf("BLOB mismatch for id=%d: got %d bytes, want %d", rr.id, len(gotBlob), len(rr.data))
		}
	}
}
