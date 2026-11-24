/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package ttc

import (
	"context"
	"database/sql/driver"
	"math"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

const batchContinueOnError driverCommon.UB4 = 0x080000

// execBatch executes input-only array DML. Per-row results and RETURNING are
// rejected until their response handling is implemented.
func (e *statementExecutorDML) execBatch(ctx context.Context, query *qualifiedSQLStatement, args []driver.NamedValue) (driver.Result, error) {
	plan, err := prepareBatchExecution(query.binds, args)
	if err != nil {
		return nil, err
	}
	if len(plan.returning) != 0 {
		return nil, common.NewOracleError(oracleErrors.UnsupportedFeature, nil, "batch returning")
	}
	if len(plan.rows) == 0 {
		if plan.results != nil {
			*plan.results = []driverCommon.Result{}
		}
		return &ttcResult{shelf: e.shelf}, nil
	}
	if len(plan.rows) > math.MaxInt32 {
		return nil, common.NewOracleError(oracleErrors.UnsupportedFeature, nil, "batch size exceeds TTC limit")
	}
	encoded, oacs, err := e.prepareBatchBinds(plan.rows)
	if err != nil {
		return nil, err
	}

	// Array iteration settings are scoped to this execution, not the statement.
	previousAl8 := e.al8i4
	e.al8i4 = append([]driverCommon.UB4(nil), previousAl8...)
	defer func() { e.al8i4 = previousAl8 }()
	e.al8i4[1] = driverCommon.UB4(len(plan.rows))
	e.initExecRunner(plan.rows[0])
	e.initForTransaction()
	request, err := e.createOAll8Message(query, oacs, true, executionMessageConfig{functionType: oAll8, currentRank: driverCommon.UB4(len(plan.rows))})
	if err != nil {
		return nil, common.NewOracleError(oracleErrors.RunExecError, err, "create-messages")
	}
	if plan.results != nil {
		// UOPF_BER asks Oracle to continue after row-level DML errors.
		request.(*tTIOall).options |= batchContinueOnError
		e.batchErrors = make(map[int]error)
		e.batchRowCount = len(plan.rows)
		defer func() { e.batchErrors = nil; e.batchRowCount = 0 }()
	}
	messages := []driverCommon.Message[driverCommon.MessageType]{request}
	maxBindByteSize := rxdBindDeferByteLimit(e.shelf.GetCapabilities())
	for _, row := range encoded {
		message, err := e.shelf.GetMessageFactory().(Factory).GetMessage(TTIRXD)
		if err != nil {
			return nil, common.NewOracleError(oracleErrors.RunExecError, err, "create-messages")
		}
		message.(*tTIrxd).setBindValues(row, batchBindPayloadOrder(row, oacs, query.kind, maxBindByteSize))
		messages = append(messages, message)
	}
	e._currentRank++
	e.registerDMLCallbacks(ctx, len(plan.rows[0]))
	defer e.unregisterDMLCallbacks()
	result, err := e.runExec(ctx, messages)
	if err != nil {
		return nil, err
	}
	query.cursorID = result.cursorID
	if plan.results != nil {
		counts := result.result.(*ttcResult).iterationCounts
		if len(counts) != len(plan.rows) {
			return nil, common.NewOracleError(oracleErrors.ProtocolViolation, nil)
		}
		outcomes := make([]driverCommon.Result, len(counts))
		for i, count := range counts {
			if count > math.MaxInt64 {
				return nil, common.NewOracleError(oracleErrors.ProtocolViolation, nil)
			}
			outcomes[i] = driverCommon.NewResult(int64(count), e.batchErrors[i])
		}
		*plan.results = outcomes
	}
	return result.result, nil
}

// batchBindPayloadOrder applies the shared RXD ordering rules to one bind row.
func batchBindPayloadOrder(row []encodedBindValue, oacs []driverCommon.Marshallable, kind sqlKind, maxBindByteSize driverCommon.UB4) []int {
	metadata := make([]bindValueMetadata, len(row))
	for i := range row {
		metadata[i] = row[i].metadata
	}
	return bindPayloadOrder(metadata, oacs, kind, maxBindByteSize)
}

// prepareBatchBinds keeps each value's own wrapper metadata while deriving one
// compatible OAC per bind position from all rows.
func (e *statementProcessor) prepareBatchBinds(rows [][]driver.Value) ([][]encodedBindValue, []driverCommon.Marshallable, error) {
	if len(rows) == 0 {
		return nil, nil, nil
	}
	columns := len(rows[0])
	encoded := make([][]encodedBindValue, len(rows))
	payloads := make([][]driverCommon.B1Array, len(rows))
	representatives := make([]bindValueMetadata, columns)
	representativeOacs := make([]*tTIoac, columns)
	for i, row := range rows {
		if len(row) != columns {
			return nil, nil, common.NewOracleError(oracleErrors.StatementParsingInvalidArgCount, nil, len(row), columns)
		}
		encoded[i] = make([]encodedBindValue, columns)
		payloads[i] = make([]driverCommon.B1Array, columns)
		for col, value := range row {
			metadata, normalized := normalizeBindValue(value)
			encoder, err := e.shelf.GetCodecFactory().getEncoderForGoType(metadata)
			if err != nil {
				return nil, nil, err
			}
			payload, err := encoder.encodeToType(normalized)
			if err != nil {
				return nil, nil, err
			}
			encoded[i][col] = encodedBindValue{metadata: metadata, payload: payload}
			payloads[i][col] = payload
			if metadata.goType == nil {
				continue
			}
			candidate, err := e.shelf.GetCodecFactory().getBindOac(metadata, driverCommon.UB4(len(payload)))
			if err != nil {
				return nil, nil, err
			}
			oac := candidate.(*tTIoac)
			if representativeOacs[col] != nil && !compatibleBatchBindOac(representativeOacs[col], oac) {
				return nil, nil, common.NewOracleError(oracleErrors.UnsupportedFeature, nil, "incompatible batch bind types")
			}
			if representativeOacs[col] == nil {
				representativeOacs[col], representatives[col] = oac, metadata
			}
		}
	}
	oacs, err := e.prepareOACs(payloads, representatives)
	if err != nil {
		return nil, nil, err
	}
	return encoded, oacs, nil
}

// compatibleBatchBindOac compares attributes other than the aggregated length.
func compatibleBatchBindOac(a, b *tTIoac) bool {
	return a.characterSetID == b.characterSetID && a.characterSetForm == b.characterSetForm &&
		a.dataType == b.dataType && a.flags == b.flags && a.precision == b.precision && a.scale == b.scale &&
		a.codepointLengthLimit == b.codepointLengthLimit && a.collationID == b.collationID &&
		a.versionNumber == b.versionNumber && a.flagsContinuation == b.flagsContinuation && a.requestedtype == b.requestedtype
}
