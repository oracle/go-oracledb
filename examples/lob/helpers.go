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
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Prefetch counts and payload sizes make the read examples cross the
// configured prefetch boundary. The timeout applies separately to each case.
const (
	streamingPrefetchCount64K     = 64 * 1024
	streamingPayloadExtraCount32K = 32 * 1024
	lobBindPayloadSize            = 1024
	lobExampleTimeout             = 30 * time.Minute
)

// -----------------------------------------------------------------------------
// Payload helpers
// -----------------------------------------------------------------------------

// binaryPayload returns deterministic binary data of exactly size bytes.
func binaryPayload(size int) []byte {
	payload := make([]byte, size)
	for index := range payload {
		payload[index] = byte(index*31 + 7)
	}
	return payload
}

// textPayload creates at least minCharacters ASCII characters followed by
// multi-byte and supplementary characters for CLOB and NCLOB checks.
func textPayload(minCharacters int) string {
	const unicodeSuffix = "Go Oracle LOB example: Aé中🙂\n"
	return strings.Repeat("A", minCharacters) + unicodeSuffix
}

// logicalTextSize returns the Oracle UTF-16 code-unit length of text.
func logicalTextSize(value string) int64 {
	var size int64
	for _, character := range value {
		if character > 0xffff {
			size += 2
			continue
		}
		size++
	}
	return size
}

// -----------------------------------------------------------------------------
// Database and table helpers
// -----------------------------------------------------------------------------

// parseStreamingPrefetchCount accepts a positive signed 32-bit count or uses
// the streaming default when the input is blank.
func parseStreamingPrefetchCount(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return streamingPrefetchCount64K, nil
	}
	prefetch, err := strconv.ParseInt(value, 10, 32)
	if err != nil || prefetch <= 0 {
		return 0, fmt.Errorf("invalid streaming prefetch count %q; use a positive signed 32-bit number", value)
	}
	return int(prefetch), nil
}

// formatPrefetchCount labels the units used by binary and text LOBs.
func formatPrefetchCount(count int) string {
	return fmt.Sprintf("%d (bytes for BLOB, UTF-16 code units for CLOB/NCLOB)", count)
}

// createTable creates a uniquely named table for a database-pool example.
func createTable(ctx context.Context, db *sql.DB, columns string) (string, error) {
	// The name is generated locally and never contains user input, so it can be
	// embedded in the DDL and DML used by this example.
	table := fmt.Sprintf("GOLOB_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE %s (%s)", table, columns)); err != nil {
		return "", fmt.Errorf("create table %s: %w", table, err)
	}
	return table, nil
}

// dropTable removes a table created by a database-pool example.
func dropTable(ctx context.Context, db *sql.DB, table string) error {
	if _, err := db.ExecContext(ctx, fmt.Sprintf("DROP TABLE %s PURGE", table)); err != nil {
		return fmt.Errorf("drop table %s: %w", table, err)
	}
	return nil
}

// cleanupTable drops a database-pool example table with a cleanup timeout.
func cleanupTable(db *sql.DB, table string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := dropTable(cleanupCtx, db, table); err != nil {
		fmt.Printf("cleanup warning: %v\n", err)
	}
}
