//go:build linux

package backends

import (
	"context"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ansible/receptor/pkg/logger"
	"github.com/ansible/receptor/pkg/netceptor"
)

type tcpKeepAliveOptions struct {
	enabled  int
	idle     int
	interval int
	count    int
}

func getTCPKeepAliveOptions(t *testing.T, conn *net.TCPConn) tcpKeepAliveOptions {
	t.Helper()
	var opts tcpKeepAliveOptions
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn() error = %v", err)
	}
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		if opts.enabled, sockErr = syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_KEEPALIVE); sockErr != nil {
			return
		}
		if opts.idle, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPIDLE); sockErr != nil {
			return
		}
		if opts.interval, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPINTVL); sockErr != nil {
			return
		}
		opts.count, sockErr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_TCP, syscall.TCP_KEEPCNT)
	}); err != nil {
		t.Fatalf("raw.Control() error = %v", err)
	}
	if sockErr != nil {
		t.Fatalf("GetsockoptInt() error = %v", sockErr)
	}

	return opts
}

func assertTCPKeepAlive(t *testing.T, label string, conn net.Conn) {
	t.Helper()
	tcpConn, ok := conn.(*net.TCPConn)
	if !ok {
		t.Fatalf("%s connection is %T, want *net.TCPConn", label, conn)
	}
	got := getTCPKeepAliveOptions(t, tcpConn)
	if got.enabled != 1 {
		t.Errorf("%s SO_KEEPALIVE = %d, want 1", label, got.enabled)
	}
	if got.idle != int(tcpKeepAliveIdle/time.Second) {
		t.Errorf("%s TCP_KEEPIDLE = %d, want %d", label, got.idle, int(tcpKeepAliveIdle/time.Second))
	}
	if got.interval != int(tcpKeepAliveInterval/time.Second) {
		t.Errorf("%s TCP_KEEPINTVL = %d, want %d", label, got.interval, int(tcpKeepAliveInterval/time.Second))
	}
	if got.count != tcpKeepAliveCount {
		t.Errorf("%s TCP_KEEPCNT = %d, want %d", label, got.count, tcpKeepAliveCount)
	}
}

func TestTCPBackendKeepAlive(t *testing.T) {
	testLogger := logger.NewReceptorLogger()
	listener, err := NewTCPListener("127.0.0.1:0", nil, testLogger)
	if err != nil {
		t.Fatalf("NewTCPListener() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	wg := &sync.WaitGroup{}
	defer func() {
		cancel()
		wg.Wait()
	}()

	listenerSessions, err := listener.Start(ctx, wg)
	if err != nil {
		t.Fatalf("TCPListener.Start() error = %v", err)
	}
	dialer, err := NewTCPDialer(listener.GetAddr(), false, nil, testLogger)
	if err != nil {
		t.Fatalf("NewTCPDialer() error = %v", err)
	}
	dialerSessions, err := dialer.Start(ctx, wg)
	if err != nil {
		t.Fatalf("TCPDialer.Start() error = %v", err)
	}

	var accepted, dialed netceptor.BackendSession
	select {
	case dialed = <-dialerSessions:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for dialer session")
	}
	select {
	case accepted = <-listenerSessions:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for listener session")
	}

	assertTCPKeepAlive(t, "accepted", accepted.(*TCPSession).conn)
	assertTCPKeepAlive(t, "dialed", dialed.(*TCPSession).conn)
}
