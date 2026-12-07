package planlauncher

import (
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mononendev/gtd-review/internal/assist"
	"github.com/mononendev/gtd-review/internal/proposer"
)

//go:embed relay-assist.md
var relayAssistBlock string

//go:embed relay-plan.md
var relayPlanBlock string

// Launch kinds.
const (
	KindPlan   = "plan"
	KindAssist = "assist"
)

// Relay message kinds.
const (
	MsgPost   = "post"
	MsgAsk    = "ask"
	MsgResult = "result"
	MsgDone   = "done"
)

// MaxRelayText caps the text of a post, ask or done, in runes.
const MaxRelayText = 1800

const (
	maxPollMessages = 20
	maxPollBytes    = 512 << 10
)

// askPollInterval is how often Relay.Ask looks for an answer.
var askPollInterval = 2 * time.Second

var relayIDPattern = regexp.MustCompile(`^[0-9]{19}-[0-9a-f]{8}$`)

// RelayAck tells the VM that the pod delivered a message, so the VM drops it from the outbox.
type RelayAck struct {
	LaunchID int64  `json:"launch_id"`
	ID       string `json:"id"`
}

// RelayPollRequest is the stdin JSON of `relay-poll`.
type RelayPollRequest struct {
	Ack []RelayAck `json:"ack"`
}

// RelayMessage is one message from a session to the user.
type RelayMessage struct {
	LaunchID int64           `json:"launch_id"`
	ID       string          `json:"id"`
	Kind     string          `json:"kind"` // post | ask | result | done
	Text     string          `json:"text"`
	Result   json.RawMessage `json:"result,omitempty"` // kind result only
	At       time.Time       `json:"at"`
}

// RelayPollResult is the stdout JSON of `relay-poll`.
type RelayPollResult struct {
	Messages []RelayMessage `json:"messages"`
}

// RelayAnswerRequest is the stdin JSON of `relay-answer`.
type RelayAnswerRequest struct {
	LaunchID int64  `json:"launch_id"`
	AskID    string `json:"ask_id"`
	Text     string `json:"text"`
}

// RelayAnswerResult is the stdout JSON of `relay-answer`. Waiting is true while a `relay ask` waits for the answer.
type RelayAnswerResult struct {
	Waiting bool `json:"waiting"`
}

// RelayCloseRequest is the stdin JSON of `relay-close`.
type RelayCloseRequest struct {
	LaunchID int64 `json:"launch_id"`
}

type relayMeta struct {
	Kind      string    `json:"kind"`
	CreatedAt time.Time `json:"created_at"`
}

type relayAnswer struct {
	Text string    `json:"text"`
	At   time.Time `json:"at"`
}

func relayDir(stateDir string, launchID int64) string {
	return filepath.Join(stateDir, "relay", strconv.FormatInt(launchID, 10))
}

// relayBlock renders the relay instructions appended to a launch prompt.
func relayBlock(kind string, launchID int64, exe string) string {
	block := relayPlanBlock
	if kind == KindAssist {
		block = relayAssistBlock
	}
	return strings.NewReplacer("{{LAUNCH_ID}}", strconv.FormatInt(launchID, 10), "{{BIN}}", exe).Replace(block)
}

// initRelay creates the relay dirs of a launch and its meta.json. A retry overwrites meta.json.
func (l *Launcher) initRelay(kind string, launchID int64) error {
	dir := relayDir(l.StateDir, launchID)
	for _, d := range []string{"outbox", "answers", "waiting"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return err
		}
	}
	meta, err := json.Marshal(relayMeta{Kind: kind, CreatedAt: l.now().UTC()})
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "meta.json"), meta, false)
}

func (l *Launcher) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Poll removes the acked messages from the outboxes and returns the oldest pending ones.
func (l *Launcher) Poll(req RelayPollRequest) (RelayPollResult, error) {
	for _, a := range req.Ack {
		if a.LaunchID <= 0 {
			return RelayPollResult{}, errors.New("ack launch_id must be positive")
		}
		if !relayIDPattern.MatchString(a.ID) {
			return RelayPollResult{}, fmt.Errorf("bad message id %q", a.ID)
		}
		err := os.Remove(filepath.Join(relayDir(l.StateDir, a.LaunchID), "outbox", a.ID+".json"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return RelayPollResult{}, err
		}
	}
	paths, err := filepath.Glob(filepath.Join(l.StateDir, "relay", "*", "outbox", "*.json"))
	if err != nil {
		return RelayPollResult{}, err
	}
	sort.Slice(paths, func(i, j int) bool { return filepath.Base(paths[i]) < filepath.Base(paths[j]) })
	res := RelayPollResult{Messages: []RelayMessage{}}
	size := 0
	for _, p := range paths {
		if len(res.Messages) >= maxPollMessages {
			break
		}
		id := strings.TrimSuffix(filepath.Base(p), ".json")
		launch, perr := strconv.ParseInt(filepath.Base(filepath.Dir(filepath.Dir(p))), 10, 64)
		var m RelayMessage
		raw, rerr := os.ReadFile(p)
		if rerr == nil {
			rerr = json.Unmarshal(raw, &m)
		}
		if perr != nil || rerr != nil || !relayIDPattern.MatchString(id) {
			slog.Warn("relay poll: bad outbox file", "path", p, "err", errors.Join(perr, rerr))
			if err := os.Rename(p, p+".bad"); err != nil {
				slog.Warn("relay poll: rename failed", "path", p, "err", err)
			}
			continue
		}
		m.LaunchID, m.ID = launch, id
		enc, err := json.Marshal(m)
		if err != nil {
			return RelayPollResult{}, err
		}
		if size+len(enc) > maxPollBytes && len(res.Messages) > 0 {
			break
		}
		size += len(enc)
		res.Messages = append(res.Messages, m)
	}
	return res, nil
}

// Answer stores the user's answer to ask ask_id for the waiting `relay ask`.
func (l *Launcher) Answer(req RelayAnswerRequest) (RelayAnswerResult, error) {
	dir := relayDir(l.StateDir, req.LaunchID)
	if req.LaunchID <= 0 {
		return RelayAnswerResult{}, fmt.Errorf("unknown launch %d", req.LaunchID)
	}
	if _, err := os.Stat(dir); err != nil {
		return RelayAnswerResult{}, fmt.Errorf("unknown launch %d", req.LaunchID)
	}
	if !relayIDPattern.MatchString(req.AskID) {
		return RelayAnswerResult{}, fmt.Errorf("bad ask id %q", req.AskID)
	}
	if strings.TrimSpace(req.Text) == "" {
		return RelayAnswerResult{}, errors.New("text is empty")
	}
	body, err := json.Marshal(relayAnswer{Text: req.Text, At: l.now().UTC()})
	if err != nil {
		return RelayAnswerResult{}, err
	}
	if err := writeFile(filepath.Join(dir, "answers", req.AskID+".json"), body, true); err != nil {
		if errors.Is(err, os.ErrExist) {
			return RelayAnswerResult{}, fmt.Errorf("ask %s already has an answer", req.AskID)
		}
		return RelayAnswerResult{}, err
	}
	_, err = os.Stat(filepath.Join(dir, "waiting", req.AskID))
	return RelayAnswerResult{Waiting: err == nil}, nil
}

// CloseRelay marks the relay of a launch closed. A launch without a relay dir is fine.
func (l *Launcher) CloseRelay(req RelayCloseRequest) error {
	if req.LaunchID <= 0 {
		return errors.New("launch_id must be positive")
	}
	dir := relayDir(l.StateDir, req.LaunchID)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return writeFile(filepath.Join(dir, "closed"), []byte{}, false)
}

// Relay is the session-side store: what `gtd-review relay` runs inside a Tern tab.
type Relay struct {
	StateDir string
	VaultDir string
	Now      func() time.Time
	Rand     io.Reader
}

// open checks that the relay exists and is not closed, and returns its dir and kind.
func (r *Relay) open(launchID int64) (dir, kind string, err error) {
	dir = relayDir(r.StateDir, launchID)
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return "", "", fmt.Errorf("unknown launch %d", launchID)
	}
	var meta relayMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", "", fmt.Errorf("relay for launch %d is damaged: %w", launchID, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "closed")); err == nil {
		return "", "", fmt.Errorf("relay for launch %d is closed", launchID)
	}
	return dir, meta.Kind, nil
}

func checkRelayText(text string, allowEmpty bool) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" && !allowEmpty {
		return "", errors.New("text is empty")
	}
	if utf8.RuneCountInString(text) > MaxRelayText {
		return "", fmt.Errorf("text is longer than %d characters; shorten it", MaxRelayText)
	}
	return text, nil
}

func (r *Relay) newID() (string, error) {
	var b [4]byte
	if _, err := io.ReadFull(r.Rand, b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%019d-%08x", r.Now().UnixNano(), binary.BigEndian.Uint32(b[:])), nil
}

func (r *Relay) enqueue(dir string, launchID int64, kind, text string, result json.RawMessage) (string, error) {
	id, err := r.newID()
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(RelayMessage{LaunchID: launchID, ID: id, Kind: kind, Text: text, Result: result, At: r.Now().UTC()})
	if err != nil {
		return "", err
	}
	if err := writeFile(filepath.Join(dir, "outbox", id+".json"), body, false); err != nil {
		return "", err
	}
	return id, nil
}

// Post queues a progress note and returns its message ID.
func (r *Relay) Post(launchID int64, text string) (string, error) {
	dir, _, err := r.open(launchID)
	if err != nil {
		return "", err
	}
	if text, err = checkRelayText(text, false); err != nil {
		return "", err
	}
	return r.enqueue(dir, launchID, MsgPost, text, nil)
}

// Ask queues a question and waits up to timeout for the user's answer.
func (r *Relay) Ask(ctx context.Context, launchID int64, text string, timeout time.Duration) (string, error) {
	dir, _, err := r.open(launchID)
	if err != nil {
		return "", err
	}
	if text, err = checkRelayText(text, false); err != nil {
		return "", err
	}
	id, err := r.enqueue(dir, launchID, MsgAsk, text, nil)
	if err != nil {
		return "", err
	}
	waiting := filepath.Join(dir, "waiting", id)
	if err := writeFile(waiting, []byte{}, false); err != nil {
		return "", err
	}
	defer os.Remove(waiting)
	answerPath := filepath.Join(dir, "answers", id+".json")
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(askPollInterval)
	defer tick.Stop()
	for {
		if raw, err := os.ReadFile(answerPath); err == nil {
			var a relayAnswer
			// A partial file fails to decode; the next tick reads the whole one.
			if json.Unmarshal(raw, &a) == nil {
				return a.Text, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-deadline.C:
			return "", fmt.Errorf("no answer within %s; the question stays open in Discord. Ask again later or ask the user in this tab", timeout)
		case <-tick.C:
		}
	}
}

// Result validates an assist result and queues it, then closes the relay.
func (r *Relay) Result(launchID int64, raw []byte) error {
	dir, kind, err := r.open(launchID)
	if err != nil {
		return err
	}
	if kind != KindAssist {
		return errors.New("relay result is only for assist sessions")
	}
	res, err := assist.Parse(raw)
	if err == nil {
		err = res.Validate()
	}
	if err != nil {
		return fmt.Errorf("result rejected: %w", err)
	}
	if _, err := os.Stat(r.VaultDir); err != nil {
		return fmt.Errorf("vault not found at %s", r.VaultDir)
	}
	if n := res.Note; n != nil {
		_, err := os.Stat(filepath.Join(r.VaultDir, filepath.FromSlash(n.Path)))
		exists := err == nil
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		switch {
		case n.Mode == proposer.NoteCreate && exists:
			return fmt.Errorf("note %s already exists; use mode append or another path", n.Path)
		case n.Mode == proposer.NoteAppend && !exists:
			return fmt.Errorf("note %s does not exist; use mode create", n.Path)
		}
	}
	if _, err := r.enqueue(dir, launchID, MsgResult, strings.TrimSpace(res.Summary), json.RawMessage(raw)); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "closed"), []byte{}, false)
}

// Done queues a finish message and closes the relay. The text may be empty.
func (r *Relay) Done(launchID int64, text string) error {
	dir, _, err := r.open(launchID)
	if err != nil {
		return err
	}
	if text, err = checkRelayText(text, true); err != nil {
		return err
	}
	if _, err := r.enqueue(dir, launchID, MsgDone, text, nil); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, "closed"), []byte{}, false)
}
