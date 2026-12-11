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

// Package main shows Microsoft Entra ID token authentication using the Azure
// token provider registered on an Oracle connector.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	azureProvider "github.com/oracle/go-oracledb/providers/azure"
	"github.com/oracle/go-oracledb/v26/oracle"
	oracleProviders "github.com/oracle/go-oracledb/v26/oracle/providers"
)

func main() {
	connectDescriptor := requiredEnv("ORACLE_GO_AZURE_CONNECT_DESCRIPTOR")
	databaseScope := requiredEnv("ORACLE_GO_AZURE_DB_SCOPE")

	provider, err := azureProvider.New(azureProvider.Config{
		Scope: databaseScope,
	})
	if err != nil {
		log.Fatal(err)
	}

	cfg := oracle.NewOracleDriverConfig()
	cfg.ConnectDescriptor = connectDescriptor

	connector, err := oracle.NewOracleConnector(cfg)
	if err != nil {
		log.Fatal(err)
	}
	registrar, ok := connector.(oracleProviders.ProviderRegistrar)
	if !ok {
		log.Fatal("connector does not support provider registration")
	}
	registrar.RegisterProvider(provider)

	db := sql.OpenDB(connector)
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		log.Fatal(err)
	}

	var currentUser, authenticatedIdentity, identificationType, enterpriseIdentity, proxyUser sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT "+
		"SYS_CONTEXT('userenv', 'current_user'), "+
		"SYS_CONTEXT('userenv', 'authenticated_identity'), "+
		"SYS_CONTEXT('userenv', 'IDENTIFICATION_TYPE'), "+
		"SYS_CONTEXT('USERENV', 'ENTERPRISE_IDENTITY'), "+
		"SYS_CONTEXT('userenv', 'proxy_user') FROM sys.dual").
		Scan(&currentUser, &authenticatedIdentity, &identificationType, &enterpriseIdentity, &proxyUser); err != nil {
		log.Fatal(err)
	}

	fmt.Printf("current_user: %s\n", currentUser.String)
	fmt.Printf("authenticated_identity: %s\n", authenticatedIdentity.String)
	fmt.Printf("identification_type: %s\n", identificationType.String)
	fmt.Printf("enterprise_identity: %s\n", enterpriseIdentity.String)
	fmt.Printf("proxy_user: %s\n", proxyUser.String)
}

func requiredEnv(name string) string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		log.Fatalf("missing required environment variable %s", name)
	}
	return value
}
