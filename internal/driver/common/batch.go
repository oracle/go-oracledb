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

package common

import "database/sql"

// Batch holds the input rows and RETURNING declarations for array DML.
type Batch struct {
	// Values holds one complete set of input bind values per iteration.
	Values [][]any
	// ContinueOnError continues after Oracle-reported row errors. When true,
	// ExecContext requires a trailing sql.Out pointing to a []Result.
	ContinueOnError bool
	// Returning declares RETURNING INTO outputs in statement order. Each
	// destination must be a non-nil pointer to a typed slice, with In false.
	// With ContinueOnError, returned values can represent a partial result.
	Returning []sql.Out
}

// Result records the outcome of one array-DML input row.
type Result struct {
	rowsAffected int64
	err          error
}

// NewResult constructs a driver-produced row outcome.
func NewResult(rowsAffected int64, err error) Result {
	return Result{rowsAffected: rowsAffected, err: err}
}

// RowsAffected reports the affected count for this input row. It is meaningful
// only when Err returns nil.
func (r Result) RowsAffected() int64 { return r.rowsAffected }

// Err reports the Oracle row error for this input row, if any.
func (r Result) Err() error { return r.err }
