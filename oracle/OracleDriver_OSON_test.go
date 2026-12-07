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
** Works (as defined below), to deal in both (a) the Software, and (b) any piece
** of software and/or hardware listed in the lrgrwrks.txt file if one is
** included with the Software (each a "Larger Work" to which the Software is
** contributed by such licensors), without restriction, including without
** limitation the rights to copy, create derivative works of, display, perform,
** and distribute the Software and make, use, sell, offer for sale, import,
** export, have made, and have sold the Software and the Larger Work(s), and to
** sublicense the foregoing rights on either these or other terms.
**
** This license is subject to the following condition: The above copyright
** notice and either this complete permission notice or at a minimum a reference
** to the UPL must be included in all copies or substantial portions of the
** Software.
**
** THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
** IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
** FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
** AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
** LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
** OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
** SOFTWARE.
 */

package oracle

import (
	"bytes"
	"context"
	"database/sql"
	stdjson "encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	oracleTest "github.com/oracle/go-oracledb/v26/internal/tests"
	ojson "github.com/oracle/go-oracledb/v26/oracle/datatype/json"
)

// TestDriver_OSON_RebindFetchedDocument verifies a document fetched from a
// native JSON column can be bound to another native JSON column without
// materializing it first. This guards the OSON fetch-to-bind regression path.
func TestDriver_OSON_RebindFetchedDocument(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)

	want := map[string]any{
		// This value would change if it were first materialized as float64.
		"id":     stdjson.Number("9007199254740993"),
		"values": []any{true, "oracle"},
	}
	source, err := ojson.NewJSON(want)
	if err != nil {
		t.Fatalf("create source JSON failed: %v", err)
	}
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (1, :1)", source); err != nil {
		t.Fatalf("insert source document failed: %v", err)
	}

	var fetched ojson.JSON
	if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = 1").Scan(&fetched); err != nil {
		t.Fatalf("fetch source document failed: %v", err)
	}
	// Bind the fetched OSON bytes directly; GetValue would test a different,
	// decode-and-re-encode path.
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (2, :1)", fetched); err != nil {
		t.Fatalf("rebind fetched document failed: %v", err)
	}

	var rebound ojson.JSON
	rebound.SetOptions(ojson.Options{NumberMode: ojson.NumberAsJSONNumber})
	if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = 2").Scan(&rebound); err != nil {
		t.Fatalf("fetch rebound document failed: %v", err)
	}
	got, err := rebound.GetValue()
	if err != nil {
		t.Fatalf("materialize rebound document failed: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rebound document = %#v, want %#v", got, want)
	}
}

// TestDriver_OSON_ContainerTypes verifies native JSON preserves object and
// array root documents across an OSON database round trip.
func TestDriver_OSON_ContainerTypes(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)
	cases := []struct {
		id   int
		name string
		want any
	}{
		// Root containers follow different OSON node layouts.
		{id: 1, name: "object", want: map[string]any{"items": []any{"oracle"}}},
		{id: 2, name: "array", want: []any{"oracle", true}},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			doc, err := ojson.NewJSON(test.want)
			if err != nil {
				t.Fatalf("create JSON document failed: %v", err)
			}
			if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (:1, :2)", test.id, doc); err != nil {
				t.Fatalf("insert %s document failed: %v", test.name, err)
			}

			var got ojson.JSON
			if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = :1", test.id).Scan(&got); err != nil {
				t.Fatalf("fetch %s document failed: %v", test.name, err)
			}
			value, err := got.GetValue()
			if err != nil {
				t.Fatalf("materialize %s document failed: %v", test.name, err)
			}
			if !reflect.DeepEqual(value, test.want) {
				t.Fatalf("%s document = %#v, want %#v", test.name, value, test.want)
			}
		})
	}
}

// TestDriver_OSON_Scalar verifies an OSON-native binary scalar survives a
// native JSON database round trip.
func TestDriver_OSON_Scalar(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)
	// Binary is an OSON-native scalar and cannot be represented by JSON text.
	want := []byte{0x00, 0xff}
	doc, err := ojson.NewJSON(want)
	if err != nil {
		t.Fatalf("create binary JSON scalar failed: %v", err)
	}
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (1, :1)", doc); err != nil {
		t.Fatalf("insert binary JSON scalar failed: %v", err)
	}

	var got ojson.JSON
	if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = 1").Scan(&got); err != nil {
		t.Fatalf("fetch binary JSON scalar failed: %v", err)
	}
	value, err := got.GetValue()
	if err != nil {
		t.Fatalf("materialize binary JSON scalar failed: %v", err)
	}
	if !reflect.DeepEqual(value, want) {
		t.Fatalf("binary JSON scalar = %#v, want %#v", value, want)
	}
	for index, test := range []struct {
		value any
		want  string
	}{
		{math.NaN(), `"Nan"`},
		{math.Inf(1), `"Inf"`},
		{math.Inf(-1), `"-Inf"`},
		{float32(math.NaN()), `"Nan"`},
		{float32(math.Inf(1)), `"Inf"`},
		{float32(math.Inf(-1)), `"-Inf"`},
	} {
		doc, err := ojson.NewJSON(test.value)
		if err != nil {
			t.Fatalf("create nonfinite scalar failed: %v", err)
		}
		id := index + 2
		if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (:1, :2)", id, doc); err != nil {
			t.Fatalf("insert nonfinite scalar failed: %v", err)
		}
		var fetched ojson.JSON
		if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = :1", id).Scan(&fetched); err != nil {
			t.Fatalf("fetch nonfinite scalar failed: %v", err)
		}
		for _, mode := range []ojson.NumberMode{ojson.NumberDefault, ojson.NumberAsJSONNumber, ojson.NumberAsFloat64} {
			fetched.SetOptions(ojson.Options{NumberMode: mode})
			value, err := fetched.GetValue()
			if err != nil {
				t.Fatalf("materialize nonfinite scalar failed: %v", err)
			}
			number, ok := value.(float64)
			if !ok {
				t.Fatalf("nonfinite scalar = %T, want float64", value)
			}
			if test.want == `"Nan"` && !math.IsNaN(number) ||
				test.want == `"Inf"` && !math.IsInf(number, 1) ||
				test.want == `"-Inf"` && !math.IsInf(number, -1) {
				t.Fatalf("nonfinite scalar = %v, want %v", number, test.value)
			}
			text, err := stdjson.Marshal(fetched)
			if err != nil || string(text) != test.want {
				t.Fatalf("marshal fetched scalar = (%s, %v), want %s", text, err, test.want)
			}
		}
	}
}

// TestDriver_OSON_TimeTypes verifies OSON preserves the selected temporal
// scalar encoding through a native JSON database round trip.
func TestDriver_OSON_TimeTypes(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)
	// A non-UTC offset and nanoseconds expose loss of zone or precision.
	value := time.Date(2025, 2, 3, 4, 5, 6, 123456789, time.FixedZone("UTC+2", 2*60*60))
	cases := []struct {
		id   int
		name string
		opts ojson.Options
		want string
	}{
		{id: 1, name: "timestamp", opts: ojson.Options{TimeEncoding: ojson.TimeAsTimestamp}, want: `"2025-02-03T04:05:06.123456789"`},
		{id: 2, name: "timestamp with time zone", opts: ojson.Options{TimeEncoding: ojson.TimeAsTimestampTZ}, want: `"2025-02-03T04:05:06.123456789+02:00"`},
		{id: 3, name: "date", opts: ojson.Options{TimeEncoding: ojson.TimeAsDate}, want: `"2025-02-03T04:05:06"`},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			doc, err := ojson.NewJSONWithOptions(value, test.opts)
			if err != nil {
				t.Fatalf("create temporal JSON scalar failed: %v", err)
			}
			if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (:1, :2)", test.id, doc); err != nil {
				t.Fatalf("insert temporal JSON scalar failed: %v", err)
			}

			var got ojson.JSON
			if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = :1", test.id).Scan(&got); err != nil {
				t.Fatalf("fetch temporal JSON scalar failed: %v", err)
			}
			if got.String() != test.want {
				t.Fatalf("temporal JSON scalar = %q, want %q", got.String(), test.want)
			}
		})
	}
}

// TestDriver_OSON_Number verifies an OSON number larger than float64's exact
// integer range is materialized exactly when JSON-number mode is selected.
func TestDriver_OSON_Number(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)
	// 2^53+1 is the first integer that cannot be represented exactly by float64.
	want := stdjson.Number("9007199254740993")
	doc, err := ojson.NewJSON(want)
	if err != nil {
		t.Fatalf("create numeric JSON scalar failed: %v", err)
	}
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (1, :1)", doc); err != nil {
		t.Fatalf("insert numeric JSON scalar failed: %v", err)
	}

	var got ojson.JSON
	got.SetOptions(ojson.Options{NumberMode: ojson.NumberAsJSONNumber})
	if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = 1").Scan(&got); err != nil {
		t.Fatalf("fetch numeric JSON scalar failed: %v", err)
	}
	value, err := got.GetValue()
	if err != nil {
		t.Fatalf("materialize numeric JSON scalar failed: %v", err)
	}
	if value != want {
		t.Fatalf("numeric JSON scalar = %#v, want %#v", value, want)
	}
}

// TestDriver_OSON_Accessors verifies lazy object, array, and scalar accessors
// navigate a document fetched from a native JSON column.
func TestDriver_OSON_Accessors(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)
	doc, err := ojson.NewJSON(map[string]any{"items": []any{"oracle"}})
	if err != nil {
		t.Fatalf("create JSON document failed: %v", err)
	}
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (1, :1)", doc); err != nil {
		t.Fatalf("insert JSON document failed: %v", err)
	}

	var got ojson.JSON
	if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = 1").Scan(&got); err != nil {
		t.Fatalf("fetch JSON document failed: %v", err)
	}
	// Exercise each lazy view against database-fetched OSON, not a locally
	// constructed document.
	object, err := got.AsJSONObject()
	if err != nil {
		t.Fatalf("access fetched document as object failed: %v", err)
	}
	items, err := object.Get("items")
	if err != nil {
		t.Fatalf("Get() failed: %v", err)
	}
	array, err := items.AsJSONArray()
	if err != nil {
		t.Fatalf("access items as array failed: %v", err)
	}
	item, err := array.Get(0)
	if err != nil {
		t.Fatalf("access first array item failed: %v", err)
	}
	scalar, err := item.AsJSONScalar()
	if err != nil {
		t.Fatalf("access first array item as scalar failed: %v", err)
	}
	value, err := scalar.GetValue()
	if err != nil {
		t.Fatalf("materialize accessed scalar failed: %v", err)
	}
	if value != "oracle" {
		t.Fatalf("accessed scalar = %#v, want %q", value, "oracle")
	}
}

// TestDriver_OSON_ZeroValue verifies an uninitialized JSON is neither a bind
// value nor a materialized JSON null document.
func TestDriver_OSON_ZeroValue(t *testing.T) {
	// The zero value has no OSON document, so this contract is necessarily unitary.
	var doc ojson.JSON
	if _, err := doc.Value(); err == nil {
		t.Fatal("zero JSON Value() error = nil, want error")
	}
	if _, err := doc.GetValue(); err == nil {
		t.Fatal("zero JSON GetValue() error = nil, want error")
	}
	if doc.String() != "<JSON: uninitialized>" {
		t.Fatalf("zero JSON String() = %q, want uninitialized marker", doc.String())
	}
}

// TestDriver_OSON_NullDistinction verifies JSON null remains a valid document
// while SQL NULL is represented by an invalid sql.Null[json.JSON].
func TestDriver_OSON_NullDistinction(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)
	jsonNull, err := ojson.NewJSON(nil)
	if err != nil {
		t.Fatalf("create JSON null document failed: %v", err)
	}
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (1, :1)", jsonNull); err != nil {
		t.Fatalf("insert JSON null value failed: %v", err)
	}
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id, doc) values (2, null)"); err != nil {
		t.Fatalf("insert SQL null value failed: %v", err)
	}

	// sql.Null retains the database NULL distinction that JSON itself cannot
	// represent: JSON null is a valid scalar document.
	var fetchedJSONNull, fetchedSQLNull sql.Null[ojson.JSON]
	if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = 1").Scan(&fetchedJSONNull); err != nil {
		t.Fatalf("fetch JSON null failed: %v", err)
	}
	if err = db.QueryRowContext(ctx, "select doc from "+table+" where id = 2").Scan(&fetchedSQLNull); err != nil {
		t.Fatalf("fetch SQL null failed: %v", err)
	}
	if !fetchedJSONNull.Valid || fetchedSQLNull.Valid {
		t.Fatalf("JSON and SQL null validity = (%v, %v), want (true, false)", fetchedJSONNull.Valid, fetchedSQLNull.Valid)
	}
	value, err := fetchedJSONNull.V.GetValue()
	if err != nil {
		t.Fatalf("materialize JSON null failed: %v", err)
	}
	if value != nil {
		t.Fatalf("JSON null materialized as %#v, want nil", value)
	}
}

// setupOSONTable creates an isolated JSON table and reports the connected
// database version so callers can select the fixtures it supports.
func setupOSONTable(t *testing.T) (*sql.DB, context.Context, string, DatabaseVersion) {
	t.Helper()
	if TestingConfig == nil {
		if oracleTest.ConfigName == "" && oracleTest.ConfigFileName == "" {
			t.Skip("native JSON functional test requires an explicitly selected database configuration")
		}
		t.Fatalf("cannot load selected OSON configuration %q; set -driver.config.filename and -driver.config.name", oracleTest.ConfigName)
	}
	if !TestingConfig.Enabled {
		t.Fatalf("selected OSON configuration %q is disabled", TestingConfig.ConfigName)
	}
	connector, err := openTestConnectorWithConfig(TestingConfig)
	if err != nil {
		t.Fatalf("create selected OSON connector: %v", err)
	}
	db := sql.OpenDB(connector)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close OSON test database: %v", err)
		}
	})
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer probeCancel()
	if err := db.PingContext(probeCtx); err != nil {
		t.Fatalf("connect using selected OSON configuration: %v", err)
	}
	dbInfo, err := getRemoteDBDetails(db)
	if err != nil {
		t.Fatalf("get connected database details: %v", err)
	}
	major := dbInfo.Version.Major
	// A missing major version is a setup failure. A skip requires a known version.
	if major <= 0 {
		t.Fatalf("invalid connected database major version: %d", major)
	}
	if major < 21 {
		t.Skip("native JSON requires Oracle Database 21c or later")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	table := createObjectName("t_oson")
	if err := createTable(ctx, db, table, map[string]string{
		"id":  "NUMBER PRIMARY KEY",
		"doc": "JSON",
	}); err != nil {
		t.Fatalf("create native JSON table failed: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		if err := dropTable(cleanupCtx, db, table); err != nil {
			t.Errorf("drop OSON test table %s: %v", table, err)
		}
	})
	return db, ctx, table, dbInfo.Version
}

// TestDriver_OSON_F12_StringAndBinaryBoundaries verifies values, rather than
// just opcode selection, across scalar and tree length boundaries (OSON-F12).
func TestDriver_OSON_F12_StringAndBinaryBoundaries(t *testing.T) {
	db, ctx, table, _ := setupOSONTable(t)
	charset, err := fetchNLSCharacterSet(ctx, db)
	if err != nil {
		t.Fatalf("read database character set: %v", err)
	}
	t.Logf("OSON Unicode reference: database_character_set=%s, reference=AL32UTF8 BLOB", charset)
	t.Run("sql_generated_unicode_reference", func(t *testing.T) {
		want := map[string]any{"text": "é🙂 日本語 العربية e\u0301"}
		// ASCII-only input keeps client-side text conversion out of this control.
		const query = `SELECT doc, JSON_SERIALIZE(doc RETURNING BLOB ERROR ON ERROR)
FROM (SELECT JSON('{"text":"\u00e9\ud83d\ude42 \u65e5\u672c\u8a9e \u0627\u0644\u0639\u0631\u0628\u064a\u0629 e\u0301"}') doc FROM DUAL)`
		var doc ojson.JSON
		var reference []byte
		if err := db.QueryRowContext(ctx, query).Scan(&doc, &reference); err != nil {
			t.Fatalf("fetch SQL-generated Unicode control: %v", err)
		}
		value, err := doc.GetValue()
		if err != nil || !osonBoundaryValueEqual(value, want) {
			t.Fatalf("SQL-generated Unicode value mismatch: value=%v error=%v", value, err)
		}
		rendered, err := stdjson.Marshal(doc)
		if err != nil {
			t.Fatalf("render SQL-generated Unicode: %v", err)
		}
		expected, err := stdjson.Marshal(want)
		if err != nil {
			t.Fatalf("render Unicode control expectation: %v", err)
		}
		if !utf8.Valid(reference) {
			t.Fatal("SQL-generated BLOB reference is not valid UTF-8")
		}
		assertOSONSemanticJSON(t, rendered, expected)
		assertOSONSemanticJSON(t, reference, expected)
	})
	id := 0
	for _, length := range []int{0, 1, 30, 31, 32, 255, 256, 65532, 65533, 65535, 65536} {
		// The UTF-8 pair takes six bytes. ASCII padding reaches the exact length.
		text := strings.Repeat("é🙂", length/6) + strings.Repeat("x", length%6)
		binaryValue := make([]byte, length)
		for i := range binaryValue {
			binaryValue[i] = byte(i*73 + 19)
		}
		for _, shape := range []string{"root", "nested"} {
			for _, scalar := range []struct {
				name     string
				native   any
				rendered string
			}{
				{"string", text, text},
				// Oracle renders a native binary value as an uppercase hex string.
				{"binary", binaryValue, fmt.Sprintf("%X", binaryValue)},
			} {
				id++
				t.Run(fmt.Sprintf("%s/%s/bytes_%d", shape, scalar.name, length), func(t *testing.T) {
					want, wantRendered := scalar.native, any(scalar.rendered)
					if shape == "nested" {
						want = map[string]any{"payload": scalar.native, "unchanged": "sentinel"}
						wantRendered = map[string]any{"payload": scalar.rendered, "unchanged": "sentinel"}
					}
					osonBoundaryRoundTrip(t, db, ctx, table, id, want, wantRendered)
				})
			}
		}
	}
	for _, value := range []string{"日本語 العربية e\u0301 🙂", " quote\" slash\\ line\n tab\t zero\x00 \r end ", "  keep  internal\n whitespace  "} {
		id++
		t.Run(fmt.Sprintf("unicode_and_escapes_%d", id), func(t *testing.T) {
			want := map[string]any{"a.b": value, "items[0]": []any{value}}
			osonBoundaryRoundTrip(t, db, ctx, table, id, want, want)
		})
	}
}

// TestDriver_OSON_F13_DictionaryAndContainerBoundaries exercises complete
// materialization across count, field-ID and dictionary heap widths (OSON-F13).
func TestDriver_OSON_F13_DictionaryAndContainerBoundaries(t *testing.T) {
	db, ctx, table, version := setupOSONTable(t)
	// Use the release as the capability gate for the current targets. 21c
	// limits keys to 255 UTF-8 bytes; the tested 23ai and newer targets support
	// the OSON v3+ secondary dictionary.
	supportsLongKeys := version.Major >= 23
	roundTrip := func(t *testing.T, id int, want any, requiresLongKeys bool) {
		t.Helper()
		if requiresLongKeys && !supportsLongKeys {
			t.Skipf("OSON long-key fixture requires secondary dictionaries; database version is %s", version)
		}
		osonBoundaryRoundTrip(t, db, ctx, table, id, want, want)
	}
	id := 0
	for _, count := range []int{255, 256, 65535, 65536} {
		for _, shape := range []string{"array", "object"} {
			id++
			t.Run(fmt.Sprintf("%s/count_%d", shape, count), func(t *testing.T) {
				var value any
				if shape == "array" {
					values := make([]any, count)
					for i := range values {
						values[i] = strconv.Itoa(i)
					}
					value = values
				} else {
					values := make(map[string]any, count)
					for i := 0; i < count; i++ {
						values[fmt.Sprintf("field_%05d", i)] = strconv.Itoa(i)
					}
					value = values
				}
				roundTrip(t, id, value, false)
			})
		}
	}
	for _, fixture := range []struct {
		length           int
		requiresLongKeys bool
	}{
		{length: 255},
		{length: 256, requiresLongKeys: true},
	} {
		id++
		t.Run(fmt.Sprintf("key_bytes_%d", fixture.length), func(t *testing.T) {
			key := strings.Repeat("é", fixture.length/2) + strings.Repeat("x", fixture.length%2)
			roundTrip(t, id, map[string]any{key: "long-key-value", "short": "sentinel"}, fixture.requiresLongKeys)
		})
	}
	for _, tier := range []struct {
		name             string
		requiresLongKeys bool
	}{
		{name: "primary"},
		{name: "secondary", requiresLongKeys: true},
	} {
		for _, heapSize := range []int{65534, 65535, 65536} {
			id++
			t.Run(fmt.Sprintf("%s/heap_bytes_%d", tier.name, heapSize), func(t *testing.T) {
				values := make(map[string]any)
				if !tier.requiresLongKeys {
					// Primary entries use a one-byte length prefix. Adjust the last key
					// so 255*(1+255)+(1+lastLength) reaches the exact heap size.
					for i := 0; i < 256; i++ {
						length := 255
						if i == 255 {
							length = heapSize - 255*256 - 1
						}
						key := fmt.Sprintf("%03d_", i) + strings.Repeat("p", length-4)
						values[key] = strconv.Itoa(i)
					}
				} else {
					// Keys over 255 bytes use the secondary dictionary with a two-byte
					// prefix. The last key makes 253*(2+256)+(2+lastLength) exact.
					for i := 0; i < 254; i++ {
						length := 256
						if i == 253 {
							length = heapSize - 253*258 - 2
						}
						key := fmt.Sprintf("%03d_", i) + strings.Repeat("s", length-4)
						values[key] = strconv.Itoa(i)
					}
				}
				roundTrip(t, id, values, tier.requiresLongKeys)
			})
		}
	}
	for _, count := range []int{255, 256} {
		id++
		t.Run(fmt.Sprintf("mixed_dictionaries/fields_%d", count), func(t *testing.T) {
			values := make(map[string]any, count)
			for i := 0; i < count; i++ {
				key := fmt.Sprintf("field_%03d", i)
				// Keep both dictionary tiers present by lengthening only the later keys.
				if i >= 127 {
					key += strings.Repeat("é", 128)
				}
				values[key] = strconv.Itoa(i)
			}
			roundTrip(t, id, values, true)
		})
	}
}

// osonBoundaryRoundTrip checks native values, the sentinel and both JSON renderings.
// A BLOB reference uses AL32UTF8 instead of the database character set.
func osonBoundaryRoundTrip(t *testing.T, db *sql.DB, ctx context.Context, table string, id int, want, wantRendered any) {
	t.Helper()
	doc, err := ojson.NewJSON(want)
	if err != nil {
		t.Fatalf("construct %T: %v", want, err)
	}
	if _, err = db.ExecContext(ctx, "insert into "+table+" (id,doc) values (:1,:2)", id, doc); err != nil {
		t.Fatalf("bind %T: %v", want, err)
	}
	var got ojson.JSON
	var sentinel int
	var serverText []byte
	if err = db.QueryRowContext(ctx, "select doc,id+100,json_serialize(doc returning blob error on error) from "+table+" where id=:1", id).Scan(&got, &sentinel, &serverText); err != nil {
		t.Fatalf("fetch %T: %v", want, err)
	}
	value, err := got.GetValue()
	if err != nil {
		t.Fatalf("materialize %T: %v", want, err)
	}
	if sentinel != id+100 || !osonBoundaryValueEqual(value, want) {
		t.Fatalf("boundary mismatch: got type=%T want type=%T sentinel=%d want=%d", value, want, sentinel, id+100)
	}
	rendered, err := stdjson.Marshal(got)
	if err != nil {
		t.Fatalf("render fetched %T: %v", want, err)
	}
	expected, err := stdjson.Marshal(wantRendered)
	if err != nil {
		t.Fatalf("render expected %T: %v", want, err)
	}
	assertOSONSemanticJSON(t, rendered, expected)
	if !utf8.Valid(serverText) {
		t.Fatalf("SQL BLOB reference for %T is not valid UTF-8", want)
	}
	assertOSONSemanticJSON(t, serverText, expected)
}

// osonBoundaryValueEqual compares materialized types and values. It treats
// nil and empty byte slices as equivalent representations of empty binary.
func osonBoundaryValueEqual(got, want any) bool {
	switch expected := want.(type) {
	case []byte:
		value, ok := got.([]byte)
		return ok && bytes.Equal(value, expected)
	case map[string]any:
		value, ok := got.(map[string]any)
		if !ok || len(value) != len(expected) {
			return false
		}
		for key, item := range expected {
			other, present := value[key]
			if !present || !osonBoundaryValueEqual(other, item) {
				return false
			}
		}
		return true
	case []any:
		value, ok := got.([]any)
		if !ok || len(value) != len(expected) {
			return false
		}
		for i, item := range expected {
			if !osonBoundaryValueEqual(value[i], item) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(got, want)
	}
}

// assertOSONSemanticJSON compares the fixture JSON without relying on key order.
func assertOSONSemanticJSON(t *testing.T, got, want []byte) {
	t.Helper()
	var actual, expected any
	if err := stdjson.Unmarshal(got, &actual); err != nil {
		t.Fatalf("decode actual JSON: %v", err)
	}
	if err := stdjson.Unmarshal(want, &expected); err != nil {
		t.Fatalf("decode expected JSON: %v", err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("JSON mismatch: got %.512s; want %.512s", got, want)
	}
}
