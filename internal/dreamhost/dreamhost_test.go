package dreamhost

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/nprzy/cert-manager-webhook-dreamhost/internal/solvertest"
	"github.com/stretchr/testify/assert"
)

const testKey = "apikey123"

var ctx = context.Background()

func testRecord() DNSRecordValue {
	return DNSRecordValue{Zone: "example.com", Name: "_acme-challenge", RecordType: "TXT", Value: "testValue"}
}

func newTestClient(t *testing.T, api *solvertest.FakeAPI) *DNSClient {
	c, err := NewClient(api.APIKey, nil, api.Server.URL)
	assert.Nil(t, err, "expect NewClient err to be nil")
	c.TaskPollInterval = time.Millisecond
	c.TaskWait = time.Second
	return c
}

func TestNewClientWithMinimalArgs(t *testing.T) {
	c, err := NewClient("test123", nil, "")
	assert.Nil(t, err, "expect NewClient err to be nil")
	assert.NotNil(t, c, "expect NewClient DNSClient not to be nil")
	if actual := c.BaseURL.String(); actual != dreamhostBaseUrl {
		t.Errorf("expected BaseURL to be %v, got %v", dreamhostBaseUrl, actual)
	}
}

func TestNewClientWithEmptyApiKey(t *testing.T) {
	c, err := NewClient("", nil, "")
	assert.Error(t, err, "expect NewClient err to be an error")
	assert.Nil(t, c, "expect NewClient DNSClient to be nil")
}

func TestNewClientWithInvalidUrl(t *testing.T) {
	c, err := NewClient("test123", nil, "\x7f")
	assert.Error(t, err, "expect NewClient err to be an error")
	assert.Nil(t, c, "expect NewClient DNSClient to be nil")
}

func TestCreateRecord(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	api.TaskPolls = 2
	c := newTestClient(t, api)

	err := c.CreateRecord(ctx, testRecord())
	assert.Nil(t, err, "expect CreateRecord err to be nil")
	assert.Equal(t, []string{"testValue"}, api.Values("example.com", "_acme-challenge"))
	assert.Equal(t, []string{
		"GET /v1/dns/example.com",
		"POST /v1/dns/example.com",
		"GET /v1/tasks/1",
		"GET /v1/tasks/1",
		"GET /v1/tasks/1",
	}, api.Requests(), "expect a lookup, a create, and task polls until success")
}

func TestCreateRecordSendsHeaders(t *testing.T) {
	svr := mockHttpResponse(200, `{"data":[{"name":"_acme-challenge","type":"TXT","value":"testValue"}]}`, func(r *http.Request) {
		assert.Equal(t, agentString, r.UserAgent(), "expect user agent string to be correct")
		assert.Equal(t, "Bearer "+testKey, r.Header.Get("Authorization"), "expect the API key as a bearer token")
		assert.Equal(t, "/v1/dns/example.com", r.URL.Path)
		assert.Equal(t, "_acme-challenge", r.URL.Query().Get("name"))
		assert.Equal(t, "TXT", r.URL.Query().Get("type"))
		assert.False(t, r.URL.Query().Has("key"), "the API key must not be in the URL")
	})
	defer svr.Close()

	// A base URL without a trailing slash must work too.
	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err, "expect NewClient err to be nil")
	assert.Nil(t, c.CreateRecord(ctx, testRecord()))
}

func TestCreateRecordIsIdempotent(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	c := newTestClient(t, api)

	assert.Nil(t, c.CreateRecord(ctx, testRecord()))
	before := len(api.Requests())
	assert.Nil(t, c.CreateRecord(ctx, testRecord()), "expect a second CreateRecord to succeed")
	assert.Equal(t, []string{"GET /v1/dns/example.com"}, api.Requests()[before:], "expect only a lookup the second time")
	assert.Equal(t, []string{"testValue"}, api.Values("example.com", "_acme-challenge"))
}

func TestCreateRecordKeepsOtherValues(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	c := newTestClient(t, api)

	other := testRecord()
	other.Value = "otherValue"
	assert.Nil(t, c.CreateRecord(ctx, other))
	assert.Nil(t, c.CreateRecord(ctx, testRecord()))
	assert.Equal(t, []string{"otherValue", "testValue"}, api.Values("example.com", "_acme-challenge"))

	assert.Nil(t, c.DeleteRecord(ctx, testRecord()))
	assert.Equal(t, []string{"otherValue"}, api.Values("example.com", "_acme-challenge"),
		"expect DeleteRecord to remove only the matching value")
}

func TestCreateRecordAlreadyExistsRace(t *testing.T) {
	// The lookup finds nothing, but the create is told the record exists.
	calls := 0
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `{"data":[]}`)
			return
		}
		w.WriteHeader(409)
		_, _ = fmt.Fprint(w, `{"code":"dns_record_already_exists","message":"exists","correlationId":"abc"}`)
	}))
	defer svr.Close()

	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err)
	assert.Nil(t, c.CreateRecord(ctx, testRecord()), "expect dns_record_already_exists to count as success")
	assert.Equal(t, 2, calls)
}

func TestCreateRecordTaskFailure(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	api.TaskResult = "failure"
	c := newTestClient(t, api)

	err := c.CreateRecord(ctx, testRecord())
	assert.ErrorContains(t, err, `dreamhost task 1 ended with status "failure"`)
}

func TestCreateRecordDoesNotWaitForSlowTask(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	api.TaskPolls = 1000000
	c := newTestClient(t, api)
	c.TaskWait = 20 * time.Millisecond

	start := time.Now()
	assert.Nil(t, c.CreateRecord(ctx, testRecord()), "expect a still-scheduled task not to be an error")
	assert.Less(t, time.Since(start), time.Second)
}

func TestCreateRecordStopsWhenContextIsCancelled(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	api.TaskPolls = 1000000
	c := newTestClient(t, api)
	c.TaskPollInterval = time.Minute
	c.TaskWait = time.Hour

	cancelled, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, c.CreateRecord(cancelled, testRecord()), context.DeadlineExceeded)
}

func TestDeleteRecord(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	c := newTestClient(t, api)

	assert.Nil(t, c.CreateRecord(ctx, testRecord()))
	assert.Nil(t, c.DeleteRecord(ctx, testRecord()), "expect DeleteRecord err to be nil")
	assert.Empty(t, api.Values("example.com", "_acme-challenge"))
}

func TestDeleteRecordUsesCanonicalValue(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	api.QuoteValues = true
	c := newTestClient(t, api)

	assert.Nil(t, c.CreateRecord(ctx, testRecord()))
	assert.Nil(t, c.DeleteRecord(ctx, testRecord()), "expect DeleteRecord to send the value the list call returned")
	assert.Empty(t, api.Values("example.com", "_acme-challenge"))
}

func TestDeleteRecordThatDoesNotExist(t *testing.T) {
	api := solvertest.NewFakeAPI(testKey)
	defer api.Close()
	c := newTestClient(t, api)

	assert.Nil(t, c.DeleteRecord(ctx, testRecord()), "expect deleting a missing record to succeed")
	assert.Equal(t, []string{"GET /v1/dns/example.com"}, api.Requests(), "expect no DELETE request")
}

func TestDeleteRecordNotFoundRace(t *testing.T) {
	// The lookup finds the record, but it is gone by the time of the delete.
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `{"data":[{"name":"_acme-challenge","type":"TXT","value":"testValue"}]}`)
			return
		}
		w.WriteHeader(404)
		_, _ = fmt.Fprint(w, `{"code":"dns_record_not_found","message":"gone","correlationId":"abc"}`)
	}))
	defer svr.Close()

	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err)
	assert.Nil(t, c.DeleteRecord(ctx, testRecord()), "expect dns_record_not_found to count as success")
}

func TestDeleteRecordIgnoresRecordsTheServerShouldHaveFiltered(t *testing.T) {
	deletes := 0
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `{"data":[
				{"name":"www","type":"TXT","value":"testValue"},
				{"name":"_acme-challenge","type":"A","value":"testValue"},
				{"name":"_acme-challenge","type":"TXT","value":"somethingElse"}]}`)
			return
		}
		deletes++
		w.WriteHeader(202)
		_, _ = fmt.Fprint(w, `{"taskId":"1","status":"success"}`)
	}))
	defer svr.Close()

	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err)
	assert.Nil(t, c.DeleteRecord(ctx, testRecord()))
	assert.Equal(t, 0, deletes, "expect no delete when nothing matches name, type and value")
}

func TestWrongApiKey(t *testing.T) {
	api := solvertest.NewFakeAPI("the-right-key")
	defer api.Close()
	c, err := NewClient("the-wrong-key", nil, api.Server.URL)
	assert.Nil(t, err)

	err = c.CreateRecord(ctx, testRecord())
	assert.ErrorContains(t, err, "dreamhost API returned HTTP 401 unauthorized")
	assert.ErrorContains(t, err, "correlation id")
}

func TestMissingPermissionIsNamed(t *testing.T) {
	svr := mockHttpResponse(403, `{"code":"forbidden","message":"Missing permission.","correlationId":"abc","requiredPermissions":["dns:read"]}`, nil)
	defer svr.Close()

	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err)
	err = c.CreateRecord(ctx, testRecord())
	assert.ErrorContains(t, err, "HTTP 403 forbidden: Missing permission. (API key needs dns:read)")
}

func TestCreateRecord500Error(t *testing.T) {
	// Provide a payload that looks successful, but send a 500 error code
	svr := mockHttpResponse(500, `{"data":[]}`, nil)
	defer svr.Close()

	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err, "expect NewClient err to be nil")

	err = c.CreateRecord(ctx, testRecord())
	assert.ErrorContains(t, err, "dreamhost API returned HTTP 500", "expect CreateRecord to return expected error")
}

func TestCreateRecordInvalidResponse(t *testing.T) {
	// The retired legacy API answers every request with an HTML page and HTTP 200.
	svr := mockHttpResponse(200, "<!DOCTYPE html>\n<html><title>The DreamHost API!</title></html>", nil)
	defer svr.Close()

	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err, "expect NewClient err to be nil")

	err = c.CreateRecord(ctx, testRecord())
	assert.ErrorContains(t, err, "failed to parse response", "expect CreateRecord to return expected error")
	assert.ErrorContains(t, err, "The DreamHost API!", "expect the start of the body in the error")
}

func TestCreateRecordConnectionError(t *testing.T) {
	svr := mockHttpResponse(200, "invalid", nil)

	// Close the server before we make the test request so that the client TCP connection gets rejected
	svr.Close()

	c, err := NewClient(testKey, nil, svr.URL)
	assert.Nil(t, err, "expect NewClient err to be nil")

	err = c.CreateRecord(ctx, testRecord())
	assert.ErrorContains(t, err, "HTTP request failed", "expect CreateRecord to return expected error")
}

func TestReturnsErrorWhenInputsAreInvalid(t *testing.T) {
	c, err := NewClient("test123", nil, "")
	assert.Nil(t, err, "expect NewClient err to be nil")

	cases := map[DNSRecordValue]string{
		{"", "_acme-challenge", "TXT", "testValue"}:          "DNSRecordValue.Zone must not be empty",
		{"example.com", "", "TXT", "testValue"}:              "DNSRecordValue.Name must not be empty",
		{"example.com", "_acme-challenge", "", "testValue"}:  "DNSRecordValue.RecordType must be TXT",
		{"example.com", "_acme-challenge", "A", "testValue"}: "DNSRecordValue.RecordType must be TXT",
		{"example.com", "_acme-challenge", "TXT", ""}:        "DNSRecordValue.Value must not be empty",
	}

	for record, expectedError := range cases {
		assert.ErrorContains(t, c.CreateRecord(ctx, record), expectedError, "expect CreateRecord to return expected error")
		assert.ErrorContains(t, c.DeleteRecord(ctx, record), expectedError, "expect DeleteRecord to return expected error")
	}
}

func mockHttpResponse(status int, body string, validator func(*http.Request)) *httptest.Server {
	svr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if validator != nil {
			validator(r)
		}
		w.WriteHeader(status)
		_, err := fmt.Fprint(w, body)
		if err != nil {
			panic(err)
		}
	}))
	return svr
}
