/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package datatype

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/oracle/go-oracledb/v26/internal/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	"golang.org/x/text/language"
)

// TestVectorConversionOracleErrors verifies failures expose SQLError codes and
// can be localized without a database connection or a TTC shelf.
func TestVectorConversionOracleErrors(t *testing.T) {
	_, nilNumeric := VectorFloat32(nil).AsSparse()
	_, nilBinary := VectorBinary(nil).AsSparse()
	_, largeNumeric := make(VectorInt8, maxVectorDimensions+1).AsSparse()
	_, largeBinary := make(VectorBinary, maxVectorDimensions/8+1).AsSparse()
	_, binaryDimensions := (SparseVectorBinary{Dimensions: 9}).AsDense()
	_, numericDimensions := (SparseVectorInt8{Dimensions: maxVectorDimensions + 1}).AsDense()
	_, lengths := (SparseVectorFloat64{Dimensions: 2, Indices: []uint32{1}}).AsDense()
	_, indices := (SparseVectorFloat32{Dimensions: 2, Indices: []uint32{2}, Values: []float32{1}}).AsDense()
	localizer := common.NewLocalizationService(language.French)
	for i, err := range []error{nilNumeric, nilBinary, largeNumeric, largeBinary, binaryDimensions, numericDimensions, lengths, indices} {
		var sqlErr oracleErrors.SQLError
		if !errors.As(err, &sqlErr) || sqlErr.ErrorCode() != string(oracleErrors.ConverterExpectedFormat) {
			t.Fatalf("case %d: expected converter SQLError, got %v", i, err)
		}
		if message := localizer.LocalizeError(err).Error(); !strings.Contains(message, "convertisseur") || strings.Contains(message, "%!") {
			t.Errorf("case %d: malformed or untranslated error: %s", i, message)
		}
	}
}

// TestVectorConversions checks dense/sparse round trips, including packed bits.
func TestVectorConversions(t *testing.T) {
	t.Run("float64", func(t *testing.T) {
		dense := VectorFloat64{0, 2.5, 0, -1.25}
		sparse, err := dense.AsSparse()
		want := SparseVectorFloat64{Dimensions: 4, Indices: []uint32{1, 3}, Values: []float64{2.5, -1.25}}
		if err != nil || !reflect.DeepEqual(sparse, want) {
			t.Fatalf("AsSparse = %#v, %v; want %#v", sparse, err, want)
		}
		got, err := sparse.AsDense()
		if err != nil || !reflect.DeepEqual(got, dense) {
			t.Fatalf("AsDense = %#v, %v; want %#v", got, err, dense)
		}
	})
	t.Run("float32", func(t *testing.T) {
		dense := VectorFloat32{0, 3, -4}
		sparse, err := dense.AsSparse()
		if err != nil {
			t.Fatal(err)
		}
		got, err := sparse.AsDense()
		if err != nil || !reflect.DeepEqual(got, dense) {
			t.Fatalf("AsDense = %#v, %v; want %#v", got, err, dense)
		}
	})
	t.Run("int8", func(t *testing.T) {
		dense := VectorInt8{0, -128, 0, 127}
		sparse, err := dense.AsSparse()
		if err != nil {
			t.Fatal(err)
		}
		got, err := sparse.AsDense()
		if err != nil || !reflect.DeepEqual(got, dense) {
			t.Fatalf("AsDense = %#v, %v; want %#v", got, err, dense)
		}
	})
	t.Run("binary", func(t *testing.T) {
		dense := VectorBinary{0x81, 0x40}
		sparse, err := dense.AsSparse()
		want := SparseVectorBinary{Dimensions: 16, Indices: []uint32{0, 7, 9}}
		if err != nil || !reflect.DeepEqual(sparse, want) {
			t.Fatalf("AsSparse = %#v, %v; want %#v", sparse, err, want)
		}
		got, err := sparse.AsDense()
		if err != nil || !reflect.DeepEqual(got, dense) {
			t.Fatalf("AsDense = %#v, %v; want %#v", got, err, dense)
		}
	})
}

// TestVectorConversionValidation covers NULL, limits, and malformed sparse values.
func TestVectorConversionValidation(t *testing.T) {
	if _, err := VectorFloat64(nil).AsSparse(); err == nil {
		t.Error("nil numeric vector accepted")
	}
	if _, err := VectorBinary(nil).AsSparse(); err == nil {
		t.Error("nil binary vector accepted")
	}
	if _, err := make(VectorInt8, maxVectorDimensions+1).AsSparse(); err == nil {
		t.Error("oversized numeric vector accepted")
	}
	if _, err := make(VectorBinary, maxVectorDimensions/8+1).AsSparse(); err == nil {
		t.Error("oversized binary vector accepted")
	}
	for _, v := range []SparseVectorFloat64{
		{Dimensions: 2, Indices: []uint32{0}, Values: nil},
		{Dimensions: 2, Indices: []uint32{2}, Values: []float64{1}},
		{Dimensions: 3, Indices: []uint32{1, 1}, Values: []float64{1, 2}},
		{Dimensions: 3, Indices: []uint32{2, 1}, Values: []float64{1, 2}},
		{Dimensions: maxVectorDimensions + 1},
	} {
		if _, err := v.AsDense(); err == nil {
			t.Errorf("invalid sparse vector accepted: %#v", v)
		}
	}
	for _, v := range []SparseVectorBinary{
		{Dimensions: 9},
		{Dimensions: 8, Indices: []uint32{8}},
		{Dimensions: 8, Indices: []uint32{1, 1}},
	} {
		if _, err := v.AsDense(); err == nil {
			t.Errorf("invalid sparse binary vector accepted: %#v", v)
		}
	}
	if sparse, err := (VectorFloat64{}).AsSparse(); err != nil || sparse.Dimensions != 0 || sparse.Indices == nil || sparse.Values == nil {
		t.Errorf("empty vector = %#v, %v", sparse, err)
	}
	if dense, err := (SparseVectorFloat64{}).AsDense(); err != nil || dense == nil || len(dense) != 0 {
		t.Errorf("empty sparse vector = %#v, %v", dense, err)
	}
	sparse, err := (VectorFloat64{math.Copysign(0, -1), math.NaN()}).AsSparse()
	if err != nil || !reflect.DeepEqual(sparse.Indices, []uint32{1}) || !math.IsNaN(sparse.Values[0]) {
		t.Errorf("negative zero/NaN = %#v, %v", sparse, err)
	}
}
