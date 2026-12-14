package todoist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

type recorder struct{ slept []time.Duration }

func (r *recorder) sleep(_ context.Context, d time.Duration) error {
	r.slept = append(r.slept, d)
	return nil
}

func newTest(t *testing.T, h http.HandlerFunc) (*Client, *recorder) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	rec := &recorder{}
	return New("tok", WithBaseURL(srv.URL), WithSleep(rec.sleep)), rec
}

func TestListTasksPaginatesThreePages(t *testing.T) {
	var cursors []string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tasks" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("bad request %s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if got := r.URL.Query().Get("project_id"); got != "P1" {
			t.Errorf("project_id=%q", got)
		}
		if got := r.URL.Query().Get("limit"); got != "200" {
			t.Errorf("limit=%q", got)
		}
		cur := r.URL.Query().Get("cursor")
		cursors = append(cursors, cur)
		switch cur {
		case "":
			fmt.Fprint(w, `{"results":[{"id":"1"},{"id":"2"}],"next_cursor":"c2"}`)
		case "c2":
			fmt.Fprint(w, `{"results":[{"id":"3"}],"next_cursor":"c3"}`)
		case "c3":
			fmt.Fprint(w, `{"results":[{"id":"4"}],"next_cursor":null}`)
		default:
			t.Errorf("unexpected cursor %q", cur)
		}
	})
	got, err := c.ListTasks(context.Background(), TaskQuery{ProjectID: "P1"})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, tk := range got {
		ids = append(ids, tk.ID)
	}
	if strings.Join(ids, ",") != "1,2,3,4" {
		t.Errorf("ids=%v", ids)
	}
	if strings.Join(cursors, "|") != "|c2|c3" {
		t.Errorf("cursors=%q", cursors)
	}
}

func TestListCompletedTasksSendsWindowAndPaginates(t *testing.T) {
	var cursors []string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/tasks/completed/by_completion_date" || q.Get("since") != "2026-11-30T12:00:00Z" ||
			q.Get("until") != "2026-12-14T12:00:00Z" || q.Get("limit") != "200" {
			t.Errorf("url=%s", r.URL)
		}
		cursors = append(cursors, q.Get("cursor"))
		switch q.Get("cursor") {
		case "":
			fmt.Fprint(w, `{"items":[{"id":"1","parent_id":"p","completed_at":"2026-12-01T17:11:47.136000Z"}],"next_cursor":"c2"}`)
		case "c2":
			fmt.Fprint(w, `{"items":[{"id":"2"}]}`)
		default:
			t.Errorf("unexpected cursor %q", q.Get("cursor"))
		}
	})
	loc := time.FixedZone("EST", -5*3600)
	got, err := c.ListCompletedTasks(context.Background(), time.Date(2026, 11, 30, 7, 0, 0, 0, loc), time.Date(2026, 12, 14, 7, 0, 0, 0, loc))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ParentID != "p" || !got[0].CompletedAt.Equal(time.Date(2026, 12, 1, 17, 11, 47, 136000000, time.UTC)) || got[1].ID != "2" {
		t.Fatalf("tasks = %+v", got)
	}
	if strings.Join(cursors, "|") != "|c2" {
		t.Errorf("cursors=%q", cursors)
	}
}

func TestListTasksByFilterSendsQuery(t *testing.T) {
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tasks/filter" || r.URL.Query().Get("query") != "overdue & !#Someday/Maybe" {
			t.Errorf("url=%s", r.URL)
		}
		fmt.Fprint(w, `{"results":[{"id":"9","due":{"date":"2026-11-01","string":"Nov 1","lang":"en","is_recurring":false,"timezone":null}}],"next_cursor":null}`)
	})
	got, err := c.ListTasksByFilter(context.Background(), "overdue & !#Someday/Maybe")
	if err != nil || len(got) != 1 || got[0].Due == nil || got[0].Due.Date != "2026-11-01" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
}

func TestRetry429HonoursRetryAfterThenSucceeds(t *testing.T) {
	var n atomic.Int32
	c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"id":"1","content":"x"}`)
	})
	tk, err := c.GetTask(context.Background(), "1")
	if err != nil || tk.Content != "x" {
		t.Fatalf("tk=%+v err=%v", tk, err)
	}
	if len(rec.slept) != 1 || rec.slept[0] != 7*time.Second {
		t.Errorf("slept=%v", rec.slept)
	}
}

func TestRetry5xxBacksOffThenAPIError(t *testing.T) {
	var n atomic.Int32
	c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, "upstream down")
	})
	_, err := c.GetTask(context.Background(), "1")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 502 || ae.Body != "upstream down" {
		t.Fatalf("err=%v", err)
	}
	if n.Load() != 4 {
		t.Errorf("attempts=%d, want 4", n.Load())
	}
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	if fmt.Sprint(rec.slept) != fmt.Sprint(want) {
		t.Errorf("slept=%v want %v", rec.slept, want)
	}
}

func TestRetry429WithoutHeaderUsesBackoffAndKeepsBody(t *testing.T) {
	var n atomic.Int32
	var bodies []string
	c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"id":"1"}`)
	})
	_, err := c.CreateComment(context.Background(), "1", "hi")
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.slept) != 2 || rec.slept[0] != 500*time.Millisecond || rec.slept[1] != time.Second {
		t.Errorf("slept=%v", rec.slept)
	}
	for _, b := range bodies {
		if b != `{"content":"hi","task_id":"1"}` {
			t.Errorf("body=%q", b)
		}
	}
}

func TestClientErrorsAreNotRetried(t *testing.T) {
	var n atomic.Int32
	c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"bad"}`)
	})
	err := c.CloseTask(context.Background(), "1")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 400 {
		t.Fatalf("err=%v", err)
	}
	if n.Load() != 1 || len(rec.slept) != 0 {
		t.Errorf("attempts=%d slept=%v", n.Load(), rec.slept)
	}
}

func TestNotFound(t *testing.T) {
	var n atomic.Int32
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"Task not found"}`)
	})
	_, err := c.GetTask(context.Background(), "gone")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err=%v", err)
	}
	if n.Load() != 1 {
		t.Errorf("attempts=%d", n.Load())
	}
}

func TestContextCancelStopsBackoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	c := New("tok", WithBaseURL(srv.URL), WithSleep(func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}))
	_, err := c.GetTask(ctx, "1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v", err)
	}
}

func TestMoveTaskBodyAndValidation(t *testing.T) {
	var got string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + string(b)
		fmt.Fprint(w, `{"id":"1","project_id":"P"}`)
	})
	if _, err := c.MoveTask(context.Background(), "1", MoveParams{ProjectID: "P"}); err != nil {
		t.Fatal(err)
	}
	if got != `POST /tasks/1/move {"project_id":"P"}` {
		t.Errorf("got %q", got)
	}
	if _, err := c.MoveTask(context.Background(), "1", MoveParams{ProjectID: "P", SectionID: "S"}); err == nil {
		t.Error("two targets accepted")
	}
	if _, err := c.MoveTask(context.Background(), "1", MoveParams{}); err == nil {
		t.Error("no target accepted")
	}
}

func str(s string) *string { return &s }

func TestUpdateTask(t *testing.T) {
	recurring := Task{ID: "1", Due: &Due{Date: "2026-12-07", String: "every monday", IsRecurring: true}}
	plain := Task{ID: "2", Due: &Due{Date: "2026-12-07", String: "Dec 7"}}
	labels := []string{"@next", "en", "calls", "next"}
	withEn := Task{ID: "3", Labels: []string{"calls", "en"}}
	prio, _ := PriorityToAPI("p1")

	var bodies []string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, r.URL.Path+" "+string(b))
		fmt.Fprint(w, `{"id":"x"}`)
	})
	ctx := context.Background()

	if _, err := c.UpdateTask(ctx, plain, UpdateParams{Labels: &labels, Priority: &prio, Content: str("c"), DueString: str("tomorrow")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpdateTask(ctx, plain, UpdateParams{ClearDue: true}); err != nil {
		t.Fatal(err)
	}
	noEn := []string{"calls"}
	if _, err := c.UpdateTask(ctx, withEn, UpdateParams{Labels: &noEn}); err != nil {
		t.Fatal(err)
	}
	// Recurring: labels fine, any due change refused with no request.
	if _, err := c.UpdateTask(ctx, recurring, UpdateParams{Description: str("d")}); err != nil {
		t.Fatal(err)
	}
	n := len(bodies)
	for _, p := range []UpdateParams{{DueString: str("tomorrow")}, {ClearDue: true}} {
		if _, err := c.UpdateTask(ctx, recurring, p); !errors.Is(err, ErrRecurringDateChange) {
			t.Errorf("err=%v", err)
		}
	}
	if len(bodies) != n {
		t.Error("request sent for refused update")
	}
	// No fields: no request.
	if _, err := c.UpdateTask(ctx, plain, UpdateParams{}); err != nil || len(bodies) != n {
		t.Errorf("empty update err=%v bodies=%d", err, len(bodies))
	}

	want := []string{
		`/tasks/2 {"content":"c","due_string":"tomorrow","labels":["calls","next"],"priority":4}`,
		`/tasks/2 {"due_string":"no date"}`,
		`/tasks/3 {"labels":["calls","en"]}`,
		`/tasks/1 {"description":"d"}`,
	}
	if fmt.Sprint(bodies) != fmt.Sprint(want) {
		t.Errorf("bodies:\n got %q\nwant %q", bodies, want)
	}
}

func TestUpdateDueKeepsRecurrence(t *testing.T) {
	var bodies []string
	var resp string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		fmt.Fprint(w, resp)
	})
	ctx := context.Background()
	rec := Task{ID: "1", Due: &Due{Date: "2026-12-07", String: "every monday", IsRecurring: true}}
	one := Task{ID: "1", Due: &Due{Date: "2026-12-07", String: "Dec 7"}}
	resp = `{"id":"1","due":{"date":"2026-12-01","string":"every monday","is_recurring":true}}`
	if _, err := c.UpdateDue(ctx, rec, "2026-12-01"); err != nil {
		t.Fatal(err)
	}
	resp = `{"id":"1","due":{"date":"2026-12-01","string":"Dec 1","is_recurring":false}}`
	if _, err := c.UpdateDue(ctx, one, "2026-12-01"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpdateDue(ctx, Task{ID: "1"}, "2026-12-01"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"due_date":"2026-12-01","due_string":"every monday"}`,
		`{"due_date":"2026-12-01"}`,
		`{"due_date":"2026-12-01"}`,
	}
	if fmt.Sprint(bodies) != fmt.Sprint(want) {
		t.Errorf("bodies=%q", bodies)
	}
	// Failure shapes: recurrence lost, and date not applied (or due missing).
	resp = `{"id":"1","due":{"date":"2026-12-01","string":"Dec 1","is_recurring":false}}`
	if _, err := c.UpdateDue(ctx, rec, "2026-12-01"); !errors.Is(err, ErrRecurringDateChange) {
		t.Errorf("lost recurrence: err=%v", err)
	}
	resp = `{"id":"1","due":{"date":"2026-12-08","string":"every monday","is_recurring":true}}`
	if _, err := c.UpdateDue(ctx, rec, "2026-12-01"); err == nil {
		t.Error("wrong date accepted")
	}
	resp = `{"id":"1","due":null}`
	if _, err := c.UpdateDue(ctx, one, "2026-12-01"); err == nil {
		t.Error("cleared due accepted")
	}
	n := len(bodies)
	timed := Task{ID: "1", Due: &Due{Date: "2026-12-07T09:00:00", String: "every monday at 9", IsRecurring: true}}
	if _, err := c.UpdateDue(ctx, timed, "2026-12-01"); !errors.Is(err, ErrRecurringDateChange) {
		t.Errorf("err=%v", err)
	}
	if _, err := c.UpdateDue(ctx, one, "tomorrow"); err == nil {
		t.Error("non-ISO date accepted")
	}
	if len(bodies) != n {
		t.Errorf("requests for refused calls: %d", len(bodies)-n)
	}
}

func TestNonIdempotentWritesRetryOnly429(t *testing.T) {
	calls := map[string]func(*Client) error{
		"close":   func(c *Client) error { return c.CloseTask(context.Background(), "1") },
		"comment": func(c *Client) error { _, err := c.CreateComment(context.Background(), "1", "x"); return err },
	}
	for name, call := range calls {
		t.Run(name+" 5xx", func(t *testing.T) {
			var n atomic.Int32
			c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(503) })
			var ae *APIError
			if err := call(c); !errors.As(err, &ae) || ae.Status != 503 {
				t.Fatalf("err=%v", err)
			}
			if n.Load() != 1 || len(rec.slept) != 0 {
				t.Errorf("attempts=%d slept=%v", n.Load(), rec.slept)
			}
		})
		t.Run(name+" 429", func(t *testing.T) {
			var n atomic.Int32
			c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) {
				if n.Add(1) == 1 {
					w.WriteHeader(429)
					return
				}
				fmt.Fprint(w, `{"id":"c"}`)
			})
			if err := call(c); err != nil {
				t.Fatal(err)
			}
			if n.Load() != 2 || len(rec.slept) != 1 {
				t.Errorf("attempts=%d slept=%v", n.Load(), rec.slept)
			}
		})
	}
}

func TestRetry429EveryAttemptThenAPIError(t *testing.T) {
	var n atomic.Int32
	c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(429) })
	_, err := c.GetTask(context.Background(), "1")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 429 {
		t.Fatalf("err=%v", err)
	}
	want := []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}
	if n.Load() != 4 || fmt.Sprint(rec.slept) != fmt.Sprint(want) {
		t.Errorf("attempts=%d slept=%v", n.Load(), rec.slept)
	}
}

func TestCommentsAndCloseDelete(t *testing.T) {
	var seen []string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		switch {
		case r.Method == "GET" && r.URL.Path == "/comments":
			fmt.Fprint(w, `{"results":[{"id":"c1","item_id":"7","content":"hello","posted_at":"2026-11-30T21:16:51.606271Z","file_attachment":null}],"next_cursor":null}`)
		case r.Method == "POST" && r.URL.Path == "/comments":
			fmt.Fprint(w, `{"id":"c2","item_id":"7","content":"new"}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := context.Background()
	cs, err := c.ListComments(ctx, "7")
	if err != nil || len(cs) != 1 || cs[0].TaskID != "7" || cs[0].Content != "hello" || cs[0].PostedAt.IsZero() {
		t.Fatalf("cs=%+v err=%v", cs, err)
	}
	cm, err := c.CreateComment(ctx, "7", "new")
	if err != nil || cm.ID != "c2" {
		t.Fatalf("cm=%+v err=%v", cm, err)
	}
	if err := c.CloseTask(ctx, "7"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteTask(ctx, "7"); err != nil {
		t.Fatal(err)
	}
	want := "GET /comments?limit=200&task_id=7|POST /comments|POST /tasks/7/close|DELETE /tasks/7"
	if strings.Join(seen, "|") != want {
		t.Errorf("seen=%q", seen)
	}
}

func TestCaptureText(t *testing.T) {
	var pages int
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/activities" || q.Get("object_type") != "item" || q.Get("object_id") != "7" || q.Get("event_type") != "added" {
			t.Errorf("url=%s", r.URL)
		}
		pages++
		switch q.Get("cursor") {
		case "":
			fmt.Fprint(w, `{"results":[],"next_cursor":"n1"}`)
		default:
			fmt.Fprint(w, `{"results":[
				{"event_date":"2026-11-02T10:00:00Z","extra_data":{"content":"later"}},
				{"event_date":"2026-11-01T10:00:00Z","extra_data":{"content":"raw capture"}}],"next_cursor":null}`)
		}
	})
	got, err := c.CaptureText(context.Background(), "7")
	if err != nil || got != "raw capture" || pages != 2 {
		t.Fatalf("got=%q err=%v pages=%d", got, err, pages)
	}
}

func TestCaptureTextNone(t *testing.T) {
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[],"next_cursor":null}`)
	})
	if got, err := c.CaptureText(context.Background(), "7"); err != nil || got != "" {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestDecodeTask(t *testing.T) {
	var tk Task
	err := json.Unmarshal([]byte(`{"id":"1","project_id":"P","section_id":null,"parent_id":null,"labels":["en","next"],
		"priority":4,"checked":false,"is_deleted":false,"note_count":2,"added_at":"2026-11-30T21:16:41.832890Z",
		"due":{"date":"2026-12-01","timezone":null,"string":"every monday","lang":"en","is_recurring":true}}`), &tk)
	if err != nil || tk.SectionID != "" || tk.Due == nil || !tk.Due.IsRecurring || tk.NoteCount != 2 || tk.AddedAt.IsZero() {
		t.Fatalf("tk=%+v err=%v", tk, err)
	}
}

func TestCaptureTextPageLimitIsAnError(t *testing.T) {
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"results":[],"next_cursor":"more"}`)
	})
	if got, err := c.CaptureText(context.Background(), "7"); err == nil {
		t.Fatalf("got=%q, want error", got)
	}
}

func TestCreateTask(t *testing.T) {
	var method, path, body string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		method, path, body = r.Method, r.URL.Path, string(b)
		fmt.Fprint(w, `{"id":"n1","content":"call Bob","project_id":"p1"}`)
	})
	got, err := c.CreateTask(context.Background(), CreateParams{Content: "call Bob", ProjectID: "p1", Labels: []string{"next"}})
	if err != nil {
		t.Fatal(err)
	}
	if method != "POST" || path != "/tasks" {
		t.Errorf("request = %s %s", method, path)
	}
	if body != `{"content":"call Bob","labels":["next"],"project_id":"p1"}` {
		t.Errorf("body = %s", body)
	}
	if got.ID != "n1" || got.Content != "call Bob" || got.ProjectID != "p1" {
		t.Errorf("task = %+v", got)
	}
}

func TestCreateTaskSendsAllFields(t *testing.T) {
	var body string
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		fmt.Fprint(w, `{"id":"n1"}`)
	})
	_, err := c.CreateTask(context.Background(), CreateParams{Content: "c", Description: "d", ProjectID: "p", SectionID: "s", ParentID: "t9", Labels: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"content":"c","description":"d","labels":["a","b"],"parent_id":"t9","project_id":"p","section_id":"s"}`; body != want {
		t.Errorf("body = %s", body)
	}
}

func TestCreateTaskNeedsContent(t *testing.T) {
	var n atomic.Int32
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) { n.Add(1) })
	_, err := c.CreateTask(context.Background(), CreateParams{ProjectID: "p"})
	if err == nil || err.Error() != "todoist: create task needs content" {
		t.Fatalf("err = %v", err)
	}
	if n.Load() != 0 {
		t.Errorf("requests = %d", n.Load())
	}
}

func TestCreateTaskIsNotRetriedOn5xx(t *testing.T) {
	var n atomic.Int32
	c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := c.CreateTask(context.Background(), CreateParams{Content: "x"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 503 {
		t.Fatalf("err = %v", err)
	}
	if n.Load() != 1 || len(rec.slept) != 0 {
		t.Errorf("attempts=%d slept=%v", n.Load(), rec.slept)
	}
}

func TestListProjectsSectionsLabels(t *testing.T) {
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		cur := r.URL.Query().Get("cursor")
		switch r.URL.Path {
		case "/projects":
			if cur == "" {
				fmt.Fprint(w, `{"results":[{"id":"p1","name":"Inbox","inbox_project":true},{"id":"p2","name":"Sub","parent_id":"p1","is_archived":true}],"next_cursor":"c2"}`)
			} else {
				fmt.Fprint(w, `{"results":[{"id":"p3","name":"Gone","is_deleted":true}],"next_cursor":null}`)
			}
		case "/sections":
			if cur == "" {
				fmt.Fprint(w, `{"results":[{"id":"s1","name":"A","project_id":"p1"}],"next_cursor":"c2"}`)
			} else {
				fmt.Fprint(w, `{"results":[{"id":"s2","name":"B","project_id":"p2","is_archived":true,"is_deleted":true}],"next_cursor":null}`)
			}
		case "/labels":
			if cur == "" {
				fmt.Fprint(w, `{"results":[{"id":"l1","name":"next"}],"next_cursor":"c2"}`)
			} else {
				fmt.Fprint(w, `{"results":[{"id":"l2","name":"@waiting_for"}],"next_cursor":null}`)
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	ctx := context.Background()

	projects, err := c.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantP := []Project{
		{ID: "p1", Name: "Inbox", InboxProject: true},
		{ID: "p2", Name: "Sub", ParentID: "p1", IsArchived: true},
		{ID: "p3", Name: "Gone", IsDeleted: true},
	}
	if fmt.Sprint(projects) != fmt.Sprint(wantP) {
		t.Errorf("projects = %+v, want %+v", projects, wantP)
	}

	sections, err := c.ListSections(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	wantS := []Section{
		{ID: "s1", Name: "A", ProjectID: "p1"},
		{ID: "s2", Name: "B", ProjectID: "p2", IsArchived: true, IsDeleted: true},
	}
	if fmt.Sprint(sections) != fmt.Sprint(wantS) {
		t.Errorf("sections = %+v, want %+v", sections, wantS)
	}

	labels, err := c.ListLabels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantL := []Label{{ID: "l1", Name: "next"}, {ID: "l2", Name: "waiting_for"}}
	if fmt.Sprint(labels) != fmt.Sprint(wantL) {
		t.Errorf("labels = %+v, want %+v", labels, wantL)
	}
}

func TestAPIErrorFormat(t *testing.T) {
	short := &APIError{Status: 404, Body: "no such task"}
	if got, want := short.Error(), "todoist: HTTP 404: no such task"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	long := &APIError{Status: 400, Body: strings.Repeat("x", 400)}
	if got, want := long.Error(), "todoist: HTTP 400: "+strings.Repeat("x", 300)+"..."; got != want {
		t.Errorf("long Error() = %q, want %q", got, want)
	}
	exact := &APIError{Status: 400, Body: strings.Repeat("y", 300)}
	if got, want := exact.Error(), "todoist: HTTP 400: "+strings.Repeat("y", 300); got != want {
		t.Errorf("300-byte Error() = %q, want %q", got, want)
	}
}

func TestAPIErrorTruncatesAtRune(t *testing.T) {
	e := &APIError{Status: 400, Body: strings.Repeat("a", 299) + "é"}
	if got := e.Error(); !utf8.ValidString(got) {
		t.Errorf("Error() is not valid UTF-8: %q", got)
	}
}

func TestOversizeResponseIsAnError(t *testing.T) {
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Repeat(" ", maxBody+1))
	})
	_, err := c.GetTask(context.Background(), "1")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("err=%v, want response exceeds", err)
	}
}

func TestRetry429RetryAfterOverCapFailsFast(t *testing.T) {
	var n atomic.Int32
	c, rec := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "86400")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.GetTask(context.Background(), "1")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 429 {
		t.Fatalf("err=%v, want 429 APIError", err)
	}
	if n.Load() != 1 || len(rec.slept) != 0 {
		t.Errorf("requests=%d slept=%v, want 1 and none", n.Load(), rec.slept)
	}
}

func TestDecodeNormalizesLabels(t *testing.T) {
	c, _ := newTest(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"1","labels":["@next","home","next","@waiting_for"," @en "]}`)
	})
	tk, err := c.GetTask(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"en", "home", "next", "waiting_for"}; !slices.Equal(tk.Labels, want) {
		t.Errorf("Labels=%v want %v", tk.Labels, want)
	}
	var l Label
	if err := json.Unmarshal([]byte(`{"id":"1","name":"@waiting_for"}`), &l); err != nil || l.Name != "waiting_for" {
		t.Errorf("label=%+v err=%v", l, err)
	}
	a := Task{ID: "1", Labels: []string{"@next"}}
	b := Task{ID: "1", Labels: []string{"next"}}
	if Fingerprint(a) != Fingerprint(b) {
		t.Error("fingerprint differs between @next and next")
	}
}
