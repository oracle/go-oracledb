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
	"context"
	"database/sql"
	"errors"
	"fmt"

	datatypeLOB "github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// runTemporaryLOBExample owns a dedicated connection for the temporary
// LOB lifecycle demonstration.
func runTemporaryLOBExample(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open dedicated connection: %w", err)
	}
	defer conn.Close()
	return runTemporaryLOBScenario(ctx, conn)
}

// runTemporaryLOBScenario demonstrates temporary BLOB, CLOB, and NCLOB handles.
// It covers writing, metadata, open state, trimming, and freeing temporary
// LOB storage.
func runTemporaryLOBScenario(ctx context.Context, conn *sql.Conn) (retErr error) {
	const binary = "temporary BLOB payload"
	const text = "temporary CLOB payload 🙂!"
	const nationalText = "temporary NCLOB payload 🙂!"
	for _, test := range []struct {
		name   string
		kind   datatypeLOB.Kind
		size   int64
		create func() (exampleLOB, error)
	}{
		{
			name: "BLOB", kind: datatypeLOB.BLOB, size: int64(len(binary)),
			create: func() (exampleLOB, error) {
				return createAndWriteTemporaryBlob(ctx, conn, []byte(binary))
			},
		},
		{
			name: "CLOB", kind: datatypeLOB.CLOB, size: logicalTextSize(text),
			create: func() (exampleLOB, error) {
				return createAndWriteTemporaryClob(ctx, conn, text)
			},
		},
		{
			name: "NCLOB", kind: datatypeLOB.NCLOB, size: logicalTextSize(nationalText),
			create: func() (exampleLOB, error) {
				return createAndWriteTemporaryNClob(ctx, conn, nationalText)
			},
		},
	} {
		value, err := test.create()
		if err != nil {
			return err
		}
		defer func() {
			if err := value.Free(); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("free temporary %s during cleanup: %w", test.name, err))
			}
		}()

		if value.Kind() != test.kind || !value.IsTemporary() {
			return fmt.Errorf("temporary %s metadata is incorrect", test.name)
		}

		// Size uses bytes for BLOBs and UTF-16 code units for text LOBs.
		wantSize := test.size
		if size, err := value.SizeContext(ctx); err != nil || size != wantSize {
			return fmt.Errorf("temporary %s size = (%d, %v), want (%d, nil)", test.name, size, err, wantSize)
		}
		if chunkSize, err := value.ChunkSizeContext(ctx); err != nil || chunkSize <= 0 {
			return fmt.Errorf("temporary %s chunk size = (%d, %v), want positive size", test.name, chunkSize, err)
		}

		// Open the temporary LOB for read/write access and verify the open state.
		if err := value.OpenContext(ctx); err != nil {
			return fmt.Errorf("open temporary %s: %w", test.name, err)
		}
		if open, err := value.IsOpenContext(ctx); err != nil || !open {
			return fmt.Errorf("temporary %s IsOpen = (%t, %v), want (true, nil)", test.name, open, err)
		}

		// CloseServer ends the explicit open state while leaving the Go handle
		// usable. For temporary LOBs, this updates local state without a server call.
		if err := value.CloseServerContext(ctx); err != nil {
			return fmt.Errorf("close temporary %s open state: %w", test.name, err)
		}
		if open, err := value.IsOpenContext(ctx); err != nil || open {
			return fmt.Errorf("temporary %s IsOpen after CloseServer = (%t, %v), want (false, nil)", test.name, open, err)
		}

		// Trim the final ASCII character or byte.
		if err := value.TrimContext(ctx, wantSize-1); err != nil {
			return fmt.Errorf("trim temporary %s: %w", test.name, err)
		}
		if size, err := value.SizeContext(ctx); err != nil || size != wantSize-1 {
			return fmt.Errorf("temporary %s size after Trim = (%d, %v), want (%d, nil)", test.name, size, err, wantSize-1)
		}

		// Free closes the handle and queues server cleanup. A later request or
		// connection pool return sends the queued free.
		if err := value.FreeContext(ctx); err != nil {
			return fmt.Errorf("free temporary %s: %w", test.name, err)
		}
		if value.Valid() {
			return fmt.Errorf("temporary %s is still valid after Free", test.name)
		}
	}
	return nil
}
