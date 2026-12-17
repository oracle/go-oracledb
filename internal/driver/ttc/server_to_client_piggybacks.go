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
	"fmt"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// registerServerToClientPiggybacks registers server to client piggyback messages
// callback functions
//
// Parameters:
//   - shelf: TTC shelf whose message streamer receives the callback.
//   - sessionContext: Session context updated by the callback.
func registerServerToClientPiggybacks(shelf *ttiShelf[driverCommon.MessageType], sessionContext *driverCommon.SessionContext) {
	messageStreamer := shelf.GetMessageStreamer().(MessageStreamerInterface)
	sessionUpdater := &serverToClientPiggybackUpdater{
		shelf:      shelf,
		sessionCtx: sessionContext,
		logger: common.Odl.With("serverToClientPiggybackUpdater",
			sessionContext.GetClientProperties().GetProperty(driverCommon.SessionUuid)),
	}
	messageStreamer.RegisterPostUnmarshallCallback(TTISPF, sessionUpdater.handleServerToClientPiggyback)
}

// sessionUpdater used for server to client piggyback message callback that
// updates session context
type serverToClientPiggybackUpdater struct {
	shelf      *ttiShelf[driverCommon.MessageType]
	sessionCtx *driverCommon.SessionContext
	logger     *common.OracleLogger
}

// handleServerToClientPiggyback handles server-to-client piggyback messages.
//
// Parameters:
//   - msg: Piggyback message to process.
//   - e: Error returned while unmarshalling the message.
//
// Returns:
//   - bool: Whether the message should remain in the queue.
//   - error: Error if the message is not a supported server-to-client function.
func (sessionUpdater serverToClientPiggybackUpdater) handleServerToClientPiggyback(msg driverCommon.Message[driverCommon.MessageType], e error) (bool, error) {
	sessionUpdater.logger.Fine("handling server-to-client piggyback")
	function, ok := msg.(driverCommon.Function)
	if !ok {
		return false, common.NewOracleError(oracleErrors.SPFNotFunction, nil)
	}
	if e != nil {
		return false, e
	}
	functionCode := function.GetFuncCode()
	switch functionCode {
	case ocssync:
		return sessionUpdater.updateSessionProperties(msg, e)
	case ocsessret:
		return sessionUpdater.updateSessionRetProperties(msg)
	case ocospid:
		return sessionUpdater.updateOsPID(msg)
	default:
		return false, common.NewOracleError(oracleErrors.UnknownSPFFunction, nil, functionCode)
	}

}

// updateOsPID called when ttiSPFOCOspid message is received.
// We actually do nothign about it.
func (sessionUpdater serverToClientPiggybackUpdater) updateOsPID(msg driverCommon.Message[driverCommon.MessageType]) (bool, error) {
	sessionUpdater.logger.Debug("got updateOsPID")
	//ttiSPFOSPID, _ := msg.(*ttiSPFOCOspid)
	return false, nil
}

// updateSessionProperties handles an OCSSYNC message, updates
// session properties and raises session properties update event.
//
// Parameters:
//   - msg: OCSSYNC message containing session properties.
//   - e: Error returned while unmarshalling the message.
//
// Returns:
//   - bool: False because the message should not remain in the queue.
//   - error: The unmarshalling error, if any.
func (sessionUpdater serverToClientPiggybackUpdater) updateSessionProperties(msg driverCommon.Message[driverCommon.MessageType], e error) (bool, error) {
	if e != nil {
		return false, e
	}

	ttiSPFOCSSync, _ := msg.(*ttiSPFOCSSync)

	properties := ttiSPFOCSSync.getKeyValueArr()
	sessionUpdater.sessionCtx.UpdateSessionProperties(properties)
	sessionUpdater.shelf.getEventService().post(sessionPropertiesUpdateEvent, propertiesEventData{properties: properties})

	return false, nil
}

// updateSessionRetProperties handles ocsessret message. Updates session properties.
func (sessionUpdater serverToClientPiggybackUpdater) updateSessionRetProperties(msg driverCommon.Message[driverCommon.MessageType]) (bool, error) {

	ttiSPFOCSessret, _ := msg.(*ttiSPFOCSessret)

	if sessionUpdater.logger.Enabled(common.BackgroundContext, common.OlFine) {
		sessionUpdater.logger.Fine("ttiSPFOCSessret/flags",
			"sessgetTagMismatch", ttiSPFOCSessret.sessretflags&sessgetTagMismatch > 0,
			"sessgetPurityNew", ttiSPFOCSessret.sessretflags&sessgetPurityNew > 0,
			"sessgetSessionChanged", ttiSPFOCSessret.sessretflags&sessgetSessionChanged > 0,
			"sessgetStmtCacheDestroy", ttiSPFOCSessret.sessretflags&sessgetStmtCacheDestroy > 0)
	}

	if ttiSPFOCSessret.sessretflags&sessgetSessionChanged == sessgetSessionChanged {
		var sid = sessionUpdater.sessionCtx.GetSessionProperties().GetProperty(authSessionId)
		var serialid = sessionUpdater.sessionCtx.GetSessionProperties().GetProperty(authSerialNumber)
		if (sid != ttiSPFOCSessret.getSessretidx()) || (serialid != ttiSPFOCSessret.getSessretser()) {
			if sessionUpdater.logger.Enabled(common.BackgroundContext, common.OlFine) {
				sessionUpdater.logger.Fine(fmt.Sprintf("ttiSPFOCSessret/flags SessionId %v -> %v, SessionSerial %v -> %v",
					sid,
					ttiSPFOCSessret.getSessretidx(),
					serialid,
					ttiSPFOCSessret.getSessretser()))
			}
			props := driverCommon.NewProperties[string]()
			props.SetProperty(authSessionId, ttiSPFOCSessret.getSessretidx())
			props.SetProperty(authSerialNumber, ttiSPFOCSessret.getSessretser())
			sessionUpdater.logger.Debug("updateSessionRetProperties", authSessionId, ttiSPFOCSessret.getSessretidx(), authSerialNumber, ttiSPFOCSessret.getSessretser())
			sessionUpdater.sessionCtx.UpdateSessionProperties(props)
			sessionUpdater.shelf.getEventService().post(drcpAttachedSessionChangedEvent, nil)
		} else {
			sessionUpdater.logger.Warn("session changed received but IDs are the same")
		}
	}

	return false, nil
}
