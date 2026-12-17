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

	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// runTemporaryLOBExample creates temporary BLOB, CLOB, and NCLOB values,
// checks their metadata, and demonstrates open, close, trim, and free on BLOB.
func runTemporaryLOBExample(ctx context.Context, db *sql.DB) (retErr error) {
	// Step 1: Get a dedicated connection and prepare LOB cleanup.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open dedicated connection: %w", err)
	}
	defer conn.Close()

	var blobValue *lob.Blob
	var clobValue *lob.Clob
	var nclobValue *lob.NClob
	defer func() {
		if blobValue != nil && blobValue.Valid() {
			if err := blobValue.Free(); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("free temporary BLOB during cleanup: %w", err))
			}
		}
		if clobValue != nil && clobValue.Valid() {
			if err := clobValue.Free(); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("free temporary CLOB during cleanup: %w", err))
			}
		}
		if nclobValue != nil && nclobValue.Valid() {
			if err := nclobValue.Free(); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("free temporary NCLOB during cleanup: %w", err))
			}
		}
	}()

	// Step 2: Create and write a temporary BLOB.
	blobText := "temporary BLOB payload"
	blobValue, err = lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		return fmt.Errorf("create temporary BLOB: %w", err)
	}
	if n, err := blobValue.WriteContext(ctx, []byte(blobText)); err != nil {
		return fmt.Errorf("write temporary BLOB: %w", err)
	} else if n != len(blobText) {
		return fmt.Errorf("write temporary BLOB: wrote %d bytes, want %d", n, len(blobText))
	}

	// Step 3: Create and write a temporary CLOB.
	clobText := "temporary CLOB payload 🙂!"
	clobValue, err = lob.CreateTemporaryClob(ctx, conn)
	if err != nil {
		return fmt.Errorf("create temporary CLOB: %w", err)
	}
	if n, err := clobValue.WriteStringContext(ctx, clobText); err != nil {
		return fmt.Errorf("write temporary CLOB: %w", err)
	} else if n != len(clobText) {
		return fmt.Errorf("write temporary CLOB: wrote %d UTF-8 bytes, want %d", n, len(clobText))
	}

	// Step 4: Create and write a temporary NCLOB.
	nclobText := "temporary NCLOB payload 🙂!"
	nclobValue, err = lob.CreateTemporaryNClob(ctx, conn)
	if err != nil {
		return fmt.Errorf("create temporary NCLOB: %w", err)
	}
	if n, err := nclobValue.WriteStringContext(ctx, nclobText); err != nil {
		return fmt.Errorf("write temporary NCLOB: %w", err)
	} else if n != len(nclobText) {
		return fmt.Errorf("write temporary NCLOB: wrote %d UTF-8 bytes, want %d", n, len(nclobText))
	}

	// Step 5: Check that all three values are temporary and have the expected size.
	if !blobValue.IsTemporary() {
		return fmt.Errorf("BLOB metadata says it is not temporary")
	}
	if size, err := blobValue.SizeContext(ctx); err != nil || size != int64(len(blobText)) {
		return fmt.Errorf("temporary BLOB size = (%d, %v), want (%d, nil)", size, err, len(blobText))
	}
	if !clobValue.IsTemporary() {
		return fmt.Errorf("CLOB metadata says it is not temporary")
	}
	if size, err := clobValue.SizeContext(ctx); err != nil || size != logicalTextSize(clobText) {
		return fmt.Errorf("temporary CLOB size = (%d, %v), want (%d, nil)", size, err, logicalTextSize(clobText))
	}
	if !nclobValue.IsTemporary() {
		return fmt.Errorf("NCLOB metadata says it is not temporary")
	}
	if size, err := nclobValue.SizeContext(ctx); err != nil || size != logicalTextSize(nclobText) {
		return fmt.Errorf("temporary NCLOB size = (%d, %v), want (%d, nil)", size, err, logicalTextSize(nclobText))
	}

	// Step 6: Demonstrate chunk size, open state, and trim on the BLOB.
	if chunkSize, err := blobValue.ChunkSizeContext(ctx); err != nil || chunkSize <= 0 {
		return fmt.Errorf("temporary BLOB chunk size = (%d, %v), want positive size", chunkSize, err)
	}
	if err := blobValue.OpenContext(ctx); err != nil {
		return fmt.Errorf("open temporary BLOB: %w", err)
	}
	if open, err := blobValue.IsOpenContext(ctx); err != nil || !open {
		return fmt.Errorf("temporary BLOB IsOpen = (%t, %v), want (true, nil)", open, err)
	}
	if err := blobValue.CloseServerContext(ctx); err != nil {
		return fmt.Errorf("close temporary BLOB open state: %w", err)
	}
	if open, err := blobValue.IsOpenContext(ctx); err != nil || open {
		return fmt.Errorf("temporary BLOB IsOpen after CloseServer = (%t, %v), want (false, nil)", open, err)
	}
	if err := blobValue.TrimContext(ctx, int64(len(blobText)-1)); err != nil {
		return fmt.Errorf("trim temporary BLOB: %w", err)
	}
	if size, err := blobValue.SizeContext(ctx); err != nil || size != int64(len(blobText)-1) {
		return fmt.Errorf("temporary BLOB size after Trim = (%d, %v), want (%d, nil)", size, err, len(blobText)-1)
	}
	if err := blobValue.FreeContext(ctx); err != nil {
		return fmt.Errorf("free temporary BLOB: %w", err)
	}
	if blobValue.Valid() {
		return fmt.Errorf("temporary BLOB is still valid after Free")
	}

	// Step 7: Free the temporary CLOB and NCLOB.
	if err := clobValue.FreeContext(ctx); err != nil {
		return fmt.Errorf("free temporary CLOB: %w", err)
	}
	if clobValue.Valid() {
		return fmt.Errorf("temporary CLOB is still valid after Free")
	}

	if err := nclobValue.FreeContext(ctx); err != nil {
		return fmt.Errorf("free temporary NCLOB: %w", err)
	}
	if nclobValue.Valid() {
		return fmt.Errorf("temporary NCLOB is still valid after Free")
	}

	return nil
}
