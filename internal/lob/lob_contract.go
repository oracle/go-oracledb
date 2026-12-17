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

// Package lob defines the contracts shared by oracle/datatype/lob and the
// TTC driver for reading, writing, transferring, and binding Oracle LOBs.
package lob

import (
	"context"
	"io"
)

// -----------------------------------------------------------------------------
// Chunk sizes
// -----------------------------------------------------------------------------

const (
	// DefaultLobChunkBytes bounds BLOB read requests, write chunks,
	// and byte buffers used for streaming and materialization.
	DefaultLobChunkBytes = 32 * 1024

	// DefaultCharacterLobChunkChars limits CLOB and NCLOB read requests
	// in UTF-16 code units. A supplementary character uses two units.
	DefaultCharacterLobChunkChars = 32 * 1024
)

// -----------------------------------------------------------------------------
// LOB kinds
// -----------------------------------------------------------------------------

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

// String returns the Oracle LOB name or "UNKNOWN" for an unrecognized kind.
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

// ReadAmount returns the maximum amount to request in the next LOB read. It
// applies the default chunk limit for the LOB kind and does not request past
// the end of the LOB.
//
// Parameters:
//   - kind: LOB kind. BLOB amounts are measured in bytes; CLOB and NCLOB
//     amounts are measured in UTF-16 code units.
//   - offset: one-based position of the next unit to read.
//   - length: total LOB length, measured in the same units as offset.
//
// Returns:
//   - uint64: maximum amount to request, or zero if offset is zero, offset is
//     beyond length, or kind is unknown.
func ReadAmount(kind Kind, offset, length uint64) uint64 {
	if offset == 0 || offset > length {
		return 0
	}
	var limit uint64
	switch kind {
	case BLOB:
		limit = DefaultLobChunkBytes
	case CLOB, NCLOB:
		limit = DefaultCharacterLobChunkChars
	default:
		return 0
	}
	return min(limit, length-offset+1)
}

// -----------------------------------------------------------------------------
// Connection ownership
// -----------------------------------------------------------------------------

// LOBSession identifies one use of a pooled connection. A typed LOB captures
// its session so Scan can verify ownership while Rows is open.
type LOBSession interface {
	// Active becomes false permanently when the connection is returned or lost.
	Active() bool
}

// LOBHandleProvider exposes the LOB operations of *ttc.connection to typed
// LOBs inside a database/sql Conn.Raw callback.
type LOBHandleProvider interface {
	// LOBSession returns the current session for a new scan destination.
	LOBSession() LOBSession

	// CreateTemporaryLOB registers a new temporary locator on this session.
	CreateTemporaryLOB(ctx context.Context, kind Kind) (LOBHandle, error)

	// ValidateLOBHandle checks that this session owns a live handle.
	// Call it with the database/sql connection lock held.
	ValidateLOBHandle(handle LOBHandle) error
}

// -----------------------------------------------------------------------------
// Locator operations
// -----------------------------------------------------------------------------

// LOBHandle gives a typed LOB access to one locator owned by *ttc.lobHandle.
// Callers validate the handle under the database/sql lock before each server
// operation. Offsets start at one. BLOB units are bytes and text units are
// UTF-16 code units, even though the application reads and writes UTF-8.
type LOBHandle interface {
	// IsLive reports whether this locator is still usable in its session.
	IsLive() bool
	// IsTemporary reports how the locator was created, even after it is retired.
	IsTemporary() bool
	// UnregisterLOBHandle releases local access without making a server call.
	// Keep locators that need server cleanup until pool return.
	UnregisterLOBHandle()

	// Read starts at offset and requests the specified amount in logical units.
	// It returns caller-owned bytes and the number of logical units consumed.
	// Completing a supplementary character can consume one extra unit.
	Read(ctx context.Context, offset, amount uint64) ([]byte, uint64, error)
	// Write sends binary data or UTF-8 text at offset and reports how many
	// logical units Oracle accepted.
	Write(ctx context.Context, offset uint64, data []byte) (uint64, error)
	// Length returns the current length in logical units.
	Length(ctx context.Context) (uint64, error)
	// ChunkSize returns the storage chunk size in bytes.
	ChunkSize(ctx context.Context) (uint64, error)
	// Trim shortens the LOB and returns its new length in logical units.
	Trim(ctx context.Context, length uint64) (uint64, error)
	// Open requests read and write access. If it returns true, the caller
	// must call CloseServer when finished.
	Open(ctx context.Context) (bool, error)
	// CloseServer ends an explicit Open and leaves the locator usable.
	CloseServer(ctx context.Context) error
	// IsOpen reports the current open state.
	IsOpen(ctx context.Context) (bool, error)
	// Free retires one temporary owner and queues server cleanup if required.
	Free() error
}

// -----------------------------------------------------------------------------
// Query result transfer
// -----------------------------------------------------------------------------

// LOBSource is implemented by *ttc.streamedLob. Bytes.Scan and Text.Scan
// read and close the source, including on a kind mismatch or read error.
// Blob.Scan, Clob.Scan and NClob.Scan take its locator instead.
type LOBSource interface {
	// Read returns BLOB bytes or UTF-8 text. Close releases the row's
	// buffered data and ends local access to the stream.
	io.ReadCloser

	// KindAndLength returns the column's declared kind and full length.
	// BLOBs count bytes. CLOBs and NCLOBs count UTF-16 code units.
	KindAndLength() (Kind, uint64)

	// TakeLocator validates the kind and session before handing off
	// the handle and unread data. Success ends row access to the source.
	// A kind or session mismatch leaves the source unchanged.
	TakeLocator(kind Kind, session LOBSession) (QueryLocator, error)
}

// comparableSource lets rowValue check for a nil source pointer before
// returning it as a LOBSource interface.
type comparableSource interface {
	LOBSource
	comparable
}

// rowValue keeps the stream's methods off the value returned by Rows.Next.
// Keeping the concrete pointer as T avoids allocating an interface wrapper
// for every non-NULL LOB column.
type rowValue[T comparableSource] struct {
	source T
}

// NewRowValue wraps a LOB source for a non-NULL query column.
func NewRowValue[T comparableSource](source T) any {
	return rowValue[T]{source: source}
}

// lobSource unwraps the source, converting a typed nil pointer to a nil interface.
func (row rowValue[T]) lobSource() LOBSource {
	var zero T
	if row.source == zero {
		return nil
	}
	return row.source
}

// UnwrapRowValue returns the LOB source wrapped by NewRowValue or nil for other inputs.
// Only this package can implement the private method used to unwrap the value.
func UnwrapRowValue(value any) LOBSource {
	row, ok := value.(interface{ lobSource() LOBSource })
	if !ok {
		return nil
	}
	return row.lobSource()
}

// QueryLocator transfers a live handle and any unread data
// from Rows to a typed LOB. The locator bytes stay with the driver.
type QueryLocator struct {
	// Handle keeps the typed LOB usable after Rows closes, until the LOB
	// is closed or the LOB session ends.
	Handle LOBHandle

	// Length is the full size in bytes for a BLOB or UTF-16 code units for text.
	Length uint64

	// Pending holds unread BLOB bytes or UTF-8 text from prefetch or a later
	// read. The destination may retain the slice and must treat it as read-only.
	Pending []byte

	// Offset is the one-based position for the next Oracle read, measured
	// in the same units as Length. It already accounts for Pending.
	Offset uint64
}

// -----------------------------------------------------------------------------
// Binding
// -----------------------------------------------------------------------------

// BindProvider lets TTC bind a Blob, Clob or NClob without reading its contents.
type BindProvider interface {
	// LocatorForBind identifies the locator without exposing handle operations.
	LocatorForBind() (BindToken, error)
}

// BindToken carries a locator from a typed LOB to the driver. Its handle is
// private so applications cannot bypass the typed LOB's connection lock.
type BindToken struct {
	handle LOBHandle
}

// NewBindToken wraps the existing handle without copying the locator.
func NewBindToken(handle LOBHandle) BindToken {
	return BindToken{handle: handle}
}

// HandleForBind retrieves the handle for validation against the statement's LOB session.
func HandleForBind(provider BindProvider) (LOBHandle, error) {
	token, err := provider.LocatorForBind()
	return token.handle, err
}
