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

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/oracle/errors"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// Begin starts and returns a new transaction with read-committed isolation.
//
// Returns:
//   - driver.Tx: Started transaction.
//   - error: Error if the transaction cannot be started.
func (c *connection) Begin() (driver.Tx, error) {
	if err := c.stateError(); err != nil {
		return nil, err
	}
	ctx := common.BackgroundContext
	opts := driver.TxOptions{
		Isolation: driver.IsolationLevel(sql.LevelReadCommitted),
		ReadOnly:  false,
	}
	return c.BeginTx(ctx, opts)
}

// BeginTx starts and returns a new transaction.
//
// Parameters:
//   - ctx: Context used for the transaction start operation.
//   - opts: Transaction isolation and read-only options.
//
// Returns:
//   - driver.Tx: Started transaction.
//   - error: Error if the transaction cannot be started.
func (c *connection) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.stateError(); err != nil {
		return nil, err
	}

	common.Odl.Fine("Starting transaction")

	if c.shelf.isInTransaction() {
		return nil, c.shelf.LocalizeError(common.NewOracleError(errors.AlreadyInTransaction, nil, nil))
	}

	// if this is a sessionless transaction, it has already been created and registered
	isLocalTx := c.shelf.getTransaction() == nil
	if !isSupportedIsolationLevel(opts, isLocalTx) {
		return nil, common.NewOracleError(errors.IsolationLevelNotSupported, nil, nil)
	}

	var tx oracleTx
	// if there is a prepared transaction use it (start/resume sessionless TXN), otherwise
	// create a new one
	if tx = c.shelf.getTransaction(); tx == nil {
		tx = newTransaction(c, ctx)
		c.shelf.registerTransaction(tx)
	}

	err := c.beginTransaction(ctx, tx, opts)
	if err != nil {
		c.shelf.unregisterTransaction()
		return nil, err
	}
	c.shelf.getTransaction().transactionState(transactionStartedClient)

	return tx.(driver.Tx), nil
}

// isSupportedIsolationLevel reports whether opts uses an isolation level
// supported by the driver.
//
// Parameters:
//   - opts: Transaction options to validate.
//
// Returns:
//   - bool: True when the isolation level is supported.
func isSupportedIsolationLevel(opts driver.TxOptions, isLocalTx bool) bool {
	isolationLevel := sql.IsolationLevel(opts.Isolation)
	switch {
	case isolationLevel == sql.LevelDefault || isolationLevel == sql.LevelReadCommitted:
		return true
	case isolationLevel == sql.LevelSerializable && isLocalTx:
		return true
	case isolationLevel == sql.LevelSerializable && !isLocalTx:
		return false
	default:
		return false
	}
}

// beginTransaction queues an OTXSE transaction start operation.
//
// Parameters:
//   - ctx: Context used for queuing the operation.
//   - transaction: Transaction to start.
//   - opts: Transaction isolation and read-only options.
//
// Returns:
//   - error: Error if the OTXSE message cannot be created or queued.
func (c *connection) beginTransaction(ctx context.Context, transaction oracleTx, opts driver.TxOptions) error {
	// get streamer
	stmr, _ := c.shelf.GetMessageStreamer().(MessageStreamerInterface)

	// create message
	msg, err := c.shelf.GetMessageFactory().GetMessageForFunction(TTIPFN, oTxSe)
	if err != nil {
		common.Odl.Warn("Error creating OTXSE message", "error", err)
		return common.NewOracleError(oracleErrors.InternalError, err)
	}

	otxse, _ := msg.(*tTIOtxse)
	// configure message for operation and transaction options
	otxse.configureForTransaction(transaction, opts)

	// push message, this is a piggyback message, it will be sent on the next
	// round-trip
	err = stmr.Push(ctx, msg)
	if err != nil {
		common.Odl.Warn("Error pushing OTXSE message", "error", err)
		return common.NewOracleError(oracleErrors.StreamerWriteError, err)
	}

	return nil

}

// runTransactionEndingOperation sends a transaction end operation and waits for its return state and
// terminal status. OTXEN returns the transaction state in TTIRPA and completes
// with TTIOER or TTISTA.
//
// Parameters:
//   - ctx: Context used for the transaction-end operation.
//   - operation: OTXEN state-change operation to execute.
//   - transaction: Transaction whose state should be changed.
//
// Returns:
//   - error: Error if the operation cannot be sent or the server reports a failure.
func (c *connection) runTransactionEndingOperation(ctx context.Context, operation txStateChangeOperation, transaction oracleTx) error {
	common.Odl.Debug("Running OTXEN", "operation", operation)

	// get the streamer
	stmr, _ := c.shelf.GetMessageStreamer().(MessageStreamerInterface)

	// create the transaction end message
	msg, err := c.shelf.GetMessageFactory().GetMessageForFunction(TTIFUN, oTxEn)
	if err != nil {
		common.Odl.Warn("Error creating OTXEN message", "error", err)
		return common.NewOracleError(oracleErrors.InternalError, err)
	}

	otxen, _ := msg.(*tTIOtxen)
	// configure the message for the operation
	switch operation {
	case otxenCommit:
		otxen.configureForCommit(transaction)
	case otxenAbort:
		otxen.configureForAbort(transaction)
	default:
		common.Odl.Warn("Unsupported OTXEN operation", "operation", operation)
		return common.NewOracleError(oracleErrors.InternalError, nil)
	}

	// push and flush the message
	if err := stmr.Push(ctx, msg); err != nil {
		common.Odl.Warn("Error pushing OTXEN message", "error", err)
		return common.NewOracleError(oracleErrors.StreamerWriteError, err)
	}
	if err := stmr.Flush(ctx); err != nil {
		common.Odl.Warn("Error flushing OTXEN message", "error", err)
		return common.NewOracleError(oracleErrors.StreamerWriteError, err)
	}

	// register message specific RPA
	stmr.RegisterPreUnmarshallCallback(TTIRPA, func(*messageHeader) (driverCommon.Message[driverCommon.MessageType], error) {
		return c.shelf.GetMessageFactory().GetMessageForFunction(TTIRPA, oTxEn)
	})
	defer stmr.UnRegisterPreUnmarshallCallback(TTIRPA)

	// handle the message result
	for {
		retMsg, err := stmr.Pull(ctx, TTIRPA, TTIOER, TTISTA)
		if err != nil {
			common.Odl.Warn("Error pulling OTXEN response", "error", err)
			return common.NewOracleError(oracleErrors.StreamerReadError, err)
		}

		switch retMsg.GetMsgCode() {
		case TTIRPA:
			if rpa, ok := retMsg.(*ttiOTxEnRPA); ok {
				common.Odl.Debug("OTXEN returned transaction state", "outState", rpa.GetOutState())
			}
		case TTIOER:
			if err := retMsg.(tTIOerIface).getError(); err != nil {
				return err
			}
			return nil
		case TTISTA:
			return nil
		}
	}
}

// addRollbackEndRequestCallback registers a request-end callback that rolls back
// an active transaction before the connection is returned to the pool. If the
// rollback fails and the transaction remains active, it marks the connection invalid.
func addRollbackEndRequestCallback(callbacks *requestCallbacks, conn *connection) {
	callbacks.appendRequestEndCallback(&requestBoundaryCallback{
		description: "ROLLBACK active transaction",
		function: func(ctx context.Context) error {
			// check for ongoing transaction and rollback
			transaction := conn.shelf.getTransaction()
			if transaction != nil && transaction.currentTransactionState() != transactionEndedServer {
				ctx, cancel := context.WithTimeout(common.BackgroundContext, _isValidTimeout)
				defer cancel()
				if err := conn.rollbackActiveTransaction(ctx); err != nil {
					common.Odl.Warn("Rollback of active transaction during reset has failed", "error", err)
					// only invalidate the connection if the transaction is not closed after the call
					// independent on whether there was an error.
					if transaction.currentTransactionState() != transactionEndedServer {
						conn.setState(invalid)
					}
				}
			}
			return nil
		},
	})
}

// rollbackActiveTransaction rolls back the transaction reported as active by
// the server before the connection is returned to the pool.
//
// Parameters:
//   - ctx: Context used for the rollback operation.
//
// Returns:
//   - error: Error if the rollback message cannot be sent or completed.
func (c *connection) rollbackActiveTransaction(ctx context.Context) error {
	transaction := c.shelf.getTransaction()
	if transaction != nil {
		if err := c.runTransactionEndingOperation(ctx, otxenAbort, transaction); err != nil {
			return err
		}
	}
	return nil
}
