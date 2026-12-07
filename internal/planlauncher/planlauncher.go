// Package planlauncher is the agents-VM side of plan and assist sessions: the forced SSH command that lists the
// allowed directories, opens a Tern tab running omp, and carries the relay between the sessions and the bot
// (commands list-dirs, launch, relay-poll, relay-answer, relay-close and file-put). It knows nothing of Discord or the store.
package planlauncher

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// Session is the Tern session every plan tab lives in.
	Session = "gtd-review"
	// MaxRequestBytes caps the launch JSON read from stdin.
	MaxRequestBytes = 64 << 10
	// MaxTitleRunes caps the tab title.
	MaxTitleRunes = 80
)

//go:embed omp-plan.yml
var overlay []byte

//go:embed omp-assist.yml
var assistOverlay []byte

// ErrUnknownCommand is returned for any SSH_ORIGINAL_COMMAND other than list-dirs, launch, relay-poll,
// relay-answer, relay-close and file-put. The caller exits 2.
var ErrUnknownCommand = errors.New("unknown command")

// safePath is the only charset allowed in a path that Tern places in a shell command line.
var safePath = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`)

// Request is the stdin JSON of `launch`.
type Request struct {
	Kind     string `json:"kind"` // plan | assist
	LaunchID int64  `json:"launch_id"`
	Dir      string `json:"dir"` // plan only; an assist launch runs in StateDir/assist-work
	Title    string `json:"title"`
	Prompt   string `json:"prompt"`
	// Files are paths that file-put returned; the prompt lists them. At most MaxLaunchFiles.
	Files []string `json:"files,omitempty"`
}

// Result is the stdout JSON of `launch`. TabNumber is 0 when the tab was opened but its number could not be read.
type Result struct {
	Session   string `json:"session"`
	TabID     int64  `json:"tab_id"`
	TabNumber int    `json:"tab_number"`
}

// Tern runs one `tern` invocation and returns its stdout.
type Tern interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

// ExecTern runs the tern binary on PATH. Tern env of the caller is dropped so the command talks to the daemon, not to
// a window; XDG_RUNTIME_DIR is filled in because sshd may not set it.
type ExecTern struct{}

// Run implements Tern.
func (ExecTern) Run(ctx context.Context, args ...string) ([]byte, error) {
	bin, err := FindBinary("tern")
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var env []string
	haveXDG := false
	for _, e := range os.Environ() {
		switch {
		case strings.HasPrefix(e, "TERN_"):
			continue
		case strings.HasPrefix(e, "XDG_RUNTIME_DIR="):
			haveXDG = true
		}
		env = append(env, e)
	}
	if !haveXDG {
		env = append(env, "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(os.Getuid()))
	}
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tern %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// FindBinary resolves name on PATH, else in ~/.local/bin: sshd runs a forced command with a minimal PATH.
func FindBinary(name string) (string, error) {
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(home, ".local", "bin", name)
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p, nil
	}
	return "", fmt.Errorf("%s not found on PATH or in %s", name, filepath.Dir(p))
}

// Launcher holds the allowed roots and where it writes.
type Launcher struct {
	Roots    []string // --root values
	StateDir string   // ~/.local/state/gtd-review
	Tern     Tern     // required
	Omp      string   // absolute path of omp; found on PATH or in ~/.local/bin at launch when empty
	Now      func() time.Time
	Rand     io.Reader // random source for prompt file names
	TmpDir   string    // where file-put stores uploads; empty means os.TempDir()
}

// Run executes one SSH_ORIGINAL_COMMAND: list-dirs, launch, relay-poll, relay-answer, relay-close or file-put.
func (l *Launcher) Run(ctx context.Context, command string, stdin io.Reader, stdout io.Writer) error {
	switch command {
	case "list-dirs":
		dirs, err := l.ListDirs()
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(dirs)
	case "launch":
		res, err := l.Launch(ctx, stdin)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(res)
	case "relay-poll":
		var req RelayPollRequest
		if err := decodeStrict(stdin, &req); err != nil {
			return err
		}
		res, err := l.Poll(req)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(res)
	case "relay-answer":
		var req RelayAnswerRequest
		if err := decodeStrict(stdin, &req); err != nil {
			return err
		}
		res, err := l.Answer(req)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(res)
	case "relay-close":
		var req RelayCloseRequest
		if err := decodeStrict(stdin, &req); err != nil {
			return err
		}
		return l.CloseRelay(req)
	case "file-put":
		res, err := l.PutFile(stdin)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(res)
	default:
		return ErrUnknownCommand
	}
}

// decodeStrict reads one JSON document of at most MaxRequestBytes from stdin into v, refusing unknown fields.
func decodeStrict(stdin io.Reader, v any) error {
	raw, err := io.ReadAll(io.LimitReader(stdin, MaxRequestBytes+1))
	if err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	if len(raw) > MaxRequestBytes {
		return fmt.Errorf("request larger than %d bytes", MaxRequestBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad request JSON: %w", err)
	}
	if dec.More() {
		return errors.New("bad request JSON: trailing data")
	}
	return nil
}

// ListDirs returns the allowed directories as sorted absolute paths with symlinks resolved. A root that contains
// .git is itself one option; any other root offers its direct non-hidden child directories, minus names ending in
// -wt, judged on the resolved path, which must be a single segment under the root. Missing roots are skipped.
func (l *Launcher) ListDirs() ([]string, error) {
	seen := map[string]bool{}
	dirs := []string{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			dirs = append(dirs, p)
		}
	}
	for _, root := range l.Roots {
		real, err := filepath.EvalSymlinks(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(filepath.Join(real, ".git")); err == nil {
			add(real)
			continue
		}
		entries, err := os.ReadDir(real)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			child, err := filepath.EvalSymlinks(filepath.Join(real, e.Name()))
			if err != nil {
				continue // dangling link
			}
			if fi, err := os.Stat(child); err != nil || !fi.IsDir() {
				continue
			}
			// Judge the resolved path: one segment under the root, so a link cannot reach a nested, hidden or -wt dir.
			rel, err := filepath.Rel(real, child)
			if err != nil || rel == "." || strings.ContainsRune(rel, filepath.Separator) || rel == ".." ||
				strings.HasPrefix(rel, ".") || strings.HasSuffix(rel, "-wt") {
				continue
			}
			add(child)
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

// Launch validates the request on stdin, writes the prompt and overlay files and the relay dir, and opens the Tern tab.
func (l *Launcher) Launch(ctx context.Context, stdin io.Reader) (Result, error) {
	raw, err := io.ReadAll(io.LimitReader(stdin, MaxRequestBytes+1))
	if err != nil {
		return Result{}, fmt.Errorf("read request: %w", err)
	}
	if len(raw) > MaxRequestBytes {
		return Result{}, fmt.Errorf("request larger than %d bytes", MaxRequestBytes)
	}
	var req Request
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return Result{}, fmt.Errorf("bad request JSON: %w", err)
	}
	if dec.More() {
		return Result{}, errors.New("bad request JSON: trailing data")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return Result{}, errors.New("empty prompt")
	}
	if req.Kind != KindPlan && req.Kind != KindAssist {
		return Result{}, fmt.Errorf("unknown kind %q", req.Kind)
	}
	if req.LaunchID <= 0 {
		return Result{}, errors.New("launch_id must be positive")
	}
	var dir string
	overlayName, overlayData := "omp-plan.yml", overlay
	if req.Kind == KindAssist {
		if req.Dir != "" {
			return Result{}, errors.New("assist launches take no dir")
		}
		dir = filepath.Join(l.StateDir, "assist-work")
		overlayName, overlayData = "omp-assist.yml", assistOverlay
	} else if dir, err = l.allowedDir(req.Dir); err != nil {
		return Result{}, err
	}
	if err := l.checkLaunchFiles(req.Files); err != nil {
		return Result{}, err
	}
	title := cleanTitle(req.Title)
	exe, err := os.Executable()
	if err != nil {
		return Result{}, err
	}
	prompt := req.Prompt + "\n\n"
	if len(req.Files) > 0 {
		prompt += filesBlock(req.Kind, req.Files) + "\n\n"
	}
	prompt += relayBlock(req.Kind, req.LaunchID, exe)

	promptDir := filepath.Join(l.StateDir, "prompts")
	overlayPath := filepath.Join(l.StateDir, overlayName)
	name, err := l.promptName()
	if err != nil {
		return Result{}, err
	}
	promptPath := filepath.Join(promptDir, name)
	// Tern joins the command args and hands them to $SHELL -c, so only paths this process generated may appear,
	// and only from a charset a shell leaves alone.
	omp := l.Omp
	if omp == "" {
		if omp, err = FindBinary("omp"); err != nil {
			return Result{}, err
		}
	}
	command := []string{omp, "--config", overlayPath, "@" + promptPath}
	for _, p := range []string{omp, overlayPath, promptPath} {
		if !safePath.MatchString(p) {
			return Result{}, fmt.Errorf("path %q has characters outside [A-Za-z0-9/._-]", p)
		}
	}

	if err := os.MkdirAll(promptDir, 0o700); err != nil {
		return Result{}, err
	}
	if err := os.Chmod(l.StateDir, 0o700); err != nil {
		return Result{}, err
	}
	if err := os.Chmod(promptDir, 0o700); err != nil {
		return Result{}, err
	}
	if req.Kind == KindAssist {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Result{}, err
		}
	}
	unlock, err := lockLaunch(filepath.Join(l.StateDir, "launch.lock"))
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	l.prune(promptDir)
	if err := writeFile(promptPath, []byte(prompt), true); err != nil {
		return Result{}, err
	}
	launched := false
	defer func() {
		if !launched {
			os.Remove(promptPath)
		}
	}()
	if err := writeFile(overlayPath, overlayData, false); err != nil {
		return Result{}, err
	}
	if err := l.initRelay(req.Kind, req.LaunchID); err != nil {
		return Result{}, err
	}

	sessions, err := l.sessions(ctx)
	if err != nil {
		return Result{}, err
	}
	have := hasSession(sessions)
	args := []string{"new", "tab", Session}
	if !have {
		args = []string{"new", "session", Session}
	}
	args = append(args, "--cwd", dir, "--keep-open", "--json", "--")
	args = append(args, command...)
	out, err := l.Tern.Run(ctx, args...)
	if err != nil {
		return Result{}, err
	}
	// The tab runs from now on and reads the prompt file. Nothing below may fail the launch: a retry would open a
	// second omp session.
	launched = true
	res := Result{Session: Session}
	var made struct {
		Tab   int64 `json:"tab"`
		Block int64 `json:"block"`
	}
	if err := json.Unmarshal(out, &made); err != nil {
		slog.Warn("plan launch: tern new output unreadable", "err", err)
		return res, nil
	}
	res.TabID = made.Tab
	if sessions, err := l.sessions(ctx); err != nil {
		slog.Warn("plan launch: tab number unknown", "err", err)
	} else {
		for _, s := range sessions {
			if s.Name != Session {
				continue
			}
			for _, t := range s.Tabs {
				if t.ID == made.Tab {
					res.TabNumber = t.Number
				}
			}
		}
		if res.TabNumber == 0 {
			slog.Warn("plan launch: tab not found in tern ls", "tab", made.Tab)
		}
	}
	if title != "" {
		// Best effort: the tab already runs; a failed rename must not fail the launch.
		_, _ = l.Tern.Run(ctx, "rename", strconv.FormatInt(made.Block, 10), title)
	}
	return res, nil
}

// allowedDir returns the resolved dir when it equals one entry of ListDirs exactly.
func (l *Launcher) allowedDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("dir %q is not an absolute path", dir)
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("dir %q is not an allowed directory", dir)
	}
	allowed, err := l.ListDirs()
	if err != nil {
		return "", err
	}
	for _, a := range allowed {
		if a == real {
			return a, nil
		}
	}
	return "", fmt.Errorf("dir %q is not an allowed directory", dir)
}

func (l *Launcher) promptName() (string, error) {
	var b [8]byte
	if _, err := io.ReadFull(l.Rand, b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%d-%s.md", l.Now().Unix(), hex.EncodeToString(b[:])), nil
}

func hasSession(sessions []ternSession) bool {
	for _, s := range sessions {
		if s.Name == Session {
			return true
		}
	}
	return false
}

// PromptMaxAge is how long a prompt file stays after its launch.
const PromptMaxAge = 14 * 24 * time.Hour

// prune removes prompt files older than PromptMaxAge. Best effort.
func (l *Launcher) prune(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := l.Now().Add(-PromptMaxAge)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() && fi.ModTime().Before(cutoff) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

type ternSession struct {
	Name string `json:"name"`
	Tabs []struct {
		ID     int64 `json:"id"`
		Number int   `json:"number"`
	} `json:"tabs"`
}

func (l *Launcher) sessions(ctx context.Context) ([]ternSession, error) {
	out, err := l.Tern.Run(ctx, "ls", "--json")
	if err != nil {
		return nil, err
	}
	var v struct {
		Sessions []ternSession `json:"sessions"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("tern ls output: %w", err)
	}
	return v.Sessions, nil
}

// writeFile writes path with mode 0600 (exclusive when excl, else replacing atomically).
func writeFile(path string, data []byte, excl bool) error {
	if excl {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	tmp := path + ".tmp" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// lockLaunch takes an exclusive flock on path so concurrent launches run one at a time; the returned func releases it.
func lockLaunch(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { f.Close() }, nil
}

// cleanTitle drops control, format and line/paragraph separator characters, strips leading dashes, and cuts to MaxTitleRunes.
func cleanTitle(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == utf8.RuneError || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, s)
	// A leading dash would read as a flag to tern rename, which has no -- separator.
	s = strings.TrimLeft(strings.TrimSpace(s), "- ")
	if r := []rune(s); len(r) > MaxTitleRunes {
		s = string(r[:MaxTitleRunes])
	}
	return s
}
