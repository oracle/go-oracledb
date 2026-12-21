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

	lob "github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// -----------------------------------------------------------------------------
// Prefetch boundary and materialized-read scenario
// -----------------------------------------------------------------------------

// runPrefetchBoundaryExample writes one BLOB and one CLOB at least 65,536 units
// larger than the configured prefetch count, then verifies materialized and
// typed reads. The count is bytes for the BLOB and characters for the CLOB.
func runPrefetchBoundaryExample(ctx context.Context, db *sql.DB, prefetchSize int) error {
	// Step 1: Create a table for this run and remove it when the scenario ends.
	table, err := createTable(ctx, db, "id NUMBER PRIMARY KEY, blob_value BLOB, clob_value CLOB")
	if err != nil {
		return err
	}
	defer cleanupTable(db, table)

	// Step 2: Insert values larger than the configured prefetch count in the
	// units Oracle uses for each LOB type.
	blobPayload := binaryPayload(prefetchSize + boundaryPayloadExtraCount64K)
	clobPayload := textPayload(prefetchSize + boundaryPayloadExtraCount64K)
	insert := fmt.Sprintf("INSERT INTO %s (id, blob_value, clob_value) VALUES (:1, :2, :3)", table)
	if err := insertTemporaryBlobAndClob(ctx, db, insert, 1, blobPayload, clobPayload); err != nil {
		return fmt.Errorf("insert boundary values: %w", err)
	}

	// Step 3: Materialize complete values with lob.Bytes and lob.Text. These
	// scanners consume the query LOBs during Scan; QueryRowContext is used here
	// because this query returns one row.
	materializedQuery := fmt.Sprintf("SELECT blob_value, clob_value FROM %s WHERE id = :1", table)
	var gotBlob lob.Bytes
	var gotClob lob.Text
	if err := db.QueryRowContext(ctx, materializedQuery, int64(1)).Scan(&gotBlob, &gotClob); err != nil {
		return fmt.Errorf("scan materialized LOBs: %w", err)
	}
	if !bytes.Equal(gotBlob, blobPayload) {
		return fmt.Errorf("materialized BLOB mismatch: got %d bytes, want %d", len(gotBlob), len(blobPayload))
	}
	if string(gotClob) != clobPayload {
		return fmt.Errorf("materialized CLOB mismatch: got %d bytes, want %d", len(gotClob), len(clobPayload))
	}
	fmt.Println("materialized read: BLOB -> []byte, CLOB -> string: ok")

	// Step 4: Run the typed streaming read, which closes Rows before consuming
	// the locators. The same expected values verify both read paths.
	if err := runTypedStreamingRead(ctx, db, table, blobPayload, clobPayload); err != nil {
		return err
	}
	fmt.Println("streaming read: typed BLOB/CLOB after Rows.Close: ok")
	return nil
}
