package main

import (
	"fmt"
	"github.com/nprzy/cert-manager-webhook-dreamhost/internal/solvertest"
	"github.com/stretchr/testify/assert"
	"os"
	"testing"

	"github.com/cert-manager/cert-manager/pkg/acme/webhook/apis/acme/v1alpha1"
	acmetest "github.com/cert-manager/cert-manager/test/acme"
	"github.com/nprzy/cert-manager-webhook-dreamhost/internal/dreamhost"
)

var (
	zone      = os.Getenv("TEST_ZONE_NAME")
	dnsServer = os.Getenv("TEST_DNS_SERVER")
	apiUrl    = os.Getenv("TEST_API_URL")
)

// This test launches a mock HTTP server to emulate the DreamHost API and a local DNS server. Calls to the
// mock DreamHost API will result in the creation or deletion of local DNS records.
// This local DNS server logic has a minor caveat. See internal/solvertest/dns.go for details.
func TestRunsSuite(t *testing.T) {
	dnsPort := "59351"
	expectedKey := "DREAMHOST_API_KEY_TESTDATA" // value in testdata/dreamhost-solver/secret.yaml

	dnssvr := solvertest.NewTestDnsServer(dnsPort)

	apisvr := solvertest.NewFakeAPI(expectedKey)
	apisvr.TaskPolls = 1
	apisvr.OnAdd = dnssvr.AddTxtRecord
	apisvr.OnDelete = func(fqdn string, _ string) { dnssvr.DeleteTxtRecord(fqdn) }
	defer apisvr.Close()
	defer dnssvr.Shutdown()

	// By default we run a local unit test with mocked API/DNS endpoints. But if the environment variables are
	// configured appropriately, we can run against real DreamHost instead.
	if zone == "" {
		zone = "example.com."
	}
	if dnsServer == "" && apiUrl == "" {
		fmt.Print("Using local API/DNS mocks\n")
		dnsServer = "127.0.0.1:" + dnsPort
		apiUrl = apisvr.Server.URL
	}

	fixture := acmetest.NewFixture(&dreamHostDnsProviderSolver{baseUrl: apiUrl},
		acmetest.SetResolvedZone(zone),
		acmetest.SetAllowAmbientCredentials(false),
		acmetest.SetManifestPath("testdata/dreamhost-solver"),
		acmetest.SetDNSServer(dnsServer),
		acmetest.SetUseAuthoritative(false),
	)
	//need to uncomment and  RunConformance delete runBasic and runExtended once https://github.com/cert-manager/cert-manager/pull/4835 is merged
	//fixture.RunConformance(t)
	fixture.RunBasic(t)
	fixture.RunExtended(t)

}

func TestChallengeRecord(t *testing.T) {
	cases := []struct {
		zone, fqdn string
		wantZone   string
		wantName   string
		wantErr    string
	}{
		{"example.com.", "_acme-challenge.example.com.", "example.com", "_acme-challenge", ""},
		{"example.com.", "_acme-challenge.www.example.com.", "example.com", "_acme-challenge.www", ""},
		{"Example.com.", "_acme-challenge.EXAMPLE.com.", "example.com", "_acme-challenge", ""},
		{"example.com", "_acme-challenge.example.com", "example.com", "_acme-challenge", ""},
		{"example.com.", "example.com.", "example.com", "@", ""},
		{"example.com.", "_acme-challenge.notexample.com.", "", "", "is not in zone"},
		{"example.com.", "_acme-challenge.example.org.", "", "", "is not in zone"},
		{"", "_acme-challenge.example.com.", "", "", "no resolved zone or FQDN"},
	}
	for _, c := range cases {
		r, err := challengeRecord(&v1alpha1.ChallengeRequest{ResolvedZone: c.zone, ResolvedFQDN: c.fqdn, Key: "k"})
		if c.wantErr != "" {
			assert.ErrorContains(t, err, c.wantErr, "zone %q fqdn %q", c.zone, c.fqdn)
			continue
		}
		assert.Nil(t, err, "zone %q fqdn %q", c.zone, c.fqdn)
		assert.Equal(t, dreamhost.DNSRecordValue{Zone: c.wantZone, Name: c.wantName, RecordType: "TXT", Value: "k"}, r)
	}
}
