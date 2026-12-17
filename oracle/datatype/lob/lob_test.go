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

package lob

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/oracle/go-oracledb/v26/internal/common"
	internallob "github.com/oracle/go-oracledb/v26/internal/lob"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// testLocatorSource models a row that can transfer its locator to a typed LOB.
type testLocatorSource struct {
	internallob.LOBSource // Typed scans must only call TakeLocator.
	locator               internallob.QueryLocator
	kind                  internallob.Kind
	err                   error
	gotKind               internallob.Kind
}

func (source *testLocatorSource) TakeLocator(kind internallob.Kind, session internallob.LOBSession) (internallob.QueryLocator, error) {
	source.gotKind = kind
	if kind != source.kind {
		return internallob.QueryLocator{}, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "kind mismatch")
	}
	if handle := source.locator.Handle; handle != nil && handle.(*testLOBSession).Session() != session {
		return internallob.QueryLocator{}, common.NewOracleError(oracleErrors.InvalidLobSource, nil, "wrong connection")
	}
	return source.locator, source.err
}

// testLOBSession implements a session and one in-memory handle. Two handles
// can share a session to test replacing a locator on the same connection.
type testLOBSession struct {
	kind           internallob.Kind
	temporary      bool
	valid          bool
	data           []byte
	length         uint64
	opened         bool
	freeCalls      int
	handleReleased bool
	owner          internallob.LOBSession
	noSession      bool
	createErr      error
	freeErr        error
	readErr        error
	metadataErr    error
	chunkSize      uint64
	onWrite        func(offset uint64, data []byte) (uint64, error)
	beforeRead     func()
	afterRead      func()
	onReturn       func()
}

type testConnector struct{ session *testLOBSession }

func (connector testConnector) Connect(context.Context) (driver.Conn, error) {
	conn := &testDriverConn{session: connector.session}
	if connector.session == nil {
		return struct{ driver.Conn }{conn}, nil
	}
	return conn, nil
}

func (testConnector) Driver() driver.Driver { return testDriver{} }

type testDriver struct{}

func (testDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unexpected Open") }

type testDriverConn struct{ session *testLOBSession }

func (*testDriverConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }

func (*testDriverConn) Close() error { return nil }

func (*testDriverConn) Begin() (driver.Tx, error) { return nil, errors.New("unsupported") }

func (conn *testDriverConn) LOBSession() internallob.LOBSession {
	if conn.session.noSession {
		return nil
	}
	return conn.session.Session()
}

func (conn *testDriverConn) IsValid() bool {
	if conn.session.onReturn != nil {
		conn.session.onReturn()
	}
	return true
}

func (conn *testDriverConn) CreateTemporaryLOB(_ context.Context, kind internallob.Kind) (internallob.LOBHandle, error) {
	if conn.session.createErr != nil {
		return nil, conn.session.createErr
	}
	conn.session.kind = kind
	conn.session.temporary = true
	conn.session.handleReleased = false
	return conn.session, nil
}

func (conn *testDriverConn) ValidateLOBHandle(handle internallob.LOBHandle) error {
	if handle.(*testLOBSession).Session() != conn.session.Session() {
		return common.NewOracleError(oracleErrors.InvalidLobSource, nil, "wrong connection")
	}
	if !handle.IsLive() {
		return common.NewOracleError(oracleErrors.LobValueInvalidated, nil, "locator handle")
	}
	return nil
}

func (conn *testDriverConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	conn.session.kind = internallob.BLOB
	return &testDriverRows{source: &testLocatorSource{kind: internallob.BLOB, locator: internallob.QueryLocator{
		Handle: conn.session,
		Length: uint64(len(conn.session.data)),
		Offset: 1,
	}}}, nil
}

type testDriverRows struct {
	source *testLocatorSource
	done   bool
}

func (*testDriverRows) Columns() []string { return []string{"payload"} }

func (*testDriverRows) Close() error { return nil }

func (rows *testDriverRows) Next(dest []driver.Value) error {
	if rows.done {
		return io.EOF
	}
	rows.done = true
	dest[0] = internallob.NewRowValue(rows.source)
	return nil
}

func (session *testLOBSession) Read(_ context.Context, offset, amount uint64) ([]byte, uint64, error) {
	if session.afterRead != nil {
		defer session.afterRead()
	}
	if session.beforeRead != nil {
		session.beforeRead()
	}
	if session.readErr != nil {
		return nil, 0, session.readErr
	}
	if offset == 0 {
		return nil, 0, nil
	}
	if session.kind != internallob.BLOB {
		startUnit := offset - 1
		length := testUTF16Length(session.data)
		if startUnit >= length {
			return nil, 0, nil
		}
		start := byteOffsetForUTF16Units(session.data, startUnit)
		end := byteOffsetForUTF16Units(session.data, startUnit+amount)
		data := append([]byte(nil), session.data[start:end]...)
		return data, testUTF16Length(data), nil
	}
	if offset > uint64(len(session.data)) {
		return nil, 0, nil
	}
	end := offset - 1 + amount
	if end > uint64(len(session.data)) {
		end = uint64(len(session.data))
	}
	return append([]byte(nil), session.data[offset-1:end]...), end - (offset - 1), nil
}

// testUTF16Length uses the standard encoder as an independent reference for the driver stub.
func testUTF16Length(data []byte) uint64 {
	return uint64(len(utf16.Encode([]rune(string(data)))))
}

// byteOffsetForUTF16Units returns the byte index after the last complete code point that fits.
func byteOffsetForUTF16Units(data []byte, units uint64) int {
	var consumed uint64
	for offset := 0; offset < len(data); {
		r, size := utf8.DecodeRune(data[offset:])
		runeUnits := uint64(utf16.RuneLen(r))
		if consumed+runeUnits > units {
			return offset
		}
		consumed += runeUnits
		offset += size
		if consumed == units {
			return offset
		}
	}
	return len(data)
}

func (session *testLOBSession) Write(_ context.Context, offset uint64, data []byte) (uint64, error) {
	if session.onWrite != nil {
		return session.onWrite(offset, data)
	}
	if offset == 0 {
		return 0, errors.New("invalid offset")
	}
	logical := uint64(len(data))
	if session.kind == internallob.BLOB {
		start := int(offset - 1)
		if start > len(session.data) {
			return 0, errors.New("write gap")
		}
		end := start + len(data)
		updated := make([]byte, 0, len(session.data)+len(data))
		updated = append(updated, session.data[:start]...)
		updated = append(updated, data...)
		if end < len(session.data) {
			updated = append(updated, session.data[end:]...)
		}
		session.data = updated
		session.length = uint64(len(updated))
		return logical, nil
	}

	logical = testUTF16Length(data)
	currentUnits := testUTF16Length(session.data)
	startUnit := offset - 1
	if startUnit > currentUnits {
		return 0, errors.New("write gap")
	}
	endUnit := min(startUnit+logical, currentUnits)
	startByte := byteOffsetForUTF16Units(session.data, startUnit)
	endByte := byteOffsetForUTF16Units(session.data, endUnit)
	updated := make([]byte, 0, len(session.data)-(endByte-startByte)+len(data))
	updated = append(updated, session.data[:startByte]...)
	updated = append(updated, data...)
	if endByte < len(session.data) {
		updated = append(updated, session.data[endByte:]...)
	}
	session.data = updated
	session.length = testUTF16Length(updated)
	return logical, nil
}

func (session *testLOBSession) Length(context.Context) (uint64, error) {
	if session.metadataErr != nil {
		return 0, session.metadataErr
	}
	if session.length != 0 || len(session.data) == 0 {
		return session.length, nil
	}
	if session.kind != internallob.BLOB {
		return testUTF16Length(session.data), nil
	}
	return uint64(len(session.data)), nil
}

func (session *testLOBSession) ChunkSize(context.Context) (uint64, error) {
	if session.chunkSize != 0 || session.metadataErr != nil {
		return session.chunkSize, session.metadataErr
	}
	return 8192, nil
}

var errTestTrimExtension = errors.New("trim cannot extend a LOB")

func (session *testLOBSession) Trim(ctx context.Context, length uint64) (uint64, error) {
	current, err := session.Length(ctx)
	if err != nil {
		return 0, err
	}
	if length > current {
		return 0, errTestTrimExtension
	}
	end := int(length)
	if session.kind != internallob.BLOB {
		end = byteOffsetForUTF16Units(session.data, length)
		if testUTF16Length(session.data[:end]) != length {
			return 0, errors.New("trim splits a surrogate pair")
		}
	}
	session.data = session.data[:end]
	session.length = length
	return length, nil
}

func (session *testLOBSession) Open(context.Context) (bool, error) {
	wasOpen := session.opened
	session.opened = true
	return !wasOpen, nil
}

func (session *testLOBSession) CloseServer(context.Context) error {
	session.opened = false
	return nil
}

func (session *testLOBSession) IsOpen(context.Context) (bool, error) {
	return session.opened, nil
}

func (session *testLOBSession) Free() error {
	session.freeCalls++
	if session.freeErr != nil {
		return session.freeErr
	}
	session.handleReleased = true
	return nil
}

func (session *testLOBSession) IsTemporary() bool { return session.temporary }

func (session *testLOBSession) Session() internallob.LOBSession {
	if session.owner != nil {
		return session.owner
	}
	return session
}

func (session *testLOBSession) Active() bool { return session.valid }

func (session *testLOBSession) IsLive() bool {
	return session.Session().Active() && !session.handleReleased
}

func (session *testLOBSession) UnregisterLOBHandle() { session.handleReleased = true }

// newTestLocatorSource positions the next fetch just past the prefetched prefix.
// Oracle counts binary data in bytes and character data in UTF-16 units.
func newTestLocatorSource(kind internallob.Kind, data, prefix string) (*testLocatorSource, *testLOBSession) {
	units := func(s string) uint64 {
		if kind == internallob.BLOB {
			return uint64(len(s))
		}
		return uint64(len(utf16.Encode([]rune(s))))
	}
	session := &testLOBSession{kind: kind, valid: true, data: []byte(data)}
	return &testLocatorSource{kind: kind, locator: internallob.QueryLocator{
		Handle:  session,
		Length:  units(data),
		Pending: []byte(prefix),
		Offset:  units(prefix) + 1,
	}}, session
}

// scanTestBlob opens a persistent BLOB with the given prefetched prefix.
// The session lets tests simulate driver responses after the initial scan.
func scanTestBlob(t *testing.T, data, prefix string) (*Blob, *testLOBSession) {
	t.Helper()
	source, session := newTestLocatorSource(internallob.BLOB, data, prefix)
	blob := NewBlob(openTestLOBConnection(t, session))
	if err := blob.Scan(internallob.NewRowValue(source)); err != nil {
		t.Fatal(err)
	}
	return blob, session
}

// requireLOBErrorCode checks the Oracle error code and message formatting.
func requireLOBErrorCode(t *testing.T, err error, want oracleErrors.ErrorCode) {
	t.Helper()
	var sqlErr oracleErrors.SQLError
	if !errors.As(err, &sqlErr) || sqlErr.ErrorCode() != string(want) {
		t.Fatalf("error = %v, want %s", err, want)
	}
	if strings.Contains(sqlErr.Error(), "%!") {
		t.Fatalf("malformed LOB error message: %v", sqlErr)
	}
}

// TestLOB_NilScanDestination checks that each scanner rejects a nil receiver.
func TestLOB_NilScanDestination(t *testing.T) {
	for _, dst := range []sql.Scanner{(*Blob)(nil), (*Clob)(nil), (*NClob)(nil), (*Bytes)(nil), (*Text)(nil)} {
		requireLOBErrorCode(t, dst.Scan(nil), oracleErrors.InvalidLOBBuffer)
	}
}

// TestLOB_HandleState verifies that binding and reading report the same error
// when a locator is missing. A successful bind returns the existing handle
// without consuming any buffered data.
func TestLOB_HandleState(t *testing.T) {
	tests := []struct {
		name      string
		nilConn   bool
		scan      bool
		afterScan func(*Blob) error
		wantCode  oracleErrors.ErrorCode
	}{
		{name: "constructor failed", nilConn: true, wantCode: oracleErrors.InvalidConnection},
		{name: "before first scan", wantCode: oracleErrors.LobValueInvalidated},
		{name: "live locator", scan: true},
		{name: "SQL NULL", scan: true, afterScan: func(b *Blob) error { return b.Scan(nil) }, wantCode: oracleErrors.LobValueInvalidated},
		{name: "after Close", scan: true, afterScan: (*Blob).Close, wantCode: oracleErrors.LobValueClosed},
		{name: "after persistent Free", scan: true, afterScan: (*Blob).Free, wantCode: oracleErrors.LobValueClosed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.BLOB, "abc", "a")
			var conn *sql.Conn
			if !test.nilConn {
				conn = openTestLOBConnection(t, session)
			}
			blob := NewBlob(conn)
			if test.scan {
				if err := blob.Scan(internallob.NewRowValue(source)); err != nil {
					t.Fatal(err)
				}
			}
			if test.afterScan != nil {
				if err := test.afterScan(blob); err != nil {
					t.Fatal(err)
				}
			}
			handle, bindErr := internallob.HandleForBind(blob)
			var first [1]byte
			n, readErr := blob.Read(first[:])
			if test.wantCode != "" {
				requireLOBErrorCode(t, bindErr, test.wantCode)
				requireLOBErrorCode(t, readErr, test.wantCode)
				if handle != nil || n != 0 || blob.Valid() {
					t.Fatalf("unexpected handle or data: handle=%v n=%d valid=%v", handle, n, blob.Valid())
				}
				return
			}
			if bindErr != nil || handle != session {
				t.Fatalf("HandleForBind() = (%v, %v), want original handle and nil", handle, bindErr)
			}
			if readErr != nil || n != 1 || first[0] != 'a' {
				t.Fatalf("read after bind = (%q, %d, %v), want (a, 1, nil)", first, n, readErr)
			}
		})
	}
}

// TestLOB_Blob_ScanChecksStateBeforeTransfer checks that a rejected scan
// leaves the row's locator available and the destination unchanged.
func TestLOB_Blob_ScanChecksStateBeforeTransfer(t *testing.T) {
	tests := []struct {
		name                             string
		zero, expired, temporary, opened bool
		wantCode                         oracleErrors.ErrorCode
	}{
		{name: "zero value", zero: true, wantCode: oracleErrors.InvalidConnection},
		{name: "checkout ended", expired: true, wantCode: oracleErrors.LobValueInvalidated},
		{name: "temporary locator", temporary: true, wantCode: oracleErrors.UnsupportedLobOperation},
		{name: "open locator", opened: true, wantCode: oracleErrors.UnsupportedLobOperation},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			old, session := newTestLocatorSource(internallob.BLOB, "old", "")
			blob := &Blob{}
			switch {
			case test.temporary:
				var err error
				blob, err = CreateTemporaryBlob(t.Context(), openTestLOBConnection(t, session))
				if err != nil {
					t.Fatal(err)
				}
			case !test.zero:
				blob = NewBlob(openTestLOBConnection(t, session))
				if err := blob.Scan(internallob.NewRowValue(old)); err != nil {
					t.Fatal(err)
				}
				session.valid = !test.expired
				if test.opened {
					if err := blob.Open(); err != nil {
						t.Fatal(err)
					}
					defer blob.CloseServer()
				}
			}
			next, nextHandle := newTestLocatorSource(internallob.BLOB, "new", "")
			nextHandle.owner = session
			requireLOBErrorCode(t, blob.Scan(internallob.NewRowValue(next)), test.wantCode)
			if next.gotKind != internallob.Unknown || session.handleReleased {
				t.Fatal("rejected scan attempted a transfer or released the original handle")
			}
			if blob.Valid() != (test.temporary || test.opened) || blob.IsTemporary() != test.temporary {
				t.Fatalf("after rejected scan: valid=%v temporary=%v", blob.Valid(), blob.IsTemporary())
			}
		})
	}
}

// TestLOB_TemporaryCleanup checks that Free can be retried after failure
// and releases the locator once. Close leaves cleanup to pool return.
func TestLOB_TemporaryCleanup(t *testing.T) {
	tests := []struct {
		name                            string
		openFirst, closeOnly, failFirst bool
		wantFrees                       int
	}{
		{name: "retry failed Free", failFirst: true, wantFrees: 2},
		{name: "Free requires CloseServer", openFirst: true, wantFrees: 1},
		{name: "Close leaves cleanup to pool return", closeOnly: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := &testLOBSession{valid: true}
			blob, err := CreateTemporaryBlob(t.Context(), openTestLOBConnection(t, session))
			if err != nil {
				t.Fatal(err)
			}
			if test.openFirst {
				if err := blob.Open(); err != nil {
					t.Fatal(err)
				}
				requireLOBErrorCode(t, blob.Free(), oracleErrors.UnsupportedLobOperation)
				if session.freeCalls != 0 || !blob.Valid() {
					t.Fatal("failed Free retired the open locator")
				}
				if err := blob.CloseServer(); err != nil {
					t.Fatal(err)
				}
			}
			if test.failFirst {
				session.freeErr = errors.New("cannot queue free")
				if err := blob.Free(); !errors.Is(err, session.freeErr) || !blob.Valid() {
					t.Fatalf("failed Free = %v, valid = %t, want original error and a live locator", err, blob.Valid())
				}
				session.freeErr = nil
			}
			if test.closeOnly {
				err = blob.Close()
			} else {
				err = blob.Free()
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := blob.Free(); err != nil {
				t.Fatalf("repeated cleanup: %v", err)
			}
			if blob.Valid() || !session.handleReleased || session.freeCalls != test.wantFrees {
				t.Fatalf("valid=%v released=%v frees=%d, want false, true, %d", blob.Valid(), session.handleReleased, session.freeCalls, test.wantFrees)
			}
			handle, err := internallob.HandleForBind(blob)
			requireLOBErrorCode(t, err, oracleErrors.LobValueClosed)
			if handle != nil {
				t.Fatal("binding a released LOB returned a handle")
			}
		})
	}
}

// TestLOB_Blob_MetadataErrorsPreserveRead checks that failed size queries
// return zero and leave the cached length and unread bytes intact.
func TestLOB_Blob_MetadataErrorsPreserveRead(t *testing.T) {
	failure := errors.New("metadata unavailable")
	tests := []struct {
		name  string
		call  func(*Blob) (int64, error)
		value uint64
		err   error
	}{
		{name: "length exceeds int64", call: (*Blob).Size, value: math.MaxInt64 + 1},
		{name: "chunk size exceeds int64", call: (*Blob).ChunkSize, value: math.MaxInt64 + 1},
		{name: "length lookup fails", call: (*Blob).Size, err: failure},
		{name: "chunk size lookup fails", call: (*Blob).ChunkSize, err: failure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blob, session := scanTestBlob(t, "abc", "a")
			session.length, session.chunkSize, session.metadataErr = test.value, test.value, test.err
			size, err := test.call(blob)
			if test.err == nil {
				requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			} else if !errors.Is(err, test.err) {
				t.Fatalf("metadata error = %v, want %v", err, test.err)
			}
			if size != 0 {
				t.Fatalf("size on error = %d, want 0", size)
			}
			if got, err := blob.ReadAll(); err != nil || string(got) != "abc" {
				t.Fatalf("ReadAll after failed lookup = (%q, %v), want (abc, nil)", got, err)
			}
		})
	}
}

// TestLOB_CreateTemporaryErrors checks that each constructor returns a nil
// LOB and the expected error for a nil connection, cancellation, or driver failure.
func TestLOB_CreateTemporaryErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tests := []struct {
		name   string
		create func(context.Context, *sql.Conn) (bool, error)
	}{
		{name: "BLOB", create: func(ctx context.Context, conn *sql.Conn) (bool, error) {
			value, err := CreateTemporaryBlob(ctx, conn)
			return value == nil, err
		}},
		{name: "CLOB", create: func(ctx context.Context, conn *sql.Conn) (bool, error) {
			value, err := CreateTemporaryClob(ctx, conn)
			return value == nil, err
		}},
		{name: "NCLOB", create: func(ctx context.Context, conn *sql.Conn) (bool, error) {
			value, err := CreateTemporaryNClob(ctx, conn)
			return value == nil, err
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			isNil, err := test.create(t.Context(), nil)
			requireLOBErrorCode(t, err, oracleErrors.InvalidConnection)
			if !isNil {
				t.Fatal("expected a nil LOB for a nil connection")
			}

			session := &testLOBSession{valid: true}
			conn := openTestLOBConnection(t, session)
			session.createErr = errors.New("create failed")
			// A canceled call must stop before reaching the failing driver.
			isNil, err = test.create(ctx, conn)
			if !isNil || !errors.Is(err, context.Canceled) || session.temporary {
				t.Fatalf("canceled create: nil result=%v err=%v allocated=%v", isNil, err, session.temporary)
			}
			isNil, err = test.create(t.Context(), conn)
			if !isNil || !errors.Is(err, session.createErr) || session.temporary {
				t.Fatalf("driver failure: nil result=%v err=%v allocated=%v", isNil, err, session.temporary)
			}
		})
	}
}

// observedContext signals when the initial cancellation check has completed.
type observedContext struct {
	context.Context
	checked func()
}

func (ctx observedContext) Err() error {
	err := ctx.Context.Err()
	ctx.checked()
	return err
}

// TestLOB_CreateTemporaryWaitsForConnection checks cancellation between
// the first context check and entry into the locked driver callback.
func TestLOB_CreateTemporaryWaitsForConnection(t *testing.T) {
	tests := []struct {
		name   string
		cancel bool
	}{
		{name: "create after connection is released"},
		{name: "cancel before connection is released", cancel: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := &testLOBSession{valid: true}
			conn := openTestLOBConnection(t, session)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			checked := make(chan struct{})
			observed := observedContext{ctx, sync.OnceFunc(func() { close(checked) })}
			done := make(chan error, 1)

			// Hold the same connection lock that creation must acquire.
			err := conn.Raw(func(any) error {
				go func() {
					_, err := CreateTemporaryBlob(observed, conn)
					done <- err
				}()
				select {
				case <-checked:
					if test.cancel {
						cancel()
					}
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			if err != nil {
				t.Fatalf("waiting for the first context check: %v", err)
			}
			err = <-done
			if test.cancel {
				if !errors.Is(err, context.Canceled) || session.temporary {
					t.Fatalf("canceled creation: err=%v allocated=%t", err, session.temporary)
				}
			} else if err != nil || !session.temporary {
				t.Fatalf("active creation: err=%v allocated=%t", err, session.temporary)
			}
		})
	}
}

// BLOB public API tests.

// TestLOB_Blob_Scan checks prefetched reads, locator replacement and SQL NULL.
// A successful transfer releases the old locator. A rejected transfer
// leaves the original locator at the first unread byte.
func TestLOB_Blob_Scan(t *testing.T) {
	tests := []struct {
		name    string
		foreign bool
		want    string
	}{
		{name: "same checkout starts at the new prefix", want: "next value"},
		{name: "foreign checkout preserves the unread suffix", foreign: true, want: "rst value"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			firstSource, first := newTestLocatorSource(internallob.BLOB, "first value", "first ")
			secondSource, second := newTestLocatorSource(internallob.BLOB, "next value", "next ")
			if !test.foreign {
				second.owner = first.Session()
			}
			payload := NewBlob(openTestLOBConnection(t, first))
			if err := payload.Scan(internallob.NewRowValue(firstSource)); err != nil {
				t.Fatal(err)
			}
			if firstSource.gotKind != internallob.BLOB || !payload.Valid() || payload.kind != internallob.BLOB {
				t.Fatal("Scan did not install a valid BLOB locator")
			}
			if n, err := payload.Read(nil); n != 0 || err != nil {
				t.Fatalf("zero-length read = (%d, %v), want (0, nil)", n, err)
			}
			var prefix [2]byte
			if _, err := io.ReadFull(payload, prefix[:]); err != nil || string(prefix[:]) != "fi" {
				t.Fatalf("read first prefix = (%q, %v), want (fi, nil)", prefix, err)
			}
			err := payload.Scan(internallob.NewRowValue(secondSource))
			if test.foreign {
				requireLOBErrorCode(t, err, oracleErrors.InvalidLobSource)
			} else if err != nil {
				t.Fatal(err)
			}
			if first.IsLive() != test.foreign || !second.IsLive() {
				t.Fatalf("live locators after Scan: first=%t second=%t", first.IsLive(), second.IsLive())
			}
			if got, err := payload.ReadAll(); err != nil || string(got) != test.want {
				t.Fatalf("ReadAll = (%q, %v), want (%q, nil)", got, err, test.want)
			}
			if n, err := payload.Read(prefix[:]); n != 0 || err != io.EOF {
				t.Fatalf("read after end = (%d, %v), want (0, EOF)", n, err)
			}
			if err := payload.Scan(nil); err != nil {
				t.Fatal(err)
			}
			if payload.Valid() || payload.kind != internallob.BLOB || first.IsLive() || second.IsLive() != test.foreign {
				t.Fatal("NULL scan must release only the installed locator")
			}
		})
	}
}

// TestLOB_Blob_MetadataAndServerLifecycle checks size, storage chunk size
// and the requirement to close server access before local cleanup.
func TestLOB_Blob_MetadataAndServerLifecycle(t *testing.T) {
	tests := []struct {
		name      string
		temporary bool
	}{
		{name: "scanned persistent locator"},
		{name: "created temporary locator", temporary: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var blob *Blob
			if test.temporary {
				conn := openTestLOBConnection(t, &testLOBSession{valid: true})
				var err error
				blob, err = CreateTemporaryBlob(t.Context(), conn)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := blob.Write([]byte("abcdef")); err != nil {
					t.Fatal(err)
				}
			} else {
				blob, _ = scanTestBlob(t, "abcdef", "")
			}
			if size, err := blob.Size(); err != nil || size != 6 {
				t.Fatalf("Size() = (%d, %v), want (6, nil)", size, err)
			}
			if size, err := blob.ChunkSize(); err != nil || size != 8192 {
				t.Fatalf("ChunkSize() = (%d, %v), want (8192, nil)", size, err)
			}
			if err := blob.Trim(3); err != nil {
				t.Fatalf("Trim() error = %v", err)
			}
			if size, err := blob.Size(); err != nil || size != 3 {
				t.Fatalf("Size() after Trim() = (%d, %v), want (3, nil)", size, err)
			}
			if err := blob.Open(); err != nil {
				t.Fatalf("Open() error = %v", err)
			}
			requireLOBErrorCode(t, blob.Close(), oracleErrors.UnsupportedLobOperation)
			if open, err := blob.IsOpen(); err != nil || !open {
				t.Fatalf("IsOpen() = (%v, %v), want (true, nil)", open, err)
			}
			if err := blob.CloseServer(); err != nil {
				t.Fatalf("CloseServer() error = %v", err)
			}
			if err := blob.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}
			if blob.Valid() {
				t.Fatal("Valid() = true after Close()")
			}
		})
	}
}

// testLOBWriter simulates a destination that accepts only a prefix of a write.
type testLOBWriter struct {
	output bytes.Buffer
	limit  int
	err    error
}

func (w *testLOBWriter) Write(data []byte) (int, error) {
	n, _ := w.output.Write(data[:min(len(data), w.limit)])
	return n, w.err
}

// TestLOB_Blob_WriteTo verifies that copying starts at the current position
// and leaves any bytes the writer rejected available for the next read.
func TestLOB_Blob_WriteTo(t *testing.T) {
	writeErr := errors.New("writer failed")
	tests := []struct {
		name       string
		writer     *testLOBWriter
		wantOutput string
		wantErr    error
	}{
		{name: "copy unread suffix", writer: &testLOBWriter{limit: 4}, wantOutput: "cdef"},
		{name: "short write", writer: &testLOBWriter{limit: 2}, wantOutput: "cd", wantErr: io.ErrShortWrite},
		{name: "no progress", writer: &testLOBWriter{}, wantErr: io.ErrShortWrite},
		{name: "writer fails after one byte", writer: &testLOBWriter{limit: 1, err: writeErr}, wantOutput: "c", wantErr: writeErr},
		{name: "writer fails after accepting all bytes", writer: &testLOBWriter{limit: 4, err: writeErr}, wantOutput: "cdef", wantErr: writeErr},
		{name: "nil writer"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blob, _ := scanTestBlob(t, "abcdef", "ab")
			if _, err := io.ReadFull(blob, make([]byte, 2)); err != nil {
				t.Fatal(err)
			}
			if test.writer == nil {
				n, err := blob.WriteTo(nil)
				requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
				if n != 0 {
					t.Fatalf("bytes copied to nil writer = %d, want 0", n)
				}
				return
			}
			n, err := blob.WriteTo(test.writer)
			if !errors.Is(err, test.wantErr) || n != int64(len(test.wantOutput)) || test.writer.output.String() != test.wantOutput {
				t.Fatalf("WriteTo = (%d, %v), output %q, want (%d, %v), output %q", n, err, test.writer.output.String(), len(test.wantOutput), test.wantErr, test.wantOutput)
			}
			wantRest := "cdef"[len(test.wantOutput):]
			if rest, err := io.ReadAll(blob); err != nil || string(rest) != wantRest {
				t.Fatalf("read after WriteTo = (%q, %v), want (%q, nil)", rest, err, wantRest)
			}
		})
	}
}

// TestLOB_Blob_TrimPreservesUnreadPosition checks that Trim discards stale
// prefetch data and resumes reading at the caller's position or the new end.
func TestLOB_Blob_TrimPreservesUnreadPosition(t *testing.T) {
	tests := []struct {
		name    string
		length  int64
		want    string
		wantErr error
	}{
		{name: "shorten unread data", length: 4, want: "cd"},
		{name: "trim to current position", length: 2},
		{name: "trim past current position", length: 1},
		{name: "empty BLOB", length: 0},
		{name: "reject negative length", length: -1, want: "cdef"},
		{name: "driver rejects extension", length: 7, want: "cdef", wantErr: errTestTrimExtension},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blob, _ := scanTestBlob(t, "abcdef", "abcdef")
			var prefix [2]byte
			if _, err := io.ReadFull(blob, prefix[:]); err != nil {
				t.Fatal(err)
			}
			err := blob.Trim(test.length)
			if test.length < 0 {
				requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			} else if !errors.Is(err, test.wantErr) {
				t.Fatalf("Trim(%d) error = %v, want %v", test.length, err, test.wantErr)
			}
			if got, err := blob.ReadAll(); err != nil || string(got) != test.want {
				t.Fatalf("ReadAll after Trim(%d) = (%q, %v), want (%q, nil)", test.length, got, err, test.want)
			}
		})
	}
}

// TestLOB_Blob_ReadRejectsUnregisteredHandle checks that a still-active checkout
// cannot expose buffered or server data after the handle is unregistered.
func TestLOB_Blob_ReadRejectsUnregisteredHandle(t *testing.T) {
	tests := []struct {
		name   string
		prefix string
	}{
		{name: "server read"},
		{name: "prefetched bytes", prefix: "data"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			blob, session := scanTestBlob(t, "data", test.prefix)
			session.UnregisterLOBHandle()
			n, err := blob.Read(make([]byte, 1))
			requireLOBErrorCode(t, err, oracleErrors.LobValueInvalidated)
			if blob.Valid() || n != 0 {
				t.Fatalf("unregistered locator: valid=%v bytes=%d", blob.Valid(), n)
			}
		})
	}
}

// TestLOB_Blob_CreateTemporaryOnDedicatedConn verifies a temporary BLOB can be
// written and explicitly freed while its owning sql.Conn remains open.
func TestLOB_Blob_CreateTemporaryOnDedicatedConn(t *testing.T) {
	tests := []struct {
		name string
		data []byte
	}{
		{name: "empty BLOB"},
		{name: "arbitrary binary bytes", data: []byte{0, 0xff, 1}},
		{name: "multiple chunks", data: bytes.Repeat([]byte{0, 0xff, 1}, internallob.DefaultLobChunkBytes/3+1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			session := &testLOBSession{valid: true}
			blob, err := CreateTemporaryBlob(t.Context(), openTestLOBConnection(t, session))
			if err != nil {
				t.Fatal(err)
			}
			if !blob.Valid() || !blob.IsTemporary() || blob.kind != internallob.BLOB {
				t.Fatalf("created blob valid=%v temporary=%v kind=%v", blob.Valid(), blob.IsTemporary(), blob.kind)
			}
			if n, err := blob.Write(test.data); err != nil || n != len(test.data) || !bytes.Equal(session.data, test.data) {
				t.Fatalf("Write = (%d, %v), stored %d bytes, want %d matching bytes", n, err, len(session.data), len(test.data))
			}
			if size, err := blob.Size(); err != nil || size != int64(len(test.data)) {
				t.Fatalf("Size() = (%d, %v), want (%d, nil)", size, err, len(test.data))
			}
			if err := blob.Free(); err != nil {
				t.Fatal(err)
			}
			if session.freeCalls != 1 || blob.Valid() {
				t.Fatalf("after Free: calls=%d valid=%v, want 1 and false", session.freeCalls, blob.Valid())
			}
		})
	}
}

// TestLOB_Blob_ReadAfterRowsClose verifies that a scanned BLOB remains
// readable after either explicit Rows.Close or QueryRow's automatic close.
func TestLOB_Blob_ReadAfterRowsClose(t *testing.T) {
	tests := []struct {
		name     string
		queryRow bool
	}{
		{name: "Rows.Scan followed by Close"},
		{name: "QueryRow closes rows after Scan", queryRow: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const want = "database/sql scanner"
			conn := openTestLOBConnection(t, &testLOBSession{valid: true, data: []byte(want)})
			blob := NewBlob(conn)
			defer blob.Close()
			if test.queryRow {
				if err := conn.QueryRowContext(t.Context(), "SELECT payload").Scan(blob); err != nil {
					t.Fatal(err)
				}
			} else {
				rows, err := conn.QueryContext(t.Context(), "SELECT payload")
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				if !rows.Next() {
					t.Fatalf("Rows.Next() = false, Err() = %v", rows.Err())
				}
				if err := rows.Scan(blob); err != nil {
					t.Fatal(err)
				}
				if err := rows.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := blob.ReadAll(); err != nil || string(got) != want {
				t.Fatalf("ReadAll after rows close = (%q, %v), want (%q, nil)", got, err, want)
			}
		})
	}
}

func openTestLOBConnection(t testing.TB, session *testLOBSession) *sql.Conn {
	t.Helper()
	db := sql.OpenDB(testConnector{session: session})
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatalf("get test connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestLOB_Blob_ConnCloseWaitsForRead verifies that both successful and
// failed reads finish before database/sql returns the connection to the pool.
func TestLOB_Blob_ConnCloseWaitsForRead(t *testing.T) {
	tests := []struct {
		name    string
		readErr error
	}{
		{name: "read succeeds"},
		{name: "driver returns a read error", readErr: errors.New("read failed")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkCloseDuringRead(t, test.readErr)
		})
	}
}

// checkCloseDuringRead blocks a driver read while another goroutine closes
// the connection. The pool validator records whether it ran too early.
func checkCloseDuringRead(t *testing.T, readErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const want = "locator data"
	session := &testLOBSession{valid: true, data: []byte(want), readErr: readErr}
	conn := openTestLOBConnection(t, session)
	payload := NewBlob(conn)
	t.Cleanup(func() { _ = payload.Close() })
	if err := conn.QueryRowContext(ctx, "SELECT payload").Scan(payload); err != nil {
		t.Fatalf("scan BLOB: %v", err)
	}

	readStarted := make(chan struct{})
	allowRead := make(chan struct{})
	releaseRead := sync.OnceFunc(func() { close(allowRead) })
	defer releaseRead()
	driverReadDone := make(chan struct{})
	session.beforeRead = func() {
		close(readStarted)
		<-allowRead
	}
	session.afterRead = func() { close(driverReadDone) }
	returnedBeforeRead := make(chan bool, 1)
	session.onReturn = func() {
		select {
		case <-driverReadDone:
			returnedBeforeRead <- false
		default:
			returnedBeforeRead <- true
		}
	}

	dst := make([]byte, len(want))
	readDone := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(payload, dst)
		readDone <- err
	}()
	select {
	case <-readStarted:
	case err := <-readDone:
		t.Fatalf("read returned before reaching the driver: %v", err)
	case <-ctx.Done():
		t.Fatal("timed out waiting for locator read to start")
	}
	closeStarted := make(chan struct{})
	closeDone := make(chan error, 1)
	go func() {
		close(closeStarted)
		closeDone <- conn.Close()
	}()
	<-closeStarted
	select {
	case err := <-closeDone:
		t.Fatalf("Conn.Close returned during the blocked read: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	releaseRead()

	select {
	case err := <-readDone:
		if !errors.Is(err, readErr) || (readErr == nil && string(dst) != want) {
			t.Fatalf("read = (%q, %v), want error %v", dst, err, readErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for the read")
	}
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Conn.Close after read: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Conn.Close did not finish after the read")
	}
	select {
	case early := <-returnedBeforeRead:
		if early {
			t.Fatal("connection was returned to the pool before the driver read finished")
		}
	default:
		t.Fatal("database/sql did not validate the connection on pool return")
	}
	_, err := payload.ReadContext(ctx, dst)
	if !errors.Is(err, sql.ErrConnDone) {
		t.Fatalf("read after Conn.Close = %v, want sql.ErrConnDone", err)
	}
}

// TestLOB_Blob_ScanValidatesConstructorConnection covers a missing, closed,
// non-Oracle, or mismatched connection and a driver with no LOB session.
func TestLOB_Blob_ScanValidatesConstructorConnection(t *testing.T) {
	ctx := t.Context()
	owner := openTestLOBConnection(t, &testLOBSession{valid: true, data: []byte("source")})
	other := openTestLOBConnection(t, &testLOBSession{valid: true})
	closed := openTestLOBConnection(t, &testLOBSession{valid: true})
	if err := closed.Close(); err != nil {
		t.Fatalf("close test connection: %v", err)
	}
	nonOracle := openTestLOBConnection(t, nil)

	cases := []struct {
		name string
		conn *sql.Conn
		code oracleErrors.ErrorCode
	}{
		{name: "nil", code: oracleErrors.InvalidConnection},
		{name: "closed", conn: closed, code: oracleErrors.LobValueInvalidated},
		{name: "non-Oracle", conn: nonOracle, code: oracleErrors.InvalidConnection},
		{name: "driver returns no LOB session", conn: openTestLOBConnection(t, &testLOBSession{noSession: true}), code: oracleErrors.InvalidConnection},
		{name: "different session", conn: other, code: oracleErrors.InvalidLobSource},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			payload := NewBlob(test.conn)
			err := owner.QueryRowContext(ctx, "SELECT payload").Scan(payload)
			requireLOBErrorCode(t, err, test.code)
			if payload.Valid() {
				t.Fatal("rejected scan installed a live locator")
			}
		})
	}
}

// Character LOB public API tests.

// TestLOB_Clob_ScanRejectsInvalidInputs checks that a failed transfer preserves
// the previous locator and the caller's position in its buffered text.
func TestLOB_Clob_ScanRejectsInvalidInputs(t *testing.T) {
	tests := []struct {
		name   string
		source any
	}{
		{name: "BLOB instead of CLOB", source: &testLocatorSource{kind: internallob.BLOB}},
		{name: "bytes without a locator", source: []byte("raw text")},
		{name: "typed nil source", source: (*testLocatorSource)(nil)},
		{name: "driver rejects transfer", source: &testLocatorSource{kind: internallob.CLOB, err: common.NewOracleError(oracleErrors.InvalidLobSource, nil, "persistent locator")}},
		{name: "successful transfer without a handle", source: &testLocatorSource{kind: internallob.CLOB}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.CLOB, "old value", "old ")
			clob := NewClob(openTestLOBConnection(t, session))
			if err := clob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			if got, err := clob.ReadString(2); err != nil || got != "ol" {
				t.Fatalf("initial read = (%q, %v), want (ol, nil)", got, err)
			}
			input := test.source
			rejected, ok := input.(*testLocatorSource)
			if ok {
				input = internallob.NewRowValue(rejected)
			}
			err := clob.Scan(input)
			requireLOBErrorCode(t, err, oracleErrors.InvalidLobSource)
			if rejected != nil {
				if rejected.gotKind != internallob.CLOB {
					t.Fatalf("requested kind = %v, want CLOB", rejected.gotKind)
				}
				if rejected.err != nil && !errors.Is(err, rejected.err) {
					t.Fatalf("transfer error = %v, want %v", err, rejected.err)
				}
			}
			if got, err := clob.ReadAll(); err != nil || got != "d value" {
				t.Fatalf("remaining text after rejected scan = (%q, %v), want (d value, nil)", got, err)
			}
		})
	}
}

// TestLOB_Clob_ReadAll covers prefetched text followed by locator data and a
// supplementary rune at an internal UTF-8 chunk boundary.
func TestLOB_Clob_ReadAll(t *testing.T) {
	boundaryText := strings.Repeat("A", internallob.DefaultLobChunkBytes-1) + "🙂"
	testCases := []struct {
		name   string
		text   string
		prefix string
	}{
		// This case combines a prefetched prefix with the remaining locator data.
		{name: "prefetched_prefix_and_locator_data", text: "hé🙂llo", prefix: "hé🙂"},
		// The supplementary character crosses the UTF-8 chunk boundary.
		{name: "rune_at_chunk_boundary", text: boundaryText, prefix: boundaryText},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.CLOB, test.text, test.prefix)
			clob := NewClob(openTestLOBConnection(t, session))
			if err := clob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatalf("Scan() error = %v", err)
			}
			if got, err := clob.ReadAll(); err != nil || got != test.text {
				t.Fatalf("ReadAll() = (%d bytes, %v), want %d bytes and no error", len(got), err, len(test.text))
			}
		})
	}
}

// TestLOB_Clob_MalformedText verifies that neither text API consumes invalid
// prefetched UTF-8 and that byte reads can still recover the original bytes.
func TestLOB_Clob_MalformedText(t *testing.T) {
	tests := []struct {
		name string
		read func(*Clob) (string, error)
	}{
		{name: "ReadString", read: func(c *Clob) (string, error) { return c.ReadString(8) }},
		{name: "ReadAll", read: (*Clob).ReadAll},
	}
	const malformed = "a\xff"
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.CLOB, malformed, malformed)
			clob := NewClob(openTestLOBConnection(t, session))
			if err := clob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			got, err := test.read(clob)
			requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			if got != "" {
				t.Fatalf("text read returned %q on error", got)
			}
			if data, err := io.ReadAll(clob); err != nil || string(data) != malformed {
				t.Fatalf("remaining bytes = (%x, %v), want (%x, nil)", data, err, malformed)
			}
		})
	}
}

// TestLOB_Clob_MutationAfterRead checks that a write or trim uses the position
// consumed by the application, including when a byte read stops inside a rune.
func TestLOB_Clob_MutationAfterRead(t *testing.T) {
	tests := []struct {
		name                    string
		readBytes               int
		mutate                  func(*Clob) error
		wantData, wantRemaining string
		wantError               bool
	}{
		{name: "overwrite after emoji", readBytes: 5, mutate: func(c *Clob) error { _, err := c.WriteString("é"); return err }, wantData: "a🙂éc", wantRemaining: "c"},
		{name: "trim in UTF-16 units", readBytes: 5, mutate: func(c *Clob) error { return c.Trim(4) }, wantData: "a🙂b", wantRemaining: "b"},
		{name: "write inside emoji", readBytes: 2, mutate: func(c *Clob) error { _, err := c.WriteString("x"); return err }, wantError: true},
		{name: "trim inside emoji", readBytes: 2, mutate: func(c *Clob) error { return c.Trim(4) }, wantError: true},
	}
	const original = "a🙂bc"
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.CLOB, original, original)
			clob := NewClob(openTestLOBConnection(t, session))
			if err := clob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(clob, make([]byte, test.readBytes)); err != nil {
				t.Fatal(err)
			}
			err := test.mutate(clob)
			wantData, wantRemaining := test.wantData, test.wantRemaining
			if test.wantError {
				requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
				wantData, wantRemaining = original, original[test.readBytes:]
			} else if err != nil {
				t.Fatal(err)
			}
			// Byte reads must recover the remaining continuation bytes after a rejection.
			got, err := io.ReadAll(clob)
			if err != nil || string(got) != wantRemaining || string(session.data) != wantData {
				t.Fatalf("data=%q remaining=%q err=%v, want %q, %q, nil", session.data, got, err, wantData, wantRemaining)
			}
		})
	}
}

// TestLOB_Clob_Write checks input byte counts, preserved suffixes, and UTF-8 validation.
func TestLOB_Clob_Write(t *testing.T) {
	testCases := []struct {
		name        string
		initialData string
		text        string
		bytes       []byte
		writeString bool
		wantBytes   int
		wantError   bool
		wantData    string
	}{
		{name: "multibyte overwrite preserves suffix", initialData: "abcd", text: "🙂é", writeString: true, wantBytes: 6, wantData: "🙂éd"},
		{name: "empty write preserves value", initialData: "data", wantData: "data"},
		// Invalid UTF-8 is rejected without changing the stored locator data.
		{name: "invalid_utf8_bytes", initialData: "data", bytes: []byte{0xff}, wantError: true, wantData: "data"},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.CLOB, test.initialData, "")
			clob := NewClob(openTestLOBConnection(t, session))
			if err := clob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatalf("Scan() error = %v", err)
			}
			var written int
			var err error
			if test.writeString {
				written, err = clob.WriteString(test.text)
			} else {
				written, err = clob.Write(test.bytes)
			}
			if test.wantError {
				requireLOBErrorCode(t, err, oracleErrors.InvalidLobInput)
			} else if err != nil {
				t.Fatal(err)
			}
			if written != test.wantBytes || string(session.data) != test.wantData {
				t.Fatalf("written=%d data=%q, want %d and %q", written, session.data, test.wantBytes, test.wantData)
			}
		})
	}
}

// TestLOB_NClob_ScanAndReadAllText checks UTF-16 positions for national text
// with a supplementary character before, at, and after the prefetch boundary.
func TestLOB_NClob_ScanAndReadAllText(t *testing.T) {
	const want = "雪🌏中"
	tests := []struct {
		name   string
		prefix string
	}{
		{name: "no prefetch"},
		{name: "fetch starts with emoji", prefix: "雪"},
		{name: "fetch follows emoji", prefix: "雪🌏"},
		{name: "fully prefetched", prefix: want},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source, session := newTestLocatorSource(internallob.NCLOB, want, test.prefix)
			nclob := NewNClob(openTestLOBConnection(t, session))
			if err := nclob.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatal(err)
			}
			if !nclob.Valid() || nclob.kind != internallob.NCLOB || source.gotKind != internallob.NCLOB {
				t.Fatalf("scanned NClob valid=%v kind=%v requested kind=%v", nclob.Valid(), nclob.kind, source.gotKind)
			}
			if got, err := nclob.ReadAll(); err != nil || got != want {
				t.Fatalf("NClob.ReadAll() = (%q, %v), want (%q, nil)", got, err, want)
			}
		})
	}
}

// TestLOB_CharacterLOB_CreateTemporary covers both temporary character LOB
// constructors, including UTF-16 size accounting and explicit Free.
func TestLOB_CharacterLOB_CreateTemporary(t *testing.T) {
	type characterLOB interface {
		Valid() bool
		IsTemporary() bool
		WriteString(string) (int, error)
		Size() (int64, error)
		Free() error
	}
	testCases := []struct {
		name   string
		kind   internallob.Kind
		text   string
		want   int64
		create func(context.Context, *sql.Conn) (characterLOB, error)
	}{
		// CLOB temporary values count database-character text in UTF-16 units.
		{
			name: "CLOB",
			kind: internallob.CLOB,
			text: "café😀",
			want: 6,
			create: func(ctx context.Context, conn *sql.Conn) (characterLOB, error) {
				return CreateTemporaryClob(ctx, conn)
			},
		},
		// NCLOB temporary values use the same logical sizing with national text.
		{
			name: "NCLOB",
			kind: internallob.NCLOB,
			text: "雪🌏",
			want: 3,
			create: func(ctx context.Context, conn *sql.Conn) (characterLOB, error) {
				return CreateTemporaryNClob(ctx, conn)
			},
		},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			session := &testLOBSession{valid: true}
			conn := openTestLOBConnection(t, session)

			value, err := test.create(t.Context(), conn)
			if err != nil {
				t.Fatalf("create temporary %s: %v", test.name, err)
			}
			if !value.Valid() || !value.IsTemporary() || session.kind != test.kind {
				t.Fatalf("created LOB valid=%v temporary=%v kind=%v", value.Valid(), value.IsTemporary(), session.kind)
			}
			if written, err := value.WriteString(test.text); err != nil || written != len(test.text) {
				t.Fatalf("WriteString() = (%d, %v), want (%d, nil)", written, err, len(test.text))
			}
			if got := string(session.data); got != test.text {
				t.Fatalf("written character LOB data = %q, want %q", got, test.text)
			}
			if size, err := value.Size(); err != nil || size != test.want {
				t.Fatalf("Size() = (%d, %v), want (%d, nil)", size, err, test.want)
			}
			if err := value.Free(); err != nil {
				t.Fatalf("Free() error = %v", err)
			}
			if value.Valid() || session.freeCalls != 1 {
				t.Fatalf("after Free(): valid=%v free calls=%d, want false and 1", value.Valid(), session.freeCalls)
			}
		})
	}
}

// TestLOB_TextReadStringSharesByteCursor verifies that the string and byte
// APIs consume the same prefetched data for CLOB and NCLOB. It switches to
// string reads in the middle of an emoji, verifies that the error preserves
// the continuation bytes, then resumes string reads at the next code point.
// ReadAllContext rejects the same unaligned position.
// Invalid limits and a canceled context must also leave the cursor intact.
func TestLOB_TextReadStringSharesByteCursor(t *testing.T) {
	const text = "A🙂é中"
	type textLOB interface {
		sql.Scanner
		io.Reader
		ReadString(int) (string, error)
		ReadStringContext(context.Context, int) (string, error)
		ReadAllContext(context.Context) (string, error)
	}
	testCases := []struct {
		name     string
		kind     internallob.Kind
		newValue func(*sql.Conn) textLOB
	}{
		{name: "CLOB", kind: internallob.CLOB, newValue: func(conn *sql.Conn) textLOB { return NewClob(conn) }},
		{name: "NCLOB", kind: internallob.NCLOB, newValue: func(conn *sql.Conn) textLOB { return NewNClob(conn) }},
	}

	for _, lobCase := range testCases {
		t.Run(lobCase.name, func(t *testing.T) {
			// The entire value is prefetched, with the locator at its logical end.
			source, session := newTestLocatorSource(lobCase.kind, text, text)
			value := lobCase.newValue(openTestLOBConnection(t, session))
			if err := value.Scan(internallob.NewRowValue(source)); err != nil {
				t.Fatalf("scan prefetched LOB: %v", err)
			}

			// Invalid limits must leave the first character available.
			for _, limit := range []int{0, -1} {
				got, err := value.ReadString(limit)
				requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
				if got != "" {
					t.Fatalf("ReadString(%d) = %q, want empty string", limit, got)
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if got, err := value.ReadStringContext(ctx, 4); got != "" || !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled string read = (%q, %v), want empty string and context.Canceled", got, err)
			}

			if got, err := value.ReadString(1); got != "A" || err != nil {
				t.Fatalf("initial string read = (%q, %v), want A", got, err)
			}
			// A four-byte code point cannot fit in three bytes. The next read must
			// still see the first byte of that same code point.
			if got, err := value.ReadString(3); got != "" || !errors.Is(err, io.ErrShortBuffer) {
				t.Fatalf("small string buffer = (%q, %v), want empty text and ErrShortBuffer", got, err)
			}
			var emojiBytes [4]byte
			if n, err := value.Read(emojiBytes[:1]); n != 1 || err != nil || emojiBytes[0] != 0xF0 {
				t.Fatalf("byte read = (%d, %v, % X), want F0", n, err, emojiBytes[:1])
			}
			got, err := value.ReadString(4)
			requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			if got != "" {
				t.Fatalf("unaligned string read = %q, want empty string", got)
			}
			got, err = value.ReadAllContext(context.Background())
			if got != "" {
				t.Fatalf("unaligned ReadAllContext returned %q, want empty string", got)
			}
			requireLOBErrorCode(t, err, oracleErrors.InvalidLOBBuffer)
			if n, err := value.Read(emojiBytes[1:]); n != 3 || err != nil || string(emojiBytes[:]) != "🙂" {
				t.Fatalf("byte read after string error = (%d, %v, % X), want continuation bytes 9F 99 82", n, err, emojiBytes[1:])
			}
			// Both remaining code points should be returned in order after the byte read.
			for _, want := range []string{"é", "中"} {
				if got, err := value.ReadString(3); got != want || err != nil {
					t.Fatalf("aligned string read = (%q, %v), want %q", got, err, want)
				}
			}
			if got, err := value.ReadString(3); got != "" || err != io.EOF {
				t.Fatalf("final string read = (%q, %v), want empty string and EOF", got, err)
			}
		})
	}
}
