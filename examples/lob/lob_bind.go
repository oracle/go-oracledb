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
	"errors"
	"fmt"

	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// runLOBBindExample demonstrates the public insert flow: create
// temporary LOBs, write their contents, bind the typed values, then scan them
// as materialized bytes and text.
func runLOBBindExample(ctx context.Context, db *sql.DB) (retErr error) {
	// Step 1: Create a table for the BLOB, CLOB, and NCLOB values.
	table, err := createTable(ctx, db, "id NUMBER PRIMARY KEY, blob_value BLOB, clob_value CLOB, nclob_value NCLOB")
	if err != nil {
		return err
	}
	defer cleanupTable(db, table)

	// Step 2: Open a connection for temporary LOB creation and binding.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get LOB connection: %w", err)
	}
	defer func() {
		if err := conn.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close LOB connection: %w", err))
		}
	}()

	// Step 3: Create and write the temporary BLOB, CLOB, and NCLOB values.
	blobPayload := binaryPayload(lobBindPayloadSize)
	clobPayload := "A small CLOB: café, 中, and 🙂"
	nclobPayload := "A small NCLOB: नमस्ते, 中, and 🙂"

	blobValue, err := lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		return fmt.Errorf("create temporary BLOB: %w", err)
	}
	defer func() {
		if err := blobValue.FreeContext(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("free temporary BLOB: %w", err))
		}
	}()
	if n, err := blobValue.WriteContext(ctx, blobPayload); err != nil {
		return fmt.Errorf("write temporary BLOB: %w", err)
	} else if n != len(blobPayload) {
		return fmt.Errorf("write temporary BLOB: wrote %d bytes, want %d", n, len(blobPayload))
	}

	clobValue, err := lob.CreateTemporaryClob(ctx, conn)
	if err != nil {
		return fmt.Errorf("create temporary CLOB: %w", err)
	}
	defer func() {
		if err := clobValue.FreeContext(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("free temporary CLOB: %w", err))
		}
	}()
	if n, err := clobValue.WriteStringContext(ctx, clobPayload); err != nil {
		return fmt.Errorf("write temporary CLOB: %w", err)
	} else if n != len(clobPayload) {
		return fmt.Errorf("write temporary CLOB: wrote %d UTF-8 bytes, want %d", n, len(clobPayload))
	}

	nclobValue, err := lob.CreateTemporaryNClob(ctx, conn)
	if err != nil {
		return fmt.Errorf("create temporary NCLOB: %w", err)
	}
	defer func() {
		if err := nclobValue.FreeContext(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("free temporary NCLOB: %w", err))
		}
	}()
	if n, err := nclobValue.WriteStringContext(ctx, nclobPayload); err != nil {
		return fmt.Errorf("write temporary NCLOB: %w", err)
	} else if n != len(nclobPayload) {
		return fmt.Errorf("write temporary NCLOB: wrote %d UTF-8 bytes, want %d", n, len(nclobPayload))
	}

	// Step 4: Bind the three typed LOB values in one INSERT.
	insert := fmt.Sprintf("INSERT INTO %s (id, blob_value, clob_value, nclob_value) VALUES (:1, :2, :3, :4)", table)
	if _, err := conn.ExecContext(ctx, insert, int64(1), blobValue, clobValue, nclobValue); err != nil {
		return fmt.Errorf("insert temporary LOBs: %w", err)
	}

	// Step 5: Read the stored values into materialized Go values and check them.
	query := fmt.Sprintf("SELECT blob_value, clob_value, nclob_value FROM %s WHERE id = :1", table)
	var gotBlob lob.Bytes
	var gotClob lob.Text
	var gotNClob lob.Text
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(&gotBlob, &gotClob, &gotNClob); err != nil {
		return fmt.Errorf("scan BLOB, CLOB, and NCLOB: %w", err)
	}
	if !bytes.Equal(gotBlob, blobPayload) {
		return fmt.Errorf("BLOB mismatch: got %d bytes, want %d", len(gotBlob), len(blobPayload))
	}
	if string(gotClob) != clobPayload {
		return fmt.Errorf("CLOB mismatch: got %q, want %q", gotClob, clobPayload)
	}
	if string(gotNClob) != nclobPayload {
		return fmt.Errorf("NCLOB mismatch: got %q, want %q", gotNClob, nclobPayload)
	}
	fmt.Println("materialized BLOB, CLOB, and NCLOB read: ok")
	return nil
}
