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

type clobRowData struct {
	id int64
	n  string
	c  string
}

type textLOBRowData struct {
	id int64
	n  string
	c  string
}

type blobRowData struct {
	id int64
	n  string
	b  []byte
}

// TestDriver_Prepared_Insert_Clob_Small ensures the driver can bind and transmit
// CLOB payloads up to 32KB via prepared statements. It exercises INSERT
// execution and verifies the RowsAffected metadata returned by the driver.
func TestDriver_Prepared_Insert_Clob_Small(t *testing.T) {
	t.Parallel()
	rows := []textLOBRowData{
		{
			id: 1,
			n:  "aaa",
			c:  "hello prepared",
		},
		{
			id: 2,
			n:  "bbb",
			c:  strings.Repeat("a", 4000),
		},
		{
			id: 3,
			n:  "ccc",
			c:  strings.Repeat("b", 20000),
		},
		{
			id: 4,
			n:  "ddd",
			c:  strings.Repeat("c", 32768),
		},
	}

	runPreparedInsertTextLOB(t, createObjectName("clob1_small"), rows, lob.CLOB)
}

// TestDriver_Prepared_Insert_Clob_Large covers CLOB payloads larger than 32KB to
// ensure the driver can stream large data through prepared statements.
func TestDriver_Prepared_Insert_Clob_Large(t *testing.T) {
	t.Parallel()
	rows := []textLOBRowData{
		{
			id: 5,
			n:  "eee",
			c:  strings.Repeat("o", 11534336), // 11MB
		},
		{
			id: 6,
			n:  "fff",
			c:  strings.Repeat("m", 33554432), // 32MB
		},
		{
			id: 7,
			n:  "ggg",
			c:  strings.Repeat("t", 41943040), // 40MB
		},
	}

	runPreparedInsertTextLOB(t, createObjectName("clob1_large"), rows, lob.CLOB)
}

// TestDriver_Prepared_Insert_Blob_Small mirrors the CLOB small insertion test
// but uses BLOB columns bound from Go []byte values (RAW bind type).
func TestDriver_Prepared_Insert_Blob_Small(t *testing.T) {
	t.Parallel()
	rows := []blobRowData{
		{
			id: 1,
			n:  "aaa",
			b:  []byte("hello prepared"),
		},
		{
			id: 2,
			n:  "bbb",
			b:  bytes.Repeat([]byte{0xAB}, 4000),
		},
		{
			id: 3,
			n:  "ccc",
			b:  bytes.Repeat([]byte{0xBC}, 20000),
		},
		{
			id: 4,
			n:  "ddd",
			b:  bytes.Repeat([]byte{0xCD}, 32768),
		},
	}

	runPreparedInsertBlob(t, createObjectName("blob1_small"), rows)
}

// TestDriver_Prepared_Insert_Blob_Large covers large BLOB payloads to verify
// inserts via prepared statements continues to work for >32KB data.
func TestDriver_Prepared_Insert_Blob_Large(t *testing.T) {
	t.Parallel()
	rows := []blobRowData{
		{
			id: 5,
			n:  "eee",
			b:  bytes.Repeat([]byte{0xDE}, 11534336), // 11MB
		},
		{
			id: 6,
			n:  "fff",
			b:  bytes.Repeat([]byte{0xEF}, 33554432), // 32MB
		},
		{
			id: 7,
			n:  "ggg",
			b:  bytes.Repeat([]byte{0xFA}, 41943040), // 40MB
		},
	}

	runPreparedInsertBlob(t, createObjectName("blob1_large"), rows)
}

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

	payload := make([]byte, 1<<20)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}

	for _, tc := range []struct {
		name          string
		columns       string
		placeholders  string
		argumentOrder []string
		recordKey     string
	}{
		{
			name:          "payload_column_first",
			columns:       "blob_payload, record_key",
			placeholders:  ":blob_payload, :record_key",
			argumentOrder: []string{"record_key", "blob_payload"},
			recordKey:     "payload-column-first",
		},
		{
			name:          "key_column_first",
			columns:       "record_key, blob_payload",
			placeholders:  ":record_key, :blob_payload",
			argumentOrder: []string{"blob_payload", "record_key"},
			recordKey:     "key-column-first",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argsByName := map[string]any{
				"blob_payload": sql.Named("blob_payload", payload),
				"record_key":   sql.Named("record_key", tc.recordKey),
			}
			args := make([]any, 0, len(tc.argumentOrder))
			for _, name := range tc.argumentOrder {
				args = append(args, argsByName[name])
			}

			insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, tc.columns, tc.placeholders)
			if _, err := db.ExecContext(ctx, insertSQL, args...); err != nil {
				t.Fatalf("insert with %s order failed: %v", tc.name, err)
			}

			var got lob.Bytes
			selectSQL := fmt.Sprintf("SELECT blob_payload FROM %s WHERE record_key = :record_key", table)
			if err := db.QueryRowContext(ctx, selectSQL, sql.Named("record_key", tc.recordKey)).Scan(&got); err != nil {
				t.Fatalf("select inserted BLOB for %s failed: %v", tc.name, err)
			}
			if !bytes.Equal([]byte(got), payload) {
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
	for _, tc := range []struct {
		name          string
		columns       string
		placeholders  string
		argumentOrder []string
		recordKey     string
	}{
		{
			name:          "payload_column_first",
			columns:       "clob_payload, record_key",
			placeholders:  ":clob_payload, :record_key",
			argumentOrder: []string{"record_key", "clob_payload"},
			recordKey:     "payload-column-first",
		},
		{
			name:          "key_column_first",
			columns:       "record_key, clob_payload",
			placeholders:  ":record_key, :clob_payload",
			argumentOrder: []string{"clob_payload", "record_key"},
			recordKey:     "key-column-first",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argsByName := map[string]any{
				"clob_payload": sql.Named("clob_payload", payload),
				"record_key":   sql.Named("record_key", tc.recordKey),
			}
			args := make([]any, 0, len(tc.argumentOrder))
			for _, name := range tc.argumentOrder {
				args = append(args, argsByName[name])
			}

			insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", table, tc.columns, tc.placeholders)
			if _, err := db.ExecContext(ctx, insertSQL, args...); err != nil {
				t.Fatalf("insert with %s order failed: %v", tc.name, err)
			}

			var got lob.Text
			selectSQL := fmt.Sprintf("SELECT clob_payload FROM %s WHERE record_key = :record_key", table)
			if err := db.QueryRowContext(ctx, selectSQL, sql.Named("record_key", tc.recordKey)).Scan(&got); err != nil {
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

	// These payload sizes exercise both RXD thresholds for deferred binds. The
	// large Go string uses a CLOB destination; the shorter VARCHAR2 value stays small.
	largeClobText := strings.Repeat("v", 40*1024)
	shortVarchar := "short varchar value"
	blobPayload := make([]byte, 64*1024)
	for i := range blobPayload {
		blobPayload[i] = byte(i*31 + 7)
	}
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
	argsByName := map[string]any{
		"large_clob_text": sql.Named("large_clob_text", largeClobText),
		"short_varchar":   sql.Named("short_varchar", shortVarchar),
		"blob_payload":    sql.Named("blob_payload", blobPayload),
		"small_clob_text": sql.Named("small_clob_text", smallClobText),
		"national_text":   sql.Named("national_text", nationalText),
		"amount":          sql.Named("amount", amount),
		"record_id":       sql.Named("record_id", recordID),
	}
	argumentOrder := []string{
		"national_text", "small_clob_text", "record_id", "blob_payload", "short_varchar", "amount", "large_clob_text",
	}
	args := make([]any, 0, len(argumentOrder))
	for _, name := range argumentOrder {
		args = append(args, argsByName[name])
	}
	if _, err := db.ExecContext(ctx, insertSQL, args...); err != nil {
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
	if !bytes.Equal([]byte(gotBlobPayload), blobPayload) {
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

func runPreparedInsertClob(t *testing.T, table string, rows []clobRowData) {
	t.Helper()

	if TestingConfig == nil {
		t.Skip("No configuration available")
	}
	prefetchSize := 33554432 // 32 MB
	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	cols := map[string]string{
		"id":   "NUMBER PRIMARY KEY",
		"name": "VARCHAR2(20)",
		"clob": "CLOB",
	}

	if err := createTable(ctx, db, table, cols); err != nil {
		t.Skipf("Skipping prepared insert CLOB test (create failed): %v", err)
		return
	}
	deferTableCleanup(t, db, table)

	insSQL := "INSERT INTO " + table + " (id, name, clob) " +
		"VALUES (:id, :n, :c)"
	insStmt, err := db.PrepareContext(ctx, insSQL)
	if err != nil {
		t.Fatalf("prepare insert failed: %v", err)
	}
	defer func() { _ = insStmt.Close() }()

	for _, rr := range rows {
		result, err := insStmt.ExecContext(ctx,
			sql.Named("id", rr.id),
			sql.Named("n", rr.n),
			sql.Named("c", rr.c),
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

		if len(rr.c) > prefetchSize {
			t.Skip()
		}
		var gotClob string
		err = db.QueryRowContext(ctx,
			fmt.Sprintf("SELECT clob FROM %s WHERE id = %d", table, rr.id),
		).Scan(&gotClob)
		if err != nil {
			t.Fatalf("select inserted row failed for id=%d: %v", rr.id, err)
		}
		if gotClob != rr.c {
			t.Fatalf("unexpected clob for id=%d: got length %d want %d", rr.id, len(gotClob), len(rr.c))
		}
	}
}

// TestDriver_Prepared_Insert_Blob_1GiB verifies an ordinary []byte BLOB bind
// can insert and read back a 1 GiB payload. It runs exclusively in the
// functional category because it is memory-intensive.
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

	blobWant := bytes.Repeat([]byte{0xA5}, 1<<30)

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
	if err := compareTypedLOBContents(t, ctx, got.ReadContext, bytes.NewReader(blobWant)); err != nil {
		t.Fatalf("1 GiB BLOB readback differs from inserted value: %v", err)
	}
}

// runPreparedInsertTextLOB inserts CLOB or NCLOB rows and verifies their
// affected-row counts and readback.
func runPreparedInsertTextLOB(t *testing.T, table string, rows []textLOBRowData, kind lob.Kind) {
	t.Helper()

	column, sqlType := "", ""
	switch kind {
	case lob.CLOB:
		column, sqlType = "clob", "CLOB"
	case lob.NCLOB:
		column, sqlType = "nclob", "NCLOB"
	default:
		t.Fatalf("unsupported text LOB kind: %v", kind)
	}

	if TestingConfig == nil {
		t.Skip("No configuration available")
	}
	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	if kind == lob.NCLOB {
		dbCharset, err := fetchNLSCharacterSet(ctx, db)
		if err != nil {
			t.Fatalf("fetch NLS_CHARACTERSET: %v", err)
		}
		ncharCharset, err := fetchNLSNcharCharacterSet(ctx, db)
		if err != nil {
			t.Fatalf("fetch NLS_NCHAR_CHARACTERSET: %v", err)
		}
		if dbCharset != "AL32UTF8" {
			t.Skipf("skipping prepared insert NCLOB test: expected NLS_CHARACTERSET AL32UTF8, got %s", dbCharset)
		}
		if ncharCharset != "AL16UTF16" {
			t.Skipf("skipping prepared insert NCLOB test: expected NLS_NCHAR_CHARACTERSET AL16UTF16, got %s", ncharCharset)
		}
	}

	cols := map[string]string{
		"id":   "NUMBER PRIMARY KEY",
		"name": "VARCHAR2(20)",
	}
	cols[column] = sqlType

	if err := createTable(ctx, db, table, cols); err != nil {
		t.Skipf("Skipping prepared insert %s test (create failed): %v", sqlType, err)
		return
	}
	deferTableCleanup(t, db, table)

	insSQL := fmt.Sprintf("INSERT INTO %s (id, name, %s) ", table, column) +
		"VALUES (:id, :n, :c)"
	insStmt, err := db.PrepareContext(ctx, insSQL)
	if err != nil {
		t.Fatalf("prepare insert failed: %v", err)
	}
	defer func() { _ = insStmt.Close() }()

	for _, rr := range rows {
		result, err := insStmt.ExecContext(ctx,
			sql.Named("id", rr.id),
			sql.Named("n", rr.n),
			sql.Named("c", rr.c),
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
		err = db.QueryRowContext(ctx,
			fmt.Sprintf("SELECT %s FROM %s WHERE id = %d", column, table, rr.id),
		).Scan(&gotText)
		if err != nil {
			t.Fatalf("select inserted row failed for id=%d: %v", rr.id, err)
		}
		if string(gotText) != rr.c {
			t.Fatalf("%s mismatch for id=%d: got %d bytes, want %d", sqlType, rr.id, len(gotText), len(rr.c))
		}
	}
}

// runPreparedInsertBlob executes the prepared BLOB inserts and verifies their
// affected-row counts and readback for payloads within the materialization cap.
func runPreparedInsertBlob(t *testing.T, table string, rows []blobRowData) {
	t.Helper()

	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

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
		t.Skipf("Skipping prepared insert BLOB test (create failed): %v", err)
		return
	}
	deferTableCleanup(t, db, table)

	insSQL := "INSERT INTO " + table + " (id, name, blob) " +
		"VALUES (:id, :n, :b)"
	insStmt, err := db.PrepareContext(ctx, insSQL)
	if err != nil {
		t.Fatalf("prepare insert failed: %v", err)
	}
	defer func() { _ = insStmt.Close() }()

	for _, rr := range rows {
		result, err := insStmt.ExecContext(ctx,
			sql.Named("id", rr.id),
			sql.Named("n", rr.n),
			sql.Named("b", rr.b),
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

		if len(rr.b) > 33554432 {
			t.Skip()
		}
		var gotBlob lob.Bytes
		err = db.QueryRowContext(ctx,
			fmt.Sprintf("SELECT blob FROM %s WHERE id = %d", table, rr.id),
		).Scan(&gotBlob)
		if err != nil {
			t.Fatalf("select inserted row failed for id=%d: %v", rr.id, err)
		}
		if !bytes.Equal(gotBlob, rr.b) {
			t.Fatalf("BLOB mismatch for id=%d: got %d bytes, want %d", rr.id, len(gotBlob), len(rr.b))
		}
	}
}

// TestDriver_Prepared_Insert_Nclob_Small verifies prepared NCLOB inserts with
// accented, non-Latin, and supplementary Unicode text.
func TestDriver_Prepared_Insert_Nclob_Small(t *testing.T) {
	t.Parallel()
	rows := []textLOBRowData{
		{
			id: 1,
			n:  "aaa",
			c:  "hello nclob 山田太郎",
		},
		{
			id: 2,
			n:  "bbb",
			c:  strings.Repeat("李小龙", 2000),
		},
		{
			id: 3,
			n:  "ccc",
			c:  strings.Repeat("مرحبا", 4000),
		},
		{
			id: 4,
			n:  "ddd",
			c:  strings.Repeat("👨‍💻🖥️", 1500),
		},
	}

	runPreparedInsertTextLOB(t, createObjectName("nclob1_small"), rows, lob.NCLOB)
}

// TestDriver_LOBBindLargeAndEmptyValues checks large and empty temporary LOB
// object inserts for BLOB, CLOB, and NCLOB.
//
// Setup and readback:
//   - Create a table with BLOB, CLOB, and NCLOB columns.
//   - Write each large value to a temporary LOB, bind it in INSERT, and verify
//     the persistent table contents.
//   - Update the row with explicitly trimmed temporary LOB objects and verify
//     their SQL NULL status and DBMS_LOB.GETLENGTH.
//
// Cases:
//   - 128 KiB BLOB, 256 KiB UTF-8 CLOB, and 272 KiB UTF-8 NCLOB round-trip.
//   - Empty temporary LOB values remain non-NULL, zero-length LOBs after UPDATE.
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
	if err := emptyBlob.TrimContext(ctx, 0); err != nil {
		t.Fatalf("trim temporary BLOB to empty: %v", err)
	}
	if err := emptyClob.TrimContext(ctx, 0); err != nil {
		t.Fatalf("trim temporary CLOB to empty: %v", err)
	}
	if err := emptyNclob.TrimContext(ctx, 0); err != nil {
		t.Fatalf("trim temporary NCLOB to empty: %v", err)
	}
	update := fmt.Sprintf("UPDATE %s SET bin = :1, txt = :2, ntxt = :3 WHERE id = :4", table)
	if _, err := conn.ExecContext(ctx, update, emptyBlob, emptyClob, emptyNclob, int64(1)); err != nil {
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
	emptyReadbackCases := []struct {
		name      string
		byteCount int
	}{
		{"BLOB", len(blobGot)},
		{"CLOB", len(clobGot)},
		{"NCLOB", len(nclobGot)},
	}
	for _, testCase := range emptyReadbackCases {
		if testCase.byteCount != 0 {
			t.Fatalf("empty %s readback has %d bytes, want 0", testCase.name, testCase.byteCount)
		}
	}
}

// TestDriver_TemporaryLOBObjectBindInsert verifies that caller-created
// temporary LOBs can be written in chunks and bound directly to an INSERT.
//
// Setup and APIs:
//   - Create temporary LOBs on a dedicated *sql.Conn.
//   - Write payloads larger than one write chunk with the public Write APIs.
//   - Pass the typed LOB objects to ExecContext and scan the inserted values.
//
// Cases:
//   - Large binary data in a temporary BLOB.
//   - Multibyte UTF-8 text in temporary CLOB and NCLOB values.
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
	dbCharset, err := fetchNLSCharacterSet(ctx, db)
	if err != nil {
		t.Fatalf("fetch NLS_CHARACTERSET: %v", err)
	}
	ncharCharset, err := fetchNLSNcharCharacterSet(ctx, db)
	if err != nil {
		t.Fatalf("fetch NLS_NCHAR_CHARACTERSET: %v", err)
	}
	if dbCharset != "AL32UTF8" {
		t.Skipf("expected NLS_CHARACTERSET AL32UTF8, got %s", dbCharset)
	}
	if ncharCharset != "AL16UTF16" {
		t.Skipf("expected NLS_NCHAR_CHARACTERSET AL16UTF16, got %s", ncharCharset)
	}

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
	temporaryBlob, err := lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary BLOB: %v", err)
	}
	t.Cleanup(func() {
		if err := temporaryBlob.FreeContext(ctx); err != nil {
			t.Errorf("free temporary BLOB: %v", err)
		}
	})
	if n, err := temporaryBlob.WriteContext(ctx, blobWant); err != nil || n != len(blobWant) {
		t.Fatalf("write temporary BLOB = (%d, %v), want (%d, nil)", n, err, len(blobWant))
	}

	// Case 2: Stream multiple chunks of multibyte UTF-8 text into a
	// temporary CLOB.
	clobWant := strings.Repeat("CLOB café 中 🙂 ", 8*1024)
	temporaryClob, err := lob.CreateTemporaryClob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary CLOB: %v", err)
	}
	t.Cleanup(func() {
		if err := temporaryClob.FreeContext(ctx); err != nil {
			t.Errorf("free temporary CLOB: %v", err)
		}
	})
	if n, err := temporaryClob.WriteStringContext(ctx, clobWant); err != nil || n != len(clobWant) {
		t.Fatalf("write temporary CLOB = (%d, %v), want (%d, nil)", n, err, len(clobWant))
	}

	// Case 3: Stream multiple chunks of supplementary Unicode text into a
	// temporary NCLOB.
	nclobWant := strings.Repeat("NCLOB नमस्ते 🌏🙂 ", 8*1024)
	temporaryNclob, err := lob.CreateTemporaryNClob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary NCLOB: %v", err)
	}
	t.Cleanup(func() {
		if err := temporaryNclob.FreeContext(ctx); err != nil {
			t.Errorf("free temporary NCLOB: %v", err)
		}
	})
	if n, err := temporaryNclob.WriteStringContext(ctx, nclobWant); err != nil || n != len(nclobWant) {
		t.Fatalf("write temporary NCLOB = (%d, %v), want (%d, nil)", n, err, len(nclobWant))
	}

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

// TestDriver_TemporaryLOBFileBindInsert verifies the file-backed temporary BLOB
// bind workflow:
//
//   - Write a 120 KiB binary payload to a file and stream it into a temporary BLOB.
//   - Bind the temporary BLOB locator directly to an INSERT.
//   - Read the inserted BLOB into lob.Bytes and compare it with the source data.
//   - Use the configured LOB prefetch size (32 MiB by default).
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
