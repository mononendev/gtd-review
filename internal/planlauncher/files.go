package planlauncher

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// MaxFileBytes caps one file sent through file-put.
	MaxFileBytes = 25 << 20
	// MaxLaunchFiles caps the files named in one launch request.
	MaxLaunchFiles = 10

	// filesDirPrefix starts the name of every directory file-put creates under the temp dir.
	filesDirPrefix = "gtd-review-files-"
	maxFileHeader  = 4 << 10
	maxFileName    = 100
)

// FilePutRequest is the one-line JSON header of `file-put`; Size raw bytes of the file follow it after a newline.
type FilePutRequest struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// FilePutResult is the stdout JSON of `file-put`: the absolute path of the stored file.
type FilePutResult struct {
	Path string `json:"path"`
}

func (l *Launcher) tmpDir() string {
	if l.TmpDir != "" {
		return filepath.Clean(l.TmpDir)
	}
	return filepath.Clean(os.TempDir())
}

// PutFile reads a FilePutRequest header line and then exactly Size bytes from stdin, and stores them as a file in
// its own gtd-review-files-* directory under the temp dir. Each file gets its own top-level directory so that the
// daily /tmp reaper can remove it; nothing here deletes it later.
func (l *Launcher) PutFile(stdin io.Reader) (FilePutResult, error) {
	br := bufio.NewReaderSize(stdin, maxFileHeader)
	line, err := br.ReadSlice('\n')
	if err != nil {
		if errors.Is(err, bufio.ErrBufferFull) {
			return FilePutResult{}, fmt.Errorf("file header larger than %d bytes", maxFileHeader)
		}
		return FilePutResult{}, fmt.Errorf("read file header: %w", err)
	}
	var req FilePutRequest
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return FilePutResult{}, fmt.Errorf("bad request JSON: %w", err)
	}
	if dec.More() {
		return FilePutResult{}, errors.New("bad request JSON: trailing data")
	}
	if req.Size < 1 || req.Size > MaxFileBytes {
		return FilePutResult{}, fmt.Errorf("file size must be 1..%d bytes", MaxFileBytes)
	}
	dir, err := os.MkdirTemp(l.tmpDir(), filesDirPrefix)
	if err != nil {
		return FilePutResult{}, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()
	p := filepath.Join(dir, safeFileName(req.Name))
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return FilePutResult{}, err
	}
	_, err = io.CopyN(f, br, req.Size)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, io.EOF) {
		return FilePutResult{}, errors.New("file is shorter than its size")
	}
	if err != nil {
		return FilePutResult{}, err
	}
	var extra [1]byte
	if n, _ := br.Read(extra[:]); n > 0 {
		return FilePutResult{}, errors.New("file is longer than its size")
	}
	ok = true
	return FilePutResult{Path: p}, nil
}

// safeFileName reduces a client-supplied name to a single path segment of safe characters.
func safeFileName(name string) string {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '-' || r == '_' || r == ' ' {
			return r
		}
		return '_'
	}, name)
	name = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(name), "."))
	if utf8.RuneCountInString(name) > maxFileName {
		ext := path.Ext(name)
		if utf8.RuneCountInString(ext) > 20 {
			ext = ""
		}
		stem := []rune(strings.TrimSuffix(name, ext))
		name = string(stem[:maxFileName-utf8.RuneCountInString(ext)]) + ext
	}
	if name == "" {
		return "file"
	}
	return name
}

// checkLaunchFiles verifies that every path is a regular file that file-put stored under the temp dir.
func (l *Launcher) checkLaunchFiles(files []string) error {
	if len(files) > MaxLaunchFiles {
		return fmt.Errorf("at most %d files", MaxLaunchFiles)
	}
	tmp := l.tmpDir()
	for _, p := range files {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || filepath.Dir(filepath.Dir(p)) != tmp ||
			!strings.HasPrefix(filepath.Base(filepath.Dir(p)), filesDirPrefix) {
			return fmt.Errorf("file %s is not a gtd-review upload", p)
		}
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("file %s is gone (uploads last about a day); send it again", p)
		}
	}
	return nil
}

// filesBlock renders the prompt section that lists the uploaded files.
func filesBlock(kind string, files []string) string {
	var sb strings.Builder
	sb.WriteString("## Files from Alex\n\n")
	for _, p := range files {
		sb.WriteString("- " + p + "\n")
	}
	sb.WriteString("\nThese files are in /tmp and are deleted after about a day. Read them where they are. ")
	if kind == KindAssist {
		sb.WriteString("If Alex should keep one, say so in your summary.")
	} else {
		sb.WriteString("To keep one longer, copy it somewhere else.")
	}
	return sb.String()
}
