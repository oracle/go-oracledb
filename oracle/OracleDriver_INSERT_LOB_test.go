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
	"strings"
	"testing"
)

type clobRowData struct {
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
	rows := []clobRowData{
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

	runPreparedInsertClob(t, createObjectName("clob1_small"), rows)
}

// TestDriver_Prepared_Insert_Clob_Large covers CLOB payloads larger than 32KB to
// ensure the driver can stream large data through prepared statements.
func TestDriver_Prepared_Insert_Clob_Large(t *testing.T) {
	t.Parallel()
	rows := []clobRowData{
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

	runPreparedInsertClob(t, createObjectName("clob1_large"), rows)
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
	t.Cleanup(func() {
		if err := dropTable(ctx, db, table); err != nil {
			t.Errorf("failed to drop BLOB bind-order table %s: %v", table, err)
		}
	})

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

			var got []byte
			selectSQL := fmt.Sprintf("SELECT blob_payload FROM %s WHERE record_key = :record_key", table)
			if err := db.QueryRowContext(ctx, selectSQL, sql.Named("record_key", tc.recordKey)).Scan(&got); err != nil {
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
	t.Cleanup(func() {
		if err := dropTable(ctx, db, table); err != nil {
			t.Errorf("failed to drop CLOB bind-order table %s: %v", table, err)
		}
	})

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

			var got string
			selectSQL := fmt.Sprintf("SELECT clob_payload FROM %s WHERE record_key = :record_key", table)
			if err := db.QueryRowContext(ctx, selectSQL, sql.Named("record_key", tc.recordKey)).Scan(&got); err != nil {
				t.Fatalf("select inserted CLOB for %s failed: %v", tc.name, err)
			}
			if got != payload {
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
	t.Cleanup(func() {
		if err := dropTable(ctx, db, table); err != nil {
			t.Errorf("failed to drop mixed-type bind-order table %s: %v", table, err)
		}
	})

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
	var gotLargeClobText, gotShortVarchar, gotSmallClobText, gotNationalText string
	var gotBlobPayload []byte
	var gotAmount int64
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

	if gotLargeClobText != largeClobText {
		t.Errorf("large CLOB text differs: got %d bytes, want %d", len(gotLargeClobText), len(largeClobText))
	}
	if gotShortVarchar != shortVarchar {
		t.Errorf("short VARCHAR2 value differs: got %q, want %q", gotShortVarchar, shortVarchar)
	}
	if !bytes.Equal(gotBlobPayload, blobPayload) {
		t.Errorf("BLOB payload differs: got %d bytes, want %d", len(gotBlobPayload), len(blobPayload))
	}
	if gotSmallClobText != smallClobText {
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
	t.Cleanup(func() {
		if e := dropTable(ctx, db, table); e != nil {
			t.Errorf("cleanup drop table %s failed: %v", table, e)
		}
	})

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
	t.Cleanup(func() {
		if e := dropTable(ctx, db, table); e != nil {
			t.Errorf("cleanup drop table %s failed: %v", table, e)
		}
	})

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
		var gotBlob []byte
		err = db.QueryRowContext(ctx,
			fmt.Sprintf("SELECT blob FROM %s WHERE id = %d", table, rr.id),
		).Scan(&gotBlob)
		if err != nil {
			t.Fatalf("select inserted row failed for id=%d: %v", rr.id, err)
		}
		if len(gotBlob) != len(rr.b) {
			t.Fatalf("unexpected clob for id=%d: got length %d want %d", rr.id, len(gotBlob), len(rr.b))
		}
	}
}
