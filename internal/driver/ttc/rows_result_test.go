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

package ttc

import (
	"bytes"
	"database/sql/driver"
	"math"
	"reflect"
	"testing"
	"time"

	typeCommon "github.com/oracle/go-oracledb/v26/internal/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleconfig "github.com/oracle/go-oracledb/v26/oracle/config"
	"github.com/oracle/go-oracledb/v26/oracle/datatype/json"
)

// Test_defaultNumericValue verifies numeric defaults for NULL values across
// integer, floating-point sentinel, and arbitrary precision NUMBER columns.
func Test_defaultNumericValue(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		scale int8
		want  any
	}{
		{name: "integer scale -> int64 zero", scale: 0, want: int64(0)},
		{name: "float sentinel -> float64 zero", scale: NumberScaleFloatSentinel, want: float64(0)},
		{name: "other scale -> decimal string", scale: 5, want: "0"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := defaultNumericValue(tc.scale)
			if !ok {
				t.Fatalf("defaultNumericValue returned ok=false for scale %d", tc.scale)
			}
			if !valuesEqual(got, tc.want) {
				t.Fatalf("default numeric value mismatch for scale %d: got %#v (%T), want %#v (%T)", tc.scale, got, got, tc.want, tc.want)
			}
		})
	}
}

// Test_defaultValueForNull exercises the mapping of TTC data types to default
// Go driver values when strict null handling is disabled.
func Test_defaultValueForNull(t *testing.T) {
	t.Parallel()

	zeroTime := time.Time{}
	cases := []struct {
		name  string
		dtype typeCommon.DtyType
		scale int8
		want  any
	}{
		{name: "NUMBER scale 0 -> int64 zero", dtype: typeCommon.DtyNum, scale: 0, want: int64(0)},
		{name: "NUMBER float sentinel -> float64 zero", dtype: typeCommon.DtyNum, scale: NumberScaleFloatSentinel, want: float64(0)},
		{name: "NUMBER default -> string zero", dtype: typeCommon.DtyNum, scale: 3, want: "0"},
		{name: "VARCHAR2 -> empty string", dtype: typeCommon.DtyVCS, want: ""},
		{name: "RAW -> empty byte slice", dtype: typeCommon.DtyBin, want: common.B1Array{}},
		{name: "BOOLEAN -> false", dtype: typeCommon.DtyBol, want: false},
		{name: "DATE -> zero time", dtype: typeCommon.DtyDat, want: zeroTime},
		{name: "TIMESTAMP WITH TZ -> zero time", dtype: typeCommon.DtyTtz, want: zeroTime},
		{name: "INTERVAL YEAR TO MONTH -> 00-00", dtype: typeCommon.DtyIym, want: "00-00"},
		{name: "INTERVAL DAY TO SECOND -> 00 00:00:00.0", dtype: typeCommon.DtyIds, want: "00 00:00:00.0"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := _defaultValueForNull(tc.dtype, tc.scale)
			if !ok {
				t.Fatalf("_defaultValueForNull returned ok=false for dtype=%d scale=%d", tc.dtype, tc.scale)
			}
			if !valuesEqual(got, tc.want) {
				t.Fatalf("NULL default mismatch for dtype=%d scale=%d: got %#v (%T), want %#v (%T)", tc.dtype, tc.scale, got, got, tc.want, tc.want)
			}
		})
	}
}

// Test_defaultValueForNullUnknown verifies that unrecognised TTC datatypes do not provide defaults.
func Test_defaultValueForNullUnknown(t *testing.T) {
	t.Parallel()

	if got, ok := _defaultValueForNull(typeCommon.DtyType(0x7FFF), 0); ok || got != nil {
		t.Fatalf("expected unknown type to return (nil, false), got (%#v, %v)", got, ok)
	}
}

// Test_ttcRows_handleNullStrict validates that strict null handling returns nil values.
func Test_ttcRows_handleNullStrict(t *testing.T) {
	t.Parallel()

	rows := buildTestTTCRows(true, typeCommon.DtyNum, 0, nil)

	val := rows.handleNull(0, typeCommon.DtyNum, 0)
	if val != nil {
		t.Fatalf("strict null handling should return nil, got %#v (%T)", val, val)
	}

	rows = buildTestTTCRows(true, typeCommon.DtyVCS, 0, new(true))
	val = rows.handleNull(0, typeCommon.DtyVCS, 0)
	if val != nil {
		t.Fatalf("strict null handling should return nil when property is true, got %#v (%T)", val, val)
	}
}

// Test_ttcRows_handleNullDefaulting validates that disabling strict null handling surfaces type-specific defaults.
func Test_ttcRows_handleNullDefaulting(t *testing.T) {
	t.Parallel()

	strict := false
	cases := []struct {
		name  string
		dtype typeCommon.DtyType
		scale int8
		want  any
	}{
		{name: "NUMBER int64 default", dtype: typeCommon.DtyNum, scale: 0, want: int64(0)},
		{name: "NUMBER float default", dtype: typeCommon.DtyNum, scale: NumberScaleFloatSentinel, want: float64(0)},
		{name: "VARCHAR2 default", dtype: typeCommon.DtyVCS, want: ""},
		{name: "RAW default", dtype: typeCommon.DtyBin, want: common.B1Array{}},
		{name: "BOOLEAN default", dtype: typeCommon.DtyBol, want: false},
		{name: "TIMESTAMP default", dtype: typeCommon.DtyStamp, want: time.Time{}},
		{name: "INTERVAL YM default", dtype: typeCommon.DtyIym, want: "00-00"},
		{name: "INTERVAL DS default", dtype: typeCommon.DtyIds, want: "00 00:00:00.0"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rows := buildTestTTCRows(true, tc.dtype, tc.scale, &strict)

			val := rows.handleNull(0, tc.dtype, tc.scale)
			if !valuesEqual(val, tc.want) {
				t.Fatalf("defaulted value mismatch: got %#v (%T), want %#v (%T)", val, val, tc.want, tc.want)
			}
		})
	}
}

// TestTTCRowsImplementsColumnTypeInterfaces verifies that ttcRows satisfies
// the optional database/sql Rows column metadata interfaces.
func TestTTCRowsImplementsColumnTypeInterfaces(t *testing.T) {
	t.Parallel()
	var rows any = (*ttcRows)(nil)

	if _, ok := rows.(driver.RowsColumnTypeDatabaseTypeName); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeDatabaseTypeName")
	}
	if _, ok := rows.(driver.RowsColumnTypeLength); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeLength")
	}
	if _, ok := rows.(driver.RowsColumnTypeNullable); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeNullable")
	}
	if _, ok := rows.(driver.RowsColumnTypePrecisionScale); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypePrecisionScale")
	}
	if _, ok := rows.(driver.RowsColumnTypeScanType); !ok {
		t.Fatal("ttcRows does not implement driver.RowsColumnTypeScanType")
	}
}

// TestTTCRowsColumnTypeLength checks the byte limit and availability reported
// for bounded, unbounded, and fixed-width columns. The NUMBER(20) case guards
// against exposing the TTC buffer size as a SQL column length.
func TestTTCRowsColumnTypeLength(t *testing.T) {
	cases := []struct {
		name   string
		column columnContext
		want   int64
		ok     bool
	}{
		{"VARCHAR2", columnContext{DataType: typeCommon.DtyChr, Length: 100}, 100, true},
		{"NVARCHAR2", columnContext{DataType: typeCommon.DtyChr, CharsetForm: 2, Length: 80}, 80, true},
		{"RAW", columnContext{DataType: typeCommon.DtyBin, Length: 16}, 16, true},
		{"UROWID", columnContext{DataType: typeCommon.DtyBuri, Length: 4000}, 4000, true},
		{"missing length", columnContext{DataType: typeCommon.DtyChr}, 0, false},
		{"NUMBER(20)", columnContext{DataType: typeCommon.DtyNum, Length: 22, Precision: 20}, 0, false},
		{"CHAR", columnContext{DataType: typeCommon.DtyAfc, Length: 10}, 0, false},
		{"DATE", columnContext{DataType: typeCommon.DtyDat, Length: 7}, 0, false},
		{"ROWID", columnContext{DataType: typeCommon.DtyRdd, Length: 10}, 0, false},
		{"LONG RAW", columnContext{DataType: typeCommon.DtyLbi}, math.MaxInt64, true},
		{"CLOB", columnContext{DataType: typeCommon.DtyClob, Length: 112}, math.MaxInt64, true},
		{"JSON", columnContext{DataType: typeCommon.DtyJSON}, math.MaxInt64, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := ttcRows{columnContexts: []columnContext{tc.column}}
			if got, ok := rows.ColumnTypeLength(0); got != tc.want || ok != tc.ok {
				t.Errorf("ColumnTypeLength() = (%d, %t), want (%d, %t)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// buildTestTTCRows constructs a minimal ttcRows populated with the supplied metadata.
func buildTestTTCRows(nullable bool, dtype typeCommon.DtyType, scale int8, strictNull *bool) *ttcRows {
	shelf := newShelf[common.MessageType]()
	if strictNull != nil {
		props := oracleconfig.OracleDriverProperties{}
		props.StrictNullValueHandling = *strictNull
		shelf.Shelf.UpdateConnectionProperties(&props)
	}

	rows := &ttcRows{
		columnContexts: []columnContext{
			{
				Index:    0,
				Name:     common.StringToB1Array("col0"),
				DataType: int16(dtype),
				Scale:    scale,
				Nullable: nullable,
			},
		},
	}
	rows.SetShelf(shelf)
	return rows
}

// valuesEqual compares two driver.Value instances with special handling for slices and times.
func valuesEqual(got, want any) bool {
	switch w := want.(type) {
	case common.B1Array:
		switch gv := got.(type) {
		case common.B1Array:
			return bytes.Equal(gv, w)
		case []byte:
			return bytes.Equal(gv, []byte(w))
		default:
			return false
		}
	case []byte:
		gv, ok := got.([]byte)
		return ok && bytes.Equal(gv, w)
	case time.Time:
		gv, ok := got.(time.Time)
		if !ok {
			return false
		}
		return gv.Equal(w)
	default:
		return reflect.DeepEqual(got, want)
	}
}

// TestTTCRowsColumnTypeScanType verifies scan type mappings for all supported column types.
func TestTTCRowsColumnTypeScanType(t *testing.T) {
	cases := []struct {
		name  string
		dtype typeCommon.DtyType
		scale int8
		want  reflect.Type
	}{
		{name: "NUMBER as INT", dtype: typeCommon.DtyNum, scale: 0, want: reflect.TypeFor[int64]()},
		{name: "NUMBER as FLOAT", dtype: typeCommon.DtyNum, scale: NumberScaleFloatSentinel, want: reflect.TypeFor[float64]()},
		{name: "NUMBER as STRING", dtype: typeCommon.DtyNum, scale: 1, want: reflect.TypeFor[string]()},

		{name: "VARCHAR", dtype: typeCommon.DtyChr, want: reflect.TypeFor[string]()},
		{name: "CHAR", dtype: typeCommon.DtyAfc, want: reflect.TypeFor[string]()},

		{name: "BOOLEAN", dtype: typeCommon.DtyBol, want: reflect.TypeFor[bool]()},

		{name: "BINARY_FLOAT", dtype: typeCommon.DtyIbFloat, want: reflect.TypeFor[float64]()},
		{name: "BINARY_DOUBLE", dtype: typeCommon.DtyIbDouble, want: reflect.TypeFor[float64]()},

		{name: "INTERVAL YEAR TO MONTH", dtype: typeCommon.DtyIym, want: reflect.TypeFor[string]()},
		{name: "extended INTERVAL YEAR TO MONTH", dtype: typeCommon.DtyEiym, want: reflect.TypeFor[string]()},
		{name: "INTERVAL DAY TO SECOND", dtype: typeCommon.DtyIds, want: reflect.TypeFor[string]()},
		{name: "extended INTERVAL DAY TO SECOND", dtype: typeCommon.DtyEids, want: reflect.TypeFor[string]()},

		{name: "DATE", dtype: typeCommon.DtyDat, want: reflect.TypeFor[time.Time]()},
		{name: "extended DATE", dtype: typeCommon.DtyEdate, want: reflect.TypeFor[time.Time]()},

		{name: "TIMESTAMP", dtype: typeCommon.DtyStamp, want: reflect.TypeFor[time.Time]()},
		{name: "extended TIMESTAMP", dtype: typeCommon.DtyEstamp, want: reflect.TypeFor[time.Time]()},
		{name: "TIMESTAMP WITH TIME ZONE", dtype: typeCommon.DtyStz, want: reflect.TypeFor[time.Time]()},
		{name: "extended TIMESTAMP WITH TIME ZONE", dtype: typeCommon.DtyEstz, want: reflect.TypeFor[time.Time]()},
		{name: "TIMESTAMP WITH LOCAL TIME ZONE", dtype: typeCommon.DtySitz, want: reflect.TypeFor[time.Time]()},
		{name: "extended TIMESTAMP WITH LOCAL TIME ZONE", dtype: typeCommon.DtyEsitz, want: reflect.TypeFor[time.Time]()},

		{name: "RAW", dtype: typeCommon.DtyBin, want: reflect.TypeFor[[]byte]()},
		{name: "VECTOR", dtype: typeCommon.DtyVec, want: reflect.TypeFor[any]()},

		{name: "CLOB", dtype: typeCommon.DtyClob, want: reflect.TypeFor[string]()},
		{name: "BLOB", dtype: typeCommon.DtyBlob, want: reflect.TypeFor[[]byte]()},

		{name: "JSON", dtype: typeCommon.DtyJSON, want: reflect.TypeFor[json.JSON]()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := buildTestTTCRows(true, tc.dtype, tc.scale, nil)
			rows.shelf.RegisterCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))

			if got := rows.ColumnTypeScanType(0); got != tc.want {
				t.Fatalf("ColumnTypeScanType() = %v (%s), want %v (%s)",
					got, got.Kind(), tc.want, tc.want.Kind())
			}
		})
	}
}
