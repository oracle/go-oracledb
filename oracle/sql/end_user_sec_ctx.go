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

package sql

import ojson "github.com/oracle/go-oracledb/v26/oracle/datatype/json"

// NamedEndUser identifies a locally managed end user by user name and optional
// context lookup key.
type NamedEndUser struct {
	// Username is the name of the locally managed end user created in the database.
	Username string
	// LookupKey is unique string provided by the application user. It enables different
	// sessions for the same local database user with the same data roles, and does not need
	//  to be tied to a single end user.
	LookupKey string
}

// EndUserSecurityContext supplies the identity, data roles, and end-user context
// attributes for a database operation. It represents an IAM-managed identity or
// a locally managed identity. A database-access token is required.
type EndUserSecurityContext struct {
	// DatabaseAccessToken authorizes the application to access Oracle Database.
	DatabaseAccessToken string
	// EndUserToken is the optional IAM-issued access token for the end user.
	EndUserToken string
	// NamedUser identifies a locally managed end user by user name.
	NamedUser NamedEndUser
	// DataRoles lists additional data roles to request.
	DataRoles []string
	// Attributes associates each schema.context_name END USER CONTEXT
	// with application-defined attribute values that conform to its JSON schema.
	Attributes map[string]ojson.JSONObject
}

// DeepDataSecurity configures the end-user security context for database operations.
type DeepDataSecurity interface {
	// SetEndUserSecurityContext sets the end-user security context.
	SetEndUserSecurityContext(context EndUserSecurityContext) error

	// ClearEndUserSecurityContext clears the end-user security context.
	ClearEndUserSecurityContext()
}
