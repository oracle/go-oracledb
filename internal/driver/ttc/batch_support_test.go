/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package ttc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"testing"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
)

// TestEmptyBatchReturning checks that valid destinations are cleared without execution.
func TestEmptyBatchReturning(t *testing.T) {
	const sqlText = "UPDATE people SET name=:name RETURNING id, name INTO :id, :out"
	binds, err := parsePlaceholders(sqlText)
	if err != nil {
		t.Fatal(err)
	}
	query := &qualifiedSQLStatement{query: driverCommon.B1Array(sqlText), binds: binds}
	for _, withResults := range []bool{false, true} {
		t.Run(fmt.Sprintf("with-results=%v", withResults), func(t *testing.T) {
			ids, names := []int64{42}, []string{"stale"}
			outcomes := []driverCommon.Result{driverCommon.NewResult(1, nil)}
			batch := &driverCommon.Batch{Returning: []sql.Out{{Dest: &ids}, {Dest: &names}}}
			args := []driver.NamedValue{{Value: batch}}
			if withResults {
				args = append(args, driver.NamedValue{Value: sql.Out{Dest: &outcomes}})
			}
			result, err := newStatementExecutorDML().execBatch(context.Background(), query, args)
			if err != nil {
				t.Fatal(err)
			}
			if count, err := result.RowsAffected(); err != nil || count != 0 {
				t.Fatalf("RowsAffected = %d, %v; want 0, nil", count, err)
			}
			if ids == nil || names == nil || len(ids) != 0 || len(names) != 0 {
				t.Fatalf("returning destinations not cleared: %v, %v", ids, names)
			}
			if withResults && (outcomes == nil || len(outcomes) != 0) {
				t.Fatalf("results not cleared: %v", outcomes)
			}
		})
	}
}

// TestEmptyBatchReturningInvalid preserves destinations when validation fails.
func TestEmptyBatchReturningInvalid(t *testing.T) {
	const sqlText = "UPDATE people SET name=:name RETURNING id INTO :id"
	binds, err := parsePlaceholders(sqlText)
	if err != nil {
		t.Fatal(err)
	}
	query := &qualifiedSQLStatement{query: driverCommon.B1Array(sqlText), binds: binds}
	ids := []int64{42}
	batch := &driverCommon.Batch{Returning: []sql.Out{{Dest: &ids}, {Dest: &ids}}}
	if _, err := newStatementExecutorDML().execBatch(context.Background(), query, []driver.NamedValue{{Value: batch}}); err == nil {
		t.Fatal("expected mismatched RETURNING declarations to fail")
	}
	if !reflect.DeepEqual(ids, []int64{42}) {
		t.Fatalf("destination changed on validation error: %v", ids)
	}
}

// TestBatchControlValues verifies database/sql can pass batch control values to the driver.
func TestBatchControlValues(t *testing.T) {
	var results []driverCommon.Result
	for _, value := range []any{&driverCommon.Batch{}, sql.Out{Dest: &results}} {
		if err := checkNamedValue(&driver.NamedValue{Value: value}); err != nil {
			t.Fatalf("control value %T rejected: %v", value, err)
		}
	}
	if err := checkNamedValue(&driver.NamedValue{Value: sql.Out{Dest: &results, In: true}}); err == nil {
		t.Fatal("expected IN OUT batch result destination to be rejected")
	}
}

// TestDecodeBatchNumbers covers variable-width TTC values and malformed arrays.
func TestDecodeBatchNumbers(t *testing.T) {
	got, err := decodeBatchNumbers([]byte{2, 0x08, 0xf2, 1, 1}, 2, 2)
	if err != nil || !reflect.DeepEqual(got, []uint64{2290, 1}) {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, data := range [][]byte{{2, 1}, {3, 1, 2, 3}, {0, 1}} {
		if _, err := decodeBatchNumbers(data, 1, 2); err == nil {
			t.Fatalf("accepted malformed array %x", data)
		}
	}
}

// TestBatchContinuationPlanning separates the continuation option from output collection.
func TestBatchContinuationPlanning(t *testing.T) {
	binds, err := parsePlaceholders("INSERT INTO t (id) VALUES (:id)")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		continuing bool
		withOutput bool
		wantError  bool
	}{
		{"default without results", false, false, false},
		{"default with results", false, true, false},
		{"continue without results", true, false, true},
		{"continue with results", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &driverCommon.Batch{Values: [][]any{{int64(1)}}, ContinueOnError: tc.continuing}
			args := []driver.NamedValue{{Value: batch}}
			var results []driverCommon.Result
			if tc.withOutput {
				args = append(args, driver.NamedValue{Value: sql.Out{Dest: &results}})
			}
			plan, err := prepareBatchExecution(binds, args)
			if (err != nil) != tc.wantError {
				t.Fatalf("error = %v, want error %v", err, tc.wantError)
			}
			if err == nil && (plan.continueOnError != tc.continuing || (plan.results != nil) != tc.withOutput) {
				t.Fatalf("unexpected plan: %+v", plan)
			}
		})
	}
}

// TestBatchPlan verifies row expansion, named binds, and RETURNING declarations.
func TestBatchPlan(t *testing.T) {
	binds, err := parsePlaceholders("UPDATE people SET name=:name WHERE id=:id RETURNING id INTO :out")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var results []driverCommon.Result
	batch := &driverCommon.Batch{Values: [][]any{{sql.Named("name", "Ada"), sql.Named("id", int64(1))}, {"Grace", int64(2)}}, Returning: []sql.Out{{Dest: &ids}}}
	plan, err := prepareBatchExecution(binds, []driver.NamedValue{{Value: batch}, {Value: sql.Out{Dest: &results}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.rows) != 2 || len(plan.rows[0]) != 3 || plan.rows[0][0] != "Ada" || plan.rows[1][1] != int64(2) || plan.results != &results || len(plan.returning) != 1 {
		t.Fatalf("unexpected plan: %#v", plan)
	}
	batch.Values = [][]any{{"only one"}}
	if _, err := prepareBatchExecution(binds, []driver.NamedValue{{Value: batch}}); err == nil {
		t.Fatal("expected short row to fail")
	}
	batch.Values = [][]any{{"Ada", int64(1)}, {"short"}}
	if _, err := prepareBatchExecution(binds, []driver.NamedValue{{Value: batch}}); err == nil {
		t.Fatal("expected inconsistent row lengths to fail")
	}
	batch.Values = [][]any{{sql.Out{Dest: &ids}, 1}}
	if _, err := prepareBatchExecution(binds, []driver.NamedValue{{Value: batch}}); err == nil {
		t.Fatal("expected input sql.Out to fail")
	}
}

// TestBatchPlanInterfaceReturning lets ordinary bind lookup decide whether an
// interface-typed output can be encoded instead of rejecting it in the planner.
func TestBatchPlanInterfaceReturning(t *testing.T) {
	binds, err := parsePlaceholders("INSERT INTO t (id) VALUES (:id) RETURNING id INTO :out")
	if err != nil {
		t.Fatal(err)
	}
	var values []any
	batch := &driverCommon.Batch{Values: [][]any{{int64(1)}}, Returning: []sql.Out{{Dest: &values}}}
	plan, err := prepareBatchExecution(binds, []driver.NamedValue{{Value: batch}})
	if err != nil {
		t.Fatalf("prepareBatchExecution rejected interface destination: %v", err)
	}
	shelf := newShelf[driverCommon.MessageType]()
	registerTestCodecs(shelf, 20)
	processor := &statementProcessor{shelf: shelf}
	if _, _, err := processor.prepareBatchBinds(plan.rows); err == nil {
		t.Fatal("expected the existing encoder/OAC lookup to reject an interface output type")
	}
}

// TestBatchReturningValidation checks output positions without confusing SQL
// comments, string literals, bind names, or nested expressions for keywords.
func TestBatchReturningValidation(t *testing.T) {
	tests := []struct {
		name, query  string
		declarations int
		valid        bool
	}{
		{"ordinary input", "UPDATE t SET v=:v WHERE id=:id", 0, true},
		{"output on ordinary input", "UPDATE t SET v=:v WHERE id=:id", 1, false},
		{"returning missing outputs", "UPDATE t SET v=:v RETURNING id INTO :out", 0, false},
		{"correct", "UPDATE t SET v=:v RETURNING id, v INTO :out1, :out2", 2, true},
		{"wrong count", "UPDATE t SET v=:v RETURNING id, v INTO :out1, :out2", 1, false},
		{"reused input bind", "UPDATE t SET v=:v RETURNING id INTO :v", 1, false},
		{"reused output bind", "UPDATE t SET v=:v RETURNING id, v INTO :out, :out", 2, false},
		{"comments and literals", "UPDATE t SET v=q'[returning into :x]' WHERE id=:id /* RETURNING x INTO :bad */ RETURNING NVL(v, 'into :fake') INTO :out -- comment\n", 1, true},
		{"comments between outputs", "UPDATE t SET v=:v RETURNING id, v INTO /* :ignored */ :out1, -- :ignored\n :out2", 2, true},
		{"nested expression bind", "UPDATE t SET v=:v RETURNING NVL(v, :fallback) INTO :out", 1, true},
		{"output reused in expression", "UPDATE t SET v=:v RETURNING NVL(v, :out) INTO :out", 1, false},
		{"trailing non-bind", "UPDATE t SET v=:v RETURNING id INTO :out :another", 1, false},
		{"bind name keyword", "UPDATE t SET v=:returning WHERE id=:id", 0, true},
		{"quoted keyword", "UPDATE t SET \"RETURNING\"=:v WHERE id=:id", 0, true},
		{"trailing comma", "UPDATE t SET v=:v RETURNING id INTO :out,", 1, false},
		{"semicolon", "UPDATE t SET v=:v RETURNING id INTO :out; -- end", 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			binds, err := parsePlaceholders(tc.query)
			if err != nil {
				t.Fatal(err)
			}
			batch := &driverCommon.Batch{Returning: make([]sql.Out, tc.declarations)}
			err = validateBatchReturning(tc.query, binds, batch)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, err=%v", tc.valid, err)
			}
		})
	}
}

// TestPrepareBatchBinds verifies shared OACs and per-value encoder metadata.
func TestPrepareBatchBinds(t *testing.T) {
	shelf := newShelf[driverCommon.MessageType]()
	registerTestCodecs(shelf, 20)
	processor := &statementProcessor{shelf: shelf}
	rows := [][]driver.Value{{int64(1), "a"}, {int64(2), "longer"}}
	encoded, oacs, err := processor.prepareBatchBinds(rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) != 2 || len(oacs) != 2 || len(encoded[1][1].payload) != len("longer") {
		t.Fatalf("unexpected encoded batch or OACs: %v %v", encoded, oacs)
	}
	if oacs[1].(*tTIoac).maxLength < driverCommon.UB4(len(encoded[1][1].payload)) {
		t.Fatal("shared OAC is too short")
	}
	if _, _, err := processor.prepareBatchBinds([][]driver.Value{{int64(1)}, {"different type"}}); err == nil {
		t.Fatal("expected incompatible bind types to fail")
	}
	if _, _, err := processor.prepareBatchBinds([][]driver.Value{{nil}, {int64(2)}}); err != nil {
		t.Fatalf("NULL followed by a typed value: %v", err)
	}
}
