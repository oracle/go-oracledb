/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package oracle

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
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
		result, err := stmt.ExecContext(ctx, batch)
		if err != nil {
			t.Fatalf("batch insert: %v", err)
		}
		affected, err := result.RowsAffected()
		if err != nil || affected != int64(len(batch.Values)) {
			t.Fatalf("rows affected: %d, %v", affected, err)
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
