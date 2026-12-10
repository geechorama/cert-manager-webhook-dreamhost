package solvertest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
)

// FakeAPI is an in-memory stand-in for the parts of the DreamHost API v1 that
// the webhook uses: list, create and delete on /v1/dns/{domain}, and
// /v1/tasks/{taskId}. Writes take effect immediately, but the task they return
// reports "scheduled" for the first TaskPolls status checks, like the real API.
type FakeAPI struct {
	Server *httptest.Server

	// APIKey is the bearer token the fake accepts.
	APIKey string
	// TaskPolls is how many status checks a task answers "scheduled" to
	// before it reports TaskResult.
	TaskPolls int
	// TaskResult is the final status of every task. Defaults to "success".
	TaskResult string
	// QuoteValues makes the fake return TXT values wrapped in double quotes,
	// and require the quoted form on delete, to exercise the "use the
	// canonical value from the list call" rule.
	QuoteValues bool
	// OnAdd and OnDelete are called with the record's FQDN and raw value.
	OnAdd    func(fqdn string, value string)
	OnDelete func(fqdn string, value string)

	mu       sync.Mutex
	records  map[string][]fakeRecord // by zone
	tasks    map[string]int          // task id -> status checks so far
	nextTask int
	requests []string
}

type fakeRecord struct {
	name  string
	value string
}

func NewFakeAPI(apiKey string) *FakeAPI {
	f := &FakeAPI{
		APIKey:     apiKey,
		TaskResult: "success",
		records:    make(map[string][]fakeRecord),
		tasks:      make(map[string]int),
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.handle))
	return f
}

func (f *FakeAPI) Close() {
	f.Server.Close()
}

// Requests returns "METHOD /path" for every request received so far.
func (f *FakeAPI) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// Values returns the raw TXT values stored for a relative name in a zone.
func (f *FakeAPI) Values(zone string, name string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.records[zone] {
		if r.name == name {
			out = append(out, r.value)
		}
	}
	return out
}

func (f *FakeAPI) canonical(value string) string {
	if f.QuoteValues {
		return `"` + value + `"`
	}
	return value
}

func fqdn(zone string, name string) string {
	if name == "@" {
		return zone
	}
	return name + "." + zone
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code string, message string) {
	writeJSON(w, status, map[string]string{
		"code":          code,
		"message":       message,
		"correlationId": "00000000-0000-0000-0000-000000000000",
	})
}

func (f *FakeAPI) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)

	if r.Header.Get("Authorization") != "Bearer "+f.APIKey {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Authentication is required or the API key is invalid.")
		return
	}

	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/tasks/") && r.Method == http.MethodGet:
		f.handleTask(w, strings.TrimPrefix(r.URL.Path, "/v1/tasks/"))
	case strings.HasPrefix(r.URL.Path, "/v1/dns/"):
		zone := strings.TrimPrefix(r.URL.Path, "/v1/dns/")
		switch r.Method {
		case http.MethodGet:
			f.handleList(w, r, zone)
		case http.MethodPost:
			f.handleCreate(w, r, zone)
		case http.MethodDelete:
			f.handleDelete(w, r, zone)
		default:
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed.")
		}
	default:
		writeError(w, http.StatusNotFound, "not_found", "Not found.")
	}
}

func (f *FakeAPI) newTask(w http.ResponseWriter) {
	f.nextTask++
	id := strconv.Itoa(f.nextTask)
	f.tasks[id] = 0
	w.Header().Set("Location", "/v1/tasks/"+id)
	writeJSON(w, http.StatusAccepted, map[string]string{"taskId": id, "status": "scheduled"})
}

func (f *FakeAPI) handleTask(w http.ResponseWriter, id string) {
	checks, ok := f.tasks[id]
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "The task does not exist.")
		return
	}
	f.tasks[id] = checks + 1
	status := "scheduled"
	if checks >= f.TaskPolls {
		status = f.TaskResult
	}
	writeJSON(w, http.StatusOK, map[string]string{"taskId": id, "status": status})
}

func (f *FakeAPI) handleList(w http.ResponseWriter, r *http.Request, zone string) {
	names := r.URL.Query().Get("name")
	types := r.URL.Query().Get("type")
	data := []map[string]any{}
	if types == "" || strings.Contains(","+types+",", ",TXT,") {
		for _, rec := range f.records[zone] {
			if names != "" && !strings.Contains(","+names+",", ","+rec.name+",") {
				continue
			}
			data = append(data, map[string]any{
				"name":        rec.name,
				"domain":      fqdn(zone, rec.name),
				"type":        "TXT",
				"value":       f.canonical(rec.value),
				"fields":      map[string]string{"content": rec.value},
				"isProtected": false,
				"managedBy":   nil,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data})
}

func (f *FakeAPI) handleCreate(w http.ResponseWriter, r *http.Request, zone string) {
	var body struct {
		Records []struct {
			Name   string `json:"name"`
			Type   string `json:"type"`
			Fields struct {
				Content string `json:"content"`
			} `json:"fields"`
		} `json:"records"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || len(body.Records) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_parameter", "Invalid request parameters.")
		return
	}
	for _, in := range body.Records {
		if in.Type != "TXT" || in.Name == "" || in.Fields.Content == "" || strings.HasSuffix(in.Name, zone) {
			writeError(w, http.StatusBadRequest, "invalid_parameter", "Invalid request parameters.")
			return
		}
		for _, rec := range f.records[zone] {
			if rec.name == in.Name && rec.value == in.Fields.Content {
				writeError(w, http.StatusConflict, "dns_record_already_exists", "The DNS record already exists.")
				return
			}
		}
	}
	for _, in := range body.Records {
		f.records[zone] = append(f.records[zone], fakeRecord{in.Name, in.Fields.Content})
		if f.OnAdd != nil {
			f.OnAdd(fqdn(zone, in.Name), in.Fields.Content)
		}
	}
	f.newTask(w)
}

func (f *FakeAPI) handleDelete(w http.ResponseWriter, r *http.Request, zone string) {
	var body struct {
		Record struct {
			Name  string `json:"name"`
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"record"`
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Record.Type != "TXT" {
		writeError(w, http.StatusBadRequest, "invalid_parameter", "Invalid request parameters.")
		return
	}
	for i, rec := range f.records[zone] {
		if rec.name == body.Record.Name && f.canonical(rec.value) == body.Record.Value {
			f.records[zone] = append(f.records[zone][:i], f.records[zone][i+1:]...)
			if f.OnDelete != nil {
				f.OnDelete(fqdn(zone, rec.name), rec.value)
			}
			f.newTask(w)
			return
		}
	}
	writeError(w, http.StatusNotFound, "dns_record_not_found", "The DNS record was not found.")
}
