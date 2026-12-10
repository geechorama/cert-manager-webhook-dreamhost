package dreamhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const agentString = "cert-manager-webhook-dreamhost/0.3"
const dreamhostBaseUrl = "https://api.dreamhost.com/"

// Error codes returned by the DreamHost API that the client treats as success.
const (
	codeRecordAlreadyExists = "dns_record_already_exists"
	codeRecordNotFound      = "dns_record_not_found"
)

// Task statuses. The API documents the enum as extensible, so anything that is
// neither scheduled nor success is treated as a failure.
const (
	taskScheduled = "scheduled"
	taskSuccess   = "success"
)

// DNSClient creates and deletes DNS records using the DreamHost API v1.
//
// The legacy API (https://api.dreamhost.com/?key=...&cmd=dns-add_record) was
// retired in November 2026 and its keys do not work here. Keys for this API
// are created at https://panel.dreamhost.com/?tree=api.dashboard and need the
// DNS scope set to Full Access (dns:read and dns:write).
//
// Reference: https://developers.dreamhost.com
type DNSClient struct {
	apiKey  string
	client  *http.Client
	BaseURL *url.URL

	// TaskWait is how long CreateRecord and DeleteRecord wait for the
	// asynchronous task behind a write to finish. DreamHost can take minutes
	// to apply a DNS change, so running out of time is not an error: the task
	// is left to complete by itself. Zero means do not wait.
	TaskWait time.Duration
	// TaskPollInterval is the delay between task status checks.
	TaskPollInterval time.Duration
}

// APIError is an error response from the DreamHost API.
type APIError struct {
	StatusCode    int      `json:"-"`
	Code          string   `json:"code"`
	Message       string   `json:"message"`
	CorrelationID string   `json:"correlationId"`
	Details       []any    `json:"details,omitempty"`
	Required      []string `json:"requiredPermissions,omitempty"`
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("dreamhost API returned HTTP %d", e.StatusCode)
	if e.Code != "" {
		msg += " " + e.Code
	}
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if len(e.Required) > 0 {
		msg += fmt.Sprintf(" (API key needs %s)", strings.Join(e.Required, ", "))
	}
	if len(e.Details) > 0 {
		if d, err := json.Marshal(e.Details); err == nil {
			msg += " " + string(d)
		}
	}
	if e.CorrelationID != "" {
		msg += " [correlation id " + e.CorrelationID + "]"
	}
	return msg
}

// DNSRecordValue identifies a single record. Name is relative to Zone; use "@"
// for the zone apex.
type DNSRecordValue struct {
	Zone       string
	Name       string
	RecordType string
	Value      string
}

func (r *DNSRecordValue) validate() error {
	if r.Zone == "" {
		return errors.New("DNSRecordValue.Zone must not be empty")
	}
	if r.Name == "" {
		return errors.New("DNSRecordValue.Name must not be empty")
	}
	if r.RecordType != "TXT" {
		return fmt.Errorf("DNSRecordValue.RecordType must be TXT, got %q", r.RecordType)
	}
	if r.Value == "" {
		return errors.New("DNSRecordValue.Value must not be empty")
	}
	return nil
}

type dnsRecord struct {
	Name   string         `json:"name"`
	Domain string         `json:"domain"`
	Type   string         `json:"type"`
	Value  string         `json:"value"`
	Fields map[string]any `json:"fields"`
}

type task struct {
	TaskID string `json:"taskId"`
	Status string `json:"status"`
}

func NewClient(apiKey string, httpClient *http.Client, baseUrl string) (*DNSClient, error) {
	if apiKey == "" {
		return nil, errors.New("empty apiKey")
	}
	if httpClient == nil {
		httpClient = &http.Client{
			// There is no timeout by default.
			Timeout: time.Second * 15,
		}
	}
	if baseUrl == "" {
		baseUrl = dreamhostBaseUrl
	}

	apiUrl, err := url.Parse(baseUrl)
	if err != nil {
		return nil, fmt.Errorf("failed to parse URL: %w", err)
	}

	return &DNSClient{
		apiKey:           apiKey,
		client:           httpClient,
		BaseURL:          apiUrl,
		TaskWait:         30 * time.Second,
		TaskPollInterval: 5 * time.Second,
	}, nil
}

// CreateRecord creates a TXT record. It succeeds without doing anything if a
// record with the same name and value already exists.
func (c *DNSClient) CreateRecord(ctx context.Context, r DNSRecordValue) error {
	if err := r.validate(); err != nil {
		return err
	}

	existing, err := c.findRecord(ctx, r)
	if err != nil {
		return err
	}
	if existing != nil {
		return nil
	}

	body := map[string]any{
		"records": []map[string]any{{
			"name":   r.Name,
			"type":   r.RecordType,
			"fields": map[string]string{"content": r.Value},
		}},
	}
	var t task
	err = c.do(ctx, http.MethodPost, c.dnsPath(r.Zone), nil, body, &t)
	if isCode(err, codeRecordAlreadyExists) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.waitForTask(ctx, t)
}

// DeleteRecord deletes a TXT record. It succeeds without doing anything if no
// record with that name and value exists.
func (c *DNSClient) DeleteRecord(ctx context.Context, r DNSRecordValue) error {
	if err := r.validate(); err != nil {
		return err
	}

	existing, err := c.findRecord(ctx, r)
	if err != nil {
		return err
	}
	if existing == nil {
		return nil
	}

	// The API matches on the exact canonical value it returned from the list
	// call, which is not necessarily the string the record was created with.
	body := map[string]any{
		"record": map[string]string{
			"name":  existing.Name,
			"type":  existing.Type,
			"value": existing.Value,
		},
	}
	var t task
	err = c.do(ctx, http.MethodDelete, c.dnsPath(r.Zone), nil, body, &t)
	if isCode(err, codeRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.waitForTask(ctx, t)
}

// findRecord returns the existing record matching r, or nil if there is none.
func (c *DNSClient) findRecord(ctx context.Context, r DNSRecordValue) (*dnsRecord, error) {
	q := url.Values{}
	q.Set("name", r.Name)
	q.Set("type", r.RecordType)

	var list struct {
		Data []dnsRecord `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, c.dnsPath(r.Zone), q, nil, &list); err != nil {
		return nil, err
	}
	for i := range list.Data {
		rec := &list.Data[i]
		// The filters are applied server-side; check again so that a server
		// that ignores them can never make us delete an unrelated record.
		if rec.Type != r.RecordType || !strings.EqualFold(rec.Name, r.Name) {
			continue
		}
		if txtValueMatches(rec, r.Value) {
			return rec, nil
		}
	}
	return nil, nil
}

func txtValueMatches(rec *dnsRecord, want string) bool {
	if rec.Value == want || strings.Trim(rec.Value, `"`) == want {
		return true
	}
	content, ok := rec.Fields["content"].(string)
	return ok && content == want
}

// waitForTask polls a task until it finishes or TaskWait runs out. A task that
// is still scheduled when time runs out is not an error.
func (c *DNSClient) waitForTask(ctx context.Context, t task) error {
	deadline := time.Now().Add(c.TaskWait)
	for {
		switch t.Status {
		case taskSuccess:
			return nil
		case taskScheduled, "":
		default:
			return fmt.Errorf("dreamhost task %s ended with status %q", t.TaskID, t.Status)
		}
		if t.TaskID == "" || time.Now().Add(c.TaskPollInterval).After(deadline) {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.TaskPollInterval):
		}

		var next task
		if err := c.do(ctx, http.MethodGet, "v1/tasks/"+url.PathEscape(t.TaskID), nil, nil, &next); err != nil {
			return fmt.Errorf("failed to check dreamhost task %s: %w", t.TaskID, err)
		}
		if next.TaskID == "" {
			next.TaskID = t.TaskID
		}
		t = next
	}
}

func (c *DNSClient) dnsPath(zone string) string {
	return "v1/dns/" + url.PathEscape(zone)
}

func (c *DNSClient) do(ctx context.Context, method string, path string, query url.Values, body any, out any) error {
	u := *c.BaseURL
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	u.Path += path
	u.RawQuery = query.Encode()

	var reqBody io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to encode request: %w", err)
		}
		reqBody = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), reqBody)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("User-Agent", agentString)
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("HTTP request failed: %w", err)
	}
	defer func(Body io.ReadCloser) {
		_ = Body.Close()
	}(resp.Body)

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("failed to read HTTP body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		if json.Unmarshal(respBody, apiErr) != nil || apiErr.Code == "" {
			apiErr.Message = snippet(respBody)
		}
		return apiErr
	}

	if out == nil {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("failed to parse response (HTTP %d, %q): %w", resp.StatusCode, snippet(respBody), err)
	}
	return nil
}

func isCode(err error, code string) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == code
}

// snippet returns the start of a response body on one line, for error
// messages. The retired API answered with an HTML page and HTTP 200, so the
// start of an unexpected body is worth showing.
func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}
