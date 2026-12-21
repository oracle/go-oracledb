/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, permission is hereby granted to any
** person obtaining a copy of this software, associated documentation and/or data
** (collectively, the "Software"), free of charge and under any and all copyright
** rights and any patent rights owned or freely licensable by each licensor
** covering the Software, to deal in the Software without restriction.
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
	"fmt"
	"testing"
)

// TestDriver_SelectZeroLengthColumns exercises every query/cardinality family
// reported in issue #206 against a live Oracle database. After the fix, every
// query must return exactly n rows, zero-buffer scalar columns must be NULL,
// typed columns must retain their values, and the single-connection pool must
// remain reusable. The former 25/26-row cancellation and internal-error
// thresholds are intentionally included as successful cases.
func TestDriver_SelectZeroLengthColumns(t *testing.T) {
	t.Parallel()
	if TestingConfig == nil {
		t.Skip("No configuration available")
	}

	config := TestingConfig.Clone()
	config.ConnectionProperties.StrictNullValueHandling = "true"
	db, err := openTestDBWithConfig(config)
	if err != nil {
		t.Fatalf("failed to open test DB: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("closing test DB failed: %v", err)
		}
	})

	ctx := context.Background()
	allCounts := []int{1, 24, 25, 26, 27, 100, 500, 7165}
	largeCounts := []int{24, 25, 26, 27, 100, 500, 7165}
	tests := []struct {
		name      string
		selectSQL string
		counts    []int
		scan      func(*sql.Rows, int) error
	}{
		{
			name:      "single NULL",
			selectSQL: `NULL AS "a"`,
			counts:    allCounts,
			scan:      scanAllNull(1),
		},
		{
			name:      "empty string",
			selectSQL: `''`,
			counts:    allCounts,
			scan:      scanAllNull(1),
		},
		{
			name:      "untyped CASE",
			selectSQL: `CASE WHEN 1=0 THEN 0 END`,
			counts:    allCounts,
			scan:      scanAllNull(1),
		},
		{
			name:      "three NULL columns",
			selectSQL: `NULL AS "a", NULL AS "b", NULL AS "c"`,
			counts:    allCounts,
			scan:      scanAllNull(3),
		},
		{
			name:      "typed column followed by NULL",
			selectSQL: `1 AS "x", NULL AS "a"`,
			counts:    []int{1, 24, 100, 7165},
			scan: func(rows *sql.Rows, row int) error {
				var x int64
				var a any
				if err := rows.Scan(&x, &a); err != nil {
					return err
				}
				if x != 1 || a != nil {
					return fmt.Errorf("got (%d, %#v), want (1, nil)", x, a)
				}
				return nil
			},
		},
		{
			name:      "NULL followed by level",
			selectSQL: `NULL AS "a", level AS "x"`,
			counts:    largeCounts,
			scan: func(rows *sql.Rows, row int) error {
				var a any
				var x int64
				if err := rows.Scan(&a, &x); err != nil {
					return err
				}
				if a != nil || x != int64(row+1) {
					return fmt.Errorf("got (%#v, %d), want (nil, %d)", a, x, row+1)
				}
				return nil
			},
		},
		{
			name:      "NULL between typed columns",
			selectSQL: `level AS "x", '' AS "a", level * 10 AS "y"`,
			counts:    largeCounts,
			scan: func(rows *sql.Rows, row int) error {
				var x, y int64
				var a any
				if err := rows.Scan(&x, &a, &y); err != nil {
					return err
				}
				if x != int64(row+1) || a != nil || y != int64((row+1)*10) {
					return fmt.Errorf("got (%d, %#v, %d), want (%d, nil, %d)",
						x, a, y, row+1, (row+1)*10)
				}
				return nil
			},
		},
		{
			name:      "typed NULL casts",
			selectSQL: `CAST(NULL AS NUMBER), CAST(NULL AS VARCHAR2(1))`,
			counts:    allCounts,
			scan:      scanAllNull(2),
		},
	}

	for _, tc := range tests {
		for _, n := range tc.counts {
			tc, n := tc, n
			t.Run(fmt.Sprintf("%s/n=%d", tc.name, n), func(t *testing.T) {
				query := fmt.Sprintf("SELECT %s FROM dual CONNECT BY level <= %d", tc.selectSQL, n)
				queryZeroLengthRows(t, ctx, db, query, n, tc.scan)

				// Confirm the single-connection pool remains usable after each
				// result set, including the former 25/26-row failure thresholds.
				var value int64
				if err := db.QueryRowContext(ctx, "SELECT 1 FROM dual").Scan(&value); err != nil {
					t.Fatalf("connection reuse query failed: %v", err)
				}
				if value != 1 {
					t.Fatalf("connection reuse value = %d, want 1", value)
				}
			})
		}
	}
}

func scanAllNull(columnCount int) func(*sql.Rows, int) error {
	return func(rows *sql.Rows, _ int) error {
		dest := make([]any, columnCount)
		args := make([]any, columnCount)
		for i := range dest {
			args[i] = &dest[i]
		}
		if err := rows.Scan(args...); err != nil {
			return err
		}
		for i, value := range dest {
			if value != nil {
				return fmt.Errorf("column %d = %#v, want nil", i, value)
			}
		}
		return nil
	}
}

func queryZeroLengthRows(
	t *testing.T,
	ctx context.Context,
	db *sql.DB,
	query string,
	wantRows int,
	check func(*sql.Rows, int) error,
) {
	t.Helper()
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("query %q failed: %v", query, err)
	}
	defer rows.Close()

	count := 0
	for rows.Next() {
		if err := check(rows, count); err != nil {
			t.Fatalf("query %q row %d scan failed: %v", query, count, err)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query %q rows failed after %d rows: %v", query, count, err)
	}
	if count != wantRows {
		t.Fatalf("query %q returned %d rows, want %d", query, count, wantRows)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("query %q close failed after %d rows: %v", query, count, err)
	}
}
