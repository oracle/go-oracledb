/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package converters

import (
	"bytes"
	"database/sql/driver"
	"reflect"
	"testing"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/oracle/datatype"
)

// TestSparseVectorEnvelope verifies the header and sparse fields independently
// of DecodeVector, so a matching encoder/decoder mistake cannot hide a wire change.
func TestSparseVectorEnvelope(t *testing.T) {
	value := datatype.SparseVectorFloat64{Dimensions: 8, Indices: []uint32{0, 7}, Values: []float64{1.25, -2.5}}
	got, err := EncodeSparseVectorFloat64(value)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0xdb, 0x02, 0x00, 0x32, 0x03, 0x00, 0x00, 0x00, 0x08,
		0, 0, 0, 0, 0, 0, 0, 0, // reserved norm
		0x00, 0x02, // number of stored values
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x07,
		0xbf, 0xf4, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x3f, 0xfb, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("sparse envelope = %x, want %x", got, want)
	}
}

// TestSparseVectorRoundTrip verifies sparse envelopes for every supported format.
func TestSparseVectorRoundTrip(t *testing.T) {
	tests := []struct {
		name   string
		value  driver.Value
		encode func(driver.Value) (driverCommon.B1Array, error)
	}{
		{"float64", datatype.SparseVectorFloat64{Dimensions: 8, Indices: []uint32{0, 7}, Values: []float64{1.25, -2.5}}, EncodeSparseVectorFloat64},
		{"float32", datatype.SparseVectorFloat32{Dimensions: 8, Indices: []uint32{1, 5}, Values: []float32{2.5, -3.25}}, EncodeSparseVectorFloat32},
		{"int8", datatype.SparseVectorInt8{Dimensions: 8, Indices: []uint32{2, 6}, Values: []int8{-2, 7}}, EncodeSparseVectorInt8},
		{"binary", datatype.SparseVectorBinary{Dimensions: 8, Indices: []uint32{0, 4, 7}}, EncodeSparseVectorBinary},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := tc.encode(tc.value)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeVector(wire)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.value) {
				t.Fatalf("got %#v, want %#v", got, tc.value)
			}
			for i := 1; i < len(wire); i++ {
				if _, err := DecodeVector(wire[:i]); err == nil {
					t.Fatalf("accepted truncated payload at %d/%d", i, len(wire))
				}
			}
		})
	}
}
