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

package ttc

import (
	"container/list"
	"context"
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/ttc/converters"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// keyValueList Key-Value pair list. a list.List of *common.KeyValue
type keyValueList struct {
	*list.List
}

const (
	maxAuthKeyValueKeyLength   = 4096
	maxAuthKeyValueValueLength = 1024 * 10
)

func (kvl keyValueList) String() string {
	res := strings.Builder{}
	res.WriteString("(")
	for kv := kvl.Front(); kv != nil; kv = kv.Next() {
		res.WriteString(kv.Value.(*driverCommon.KeyValue).String())
		res.WriteString(";")
	}
	res.WriteString(")")
	return res.String()
}

func (kvl keyValueList) Equals(okvl *keyValueList) bool {
	if okvl == nil {
		return false
	}
	if kvl.Len() != okvl.Len() {
		return false
	}
	okv := okvl.Front()
	for e := kvl.Front(); e != nil; e = e.Next() {
		if !e.Value.(*driverCommon.KeyValue).Equals(okv.Value.(*driverCommon.KeyValue)) {
			return false
		}
		okv = okv.Next()
	}
	return true
}

func newKeyValueList() *keyValueList {
	return &keyValueList{List: list.New()}
}
func newPreallocatedKeyValueList(count int) *keyValueList {
	result := &keyValueList{List: list.New()}
	if count > 0 {
		for range count {
			result.PushFront(nil)
		}
	}
	return result
}

func validateAuthKeyValueLength(field string, length driverCommon.SB4, limit int) error {
	if length < 0 {
		common.Odl.Debug("invalid key/value length", "field", field, "length", length, "limit", limit)
		return common.NewOracleError(oracleErrors.FailUnmarshal, nil, "Key/Value")
	}
	if length > driverCommon.SB4(limit) {
		common.Odl.Debug("key/value length exceeds maximum", "field", field, "length", length, "limit", limit)
		return common.NewOracleError(oracleErrors.FailUnmarshal, nil, "Key/Value")
	}
	return nil
}

// MarshalTo marshals a list of key-value pairs.
//
// Parameters:
//   - engine: the marshaller
//
// Returns:
//   - An error if the marshaling operation fails.
func (keyValueList *keyValueList) MarshalTo(ctx context.Context, engine driverCommon.Marshaller) error {
	var size int
	for kv := keyValueList.Front(); kv != nil; kv = kv.Next() {
		size = len(kv.Value.(*driverCommon.KeyValue).Key)
		//marshal value size
		err := engine.MarshalUB4(ctx, driverCommon.UB4(size))
		if err != nil {
			return _wrapError(err, "marshal Key/Value")
		}
		if size > 0 {
			//marshal value
			err = engine.MarshalCLR(ctx, kv.Value.(*driverCommon.KeyValue).Key, 0, size)
			if err != nil {
				return _wrapError(err, "marshal Key/Value")
			}
		}

		size = len(kv.Value.(*driverCommon.KeyValue).Value)
		//marshal key size
		err = engine.MarshalUB4(ctx, driverCommon.UB4(size))
		if err != nil {
			return _wrapError(err, "marshal Key/Value")
		}
		if size > 0 {
			//marshal key
			err = engine.MarshalCLR(ctx, kv.Value.(*driverCommon.KeyValue).Value, 0, size)
			if err != nil {
				return _wrapError(err, "marshal Key/Value")
			}
		}

		err = engine.MarshalSB4(ctx, kv.Value.(*driverCommon.KeyValue).Flag)
		if err != nil {
			return _wrapError(err, "marshal Key/Value")
		}
	}
	return nil
}

// UnmarshalFrom unmarshals a keyValueList. Key-value pairs are decoded as
// follows for each key-value pair:
//   - the length of the kay is unmarshalled (SB4)
//   - if the length of the key is greater than zero, the key is unmarshalled
//   - the length of the value is unmarshalled (SB4)
//   - if the length of the value is greater than zero, the value is unmarshalled
//   - the flag is unmarshalled (SB4)
//
// Parameters:
//   - engine: the marshaller
//
// Returns:
//   - An error if the unmarshalling operation fails.
func (keyValueList *keyValueList) UnmarshalFrom(ctx context.Context, engine driverCommon.Marshaller) error {

	for e := keyValueList.Front(); e != nil; e = e.Next() {
		// Unmarshal key length
		lenKey, err := engine.UnmarshalSB4(ctx)
		if err != nil {
			return _wrapError(err, "unmarshal Key/Value")
		}
		if err = validateAuthKeyValueLength("key", lenKey, maxAuthKeyValueKeyLength); err != nil {
			return _wrapError(err, "unmarshal Key/Value")
		}
		newKv := driverCommon.KeyValue{}
		// Unmarshal key
		if lenKey > 0 {
			key := make([]byte, int(lenKey))
			length, err := engine.UnmarshalCLR(ctx, key, int(lenKey))
			if err != nil {
				return _wrapError(err, "unmarshal Key/Value")
			}
			newKv.Key = key[:length]
		}

		// Unmarshal value length
		lenVal, err := engine.UnmarshalSB4(ctx)
		if err != nil {
			return _wrapError(err, "unmarshal Key/Value")
		}
		if err = validateAuthKeyValueLength("value", lenVal, maxAuthKeyValueValueLength); err != nil {
			return _wrapError(err, "unmarshal Key/Value")
		}
		// Unmarshal value
		if lenVal > 0 {
			value := make([]byte, int(lenVal))
			length, err := engine.UnmarshalCLR(ctx, value, int(lenVal))
			if err != nil {
				return _wrapError(err, "unmarshal Key/Value")
			}
			newKv.Value = value[:length]
		}

		// Unmarshal flags
		flags, err := engine.UnmarshalSB4(ctx)
		if err != nil {
			return _wrapError(err, "unmarshal Key/Value")
		}
		newKv.Flag = flags
		e.Value = &newKv

	}

	return nil
}

type keywordValuePair struct {
	textValue   dynamicAllocatedArray
	binaryValue dynamicAllocatedArray
	keyword     driverCommon.UB2
}

const (
	maxKeywordValueArrayPairs       driverCommon.UB4 = 128 * 10
	maxKeywordValueArrayValueLength driverCommon.UB4 = 64 * 1024 * 10
)

type keywordValueArray []keywordValuePair

func newKeywordValueArray(pairCount driverCommon.UB4) (*keywordValueArray, error) {
	if pairCount > maxKeywordValueArrayPairs {
		common.Odl.Debug("keyword/value pair count exceeds maximum", "pairs", pairCount, "limit", maxKeywordValueArrayPairs)
		return nil, common.NewOracleError(oracleErrors.FailUnmarshal, nil, "keyword/value")
	}
	return new(make(keywordValueArray, pairCount)), nil
}

// MarshalTo Marshals a keyword value list
//  1. Marshals a dynamicAllocatedArray containing the text value
//  2. Marshals a dynamicAllocatedArray containing the binary value
//  3. Marshals the keyword (UB2)
func (keywordValueList keywordValueArray) MarshalTo(ctx context.Context, engine driverCommon.Marshaller) error {
	for i := 0; i < len(keywordValueList); i++ {
		err := keywordValueList[i].textValue.MarshalTo(ctx, engine)
		if err != nil {
			return _wrapError(err, "marshal keyword/value")
		}
		err = keywordValueList[i].binaryValue.MarshalTo(ctx, engine)
		if err != nil {
			return _wrapError(err, "marshal keyword/value")
		}
		err = engine.MarshalUB2(ctx, keywordValueList[i].keyword)
		if err != nil {
			return _wrapError(err, "marshal keyword/value")
		}
	}
	return nil
}

// UnmarshalFrom Unmarshals a keyword value list
//  1. Unmarshals a dynamicAllocatedArray containing the text value
//  2. Unmarshals a dynamicAllocatedArray containing the binary value
//  3. Unmarshals the keyword (UB2)
func (keywordValueList keywordValueArray) UnmarshalFrom(ctx context.Context, engine driverCommon.Marshaller) error {
	if driverCommon.UB4(len(keywordValueList)) > maxKeywordValueArrayPairs {
		common.Odl.Debug("keyword/value pair count exceeds maximum",
			"pairs", len(keywordValueList), "limit", maxKeywordValueArrayPairs)
		return common.NewOracleError(oracleErrors.FailUnmarshal, nil, "keyword/value")
	}
	for i := 0; i < len(keywordValueList); i++ {
		var textValue dynamicAllocatedArray
		err := textValue.UnmarshalFrom(ctx, engine)
		if err != nil {
			return _wrapError(err, "unmarshal keyword/value")
		}
		var binaryValue dynamicAllocatedArray
		err = binaryValue.UnmarshalFrom(ctx, engine)
		if err != nil {
			return _wrapError(err, "unmarshal keyword/value")
		}
		keyword, err := engine.UnmarshalUB2(ctx)
		if err != nil {
			return _wrapError(err, "unmarshal keyword/value")
		}
		keywordValueList[i].textValue = textValue
		keywordValueList[i].binaryValue = binaryValue
		keywordValueList[i].keyword = keyword
	}
	return nil
}

type dynamicAllocatedArray struct {
	value driverCommon.B1Array
}

// MarshalTo Marshals a dynamic allocated array
//  1. Marshals the length UB4
//  2. Marshals a CLR of that length
func (dalc *dynamicAllocatedArray) MarshalTo(ctx context.Context, engine driverCommon.Marshaller) error {
	length := len(dalc.value)
	err := engine.MarshalUB4(ctx, driverCommon.UB4(length))
	if err != nil {
		return _wrapError(err, "marshal value")
	}
	if length != 0 {
		err := engine.MarshalCLR(ctx, dalc.value, 0, length)
		if err != nil {
			return _wrapError(err, "marshal value")
		}
	}
	return nil
}

// UnmarshalFrom Unmarshals a dynamic allocated array
//  1. Unmarshals the maxLength UB4
//  2. Unmarshals a CLR usign the maxLength
func (dalc *dynamicAllocatedArray) UnmarshalFrom(ctx context.Context, engine driverCommon.Marshaller) error {
	var length, err = engine.UnmarshalUB4(ctx)
	if err != nil {
		return _wrapError(err, "unmarshal value")
	}
	if length > maxKeywordValueArrayValueLength {
		common.Odl.Debug("dynamic allocated array length exceeds maximum", "length", length, "limit", maxKeywordValueArrayValueLength)
		return common.NewOracleError(oracleErrors.FailUnmarshal, nil, "keyword/value")
	}
	if length > 0 {
		value := make(driverCommon.B1Array, length)
		length, err := engine.UnmarshalCLR(ctx, value, int(length))
		if err != nil {
			return _wrapError(err, "unmarshal value")
		}
		dalc.value = value[:length]
	}

	return nil
}

// getKeyValueFromKeyword translates a TTISPF OCSSYNC keyword/value pair into a session
// property key and a decoded value that can be placed into Properties.
//
// Returned tuple:
//   - key:   the session property name (empty string if the keyword is not handled)
//   - value: the decoded value (usually string), ready to be stored as a property value
//
// Any unhandled keyword returns ("", nil).
func getKeyValueFromKeyword(nlsKeys [64]string, keyword keywordValuePair) (string, any) {
	intValue := keyword.keyword
	binaryValue := keyword.binaryValue
	textValue := keyword.textValue

	if int(intValue) < len(nlsKeys) {
		key := nlsKeys[intValue]
		if key != "" && binaryValue.value != nil {
			return key, driverCommon.B1ArrayToString(binaryValue.value)
		} else if textValue.value != nil {
			return key, textValue
		}
	} else if intValue == al8kwTimezone {
		if len(binaryValue.value) >= 6 {
			v := binaryValue.value

			var regionName string
			// TODO: Reuse the interval decoder. Checking v[2] misses region IDs below 64,
			// and subtracting 64 instead of 181 gives the wrong fallback hour.
			// Use region name whenever known to avoid lossy transformation
			if v[2] > ldiRegIDFlag {
				regid := converters.DecodeRegionID(v[2], v[3])
				if name, ok := converters.GetZoneFromID(regid); ok {
					regionName = name
				}

				hour := v[4] - ldiRegIDSet
				minute := v[5] - ldiMaxTimeField

				var tz string
				if regionName != "" {
					tz = regionName
				} else {
					sign := ""
					if hour > 0 {
						sign = "+"
					}
					tz = fmt.Sprintf("GMT%s%d:%02d", sign, hour, minute)
				}
				return SessionTimeZone, tz
			}
			// No region id, compute GMT offset from hour/minute fields
			hour := v[4] - ldiMaxTimeField
			minute := v[5] - ldiMaxTimeField

			sign := ""
			if hour > 0 {
				sign = "+"
			}
			tz := fmt.Sprintf("GMT%s%d:%02d", sign, hour, minute)
			return SessionTimeZone, tz

		}
	} else if intValue == al8kwPdbElasticPoolLdr {
		// Interpret first 4 bytes as a big-endian int; any value > 0 => "TRUE"
		if len(binaryValue.value) >= 4 {
			n := int32(binary.BigEndian.Uint32(binaryValue.value[:4]))
			isElastic := "FALSE"
			if n > 0 {
				isElastic = "TRUE"
			}
			return al8kwPdbElasticPoolLdrStr, isElastic
		}
	} else if intValue == al8kwPdbAppRoot {
		// PDB App Root flag; first 4 bytes as big-endian int; >0 => TRUE
		if len(binaryValue.value) >= 4 {
			n := int32(binary.BigEndian.Uint32(binaryValue.value[:4]))
			isAppRoot := "FALSE"
			if n > 0 {
				isAppRoot = "TRUE"
			}
			return al8kwPdbAppRootStr, isAppRoot
		}
	} else if intValue == al8kwEnabledRoleNames {
		// Server wires enabled role names as text at OCSSYNC.
		// Use role names for failover restore.
		if len(textValue.value) > 0 {
			roleNames := strings.TrimSpace(driverCommon.B1ArrayToString(textValue.value))
			return al8kwEnabledRoleNamesStr, roleNames
		}
	} else if intValue == al8kwSessionlessGlobalTransactionID {
		// GTRID sync session property
		if binaryValue.value != nil {
			sessionlessGlobalTransactionIDSync, err := newSessionlessGlobalTransactionIDSync(binaryValue.value)
			if err == nil {
				return sessionlessGlobalTransactionIDProperty, sessionlessGlobalTransactionIDSync
			} else {
				common.Odl.Debug("An error occured while decoding GTRID sync property", "error", err)
			}
		}
	}

	return "", nil
}

// keywordValuePairWithName represents the TTI/TTC DTYKVE keyword/value pair with name.
type keywordValuePairWithName struct {
	// flag: UB4 flag
	flag driverCommon.UB4
	// key: DALC text key
	key dynamicAllocatedArray
	// textValue: DALC text value
	textValue dynamicAllocatedArray
	// binaryValue: DALC binary value
	binaryValue dynamicAllocatedArray
}

// newKeywordValuePairWithName creates a DTYKVE keyword/value pair with name.
// key, textValue, and binaryValue are converted to byte arrays. The caller is
// responsible for validating the DTYKVE field limits before calling this
// function.
func newKeywordValuePairWithName(
	key string,
	textValue string,
	binaryValue driverCommon.B1Array,
	flag driverCommon.UB4,
) *keywordValuePairWithName {

	return &keywordValuePairWithName{
		flag:        flag,
		key:         dynamicAllocatedArray{value: driverCommon.StringToB1Array(key)},
		textValue:   dynamicAllocatedArray{value: driverCommon.StringToB1Array(textValue)},
		binaryValue: dynamicAllocatedArray{value: append(driverCommon.B1Array(nil), binaryValue...)},
	}
}

// MarshalTo writes one DTYKVE record.
func (kve *keywordValuePairWithName) MarshalTo(ctx context.Context, engine driverCommon.Marshaller) error {
	if err := engine.MarshalUB4(ctx, kve.flag); err != nil {
		return _wrapError(err, "marshal DTYKVE")
	}
	if err := kve.key.MarshalTo(ctx, engine); err != nil {
		return _wrapError(err, "marshal DTYKVE")
	}
	if err := kve.textValue.MarshalTo(ctx, engine); err != nil {
		return _wrapError(err, "marshal DTYKVE")
	}
	if err := kve.binaryValue.MarshalTo(ctx, engine); err != nil {
		return _wrapError(err, "marshal DTYKVE")
	}
	return nil
}

const (
	al8kwSessionlessGlobalTransactionID    = 201
	sessionlessGlobalTransactionIDProperty = "SESSIONLESS_GTRID"
)

// sessionlessTxSyncReason identifies which side caused a sessionless
// transaction synchronization event.
type sessionlessTxSyncReason byte

const (
	// sessionlessGlobalTransactionIDSyncMode selects the set/unset mode bits.
	sessionlessGlobalTransactionIDSyncMode byte = 0xC0
	// sessionlessGlobalTransactionIDSyncSet marks the transaction as active.
	sessionlessGlobalTransactionIDSyncSet byte = 0x40
	// sessionlessGlobalTransactionIDSyncUnset marks the transaction as inactive.
	sessionlessGlobalTransactionIDSyncUnset byte = 0x80
	// sessionlessGlobalTransactionIDSyncReason masks the reason bits.
	sessionlessGlobalTransactionIDSyncReason byte = 0x3F
	// sessionlessGlobalTransactionIDSyncVersion is the supported payload version.
	sessionlessGlobalTransactionIDSyncVersion byte = 1

	// sessionlessSyncStartSuspendServer identifies a server-started or server-suspended transaction.
	sessionlessSyncStartSuspendServer sessionlessTxSyncReason = 1
	// sessionlessSyncStartSuspendClient identifies a client-started or client-suspended transaction.
	sessionlessSyncStartSuspendClient sessionlessTxSyncReason = 2
	// sessionlessSyncEnded identifies a transaction ended by commit or rollback.
	sessionlessSyncEnded sessionlessTxSyncReason = 3
)

// sessionlessGlobalTransactionIDSync is an immutable decoded view of the
// SESSIONLESS_GTRID session property returned by the server.
type sessionlessGlobalTransactionIDSync struct {
	raw                 driverCommon.B1Array // defensive copy of the complete server payload
	globalTransactionID []byte               // payload bytes preceding the flags and version
	flags               byte                 // transaction mode and synchronization reason
	version             byte                 // payload format version from the server
}

// newSessionlessGlobalTransactionIDSync splits the trailing flags and version
// bytes from a SESSIONLESS_GTRID payload and copies the payload into an
// immutable value object. It rejects payloads shorter than those two bytes,
// identifiers longer than the supported limit, and unsupported versions. It
// does not validate the flag value.
//
// Parameters:
//   - raw: SESSIONLESS_GTRID payload containing a global transaction ID, flags,
//     and version.
//
// Returns:
//   - SessionlessGlobalTransactionIDSync: Decoded synchronization value.
//   - error: Error if the payload is too short, the identifier exceeds the
//     supported limit, or the version is unsupported.
func newSessionlessGlobalTransactionIDSync(raw driverCommon.B1Array) (*sessionlessGlobalTransactionIDSync, error) {
	common.Odl.Finest("Decoding GTRID sync session property", "raw value", raw)
	if len(raw) < 2 {
		return nil, common.NewOracleError(oracleErrors.FailUnmarshal, nil, "GlobalTransactionID")
	}

	rawCopy := append(driverCommon.B1Array(nil), raw...)
	globalTransactionIDLength := len(rawCopy) - 2
	flags := rawCopy[globalTransactionIDLength]
	version := rawCopy[globalTransactionIDLength+1]

	if globalTransactionIDLength > maxSessionlessGlobalTransactionIDSize ||
		version != sessionlessGlobalTransactionIDSyncVersion {
		return nil, common.NewOracleError(oracleErrors.FailUnmarshal, nil, "GlobalTransactionID")
	}

	return &sessionlessGlobalTransactionIDSync{
		raw:                 rawCopy,
		globalTransactionID: append([]byte(nil), rawCopy[:globalTransactionIDLength]...),
		flags:               flags,
		version:             version,
	}, nil
}

// Raw returns the original immutable SESSIONLESS_GTRID payload bytes.
//
// Returns:
//   - driverCommon.B1Array: Copy of the original payload.
func (s *sessionlessGlobalTransactionIDSync) Raw() driverCommon.B1Array {
	return append(driverCommon.B1Array(nil), s.raw...)
}

// GlobalTransactionID returns the decoded global transaction ID carried by the
// session property.
//
// Returns:
//   - []byte: Copy of the decoded global transaction ID.
func (s *sessionlessGlobalTransactionIDSync) GlobalTransactionID() []byte {
	return append([]byte(nil), s.globalTransactionID...)
}

// Version returns the serialization version byte carried by the session property.
//
// Returns:
//   - byte: Serialization version.
func (s *sessionlessGlobalTransactionIDSync) Version() byte {
	return s.version
}

// Mode returns the high-bit mode portion of the sessionless sync flags.
//
// Returns:
//   - byte: Synchronization mode.
func (s *sessionlessGlobalTransactionIDSync) Mode() byte {
	return s.flags & sessionlessGlobalTransactionIDSyncMode
}

// Reason returns the low-bit reason portion of the sessionless sync flags.
//
// Returns:
//   - SessionlessTxSyncReason: Synchronization reason.
func (s *sessionlessGlobalTransactionIDSync) Reason() sessionlessTxSyncReason {
	return sessionlessTxSyncReason(s.flags & sessionlessGlobalTransactionIDSyncReason)
}

// isSet reports whether the server indicates a sessionless transaction is active.
//
// Returns:
//   - bool: True when the synchronization mode indicates an active transaction.
func (s *sessionlessGlobalTransactionIDSync) isSet() bool {
	return s.Mode() == sessionlessGlobalTransactionIDSyncSet
}

// isUnset reports whether the server indicates no sessionless transaction is active.
//
// Returns:
//   - bool: True when the synchronization mode indicates no active transaction.
func (s *sessionlessGlobalTransactionIDSync) isUnset() bool {
	return s.Mode() == sessionlessGlobalTransactionIDSyncUnset
}

// isStartSuspendServer indicates that the sessionless transaction start/suspend happened on the server.
//
// Returns:
//   - bool: True when the server caused the synchronization event.
func (s *sessionlessGlobalTransactionIDSync) isStartSuspendServer() bool {
	return s.Reason() == sessionlessSyncStartSuspendServer
}

// isStartSuspendClient indicates that the sessionless transaction start/suspend happened on the client.
//
// Returns:
//   - bool: True when the client caused the synchronization event.
func (s *sessionlessGlobalTransactionIDSync) isStartSuspendClient() bool {
	return s.Reason() == sessionlessSyncStartSuspendClient
}

// isEnded reports whether the synchronization reason indicates a completed
// commit or rollback.
func (s *sessionlessGlobalTransactionIDSync) isEnded() bool {
	return s.Reason() == sessionlessSyncEnded
}
