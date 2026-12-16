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

package converters

import (
	"database/sql/driver"
	"encoding/binary"
	"math"
	"strconv"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/oracle/datatype"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

const (
	// vectorTypeName identifies this converter in driver errors.
	vectorTypeName = "VECTOR"
	// maxVectorDimensions is Oracle's largest supported dense numeric VECTOR dimension count.
	maxVectorDimensions = 65535
	// maxVectorBinaryDimensions is the largest supported dense BINARY VECTOR dimension count.
	maxVectorBinaryDimensions = 65528

	// vectorMagic identifies a VECTOR envelope.
	vectorMagic = 0xDB
	// vectorVersionDense is the dense VECTOR envelope version supported here.
	vectorVersionDense = 0
	// vectorVersionSparse identifies the sparse VECTOR envelope format.
	vectorVersionSparse = 2
	// vectorBaseHeaderLength is the header size without the optional norm field.
	vectorBaseHeaderLength = 9
	// vectorFloat64Length is the size of a FLOAT64 value.
	vectorFloat64Length = 8
	// vectorFloat32Length is the size of a FLOAT32 value.
	vectorFloat32Length = 4
	// vectorNormLength is the size of the reserved norm field.
	vectorNormLength = vectorFloat64Length
	// VectorHeaderLength is the encoded dense VECTOR header, including the reserved norm field.
	VectorHeaderLength = vectorBaseHeaderLength + vectorNormLength
	// vectorBitsPerByte is the number of BINARY dimensions packed into one byte.
	vectorBitsPerByte = 8
	// vectorSparseCountLength is the UB2 count preceding sparse indices.
	vectorSparseCountLength = 2
	// vectorSparseIndexLength is the UB4 width of each zero-based sparse index.
	vectorSparseIndexLength = 4

	// vectorFlagLittle indicates little-endian floating-point dimension bytes.
	vectorFlagLittle = 0x0001
	// vectorFlagNorm indicates norm metadata is present.
	vectorFlagNorm = 0x0002
	// vectorFlagIEEE indicates IEEE-754 rather than Oracle ordered floating-point bytes.
	vectorFlagIEEE = 0x0008
	// vectorFlagNormSource indicates a reserved norm field is present.
	vectorFlagNormSource = 0x0010
	// vectorFlagSparse identifies a sparse VECTOR.
	vectorFlagSparse = 0x0020
	// vectorFlagOptional indicates unsupported optional envelope flags.
	vectorFlagOptional = 0x8000

	// vectorTypeFloat32 identifies FLOAT32 dimensions.
	vectorTypeFloat32 = 0x02
	// vectorTypeFloat64 identifies FLOAT64 dimensions.
	vectorTypeFloat64 = 0x03
	// vectorTypeInt8 identifies INT8 dimensions.
	vectorTypeInt8 = 0x04
	// vectorTypeBinary identifies packed BINARY dimensions.
	vectorTypeBinary = 0x05
)

/*
EncodeVectorFloat64 encodes datatype.VectorFloat64 as a dense Oracle VECTOR(FLOAT64).

Input:
  - v: A datatype.VectorFloat64. A typed nil value represents SQL NULL.

Output:
  - The complete VECTOR envelope and dimensions in Oracle's ordered binary format.
  - An error when v exceeds the dense VECTOR dimension limit.
*/
func EncodeVectorFloat64(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.VectorFloat64)
	if values == nil {
		return nil, nil
	}
	if err := validateDenseVector(len(values), vectorTypeFloat64); err != nil {
		return nil, err
	}
	out := newVectorEnvelope(len(values)*vectorFloat64Length, vectorVersionDense, vectorFlagNorm|vectorFlagNormSource, vectorTypeFloat64, uint32(len(values)))
	for i, value := range values {
		start := VectorHeaderLength + i*vectorFloat64Length
		putOracleBinaryDouble(out[start:start+vectorFloat64Length], value)
	}
	return out, nil
}

/*
EncodeVectorFloat32 encodes datatype.VectorFloat32 as a dense Oracle VECTOR(FLOAT32).

Input:
  - v: A datatype.VectorFloat32. A typed nil value represents SQL NULL.

Output:
  - The complete VECTOR envelope and dimensions in Oracle's ordered binary format.
  - An error when v exceeds the dense VECTOR dimension limit.
*/
func EncodeVectorFloat32(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.VectorFloat32)
	if values == nil {
		return nil, nil
	}
	if err := validateDenseVector(len(values), vectorTypeFloat32); err != nil {
		return nil, err
	}
	out := newVectorEnvelope(len(values)*vectorFloat32Length, vectorVersionDense, vectorFlagNorm|vectorFlagNormSource, vectorTypeFloat32, uint32(len(values)))
	for i, value := range values {
		start := VectorHeaderLength + i*vectorFloat32Length
		putOracleBinaryFloat(out[start:start+vectorFloat32Length], value)
	}
	return out, nil
}

/*
EncodeVectorInt8 encodes datatype.VectorInt8 as a dense Oracle VECTOR(INT8).

Input:
  - v: A datatype.VectorInt8. A typed nil value represents SQL NULL.

Output:
  - The complete VECTOR envelope and one signed byte per dimension.
  - An error when v exceeds the dense VECTOR dimension limit.
*/
func EncodeVectorInt8(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.VectorInt8)
	if values == nil {
		return nil, nil
	}
	if err := validateDenseVector(len(values), vectorTypeInt8); err != nil {
		return nil, err
	}
	out := newVectorEnvelope(len(values), vectorVersionDense, vectorFlagNorm|vectorFlagNormSource, vectorTypeInt8, uint32(len(values)))
	for i, value := range values {
		out[VectorHeaderLength+i] = byte(value)
	}
	return out, nil
}

/*
EncodeVectorBinary encodes datatype.VectorBinary as a dense Oracle VECTOR(BINARY).

Input:
  - v: Packed dimensions in datatype.VectorBinary, with eight dimensions per byte.
    A typed nil value represents SQL NULL.

Output:
  - The complete VECTOR envelope and packed dimension bytes.
  - An error when v exceeds the dense VECTOR dimension limit.
*/
func EncodeVectorBinary(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.VectorBinary)
	if values == nil {
		return nil, nil
	}
	if err := validateDenseVector(len(values), vectorTypeBinary); err != nil {
		return nil, err
	}
	out := newVectorEnvelope(len(values), vectorVersionDense, vectorFlagNormSource, vectorTypeBinary, uint32(len(values))*vectorBitsPerByte)
	copy(out[VectorHeaderLength:], values)
	return out, nil
}

// EncodeSparseVectorFloat64 encodes a sparse FLOAT64 VECTOR.
func EncodeSparseVectorFloat64(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.SparseVectorFloat64)
	if err := validateSparseVector(values.Dimensions, values.Indices, len(values.Values)); err != nil {
		return nil, err
	}
	out := makeSparseVectorBuffer(vectorTypeFloat64, values.Dimensions, len(values.Indices), len(values.Values)*vectorFloat64Length, vectorFlagNorm|vectorFlagNormSource)
	offset := writeSparseVectorIndices(out, values.Indices)
	for _, value := range values.Values {
		putOracleBinaryDouble(out[offset:offset+vectorFloat64Length], value)
		offset += vectorFloat64Length
	}
	return out, nil
}

// EncodeSparseVectorFloat32 encodes a sparse FLOAT32 VECTOR.
func EncodeSparseVectorFloat32(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.SparseVectorFloat32)
	if err := validateSparseVector(values.Dimensions, values.Indices, len(values.Values)); err != nil {
		return nil, err
	}
	out := makeSparseVectorBuffer(vectorTypeFloat32, values.Dimensions, len(values.Indices), len(values.Values)*vectorFloat32Length, vectorFlagNorm|vectorFlagNormSource)
	offset := writeSparseVectorIndices(out, values.Indices)
	for _, value := range values.Values {
		putOracleBinaryFloat(out[offset:offset+vectorFloat32Length], value)
		offset += vectorFloat32Length
	}
	return out, nil
}

// EncodeSparseVectorInt8 encodes a sparse INT8 VECTOR.
func EncodeSparseVectorInt8(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.SparseVectorInt8)
	if err := validateSparseVector(values.Dimensions, values.Indices, len(values.Values)); err != nil {
		return nil, err
	}
	out := makeSparseVectorBuffer(vectorTypeInt8, values.Dimensions, len(values.Indices), len(values.Values), vectorFlagNorm|vectorFlagNormSource)
	offset := writeSparseVectorIndices(out, values.Indices)
	for _, value := range values.Values {
		out[offset] = byte(value)
		offset++
	}
	return out, nil
}

// EncodeSparseVectorBinary encodes a sparse BINARY VECTOR.
func EncodeSparseVectorBinary(v driver.Value) (driverCommon.B1Array, error) {
	values := v.(datatype.SparseVectorBinary)
	if err := validateSparseVector(values.Dimensions, values.Indices, len(values.Indices)); err != nil {
		return nil, err
	}
	out := makeSparseVectorBuffer(vectorTypeBinary, values.Dimensions, len(values.Indices), 0, vectorFlagNormSource)
	writeSparseVectorIndices(out, values.Indices)
	return out, nil
}

// makeSparseVectorBuffer reserves the shared header followed by a UB2 stored-
// value count, count UB4 indices, and valueLength bytes of dimension values.
func makeSparseVectorBuffer(typeCode byte, dimensions uint32, count, valueLength int, flags uint16) driverCommon.B1Array {
	return newVectorEnvelope(vectorSparseCountLength+count*vectorSparseIndexLength+valueLength, vectorVersionSparse, vectorFlagSparse|flags, typeCode, dimensions)
}

// writeSparseVectorIndices writes the stored-value count and zero-based indices
// in big-endian order, returning the offset where dimension values begin.
func writeSparseVectorIndices(out driverCommon.B1Array, indices []uint32) int {
	offset := VectorHeaderLength
	binary.BigEndian.PutUint16(out[offset:offset+vectorSparseCountLength], uint16(len(indices)))
	offset += vectorSparseCountLength
	for _, index := range indices {
		binary.BigEndian.PutUint32(out[offset:offset+vectorSparseIndexLength], index)
		offset += vectorSparseIndexLength
	}
	return offset
}

// validateDenseVector checks that the value count fits the VECTOR dimension limit.
// valueCount is the slice length; each BINARY byte contains eight dimensions.
func validateDenseVector(valueCount int, typeCode byte) error {
	limit := maxVectorDimensions
	if typeCode == vectorTypeBinary {
		limit = maxVectorBinaryDimensions / vectorBitsPerByte
	}
	if valueCount > limit {
		common.Odl.Warn("Dense VECTOR exceeds dimension limit", "type", typeCode, "valueCount", valueCount, "limit", limit)
		return common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Encode", driverCommon.ReasonOutOfRange, "dimension-count")
	}
	return nil
}

// validateSparseVector checks envelope limits and matching index/value counts.
// Index ordering and range are validated by Oracle when the value is bound.
func validateSparseVector(dimensions uint32, indices []uint32, valuesLength int) error {
	if dimensions > maxVectorDimensions || len(indices) > maxVectorDimensions {
		common.Odl.Warn("Sparse VECTOR exceeds envelope limits", "dimensions", dimensions, "indexCount", len(indices))
		return common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Encode", driverCommon.ReasonOutOfRange, "dimension-count")
	}
	if len(indices) != valuesLength {
		common.Odl.Warn("Sparse VECTOR index/value count mismatch", "indexCount", len(indices), "valueCount", valuesLength)
		return common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Encode", driverCommon.ReasonInvalidLength, "indices==values")
	}
	return nil
}

// newVectorEnvelope allocates an encoded value and initializes its common header.
func newVectorEnvelope(payloadLength int, version byte, flags uint16, typeCode byte, dimensions uint32) driverCommon.B1Array {
	common.Odl.Fine("Encoding VECTOR envelope", "version", version, "type", typeCode, "dimensions", dimensions, "payloadLength", payloadLength)
	out := make(driverCommon.B1Array, VectorHeaderLength+payloadLength)
	writeVectorHeader(out, version, flags, typeCode, dimensions)
	return out
}

/*
writeVectorHeader writes the fixed VECTOR envelope header and reserved norm field.

Input:
  - out: Storage for the complete header.
  - version, flags, typeCode, dimensions: The VECTOR envelope fields.

Output:
  - The header bytes are written into out. The reserved norm field is zeroed.
*/
func writeVectorHeader(out []byte, version byte, flags uint16, typeCode byte, dimensions uint32) {
	out[0] = vectorMagic
	out[1] = version
	binary.BigEndian.PutUint16(out[2:4], flags)
	out[4] = typeCode
	binary.BigEndian.PutUint32(out[5:9], dimensions)
	// TTC clients reserve this FLOAT64-sized field. For numeric vectors,
	// NORM|NORMSRC asks the database to compute the norm; BINARY reserves the
	// field with NORMSRC because a BINARY vector has no norm. A zero value is
	// therefore intentional, not an encoded norm calculated by this driver.
	clear(out[vectorBaseHeaderLength:VectorHeaderLength])
}

/*
DecodeVector validates and decodes one complete Oracle VECTOR envelope.

Input:
  - data: The raw VECTOR bytes. A nil slice represents SQL NULL. An empty,
    non-nil slice is invalid because an empty vector still has its header.

Output:
  - []float64, []float32, []int8, or packed []byte according to the type code.
  - An error when the envelope, flags, dimensions, or payload are unsupported.
*/
func DecodeVector(data driverCommon.B1Array) (driver.Value, error) {
	if data == nil {
		common.Odl.Fine("Decoding NULL VECTOR")
		return nil, nil
	}
	if len(data) < vectorBaseHeaderLength {
		common.Odl.Warn("VECTOR header is too short", "actualLength", len(data), "minimumLength", vectorBaseHeaderLength)
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, ">="+strconv.Itoa(vectorBaseHeaderLength))
	}
	reader := driverCommon.NewReadBuffer(data, driverCommon.BIG_ENDIAN)
	magic, err := reader.ReadUB1()
	if err != nil {
		return nil, err
	}
	if magic != vectorMagic {
		common.Odl.Warn("Invalid VECTOR envelope signature", "magic", magic)
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidFormat, "magic=0xDB")
	}
	version, err := reader.ReadUB1()
	if err != nil {
		return nil, err
	}
	flags, err := reader.ReadUB2()
	if err != nil {
		return nil, err
	}
	typeCode, err := reader.ReadUB1()
	if err != nil {
		return nil, err
	}
	dimensionCount, err := reader.ReadUB4()
	if err != nil {
		return nil, err
	}
	common.Odl.Fine("Decoding VECTOR envelope", "version", version, "flags", flags, "type", typeCode, "dimensions", dimensionCount, "envelopeLength", len(data))

	if flags&vectorFlagOptional != 0 {
		common.Odl.Warn("Unsupported VECTOR optional flags", "flags", flags)
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidFormat, "optional-flags-unsupported")
	}
	payloadOffset := reader.Position()
	if flags&(vectorFlagNorm|vectorFlagNormSource) != 0 {
		// Either flag indicates that the reserved norm field is present.
		payloadOffset += vectorNormLength
	}
	if flags&vectorFlagSparse != 0 {
		if version != vectorVersionSparse {
			return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidValue, "sparse-version=2")
		}
		if payloadOffset > len(data) {
			return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, "sparse-header")
		}
		return decodeSparseVector(data[payloadOffset:], byte(typeCode), uint32(dimensionCount), uint16(flags))
	}
	if version != vectorVersionDense {
		common.Odl.Warn("Unsupported VECTOR envelope version", "version", version)
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidValue, "version=0")
	}
	return decodeDenseVector(reader, payloadOffset, byte(typeCode), uint32(dimensionCount), uint16(flags))
}

// decodeDenseVector validates and decodes the dimensions following the shared header.
func decodeDenseVector(reader *driverCommon.ReadBuffer, payloadOffset int, typeCode byte, dimensions uint32, flags uint16) (driver.Value, error) {
	valueBytes, err := vectorValueLength(typeCode, dimensions)
	if err != nil {
		common.Odl.Warn("Invalid VECTOR dimensions or type", "type", typeCode, "dimensions", dimensions, "error", err)
		return nil, err
	}
	expected := payloadOffset + valueBytes
	if reader.Size() != expected {
		common.Odl.Warn("VECTOR payload length mismatch", "actualLength", reader.Size(), "expectedLength", expected)
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, "=="+strconv.Itoa(expected))
	}

	if err := reader.Seek(payloadOffset - reader.Position()); err != nil {
		return nil, err
	}
	payload, err := reader.ReadBytes(valueBytes)
	if err != nil {
		return nil, err
	}
	switch typeCode {
	case vectorTypeFloat64:
		return decodeVectorFloat64(payload, dimensions, flags)
	case vectorTypeFloat32:
		return decodeVectorFloat32(payload, dimensions, flags)
	case vectorTypeInt8:
		return decodeVectorInt8(payload, dimensions), nil
	case vectorTypeBinary:
		return append([]byte(nil), payload...), nil
	}
	return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidFormat, "type=2|3|4|5")
}

// decodeSparseVector reads a UB2 count, that many UB4 indices, and the stored
// values. BINARY has no values section: every stored index represents a set bit.
func decodeSparseVector(payload []byte, typeCode byte, dimensions uint32, flags uint16) (driver.Value, error) {
	if dimensions > maxVectorDimensions {
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonOutOfRange, "dimension-count")
	}
	if len(payload) < vectorSparseCountLength {
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, ">=2")
	}
	count := int(binary.BigEndian.Uint16(payload[:vectorSparseCountLength]))
	common.Odl.Fine("Decoding sparse VECTOR payload", "type", typeCode, "dimensions", dimensions, "storedValueCount", count, "payloadLength", len(payload))
	offset := vectorSparseCountLength + count*vectorSparseIndexLength
	if len(payload) < offset {
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, "sparse-indices")
	}
	indices := make([]uint32, count)
	for i := range indices {
		start := vectorSparseCountLength + i*vectorSparseIndexLength
		indices[i] = binary.BigEndian.Uint32(payload[start : start+vectorSparseIndexLength])
	}
	valueBytes, err := vectorSparseValueLength(typeCode, count)
	if err != nil {
		return nil, err
	}
	if len(payload) != offset+valueBytes {
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, "sparse-values")
	}
	values := payload[offset:]
	switch typeCode {
	case vectorTypeFloat64:
		decoded, err := decodeVectorFloat64(values, uint32(count), flags)
		if err != nil {
			return nil, err
		}
		return datatype.SparseVectorFloat64{Dimensions: dimensions, Indices: indices, Values: decoded}, nil
	case vectorTypeFloat32:
		decoded, err := decodeVectorFloat32(values, uint32(count), flags)
		if err != nil {
			return nil, err
		}
		return datatype.SparseVectorFloat32{Dimensions: dimensions, Indices: indices, Values: decoded}, nil
	case vectorTypeInt8:
		return datatype.SparseVectorInt8{Dimensions: dimensions, Indices: indices, Values: decodeVectorInt8(values, uint32(count))}, nil
	case vectorTypeBinary:
		return datatype.SparseVectorBinary{Dimensions: dimensions, Indices: indices}, nil
	default:
		return nil, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidFormat, "unknown-type")
	}
}

// vectorSparseValueLength returns bytes for the stored values, excluding indices.
// Sparse BINARY stores only indices, so its value length is zero.
func vectorSparseValueLength(typeCode byte, count int) (int, error) {
	switch typeCode {
	case vectorTypeFloat64:
		return count * vectorFloat64Length, nil
	case vectorTypeFloat32:
		return count * vectorFloat32Length, nil
	case vectorTypeInt8:
		return count, nil
	case vectorTypeBinary:
		return 0, nil
	default:
		return 0, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidFormat, "unknown-type")
	}
}

/*
vectorValueLength returns the payload length implied by a VECTOR type and dimension count.

Input:
  - typeCode: The VECTOR element type code.
  - dimensions: The declared dense dimension count.

Output:
  - The payload size in bytes, or an error for an unsupported type or invalid count.
*/
func vectorValueLength(typeCode byte, dimensions uint32) (int, error) {
	maxDimensions := uint32(maxVectorDimensions)
	switch typeCode {
	case vectorTypeFloat64:
		if dimensions <= maxDimensions {
			return int(dimensions) * vectorFloat64Length, nil
		}
	case vectorTypeFloat32:
		if dimensions <= maxDimensions {
			return int(dimensions) * vectorFloat32Length, nil
		}
	case vectorTypeInt8:
		if dimensions <= maxDimensions {
			return int(dimensions), nil
		}
	case vectorTypeBinary:
		maxDimensions = maxVectorBinaryDimensions
		if dimensions > maxDimensions {
			break
		}
		if dimensions%vectorBitsPerByte != 0 {
			return 0, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidValue, "binary-dimension-count-multiple-of-8")
		}
		return int(dimensions / vectorBitsPerByte), nil
	default:
		return 0, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidFormat, "unknown-type")
	}
	return 0, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonOutOfRange, "dimension-count")
}

/*
decodeVectorFloat64 decodes a FLOAT64 payload.

Input:
  - payload: Exactly dimensions * vectorFloat64Length encoded bytes.
  - dimensions: Number of FLOAT64 values in payload.
  - flags: VECTOR byte-order and IEEE representation flags.

Output:
  - The decoded values or an error when an individual dimension is malformed.
*/
func decodeVectorFloat64(payload []byte, dimensions uint32, flags uint16) ([]float64, error) {
	out := make([]float64, dimensions)
	reader := driverCommon.NewReadBuffer(payload, vectorByteOrder(flags))
	for i := range out {
		value, err := readVectorFloat64(reader, flags)
		if err != nil {
			return nil, err
		}
		out[i] = value
	}
	return out, nil
}

/*
decodeVectorFloat32 decodes a FLOAT32 payload.

Input:
  - payload: Exactly dimensions * vectorFloat32Length encoded bytes.
  - dimensions: Number of FLOAT32 values in payload.
  - flags: VECTOR byte-order and IEEE representation flags.

Output:
  - The decoded values or an error when an individual dimension is malformed.
*/
func decodeVectorFloat32(payload []byte, dimensions uint32, flags uint16) ([]float32, error) {
	out := make([]float32, dimensions)
	reader := driverCommon.NewReadBuffer(payload, vectorByteOrder(flags))
	for i := range out {
		value, err := readVectorFloat32(reader, flags)
		if err != nil {
			return nil, err
		}
		out[i] = value
	}
	return out, nil
}

/*
decodeVectorInt8 decodes an INT8 payload.

Input:
  - payload: One signed byte per declared dimension.
  - dimensions: Number of INT8 values in payload.

Output:
  - The decoded values.
*/
func decodeVectorInt8(payload []byte, dimensions uint32) []int8 {
	out := make([]int8, dimensions)
	for i := range out {
		out[i] = int8(payload[i])
	}
	return out
}

/*
decodeFloat64Dimension decodes one FLOAT64 dimension.

Input:
  - raw: Exactly vectorFloat64Length bytes.
  - flags: VECTOR byte-order and IEEE representation flags.

Output:
  - The decoded value or an error when raw has an invalid width.
*/
func decodeFloat64Dimension(raw []byte, flags uint16) (float64, error) {
	if len(raw) != 8 {
		return 0, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, 8)
	}
	return readVectorFloat64(driverCommon.NewReadBuffer(raw, vectorByteOrder(flags)), flags)
}

/*
decodeFloat32Dimension decodes one FLOAT32 dimension.

Input:
  - raw: Exactly vectorFloat32Length bytes.
  - flags: VECTOR byte-order and IEEE representation flags.

Output:
  - The decoded value or an error when raw has an invalid width.
*/
func decodeFloat32Dimension(raw []byte, flags uint16) (float32, error) {
	if len(raw) != 4 {
		return 0, common.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, vectorTypeName, "Decode", driverCommon.ReasonInvalidLength, 4)
	}
	return readVectorFloat32(driverCommon.NewReadBuffer(raw, vectorByteOrder(flags)), flags)
}

// vectorByteOrder selects the byte order used for numeric dimensions.
func vectorByteOrder(flags uint16) driverCommon.ByteOrder {
	if flags&vectorFlagLittle != 0 {
		return driverCommon.LITTLE_ENDIAN
	}
	return driverCommon.BIG_ENDIAN
}

// readVectorFloat64 reads one dimension and applies the selected representation.
func readVectorFloat64(reader *driverCommon.ReadBuffer, flags uint16) (float64, error) {
	bits, err := reader.ReadUB8()
	if err != nil {
		return 0, err
	}
	if flags&vectorFlagIEEE != 0 {
		return math.Float64frombits(uint64(bits)), nil
	}
	var ordered [vectorFloat64Length]byte
	binary.BigEndian.PutUint64(ordered[:], uint64(bits))
	return DecodeBinaryDouble(ordered[:])
}

// readVectorFloat32 reads one dimension and applies the selected representation.
func readVectorFloat32(reader *driverCommon.ReadBuffer, flags uint16) (float32, error) {
	bits, err := reader.ReadUB4()
	if err != nil {
		return 0, err
	}
	if flags&vectorFlagIEEE != 0 {
		return math.Float32frombits(uint32(bits)), nil
	}
	var ordered [vectorFloat32Length]byte
	binary.BigEndian.PutUint32(ordered[:], uint32(bits))
	return DecodeBinaryFloat(ordered[:])
}

/*
putOracleBinaryDouble writes FLOAT64 in Oracle's ordered binary representation.

Input:
  - dst: Storage for vectorFloat64Length bytes.
  - value: Go FLOAT64 value to encode.
*/
func putOracleBinaryDouble(dst []byte, value float64) {
	bits := math.Float64bits(value)
	var stored uint64
	if math.Signbit(value) {
		stored = ^bits
	} else {
		stored = bits ^ 0x8000000000000000
	}
	binary.BigEndian.PutUint64(dst, stored)
}

/*
putOracleBinaryFloat writes FLOAT32 in Oracle's ordered binary representation.

Input:
  - dst: Storage for vectorFloat32Length bytes.
  - value: Go FLOAT32 value to encode.
*/
func putOracleBinaryFloat(dst []byte, value float32) {
	bits := math.Float32bits(value)
	var stored uint32
	if math.Signbit(float64(value)) {
		stored = ^bits
	} else {
		stored = bits ^ 0x80000000
	}
	binary.BigEndian.PutUint32(dst, stored)
}
