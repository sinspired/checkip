package ipinfo

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

func TestWithExcludedCountryCodesIsClientScoped(t *testing.T) {
	var first, second Client
	if err := WithExcludedCountryCodes(" cn ", "us")(&first); err != nil {
		t.Fatal(err)
	}
	if !first.isCountryExcluded("CN") || !first.isCountryExcluded(" us ") {
		t.Fatal("first client did not normalize excluded country codes")
	}
	if second.isCountryExcluded("CN") || second.isCountryExcluded("US") {
		t.Fatal("excluded country settings leaked between clients")
	}
}

func TestAPIHostOnlyReturnsHost(t *testing.T) {
	got := APIHost("https://geo.example.test/path?token=secret")
	if got != "geo.example.test" {
		t.Fatalf("APIHost() = %q, want host only", got)
	}
}

type diagnosticsRoundTripFunc func(*http.Request) (*http.Response, error)

func (f diagnosticsRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestGetISPDetailCanQueryOwnIPWithoutIPParameter(t *testing.T) {
	client := &Client{
		httpClient: &http.Client{Transport: diagnosticsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Host != "iplocate.io" || req.URL.Path != "/api/lookup" {
				t.Fatalf("unexpected request URL: %s", req.URL)
			}
			if req.URL.Query().Get("apikey") != "test-key" {
				t.Fatal("missing configured API key query")
			}
			body := `{"ip":"203.0.113.8","country_code":"US","asn":{"type":"hosting","country_code":"US"},"company":{"type":"hosting"}}`
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})},
		ispCfg: ISPConfig{ISPCheck: true, ISPTimeout: 2 * time.Second, ISPCheckAPIKeyIPLocate: "test-key"},
	}
	info, attempts := client.GetISPDetailDetailed("")
	if info == nil {
		t.Fatal(`GetISPDetail("") returned nil; iplocate own-IP fallback was not attempted`)
	}
	if info.IP != "203.0.113.8" || info.CountryCode != "US" {
		t.Fatalf("ISP fallback info = %+v, want own IP 203.0.113.8 in US", info)
	}
	if len(attempts) != 1 || attempts[0] != "iplocate.io" {
		t.Fatalf("ISP API attempts = %v, want [iplocate.io]", attempts)
	}
}

func TestGetGeoIPDataDetailedReportsMaxMindAndGeoAPIMissAndRetainsIP(t *testing.T) {
	client := &http.Client{Transport: diagnosticsRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Host {
		case "ip.example.test":
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("203.0.113.8")), Request: req}, nil
		case "geo.example.test":
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("unavailable")), Request: req}, nil
		default:
			t.Fatalf("unexpected host: %s", req.URL.Host)
			return nil, nil
		}
	})}
	cli := &Client{
		httpClient: client,
		mmdb:       &maxminddb.Reader{},
		ipAPIs:     []string{"https://ip.example.test/ip"},
		geoAPIs:    []string{"https://geo.example.test/geo"},
	}
	info, diag, err := cli.GetGeoIPDataDetailed(context.Background())
	if err == nil {
		t.Fatal("GetGeoIPDataDetailed() error = nil, want GeoIP fallback error")
	}
	if info.IPv4 != "203.0.113.8" || diag.IP != "203.0.113.8" {
		t.Fatalf("IP not preserved: info=%+v diag=%+v", info, diag)
	}
	if diag.IPAPISource != "ip.example.test" || diag.GeoAPIAttempts[0] != "geo.example.test" {
		t.Fatalf("unexpected API diagnostics: %+v", diag)
	}
	if diag.GeoLookupStage != "ipAPI hit -> MaxMind miss -> geoAPI miss" {
		t.Fatalf("GeoLookupStage = %q", diag.GeoLookupStage)
	}
}

func TestHasConfiguredISPProviderRequiresEnabledKey(t *testing.T) {
	if hasConfiguredISPProvider(ISPConfig{ISPCheck: true}) {
		t.Fatal("ISP fallback should not be enabled without an API key")
	}
	if hasConfiguredISPProvider(ISPConfig{ISPCheck: false, ISPCheckAPIKeyIPLocate: "test-key"}) {
		t.Fatal("ISP fallback should respect the disabled ISPCheck switch")
	}
	if !hasConfiguredISPProvider(ISPConfig{ISPCheck: true, ISPCheckAPIKeyIPLocate: "test-key"}) {
		t.Fatal("configured and enabled ISP API key should allow no-MMDB fallback")
	}
	if hasConfiguredISPProvider(ISPConfig{ISPCheck: true, ISPCheckAPIKeyIPLocate: "   "}) {
		t.Fatal("whitespace-only API keys must not enable ISP fallback")
	}
}
