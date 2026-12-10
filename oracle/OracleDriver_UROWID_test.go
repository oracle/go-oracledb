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
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// Set urowid.directory in the selected test JSON profile to an existing Oracle
// DIRECTORY with READ/WRITE grants and UTL_FILE access. The tests write their
// own CSVs on the server and remove them after dropping the external tables.
//
//	go test -count=1 -v ./oracle -run '^TestCategoryExecutor$/^TestDriver_UROWID_' \
//	  -args -test.category=functional -driver.config.filename=/path/to/config.json \
//	  -driver.config.name=urowid_local
const urowidBaseCSV = "1,alpha\n2,beta\n3,gamma\n4,delta\n"

// The stream fixture includes IDs up to 257, so its CSV ID field needs three digits.
const urowidAccessParameters = `
	ACCESS PARAMETERS (
		RECORDS DELIMITED BY NEWLINE
		NOLOGFILE NOBADFILE NODISCARDFILE
		FIELDS TERMINATED BY ','
		(id INTEGER EXTERNAL(3), payload CHAR(40))
	)`

var urowidDirectoryName = regexp.MustCompile(`^[A-Z][A-Z0-9_$#]{0,127}$`)

// TestDriver_UROWID_001_NativeFetchAndMetadata checks ROWID column metadata
// and compares native locators with Oracle's text conversion for four legacy
// rows and a complete 257-row extended result set.
func TestDriver_UROWID_001_NativeFetchAndMetadata(t *testing.T) {
	db, dir := openUROWIDTestDB(t)
	ctx := context.Background()
	extendedPayloads := make([]string, 257)
	for i := range extendedPayloads {
		extendedPayloads[i] = fmt.Sprintf("row-%03d", i+1)
	}
	for _, tc := range []struct {
		name     string
		extended bool
		kind     int
		payloads []string
	}{
		{"legacy", false, 4, []string{"alpha", "beta", "gamma", "delta"}},
		{"extended", true, 6, extendedPayloads},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var csv strings.Builder
			for i, payload := range tc.payloads {
				fmt.Fprintf(&csv, "%d,%s\n", i+1, payload)
			}
			table, err := createUROWIDExternalTable(t, db, dir, tc.name, csv.String(), tc.extended)
			if err != nil {
				t.Fatal(err)
			}
			urowidFixtureLength(t, db, table, 1, tc.kind)
			rows, err := db.QueryContext(ctx, "SELECT ROWID AS rid, CAST(ROWID AS VARCHAR2(4000)), id, payload FROM "+table+" ORDER BY id")
			if err != nil {
				t.Fatalf("query native UROWID projection: %v", err)
			}
			defer rows.Close()
			cols, err := rows.ColumnTypes()
			if err != nil {
				t.Fatalf("read UROWID column metadata: %v", err)
			}
			if len(cols) != 4 || cols[0].Name() != "RID" || cols[0].DatabaseTypeName() != "ROWID" {
				t.Fatal("expected four columns with RID reported as ROWID")
			}

			count := 0
			for rows.Next() {
				var id int
				var native, expected, payload string
				if err := rows.Scan(&native, &expected, &id, &payload); err != nil {
					t.Fatalf("scan result row %d: %v", count+1, err)
				}
				if count >= len(tc.payloads) || id != count+1 || payload != tc.payloads[count] {
					t.Fatalf("unexpected row %d with ID %d and payload %q", count+1, id, payload)
				}
				if native == "" || native != expected {
					t.Fatalf("row %d native UROWID differs from Oracle-converted text", id)
				}
				count++
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("read UROWID stream: %v", err)
			}
			if count != len(tc.payloads) {
				t.Fatalf("read %d rows, want %d", count, len(tc.payloads))
			}
		})
	}
}

// TestDriver_UROWID_002_BindBackAndPreparedReuse binds fetched locators as
// positional and named strings, checks prepared reuse with different locators,
// and verifies that a valid lookup succeeds after a malformed bind.
func TestDriver_UROWID_002_BindBackAndPreparedReuse(t *testing.T) {
	db, dir := openUROWIDTestDB(t)
	ctx := context.Background()
	table, err := createUROWIDExternalTable(t, db, dir, "bind", urowidBaseCSV, true)
	if err != nil {
		t.Fatal(err)
	}
	row2 := fetchUROWID(t, db, table, 2)
	row4 := fetchUROWID(t, db, table, 4)
	lookup := "SELECT id, payload FROM " + table + " WHERE ROWID = "

	t.Run("positional", func(t *testing.T) {
		checkUROWIDRow(t, db.QueryRowContext(ctx, lookup+":1", row2), 2, "beta")
	})
	t.Run("named", func(t *testing.T) {
		checkUROWIDRow(t, db.QueryRowContext(ctx, lookup+":rid", sql.Named("rid", row4)), 4, "delta")
	})
	t.Run("prepared_reuse", func(t *testing.T) {
		stmt, err := db.PrepareContext(ctx, lookup+":1")
		if err != nil {
			t.Fatalf("prepare UROWID lookup: %v", err)
		}
		defer stmt.Close()
		// Returning to row 2 detects a stale value from the preceding bind.
		checkUROWIDRow(t, stmt.QueryRowContext(ctx, row2), 2, "beta")
		checkUROWIDRow(t, stmt.QueryRowContext(ctx, row4), 4, "delta")
		checkUROWIDRow(t, stmt.QueryRowContext(ctx, row2), 2, "beta")
	})
	t.Run("malformed_then_valid", func(t *testing.T) {
		var id int
		var payload string
		err := db.QueryRowContext(ctx, lookup+":1", "#INVALID_UROWID#").Scan(&id, &payload)
		var sqlErr oracleErrors.SQLError
		if !errors.As(err, &sqlErr) || sqlErr.ErrorCode() != "ORA-01410" {
			t.Fatalf("malformed UROWID: want ORA-01410, got %v", err)
		}
		checkUROWIDRow(t, db.QueryRowContext(ctx, lookup+":1", row2), 2, "beta")
	})
}

// TestDriver_UROWID_003_StoredLocatorRoundTrip stores an external-table
// locator in a UROWID column, fetches it into Go, and uses it to find the
// original row.
func TestDriver_UROWID_003_StoredLocatorRoundTrip(t *testing.T) {
	db, dir := openUROWIDTestDB(t)
	ctx := context.Background()
	external, err := createUROWIDExternalTable(t, db, dir, "source", urowidBaseCSV, true)
	if err != nil {
		t.Fatal(err)
	}

	saved := createObjectName("saved_urowid")
	if err := createTable(ctx, db, saved, map[string]string{"rid": "UROWID"}); err != nil {
		t.Fatalf("create table for stored UROWID: %v", err)
	}
	t.Cleanup(func() {
		if err := dropTable(ctx, db, saved); err != nil {
			t.Errorf("drop stored UROWID table %s: %v", saved, err)
		}
	})
	// Commit the inserted value before fetching it through the connection pool.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin UROWID insert: %v", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO "+saved+" (rid) SELECT ROWID FROM "+external+" WHERE id = 2"); err != nil {
		t.Fatalf("store external UROWID: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit stored UROWID: %v", err)
	}

	var native, expected string
	err = db.QueryRowContext(ctx, "SELECT s.rid, CAST(e.ROWID AS VARCHAR2(4000)) FROM "+saved+" s CROSS JOIN "+external+" e WHERE e.id = 2").
		Scan(&native, &expected)
	if err != nil {
		t.Fatalf("fetch stored UROWID: %v", err)
	}
	if native == "" || native != expected {
		t.Fatal("stored UROWID differs from Oracle-converted source locator")
	}
	checkUROWIDRow(t, db.QueryRowContext(ctx, "SELECT id, payload FROM "+external+" WHERE ROWID = :1", native), 2, "beta")
}

// TestDriver_UROWID_004_PLSQLOutAndInOutBinds checks that PL/SQL returns the
// complete locator to a Go string through OUT and IN OUT binds, then binds
// that string back in a SQL lookup.
func TestDriver_UROWID_004_PLSQLOutAndInOutBinds(t *testing.T) {
	db, dir := openUROWIDTestDB(t)
	ctx := context.Background()
	table, err := createUROWIDExternalTable(t, db, dir, "plsql", urowidBaseCSV, true)
	if err != nil {
		t.Fatal(err)
	}
	var expected string
	if err := db.QueryRowContext(ctx, "SELECT CAST(ROWID AS VARCHAR2(4000)) FROM "+table+" WHERE id = 2").Scan(&expected); err != nil {
		t.Fatalf("read Oracle-converted UROWID for row 2: %v", err)
	}
	lookup := "SELECT id, payload FROM " + table + " WHERE ROWID = :1"

	t.Run("out", func(t *testing.T) {
		var rid string
		_, err := db.ExecContext(ctx, "BEGIN SELECT ROWID INTO :rid FROM "+table+" WHERE id = 2; END;",
			sql.Named("rid", sql.Out{Dest: &rid}))
		if err != nil {
			t.Fatalf("fetch UROWID through OUT bind: %v", err)
		}
		if rid == "" || rid != expected {
			t.Fatal("OUT value differs from Oracle-converted UROWID")
		}
		checkUROWIDRow(t, db.QueryRowContext(ctx, lookup, rid), 2, "beta")
	})
	t.Run("in_out", func(t *testing.T) {
		rid := fetchUROWID(t, db, table, 4)
		var id int
		var payload string
		_, err := db.ExecContext(ctx, `
			DECLARE locator UROWID := :rid;
			BEGIN
				SELECT id, payload INTO :id, :payload FROM `+table+` WHERE ROWID = locator;
				SELECT ROWID INTO locator FROM `+table+` WHERE id = 2;
				:rid := locator;
			END;`, sql.Named("rid", sql.Out{Dest: &rid, In: true}),
			sql.Named("id", sql.Out{Dest: &id}), sql.Named("payload", sql.Out{Dest: &payload}))
		if err != nil {
			t.Fatalf("execute UROWID IN OUT bind: %v", err)
		}
		if id != 4 || payload != "delta" {
			t.Fatalf("IN OUT input selected (%d, %q), want (4, %q)", id, payload, "delta")
		}
		if rid == "" || rid != expected {
			t.Fatal("IN OUT value differs from Oracle-converted UROWID for row 2")
		}
		checkUROWIDRow(t, db.QueryRowContext(ctx, lookup, rid), 2, "beta")
	})
}

// TestDriver_UROWID_005_VariableLengthLocatorRoundTrip uses two source file
// names to produce different subtype 6 locator lengths and verifies that
// the longer locator survives a native fetch and bind-back lookup.
func TestDriver_UROWID_005_VariableLengthLocatorRoundTrip(t *testing.T) {
	db, dir := openUROWIDTestDB(t)
	ctx := context.Background()
	short, err := createUROWIDExternalTable(t, db, dir, "short", urowidBaseCSV, true)
	if err != nil {
		t.Fatal(err)
	}
	long, err := createUROWIDExternalTable(t, db, dir, "long_"+strings.Repeat("x", 64), urowidBaseCSV, true)
	if err != nil {
		t.Fatal(err)
	}
	shortLength := urowidFixtureLength(t, db, short, 2, 6)
	longLength := urowidFixtureLength(t, db, long, 2, 6)
	if longLength <= shortLength {
		t.Fatalf("longer fixture produced %d bytes, want more than %d", longLength, shortLength)
	}
	t.Logf("type-6 locator lengths: %d and %d bytes", shortLength, longLength)
	rid := fetchUROWID(t, db, long, 2)
	checkUROWIDRow(t, db.QueryRowContext(ctx, "SELECT id, payload FROM "+long+" WHERE ROWID = :1", rid), 2, "beta")
}

// openUROWIDTestDB checks the configured directory and the live COMPATIBLE
// value before the tests create any fixtures.
func openUROWIDTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	if TestingConfig == nil || TestingConfig.UROWID == nil {
		t.Skip("set urowid.directory in the test JSON to enable external-table UROWID tests")
	}
	dir := strings.ToUpper(strings.TrimSpace(TestingConfig.UROWID.Directory))
	if !urowidDirectoryName.MatchString(dir) {
		t.Fatal("urowid.directory must be a simple Oracle DIRECTORY identifier")
	}
	db, err := openTestDBWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("open UROWID test database: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// DB_VERSION returns the live COMPATIBLE setting as its second output.
	var release, compatible string
	_, err = db.ExecContext(context.Background(), "BEGIN DBMS_UTILITY.DB_VERSION(:1, :2); END;",
		sql.Out{Dest: &release}, sql.Out{Dest: &compatible})
	if err != nil {
		t.Fatalf("read database COMPATIBLE: %v", err)
	}
	var version [3]uint64
	parts := strings.Split(strings.TrimSpace(compatible), ".")
	if len(parts) > 5 {
		t.Fatalf("invalid database COMPATIBLE value %q", compatible)
	}
	for i, part := range parts {
		value, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			t.Fatalf("invalid database COMPATIBLE value %q: %v", compatible, err)
		}
		if i < len(version) {
			version[i] = value
		}
	}
	if slices.Compare(version[:], []uint64{23, 27, 1}) < 0 {
		t.Skipf("database COMPATIBLE %s is below 23.27.1.0.0", compatible)
	}
	return db, dir
}

// createUROWIDExternalTable writes a fixture CSV, creates its ORACLE_LOADER
// table, and registers cleanup for both.
func createUROWIDExternalTable(t *testing.T, db *sql.DB, dir, label, csv string, extended bool) (string, error) {
	t.Helper()
	ctx := context.Background()
	table := createObjectName("urowid_" + label)
	file := table + ".csv"
	if err := writeUROWIDFile(ctx, db, dir, file, csv); err != nil {
		return "", fmt.Errorf("write UROWID fixture CSV in %s: %w", dir, err)
	}

	created := false
	t.Cleanup(func() {
		if created {
			if err := dropTable(ctx, db, table); err != nil {
				t.Errorf("drop UROWID fixture table %s (CSV retained): %v", table, err)
				return
			}
		}
		if _, err := db.ExecContext(ctx, "BEGIN UTL_FILE.FREMOVE(:1, :2); END;", dir, file); err != nil {
			t.Errorf("remove UROWID fixture CSV %s: %v", file, err)
			return
		}
		t.Logf("Cleaned up UROWID fixture %s", table)
	})

	rowidAccess := ""
	if extended {
		rowidAccess = " ROWID ACCESS ENABLE"
	}
	ddl := "CREATE TABLE " + table + ` (id NUMBER(10), payload VARCHAR2(40))
		ORGANIZATION EXTERNAL (TYPE ORACLE_LOADER DEFAULT DIRECTORY "` + dir + `" ` +
		urowidAccessParameters + " LOCATION ('" + file + "')" + rowidAccess + ") REJECT LIMIT 0"
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return "", fmt.Errorf("create UROWID external table %s: %w", table, err)
	}
	created = true
	return table, nil
}

// writeUROWIDFile uses UTL_FILE to write a new CSV on the database server.
func writeUROWIDFile(ctx context.Context, db *sql.DB, dir, file, csv string) error {
	_, err := db.ExecContext(ctx, `
		DECLARE
			source_file UTL_FILE.FILE_TYPE;
			directory_name VARCHAR2(128) := :dir;
			file_name VARCHAR2(255) := :file_name;
			contents VARCHAR2(32767) := :contents;
			file_exists BOOLEAN;
			file_size NUMBER;
			block_size BINARY_INTEGER;
			line_start PLS_INTEGER := 1;
			line_end PLS_INTEGER;
		BEGIN
			UTL_FILE.FGETATTR(directory_name, file_name, file_exists, file_size, block_size);
			IF file_exists THEN
				RAISE_APPLICATION_ERROR(-20001, 'UROWID fixture file already exists');
			END IF;
			source_file := UTL_FILE.FOPEN(directory_name, file_name, 'w', 32767);
			BEGIN
				WHILE line_start <= LENGTH(contents) LOOP
					line_end := INSTR(contents, CHR(10), line_start);
					IF line_end = 0 THEN line_end := LENGTH(contents) + 1; END IF;
					UTL_FILE.PUT_LINE(source_file, SUBSTR(contents, line_start, line_end - line_start));
					line_start := line_end + 1;
				END LOOP;
				UTL_FILE.FCLOSE(source_file);
			EXCEPTION WHEN OTHERS THEN
				IF UTL_FILE.IS_OPEN(source_file) THEN UTL_FILE.FCLOSE(source_file); END IF;
				UTL_FILE.FREMOVE(directory_name, file_name);
				RAISE;
			END;
		END;`, sql.Named("dir", dir), sql.Named("file_name", file), sql.Named("contents", csv))
	return err
}

// urowidFixtureLength verifies the expected locator subtype with DUMP and
// returns the locator's internal byte length.
func urowidFixtureLength(t *testing.T, db *sql.DB, table string, id, expectedKind int) int {
	t.Helper()
	var dump string
	err := db.QueryRowContext(context.Background(), "SELECT DUMP(ROWID, 10, 1, 1) FROM "+table+" WHERE id = :1", id).Scan(&dump)
	if err != nil {
		t.Fatalf("read UROWID fixture type and length: %v", err)
	}
	var length, kind int
	if _, err := fmt.Sscanf(dump, "Typ=208 Len=%d: %d", &length, &kind); err != nil || kind != expectedKind || length <= 0 {
		t.Fatalf("expected a type-208 UROWID with indicator %d, got %q", expectedKind, dump)
	}
	return length
}

// fetchUROWID returns a native locator after comparing it with Oracle's text
// conversion for the same row.
func fetchUROWID(t *testing.T, db *sql.DB, table string, id int) string {
	t.Helper()
	var native, expected string
	err := db.QueryRowContext(context.Background(),
		"SELECT ROWID, CAST(ROWID AS VARCHAR2(4000)) FROM "+table+" WHERE id = :1", id).Scan(&native, &expected)
	if err != nil {
		t.Fatalf("fetch native UROWID for row %d: %v", id, err)
	}
	if native == "" || native != expected {
		t.Fatalf("native UROWID for row %d differs from Oracle-converted text", id)
	}
	return native
}

// checkUROWIDRow checks the ID and payload returned by a locator lookup.
func checkUROWIDRow(t *testing.T, row *sql.Row, expectedID int, expectedPayload string) {
	t.Helper()
	var id int
	var payload string
	if err := row.Scan(&id, &payload); err != nil {
		t.Fatalf("lookup by UROWID: %v", err)
	}
	if id != expectedID || payload != expectedPayload {
		t.Fatalf("UROWID lookup returned (%d, %q), want (%d, %q)", id, payload, expectedID, expectedPayload)
	}
}
