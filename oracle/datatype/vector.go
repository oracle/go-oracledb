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

import "fmt"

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
// Dimensions is the total vector length; Indices are zero-based positions of
// Values, which contains only the non-zero dimensions.
type SparseVectorFloat64 struct {
	Dimensions uint32
	Indices    []uint32
	Values     []float64
}

// SparseVectorFloat32 represents a sparse VECTOR(FLOAT32) bind value.
// Dimensions is the total vector length; Indices are zero-based positions of
// Values, which contains only the non-zero dimensions.
type SparseVectorFloat32 struct {
	Dimensions uint32
	Indices    []uint32
	Values     []float32
}

// SparseVectorInt8 represents a sparse VECTOR(INT8) bind value.
// Dimensions is the total vector length; Indices are zero-based positions of
// Values, which contains only the non-zero dimensions.
type SparseVectorInt8 struct {
	Dimensions uint32
	Indices    []uint32
	Values     []int8
}

// SparseVectorBinary represents a sparse VECTOR(BINARY) bind value.
// Dimensions is the total vector length and Indices are the zero-based
// positions of its set bits. Sparse BINARY values are implicitly one.
type SparseVectorBinary struct {
	Dimensions uint32
	Indices    []uint32
}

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
// sparse indices. A nil vector returns an error.
func (v VectorBinary) AsSparse() (SparseVectorBinary, error) {
	if v == nil {
		return SparseVectorBinary{}, fmt.Errorf("cannot convert a nil vector to sparse")
	}
	if len(v) > maxVectorDimensions/8 {
		return SparseVectorBinary{}, fmt.Errorf("binary vector dimensions exceed %d", maxVectorDimensions/8*8)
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
	if v.Dimensions > maxVectorDimensions/8*8 || v.Dimensions%8 != 0 {
		return nil, fmt.Errorf("binary vector dimensions must be a multiple of 8 and at most %d", maxVectorDimensions/8*8)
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

type vectorNumber interface{ ~float64 | ~float32 | ~int8 }

func sparseNumericVector[T vectorNumber](dense []T) ([]uint32, []T, error) {
	if dense == nil {
		return nil, nil, fmt.Errorf("cannot convert a nil vector to sparse")
	}
	if len(dense) > maxVectorDimensions {
		return nil, nil, fmt.Errorf("vector dimensions exceed %d", maxVectorDimensions)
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

func denseNumericVector[T vectorNumber](dimensions uint32, indices []uint32, values []T) ([]T, error) {
	if dimensions > maxVectorDimensions {
		return nil, fmt.Errorf("vector dimensions exceed %d", maxVectorDimensions)
	}
	if len(indices) != len(values) {
		return nil, fmt.Errorf("sparse vector indices and values have different lengths")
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

func validateSparseIndices(dimensions uint32, indices []uint32) error {
	for i, index := range indices {
		if index >= dimensions || (i > 0 && index <= indices[i-1]) {
			return fmt.Errorf("sparse vector indices must be strictly increasing and less than the dimension count")
		}
	}
	return nil
}
