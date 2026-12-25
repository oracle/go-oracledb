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
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"unicode/utf16"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/ttc/oson"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	"github.com/oracle/go-oracledb/v26/oracle/providers"
)

// securityContextHashFlag marks server support for end-user security context hash optimization.
const securityContextHashFlag = 0x01

// securityContextSupport holds connection-level DDS support across pool reuse.
type securityContextSupport struct {
	// supportError records missing server DDS support or client TLS support.
	supportError oracleErrors.ErrorCode
	// supportsHash records negotiated security context hash support.
	supportsHash bool
}

// internalProvider implements providers.EndUserSecurityContextProvider
// for the connection's SetEndUserSecurityContext and ClearEndUserSecurityContext APIs.
type internalProvider struct {
	// selected is the context selected by SetEndUserSecurityContext.
	selected common.EndUserSecurityContext
}

// EndUserSecurityContext implements providers.EndUserSecurityContextProvider.
func (provider *internalProvider) EndUserSecurityContext(context.Context) (common.EndUserSecurityContext, error) {
	return provider.selected, nil
}

// securityContextStreamer implements a streamer that attaches an end-user
// security context to each TTC function request.
type securityContextStreamer struct {
	// MessageStreamer is the original streamer and its message queue.
	*MessageStreamer
	// connection is the connection sending the requests.
	connection *connection
	// provider supplies the security context for each request.
	provider providers.EndUserSecurityContextProvider
	// freshOxsctxMsg tracks the internal context until it leaves the outgoing queue.
	freshOxsctxMsg *list.Element
}

// initializeSecurityContextSupport records DDS, TLS, and context hash support
// during connection creation. If DDS and TLS are available and the application
// supplied a provider, it switches to a securityContextStreamer.
func (c *connection) initializeSecurityContextSupport() error {
	// look up the provider before checking support so an ignored provider produces a warning
	var provider providers.EndUserSecurityContextProvider
	if registry := c.shelf.getProviderRegistry(); registry != nil {
		registeredProvider, err := registry.Get(reflect.TypeFor[providers.EndUserSecurityContextProvider]())
		if err != nil {
			return common.NewOracleError(oracleErrors.InternalError, err)
		}
		if registeredProvider != nil {
			provider = registeredProvider.(providers.EndUserSecurityContextProvider)
		}
	}
	if !c.shelf.GetCapabilities()[kpccapCtbBackportFeature1Xsctx].IsSet {
		c.securityContextSupport.supportError = oracleErrors.DeepDataSecurityNotSupported
		if provider != nil {
			// TODO: discuss whether to reject the connection when the service lacks DDS support
			common.Odl.Warn("Deep Data Security: database service does not support DDS, ignoring the registered end-user security context provider")
		}
		return nil
	}

	if !c.ns.IsTLS() {
		c.securityContextSupport.supportError = oracleErrors.DeepDataSecurityRequiresTLS
		if common.Odl.Enabled(context.Background(), common.OlDebug) {
			common.Odl.Debug("Deep Data Security: TLS connection required")
		}
		return nil
	}

	// mark hash optimization as supported if applicable
	if c.shelf.GetCapabilities()[kpccapCtbBackportFeature1XsctxHash].IsSet {
		if rawFlags, err := c.sessCtx.GetSessionProperties().GetTrimmedString("AUTH_CLIENT_EUSC_FLAG"); err == nil {
			flags, err := strconv.Atoi(rawFlags)
			if err != nil {
				common.Odl.Warn("Unable to parse AUTH_CLIENT_EUSC_FLAG", "error", err)
			}
			c.securityContextSupport.supportsHash = flags&securityContextHashFlag != 0
		}
	}

	// switch the streamer to use the application-supplied provider
	if provider != nil {
		c.shelf.RegisterMessageStreamer(&securityContextStreamer{
			MessageStreamer: c.shelf.GetMessageStreamer().(*MessageStreamer),
			connection:      c,
			provider:        provider,
		})
	}
	if common.Odl.Enabled(context.Background(), common.OlDebug) {
		common.Odl.Debug("Deep Data Security: connection configured", "hasProvider", provider != nil, "hashSupported", c.securityContextSupport.supportsHash)
	}
	return nil
}

// SetEndUserSecurityContext selects a context without a database roundtrip.
// It rejects connections without DDS support or with an application-supplied
// provider. The first successful call switches to a securityContextStreamer;
// subsequent calls reuse it and replace the pending context piggyback.
// Validation or encoding failure leaves the previous selection and queue intact.
func (c *connection) SetEndUserSecurityContext(securityContext common.EndUserSecurityContext) error {
	// checking support of dds and if the conn is using TLS
	if c.securityContextSupport.supportError != "" {
		return c.shelf.LocalizeError(common.NewOracleError(c.securityContextSupport.supportError, nil))
	}
	registered, err := c.hasSecurityContextProvider()
	if err != nil {
		return c.shelf.LocalizeError(err)
	}
	if registered {
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.EndUserSecurityContextProviderRegistered, nil))
	}

	// there are 2 levels of checks:
	// 1- if the streamer had been swiched which gives 2 possibilities:
	// 	a- the streamer was swiched because of the application had registred a provider
	//     in this case, we must return an error
	//  b- the streamer was switched by a previous call to `SetEndUserSecurityContext`
	// 		which is fine, no need to switch the streamer
	// 2- the streamer hadn't been switched which means the user hadn't registered
	//    a provider and this is the first call to `SetEndUserSecurityContext`
	// 		and we need to create a new streamer and switch it
	streamer, present := c.shelf.GetMessageStreamer().(*securityContextStreamer)
	if present {
		if _, internal := streamer.provider.(*internalProvider); !internal {
			return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.EndUserSecurityContextProviderRegistered, nil))
		}
	}

	// validate and encode before changing the sec ctx
	if !isValidSecurityContext(securityContext) {
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.InvalidEndUserSecurityContext, nil))
	}
	oxsctxMsg, err := c.buildOXSCTXMessage(securityContext)
	if err != nil {
		return c.shelf.LocalizeError(err)
	}
	// switch on the first set or after a clear; later calls reuse the streamer
	if !present {
		streamer = &securityContextStreamer{
			MessageStreamer: c.shelf.GetMessageStreamer().(*MessageStreamer),
			connection:      c,
			provider:        &internalProvider{},
		}
		c.shelf.RegisterMessageStreamer(streamer)
	}

	// the `SetEndUserSecurityContext` can be called multiple times before sending a `TTIFUN`
	// in this case we need to make sure to remove the old context
	// this will optimize instead of sending it to the database and replace by the new one
	if oxsctxEntry := streamer.freshOxsctxMsg; oxsctxEntry != nil {
		streamer.outgoingMessages.Remove(oxsctxEntry)
	}
	streamer.freshOxsctxMsg = streamer.outgoingMessages.PushBack(oxsctxMsg)

	// the provider should have a hard copy of the security context
	provider := streamer.provider.(*internalProvider)
	securityContext.DataRoles = slices.Clone(securityContext.DataRoles)
	securityContext.Attributes = maps.Clone(securityContext.Attributes)
	for name, values := range securityContext.Attributes {
		securityContext.Attributes[name] = cloneSecurityAttribute(values).(map[string]any)
	}
	// setting the new security context for the internal provider
	provider.selected = securityContext
	if common.Odl.Enabled(context.Background(), common.OlDebug) {
		common.Odl.Debug("Deep Data Security: internal context selected")
	}
	return nil
}

// cloneSecurityAttribute copies the mutable values in a validated attribute.
// Encoding the context before copying it rejects cycles and unsupported types.
func cloneSecurityAttribute(value any) any {
	switch v := value.(type) {
	case map[string]any:
		object := maps.Clone(v)
		for key, child := range v {
			object[key] = cloneSecurityAttribute(child)
		}
		return object
	case []any:
		array := slices.Clone(v)
		for i, child := range v {
			array[i] = cloneSecurityAttribute(child)
		}
		return array
	case []byte:
		return slices.Clone(v)
	}
	return value
}

// ClearEndUserSecurityContext removes the internal selection, if any.
// It rejects attempts to clear an application provider.
func (c *connection) ClearEndUserSecurityContext() error {
	if c.securityContextSupport.supportError != "" {
		return c.shelf.LocalizeError(common.NewOracleError(c.securityContextSupport.supportError, nil))
	}
	registered, err := c.hasSecurityContextProvider()
	if err != nil {
		return c.shelf.LocalizeError(err)
	}
	if registered {
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.EndUserSecurityContextProviderRegistered, nil))
	}
	// if there is no streamer registered we are fine
	streamer, present := c.shelf.GetMessageStreamer().(*securityContextStreamer)
	if !present {
		return nil
	}
	// if the user has registered a provider, we should return an error
	if _, internal := streamer.provider.(*internalProvider); !internal {
		return c.shelf.LocalizeError(common.NewOracleError(oracleErrors.EndUserSecurityContextProviderRegistered, nil))
	}

	// cleanup and switch back the original streamer
	c.clearEndUserSecurityContext()
	if common.Odl.Enabled(context.Background(), common.OlDebug) {
		common.Odl.Debug("Deep Data Security: internal context cleared")
	}
	return nil
}

// hasSecurityContextProvider reports whether the connector has an application provider registered.
func (c *connection) hasSecurityContextProvider() (bool, error) {
	registry := c.shelf.getProviderRegistry()
	if registry == nil {
		return false, nil
	}
	provider, err := registry.Get(reflect.TypeFor[providers.EndUserSecurityContextProvider]())
	if err != nil {
		return false, common.NewOracleError(oracleErrors.InternalError, err)
	}
	if provider != nil {
		if common.Odl.Enabled(context.Background(), common.OlDebug) {
			common.Odl.Debug("Deep Data Security: application provider is registered")
		}
	}
	return provider != nil, nil
}

// clearEndUserSecurityContext releases the borrower's internal selection and
// restores the original streamer. Application providers survive pool reuse.
func (c *connection) clearEndUserSecurityContext() {
	// leave the original streamer and application-supplied providers unchanged
	streamer, active := c.shelf.GetMessageStreamer().(*securityContextStreamer)
	if !active {
		return
	}
	provider, internal := streamer.provider.(*internalProvider)
	if !internal {
		return
	}
	provider.selected = common.EndUserSecurityContext{}
	if oxsctxEntry := streamer.freshOxsctxMsg; oxsctxEntry != nil {
		streamer.outgoingMessages.Remove(oxsctxEntry)
		streamer.freshOxsctxMsg = nil
	}
	c.shelf.RegisterMessageStreamer(streamer.MessageStreamer)
}

// Push binds an end-user security context to a request when its TTIFUN arrives. An internal
// OXSCTX queued by Set keeps its position among the other piggybacks.
// A retained or provider-supplied OXSCTX precedes all queued piggybacks.
func (streamer *securityContextStreamer) Push(ctx context.Context, msg driverCommon.Message[driverCommon.MessageType]) error {
	if msg == nil || msg.GetMsgCode() != TTIFUN {
		return streamer.MessageStreamer.Push(ctx, msg)
	}

	// a fresh context from Set is already pushed in API call order
	if provider, internal := streamer.provider.(*internalProvider); internal && streamer.freshOxsctxMsg != nil {
		// read through the internal provider, which always returns a nil error
		securityContext, _ := provider.EndUserSecurityContext(ctx)
		// set validated the token when it queued the context, but the token may
		// have expired before this request; reject it before sending any bytes
		if validateJWTExpiration(securityContext.DatabaseAccessToken) != nil || validateJWTExpiration(securityContext.EndUserToken) != nil {
			return common.NewOracleError(oracleErrors.InvalidEndUserSecurityContext, nil)
		}
		return streamer.MessageStreamer.Push(ctx, msg)
	}

	// the retained/provided sec ctx should be marshalled before all the other piggybacks for this TTIFUN call
	securityContext, err := streamer.provider.EndUserSecurityContext(ctx)
	if err != nil {
		common.Odl.Debug("Deep Data Security: provider failed")
		return common.NewOracleError(oracleErrors.InternalError, err)
	}
	if !isValidSecurityContext(securityContext) {
		return common.NewOracleError(oracleErrors.InvalidEndUserSecurityContext, nil)
	}

	oxsctxMsg, err := streamer.connection.buildOXSCTXMessage(securityContext)
	if err != nil {
		return err
	}

	marshaller := streamer.shelf.GetMarshaller()
	header := messageHeader{messageType: oxsctxMsg.GetMsgCode()}
	if err := header.MarshalTo(ctx, marshaller); err != nil {
		streamer.connection._isValid = false
		common.Odl.Debug("Deep Data Security: failed to marshal context header", "error", err)
		return common.NewOracleError(oracleErrors.StreamerWriteError, err)
	}
	if err := oxsctxMsg.MarshalTo(ctx, marshaller); err != nil {
		streamer.connection._isValid = false
		common.Odl.Debug("Deep Data Security: failed to marshal context", "error", err)
		return common.NewOracleError(oracleErrors.StreamerWriteError, err)
	}
	return streamer.MessageStreamer.Push(ctx, msg)
}

// Flush delegates flushing and clears the fresh context reference on success.
// The caller handles flush failures.
func (streamer *securityContextStreamer) Flush(ctx context.Context) error {
	if err := streamer.MessageStreamer.Flush(ctx); err != nil {
		return err
	}
	streamer.freshOxsctxMsg = nil
	return nil
}

// Drain discards queued messages in the requested direction. Draining outgoing
// messages releases the fresh message reference.
func (streamer *securityContextStreamer) Drain(ctx context.Context, direction driverCommon.StreamDirection) (int, int) {
	in, out := streamer.MessageStreamer.Drain(ctx, direction)
	if out >= 0 {
		streamer.freshOxsctxMsg = nil
	}
	return in, out
}

// buildOXSCTXMessage constructs an OXSCTX message for a given EndUserSecurityContext.
func (c *connection) buildOXSCTXMessage(selected common.EndUserSecurityContext) (*ttiOXSCTX, error) {
	// hash optimazation does not apply on local end-users
	useHash := c.securityContextSupport.supportsHash && selected.NamedUser.Username == ""
	var authHash string
	if useHash {
		authHash = securityContextHash(selected)
	}

	// encode to OSON
	payload, err := encodeSecurityContext(selected)
	if err != nil {
		return nil, err
	}

	// check wire limit
	if len(payload) > maxXsctxValueLength {
		return nil, common.NewOracleError(oracleErrors.InvalidEndUserSecurityContext, nil)
	}

	// create the actual TTC message
	message, err := c.shelf.GetMessageFactory().GetMessageForFunction(TTIPFN, oXsctx)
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

// securityContextHash hashes both tokens and the distinct roles in UTF-16
// sort order. Each role is prefixed by its byte length to delimit adjacent names.
func securityContextHash(selected common.EndUserSecurityContext) string {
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

// isValidSecurityContext checks the fields required for a security context.
func isValidSecurityContext(selected common.EndUserSecurityContext) bool {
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

// encodeSecurityContext encodes a previously validated security context as OSON.
func encodeSecurityContext(securityContext common.EndUserSecurityContext) ([]byte, error) {
	// prepare the payload map with the required fields
	payload := map[string]any{"ver": "1.0"}

	payload["database_access_token"] = securityContext.DatabaseAccessToken
	if securityContext.EndUserToken != "" {
		payload["end_user_token"] = securityContext.EndUserToken
	}
	if securityContext.NamedUser.Username != "" {
		payload["end_user_name"] = securityContext.NamedUser.Username
		if securityContext.NamedUser.LookupKey != "" {
			payload["end_user_contextid"] = securityContext.NamedUser.LookupKey
		}
	}

	// sort and deduplicate a copy to preserve the selected roles
	if len(securityContext.DataRoles) > 0 {
		roles := slices.Clone(securityContext.DataRoles)
		slices.Sort(roles)
		roles = slices.Compact(roles)
		values := make([]any, len(roles))
		for i, role := range roles {
			values[i] = role
		}
		payload["data_roles"] = values
	}

	// prepare attributes in a stable order
	if len(securityContext.Attributes) > 0 {
		names := slices.Sorted(maps.Keys(securityContext.Attributes))
		values := make([]any, len(names))
		for i, name := range names {
			values[i] = map[string]any{"name": name, "values": securityContext.Attributes[name]}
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
