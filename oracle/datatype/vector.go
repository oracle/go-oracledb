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
** is contributed to or provided by such licensors),
**
** without restriction, including without limitation the rights to copy, create
** derivative works of, display, perform, and distribute the Software and make,
** use, sell, offer for sale, import, export, have made, and have sold the
** Software and the Larger Work(s), and to sublicense the foregoing rights on
** either these or other terms.
**
** This license is subject to the following condition:
**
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

package datatype

import (
	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// VectorFloat64 represents a dense Oracle VECTOR(FLOAT64) bind value.
type VectorFloat64 []float64

// VectorFloat32 represents a dense Oracle VECTOR(FLOAT32) bind value.
type VectorFloat32 []float32

// VectorInt8 represents a dense Oracle VECTOR(INT8) bind value.
type VectorInt8 []int8

// VectorBinary represents a dense Oracle VECTOR(BINARY) bind value. Each byte
// stores eight dimensions in most-significant-bit-first order.
type VectorBinary []byte

// SparseVectorFloat64 represents a sparse VECTOR(FLOAT64) bind value.
// Unlike a dense slice, it omits zero-valued dimensions: [0, 5, 0, -2] is
// represented by Dimensions: 4, Indices: []uint32{1, 3}, Values: []float64{5, -2}.
// Dimensions is the total vector length; Indices are zero-based positions of
// Values, which contains only the non-zero dimensions.
type SparseVectorFloat64 struct {
	Dimensions uint32
	Indices    []uint32
	Values     []float64
}

// SparseVectorFloat32 represents a sparse VECTOR(FLOAT32) bind value.
// Unlike a dense slice, it stores only non-zero entries and their positions.
// Dimensions is the total vector length; Indices are zero-based positions of
// Values, which contains only the non-zero dimensions.
type SparseVectorFloat32 struct {
	Dimensions uint32
	Indices    []uint32
	Values     []float32
}

// SparseVectorInt8 represents a sparse VECTOR(INT8) bind value.
// Unlike a dense slice, it stores only non-zero entries and their positions.
// Dimensions is the total vector length; Indices are zero-based positions of
// Values, which contains only the non-zero dimensions.
type SparseVectorInt8 struct {
	Dimensions uint32
	Indices    []uint32
	Values     []int8
}

// SparseVectorBinary represents a sparse VECTOR(BINARY) bind value.
// Unlike packed dense bytes, it stores only the positions of one bits.
// Dimensions is the total vector length and Indices are the zero-based
// positions of its set bits. Sparse BINARY values are implicitly one.
type SparseVectorBinary struct {
	Dimensions uint32
	Indices    []uint32
}

// maxVectorDimensions bounds allocation and the supported VECTOR dimension count.
const maxVectorDimensions = 65535

// AsSparse converts a dense FLOAT64 vector to its sparse representation.
// A nil vector returns an error; a non-nil empty vector remains empty. Zero
// values, including negative zero, are omitted.
func (v VectorFloat64) AsSparse() (SparseVectorFloat64, error) {
	indices, values, err := sparseNumericVector(v)
	if err != nil {
		return SparseVectorFloat64{}, err
	}
	return SparseVectorFloat64{Dimensions: uint32(len(v)), Indices: indices, Values: values}, nil
}

// AsSparse converts a dense FLOAT32 vector to its sparse representation.
// A nil vector returns an error; a non-nil empty vector remains empty. Zero
// values, including negative zero, are omitted.
func (v VectorFloat32) AsSparse() (SparseVectorFloat32, error) {
	indices, values, err := sparseNumericVector(v)
	if err != nil {
		return SparseVectorFloat32{}, err
	}
	return SparseVectorFloat32{Dimensions: uint32(len(v)), Indices: indices, Values: values}, nil
}

// AsSparse converts a dense INT8 vector to its sparse representation.
// A nil vector returns an error; a non-nil empty vector remains empty.
func (v VectorInt8) AsSparse() (SparseVectorInt8, error) {
	indices, values, err := sparseNumericVector(v)
	if err != nil {
		return SparseVectorInt8{}, err
	}
	return SparseVectorInt8{Dimensions: uint32(len(v)), Indices: indices, Values: values}, nil
}

// AsSparse converts packed, most-significant-bit-first BINARY dimensions to
// sparse indices. It records each set bit at index byteIndex*8+bitIndex, with
// bitIndex zero denoting the highest bit. The result does not share storage
// with v. A nil vector or more than 65,528 dimensions returns an error.
func (v VectorBinary) AsSparse() (SparseVectorBinary, error) {
	common.Odl.Fine("Converting dense BINARY VECTOR to sparse", "byteLength", len(v))
	if v == nil {
		return SparseVectorBinary{}, vectorConversionError("AsSparse", driverCommon.ReasonInvalidValue, "non-nil-vector")
	}
	if len(v) > maxVectorDimensions/8 {
		return SparseVectorBinary{}, vectorConversionError("AsSparse", driverCommon.ReasonOutOfRange, "dimensions<=65528")
	}
	indices := make([]uint32, 0)
	for i, b := range v {
		for bit := 0; bit < 8; bit++ {
			if b&(0x80>>uint(bit)) != 0 {
				indices = append(indices, uint32(i*8+bit))
			}
		}
	}
	return SparseVectorBinary{Dimensions: uint32(len(v) * 8), Indices: indices}, nil
}

// AsDense expands a sparse FLOAT64 vector into a new dense vector. It returns
// an error for mismatched values, invalid indices, or too many dimensions.
func (v SparseVectorFloat64) AsDense() (VectorFloat64, error) {
	values, err := denseNumericVector(v.Dimensions, v.Indices, v.Values)
	return VectorFloat64(values), err
}

// AsDense expands a sparse FLOAT32 vector into a new dense vector. It returns
// an error for mismatched values, invalid indices, or too many dimensions.
func (v SparseVectorFloat32) AsDense() (VectorFloat32, error) {
	values, err := denseNumericVector(v.Dimensions, v.Indices, v.Values)
	return VectorFloat32(values), err
}

// AsDense expands a sparse INT8 vector into a new dense vector. It returns an
// error for mismatched values, invalid indices, or too many dimensions.
func (v SparseVectorInt8) AsDense() (VectorInt8, error) {
	values, err := denseNumericVector(v.Dimensions, v.Indices, v.Values)
	return VectorInt8(values), err
}

// AsDense expands a sparse BINARY vector into new packed, most-significant-bit-
// first bytes. Dimensions must be a multiple of eight and indices must be valid.
func (v SparseVectorBinary) AsDense() (VectorBinary, error) {
	common.Odl.Fine("Converting sparse BINARY VECTOR to dense", "dimensions", v.Dimensions, "storedValueCount", len(v.Indices))
	if v.Dimensions > maxVectorDimensions/8*8 || v.Dimensions%8 != 0 {
		return nil, vectorConversionError("AsDense", driverCommon.ReasonInvalidValue, "dimensions-multiple-of-8-and-<=65528")
	}
	if err := validateSparseIndices(v.Dimensions, v.Indices); err != nil {
		return nil, err
	}
	result := make(VectorBinary, int(v.Dimensions/8))
	for _, index := range v.Indices {
		result[index/8] |= 0x80 >> (index % 8)
	}
	return result, nil
}

// vectorNumber restricts numeric conversions to supported VECTOR element types.
type vectorNumber interface{ ~float64 | ~float32 | ~int8 }

// sparseNumericVector copies non-zero elements and their indices into new slices.
// It rejects nil input (SQL NULL) and dimensions outside the supported limit.
func sparseNumericVector[T vectorNumber](dense []T) ([]uint32, []T, error) {
	common.Odl.Fine("Converting dense numeric VECTOR to sparse", "dimensions", len(dense))
	if dense == nil {
		return nil, nil, vectorConversionError("AsSparse", driverCommon.ReasonInvalidValue, "non-nil-vector")
	}
	if len(dense) > maxVectorDimensions {
		return nil, nil, vectorConversionError("AsSparse", driverCommon.ReasonOutOfRange, "dimensions<=65535")
	}
	indices, values := make([]uint32, 0), make([]T, 0)
	for i, value := range dense {
		if value != 0 {
			indices = append(indices, uint32(i))
			values = append(values, value)
		}
	}
	return indices, values, nil
}

// denseNumericVector validates the sparse shape before allocating a zero-filled
// slice and copying each stored value to its dimension. Input slices are unchanged.
func denseNumericVector[T vectorNumber](dimensions uint32, indices []uint32, values []T) ([]T, error) {
	common.Odl.Fine("Converting sparse numeric VECTOR to dense", "dimensions", dimensions, "storedValueCount", len(indices))
	if dimensions > maxVectorDimensions {
		return nil, vectorConversionError("AsDense", driverCommon.ReasonOutOfRange, "dimensions<=65535")
	}
	if len(indices) != len(values) {
		return nil, vectorConversionError("AsDense", driverCommon.ReasonInvalidLength, "indices==values")
	}
	if err := validateSparseIndices(dimensions, indices); err != nil {
		return nil, err
	}
	result := make([]T, int(dimensions))
	for i, index := range indices {
		result[index] = values[i]
	}
	return result, nil
}

// validateSparseIndices requires unique, ascending zero-based positions that fit
// within dimensions, preventing ambiguous assignments and out-of-bounds writes.
func validateSparseIndices(dimensions uint32, indices []uint32) error {
	for i, index := range indices {
		if index >= dimensions || (i > 0 && index <= indices[i-1]) {
			return vectorConversionError("AsDense", driverCommon.ReasonInvalidValue, "strictly-increasing-indices<dimensions")
		}
	}
	return nil
}

// vectorConversionError reports failures using the driver's converter error code.
// These standalone methods have no connector locale, so messages default to English.
func vectorConversionError(operation, reason, expected string) error {
	common.Odl.Debug("VECTOR conversion failed", "operation", operation, "reason", reason, "expected", expected)
	return common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, "VECTOR", operation, reason, expected)
}
