package plansession

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type execHandler func(cmd string, stdin []byte) (stdout, stderr string, exit int)

type testServer struct {
	addr    string
	hostKey ssh.PublicKey
	userKey ssh.PublicKey
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// startServer runs an in-process SSH server that accepts only userKey and answers exec requests with h.
func startServer(t *testing.T, userKey ssh.PublicKey, h execHandler) (addr string, hostKey ssh.PublicKey) {
	t.Helper()
	host := newSigner(t)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if string(k.Marshal()) == string(userKey.Marshal()) {
			return nil, nil
		}
		return nil, errors.New("unknown key")
	}}
	cfg.AddHostKey(host)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go serve(nc, cfg, h)
		}
	}()
	return ln.Addr().String(), host.PublicKey()
}

func serve(nc net.Conn, cfg *ssh.ServerConfig, h execHandler) {
	defer nc.Close()
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(reqs)
	for nch := range chans {
		ch, creqs, err := nch.Accept()
		if err != nil {
			return
		}
		go func() {
			for r := range creqs {
				if r.Type != "exec" {
					r.Reply(false, nil)
					continue
				}
				r.Reply(true, nil)
				var p struct{ Cmd string }
				ssh.Unmarshal(r.Payload, &p)
				in, _ := io.ReadAll(ch)
				out, errs, code := h(p.Cmd, in)
				io.WriteString(ch, out)
				io.WriteString(ch.Stderr(), errs)
				if code < 0 { // drop the channel without an exit status
					ch.Close()
					return
				}
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ C uint32 }{uint32(code)}))
				ch.Close()
				return
			}
		}()
	}
	conn.Close()
}

// fixture writes the client's key and a known_hosts that trusts trusted for addr.
func fixture(t *testing.T, addr string, trusted ssh.PublicKey, userKeyPriv ed25519.PrivateKey) Config {
	t.Helper()
	dir := t.TempDir()
	blk, err := ssh.MarshalPrivateKey(userKeyPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "key")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}
	khPath := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(khPath, []byte(knownhosts.Line([]string{addr}, trusted)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return Config{Addr: addr, User: "agent", KeyPath: keyPath, KnownHostsPath: khPath}
}

func setup(t *testing.T, h execHandler) (Config, ssh.PublicKey) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	addr, host := startServer(t, sshPub, h)
	return fixture(t, addr, host, priv), host
}

func TestListDirsAndLaunch(t *testing.T) {
	var gotCmds []string
	var gotStdin string
	cfg, _ := setup(t, func(cmd string, stdin []byte) (string, string, int) {
		gotCmds = append(gotCmds, cmd)
		switch cmd {
		case "list-dirs":
			return `["/a","/b"]` + "\n", "", 0
		case "launch":
			gotStdin = string(stdin)
			return `{"session":"gtd-review","tab_id":9,"tab_number":2}` + "\n", "", 0
		}
		return "", "unknown command\n", 2
	})
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	dirs, err := c.ListDirs(context.Background())
	if err != nil || len(dirs) != 2 || dirs[1] != "/b" {
		t.Fatalf("dirs %v err %v", dirs, err)
	}
	res, err := c.Launch(context.Background(), LaunchRequest{Kind: "plan", LaunchID: 3, Dir: "/a", Title: "t", Prompt: "p $(x)\n"})
	if err != nil {
		t.Fatal(err)
	}
	if res.TabNumber != 2 || res.TabID != 9 || res.Session != "gtd-review" {
		t.Fatalf("res %+v", res)
	}
	if want := `{"kind":"plan","launch_id":3,"dir":"/a","title":"t","prompt":"p $(x)\n"}`; strings.TrimSuffix(gotStdin, "\n") != want {
		t.Fatalf("stdin %q", gotStdin)
	}
	if strings.Join(gotCmds, ",") != "list-dirs,launch" {
		t.Fatalf("commands %v: the request must not be in the command", gotCmds)
	}
}

func TestLaunchEncodingAndSizeLimit(t *testing.T) {
	var gotStdin string
	n := 0
	cfg, _ := setup(t, func(cmd string, stdin []byte) (string, string, int) {
		n++
		gotStdin = string(stdin)
		return `{"session":"gtd-review","tab_id":1,"tab_number":0}`, "", 0
	})
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Launch(context.Background(), LaunchRequest{Dir: "/a", Prompt: "<untrusted-input> & >"})
	if err != nil || res.TabNumber != 0 {
		t.Fatalf("res %+v err %v", res, err)
	}
	if !strings.Contains(gotStdin, "<untrusted-input> & >") {
		t.Fatalf("HTML escaped on the wire: %q", gotStdin)
	}
	before := n
	_, err = c.Launch(context.Background(), LaunchRequest{Dir: "/a", Prompt: strings.Repeat("x", 64<<10)})
	if !errors.Is(err, ErrRequestTooLarge) || n != before {
		t.Fatalf("err %v, calls %d->%d", err, before, n)
	}
}

func TestRemoteFailureSurfacesStderrAndExit(t *testing.T) {
	cfg, _ := setup(t, func(string, []byte) (string, string, int) { return "", "dir not allowed\n", 1 })
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Launch(context.Background(), LaunchRequest{Dir: "/x", Prompt: "p"})
	var re *RemoteError
	if !errors.As(err, &re) || re.ExitCode != 1 || re.Stderr != "dir not allowed\n" {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(err.Error(), "dir not allowed") || !strings.Contains(err.Error(), "exited 1") {
		t.Fatalf("message %q", err)
	}
}

func TestHostKeyMismatchRejected(t *testing.T) {
	called := false
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	addr, _ := startServer(t, sshPub, func(string, []byte) (string, string, int) { called = true; return "[]", "", 0 })
	other := newSigner(t).PublicKey() // known_hosts trusts a different ed25519 key
	c, err := NewClient(fixture(t, addr, other, priv))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListDirs(context.Background()); err == nil {
		t.Fatal("want host key error")
	}
	if called {
		t.Fatal("command ran on an unverified host")
	}
}

func TestUnknownClientKeyRejected(t *testing.T) {
	cfg, _ := setup(t, func(string, []byte) (string, string, int) { return "[]", "", 0 })
	_, wrong, _ := ed25519.GenerateKey(rand.Reader)
	blk, _ := ssh.MarshalPrivateKey(wrong, "")
	if err := os.WriteFile(cfg.KeyPath, pem.EncodeToMemory(blk), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListDirs(context.Background()); err == nil {
		t.Fatal("want auth error")
	}
}

func TestContextCancelStopsCall(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	cfg, _ := setup(t, func(string, []byte) (string, string, int) { <-block; return "[]", "", 0 })
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.ListDirs(ctx); err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("err %v after %v", err, time.Since(start))
	}
}

func TestNewClientErrors(t *testing.T) {
	cfg, _ := setup(t, func(string, []byte) (string, string, int) { return "", "", 0 })
	bad := cfg
	bad.KeyPath = filepath.Join(t.TempDir(), "none")
	if _, err := NewClient(bad); err == nil {
		t.Fatal("want key error")
	}
	bad = cfg
	bad.KnownHostsPath = filepath.Join(t.TempDir(), "none")
	if _, err := NewClient(bad); err == nil {
		t.Fatal("want known_hosts error")
	}
}

func TestDialFailureIsNotSent(t *testing.T) {
	cfg, _ := setup(t, func(string, []byte) (string, string, int) { return "[]", "", 0 })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close() // nothing listens here now
	cfg.Addr = addr
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ListDirs(context.Background()); !errors.Is(err, ErrNotSent) {
		t.Fatalf("err = %v, want ErrNotSent", err)
	}
}

func TestDroppedChannelAfterSendIsNotErrNotSent(t *testing.T) {
	cfg, _ := setup(t, func(string, []byte) (string, string, int) { return "", "", -1 })
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Launch(context.Background(), LaunchRequest{Dir: "/a", Prompt: "p"})
	if err == nil || errors.Is(err, ErrNotSent) {
		t.Fatalf("err = %v, want a non-ErrNotSent error", err)
	}
}

func TestOutputOverLimitFails(t *testing.T) {
	cfg, _ := setup(t, func(string, []byte) (string, string, int) { return strings.Repeat("x", 2<<20), "", 0 })
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ListDirs(context.Background())
	if err == nil || !strings.Contains(err.Error(), "output larger than") {
		t.Fatalf("err = %v", err)
	}
}

func TestRelayCalls(t *testing.T) {
	var cmds, stdins []string
	cfg, _ := setup(t, func(cmd string, stdin []byte) (string, string, int) {
		cmds = append(cmds, cmd)
		stdins = append(stdins, strings.TrimSpace(string(stdin)))
		switch cmd {
		case "relay-poll":
			return `{"messages":[{"launch_id":7,"id":"0000000000000000001-00000001","kind":"ask","text":"ZIP?","at":"2026-12-07T00:00:00Z"}]}` + "\n", "", 0
		case "relay-answer":
			return `{"waiting":true}` + "\n", "", 0
		}
		return "", "", 0
	})
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	msgs, err := c.RelayPoll(ctx, nil)
	if err != nil || len(msgs) != 1 || msgs[0].Kind != "ask" || msgs[0].LaunchID != 7 {
		t.Fatalf("poll %+v %v", msgs, err)
	}
	if _, err := c.RelayPoll(ctx, []RelayAck{{LaunchID: 7, ID: "a"}}); err != nil {
		t.Fatal(err)
	}
	waiting, err := c.RelayAnswer(ctx, RelayAnswerRequest{LaunchID: 7, AskID: "x", Text: "78701 <ok>"})
	if err != nil || !waiting {
		t.Fatalf("answer %v %v", waiting, err)
	}
	if err := c.RelayClose(ctx, 7); err != nil {
		t.Fatal(err)
	}
	wantCmds := "relay-poll,relay-poll,relay-answer,relay-close"
	wantIn := []string{`{"ack":[]}`, `{"ack":[{"launch_id":7,"id":"a"}]}`, `{"launch_id":7,"ask_id":"x","text":"78701 <ok>"}`, `{"launch_id":7}`}
	if strings.Join(cmds, ",") != wantCmds || !reflect.DeepEqual(stdins, wantIn) {
		t.Fatalf("cmds %v stdins %q", cmds, stdins)
	}
}

func TestPutFile(t *testing.T) {
	var cmd string
	var stdin []byte
	cfg, _ := setup(t, func(c string, in []byte) (string, string, int) {
		cmd, stdin = c, append([]byte(nil), in...)
		return `{"path":"/tmp/gtd-review-files-1/a b.bin"}` + "\n", "", 0
	})
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("he\nllo\x00<&>")
	path, err := c.PutFile(context.Background(), "a b.bin", data)
	if err != nil || path != "/tmp/gtd-review-files-1/a b.bin" {
		t.Fatalf("path %q err %v", path, err)
	}
	want := append([]byte(`{"name":"a b.bin","size":10}`+"\n"), data...)
	if cmd != "file-put" || !bytes.Equal(stdin, want) {
		t.Fatalf("cmd %q stdin %q", cmd, stdin)
	}
}
