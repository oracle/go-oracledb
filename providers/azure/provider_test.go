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

package azure

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
)

const testScope = "https://database.example.test/.default"

var _ interface {
	Token(context.Context) (string, error)
} = (*Provider)(nil)

type tokenResult struct {
	token   string
	expires time.Time
	err     error
}

type recordingCredential struct {
	mu      sync.Mutex
	results []tokenResult
	scopes  [][]string
	calls   int
}

func (credential *recordingCredential) GetToken(_ context.Context, options policy.TokenRequestOptions) (azcore.AccessToken, error) {
	credential.mu.Lock()
	defer credential.mu.Unlock()
	credential.scopes = append(credential.scopes, append([]string(nil), options.Scopes...))
	index := credential.calls
	credential.calls++
	if len(credential.results) == 0 {
		return azcore.AccessToken{}, nil
	}
	if index >= len(credential.results) {
		index = len(credential.results) - 1
	}
	result := credential.results[index]
	return azcore.AccessToken{Token: result.token, ExpiresOn: result.expires}, result.err
}

func (credential *recordingCredential) callCount() int {
	credential.mu.Lock()
	defer credential.mu.Unlock()
	return credential.calls
}

func (credential *recordingCredential) requestedScopes(index int) []string {
	credential.mu.Lock()
	defer credential.mu.Unlock()
	return append([]string(nil), credential.scopes[index]...)
}

type blockingCredential struct {
	started chan struct{}
	release chan struct{}
	token   azcore.AccessToken
	once    sync.Once
}

func (credential *blockingCredential) GetToken(ctx context.Context, _ policy.TokenRequestOptions) (azcore.AccessToken, error) {
	credential.once.Do(func() { close(credential.started) })
	select {
	case <-ctx.Done():
		return azcore.AccessToken{}, ctx.Err()
	case <-credential.release:
		return credential.token, nil
	}
}

func testDependencies(now *time.Time, credential azcore.TokenCredential) dependencies {
	return dependencies{
		now:           func() time.Time { return *now },
		newCredential: func() (azcore.TokenCredential, error) { return credential, nil },
	}
}

func newTestProvider(t *testing.T, now *time.Time, credential azcore.TokenCredential) *Provider {
	t.Helper()
	provider, err := newProvider(Config{Credential: credential, Scopes: []string{testScope}}, testDependencies(now, credential))
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func TestConfigNormalization(t *testing.T) {
	cases := []struct {
		name   string
		config Config
		want   string
	}{
		{name: "missing scopes", config: Config{}, want: "requires at least one Scope"},
		{name: "empty scope", config: Config{Scopes: []string{" "}}, want: "requires non-empty scopes"},
		{name: "scope whitespace", config: Config{Scopes: []string{"database scope"}}, want: "must not contain whitespace"},
		{name: "negative refresh window", config: Config{Scopes: []string{testScope}, RefreshBeforeExpiry: -time.Second}, want: "non-negative RefreshBeforeExpiry"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			_, err := test.config.normalized()
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("normalized() error = %v, want %q", err, test.want)
			}
		})
	}

	config, err := (Config{
		Scope:               " " + testScope + " ",
		RefreshBeforeExpiry: time.Minute,
	}).normalized()
	if err != nil {
		t.Fatal(err)
	}
	if len(config.Scopes) != 1 || config.Scopes[0] != testScope || config.Scope != testScope {
		t.Fatalf("normalized scopes = %#v, scope = %q", config.Scopes, config.Scope)
	}
	if config.RefreshBeforeExpiry != time.Minute {
		t.Fatalf("refresh window = %v", config.RefreshBeforeExpiry)
	}

	config, err = (Config{Scopes: []string{" scope-1 ", "scope-2"}}).normalized()
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(config.Scopes) != "[scope-1 scope-2]" {
		t.Fatalf("normalized scopes = %#v", config.Scopes)
	}
	if config.RefreshBeforeExpiry != defaultRefreshBeforeExpiry {
		t.Fatalf("default refresh window = %v", config.RefreshBeforeExpiry)
	}
}

func TestTokenCacheRefreshAndScopes(t *testing.T) {
	now := time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC)
	credential := &recordingCredential{results: []tokenResult{
		{token: "first-token", expires: now.Add(10 * time.Minute)},
		{token: "second-token", expires: now.Add(20 * time.Minute)},
	}}
	provider, err := newProvider(Config{
		Credential:          credential,
		Scopes:              []string{" scope-1 ", "scope-2"},
		RefreshBeforeExpiry: time.Minute,
	}, testDependencies(&now, credential))
	if err != nil {
		t.Fatal(err)
	}
	if token, err := provider.Token(context.Background()); err != nil || token != "first-token" {
		t.Fatalf("first Token() = %q, %v", token, err)
	}
	now = now.Add(8 * time.Minute)
	if token, err := provider.Token(context.Background()); err != nil || token != "first-token" {
		t.Fatalf("cached Token() = %q, %v", token, err)
	}
	now = now.Add(time.Minute)
	if token, err := provider.Token(context.Background()); err != nil || token != "second-token" {
		t.Fatalf("refreshed Token() = %q, %v", token, err)
	}
	if credential.callCount() != 2 {
		t.Fatalf("credential calls = %d, want 2", credential.callCount())
	}
	if got := credential.requestedScopes(0); fmt.Sprint(got) != "[scope-1 scope-2]" {
		t.Fatalf("requested scopes = %#v", got)
	}
}

func TestTokenErrorsAndCancellation(t *testing.T) {
	now := time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC)
	credentialError := errors.New("Azure unavailable")
	cases := []struct {
		name   string
		result tokenResult
		want   string
		cause  error
	}{
		{name: "credential", result: tokenResult{err: credentialError}, want: "get Azure AD database token", cause: credentialError},
		{name: "empty token", result: tokenResult{expires: now.Add(time.Hour)}, want: "empty Azure AD database token"},
		{name: "expired token", result: tokenResult{token: "expired", expires: now}, want: "expired Azure AD database token"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			credential := &recordingCredential{results: []tokenResult{test.result}}
			provider := newTestProvider(t, &now, credential)
			_, err := provider.Token(context.Background())
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("Token() error = %v, want %q", err, test.want)
			}
			if test.cause != nil && !errors.Is(err, test.cause) {
				t.Fatalf("Token() error = %v, want wrapped %v", err, test.cause)
			}
		})
	}

	credential := &recordingCredential{results: []tokenResult{{token: "token", expires: now.Add(time.Hour)}}}
	provider := newTestProvider(t, &now, credential)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provider.Token(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Token() error = %v", err)
	}
	if credential.callCount() != 0 {
		t.Fatalf("cancelled Token() made %d credential calls", credential.callCount())
	}
}

func TestProviderConcurrencyAndWaiterCancellation(t *testing.T) {
	now := time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC)
	credential := &blockingCredential{
		started: make(chan struct{}),
		release: make(chan struct{}),
		token:   azcore.AccessToken{Token: "shared-token", ExpiresOn: now.Add(time.Hour)},
	}
	provider := newTestProvider(t, &now, credential)
	leaderResult := make(chan error, 1)
	go func() {
		_, err := provider.Token(context.Background())
		leaderResult <- err
	}()
	<-credential.started

	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := provider.Token(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting Token() error = %v, want deadline exceeded", err)
	}

	close(credential.release)
	if err := <-leaderResult; err != nil {
		t.Fatalf("leader Token() error = %v", err)
	}

	const callers = 16
	var group sync.WaitGroup
	errorsSeen := make(chan error, callers)
	for range callers {
		group.Add(1)
		go func() {
			defer group.Done()
			got, err := provider.Token(context.Background())
			if err != nil {
				errorsSeen <- err
			} else if got != "shared-token" {
				errorsSeen <- fmt.Errorf("token = %q", got)
			}
		}()
	}
	group.Wait()
	close(errorsSeen)
	for err := range errorsSeen {
		t.Error(err)
	}
}

func TestNewCredentialFactory(t *testing.T) {
	now := time.Date(2026, 8, 31, 0, 0, 0, 0, time.UTC)
	credential := &recordingCredential{}
	called := false
	provider, err := newProvider(Config{Scopes: []string{testScope}}, dependencies{
		now: func() time.Time { return now },
		newCredential: func() (azcore.TokenCredential, error) {
			called = true
			return credential, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called || provider.credential != credential {
		t.Fatal("newProvider did not use the injected credential factory")
	}
}
