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
	"time"

	"github.com/oracle/go-oracledb/v26/internal/common"
	driverCommon "github.com/oracle/go-oracledb/v26/internal/driver/common"
	"github.com/oracle/go-oracledb/v26/internal/driver/network/transport"
	oracleconfig "github.com/oracle/go-oracledb/v26/oracle/config"
	oracleErrors "github.com/oracle/go-oracledb/v26/oracle/errors"
)

type cancellationState uint8

const (
	// cancellationIdle means no cancellation exchange is active.
	cancellationIdle cancellationState = iota
	// cancellationBreakPending means cancellation was requested outside a read;
	// the main goroutine must send Interrupt followed by Reset.
	cancellationBreakPending
	// cancellationBreakSent means CancelOperation sent Interrupt while the main
	// goroutine was reading; the main goroutine must now send Reset.
	cancellationBreakSent
	// cancellationAwaitingTTC means the main goroutine owns Reset processing and
	// must keep receiving until Oracle returns the TTC error response.
	cancellationAwaitingTTC
)

// networkSession represents a network session for communication with the server
type networkSession struct {
	connected           bool
	isBreak             bool
	isReset             bool
	breakPosted         bool
	endOfRequestSupport bool
	supportsFastAuth    bool
	redirectCount       int
	resendCount         int
	// effectiveConfig is the resolved configuration of the attempt that opened
	// this session. Listener redirects inherit it before applying redirect
	// DESCRIPTION and ADDRESS settings.
	effectiveConfig *oracleconfig.OracleDriverConfig
	// attempt lets a successful ACCEPT publish the negotiated SDU to the
	// attempt config that the connector later passes to the driver.
	attempt         *oracleconfig.ConnectionAttempt
	sAtts           *sessionAtts
	ntAdapter       transport.NTAdapter
	cDataNVPair     interface{}
	sndDatapkt      *dataPacket
	rcvDatapkt      *dataPacket
	controlPkt      *controlPacket
	byteOrder       driverCommon.ByteOrder
	rcvBuf          []byte
	sndBuf          []byte
	pendingPacket   []byte // to store pushed back packet from CheckinbandNotification
	resetInProgress bool
	cancelMu        sync.Mutex
	inRead          bool
	cancelState     cancellationState
	cancelCtx       context.Context
}

// connectRequest carries CONNECT packet data for one handshake. It remains
// local to connect and is never retained by networkSession.
type connectRequest struct {
	// descriptor is the serialized TNS DESCRIPTION sent in the CONNECT packet.
	// It is also used as the connect-data fallback when a redirect omits one.
	descriptor []byte
	// connectionID is the resolved Oracle connection identifier for this
	// handshake. It is used in CONNECT_DATA and listener refusal messages.
	connectionID string
	// errorData contains resolved CONNECT_DATA values used only to format Oracle
	// listener refusal errors. These values are not transmitted in the packet.
	errorData connectErrorData
}

func (cr connectRequest) String() string {
	return fmt.Sprintf("connectRequest {descriptor:%s, connectionID: %s}",
		string(cr.descriptor), cr.connectionID)
}

// connectErrorData contains CONNECT_DATA values needed in localized listener
// refusal messages.
type connectErrorData struct {
	// serviceName is the requested Oracle service name, when one is set.
	serviceName string
	// serverType is the requested server mode, such as DEDICATED or POOLED.
	serverType string
	// instanceName is the requested Oracle instance name, when one is set.
	instanceName string
	// sid is the requested Oracle system identifier, when one is set.
	sid string
}

// refusalDataFromAttempt extracts the resolved CONNECT_DATA values used by
// localized listener refusal messages.
//
// Input:
//   - attempt: fully resolved connection attempt containing effective CONNECT_DATA.
//
// Output:
//   - connectErrorData: the service, server mode, instance, and SID values.
func refusalDataFromAttempt(attempt *oracleconfig.ConnectionAttempt) connectErrorData {
	data := attempt.GetConnectData()
	return connectErrorData{
		serviceName:  data.ServiceName,
		serverType:   data.Server,
		instanceName: data.InstanceName,
		sid:          data.SID,
	}
}

// cidSanitizer prevents OS-provided CID values from changing the naming structure.
var cidSanitizer = strings.NewReplacer("(", "_", ")", "_", "=", "_")

// sanitizeCIDValue returns a value that is safe to serialize in a naming node.
func sanitizeCIDValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "unknown"
	}
	return cidSanitizer.Replace(v)
}

// buildCIDNode creates the Oracle Net client identifier nested under CONNECT_DATA.
func buildCIDNode() oracleconfig.Node {
	return oracleconfig.Node{
		Name: "CID",
		Children: []oracleconfig.Node{
			{Name: "PROGRAM", Value: sanitizeCIDValue(common.ProgramName)},
			{Name: "HOST", Value: sanitizeCIDValue(common.HostName)},
			{Name: "USER", Value: sanitizeCIDValue(common.UserName)},
		},
	}
}

const (
	maxRedirectCount = 4
	maxResendCount   = 4
)

// newNetworkSession creates a new networkSession instance
func newNetworkSession() *networkSession {
	return &networkSession{
		connected:   false,
		isBreak:     false,
		isReset:     false,
		breakPosted: false,
		sndDatapkt:  &dataPacket{},
		rcvDatapkt:  &dataPacket{},
		controlPkt:  &controlPacket{},
		byteOrder:   driverCommon.BIG_ENDIAN,
	}
}

// GetRemoteAddress returns the connected remote network address when it is
// available, or an empty string otherwise.
func (ns *networkSession) GetRemoteAddress() string {
	remoteAddr := ns.getRemoteTCPAddr()
	if remoteAddr == nil {
		return ""
	}
	return remoteAddr.IP.String()
}

// GetRemotePort returns the connected remote network port when it is
// available, or 0 otherwise.
func (ns *networkSession) GetRemotePort() int {
	remoteAddr := ns.getRemoteTCPAddr()
	if remoteAddr == nil {
		return 0
	}
	return remoteAddr.Port
}

func (ns *networkSession) getRemoteTCPAddr() *net.TCPAddr {
	type remoteAddrProvider interface {
		RemoteAddr() net.Addr
	}
	adapter, ok := ns.ntAdapter.(remoteAddrProvider)
	if !ok {
		return nil
	}
	return remoteTCPAddrFromConn(adapter.RemoteAddr())
}

func remoteTCPAddrFromConn(remoteAddr net.Addr) *net.TCPAddr {
	if remoteAddr == nil {
		return nil
	}
	tcpAddr, ok := remoteAddr.(*net.TCPAddr)
	if !ok {
		return nil
	}
	return tcpAddr
}

// transportConnect establishes the transport-level connection
func (ns *networkSession) transportConnect(ctx context.Context, address transport.Address) error {
	if address.Protocol == driverCommon.ProtocolTCP && address.HTTPSProxy != "" {
		return common.NewOracleError(oracleErrors.HTTPSProxyRequiresTCPS, nil)
	}
	if ns.ntAdapter == nil {
		if address.Protocol == driverCommon.ProtocolTCP {
			ns.ntAdapter = transport.NewNTTCP(transport.NTattributes{}, TCP_DEFAULT_PORT)
		} else if address.Protocol == driverCommon.ProtocolTCPS {
			ns.ntAdapter = transport.NewNTTCPS(transport.NTattributes{})
		}
	}
	err := ns.ntAdapter.Connect(ctx, address)
	if err != nil {
		// Only transport connection failures can mean that an endpoint is down.
		// Oracle Net, TLS, and authentication failures happen later and do not
		// reach this point. When a proxy is configured, the failure may belong
		// to the proxy rather than the database endpoint, so do not cache the
		// database address as down.
		if address.HTTPSProxy == "" && isDownHostError(ctx, err) {
			driverCommon.MarkDownHost(address.DialHost)
		}
		return err
	}
	//initializes sndDatapkt with SDU size
	ns.sndBuf = make([]byte, ns.sAtts.sessionSDU())
	ns.rcvBuf = make([]byte, ns.sAtts.sessionSDU())

	err = ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
	if err != nil {
		return err
	}
	ns.rcvDatapkt = &dataPacket{}
	return nil
}

// isDownHostError identifies transport failures that indicate a host or its
// route is currently unavailable. A refusal is deliberately excluded: it
// proves that the host responded, even when no listener is available there.
func isDownHostError(ctx context.Context, err error) bool {
	// The TCP adapter translates a caller deadline into an Oracle CtxTimeout
	// error. Check both the context and the error before considering timeout
	// errors below, so a caller giving up does not penalize a healthy endpoint.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) ||
		errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return false
	}

	if errors.Is(err, syscall.EHOSTDOWN) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) {
		return true
	}

	var timeoutCause common.CtxTimeoutCauseError
	if errors.As(err, &timeoutCause) {
		return true
	}

	var sqlErr oracleErrors.SQLError
	if errors.As(err, &sqlErr) && sqlErr.ErrorCode() == string(oracleErrors.CtxTimeout) {
		return true
	}

	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (ns *networkSession) handleAccept(ctx context.Context, p *acceptPacket) error {
	if ns.sAtts.version < TNS_VERSION_MINIMUM {
		err := ns.Disconnect(ctx, 0)
		if err != nil {
			return err
		}
		return common.NewOracleError(oracleErrors.InvalidNetworkContextExpectedValue, nil, "TNS version", "NSPTAC", ns.sAtts.version, TNS_VERSION_MINIMUM)
	}

	if ns.sAtts.version >= TNS_VERSION_MIN_DATA_FLAGS {
		// sanity
		if len(p.buf) < NSPACFL2+4 { // we gonna read an Uint32
			msg := fmt.Sprintf("Unexpected buffer length (%d) in accept packet", len(p.buf))
			common.Odl.Warn(msg)
			return common.NewOracleError(oracleErrors.InvalidNetworkContextExpectedLength, nil, "packet", "NSPTAC", len(p.buf), NSPACFL2+4)
		}
		acceptFlag2 := binary.BigEndian.Uint32(p.buf[NSPACFL2:])
		ns.endOfRequestSupport = (acceptFlag2&TNS_ACCEPT_FLAG_HAS_END_OF_REQUEST != 0)
		ns.supportsFastAuth = (acceptFlag2&TNS_ACCEPT_FLAG_FAST_AUTH != 0)
	}

	tlsadapter, ok := ns.ntAdapter.(interface {
		VerifyPostAcceptDNMatch() error
		Clear()
	})
	if ok {
		if err := tlsadapter.VerifyPostAcceptDNMatch(); err != nil {
			return err
		}
		tlsadapter.Clear()
	}
	ns.connected = true
	ns.sndBuf = make([]byte, ns.sAtts.sessionSDU())
	ns.rcvBuf = make([]byte, ns.sAtts.sessionSDU())
	ns.controlPkt = &controlPacket{}
	err := ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
	if err != nil {
		ns.Disconnect(ctx, 0)
		return err
	}
	// The server sets NSINAREQUIRED in an ACCEPT flag when Advanced Networking is required.
	if (p.flag0|p.flag1)&NSINAREQUIRED != 0 {
		return common.NewOracleError(oracleErrors.UnsupportedFeature, nil,
			"Native Network Encryption and Data Integrity")
	}
	if ns.attempt != nil {
		ns.attempt.SetNegotiatedSDU(ns.sAtts.negotiatedSDU)
	}
	return nil
}

// refuseArgs collects the placeholder values needed to format the
// localized message for a specific ORA code.
func (ns *networkSession) refuseArgs(errCode string, address transport.Address, connectionID string, data connectErrorData) ([]any, error) {
	missingValue := func(name string) error {
		return fmt.Errorf("resolved CONNECT_DATA is missing %s", name)
	}
	switch errCode {
	case "12514":
		if data.serviceName == "" {
			return nil, missingValue("SERVICE_NAME")
		}
		return []any{data.serviceName, address.DialHost, address.Port, connectionID}, nil
	case "12520":
		if data.serverType == "" {
			return nil, missingValue("SERVER")
		}
		if data.serviceName == "" {
			return nil, missingValue("SERVICE_NAME")
		}
		return []any{data.serverType, data.serviceName, address.DialHost, address.Port, connectionID}, nil
	case "12521":
		if data.instanceName == "" {
			return nil, missingValue("INSTANCE_NAME")
		}
		if data.serviceName == "" {
			return nil, missingValue("SERVICE_NAME")
		}
		return []any{data.instanceName, data.serviceName, address.DialHost, address.Port, connectionID}, nil
	case "12505":
		if data.sid == "" {
			return nil, missingValue("SID")
		}
		return []any{data.sid, address.DialHost, address.Port, connectionID}, nil
	default:
		return nil, nil
	}
}
func (ns *networkSession) handleRefuse(ctx context.Context, p *refusePacket, address transport.Address, connectionID string, errorData connectErrorData) error {
	if p.overflow {
		_, err := ns.recvPacket(ctx)
		if err != nil {
			common.Odl.Error("An error occurred while receiving packet", "error", err)
			return err
		}
		p.dataBuf = string(ns.rcvDatapkt.buf[ns.rcvDatapkt.offset:ns.rcvDatapkt.len])
	}
	refuseNode, err := oracleconfig.ParseConnectorDescriptor(string(p.dataBuf))
	if err != nil {
		return common.NewOracleError(oracleErrors.RefuseDataParseFailed, err)
	}
	errCode, err := refuseNode.GetValue("DESCRIPTION/ERR")
	if err != nil {
		return err
	}
	mappedCode, ok := oracleErrors.OracleRefuseErrorCodes[errCode]
	if !ok {
		return common.NewOracleError(oracleErrors.ConnectionRefusedDetail, nil, errCode, p.userReason, p.systemReason)
	}

	args, err := ns.refuseArgs(errCode, address, connectionID, errorData)
	if err != nil {
		return err
	}
	return common.NewOracleError(mappedCode, nil, args...)
}

func (ns *networkSession) handleRedirect(ctx context.Context, p *redirectPacket, address transport.Address, connectionID string, originalConnectData []byte) error {
	ns.redirectCount++
	if ns.redirectCount > maxRedirectCount {
		return common.NewOracleError(oracleErrors.NetworkRetryLimitExceeded, nil, "redirects", maxRedirectCount)
	}
	if p.overflow {
		if _, err := ns.recvPacket(ctx); err != nil {
			return err
		}
		p.dataBuf = ns.rcvDatapkt.buf[ns.rcvDatapkt.offset:ns.rcvDatapkt.len]
	}
	var addrStr string
	var redirectConnectData []byte
	if (p.hdr.flags & byte(NSPFRDS)) != 0 {
		parts := bytes.Split(p.dataBuf, []byte{0})
		if len(parts) > 0 {
			addrStr = string(parts[0])
		}
		if len(parts) > 1 {
			redirectConnectData = parts[1]
		}
	} else {
		addrStr = string(p.dataBuf)
		redirectConnectData = originalConnectData
	}
	redirectAttempt, err := ns.resolveRedirectAttempt(ctx, addrStr, connectionID)
	if err != nil {
		return err
	}
	oldHostname := address.TLSHostname
	if redirectAttempt != nil {
		redirectOptions := redirectAttempt.GetTransportOptions()
		redirectAccessPoint := redirectAttempt.GetAccessPoint()
		newAddress := transport.Address{
			DialHost:         redirectOptions.Host,
			Port:             redirectOptions.Port,
			Protocol:         redirectOptions.Protocol,
			TLSHostname:      redirectAccessPoint.Host,
			PreviousHostname: oldHostname,
			HTTPSProxy:       address.HTTPSProxy,
			HTTPSProxyPort:   address.HTTPSProxyPort,
		}
		ns.ntAdapter.Disconnect()
		ns.connected = false
		// The redirect DESCRIPTION can override transport settings such as TLS,
		// timeouts, and socket buffers. Keep negotiated Oracle Net state, but
		// rebuild the adapter from this selected redirect attempt.
		ns.sAtts.setFrom(redirectOptions)
		attributes, err := ns.sAtts.prepare(redirectOptions.Protocol)
		if err != nil {
			return err
		}
		if redirectOptions.Protocol != driverCommon.ProtocolTCP && redirectOptions.Protocol != driverCommon.ProtocolTCPS {
			return common.NewOracleError(oracleErrors.InvalidNetworkContextExpectedValue, nil, "protocol", "TCP or TCPS", redirectOptions.Protocol)
		}
		ns.ntAdapter = transport.ReconfigureAdapter(ns.ntAdapter, redirectOptions.Protocol, attributes, TCP_DEFAULT_PORT)
		ns.effectiveConfig = redirectAttempt.GetEffectiveConfig()
		if ns.attempt != nil {
			ns.attempt.ReplaceEffectiveConfig(ns.effectiveConfig)
		}
		err = ns.transportConnect(ctx, newAddress)
		if err != nil {
			return err
		}
		ns.connected = true
		connectPkt := &connectPacket{}
		//initializes sndDatapkt with SDU size
		ns.sndBuf = make([]byte, ns.sAtts.sessionSDU())
		ns.sndDatapkt.marshal(ns.sndBuf, ns.sAtts, 0)
		connectPkt.marshal(redirectConnectData, ns.sAtts, NSPFRDR)
		err = ns.sendConnect(ctx, connectPkt)
		if err != nil {
			return err
		}
		return nil // continue the loop
	}
	return common.NewOracleError(oracleErrors.RedirectAddressMissing, nil)
}

// resolveRedirectAttempt turns the listener's redirect descriptor into the
// first resolved attempt. The redirect packet's CONNECT_DATA is handled by
// handleRedirect separately because it may be carried outside the descriptor.
func (ns *networkSession) resolveRedirectAttempt(ctx context.Context, descriptor, connectionID string) (*oracleconfig.ConnectionAttempt, error) {
	strategy, err := oracleconfig.HandleRedirectDsn(descriptor, ns.effectiveConfig)
	if err != nil {
		return nil, err
	}
	iterator, err := strategy.NewConnectionAttemptIterator(ctx, connectionID)
	if err != nil {
		return nil, err
	}
	attempt, err := iterator.Next()
	if err == io.EOF {
		return nil, common.NewOracleError(oracleErrors.RedirectAddressMissing, nil)
	}
	if err != nil {
		return nil, err
	}
	return attempt, nil
}

func (ns *networkSession) handleResend(ctx context.Context, p *resendPacket, connectPkt *connectPacket) error {
	if p.hdr.flags&NSPFSRN != 0 {
		tlsAdapter, ok := ns.ntAdapter.(interface{ TLSReneg() })
		/*
			Oracle uses that flag on resend packets (NSPTRS) to tell the client
			"please renegotiate the TLS session" essentially a server-side TLS renegotiation request.
			In normal operation it should only come back when you're connected over TCPS, because there's
			nothing to renegotiate on plain TCP. However, since the packet header is remote-controlled,
			a hostile listener could flip the bit even on a TCP session, which is why we now treat it as
			an error when there's no TLS-capable adapter behind the session.
		*/
		if !ok {
			return common.NewOracleError(oracleErrors.TLSRenegotiationUnsupported, nil)
		}
		tlsAdapter.TLSReneg()
	}
	err := ns.sendConnect(ctx, connectPkt)
	if err != nil {
		ns.Disconnect(ctx, 0)
		return err
	}
	return nil // continue the loop
}
func (ns *networkSession) connect(ctx context.Context, address transport.Address, request connectRequest) error {
	var err error
	if common.OdlT("NS").Enabled(context.Background(), common.OlDebug) {
		common.OdlT("NS").Debug("connect", "address", address.String(), "request", request.String())
	}
	err = ns.transportConnect(ctx, address)
	if err != nil {
		return err
	}
	connectPkt := &connectPacket{}
	connectPkt.marshal(request.descriptor, ns.sAtts, NO_HEADER_FLAGS)
	err = ns.sendConnect(ctx, connectPkt)
	if err != nil {
		if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
			return disconnectErr
		}
		return err
	}
	for {
		pkt, err := ns.recvPacket(ctx)
		if err != nil {
			if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
				return disconnectErr
			}
			return err
		}
		switch p := pkt.(type) {
		case *acceptPacket:
			err = ns.handleAccept(ctx, p)
			if err != nil {
				if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
					return disconnectErr
				}
				return err
			}
			return nil
		case *refusePacket:
			err = ns.handleRefuse(ctx, p, address, request.connectionID, request.errorData)
			if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
				return disconnectErr
			}
			return err
		case *redirectPacket:
			err = ns.handleRedirect(ctx, p, address, request.connectionID, request.descriptor)
			if err != nil {
				if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
					return disconnectErr
				}
				return err
			}
		case *resendPacket:
			ns.resendCount++
			if ns.resendCount > maxResendCount {
				if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
					return disconnectErr
				}
				return common.NewOracleError(oracleErrors.NetworkRetryLimitExceeded, nil, "resends", maxResendCount)
			}
			err = ns.handleResend(ctx, p, connectPkt)
			if err != nil {
				if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
					return disconnectErr
				}
				return err
			}
		default:
			if disconnectErr := ns.Disconnect(ctx, 0); disconnectErr != nil {
				return disconnectErr
			}
			return common.NewOracleError(oracleErrors.UnexpectedConnectResponse, nil)
		}
	}
}

// ConnectToAttempt opens the transport and sends the Oracle Net CONNECT packet
// for one fully resolved connection attempt.
//
// Input:
//   - ctx: context controlling transport establishment and cancellation.
//   - attempt: resolved endpoint, connection identifier, effective transport
//     settings, and connect data selected by ConnectionAttemptIterator.
//
// Output:
//   - driverCommon.NetworkSession: open network session ready for the Oracle Net
//     handshake to continue.
//   - error: invalid attempt data, TLS preparation, or transport establishment error.
func ConnectToAttempt(ctx context.Context, attempt *oracleconfig.ConnectionAttempt) (driverCommon.NetworkSession, error) {

	// Step 1: initialize network attributes from the resolved attempt so TLS,
	// timeouts, buffers, compression, and proxy settings match the chosen target.
	options := attempt.GetTransportOptions()
	ns := newNetworkSession()
	ns.effectiveConfig = attempt.GetEffectiveConfig()
	ns.attempt = attempt
	ns.sAtts = newSessionAtts()
	ns.sAtts.setFrom(options)
	attributes, err := ns.sAtts.prepare(options.Protocol)
	if err != nil {
		return nil, err
	}
	if options.Protocol == driverCommon.ProtocolTCP {
		ns.ntAdapter = transport.NewNTTCP(attributes, TCP_DEFAULT_PORT)
	} else if options.Protocol == driverCommon.ProtocolTCPS {
		ns.ntAdapter = transport.NewNTTCPS(attributes)
	}

	// Step 2: serialize CONNECT_DATA from this resolved attempt and add the
	// generated client and connection identifiers without reparsing its descriptor.
	request := connectRequest{
		descriptor: []byte(attempt.GetConnectDescriptorWithClientInfo(
			sanitizeCIDValue(common.ProgramName),
			sanitizeCIDValue(common.HostName),
			sanitizeCIDValue(common.UserName),
		)),
		connectionID: attempt.GetConnectionID(),
		errorData:    refusalDataFromAttempt(attempt),
	}

	// Step 3: construct the socket destination from the same attempt and open
	// the transport. The descriptor and socket therefore refer to one target.
	accessPoint := attempt.GetAccessPoint()
	port := options.Port
	if port == 0 {
		port = TCP_DEFAULT_PORT
	}
	address := transport.Address{
		DialHost:       options.Host,
		Port:           port,
		Protocol:       options.Protocol,
		TLSHostname:    accessPoint.Host,
		HTTPSProxy:     options.HTTPSProxy,
		HTTPSProxyPort: options.HTTPSProxyPort,
	}

	common.OdlT("NSPROTOCOL").Debug("connecting", "address", address)

	if err := ns.connect(ctx, address, request); err != nil {
		return nil, err
	}
	return ns, nil
}

// SendConnect sends the NSPTCN connect packet
func (ns *networkSession) sendConnect(ctx context.Context, connectPkt *connectPacket) error {

	err := ns.SendPacket(ctx, connectPkt.buf)
	if err != nil {
		return err
	}
	if connectPkt.overflow {
		err = ns.Send(ctx, connectPkt.connectData, 0, connectPkt.connectDataLen)
		if err != nil {
			return err
		}
	}
	return nil
}

// recvPacket receives a packet from the network and returns its unmarshaled struct.
func (ns *networkSession) recvPacket(ctx context.Context) (any, error) {
retry:
	ns.cancelMu.Lock()
	if ns.cancelState == cancellationAwaitingTTC && ns.cancelCtx != nil {
		ctx = ns.cancelCtx
	}
	ns.cancelMu.Unlock()
	handled, err := ns.handlePendingCancellation(ctx)
	if err != nil {
		return nil, err
	}
	if handled {
		goto retry
	}

	// Handle pending packet from inband notification check
	if ns.pendingPacket != nil {
		buf := ns.pendingPacket
		ns.pendingPacket = nil
		hdr := &header{}
		err := hdr.unmarshal(buf, ns.sAtts, nil)
		if err != nil {
			return nil, err
		}
		packet, err := ns.processPacket(buf, hdr)
		if _, ok := packet.(*dataPacket); ok {
			ns.finishCancellation()
		}
		return packet, err
	}

	if ns.sndDatapkt.offset > NSPDADAT { /* Flush any data left in send buffer */
		err := ns.sndDatapkt.Prepare2Send(0, ns.sAtts)
		if err != nil {
			return nil, err
		}
		err = ns.SendPacket(ctx, ns.sndDatapkt.buf[:ns.sndDatapkt.offset])
		if err != nil {
			return nil, err
		}
		ns.sndDatapkt.Reset()
	}
	if !ns.beginRead() {
		goto retry
	}
	const PACKET_HEADER_SIZE = 8
	var packetLen int
	//read packet header first
	n, err := ns.ntAdapter.Receive(ctx, ns.rcvBuf, PACKET_HEADER_SIZE)
	if err != nil {
		ns.endRead()
		return nil, err
	}
	// get packetLen
	if ns.sAtts.largeSDU {
		packetLen = int(binary.BigEndian.Uint32(ns.rcvBuf[0:4]))
	} else {
		packetLen = int(binary.BigEndian.Uint16(ns.rcvBuf[0:2]))
	}

	if packetLen < PACKET_HEADER_SIZE || packetLen > len(ns.rcvBuf) {
		ns.endRead()
		return nil, common.NewOracleError(oracleErrors.InvalidNetworkLength, nil, "packet", packetLen)
	}
	bodyLen := packetLen - PACKET_HEADER_SIZE
	if bodyLen > 0 {
		n, err = ns.ntAdapter.Receive(ctx, ns.rcvBuf[PACKET_HEADER_SIZE:packetLen], bodyLen)
		if err != nil {
			ns.endRead()
			return nil, err
		}
		if n != bodyLen {
			ns.endRead()
			return nil, common.NewOracleError(oracleErrors.InvalidNetworkExpectedLength, nil, "packet body", n, bodyLen)
		}
	}
	ns.endRead()
	buf := ns.rcvBuf[:packetLen]

	common.Odl.PacketDump(buf[0:packetLen])

	hdr := &header{}
	err = hdr.unmarshal(buf, ns.sAtts, nil)
	if err != nil {
		return nil, err
	}
	packet, err := ns.processPacket(buf, hdr)
	if err != nil {
		return nil, err
	}

	if ns.hasPendingCancellationWork() {
		var savedData []byte
		if data, ok := packet.(*dataPacket); ok {
			savedData = append([]byte(nil), data.buf[:data.len]...)
		}
		_, err := ns.handlePendingCancellation(ctx)
		if err != nil {
			return nil, err
		}
		if savedData != nil {
			ns.pendingPacket = savedData
		}
		goto retry
	}

	if hdr.typ == NSPTMK {
		ns.cancelMu.Lock()
		awaitingTTC := ns.cancelState == cancellationAwaitingTTC
		ns.cancelMu.Unlock()
		if ns.resetInProgress {
			return packet, nil
		}
		if awaitingTTC || (ns.isBreak && !ns.isReset) {
			if err := ns.Reset(ctx); err != nil {
				return nil, err
			}
			goto retry
		}
	}
	if _, ok := packet.(*dataPacket); ok {
		ns.finishCancellation()
	}
	return packet, nil
}

// processPacket processes a packet and returns its unmarshaled struct
func (ns *networkSession) processPacket(buf []byte, hdr *header) (any, error) {
	var packet packetUnmarshaller
	switch hdr.typ {
	case NSPTAC:
		packet = &acceptPacket{}
	case NSPTRF:
		packet = &refusePacket{}
	case NSPTRD:
		packet = &redirectPacket{}
	case NSPTRS:
		packet = &resendPacket{}
	case NSPTMK:
		packet = &markerPacket{}
	case NSPTCNL:
		packet = ns.controlPkt
	// NSPTDA is an Oracle Net DATA packet; its payload begins at NSPDADAT.
	case NSPTDA:
		if int(hdr.packetLength) < NSPDADAT {
			return nil, common.NewOracleError(oracleErrors.InvalidNetworkContextExpectedLength, nil, "packet", "NSPTDA", hdr.packetLength, NSPDADAT)
		}
		flags := binary.BigEndian.Uint16(buf[NSPDAFLG:])
		if ns.sAtts.networkCompressionEnabled && flags&NSPDAFCMP != 0 {
			// NSPDAFCMP applies only to the payload; keep the wire header intact.
			header := append([]byte(nil), buf[:NSPDADAT]...)
			payload := buf[NSPDADAT:]
			var r io.ReadCloser
			var err error
			PrintPacket(payload, 0, len(payload))
			if ns.sAtts.firstRecvCompressedPacket {
				// Oracle Net uses zlib Z_SYNC_FLUSH framing: the first packet has a
				// zlib wrapper and later packets use raw DEFLATE.
				r, err = zlib.NewReader(bytes.NewReader(payload))
				ns.sAtts.firstRecvCompressedPacket = false
			} else {
				r = flate.NewReader(bytes.NewReader(payload))
			}
			if err != nil {
				common.Odl.Error("failed to initialize network decompression", "algorithm", "zlib", "error", err, "payload-length", len(payload))
				return nil, common.NewOracleError(oracleErrors.NetworkDecompressionFailed, err, "zlib")
			}
			decompressed, err := io.ReadAll(r)
			closeErr := r.Close()
			syncFlush := bytes.HasSuffix(payload, []byte{0, 0, 0xff, 0xff})
			// Oracle Net packets end a continuing zlib/DEFLATE stream with a
			// SYNC_FLUSH marker, not a final stream marker. Go reports
			// io.ErrUnexpectedEOF for that valid packet boundary. Any other
			// unexpected EOF is a truncated packet.
			if err != nil && (!errors.Is(err, io.ErrUnexpectedEOF) || !syncFlush) {
				common.Odl.Error("failed to decompress network packet", "algorithm", "zlib", "error", err, "payload-length", len(payload), "sync-flush", syncFlush)
				return nil, common.NewOracleError(oracleErrors.NetworkDecompressionFailed, err, "zlib")
			}
			if closeErr != nil && (!errors.Is(closeErr, io.ErrUnexpectedEOF) || !syncFlush) {
				common.Odl.Error("failed to close network decompressor", "algorithm", "zlib", "error", closeErr, "payload-length", len(payload), "sync-flush", syncFlush)
				return nil, common.NewOracleError(oracleErrors.NetworkDecompressionFailed, closeErr, "zlib")
			}
			buf = append(header, decompressed...)
			// The payload size changed, so update the packet length and remove its compression flag
			// before the normal data-packet unmarshal path reads the packet.
			if ns.sAtts.largeSDU {
				binary.BigEndian.PutUint32(buf[:4], uint32(len(buf)))
			} else {
				binary.BigEndian.PutUint16(buf[:2], uint16(len(buf)))
			}
			binary.BigEndian.PutUint16(buf[NSPDAFLG:], flags&^NSPDAFCMP)
			hdr.unmarshal(buf, ns.sAtts, nil)
		}
		packet = ns.rcvDatapkt
	default:
		return nil, common.NewOracleError(oracleErrors.InvalidNetworkValue, nil, "packet type", hdr.typ)
	}
	err := packet.unmarshal(buf, ns.sAtts, hdr)
	if err != nil {
		return nil, err
	}
	if hdr.typ == NSPTMK {
		p := packet.(*markerPacket)
		common.Odl.Finest("marker packet received", "marker-type", p.markerType, "data", p.data)
		switch p.markerType {
		case NSPMKTD0:
			ns.isBreak = true
		case NSPMKTD1:
			ns.isBreak = true
			if p.data == NIQRMARK {
				ns.isReset = true
			}
		}
	}
	return packet, nil
}

// SendPacket sends a packet with optional compression
func (ns *networkSession) SendPacket(ctx context.Context, buf []byte) error {
	PrintPacket(buf, 0, len(buf))
	if len(buf) < PACKET_HEADER_SIZE {
		return common.NewOracleError(oracleErrors.InvalidNetworkExpectedLength, nil, "packet buffer", len(buf), PACKET_HEADER_SIZE)
	}
	if ns.sAtts.networkCompressionEnabled && len(buf) > ns.sAtts.networkCompressionThreshold && buf[4] == NSPTDA {
		if len(buf) < NSPDADAT {
			return common.NewOracleError(oracleErrors.InvalidNetworkContextExpectedLength, nil, "packet", "NSPTDA", len(buf), NSPDADAT)
		}
		// Only data-packet payloads above the negotiated threshold may be compressed.
		header := append([]byte(nil), buf[:NSPDADAT]...)
		payload := buf[NSPDADAT:]
		var (
			compressed bytes.Buffer
			err        error
		)
		if ns.sAtts.firstSendCompressedPacket {
			// Start the stream with zlib framing; later packets use raw DEFLATE.
			zw, zErr := zlib.NewWriterLevel(&compressed, zlib.DefaultCompression)
			if zErr != nil {
				common.Odl.Error("failed to initialize network compression", "algorithm", "zlib", "error", zErr, "payload-length", len(payload))
				return zErr
			}
			if _, err = zw.Write(payload); err == nil {
				err = zw.Flush()
			}
		} else {
			fw, fErr := flate.NewWriter(&compressed, flate.DefaultCompression)
			if fErr != nil {
				common.Odl.Error("failed to initialize network compression", "algorithm", "deflate", "error", fErr, "payload-length", len(payload))
				return fErr
			}
			if _, err = fw.Write(payload); err == nil {
				err = fw.Flush()
			}
		}

		if err != nil {
			common.Odl.Error("failed to compress network packet", "algorithm", "zlib", "error", err, "payload-length", len(payload))
			return common.NewOracleError(oracleErrors.NetworkCompressionFailed, err, "zlib")
		}
		compressedBytes := compressed.Bytes()
		if len(compressedBytes) < len(payload) {
			// Use compression only if it makes the payload smaller.
			if ns.sAtts.firstSendCompressedPacket {
				ns.sAtts.firstSendCompressedPacket = false
			}
			buf = append(header, compressedBytes...)
			// Mark the data flags as compressed, then publish the new length.
			flags := binary.BigEndian.Uint16(buf[NSPDAFLG:])
			binary.BigEndian.PutUint16(buf[NSPDAFLG:], flags|NSPDAFCMP)
			if ns.sAtts.largeSDU {
				binary.BigEndian.PutUint32(buf[:4], uint32(len(buf)))
			} else {
				binary.BigEndian.PutUint16(buf[:2], uint16(len(buf)))
			}
		}
	}
	return ns.ntAdapter.Send(ctx, buf)
}

// Send transmits the provided user data (userBuf) starting from the given offset for the specified length.
// It handles breaking the data into packets if necessary, using the send data packet (sndDatapkt) for buffering.
func (ns *networkSession) Send(ctx context.Context, userBuf []byte, offset, len int) error {
	stop, err := ns.prepareMainSend(ctx)
	if err != nil {
		return err
	}
	if stop {
		return nil
	}
	if len <= 0 {
		return nil
	}
	bytesCopied := 0
	// Check if the current send packet has available space (offset < BufLen) to accommodate more data
	// without needing to send the packet immediately. If true, fill the buffer with as much user data
	// as possible, update lengths and offsets, and continue processing any remaining data in subsequent iterations.
	if ns.sndDatapkt.offset < ns.sndDatapkt.bufLen {
		bytesCopied = ns.sndDatapkt.FillBuf(userBuf, offset, len)
		len -= bytesCopied
		offset += bytesCopied
	}
	for len > 0 {
		err = ns.sndDatapkt.Prepare2Send(0, ns.sAtts)
		if err != nil {
			return err
		}
		err = ns.SendPacket(ctx, ns.sndDatapkt.buf)
		ns.sndDatapkt.Reset()
		if err != nil {
			return err
		}
		stop, err = ns.prepareMainSend(ctx)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
		bytesCopied = ns.sndDatapkt.FillBuf(userBuf, offset, len)
		len -= bytesCopied
		offset += bytesCopied
	}
	return nil
}

// Reset resets the connection
func (ns *networkSession) Reset(ctx context.Context) error {
	if ns.resetInProgress {
		return nil
	}
	ns.resetInProgress = true
	defer func() { ns.resetInProgress = false }()

	var markerPkt = &markerPacket{}
	if ns.breakPosted {
		err := markerPkt.marshal(nil, ns.sAtts, NIQBMARK)
		if err != nil {
			return err
		}
		err = ns.SendPacket(ctx, markerPkt.buf)
		if err != nil {
			return err
		}
		ns.breakPosted = false
	}
	err := markerPkt.marshal(nil, ns.sAtts, NIQRMARK)
	if err != nil {
		return err
	}
	err = ns.SendPacket(ctx, markerPkt.buf)
	common.Odl.Fine("Reset packet sent")
	if err != nil {
		common.Odl.Error("An error occurred while sending reset", "error", err)
		return err
	}
	for !ns.isReset {
		_, err := ns.recvPacket(ctx)
		if err != nil {
			common.Odl.Error("An error occurred while receiving packet", "error", err)
			return err
		}
	}
	//reset sndDatapkt
	ns.sndDatapkt.Reset()
	ns.rcvDatapkt.offset = NSPDADAT
	ns.rcvDatapkt.len = ns.rcvDatapkt.offset
	//set break/reset as false
	ns.isBreak = false
	ns.isReset = false
	common.Odl.Fine("End of break-reset")
	return nil
}

// Disconnect
func (ns *networkSession) Disconnect(ctx context.Context, flags int) error {
	if !ns.connected {
		if ns.ntAdapter != nil {
			if cleaner, ok := ns.ntAdapter.(interface{ Clear() }); ok {
				cleaner.Clear()
			}
			disconnectErr := ns.ntAdapter.Disconnect()
			ns.ntAdapter = nil
			return disconnectErr
		}
		return nil
	}
	ns.connected = false
	var err error
	if flags&driverCommon.NSFIMM == 0 {
		if prepareErr := ns.sndDatapkt.Prepare2Send(NSPDAFEOF, ns.sAtts); prepareErr != nil {
			err = prepareErr
		} else if sendErr := ns.SendPacket(ctx, ns.sndDatapkt.buf); sendErr != nil {
			err = sendErr
		}
	}
	if cleaner, ok := ns.ntAdapter.(interface{ Clear() }); ok {
		cleaner.Clear()
	}
	disconnectErr := ns.ntAdapter.Disconnect()
	ns.ntAdapter = nil
	if err != nil {
		return err
	}
	return disconnectErr
}

func (ns *networkSession) CheckInbandNotification() bool {
	// Control packet already read
	if ns.controlPkt.errno != 0 {
		if ns.controlPkt.isNotification {
			ns.controlPkt.Clear() //reset
			return true
		}
		ns.controlPkt.Clear() //reset
		return false

	}
	// Short timeout for header
	ctxHeader, cancelHeader := context.WithTimeout(common.BackgroundContext, 50*time.Microsecond)
	defer cancelHeader()
	// Read header
	n, err := ns.ntAdapter.Receive(ctxHeader, ns.rcvBuf, PACKET_HEADER_SIZE)
	if err != nil || n != PACKET_HEADER_SIZE {
		return false // Timeout
	}
	// Get packet length
	var packetLen int
	if ns.sAtts.largeSDU {
		packetLen = int(binary.BigEndian.Uint32(ns.rcvBuf[0:4]))
	} else {
		packetLen = int(binary.BigEndian.Uint16(ns.rcvBuf[0:2]))
	}

	// Longer timeout for body to avoid inconsistent state
	bodyLen := packetLen - PACKET_HEADER_SIZE
	if bodyLen > 0 {
		ctxBody, cancelBody := context.WithTimeout(common.BackgroundContext, 10*time.Second)
		defer cancelBody()
		n, errBody := ns.ntAdapter.Receive(ctxBody, ns.rcvBuf[PACKET_HEADER_SIZE:], bodyLen)
		if errBody != nil || n < bodyLen {
			return false
		}
	}

	// Full packet; unmarshal header
	buf := ns.rcvBuf[:packetLen]
	hdr := &header{}
	if err := hdr.unmarshal(buf, ns.sAtts, nil); err != nil {
		return false
	}

	if hdr.typ == NSPTCNL {
		ns.controlPkt.unmarshal(buf, ns.sAtts, hdr)
		if ns.controlPkt.isNotification {
			ns.controlPkt.Clear() //reset
			return true
		}
		ns.controlPkt.Clear()
		return false
	} else {
		// Push back
		ns.pendingPacket = make([]byte, packetLen)
		copy(ns.pendingPacket, buf)
		return false
	}
}
func PrintPacket(buf []byte, offset, length int) {

}
