package upstream

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

func TestDefinitionMappingUsesSourceToIPInfoOrientation(t *testing.T) {
	var definition Definition
	err := yaml.Unmarshal([]byte("url: https://api.ip.sb/geoip/{addr}\nlimits:\n  1m: 100\n  1s: 5\nheaders:\n  User-Agent: test-client\n  Accept: application/json\nresult-mapping:\n  country_code: ISOCode\n  latitude: Lat\n  longitude: Lon\n  organization: ORG\n"), &definition)
	if err != nil {
		t.Fatal(err)
	}
	if definition.URL != "https://api.ip.sb/geoip/{addr}" {
		t.Fatalf("URL = %q", definition.URL)
	}
	if definition.Limit[time.Minute] != 100 || definition.Limit[time.Second] != 5 {
		t.Fatalf("limits = %#v", definition.Limit)
	}
	if definition.ResultMapping["country_code"] != "ISOCode" || definition.ResultMapping["latitude"] != "Lat" {
		t.Fatalf("mapping = %#v", definition.ResultMapping)
	}
	if definition.Headers["User-Agent"] != "test-client" || definition.Headers["Accept"] != "application/json" {
		t.Fatalf("headers = %#v", definition.Headers)
	}
	provider := NewProvider("ip.sb")
	definition.URL = "https://example.test/geoip/{addr}"
	if err := provider.Init(definition); err != nil {
		t.Fatal(err)
	}
	client := testHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "test-client" {
			t.Errorf("User-Agent = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("Origin"); got != "https://example.test" {
			t.Errorf("Origin = %q", got)
		}
		if got := r.Header.Get("Referer"); got != "https://example.test/" {
			t.Errorf("Referer = %q", got)
		}
		if r.URL.Path != "/geoip/203.0.113.8" {
			t.Errorf("request path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"ip":"198.51.100.1","country_code":"us","region":"California","region_code":"CA","latitude":37.5,"longitude":-122.2,"organization":"Example Org","timezone":"Etc/UTC"}`))
	}))
	addr := netip.MustParseAddr("203.0.113.8")
	info := &IPInfo{IP: &addr}
	if err := provider.Fetch(client, info); err != nil {
		t.Fatal(err)
	}
	if info.ISOCode != "US" || info.Region != "California" || info.RegionCode != "CA" || info.Lat != 37.5 || info.Lon != -122.2 || info.ORG != "Example Org" {
		t.Fatalf("unexpected mapped result: %+v", info)
	}
	if info.IP.String() != "203.0.113.8" {
		t.Fatalf("upstream ip overwrote requested address: %s", info.IP)
	}
	if info.Timezone == nil || info.Timezone.String() != "Etc/UTC" {
		t.Fatalf("timezone = %v", info.Timezone)
	}
}

func TestProviderXMLAndNormalizedFallback(t *testing.T) {
	provider := NewProvider("xml-provider")
	if err := provider.Init(Definition{
		URL:           "https://example.test/{addr}",
		ResultMapping: map[string]string{"country_code": "ISOCode"},
	}); err != nil {
		t.Fatal(err)
	}
	client := testHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = w.Write([]byte(`<response><ip>198.51.100.9</ip><country_code>ca</country_code><region_code>BC</region_code><city>Victoria</city><asn>64512</asn></response>`))
	}))
	addr := netip.MustParseAddr("203.0.113.9")
	info := &IPInfo{IP: &addr}
	if err := provider.Fetch(client, info); err != nil {
		t.Fatal(err)
	}
	if info.ISOCode != "CA" || info.RegionCode != "BC" || info.City != "Victoria" || info.ASN != 64512 {
		t.Fatalf("unexpected XML result: %+v", info)
	}
	if info.IP.String() != "203.0.113.9" {
		t.Fatalf("XML ip overwrote requested address: %s", info.IP)
	}
}

func TestGenericProviderConfiguredHeaderOverrides(t *testing.T) {
	provider := NewProvider("headers")
	if err := provider.Init(Definition{URL: "https://geo.example/path/{addr}", Headers: map[string]string{
		"oRiGiN": "https://custom.example", "Referer": "https://custom.example/from", "Host": "edge.example", "User-Agent": "custom-agent",
	}}); err != nil {
		t.Fatal(err)
	}
	client := testHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "https://custom.example" || r.Header.Get("Referer") != "https://custom.example/from" || r.Host != "edge.example" || r.Header.Get("User-Agent") != "custom-agent" {
			t.Errorf("request headers: Host=%q Header=%v", r.Host, r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"country_code":"US"}`))
	}))
	addr := netip.MustParseAddr("1.1.1.1")
	if err := provider.Fetch(client, &IPInfo{IP: &addr}); err != nil {
		t.Fatal(err)
	}
}

func TestGenericProviderDefaultUserAgent(t *testing.T) {
	provider := NewProvider("defaults")
	if err := provider.Init(Definition{URL: "https://geo.example/{addr}"}); err != nil {
		t.Fatal(err)
	}
	client := testHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var major int
		if _, err := fmt.Sscanf(r.Header.Get("User-Agent"), "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36", &major); err != nil || major < 96 {
			t.Errorf("default User-Agent = %q, want Windows 10 Chrome >= 96", r.Header.Get("User-Agent"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"country_code":"US"}`))
	}))
	addr := netip.MustParseAddr("1.1.1.1")
	if err := provider.Fetch(client, &IPInfo{IP: &addr}); err != nil {
		t.Fatal(err)
	}
}

func TestProviderFetchPreservesRawResponseForDiagnostics(t *testing.T) {
	const rawBody = "<!doctype html><html><title>blocked</title></html>"
	provider := NewProvider("html-provider")
	if err := provider.Init(Definition{URL: "https://example.test/{addr}"}); err != nil {
		t.Fatal(err)
	}
	client := testHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(rawBody))
	}))
	addr := netip.MustParseAddr("203.0.113.10")
	err := provider.Fetch(client, &IPInfo{IP: &addr})
	var responseErr *ResponseError
	if !errors.As(err, &responseErr) {
		t.Fatalf("Fetch() error = %v, want *ResponseError", err)
	}
	if responseErr.Body != rawBody || responseErr.ContentType != "text/html; charset=utf-8" || responseErr.StatusCode != http.StatusOK {
		t.Fatalf("response diagnostics = %+v", responseErr)
	}
	if !strings.Contains(err.Error(), "unsupported Content-Type") {
		t.Fatalf("Fetch() error = %v, want unsupported Content-Type", err)
	}
}

func TestDefinitionRejectsInvalidMappingTargetAndIgnoresIPMapping(t *testing.T) {
	provider := NewProvider("test")
	base := Definition{URL: "https://example.test/{addr}", ResultMapping: map[string]string{"ip": "IP"}}
	if err := provider.Init(base); err != nil {
		t.Fatalf("ip mapping should be ignored: %v", err)
	}
	base.ResultMapping = map[string]string{"country_code": "not-a-field"}
	if err := provider.Init(base); err == nil || !strings.Contains(err.Error(), "not-a-field") {
		t.Fatalf("expected invalid target error, got %v", err)
	}
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func testHTTPClient(handler http.Handler) *http.Client {
	return &http.Client{Transport: testRoundTripper(func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Result(), nil
	})}
}
