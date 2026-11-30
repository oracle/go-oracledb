/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
 */
package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	queryRowTable = "MANY_QUERY_ROW_COMPAT"
	preparedTable = "PREPARED_STMT_COMPAT"
)

// TestManyQueryRow reproduces go-sql-test's repeated QueryRow workload:
// 10,000 QueryRow calls on one table and connection pool.
func TestManyQueryRow(t *testing.T) {
	db, cfg := openDatabase(t)
	compatResetTable(t, db, cfg, queryRowTable,
		"CREATE TABLE "+queryRowTable+" (id INTEGER PRIMARY KEY, name VARCHAR2(50))")
	t.Cleanup(func() { compatDropTable(t, db, cfg, queryRowTable) })

	if _, err := db.Exec("INSERT INTO "+queryRowTable+" (id, name) VALUES (:1, :2)", 1, "bob"); err != nil {
		t.Fatalf("insert fixture row: %s", safeError(err, cfg))
	}

	const iterations = 10000
	t.Logf("running %d QueryRow calls", iterations)
	for i := 0; i < iterations; i++ {
		var name string
		if err := db.QueryRow("SELECT name FROM "+queryRowTable+" WHERE id = :1", 1).Scan(&name); err != nil {
			t.Fatalf("QueryRow iteration %d: %s", i, safeError(err, cfg))
		}
		if name != "bob" {
			t.Fatalf("QueryRow iteration %d returned name %q, want %q", i, name, "bob")
		}
	}
}

// TestPreparedStmt reproduces go-sql-test's concurrent prepared SELECT and
// INSERT workload, including concurrent reuse of each database/sql Stmt.
func TestPreparedStmt(t *testing.T) {
	db, cfg := openDatabase(t)
	compatResetTable(t, db, cfg, preparedTable,
		"CREATE TABLE "+preparedTable+" (count NUMBER(10))")
	t.Cleanup(func() { compatDropTable(t, db, cfg, preparedTable) })

	if _, err := db.Exec("INSERT INTO "+preparedTable+" (count) VALUES (:1)", 1); err != nil {
		t.Fatalf("insert fixture row: %s", safeError(err, cfg))
	}
	if _, err := db.Exec("INSERT INTO "+preparedTable+" (count) VALUES (:1)", 2); err != nil {
		t.Fatalf("insert fixture row: %s", safeError(err, cfg))
	}
	if _, err := db.Exec("INSERT INTO "+preparedTable+" (count) VALUES (:1)", 3); err != nil {
		t.Fatalf("insert fixture row: %s", safeError(err, cfg))
	}

	sel, err := db.Prepare("SELECT count FROM " + preparedTable + " ORDER BY count DESC")
	if err != nil {
		t.Fatalf("prepare SELECT: %s", safeError(err, cfg))
	}
	defer sel.Close()

	ins, err := db.Prepare("INSERT INTO " + preparedTable + " (count) VALUES (:1)")
	if err != nil {
		t.Fatalf("prepare INSERT: %s", safeError(err, cfg))
	}
	defer ins.Close()

	const workers = 10
	const iterationsPerWorker = 10
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	t.Logf("running %d workers with %d prepared SELECT/INSERT pairs each", workers, iterationsPerWorker)

	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterationsPerWorker; i++ {
				var count int64
				if err := sel.QueryRow().Scan(&count); err != nil && !errors.Is(err, sql.ErrNoRows) {
					errCh <- fmt.Errorf("worker %d SELECT iteration %d: %w", worker, i, err)
					return
				}
				if _, err := ins.Exec(int64(i * 7)); err != nil {
					errCh <- fmt.Errorf("worker %d INSERT iteration %d: %w", worker, i, err)
					return
				}
			}
		}(worker)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(safeError(err, cfg))
	}
}

// TestCleanupArtifacts removes tables left behind if the process stops before
// the compatibility tests run their cleanup callbacks.
func TestCleanupArtifacts(t *testing.T) {
	db, cfg := openDatabase(t)
	for _, table := range []string{queryRowTable, preparedTable} {
		compatDropTable(t, db, cfg, table)
	}
}

func openDatabase(t *testing.T) (*sql.DB, *TestConfig) {
	t.Helper()
	cfg := TestingConfig
	if cfg == nil {
		t.Skip("select a database profile with -driver.config.filename and -driver.config.name to run compatibility tests")
	}

	// config-iam.sh exports the Node driver variable. The Go driver expects its
	// own name, so bridge the value in-process without printing it.
	if os.Getenv("ORACLE_GO_WALLET_PASSWORD") == "" {
		if walletPassword := os.Getenv("NODE_ORACLEDB_WALLET_PASSWORD"); walletPassword != "" {
			if err := os.Setenv("ORACLE_GO_WALLET_PASSWORD", walletPassword); err != nil {
				t.Fatalf("set Go wallet password environment variable: %v", err)
			}
		}
	}

	driverName := cfg.Driver.Name
	if driverName == "" {
		driverName = "oracledb"
	}
	db, err := sql.Open(driverName, cfg.GetConnectionString())
	if err != nil {
		t.Fatalf("open Oracle connection: %s", safeError(err, cfg))
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("connect to Oracle with profile %q: %s", cfg.ConfigName, safeError(err, cfg))
	}
	return db, cfg
}

func compatResetTable(t *testing.T, db *sql.DB, cfg *TestConfig, table, createSQL string) {
	t.Helper()
	compatDropTable(t, db, cfg, table)
	if _, err := db.Exec(createSQL); err != nil {
		t.Fatalf("create table %s: %s", table, safeError(err, cfg))
	}
}

func compatDropTable(t *testing.T, db *sql.DB, cfg *TestConfig, table string) {
	t.Helper()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM user_tables WHERE table_name = :1", table).Scan(&count); err != nil {
		t.Fatalf("check for table %s: %s", table, safeError(err, cfg))
	}
	if count == 0 {
		return
	}
	if _, err := db.Exec("DROP TABLE " + table); err != nil {
		t.Fatalf("drop table %s: %s", table, safeError(err, cfg))
	}
}

func safeError(err error, cfg *TestConfig) string {
	message := err.Error()
	for _, secret := range []string{
		cfg.Credentials.Username,
		cfg.Credentials.Password,
		os.Getenv("ORACLE_GO_WALLET_PASSWORD"),
		os.Getenv("NODE_ORACLEDB_WALLET_PASSWORD"),
		cfg.GetConnectionString(),
	} {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	return message
}
