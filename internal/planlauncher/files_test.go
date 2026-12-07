package planlauncher

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func putInput(name string, size int64, data string) string {
	h, _ := json.Marshal(FilePutRequest{Name: name, Size: size})
	return string(h) + "\n" + data
}

func tmpLauncher(t *testing.T) *Launcher {
	t.Helper()
	l := newLauncher(t, &fakeTern{sessions: lsOne, newOut: `{"session":1,"tab":9,"block":10}`})
	l.TmpDir = realTemp(t)
	return l
}

func put(t *testing.T, l *Launcher, in string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	if err := l.Run(context.Background(), "file-put", strings.NewReader(in), &out); err != nil {
		return "", err
	}
	var res FilePutResult
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return res.Path, nil
}

func TestFilePutStoresBytesInOwnDir(t *testing.T) {
	l := tmpLauncher(t)
	p1, err := put(t, l, putInput("a b.txt", 5, "hello"))
	if err != nil {
		t.Fatal(err)
	}
	p2, err := put(t, l, putInput("a b.txt", 5, "world"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(p1) == filepath.Dir(p2) {
		t.Fatal("files share a dir")
	}
	if b, _ := os.ReadFile(p1); string(b) != "hello" {
		t.Fatalf("content %q", b)
	}
	if filepath.Base(p1) != "a b.txt" || filepath.Dir(filepath.Dir(p1)) != l.TmpDir ||
		!strings.HasPrefix(filepath.Base(filepath.Dir(p1)), "gtd-review-files-") {
		t.Fatalf("path %s", p1)
	}
	for p, mode := range map[string]os.FileMode{filepath.Dir(p1): 0o700, p1: 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != mode {
			t.Fatalf("%s mode %v err %v", p, fi.Mode().Perm(), err)
		}
	}
}

func TestFilePutRejects(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"short":       {putInput("a", 5, "hi"), "shorter than its size"},
		"long":        {putInput("a", 2, "hello"), "longer than its size"},
		"size 0":      {putInput("a", 0, ""), "file size must be 1..26214400 bytes"},
		"too big":     {putInput("a", MaxFileBytes+1, "x"), "file size must be 1..26214400 bytes"},
		"no header":   {"", "read file header"},
		"bad header":  {"{\"name\":\"a\",\"size\":1,\"x\":1}\nx", "bad request JSON"},
		"huge header": {strings.Repeat("x", 5000), "header larger than"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			l := tmpLauncher(t)
			_, err := put(t, l, c.in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v want %q", err, c.want)
			}
			if ents, _ := os.ReadDir(l.TmpDir); len(ents) != 0 {
				t.Fatalf("left %v", ents)
			}
		})
	}
}

func TestSafeFileName(t *testing.T) {
	long := strings.Repeat("a", 150) + ".pdf"
	cases := map[string]string{
		"../../x.sh": "x.sh", `..\..\y.sh`: "y.sh", ".env": "env", "": "file", "..": "file", "  ": "file",
		"a:b*c?.txt": "a_b_c_.txt", "résumé 1.pdf": "résumé 1.pdf", "dir/": "dir",
	}
	for in, want := range cases {
		if got := safeFileName(in); got != want {
			t.Errorf("safeFileName(%q) = %q want %q", in, got, want)
		}
	}
	got := safeFileName(long)
	if len([]rune(got)) != 100 || !strings.HasSuffix(got, ".pdf") {
		t.Errorf("long name %q", got)
	}
}

func launchWithFiles(t *testing.T, l *Launcher, kind string, files []string) (*fakeTern, error) {
	t.Helper()
	tern := l.Tern.(*fakeTern)
	req := Request{Kind: kind, LaunchID: 3, Prompt: "p", Files: files}
	if kind == KindPlan {
		root := realTemp(t)
		mkdirs(t, root, "proj")
		l.Roots = []string{root}
		req.Dir = filepath.Join(root, "proj")
	}
	b, _ := json.Marshal(req)
	_, err := l.Launch(context.Background(), bytes.NewReader(b))
	return tern, err
}

func TestLaunchFilesBlock(t *testing.T) {
	for kind, tail := range map[string]string{
		KindAssist: "If Alex should keep one, say so in your summary.",
		KindPlan:   "To keep one longer, copy it somewhere else.",
	} {
		t.Run(kind, func(t *testing.T) {
			l := tmpLauncher(t)
			p, err := put(t, l, putInput("card.jpg", 3, "abc"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := launchWithFiles(t, l, kind, []string{p}); err != nil {
				t.Fatal(err)
			}
			ents, _ := os.ReadDir(filepath.Join(l.StateDir, "prompts"))
			b, _ := os.ReadFile(filepath.Join(l.StateDir, "prompts", ents[0].Name()))
			block := "## Files from Alex\n\n- " + p + "\n\nThese files are in /tmp and are deleted after about a day. Read them where they are. " + tail
			i, j := strings.Index(string(b), block), strings.Index(string(b), "## Reaching Alex")
			if !strings.HasPrefix(string(b), "p\n\n") || i < 0 || j < i {
				t.Fatalf("prompt %q", b)
			}
			if !strings.Contains(string(b), "paths under /tmp") {
				t.Fatalf("relay block lacks the files bullet: %q", b)
			}
		})
	}
}

func TestLaunchRejectsBadFiles(t *testing.T) {
	l := tmpLauncher(t)
	good, err := put(t, l, putInput("a.txt", 1, "x"))
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(realTemp(t), "gtd-review-files-1", "a.txt")
	_ = os.MkdirAll(filepath.Dir(outside), 0o700)
	_ = os.WriteFile(outside, []byte("x"), 0o600)
	wrongPrefix := filepath.Join(l.TmpDir, "other", "a.txt")
	_ = os.MkdirAll(filepath.Dir(wrongPrefix), 0o700)
	_ = os.WriteFile(wrongPrefix, []byte("x"), 0o600)
	link := filepath.Join(filepath.Dir(good), "link")
	_ = os.Symlink(outside, link)
	missing := filepath.Join(l.TmpDir, "gtd-review-files-gone", "a.txt")
	many := make([]string, 11)
	for i := range many {
		many[i] = good
	}
	cases := map[string]struct {
		files []string
		want  string
	}{
		"outside":  {[]string{outside}, "not a gtd-review upload"},
		"prefix":   {[]string{wrongPrefix}, "not a gtd-review upload"},
		"relative": {[]string{"a.txt"}, "not a gtd-review upload"},
		"dotdot":   {[]string{filepath.Dir(good) + "/../" + filepath.Base(filepath.Dir(good)) + "/a.txt"}, "not a gtd-review upload"},
		"symlink":  {[]string{link}, "is gone"},
		"missing":  {[]string{missing}, "is gone (uploads last about a day); send it again"},
		"too many": {many, "at most 10 files"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			tern, err := launchWithFiles(t, l, KindAssist, c.files)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v want %q", err, c.want)
			}
			if len(tern.calls) != 0 {
				t.Fatalf("tern called: %v", tern.calls)
			}
		})
	}
}
