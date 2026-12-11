/*
** Copyright (c) 2026 Oracle and/or its affiliates.
**
** The Universal Permissive License (UPL), Version 1.0
**
** Subject to the condition set forth below, permission is hereby granted to any
** person obtaining a copy of this software, associated documentation and/or data
** (collectively, the "Software"), free of charge and under any and all copyright
** and/or patent rights owned or freely licensable by each licensor hereunder
** covering either (i) the unmodified Software as contributed to or provided by
** such licensors, or (ii) the Larger Works (as defined below), to deal in both
** the Software and any piece of software and/or hardware listed in the
** lrgrwrks.txt file if one is included with the Software (each a "Larger Work"
** to which the Software is contributed by such licensors), without restriction,
** including without limitation the rights to copy, create derivative works of,
** display, perform, and distribute the Software, and to sublicense the foregoing
** rights on either these or other terms.
**
** This license is subject to the condition that the above copyright notice and
** either this complete permission notice or at a minimum a reference to the UPL
** must be included in all copies or substantial portions of the Software.
**
** THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
** IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
** FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
** AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
** LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
** OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
** SOFTWARE.
 */

// Package azure provides Microsoft Entra ID (formerly Azure AD) access tokens
// for Oracle Database token authentication.
package azure

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
)

const defaultRefreshBeforeExpiry = 5 * time.Minute

// Config configures an Azure AD token provider.
type Config struct {
	// Credential supplies the Azure SDK credential used to request tokens. When
	// nil, New creates an azidentity.DefaultAzureCredential.
	Credential azcore.TokenCredential
	// Scopes contains the Microsoft Entra ID scopes requested from Azure. For a
	// v2 database application, this is commonly
	// "<application-id-uri>/.default"; use the exact scope configured for the
	// database application.
	Scopes []string
	// Scope is a convenience for callers requesting one scope. Scopes takes
	// precedence when it is non-empty.
	Scope string
	// RefreshBeforeExpiry controls how early Token refreshes the current token.
	// Zero uses the default five-minute window. Negative values are rejected.
	RefreshBeforeExpiry time.Duration
}

// Provider obtains Microsoft Entra ID access tokens and caches them until they
// enter the configured refresh window. It implements the driver's
// TokenAuthenticationProvider interface structurally.
type Provider struct {
	// mu protects token, expires, refreshing, and refreshDone. credential,
	// scopes, refreshBeforeExpiry, and now are immutable after construction.
	mu sync.Mutex
	// credential obtains Microsoft Entra ID access tokens.
	credential azcore.TokenCredential
	// scopes are the normalized token request scopes.
	scopes []string
	// refreshBeforeExpiry controls how early a cached token is replaced.
	refreshBeforeExpiry time.Duration
	// token is the newest successfully issued token.
	token string
	// expires is token's expiration time.
	expires time.Time
	// refreshing reports whether one caller is currently obtaining a token.
	refreshing bool
	// refreshDone is closed when the active refresh finishes, waking waiters.
	refreshDone chan struct{}
	// now supplies wall-clock time; production uses time.Now and tests inject it.
	now func() time.Time
}

// dependencies is a private dependency-injection bundle used by newProvider.
// Tests replace the credential factory and clock so lifecycle and failure paths
// run offline without contacting Microsoft Entra ID.
type dependencies struct {
	now           func() time.Time
	newCredential func() (azcore.TokenCredential, error)
}

// New constructs an Azure AD token provider. If Config.Credential is nil, the
// Azure SDK's DefaultAzureCredential is created and used.
//
// The caller must provide at least one Azure scope. For an Oracle Database
// application using v2 tokens, request the database application's configured
// scope, commonly "<application-id-uri>/.default".
func New(config Config) (*Provider, error) {
	return newProvider(config, dependencies{
		now: time.Now,
		newCredential: func() (azcore.TokenCredential, error) {
			return azidentity.NewDefaultAzureCredential(nil)
		},
	})
}

// newProvider validates config and builds a provider with injected
// dependencies.
func newProvider(config Config, deps dependencies) (*Provider, error) {
	config, err := config.normalized()
	if err != nil {
		return nil, err
	}
	if deps.now == nil {
		return nil, fmt.Errorf("create Azure AD token provider: clock is nil")
	}
	credential := config.Credential
	if credential == nil {
		if deps.newCredential == nil {
			return nil, fmt.Errorf("create Azure AD token provider: credential factory is nil")
		}
		credential, err = deps.newCredential()
		if err != nil {
			return nil, fmt.Errorf("create Azure AD credential: %w", err)
		}
	}
	if credential == nil {
		return nil, fmt.Errorf("create Azure AD credential: credential is nil")
	}
	return &Provider{
		credential:          credential,
		scopes:              config.Scopes,
		refreshBeforeExpiry: config.RefreshBeforeExpiry,
		now:                 deps.now,
	}, nil
}

// normalized trims and validates the token request configuration.
func (config Config) normalized() (Config, error) {
	if config.RefreshBeforeExpiry < 0 {
		return Config{}, fmt.Errorf("Azure AD token provider requires non-negative RefreshBeforeExpiry")
	}
	if config.RefreshBeforeExpiry == 0 {
		config.RefreshBeforeExpiry = defaultRefreshBeforeExpiry
	}

	if len(config.Scopes) == 0 && strings.TrimSpace(config.Scope) != "" {
		config.Scopes = []string{config.Scope}
	}
	if len(config.Scopes) == 0 {
		return Config{}, fmt.Errorf("Azure AD token provider requires at least one Scope")
	}
	normalizedScopes := make([]string, len(config.Scopes))
	for index, scope := range config.Scopes {
		scope = strings.TrimSpace(scope)
		if scope == "" {
			return Config{}, fmt.Errorf("Azure AD token provider requires non-empty scopes")
		}
		if strings.IndexFunc(scope, func(value rune) bool {
			return unicode.IsSpace(value) || unicode.IsControl(value)
		}) >= 0 {
			return Config{}, fmt.Errorf("Azure AD token provider scope must not contain whitespace or control characters")
		}
		normalizedScopes[index] = scope
	}
	config.Scopes = normalizedScopes
	config.Scope = normalizedScopes[0]
	return config, nil
}

// Token returns the cached token if it is still fresh; otherwise, it obtains a
// replacement. One caller performs refresh work while other callers wait on a
// completion channel without holding mu. Waiters loop to recheck shared state
// because the active refresh may fail or return a token near its refresh window.
func (provider *Provider) Token(ctx context.Context) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		provider.mu.Lock()
		now := provider.now()
		if provider.token != "" && now.Add(provider.refreshBeforeExpiry).Before(provider.expires) {
			token := provider.token
			provider.mu.Unlock()
			return token, nil
		}
		if provider.refreshing {
			done := provider.refreshDone
			provider.mu.Unlock()
			slog.DebugContext(ctx, "waiting for Azure AD token refresh")
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-done:
				continue
			}
		}
		provider.refreshing = true
		provider.refreshDone = make(chan struct{})
		done := provider.refreshDone
		provider.mu.Unlock()
		slog.DebugContext(ctx, "starting Azure AD token refresh")

		accessToken, err := provider.requestToken(ctx, now)

		provider.mu.Lock()
		if err == nil {
			provider.token = accessToken.Token
			provider.expires = accessToken.ExpiresOn
		}
		provider.refreshing = false
		provider.refreshDone = nil
		close(done)
		provider.mu.Unlock()
		if err != nil {
			return "", err
		}
		slog.DebugContext(ctx, "completed Azure AD token refresh", "expires", accessToken.ExpiresOn)
		return accessToken.Token, nil
	}
}

// requestToken asks Azure for one access token and validates the response
// before it is published to the cache.
func (provider *Provider) requestToken(ctx context.Context, now time.Time) (azcore.AccessToken, error) {
	if err := ctx.Err(); err != nil {
		return azcore.AccessToken{}, err
	}
	accessToken, err := provider.credential.GetToken(ctx, policy.TokenRequestOptions{
		Scopes: append([]string(nil), provider.scopes...),
	})
	if err != nil {
		return azcore.AccessToken{}, fmt.Errorf("get Azure AD database token: %w", err)
	}
	if strings.TrimSpace(accessToken.Token) == "" {
		return azcore.AccessToken{}, fmt.Errorf("Azure SDK returned an empty Azure AD database token")
	}
	if !accessToken.ExpiresOn.After(now) {
		return azcore.AccessToken{}, fmt.Errorf("Azure SDK returned an expired Azure AD database token")
	}
	return accessToken, nil
}
