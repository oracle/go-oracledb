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
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// Each bind owns a locator snapshot. The concrete Go type selects
// the Oracle datatype and character set in the bind descriptor registry.
type (
	blobBind  driverCommon.B1Array
	clobBind  driverCommon.B1Array
	nclobBind driverCommon.B1Array
)

// prepareLOBBinds replaces typed LOB arguments with private TTC binds
// in a copy of the argument slice. Ordinary statements reuse the original slice.
func prepareLOBBinds(
	shelf *ttiShelf[driverCommon.MessageType],
	sessionContext *driverCommon.SessionContext,
	args []driver.NamedValue,
) ([]driver.NamedValue, error) {
	var prepared []driver.NamedValue
	for index, arg := range args {
		provider, ok := arg.Value.(internallob.BindProvider)
		if !ok {
			continue
		}
		// A nil typed LOB pointer implements the provider, but calling its
		// promoted method would dereference the nil outer value.
		providerValue := reflect.ValueOf(provider)
		if providerValue.Kind() == reflect.Pointer && providerValue.IsNil() {
			return nil, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "nil LOB locator bind value")
		}
		handle, err := provider.LocatorForBind()
		if err != nil {
			return nil, err
		}
		bind, err := newLOBBind(shelf, sessionContext, handle)
		if err != nil {
			return nil, err
		}
		if prepared == nil {
			prepared = append([]driver.NamedValue(nil), args...)
		}
		prepared[index].Value = bind
	}
	if prepared == nil {
		return args, nil
	}
	return prepared, nil
}

// newLOBBind verifies that the handle belongs to the statement's checkout
// and snapshots the locator into the bind type for its LOB kind.
func newLOBBind(
	shelf *ttiShelf[driverCommon.MessageType],
	sessionContext *driverCommon.SessionContext,
	value internallob.LOBHandle,
) (driver.Value, error) {
	handle, err := shelf.lobHandleForSession(value)
	if err != nil {
		return nil, err
	}
	// Check that the handle is live and copy its locator under the checkout lock.
	locator, err := handle.locatorSnapshot()
	if err != nil {
		return nil, err
	}
	// Quasi binds require the full payload. For other value-based LOBs,
	// Oracle checks the locator's lifetime when the statement executes.
	if newLocator(locator, 1).isQuasiLocator() {
		return nil, common.NewOracleError(oracleErrors.UnsupportedLobOperation, nil, "binding a quasi LOB")
	}
	// The bind type selects the descriptor. Preserve Oracle's locator bytes,
	// including the character-set width flag on persistent and temporary CLOBs.
	switch handle.kind {
	case internallob.CLOB:
		return clobBind(locator), nil
	case internallob.NCLOB:
		if charsetID := sessionContext.SessionNCharCharacterSet(); charsetID != al16Utf16CharSet {
			return nil, common.NewOracleError(oracleErrors.UnsupportedCharacterSet, nil, charsetID)
		}
		return nclobBind(locator), nil
	}
	return blobBind(locator), nil
}

// handleLOBBindError abandons the session after an incomplete TTC
// exchange or a fatal Oracle response involving a typed LOB. Local validation
// errors occur before the request is queued and leave the session usable.
// createMessages supplies only TTIRXD bind rows after the statement request.
func handleLOBBindError(
	shelf *ttiShelf[driverCommon.MessageType],
	bindRows []driverCommon.Message[driverCommon.MessageType],
	executionErr error,
) {
	if executionErr == nil || shelf.lobState.isInvalid() {
		return
	}
	if isTerminalOracleError(executionErr) && !isUnsafeLobRPCError(executionErr) {
		return
	}
	for _, row := range bindRows {
		for _, bind := range row.(*tTIrxd).bindValues {
			switch bind.metadata.goType {
			case reflect.TypeFor[blobBind](), reflect.TypeFor[clobBind](), reflect.TypeFor[nclobBind]():
				abandonLobSession(shelf)
				return
			}
		}
	}
}

// isTerminalOracleError reports whether err is a direct Oracle error returned
// after the TTC exchange reached a terminal server response.
func isTerminalOracleError(err error) bool {
	for err != nil {
		if sqlErr, ok := err.(oracleErrors.SQLError); ok {
			return strings.HasPrefix(sqlErr.ErrorCode(), "ORA-")
		}
		err = errors.Unwrap(err)
	}
	return false
}

// encodeLOBBind returns the locator snapshot without copying it.
// The codec registry selects this encoder using the exact bind type T.
//
// Parameters:
//   - value: A prepared BLOB, CLOB, or NCLOB bind of type T.
//
// Returns:
//   - driverCommon.B1Array: The locator bytes owned by the bind.
//   - error: Always nil because newLOBBind has already validated the locator.
func encodeLOBBind[T ~[]byte](value driver.Value) (driverCommon.B1Array, error) {
	return driverCommon.B1Array(value.(T)), nil
}
