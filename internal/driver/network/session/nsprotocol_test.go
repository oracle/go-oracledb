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

package session

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/network/naming"
	"github.com/oracle/go-oracledb/v26/internal/driver/network/transport"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

type mockNTAdapter struct {
	connected     bool
	disconnected  bool
	sentData      [][]byte
	receivedData  []byte
	recvPos       int
	connectErr    error
	sendErr       error
	receiveErr    error
	disconnectErr error
	sendCall      int
	errorOnSecond bool
	secondSendErr error
	receiveCalls  int
	lastAddress   transport.Address
}

// cancellationNTAdapter gives tests a deterministic blocked receive while
// allowing CancelOperation to write an Interrupt concurrently.
type cancellationNTAdapter struct {
	mockNTAdapter
	mu          sync.Mutex
	readStarted chan struct{}
	releaseRead chan struct{}
	blockFirst  bool
	startOnce   sync.Once
}

func (m *cancellationNTAdapter) Send(_ context.Context, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sentData = append(m.sentData, append([]byte(nil), data...))
	return nil
}

func (m *cancellationNTAdapter) Receive(_ context.Context, buf []byte, size int) (int, error) {
	if m.blockFirst {
		m.startOnce.Do(func() {
			close(m.readStarted)
			<-m.releaseRead
		})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.receiveCalls++
	remaining := len(m.receivedData) - m.recvPos
	if remaining <= 0 {
		return 0, io.EOF
	}
	toCopy := size
	if toCopy > len(buf) {
		toCopy = len(buf)
	}
	if toCopy > remaining {
		toCopy = remaining
	}
	copy(buf, m.receivedData[m.recvPos:m.recvPos+toCopy])
	m.recvPos += toCopy
	return toCopy, nil
}

func (m *cancellationNTAdapter) sentPackets() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	packets := make([][]byte, len(m.sentData))
	for i, packet := range m.sentData {
		packets[i] = append([]byte(nil), packet...)
	}
	return packets
}

func cancellationTestResetPacket() []byte {
	buf := make([]byte, NSPMKDAT+1)
	binary.BigEndian.PutUint16(buf, uint16(len(buf)))
	buf[4] = NSPTMK
	buf[NSPMKTYP] = NSPMKTD1
	buf[NSPMKDAT] = NIQRMARK
	return buf
}

func cancellationTestDataPacket(value byte) []byte {
	buf := make([]byte, NSPDADAT+1)
	binary.BigEndian.PutUint16(buf, uint16(len(buf)))
	buf[4] = NSPTDA
	buf[NSPDADAT] = value
	return buf
}

func newCancellationNetworkSession(adapter *cancellationNTAdapter) *networkSession {
	ns := newNetworkSession()
	ns.connected = true
	ns.sAtts = &sessionAtts{sdu: 8192}
	ns.ntAdapter = adapter
	ns.rcvBuf = make([]byte, ns.sAtts.sdu)
	ns.sndBuf = make([]byte, ns.sAtts.sdu)
	_ = ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
	ns.rcvDatapkt = &dataPacket{offset: NSPDADAT, len: NSPDADAT, buf: ns.rcvBuf}
	return ns
}

func assertCancellationPacketOrder(t *testing.T, packets [][]byte, resetCount int) {
	t.Helper()
	if len(packets) != 1+resetCount {
		t.Fatalf("sent %d packets, want Interrupt and %d Reset packet(s)", len(packets), resetCount)
	}
	for i := range packets {
		wantMarker := uint8(NIQRMARK)
		if i == 0 {
			wantMarker = NIQIMARK
		}
		if len(packets[i]) <= NSPMKDAT || packets[i][4] != NSPTMK || packets[i][NSPMKDAT] != wantMarker {
			t.Fatalf("packet %d = %v, want marker %d", i, packets[i], wantMarker)
		}
	}
}

func assertCancellationState(t *testing.T, ns *networkSession, want cancellationState) {
	t.Helper()
	ns.cancelMu.Lock()
	got := ns.cancelState
	ns.cancelMu.Unlock()
	if got != want {
		t.Fatalf("cancellation state = %d, want %d", got, want)
	}
}

func TestCancelDuringReadLeavesResetToMain(t *testing.T) {
	for _, extraReset := range []bool{false, true} {
		name := "single-server-reset"
		if extraReset {
			name = "additional-server-reset"
		}
		t.Run(name, func(t *testing.T) {
			adapter := &cancellationNTAdapter{
				readStarted: make(chan struct{}),
				releaseRead: make(chan struct{}),
				blockFirst:  true,
			}
			adapter.receivedData = append(adapter.receivedData, cancellationTestResetPacket()...)
			if extraReset {
				adapter.receivedData = append(adapter.receivedData, cancellationTestResetPacket()...)
			}
			adapter.receivedData = append(adapter.receivedData, cancellationTestDataPacket(2)...)
			ns := newCancellationNetworkSession(adapter)

			recvDone := make(chan error, 1)
			go func() {
				_, err := ns.recvPacket(context.Background())
				recvDone <- err
			}()

			select {
			case <-adapter.readStarted:
			case <-time.After(time.Second):
				t.Fatal("main goroutine did not enter network read")
			}
			if err := ns.CancelOperation(context.Background()); err != nil {
				t.Fatalf("CancelOperation returned error: %v", err)
			}
			assertCancellationState(t, ns, cancellationBreakSent)
			packets := adapter.sentPackets()
			if len(packets) != 1 || packets[0][NSPMKDAT] != NIQIMARK {
				t.Fatalf("cancellation goroutine sent %v, want only Interrupt", packets)
			}
			close(adapter.releaseRead)

			select {
			case err := <-recvDone:
				if err != nil {
					t.Fatalf("main receive returned error: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("main receive did not finish Interrupt/Reset")
			}
			resetCount := 1
			if extraReset {
				resetCount++
			}
			assertCancellationPacketOrder(t, adapter.sentPackets(), resetCount)
			assertCancellationState(t, ns, cancellationIdle)
		})
	}
}

func TestCancelOutsideReadIsHandledByMain(t *testing.T) {
	adapter := &cancellationNTAdapter{}
	adapter.receivedData = append(adapter.receivedData, cancellationTestResetPacket()...)
	adapter.receivedData = append(adapter.receivedData, cancellationTestDataPacket(2)...)
	ns := newCancellationNetworkSession(adapter)

	if err := ns.CancelOperation(context.Background()); err != nil {
		t.Fatalf("CancelOperation returned error: %v", err)
	}
	assertCancellationState(t, ns, cancellationBreakPending)
	if packets := adapter.sentPackets(); len(packets) != 0 {
		t.Fatalf("cancellation outside read sent %d packets, want none", len(packets))
	}
	if _, err := ns.recvPacket(context.Background()); err != nil {
		t.Fatalf("main receive returned error: %v", err)
	}
	assertCancellationPacketOrder(t, adapter.sentPackets(), 1)
	assertCancellationState(t, ns, cancellationIdle)
}

func TestCancellationPreservesDataThatReleasesRead(t *testing.T) {
	adapter := &cancellationNTAdapter{
		readStarted: make(chan struct{}),
		releaseRead: make(chan struct{}),
		blockFirst:  true,
	}
	adapter.receivedData = append(adapter.receivedData, cancellationTestDataPacket(0x5a)...)
	adapter.receivedData = append(adapter.receivedData, cancellationTestResetPacket()...)
	ns := newCancellationNetworkSession(adapter)

	recvDone := make(chan error, 1)
	go func() {
		_, err := ns.recvPacket(context.Background())
		recvDone <- err
	}()
	select {
	case <-adapter.readStarted:
	case <-time.After(time.Second):
		t.Fatal("main goroutine did not enter network read")
	}
	if err := ns.CancelOperation(context.Background()); err != nil {
		t.Fatalf("CancelOperation returned error: %v", err)
	}
	assertCancellationState(t, ns, cancellationBreakSent)
	close(adapter.releaseRead)
	select {
	case err := <-recvDone:
		if err != nil {
			t.Fatalf("main receive returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("main receive did not preserve TTC data through Reset")
	}
	value, err := ns.rcvDatapkt.ReadByte()
	if err != nil {
		t.Fatalf("read preserved TTC byte: %v", err)
	}
	if value != 0x5a {
		t.Fatalf("preserved TTC byte = %#x, want 0x5a", value)
	}
	assertCancellationPacketOrder(t, adapter.sentPackets(), 1)
	assertCancellationState(t, ns, cancellationIdle)
}

func TestCancelOutsideReadIsHandledBeforeSend(t *testing.T) {
	adapter := &cancellationNTAdapter{}
	adapter.receivedData = append(adapter.receivedData, cancellationTestResetPacket()...)
	adapter.receivedData = append(adapter.receivedData, cancellationTestDataPacket(0x6b)...)
	ns := newCancellationNetworkSession(adapter)

	if err := ns.CancelOperation(context.Background()); err != nil {
		t.Fatalf("CancelOperation returned error: %v", err)
	}
	assertCancellationState(t, ns, cancellationBreakPending)
	if err := ns.Send(context.Background(), []byte{0xff}, 0, 1); err != nil {
		t.Fatalf("main send failed while resolving cancellation: %v", err)
	}
	assertCancellationPacketOrder(t, adapter.sentPackets(), 1)
	assertCancellationState(t, ns, cancellationAwaitingTTC)

	if _, err := ns.recvPacket(context.Background()); err != nil {
		t.Fatalf("receive TTC data after send-side cancellation handling: %v", err)
	}
	value, err := ns.rcvDatapkt.ReadByte()
	if err != nil {
		t.Fatalf("read TTC byte: %v", err)
	}
	if value != 0x6b {
		t.Fatalf("TTC byte = %#x, want 0x6b", value)
	}
	if ns.IsInBreakReset() {
		t.Fatal("cancellation state remained set after TTC data")
	}
	assertCancellationState(t, ns, cancellationIdle)
}

func TestFailedReceiveLeavesDataPacketEmpty(t *testing.T) {
	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{sdu: 8192}
	mock := &mockNTAdapter{receiveErr: context.DeadlineExceeded}
	ns.ntAdapter = mock
	ns.rcvBuf = make([]byte, ns.sAtts.sdu)
	ns.rcvDatapkt = &dataPacket{offset: NSPDADAT, len: NSPDADAT, buf: ns.rcvBuf, bufLen: len(ns.rcvBuf)}

	if err := ns.PrepareReadBuffer(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PrepareReadBuffer error = %v, want context deadline exceeded", err)
	}
	if remaining := ns.rcvDatapkt.Remaining(); remaining != 0 {
		t.Fatalf("failed receive left %d stale bytes readable, want 0", remaining)
	}

	mock.receiveErr = nil
	mock.receivedData = cancellationTestDataPacket(0x4a)
	if err := ns.PrepareReadBuffer(context.Background()); err != nil {
		t.Fatalf("retry PrepareReadBuffer returned error: %v", err)
	}
	value, err := ns.rcvDatapkt.ReadByte()
	if err != nil || value != 0x4a {
		t.Fatalf("retried receive = %#x, %v; want 0x4a, nil", value, err)
	}
}

type timeoutTestError struct{}

func (timeoutTestError) Error() string   { return "timeout" }
func (timeoutTestError) Timeout() bool   { return true }
func (timeoutTestError) Temporary() bool { return true }

// TestHandleAcceptFastAuthentication verifies the advertised fast-authentication
// flag and leaves support disabled for servers without that flag or flag field.
func TestHandleAcceptFastAuthentication(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		version int
		flags   uint32
		want    bool
	}{
		{name: "318 ignores fast auth flag", version: 318, flags: TNS_ACCEPT_FLAG_FAST_AUTH},
		{name: "319 with fast auth flag", version: 319, flags: TNS_ACCEPT_FLAG_FAST_AUTH, want: true},
		{name: "319 without fast auth flag", version: 319, flags: TNS_ACCEPT_FLAG_HAS_END_OF_REQUEST},
		{name: "older protocol", version: TNS_VERSION_MIN_DATA_FLAGS - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNetworkSession()
			ns.sAtts = newSessionAtts("")
			ns.sAtts.version = tc.version
			packet := &acceptPacket{}
			if tc.version >= TNS_VERSION_MIN_DATA_FLAGS {
				packet.buf = make([]byte, NSPACFL2+4)
				binary.BigEndian.PutUint32(packet.buf[NSPACFL2:], tc.flags)
			}

			err := ns.handleAccept(context.Background(), packet)

			if err != nil {
				t.Fatalf("handleAccept failed: %v", err)
			}
			if got := ns.SupportsFastAuthentication(); got != tc.want {
				t.Fatalf("SupportsFastAuthentication() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestHandleAcceptRequiredANO(t *testing.T) {
	ns := newNetworkSession()
	ns.sAtts = newSessionAtts("")
	ns.sAtts.version = TNS_VERSION_MIN_DATA_FLAGS
	p := &acceptPacket{
		buf:   make([]byte, NSPACFL2+4),
		flag0: NSINAREQUIRED,
	}
	err := ns.handleAccept(context.Background(), p)
	if err == nil {
		t.Fatal("expected unsupported Native Network Encryption and Data Integrity error")
	}
	if got := err.(oracleErrors.SQLError).ErrorCode(); got != string(oracleErrors.UnsupportedFeature) {
		t.Fatalf("got error code %s, want %s", got, oracleErrors.UnsupportedFeature)
	}
}

type mockNTTCPS struct {
	mockNTAdapter
	renegotiated bool
	cleared      bool
}

func expectOracleErrorCode(t *testing.T, err error, want oracleErrors.ErrorCode) {
	t.Helper()
	sqlErr, ok := err.(oracleErrors.SQLError)
	if !ok {
		t.Fatalf("Expected Oracle error, got %T (%v)", err, err)
	}
	if sqlErr.ErrorCode() != string(want) {
		t.Errorf("Expected error code %s, got %s", want, sqlErr.ErrorCode())
	}
}

type stubNetConn struct {
	net.Conn
	remoteAddr net.Addr
}

func (s stubNetConn) RemoteAddr() net.Addr {
	return s.remoteAddr
}

type remoteAddrNTAdapter struct {
	mockNTAdapter
	remoteAddr net.Addr
}

func (m *remoteAddrNTAdapter) RemoteAddr() net.Addr {
	return m.remoteAddr
}

func (m *mockNTTCPS) TLSReneg() {
	m.renegotiated = true
}

func (m *mockNTTCPS) Clear() {
	m.cleared = true
}

// Connect simulates connecting to the given address
func (m *mockNTAdapter) Connect(ctx context.Context, address transport.Address) error {
	m.connected = true
	m.lastAddress = address
	return m.connectErr
}

// Disconnect simulates disconnecting from the server
func (m *mockNTAdapter) Disconnect() error {
	m.disconnected = true
	return m.disconnectErr
}

// Send simulates sending data over the network
func (m *mockNTAdapter) Send(ctx context.Context, data []byte) error {
	m.sendCall++
	if m.errorOnSecond && m.sendCall == 2 {
		return m.secondSendErr
	}
	m.sentData = append(m.sentData, data)
	return m.sendErr
}

// Receive simulates receiving data into the buffer
func (m *mockNTAdapter) Receive(ctx context.Context, buf []byte, size int) (int, error) {
	if m.receiveErr != nil {
		return 0, m.receiveErr
	}
	m.receiveCalls++
	remaining := len(m.receivedData) - m.recvPos
	if remaining <= 0 {
		return 0, io.EOF
	}
	toCopy := size
	if toCopy > len(buf) {
		toCopy = len(buf)
	}
	if toCopy > remaining {
		toCopy = remaining
	}
	copy(buf, m.receivedData[m.recvPos:m.recvPos+toCopy])
	m.recvPos += toCopy
	return toCopy, nil
}

// TestNewNetworkSession tests the creation of a new NetworkSession
func TestNewNetworkSession(t *testing.T) {
	t.Parallel()
	ns := newNetworkSession()
	if ns.connected {
		t.Errorf("New session should not be connected")
	}
	if ns.isBreak || ns.isReset || ns.breakPosted {
		t.Errorf("New session flags should be false")
	}
	if ns.sndDatapkt == nil || ns.rcvDatapkt == nil || ns.controlPkt == nil {
		t.Errorf("Packets should be initialized")
	}
	if ns.byteOrder != driverCommon.BIG_ENDIAN {
		t.Errorf("Default byte order should be BIG_ENDIAN")
	}
}

func TestGetRemoteEndpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		adapter     transport.NTAdapter
		wantAddress string
		wantPort    int
	}{
		{
			name:        "TCP",
			adapter:     &remoteAddrNTAdapter{remoteAddr: &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1521}},
			wantAddress: "192.0.2.10",
			wantPort:    1521,
		},
		{
			name:        "TCPS",
			adapter:     &remoteAddrNTAdapter{remoteAddr: &net.TCPAddr{IP: net.ParseIP("2001:db8::10"), Port: 2484}},
			wantAddress: "2001:db8::10",
			wantPort:    2484,
		},
		{
			name:        "UnknownAdapter",
			adapter:     &mockNTAdapter{},
			wantAddress: "",
			wantPort:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := newNetworkSession()
			ns.ntAdapter = tt.adapter

			if got := ns.GetRemoteAddress(); got != tt.wantAddress {
				t.Fatalf("GetRemoteAddress() = %q, want %q", got, tt.wantAddress)
			}
			if got := ns.GetRemotePort(); got != tt.wantPort {
				t.Fatalf("GetRemotePort() = %d, want %d", got, tt.wantPort)
			}
		})
	}
}

// TestTransportConnect tests the transportConnect function
func TestTransportConnect(t *testing.T) {
	t.Parallel()
	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, sdu: 8192}

	// Test TCP connection attempt (will fail without real server)
	address := transport.Address{
		Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 9999},
	}
	err := ns.transportConnect(context.Background(), address)
	if err == nil {
		t.Errorf("Expected connection error")
	}

	// Test TCPS
	address.Address.Protocol = driverCommon.ProtocolTCPS
	err = ns.transportConnect(context.Background(), address)
	if err == nil {
		t.Errorf("Expected connection error")
	}

	// Cover ntAdapter nil case for TCP
	ns.ntAdapter = nil
	address.Address.Protocol = driverCommon.ProtocolTCP
	err = ns.transportConnect(context.Background(), address)
	if err == nil {
		t.Errorf("Expected connection error for TCP")
	}

	// Cover ntAdapter nil case for TCPS
	ns.ntAdapter = nil
	address.Address.Protocol = driverCommon.ProtocolTCPS
	err = ns.transportConnect(context.Background(), address)
	if err == nil {
		t.Errorf("Expected connection error for TCPS")
	}
}

// TestIsDownHostError verifies that only transport failures that indicate an
// unreachable endpoint are cached, while DNS failures, connection refusals,
// and caller deadline expiry are excluded.
func TestIsDownHostError(t *testing.T) {
	t.Parallel()

	expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{
			name: "network unreachable",
			ctx:  context.Background(),
			err:  syscall.ENETUNREACH,
			want: true,
		},
		{
			name: "driver transport timeout",
			ctx:  context.Background(),
			err:  common.NewCtxTimeoutCauseError("TransportConnectTimeout", 1000, "test"),
			want: true,
		},
		{
			name: "network timeout",
			ctx:  context.Background(),
			err:  &net.OpError{Op: "dial", Err: timeoutTestError{}},
			want: true,
		},
		{
			name: "dns failure",
			ctx:  context.Background(),
			err:  &net.DNSError{Err: "no such host", Name: "missing.example.com"},
			want: false,
		},
		{
			name: "dns timeout",
			ctx:  context.Background(),
			err:  &net.OpError{Op: "dial", Err: &net.DNSError{Err: "i/o timeout", Name: "missing.example.com", IsTimeout: true}},
			want: false,
		},
		{
			name: "connection refused",
			ctx:  context.Background(),
			err:  &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED},
			want: false,
		},
		{
			name: "unrelated error",
			ctx:  context.Background(),
			err:  errors.New("authentication failed"),
			want: false,
		},
		{
			name: "caller deadline error",
			ctx:  context.Background(),
			err:  context.DeadlineExceeded,
			want: false,
		},
		{
			name: "caller deadline translated by transport",
			ctx:  expiredCtx,
			err:  common.NewOracleError(oracleErrors.CtxTimeout, nil, "CONNECT", "test", "test-id"),
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isDownHostError(test.ctx, test.err); got != test.want {
				t.Fatalf("isDownHostError(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}

// TestConnectToOption tests the ConnectToOption function
func TestConnectToOption(t *testing.T) {
	t.Parallel()
	newOption := func(protocol driverCommon.Protocol, description *naming.Description, connectString string) *naming.ConnectionOption {
		return naming.NewConnectionOption(
			naming.Address{
				Host:     "localhost",
				Port:     1521,
				Protocol: protocol,
			},
			description,
			naming.ConnectData{},
			nil,
			"",
			connectString,
		)
	}
	option := newOption(
		driverCommon.ProtocolTCP,
		&naming.Description{},
		"(DESCRIPTION=(ADDRESS=(PROTOCOL=tcp)(HOST=localhost)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=orcl)))",
	)

	// Test parse error
	option = newOption(driverCommon.ProtocolTCP, &naming.Description{}, "(DESCRIPTION")
	_, err := ConnectToOption(context.Background(), option, "")
	if err == nil {
		t.Errorf("Expected parse error")
	}
	option = newOption(
		driverCommon.ProtocolTCP,
		&naming.Description{},
		"(DESCRIPTION=(ADDRESS=(PROTOCOL=tcp)(HOST=localhost)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=orcl)))",
	)

	// Test connection attempt (will fail)
	_, err = ConnectToOption(context.Background(), option, "")
	if err == nil {
		t.Errorf("Expected connection error")
	}

	t.Run("Prepare Error", func(t *testing.T) {
		option = newOption(
			driverCommon.ProtocolTCPS,
			&naming.Description{Security: naming.Security{WalletLocation: "/nonexistent"}},
			"(DESCRIPTION=(ADDRESS=(PROTOCOL=tcp)(HOST=localhost)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=orcl)))",
		)
		_, err = ConnectToOption(context.Background(), option, "")
		if err == nil || !strings.Contains(err.Error(), "no such file or directory") {
			t.Errorf("Expected prepare error, got %v", err)
		}
	})
}

// TestCIDNode verifies that buildCIDNode assembles the Oracle Net CID node
// with sanitized PROGRAM, HOST, and USER values in the expected descriptor format.
func TestCIDNode(t *testing.T) {
	originalProgramName, originalHostName, originalUserName := common.ProgramName, common.HostName, common.UserName
	t.Cleanup(func() {
		common.ProgramName, common.HostName, common.UserName = originalProgramName, originalHostName, originalUserName
	})
	common.ProgramName = " program(name)=value "
	common.HostName = " host(name)=value "
	common.UserName = " user(name)=value "

	cid := buildCIDNode()
	if got, want := cid.ToString(), "(CID=(PROGRAM=program_name__value)(HOST=host_name__value)(USER=user_name__value))"; got != want {
		t.Fatalf("CID: got %s, want %s", got, want)
	}
}

// TestSanitizeCIDValue verifies trimming, empty-value handling, and replacement of
// characters that would affect Oracle Net descriptor structure.
func TestSanitizeCIDValue(t *testing.T) {
	for _, test := range []struct {
		value string
		want  string
	}{
		{value: "", want: "unknown"},
		{value: " \t ", want: "unknown"},
		{value: " (a=b) ", want: "_a_b_"},
	} {
		if got := sanitizeCIDValue(test.value); got != test.want {
			t.Errorf("sanitizeCIDValue(%q): got %q, want %q", test.value, got, test.want)
		}
	}
}

// TestConnectSubtests groups subtests for ConnectToOption
func TestConnectSubtests(t *testing.T) {
	t.Parallel()
	option := naming.NewConnectionOption(
		naming.Address{
			Host:     "localhost",
			Port:     1521,
			Protocol: driverCommon.ProtocolTCP,
		},
		&naming.Description{},
		naming.ConnectData{},
		nil,
		"",
		"(DESCRIPTION=(ADDRESS=(PROTOCOL=tcp)(HOST=localhost)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=orcl)))",
	)

	t.Run("Low TNS Version", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: 314, sdu: 8192} // low version
		acceptBuf := make([]byte, 50)
		binary.BigEndian.PutUint16(acceptBuf[0:2], 50) // packet len for !LargeSDU
		acceptBuf[4] = NSPTAC
		binary.BigEndian.PutUint16(acceptBuf[NSPACVSN:], TNS_VERSION_MINIMUM-1) // low version
		mock.receivedData = acceptBuf
		mock.recvPos = 0
		// Simulate connect flow
		err := ns.transportConnect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err != nil {
			t.Errorf("Unexpected transportConnect error: %v", err)
		}
		connectPkt := &connectPacket{}
		connectPkt.marshal([]byte(option.ConnectString), ns.sAtts, NO_HEADER_FLAGS)
		err = ns.sendConnect(context.Background(), connectPkt)
		if err != nil {
			t.Errorf("Unexpected sendConnect error: %v", err)
		}
		pkt, err := ns.recvPacket(context.Background())
		if err != nil {
			t.Errorf("Unexpected recvPacket error: %v", err)
		}
		if _, ok := pkt.(*acceptPacket); !ok {
			t.Errorf("Expected acceptPacket")
		}
		if ns.sAtts.version < TNS_VERSION_MINIMUM {
			err = fmt.Errorf("unsupported TNS version: %d (minimum required: %d)", ns.sAtts.version, TNS_VERSION_MINIMUM)
		}
		if err == nil || !strings.Contains(err.Error(), "unsupported TNS version") {
			t.Errorf("Expected low version error, got %v", err)
		}
		ns.Disconnect(context.Background(), 0)
	})

	t.Run("Redirect Packet from server without overflow", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		// mock redirect packet from server without overflow
		redirectData := []byte("(ADDRESS=(PROTOCOL=tcps)(HOST=redirecthost)(PORT=1522))")
		dataLen := len(redirectData)
		packetLen := 8 + 2 + dataLen
		fullPacket := make([]byte, packetLen)
		binary.BigEndian.PutUint16(fullPacket[0:2], uint16(packetLen))
		fullPacket[4] = NSPTRD // type 5
		fullPacket[5] = 0x00   // flags 0
		binary.BigEndian.PutUint16(fullPacket[8:10], uint16(dataLen))
		copy(fullPacket[10:], redirectData)
		mock.receivedData = fullPacket
		// mock accept packet after redirect
		acceptpacket := []byte{0x0, 0x3d, 0x0, 0x0, 0x2, 0x0, 0x0, 0x0, 0x1, 0x3f, 0x0, 0x1, 0x0, 0x0, 0x0, 0x0, 0x1, 0x0, 0x0, 0x0, 0x0, 0x3d, 0x49, 0xa, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x20, 0x0, 0x0, 0x20, 0x0, 0x0, 0x0, 0x1a, 0x0, 0x0, 0x0, 0x4a, 0xef, 0x45, 0x83, 0x1b, 0x21, 0xd6, 0xe5, 0xc2, 0x70, 0x13, 0xd3, 0xc8, 0x6f, 0x67, 0x80}
		mock.receivedData = append(mock.receivedData, acceptpacket...)
		mock.recvPos = 0
		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{
				Protocol:       driverCommon.ProtocolTCPS,
				Host:           "localhost",
				Port:           1521,
				HTTPSProxy:     "proxy.example.com",
				HTTPSProxyPort: 8080,
			},
			Hostname:       "originalhost",
			HTTPSProxy:     "proxy.example.com",
			HTTPSProxyPort: 8080,
		})
		if err != nil {
			t.Errorf("Unexpected redirect packet error without overflow: %v", err)
		}
		if mock.lastAddress.Hostname != "redirecthost" {
			t.Errorf("Expected redirected host to be used for DN match, got %q", mock.lastAddress.Hostname)
		}
		if mock.lastAddress.OriginHost != "originalhost" {
			t.Errorf("Expected original host to be preserved as fallback, got %q", mock.lastAddress.OriginHost)
		}
		if mock.lastAddress.HTTPSProxy != "proxy.example.com" || mock.lastAddress.HTTPSProxyPort != 8080 {
			t.Errorf("Expected proxy settings to be preserved, got %q:%d", mock.lastAddress.HTTPSProxy, mock.lastAddress.HTTPSProxyPort)
		}
		ns.Disconnect(context.Background(), 0)
	})
	t.Run("Redirect Packet from server with overflow", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		// mock redirect packet from server
		data := []byte{0x0, 0xa, 0x0, 0x0, 0x5, 0x2, 0x0, 0x0, 0x1, 0x61}
		// redirect packet overflow data
		overflowdata := []byte{0x1, 0x6b, 0x0, 0x0, 0x6, 0x0, 0x0, 0x0, 0x0, 0x40, 0x28, 0x41, 0x44, 0x44, 0x52, 0x45, 0x53, 0x53, 0x3d, 0x28, 0x50, 0x52, 0x4f, 0x54, 0x4f, 0x43, 0x4f, 0x4c, 0x3d, 0x74, 0x63, 0x70, 0x29, 0x28, 0x48, 0x4f, 0x53, 0x54, 0x3d, 0x70, 0x68, 0x6f, 0x65, 0x6e, 0x69, 0x78, 0x39, 0x38, 0x32, 0x36, 0x39, 0x2e, 0x64, 0x65, 0x76, 0x33, 0x73, 0x75, 0x62, 0x32, 0x70, 0x68, 0x78, 0x2e, 0x64, 0x61, 0x74, 0x61, 0x62, 0x61, 0x73, 0x65, 0x64, 0x65, 0x33, 0x70, 0x68, 0x78, 0x2e, 0x6f, 0x72, 0x61, 0x63, 0x6c, 0x65, 0x76, 0x63, 0x6e, 0x2e, 0x63, 0x6f, 0x6d, 0x29, 0x28, 0x50, 0x4f, 0x52, 0x54, 0x3d, 0x31, 0x35, 0x32, 0x30, 0x29, 0x29, 0x0, 0x28, 0x44, 0x45, 0x53, 0x43, 0x52, 0x49, 0x50, 0x54, 0x49, 0x4f, 0x4e, 0x3d, 0x28, 0x41, 0x44, 0x44, 0x52, 0x45, 0x53, 0x53, 0x3d, 0x28, 0x50, 0x52, 0x4f, 0x54, 0x4f, 0x43, 0x4f, 0x4c, 0x3d, 0x74, 0x63, 0x70, 0x29, 0x28, 0x48, 0x4f, 0x53, 0x54, 0x3d, 0x70, 0x68, 0x6f, 0x65, 0x6e, 0x69, 0x78, 0x39, 0x38, 0x32, 0x36, 0x39, 0x2e, 0x64, 0x65, 0x76, 0x33, 0x73, 0x75, 0x62, 0x32, 0x70, 0x68, 0x78, 0x2e, 0x64, 0x61, 0x74, 0x61, 0x62, 0x61, 0x73, 0x65, 0x64, 0x65, 0x33, 0x70, 0x68, 0x78, 0x2e, 0x6f, 0x72, 0x61, 0x63, 0x6c, 0x65, 0x76, 0x63, 0x6e, 0x2e, 0x63, 0x6f, 0x6d, 0x29, 0x28, 0x50, 0x4f, 0x52, 0x54, 0x3d, 0x31, 0x38, 0x32, 0x31, 0x29, 0x29, 0x28, 0x43, 0x4f, 0x4e, 0x4e, 0x45, 0x43, 0x54, 0x5f, 0x44, 0x41, 0x54, 0x41, 0x3d, 0x28, 0x53, 0x45, 0x52, 0x56, 0x49, 0x43, 0x45, 0x5f, 0x4e, 0x41, 0x4d, 0x45, 0x3d, 0x63, 0x64, 0x62, 0x31, 0x5f, 0x70, 0x64, 0x62, 0x31, 0x2e, 0x72, 0x65, 0x67, 0x72, 0x65, 0x73, 0x73, 0x2e, 0x72, 0x64, 0x62, 0x6d, 0x73, 0x2e, 0x64, 0x65, 0x76, 0x2e, 0x75, 0x73, 0x2e, 0x6f, 0x72, 0x61, 0x63, 0x6c, 0x65, 0x2e, 0x63, 0x6f, 0x6d, 0x29, 0x28, 0x43, 0x4f, 0x4e, 0x4e, 0x45, 0x43, 0x54, 0x49, 0x4f, 0x4e, 0x5f, 0x49, 0x44, 0x3d, 0x58, 0x75, 0x48, 0x59, 0x48, 0x2b, 0x55, 0x6e, 0x6e, 0x4a, 0x45, 0x32, 0x44, 0x36, 0x46, 0x7a, 0x74, 0x30, 0x49, 0x54, 0x6f, 0x51, 0x3d, 0x3d, 0x29, 0x28, 0x53, 0x45, 0x52, 0x56, 0x45, 0x52, 0x3d, 0x64, 0x65, 0x64, 0x69, 0x63, 0x61, 0x74, 0x65, 0x64, 0x29, 0x28, 0x49, 0x4e, 0x53, 0x54, 0x41, 0x4e, 0x43, 0x45, 0x5f, 0x4e, 0x41, 0x4d, 0x45, 0x3d, 0x32, 0x33, 0x63, 0x29, 0x29, 0x29}
		mock.receivedData = append(data, overflowdata...)
		// mock accept packet after a redirect
		acceptpacket := []byte{0x0, 0x3d, 0x0, 0x0, 0x2, 0x0, 0x0, 0x0, 0x1, 0x3f, 0x0, 0x1, 0x0, 0x0, 0x0, 0x0, 0x1, 0x0, 0x0, 0x0, 0x0, 0x3d, 0x49, 0xa, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x0, 0x20, 0x0, 0x0, 0x20, 0x0, 0x0, 0x0, 0x1a, 0x0, 0x0, 0x0, 0x4a, 0xef, 0x45, 0x83, 0x1b, 0x21, 0xd6, 0xe5, 0xc2, 0x70, 0x13, 0xd3, 0xc8, 0x6f, 0x67, 0x80}
		mock.receivedData = append(mock.receivedData, acceptpacket...)
		mock.recvPos = 0
		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err != nil {
			t.Errorf("Unexpected redirect packet error: %v", err)
		}
		ns.Disconnect(context.Background(), 0)
	})
	t.Run("Redirect Packet exceeds maximum redirect count", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=redirect_probe)))")
		ns.redirectCount = maxRedirectCount

		redirectData := []byte("(ADDRESS=(PROTOCOL=tcp)(HOST=redirecthost)(PORT=1522))")
		dataLen := len(redirectData)
		packetLen := 8 + 2 + dataLen
		fullPacket := make([]byte, packetLen)
		binary.BigEndian.PutUint16(fullPacket[0:2], uint16(packetLen))
		fullPacket[4] = NSPTRD
		fullPacket[5] = 0x00
		binary.BigEndian.PutUint16(fullPacket[8:10], uint16(dataLen))
		copy(fullPacket[10:], redirectData)
		mock.receivedData = fullPacket
		mock.recvPos = 0

		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		expectOracleErrorCode(t, err, oracleErrors.NetworkRetryLimitExceeded)
	})
	t.Run("Refuse Packet from server", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=freepdb1)))")
		// mock refuse packet buf from the server
		mock.receivedData = []byte{0x0, 0x5f, 0x0, 0x0, 0x4, 0x0, 0x0, 0x0, 0x22, 0x0, 0x0, 0x53, 0x28, 0x44, 0x45, 0x53, 0x43, 0x52, 0x49, 0x50, 0x54, 0x49, 0x4f, 0x4e, 0x3d, 0x28, 0x54, 0x4d, 0x50, 0x3d, 0x29, 0x28, 0x56, 0x53, 0x4e, 0x4e, 0x55, 0x4d, 0x3d, 0x30, 0x29, 0x28, 0x45, 0x52, 0x52, 0x3d, 0x31, 0x32, 0x35, 0x31, 0x34, 0x29, 0x28, 0x45, 0x52, 0x52, 0x4f, 0x52, 0x5f, 0x53, 0x54, 0x41, 0x43, 0x4b, 0x3d, 0x28, 0x45, 0x52, 0x52, 0x4f, 0x52, 0x3d, 0x28, 0x43, 0x4f, 0x44, 0x45, 0x3d, 0x31, 0x32, 0x35, 0x31, 0x34, 0x29, 0x28, 0x45, 0x4d, 0x46, 0x49, 0x3d, 0x34, 0x29, 0x29, 0x29, 0x29}
		mock.recvPos = 0
		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		expectOracleErrorCode(t, err, oracleErrors.InvalidServiceName)
		ns.Disconnect(context.Background(), 0)
	})
	t.Run("Refuse Packet from server with overflow", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=freepdb1)))")
		refuseHdr := []byte{0x00, 0x0c, 0x00, 0x00, 0x04, 0x02, 0x00, 0x00, 0x22, 0x00, 0x00, 0x00}
		overflowPkt := []byte{0x00, 0x5d, 0x00, 0x00, 0x06, 0x00, 0x00, 0x00, 0x00, 0x00, 0x28, 0x44, 0x45, 0x53, 0x43, 0x52, 0x49, 0x50, 0x54, 0x49, 0x4f, 0x4e, 0x3d, 0x28, 0x54, 0x4d, 0x50, 0x3d, 0x29, 0x28, 0x56, 0x53, 0x4e, 0x4e, 0x55, 0x4d, 0x3d, 0x30, 0x29, 0x28, 0x45, 0x52, 0x52, 0x3d, 0x31, 0x32, 0x35, 0x31, 0x34, 0x29, 0x28, 0x45, 0x52, 0x52, 0x4f, 0x52, 0x5f, 0x53, 0x54, 0x41, 0x43, 0x4b, 0x3d, 0x28, 0x45, 0x52, 0x52, 0x4f, 0x52, 0x3d, 0x28, 0x43, 0x4f, 0x44, 0x45, 0x3d, 0x31, 0x32, 0x35, 0x31, 0x34, 0x29, 0x28, 0x45, 0x4d, 0x46, 0x49, 0x3d, 0x34, 0x29, 0x29, 0x29, 0x29}
		mock.receivedData = append(refuseHdr, overflowPkt...)
		mock.recvPos = 0
		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		expectOracleErrorCode(t, err, oracleErrors.InvalidServiceName)
		ns.Disconnect(context.Background(), 0)
	})
	t.Run("Resend Packet", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		resendBuf := make([]byte, 10)
		binary.BigEndian.PutUint16(resendBuf[0:2], 10)
		resendBuf[4] = NSPTRS
		mock.receivedData = resendBuf
		mock.recvPos = 0
		// Simulate connect flow
		err := ns.transportConnect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err != nil {
			t.Errorf("Unexpected transportConnect error: %v", err)
		}
		connectPkt := &connectPacket{}
		connectPkt.marshal([]byte(option.ConnectString), ns.sAtts, NO_HEADER_FLAGS)
		err = ns.sendConnect(context.Background(), connectPkt)
		if err != nil {
			t.Errorf("Unexpected sendConnect error: %v", err)
		}
		pkt, err := ns.recvPacket(context.Background())
		if err != nil {
			t.Errorf("Unexpected recvPacket error: %v", err)
		}
		if p, ok := pkt.(*resendPacket); ok {
			if p.hdr.flags&NSPFSRN != 0 {
				// Simulate TLS reneg if needed
			}
			err = ns.sendConnect(context.Background(), connectPkt)
			if err != nil {
				t.Errorf("Unexpected resend error: %v", err)
			}
		}
		mock.receiveErr = fmt.Errorf("recv error after resend")
		_, err = ns.recvPacket(context.Background()) // simulate next recv failing
		if err == nil {
			t.Errorf("Expected connection error for resend loop")
		}
		ns.Disconnect(context.Background(), 0)
	})

	t.Run("Unexpected Packet", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		unknownBuf := make([]byte, 10)
		binary.BigEndian.PutUint16(unknownBuf[0:2], 10)
		unknownBuf[4] = 99 // unknown type
		mock.receivedData = unknownBuf
		mock.recvPos = 0
		// Simulate connect flow
		err := ns.transportConnect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err != nil {
			t.Errorf("Unexpected transportConnect error: %v", err)
		}
		connectPkt := &connectPacket{}
		connectPkt.marshal([]byte(option.ConnectString), ns.sAtts, NO_HEADER_FLAGS)
		err = ns.sendConnect(context.Background(), connectPkt)
		if err != nil {
			t.Errorf("Unexpected sendConnect error: %v", err)
		}
		pkt, err := ns.recvPacket(context.Background())
		expectOracleErrorCode(t, err, oracleErrors.InvalidNetworkValue)
		_ = pkt // to avoid unused
		ns.Disconnect(context.Background(), 0)
	})

	t.Run("Recv Error in Loop", func(t *testing.T) {
		mock := &mockNTAdapter{receiveErr: fmt.Errorf("recv error")}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		// Simulate connect flow
		err := ns.transportConnect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err != nil {
			t.Errorf("Unexpected transportConnect error: %v", err)
		}
		connectPkt := &connectPacket{}
		connectPkt.marshal([]byte(option.ConnectString), ns.sAtts, NO_HEADER_FLAGS)
		err = ns.sendConnect(context.Background(), connectPkt)
		if err != nil {
			t.Errorf("Unexpected sendConnect error: %v", err)
		}
		_, err = ns.recvPacket(context.Background())
		if err == nil || err.Error() != "recv error" {
			t.Errorf("Expected recv error, got %v", err)
		}
		ns.Disconnect(context.Background(), 0)
	})

	t.Run("SendConnect Error", func(t *testing.T) {
		mock := &mockNTAdapter{sendErr: fmt.Errorf("send error")}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		// Simulate connect flow
		err := ns.transportConnect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err != nil {
			t.Errorf("Unexpected transportConnect error: %v", err)
		}
		connectPkt := &connectPacket{}
		connectPkt.marshal([]byte(option.ConnectString), ns.sAtts, NO_HEADER_FLAGS)
		err = ns.sendConnect(context.Background(), connectPkt)
		if err == nil || !strings.Contains(err.Error(), "send error") {
			t.Errorf("Expected send connect error, got %v", err)
		}
		ns.Disconnect(context.Background(), 0)
	})
	t.Run("HandleAccept Error in Connect", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")

		ns.sndBuf = make([]byte, ns.sAtts.sdu)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.rcvBuf = make([]byte, ns.sAtts.sdu)
		ns.rcvDatapkt = &dataPacket{}
		ns.rcvDatapkt.marshal(ns.rcvBuf, ns.sAtts, 0)

		acceptBuf := make([]byte, 50)
		binary.BigEndian.PutUint16(acceptBuf[0:2], 50)
		acceptBuf[4] = NSPTAC
		binary.BigEndian.PutUint16(acceptBuf[NSPACVSN:], TNS_VERSION_MINIMUM-1) // low version to cause error
		mock.receivedData = acceptBuf
		mock.recvPos = 0
		mock.disconnectErr = nil

		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		expectOracleErrorCode(t, err, oracleErrors.InvalidNetworkContextExpectedValue)
	})

	t.Run("HandleRefuse Error in Connect", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")

		ns.sndBuf = make([]byte, ns.sAtts.sdu)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.rcvBuf = make([]byte, ns.sAtts.sdu)
		ns.rcvDatapkt = &dataPacket{}
		ns.rcvDatapkt.marshal(ns.rcvBuf, ns.sAtts, 0)

		refuseBuf := []byte{0x0, 0x5f, 0x0, 0x0, 0x4, 0x0, 0x0, 0x0, 0x22, 0x0, 0x0, 0x53, 0x28, 0x44, 0x45, 0x53, 0x43, 0x52, 0x49, 0x50, 0x54, 0x49, 0x4f, 0x4e, 0x3d, 0x28, 0x54, 0x4d, 0x50, 0x3d, 0x29, 0x28, 0x56, 0x53, 0x4e, 0x4e, 0x55, 0x4d, 0x3d, 0x30, 0x29, 0x28, 0x45, 0x52, 0x52, 0x3d, 0x31, 0x32, 0x35, 0x31, 0x34, 0x29, 0x28, 0x45, 0x52, 0x52, 0x4f, 0x52, 0x5f, 0x53, 0x54, 0x41, 0x43, 0x4b, 0x3d, 0x28, 0x45, 0x52, 0x52, 0x4f, 0x52, 0x3d, 0x28, 0x43, 0x4f, 0x44, 0x45, 0x3d, 0x31, 0x32, 0x35, 0x31, 0x34, 0x29, 0x28, 0x45, 0x4d, 0x46, 0x49, 0x3d, 0x34, 0x29, 0x29, 0x29, 0x29}
		mock.receivedData = refuseBuf
		mock.recvPos = 0
		mock.disconnectErr = nil

		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		expectOracleErrorCode(t, err, oracleErrors.InvalidServiceName)
	})

	t.Run("HandleRedirect Error in Connect", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")

		ns.sndBuf = make([]byte, ns.sAtts.sdu)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.rcvBuf = make([]byte, ns.sAtts.sdu)
		ns.rcvDatapkt = &dataPacket{}
		ns.rcvDatapkt.marshal(ns.rcvBuf, ns.sAtts, 0)

		redirectBuf := make([]byte, 10)
		binary.BigEndian.PutUint16(redirectBuf[0:2], 10)
		redirectBuf[4] = NSPTRD
		mock.receivedData = redirectBuf // no overflow packet follows, so redirect overflow read fails
		mock.recvPos = 0
		mock.disconnectErr = nil

		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err == nil || !strings.Contains(err.Error(), "EOF") {
			t.Errorf("Expected handleRedirect error, got %v", err)
		}
	})

	t.Run("HandleResend Error in Connect", func(t *testing.T) {
		mock := &mockNTAdapter{sendErr: fmt.Errorf("send error")}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")

		ns.sndBuf = make([]byte, ns.sAtts.sdu)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.rcvBuf = make([]byte, ns.sAtts.sdu)
		ns.rcvDatapkt = &dataPacket{}
		ns.rcvDatapkt.marshal(ns.rcvBuf, ns.sAtts, 0)

		resendBuf := make([]byte, 10)
		binary.BigEndian.PutUint16(resendBuf[0:2], 10)
		resendBuf[4] = NSPTRS
		mock.receivedData = resendBuf
		mock.recvPos = 0
		mock.disconnectErr = nil

		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		if err == nil || !strings.Contains(err.Error(), "send error") {
			t.Errorf("Expected handleResend error, got %v", err)
		}
	})
	t.Run("Resend Packet exceeds maximum resend count", func(t *testing.T) {
		mock := &mockNTAdapter{}
		ns := newNetworkSession()
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{}, version: TNS_VERSION_MINIMUM, sdu: 8192}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")

		resendBuf := make([]byte, 8)
		binary.BigEndian.PutUint16(resendBuf[0:2], 8)
		resendBuf[4] = NSPTRS
		for range maxResendCount + 1 {
			mock.receivedData = append(mock.receivedData, resendBuf...)
		}
		mock.recvPos = 0

		err := ns.connect(context.Background(), transport.Address{
			Address: naming.Address{Protocol: driverCommon.ProtocolTCP, Host: "localhost", Port: 1521},
		})
		expectOracleErrorCode(t, err, oracleErrors.NetworkRetryLimitExceeded)
		if ns.resendCount != maxResendCount+1 {
			t.Errorf("Expected resend count %d, got %d", maxResendCount+1, ns.resendCount)
		}
	})
}

// TestSend tests the Send method
func TestSend(t *testing.T) {
	t.Parallel()
	ns := newNetworkSession()
	ns.connected = true
	mock := &mockNTAdapter{}
	ns.ntAdapter = mock
	ns.sAtts = &sessionAtts{sdu: 20, largeSDU: false}
	ns.sndBuf = make([]byte, 20)
	ns.sndDatapkt = &dataPacket{hdr: &header{}}
	ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)

	userBuf := []byte("testdata that is longer than SDU to test multiple packets")
	err := ns.Send(context.Background(), userBuf, 0, len(userBuf))
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(mock.sentData) == 0 {
		t.Errorf("Expected sends")
	}

	// Test zero length
	ns.connected = true
	err = ns.Send(context.Background(), userBuf, 0, 0)
	if err != nil {
		t.Errorf("Unexpected error for zero length")
	}

	// Test negative length
	err = ns.Send(context.Background(), userBuf, 0, -1)
	if err != nil {
		t.Errorf("Unexpected error for negative length")
	}

	// Test break
	ns.isBreak = true
	err = ns.Send(context.Background(), userBuf, 0, len(userBuf))
	if err != nil {
		t.Errorf("Unexpected error for break")
	}

	// Test send error in loop
	ns.isBreak = false
	mock.sendErr = fmt.Errorf("send error")
	err = ns.Send(context.Background(), userBuf, 0, len(userBuf))
	if err == nil || !strings.Contains(err.Error(), "send error") {
		t.Errorf("Expected send error in loop, got %v", err)
	}

	// Test with offset > BufLen
	ns.sndDatapkt.offset = ns.sndDatapkt.bufLen + 1
	err = ns.Send(context.Background(), userBuf, 0, len(userBuf))
	if err == nil || !strings.Contains(err.Error(), "send error") { // assuming sendErr still set
		t.Errorf("Expected error with offset > BufLen")
	}
}

// TestReset tests the Reset function
func TestReset(t *testing.T) {
	t.Parallel()
	setup := func() (*networkSession, *mockNTAdapter) {
		ns := newNetworkSession()
		ns.connected = true
		mock := &mockNTAdapter{}
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{largeSDU: false, sdu: 8192}
		ns.rcvBuf = make([]byte, ns.sAtts.sdu)
		ns.sndBuf = make([]byte, ns.sAtts.sdu)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.rcvDatapkt = &dataPacket{offset: NSPDADAT, len: NSPDADAT}
		ns.breakPosted = true
		return ns, mock
	}

	t.Run("Basic", func(t *testing.T) {
		ns, mock := setup()
		markerBuf := make([]byte, 11)
		binary.BigEndian.PutUint16(markerBuf[0:2], 11)
		markerBuf[4] = NSPTMK
		markerBuf[8] = NSPMKTD1
		markerBuf[10] = NIQRMARK
		mock.receivedData = markerBuf
		mock.recvPos = 0

		err := ns.Reset(context.Background())
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if ns.isBreak || ns.isReset || ns.breakPosted {
			t.Errorf("Flags not reset")
		}
		if ns.sndDatapkt.offset != NSPDADAT || ns.rcvDatapkt.offset != NSPDADAT || ns.rcvDatapkt.len != NSPDADAT {
			t.Errorf("Packets not reset")
		}
	})

	t.Run("SendError", func(t *testing.T) {
		ns, mock := setup()
		mock.sendErr = fmt.Errorf("send error")
		err := ns.Reset(context.Background())
		if err == nil || !strings.Contains(err.Error(), "send error") {
			t.Errorf("Expected send error, got %v", err)
		}
	})

	t.Run("RecvError", func(t *testing.T) {
		ns, mock := setup()
		mock.receiveErr = fmt.Errorf("recv error")
		err := ns.Reset(context.Background())
		if err == nil || err.Error() != "recv error" {
			t.Errorf("Expected recv error, got %v", err)
		}
	})

	t.Run("NoBreakPosted", func(t *testing.T) {
		ns, mock := setup()
		ns.breakPosted = false
		markerBuf := make([]byte, 11)
		binary.BigEndian.PutUint16(markerBuf[0:2], 11)
		markerBuf[4] = NSPTMK
		markerBuf[8] = NSPMKTD1
		markerBuf[10] = NIQRMARK
		mock.receivedData = markerBuf
		mock.recvPos = 0
		err := ns.Reset(context.Background())
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
	})

	t.Run("SendErrorNoBreak", func(t *testing.T) {
		ns, mock := setup()
		ns.breakPosted = false
		mock.sendErr = fmt.Errorf("send error")
		err := ns.Reset(context.Background())
		if err == nil || !strings.Contains(err.Error(), "send error") {
			t.Errorf("Expected send error, got %v", err)
		}
	})

	t.Run("BreakMarker", func(t *testing.T) {
		ns, mock := setup()
		markerBuf1 := make([]byte, 11)
		binary.BigEndian.PutUint16(markerBuf1[0:2], 11)
		markerBuf1[4] = NSPTMK
		markerBuf1[8] = NSPMKTD1
		markerBuf1[10] = NIQBMARK // Break marker
		markerBuf2 := make([]byte, 11)
		binary.BigEndian.PutUint16(markerBuf2[0:2], 11)
		markerBuf2[4] = NSPTMK
		markerBuf2[8] = NSPMKTD1
		markerBuf2[10] = NIQRMARK // Reset marker
		hdrBuf := make([]byte, 11)
		binary.BigEndian.PutUint16(hdrBuf[0:2], 11)
		hdrBuf[4] = NSPTDA
		mock.receivedData = append(markerBuf1, markerBuf2...)
		mock.receivedData = append(mock.receivedData, hdrBuf...)
		mock.recvPos = 0
		// Receiving a break packet will trigger reset
		_, err := ns.recvPacket(context.Background())
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
	})

	t.Run("MarkerD0", func(t *testing.T) {
		ns, mock := setup()
		markerBuf := make([]byte, 11)
		binary.BigEndian.PutUint16(markerBuf[0:2], 11)
		markerBuf[4] = NSPTMK
		markerBuf[8] = NSPMKTD0
		mock.receivedData = markerBuf
		mock.recvPos = 0
		err := ns.Reset(context.Background())
		if err == nil {
			t.Errorf("Expected loop until reset")
		}
	})

	t.Run("RepeatedBreakMarkersIgnoredDuringReset", func(t *testing.T) {
		ns, mock := setup()
		ns.breakPosted = false

		breakMarker := make([]byte, 11)
		binary.BigEndian.PutUint16(breakMarker[0:2], 11)
		breakMarker[4] = NSPTMK
		breakMarker[8] = NSPMKTD1
		breakMarker[10] = NIQBMARK

		resetMarker := make([]byte, 11)
		binary.BigEndian.PutUint16(resetMarker[0:2], 11)
		resetMarker[4] = NSPTMK
		resetMarker[8] = NSPMKTD1
		resetMarker[10] = NIQRMARK

		for range 3 {
			mock.receivedData = append(mock.receivedData, breakMarker...)
		}
		mock.receivedData = append(mock.receivedData, resetMarker...)
		mock.recvPos = 0

		err := ns.Reset(context.Background())
		if err != nil {
			t.Errorf("Unexpected reset error: %v", err)
		}
		if mock.sendCall != 1 {
			t.Errorf("Expected repeated break markers to be ignored during reset, sent %d reset packets", mock.sendCall)
		}
	})
}

// TestDisconnect tests the Disconnect function
func TestDisconnect(t *testing.T) {
	t.Parallel()
	t.Run("Normal", func(t *testing.T) {
		ns := newNetworkSession()
		ns.connected = true
		mock := &mockNTAdapter{}
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{largeSDU: false}
		ns.sndBuf = make([]byte, 100)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.sndDatapkt.offset = 10
		err := ns.Disconnect(context.Background(), 0)
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if ns.connected {
			t.Errorf("Still connected after Disconnect")
		}
		if !mock.disconnected {
			t.Errorf("Disconnect not called")
		}
	})

	t.Run("Immediate", func(t *testing.T) {
		ns := newNetworkSession()
		ns.connected = true
		mock := &mockNTAdapter{}
		ns.ntAdapter = mock
		err := ns.Disconnect(context.Background(), driverCommon.NSFIMM)
		if err != nil {
			t.Errorf("Unexpected error for immediate disconnect")
		}
		if ns.connected {
			t.Errorf("Still connected after immediate Disconnect")
		}
		if !mock.disconnected {
			t.Errorf("Disconnect not called for immediate")
		}
	})

	t.Run("NotConnected", func(t *testing.T) {
		ns := newNetworkSession()
		err := ns.Disconnect(context.Background(), 0)
		if err != nil {
			t.Errorf("Unexpected error when not connected: %v", err)
		}
		if ns.connected {
			t.Errorf("connected flag should remain false")
		}
	})

	t.Run("NotConnectedWithAdapterCleansAndDisconnects", func(t *testing.T) {
		ns := newNetworkSession()
		mock := &mockNTTCPS{}
		ns.ntAdapter = mock

		err := ns.Disconnect(context.Background(), 0)
		if err != nil {
			t.Errorf("Unexpected error when not connected with adapter: %v", err)
		}
		if !mock.cleared {
			t.Errorf("Clear should be called before discarding a TCPS adapter")
		}
		if !mock.disconnected {
			t.Errorf("Disconnect should close an adapter even before session Accept")
		}
		if ns.ntAdapter != nil {
			t.Errorf("ntAdapter should be nil after cleanup")
		}
	})

	t.Run("Error", func(t *testing.T) {
		ns := newNetworkSession()
		ns.connected = true
		mock := &mockNTAdapter{disconnectErr: fmt.Errorf("disconnect error")}
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{largeSDU: false}
		ns.sndBuf = make([]byte, 100)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.sndDatapkt.offset = 10
		err := ns.Disconnect(context.Background(), 0)
		if err == nil || err.Error() != "disconnect error" {
			t.Errorf("Expected disconnect error, got %v", err)
		}
		if ns.connected {
			t.Errorf("connected flag should be false even on error")
		}
		if ns.ntAdapter != nil {
			t.Errorf("ntAdapter should be nil after disconnect")
		}
		if !mock.disconnected {
			t.Errorf("Disconnect should be called even if it returns error")
		}
	})

	t.Run("SendErrorStillDisconnectsAdapter", func(t *testing.T) {
		ns := newNetworkSession()
		ns.connected = true
		mock := &mockNTAdapter{sendErr: fmt.Errorf("send error")}
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{largeSDU: false}
		ns.sndBuf = make([]byte, 100)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		ns.sndDatapkt.offset = 10

		err := ns.Disconnect(context.Background(), 0)
		if err == nil || !strings.Contains(err.Error(), "send error") {
			t.Errorf("Expected send error, got %v", err)
		}
		if ns.connected {
			t.Errorf("connected flag should be false after send error")
		}
		if ns.ntAdapter != nil {
			t.Errorf("ntAdapter should be nil after send error")
		}
		if !mock.disconnected {
			t.Errorf("Disconnect should be called after send error")
		}
	})
}

// TestSendPacketError tests error cases in SendPacket
func TestSendPacketError(t *testing.T) {
	ns := newNetworkSession()
	err := ns.SendPacket(context.Background(), make([]byte, 7))
	if err == nil {
		t.Errorf("Expected error for short buffer")
	}

	// Cover debug print
	t.Setenv("ORACLE_GO_DRIVER_DEBUG_PACKETS", "true")
	ns.sAtts = &sessionAtts{}
	ns.ntAdapter = &mockNTAdapter{}
	_ = ns.SendPacket(context.Background(), make([]byte, 8)) // ignore error, cover print
}

// TestSendConnect tests the sendConnect method
func TestSendConnect(t *testing.T) {
	t.Parallel()
	ns := newNetworkSession()
	mock := &mockNTAdapter{}
	ns.ntAdapter = mock
	ns.sAtts = &sessionAtts{sdu: 8192}
	ns.sndBuf = make([]byte, ns.sAtts.sdu)
	ns.sndDatapkt = &dataPacket{}
	ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
	connectPkt := &connectPacket{overflow: false, buf: make([]byte, 100)}
	err := ns.sendConnect(context.Background(), connectPkt)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if len(mock.sentData) != 1 {
		t.Errorf("Expected one send")
	}

	// Test overflow
	connectPkt.overflow = true
	connectPkt.connectData = []byte("overflow data")
	connectPkt.connectDataLen = len(connectPkt.connectData)
	ns.connected = true // Set connected for Send
	err = ns.sendConnect(context.Background(), connectPkt)
	if err != nil {
		t.Errorf("Unexpected error for overflow: %v", err)
	}
	if len(mock.sentData) != 2 {
		t.Errorf("Expected two sends for overflow")
	}

	// Test error on SendPacket
	mock.sentData = nil
	mock.sendErr = fmt.Errorf("send error")
	connectPkt.overflow = false
	err = ns.sendConnect(context.Background(), connectPkt)
	if err == nil || !strings.Contains(err.Error(), "send error") {
		t.Errorf("Expected send error, got %v", err)
	}

	// Test error on Send for overflow
	// for covering such if conditions err != nil { return err }).
	mock = &mockNTAdapter{}
	ns.ntAdapter = mock
	mock.errorOnSecond = true
	mock.secondSendErr = fmt.Errorf("overflow send error")
	mock.sendErr = nil
	mock.sendCall = 0
	connectPkt.connectDataLen = len(connectPkt.connectData)
	connectPkt.overflow = true
	ns.connected = true
	ns.sndDatapkt.offset = ns.sndDatapkt.bufLen
	err = ns.sendConnect(context.Background(), connectPkt)
	if err == nil || !strings.Contains(err.Error(), "overflow send error") {
		t.Errorf("Expected overflow send error, got %v", err)
	}
}

// TestProcessPacket tests the processPacket method
func TestProcessPacket(t *testing.T) {
	t.Parallel()
	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{version: 315, largeSDU: true}
	buf := make([]byte, 50) // Larger buffer to avoid index errors
	hdr := &header{typ: NSPTAC, packetLength: 50}
	binary.BigEndian.PutUint16(buf[NSPACVSN:], 315)
	binary.BigEndian.PutUint32(buf[NSPACLSD:], 8192)
	binary.BigEndian.PutUint32(buf[NSPACLTD:], 8192)
	pkt, err := ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if _, ok := pkt.(*acceptPacket); !ok {
		t.Errorf("Expected acceptPacket")
	}

	// Test marker
	hdr.typ = NSPTMK
	buf[NSPMKTYP] = NSPMKTD1
	buf[NSPMKDAT] = NIQRMARK
	_, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error for marker: %v", err)
	}
	if ns.isBreak != true || ns.isReset != true {
		t.Errorf("Marker flags not set")
	}

	// Test unsupported type
	hdr.typ = 99
	_, err = ns.processPacket(buf, hdr)
	expectOracleErrorCode(t, err, oracleErrors.InvalidNetworkValue)

	// Test refuse
	hdr.typ = NSPTRF
	pkt, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error for refuse")
	}
	if _, ok := pkt.(*refusePacket); !ok {
		t.Errorf("Expected refusePacket")
	}

	// Test redirect
	hdr.typ = NSPTRD
	pkt, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error for redirect")
	}
	if _, ok := pkt.(*redirectPacket); !ok {
		t.Errorf("Expected redirectPacket")
	}

	// Test resend
	hdr.typ = NSPTRS
	pkt, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error for resend")
	}
	if _, ok := pkt.(*resendPacket); !ok {
		t.Errorf("Expected resendPacket")
	}

	// Test control
	hdr.typ = NSPTCNL
	binary.BigEndian.PutUint16(buf[NSPCTLCMD:], NSPCTL_SERR)
	binary.BigEndian.PutUint32(buf[NSPCTLDAT:], 0)       // emfi
	binary.BigEndian.PutUint32(buf[NSPCTLDAT+4:], 12572) // err1
	binary.BigEndian.PutUint32(buf[NSPCTLDAT+8:], 0)     // err2
	pkt, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error for control: %v", err)
	}
	if _, ok := pkt.(*controlPacket); !ok {
		t.Errorf("Expected controlPacket")
	}

	// Test data packet
	hdr.typ = NSPTDA
	pkt, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error for data: %v", err)
	}
	if _, ok := pkt.(*dataPacket); !ok {
		t.Errorf("Expected dataPacket")
	}

	// Test marker D0
	hdr.typ = NSPTMK
	buf[NSPMKTYP] = NSPMKTD0
	_, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected error for marker D0")
	}
	if !ns.isBreak {
		t.Errorf("isBreak not set for D0")
	}

	// Test unmarshal error
	hdr.typ = NSPTAC
	// Corrupt version to cause unmarshal error
	binary.BigEndian.PutUint16(buf[NSPACVSN:], 0)
	_, err = ns.processPacket(buf, hdr)
	if err != nil {
		t.Errorf("Unexpected unmarshal error: %v", err)
	}
}

// TestProcessPacketCompressedTCP verifies both compression formats used by TCP
// data packets: zlib framing for the first packet and raw DEFLATE thereafter.
func TestProcessPacketCompressed(t *testing.T) {
	// Repeated text gives a payload that compresses reliably while remaining easy to compare.
	original := bytes.Repeat([]byte("compressed TCP payload "), 100)
	tests := []struct {
		name     string
		first    bool
		largeSDU bool
		write    func(*bytes.Buffer) error
	}{
		{
			name:  "first packet uses zlib framing",
			first: true,
			write: func(compressed *bytes.Buffer) error {
				w := zlib.NewWriter(compressed)
				if _, err := w.Write(original); err != nil {
					return err
				}
				return w.Flush()
			},
		},
		{
			name:  "later packet uses raw DEFLATE",
			first: false,
			write: func(compressed *bytes.Buffer) error {
				w, err := flate.NewWriter(compressed, flate.DefaultCompression)
				if err != nil {
					return err
				}
				if _, err := w.Write(original); err != nil {
					return err
				}
				return w.Flush()
			},
		},
		{
			name:     "large SDU packet uses a four-byte length",
			first:    true,
			largeSDU: true,
			write: func(compressed *bytes.Buffer) error {
				w := zlib.NewWriter(compressed)
				if _, err := w.Write(original); err != nil {
					return err
				}
				return w.Flush()
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var compressed bytes.Buffer
			if err := test.write(&compressed); err != nil {
				t.Fatalf("compress payload: %v", err)
			}

			buf := make([]byte, NSPDADAT+compressed.Len())
			if test.largeSDU {
				binary.BigEndian.PutUint32(buf, uint32(len(buf)))
			} else {
				binary.BigEndian.PutUint16(buf, uint16(len(buf)))
			}
			buf[NSPHDTYP] = NSPTDA
			binary.BigEndian.PutUint16(buf[NSPDAFLG:], NSPDAFCMP)
			copy(buf[NSPDADAT:], compressed.Bytes())

			ns := newNetworkSession()
			ns.sAtts = &sessionAtts{
				networkCompressionEnabled: true,
				firstRecvCompressedPacket: test.first,
				largeSDU:                  test.largeSDU,
			}
			hdr := &header{typ: NSPTDA, packetLength: uint32(len(buf))}

			packet, err := ns.processPacket(buf, hdr)
			if err != nil {
				t.Fatalf("process compressed packet: %v", err)
			}
			if _, ok := packet.(*dataPacket); !ok {
				t.Fatalf("packet type: got %T, want *dataPacket", packet)
			}
			if binary.BigEndian.Uint16(ns.rcvDatapkt.buf[NSPDAFLG:])&NSPDAFCMP != 0 {
				t.Fatal("compression flag is still set after decompression")
			}
			if int(hdr.packetLength) != NSPDADAT+len(original) {
				t.Fatalf("packet length: got %d, want %d", hdr.packetLength, NSPDADAT+len(original))
			}
			if test.largeSDU {
				if got := binary.BigEndian.Uint32(ns.rcvDatapkt.buf[:4]); got != uint32(NSPDADAT+len(original)) {
					t.Fatalf("large SDU packet length: got %d, want %d", got, NSPDADAT+len(original))
				}
			}
			if !bytes.Equal(ns.rcvDatapkt.buf[NSPDADAT:], original) {
				t.Fatal("decompressed payload differs from the original")
			}
		})
	}
}

func TestProcessPacketCompressedError(t *testing.T) {
	buf := make([]byte, NSPDADAT+1)
	binary.BigEndian.PutUint16(buf, uint16(len(buf)))
	buf[NSPHDTYP] = NSPTDA
	binary.BigEndian.PutUint16(buf[NSPDAFLG:], NSPDAFCMP)
	buf[NSPDADAT] = 0xff

	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{networkCompressionEnabled: true, firstRecvCompressedPacket: true}
	_, err := ns.processPacket(buf, &header{typ: NSPTDA, packetLength: uint32(len(buf))})
	if err == nil {
		t.Fatal("expected decompression error")
	}
	if got := err.(oracleErrors.SQLError).ErrorCode(); got != string(oracleErrors.NetworkDecompressionFailed) {
		t.Fatalf("error code: got %s, want %s", got, oracleErrors.NetworkDecompressionFailed)
	}
}

func TestProcessPacketTruncatedDataHeader(t *testing.T) {
	ns := newNetworkSession()
	buf := make([]byte, NSPDADAT-1)
	_, err := ns.processPacket(buf, &header{typ: NSPTDA, packetLength: NSPDADAT - 1})
	expectOracleErrorCode(t, err, oracleErrors.InvalidNetworkContextExpectedLength)
}

func TestProcessPacketCompressedTruncated(t *testing.T) {
	payload := bytes.Repeat([]byte("truncated compressed packet "), 20)
	var compressed bytes.Buffer
	w := zlib.NewWriter(&compressed)
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("compress payload: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("flush compressor: %v", err)
	}

	compressedBytes := compressed.Bytes()
	buf := make([]byte, NSPDADAT+len(compressedBytes)-1)
	binary.BigEndian.PutUint16(buf, uint16(len(buf)))
	buf[NSPHDTYP] = NSPTDA
	binary.BigEndian.PutUint16(buf[NSPDAFLG:], NSPDAFCMP)
	copy(buf[NSPDADAT:], compressedBytes[:len(compressedBytes)-1])

	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{networkCompressionEnabled: true, firstRecvCompressedPacket: true}
	_, err := ns.processPacket(buf, &header{typ: NSPTDA, packetLength: uint32(len(buf))})
	if err == nil {
		t.Fatal("expected decompression error for truncated payload")
	}
	if got := err.(oracleErrors.SQLError).ErrorCode(); got != string(oracleErrors.NetworkDecompressionFailed) {
		t.Fatalf("error code: got %s, want %s", got, oracleErrors.NetworkDecompressionFailed)
	}
}

// TestSendPacketCompressed verifies the first zlib-framed packet, subsequent
// raw-DEFLATE packets, and the fallback when compression does not reduce size.
func TestSendPacketCompressed(t *testing.T) {
	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{networkCompressionEnabled: true, networkCompressionThreshold: 1, firstSendCompressedPacket: true}
	mock := &mockNTAdapter{}
	ns.ntAdapter = mock

	makeDataPacket := func(payload []byte) []byte {
		buf := make([]byte, NSPDADAT+len(payload))
		binary.BigEndian.PutUint16(buf, uint16(len(buf)))
		buf[NSPHDTYP] = NSPTDA
		copy(buf[NSPDADAT:], payload)
		return buf
	}
	assertCompressed := func(t *testing.T, sent, original []byte, newReader func(io.Reader) (io.ReadCloser, error)) {
		t.Helper()
		if binary.BigEndian.Uint16(sent[NSPDAFLG:])&NSPDAFCMP == 0 {
			t.Fatal("sent data packet is missing the compression flag")
		}
		if len(sent) >= len(original) {
			t.Fatalf("compressed packet length: got %d, want less than %d", len(sent), len(original))
		}
		r, err := newReader(bytes.NewReader(sent[NSPDADAT:]))
		if err != nil {
			t.Fatalf("create decompressor: %v", err)
		}
		decompressed, err := io.ReadAll(r)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("decompress payload: %v", err)
		}
		if err := r.Close(); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("close decompressor: %v", err)
		}
		if !bytes.Equal(decompressed, original[NSPDADAT:]) {
			t.Fatal("decompressed payload differs from the original")
		}
	}

	payload := bytes.Repeat([]byte("outgoing compressed payload "), 100)
	first := makeDataPacket(payload)
	if err := ns.SendPacket(context.Background(), first); err != nil {
		t.Fatalf("send first compressed packet: %v", err)
	}
	assertCompressed(t, mock.sentData[0], first, func(r io.Reader) (io.ReadCloser, error) {
		return zlib.NewReader(r)
	})
	if ns.sAtts.firstSendCompressedPacket {
		t.Fatal("first compressed packet state was not updated")
	}

	second := makeDataPacket(payload)
	if err := ns.SendPacket(context.Background(), second); err != nil {
		t.Fatalf("send subsequent compressed packet: %v", err)
	}
	assertCompressed(t, mock.sentData[1], second, func(r io.Reader) (io.ReadCloser, error) {
		return flate.NewReader(r), nil
	})

	// A payload above the threshold can still be sent unchanged when zlib framing
	// would make it larger.
	uncompressed := makeDataPacket([]byte("no"))
	if err := ns.SendPacket(context.Background(), uncompressed); err != nil {
		t.Fatalf("send incompressible packet: %v", err)
	}
	if !bytes.Equal(mock.sentData[2], uncompressed) {
		t.Fatal("packet changed although compression did not reduce its size")
	}
}

func TestSendPacketCompressedTruncatedDataHeader(t *testing.T) {
	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{
		networkCompressionEnabled:   true,
		networkCompressionThreshold: 1,
	}
	ns.ntAdapter = &mockNTAdapter{}

	// The packet has a complete Oracle Net header and is marked as DATA, but is
	// too short to contain the DATA header that SendPacket reads for flags.
	buf := make([]byte, PACKET_HEADER_SIZE)
	buf[NSPHDTYP] = NSPTDA
	err := ns.SendPacket(context.Background(), buf)
	if err == nil {
		t.Fatal("expected truncated DATA packet error")
	}
	expectOracleErrorCode(t, err, oracleErrors.InvalidNetworkContextExpectedLength)
}

func TestSendPacketCompressedLargeSDU(t *testing.T) {
	payload := bytes.Repeat([]byte("large SDU compressed payload "), 100)
	buf := make([]byte, NSPDADAT+len(payload))
	binary.BigEndian.PutUint32(buf, uint32(len(buf)))
	buf[NSPHDTYP] = NSPTDA
	copy(buf[NSPDADAT:], payload)

	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{
		networkCompressionEnabled:   true,
		networkCompressionThreshold: 1,
		firstSendCompressedPacket:   true,
		largeSDU:                    true,
	}
	mock := &mockNTAdapter{}
	ns.ntAdapter = mock

	if err := ns.SendPacket(context.Background(), buf); err != nil {
		t.Fatalf("send large SDU compressed packet: %v", err)
	}
	sent := mock.sentData[0]
	if binary.BigEndian.Uint16(sent[NSPDAFLG:])&NSPDAFCMP == 0 {
		t.Fatal("sent data packet is missing the compression flag")
	}
	if got, want := binary.BigEndian.Uint32(sent[:4]), uint32(len(sent)); got != want {
		t.Fatalf("large SDU packet length: got %d, want %d", got, want)
	}
}

// TestSendPacketCompressionThreshold verifies small data packets are sent
// unchanged when they do not exceed the negotiated compression threshold.
func TestSendPacketCompressionThreshold(t *testing.T) {
	payload := []byte("small payload")
	buf := make([]byte, NSPDADAT+len(payload))
	binary.BigEndian.PutUint16(buf, uint16(len(buf)))
	buf[NSPHDTYP] = NSPTDA
	copy(buf[NSPDADAT:], payload)

	ns := newNetworkSession()
	ns.sAtts = &sessionAtts{networkCompressionEnabled: true, networkCompressionThreshold: len(buf)}
	mock := &mockNTAdapter{}
	ns.ntAdapter = mock

	if err := ns.SendPacket(context.Background(), buf); err != nil {
		t.Fatalf("send uncompressed packet: %v", err)
	}
	if len(mock.sentData) != 1 {
		t.Fatalf("sent packet count: got %d, want 1", len(mock.sentData))
	}
	if !bytes.Equal(mock.sentData[0], buf) {
		t.Fatal("packet changed despite not exceeding the compression threshold")
	}
}

func TestRecvPacket(t *testing.T) {
	setupNS := func(largeSDU bool) (*networkSession, *mockNTAdapter) {
		ns := newNetworkSession()
		mock := &mockNTAdapter{}
		ns.ntAdapter = mock
		ns.sAtts = &sessionAtts{largeSDU: largeSDU, sdu: 8192}
		ns.rcvBuf = make([]byte, ns.sAtts.sdu)
		ns.sndBuf = make([]byte, ns.sAtts.sdu)
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		return ns, mock
	}

	t.Run("Basic", func(t *testing.T) {
		ns, mock := setupNS(false)
		hdrBuf := make([]byte, 8)
		binary.BigEndian.PutUint16(hdrBuf[0:], 10)
		hdrBuf[4] = NSPTDA
		mock.receivedData = append(hdrBuf, []byte{1, 2}...)
		pkt, err := ns.recvPacket(context.Background())
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if _, ok := pkt.(*dataPacket); !ok {
			t.Errorf("Expected dataPacket")
		}
	})

	t.Run("LargeSDU", func(t *testing.T) {
		ns, mock := setupNS(true)
		hdrBuf := make([]byte, 8)
		binary.BigEndian.PutUint32(hdrBuf[0:], 10)
		hdrBuf[4] = NSPTDA
		mock.receivedData = append(hdrBuf, []byte{1, 2}...)
		pkt, err := ns.recvPacket(context.Background())
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if _, ok := pkt.(*dataPacket); !ok {
			t.Errorf("Expected dataPacket")
		}
	})

	t.Run("ReceiveError", func(t *testing.T) {
		ns, mock := setupNS(false)
		mock.receiveErr = fmt.Errorf("receive error")
		_, err := ns.recvPacket(context.Background())
		if err == nil || err.Error() != "receive error" {
			t.Errorf("Expected receive error, got %v", err)
		}
	})

	t.Run("PartialReadError", func(t *testing.T) {
		ns, mock := setupNS(false)
		// Provide partial header
		mock.receivedData = make([]byte, 4)
		// First read gets 4 bytes, then error on second read for the rest of header
		mock.receiveErr = fmt.Errorf("partial read error")
		_, err := ns.recvPacket(context.Background())
		if err == nil || err.Error() != "partial read error" {
			t.Errorf("Expected partial read error, got %v", err)
		}
	})

	t.Run("DebugPrint", func(t *testing.T) {
		t.Setenv("ORACLE_GO_DRIVER_DEBUG_PACKETS", "true")
		ns, mock := setupNS(false)
		hdrBuf := make([]byte, 8)
		binary.BigEndian.PutUint16(hdrBuf[0:], 10)
		hdrBuf[4] = NSPTDA
		mock.receivedData = append(hdrBuf, []byte{1, 2}...)
		_, err := ns.recvPacket(context.Background())
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		// Check no panic, print is logged
	})

	t.Run("FlushSendBuffer", func(t *testing.T) {
		ns, mock := setupNS(false)
		ns.sndDatapkt.hdr = &header{}
		ns.sndDatapkt.buf = ns.sndBuf
		ns.sndDatapkt.bufLen = len(ns.sndBuf)
		ns.sndDatapkt.offset = NSPDADAT + 1 // Simulate data in send buffer > NSPDADAT
		// Prepare receive data for a small valid data packet.
		hdrBuf := make([]byte, NSPDADAT)
		binary.BigEndian.PutUint16(hdrBuf[0:], NSPDADAT)
		hdrBuf[4] = NSPTDA
		mock.receivedData = hdrBuf
		_, err := ns.recvPacket(context.Background())
		if err != nil {
			t.Errorf("Unexpected error: %v", err)
		}
		if len(mock.sentData) == 0 {
			t.Errorf("Expected SendPacket to be called")
		}
		if ns.sndDatapkt.offset != NSPDADAT {
			t.Errorf("Send buffer not reset to NSPDADAT after flush, got %d", ns.sndDatapkt.offset)
		}
	})

}
func TestRefuseArgs(t *testing.T) {
	t.Parallel()
	ns := newNetworkSession()
	address := transport.Address{Address: naming.Address{Host: "host", Port: 1521}, Hostname: "hostname"}
	ns.sAtts = &sessionAtts{nt: transport.NTattributes{Connectionid: "connid"}}

	tests := []struct {
		name      string
		cData     []byte
		errCode   string
		wantLen   int
		expectErr bool
	}{
		{"12514 Normal", []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), "12514", 4, false},
		{"12514 Missing ServiceName", []byte("(DESCRIPTION=(CONNECT_DATA=()))"), "12514", 0, true},
		{"12520 Normal", []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)(SERVER=dedicated)))"), "12520", 5, false},
		{"12520 Missing Server", []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), "12520", 0, true},
		{"12520 Missing ServiceName", []byte("(DESCRIPTION=(CONNECT_DATA=(SERVER=dedicated)))"), "12520", 0, true},
		{"12521 Normal", []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)(INSTANCE_NAME=inst)))"), "12521", 5, false},
		{"12521 Missing InstanceName", []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), "12521", 0, true},
		{"12521 Missing ServiceName", []byte("(DESCRIPTION=(CONNECT_DATA=(INSTANCE_NAME=inst)))"), "12521", 0, true},
		{"12505 Normal", []byte("(DESCRIPTION=(CONNECT_DATA=(SID=sid)))"), "12505", 4, false},
		{"12505 Missing SID", []byte("(DESCRIPTION=(CONNECT_DATA=()))"), "12505", 0, true},
		{"Unknown", []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), "unknown", 0, false},
		{"Parse Error", []byte("invalid"), "12514", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns.cData = tt.cData
			args, err := ns.refuseArgs(tt.errCode, address)
			if tt.expectErr {
				if err == nil {
					t.Errorf("Expected error but got nil")
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if len(args) != tt.wantLen {
					t.Errorf("Got %d args, want %d", len(args), tt.wantLen)
				}
			}
		})
	}
}

// TestHandleRefuse tests the handleRefuse function
func TestHandleRefuse(t *testing.T) {
	t.Parallel()
	setup := func() (*networkSession, *mockNTAdapter) {
		ns := newNetworkSession()
		ns.sAtts = &sessionAtts{nt: transport.NTattributes{Connectionid: "testconnid"}}
		mock := &mockNTAdapter{}
		ns.ntAdapter = mock
		ns.rcvBuf = make([]byte, 8192)
		ns.rcvDatapkt = &dataPacket{buf: ns.rcvBuf}
		return ns, mock
	}
	t.Run("UnknownCode", func(t *testing.T) {
		ns, _ := setup()
		address := transport.Address{Address: naming.Address{Host: "host", Port: 1521}}
		p := &refusePacket{overflow: false, dataBuf: "(DESCRIPTION=(ERR=99999))"}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")
		err := ns.handleRefuse(context.Background(), p, address)
		expectOracleErrorCode(t, err, oracleErrors.ConnectionRefusedDetail)
	})
	t.Run("RecvErrorInOverflow", func(t *testing.T) {
		ns, mock := setup()
		mock.receiveErr = fmt.Errorf("recv error")
		address := transport.Address{Address: naming.Address{Host: "host", Port: 1521}}
		p := &refusePacket{overflow: true, dataBuf: "(DESCRIPTION=(ERR=12514))"}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")
		err := ns.handleRefuse(context.Background(), p, address)
		if err == nil || !strings.Contains(err.Error(), "recv error") {
			t.Errorf("Expected recv error in overflow, got %v", err)
		}
	})
	t.Run("ParseError", func(t *testing.T) {
		ns, _ := setup()
		address := transport.Address{Address: naming.Address{Host: "host", Port: 1521}}
		p := &refusePacket{overflow: false, dataBuf: "invalid"}
		ns.cData = []byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))")
		err := ns.handleRefuse(context.Background(), p, address)
		expectOracleErrorCode(t, err, oracleErrors.RefuseDataParseFailed)
	})
}

// TestHandleResend tests the handleResend function
func TestHandleResend(t *testing.T) {
	t.Parallel()
	t.Run("No SRN", func(t *testing.T) {
		ns := newNetworkSession()
		ns.sAtts = &sessionAtts{sdu: 8192}
		ns.ntAdapter = &mockNTAdapter{}
		connectPkt := &connectPacket{buf: make([]byte, 100)}
		connectPkt.marshal([]byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), ns.sAtts, NO_HEADER_FLAGS)
		p := &resendPacket{hdr: &header{flags: 0}}
		err := ns.handleResend(context.Background(), p, connectPkt)
		if err != nil {
			t.Errorf("Unexpected error without SRN: %v", err)
		}
	})

	t.Run("SendConnect Error", func(t *testing.T) {
		ns := newNetworkSession()
		ns.connected = true
		ns.sAtts = &sessionAtts{sdu: 8192}
		ns.sndBuf = make([]byte, ns.sAtts.sdu)
		ns.sndDatapkt = &dataPacket{}
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		mock := &mockNTAdapter{sendErr: fmt.Errorf("send error")}
		ns.ntAdapter = mock
		connectPkt := &connectPacket{buf: make([]byte, 100)}
		connectPkt.marshal([]byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), ns.sAtts, NO_HEADER_FLAGS)
		p := &resendPacket{hdr: &header{flags: 0}}
		err := ns.handleResend(context.Background(), p, connectPkt)
		if err == nil || !strings.Contains(err.Error(), "send error") {
			t.Errorf("Expected send error, got %v", err)
		}
	})

	t.Run("SRNOnNonTCPS", func(t *testing.T) {
		ns := newNetworkSession()
		ns.sAtts = &sessionAtts{sdu: 8192}
		ns.ntAdapter = &mockNTAdapter{}
		connectPkt := &connectPacket{buf: make([]byte, 100)}
		if err := connectPkt.marshal([]byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), ns.sAtts, NO_HEADER_FLAGS); err != nil {
			t.Fatalf("Marshal connect packet: %v", err)
		}
		p := &resendPacket{hdr: &header{flags: NSPFSRN}}
		err := ns.handleResend(context.Background(), p, connectPkt)
		expectOracleErrorCode(t, err, oracleErrors.TLSRenegotiationUnsupported)
	})

	t.Run("SRNOnTCPS", func(t *testing.T) {
		ns := newNetworkSession()
		ns.sAtts = &sessionAtts{sdu: 8192}
		mockTCPS := &mockNTTCPS{}
		ns.ntAdapter = mockTCPS
		connectPkt := &connectPacket{buf: make([]byte, 100)}
		if err := connectPkt.marshal([]byte("(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=orcl)))"), ns.sAtts, NO_HEADER_FLAGS); err != nil {
			t.Fatalf("Marshal connect packet: %v", err)
		}
		p := &resendPacket{hdr: &header{flags: NSPFSRN}}
		err := ns.handleResend(context.Background(), p, connectPkt)
		if err != nil {
			t.Fatalf("Unexpected error for TCPS resend: %v", err)
		}
		if !mockTCPS.renegotiated {
			t.Errorf("Expected TLS renegotiation to be triggered")
		}
	})
}

func TestCheckInbandNotification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		mockData      []byte // Full packet data for mock Receive
		expectTrue    bool
		expectPending bool // Expect push for non-control
		expectReset   bool // Expect controlPkt reset for true
	}{
		{"Control Packet", []byte{0x00, 0x16, 0x00, 0x00, NSPTCNL, 0x00, 0x00, 0x00, 0x00, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x31, 0x1C, 0x00, 0x00, 0x00, 0x00}, true, false, true}, // Assume unmarshal sets notification Errno
		{"Non-Control Packet", []byte{0x00, 0x0A, 0x00, 0x00, NSPTDA, 0x00, 0x00, 0x00, 0x01, 0x02}, false, true, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := newNetworkSession()
			ns.controlPkt = &controlPacket{}
			ns.sAtts = &sessionAtts{largeSDU: false, sdu: 8192}
			ns.rcvBuf = make([]byte, ns.sAtts.sdu)
			mock := &mockNTAdapter{receivedData: tt.mockData}
			ns.ntAdapter = mock

			got := ns.CheckInbandNotification()
			if got != tt.expectTrue {
				t.Errorf("CheckInbandNotification() = %v, want %v", got, tt.expectTrue)
			}
			if (len(ns.pendingPacket) > 0) != tt.expectPending {
				t.Errorf("pendingPacket pushed = %v, want %v", len(ns.pendingPacket) > 0, tt.expectPending)
			}
			if tt.expectReset && ns.controlPkt.errno != 0 {
				t.Errorf("controlPkt not reset, Errno = %d", ns.controlPkt.errno)
			}
		})
	}
}
