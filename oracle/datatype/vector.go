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
