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
	"regexp"
	"strconv"
	"strings"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// The max password bytes length supported is 1024 bytes as per
// server-side code.
const maxPasswordBytes = 1024

// A proxy login consists of two identifiers, either unquoted or double quoted.
// Brackets within a quoted identifier are part of that identifier.
var proxyUsernamePattern = regexp.MustCompile(`^("[^"\x00]+"|[\p{L}\p{M}\p{N}\p{Pc}$#]+)\[("[^"\x00]+"|[\p{L}\p{M}\p{N}\p{Pc}$#]+)\]$`)

// passwordAuthenticatorCommon holds credentials and shared password authentication steps.
type passwordAuthenticatorCommon struct {
	_username                      driverCommon.B1Array
	_proxyClient                   driverCommon.B1Array
	_password                      driverCommon.B1Array
	_logonMode                     int64
	_shelf                         ttiShelf[driverCommon.MessageType]
	_serverCompileTimeVerifierType byte
	_sessionContext                *driverCommon.SessionContext
	_connectString                 string
	_logonHelper                   *o5Logon
}

// newPasswordAuthenticatorCommon prepares the credentials and logon mode shared by both password authentication paths.
func newPasswordAuthenticatorCommon(username, password, connectString string, logonMode common.LogonMode) *passwordAuthenticatorCommon {
	username, proxyClient := parseUsername(username)
	return &passwordAuthenticatorCommon{
		_connectString: connectString,
		_username:      driverCommon.StringToB1Array(username),
		_proxyClient:   driverCommon.StringToB1Array(proxyClient),
		_password:      driverCommon.StringToB1Array(sanitizeInputCredential(password)),
		_logonMode:     logonMode.Value(),
	}
}

// parseUsername extracts the proxy client and sanitizes the authenticating username.
// Unrecognized syntax is treated as an ordinary username.
func parseUsername(username string) (string, string) {
	var proxyClient string
	// Parse before sanitizing to preserve quoted identifiers.
	if parts := proxyUsernamePattern.FindStringSubmatch(strings.TrimSpace(username)); parts != nil {
		username = parts[1]
		// Preserve quotes on the proxy client.
		proxyClient = parts[2]
	}
	return sanitizeInputCredential(username), proxyClient
}

// validatePasswordLength checks that the password fits the authentication protocol's byte limit.
func (pa *passwordAuthenticatorCommon) validatePasswordLength() error {
	if len(pa._password) > maxPasswordBytes {
		return common.NewOracleError(oracleErrors.AuthenticatorError, nil, "password length")
	}
	return nil
}

// SetShelf sets the shelf to use within the authenticator.
func (pa *passwordAuthenticatorCommon) SetShelf(shelf *ttiShelf[driverCommon.MessageType]) {
	pa._shelf = *shelf
}

// SetSessionContext sets the session context to use within the authenticator.
func (pa *passwordAuthenticatorCommon) SetSessionContext(sessCtx *driverCommon.SessionContext) {
	pa._sessionContext = sessCtx
}

// prepareOSESSKEY builds the first password authentication request without sending it.
func (pa *passwordAuthenticatorCommon) prepareOSESSKEY() (driverCommon.Message[driverCommon.MessageType], error) {
	shelf := pa._shelf
	osesskey, err := shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIFUN, oSesskey)
	if err != nil {
		common.Odl.Warn("Can't get osesskey message from factory", "error", err)
		return nil, common.NewOracleError(oracleErrors.AuthenticatorError, err, nil)
	}

	osesskey.(*oSessionKey).buildKeyValueList()
	osesskey.(*oSessionKey).setUser(pa._username)
	return osesskey, nil
}

// _doOAuth sends the password OAUTH request using the OSESSKEY response and verifies the server's identity.
func (pa *passwordAuthenticatorCommon) _doOAuth(ctx context.Context) error {
	common.Odl.Fine("Authenticator, starting oauthMsg")
	shelf := pa._shelf
	streamer := shelf.GetMessageStreamer().(MessageStreamerInterface)

	oauthMsg, err := shelf.GetMessageFactory().(Factory).GetMessageForFunction(TTIFUN, oauth)
	if err != nil {
		common.Odl.Warn("Can't get oauthMsg message from factory", "error", err)
		return common.NewOracleError(oracleErrors.AuthenticatorError, err, nil)
	}

	sessionProperties := pa._sessionContext.GetSessionProperties()

	oauthMsg.(*oAuth).setEncryptedSK(sessionProperties.GetProperty(authSesskey).(*driverCommon.KeyValue).Value)
	oauthMsg.(*oAuth).setSalt(sessionProperties.GetProperty(authVFRData).(*driverCommon.KeyValue).Value)

	err = oauthMsg.(*oAuth).setVerifierType(int(sessionProperties.GetProperty(authVFRData).(*driverCommon.KeyValue).Flag))
	if err != nil {
		common.Odl.Warn("OauthMsg preparation failed", "error", err)
		return common.NewOracleError(oracleErrors.AuthenticatorError, err, nil)
	}

	PBKDF2VgenCount, err := strconv.Atoi(string(sessionProperties.GetProperty(authPbkdf2VgenCount).(*driverCommon.KeyValue).Value))
	if err != nil {
		return err
	}
	if !isValidPBKDF2VgenCount(PBKDF2VgenCount) {
		common.Odl.Warn("PBKDF2VgenCount outside allowed range",
			"min", minimumPBKDF2VgenCount,
			"max", maximumPBKDF2VgenCount,
			"count", PBKDF2VgenCount)
		return common.NewOracleError(oracleErrors.AuthenticatorError, nil, "invalid PBKDF2VgenCount")
	}

	PBKDF2SderCount, err := strconv.Atoi(driverCommon.B1ArrayToString(sessionProperties.GetProperty(authPbkdf2SderCount).(*driverCommon.KeyValue).Value))
	if err != nil {
		return err
	}
	if !isValidPBKDF2SderCount(PBKDF2SderCount) {
		common.Odl.Warn("PBKDF2SderCount outside allowed range",
			"min", minimumPBKDF2SderCount,
			"max", maximumPBKDF2SderCount,
			"count", PBKDF2SderCount)
		return common.NewOracleError(oracleErrors.AuthenticatorError, nil, "invalid PBKDF2SderCount")
	}

	oauthMsg.(*oAuth).setPBKDF2Salt(sessionProperties.GetProperty(authPDKDF2CSKSalt).(*driverCommon.KeyValue).Value)
	oauthMsg.(*oAuth).setUser(pa._username)
	oauthMsg.(*oAuth).setProxyClient(pa._proxyClient)
	oauthMsg.(*oAuth).setConnectString(pa._connectString)
	oauthMsg.(*oAuth).setPBKDF2VgenCount(PBKDF2VgenCount)
	oauthMsg.(*oAuth).setPBKDF2SderCount(PBKDF2SderCount)
	oauthMsg.(*oAuth).setHasO5LNPSupport(shelf.GetCapabilities()[kztvovKpclogO5lNp].IsSet)
	oauthMsg.(*oAuth).setHasO7LMRSupport(shelf.GetCapabilities()[kztvovKpclogO7lMr].IsSet)
	oauthMsg.(*oAuth).setBUseO5Logon(sessionProperties.ContainsKey(authVFRData))
	if config := shelf.GetDriverConfig(); config != nil && config.ConnectionProperties.ServerType == common.ServerTypePooled {
		drcp := config.ConnectionProperties.Drcp
		oauthMsg.(*oAuth).setDrcpConnectionClass(driverCommon.B1Array(drcp.ClassName))
		purity := drcp.Purity
		if purity == "" {
			common.Odl.Finest("DRCP purity omitted, setting it to SELF")
			purity = common.DrcpPuritySelf
		}
		oauthMsg.(*oAuth).setDrcpPurity(purity)
	}
	oauthMsg.(*oAuth).setLogonMode(pa._logonMode)
	if common.KpzLogonSysdba.Enabled(pa._logonMode) && len(pa._password) == 0 {
		common.Odl.Fine("KpzLogonSysdba mode, skip _oSessionKeyInit of o response")
	} else {
		err = oauthMsg.(*oAuth)._initializeOAuthResponse(pa._password)
		if err != nil {
			common.Odl.Fine("Can't initialize oauthMsg response", "error", err)
			return common.NewOracleError(oracleErrors.AuthenticatorError, err, nil)
		}
	}

	pa._logonHelper = oauthMsg.(*oAuth).getLogonHelper()

	err = streamer.Push(ctx, oauthMsg)
	if err != nil {
		common.Odl.Warn("Authenticator, failed to push oauthMsg message", "error", err)
		return common.NewOracleError(oracleErrors.AuthenticatorError, err, nil)
	}

	err = streamer.Flush(ctx)
	if err != nil {
		common.Odl.Warn("Authenticator, failed to flush streamer", "error", err)
		return common.NewOracleError(oracleErrors.AuthenticatorError, err, nil)
	}

	common.Odl.Fine("_doOAuth oatuh message pushed and flushed to the streamer")

	oauthrpa, err := handleOAuthResponse(ctx, streamer, &shelf)
	if err != nil {
		return err
	}

	pa._sessionContext.UpdateSessionProperties(oauthrpa.connectionValues)
	serverResponse := driverCommon.B1ArrayToString(pa._sessionContext.GetSessionProperties().
		GetProperty(authServerResponse).(driverCommon.B1Array))
	err = pa._logonHelper.ValidateServerIdentity(serverResponse)
	if err != nil {
		common.Odl.Warn("Error occurred while validating server response", "error", err)
		return common.NewOracleError(oracleErrors.AuthenticatorError, err, nil)
	}
	common.Odl.Fine("Authenticator: oauthMsg ok")
	return nil
}

// logAuthenticationWarning logs the warning number, text, and flags returned during authentication.
func logAuthenticationWarning(warning *tTIwrn) {
	common.Odl.Warn("Authentication warning received",
		"warningNumber", warning.warningNumber,
		"warningMessage", warning.warningMessage,
		"warningFlags", warning.warningFlags)
}

// sanitizeInputCredential trims surrounding double quotes, then whitespace.
func sanitizeInputCredential(credential string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(credential, "\""), "\""))
}
