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

// Package main demonstrates public materialized and streaming LOB APIs.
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
)

// main reads the connection and example settings and runs the selected cases.
func main() {
	caseName := flag.String("case", "basic", "example to run: basic, streaming, temporary, persistent, multiple, multiple-low, boundary-low, boundary-high, or all")
	multiplePrefetch := flag.String("multiple-prefetch", os.Getenv("ORACLE_LOB_MULTIPLE_PREFETCH_SIZE"), "prefetch count for the multiple-column example")
	flag.Parse()

	dsn := os.Getenv("ORACLE_DSN")
	if dsn == "" {
		log.Fatal("set ORACLE_DSN, for example: user/password@host:port/service")
	}
	prefetchCount, err := parseMultiplePrefetchCount(*multiplePrefetch)
	if err != nil {
		log.Fatal(err)
	}
	if err := runLOBExample(dsn, *caseName, prefetchCount); err != nil {
		log.Fatal(err)
	}
}

// runLOBExample runs one named case or all cases in sequence.
func runLOBExample(dsn, caseName string, multiplePrefetch int) error {
	switch strings.ToLower(strings.TrimSpace(caseName)) {
	case "basic":
		return runConfiguredLOBExample(dsn, "basic temporary BLOB/CLOB insert and read", defaultLOBPrefetchCount(), runBasicBindReadExample)
	case "streaming":
		return runConfiguredLOBExample(dsn, "streaming BLOB/CLOB read", streamingPrefetchCount64K, runStreamingReadExample)
	case "temporary":
		return runConfiguredLOBExample(dsn, "temporary typed LOBs", defaultLOBPrefetchCount(), runTemporaryLOBExample)
	case "persistent":
		return runConfiguredLOBExample(dsn, "persistent typed LOBs", defaultLOBPrefetchCount(), runPersistentLOBExample)
	case "multiple":
		return runConfiguredLOBExample(dsn, "multiple LOB columns", multiplePrefetch, func(ctx context.Context, db *sql.DB) error {
			return runMultipleColumnsExample(ctx, db, multiplePrefetch)
		})
	case "multiple-low":
		return runConfiguredLOBExample(dsn, "multiple LOB columns with low prefetch", boundaryPrefetchCount32K, func(ctx context.Context, db *sql.DB) error {
			return runMultipleColumnsExample(ctx, db, boundaryPrefetchCount32K)
		})
	case "boundary-low":
		return runConfiguredLOBExample(dsn, "prefetch boundary below default", boundaryPrefetchCount32K, func(ctx context.Context, db *sql.DB) error {
			return runPrefetchBoundaryExample(ctx, db, boundaryPrefetchCount32K)
		})
	case "boundary-high":
		return runConfiguredLOBExample(dsn, "prefetch boundary above default", boundaryPrefetchCount40M, func(ctx context.Context, db *sql.DB) error {
			return runPrefetchBoundaryExample(ctx, db, boundaryPrefetchCount40M)
		})
	case "all":
		for _, name := range []string{"basic", "streaming", "temporary", "persistent", "multiple-low", "multiple", "boundary-low", "boundary-high"} {
			if err := runLOBExample(dsn, name, multiplePrefetch); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown -case %q; choose basic, streaming, temporary, persistent, multiple, multiple-low, boundary-low, boundary-high, or all", caseName)
	}
}

// runConfiguredLOBExample gives one case its own timeout and connection
// pool and reports any error from closing the pool.
func runConfiguredLOBExample(dsn, name string, prefetchSize int, run func(context.Context, *sql.DB) error) (retErr error) {
	fmt.Printf("\n--- %s (LOB prefetch count: %s) ---\n", name, formatPrefetchCount(prefetchSize))
	ctx, cancel := context.WithTimeout(context.Background(), lobExampleTimeout)
	defer cancel()

	db, err := openLOBDatabase(ctx, dsn, prefetchSize)
	if err != nil {
		return err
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
