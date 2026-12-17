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
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/oracle/go-oracledb/v26/oracle"
	lob "github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
)

// exampleLOB is the subset of Blob, Clob, and NClob used by the examples.
// Text reads return UTF-8 bytes. Size and Trim use UTF-16 code units for text.
type exampleLOB interface {
	// Valid reports whether the locator can still be used.
	Valid() bool
	// IsTemporary reports whether the value is a temporary LOB.
	IsTemporary() bool
	// ReadContext reads the next bytes from the current position.
	ReadContext(context.Context, []byte) (int, error)
	// WriteToContext streams the remaining bytes to a writer.
	WriteToContext(context.Context, io.Writer) (int64, error)
	// SizeContext returns the length in bytes or UTF-16 code units.
	SizeContext(context.Context) (int64, error)
	// ChunkSizeContext returns Oracle's storage chunk size in bytes.
	ChunkSizeContext(context.Context) (int64, error)
	// OpenContext opens the locator for reading and writing.
	OpenContext(context.Context) error
	// CloseServerContext closes an open locator while keeping the local handle.
	CloseServerContext(context.Context) error
	// IsOpenContext reports whether the locator is open on the server.
	IsOpenContext(context.Context) (bool, error)
	// TrimContext shortens the LOB to the given length.
	TrimContext(context.Context, int64) error
	// Free releases the handle using a background context.
	Free() error
	// FreeContext releases the handle and queues any required server cleanup.
	FreeContext(context.Context) error
}

// Prefetch counts and payload sizes exercise reads on both sides of the
// prefetch boundary. The timeout applies separately to each example.
const (
	boundaryPrefetchCount32K       = 32 * 1024
	boundaryPrefetchCount40M       = 40 * 1024 * 1024
	multiplePrefetchDefaultCount8M = 8 * 1024 * 1024
	boundaryPayloadExtraCount64K   = 64 * 1024
	streamingPrefetchCount64K      = 64 * 1024
	basicPayloadSize               = 1024
	lobExampleTimeout              = 30 * time.Minute
)

// defaultLOBPrefetchCount reads the default from a fresh driver configuration.
func defaultLOBPrefetchCount() int {
	return oracle.NewOracleDriverConfig().DriverProperties.DefaultLobPrefetchSize
}

// parseMultiplePrefetchCount accepts a positive 32-bit count or uses the
// multiple-column default when the input is blank.
func parseMultiplePrefetchCount(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return multiplePrefetchDefaultCount8M, nil
	}
	prefetch, err := strconv.ParseInt(value, 10, 32)
	if err != nil || prefetch <= 0 {
		return 0, fmt.Errorf("invalid multiple prefetch count %q; use a positive signed 32-bit number", value)
	}
	return int(prefetch), nil
}

// formatPrefetchCount labels the units used by binary and text LOBs.
func formatPrefetchCount(count int) string {
	return fmt.Sprintf("%d (bytes for BLOB, UTF-16 code units for CLOB/NCLOB)", count)
}

// openLOBDatabase opens and pings a single-connection pool with the
// requested LOB prefetch count. The caller closes the pool.
func openLOBDatabase(ctx context.Context, dsn string, prefetchSize int) (*sql.DB, error) {
	cfg := oracle.NewOracleDriverConfig()
	cfg.ConnectDescriptor = dsn
	cfg.DriverProperties.DefaultLobPrefetchSize = prefetchSize

	connector, err := oracle.NewOracleConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("create Oracle connector: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to Oracle: %w", err)
	}
	return db, nil
}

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

// createAndWriteTemporaryBlob creates a temporary BLOB and writes its payload
// through the public WriteContext API. The caller must free the returned value.
func createAndWriteTemporaryBlob(ctx context.Context, conn *sql.Conn, payload []byte) (*lob.Blob, error) {
	value, err := lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("create temporary BLOB: %w", err)
	}
	n, err := value.WriteContext(ctx, payload)
	if err != nil || n != len(payload) {
		_ = value.FreeContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("write temporary BLOB: %w", err)
		}
		return nil, fmt.Errorf("write temporary BLOB: wrote %d bytes, want %d", n, len(payload))
	}
	return value, nil
}

// createAndWriteTemporaryClob creates a temporary CLOB and writes UTF-8 text
// through the public WriteStringContext API. The caller must free the returned value.
func createAndWriteTemporaryClob(ctx context.Context, conn *sql.Conn, payload string) (*lob.Clob, error) {
	value, err := lob.CreateTemporaryClob(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("create temporary CLOB: %w", err)
	}
	n, err := value.WriteStringContext(ctx, payload)
	if err != nil || n != len(payload) {
		_ = value.FreeContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("write temporary CLOB: %w", err)
		}
		return nil, fmt.Errorf("write temporary CLOB: wrote %d UTF-8 bytes, want %d", n, len(payload))
	}
	return value, nil
}

// createAndWriteTemporaryNClob creates a temporary NCLOB and writes UTF-8 text
// through the public WriteStringContext API. The caller must free the returned value.
func createAndWriteTemporaryNClob(ctx context.Context, conn *sql.Conn, payload string) (*lob.NClob, error) {
	value, err := lob.CreateTemporaryNClob(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("create temporary NCLOB: %w", err)
	}
	n, err := value.WriteStringContext(ctx, payload)
	if err != nil || n != len(payload) {
		_ = value.FreeContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("write temporary NCLOB: %w", err)
		}
		return nil, fmt.Errorf("write temporary NCLOB: wrote %d UTF-8 bytes, want %d", n, len(payload))
	}
	return value, nil
}

// insertTemporaryBlobAndClob demonstrates the insert lifecycle on one
// connection: create temporary LOBs, stream values into them, bind them, free
// them, then return the connection to the pool.
func insertTemporaryBlobAndClob(
	ctx context.Context,
	db *sql.DB,
	statement string,
	id int64,
	blobPayload []byte,
	clobPayload string,
) (retErr error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("get LOB insert connection: %w", err)
	}
	defer conn.Close()

	temporaryBlob, err := createAndWriteTemporaryBlob(ctx, conn, blobPayload)
	if err != nil {
		return err
	}
	defer func() {
		if err := temporaryBlob.FreeContext(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("free temporary BLOB: %w", err))
		}
	}()
	temporaryClob, err := createAndWriteTemporaryClob(ctx, conn, clobPayload)
	if err != nil {
		return err
	}
	defer func() {
		if err := temporaryClob.FreeContext(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("free temporary CLOB: %w", err))
		}
	}()

	if _, err := conn.ExecContext(ctx, statement, id, temporaryBlob, temporaryClob); err != nil {
		return fmt.Errorf("insert temporary LOBs: %w", err)
	}
	return nil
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

// createTableConn creates a uniquely named table on a dedicated connection.
func createTableConn(ctx context.Context, conn *sql.Conn, columns string) (string, error) {
	table := fmt.Sprintf("GOLOB_%d", time.Now().UnixNano())
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("CREATE TABLE %s (%s)", table, columns)); err != nil {
		return "", fmt.Errorf("create table %s: %w", table, err)
	}
	return table, nil
}

// dropTableConn removes a table created on a dedicated connection.
func dropTableConn(ctx context.Context, conn *sql.Conn, table string) error {
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("DROP TABLE %s PURGE", table)); err != nil {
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

// cleanupTableConn drops a dedicated-connection scenario table with a cleanup
// timeout.
func cleanupTableConn(conn *sql.Conn, table string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := dropTableConn(cleanupCtx, conn, table); err != nil {
		fmt.Printf("cleanup warning: %v\n", err)
	}
}
