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

	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// runStreamingReadExample reads persistent BLOB, CLOB, and NCLOB values larger
// than the configured prefetch count. It checks the materialized scans and
// typed locator reads against the inserted values.
func runStreamingReadExample(ctx context.Context, db *sql.DB, prefetchSize int) error {
	// Step 1: Create a table for the persistent BLOB, CLOB, and NCLOB values.
	table, err := createTable(ctx, db, "id NUMBER PRIMARY KEY, blob_value BLOB, clob_value CLOB, nclob_value NCLOB")
	if err != nil {
		return err
	}
	defer cleanupTable(db, table)

	blobPayload := binaryPayload(prefetchSize + streamingPayloadExtraCount32K)
	clobPayload := "CLOB: " + textPayload(prefetchSize+streamingPayloadExtraCount32K)
	nclobPayload := "NCLOB: " + textPayload(prefetchSize+streamingPayloadExtraCount32K)
	insert := fmt.Sprintf("INSERT INTO %s (id, blob_value, clob_value, nclob_value) VALUES (:1, :2, :3, :4)", table)
	// Step 2: Insert persistent values larger than the prefetch count.
	if _, err := db.ExecContext(ctx, insert, int64(1), blobPayload, clobPayload, nclobPayload); err != nil {
		return fmt.Errorf("insert streaming values: %w", err)
	}

	// Step 3: Materialize each LOB and compare it with the inserted value.
	materializedQuery := fmt.Sprintf("SELECT blob_value, clob_value, nclob_value FROM %s WHERE id = :1", table)
	var materializedBlob lob.Bytes
	var materializedClob lob.Text
	var materializedNClob lob.Text
	if err := db.QueryRowContext(ctx, materializedQuery, int64(1)).Scan(&materializedBlob, &materializedClob, &materializedNClob); err != nil {
		return fmt.Errorf("scan materialized LOBs: %w", err)
	}
	if !bytes.Equal(materializedBlob, blobPayload) {
		return fmt.Errorf("materialized BLOB mismatch: got %d bytes, want %d", len(materializedBlob), len(blobPayload))
	}
	if string(materializedClob) != clobPayload {
		return fmt.Errorf("materialized CLOB mismatch: got %d bytes, want %d", len(materializedClob), len(clobPayload))
	}
	if string(materializedNClob) != nclobPayload {
		return fmt.Errorf("materialized NCLOB mismatch: got %d bytes, want %d", len(materializedNClob), len(nclobPayload))
	}
	fmt.Println("materialized reads beyond prefetch: ok")

	// Step 4: Read typed locators after closing their source Rows.
	if err := runTypedStreamingRead(ctx, db, table, blobPayload, clobPayload, nclobPayload); err != nil {
		return err
	}
	fmt.Println("typed BLOB/CLOB/NCLOB reads after Rows.Close: ok")
	return nil
}

// -----------------------------------------------------------------------------
// Typed streaming-read scenario
// -----------------------------------------------------------------------------

// runTypedStreamingRead validates persistent BLOB, CLOB, and NCLOB locators
// from one row. It scans into connection-bound destinations, closes Rows, and
// reads the expected values while the dedicated connection stays open.
func runTypedStreamingRead(ctx context.Context, db *sql.DB, table string, wantBlob []byte, wantClob, wantNClob string) error {
	// Step 1: Create typed LOB destinations on a dedicated connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get dedicated LOB connection: %w", err)
	}
	defer conn.Close()

	blobValue := lob.NewBlob(conn)
	defer blobValue.Close()
	clobValue := lob.NewClob(conn)
	defer clobValue.Close()
	nclobValue := lob.NewNClob(conn)
	defer nclobValue.Close()

	// Step 2: Query all three locators and close Rows after Scan.
	query := fmt.Sprintf("SELECT blob_value, clob_value, nclob_value FROM %s WHERE id = :1", table)
	rows, err := conn.QueryContext(ctx, query, int64(1))
	if err != nil {
		return fmt.Errorf("query streaming LOBs: %w", err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate streaming LOBs: %w", err)
		}
		return fmt.Errorf("query streaming LOBs returned no row")
	}
	if err := rows.Scan(blobValue, clobValue, nclobValue); err != nil {
		return fmt.Errorf("scan streaming LOBs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close source LOB rows: %w", err)
	}

	// Step 3: Check the locators while their connection remains open.
	if !blobValue.Valid() {
		return fmt.Errorf("BLOB is not valid after Scan")
	}
	if blobValue.IsTemporary() {
		return fmt.Errorf("BLOB locator is temporary; want a persistent table LOB")
	}
	if size, err := blobValue.SizeContext(ctx); err != nil {
		return fmt.Errorf("get BLOB size: %w", err)
	} else if size != int64(len(wantBlob)) {
		return fmt.Errorf("BLOB size = %d, want %d", size, len(wantBlob))
	}
	if chunkSize, err := blobValue.ChunkSizeContext(ctx); err != nil {
		return fmt.Errorf("get BLOB chunk size: %w", err)
	} else if chunkSize <= 0 {
		return fmt.Errorf("BLOB chunk size = %d, want a positive value", chunkSize)
	}

	if !clobValue.Valid() {
		return fmt.Errorf("CLOB is not valid after Scan")
	}
	if clobValue.IsTemporary() {
		return fmt.Errorf("CLOB locator is temporary; want a persistent table LOB")
	}
	if size, err := clobValue.SizeContext(ctx); err != nil {
		return fmt.Errorf("get CLOB size: %w", err)
	} else if size != logicalTextSize(wantClob) {
		return fmt.Errorf("CLOB size = %d, want %d", size, logicalTextSize(wantClob))
	}
	if chunkSize, err := clobValue.ChunkSizeContext(ctx); err != nil {
		return fmt.Errorf("get CLOB chunk size: %w", err)
	} else if chunkSize <= 0 {
		return fmt.Errorf("CLOB chunk size = %d, want a positive value", chunkSize)
	}
	if !nclobValue.Valid() {
		return fmt.Errorf("NCLOB is not valid after Scan")
	}
	if nclobValue.IsTemporary() {
		return fmt.Errorf("NCLOB locator is temporary; want a persistent table LOB")
	}
	if size, err := nclobValue.SizeContext(ctx); err != nil {
		return fmt.Errorf("get NCLOB size: %w", err)
	} else if size != logicalTextSize(wantNClob) {
		return fmt.Errorf("NCLOB size = %d, want %d", size, logicalTextSize(wantNClob))
	}
	if chunkSize, err := nclobValue.ChunkSizeContext(ctx); err != nil {
		return fmt.Errorf("get NCLOB chunk size: %w", err)
	} else if chunkSize <= 0 {
		return fmt.Errorf("NCLOB chunk size = %d, want a positive value", chunkSize)
	}

	// Step 4: Read all three locators and compare them with the inserted values.
	var readBlob bytes.Buffer
	if _, err := blobValue.WriteToContext(ctx, &readBlob); err != nil {
		return fmt.Errorf("read streaming BLOB: %w", err)
	}
	if !bytes.Equal(readBlob.Bytes(), wantBlob) {
		return fmt.Errorf("streaming BLOB mismatch: got %d bytes, want %d", readBlob.Len(), len(wantBlob))
	}
	var readClob bytes.Buffer
	if _, err := clobValue.WriteToContext(ctx, &readClob); err != nil {
		return fmt.Errorf("read streaming CLOB: %w", err)
	}
	if !bytes.Equal(readClob.Bytes(), []byte(wantClob)) {
		return fmt.Errorf("streaming CLOB mismatch: got %d bytes, want %d", readClob.Len(), len(wantClob))
	}
	var readNClob bytes.Buffer
	if _, err := nclobValue.WriteToContext(ctx, &readNClob); err != nil {
		return fmt.Errorf("read streaming NCLOB: %w", err)
	}
	if !bytes.Equal(readNClob.Bytes(), []byte(wantNClob)) {
		return fmt.Errorf("streaming NCLOB mismatch: got %d bytes, want %d", readNClob.Len(), len(wantNClob))
	}
	return nil
}
