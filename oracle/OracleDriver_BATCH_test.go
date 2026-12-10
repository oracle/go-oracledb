/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// openBatchTestDB passes credentials separately so passwords containing '@'
// are not parsed as part of the legacy user/password@descriptor format.
func openBatchTestDB(t *testing.T) *sql.DB {
	t.Helper()
	if TestingConfig == nil {
		t.Skip("No database test configuration available")
	}
	config := TestingConfig.Clone()
	config.Credentials.Username = ""
	config.Credentials.Password = ""
	connectorConfig := NewOracleDriverConfig()
	connectorConfig.ConnectDescriptor = config.GetConnectionDSN()
	connectorConfig.Credentials.User = TestingConfig.Credentials.Username
	connectorConfig.Credentials.Password = TestingConfig.Credentials.Password
	connectorConfig.Credentials.LogonMode = TestingConfig.Credentials.LogonMode
	connector, err := NewOracleConnector(connectorConfig)
	if err != nil {
		t.Fatalf("create connector: %v", err)
	}
	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })
	if err := db.PingContext(context.Background()); err != nil {
		t.Fatalf("connect to database: %v", err)
	}
	return db
}

// TestEmptyBatchReturning verifies that an empty batch clears returning destinations without executing DML.
func TestEmptyBatchReturning(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batch_empty_return")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER, name VARCHAR2(50))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop table: %v", err)
		}
	})
	stmt, err := db.PrepareContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (:1, :2) RETURNING id, name INTO :3, :4")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for _, withResults := range []bool{false, true} {
		t.Run(fmt.Sprintf("with-results=%v", withResults), func(t *testing.T) {
			ids, names := []int64{42}, []string{"stale"}
			results := []Result{{}}
			batch := &Batch{Returning: []sql.Out{{Dest: &ids}, {Dest: &names}}}
			var result sql.Result
			var err error
			if withResults {
				result, err = stmt.ExecContext(ctx, batch, sql.Out{Dest: &results})
			} else {
				result, err = stmt.ExecContext(ctx, batch)
			}
			if err != nil {
				t.Fatal(err)
			}
			if count, err := result.RowsAffected(); err != nil || count != 0 {
				t.Fatalf("RowsAffected = %d, %v", count, err)
			}
			if ids == nil || names == nil || len(ids) != 0 || len(names) != 0 {
				t.Fatalf("destinations not cleared: %v, %v", ids, names)
			}
			if withResults && (results == nil || len(results) != 0) {
				t.Fatalf("results not cleared: %v", results)
			}
		})
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
		t.Fatalf("empty batch changed table: count=%d, error=%v", count, err)
	}
	var ids []int64
	var names []string
	batch := &Batch{Values: [][]any{{int64(1), "Ada"}}, Returning: []sql.Out{{Dest: &ids}, {Dest: &names}}}
	if _, err := stmt.ExecContext(ctx, batch); err != nil {
		t.Fatalf("statement reuse: %v", err)
	}
	if len(ids) != 1 || ids[0] != 1 || len(names) != 1 || names[0] != "Ada" {
		t.Fatalf("statement reuse returned: %v, %v", ids, names)
	}
}

// TestBatchInsert verifies array-DML insertion and prepared-statement reuse.
func TestBatchInsert(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batch")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER, name VARCHAR2(100))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop test table: %v", err)
		}
	})
	stmt, err := db.PrepareContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (:1, :2)")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	for _, batch := range []*Batch{
		{Values: [][]any{{int64(1), "Ada"}, {int64(2), "Grace"}}},
		{Values: [][]any{{int64(3), "Edsger"}}},
	} {
		var outcomes []Result
		result, err := stmt.ExecContext(ctx, batch, sql.Out{Dest: &outcomes})
		if err != nil {
			t.Fatalf("batch insert: %v", err)
		}
		affected, err := result.RowsAffected()
		if err != nil || affected != int64(len(batch.Values)) {
			t.Fatalf("rows affected: %d, %v", affected, err)
		}
		if len(outcomes) != len(batch.Values) {
			t.Fatalf("got %d row outcomes", len(outcomes))
		}
		for i, outcome := range outcomes {
			if outcome.Err() != nil || outcome.RowsAffected() != 1 {
				t.Fatalf("row %d: affected=%d error=%v", i, outcome.RowsAffected(), outcome.Err())
			}
		}
	}
	if _, err := stmt.ExecContext(ctx, int64(4), "Barbara"); err != nil {
		t.Fatalf("ordinary insert after batches: %v", err)
	}
	rows, err := db.QueryContext(ctx, "SELECT id, name FROM "+table+" ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%d:%s", id, name))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[1:Ada 2:Grace 3:Edsger 4:Barbara]" {
		t.Fatalf("unexpected rows: %v", got)
	}
}

// TestBatchIntegrationConnection verifies the database setup used by batch tests.
func TestBatchIntegrationConnection(t *testing.T) {
	db := openBatchTestDB(t)
	var value int
	if err := db.QueryRowContext(context.Background(), "SELECT 1 FROM DUAL").Scan(&value); err != nil {
		t.Fatalf("query database: %v", err)
	}
	if value != 1 {
		t.Fatalf("got %d, want 1", value)
	}
}

// TestBatchRowErrors verifies distinct errors, per-row counts, and connection reuse.
func TestBatchRowErrors(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batcherr")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER PRIMARY KEY, val NUMBER CHECK (val > 0))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop %s: %v", table, err)
		}
	})
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	batch := &Batch{ContinueOnError: true, Values: [][]any{{int64(1), int64(1)}, {int64(1), int64(2)}, {int64(2), int64(-1)}, {int64(3), int64(3)}}}
	var outcomes []Result
	result, err := conn.ExecContext(ctx, "INSERT INTO "+table+" (id, val) VALUES (:1, :2)", batch, sql.Out{Dest: &outcomes})
	if err != nil {
		t.Fatalf("batch execution: %v", err)
	}
	if len(outcomes) != 4 {
		t.Fatalf("got %d results", len(outcomes))
	}
	for i, failed := range []bool{false, true, true, false} {
		if (outcomes[i].Err() != nil) != failed {
			t.Errorf("row %d: %v", i, outcomes[i].Err())
		}
		if !failed && outcomes[i].RowsAffected() != 1 {
			t.Errorf("row %d: affected %d", i, outcomes[i].RowsAffected())
		}
	}
	for i, expected := range map[int]string{1: "ORA-00001", 2: "ORA-02290"} {
		errWithCode, ok := outcomes[i].Err().(interface{ ErrorCode() string })
		if !ok || errWithCode.ErrorCode() != expected {
			t.Errorf("row %d: got %v, want %s", i, outcomes[i].Err(), expected)
		}
		if outcomes[i].Err() != nil && (!strings.Contains(outcomes[i].Err().Error(), expected) || outcomes[i].Err().Error() == expected) {
			t.Errorf("row %d: wrong or missing Oracle error message: %v", i, outcomes[i].Err())
		}
	}
	if n, err := result.RowsAffected(); err != nil || n != 2 {
		t.Errorf("aggregate count: %d, %v", n, err)
	}
	var count int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 2 {
		t.Fatalf("connection reuse: count=%d err=%v", count, err)
	}
}

// TestBatchReturningMixedReuse checks ordinary and batch RETURNING on one prepared statement,
// including reuse after a batch row error.
func TestBatchReturningMixedReuse(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batch_return_reuse")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER PRIMARY KEY, name VARCHAR2(50))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop test table: %v", err)
		}
	})
	stmt, err := db.PrepareContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (:1, :2) RETURNING id INTO :3")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	insertOne := func(id int64, name string) {
		t.Helper()
		var returned int64
		if _, err := stmt.ExecContext(ctx, id, name, sql.Out{Dest: &returned}); err != nil {
			t.Fatalf("ordinary insert %d: %v", id, err)
		}
		if returned != id {
			t.Fatalf("ordinary insert %d returned %d", id, returned)
		}
	}
	insertBatch := func(values [][]any, want string) {
		t.Helper()
		var ids []int64
		batch := &Batch{Values: values, Returning: []sql.Out{{Dest: &ids}}}
		if _, err := stmt.ExecContext(ctx, batch); err != nil {
			t.Fatalf("batch insert: %v", err)
		}
		if got := fmt.Sprint(ids); got != want {
			t.Fatalf("batch returned %s, want %s", got, want)
		}
	}
	insertOne(1, "Ada")
	insertBatch([][]any{{int64(2), "Grace"}, {int64(3), "Edsger"}}, "[2 3]")
	insertOne(4, "Barbara")
	var failed []int64
	_, err = stmt.ExecContext(ctx, &Batch{Values: [][]any{{int64(4), "duplicate"}}, Returning: []sql.Out{{Dest: &failed}}})
	var sqlErr oracleErrors.SQLError
	if !errors.As(err, &sqlErr) || sqlErr.ErrorCode() != "ORA-00001" {
		t.Fatalf("duplicate-key batch error = %v, want ORA-00001", err)
	}
	insertOne(5, "Frances")
	insertBatch([][]any{{int64(6), "Margaret"}}, "[6]")
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 6 {
		t.Fatalf("row count = %d, error = %v; want 6", count, err)
	}
}

// TestBatchReturning verifies zero, one and multiple returned rows per iteration.
func TestBatchReturning(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batchret")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER, grp NUMBER, name VARCHAR2(50))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop %s: %v", table, err)
		}
	})
	for _, row := range [][]any{{1, 1, "Ada"}, {2, 1, "Grace"}, {3, 2, "Edsger"}} {
		if _, err := db.ExecContext(ctx, "INSERT INTO "+table+" (id, grp, name) VALUES (:1,:2,:3)", row...); err != nil {
			t.Fatal(err)
		}
	}
	var ids []int64
	var names []string
	var results []Result
	batch := &Batch{Values: [][]any{{int64(1)}, {int64(2)}, {int64(99)}}, Returning: []sql.Out{{Dest: &ids}, {Dest: &names}}}
	stmt, err := db.PrepareContext(ctx, "UPDATE "+table+" SET name = name WHERE grp = :1 RETURNING id, name INTO :2, :3")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	result, err := stmt.ExecContext(ctx, batch, sql.Out{Dest: &results})
	if err != nil {
		t.Fatalf("batch returning: %v", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 3 {
		t.Fatalf("aggregate count: %d, %v", n, err)
	}
	if len(results) != 3 || results[0].RowsAffected() != 2 || results[1].RowsAffected() != 1 || results[2].RowsAffected() != 0 {
		t.Fatalf("unexpected outcomes: %v", results)
	}
	got := make(map[int64]string)
	if len(ids) != 3 || len(names) != 3 {
		t.Fatalf("ids %v names %v", ids, names)
	}
	for i, id := range ids {
		got[id] = names[i]
	}
	if got[1] != "Ada" || got[2] != "Grace" || got[3] != "Edsger" {
		t.Fatalf("unexpected returned data: %v", got)
	}
	batch.Values = [][]any{{int64(99)}}
	if _, err := stmt.ExecContext(ctx, batch, sql.Out{Dest: &results}); err != nil {
		t.Fatalf("second batch: %v", err)
	}
	if len(ids) != 0 || len(names) != 0 || len(results) != 1 || results[0].RowsAffected() != 0 {
		t.Fatalf("stale output: ids=%v names=%v results=%v", ids, names, results)
	}
	batch.Values = [][]any{{int64(1)}, {int64(2)}}
	_, err = db.ExecContext(ctx, "DELETE FROM "+table+" WHERE grp=:1 RETURNING id, name INTO :2, :3", batch, sql.Out{Dest: &results})
	if err != nil {
		t.Fatalf("delete returning: %v", err)
	}
	if len(ids) != 3 || len(names) != 3 || len(results) != 2 || results[0].RowsAffected() != 2 || results[1].RowsAffected() != 1 {
		t.Fatalf("delete output: ids=%v names=%v results=%v", ids, names, results)
	}
}

// TestBatchReturningRowErrors checks successful returning values survive row errors.
func TestBatchReturningRowErrors(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batchreterr")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER PRIMARY KEY, name VARCHAR2(50))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop %s: %v", table, err)
		}
	})
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var ids []int64
	var names []string
	var results []Result
	batch := &Batch{ContinueOnError: true, Values: [][]any{{int64(1), "Ada"}, {int64(1), "duplicate"}, {int64(2), "Grace"}}, Returning: []sql.Out{{Dest: &ids}, {Dest: &names}}}
	_, err = conn.ExecContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (:1,:2) RETURNING id, name INTO :3,:4", batch, sql.Out{Dest: &results})
	if err != nil {
		t.Fatalf("batch returning: %v", err)
	}
	if len(results) != 3 || results[0].Err() != nil || results[1].Err() == nil || results[2].Err() != nil {
		t.Fatalf("unexpected results: %v", results)
	}
	if fmt.Sprint(ids) != "[1 2]" || fmt.Sprint(names) != "[Ada Grace]" {
		t.Fatalf("unexpected returning values: %v %v", ids, names)
	}
	var count int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 2 {
		t.Fatalf("connection reuse: count=%d err=%v", count, err)
	}
}

// TestBatchReturningNull verifies nullable scanner destinations retain SQL NULL.
func TestBatchReturningNull(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batchretnull")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER, name VARCHAR2(50))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop %s: %v", table, err)
		}
	})
	if _, err := db.ExecContext(ctx, "INSERT INTO "+table+" (id, name) VALUES (:1,:2)", 1, nil); err != nil {
		t.Fatal(err)
	}
	var names []sql.NullString
	batch := &Batch{Values: [][]any{{int64(1)}}, Returning: []sql.Out{{Dest: &names}}}
	if _, err := db.ExecContext(ctx, "UPDATE "+table+" SET id=id WHERE id=:1 RETURNING name INTO :2", batch); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0].Valid {
		t.Fatalf("unexpected returned values: %v", names)
	}
}

// TestBatchReturningValidation verifies mismatched output declarations do not execute DML.
func TestBatchReturningValidation(t *testing.T) {
	db := openBatchTestDB(t)
	ctx := context.Background()
	table := createObjectName("batchretvalid")
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+table+" (id NUMBER, name VARCHAR2(50))"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DROP TABLE "+table+" PURGE"); err != nil {
			t.Errorf("drop %s: %v", table, err)
		}
	})
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var ids []int64
	var names []string
	cases := []struct {
		query string
		batch *Batch
	}{
		{"INSERT INTO " + table + " (id,name) VALUES (:1,:2)", &Batch{Values: [][]any{{int64(1)}}, Returning: []sql.Out{{Dest: &ids}}}},
		{"INSERT INTO " + table + " (id,name) VALUES (:1,:2) RETURNING id INTO :3", &Batch{Values: [][]any{{int64(1), "Ada"}}}},
		{"INSERT INTO " + table + " (id,name) VALUES (:1,:2) RETURNING id,name INTO :3,:4", &Batch{Values: [][]any{{int64(1), "Ada"}}, Returning: []sql.Out{{Dest: &ids}}}},
		{"INSERT INTO " + table + " (id,name) VALUES (:1,:2) RETURNING id INTO :1", &Batch{Values: [][]any{{int64(1), "Ada"}}, Returning: []sql.Out{{Dest: &ids}}}},
	}
	for i, tc := range cases {
		if _, err := conn.ExecContext(ctx, tc.query, tc.batch); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
		var count int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("case %d: count=%d err=%v", i, count, err)
		}
	}
	batch := &Batch{Values: [][]any{{sql.Named("id", int64(1)), sql.Named("name", "returning into")}}, Returning: []sql.Out{{Dest: &ids}, {Dest: &names}}}
	_, err = conn.ExecContext(ctx, "INSERT INTO "+table+" (id,name) VALUES (:id,:name) /* RETURNING :bad INTO :bad */ RETURNING id,name INTO :out1,:out2", batch)
	if err != nil || fmt.Sprint(ids) != "[1]" || fmt.Sprint(names) != "[returning into]" {
		t.Fatalf("valid returning: ids=%v names=%v err=%v", ids, names, err)
	}
}
