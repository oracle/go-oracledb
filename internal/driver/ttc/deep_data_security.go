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
	"crypto/sha256"
	"encoding/base64"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"unicode/utf16"

	"github.com/oracle/go-oracledb/v26/internal/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/ttc/oson"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	"github.com/oracle/go-oracledb/v26/oracle/providers"
	osql "github.com/oracle/go-oracledb/v26/oracle/sql"
)

// euscHashSupported marks server support for end-user security context hashes.
const euscHashSupported = 0x01

// euscState describes the driver's explicit end-user security context selection.
type euscState uint8

const (
	// euscUnset allows the provider to supply OXSCTX ahead of other piggybacks.
	euscUnset euscState = iota
	// euscPending means the setter queued OXSCTX in API call order.
	euscPending
	// euscActive means the driver retains the selection and puts its OXSCTX first on later requests.
	euscActive
)

// endUserSecCtxManager holds the connection's explicit selection and its pending OXSCTX.
type endUserSecCtxManager struct {
	connection *connection
	// context is the explicit selection retained for later requests.
	context osql.EndUserSecurityContext
	// hashSupported records whether the server accepts EUSC hashes.
	hashSupported bool
	// euscState tracks the driver's selection and determines where OXSCTX goes.
	euscState euscState
	// pending identifies the exact queued OXSCTX to remove if the application
	// replaces or clears the selection before the next request.
	pending *ttiOXSCTX
}

// newEndUserSecCtxManager initializes the connection state from the authentication response.
func newEndUserSecCtxManager(conn *connection) *endUserSecCtxManager {
	manager := &endUserSecCtxManager{connection: conn}
	flag, err := conn.sessCtx.GetSessionProperties().GetTrimmedString("AUTH_CLIENT_EUSC_FLAG")
	if err != nil {
		return manager
	}
	value, err := strconv.Atoi(flag)
	if err != nil {
		common.Odl.Warn("Unable to parse AUTH_CLIENT_EUSC_FLAG", "error", err)
		return manager
	}
	manager.hashSupported = value&euscHashSupported != 0
	return manager
}

// SetEndUserSecurityContext validates context and selects it for subsequent
// database calls on this connection.
func (c *connection) SetEndUserSecurityContext(selectedCtx osql.EndUserSecurityContext) error {
	if c._isClosed || !c._isValid {
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.InvalidConnection, nil))
	}

	if err := c.validateEndUserSecCtx(selectedCtx); err != nil {
		return c.shelf.LocalizeError(err)
	}

	// copy caller-owned roles and attributes while sharing read-only json values
	selectedCtx.DataRoles = slices.Clone(selectedCtx.DataRoles)
	selectedCtx.Attributes = maps.Clone(selectedCtx.Attributes)
	euscManager := c.shelf._endUserSecCtxManager
	oxsctxMsg, err := euscManager.newPiggyback(selectedCtx)
	if err != nil {
		return c.shelf.LocalizeError(err)
	}
	streamer := c.shelf.GetMessageStreamer().(*piggybackStreamer)
	c.clearEndUserSecurityContext()
	streamer.piggybacksQueue = append(streamer.piggybacksQueue, oxsctxMsg)
	euscManager.context = selectedCtx
	euscManager.pending = oxsctxMsg
	euscManager.euscState = euscPending
	if common.Odl.Enabled(context.Background(), common.OlDebug) {
		common.Odl.Debug("Deep Data Security: explicit context selected")
	}
	return nil
}

// ClearEndUserSecurityContext stops propagating the selected context.
// No database call is made.
func (c *connection) ClearEndUserSecurityContext() {
	c.clearEndUserSecurityContext()
	if common.Odl.Enabled(context.Background(), common.OlDebug) {
		common.Odl.Debug("Deep Data Security: explicit context clear requested")
	}
}

// clearEndUserSecurityContext clears the current end user sec ctx.
func (c *connection) clearEndUserSecurityContext() {
	manager := c.shelf._endUserSecCtxManager
	if manager == nil {
		return
	}

	if manager.pending != nil {
		streamer := c.shelf.GetMessageStreamer().(*piggybackStreamer)
		for i, msg := range streamer.piggybacksQueue {
			if msg == manager.pending {
				streamer.piggybacksQueue = slices.Delete(streamer.piggybacksQueue, i, i+1)
				break
			}
		}
		manager.pending = nil
	}
	manager.context = osql.EndUserSecurityContext{}
	manager.euscState = euscUnset
}

// checkDeepDataSecuritySupport requires server support and a TLS connection.
func (c *connection) checkDeepDataSecuritySupport() error {
	if !c.shelf.GetCapabilities()[kpccapCtbBackportFeature1Xsctx].IsSet {
		return common.NewOracleError(oracleErrors.DeepDataSecurityNotSupported, nil)
	}
	if !c.ns.IsTLS() {
		common.Odl.Debug("Deep Data Security: TLS connection required")
		return common.NewOracleError(oracleErrors.DeepDataSecurityRequiresTLS, nil)
	}
	return nil
}

// piggybackToPrepend returns OXSCTX for a retained or provider-supplied context.
// An explicit message already in the queue is revalidated in place.
func (euscManager *endUserSecCtxManager) piggybackToPrepend(ctx context.Context) (*ttiOXSCTX, error) {
	if euscManager.euscState == euscPending {
		return nil, euscManager.connection.validateEndUserSecCtx(euscManager.context)
	}

	// an explicitly selected context takes precedence over the provider
	selected := euscManager.context
	if euscManager.euscState == euscUnset {
		registry := euscManager.connection.shelf.getProviderRegistry()
		if registry == nil {
			return nil, nil
		}
		provider, err := registry.Get(reflect.TypeOf((*providers.EndUserSecurityContextProvider)(nil)).Elem())
		if err != nil {
			return nil, common.NewOracleError(oracleErrors.InternalError, err)
		}
		if provider == nil {
			// no explicit context or provider is available
			return nil, nil
		}
		if common.Odl.Enabled(context.Background(), common.OlDebug) {
			common.Odl.Debug("Deep Data Security: calling context provider")
		}
		selected, err = provider.(providers.EndUserSecurityContextProvider).EndUserSecurityContext(ctx)
		if err != nil {
			common.Odl.Debug("Deep Data Security: provider failed")
			return nil, common.NewOracleError(oracleErrors.InternalError, err)
		}
	}

	if err := euscManager.connection.validateEndUserSecCtx(selected); err != nil {
		return nil, err
	}
	return euscManager.newPiggyback(selected)
}

// validateEndUserSecCtx checks connection support and validates the selected context.
func (c *connection) validateEndUserSecCtx(selected osql.EndUserSecurityContext) error {
	if err := c.checkDeepDataSecuritySupport(); err != nil {
		return err
	}
	if !isValidEndUserSecCtx(selected) {
		return common.NewOracleError(oracleErrors.InvalidEndUserSecurityContext, nil)
	}
	return nil
}

// newPiggyback builds the message for an already validated context.
func (euscManager *endUserSecCtxManager) newPiggyback(selected osql.EndUserSecurityContext) (*ttiOXSCTX, error) {
	useHash := euscManager.hashSupported && selected.NamedUser.Username == ""
	var authHash string
	if useHash {
		authHash = secCtxHash(selected)
	}

	// always send the full context
	payload, err := encodeEndUserSecCtx(selected)
	if err != nil {
		return nil, err
	}

	message, err := euscManager.connection.shelf.GetMessageFactory().GetMessageForFunction(TTIPFN, oXsctx)
	if err != nil {
		return nil, err
	}
	oxsctxMsg := message.(*ttiOXSCTX)
	oxsctxMsg.pairs = nil
	if useHash {
		oxsctxMsg.pairs = append(oxsctxMsg.pairs, newKeywordValuePairWithName("ORCL_XS_AUTH_HASH", authHash, nil, 0))
	}
	oxsctxMsg.pairs = append(oxsctxMsg.pairs, newKeywordValuePairWithName("ORCL_XS_AUTHZ_CONTEXT", "", payload, 0))
	if common.Odl.Enabled(context.Background(), common.OlDebug) {
		common.Odl.Debug("Deep Data Security: context prepared", "hash enabled", useHash)
	}
	return oxsctxMsg, nil
}

// secCtxHash computes the hash of the context tokens and data roles
func secCtxHash(selected osql.EndUserSecurityContext) string {
	roles := slices.Clone(selected.DataRoles)
	// order roles as jdbc does when generating the token hash
	slices.SortFunc(roles, func(a, b string) int {
		return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
	})
	roles = slices.Compact(roles)
	hash := sha256.New()
	_, _ = hash.Write([]byte(selected.EndUserToken))
	_, _ = hash.Write([]byte(selected.DatabaseAccessToken))
	for _, role := range roles {
		_, _ = hash.Write([]byte(strconv.Itoa(len(role))))
		_, _ = hash.Write([]byte(":"))
		_, _ = hash.Write([]byte(role))
	}
	return base64.StdEncoding.EncodeToString(hash.Sum(nil))
}

// isValidEndUserSecCtx checks the fields required for a security context.
func isValidEndUserSecCtx(selected osql.EndUserSecurityContext) bool {
	// the database access token is mandatory
	if selected.DatabaseAccessToken == "" {
		return false
	}

	// the end-user token and named user are mutually exclusive
	if selected.EndUserToken != "" && selected.NamedUser.Username != "" {
		return false
	}

	// a lookup key requires a name
	if selected.NamedUser.LookupKey != "" && selected.NamedUser.Username == "" {
		return false
	}

	// reject tokens only when a readable expiration has passed
	if validateJWTExpiration(selected.DatabaseAccessToken) != nil || validateJWTExpiration(selected.EndUserToken) != nil {
		return false
	}

	return true
}

// encodeEndUserSecCtx encodes a previously validated security context as OSON.
func encodeEndUserSecCtx(secCtx osql.EndUserSecurityContext) ([]byte, error) {
	// prepare the payload map with the required fields
	payload := map[string]any{"ver": "1.0"}

	payload["database_access_token"] = secCtx.DatabaseAccessToken
	if secCtx.EndUserToken != "" {
		payload["end_user_token"] = secCtx.EndUserToken
	}
	if secCtx.NamedUser.Username != "" {
		payload["end_user_name"] = secCtx.NamedUser.Username
		if secCtx.NamedUser.LookupKey != "" {
			payload["end_user_contextid"] = secCtx.NamedUser.LookupKey
		}
	}

	// sort and deduplicate a copy to preserve the selected roles
	if len(secCtx.DataRoles) > 0 {
		roles := slices.Clone(secCtx.DataRoles)
		slices.Sort(roles)
		roles = slices.Compact(roles)
		values := make([]any, len(roles))
		for i, role := range roles {
			values[i] = role
		}
		payload["data_roles"] = values
	}

	// prepare attributes in a stable order
	if len(secCtx.Attributes) > 0 {
		names := slices.Sorted(maps.Keys(secCtx.Attributes))
		values := make([]any, len(names))
		for i, name := range names {
			value, err := secCtx.Attributes[name].GetValue()
			if err != nil {
				return nil, common.NewOracleError(oracleErrors.InvalidEndUserSecurityContext, err)
			}
			values[i] = map[string]any{"name": name, "values": value}
		}
		payload["attributes"] = values
	}

	// encode the payload as OSON
	encoded, err := oson.Encode(payload)
	if err != nil {
		common.Odl.Debug("Deep Data Security: cannot encode context")
		return nil, common.NewOracleError(oracleErrors.InvalidEndUserSecurityContext, err)
	}

	return encoded, nil
}
