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

// Package main demonstrates Oracle BLOB, CLOB, and NCLOB operations with
// database/sql and the typed LOB APIs.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/oracle/go-oracledb/v26/oracle"
)

// main reads the connection and case settings, then runs the selected example.
func main() {
	caseName := flag.String("case", "lobBind", "example to run: lobBind, streaming, temporary, or all")
	streamingPrefetch := flag.String("streaming-prefetch", os.Getenv("ORACLE_LOB_STREAMING_PREFETCH_SIZE"), "prefetch count for streaming and all")
	flag.Parse()

	dsn := os.Getenv("ORACLE_DSN")
	if dsn == "" {
		log.Fatal("set ORACLE_DSN, for example: user/password@host:port/service")
	}
	caseSelection := strings.ToLower(strings.TrimSpace(*caseName))
	prefetchCount := streamingPrefetchCount64K
	if caseSelection == "streaming" || caseSelection == "all" {
		parsedPrefetch, err := parseStreamingPrefetchCount(*streamingPrefetch)
		if err != nil {
			log.Fatal(err)
		}
		prefetchCount = parsedPrefetch
	}
	if err := runLOBExample(dsn, *caseName, prefetchCount); err != nil {
		log.Fatal(err)
	}
}

// runLOBExample selects one scenario, configures its LOB prefetch count, opens
// the database, and runs the scenario. The all case runs each scenario in turn.
func runLOBExample(dsn, caseName string, streamingPrefetch int) (retErr error) {
	caseName = strings.ToLower(strings.TrimSpace(caseName))
	if caseName == "all" {
		for _, name := range []string{"lobBind", "streaming", "temporary"} {
			if err := runLOBExample(dsn, name, streamingPrefetch); err != nil {
				return err
			}
		}
		return nil
	}

	var name string
	var prefetchSize int
	var run func(context.Context, *sql.DB) error
	defaultPrefetchSize := oracle.NewOracleDriverConfig().DriverProperties.DefaultLobPrefetchSize
	switch caseName {
	case "lobbind":
		name = "LOB bind and materialized read"
		prefetchSize = defaultPrefetchSize
		run = runLOBBindExample
	case "streaming":
		name = "streaming persistent BLOB/CLOB/NCLOB read"
		prefetchSize = streamingPrefetch
		run = func(ctx context.Context, db *sql.DB) error {
			return runStreamingReadExample(ctx, db, streamingPrefetch)
		}
	case "temporary":
		name = "temporary typed LOBs"
		prefetchSize = defaultPrefetchSize
		run = runTemporaryLOBExample
	default:
		return fmt.Errorf("unknown -case %q; choose lobBind, streaming, temporary, or all", caseName)
	}

	fmt.Printf("\n--- %s (LOB prefetch count: %s) ---\n", name, formatPrefetchCount(prefetchSize))
	ctx, cancel := context.WithTimeout(context.Background(), lobExampleTimeout)
	defer cancel()

	cfg := oracle.NewOracleDriverConfig()
	cfg.ConnectDescriptor = dsn
	cfg.DriverProperties.DefaultLobPrefetchSize = prefetchSize
	connector, err := oracle.NewOracleConnector(cfg)
	if err != nil {
		return fmt.Errorf("create Oracle connector: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("connect to Oracle: %w", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close database after %s: %w", name, err))
		}
	}()
	if err := run(ctx, db); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	fmt.Printf("%s: ok\n", name)
	return nil
}
