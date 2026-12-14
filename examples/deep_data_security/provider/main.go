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

// Package main demonstrates Deep Data Security with a connector provider.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/oracle/go-oracledb/v26/oracle"
	"github.com/oracle/go-oracledb/v26/oracle/providers"
	osql "github.com/oracle/go-oracledb/v26/oracle/sql"
)

// endUserKey identifies the local end user in a query context.
type endUserKey struct{}

// securityContextProvider obtains and caches an OCI IAM database access token
// and pairs it with the query's end user.
type securityContextProvider struct {
	client        *http.Client
	tokenEndpoint string
	clientID      string
	clientSecret  string
	scope         string

	mu            sync.Mutex
	databaseToken string
	refreshAt     time.Time
}

// EndUserSecurityContext supplies the context for the current database operation.
// It returns an error if the caller did not supply an end user.
func (p *securityContextProvider) EndUserSecurityContext(ctx context.Context) (osql.EndUserSecurityContext, error) {
	username, _ := ctx.Value(endUserKey{}).(string)
	if username == "" {
		return osql.EndUserSecurityContext{}, errors.New("missing end user in query context")
	}
	token, err := p.token(ctx)
	if err != nil {
		return osql.EndUserSecurityContext{}, err
	}
	return osql.EndUserSecurityContext{
		DatabaseAccessToken: token,
		NamedUser:           osql.NamedEndUser{Username: username},
	}, nil
}

// token returns the cached token or requests a replacement using client credentials.
func (p *securityContextProvider) token(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}
	now := time.Now()
	if now.Before(p.refreshAt) {
		return p.databaseToken, nil
	}

	form := url.Values{"grant_type": {"client_credentials"}, "scope": {p.scope}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(p.clientID, p.clientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("OCI IAM token request returned HTTP %d", resp.StatusCode)
	}

	var result struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", errors.New("invalid OCI IAM token response")
	}
	if result.AccessToken == "" || result.ExpiresIn <= 0 {
		return "", errors.New("OCI IAM token response has a missing token or invalid lifetime")
	}
	lifetime := time.Duration(result.ExpiresIn) * time.Second
	p.refreshAt = now.Add(lifetime - min(30*time.Second, lifetime/10))

	p.databaseToken = result.AccessToken
	return p.databaseToken, nil
}

// main prints the records visible to the sample local end users.
func main() {
	connectDescriptor := os.Getenv("DDS_CONNECT_DESCRIPTOR")
	databaseUser := os.Getenv("DDS_DB_USER")
	databasePassword := os.Getenv("DDS_DB_PASSWORD")
	if connectDescriptor == "" || databaseUser == "" || databasePassword == "" {
		log.Fatal("set DDS_CONNECT_DESCRIPTOR, DDS_DB_USER, and DDS_DB_PASSWORD")
	}

	domainURL := os.Getenv("DDS_OCI_DOMAIN_URL")
	clientID := os.Getenv("DDS_OCI_CLIENT_ID")
	clientSecret := os.Getenv("DDS_OCI_CLIENT_SECRET")
	scope := os.Getenv("DDS_OCI_DATABASE_SCOPE")
	if domainURL == "" || clientID == "" || clientSecret == "" || scope == "" {
		log.Fatal("set DDS_OCI_DOMAIN_URL, DDS_OCI_CLIENT_ID, DDS_OCI_CLIENT_SECRET, and DDS_OCI_DATABASE_SCOPE")
	}
	domain, err := url.Parse(domainURL)
	if err != nil || domain.Scheme != "https" || domain.Hostname() == "" {
		log.Fatal("DDS_OCI_DOMAIN_URL must be an HTTPS identity domain URL")
	}

	cfg := oracle.NewOracleDriverConfig()
	cfg.ConnectDescriptor = connectDescriptor
	cfg.Credentials.User = databaseUser
	cfg.Credentials.Password = databasePassword

	connector, err := oracle.NewOracleConnector(cfg)
	if err != nil {
		log.Fatal(err)
	}
	registrar := connector.(providers.ProviderRegistrar)
	registrar.RegisterProvider(&securityContextProvider{
		client: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		tokenEndpoint: domain.JoinPath("oauth2/v1/token").String(),
		clientID:      clientID,
		clientSecret:  clientSecret,
		scope:         scope,
	})
	db := sql.OpenDB(connector)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()

	for _, localEndUser := range []string{"ebaker", "manderson"} {
		queryCtx := context.WithValue(ctx, endUserKey{}, localEndUser)

		fmt.Printf("%s can access:\n", localEndUser)
		rows, err := conn.QueryContext(queryCtx, "SELECT first_name, last_name, ssn FROM hr_app.employees ORDER BY employee_id")
		if err != nil {
			log.Fatal(err)
		}
		for rows.Next() {
			var firstName, lastName string
			var ssn sql.NullString
			if err := rows.Scan(&firstName, &lastName, &ssn); err != nil {
				rows.Close()
				log.Fatal(err)
			}
			ssnValue := "masked"
			if ssn.Valid {
				ssnValue = ssn.String
			}
			fmt.Printf("  %s %s, SSN: %s\n", firstName, lastName, ssnValue)
		}
		if err := rows.Close(); err != nil {
			log.Fatal(err)
		}
		if err := rows.Err(); err != nil {
			log.Fatal(err)
		}
	}
}
