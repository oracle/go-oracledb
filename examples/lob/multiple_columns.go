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

	datatypeLOB "github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// runMultipleColumnsExample scans six query LOBs into independent typed values on one
// dedicated connection. It closes Rows before reading to verify every locator
// remains usable and keeps an independent cursor after adoption.
func runMultipleColumnsExample(ctx context.Context, db *sql.DB, prefetchSize int) (retErr error) {
	// Step 1: Create one table containing two columns from each LOB family.
	table, err := createTable(ctx, db, "id NUMBER PRIMARY KEY, blob_one BLOB, blob_two BLOB, clob_one CLOB, clob_two CLOB, nclob_one NCLOB, nclob_two NCLOB")
	if err != nil {
		return err
	}
	defer cleanupTable(db, table)

	// Step 2: Prepare different values that cross the configured prefetch
	// boundary. Different values make it possible to detect column mix-ups.
	blobOne := binaryPayload(prefetchSize + boundaryPayloadExtraCount64K)
	blobTwo := binaryPayload(prefetchSize + boundaryPayloadExtraCount64K + 17)
	clobOne := textPayload(prefetchSize + boundaryPayloadExtraCount64K)
	clobTwo := "second CLOB: " + textPayload(prefetchSize+boundaryPayloadExtraCount64K)
	nclobOne := "first NCLOB: " + textPayload(prefetchSize+boundaryPayloadExtraCount64K)
	nclobTwo := "second NCLOB: " + textPayload(prefetchSize+boundaryPayloadExtraCount64K+19)

	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get dedicated LOB connection: %w", err)
	}
	defer conn.Close()

	// Step 3: Create temporary LOB objects and stream each payload into them.
	temporaryLOBs := make([]exampleLOB, 0, 6)
	defer func() {
		for index, value := range temporaryLOBs {
			if value.Valid() {
				if err := value.FreeContext(ctx); err != nil {
					retErr = errors.Join(retErr, fmt.Errorf("free temporary LOB %d during cleanup: %w", index+1, err))
				}
			}
		}
	}()
	temporaryBlobOne, err := createAndWriteTemporaryBlob(ctx, conn, blobOne)
	if err != nil {
		return err
	}
	temporaryLOBs = append(temporaryLOBs, temporaryBlobOne)
	temporaryBlobTwo, err := createAndWriteTemporaryBlob(ctx, conn, blobTwo)
	if err != nil {
		return err
	}
	temporaryLOBs = append(temporaryLOBs, temporaryBlobTwo)
	temporaryClobOne, err := createAndWriteTemporaryClob(ctx, conn, clobOne)
	if err != nil {
		return err
	}
	temporaryLOBs = append(temporaryLOBs, temporaryClobOne)
	temporaryClobTwo, err := createAndWriteTemporaryClob(ctx, conn, clobTwo)
	if err != nil {
		return err
	}
	temporaryLOBs = append(temporaryLOBs, temporaryClobTwo)
	temporaryNclobOne, err := createAndWriteTemporaryNClob(ctx, conn, nclobOne)
	if err != nil {
		return err
	}
	temporaryLOBs = append(temporaryLOBs, temporaryNclobOne)
	temporaryNclobTwo, err := createAndWriteTemporaryNClob(ctx, conn, nclobTwo)
	if err != nil {
		return err
	}
	temporaryLOBs = append(temporaryLOBs, temporaryNclobTwo)

	// Step 4: Bind the six caller-owned typed LOB objects in one INSERT.
	insert := fmt.Sprintf("INSERT INTO %s (id, blob_one, blob_two, clob_one, clob_two, nclob_one, nclob_two) VALUES (:1, :2, :3, :4, :5, :6, :7)", table)
	if _, err := conn.ExecContext(ctx, insert,
		int64(1),
		temporaryBlobOne, temporaryBlobTwo,
		temporaryClobOne, temporaryClobTwo,
		temporaryNclobOne, temporaryNclobTwo,
	); err != nil {
		return fmt.Errorf("insert multiple LOBs: %w", err)
	}
	for index, value := range temporaryLOBs {
		if err := value.FreeContext(ctx); err != nil {
			return fmt.Errorf("free temporary LOB %d after insert: %w", index+1, err)
		}
	}
	temporaryLOBs = nil

	kinds := []datatypeLOB.Kind{datatypeLOB.BLOB, datatypeLOB.BLOB, datatypeLOB.CLOB, datatypeLOB.CLOB, datatypeLOB.NCLOB, datatypeLOB.NCLOB}
	values := make([]exampleLOB, len(kinds))
	destinations := make([]any, len(kinds))
	for index, kind := range kinds {
		value, err := newExampleLOBScanner(conn, kind)
		if err != nil {
			return fmt.Errorf("create typed scanner %d: %w", index+1, err)
		}
		values[index] = value
		destinations[index] = value
		defer func(value exampleLOB, index int) {
			if err := value.FreeContext(ctx); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("free typed LOB %d during cleanup: %w", index+1, err))
			}
		}(value, index)
	}

	// Step 5: Query through the dedicated connection and close Rows after Scan.
	query := fmt.Sprintf("SELECT blob_one, blob_two, clob_one, clob_two, nclob_one, nclob_two FROM %s WHERE id = :1", table)
	rows, err := conn.QueryContext(ctx, query, int64(1))
	if err != nil {
		return fmt.Errorf("query multiple LOBs: %w", err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate multiple LOBs: %w", err)
		}
		return fmt.Errorf("query multiple LOBs returned no row")
	}

	if err := rows.Scan(destinations...); err != nil {
		return fmt.Errorf("scan multiple LOBs: %w", err)
	}
	if rows.Next() {
		return fmt.Errorf("query multiple LOBs returned more than one row")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate multiple LOBs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close multiple LOB rows: %w", err)
	}

	checks := []struct {
		name      string
		value     exampleLOB
		kind      datatypeLOB.Kind
		wantBytes []byte
	}{
		{name: "BLOB one", value: values[0], kind: datatypeLOB.BLOB, wantBytes: blobOne},
		{name: "BLOB two", value: values[1], kind: datatypeLOB.BLOB, wantBytes: blobTwo},
		{name: "CLOB one", value: values[2], kind: datatypeLOB.CLOB, wantBytes: []byte(clobOne)},
		{name: "CLOB two", value: values[3], kind: datatypeLOB.CLOB, wantBytes: []byte(clobTwo)},
		{name: "NCLOB one", value: values[4], kind: datatypeLOB.NCLOB, wantBytes: []byte(nclobOne)},
		{name: "NCLOB two", value: values[5], kind: datatypeLOB.NCLOB, wantBytes: []byte(nclobTwo)},
	}

	// Step 6: Read and compare each value after Rows.Close. This also verifies
	// that every locator has an independent cursor and buffer.
	for _, check := range checks {
		if check.value.Kind() != check.kind || !check.value.Valid() {
			return fmt.Errorf("%s typed LOB metadata is incorrect", check.name)
		}
		wantSize := int64(len(check.wantBytes))
		if check.kind != datatypeLOB.BLOB {
			wantSize = logicalTextSize(string(check.wantBytes))
		}
		if gotSize, err := check.value.SizeContext(ctx); err != nil || gotSize != wantSize {
			return fmt.Errorf("%s size = (%d, %v), want (%d, nil)", check.name, gotSize, err, wantSize)
		}
		var output bytes.Buffer
		if _, err := check.value.WriteToContext(ctx, &output); err != nil {
			return fmt.Errorf("read %s after Rows.Close: %w", check.name, err)
		}
		if !bytes.Equal(output.Bytes(), check.wantBytes) {
			return fmt.Errorf("%s value mismatch: got %d bytes, want %d", check.name, output.Len(), len(check.wantBytes))
		}
	}

	fmt.Println("six typed Blob/Clob/NClob scanners: ok")
	return nil
}

// newExampleLOBScanner creates a typed destination on the query connection.
func newExampleLOBScanner(conn *sql.Conn, kind datatypeLOB.Kind) (exampleLOB, error) {
	switch kind {
	case datatypeLOB.BLOB:
		return datatypeLOB.NewBlob(conn), nil
	case datatypeLOB.CLOB:
		return datatypeLOB.NewClob(conn), nil
	case datatypeLOB.NCLOB:
		return datatypeLOB.NewNClob(conn), nil
	default:
		return nil, fmt.Errorf("unsupported LOB kind %v", kind)
	}
}
