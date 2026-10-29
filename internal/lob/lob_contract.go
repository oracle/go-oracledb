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

// Package lob contains private, transport-neutral contracts shared by the
// public oracle/datatype/lob package and the TTC implementation. Go's internal-package
// rule prevents applications from importing these carriers directly.
package lob

import (
	"context"
)

// Kind identifies an Oracle LOB family without exposing TTC datatype numbers.
type Kind uint8

const (
	// Unknown is reserved for an absent or unrecognized LOB family.
	Unknown Kind = iota
	// BLOB identifies binary LOB data.
	BLOB
	// CLOB identifies database-character-set LOB data.
	CLOB
	// NCLOB identifies national-character-set LOB data.
	NCLOB
)

// String returns the Oracle name of the LOB kind.
//
// Returns:
//   - string: BLOB, CLOB, NCLOB, or UNKNOWN for an unrecognized kind.
func (kind Kind) String() string {
	switch kind {
	case BLOB:
		return "BLOB"
	case CLOB:
		return "CLOB"
	case NCLOB:
		return "NCLOB"
	default:
		return "UNKNOWN"
	}
}

// ValidKind reports whether kind is a concrete supported LOB family.
//
// Parameters:
//   - kind: LOB-family discriminator to validate.
//
// Returns:
//   - bool: true for BLOB, CLOB, or NCLOB.
func ValidKind(kind Kind) bool { return kind == BLOB || kind == CLOB || kind == NCLOB }

// LOBSession provides operations for typed LOB values during one connection
// lease, the time a connection is borrowed from the database/sql pool.
// Implementations reject operations after the lease ends. Callers must
// serialize LOB and other TTC operations on a physical connection and hold
// an AcquireLOBLease pin for the full LOB operation. Release the pin before
// returning or closing the connection.
type LOBSession interface {
	// LobCreate creates a session-duration temporary locator for kind.
	// Call LobFree before returning the connection to the pool.
	//
	// Parameters:
	//   - ctx: context for the create operation.
	//   - kind: BLOB, CLOB, or NCLOB family to create.
	//
	// Returns:
	//   - []byte: locator bytes owned by the caller.
	//   - error: creation or lease error.
	LobCreate(ctx context.Context, kind Kind) ([]byte, error)

	// LobRead reads up to amount logical units from the one-based locator offset;
	// character-LOB amounts use UTF-16 code units. A text read can consume one
	// extra unit when needed to complete a supplementary character split across
	// TTC responses, so callers must use the returned logical amount.
	//
	// Parameters:
	//   - ctx: context for the read operation.
	//   - kind: BLOB, CLOB, or NCLOB family to read.
	//   - locatorBytes: caller-owned locator bytes.
	//   - offset: one-based logical locator position.
	//   - amount: maximum logical units in the initial read request.
	//
	// Returns:
	//   - []byte: BLOB bytes or UTF-8 encoded CLOB/NCLOB text.
	//   - uint64: logical units consumed from offset.
	//   - error: read or lease error.
	LobRead(ctx context.Context, kind Kind, locatorBytes []byte, offset, amount uint64) ([]byte, uint64, error)

	// LobWrite writes data at the one-based locator offset and reports accepted logical units.
	//
	// Parameters:
	//   - ctx: context for the write operation.
	//   - kind: BLOB, CLOB, or NCLOB family to write.
	//   - locatorBytes: caller-owned locator bytes.
	//   - offset: one-based logical locator position.
	//   - data: BLOB bytes or UTF-8 encoded CLOB/NCLOB text.
	//
	// Returns:
	//   - uint64: logical units written.
	//   - error: write or lease error.
	LobWrite(ctx context.Context, kind Kind, locatorBytes []byte, offset uint64, data []byte) (uint64, error)

	// LobLength reports bytes for BLOBs or UTF-16 logical units for text LOBs.
	//
	// Parameters:
	//   - ctx: context for the length operation.
	//   - kind: BLOB, CLOB, or NCLOB family to inspect.
	//   - locatorBytes: caller-owned locator bytes.
	//
	// Returns:
	//   - uint64: logical LOB length.
	//   - error: length or lease error.
	LobLength(ctx context.Context, kind Kind, locatorBytes []byte) (uint64, error)

	// LobChunkSize reports Oracle's storage chunk size in bytes.
	//
	// Parameters:
	//   - ctx: context for the chunk-size operation.
	//   - kind: BLOB, CLOB, or NCLOB family to inspect.
	//   - locatorBytes: caller-owned locator bytes.
	//
	// Returns:
	//   - uint64: storage chunk size in bytes.
	//   - error: chunk-size or lease error.
	LobChunkSize(ctx context.Context, kind Kind, locatorBytes []byte) (uint64, error)

	// LobTrim truncates the LOB to a length in bytes or UTF-16 logical units.
	//
	// Parameters:
	//   - ctx: context for the trim operation.
	//   - kind: BLOB, CLOB, or NCLOB family to trim.
	//   - locatorBytes: caller-owned locator bytes.
	//   - length: target logical length, at most the current length.
	//
	// Returns:
	//   - uint64: resulting logical length reported by the server.
	//   - error: trim or lease error.
	LobTrim(ctx context.Context, kind Kind, locatorBytes []byte, length uint64) (uint64, error)

	// LobOpen opens the locator with the requested access mode. Temporary and
	// abstract locators hold the open state locally. Persistent locators hold it
	// on the server.
	//
	// Parameters:
	//   - ctx: context for the open operation.
	//   - kind: BLOB, CLOB, or NCLOB family to open.
	//   - locatorBytes: caller-owned locator bytes.
	//   - mode: TTC read-only or read-write mode.
	//
	// Returns:
	//   - bool: true when the locator was opened.
	//   - []byte: caller-owned locator bytes reflecting any updates from the operation.
	//   - error: open or lease error.
	LobOpen(ctx context.Context, kind Kind, locatorBytes []byte, mode uint8) (bool, []byte, error)

	// LobClose clears local open state for temporary and abstract locators and
	// closes persistent locators on the server.
	//
	// Parameters:
	//   - ctx: context for the close operation.
	//   - kind: BLOB, CLOB, or NCLOB family to close.
	//   - locatorBytes: caller-owned locator bytes.
	//
	// Returns:
	//   - []byte: caller-owned locator bytes reflecting any updates from the operation.
	//   - error: close or lease error.
	LobClose(ctx context.Context, kind Kind, locatorBytes []byte) ([]byte, error)

	// LobIsOpen reports local open state for temporary and abstract locators and
	// server-side open state for persistent locators.
	//
	// Parameters:
	//   - ctx: context for the state operation.
	//   - kind: BLOB, CLOB, or NCLOB family to inspect.
	//   - locatorBytes: caller-owned locator bytes.
	//
	// Returns:
	//   - bool: true if the locator is open.
	//   - error: state-query or lease error.
	LobIsOpen(ctx context.Context, kind Kind, locatorBytes []byte) (bool, error)

	// LobFree releases temporary-locator ownership on the owning session.
	// The caller must stop using its locator bytes after a successful release.
	//
	// Parameters:
	//   - ctx: context associated with the operation; no RPC is sent here.
	//   - locatorBytes: caller-owned locator bytes.
	//
	// Returns:
	//   - error: validation, ownership, or lease error.
	LobFree(ctx context.Context, locatorBytes []byte) error

	// LobSessionKey returns an opaque identity for the owning physical session.
	//
	// Returns:
	//   - any: identity used to compare physical-session ownership.
	LobSessionKey() any

	// ValidateLOBLease checks the connection lease locally, including for buffered reads.
	//
	// Returns:
	//   - error: LobValueInvalidated if the lease has ended or the physical
	//     session is unusable, otherwise nil.
	ValidateLOBLease() error

	// AcquireLOBLease pins the connection lease until the returned release function is called.
	//
	// Returns:
	//   - func(): releases the operation's lease pin; call it when the operation ends.
	//   - error: LobValueInvalidated when the lease cannot be pinned.
	AcquireLOBLease() (func(), error)
}

// LOBSessionProvider creates a LOB session for a dedicated database/sql
// connection. The returned session can be used after the sql.Conn.Raw
// callback returns, for the rest of the connection lease.
type LOBSessionProvider interface {
	// NewLOBSession returns a LOB session for the current connection lease.
	//
	// Returns:
	//   - LOBSession: session for the current lease, or nil on failure.
	//   - error: LobValueInvalidated when the physical session is unusable.
	NewLOBSession() (LOBSession, error)
}
