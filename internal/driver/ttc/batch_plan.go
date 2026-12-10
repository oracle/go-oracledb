/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package ttc

import (
	"database/sql"
	"database/sql/driver"
	"reflect"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// batchReturningDestination pairs the caller's slice with its scalar wire bind.
type batchReturningDestination struct {
	destination reflect.Value
	wireOut     sql.Out
}

// batchExecution is the validated, per-call bind plan and its output destinations.
type batchExecution struct {
	rows            [][]driver.Value
	results         *[]driverCommon.Result
	returning       []batchReturningDestination
	continueOnError bool
}

// prepareBatchExecution validates batch arguments and expands the input sets
// into the statement's bind order without sending or encoding them.
func prepareBatchExecution(binds *bindDetails, args []driver.NamedValue) (batchExecution, error) {
	var plan batchExecution
	if len(args) < 1 || len(args) > 2 {
		return plan, common.NewOracleError(oracleErrors.StatementParsingInvalidArgCount, nil, len(args), 1)
	}
	batch, ok := args[0].Value.(*driverCommon.Batch)
	if !ok || batch == nil {
		return plan, common.NewOracleError(oracleErrors.StatementParsingInvalidArgCount, nil, len(args), 1)
	}
	if len(args) == 2 {
		out, ok := args[1].Value.(sql.Out)
		if !ok || out.In {
			return plan, common.NewOracleError(oracleErrors.InvalidSqlOutParameter, nil)
		}
		plan.results, ok = out.Dest.(*[]driverCommon.Result)
		if !ok || plan.results == nil {
			return plan, common.NewOracleError(oracleErrors.InvalidSqlOutParameter, nil)
		}
	}
	if batch.ContinueOnError && plan.results == nil {
		return plan, common.NewOracleError(oracleErrors.UnsupportedFeature, nil, "continue on error requires a batch results destination")
	}
	plan.continueOnError = batch.ContinueOnError
	ordinals := make([]int, 0, len(binds.uniqueNames))
	seen := make(map[string]bool)
	for i, name := range binds.bindNames {
		if !seen[name] {
			seen[name] = true
			ordinals = append(ordinals, i+1)
		}
	}
	if len(batch.Returning) > len(ordinals) {
		return plan, common.NewOracleError(oracleErrors.InvalidSqlOutParameter, nil)
	}
	for _, out := range batch.Returning {
		if out.In || out.Dest == nil {
			return plan, common.NewOracleError(oracleErrors.InvalidSqlOutParameter, nil)
		}
		dest := reflect.ValueOf(out.Dest)
		if dest.Kind() != reflect.Ptr || dest.IsNil() || dest.Elem().Kind() != reflect.Slice || dest.Elem().Type().Elem().Kind() == reflect.Interface {
			return plan, common.NewOracleError(oracleErrors.InvalidSqlOutParameter, nil)
		}
		plan.returning = append(plan.returning, batchReturningDestination{destination: dest, wireOut: sql.Out{Dest: reflect.New(dest.Elem().Type().Elem()).Interface()}})
	}
	inputCount := len(ordinals) - len(plan.returning)
	plan.rows = make([][]driver.Value, len(batch.Values))
	for rowIndex, row := range batch.Values {
		if len(row) != inputCount {
			return plan, common.NewOracleError(oracleErrors.StatementParsingInvalidArgCount, nil, len(row), inputCount)
		}
		values := make([]driver.NamedValue, len(ordinals))
		for i, value := range row {
			values[i] = driver.NamedValue{Ordinal: ordinals[i], Value: value}
			if named, ok := value.(sql.NamedArg); ok {
				values[i].Name, values[i].Value = named.Name, named.Value
			}
			if _, ok := values[i].Value.(sql.Out); ok {
				return plan, common.NewOracleError(oracleErrors.InvalidSqlOutParameter, nil)
			}
		}
		for i, out := range plan.returning {
			values[inputCount+i] = driver.NamedValue{Ordinal: ordinals[inputCount+i], Value: out.wireOut}
		}
		var err error
		plan.rows[rowIndex], err = extractInputBindValues(binds, values)
		if err != nil {
			return plan, err
		}
		if len(plan.rows[rowIndex]) != len(binds.bindNames) {
			return plan, common.NewOracleError(oracleErrors.StatementParsingInvalidArgCount, nil, len(plan.rows[rowIndex]), len(binds.bindNames))
		}
	}
	return plan, nil
}
