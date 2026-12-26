package windows

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// testSigner generates a minimal SSH signer for testing.
func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	return s
}

func TestInitRespectsContextCancellation(t *testing.T) {
	// 192.0.2.1 is from TEST-NET-1 (RFC 5737), guaranteed unreachable.
	// Dialing it without context would block for the OS TCP timeout (~60-120s).
	unreachable := "192.0.2.1"

	t.Run("pre-cancelled context returns immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // cancel before calling init

		c := &sshConnectivity{
			username:         "testuser",
			ipAddress:        unreachable,
			signer:           testSigner(t),
			hostKeyValidator: NewHostKeyValidator(nil, "", "", unreachable),
			log:              logr.Discard(),
		}

		start := time.Now()
		err := c.init(ctx)
		elapsed := time.Since(start)

		require.Error(t, err)
		assert.ErrorIs(t, err, context.Canceled)
		assert.Less(t, elapsed, 3*time.Second, "pre-cancelled context should return promptly")
	})

	t.Run("expired deadline returns within deadline", func(t *testing.T) {
		deadline := 2 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), deadline)
		defer cancel()

		c := &sshConnectivity{
			username:         "testuser",
			ipAddress:        unreachable,
			signer:           testSigner(t),
			hostKeyValidator: NewHostKeyValidator(nil, "", "", unreachable),
			log:              logr.Discard(),
		}

		start := time.Now()
		err := c.init(ctx)
		elapsed := time.Since(start)

		require.Error(t, err)
		// Should complete shortly after the 2s deadline, not after 60+ seconds
		assert.Less(t, elapsed, deadline+5*time.Second,
			"should not block beyond context deadline")
	})
}

// TestStalledHandshakeRespectsContextDeadline starts a TCP server that accepts
// connections but never sends SSH identification. It verifies that the
// production sshConnectivity.init() method is interrupted by context
// cancellation, returning within a bounded time instead of blocking
// indefinitely. The test calls the production init() directly so that it
// cannot pass if the production fix for context-aware handshake were removed.
func TestStalledHandshakeRespectsContextDeadline(t *testing.T) {
	// Start a TCP listener that accepts connections but never sends data,
	// simulating a server that accepts TCP but never starts SSH protocol.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	// Pass accepted connections through a channel to avoid writing to a
	// shared slice from the accept goroutine (race detector compliance).
	acceptedCh := make(chan net.Conn, 10)
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return // listener closed
			}
			acceptedCh <- conn
		}
	}()

	// Wait for the listener to be ready by verifying it has an address.
	addr := listener.Addr().String()
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	require.NotEmpty(t, host)
	require.NotEmpty(t, port)

	// Use a generous deadline (5s) so the test does not flake due to setup
	// overhead. The deadline timer starts AFTER setup is complete.
	deadline := 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	// Override the package-level sshPort var to match the test listener,
	// then restore it after the test.
	origPort := sshPort
	sshPort = port
	t.Cleanup(func() { sshPort = origPort })

	// Call the production init() method directly against the stalled server.
	c := &sshConnectivity{
		username:         "testuser",
		ipAddress:        host,
		signer:           testSigner(t),
		hostKeyValidator: NewHostKeyValidator(nil, "", "", host),
		log:              logr.Discard(),
	}

	start := time.Now()
	initErr := c.init(ctx)
	elapsed := time.Since(start)

	require.Error(t, initErr, "stalled handshake should produce an error")
	// The error should wrap context.DeadlineExceeded — the production init()
	// surfaces the context error when the handshake is interrupted.
	assert.ErrorIs(t, initErr, context.DeadlineExceeded,
		"error should indicate context deadline exceeded, got: %v", initErr)
	assert.Less(t, elapsed, deadline+3*time.Second,
		"stalled handshake should not block beyond context deadline; actual: %v", elapsed)

	// Verify the stalled server connections are closed after init returns,
	// ensuring the production code cleans up the TCP connection.
	// The SSH client sends its protocol identification string before the
	// handshake stalls, so we drain any buffered data first, then verify that
	// the connection is closed (further reads return EOF or connection reset).
	listener.Close()
	// Drain accepted connections from the channel.
	var acceptedConns []net.Conn
	for {
		select {
		case conn := <-acceptedCh:
			acceptedConns = append(acceptedConns, conn)
		default:
			goto drained
		}
	}
drained:
	require.NotEmpty(t, acceptedConns, "at least one TCP connection should have been accepted")
	for _, conn := range acceptedConns {
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		// Drain any SSH protocol data the client sent before the handshake stalled.
		buf := make([]byte, 256)
		for {
			_, readErr := conn.Read(buf)
			if readErr != nil {
				// Require EOF or connection-reset error, indicating the client
				// closed its side. A timeout with the connection still open
				// means the client did not clean up.
				isClosedConn := errors.Is(readErr, io.EOF) || strings.Contains(readErr.Error(), "reset")
				assert.True(t, isClosedConn, "expected EOF or connection reset, got: %v", readErr)
				break
			}
		}
		conn.Close()
	}
}
