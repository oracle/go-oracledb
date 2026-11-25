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
// Pass a trailing sql.Out pointing to []Result to inspect individual outcomes.
// ContinueOnError enables continuation after row errors and requires that
// destination. By default, execution stops at the first row error and returns
// it from ExecContext without publishing per-row results. Earlier iterations
// may have succeeded and remain subject to the caller's transaction.
type Batch = common.Batch

// Result records the outcome of one array-DML input row.
type Result = common.Result
