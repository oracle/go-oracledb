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
	"os"
	"strings"
	"time"

	"github.com/oracle/go-oracledb/v26/oracle"
	"github.com/oracle/go-oracledb/v26/oracle/providers"
)

// endUserKey identifies the local end user in a query context.
type endUserKey struct{}

// securityContextProvider implements providers.EndUserSecurityContextProvider
type securityContextProvider struct {
	databaseToken string
}

var _ providers.EndUserSecurityContextProvider = (*securityContextProvider)(nil)

// EndUserSecurityContext implements [providers.EndUserSecurityContextProvider.EndUserSecurityContext].
func (p *securityContextProvider) EndUserSecurityContext(ctx context.Context) (oracle.EndUserSecurityContext, error) {
	// getting the username of the end-user created in the server
	username, _ := ctx.Value(endUserKey{}).(string)
	if username == "" {
		return oracle.EndUserSecurityContext{}, errors.New("missing end user in query context")
	}
	// create and return a security context with the database access token and the username from the query context
	return oracle.EndUserSecurityContext{
		DatabaseAccessToken: p.databaseToken,
		NamedUser:           oracle.NamedEndUser{Username: username},
	}, nil
}

// main prints the records visible to the sample local end users.
func main() {
	connectDescriptor := os.Getenv("DDS_CONNECT_DESCRIPTOR")
	databaseUser := os.Getenv("DDS_DB_USER")
	databasePassword := os.Getenv("DDS_DB_PASSWORD")
	tokenPath := os.Getenv("DDS_DATABASE_TOKEN_FILE")
	if connectDescriptor == "" || databaseUser == "" || databasePassword == "" || tokenPath == "" {
		log.Fatal("set DDS_CONNECT_DESCRIPTOR, DDS_DB_USER, DDS_DB_PASSWORD, and DDS_DATABASE_TOKEN_FILE")
	}

	tokenData, err := os.ReadFile(tokenPath)
	if err != nil {
		log.Fatal(err)
	}
	var tokenResponse struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(tokenData, &tokenResponse); err != nil {
		log.Fatal("DDS_DATABASE_TOKEN_FILE contains an invalid JSON token response")
	}
	databaseToken := strings.TrimSpace(tokenResponse.AccessToken)
	if databaseToken == "" {
		log.Fatal("DDS_DATABASE_TOKEN_FILE must contain a nonempty access_token")
	}

	cfg := oracle.NewOracleDriverConfig()
	cfg.ConnectDescriptor = connectDescriptor
	cfg.Credentials.User = databaseUser
	cfg.Credentials.Password = databasePassword

	connector, err := oracle.NewOracleConnector(cfg)
	if err != nil {
		log.Fatal(err)
	}
	// register before opening connections so each one uses the same provider
	registrar := connector.(providers.ProviderRegistrar)
	registrar.RegisterProvider(&securityContextProvider{databaseToken: databaseToken})
	db := sql.OpenDB(connector)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()

	for _, localEndUser := range []string{`"ebaker"`, `"manderson"`} {
		// select the user for this query without changing the connection's settings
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
