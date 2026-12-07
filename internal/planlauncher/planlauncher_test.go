package planlauncher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeTern struct {
	calls    [][]string
	sessions string // tern ls --json output
	newOut   string
	err      error
}

func (f *fakeTern) Run(_ context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	if f.err != nil {
		return nil, f.err
	}
	switch args[0] {
	case "ls":
		return []byte(f.sessions), nil
	case "new":
		return []byte(f.newOut), nil
	}
	return []byte("{}"), nil
}

func mkdirs(t *testing.T, base string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(base, n), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestListDirs(t *testing.T) {
	tmp := realTemp(t)
	plain := filepath.Join(tmp, "plain")
	mkdirs(t, plain, "b", "a", ".hidden", "repo-wt", "x-wt")
	if err := os.WriteFile(filepath.Join(plain, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	gitRoot := filepath.Join(tmp, "gitroot")
	mkdirs(t, gitRoot, ".git", "child")
	outside := filepath.Join(tmp, "outside")
	mkdirs(t, outside)
	if err := os.Symlink(outside, filepath.Join(plain, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(plain, "a"), filepath.Join(plain, "alias")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, plain, "a/deep")
	for name, target := range map[string]string{
		"nested": filepath.Join(plain, "a", "deep"), "tohidden": filepath.Join(plain, ".hidden"), "towt": filepath.Join(plain, "x-wt"),
	} {
		if err := os.Symlink(target, filepath.Join(plain, name)); err != nil {
			t.Fatal(err)
		}
	}
	l := &Launcher{Roots: []string{plain, gitRoot, filepath.Join(tmp, "missing")}}
	got, err := l.ListDirs()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{gitRoot, filepath.Join(plain, "a"), filepath.Join(plain, "b")}
	// sorted by string: gitroot < plain/a < plain/b
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func newLauncher(t *testing.T, tern *fakeTern, roots ...string) *Launcher {
	t.Helper()
	return &Launcher{
		Roots:    roots,
		StateDir: filepath.Join(realTemp(t), "state"),
		Tern:     tern,
		Omp:      "/home/u/.local/bin/omp",
		Now:      func() time.Time { return time.Unix(1700000000, 0) },
		Rand:     bytes.NewReader([]byte{1, 2, 3, 4, 5, 6, 7, 8}),
	}
}

const lsOne = `{"sessions":[{"name":"gtd-review","tabs":[{"id":5,"number":1},{"id":9,"number":2}]}]}`

func TestLaunchArgsAndFiles(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	dir := filepath.Join(root, "proj")
	tern := &fakeTern{sessions: lsOne, newOut: `{"session":1,"tab":9,"block":10}`}
	l := newLauncher(t, tern, root)
	prompt := "do $(rm -rf /) `x` 'y'\n"
	req, _ := json.Marshal(Request{Kind: KindPlan, LaunchID: 1, Dir: dir, Title: "t\x1b[31mitle", Prompt: prompt})
	res, err := l.Launch(context.Background(), bytes.NewReader(req))
	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Session: "gtd-review", TabID: 9, TabNumber: 2}) {
		t.Fatalf("result %+v", res)
	}
	pf := filepath.Join(l.StateDir, "prompts", "1700000000-0102030405060708.md")
	ov := filepath.Join(l.StateDir, "omp-plan.yml")
	wantNew := []string{"new", "tab", "gtd-review", "--cwd", dir, "--keep-open", "--json", "--", "/home/u/.local/bin/omp", "--config", ov, "@" + pf}
	if !reflect.DeepEqual(tern.calls[1], wantNew) {
		t.Fatalf("new args %v\nwant %v", tern.calls[1], wantNew)
	}
	for _, c := range tern.calls {
		for _, a := range c {
			if strings.Contains(a, "auto-approve") || strings.Contains(a, "approval-mode") {
				t.Fatalf("forbidden arg %q", a)
			}
		}
	}
	if got := tern.calls[len(tern.calls)-1]; !reflect.DeepEqual(got, []string{"rename", "10", "t[31mitle"}) {
		t.Fatalf("rename %v", got)
	}
	b, _ := os.ReadFile(pf)
	if want := prompt + "\n\n"; !strings.HasPrefix(string(b), want) || !strings.Contains(string(b), "relay done --launch 1") ||
		strings.Contains(string(b), "relay result") {
		t.Fatalf("prompt file %q", b)
	}
	if _, err := os.Stat(filepath.Join(l.StateDir, "relay", "1", "meta.json")); err != nil {
		t.Fatal(err)
	}
	for p, mode := range map[string]os.FileMode{l.StateDir: 0o700, filepath.Dir(pf): 0o700, pf: 0o600, ov: 0o600} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != mode {
			t.Fatalf("%s mode %v err %v want %v", p, fi.Mode().Perm(), err, mode)
		}
	}
	if b, _ = os.ReadFile(ov); !strings.Contains(string(b), "defaultOnStartup: true") {
		t.Fatalf("overlay %q lacks plan.defaultOnStartup", b)
	}
}

func TestLaunchCreatesSession(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	tern := &fakeTern{sessions: `{"sessions":[{"name":"other","tabs":[]}]}`, newOut: `{"session":1,"tab":9,"block":10}`}
	l := newLauncher(t, tern, root)
	// after creation, ls reports the tab
	req, _ := json.Marshal(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "proj"), Prompt: "p"})
	tern.sessions = `{"sessions":[{"name":"gtd-review","tabs":[{"id":9,"number":1}]}]}`
	// first ls must lack the session: swap output per call
	calls := 0
	l.Tern = ternFunc(func(args ...string) ([]byte, error) {
		tern.calls = append(tern.calls, args)
		switch args[0] {
		case "ls":
			calls++
			if calls == 1 {
				return []byte(`{"sessions":[]}`), nil
			}
			return []byte(tern.sessions), nil
		case "new":
			return []byte(tern.newOut), nil
		}
		return nil, nil
	})
	res, err := l.Launch(context.Background(), bytes.NewReader(req))
	if err != nil {
		t.Fatal(err)
	}
	if res.TabNumber != 1 || tern.calls[1][1] != "session" {
		t.Fatalf("res %+v calls %v", res, tern.calls)
	}
	for _, c := range tern.calls {
		if c[0] == "rename" {
			t.Fatal("rename without title")
		}
	}
}

type ternFunc func(args ...string) ([]byte, error)

func (f ternFunc) Run(_ context.Context, args ...string) ([]byte, error) { return f(args...) }

func TestLaunchValidation(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj", "proj-wt")
	outside := realTemp(t)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(root, "proj")
	j := func(r Request) string { b, _ := json.Marshal(r); return string(b) }
	cases := map[string]struct {
		in   string
		want string
	}{
		"unknown dir":      {j(Request{Kind: KindPlan, LaunchID: 1, Dir: outside, Prompt: "p"}), "not an allowed directory"},
		"prefix not exact": {j(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(proj, "sub"), Prompt: "p"}), "not an allowed directory"},
		"root itself":      {j(Request{Kind: KindPlan, LaunchID: 1, Dir: root, Prompt: "p"}), "not an allowed directory"},
		"wt dir":           {j(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "proj-wt"), Prompt: "p"}), "not an allowed directory"},
		"symlink escape":   {j(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "link"), Prompt: "p"}), "not an allowed directory"},
		"relative":         {j(Request{Kind: KindPlan, LaunchID: 1, Dir: "proj", Prompt: "p"}), "not an absolute"},
		"oversize":         {j(Request{Kind: KindPlan, LaunchID: 1, Dir: proj, Prompt: strings.Repeat("x", MaxRequestBytes)}), "larger than"},
		"bad json":         {`{"dir":`, "bad request JSON"},
		"unknown field":    {`{"dir":"/","prompt":"p","cmd":"x"}`, "bad request JSON"},
		"trailing":         {j(Request{Kind: KindPlan, LaunchID: 1, Dir: proj, Prompt: "p"}) + `{}`, "trailing"},
		"empty prompt":     {j(Request{Kind: KindPlan, LaunchID: 1, Dir: proj, Prompt: " \n"}), "empty prompt"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			tern := &fakeTern{}
			l := newLauncher(t, tern, root)
			_, err := l.Launch(context.Background(), strings.NewReader(c.in))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v want %q", err, c.want)
			}
			if len(tern.calls) != 0 {
				t.Fatalf("tern called: %v", tern.calls)
			}
			if _, err := os.Stat(l.StateDir); err == nil {
				t.Fatal("state written for rejected request")
			}
		})
	}
}

func TestLaunchUnsafeStatePath(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	tern := &fakeTern{}
	l := newLauncher(t, tern, root)
	l.StateDir = filepath.Join(realTemp(t), "bad dir;rm")
	req, _ := json.Marshal(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "proj"), Prompt: "p"})
	_, err := l.Launch(context.Background(), bytes.NewReader(req))
	if err == nil || !strings.Contains(err.Error(), "outside [A-Za-z0-9/._-]") {
		t.Fatalf("err %v", err)
	}
	if len(tern.calls) != 0 {
		t.Fatal("tern called")
	}
	if _, err := os.Stat(l.StateDir); err == nil {
		t.Fatal("state written")
	}
}

func TestLaunchAfterTernNewNeverFails(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	req, _ := json.Marshal(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "proj"), Prompt: "p"})
	for name, c := range map[string]struct {
		ls, out string
		lsErr   bool
	}{
		"tab missing in ls": {ls: lsOne, out: `{"session":1,"tab":77,"block":78}`},
		"ls fails":          {ls: lsOne, out: `{"session":1,"tab":9,"block":10}`, lsErr: true},
		"unreadable output": {ls: lsOne, out: `not json`},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLauncher(t, nil, root)
			lsCalls := 0
			l.Tern = ternFunc(func(args ...string) ([]byte, error) {
				switch args[0] {
				case "ls":
					lsCalls++
					if lsCalls == 2 && c.lsErr {
						return nil, errors.New("ls broke")
					}
					return []byte(c.ls), nil
				case "new":
					return []byte(c.out), nil
				}
				return nil, nil
			})
			res, err := l.Launch(context.Background(), bytes.NewReader(req))
			if err != nil {
				t.Fatalf("launch must succeed once the tab exists: %v", err)
			}
			if res.TabNumber != 0 || res.Session != "gtd-review" {
				t.Fatalf("res %+v", res)
			}
			entries, _ := os.ReadDir(filepath.Join(l.StateDir, "prompts"))
			if len(entries) != 1 {
				t.Fatalf("prompt file must stay for the running tab: %v", entries)
			}
		})
	}
}

func TestLaunchWaitsForLaunchLock(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	tern := &fakeTern{sessions: lsOne, newOut: `{"session":1,"tab":9,"block":10}`}
	l := newLauncher(t, tern, root)
	if err := os.MkdirAll(l.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockLaunch(filepath.Join(l.StateDir, "launch.lock"))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "proj"), Prompt: "p"})
	done := make(chan error, 1)
	go func() {
		_, err := l.Launch(context.Background(), bytes.NewReader(req))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("launch finished while the lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("launch did not finish after the lock was released")
	}
}

func TestLaunchPrunesOldPrompts(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	tern := &fakeTern{sessions: lsOne, newOut: `{"session":1,"tab":9,"block":10}`}
	l := newLauncher(t, tern, root)
	dir := filepath.Join(l.StateDir, "prompts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := l.Now()
	for name, age := range map[string]time.Duration{"old.md": 15 * 24 * time.Hour, "new.md": 13 * 24 * time.Hour} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	req, _ := json.Marshal(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "proj"), Prompt: "p"})
	if _, err := l.Launch(context.Background(), bytes.NewReader(req)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "old.md")); err == nil {
		t.Fatal("old prompt kept")
	}
	if _, err := os.Stat(filepath.Join(dir, "new.md")); err != nil {
		t.Fatal("recent prompt removed")
	}
}

func TestCleanTitle(t *testing.T) {
	for in, want := range map[string]string{
		"--json":                 "json",
		"- -x":                   "x",
		"a\u2028b\u2029c":        "abc",
		"a\u202eb\u200bc":        "abc",
		"a\x00b\nc":              "abc",
		strings.Repeat("é", 100): strings.Repeat("é", MaxTitleRunes),
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("cleanTitle(%q) = %q want %q", in, got, want)
		}
	}
}

func TestRun(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	l := newLauncher(t, &fakeTern{}, root)
	var out bytes.Buffer
	if err := l.Run(context.Background(), "list-dirs", nil, &out); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != fmt.Sprintf("[%q]", filepath.Join(root, "proj")) {
		t.Fatalf("out %q", out.String())
	}
	empty := newLauncher(t, &fakeTern{}, filepath.Join(root, "none"))
	out.Reset()
	if err := empty.Run(context.Background(), "list-dirs", nil, &out); err != nil || strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("out %q err %v", out.String(), err)
	}
	for _, cmd := range []string{"", "bash -c id", "list-dirs ", "launch; id"} {
		if err := l.Run(context.Background(), cmd, nil, &out); !errors.Is(err, ErrUnknownCommand) {
			t.Fatalf("%q: %v", cmd, err)
		}
	}
}

func TestLaunchTernFailureRemovesPrompt(t *testing.T) {
	root := realTemp(t)
	mkdirs(t, root, "proj")
	tern := &fakeTern{err: errors.New("no daemon")}
	l := newLauncher(t, tern, root)
	req, _ := json.Marshal(Request{Kind: KindPlan, LaunchID: 1, Dir: filepath.Join(root, "proj"), Prompt: "p"})
	if _, err := l.Launch(context.Background(), bytes.NewReader(req)); err == nil {
		t.Fatal("want error")
	}
	entries, _ := os.ReadDir(filepath.Join(l.StateDir, "prompts"))
	if len(entries) != 0 {
		t.Fatalf("leftover prompt files: %v", entries)
	}
}

// A failed rename must not leave the temp file behind: the state directory is listed by prune and sessions.
func TestWriteFileRenameFailureRemovesTemp(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	if err := os.MkdirAll(filepath.Join(target, "busy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(target, []byte("{}"), false); err == nil {
		t.Fatal("rename over a non-empty directory succeeded")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "state.json" {
		t.Errorf("dir holds %v, want only state.json", entries)
	}
}
