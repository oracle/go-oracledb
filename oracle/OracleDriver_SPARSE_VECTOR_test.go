/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package oracle

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/oracle/go-oracledb/v26/oracle/datatype"
)

// TestDriver_SparseVector_Basic verifies sparse VECTOR insert, fetch, update and delete.
func TestDriver_SparseVector_Basic(t *testing.T) {
	requireVectorDatabase(t)
	ctx := context.Background()
	tests := []struct {
		name, ddl        string
		initial, updated any
		newDest          func() any
	}{
		{"float64", "VECTOR(8, FLOAT64, SPARSE)", datatype.SparseVectorFloat64{Dimensions: 8, Indices: []uint32{0, 3, 7}, Values: []float64{1.25, -2.5, 3.75}}, datatype.SparseVectorFloat64{Dimensions: 8, Indices: []uint32{1, 6}, Values: []float64{-4.5, 5.25}}, func() any { return &datatype.SparseVectorFloat64{} }},
		{"float32", "VECTOR(8, FLOAT32, SPARSE)", datatype.SparseVectorFloat32{Dimensions: 8, Indices: []uint32{1, 5}, Values: []float32{2.5, -3.25}}, datatype.SparseVectorFloat32{Dimensions: 8, Indices: []uint32{2, 4}, Values: []float32{-1.5, 6.75}}, func() any { return &datatype.SparseVectorFloat32{} }},
		{"int8", "VECTOR(8, INT8, SPARSE)", datatype.SparseVectorInt8{Dimensions: 8, Indices: []uint32{2, 6}, Values: []int8{-2, 7}}, datatype.SparseVectorInt8{Dimensions: 8, Indices: []uint32{0, 7}, Values: []int8{4, -8}}, func() any { return &datatype.SparseVectorInt8{} }},
		{"binary", "VECTOR(8, BINARY, SPARSE)", datatype.SparseVectorBinary{Dimensions: 8, Indices: []uint32{0, 4, 7}}, datatype.SparseVectorBinary{Dimensions: 8, Indices: []uint32{2, 3}}, func() any { return &datatype.SparseVectorBinary{} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, err := openTestDBWithConfig(TestingConfig)
			if err != nil {
				t.Fatalf("open database: %v", err)
			}
			defer db.Close()
			table := createObjectName("sparse_vec")
			if err := createTable(ctx, db, table, map[string]string{"id": "NUMBER PRIMARY KEY", "vec": tc.ddl}); err != nil {
				t.Fatalf("create table: %v", err)
			}
			defer func() {
				if err := dropTable(ctx, db, table); err != nil {
					t.Errorf("drop table: %v", err)
				}
			}()
			if _, err := db.ExecContext(ctx, fmt.Sprintf("INSERT INTO %s (id, vec) VALUES (:1, :2)", table), 1, tc.initial); err != nil {
				t.Fatalf("insert: %v", err)
			}
			check := func(want any) {
				t.Helper()
				dest := tc.newDest()
				if err := db.QueryRowContext(ctx, fmt.Sprintf("SELECT vec FROM %s WHERE id = :1", table), 1).Scan(dest); err != nil {
					t.Fatalf("fetch: %v", err)
				}
				if got := reflect.ValueOf(dest).Elem().Interface(); !reflect.DeepEqual(got, want) {
					t.Fatalf("got %#v, want %#v", got, want)
				}
			}
			check(tc.initial)
			if _, err := db.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET vec = :1 WHERE id = :2", table), tc.updated, 1); err != nil {
				t.Fatalf("update: %v", err)
			}
			check(tc.updated)
			if _, err := db.ExecContext(ctx, fmt.Sprintf("DELETE FROM %s WHERE id = :1", table), 1); err != nil {
				t.Fatalf("delete: %v", err)
			}
		})
	}
}
