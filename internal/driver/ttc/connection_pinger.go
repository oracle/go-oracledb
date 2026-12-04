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
	"database/sql/driver"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
)

// Implementation of Pinger and Validator interfaces

// *** Pinger ***

// Ping sends a ping request to the database. It returns driver.ErrBadConn if
// the connection is invalid before or after the request, the ping error if the
// request fails, or nil if it succeeds.
func (c *connection) Ping(ctx context.Context) error {
	if !c.isValid() {
		return driver.ErrBadConn
	}
	err := c.runFunctionWithFunHeader(ctx, ping)
	if !c.isValid() {
		return driver.ErrBadConn
	}
	if err != nil {
		return err
	}
	return nil
}

// *** Validator ***

const (
	// _isValidTimeout timeout duration to prevent the IsValid function from
	// blocking indefinitely. If there is an active transaction, IsValid will
	// rollback the transaction before returning it to the pool.
	_isValidTimeout time.Duration = 10000000000 // 10s
)

// IsValid checks if the connection is valid. This method is used by the connection
// pool prior to placing the connection into the connection pool. If the server
// has reported an ongoing transaction, it will be rolled back.
//
// It returns false if the connection is invalid or a callback returns
// driver.ErrBadConn.
func (c *connection) IsValid() bool {

	if !c.isValid() {
		return false
	}

	if c._drcpState == _drcpEnabled {
		// When DRCP is enabled we have to clears open cursors if any.
		// The way the sql.DB pool works, there is no guaranty for a prepared
		// statement to be always executed within the same connection. That's by design.
		// In case of DRCP, the remote session may change from one execution to another.
		// The opened cursors  within this connection (remote session) may become invalid
		// for the next execution as we might be attached to a different session. There
		// is no way to track this. As such we must make sure that cursors are
		// closed when we return to the pool.
		//
		for _, statement := range c.shelf.GetStatements() {
			// recent optimization in the database allow us to not close
			// the cursors, the server will do that for us when we detach from the DRCP pool
			//  we call _resetCursor and not _closeCursor
			err := statement._resetCursor()
			if err != nil {
				c._logger.Debug("Failed to close statement cursor", "error", err)
				c._isValid = false
				return c._isValid
			}
		}

		// now send the detach request.
		ctx, cancel := context.WithTimeout(context.Background(), _isValidTimeout)
		defer cancel()
		err := c.detachFromResidentPool(ctx)
		if err != nil {
			c._logger.Debug("Failed to detach from the DRCP pool", "error", err)
			c._isValid = false
			return c._isValid
		}
	}

	// Use one timeout context for all request-end callbacks.
	ctx, cancel := context.WithTimeout(common.BackgroundContext, _isValidTimeout)
	defer cancel()
	// Run request-end callbacks. A bad-connection error invalidates the connection.
	common.Odl.Finest("Running request-end callbacks on IsValid")
	if err := runRequestBoundaryCallbacks(ctx, c._requestEndCallbacks); err != nil {
		c._isValid = false
		return false
	}

	return c._isValid
}

// isValid checks connection status without ending active transactions
func (c *connection) isValid() bool {
	// Check if inband notification has been received.
	c._isValid = c._isValid && !c.ns.CheckInbandNotification()
	return c._isValid
}
