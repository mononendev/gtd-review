package plansession

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/mononendev/gtd-review/internal/planlauncher"
)

// DialTimeout bounds the TCP connect and the SSH handshake.
const DialTimeout = 10 * time.Second

// LaunchRequest and LaunchResult are the wire types of the VM launcher; the Relay types carry the session relay.
type (
	LaunchRequest = planlauncher.Request
	LaunchResult  = planlauncher.Result

	RelayAck           = planlauncher.RelayAck
	RelayMessage       = planlauncher.RelayMessage
	RelayAnswerRequest = planlauncher.RelayAnswerRequest
	FilePutRequest     = planlauncher.FilePutRequest
)

// ErrRequestTooLarge means the launch request exceeds planlauncher.MaxRequestBytes; it is never sent.
var ErrRequestTooLarge = fmt.Errorf("plan launch request larger than %d bytes", planlauncher.MaxRequestBytes)

// encodeRequest marshals without HTML escaping, so the VM sees the prompt as written and the size is honest.
func encodeRequest(req any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ErrNotSent means the command never reached the VM (dial, handshake or session setup failed), so repeating it is safe.
var ErrNotSent = errors.New("agents ssh: command not sent")

// maxOutput bounds the stdout and the stderr of a command.
const maxOutput = 1 << 20

// limitedBuffer collects up to limit bytes; a longer write fails and sets over.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.over = true
		return 0, io.ErrShortWrite
	}
	return b.buf.Write(p)
}

// RemoteError is a command that ran on the VM and failed.
type RemoteError struct {
	Command  string
	ExitCode int
	Stderr   string
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("agents %s exited %d: %s", e.Command, e.ExitCode, strings.TrimSpace(e.Stderr))
}

// Config locates the VM and the credentials.
type Config struct {
	Addr           string // host:port
	User           string
	KeyPath        string // private key file
	KnownHostsPath string // OpenSSH known_hosts file; strict
}

// Client talks to the forced command on the agents VM, one connection per call.
type Client struct {
	addr string
	ssh  *ssh.ClientConfig
}

// NewClient reads the key and known_hosts files. It never skips host key checking.
func NewClient(cfg Config) (*Client, error) {
	keyPEM, err := os.ReadFile(cfg.KeyPath)
	if err != nil {
		return nil, fmt.Errorf("agents ssh key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("agents ssh key: %w", err)
	}
	cb, err := knownhosts.New(cfg.KnownHostsPath)
	if err != nil {
		return nil, fmt.Errorf("agents known_hosts: %w", err)
	}
	algs, err := hostKeyAlgorithms(cfg.KnownHostsPath)
	if err != nil {
		return nil, err
	}
	return &Client{addr: cfg.Addr, ssh: &ssh.ClientConfig{
		User:              cfg.User,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback:   cb,
		HostKeyAlgorithms: algs,
		Timeout:           DialTimeout,
	}}, nil
}

// hostKeyAlgorithms lists the signature algorithms of the keys in known_hosts, so the server presents a key
// the file can vouch for.
func hostKeyAlgorithms(path string) ([]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agents known_hosts: %w", err)
	}
	var algs []string
	seen := map[string]bool{}
	for len(b) > 0 {
		_, _, key, _, rest, err := ssh.ParseKnownHosts(b)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("agents known_hosts: %w", err)
		}
		b = rest
		var names []string
		if key.Type() == ssh.KeyAlgoRSA {
			names = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
		} else {
			names = []string{key.Type()}
		}
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				algs = append(algs, n)
			}
		}
	}
	return algs, nil
}

// ListDirs returns the allowed plan directories.
func (c *Client) ListDirs(ctx context.Context) ([]string, error) {
	out, err := c.run(ctx, "list-dirs", nil)
	if err != nil {
		return nil, err
	}
	var dirs []string
	if err := json.Unmarshal(out, &dirs); err != nil {
		return nil, fmt.Errorf("agents list-dirs output: %w", err)
	}
	return dirs, nil
}

// Launch opens a plan tab on the VM; the request travels as stdin JSON, never in the command. A *RemoteError means
// the launcher refused or failed. Only an error that is ErrNotSent is safe to retry. A nil error with TabNumber 0 means the tab
// runs but its number could not be read: report success and never offer a retry.
func (c *Client) Launch(ctx context.Context, req LaunchRequest) (LaunchResult, error) {
	body, err := encodeRequest(req)
	if err != nil {
		return LaunchResult{}, err
	}
	if len(body) > planlauncher.MaxRequestBytes {
		return LaunchResult{}, ErrRequestTooLarge
	}
	out, err := c.run(ctx, "launch", body)
	if err != nil {
		return LaunchResult{}, err
	}
	var res LaunchResult
	if err := json.Unmarshal(out, &res); err != nil {
		return LaunchResult{}, fmt.Errorf("agents launch output: %w", err)
	}
	return res, nil
}

// RelayPoll acks the delivered messages and returns the pending ones, oldest first. A nil acks list is sent as [].
func (c *Client) RelayPoll(ctx context.Context, acks []RelayAck) ([]RelayMessage, error) {
	if acks == nil {
		acks = []RelayAck{}
	}
	body, err := encodeRequest(planlauncher.RelayPollRequest{Ack: acks})
	if err != nil {
		return nil, err
	}
	out, err := c.run(ctx, "relay-poll", body)
	if err != nil {
		return nil, err
	}
	var res planlauncher.RelayPollResult
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("agents relay-poll output: %w", err)
	}
	return res.Messages, nil
}

// RelayAnswer hands the user's answer to the session. Waiting reports whether a `relay ask` was still waiting for it.
func (c *Client) RelayAnswer(ctx context.Context, req RelayAnswerRequest) (waiting bool, err error) {
	body, err := encodeRequest(req)
	if err != nil {
		return false, err
	}
	out, err := c.run(ctx, "relay-answer", body)
	if err != nil {
		return false, err
	}
	var res planlauncher.RelayAnswerResult
	if err := json.Unmarshal(out, &res); err != nil {
		return false, fmt.Errorf("agents relay-answer output: %w", err)
	}
	return res.Waiting, nil
}

// RelayClose closes the relay of a launch on the VM.
func (c *Client) RelayClose(ctx context.Context, launchID int64) error {
	body, err := encodeRequest(planlauncher.RelayCloseRequest{LaunchID: launchID})
	if err != nil {
		return err
	}
	_, err = c.run(ctx, "relay-close", body)
	return err
}

// PutFile stores data on the VM as its own file in a fresh directory under /tmp, which the VM's daily reaper
// clears, and returns the absolute path. The caller keeps data within planlauncher.MaxFileBytes.
func (c *Client) PutFile(ctx context.Context, name string, data []byte) (string, error) {
	header, err := encodeRequest(FilePutRequest{Name: name, Size: int64(len(data))})
	if err != nil {
		return "", err
	}
	out, err := c.run(ctx, "file-put", append(header, data...))
	if err != nil {
		return "", err
	}
	var res planlauncher.FilePutResult
	if err := json.Unmarshal(out, &res); err != nil {
		return "", fmt.Errorf("agents file-put output: %w", err)
	}
	return res.Path, nil
}

func (c *Client) run(ctx context.Context, command string, stdin []byte) ([]byte, error) {
	d := net.Dialer{Timeout: DialTimeout}
	nc, err := d.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, fmt.Errorf("%w: dial: %w", ErrNotSent, err)
	}
	// ClientConfig.Timeout does not cover the handshake on a conn we dialed; bound it here.
	_ = nc.SetDeadline(time.Now().Add(DialTimeout))
	sc, chans, reqs, err := ssh.NewClientConn(nc, c.addr, c.ssh)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("%w: handshake: %w", ErrNotSent, err)
	}
	_ = nc.SetDeadline(time.Time{})
	client := ssh.NewClient(sc, chans, reqs)
	defer client.Close()
	stop := context.AfterFunc(ctx, func() { client.Close() })
	defer stop()

	sess, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("%w: session: %w", ErrNotSent, err)
	}
	defer sess.Close()
	stdout, stderr := &limitedBuffer{limit: maxOutput}, &limitedBuffer{limit: maxOutput}
	sess.Stdout, sess.Stderr = stdout, stderr
	if stdin != nil {
		sess.Stdin = bytes.NewReader(stdin)
	}
	if err := sess.Run(command); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if stdout.over || stderr.over {
			return nil, fmt.Errorf("agents %s: output larger than %d bytes", command, maxOutput)
		}
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			return nil, &RemoteError{Command: command, ExitCode: ee.ExitStatus(), Stderr: stderr.buf.String()}
		}
		return nil, fmt.Errorf("agents %s: %w (%s)", command, err, strings.TrimSpace(stderr.buf.String()))
	}
	if stdout.over || stderr.over {
		return nil, fmt.Errorf("agents %s: output larger than %d bytes", command, maxOutput)
	}
	return stdout.buf.Bytes(), nil
}
