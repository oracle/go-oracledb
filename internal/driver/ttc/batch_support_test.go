/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package ttc

import (
	"database/sql"
	"database/sql/driver"
	"reflect"
	"testing"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
)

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
	batch.Values = [][]any{{sql.Out{Dest: &ids}, 1}}
	if _, err := prepareBatchExecution(binds, []driver.NamedValue{{Value: batch}}); err == nil {
		t.Fatal("expected input sql.Out to fail")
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
