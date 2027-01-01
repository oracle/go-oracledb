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

package oson

import (
	"time"

	oraCommon "github.com/oracle/go-oracledb/v26/internal/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/ttc/converters"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

// OSON TIMESTAMP WITH TIME ZONE offset biases.
const (
	_osonTimestampTZHourBias   = 20
	_osonTimestampTZMinuteBias = 60
)

// encodeTimestampTZ encodes an OSON TIMESTAMP WITH TIME ZONE value.
func encodeTimestampTZ(value time.Time) (common.B1Array, error) {
	_, offset := value.Zone()
	utc := value.UTC()
	payload, err := converters.EncodeTimestamp(utc)
	if err != nil {
		return nil, err
	}
	hour := offset / 3600
	minute := (offset - hour*3600) / 60
	payload = append(payload, byte(hour+_osonTimestampTZHourBias), byte(minute+_osonTimestampTZMinuteBias))
	return payload, nil
}

// decodeTimestampTZ decodes an OSON TIMESTAMP WITH TIME ZONE value.
func decodeTimestampTZ(payload common.B1Array) (time.Time, error) {
	// This OSON decoder only supports numeric offsets.
	// TODO: Verify how OSON stores the clock for region IDs before decoding them.
	if len(payload) == int(converters.MaxTimeStampLength) && converters.HasRegionID(payload[len(payload)-2]) {
		regionID := converters.DecodeRegionID(payload[len(payload)-2], payload[len(payload)-1])
		return time.Time{}, oraCommon.NewOracleError(oracleErrors.ConverterExpectedFormat, nil, "TIMESTAMP WITH TIME ZONE", "Decode", common.ReasonInvalidValue, regionID)
	}
	value, err := converters.DecodeTimestampWithTimeZone(payload)
	if err != nil {
		return time.Time{}, err
	}
	utc := time.Date(value.Year(), value.Month(), value.Day(), value.Hour(), value.Minute(), value.Second(), value.Nanosecond(), time.UTC)
	return utc.In(value.Location()), nil
}
