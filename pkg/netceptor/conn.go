package netceptor

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"sync"
	"time"

	"github.com/ansible/receptor/pkg/logger"
	"github.com/ansible/receptor/pkg/utils"
	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/qlog"
)

// MaxIdleTimeoutForQuicConnections for quic connections. The default is 30 which we have replicated here.
// This value is set on both Dial and Listen connections as the quic library would take the smallest of either connection.
var MaxIdleTimeoutForQuicConnections = 30 * time.Second

// KeepAliveForQuicConnections is variablized to enable testing of the timeout.
// If you are doing a heartbeat your connection wont timeout without severing the connection i.e. firewall.
// Having this variablized allows the tests to set KeepAliveForQuicConnections = False so that things will properly fail.
var KeepAliveForQuicConnections = true

// QuicListenerAdapter adapts *quic.Listener to QuicListenerForListener interface.
// This allows real QUIC listeners to work with our interface while enabling test mocking.
type QuicListenerAdapter struct {
	*quic.Listener
}

func (a *QuicListenerAdapter) Accept(ctx context.Context) (QuicConnectionForConn, error) {
	conn, err := a.Listener.Accept(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to accept connection: %w", err)
	}

	return &QuicConnAdapter{Conn: conn}, nil
}

// QuicConnAdapter adapts *quic.Conn to QuicConnectionForConn interface.
type QuicConnAdapter struct {
	*quic.Conn
}

func (a *QuicConnAdapter) AcceptStream(ctx context.Context) (QuicStreamForConn, error) {
	stream, err := a.Conn.AcceptStream(ctx)

	return stream, err
}

func (a *QuicConnAdapter) OpenStreamSync(ctx context.Context) (QuicStreamForConn, error) {
	stream, err := a.Conn.OpenStreamSync(ctx)

	return stream, err
}

// Compile-time verification that adapters satisfy their interfaces.
var (
	_ QuicListenerForListener = (*QuicListenerAdapter)(nil)
	_ QuicConnectionForConn   = (*QuicConnAdapter)(nil)
)

type AcceptResult struct {
	Conn net.Conn
	Err  error
}

// Listener implements the net.Listener interface via the Receptor network.
type Listener struct {
	s          *Netceptor
	pc         PacketConner
	ql         QuicListenerForListener
	AcceptChan chan *AcceptResult
	DoneChan   chan struct{}
	doneOnce   *sync.Once
}

func NewListener(s *Netceptor, pc PacketConner, ql QuicListenerForListener, acceptChan chan *AcceptResult, doneChan chan struct{}, doneOnce *sync.Once) *Listener {
	return &Listener{
		s:          s,
		pc:         pc,
		ql:         ql,
		AcceptChan: acceptChan,
		DoneChan:   doneChan,
		doneOnce:   doneOnce,
	}
}

// Internal implementation of Listen and ListenAndAdvertise.
func (s *Netceptor) listen(ctx context.Context, service string, tlscfg *tls.Config, advertise bool, adTags map[string]string) (*Listener, error) {
	if len(service) > 8 {
		return nil, fmt.Errorf("service name %s too long", service)
	}
	if service == "" {
		service = s.GetEphemeralService()
	}
	s.listenerLock.Lock()
	defer s.listenerLock.Unlock()
	_, isReserved := s.reservedServices[service]
	_, isListening := s.listenerRegistry[service]
	if isReserved || isListening {
		return nil, fmt.Errorf("service %s is already listening", service)
	}
	_ = s.AddNameHash(service)
	var connType byte
	if tlscfg == nil {
		connType = ConnTypeStream
		tlscfg = generateServerTLSConfig()
	} else {
		connType = ConnTypeStreamTLS
		tlscfg = tlscfg.Clone()
		tlscfg.NextProtos = []string{"netceptor"}
		if tlscfg.ClientAuth == tls.RequireAndVerifyClientCert {
			tlscfg.GetConfigForClient = s.GetConfigForClientOverride(tlscfg)
		}
	}
	pc := &PacketConn{
		s:            s,
		localService: service,
		recvChan:     make(chan *MessageData),
		advertise:    advertise,
		adTags:       adTags,
		connType:     connType,
		hopsToLive:   s.maxForwardingHops,
	}
	pc.StartUnreachable()
	s.Logger.Debug("%s added service %s to listener registry", s.nodeID, service)
	s.listenerRegistry[service] = pc
	cfg := &quic.Config{
		Tracer:                  qlog.DefaultConnectionTracer,
		HandshakeIdleTimeout:    15 * time.Second,
		MaxIdleTimeout:          MaxIdleTimeoutForQuicConnections,
		Allow0RTT:               true,
		DisablePathMTUDiscovery: false,
	}
	statelessResetKey := make([]byte, 32)
	rand.Read(statelessResetKey)
	tr := quic.Transport{
		Conn:              pc,
		StatelessResetKey: (*quic.StatelessResetKey)(statelessResetKey),
	}
	_ = os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "1")
	ql, err := tr.Listen(tlscfg, cfg)
	if err != nil {
		return nil, err
	}
	if advertise {
		s.AddLocalServiceAdvertisement(service, connType, adTags)
	}
	doneChan := make(chan struct{})
	go func() {
		select {
		case <-s.context.Done():
			_ = ql.Close()
		case <-ctx.Done():
			_ = ql.Close()
		case <-doneChan:
			return
		}
	}()
	acceptChan := make(chan *AcceptResult)
	syncOnce := &sync.Once{}
	// Wrap the real QUIC listener in an adapter for interface compatibility
	adaptedListener := &QuicListenerAdapter{Listener: ql}
	li := NewListener(s, pc, adaptedListener, acceptChan, doneChan, syncOnce)

	go li.AcceptLoop(ctx)

	return li, nil
}

func (s *Netceptor) GetConfigForClientOverride(tlscfg *tls.Config) func(*tls.ClientHelloInfo) (*tls.Config, error) {
	return func(hi *tls.ClientHelloInfo) (*tls.Config, error) {
		// Without a connection there is no peer to verify against, so fail
		// closed rather than returning a config that skips the Receptor
		// certificate checks.
		if hi.Conn == nil {
			return nil, fmt.Errorf("TLS client hello without a connection")
		}
		remoteAddr := hi.Conn.RemoteAddr()
		if remoteAddr == nil {
			return nil, fmt.Errorf("TLS client hello without a remote address")
		}
		// Compute the peer log fields once: when the peer is a Netceptor node
		// this yields remote_id, otherwise remote_addr. The expected hostname
		// then reuses the same address string rather than formatting it again.
		peerFields := peerLogFields(remoteAddr)
		remoteNode, ok := peerFields[logger.FieldRemoteID]
		if !ok {
			var err error
			remoteNode, _, err = utils.AddressToHostPort(peerFields[logger.FieldRemoteAddr])
			if err != nil {
				return nil, err
			}
		}
		// tlscfg is shared by every connection on this listener, but the
		// VerifyPeerCertificate closure below is built from this peer's
		// address. Clone so concurrent handshakes cannot race on the config or
		// inherit another peer's callback, and clear GetConfigForClient on the
		// copy because it is final for this connection.
		clientTLSCfg := tlscfg.Clone()
		clientTLSCfg.GetConfigForClient = nil
		clientTLSCfg.VerifyPeerCertificate = ReceptorVerifyFunc(tlscfg, [][]byte{}, remoteNode, ExpectedHostnameTypeReceptor, VerifyClient, s.Logger.WithExtraSuffix(peerFields)) //nolint:gosec // G123: custom peer verification is intentional

		return clientTLSCfg, nil
	}
}

// Listen returns a stream listener compatible with Go's net.Listener.
// If service is blank, generates and uses an ephemeral service name.
func (s *Netceptor) Listen(service string, tlscfg *tls.Config) (*Listener, error) {
	return s.listen(s.context, service, tlscfg, false, nil)
}

// ListenAndAdvertise listens for stream connections on a service and also advertises it via broadcasts.
func (s *Netceptor) ListenAndAdvertise(service string, tlscfg *tls.Config, tags map[string]string) (*Listener, error) {
	return s.listen(s.context, service, tlscfg, true, tags)
}

func (li *Listener) SendResult(ctx context.Context, conn net.Conn, err error) {
	// Check cancellation first
	select {
	case <-ctx.Done():
		return
	case <-li.DoneChan:
		return
	default:
	}

	// Then try to send
	select {
	case li.AcceptChan <- &AcceptResult{Conn: conn, Err: err}:
	case <-ctx.Done():
	case <-li.DoneChan:
	}
}

// AcceptLoop continuously accepts incoming QUIC connections.
// Connections may have RemoteAddr as either Receptor Addr type or other net.Addr implementations (like net.TCPAddr).
// Both types require lifecycle management to prevent context leaks.
func (li *Listener) AcceptLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-li.DoneChan:
			return
		default:
		}
		qc, err := li.ql.Accept(ctx)
		select {
		case <-li.DoneChan:
			return
		default:
		}
		if err != nil {
			li.SendResult(ctx, nil, err)

			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			qs, err := qc.AcceptStream(ctx)
			select {
			case <-li.DoneChan:
				_ = qc.CloseWithError(500, "Listener Closed")

				return
			default:
			}
			if os.IsTimeout(err) {
				_ = qc.CloseWithError(500, "Accept Timeout")

				return
			} else if err != nil {
				_ = qc.CloseWithError(500, fmt.Sprintf("AcceptStream Error: %s", err.Error()))
				li.SendResult(ctx, nil, err)

				return
			}
			buf := make([]byte, 1)
			n, err := qs.Read(buf)
			if err != nil {
				_ = qc.CloseWithError(500, fmt.Sprintf("Read Error: %s", err.Error()))
				li.SendResult(ctx, nil, err)

				return
			}
			if n != 1 || buf[0] != 0 {
				_ = qc.CloseWithError(500, "Read Data Error")
				li.SendResult(ctx, nil, fmt.Errorf("stream failed to initialize"))

				return
			}
			doneChan := make(chan struct{}, 1)
			connCtx, connCancel := context.WithCancel(li.s.context)
			conn := &Conn{
				s:        li.s,
				pc:       li.pc,
				qc:       qc,
				qs:       qs,
				doneChan: doneChan,
				doneOnce: &sync.Once{},
				ctx:      connCtx,
			}
			// Receptor Addr connections can be monitored for unreachable service; other types cannot
			rAddr, ok := conn.RemoteAddr().(Addr)
			if ok {
				go MonitorUnreachable(li.pc, doneChan, rAddr, connCancel)
			} else {
				li.s.Logger.Debug("Remote address is not a Receptor address, skipping unreachable monitoring")
			}
			go func() {
				defer connCancel()
				select {
				case <-li.DoneChan:
					_ = conn.Close()
				case <-connCtx.Done():
					_ = conn.Close()
				case <-doneChan:
					return
				}
			}()
			// Send connection to caller. The lifecycle goroutine will cancel connCtx when the connection ends.
			li.SendResult(ctx, conn, err)
		}()
	}
}

// Accept accepts a connection via the listener.
func (li *Listener) Accept() (net.Conn, error) {
	select {
	case ar := <-li.AcceptChan:
		if ar == nil {
			return nil, fmt.Errorf("listener accept channel closed")
		} else {
			return ar.Conn, ar.Err
		}
	case <-li.DoneChan:
		return nil, fmt.Errorf("listener done channel closed")
	}
}

// Close closes the listener.
func (li *Listener) Close() error {
	li.doneOnce.Do(func() {
		close(li.DoneChan)
	})
	perr := li.pc.Close()
	if qerr := li.ql.Close(); qerr != nil {
		return qerr
	}

	return perr
}

// Addr returns the local address of this listener.
func (li *Listener) Addr() net.Addr {
	return li.pc.LocalAddr()
}

// Conn implements the net.Conn interface via the Receptor network.
type Conn struct {
	s        *Netceptor
	pc       PacketConner
	qc       QuicConnectionForConn
	qs       QuicStreamForConn
	doneChan chan struct{}
	doneOnce *sync.Once
	ctx      context.Context
}

// NewConn constructs a new Conn instance, so that the test package can create one.
func NewConn(s *Netceptor, pc PacketConner, qc QuicConnectionForConn, qs QuicStreamForConn, doneChan chan struct{}, doneOnce *sync.Once, ctx context.Context) *Conn {
	conn := &Conn{
		s:        s,
		pc:       pc,
		qc:       qc,
		qs:       qs,
		doneChan: doneChan,
		doneOnce: doneOnce,
		ctx:      ctx,
	}

	return conn
}

// Dial returns a stream connection compatible with Go's net.Conn.
func (s *Netceptor) Dial(node string, service string, tlscfg *tls.Config) (*Conn, error) {
	return s.DialContext(context.Background(), node, service, tlscfg)
}

// DialContext is like Dial but uses a context to allow timeout or cancellation.
func (s *Netceptor) DialContext(ctx context.Context, node string, service string, tlscfg *tls.Config) (*Conn, error) {
	_ = s.AddNameHash(node)
	_ = s.AddNameHash(service)
	// Create a dedicated packet connection owned by this dial.
	pc, err := s.ListenPacket("")
	if err != nil {
		return nil, err
	}
	rAddr := s.NewAddr(node, service)
	cfg := &quic.Config{
		Tracer:                  qlog.DefaultConnectionTracer,
		HandshakeIdleTimeout:    15 * time.Second,
		MaxIdleTimeout:          MaxIdleTimeoutForQuicConnections,
		Allow0RTT:               true,
		DisablePathMTUDiscovery: false,
	}

	if KeepAliveForQuicConnections {
		cfg.KeepAlivePeriod = MaxIdleTimeoutForQuicConnections / 2
	}

	if tlscfg == nil {
		tlscfg = generateClientTLSConfig(s.NodeID())
	} else {
		tlscfg = tlscfg.Clone()
		tlscfg.NextProtos = []string{"netceptor"}
	}
	okChan := make(chan struct{})
	closeOnce := sync.Once{}
	pcClose := func() {
		closeOnce.Do(func() {
			_ = pc.Close()
		})
	}
	cctx, ccancel := context.WithCancel(ctx)
	// Close the packet connection if the dial fails or the node shuts down.
	go func() {
		select {
		case <-okChan:
			return
		case <-cctx.Done():
			pcClose()
		case <-s.context.Done():
			pcClose()
		}
	}()
	// Cancel the dial if the remote service becomes unreachable.
	doneChan := make(chan struct{}, 1)
	go MonitorUnreachable(pc, doneChan, rAddr, ccancel)
	_ = os.Setenv("QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING", "1")
	statelessResetKey := make([]byte, 32)
	rand.Read(statelessResetKey)
	// Dial QUIC over the packet connection.
	tr := quic.Transport{
		Conn:              pc,
		StatelessResetKey: (*quic.StatelessResetKey)(statelessResetKey),
	}
	qc, err := tr.Dial(cctx, rAddr, tlscfg, cfg)
	if err != nil {
		close(okChan)
		pcClose()
		if cctx.Err() != nil {
			return nil, cctx.Err()
		}

		return nil, err
	}
	// Wrap the connection in an adapter for interface compatibility
	qcAdapted := &QuicConnAdapter{Conn: qc}
	qs, err := qcAdapted.OpenStreamSync(cctx)
	if err != nil {
		close(okChan)
		_ = qcAdapted.CloseWithError(500, err.Error())
		_ = pc.Close()
		if cctx.Err() != nil {
			return nil, cctx.Err()
		}

		return nil, err
	}
	// We need to write something to the stream to trigger the Accept() to happen
	_, err = qs.Write([]byte{0})
	if err != nil {
		close(okChan)
		_ = qs.Close()
		_ = pc.Close()
		if cctx.Err() != nil {
			return nil, cctx.Err()
		}

		return nil, err
	}
	close(okChan)
	// Release the stream and packet connection exactly once when the connection or node ends.
	// doneChan is not a teardown signal (Close() also closes it; CloseConnection() closes it
	// before QUIC). s.context.Done() is the only explicit node-shutdown path here: the dial
	// goroutine stops watching it after okChan closes, and QUIC only dies later via ReadFrom.
	go func() {
		select {
		case <-qcAdapted.Context().Done():
		case <-s.context.Done():
		}
		_ = qs.Close()
		_ = pc.Close()
	}()
	conn := NewConn(s, pc, qcAdapted, qs, doneChan, &sync.Once{}, cctx)

	return conn, nil
}

// monitorUnreachable receives unreachable messages from the underlying PacketConn, and ends the connection
// if the remote service has gone away.
func MonitorUnreachable(pc PacketConner, doneChan chan struct{}, remoteAddr Addr, cancel context.CancelFunc) {
	msgCh := pc.SubscribeUnreachable(doneChan)
	if msgCh == nil {
		cancel()

		return
	}
	// read from channel until closed
	for msg := range msgCh {
		if msg.Problem == ProblemServiceUnknown && msg.ToNode == remoteAddr.node && msg.ToService == remoteAddr.service {
			pc.GetLogger().Warning("remote service %s to node %s is unreachable", msg.ToService, msg.ToNode)
			cancel()
		}
	}
}

// Read reads data from the connection.
func (c *Conn) Read(b []byte) (n int, err error) {
	return c.qs.Read(b)
}

// CancelRead cancels a pending read operation.
func (c *Conn) CancelRead() {
	c.qs.CancelRead(499)
}

// Write writes data to the connection.
func (c *Conn) Write(b []byte) (n int, err error) {
	return c.qs.Write(b)
}

// Close closes the writer side of the connection.
func (c *Conn) Close() error {
	c.doneOnce.Do(func() {
		close(c.doneChan)
	})

	return c.qs.Close()
}

func (c *Conn) CloseConnection() error {
	c.doneOnce.Do(func() {
		close(c.doneChan)
	})
	remoteAddr := c.RemoteAddr()
	log := c.s.Logger
	if node, ok := remoteIDFromAddr(remoteAddr); ok {
		log = log.WithRemoteID(node)
	}
	log.Debug("closing connection from service %s to %s", c.pc.LocalService(), remoteAddr.String())

	return c.qc.CloseWithError(0, "normal close")
}

// LocalAddr returns the local address of this connection.
func (c *Conn) LocalAddr() net.Addr {
	return c.qc.LocalAddr()
}

// RemoteAddr returns the remote address of this connection.
func (c *Conn) RemoteAddr() net.Addr {
	return c.qc.RemoteAddr()
}

// SetDeadline sets both read and write deadlines.
func (c *Conn) SetDeadline(t time.Time) error {
	return c.qs.SetDeadline(t)
}

// SetReadDeadline sets the read deadline.
func (c *Conn) SetReadDeadline(t time.Time) error {
	return c.qs.SetReadDeadline(t)
}

// SetWriteDeadline sets the write deadline.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	return c.qs.SetWriteDeadline(t)
}

// Context returns the connection's context.
func (c *Conn) Context() context.Context {
	return c.ctx
}

const insecureCommonName = "netceptor-insecure-common-name"

// generateServerTLSConfig creates a TLS config with an auto-generated self-signed
// certificate for QUIC service-layer connections when no user-provided TLS
// configuration is specified.
//
// The generated certificate uses a marker CommonName ("netceptor-insecure-common-name")
// that the client-side callback (verifyServerCertificate) checks for. This ensures
// that auto-cert mode clients only connect to auto-cert mode servers.
//
// To use user-provided certificates, define a tls-server config and reference it
// via the tls field in control-service.
func generateServerTLSConfig() *tls.Config {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName: insecureCommonName,
		},
		NotBefore: time.Now().Add(-1 * time.Minute),
		NotAfter:  time.Now().Add(24 * time.Hour),
	}
	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		panic(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		panic(err)
	}

	return &tls.Config{
		Certificates:             []tls.Certificate{tlsCert},
		NextProtos:               []string{"netceptor"},
		MinVersion:               tls.VersionTLS12,
		PreferServerCipherSuites: true,
	}
}

func verifyServerCertificate(rawCerts [][]byte, _ [][]*x509.Certificate) error {
	for i := 0; i < len(rawCerts); i++ {
		cert, err := x509.ParseCertificate(rawCerts[i])
		if err != nil {
			continue
		}
		if cert.Subject.CommonName == insecureCommonName {
			return nil
		}
	}

	return fmt.Errorf("insecure connection to secure service")
}

// generateClientTLSConfig creates a TLS config for QUIC service-layer connections
// when no user-provided TLS configuration is specified (see DialContext).
//
// QUIC always requires TLS at the protocol level. This function provides a default
// TLS config for simple deployments where users haven't configured custom certificates.
// The server side (generateServerTLSConfig) creates a corresponding self-signed cert
// with a marker CommonName.
//
// InsecureSkipVerify is intentionally true here because:
//  1. Standard CA validation would reject the auto-generated self-signed certs
//  2. Custom verification is still performed via the VerifyPeerCertificate callback
//  3. The callback (verifyServerCertificate) ensures we only connect to servers
//     using matching auto-generated certs (by checking for the marker CommonName)
//
// To use user-provided certificates, define a tls-client config and reference it
// via the --tls-client flag in receptorctl commands (e.g., work submit, connect).
func generateClientTLSConfig(host string) *tls.Config {
	return &tls.Config{
		//nolint:gosec // G402: InsecureSkipVerify is intentional for non-TLS mode; see function comment above
		InsecureSkipVerify:    true,
		VerifyPeerCertificate: verifyServerCertificate, //nolint:gosec // G123: custom peer verification is intentional
		NextProtos:            []string{"netceptor"},
		ServerName:            host,
		MinVersion:            tls.VersionTLS12,
	}
}
