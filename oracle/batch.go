/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, the license is granted to any
** person obtaining a copy of this software and associated documentation files
** (the "Software"), free of charge and under any and all copyright rights in
** the Software, to deal in the Software without restriction, including without
** limitation the rights to use, copy, modify, merge, publish, distribute,
** sublicense, and/or sell copies of the Software.
 */

package oracle

import "github.com/oracle/go-oracledb/v26/internal/driver/common"

// Batch holds the input rows and DML RETURNING declarations for array DML.
// Pass a pointer to Batch as the first argument to ExecContext.
//
// Values contains one complete input bind set per iteration. Returning declares
// output binds in statement order using sql.Out destinations pointing to typed
// slices; each output slice contains all values returned for that column.
//
// Pass a trailing sql.Out pointing to []Result to inspect per-row outcomes.
// ContinueOnError enables continuation after Oracle row errors and requires
// that destination. When ContinueOnError is false, execution stops on the
// first row error and returns it without publishing partial row results. Earlier iterations
// may have succeeded and remain subject to the caller's transaction. With
// continuation, RETURNING slices can contain partial output from successful rows.
// Destinations are populated only after successful response processing.
type Batch = common.Batch

// Result records the outcome of one array-DML input row. Err reports its row
// error, if any; RowsAffected reports the affected count when Err is nil.
type Result = common.Result
