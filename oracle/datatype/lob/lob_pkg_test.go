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

package lob

import (
	"fmt"
	"os"
	"testing"

	oracleTest "github.com/oracle/go-oracledb/v26/internal/tests"
)

func TestMain(m *testing.M) {
	if err := oracleTest.InitConfig(); err != nil {
		fmt.Fprintf(os.Stderr, "InitConfig failed: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

var testCases = []oracleTest.CategorizedTestCase{
	// lob_test.go
	{Name: "TestLOB_NilScanDestination", Categories: "unitary", Exclusive: false, Fn: TestLOB_NilScanDestination},
	{Name: "TestLOB_HandleState", Categories: "unitary", Exclusive: false, Fn: TestLOB_HandleState},
	{Name: "TestLOB_Blob_ScanChecksStateBeforeTransfer", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_ScanChecksStateBeforeTransfer},
	{Name: "TestLOB_TemporaryCleanup", Categories: "unitary", Exclusive: false, Fn: TestLOB_TemporaryCleanup},
	{Name: "TestLOB_Blob_MetadataErrorsPreserveRead", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_MetadataErrorsPreserveRead},
	{Name: "TestLOB_CreateTemporaryErrors", Categories: "unitary", Exclusive: false, Fn: TestLOB_CreateTemporaryErrors},
	{Name: "TestLOB_CreateTemporaryWaitsForConnection", Categories: "unitary", Exclusive: false, Fn: TestLOB_CreateTemporaryWaitsForConnection},
	{Name: "TestLOB_Blob_Scan", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_Scan},
	{Name: "TestLOB_Blob_MetadataAndServerLifecycle", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_MetadataAndServerLifecycle},
	{Name: "TestLOB_Blob_WriteTo", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_WriteTo},
	{Name: "TestLOB_Blob_TrimPreservesUnreadPosition", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_TrimPreservesUnreadPosition},
	{Name: "TestLOB_Blob_ReadRejectsUnregisteredHandle", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_ReadRejectsUnregisteredHandle},
	{Name: "TestLOB_Blob_CreateTemporaryOnDedicatedConn", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_CreateTemporaryOnDedicatedConn},
	{Name: "TestLOB_Blob_ReadAfterRowsClose", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_ReadAfterRowsClose},
	{Name: "TestLOB_Blob_ConnCloseWaitsForRead", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_ConnCloseWaitsForRead},
	{Name: "TestLOB_Blob_ScanValidatesConstructorConnection", Categories: "unitary", Exclusive: false, Fn: TestLOB_Blob_ScanValidatesConstructorConnection},
	{Name: "TestLOB_Clob_ScanRejectsInvalidInputs", Categories: "unitary", Exclusive: false, Fn: TestLOB_Clob_ScanRejectsInvalidInputs},
	{Name: "TestLOB_Clob_ReadAll", Categories: "unitary", Exclusive: false, Fn: TestLOB_Clob_ReadAll},
	{Name: "TestLOB_Clob_MalformedText", Categories: "unitary", Exclusive: false, Fn: TestLOB_Clob_MalformedText},
	{Name: "TestLOB_Clob_MutationAfterRead", Categories: "unitary", Exclusive: false, Fn: TestLOB_Clob_MutationAfterRead},
	{Name: "TestLOB_Clob_Write", Categories: "unitary", Exclusive: false, Fn: TestLOB_Clob_Write},
	{Name: "TestLOB_NClob_ScanAndReadAllText", Categories: "unitary", Exclusive: false, Fn: TestLOB_NClob_ScanAndReadAllText},
	{Name: "TestLOB_CharacterLOB_CreateTemporary", Categories: "unitary", Exclusive: false, Fn: TestLOB_CharacterLOB_CreateTemporary},
	{Name: "TestLOB_TextReadStringSharesByteCursor", Categories: "unitary", Exclusive: false, Fn: TestLOB_TextReadStringSharesByteCursor},

	// lob_io_test.go
	{Name: "TestLOB_UTF16PrefixByteAccounting", Categories: "unitary", Exclusive: false, Fn: TestLOB_UTF16PrefixByteAccounting},
	{Name: "TestLOB_ReadAllBytesRespectsMaxSize", Categories: "unitary", Exclusive: false, Fn: TestLOB_ReadAllBytesRespectsMaxSize},
	{Name: "TestLOB_ReadAllRetry", Categories: "unitary", Exclusive: false, Fn: TestLOB_ReadAllRetry},
	{Name: "TestLOB_InvalidReadState", Categories: "unitary", Exclusive: false, Fn: TestLOB_InvalidReadState},
	{Name: "TestLOB_WriteToChunkBoundaries", Categories: "unitary", Exclusive: false, Fn: TestLOB_WriteToChunkBoundaries},
	{Name: "TestLOB_WriteTextChunks", Categories: "unitary", Exclusive: false, Fn: TestLOB_WriteTextChunks},
	{Name: "TestLOB_WriteAcknowledgedBytes", Categories: "unitary", Exclusive: false, Fn: TestLOB_WriteAcknowledgedBytes},

	// materialized_lob_test.go
	{Name: "TestLOB_Materialized_BytesReadsAndCloses", Categories: "unitary", Exclusive: false, Fn: TestLOB_Materialized_BytesReadsAndCloses},
	{Name: "TestLOB_Materialized_TextReadsCharacterKindsAndCloses", Categories: "unitary", Exclusive: false, Fn: TestLOB_Materialized_TextReadsCharacterKindsAndCloses},
	{Name: "TestLOB_Materialized_RejectsInvalidSources", Categories: "unitary", Exclusive: false, Fn: TestLOB_Materialized_RejectsInvalidSources},
	{Name: "TestLOB_Materialized_ScanSizeErrors", Categories: "unitary", Exclusive: false, Fn: TestLOB_Materialized_ScanSizeErrors},
	{Name: "TestLOB_Materialized_TextByteLimit", Categories: "unitary", Exclusive: false, Fn: TestLOB_Materialized_TextByteLimit},
	{Name: "TestLOB_Materialized_WriteErrors", Categories: "unitary", Exclusive: false, Fn: TestLOB_Materialized_WriteErrors},
	{Name: "TestLOB_Materialized_ScanErrors", Categories: "unitary", Exclusive: false, Fn: TestLOB_Materialized_ScanErrors},
}

func TestCategoryExecutor(t *testing.T) {
	oracleTest.RunCategoryExecutor(t, oracleTest.TestCategories, testCases)
}
