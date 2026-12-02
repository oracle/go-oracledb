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

package common

import (
	"time"

	internalCommon "github.com/oracle/go-oracledb/v26/internal/common"
)

const (
	downHostCacheTTL  = 10 * time.Minute
	downHostCacheSize = 1024
)

// sharedDownHostCache is process-wide. New iterators consult it so a failed
// connection can make later connection requests try healthier hosts first.
var sharedDownHostCache = internalCommon.NewSafeTTLCache[struct{}](
	downHostCacheSize,
	downHostCacheTTL,
)

// MarkDownHost records an unreachable address key. The cache only influences
// connection order; it never removes an address from the attempt list.
func MarkDownHost(key string) {
	sharedDownHostCache.Put(key, struct{}{})
}

// IsDownHost reports whether key is currently recorded as unreachable.
func IsDownHost(key string) bool {
	_, found := sharedDownHostCache.Get(key)
	return found
}

// RemoveDownHost clears a cached unreachable status for key.
func RemoveDownHost(key string) {
	sharedDownHostCache.Remove(key)
}
