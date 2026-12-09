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
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	typeCommon "github.com/oracle/go-oracledb/v26/internal/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/oracle/datatype"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

type bindCodecFactoryStub struct{ encoder *typeEncoder }

func (s bindCodecFactoryStub) getEncoderForGoType(bindValueMetadata) (*typeEncoder, error) {
	return s.encoder, nil
}
func (s bindCodecFactoryStub) getEncoderForDtyType(typeCommon.DtyType, bindValueMetadata) (*typeEncoder, error) {
	return s.encoder, nil
}
func (bindCodecFactoryStub) getDecoder(typeCommon.DtyType) (*typeDecoder, error) { return nil, nil }
func (bindCodecFactoryStub) getBindOac(bindValueMetadata, common.UB4) (common.Marshallable, error) {
	return nil, nil
}
func (bindCodecFactoryStub) getDefineOac(typeCommon.DtyType, columnContext, common.DriverProperties) common.Marshallable {
	return nil
}

var validRow1Dump = []string{
	`"07 02 C1 02 03 61 62 63"`,
}

var validBvcRxdDump = []string{
	`".....abc 07 02 C1 02 03 61 62 63"`,
	`".....xyz 07 02 C1 03 03 78 79 7A"`,
	`"........ 15 01 01 01 07 02 C1 04"`,
	`"........ 15 01 01 01 07 02 C1 05"`,
	`".....xyz 07 02 C1 06 03 61 62 63"`,
	`"....-... 08"`,
}

// ID	Name	Address
// 1	abc		street 1
// 2	xyz		street 1
// 3	xyz		street 1
// 4	xyz		street 2
// 5	abc		street 2
var validBvcRxd3ColDump = []string{
	`"........ 07 02"`,
	`"...abc.s C1 02 03 61 62 63 08 73"`,
	`"treet.1. 74 72 65 65 74 20 31 07"`,
	`"....xyz. 02 C1 03 03 78 79 7A 08"`,
	`"street.1 73 74 72 65 65 74 20 31"`,
	`"........ 15 01 01 01 07 02 C1 04"`,
	`"........ 15 01 02 05 07 02 C1 05"`,
	`".street. 08 73 74 72 65 65 74 20"`,
	`"2....... 32 15 01 02 03 07 02 C1"`,
	`"..abc... 06 03 61 62 63 08"`,
}

// makeRowPayload converts a string dump representing row data to a byte slice payload suitable for unmarshalling tests.
// It uses ExtractBytesFromDump to generate the byte array, skipping the header byte (buf[1:] as data starts from index 1).
func makeRowPayload(dump []string) []byte {
	buf, _ := ExtractBytesFromDump(dump)
	return buf[1:]
}

// rowToBytes converts a slice of common.B1Array (used for row data) to a slice of byte slices.
// Primarily used to compare row results in tests.
func rowToBytes(row []columnPayload) [][]byte {
	out := make([][]byte, len(row))
	for i, arr := range row {
		if arr.data != nil {
			out[i] = []byte(arr.data.(common.B1Array))
		}
	}
	return out
}

// setCLRBindValues configures an outgoing RXD test message with ordinary CLR
// payloads. Production RXD messages resolve the same wrapper through the
// codec factory injected by the message factory.
func setCLRBindValues(rxd *tTIrxd, payloads ...common.B1Array) {
	bindValues := make([]encodedBindValue, len(payloads))
	for i, payload := range payloads {
		bindValues[i] = encodedBindValue{
			payload:  payload,
			metadata: bindValueMetadata{isNull: payload == nil},
		}
	}
	rxd.setCodecFactory(bindCodecFactoryStub{encoder: newCLRBindEncoder(func(driver.Value) (common.B1Array, error) { return nil, nil })})
	bindOrder := make([]int, len(bindValues))
	for i := range bindOrder {
		bindOrder[i] = i
	}
	rxd.setBindValues(bindValues, bindOrder)
}

// TestTTIrxd_GetMsgCode verifies that GetMsgCode returns TTIRXD for tTIrxd message.
func TestTTIrxd_GetMsgCode(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)
	if got := rxd.GetMsgCode(); got != TTIRXD {
		t.Errorf("GetMsgCode() = %v, want %v", got, TTIRXD)
	}
}

// TestTTIrxd_MarshalTo_Success verifies that MarshalTo writes the expected bytes:
// - For nil bind value: writes 0 (byte)
// - For non-nil bind value: writes CLR short form (len + bytes)
func TestTTIrxd_MarshalTo_Success(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)

	// Encoded bind data set before calling MarshalTo (nil, then 3-byte value)
	val := common.B1Array{0x01, 0x02, 0x03}
	setCLRBindValues(rxd, nil, val)

	// Use ArrayBasedDataBuffer via NewMarshalEngineTest so we can inspect bytes directly
	buf, eng := NewMarshalEngineTest(common.BIG_ENDIAN, B2, Universal, 64)

	err := rxd.MarshalTo(context.Background(), eng)
	if err != nil {
		t.Fatalf("MarshalTo returned error: %v", err)
	}

	got := buf.bytes[:buf.currentWritePosition]
	want := []byte{0, 0x03, 0x01, 0x02, 0x03}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MarshalTo wrote unexpected bytes.\nGot:  %v\nWant: %v", got, want)
	}
}

// TestTTIrxd_MarshalTo_PreparedBindValue verifies that a prepared bind can
// replace the default CLR representation for one bind position.
func TestTTIrxd_MarshalTo_PreparedBindValue(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)
	rxd.setCodecFactory(bindCodecFactoryStub{encoder: &typeEncoder{wrapColumn: func(ctx context.Context, mar common.Marshaller, _ common.B1Array) error {
		return mar.MarshalUB1(ctx, 0x7F)
	}}})
	rxd.setBindValues([]encodedBindValue{{payload: common.B1Array{0x01, 0x02, 0x03}}}, []int{0})

	buf, eng := NewMarshalEngineTest(common.BIG_ENDIAN, B2, Universal, 64)
	if err := rxd.MarshalTo(context.Background(), eng); err != nil {
		t.Fatalf("MarshalTo returned error: %v", err)
	}

	if got := buf.bytes[:buf.currentWritePosition]; !reflect.DeepEqual(got, []byte{0x7F}) {
		t.Fatalf("prepared bind representation mismatch: got %v want %v", got, []byte{0x7F})
	}
}

type bindCodecFactoryByGoType struct {
	bindCodecFactoryStub
	encoders map[reflect.Type]*typeEncoder
}

func (s bindCodecFactoryByGoType) getEncoderForGoType(metadata bindValueMetadata) (*typeEncoder, error) {
	encoder, ok := s.encoders[metadata.goType]
	if !ok {
		return nil, errors.New("missing test bind encoder")
	}
	return encoder, nil
}

func taggedBindEncoder(tag byte) *typeEncoder {
	return &typeEncoder{wrapColumn: func(ctx context.Context, mar common.Marshaller, payload common.B1Array) error {
		if err := mar.MarshalUB1(ctx, common.UB1(tag)); err != nil {
			return err
		}
		return mar.MarshalB1Array(ctx, payload)
	}}
}

// TestTTIrxd_MarshalTo_FailOnNullIndicator simulates a failure when writing the null indicator byte.
// Uses FaultyArrayBasedDataBuffer (via createMarshaller) to fail WriteByte on first call.
func TestTTIrxd_MarshalTo_FailOnNullIndicator(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)
	setCLRBindValues(rxd, nil)

	// Fail the first WriteByteWithContext call (which writes the null indicator)
	mar := createMarshaller(make([]byte, 8), failOnWriteByte, 1)

	err := rxd.MarshalTo(context.Background(), mar)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}

	var se oracleErrors.SQLError
	if !errors.As(err, &se) {
		t.Fatalf("expected error implementing SQLError, got: %T: %v", err, err)
	}
	if se.ErrorCode() != string(oracleErrors.FailMarshal) {
		t.Errorf("unexpected error code. Got %s, want %s", se.ErrorCode(), oracleErrors.FailMarshal)
	}
}

// TestTTIrxd_MarshalTo_FailOnCLRDataWrite simulates a failure when writing CLR data bytes.
// Uses FaultyArrayBasedDataBuffer to fail WriteBytes on first call, after the length byte is written.
func TestTTIrxd_MarshalTo_FailOnCLRDataWrite(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)
	setCLRBindValues(rxd, common.B1Array{0xAA, 0xBB, 0xCC})

	// First WriteBytesWithContext call should fail (after successful length byte write)
	mar := createMarshaller(make([]byte, 8), failOnWriteBytes, 1)

	err := rxd.MarshalTo(context.Background(), mar)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}

	var se oracleErrors.SQLError
	if !errors.As(err, &se) {
		t.Fatalf("expected error implementing SQLError, got: %T: %v", err, err)
	}
	if se.ErrorCode() != string(oracleErrors.FailMarshal) {
		t.Errorf("unexpected error code. Got %s, want %s", se.ErrorCode(), oracleErrors.FailMarshal)
	}
}

/*
TestTTIrxd_BvcOnFirstRow_ReturnsError checks that an error is returned when a Bit Vector for Columns (BVC)
is present on the first row, which is prohibited by the RXD protocol. The test asserts that the error is detected
and has the expected message content.
*/
func TestTTIrxd_BvcOnFirstRow_ReturnsError(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)
	rxd.setNumberOfColumns(2)
	rxd.setRowCount(0)
	rxd.setColumnContexts([]columnContext{{DataType: typeCommon.DtyVCS, Length: 1}, {DataType: typeCommon.DtyVCS, Length: 1}})
	bitset := common.NewBitSet(2)
	bitset.SetBytes(0, []byte{0x03})
	rxd.setBvcState(bitset, true)
	// This is a valid two-column payload, so only the missing previous row can reject it.
	mar := createMarshaller([]byte{1, 'a', 1, 'b'}, 0, 0)
	err := rxd.UnmarshalFrom(context.Background(), mar)
	if err == nil {
		t.Fatalf("Expected error for BVC on first row, got <nil>")
	}
	expError := "failed to unmarshal message: Row transfer data message"
	if got := err.Error(); got == "" || !contains(got, expError) {
		t.Errorf("Unexpected error. Got: %v, Want substring: %v", got, expError)
	}
}

// TestTTIrxd_Setters verifies the setter methods for tTIrxd.
// It ensures proper assignment for number of columns, row count, prevRow, and BVC state.
// Each setter is validated by checking the field post-invocation.
func TestTTIrxd_Setters(t *testing.T) {
	t.Parallel()
	// Initialize tTIrxd struct
	rxd := newTTIrxd().(*tTIrxd)
	cols := common.UB4(2)
	rowNum := common.UB4(5)
	prev := []common.B1Array{
		{0x01},
		{0x02},
	}

	// Set and verify number of columns
	rxd.setNumberOfColumns(cols)
	if rxd.numberOfColumns != cols {
		t.Errorf("setNumberOfColumns: expected %d, got %d", cols, rxd.numberOfColumns)
	}
	// Set and verify row count
	rxd.setRowCount(rowNum)
	if rxd.rowCount != rowNum {
		t.Errorf("setRowCount: expected %d, got %d", rowNum, rxd.rowCount)
	}
	// Set prevRow to nil and verify
	rxd.setPrevRow(nil)
	if rxd.prevRow != nil {
		t.Errorf("setPrevRow(nil): expected nil, got %v", rxd.prevRow)
	}
	// Set prevRow to previous data and verify
	rxd.setPrevRow(testColumnRow(prev))
	if len(rxd.prevRow) != 2 {
		t.Errorf("setPrevRow: expected len 2, got %d", len(rxd.prevRow))
	}
	// Set and verify BVC state
	rxd.setBvcState(nil, true)
	if !rxd.bvcFound {
		t.Errorf("setBvcState: expected bvcFound true")
	}
}

// TestTTIrxd_UnmarshalFrom_ErrorCases exercises error handling for TTIrxd's UnmarshalFrom method.
// It checks for various misconfigurations and insufficient payload scenarios, ensuring correct error responses.
// Each test case covers a different error trigger.
func TestTTIrxd_UnmarshalFrom_ErrorCases(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name       string
		setup      func(*tTIrxd)
		payload    []byte
		wantErrSub string
	}
	cases := []testCase{
		{
			name: "zero columns",
			setup: func(rxd *tTIrxd) {
				// No columns are set, simulating misconfigured state.
				rxd.setNumberOfColumns(0)
				rxd.setRowCount(1)
				rxd.setPrevRow(nil)
				rxd.setBvcState(nil, false)
			},
			payload:    []byte{10, 20, 30}, // arbitrary data shouldn't matter, as zero cols should error early
			wantErrSub: "failed to unmarshal message: Row transfer data message",
		},
		{
			name: "payload too short for column header",
			setup: func(rxd *tTIrxd) {
				// Valid columns, no payload; triggers too-short error at col 0
				rxd.setNumberOfColumns(2)
				rxd.setRowCount(1)
				rxd.setPrevRow(nil)
				rxd.setBvcState(nil, false)
			},
			payload:    []byte{}, // empty payload
			wantErrSub: "failed to unmarshal message: Row transfer data message",
		},
		{
			name: "payload too short for column data",
			setup: func(rxd *tTIrxd) {
				// Payload advertises length for data, but not enough bytes after
				rxd.setNumberOfColumns(1)
				rxd.setRowCount(1)
				rxd.setPrevRow(nil)
				rxd.setBvcState(nil, false)
			},
			payload:    []byte{5}, // column claims 5 bytes, but only length present
			wantErrSub: "failed to unmarshal message: Row transfer data message",
		},
		{
			name: "bvc found, prevRow is nil",
			setup: func(rxd *tTIrxd) {
				rxd.setNumberOfColumns(2)
				rxd.setRowCount(2) // not first row
				rxd.setPrevRow(nil)
				bitset := &common.BitSet{}
				rxd.setBvcState(bitset, true)
			},
			payload:    []byte{42, 43}, // won't be used, error triggers before unmarshalling
			wantErrSub: "failed to unmarshal message: Row transfer data message",
		},
		{
			name: "bvc found, prevRow wrong length",
			setup: func(rxd *tTIrxd) {
				rxd.setNumberOfColumns(3)
				rxd.setRowCount(2)                                        // not first row
				rxd.setPrevRow(testColumnRow([]common.B1Array{{1}, {2}})) // length 2, should be 3
				bitset := &common.BitSet{}
				rxd.setBvcState(bitset, true)
			},
			payload:    []byte{42, 43}, // won't be used, error triggers before unmarshalling
			wantErrSub: "failed to unmarshal message: Row transfer data message",
		},
	}
	// Iterate all error case scenarios
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Create a new tTIrxd & configure it for this scenario
			rxd := newTTIrxd().(*tTIrxd)
			rxd.setCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))
			tc.setup(rxd)
			columnContexts := make([]columnContext, int(rxd.numberOfColumns))
			for i := range columnContexts {
				columnContexts[i] = columnContext{DataType: typeCommon.DtyVCS, Length: 1}
			}
			rxd.setColumnContexts(columnContexts)
			// Create the test marshaller with provided payload
			mar := createMarshaller(tc.payload, 0, 0)
			// Attempt to unmarshal; should error in each test case
			err := rxd.UnmarshalFrom(context.Background(), mar)
			if err == nil {
				t.Fatalf("Expected error but got <nil>")
			}
			// Error message must contain expected substring
			if !contains(err.Error(), tc.wantErrSub) {
				t.Errorf("Error mismatch. Got: %v, Want substring: %v", err.Error(), tc.wantErrSub)
			}
		})
	}
}

// TestTTIrxd_UnmarshalFrom verifies correct unmarshalling for a valid row payload.
// It ensures number of columns, row data populations, and byte comparisons are correct.
func TestTTIrxd_UnmarshalFrom(t *testing.T) {
	t.Parallel()
	const colCount = 2
	const rowCount = 1

	// Prepare payload and marshaller
	payload := makeRowPayload(validRow1Dump)
	mar := createMarshaller(payload, 0, 0)

	// Configure tTIrxd for straightforward unmarshalling
	rxd := newTTIrxd().(*tTIrxd)
	rxd.setCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))
	rxd.setNumberOfColumns(colCount)
	rxd.setRowCount(rowCount)
	rxd.setPrevRow(nil)
	rxd.setBvcState(nil, false)
	rxd.setColumnContexts([]columnContext{{DataType: typeCommon.DtyVCS, Length: 1}, {DataType: typeCommon.DtyVCS, Length: 1}})

	// Attempt to unmarshal: should succeed with valid data
	err := rxd.UnmarshalFrom(context.Background(), mar)
	if err != nil {
		t.Fatalf("UnmarshalFrom failed: %v", err)
	}

	// The row must contain exactly the expected number of columns
	if len(rxd.row) != colCount {
		t.Fatalf("Row should have %d columns, got %d", colCount, len(rxd.row))
	}

	// Each column should have non-empty data
	for i, col := range rxd.row {
		if col.data == nil || len(col.data.(common.B1Array)) == 0 {
			t.Errorf("Expected non-empty data in col %d; got %v", i, col)
		}
	}

	// Compare row data to expected byte arrays
	want := [][]byte{{193, 2}, {97, 98, 99}}
	if !reflect.DeepEqual(rowToBytes(rxd.row), want) {
		t.Errorf("row data mismatch.\nGot:  %v\nWant: %v", rowToBytes(rxd.row), want)
	}
}

/*
TestTTIrxdZeroLengthResultColumnsDoNotConsumeFollowingColumns verifies that
server-described zero-payload scalar columns are returned as SQL NULL without
consuming the CLR framing of an adjacent typed column. It covers zero-length
columns before and after typed values, plus a row containing only zero-length
columns.
*/
func TestTTIrxdZeroLengthResultColumnsDoNotConsumeFollowingColumns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cases := []struct {
		name    string
		columns []columnContext
		payload []byte
	}{
		{
			name: "zero column first",
			columns: []columnContext{
				{DataType: typeCommon.DtyVCS, Length: 0},
				{DataType: typeCommon.DtyVCS, Length: 1},
			},
			payload: []byte{1, 0x42},
		},
		{
			name: "zero column second",
			columns: []columnContext{
				{DataType: typeCommon.DtyVCS, Length: 1},
				{DataType: typeCommon.DtyVCS, Length: 0},
			},
			payload: []byte{1, 0x42},
		},
		{
			name: "all columns zero",
			columns: []columnContext{
				{DataType: typeCommon.DtyVCS, Length: 0},
				{DataType: typeCommon.DtyNum, Length: 0},
			},
			payload: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rxd := newTTIrxd().(*tTIrxd)
			rxd.setCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))
			rxd.setNumberOfColumns(common.UB4(len(tc.columns)))
			rxd.setColumnContexts(tc.columns)

			if err := rxd.UnmarshalFrom(ctx, createMarshaller(tc.payload, 0, 0)); err != nil {
				t.Fatalf("UnmarshalFrom failed: %v", err)
			}
			if len(rxd.row) != len(tc.columns) {
				t.Fatalf("row length = %d, want %d", len(rxd.row), len(tc.columns))
			}
			if rxd.row[0].data != nil && tc.columns[0].Length == 0 {
				t.Fatalf("zero-length first column = %#v, want SQL NULL", rxd.row[0])
			}
			if rxd.row[1].data != nil && tc.columns[1].Length == 0 {
				t.Fatalf("zero-length second column = %#v, want SQL NULL", rxd.row[1])
			}
			for i, column := range tc.columns {
				if column.Length == 1 && !reflect.DeepEqual(rxd.row[i].data, common.B1Array{0x42}) {
					t.Fatalf("typed column %d = %#v, want %v", i, rxd.row[i].data, common.B1Array{0x42})
				}
			}
		})
	}
}

/*
TestTTIrxdBvcZeroLengthPresentColumnDoesNotConsumeFollowingColumn verifies the
same no-wire-payload rule when BVC marks a zero-length column as present. The
following typed column must still decode from its own CLR bytes.
*/
func TestTTIrxdBvcZeroLengthPresentColumnDoesNotConsumeFollowingColumn(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)
	rxd.setCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))
	rxd.setNumberOfColumns(2)
	rxd.setRowCount(1)
	rxd.setPrevRow([]columnPayload{{}, {}})
	rxd.setColumnContexts([]columnContext{
		{DataType: typeCommon.DtyVCS, Length: 0},
		{DataType: typeCommon.DtyVCS, Length: 1},
	})
	present := common.NewBitSet(2)
	present.SetBytes(0, []byte{0x03})
	rxd.setBvcState(present, true)

	if err := rxd.UnmarshalFrom(context.Background(), createMarshaller([]byte{1, 0x42}, 0, 0)); err != nil {
		t.Fatalf("UnmarshalFrom failed: %v", err)
	}
	if rxd.row[0].data != nil {
		t.Fatalf("zero-length BVC column = %#v, want SQL NULL", rxd.row[0])
	}
	if !reflect.DeepEqual(rxd.row[1].data, common.B1Array{0x42}) {
		t.Fatalf("typed BVC column = %#v, want %v", rxd.row[1].data, common.B1Array{0x42})
	}
}

// TestTTIrxd_bvc_IntegrationTest runs integration scenarios for TTIrxd using Actual dumps.
// It validates unmarshalling of both two- and three-column encoded dumps, and checks reconstructed rows.
// Each test case describes its scenario with expected results.
func TestTTIrxd_bvc_IntegrationTest(t *testing.T) {
	t.Parallel()
	type testCase struct {
		name    string
		dump    []string
		expRows [][][]byte
		noCols  common.UB4
	}
	cases := []testCase{
		{
			name:   "2-columns",
			dump:   validBvcRxdDump,
			noCols: 2,
			expRows: [][][]byte{
				{{193, 2}, {97, 98, 99}},
				{{193, 3}, {120, 121, 122}},
				{{193, 4}, {120, 121, 122}},
				{{193, 5}, {120, 121, 122}},
				{{193, 6}, {97, 98, 99}},
			},
		},
		{
			name:   "3-columns",
			dump:   validBvcRxd3ColDump,
			noCols: 3,
			expRows: [][][]byte{
				{{193, 2}, {97, 98, 99}, {115, 116, 114, 101, 101, 116, 32, 49}},
				{{193, 3}, {120, 121, 122}, {115, 116, 114, 101, 101, 116, 32, 49}},
				{{193, 4}, {120, 121, 122}, {115, 116, 114, 101, 101, 116, 32, 49}},
				{{193, 5}, {120, 121, 122}, {115, 116, 114, 101, 101, 116, 32, 50}},
				{{193, 6}, {97, 98, 99}, {115, 116, 114, 101, 101, 116, 32, 50}},
			},
		},
	}

	// Run each test scenario using the shared runBvcIntegration logic
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runBvcIntegration(t, tc.dump, tc.expRows, tc.noCols)
		})
	}
}

// runBvcIntegration unmarshals BVC-integrated row data and compares to expected byte results.
// It simulates marshaller-driven stream consumption: steps through RXD and BVC codes, performs row extraction,
// and validates both row contents and sequence.
func runBvcIntegration(t *testing.T, dump []string, expRows [][][]byte, noCols common.UB4) {
	ctx := context.Background()
	// Prepare marshaller with given binary dump
	payload, _ := ExtractBytesFromDump(dump)
	mar := createMarshaller(payload, 0, 0)
	bvc := &tTIbvc{}
	var prevRow []columnPayload
	rowCount := common.UB4(0)
	rxdIndex := 0

	for {
		// Step: read message code from stream, abort if finished
		code, err := mar.UnmarshalUB1(ctx)
		if err != nil {
			t.Fatalf("Unmarshal Msg Code failed: %v", err)
		}

		// Stop when the TTIRPA code is encountered (end of rows)
		if code == common.UB1(TTIRPA) {
			break
		}

		switch code {
		case common.UB1(TTIRXD):
			// Step: RXD - Prepare to read a new row
			rowCount++
			rxd := newTTIrxd().(*tTIrxd)
			rxd.setCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))
			rxd.setBvcState(bvc.bvcColSent, bvc.bvcFound)
			rxd.setRowCount(rowCount)
			rxd.setNumberOfColumns(noCols)
			rxd.setPrevRow(prevRow)
			columnContexts := make([]columnContext, int(noCols))
			for i := range columnContexts {
				columnContexts[i] = columnContext{DataType: typeCommon.DtyVCS, Length: 1}
			}
			rxd.setColumnContexts(columnContexts)
			// Step: Attempt to unmarshal row data
			err = rxd.UnmarshalFrom(ctx, mar)
			if err != nil {
				t.Fatalf("UnmarshalFrom RXD failed: %v", err)
			}

			// Compare this row's bytes to expected output
			got := rowToBytes(rxd.row)
			if rxdIndex < len(expRows) {
				want := expRows[rxdIndex]
				if !reflect.DeepEqual(got, want) {
					t.Errorf("Row %d mismatch.\nGot:  %v\nWant: %v", rxdIndex+1, got, want)
				}
			}
			// Step: reset state for loop
			rxdIndex++
			prevRow = rxd.row
			bvc.bvcFound = false

		case common.UB1(TTIBVC):
			// Step: BVC - Unmarshal BVC state for next rounds
			bvc = &tTIbvc{}
			bvc.SetNumberOfColumns(noCols)
			err = bvc.UnmarshalFrom(ctx, mar)
			if err != nil {
				t.Fatalf("UnmarshalFrom BVC failed: %v", err)
			}
			// print state to terminal (debug/test visibility)
			fmt.Printf("Row %v: BVC %v\n", rowCount, bvc.bvcColSent.String())

		default:
			// Unknown code - skip (defensive)
			break
		}
	}
}

// TestTTIrxd_BvcPresentColumn_UnmarshalError verifies error propagation in UnmarshalFrom when a BVC bitset
// marks a column as present (so _unmarshalColumn is called) but marshalling fails (e.g. not enough data).
func TestTTIrxd_BvcPresentColumn_UnmarshalError(t *testing.T) {
	t.Parallel()
	rxd := newTTIrxd().(*tTIrxd)
	rxd.setCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))
	const numCols = 2
	rxd.setNumberOfColumns(numCols)
	rxd.setRowCount(2) // not first row
	rxd.setPrevRow(testColumnRow([]common.B1Array{{0x11}, {0x22}}))
	bitset := common.NewBitSet(numCols)
	bitset.SetBytes(0, []byte{0x01}) // Only column 0 marked present
	rxd.setBvcState(bitset, true)
	rxd.setColumnContexts([]columnContext{{DataType: typeCommon.DtyVCS, Length: 1}, {DataType: typeCommon.DtyVCS, Length: 1}})

	// Payload with only length byte, not enough data (forces error in _unmarshalScalarColumn)
	payload := []byte{5}
	mar := createMarshaller(payload, 0, 0)
	err := rxd.UnmarshalFrom(context.Background(), mar)
	if err == nil {
		t.Fatalf("Expected error for insufficient data on present column, got <nil>")
	}
	wantSub := "failed to unmarshal message: Row transfer data message"
	if got := err.Error(); !contains(got, wantSub) {
		t.Errorf("Expected error to contain %q, got: %v", wantSub, got)
	}
}

// TestTTIrxd_BvcCarriedNullKeepsLobContextAligned verifies that a BVC-omitted
// NULL column still contributes one entry to the row's parallel LOB-context
// slice. Without that placeholder, row decoding later indexes past the end of
// lobColContext before it can recognize the column as NULL.
func TestTTIrxd_BvcCarriedNullKeepsLobContextAligned(t *testing.T) {
	t.Parallel()
	const numCols = 2

	rxd := newTTIrxd().(*tTIrxd)
	rxd.setCodecFactory(NewCodecFactoryForProtocol(MinTTCProtocolVersion))
	rxd.setNumberOfColumns(numCols)
	rxd.setRowCount(2)
	rxd.setPrevRow(testColumnRow([]common.B1Array{{0x11}, nil}))
	rxd.setColumnContexts([]columnContext{
		{DataType: typeCommon.DtyVCS, Length: 1},
		{DataType: typeCommon.DtyClob},
	})

	// Only column 0 is present in this row. Column 1 is SQL NULL and must be
	// carried from the previous row without consuming any bytes from the wire.
	bitset := common.NewBitSet(numCols)
	bitset.SetBytes(0, []byte{0x01})
	rxd.setBvcState(bitset, true)

	mar := createMarshaller([]byte{1, 0x22}, 0, 0)
	if err := rxd.UnmarshalFrom(context.Background(), mar); err != nil {
		t.Fatalf("UnmarshalFrom failed: %v", err)
	}

	if got := len(rxd.row); got != numCols {
		t.Fatalf("row column count = %d, want %d", got, numCols)
	}
	if rxd.row[1].data != nil {
		t.Fatalf("carried NULL column = %v, want nil", rxd.row[1])
	}
	if got := len(rxd.row); got != numCols {
		t.Fatalf("LOB context count = %d, want %d to remain aligned with the row", got, numCols)
	}
}

// TestTTIrxd_BvcCarriedClobPreservesLobContext verifies that BVC carry moves a
// non-NULL CLOB's metadata together with its raw bytes. Losing the context leaves
// DecodeClob with a nil LobContext and causes a nil-pointer panic during Rows.Next.
func TestTTIrxd_BvcCarriedClobPreservesLobContext(t *testing.T) {
	t.Parallel()
	const numCols = 2

	shelf, _, _ := newExecTestShelf(1024)
	exec := &statementExecutorSelect{
		statementProcessor: statementProcessor{
			shelf:   shelf,
			sessCtx: common.NewSessionContext(),
		},
		resultMetadata: selectResultMetadata{columns: []columnContext{
			{DataType: typeCommon.DtyVCS, Length: 1},
			{DataType: typeCommon.DtyClob},
		}},
	}

	rows := newTTCRows(exec.resultMetadata.columns)
	rows.SetShelf(shelf)
	state := &queryRunState{rows: rows}

	clobData := common.B1Array("hello")
	previousLobContext := &lobColumnContext{CharsetID: al16Utf16CharSet}
	state.handleRXDRow(&tTIrxd{
		row: []columnPayload{{data: common.B1Array{0x11}}, {data: clobData, lob: previousLobContext}},
	})

	// Only column 0 is sent for the next row. Column 1 must carry both its CLOB
	// bytes and the previous row's LOB metadata.
	bitset := common.NewBitSet(numCols)
	bitset.SetBytes(0, []byte{0x01})
	state.bvcColSent = bitset
	state.bvcFound = true

	msg, err := exec.createRXD(state, nil)
	if err != nil {
		t.Fatalf("createRXD failed: %v", err)
	}
	rxd := msg.(*tTIrxd)
	mar := createMarshaller([]byte{1, 0x22}, 0, 0)
	if err := rxd.UnmarshalFrom(context.Background(), mar); err != nil {
		t.Fatalf("UnmarshalFrom failed: %v", err)
	}

	if !reflect.DeepEqual(rxd.row[1].data, clobData) {
		t.Fatalf("carried CLOB data = %v, want %v", rxd.row[1], clobData)
	}
	if got := len(rxd.row); got != numCols {
		t.Fatalf("LOB context count = %d, want %d", got, numCols)
	}
	if got := rxd.row[1].lob; !reflect.DeepEqual(got, previousLobContext) {
		t.Fatalf("carried CLOB context = %#v, want %#v", got, previousLobContext)
	}
}

// testColumnRow builds raw column payloads for wire fixtures.
func testColumnRow(row []common.B1Array) []columnPayload {
	result := make([]columnPayload, len(row))
	for i, data := range row {
		result[i] = byteColumnPayload(data)
	}
	return result
}

// TestTTIrxd_LongBindOrderingAndEncoderPairing verifies that RXD follows a
// supplied bind index order without losing its encoder/payload pairing. Each
// fixture contains one LONG-family type and ordinary character/binary values.
//
// Test cases:
//   - LONG: ordinary values appear first; remaining binds follow supplied order
//     and use the matching encoders.
//   - LONG RAW: same checks for LONG RAW and its matching encoder.
func TestTTIrxd_LongBindOrderingAndEncoderPairing(t *testing.T) {
	t.Parallel()

	stringType := reflect.TypeFor[string]()
	bytesType := reflect.TypeFor[[]byte]()
	for _, tc := range []struct {
		name       string
		goType     reflect.Type
		encoderTag byte
	}{
		{
			name:       "LONG",
			goType:     reflect.TypeFor[datatype.Long](),
			encoderTag: 0x03,
		},
		{
			name:       "LONG_RAW",
			goType:     reflect.TypeFor[datatype.LongRaw](),
			encoderTag: 0x04,
		},
	} {
		// Unique encoder tags make a payload/metadata mismatch visible in the
		// marshalled bytes.
		rxd := newTTIrxd().(*tTIrxd)
		rxd.setCodecFactory(bindCodecFactoryByGoType{
			encoders: map[reflect.Type]*typeEncoder{
				stringType: taggedBindEncoder(0x01),
				bytesType:  taggedBindEncoder(0x02),
				tc.goType:  taggedBindEncoder(tc.encoderTag),
			},
		})
		marshalValues := []encodedBindValue{
			{payload: common.B1Array{0xA1}, metadata: bindValueMetadata{goType: tc.goType}},
			{payload: common.B1Array{0xB1}, metadata: bindValueMetadata{goType: stringType}},
			{payload: common.B1Array{0xC1}, metadata: bindValueMetadata{goType: tc.goType}},
			{payload: common.B1Array{0xD1}, metadata: bindValueMetadata{goType: bytesType}},
			{payload: common.B1Array{0xE1}, metadata: bindValueMetadata{goType: stringType}},
			{payload: common.B1Array{0xF1}, metadata: bindValueMetadata{goType: bytesType}},
		}
		bindOrder := []int{1, 3, 0, 2, 4, 5}
		rxd.setBindValues(marshalValues, bindOrder)

		buf, eng := NewMarshalEngineTest(common.BIG_ENDIAN, B2, Universal, 64)
		if err := rxd.MarshalTo(context.Background(), eng); err != nil {
			t.Fatalf("%s MarshalTo returned error: %v", tc.name, err)
		}
		wantBytes := []byte{
			0x01, 0xB1,
			0x02, 0xD1,
			tc.encoderTag, 0xA1,
			tc.encoderTag, 0xC1,
			0x01, 0xE1,
			0x02, 0xF1,
		}
		if got := buf.bytes[:buf.currentWritePosition]; !reflect.DeepEqual(got, wantBytes) {
			t.Fatalf("%s marshalled bind order/pairing = %v, want %v", tc.name, got, wantBytes)
		}
		if !reflect.DeepEqual(rxd.bindValues, marshalValues) {
			t.Fatalf("%s MarshalTo mutated the source bind values", tc.name)
		}
		if !reflect.DeepEqual(rxd.bindOrder, bindOrder) {
			t.Fatalf("%s MarshalTo mutated the bind order: got %v, want %v", tc.name, rxd.bindOrder, bindOrder)
		}
	}
}

// TestRXDBindDeferByteLimit verifies the RXD threshold follows the server's
// negotiated 32K VARCHAR capability, using the standard limit when absent.
//
// Test cases:
//   - Missing or disabled capability selects the 4,000-byte threshold.
//   - Enabled capability selects the 32,767-byte threshold.
func TestRXDBindDeferByteLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		capabilities map[string]common.Capability
		want         common.UB4
	}{
		{
			name: "capability_missing",
			want: standardBindDeferByteLimit,
		},
		{
			name: "capability_disabled",
			capabilities: map[string]common.Capability{
				kpccapRtbTtc32k: {},
			},
			want: standardBindDeferByteLimit,
		},
		{
			name: "capability_enabled",
			capabilities: map[string]common.Capability{
				kpccapRtbTtc32k: {Value: 0x04, IsSet: true},
			},
			want: extendedBindDeferByteLimit,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := rxdBindDeferByteLimit(tc.capabilities); got != tc.want {
				t.Fatalf("rxdBindDeferByteLimit() = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestShouldDeferBind verifies OAC byte length, wire type, PL/SQL status,
// and OUT direction determine whether an ordinary bind is deferred.
//
// Test cases:
//   - Character and binary OACs defer only when maxLength exceeds the active threshold.
//   - VECTOR, LONG RAW, pure OUT, and PL/SQL binds stay out of the size-based pass.
//   - A multibyte Go string is classified using its encoded OAC byte length.
func TestShouldDeferBind(t *testing.T) {
	t.Parallel()
	standardLimit := standardBindDeferByteLimit
	extendedLimit := extendedBindDeferByteLimit
	multibyte := strings.Repeat("🙂", 1_001)
	multibyteLength := common.UB4(len([]byte(multibyte)))
	for _, tc := range []struct {
		name          string
		metadata      bindValueMetadata
		oac           common.Marshallable
		statementKind sqlKind
		limit         common.UB4
		want          bool
	}{
		{name: "binary_below_standard", metadata: extractBindValueMetadata([]byte{1}), oac: newTTIoac(typeCommon.DtyBin, standardLimit-1), limit: standardLimit},
		{name: "binary_at_standard", metadata: extractBindValueMetadata([]byte{1}), oac: newTTIoac(typeCommon.DtyBin, standardLimit), limit: standardLimit},
		{name: "binary_above_standard", metadata: extractBindValueMetadata([]byte{1}), oac: newTTIoac(typeCommon.DtyBin, standardLimit+1), limit: standardLimit, want: true},
		{name: "character_below_standard", metadata: extractBindValueMetadata("text"), oac: newTTIoac(typeCommon.DtyVCS, standardLimit-1), limit: standardLimit},
		{name: "character_at_standard", metadata: extractBindValueMetadata("text"), oac: newTTIoac(typeCommon.DtyVCS, standardLimit), limit: standardLimit},
		{name: "character_above_standard", metadata: extractBindValueMetadata("text"), oac: newTTIoac(typeCommon.DtyVCS, standardLimit+1), limit: standardLimit, want: true},
		{name: "character_below_extended", metadata: extractBindValueMetadata("text"), oac: newTTIoac(typeCommon.DtyVCS, extendedLimit-1), limit: extendedLimit},
		{name: "character_at_extended", metadata: extractBindValueMetadata("text"), oac: newTTIoac(typeCommon.DtyVCS, extendedLimit), limit: extendedLimit},
		{name: "character_above_extended", metadata: extractBindValueMetadata("text"), oac: newTTIoac(typeCommon.DtyVCS, extendedLimit+1), limit: extendedLimit, want: true},
		{name: "binary_below_extended", metadata: extractBindValueMetadata([]byte{1}), oac: newTTIoac(typeCommon.DtyBin, extendedLimit-1), limit: extendedLimit},
		{name: "binary_at_extended", metadata: extractBindValueMetadata([]byte{1}), oac: newTTIoac(typeCommon.DtyBin, extendedLimit), limit: extendedLimit},
		{name: "binary_above_extended", metadata: extractBindValueMetadata([]byte{1}), oac: newTTIoac(typeCommon.DtyBin, extendedLimit+1), limit: extendedLimit, want: true},
		{name: "vector_above_standard", metadata: extractBindValueMetadata([]byte{1}), oac: newTTIoac(typeCommon.DtyVec, standardLimit+1), limit: standardLimit},
		{name: "long_raw_above_standard", metadata: extractBindValueMetadata(datatype.LongRaw{1}), oac: newTTIoac(typeCommon.DtyLbi, standardLimit+1), limit: standardLimit, want: true},
		{name: "out_only_character", metadata: extractBindValueMetadata(sql.Out{Dest: new(string), In: false}), oac: newTTIoac(typeCommon.DtyVCS, standardLimit+1), limit: standardLimit},
		{name: "plsql_character", metadata: extractBindValueMetadata("text"), oac: newTTIoac(typeCommon.DtyVCS, standardLimit+1), statementKind: plsql, limit: standardLimit},
		{name: "multibyte_string_uses_oac_bytes", metadata: extractBindValueMetadata(multibyte), oac: newTTIoac(typeCommon.DtyVCS, multibyteLength), limit: standardLimit, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := shouldDeferBind(tc.metadata, tc.oac, tc.statementKind, tc.limit); got != tc.want {
				t.Fatalf("shouldDeferBind() = %t, want %t", got, tc.want)
			}
		})
	}
}
