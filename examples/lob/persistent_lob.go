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

package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"

	datatypeLOB "github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// runPersistentLOBExample owns a dedicated connection while persistent
// query locators are scanned, read, and released.
func runPersistentLOBExample(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open dedicated connection: %w", err)
	}
	defer conn.Close()
	return runPersistentLOBScenario(ctx, conn)
}

// runPersistentLOBScenario demonstrates persistent BLOB and CLOB handles. It queries
// one row, scans both query LOBs into connection-scoped values, closes the
// query result, then reads the values while the dedicated connection stays open.
func runPersistentLOBScenario(ctx context.Context, conn *sql.Conn) error {
	// Create a persistent table and insert one BLOB and one CLOB.
	table, err := createTableConn(ctx, conn, "id NUMBER PRIMARY KEY, blob_value BLOB, clob_value CLOB")
	if err != nil {
		return err
	}
	defer cleanupTableConn(conn, table)

	blobPayload := []byte("persistent BLOB payload")
	clobPayload := "persistent CLOB payload 🙂"
	insert := fmt.Sprintf("INSERT INTO %s (id, blob_value, clob_value) VALUES (:1, :2, :3)", table)
	if _, err := conn.ExecContext(ctx, insert, int64(1), blobPayload, clobPayload); err != nil {
		return fmt.Errorf("insert persistent LOBs: %w", err)
	}

	blobValue := datatypeLOB.NewBlob(conn)
	defer blobValue.Close()
	clobValue := datatypeLOB.NewClob(conn)
	defer clobValue.Close()

	query := fmt.Sprintf("SELECT blob_value, clob_value FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(blobValue, clobValue); err != nil {
		return fmt.Errorf("scan persistent LOBs: %w", err)
	}
	// QueryRowContext's Scan has closed the query result. Both locators can
	// still be read while conn remains checked out.

	values := []struct {
		name      string
		kind      datatypeLOB.Kind
		value     exampleLOB
		wantBytes []byte
		wantText  string
		readTo    bool
	}{
		{name: "BLOB", kind: datatypeLOB.BLOB, value: blobValue, wantBytes: blobPayload},
		{name: "CLOB", kind: datatypeLOB.CLOB, value: clobValue, wantText: clobPayload, readTo: true},
	}

	// Check each typed value's kind, lifetime, logical size, and content while
	// the owning connection remains open.
	for _, test := range values {
		// Check the kind and confirm the locator is persistent.
		if test.value.Kind() != test.kind || !test.value.Valid() || test.value.IsTemporary() {
			return fmt.Errorf("persistent %s metadata is incorrect", test.name)
		}
		wantSize := int64(len(test.wantBytes))
		if test.kind != datatypeLOB.BLOB {
			wantSize = logicalTextSize(test.wantText)
		}
		// Size uses bytes for BLOBs and UTF-16 code units for CLOBs.
		if size, err := test.value.SizeContext(ctx); err != nil || size != wantSize {
			return fmt.Errorf("persistent %s size = (%d, %v), want (%d, nil)", test.name, size, err, wantSize)
		}

		var got []byte
		if test.readTo {
			// WriteToContext reads the remaining CLOB into this in-memory writer
			// while honoring the scenario context.
			var output bytes.Buffer
			if _, err := test.value.WriteToContext(ctx, &output); err != nil {
				return fmt.Errorf("read persistent %s with WriteTo: %w", test.name, err)
			}
			got = output.Bytes()
		} else {
			var err error
			got, err = readTypedLOB(ctx, test.value)
			if err != nil {
				return fmt.Errorf("read persistent %s: %w", test.name, err)
			}
		}
		if test.kind == datatypeLOB.BLOB {
			if !bytes.Equal(got, test.wantBytes) {
				return fmt.Errorf("persistent %s value mismatch: got %d bytes, want %d", test.name, len(got), len(test.wantBytes))
			}
		} else if string(got) != test.wantText {
			return fmt.Errorf("persistent %s value mismatch: got %d UTF-8 bytes, want %d", test.name, len(got), len(test.wantText))
		}
	}

	return nil
}

// readTypedLOB reads a typed LOB to completion with a small buffer and honors
// the caller's context for every database read.
func readTypedLOB(ctx context.Context, value exampleLOB) ([]byte, error) {
	var output bytes.Buffer
	buffer := make([]byte, 7)
	for {
		count, err := value.ReadContext(ctx, buffer)
		if count != 0 {
			_, _ = output.Write(buffer[:count])
		}
		if err == io.EOF {
			return output.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, io.ErrNoProgress
		}
	}
}
