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
	"fmt"
	"reflect"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	oracleconfig "github.com/oracle/go-oracledb/v26/oracle/config"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
	oracleProviders "github.com/oracle/go-oracledb/v26/oracle/providers"
)

type connectionInstantiator struct {
	negotiator          Negotiator
	authenticator       Authenticator
	dataBuffer          driverCommon.DataBuffer
	ns                  driverCommon.NetworkSession
	driverConfig        *oracleconfig.OracleDriverConfig
	newConnectionFunc   func(context.Context, *ttiShelf[driverCommon.MessageType], *driverCommon.SessionContext, driverCommon.NetworkSession) (*connection, error)
	localizationService common.LocalizationService
	providerRegistry    common.Registry[oracleProviders.Provider]
	uuid                string // session uuid to be used
}

// NewTTCConnectionInstantiator creates a new TTC connection instantiator.
//
// Parameters:
//   - config: the Oracle driver configuration for the connection attempt.
//   - ns: the established network session used by TTC.
//   - providerRegistry: the provider registry available to the authenticator for this attempt.
//
// Returns:
//   - the TTC connection instantiator bound to ns.
//   - an error if the authenticator or instantiator cannot be initialized.
func NewTTCConnectionInstantiator(uuid string, config *oracleconfig.OracleDriverConfig, ns driverCommon.NetworkSession, providerRegistry common.Registry[oracleProviders.Provider]) (driverCommon.ConnectionInstantiator, error) {
	dataBuffer := ns.(driverCommon.DataBuffer)
	negotiator := GetNegotiator(dataBuffer, config)
	localizationService := common.NewLocalizationService(config.Locale.ClientLanguage)

	authenticator, err := GetAuthenticator(config, providerRegistry)
	if err != nil {
		return nil, err
	}
	return &connectionInstantiator{
		negotiator:          negotiator,
		authenticator:       authenticator,
		dataBuffer:          dataBuffer,
		ns:                  ns,
		driverConfig:        config,
		newConnectionFunc:   newConnection,
		localizationService: localizationService,
		providerRegistry:    providerRegistry,
		uuid:                uuid,
	}, nil
}

// GetConnection returns a TTC connection to the database that implements
// driver.Conn.
//
// Parameters:
//   - ctx: the context controlling negotiation, authentication, and connection setup.
//
// Returns:
//   - the established driver connection.
//   - an error if negotiation, authentication, or connection creation fails.
func (connInstantiator *connectionInstantiator) GetConnection(ctx context.Context) (driver.Conn, error) {
	if connInstantiator.localizationService == nil {
		return nil, common.NewOracleError(oracleErrors.MissingLocalizationService, nil)
	}

	// Perform wire negotiation; capture session context, shelf and capability
	sessCtx, shelf, err := connInstantiator.negotiator.Negotiate(ctx)
	if err != nil {
		return nil, connInstantiator.localizationService.LocalizeError(err)
	}

	// After the session context is created, set client properties that will be needed
	// by the client for authentication
	sessCtx.GetClientProperties().SetProperty(driverCommon.RemoteAddress, connInstantiator.ns.GetRemoteAddress())
	sessCtx.GetClientProperties().SetProperty(driverCommon.RemotePort, connInstantiator.ns.GetRemotePort())
	sessCtx.GetClientProperties().SetProperty(driverCommon.ConnectDescriptor, connInstantiator.driverConfig.ConnectDescriptor)

	sessCtx.GetClientProperties().SetProperty(driverCommon.SessionUuid, connInstantiator.uuid)

	// Add connection properties to the shelf for downstream consumers.
	shelf.UpdateDriverConfig(connInstantiator.driverConfig)
	// Negotiation creates the marshaller before connection properties are
	// attached to the shelf. Apply the configured LOB prefetch size now so the
	// marshaller's CLR safety limit follows the connection configuration.
	if marshalEngine, ok := shelf.GetMarshaller().(*MarshalEngine); ok {
		marshalEngine.setDefaultLobPrefetchSize(
			int64(connInstantiator.driverConfig.DriverProperties.GetDefaultLobPrefetchSize()),
		)
	}
	// Register connection services for downstream consumers.
	shelf.RegisterLocalizationService(connInstantiator.localizationService)
	shelf.registerProviderRegistry(connInstantiator.providerRegistry)

	// register server to client piggyback callbacks
	registerServerToClientPiggybacks(shelf, sessCtx)

	// Initialise authenticator
	if authenticator, ok := connInstantiator.authenticator.(ttiShelfUser); ok {
		authenticator.SetShelf(shelf)
	}
	if sessionContextUser, ok := connInstantiator.authenticator.(SessionContextUser); ok {
		sessionContextUser.SetSessionContext(sessCtx)
	}

	// Authenticate
	err = connInstantiator.authenticator.Authenticate(ctx)
	if err != nil {
		return nil, err
	}

	// snapshot session
	sessCtx.GetSessionProperties().Snapshot()

	common.Odl.Finest("Create the connection")
	conn, err := connInstantiator.newConnectionFunc(ctx, shelf, sessCtx, connInstantiator.ns)
	if err != nil {
		return nil, err
	}

	// Build and register request-boundary callbacks for the connection.
	common.Odl.Finest("Build and register request-boundary callbacks")
	callbacks := buildRequestBoundaryCallbacks(conn)
	conn.initializeRequestBoundaryCallbacks(callbacks.requestStartCallbacks, callbacks.requestEndCallbacks)

	// Run connection-initialization callbacks
	common.Odl.Finest("Running connection initialization callbacks")
	if err := runRequestBoundaryCallbacks(ctx, callbacks.newConnectionCallbacks); err != nil {
		return nil, err
	}

	common.Odl.Debug("Connect end")
	return conn, nil
}

// buildRequestBoundaryCallbacks builds request-boundary callbacks for the connection.
func buildRequestBoundaryCallbacks(conn *connection) *requestCallbacks {
	callbacks := newRequestBoundaryCallbacks()

	// Add end-request callback that rolls back active transaction.
	addRollbackEndRequestCallback(callbacks, conn)
	// Add begin-request and end-request callbacks.
	addBeginEndRequestCallbacks(callbacks, conn)

	return callbacks
}

// *** Authenticator Factory ***

// GetAuthenticator selects the authenticator to use for the supplied driver
// configuration and provider registry.
//
// Parameters:
//   - parameters: the Oracle driver configuration to inspect.
//   - providerRegistry: the provider registry available to token-based authentication.
//
// Returns:
//   - the authenticator matching the supplied configuration.
//   - an error if no suitable authenticator can be created.
func GetAuthenticator(parameters *oracleconfig.OracleDriverConfig, providerRegistry common.Registry[oracleProviders.Provider]) (Authenticator, error) {
	common.Odl.Debug("New authenticator requested for", "parameters", parameters)

	if parameters == nil {
		// this should never happen
		return nil, common.NewOracleError(oracleErrors.InternalError, nil)
	}

	if len(parameters.Credentials.User) > 0 {
		if len(parameters.Credentials.Password) > 0 {
			return createPasswordAuthenticator(parameters)
		}
	} else {
		common.Odl.Fine("No user in credentials")
		if len(parameters.Credentials.Password) > 0 {
			// if there is a password but no username
			return nil, common.NewOracleError(oracleErrors.EmptyUsernameError, nil, nil)
		}
		provider, err := providerRegistry.Get(reflect.TypeOf((*oracleProviders.TokenAuthenticationProvider)(nil)).Elem())
		if err != nil {
			return nil, common.NewOracleError(oracleErrors.NoAuthenticatorError, err, nil)
		}
		if provider != nil {
			tokenProvider := provider.(oracleProviders.TokenAuthenticationProvider)
			return newTokenAuthenticator(tokenProvider), nil
		}

	}
	return nil, common.NewOracleError(oracleErrors.NoAuthenticatorError, nil, nil)
}

func createPasswordAuthenticator(parameters *oracleconfig.OracleDriverConfig) (Authenticator, error) {
	if len(parameters.Credentials.LogonMode) > 0 {
		var mode, _ = common.GetLogonModeFromString(parameters.Credentials.LogonMode)
		common.Odl.Debug(fmt.Sprintf("logonMode set to [%s]", mode))
		return newPasswordAuthenticatorWithLogonMode(parameters.Credentials.User,
			parameters.Credentials.Password,
			mode,
			parameters.ConnectDescriptor), nil
	}
	return newPasswordAuthenticator(parameters.Credentials.User,
		parameters.Credentials.Password,
		parameters.ConnectDescriptor), nil
}

// *** Negotiator Factory ***

// GetNegotiator returns the default Negotiator implementation with the connection properties.
// TODO : we should not have to pass the buffer here...
func GetNegotiator(transport driverCommon.DataBuffer, connectionProperties *oracleconfig.OracleDriverConfig) Negotiator {
	n := newConnectionNegotiator()
	n.SetDataBuffer(transport)
	n.SetConnectionProperties(connectionProperties)
	return n
}
