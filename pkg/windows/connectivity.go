package windows

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openshift/windows-machine-config-operator/pkg/retry"
)

// sshPort is the default SSH port. This is a var (not const) so that
// same-package tests can override it to point at test-local TCP listeners.
var sshPort = "22"

// AuthErr occurs when our authentication into the VM is rejected
type AuthErr struct {
	err string
}

func (e *AuthErr) Error() string {
	return fmt.Sprintf("SSH authentication failed: %s", e.err)
}

// newAuthErr returns a new AuthErr
func newAuthErr(err error) *AuthErr {
	return &AuthErr{err: err.Error()}
}

type connectivity interface {
	// init initialises the connectivity medium
	init(context.Context) error
	// run executes the given command on the remote system
	run(cmd string) (string, error)
	// createSFTPClient initializes an SFTP client from the existing SSH client. Caller should close the connection.
	createSFTPClient() (*sftp.Client, error)
	// transfer reads from reader and creates a file in the remote VM directory, creating the remote directory if needed
	transfer(*sftp.Client, io.Reader, string, string) error
	// transferFiles transfers the given files to a given remote directory
	transferFiles(*sftp.Client, map[string][]byte, string) error
	// close closes all network connections
	close() error
	// removeHostKey removes the stored SSH host key
	removeHostKey(context.Context) error
}

// sshConnectivity encapsulates the information needed to connect to the Windows VM over ssh
type sshConnectivity struct {
	// username is the user to connect to the VM
	username string
	// ipAddress is the VM's IP address
	ipAddress string
	// signer is used for authenticating against the VM
	signer ssh.Signer
	// sshClient is the client used to access the Windows VM via ssh
	sshClient *ssh.Client
	// hostKeyValidator validates SSH host keys using TOFU pinning
	hostKeyValidator *HostKeyValidator
	log              logr.Logger
}

// newSshConnectivity returns an instance of sshConnectivity with host key validation
func newSshConnectivity(ctx context.Context, c client.Client, nodeName, username, ipAddress string, signer ssh.Signer, namespace string, logger logr.Logger) (connectivity, error) {
	conn := &sshConnectivity{
		username:         username,
		ipAddress:        ipAddress,
		signer:           signer,
		hostKeyValidator: NewHostKeyValidator(c, namespace, nodeName, ipAddress),
		log:              logger,
	}
	if err := conn.init(ctx); err != nil {
		return nil, fmt.Errorf("error instantiating SSH client: %w", err)
	}
	return conn, nil
}

// init initialises the key based SSH client.
// The provided context bounds all connection attempts: if the context is
// cancelled or its deadline expires, the current TCP dial is interrupted and
// no further retries are made.
func (c *sshConnectivity) init(ctx context.Context) error {
	var missingFields []string
	if c.username == "" {
		missingFields = append(missingFields, "username")
	}
	if c.ipAddress == "" {
		missingFields = append(missingFields, "ipAddress")
	}
	if c.signer == nil {
		missingFields = append(missingFields, "signer")
	}
	if len(missingFields) > 0 {
		return fmt.Errorf("incomplete sshConnectivity: missing %v", missingFields)
	}

	hostKeyCallback, err := c.hostKeyValidator.GetHostKeyCallback(ctx)
	if err != nil {
		return fmt.Errorf("failed to get host key callback: %w", err)
	}

	config := &ssh.ClientConfig{
		User: c.username,
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(c.signer),
		},
		HostKeyCallback: hostKeyCallback,
	}
	var sshClient *ssh.Client
	// startTime is time when we started attempting connection during user-data execution
	startTime := time.Now()
	// authRetryTimeout is the duration to retry authentication errors, allowing time for
	// user-data scripts to complete SSH configuration on newly provisioned VMs
	authRetryTimeout := 5 * time.Minute

	addr := c.ipAddress + ":" + sshPort
	// Retry if we are unable to create a client as the VM could still be executing the steps in its user data.
	// PollUntilContextTimeout respects ctx cancellation so callers can bound connection setup.
	err = wait.PollUntilContextTimeout(ctx, time.Minute, retry.Timeout, true, func(ctx context.Context) (bool, error) {
		// Use a context-aware dialer so each TCP dial is cancelled when ctx expires.
		dialer := &net.Dialer{}
		netConn, dialErr := dialer.DialContext(ctx, "tcp", addr)
		if dialErr != nil {
			c.log.V(1).Info("SSH dial", "IP Address", c.ipAddress, "error", dialErr)
			// When the context has expired the dial error wraps the context
			// error; surface it so the caller sees the cancellation reason.
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			return false, nil
		}
		// Perform the SSH handshake over the already-connected TCP socket.
		// Run in a goroutine so the context can interrupt a stalled handshake
		// (ssh.NewClientConn blocks on the network and does not accept a context).
		type handshakeResult struct {
			conn  ssh.Conn
			chans <-chan ssh.NewChannel
			reqs  <-chan *ssh.Request
			err   error
		}
		resultCh := make(chan handshakeResult, 1)
		go func() {
			sshConn, chans, reqs, sshErr := ssh.NewClientConn(netConn, addr, config)
			resultCh <- handshakeResult{sshConn, chans, reqs, sshErr}
		}()

		var hsResult handshakeResult
		select {
		case hsResult = <-resultCh:
			// Handshake completed (success or failure) before context expired.
		case <-ctx.Done():
			// Context expired during handshake — close the TCP connection to
			// unblock ssh.NewClientConn, then drain the goroutine result.
			c.log.V(3).Info("closing TCP connection to interrupt SSH handshake due to context cancellation",
				"address", c.ipAddress, "reason", ctx.Err())
			_ = netConn.Close()
			<-resultCh
			return false, ctx.Err()
		}

		if hsResult.err != nil {
			// Close the raw connection on handshake failure.
			_ = netConn.Close()
			c.log.V(1).Info("SSH handshake", "IP Address", c.ipAddress, "error", hsResult.err)
			if strings.Contains(hsResult.err.Error(), "unable to authenticate") {
				// Retry authentication failure as the VM's user-data script may still be configuring SSH.
				elapsed := time.Since(startTime)
				if elapsed < authRetryTimeout {
					c.log.V(1).Info("authentication failed, retrying as VM may still be executing user-data script",
						"elapsed", elapsed, "timeout", authRetryTimeout)
					return false, nil
				}
				return false, newAuthErr(hsResult.err)
			}
			return false, nil
		}
		sshClient = ssh.NewClient(hsResult.conn, hsResult.chans, hsResult.reqs)
		return true, nil
	})
	if err != nil {
		// Provide actionable context for context-cancellation errors so
		// operators can distinguish reconciliation timeouts from network issues.
		if ctx.Err() != nil {
			return fmt.Errorf("SSH connection to Windows VM %s was interrupted by context cancellation (%w); check operator logs for reconciliation timeout or shutdown", c.ipAddress, err)
		}
		return fmt.Errorf("unable to connect to Windows VM %s: %w", c.ipAddress, err)
	}
	c.sshClient = sshClient

	if err := c.hostKeyValidator.PersistSeenKey(ctx); err != nil {
		if closeErr := c.sshClient.Close(); closeErr != nil {
			return fmt.Errorf("failed to persist SSH host key: %w (SSH close error: %w)", err, closeErr)
		}
		return fmt.Errorf("failed to persist SSH host key: %w", err)
	}

	return nil
}

// run instantiates a new SSH session and runs the command on the VM and returns the combined stdout and stderr output
func (c *sshConnectivity) run(cmd string) (string, error) {
	if c.sshClient == nil {
		return "", fmt.Errorf("run cannot be called with nil SSH client")
	}

	session, err := c.sshClient.NewSession()
	if err != nil {
		return "", err
	}
	defer func() {
		// io.EOF is returned if you attempt to close a session that is already closed which typically happens given
		// that Run(), which is called by CombinedOutput(), internally closes the session.
		if err := session.Close(); err != nil && !errors.Is(err, io.EOF) {
			c.log.Error(err, "error closing SSH session")
		}
	}()

	out, err := session.CombinedOutput(cmd)
	return string(out), err
}

func (c *sshConnectivity) createSFTPClient() (*sftp.Client, error) {
	if c.sshClient == nil {
		return nil, fmt.Errorf("cannot be called with nil SSH client")
	}

	sftpClient, err := sftp.NewClient(c.sshClient)
	if err != nil {
		return nil, err
	}
	return sftpClient, nil
}

func (c *sshConnectivity) transfer(sftpClient *sftp.Client, reader io.Reader, filename, remoteDir string) error {
	if sftpClient == nil {
		return fmt.Errorf("transfer cannot be called with nil SFTP client")
	}

	// Create the destination directory, no-op if it already exists
	if err := sftpClient.MkdirAll(remoteDir); err != nil {
		return fmt.Errorf("error creating remote directory %s: %w", remoteDir, err)
	}

	remoteFile := remoteDir + "\\" + filename
	dstFile, err := sftpClient.Create(remoteFile)
	if err != nil {
		return fmt.Errorf("error initializing %s file on Windows VM: %w", remoteFile, err)
	}

	_, err = io.Copy(dstFile, reader)
	if err != nil {
		return fmt.Errorf("error copying %s to the Windows VM: %w", filename, err)
	}

	// Forcefully close the file so that we can execute it later in the case of binaries
	if err := dstFile.Close(); err != nil {
		//return fmt.Errorf("error closing remote file %s: %w", remoteFile, err)
		c.log.Error(err, "error closing remote file", "file")
	}
	return nil
}

func (c *sshConnectivity) transferFiles(sftpClient *sftp.Client, files map[string][]byte, remoteDir string) error {
	for workingPath, content := range files {
		reader := bytes.NewReader(content)

		// Construct the full destination path the file will be copied to
		dstPath := remoteDir + "\\" + workingPath
		// Get the directory that will be written into, without trailing slash, and the base file name
		splitIndex := strings.LastIndexByte(dstPath, '\\')
		writeDir := dstPath[:splitIndex]
		filename := dstPath[splitIndex+1:]

		err := c.transfer(sftpClient, reader, filename, writeDir)
		if err != nil {
			return fmt.Errorf("failed to transfer file %s to %s: %w", filename, writeDir, err)
		}
	}
	return nil
}

func (c *sshConnectivity) close() error {
	err := c.sshClient.Close()
	// If the error is due to the underlying connection being already closed, don't return an error
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (c *sshConnectivity) removeHostKey(ctx context.Context) error {
	if c.hostKeyValidator == nil {
		return nil
	}
	return c.hostKeyValidator.RemoveHostKey(ctx)
}
