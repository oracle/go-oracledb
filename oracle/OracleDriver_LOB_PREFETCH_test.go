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

// TestDriver_TypedLOBStreamingPastPrefetch verifies ReadContext continues from
// each LOB locator after the prefetched prefix is exhausted.
//
// Setup and APIs:
//   - Set the LOB prefetch size to 8 bytes.
//   - Insert values with ordinary []byte and string bind arguments.
//   - Scan into the public Blob, Clob, and NClob types, close Rows, then read
//     each value with ReadContext.
//
// Cases:
//   - 120 KiB BLOB payload containing zero and high-bit bytes.
//   - 28 KiB UTF-8 CLOB and 56 KiB UTF-8 NCLOB payloads containing multibyte
//     and supplementary characters.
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

	// Case 2: Read each typed LOB after Rows.Close; the 8-byte prefetch is only
	// a prefix, so the remaining data must be fetched from its locator.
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

// TestDriver_BoundLOBInvalidatesOnPoolReturn verifies that locators from a
// previous checkout cannot be read or bound when Oracle reuses the session.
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
	temporary, err := lob.CreateTemporaryBlob(ctx, conn)
	if err != nil {
		t.Fatalf("create temporary BLOB: %v", err)
	}
	defer temporary.Close()
	if n, err := temporary.WriteContext(ctx, want); err != nil || n != len(want) {
		t.Fatalf("write temporary BLOB = (%d, %v), want (%d, nil)", n, err, len(want))
	}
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

// TestDriver_ValueLOB checks materialized and typed LOB_VALUE results.
// Eight UTF-16 units split the emoji. A larger prefetch fits the complete
// BLOB and NCLOB, while the CLOB still needs additional locator reads.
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
				if err := compareTypedLOBContents(t, ctx, result.value.ReadContext, result.want); err != nil {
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

// TestDriver_ValueLOBBind uses a small prefetch to get non-quasi locators.
// The same bind must return the complete value while its source is open
// and surface Oracle's expiration error after the source cursor closes.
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

// TestDriver_SharedTemporaryLOB binds the same BLOB twice. After the result
// closes, release the source and first result and force a round trip before
// reading the second result beyond its prefetched prefix.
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

// TestDriver_TemporaryLOBsFreedAtPoolReturn observes server resources from a
// separate session before the LOB-owning session is checked out again.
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
	checkCount(baseline)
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

// TestDriver_LobTextPrefetchBytes checks that one prefetched UTF-16 unit
// gives a typed CLOB or NCLOB both UTF-8 bytes of é. The first read has
// room for the entire value. The next read must start at the first emoji.
func TestDriver_LobTextPrefetchBytes(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 1)
	ctx := context.Background()
	table := createObjectName("lob_prefetch_emoji")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	// é = U+00E9 = UTF-16 [00E9], UTF-8 [C3 A9].
	const wantPrefix = "é"
	const text = wantPrefix + "🙂🌍"
	insert := fmt.Sprintf("INSERT INTO %s (id, txt, ntxt) VALUES (:1, :2, :3)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), text, text); err != nil {
		t.Fatalf("insert text LOBs: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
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

// TestDriver_LobTextSurrogatePrefetchBoundary verifies that typed CLOB and NCLOB
// reads reuse a 16 KiB ASCII prefix when prefetch ends on the high surrogate
// of the following emoji. The full value fits in one locator refill, so a
// first ReadStringContext that returns only the ASCII prefix confirms that
// adoption kept the prefetch. ReadAllContext must then return both emoji by
// reading from the first emoji's high surrogate.
func TestDriver_LobTextSurrogatePrefetchBoundary(t *testing.T) {
	t.Parallel()
	const prefixUnits = internallob.DefaultCharacterLobChunkChars / 2
	db := openLOBFunctionalDBWithPrefetch(t, prefixUnits+1)
	ctx := context.Background()
	table := createObjectName("lob_surrogate_prefetch")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	// 🙂 = UTF-16 [D83D DE42] and UTF-8 [F0 9F 99 82].
	// 🌍 = UTF-16 [D83C DF0D] and UTF-8 [F0 9F 8C 8D].
	wantPrefix := strings.Repeat("A", prefixUnits)
	const wantSuffix = "🙂🌍"
	want := wantPrefix + wantSuffix
	insert := fmt.Sprintf("INSERT INTO %s (id, txt, ntxt) VALUES (:1, :2, :3)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), want, want); err != nil {
		t.Fatalf("insert text LOBs: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	clob := lob.NewClob(conn)
	nclob := lob.NewNClob(conn)
	t.Cleanup(func() { _ = clob.Close() })
	t.Cleanup(func() { _ = nclob.Close() })
	query := fmt.Sprintf("SELECT txt, ntxt FROM %s WHERE id = :1", table)
	rows, err := conn.QueryContext(ctx, query, int64(1))
	if err != nil {
		t.Fatalf("query text LOBs: %v", err)
	}
	if !rows.Next() {
		_ = rows.Close()
		t.Fatalf("query returned no row: %v", rows.Err())
	}
	if err := rows.Scan(clob, nclob); err != nil {
		_ = rows.Close()
		t.Fatalf("scan text LOBs: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close source rows: %v", err)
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

// TestDriver_LobWriteBeforeReadingSplitPrefetch verifies the initial write
// position for a persistent CLOB and NCLOB. Each value starts with 16 KiB of
// ASCII and ends with two emoji. Prefetch includes the first emoji's high
// surrogate. Each case locks the row with SELECT FOR UPDATE in a transaction
// and calls WriteStringContext before reading the typed LOB. Writing XY must
// replace just the first two ASCII characters. A subsequent read on the same
// handle must continue after XY, and a fresh scan must return the full update.
// Each transaction rolls back so both cases start with the original values.
func TestDriver_LobWriteBeforeReadingSplitPrefetch(t *testing.T) {
	t.Parallel()
	const prefixUnits = internallob.DefaultCharacterLobChunkChars / 2
	db := openLOBFunctionalDBWithPrefetch(t, prefixUnits+1)
	ctx := context.Background()
	table := createObjectName("lob_write_split_prefetch")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	prefix := strings.Repeat("A", prefixUnits)
	const suffix = "🙂🌍"
	original := prefix + suffix
	insert := fmt.Sprintf("INSERT INTO %s (id, txt, ntxt) VALUES (:1, :2, :3)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), original, original); err != nil {
		t.Fatalf("insert text LOBs: %v", err)
	}

	const replacement = "XY"
	wantRemainder := prefix[len(replacement):] + suffix
	want := replacement + wantRemainder
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	defer conn.Close()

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

// TestDriver_LobWriteAtReadCursor verifies that a write to a locked persistent
// LOB uses the caller's read position. With one unit prefetched, writing before
// a read starts at the first byte or code point. After a partial read, the write
// replaces the next byte or code point even if the driver fetched more data.
// Text cases also verify that a split emoji blocks ReadAll, Write, and Trim
// until byte reads finish the emoji. Each case rolls back its transaction.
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
		t.Run(test.name, func(t *testing.T) {
			for _, step := range []struct {
				name   string
				prefix string
			}{
				{name: "BeforeRead"},
				{name: "AfterPartialRead", prefix: test.prefix},
			} {
				t.Run(step.name, func(t *testing.T) {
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
		})
	}
}

// TestDriver_LobStreamingReadSurrogateChunkBoundary verifies byte reads from
// a typed CLOB or NCLOB when an Oracle locator response ends in a high
// surrogate and the decoded payload reaches the caller's buffer boundary.
//
// Setup:
//   - Store 32,768 ASCII A characters followed by 🙂. Configure a one-byte
//     prefetch and verify that the first Read returns only the prefetched A.
//   - The first locator request starts at UTF-16 unit 2 and requests 32,768
//     units, ending on D83D. The executor fetches DE42 and decodes the pair
//     to F0 9F 99 82. The decoded refill has 32,771 UTF-8 bytes.
//   - Scan a fresh locator on the same connection for each LOB type and
//     buffer size, then read it after the query result closes.
//
// Cases:
//   - A 32,768-byte buffer returns 32,767 A bytes and F0 in one Read. The
//     next Read drains the three pending bytes 9F 99 82.
//   - A 32,771-byte buffer returns the entire decoded refill in one Read,
//     including all four bytes of 🙂.
//
// Both cases include the one-byte prefetched "A" in the reconstructed value,
// which must exactly match the inserted CLOB or NCLOB text.
func TestDriver_LobStreamingReadSurrogateChunkBoundary(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 1)
	ctx := context.Background()
	table := createObjectName("lob_stream_surrogate_chunk")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	const chunkUnits = internallob.DefaultCharacterLobChunkChars
	const emoji = "🙂"
	prefix := strings.Repeat("A", chunkUnits)
	want := prefix + emoji
	insert := fmt.Sprintf("INSERT INTO %s (id, txt, ntxt) VALUES (:1, :2, :3)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), want, want); err != nil {
		t.Fatalf("insert text LOBs: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	defer conn.Close()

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
				t.Logf("prefetch Read: n=%d bytes=%v string=%q", n, buf[:n], string(buf[:n]))
				_, _ = got.Write(buf[:n])

				for index, wantRead := range readCase.wantReads {
					n, err = lobCase.value.Read(buf)
					// Limit diagnostics to the last code point's worth of bytes.
					tail := buf[max(0, n-utf8.UTFMax):n]
					if err != nil || string(buf[:n]) != wantRead {
						wantTail := wantRead[max(0, len(wantRead)-utf8.UTFMax):]
						t.Fatalf("Read %d after prefetch: got %d bytes ending in % X, err=%v, want %d bytes ending in % X",
							index+1, n, tail, err, len(wantRead), wantTail)
					}
					got.Write(buf[:n])
					t.Logf("Read %d after prefetch: n=%d final bytes=%v final string=%q", index+1, n, tail, tail)
				}
				if got.String() != want {
					t.Fatalf("streamed %s text mismatch: got %d bytes, want %d", lobCase.name, got.Len(), len(want))
				}
			})
		}
	}
}

// TestDriver_LobReadStringSurrogateChunkBoundary verifies that typed CLOB and
// NCLOB string reads preserve complete UTF-8 code points when the database's
// first locator response stops between the halves of a UTF-16 surrogate pair.
//
// Setup:
//   - Insert 32,768 ASCII A characters followed by 🙂 in both columns. The
//     one-byte prefetch returns the leading A as its own string chunk.
//   - The first locator refill therefore starts at UTF-16 unit 2. The last
//     unit requested is D83D. The executor fetches DE42 and decodes the pair
//     to F0 9F 99 82, for a total of 32,771 UTF-8 bytes after prefetch.
//   - Scan a fresh typed locator on a dedicated connection for each case so
//     ReadStringContext can read after the source rows are closed.
//
// Cases:
//   - A 32,768-byte limit returns 32,767 A bytes, then the full emoji on the
//     next call. The spare byte cannot fit an entire emoji.
//   - A 32,771-byte limit returns the complete decoded refill in one call.
//   - A three-byte limit returns io.ErrShortBuffer when the emoji is next.
//     Retrying with four bytes returns the same emoji intact.
//
// Every case checks the exact chunks, their UTF-8 validity and byte limits,
// the reconstructed LOB including prefetch, and an empty result at EOF.
func TestDriver_LobReadStringSurrogateChunkBoundary(t *testing.T) {
	t.Parallel()
	db := openLOBFunctionalDBWithPrefetch(t, 1)
	ctx := context.Background()
	table := createObjectName("lob_string_surrogate_chunk")
	if err := createTable(ctx, db, table, map[string]string{
		"id": "NUMBER PRIMARY KEY", "txt": "CLOB", "ntxt": "NCLOB",
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	deferTableCleanup(t, db, table)

	const chunkUnits = internallob.DefaultCharacterLobChunkChars
	const emoji = "🙂"
	prefix := strings.Repeat("A", chunkUnits)
	want := prefix + emoji
	insert := fmt.Sprintf("INSERT INTO %s (id, txt, ntxt) VALUES (:1, :2, :3)", table)
	if _, err := db.ExecContext(ctx, insert, int64(1), want, want); err != nil {
		t.Fatalf("insert text LOBs: %v", err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("get dedicated connection: %v", err)
	}
	defer conn.Close()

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

// TestDriver_LOBPrefetchBoundaryBelowDefault verifies materialized and typed
// streaming reads with a 32 KiB LOB prefetch setting.
//
// Setup and APIs:
//   - Write BLOB and CLOB values that extend at least 64 KiB beyond prefetch
//     into temporary LOBs, then bind the LOB objects in INSERT and UPDATE.
//   - Compare materialized scans with typed Blob and Clob ReadContext results.
//
// Cases:
//   - 96 KiB BLOB with a 32 KiB prefetch.
//   - CLOB with a 96 KiB ASCII prefix, a multibyte suffix, and a 32 KiB prefetch.
func TestDriver_LOBPrefetchBoundaryBelowDefault(t *testing.T) {
	runDriverLOBPrefetchBoundaryTest(t, 32*1024)
}

// TestDriver_LOBPrefetchBoundaryAboveDefault verifies the same read paths with
// a 40 MiB prefetch setting, above the driver's default.
//
// Setup and APIs:
//   - Write BLOB and CLOB values that extend at least 64 KiB beyond prefetch
//     into temporary LOBs, then bind the LOB objects in INSERT and UPDATE.
//   - Compare materialized scans with typed Blob and Clob ReadContext results.
//
// Cases:
//   - 40 MiB + 64 KiB BLOB with a 40 MiB prefetch.
//   - CLOB with a 40 MiB + 64 KiB ASCII prefix, a multibyte suffix, and a
//     40 MiB prefetch.
func TestDriver_LOBPrefetchBoundaryAboveDefault(t *testing.T) {
	runDriverLOBPrefetchBoundaryTest(t, 40*1024*1024)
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
	temporaryBlob := writeTemporaryBlob(t, ctx, conn, blobWant)
	temporaryClob := writeTemporaryClob(t, ctx, conn, clobWant)
	// Case 1: Store values larger than prefetch through streamed temporary LOBs.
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

	blob := lob.NewBlob(conn)
	clob := lob.NewClob(conn)
	t.Cleanup(func() {
		if blob.Valid() {
			if err := blob.FreeContext(ctx); err != nil {
				t.Errorf("free query BLOB: %v", err)
			}
		}
	})
	t.Cleanup(func() {
		if clob.Valid() {
			if err := clob.FreeContext(ctx); err != nil {
				t.Errorf("free query CLOB: %v", err)
			}
		}
	})

	// Case 3: Fetch typed locators and close Rows before reading their contents.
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
	// Case 4: Compare each locator stream with its full payload.
	readCases := []struct {
		name     string
		read     func(context.Context, []byte) (int, error)
		expected io.Reader
	}{
		{"BLOB", blob.ReadContext, bytes.NewReader(blobWant)},
		{"CLOB", clob.ReadContext, strings.NewReader(clobWant)},
	}
	for _, testCase := range readCases {
		if err := compareTypedLOBContents(t, ctx, testCase.read, testCase.expected); err != nil {
			t.Fatalf("read %s: %v", testCase.name, err)
		}
	}
}

// TestDriver_LOBMultipleColumnsLowPrefetch verifies six independent typed
// LOB locators with a 32 KiB prefetch setting.
//
// Setup and APIs:
//   - Stream two values each into temporary BLOB, CLOB, and NCLOB objects and
//     insert all six LOB objects in one statement.
//   - Scan into the public typed LOB values, close Rows, and read with ReadContext.
//
// Cases:
//   - Two BLOBs, two CLOBs, and two NCLOBs each exceed the 32 KiB prefetch by
//     at least 64 KiB.
//   - Each locator returns only its own column's value after Rows.Close.
func TestDriver_LOBMultipleColumnsLowPrefetch(t *testing.T) {
	runDriverLOBMultipleColumnsTest(t, 32*1024)
}

// TestDriver_LOBMultipleColumnsConfiguredPrefetch verifies six independent
// typed LOB locators with an 8 MiB prefetch setting.
//
// Setup and APIs:
//   - Stream two values each into temporary BLOB, CLOB, and NCLOB objects and
//     insert all six LOB objects in one statement.
//   - Scan into the public typed LOB values, close Rows, and read with ReadContext.
//
// Cases:
//   - Two BLOBs, two CLOBs, and two NCLOBs each exceed the 8 MiB prefetch by
//     at least 64 KiB.
//   - Each locator returns only its own column's value after Rows.Close.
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
	temporaryBlobOne := writeTemporaryBlob(t, ctx, conn, blobOne)
	temporaryBlobTwo := writeTemporaryBlob(t, ctx, conn, blobTwo)
	temporaryClobOne := writeTemporaryClob(t, ctx, conn, clobOne)
	temporaryClobTwo := writeTemporaryClob(t, ctx, conn, clobTwo)
	temporaryNclobOne := writeTemporaryNClob(t, ctx, conn, nclobOne)
	temporaryNclobTwo := writeTemporaryNClob(t, ctx, conn, nclobTwo)
	blobOneValue, blobTwoValue := lob.NewBlob(conn), lob.NewBlob(conn)
	clobOneValue, clobTwoValue := lob.NewClob(conn), lob.NewClob(conn)
	nclobOneValue, nclobTwoValue := lob.NewNClob(conn), lob.NewNClob(conn)
	// Keep case order aligned with the INSERT and SELECT column order below.
	testCases := []struct {
		name        string
		bindValue   any
		destination any
		read        func(context.Context, []byte) (int, error)
		expected    io.Reader
	}{
		{
			name: "BLOB one", bindValue: temporaryBlobOne, destination: blobOneValue,
			read: blobOneValue.ReadContext, expected: bytes.NewReader(blobOne),
		},
		{
			name: "BLOB two", bindValue: temporaryBlobTwo, destination: blobTwoValue,
			read: blobTwoValue.ReadContext, expected: bytes.NewReader(blobTwo),
		},
		{
			name: "CLOB one", bindValue: temporaryClobOne, destination: clobOneValue,
			read: clobOneValue.ReadContext, expected: strings.NewReader(clobOne),
		},
		{
			name: "CLOB two", bindValue: temporaryClobTwo, destination: clobTwoValue,
			read: clobTwoValue.ReadContext, expected: strings.NewReader(clobTwo),
		},
		{
			name: "NCLOB one", bindValue: temporaryNclobOne, destination: nclobOneValue,
			read: nclobOneValue.ReadContext, expected: strings.NewReader(nclobOne),
		},
		{
			name: "NCLOB two", bindValue: temporaryNclobTwo, destination: nclobTwoValue,
			read: nclobTwoValue.ReadContext, expected: strings.NewReader(nclobTwo),
		},
	}
	insert := fmt.Sprintf(
		"INSERT INTO %s (id, bin_one, bin_two, txt_one, txt_two, ntxt_one, ntxt_two) "+
			"VALUES (:1, :2, :3, :4, :5, :6, :7)",
		table,
	)
	// Case 2: Insert all six caller-created temporary LOB objects together.
	bindValues := []any{int64(1)}
	for _, testCase := range testCases {
		bindValues = append(bindValues, testCase.bindValue)
	}
	if _, err := conn.ExecContext(ctx, insert, bindValues...); err != nil {
		t.Fatalf("insert multiple LOBs: %v", err)
	}
	if err := temporaryBlobOne.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary BLOB one: %v", err)
	}
	if err := temporaryBlobTwo.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary BLOB two: %v", err)
	}
	if err := temporaryClobOne.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary CLOB one: %v", err)
	}
	if err := temporaryClobTwo.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary CLOB two: %v", err)
	}
	if err := temporaryNclobOne.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary NCLOB one: %v", err)
	}
	if err := temporaryNclobTwo.FreeContext(ctx); err != nil {
		t.Fatalf("free temporary NCLOB two: %v", err)
	}
	t.Cleanup(func() { _ = blobOneValue.Close() })
	t.Cleanup(func() { _ = blobTwoValue.Close() })
	t.Cleanup(func() { _ = clobOneValue.Close() })
	t.Cleanup(func() { _ = clobTwoValue.Close() })
	t.Cleanup(func() { _ = nclobOneValue.Close() })
	t.Cleanup(func() { _ = nclobTwoValue.Close() })

	query := fmt.Sprintf(
		"SELECT bin_one, bin_two, txt_one, txt_two, ntxt_one, ntxt_two FROM %s WHERE id = :1",
		table,
	)
	// Case 3: Scan all six locators on one dedicated connection and close Rows.
	rows, err := conn.QueryContext(ctx, query, int64(1))
	if err != nil {
		t.Fatalf("query multiple LOBs: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("multiple-LOB query returned no row: %v", rows.Err())
	}
	destinations := make([]any, 0, len(testCases))
	for _, testCase := range testCases {
		destinations = append(destinations, testCase.destination)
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

	// Case 4: Read each locator and verify it matches its corresponding column.
	for _, testCase := range testCases {
		if err := compareTypedLOBContents(t, ctx, testCase.read, testCase.expected); err != nil {
			t.Fatalf("read %s: %v", testCase.name, err)
		}
	}
}

// TestDriver_ImplicitLOBResults checks the column metadata and value of each
// implicit cursor when the result exceeds the configured LOB prefetch count.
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
	}
}
