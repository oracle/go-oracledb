/*
** Copyright (c) 2026 Oracle and/or its affiliates.
** The Universal Permissive License (UPL), Version 1.0
 */

package ttc

import (
	"reflect"
	"testing"

	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
)

// TestBatchBindPayloadOrder keeps deferred payloads after ordinary binds.
func TestBatchBindPayloadOrder(t *testing.T) {
	row := []encodedBindValue{{}, {}, {metadata: bindValueMetadata{isOutOnly: true}}}
	oacs := []driverCommon.Marshallable{
		newTTIoac(DtyVCS, 5000),
		newTTIoac(DtyNum, 22),
		newTTIoac(DtyVCS, 5000),
	}
	got := batchBindPayloadOrder(row, oacs, dml, 4000)
	want := []int{1, 2, 0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bind order = %v, want %v", got, want)
	}
}
