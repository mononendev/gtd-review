// Package todoist is a typed client for the Todoist API v1.
package todoist

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is the Todoist API v1 root.
	DefaultBaseURL = "https://api.todoist.com/api/v1"

	maxAttempts   = 4 // for 429 and 5xx
	pageLimit     = 200
	maxBody       = 16 << 20
	maxRetryAfter = 30 * time.Second
	// maxActivityPages bounds CaptureText; the filtered result is one event.
	maxActivityPages = 10
)

var (
	// ErrNotFound is returned for HTTP 404.
	ErrNotFound = errors.New("todoist: not found")
	// ErrRecurringDateChange is returned when a change would drop the
	// recurrence of a recurring task. The task must be changed in Todoist.
	ErrRecurringDateChange = errors.New("todoist: cannot change the date of this recurring task; change it in Todoist")
)

// APIError is a non-2xx response that was not retried or ran out of retries.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	body := e.Body
	if len(body) > 300 {
		body = strings.ToValidUTF8(body[:300], "") + "..."
	}
	return fmt.Sprintf("todoist: HTTP %d: %s", e.Status, body)
}

// Client talks to the Todoist API. It is safe for concurrent use.
type Client struct {
	baseURL string
	token   string
	hc      *http.Client
	sleep   func(ctx context.Context, d time.Duration) error
}

// Option configures New.
type Option func(*Client)

// WithBaseURL sets the API root (tests point it at an httptest server).
func WithBaseURL(u string) Option { return func(c *Client) { c.baseURL = strings.TrimRight(u, "/") } }

// WithHTTPClient replaces the default HTTP client (30 s timeout).
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// WithSleep replaces the backoff sleep (tests inject a recorder).
func WithSleep(f func(ctx context.Context, d time.Duration) error) Option {
	return func(c *Client) { c.sleep = f }
}

// New returns a client that authenticates with token.
func New(token string, opts ...Option) *Client {
	c := &Client{
		baseURL: DefaultBaseURL,
		token:   token,
		hc:      &http.Client{Timeout: 30 * time.Second},
		sleep:   sleepCtx,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// backoff is the wait after failed attempt n (1-based): 500 ms, 1 s, 2 s.
func backoff(n int) time.Duration { return 500 * time.Millisecond << (n - 1) }

// do sends one logical request with retry on 429 and 5xx and returns the body
// of the first 2xx response. out may be nil.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	return c.send(ctx, true, method, path, query, body, out)
}

// send is do with a choice about 5xx: for non-idempotent writes retry5xx is
// false, so only 429 (the request was not processed) is retried.
func (c *Client) send(ctx context.Context, retry5xx bool, method, path string, query url.Values, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return fmt.Errorf("todoist: encode %s %s: %w", method, path, err)
		}
	}
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	for attempt := 1; ; attempt++ {
		var rd io.Reader
		if payload != nil {
			rd = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, rd)
		if err != nil {
			return fmt.Errorf("todoist: %s %s: %w", method, path, err)
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "gtd-review")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return fmt.Errorf("todoist: %s %s: %w", method, path, err)
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		resp.Body.Close()
		if rerr != nil {
			return fmt.Errorf("todoist: read %s %s: %w", method, path, rerr)
		}
		if len(data) > maxBody && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return fmt.Errorf("todoist: %s %s: response exceeds %d bytes", method, path, maxBody)
		}
		switch {
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			if out == nil || len(bytes.TrimSpace(data)) == 0 {
				return nil
			}
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("todoist: decode %s %s: %w", method, path, err)
			}
			return nil
		case resp.StatusCode == http.StatusNotFound:
			return fmt.Errorf("%w: %s %s", ErrNotFound, method, path)
		}
		retryable := resp.StatusCode == http.StatusTooManyRequests || (retry5xx && resp.StatusCode >= 500)
		if !retryable || attempt == maxAttempts {
			return &APIError{Status: resp.StatusCode, Body: strings.TrimSpace(string(data))}
		}
		delay := backoff(attempt)
		if resp.StatusCode == http.StatusTooManyRequests {
			if s, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && s >= 0 {
				if time.Duration(s)*time.Second > maxRetryAfter {
					return &APIError{Status: resp.StatusCode, Body: strings.TrimSpace(string(data))}
				}
				delay = time.Duration(s) * time.Second
			}
		}
		if err := c.sleep(ctx, delay); err != nil {
			return err
		}
	}
}

type page[T any] struct {
	Results    []T    `json:"results"`
	NextCursor string `json:"next_cursor"`
}

// listAll follows next_cursor until it is empty.
func listAll[T any](ctx context.Context, c *Client, path string, query url.Values) ([]T, error) {
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	q.Set("limit", strconv.Itoa(pageLimit))
	var all []T
	for {
		var p page[T]
		if err := c.do(ctx, http.MethodGet, path, q, nil, &p); err != nil {
			return nil, err
		}
		all = append(all, p.Results...)
		if p.NextCursor == "" {
			return all, nil
		}
		q.Set("cursor", p.NextCursor)
	}
}

// ListProjects returns all projects.
func (c *Client) ListProjects(ctx context.Context) ([]Project, error) {
	return listAll[Project](ctx, c, "/projects", nil)
}

// ListSections returns the sections of projectID, or all sections if empty.
func (c *Client) ListSections(ctx context.Context, projectID string) ([]Section, error) {
	q := url.Values{}
	if projectID != "" {
		q.Set("project_id", projectID)
	}
	return listAll[Section](ctx, c, "/sections", q)
}

// ListLabels returns all personal labels.
func (c *Client) ListLabels(ctx context.Context) ([]Label, error) {
	return listAll[Label](ctx, c, "/labels", nil)
}

// ListTasks returns active tasks matching q, across all pages.
func (c *Client) ListTasks(ctx context.Context, q TaskQuery) ([]Task, error) {
	v := url.Values{}
	for k, s := range map[string]string{"project_id": q.ProjectID, "section_id": q.SectionID, "parent_id": q.ParentID, "label": q.Label} {
		if s != "" {
			v.Set(k, s)
		}
	}
	return listAll[Task](ctx, c, "/tasks", v)
}

// ListTasksByFilter returns active tasks matching a Todoist filter query such
// as "overdue", across all pages.
func (c *Client) ListTasksByFilter(ctx context.Context, query string) ([]Task, error) {
	return listAll[Task](ctx, c, "/tasks/filter", url.Values{"query": {query}})
}

// ListCompletedTasks returns the tasks completed from since to until, across all pages. Todoist limits the window to
// about three months.
func (c *Client) ListCompletedTasks(ctx context.Context, since, until time.Time) ([]Task, error) {
	q := url.Values{
		"since": {since.UTC().Format(time.RFC3339)},
		"until": {until.UTC().Format(time.RFC3339)},
		"limit": {strconv.Itoa(pageLimit)},
	}
	var all []Task
	for {
		var p struct {
			Items      []Task `json:"items"`
			NextCursor string `json:"next_cursor"`
		}
		if err := c.do(ctx, http.MethodGet, "/tasks/completed/by_completion_date", q, nil, &p); err != nil {
			return nil, err
		}
		all = append(all, p.Items...)
		if p.NextCursor == "" {
			return all, nil
		}
		q.Set("cursor", p.NextCursor)
	}
}

// GetTask returns one task. A deleted or unknown task is ErrNotFound. A
// completed task is returned with Checked set.
func (c *Client) GetTask(ctx context.Context, id string) (Task, error) {
	var t Task
	err := c.do(ctx, http.MethodGet, "/tasks/"+url.PathEscape(id), nil, nil, &t)
	return t, err
}

// MoveTask moves a task to a project, section or parent and returns it.
func (c *Client) MoveTask(ctx context.Context, id string, p MoveParams) (Task, error) {
	body := map[string]string{}
	for k, s := range map[string]string{"project_id": p.ProjectID, "section_id": p.SectionID, "parent_id": p.ParentID} {
		if s != "" {
			body[k] = s
		}
	}
	if len(body) != 1 {
		return Task{}, errors.New("todoist: MoveTask needs exactly one of ProjectID, SectionID, ParentID")
	}
	var t Task
	err := c.do(ctx, http.MethodPost, "/tasks/"+url.PathEscape(id)+"/move", nil, body, &t)
	return t, err
}

// UpdateTask changes fields of cur's task in place and returns the result. It
// returns ErrRecurringDateChange, before any request, if p changes the due
// date of a recurring task.
func (c *Client) UpdateTask(ctx context.Context, cur Task, p UpdateParams) (Task, error) {
	body := map[string]any{}
	if p.Content != nil {
		body["content"] = *p.Content
	}
	if p.Description != nil {
		body["description"] = *p.Description
	}
	if p.Labels != nil {
		// `en` is never added or removed by the bot: keep exactly what the task had.
		hadEn := slices.Contains(NormalizeLabels(cur.Labels), "en")
		labels := slices.DeleteFunc(NormalizeLabels(*p.Labels), func(l string) bool { return l == "en" })
		if hadEn {
			labels = NormalizeLabels(append(labels, "en"))
		}
		body["labels"] = labels
	}
	if p.Priority != nil {
		body["priority"] = *p.Priority
	}
	if p.DueString != nil && p.ClearDue {
		return Task{}, errors.New("todoist: UpdateParams: DueString and ClearDue are exclusive")
	}
	if p.DueString != nil || p.ClearDue {
		if cur.Recurring() {
			return Task{}, ErrRecurringDateChange
		}
		if p.ClearDue {
			// Verified live: "no date" clears the due date; null does not.
			body["due_string"] = "no date"
		} else {
			body["due_string"] = *p.DueString
		}
	}
	if len(body) == 0 {
		return cur, nil
	}
	return c.update(ctx, cur.ID, body)
}

// UpdateDue sets the due date of cur's task to date (YYYY-MM-DD) and keeps
// recurrence. Verified live: for a recurring task, due_date alone turns it
// into a one-off, while due_string (the original recurrence text) together
// with due_date keeps due.is_recurring and the text. A recurring task whose
// due has a time is refused (not verified).
func (c *Client) UpdateDue(ctx context.Context, cur Task, date string) (Task, error) {
	if _, err := time.Parse("2006-01-02", date); err != nil {
		return Task{}, fmt.Errorf("todoist: UpdateDue: date %q is not YYYY-MM-DD", date)
	}
	body := map[string]any{"due_date": date}
	if cur.Recurring() {
		if strings.Contains(cur.Due.Date, "T") || cur.Due.String == "" {
			return Task{}, ErrRecurringDateChange
		}
		body["due_string"] = cur.Due.String
	}
	t, err := c.update(ctx, cur.ID, body)
	if err != nil {
		return t, err
	}
	if t.Due == nil || t.Due.Date != date {
		return t, fmt.Errorf("todoist: UpdateDue: task %s due is not %s after update", cur.ID, date)
	}
	if cur.Recurring() && !t.Due.IsRecurring {
		return t, fmt.Errorf("todoist: UpdateDue: task %s lost its recurrence: %w", cur.ID, ErrRecurringDateChange)
	}
	return t, nil
}

func (c *Client) update(ctx context.Context, id string, body map[string]any) (Task, error) {
	var t Task
	err := c.do(ctx, http.MethodPost, "/tasks/"+url.PathEscape(id), nil, body, &t)
	return t, err
}

// CreateTask adds a task. Create is not idempotent, so a 5xx is not retried.
func (c *Client) CreateTask(ctx context.Context, p CreateParams) (Task, error) {
	if p.Content == "" {
		return Task{}, errors.New("todoist: create task needs content")
	}
	body := map[string]any{"content": p.Content}
	if p.Description != "" {
		body["description"] = p.Description
	}
	if p.ProjectID != "" {
		body["project_id"] = p.ProjectID
	}
	if p.SectionID != "" {
		body["section_id"] = p.SectionID
	}
	if p.ParentID != "" {
		body["parent_id"] = p.ParentID
	}
	if len(p.Labels) > 0 {
		body["labels"] = p.Labels
	}
	var t Task
	err := c.send(ctx, false, http.MethodPost, "/tasks", nil, body, &t)
	return t, err
}

// CloseTask completes a task (a recurring task advances to its next date).
func (c *Client) CloseTask(ctx context.Context, id string) error {
	return c.send(ctx, false, http.MethodPost, "/tasks/"+url.PathEscape(id)+"/close", nil, nil, nil)
}

// DeleteTask deletes a task.
func (c *Client) DeleteTask(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/tasks/"+url.PathEscape(id), nil, nil, nil)
}

// ListComments returns the comments of a task, oldest first as the API
// returns them.
func (c *Client) ListComments(ctx context.Context, taskID string) ([]Comment, error) {
	return listAll[Comment](ctx, c, "/comments", url.Values{"task_id": {taskID}})
}

// CreateComment adds a comment to a task.
func (c *Client) CreateComment(ctx context.Context, taskID, content string) (Comment, error) {
	var cm Comment
	err := c.send(ctx, false, http.MethodPost, "/comments", nil, map[string]string{"task_id": taskID, "content": content}, &cm)
	return cm, err
}

type activity struct {
	EventDate time.Time `json:"event_date"`
	ExtraData struct {
		Content string `json:"content"`
	} `json:"extra_data"`
}

// CaptureText returns the content the task had when it was added, from its
// "added" activity event, or "" if there is none (for example the activity
// log does not reach back that far). Events appear in the log a few seconds
// after the change, so a task added moments ago may report "".
func (c *Client) CaptureText(ctx context.Context, taskID string) (string, error) {
	q := url.Values{
		"object_type": {"item"},
		"object_id":   {taskID},
		"event_type":  {"added"},
		"limit":       {strconv.Itoa(pageLimit)},
	}
	for i := 0; i < maxActivityPages; i++ {
		var p page[activity]
		if err := c.do(ctx, http.MethodGet, "/activities", q, nil, &p); err != nil {
			return "", err
		}
		if len(p.Results) > 0 {
			first := p.Results[0]
			for _, a := range p.Results[1:] {
				if a.EventDate.Before(first.EventDate) {
					first = a
				}
			}
			return first.ExtraData.Content, nil
		}
		if p.NextCursor == "" {
			return "", nil
		}
		q.Set("cursor", p.NextCursor)
	}
	return "", fmt.Errorf("todoist: CaptureText: task %s: more than %d activity pages", taskID, maxActivityPages)
}

// API is the set of Todoist calls the review code uses; *Client implements it
// and tests of other packages fake it.
type API interface {
	ListProjects(ctx context.Context) ([]Project, error)
	ListSections(ctx context.Context, projectID string) ([]Section, error)
	ListLabels(ctx context.Context) ([]Label, error)
	ListTasks(ctx context.Context, q TaskQuery) ([]Task, error)
	ListTasksByFilter(ctx context.Context, query string) ([]Task, error)
	ListCompletedTasks(ctx context.Context, since, until time.Time) ([]Task, error)
	GetTask(ctx context.Context, id string) (Task, error)
	MoveTask(ctx context.Context, id string, p MoveParams) (Task, error)
	UpdateTask(ctx context.Context, cur Task, p UpdateParams) (Task, error)
	UpdateDue(ctx context.Context, cur Task, date string) (Task, error)
	CreateTask(ctx context.Context, p CreateParams) (Task, error)
	CloseTask(ctx context.Context, id string) error
	DeleteTask(ctx context.Context, id string) error
	ListComments(ctx context.Context, taskID string) ([]Comment, error)
	CreateComment(ctx context.Context, taskID, content string) (Comment, error)
	CaptureText(ctx context.Context, taskID string) (string, error)
}

var _ API = (*Client)(nil)
