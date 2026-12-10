package dreamhost

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestLive runs CreateRecord and DeleteRecord against the real DreamHost API.
// It is skipped unless both environment variables are set:
//
//	DREAMHOST_TEST_API_KEY  an API key with dns:read and dns:write
//	DREAMHOST_TEST_ZONE     a zone on that account, e.g. example.com
//
// It creates and removes one TXT record, _webhook-live-test.<zone>. DreamHost
// applies DNS changes slowly, so allow about ten minutes:
//
//	go test ./internal/dreamhost -run TestLive -v -timeout 30m
func TestLive(t *testing.T) {
	apiKey := os.Getenv("DREAMHOST_TEST_API_KEY")
	zone := os.Getenv("DREAMHOST_TEST_ZONE")
	if apiKey == "" || zone == "" {
		t.Skip("DREAMHOST_TEST_API_KEY and DREAMHOST_TEST_ZONE are not set")
	}

	c, err := NewClient(apiKey, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	r := DNSRecordValue{
		Zone:       zone,
		Name:       "_webhook-live-test",
		RecordType: "TXT",
		Value:      fmt.Sprintf("live-test-%d", time.Now().Unix()),
	}
	start := time.Now()
	since := func() time.Duration { return time.Since(start).Round(time.Second) }

	// waitFor polls the list call until the record is present or absent.
	waitFor := func(present bool) {
		deadline := time.Now().Add(12 * time.Minute)
		for {
			rec, err := c.findRecord(ctx, r)
			if err != nil {
				t.Fatalf("list failed: %v", err)
			}
			if (rec != nil) == present {
				if rec != nil {
					t.Logf("%v: listed as name=%q value=%q fields=%v", since(), rec.Name, rec.Value, rec.Fields)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%v: gave up waiting for record present=%v", since(), present)
			}
			time.Sleep(15 * time.Second)
		}
	}

	if err := c.CreateRecord(ctx, r); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	t.Logf("%v: CreateRecord returned", since())
	waitFor(true)

	if err := c.CreateRecord(ctx, r); err != nil {
		t.Fatalf("second CreateRecord: %v", err)
	}
	t.Logf("%v: second CreateRecord returned", since())

	if err := c.DeleteRecord(ctx, r); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	t.Logf("%v: DeleteRecord returned", since())
	waitFor(false)
	t.Logf("%v: record is gone", since())

	if err := c.DeleteRecord(ctx, r); err != nil {
		t.Fatalf("second DeleteRecord: %v", err)
	}
}
