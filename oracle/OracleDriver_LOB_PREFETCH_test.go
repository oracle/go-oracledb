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
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf8"

	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	"github.com/oracle/go-oracledb/v26/oracle/datatype/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// -----------------------------------------------------------------------------
// Typed LOB streaming and connection lifecycle
// -----------------------------------------------------------------------------

// TestDriver_TypedLOBStreamingPastPrefetch
// What it does: Scans a BLOB, CLOB and NCLOB on one connection, closes Rows and reads beyond
// the prefetched data.
// Expectation: WriteToContext copies the entire BLOB. ReadContext returns the original UTF-8
// text for both character LOBs without skipping or repeating the prefix.
// Notes:
//   - Prefetch covers eight bytes for the BLOB and eight UTF-16 code units for each text value.
//   - The 120 KiB BLOB contains zero and high-bit bytes. Both text values include multibyte
//     characters and emoji.
func TestDriver_TypedLOBStreamingPastPrefetch(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 8)
	ctx := context.Background()

	table := createObjectName("lob_stream")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	blobWant := bytes.Repeat([]byte{0, 1, 127, 128, 254, 255}, 20*1024) // 120 KiB
	clobWant := strings.Repeat("CLOB é🙂中", 2*1024)                      // 28 KiB in UTF-8
	nclobWant := strings.Repeat("NCLOB नमस्ते🌏", 2*1024)                // 56 KiB in UTF-8
	// Case 1: Seed the table using ordinary Go []byte and string bind values.
	// Put the large BLOB bind last so the string LOB values use the earlier
	// bind positions when Oracle validates their character lengths.
	insert := fmt.Sprintf("INSERT INTO %s (id, txt, ntxt, bin) VALUES (:1, :2, :3, :4)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), clobWant, nclobWant, blobWant); err != nil {
		t.Fatalf("insert LOB values: %v", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	blob := lob.NewBlob(conn)
	clob := lob.NewClob(conn)
	nclob := lob.NewNClob(conn)
	t.Cleanup(func() { _ = blob.Close() })
	t.Cleanup(func() { _ = clob.Close() })
	t.Cleanup(func() { _ = nclob.Close() })

	rows, err := conn.QueryContext(ctx, fmt.Sprintf("SELECT txt, ntxt, bin FROM %s WHERE id = :1", table), int64(1))
	if err != nil {
		t.Fatalf("query LOBs: %v", err)
	}
	if !rows.Next() {
		_ = rows.Close()
		t.Fatalf("query returned no row: %v", rows.Err())
	}
	if err := rows.Scan(clob, nclob, blob); err != nil {
		_ = rows.Close()
		t.Fatalf("scan LOBs: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close source rows: %v", err)
	}

	// Case 2: Read each typed LOB after Rows.Close. Each locator must supply
	// the data beyond its prefetched prefix.
	var output bytes.Buffer
	if n, err := blob.WriteToContext(ctx, &output); err != nil || n != int64(len(blobWant)) || !bytes.Equal(output.Bytes(), blobWant) {
		t.Fatalf("streamed BLOB = (%d bytes, %v), want %d matching bytes", n, err, len(blobWant))
	}
	if got := string(readTypedLOBContents(t, ctx, clob.ReadContext)); got != clobWant {
		t.Fatalf("streamed CLOB length = %d UTF-8 bytes, want %d", len(got), len(clobWant))
	}
	if got := string(readTypedLOBContents(t, ctx, nclob.ReadContext)); got != nclobWant {
		t.Fatalf("streamed NCLOB length = %d UTF-8 bytes, want %d", len(got), len(nclobWant))
	}
}

// TestDriver_BoundLOBInvalidatesOnPoolReturn
// What it does: Returns a connection with persistent and temporary BLOBs to the pool, then
// checks out the same Oracle session again.
// Expectation: The previous BLOBs are invalid. A fresh destination on the new connection can
// still scan and read the stored data.
// Notes:
//   - Reads through the closed connection return sql.ErrConnDone. Binding an old BLOB, freeing
//     the old temporary BLOB or scanning into an old destination reports LobValueInvalidated.
//   - The test compares session identifiers to confirm physical session reuse.
func TestDriver_BoundLOBInvalidatesOnPoolReturn(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 8)
	db.SetMaxIdleConns(1)
	ctx := t.Context()
	table := createObjectName("lob_checkout")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)
	insert := fmt.Sprintf("INSERT INTO %s (id, bin) VALUES (:1, :2)", table)
	query := fmt.Sprintf("SELECT bin FROM %s WHERE id = :1", table)
	want := []byte("checkout data")

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get first dedicated connection: %v", err)
	}
	defer conn.Close()
	const sessionQuery = `SELECT SYS_CONTEXT('USERENV', 'INSTANCE') || ':' ||
		SYS_CONTEXT('USERENV', 'SID') || ':' || SYS_CONTEXT('USERENV', 'SESSIONID') FROM DUAL`
	var firstSession string
	if err := conn.QueryRowContext(ctx, sessionQuery).Scan(&firstSession); err != nil {
		t.Fatalf("identify first Oracle session: %v", err)
	}
	if _, err := conn.ExecContext(ctx, insert, 1, want); err != nil {
		t.Fatalf("insert BLOB: %v", err)
	}
	persistent := lob.NewBlob(conn)
	defer persistent.Close()
	unscanned := lob.NewBlob(conn)
	if err := conn.QueryRowContext(ctx, query, 1).Scan(persistent); err != nil {
		t.Fatalf("scan persistent BLOB: %v", err)
	}
	temporary := writeTemporaryBlob(t, ctx, conn, want)

	if err := conn.Close(); err != nil {
		t.Fatalf("return first connection to pool: %v", err)
	}

	next, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get second dedicated connection: %v", err)
	}
	defer next.Close()
	var secondSession string
	if err := next.QueryRowContext(ctx, sessionQuery).Scan(&secondSession); err != nil {
		t.Fatalf("identify second Oracle session: %v", err)
	}
	if firstSession != secondSession {
		t.Fatalf("pool checked out session %q, want reuse of %q", secondSession, firstSession)
	}
	assertLOBErrorCode(t, oracleErrors.LobValueInvalidated, next.QueryRowContext(ctx, query, 1).Scan(unscanned))
	for _, stale := range []*lob.Blob{persistent, temporary} {
		if stale.Valid() {
			t.Fatal("locator is still valid after its checkout ended")
		}
		_, err := stale.ReadContext(ctx, make([]byte, 1))
		if !errors.Is(err, sql.ErrConnDone) {
			t.Fatalf("read after closing the owning connection = %v, want sql.ErrConnDone", err)
		}
		_, err = next.ExecContext(ctx, insert, 2, stale)
		assertLOBErrorCode(t, oracleErrors.LobValueInvalidated, err)
	}
	assertLOBErrorCode(t, oracleErrors.LobValueInvalidated, temporary.FreeContext(ctx))

	fresh := lob.NewBlob(next)
	defer fresh.Close()
	if err := next.QueryRowContext(ctx, query, 1).Scan(fresh); err != nil {
		t.Fatalf("scan BLOB on second checkout: %v", err)
	}
	got, err := fresh.ReadAllContext(ctx)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read on second checkout = (%q, %v), want (%q, nil)", got, err, want)
	}
}

// -----------------------------------------------------------------------------
// Value-based LOBs
// -----------------------------------------------------------------------------

// openValueLOBConn opens a dedicated connection for LOB_VALUE queries.
func openValueLOBConn(t *testing.T, prefetch int) *sql.Conn {
	t.Helper()
	db := openLOBFunctionalDBWithPrefetch(t, prefetch)
	info, err := getRemoteDBDetails(db)
	if err != nil {
		t.Fatalf("read database version: %v", err)
	}
	if info.Version.Major < 23 {
		t.Skip("LOB_VALUE tests require Oracle Database 23 or later")
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestDriver_ValueLOB
// What it does: Selects BLOB, CLOB and NCLOB expressions with LOB_VALUE and compares
// materialized scans with typed reads after QueryRow closes the cursor.
// Expectation: Both paths return the complete values. The typed LOBs retain their metadata
// across a ping and can be freed twice without error.
// Notes:
//   - At zero prefetch, Scan reads the entire value before the cursor closes.
//   - A prefetch of eight UTF-16 units splits the first emoji. At 32,768 units the BLOB and
//     NCLOB fit, but the CLOB still needs additional data.
//   - The test runs on Oracle Database 23 or later.
func TestDriver_ValueLOB(t *testing.T) {
	t.Parallel()
	const query = `SELECT
		LOB_VALUE(TO_BLOB(HEXTORAW(RPAD('00FF', 2000, '00FF')))),
		LOB_VALUE(TO_CLOB('1234567') || TO_CLOB(UNISTR('\D83D\DE42')) || RPAD(TO_CLOB('x'), 65536, 'x')),
		LOB_VALUE(TO_NCLOB('1234567') || TO_NCLOB(UNISTR('\D83D\DE42')) || RPAD(TO_NCLOB('y'), 2000, 'y'))
		FROM dual`
	wantBlob := bytes.Repeat([]byte{0, 255}, 500)
	wantClob := "1234567🙂" + strings.Repeat("x", 65536)
	wantNClob := "1234567🙂" + strings.Repeat("y", 2000)

	for _, test := range []struct {
		name     string
		prefetch int
	}{
		{name: "metadata only", prefetch: 0},
		{name: "partial values and split surrogate", prefetch: 8},
		{name: "complete and partial values together", prefetch: 32768},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn := openValueLOBConn(t, test.prefetch)
			ctx := t.Context()

			// Materialized scans consume each result before the cursor closes.
			var binary lob.Bytes
			var text, national lob.Text
			if err := conn.QueryRowContext(ctx, query).Scan(&binary, &text, &national); err != nil {
				t.Fatalf("materialize value LOBs: %v", err)
			}
			if !bytes.Equal(binary, wantBlob) || string(text) != wantClob || string(national) != wantNClob {
				t.Fatalf("materialized content mismatch, byte lengths = (%d, %d, %d)", len(binary), len(text), len(national))
			}

			// QueryRow closes Rows during Scan. Force another round trip before
			// reading to ensure the typed values no longer depend on the cursor.
			blob, clob, nclob := lob.NewBlob(conn), lob.NewClob(conn), lob.NewNClob(conn)
			defer blob.Free()
			defer clob.Free()
			defer nclob.Free()
			if err := conn.QueryRowContext(ctx, query).Scan(blob, clob, nclob); err != nil {
				t.Fatalf("scan typed value LOBs: %v", err)
			}
			if err := conn.PingContext(ctx); err != nil {
				t.Fatal(err)
			}
			checkTypedLOBGetterAPIs(t, ctx, []typedLOBGetterCase{
				{"BLOB", blob, int64(len(wantBlob)), true},
				{"CLOB", clob, functionalLOBTextSize(wantClob), true},
				{"NCLOB", nclob, functionalLOBTextSize(wantNClob), true},
			})
			for _, result := range []struct {
				name  string
				value interface {
					ReadContext(context.Context, []byte) (int, error)
					FreeContext(context.Context) error
					Valid() bool
				}
				want io.Reader
			}{
				{"BLOB", blob, bytes.NewReader(wantBlob)},
				{"CLOB", clob, strings.NewReader(wantClob)},
				{"NCLOB", nclob, strings.NewReader(wantNClob)},
			} {
				if err := compareTypedLOBContents(ctx, result.value.ReadContext, result.want); err != nil {
					t.Fatalf("read %s after Rows.Close: %v", result.name, err)
				}
				for range 2 {
					if err := result.value.FreeContext(ctx); err != nil || result.value.Valid() {
						t.Fatalf("free %s = %v, valid = %t", result.name, err, result.value.Valid())
					}
				}
			}
			if err := conn.PingContext(ctx); err != nil {
				t.Fatalf("flush value LOB frees: %v", err)
			}
		})
	}
}

// TestDriver_ValueLOBBind
// What it does: Binds each typed LOB_VALUE result to DBMS_LOB.SUBSTR before and after closing
// the source cursor.
// Expectation: The first bind returns the complete BLOB, CLOB or NCLOB. Repeating the bind
// after Rows.Close reports ORA-24826.
// Notes:
//   - A prefetch count of eight keeps each value larger than its prefetched prefix.
//   - Free and PingContext must succeed after the locator expires.
func TestDriver_ValueLOBBind(t *testing.T) {
	t.Parallel()
	conn := openValueLOBConn(t, 8)
	const readBind = "SELECT DBMS_LOB.SUBSTR(:1, 2000, 1) FROM dual"
	for _, test := range []struct {
		name   string
		source string
		value  interface {
			sql.Scanner
			Free() error
		}
		want []byte
	}{
		{
			name: "BLOB", source: "TO_BLOB(HEXTORAW(RPAD('00FF', 2000, '00FF')))",
			value: lob.NewBlob(conn), want: bytes.Repeat([]byte{0, 255}, 500),
		},
		{
			name: "CLOB", source: "TO_CLOB(RPAD('x', 2000, 'x'))",
			value: lob.NewClob(conn), want: bytes.Repeat([]byte("x"), 2000),
		},
		{
			name: "NCLOB", source: "TO_NCLOB(RPAD('y', 2000, 'y'))",
			value: lob.NewNClob(conn), want: bytes.Repeat([]byte("y"), 2000),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			defer test.value.Free()
			rows, err := conn.QueryContext(ctx, "SELECT LOB_VALUE("+test.source+") FROM dual")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if !rows.Next() {
				t.Fatalf("missing source row: %v", rows.Err())
			}
			if err := rows.Scan(test.value); err != nil {
				t.Fatal(err)
			}
			var got []byte
			if err := conn.QueryRowContext(ctx, readBind, test.value).Scan(&got); err != nil {
				t.Fatalf("bind with source rows open: %v", err)
			}
			if !bytes.Equal(got, test.want) {
				t.Fatalf("bound content mismatch, got %d bytes, want %d", len(got), len(test.want))
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			err = conn.QueryRowContext(ctx, readBind, test.value).Scan(&got)
			assertLOBErrorCode(t, "ORA-24826", err)
			if err := test.value.Free(); err != nil {
				t.Fatalf("free after expiration: %v", err)
			}
			if err := conn.PingContext(ctx); err != nil {
				t.Fatalf("reuse connection after expiration: %v", err)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// Temporary LOB ownership and cleanup
// -----------------------------------------------------------------------------

// TestDriver_SharedTemporaryLOB
// What it does: Binds one temporary BLOB twice, scans both results and frees the source and the
// first result.
// Expectation: The second result remains readable and returns all 8 KiB after a round trip.
// Notes:
//   - Both results must be temporary. Only eight bytes are prefetched, so the remaining data
//     must come from the shared locator.
//   - A final ping checks the connection after releasing the last handle.
func TestDriver_SharedTemporaryLOB(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 8)
	ctx := t.Context()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	want := functionalLOBBytes(8192)
	source := writeTemporaryBlob(t, ctx, conn, want)
	first, second := lob.NewBlob(conn), lob.NewBlob(conn)
	defer first.Free()
	defer second.Free()
	if err := conn.QueryRowContext(ctx, "SELECT :1, :2 FROM dual", source, source).Scan(first, second); err != nil {
		t.Fatalf("scan temporary locators: %v", err)
	}
	if !first.IsTemporary() || !second.IsTemporary() {
		t.Fatal("expected two temporary BLOB results")
	}
	if err := source.FreeContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := first.FreeContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := conn.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := second.ReadAllContext(ctx)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("remaining BLOB read = (%d bytes, %v), want %d matching bytes", len(got), err, len(want))
	}
	if err := second.FreeContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := conn.PingContext(ctx); err != nil {
		t.Fatalf("flush final free: %v", err)
	}
}

// TestDriver_TemporaryLOBsFreedAtPoolReturn
// What it does: Tracks a temporary BLOB, CLOB and NCLOB from a second session while the owning
// connection returns to the pool.
// Expectation: The open handle becomes invalid on pool return. The server count returns to its
// baseline by the first query on the reused session.
// Notes:
//   - The BLOB is freed explicitly, the CLOB is closed locally and the NCLOB is left open.
//   - The observer checks GV$TEMPORARY_LOBS. The test skips when the view is unavailable or
//     access is denied.
func TestDriver_TemporaryLOBsFreedAtPoolReturn(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 8)
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	ctx := t.Context()
	owner, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get owning connection: %v", err)
	}
	defer owner.Close()
	observer, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get observer connection: %v", err)
	}
	defer observer.Close()

	const sessionQuery = `SELECT TO_NUMBER(SYS_CONTEXT('USERENV', 'INSTANCE')),
		TO_NUMBER(SYS_CONTEXT('USERENV', 'SID')), SYS_CONTEXT('USERENV', 'SESSIONID') FROM DUAL`
	var instance, sid int64
	var sessionID string
	if err := owner.QueryRowContext(ctx, sessionQuery).Scan(&instance, &sid, &sessionID); err != nil {
		t.Fatalf("identify owning session: %v", err)
	}
	countTemporaryLOBs := func() (int64, error) {
		var count int64
		err := observer.QueryRowContext(ctx, `SELECT NVL(SUM(cache_lobs + nocache_lobs), 0)
			FROM gv$temporary_lobs WHERE inst_id = :1 AND sid = :2`, instance, sid).Scan(&count)
		return count, err
	}
	baseline, err := countTemporaryLOBs()
	if err != nil {
		var sqlErr oracleErrors.SQLError
		if errors.As(err, &sqlErr) && (sqlErr.ErrorCode() == "ORA-00942" || sqlErr.ErrorCode() == "ORA-01031") {
			t.Skip("GV$TEMPORARY_LOBS is unavailable to the test user")
		}
		t.Fatalf("count initial temporary LOBs: %v", err)
	}
	checkCount := func(want int64) {
		t.Helper()
		if got, err := countTemporaryLOBs(); err != nil || got != want {
			t.Fatalf("server temporary LOB count = (%d, %v), want (%d, nil)", got, err, want)
		}
	}
	explicit := writeTemporaryBlob(t, ctx, owner, []byte("explicit"))
	closed := writeTemporaryClob(t, ctx, owner, "closed locally")
	opened := writeTemporaryNClob(t, ctx, owner, "left open")
	checkCount(baseline + 3)
	if err := explicit.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary BLOB: %v", err)
	}
	if err := owner.PingContext(ctx); err != nil {
		t.Fatalf("flush explicit free: %v", err)
	}
	checkCount(baseline + 2)
	if err := closed.Close(); err != nil {
		t.Fatalf("close temporary CLOB locally: %v", err)
	}
	if err := opened.OpenContext(ctx); err != nil {
		t.Fatalf("open temporary NCLOB: %v", err)
	}

	if err := owner.Close(); err != nil {
		t.Fatalf("return owning connection to the pool: %v", err)
	}
	if opened.Valid() {
		t.Fatal("temporary locator is still valid after pool return")
	}

	next, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get next pool checkout: %v", err)
	}
	defer next.Close()
	var nextInstance, nextSID int64
	var nextSessionID string
	if err := next.QueryRowContext(ctx, sessionQuery).Scan(&nextInstance, &nextSID, &nextSessionID); err != nil {
		t.Fatalf("identify reused session: %v", err)
	}
	if nextInstance != instance || nextSID != sid || nextSessionID != sessionID {
		t.Fatal("pool did not reuse the original Oracle session")
	}
	checkCount(baseline)
}

// -----------------------------------------------------------------------------
// Character LOB prefetch and cursor operations
// -----------------------------------------------------------------------------

// setupTextLOBTable inserts the same text into a CLOB and an NCLOB and returns
// a dedicated connection and the table name. The test owns both until cleanup.
func setupTextLOBTable(t *testing.T, name string, prefetchSize int, text string) (*sql.Conn, string) {
	t.Helper()
	db := openLOBFunctionalDBWithPrefetch(t, prefetchSize)
	ctx := t.Context()
	table := createObjectName(name)
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	insert := fmt.Sprintf("INSERT INTO %s (id, txt, ntxt) VALUES (:1, :2, :3)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), text, text); err != nil {
		t.Fatalf("insert text LOBs: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, table
}

// TestDriver_LobTextPrefetchBytes
// What it does: Reads a CLOB and NCLOB starting with é followed by two emoji, with prefetch set
// to one UTF-16 code unit.
// Expectation: The first Read returns both UTF-8 bytes of é. The remaining reads return both
// emoji in order.
// Notes:
//   - The first buffer can hold the entire value, so its capacity does not limit the first
//     read.
func TestDriver_LobTextPrefetchBytes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// é = U+00E9 = UTF-16 [00E9], UTF-8 [C3 A9].
	const wantPrefix = "é"
	const text = wantPrefix + "🙂🌍"
	conn, table := setupTextLOBTable(t, "lob_prefetch_emoji", 1, text)

	clob, nclob := lob.NewClob(conn), lob.NewNClob(conn)
	defer clob.Close()
	defer nclob.Close()
	query := fmt.Sprintf("SELECT txt, ntxt FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(clob, nclob); err != nil {
		t.Fatalf("scan text LOBs: %v", err)
	}
	for _, test := range []struct {
		name  string
		value io.Reader
	}{
		{name: "CLOB", value: clob},
		{name: "NCLOB", value: nclob},
	} {
		t.Run(test.name, func(t *testing.T) {
			buf := make([]byte, len(text))
			n, err := test.value.Read(buf)
			if err != nil || string(buf[:n]) != wantPrefix {
				t.Fatalf("prefetched bytes = (% X, %v), want (% X, nil)", buf[:n], err, wantPrefix)
			}
			rest, err := io.ReadAll(test.value)
			if err != nil || string(rest) != text[len(wantPrefix):] {
				t.Fatalf("remaining text = (%q, %v), want (%q, nil)", rest, err, text[len(wantPrefix):])
			}
		})
	}
}

// TestDriver_LobTextSurrogatePrefetchBoundary
// What it does: Prefetches 16,384 ASCII characters and the high surrogate of the first of two
// emoji in a CLOB and NCLOB.
// Expectation: ReadStringContext returns just the ASCII prefix. ReadAllContext then returns
// both emoji intact.
// Notes:
//   - The first request has room for the full text. The split surrogate determines where the
//     first result ends.
func TestDriver_LobTextSurrogatePrefetchBoundary(t *testing.T) {
	t.Parallel()
	const prefixUnits = internallob.DefaultCharacterLobChunkChars / 2
	ctx := t.Context()

	// 🙂 = UTF-16 [D83D DE42] and UTF-8 [F0 9F 99 82].
	// 🌍 = UTF-16 [D83C DF0D] and UTF-8 [F0 9F 8C 8D].
	wantPrefix := strings.Repeat("A", prefixUnits)
	const wantSuffix = "🙂🌍"
	want := wantPrefix + wantSuffix
	conn, table := setupTextLOBTable(t, "lob_surrogate_prefetch", prefixUnits+1, want)

	clob := lob.NewClob(conn)
	nclob := lob.NewNClob(conn)
	t.Cleanup(func() { _ = clob.Close() })
	t.Cleanup(func() { _ = nclob.Close() })
	query := fmt.Sprintf("SELECT txt, ntxt FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(clob, nclob); err != nil {
		t.Fatalf("scan text LOBs: %v", err)
	}
	for _, test := range []struct {
		name       string
		readString func(context.Context, int) (string, error)
		readAll    func(context.Context) (string, error)
	}{
		{name: "CLOB", readString: clob.ReadStringContext, readAll: clob.ReadAllContext},
		{name: "NCLOB", readString: nclob.ReadStringContext, readAll: nclob.ReadAllContext},
	} {
		t.Run(test.name, func(t *testing.T) {
			prefix, err := test.readString(ctx, len(want))
			if err != nil {
				t.Fatalf("read prefetched prefix: %v", err)
			}
			if prefix != wantPrefix {
				t.Fatalf("first read returned %d UTF-8 bytes, want exactly %d ASCII A bytes", len(prefix), len(wantPrefix))
			}
			suffix, err := test.readAll(ctx)
			if err != nil {
				t.Fatalf("read from locator: %v", err)
			}
			if suffix != wantSuffix {
				t.Fatalf("locator read returned %d UTF-8 bytes, want %q", len(suffix), wantSuffix)
			}
		})
	}
}

// TestDriver_LobWriteBeforeReadingSplitPrefetch
// What it does: Locks a CLOB or NCLOB with SELECT FOR UPDATE and writes XY before reading any
// of the prefetched text.
// Expectation: XY replaces the first two ASCII characters. The same handle reads the remaining
// text, and a fresh scan sees the complete update.
// Notes:
//   - Prefetch ends halfway through the first emoji after 16,384 ASCII characters. Both emoji
//     must survive the write.
//   - Each transaction rolls back to restore the original value.
func TestDriver_LobWriteBeforeReadingSplitPrefetch(t *testing.T) {
	t.Parallel()
	const prefixUnits = internallob.DefaultCharacterLobChunkChars / 2
	ctx := t.Context()

	prefix := strings.Repeat("A", prefixUnits)
	const suffix = "🙂🌍"
	original := prefix + suffix
	conn, table := setupTextLOBTable(t, "lob_write_split_prefetch", prefixUnits+1, original)

	const replacement = "XY"
	wantRemainder := prefix[len(replacement):] + suffix
	want := replacement + wantRemainder

	for _, test := range []struct {
		name   string
		column string
		value  interface {
			Scan(any) error
			WriteStringContext(context.Context, string) (int, error)
			ReadAllContext(context.Context) (string, error)
			Close() error
		}
	}{
		{name: "CLOB", column: "txt", value: lob.NewClob(conn)},
		{name: "NCLOB", column: "ntxt", value: lob.NewNClob(conn)},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("begin transaction: %v", err)
			}
			defer tx.Rollback()
			defer test.value.Close()

			// The transaction keeps the owning connection and row lock active
			// after QueryRow closes its result set.
			query := fmt.Sprintf("SELECT %s FROM %s WHERE id = :1", test.column, table)
			if err := tx.QueryRowContext(ctx, query+" FOR UPDATE", int64(1)).Scan(test.value); err != nil {
				t.Fatalf("scan locked LOB: %v", err)
			}
			n, err := test.value.WriteStringContext(ctx, replacement)
			if err != nil || n != len(replacement) {
				t.Fatalf("write returned (%d, %v), want (%d, nil)", n, err, len(replacement))
			}

			var got lob.Text
			if err := tx.QueryRowContext(ctx, query, int64(1)).Scan(&got); err != nil {
				t.Fatalf("read updated LOB: %v", err)
			}
			if string(got) != want {
				t.Fatalf("updated LOB starts with %.8q (%d bytes), want %.8q (%d bytes) with both emoji preserved",
					got, len(got), want, len(want))
			}
			remaining, err := test.value.ReadAllContext(ctx)
			if err != nil {
				t.Fatalf("read remaining text on the written locator: %v", err)
			}
			if remaining != wantRemainder {
				t.Fatalf("remaining text starts with %.8q (%d bytes), want %.8q (%d bytes) with both emoji preserved",
					remaining, len(remaining), wantRemainder, len(wantRemainder))
			}
		})
	}
}

// TestDriver_LobWriteAtReadCursor
// What it does: Locks a persistent BLOB, CLOB or NCLOB and writes X either before reading or
// after reading a prefix.
// Expectation: The write replaces the next byte or character at the caller's position. The
// unread suffix and a fresh scan must both match the expected update.
// Notes:
//   - Partway through an emoji, ReadAllContext, WriteContext and TrimContext must report
//     InvalidLOBBuffer. Reading the remaining bytes allows the write to proceed.
//   - Each case rolls back its transaction.
func TestDriver_LobWriteAtReadCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openLOBFunctionalDBWithPrefetch(t, 1)
	table := createObjectName("lob_write_cursor")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	const binary = "abcdef"
	const text = "A🙂BCDEF"
	insert := fmt.Sprintf("INSERT INTO %s (id, bin, txt, ntxt) VALUES (:1, :2, :3, :4)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), []byte(binary), text, text); err != nil {
		t.Fatalf("insert LOBs: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	defer conn.Close()

	for _, test := range []struct {
		name     string
		column   string
		original string
		prefix   string
		value    interface {
			Scan(any) error
			io.Reader
			io.Closer
			WriteContext(context.Context, []byte) (int, error)
			TrimContext(context.Context, int64) error
		}
	}{
		{name: "BLOB", column: "bin", original: binary, prefix: "ab", value: lob.NewBlob(conn)},
		{name: "CLOB", column: "txt", original: text, prefix: "A🙂", value: lob.NewClob(conn)},
		{name: "NCLOB", column: "ntxt", original: text, prefix: "A🙂", value: lob.NewNClob(conn)},
	} {
		for _, step := range []struct {
			name   string
			prefix string
		}{
			{name: "BeforeRead"},
			{name: "AfterPartialRead", prefix: test.prefix},
		} {
			t.Run(test.name+"/"+step.name, func(t *testing.T) {
				tx, err := conn.BeginTx(ctx, nil)
				if err != nil {
					t.Fatalf("begin transaction: %v", err)
				}
				defer tx.Rollback()
				defer test.value.Close()
				query := fmt.Sprintf("SELECT %s FROM %s WHERE id = :1", test.column, table)
				if err := tx.QueryRowContext(ctx, query+" FOR UPDATE", int64(1)).Scan(test.value); err != nil {
					t.Fatalf("scan locked LOB: %v", err)
				}

				prefix := make([]byte, len(step.prefix))
				textReader, isText := test.value.(interface {
					ReadAllContext(context.Context) (string, error)
				})
				if isText && len(prefix) != 0 {
					// A is prefetched. The second byte starts the emoji from the locator.
					const insideEmoji = len("A") + 1
					if _, err := io.ReadFull(test.value, prefix[:insideEmoji]); err != nil {
						t.Fatalf("read into a code point: %v", err)
					}
					got, err := textReader.ReadAllContext(ctx)
					assertLOBErrorCode(t, oracleErrors.InvalidLOBBuffer, err)
					if got != "" {
						t.Fatalf("unaligned ReadAll returned %q, want empty string", got)
					}
					if n, err := test.value.WriteContext(ctx, []byte("X")); n != 0 {
						t.Fatalf("unaligned write returned (%d, %v), want zero bytes written", n, err)
					} else {
						assertLOBErrorCode(t, oracleErrors.InvalidLOBBuffer, err)
					}
					assertLOBErrorCode(t, oracleErrors.InvalidLOBBuffer, test.value.TrimContext(ctx, 0))
					if _, err := io.ReadFull(test.value, prefix[insideEmoji:]); err != nil {
						t.Fatalf("finish the code point: %v", err)
					}
				} else if _, err := io.ReadFull(test.value, prefix); err != nil {
					t.Fatalf("read prefix: %v", err)
				}
				if string(prefix) != step.prefix {
					t.Fatalf("read %q, want %q", prefix, step.prefix)
				}
				if n, err := test.value.WriteContext(ctx, []byte("X")); err != nil || n != 1 {
					t.Fatalf("write returned (%d, %v), want (1, nil)", n, err)
				}
				wantRemainder := test.original[len(prefix)+1:]
				if remaining, err := io.ReadAll(test.value); err != nil || string(remaining) != wantRemainder {
					t.Fatalf("read after write = (%q, %v), want %q", remaining, err, wantRemainder)
				}
				want := step.prefix + "X" + wantRemainder
				row := tx.QueryRowContext(ctx, query, int64(1))
				if test.column == "bin" {
					var got lob.Bytes
					if err := row.Scan(&got); err != nil || string(got) != want {
						t.Fatalf("BLOB readback = (%q, %v), want %q", got, err, want)
					}
				} else {
					var got lob.Text
					if err := row.Scan(&got); err != nil || string(got) != want {
						t.Fatalf("text readback = (%q, %v), want %q", got, err, want)
					}
				}
			})
		}
	}
}

// TestDriver_LobStreamingReadSurrogateChunkBoundary
// What it does: Reads a CLOB and NCLOB containing 32,768 ASCII characters followed by 🙂. After
// one prefetched character, the locator read ends on the high surrogate.
// Expectation: Read returns the exact expected bytes on each call. Combining the prefetched
// byte and subsequent reads reproduces the entire input.
// Notes:
//   - The decoded remainder contains 32,767 ASCII bytes and four UTF-8 bytes for the emoji.
//   - A 32,768-byte buffer takes the first emoji byte and leaves three for the next read. A
//     32,771-byte buffer takes the entire remainder in one read.
func TestDriver_LobStreamingReadSurrogateChunkBoundary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const chunkUnits = internallob.DefaultCharacterLobChunkChars
	const emoji = "🙂"
	prefix := strings.Repeat("A", chunkUnits)
	want := prefix + emoji
	conn, table := setupTextLOBTable(t, "lob_stream_surrogate_chunk", 1, want)

	for _, lobCase := range []struct {
		name   string
		column string
		value  io.ReadCloser
	}{
		{name: "CLOB", column: "txt", value: lob.NewClob(conn)},
		{name: "NCLOB", column: "ntxt", value: lob.NewNClob(conn)},
	} {
		for _, readCase := range []struct {
			name       string
			bufferSize int      // Caller buffer size in UTF-8 bytes.
			wantReads  []string // Exact bytes from each Read after prefetch.
		}{
			{
				name:       "ChunkBuffer_TwoReads",
				bufferSize: chunkUnits,
				wantReads:  []string{prefix[1:] + emoji[:1], emoji[1:]},
			},
			{
				name:       "ChunkPlusThreeBuffer_OneRead",
				bufferSize: chunkUnits + 3,
				wantReads:  []string{want[1:]},
			},
		} {
			t.Run(lobCase.name+"/"+readCase.name, func(t *testing.T) {
				query := fmt.Sprintf("SELECT %s FROM %s WHERE id = :1", lobCase.column, table)
				if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(lobCase.value); err != nil {
					t.Fatalf("scan typed %s: %v", lobCase.name, err)
				}
				defer lobCase.value.Close()
				buf := make([]byte, readCase.bufferSize)
				var got bytes.Buffer

				// The one-byte inline prefetch is returned before any locator read.
				n, err := lobCase.value.Read(buf)
				if err != nil || n != 1 || buf[0] != 'A' {
					t.Fatalf("prefetch Read = (%d, %v, %q), want (1, nil, A)", n, err, buf[:n])
				}
				_, _ = got.Write(buf[:n])

				for index, wantRead := range readCase.wantReads {
					n, err = lobCase.value.Read(buf)
					if err != nil || string(buf[:n]) != wantRead {
						// Limit diagnostics to the last code point's worth of bytes.
						tail := buf[max(0, n-utf8.UTFMax):n]
						wantTail := wantRead[max(0, len(wantRead)-utf8.UTFMax):]
						t.Fatalf("Read %d after prefetch: got %d bytes ending in % X, err=%v, want %d bytes ending in % X",
							index+1, n, tail, err, len(wantRead), wantTail)
					}
					_, _ = got.Write(buf[:n])
				}
				if got.String() != want {
					t.Fatalf("streamed %s text mismatch: got %d bytes, want %d", lobCase.name, got.Len(), len(want))
				}
				if n, err := lobCase.value.Read(buf); n != 0 || err != io.EOF {
					t.Fatalf("read after complete LOB = (%d, %v), want (0, EOF)", n, err)
				}
			})
		}
	}
}

// TestDriver_LobReadStringSurrogateChunkBoundary
// What it does: Calls ReadStringContext with different byte limits when a CLOB or NCLOB locator
// read splits the surrogate pair for 🙂.
// Expectation: Each result is valid UTF-8 within the requested limit. The combined text equals
// the original and the final call returns an empty string and io.EOF.
// Notes:
//   - After one prefetched A, a 32,768-byte limit returns the remaining 32,767 ASCII
//     characters. A 32,771-byte limit also fits the emoji.
//   - With only the emoji pending, a three-byte limit returns io.ErrShortBuffer. Retrying with
//     four bytes returns the complete emoji.
func TestDriver_LobReadStringSurrogateChunkBoundary(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const chunkUnits = internallob.DefaultCharacterLobChunkChars
	const emoji = "🙂"
	prefix := strings.Repeat("A", chunkUnits)
	want := prefix + emoji
	conn, table := setupTextLOBTable(t, "lob_string_surrogate_chunk", 1, want)

	// readStep describes one call after the separately delivered prefetch.
	type readStep struct {
		maxBytes int    // Maximum UTF-8 bytes requested from ReadStringContext.
		want     string // Exact text expected from this call.
		wantErr  error  // Expected error, if any.
	}
	for _, lobCase := range []struct {
		name   string
		column string
		value  interface {
			io.Closer
			ReadStringContext(context.Context, int) (string, error)
		}
	}{
		{name: "CLOB", column: "txt", value: lob.NewClob(conn)},
		{name: "NCLOB", column: "ntxt", value: lob.NewNClob(conn)},
	} {
		for _, readCase := range []struct {
			name  string
			steps []readStep
		}{
			{name: "ChunkLimit_TwoReads", steps: []readStep{
				{maxBytes: chunkUnits, want: prefix[1:]},
				{maxBytes: chunkUnits, want: emoji},
			}},
			{name: "ChunkPlusThreeLimit_OneRead", steps: []readStep{
				{maxBytes: chunkUnits + 3, want: want[1:]},
			}},
			{name: "ShortBuffer_Retry", steps: []readStep{
				{maxBytes: chunkUnits, want: prefix[1:]},
				{maxBytes: 3, wantErr: io.ErrShortBuffer},
				{maxBytes: 4, want: emoji},
			}},
		} {
			t.Run(lobCase.name+"/"+readCase.name, func(t *testing.T) {
				query := fmt.Sprintf("SELECT %s FROM %s WHERE id = :1", lobCase.column, table)
				if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(lobCase.value); err != nil {
					t.Fatalf("scan typed %s: %v", lobCase.name, err)
				}
				defer lobCase.value.Close()

				prefetch, err := lobCase.value.ReadStringContext(ctx, chunkUnits)
				if err != nil || prefetch != "A" {
					t.Fatalf("prefetch string read: got %d bytes, err=%v, want the single ASCII byte A", len(prefetch), err)
				}
				var got strings.Builder
				got.WriteString(prefetch)
				for index, step := range readCase.steps {
					text, err := lobCase.value.ReadStringContext(ctx, step.maxBytes)
					if len(text) > step.maxBytes || !utf8.ValidString(text) || text != step.want || !errors.Is(err, step.wantErr) {
						tail := text[max(0, len(text)-utf8.UTFMax):]
						wantTail := step.want[max(0, len(step.want)-utf8.UTFMax):]
						t.Fatalf("read %d with limit %d: got %d bytes ending in % X, err=%v, want %d bytes ending in % X, err=%v",
							index+1, step.maxBytes, len(text), tail, err, len(step.want), wantTail, step.wantErr)
					}
					got.WriteString(text)
				}
				if got.String() != want {
					t.Fatalf("reconstructed %s differs from inserted text: got %d bytes, want %d", lobCase.name, got.Len(), len(want))
				}
				if text, err := lobCase.value.ReadStringContext(ctx, chunkUnits); text != "" || err != io.EOF {
					t.Fatalf("read after complete LOB: got %d bytes, err=%v, want empty string and EOF", len(text), err)
				}
			})
		}
	}
}

// -----------------------------------------------------------------------------
// Configured prefetch sizes
// -----------------------------------------------------------------------------

// TestDriver_LOBPrefetchZeroAndOne
// What it does: Executes a prepared SELECT returning a BLOB, a CLOB, an NCLOB
// and a trailing scalar with LOB prefetch counts of zero and one.
// Expectation: Typed reads after Rows.Close and materialized scans on
// re-execution return the complete LOB values and preserve the trailing scalar.
// Notes:
//   - Zero requests metadata-only prefetch.
//   - One requests one byte for a BLOB or one UTF-16 code unit for a CLOB or NCLOB.
func TestDriver_LOBPrefetchZeroAndOne(t *testing.T) {
	t.Parallel()
	wantBlob := []byte{0, 1, 127, 255}
	const wantClob = "Aé中🙂"
	const wantNClob = "N🌏"
	const wantTail = "tail"

	for _, prefetchSize := range []int{0, 1} {
		t.Run(fmt.Sprintf("prefetch=%d", prefetchSize), func(t *testing.T) {
			ctx := t.Context()
			db := openLOBFunctionalDBWithPrefetch(t, prefetchSize)
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			stmt, err := conn.PrepareContext(ctx, `SELECT TO_BLOB(HEXTORAW('00017FFF')),
				TO_CLOB('Aé中🙂'), TO_NCLOB('N🌏'), 'tail' FROM dual`)
			if err != nil {
				t.Fatal(err)
			}
			defer stmt.Close()

			// QueryRow closes the rows before the first locator read.
			blob, clob, nclob := lob.NewBlob(conn), lob.NewClob(conn), lob.NewNClob(conn)
			defer blob.Close()
			defer clob.Close()
			defer nclob.Close()
			var tail string
			if err := stmt.QueryRowContext(ctx).Scan(blob, clob, nclob, &tail); err != nil {
				t.Fatalf("scan typed LOBs: %v", err)
			}
			if tail != wantTail {
				t.Fatalf("trailing scalar = %q, want %q", tail, wantTail)
			}
			if got, err := blob.ReadAllContext(ctx); err != nil || !bytes.Equal(got, wantBlob) {
				t.Fatalf("BLOB = (%x, %v), want %x", got, err, wantBlob)
			}
			if got, err := clob.ReadAllContext(ctx); err != nil || got != wantClob {
				t.Fatalf("CLOB = (%q, %v), want %q", got, err, wantClob)
			}
			if got, err := nclob.ReadAllContext(ctx); err != nil || got != wantNClob {
				t.Fatalf("NCLOB = (%q, %v), want %q", got, err, wantNClob)
			}

			// Re-execute with cached column descriptors and materialize during Scan.
			var materializedBlob lob.Bytes
			var materializedClob, materializedNClob lob.Text
			tail = ""
			if err := stmt.QueryRowContext(ctx).Scan(&materializedBlob, &materializedClob, &materializedNClob, &tail); err != nil {
				t.Fatalf("materialize LOBs: %v", err)
			}
			if !bytes.Equal(materializedBlob, wantBlob) {
				t.Errorf("BLOB on second execution = %x, want %x", materializedBlob, wantBlob)
			}
			if materializedClob != wantClob {
				t.Errorf("CLOB on second execution = %q, want %q", materializedClob, wantClob)
			}
			if materializedNClob != wantNClob {
				t.Errorf("NCLOB on second execution = %q, want %q", materializedNClob, wantNClob)
			}
			if tail != wantTail {
				t.Errorf("trailing scalar on second execution = %q, want %q", tail, wantTail)
			}
		})
	}
}

// TestDriver_LOBPrefetchBoundaryBelowDefault
// What it does: Inserts a BLOB and updates a CLOB using temporary locators with the prefetch
// count set to 32,768.
// Expectation: Materialized scans and typed reads after Rows.Close both reproduce the complete
// stored values.
// Notes:
//   - The BLOB contains 96 KiB. The CLOB has 96 KiB of ASCII followed by multibyte text.
//   - Prefetch counts bytes for the BLOB and UTF-16 code units for the CLOB.
func TestDriver_LOBPrefetchBoundaryBelowDefault(t *testing.T) {
	t.Parallel()
	runDriverLOBPrefetchBoundaryTest(t, 32*1024)
}

// TestDriver_LOBPrefetchBoundaryAboveDefault
// What it does: Reads a BLOB and CLOB with a prefetch count of 41,943,040, above the default.
// Expectation: Both materialized scans and typed reads after Rows.Close return the full values,
// including the data beyond prefetch.
// Notes:
//   - The BLOB exceeds its 40 MiB prefetch by 64 KiB. The CLOB has a 40 MiB + 64 KiB ASCII
//     prefix followed by multibyte text.
//   - Temporary locators supply the BLOB for INSERT and the CLOB for UPDATE.
func TestDriver_LOBPrefetchBoundaryAboveDefault(t *testing.T) {
	runDriverLOBPrefetchBoundaryTest(t, 40*1024*1024)
}

// checkBlobPrefetch verifies that the first read returns exactly the prefetched
// prefix. One extra byte of buffer space makes an oversized prefetch observable.
func checkBlobPrefetch(ctx context.Context, blob *lob.Blob, buffer, wantPrefix []byte) error {
	buffer = buffer[:len(wantPrefix)+1]
	// The reused materialized buffer may already contain the expected bytes.
	clear(buffer)
	n, err := blob.ReadContext(ctx, buffer)
	if err != nil || n != len(wantPrefix) {
		return fmt.Errorf("first read = (%d, %v), want (%d, nil)", n, err, len(wantPrefix))
	}
	if !bytes.Equal(buffer[:n], wantPrefix) {
		return errors.New("prefetched bytes differ from the inserted prefix")
	}
	return nil
}

// runDriverLOBPrefetchBoundaryTest exercises materialized and locator reads
// for BLOB and CLOB values larger than prefetchSize.
//
// Steps:
//   - Open a database with prefetchSize and create a table with BLOB and CLOB columns.
//   - Write a BLOB of prefetchSize + 64 KiB and a CLOB with that many ASCII
//     characters plus a multibyte suffix into temporary LOBs, then bind them.
//   - Scan into lob.Bytes and lob.Text and compare with the inserted values.
//   - Query on a dedicated connection into lob.Blob and lob.Clob, close Rows,
//     then compare ReadContext output with the expected values.
func runDriverLOBPrefetchBoundaryTest(t *testing.T, prefetchSize int) {
	t.Helper()
	db := openLOBFunctionalDBWithPrefetch(t, prefetchSize)
	ctx := context.Background()
	table := createObjectName("lob_prefetch")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin": "BLOB", "txt": "CLOB",
	}); err != nil {
		t.Fatalf("create boundary table: %v", err)
	}
	deferTableCleanup(t, db, table)

	blobWant := functionalLOBBytes(prefetchSize + 64*1024)
	clobWant := functionalLOBText(prefetchSize + 64*1024)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated LOB connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Case 1: Store values larger than prefetch through streamed temporary LOBs.
	temporaryBlob := writeTemporaryBlob(t, ctx, conn, blobWant)
	temporaryClob := writeTemporaryClob(t, ctx, conn, clobWant)
	insertBlob := fmt.Sprintf("INSERT INTO %s (id, bin) VALUES (:1, :2)", table)
	if _, err := conn.ExecContext(ctx, insertBlob, int64(1), temporaryBlob); err != nil {
		t.Fatalf("insert boundary BLOB: %v", err)
	}
	updateClob := fmt.Sprintf("UPDATE %s SET txt = :1 WHERE id = :2", table)
	if _, err := conn.ExecContext(ctx, updateClob, temporaryClob, int64(1)); err != nil {
		t.Fatalf("update boundary CLOB: %v", err)
	}
	if err := temporaryBlob.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary BLOB: %v", err)
	}
	if err := temporaryClob.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary CLOB: %v", err)
	}

	// Case 2: Verify materialized scans return the complete values.
	var materializedBlob lob.Bytes
	var materializedClob lob.Text
	query := fmt.Sprintf("SELECT bin, txt FROM %s WHERE id = :1", table)
	if err := conn.QueryRowContext(ctx, query, int64(1)).Scan(&materializedBlob, &materializedClob); err != nil {
		t.Fatalf("materialize boundary LOBs: %v", err)
	}
	if !bytes.Equal(materializedBlob, blobWant) || string(materializedClob) != clobWant {
		t.Fatal("materialized boundary LOB values did not match the inserted payloads")
	}

	// Case 3: Fetch typed locators and close Rows before reading their contents.
	blob := lob.NewBlob(conn)
	clob := lob.NewClob(conn)
	t.Cleanup(func() { _ = blob.Close() })
	t.Cleanup(func() { _ = clob.Close() })

	rows, err := conn.QueryContext(ctx, query, int64(1))
	if err != nil {
		t.Fatalf("query boundary LOBs for streaming: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("boundary query returned no row: %v", rows.Err())
	}
	if err := rows.Scan(blob, clob); err != nil {
		t.Fatalf("scan typed boundary LOBs: %v", err)
	}
	if rows.Next() {
		t.Fatal("boundary query returned more than one row")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate boundary rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close boundary rows: %v", err)
	}

	if !blob.Valid() {
		t.Fatal("expected a valid BLOB locator after Rows.Close")
	}
	if !clob.Valid() {
		t.Fatal("expected a valid CLOB locator after Rows.Close")
	}

	// Case 4: Reuse the materialized BLOB buffer to check the prefetch boundary.
	if err := checkBlobPrefetch(ctx, blob, materializedBlob, blobWant[:prefetchSize]); err != nil {
		t.Fatalf("BLOB prefetch: %v", err)
	}
	if err := compareTypedLOBContents(ctx, blob.ReadContext, bytes.NewReader(blobWant[prefetchSize:])); err != nil {
		t.Fatalf("read BLOB after prefetch: %v", err)
	}
	if err := compareTypedLOBContents(ctx, clob.ReadContext, strings.NewReader(clobWant)); err != nil {
		t.Fatalf("read CLOB: %v", err)
	}
}

// -----------------------------------------------------------------------------
// Multiple LOB columns
// -----------------------------------------------------------------------------

// TestDriver_LOBMultipleColumnsLowPrefetch
// What it does: Inserts two BLOBs, two CLOBs and two NCLOBs into one row, then scans all six
// typed locators with a prefetch count of 32,768.
// Expectation: After Rows.Close, each locator returns the full contents of its own column.
// Notes:
//   - The six distinct payloads each extend beyond prefetch by at least 65,536 bytes for binary
//     data or 65,536 UTF-16 code units for text.
func TestDriver_LOBMultipleColumnsLowPrefetch(t *testing.T) {
	t.Parallel()
	runDriverLOBMultipleColumnsTest(t, 32*1024)
}

// TestDriver_LOBMultipleColumnsConfiguredPrefetch
// What it does: Scans two BLOBs, two CLOBs and two NCLOBs from a single row with prefetch set
// to 8,388,608 bytes or UTF-16 code units per column.
// Expectation: After Rows.Close, each locator reads its own prefetched data and the correct
// remainder from Oracle.
// Notes:
//   - Each column holds a distinct value larger than the configured prefetch count. The test
//     compares each stream with its original payload.
func TestDriver_LOBMultipleColumnsConfiguredPrefetch(t *testing.T) {
	runDriverLOBMultipleColumnsTest(t, 8*1024*1024)
}

// runDriverLOBMultipleColumnsTest checks that multiple locators of each LOB
// kind remain independent when one row is fetched with prefetchSize.
//
// Steps:
//   - Create a row with two BLOB, two CLOB, and two NCLOB columns.
//   - Build distinct payloads larger than prefetchSize, stream each into a
//     temporary LOB, and bind the six LOB objects in one INSERT.
//   - Keep each column's bind value, scan destination, reader, and expected
//     payload together in one test case.
//   - Scan all six columns into typed LOB values and close Rows.
//   - Read each locator with ReadContext and compare it with its matching payload.
func runDriverLOBMultipleColumnsTest(t *testing.T, prefetchSize int) {
	t.Helper()
	db := openLOBFunctionalDBWithPrefetch(t, prefetchSize)
	ctx := context.Background()
	table := createObjectName("lob_multi")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "bin_one": "BLOB", "bin_two": "BLOB",
		"txt_one": "CLOB", "txt_two": "CLOB", "ntxt_one": "NCLOB", "ntxt_two": "NCLOB",
	}); err != nil {
		t.Fatalf("create multiple-LOB table: %v", err)
	}
	deferTableCleanup(t, db, table)

	// Case 1: Build distinct payloads that extend beyond the configured prefetch.
	blobOne := functionalLOBBytes(prefetchSize + 64*1024)
	blobTwo := functionalLOBBytes(prefetchSize + 64*1024 + 17)
	clobOne := functionalLOBText(prefetchSize + 64*1024)
	clobTwo := "second CLOB: " + functionalLOBText(prefetchSize+64*1024)
	nclobOne := "first NCLOB: " + functionalLOBText(prefetchSize+64*1024)
	nclobTwo := "second NCLOB: " + functionalLOBText(prefetchSize+64*1024+19)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated LOB connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Keep case order aligned with the INSERT and SELECT column order below.
	blobOneValue, blobTwoValue := lob.NewBlob(conn), lob.NewBlob(conn)
	testCases := []struct {
		name      string
		bindValue interface {
			FreeContext(context.Context) error
		}
		destination interface {
			sql.Scanner
			io.Closer
			ReadContext(context.Context, []byte) (int, error)
		}
		remaining io.Reader
	}{
		{
			name:        "BLOB one",
			bindValue:   writeTemporaryBlob(t, ctx, conn, blobOne),
			destination: blobOneValue,
			remaining:   bytes.NewReader(blobOne[prefetchSize:]),
		},
		{
			name:        "BLOB two",
			bindValue:   writeTemporaryBlob(t, ctx, conn, blobTwo),
			destination: blobTwoValue,
			remaining:   bytes.NewReader(blobTwo[prefetchSize:]),
		},
		{
			name:        "CLOB one",
			bindValue:   writeTemporaryClob(t, ctx, conn, clobOne),
			destination: lob.NewClob(conn),
			remaining:   strings.NewReader(clobOne),
		},
		{
			name:        "CLOB two",
			bindValue:   writeTemporaryClob(t, ctx, conn, clobTwo),
			destination: lob.NewClob(conn),
			remaining:   strings.NewReader(clobTwo),
		},
		{
			name:        "NCLOB one",
			bindValue:   writeTemporaryNClob(t, ctx, conn, nclobOne),
			destination: lob.NewNClob(conn),
			remaining:   strings.NewReader(nclobOne),
		},
		{
			name:        "NCLOB two",
			bindValue:   writeTemporaryNClob(t, ctx, conn, nclobTwo),
			destination: lob.NewNClob(conn),
			remaining:   strings.NewReader(nclobTwo),
		},
	}

	// Case 2: Insert all six caller-created temporary LOB objects together.
	insert := fmt.Sprintf(
		"INSERT INTO %s (id, bin_one, bin_two, txt_one, txt_two, ntxt_one, ntxt_two) "+
			"VALUES (:1, :2, :3, :4, :5, :6, :7)",
		table,
	)
	bindValues := []any{int64(1)}
	for _, testCase := range testCases {
		bindValues = append(bindValues, testCase.bindValue)
	}
	if _, err := conn.ExecContext(ctx, insert, bindValues...); err != nil {
		t.Fatalf("insert multiple LOBs: %v", err)
	}
	for _, testCase := range testCases {
		if err := testCase.bindValue.FreeContext(ctx); err != nil {
			t.Fatalf("free temporary %s: %v", testCase.name, err)
		}
	}

	// Case 3: Scan all six locators on one dedicated connection and close Rows.
	destinations := make([]any, 0, len(testCases))
	for _, testCase := range testCases {
		destinations = append(destinations, testCase.destination)
		t.Cleanup(func() { _ = testCase.destination.Close() })
	}
	query := fmt.Sprintf(
		"SELECT bin_one, bin_two, txt_one, txt_two, ntxt_one, ntxt_two FROM %s WHERE id = :1",
		table,
	)
	rows, err := conn.QueryContext(ctx, query, int64(1))
	if err != nil {
		t.Fatalf("query multiple LOBs: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("multiple-LOB query returned no row: %v", rows.Err())
	}
	if err := rows.Scan(destinations...); err != nil {
		t.Fatalf("scan multiple typed LOBs: %v", err)
	}
	if rows.Next() {
		t.Fatal("multiple-LOB query returned more than one row")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate multiple-LOB rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close multiple-LOB rows: %v", err)
	}

	// Case 4: Check both BLOB prefixes, then compare the remaining data in each column.
	buffer := make([]byte, prefetchSize+1)
	if err := checkBlobPrefetch(ctx, blobOneValue, buffer, blobOne[:prefetchSize]); err != nil {
		t.Fatalf("BLOB one prefetch: %v", err)
	}
	if err := checkBlobPrefetch(ctx, blobTwoValue, buffer, blobTwo[:prefetchSize]); err != nil {
		t.Fatalf("BLOB two prefetch: %v", err)
	}
	for _, testCase := range testCases {
		if err := compareTypedLOBContents(ctx, testCase.destination.ReadContext, testCase.remaining); err != nil {
			t.Fatalf("read %s: %v", testCase.name, err)
		}
	}
}

// -----------------------------------------------------------------------------
// Implicit results
// -----------------------------------------------------------------------------

// TestDriver_ImplicitLOBResults
// What it does: Returns three implicit cursors from PL/SQL and advances through them with
// NextResultSet.
// Expectation: ColumnTypes reports CLOB, NCLOB and BLOB in order. Each scan returns the
// complete value for that result set.
// Notes:
//   - The prefetch count is two. Both text values and the four-byte BLOB require data beyond
//     the prefetched prefix.
//   - The text results share a lob.Text destination. The binary result uses lob.Bytes.
func TestDriver_ImplicitLOBResults(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 2)
	rows, err := db.QueryContext(t.Context(), `
DECLARE
  c SYS_REFCURSOR;
BEGIN
  OPEN c FOR SELECT TO_CLOB('alpha') FROM dual;
  DBMS_SQL.RETURN_RESULT(c);
  OPEN c FOR SELECT TO_NCLOB('bravo') FROM dual;
  DBMS_SQL.RETURN_RESULT(c);
  OPEN c FOR SELECT TO_BLOB(HEXTORAW('01020304')) FROM dual;
  DBMS_SQL.RETURN_RESULT(c);
END;`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var text lob.Text
	var data lob.Bytes
	for i, test := range []struct {
		kind string
		dest any
		want string
	}{
		{"CLOB", &text, "alpha"},
		{"NCLOB", &text, "bravo"},
		{"BLOB", &data, "\x01\x02\x03\x04"},
	} {
		if i > 0 && !rows.NextResultSet() {
			t.Fatalf("missing %s result set: %v", test.kind, rows.Err())
		}
		columns, err := rows.ColumnTypes()
		if err != nil || len(columns) != 1 {
			t.Fatalf("%s column metadata: %v, %v", test.kind, columns, err)
		}
		if got := columns[0].DatabaseTypeName(); got != test.kind {
			t.Fatalf("result %d type = %s, want %s", i, got, test.kind)
		}
		if !rows.Next() {
			t.Fatalf("missing %s row: %v", test.kind, rows.Err())
		}
		if err := rows.Scan(test.dest); err != nil {
			t.Fatalf("scan %s: %v", test.kind, err)
		}
		got := string(text)
		if test.dest == &data {
			got = string(data)
		}
		if got != test.want {
			t.Fatalf("%s value = %q, want %q", test.kind, got, test.want)
		}
		if rows.Next() {
			t.Fatalf("unexpected additional row in %s result set", test.kind)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate %s result set: %v", test.kind, err)
		}
	}
	if rows.NextResultSet() {
		t.Fatal("unexpected additional result set")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate implicit result sets: %v", err)
	}
}
