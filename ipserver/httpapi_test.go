package ipserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
)

type handlerTestAPI struct {
	count     int
	requested netip.Addr
	city      string
}

type limitedHandlerTestAPI struct {
	handlerTestAPI
	allowed bool
	retryAt time.Time
}

func (a *limitedHandlerTestAPI) Limit(time.Time) (bool, time.Time) { return a.allowed, a.retryAt }

func (*handlerTestAPI) Register() upstream.Register       { return upstream.Register{} }
func (*handlerTestAPI) Init(any) error                    { return nil }
func (*handlerTestAPI) Limit(time.Time) (bool, time.Time) { return true, time.Time{} }
func (a *handlerTestAPI) Fetch(_ *http.Client, info *upstream.IPInfo) error {
	a.count++
	a.requested = *info.IP
	info.ISOCode = "US"
	info.RegionCode = "CA"
	info.City = a.city
	return nil
}

func TestTestEndpointChecksPeerBeforeLookupAndCaches(t *testing.T) {
	config, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	api := &handlerTestAPI{}
	config.Upstream.API = api
	config.Upstream.TimeoutExpr = "2"
	config.Server.TestAllow = []string{"127.0.0.0/8"}
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}

	denied := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/test/1.1.1.1", nil)
	request.RemoteAddr = "192.0.2.4:1234"
	handler.ServeHTTP(denied, request)
	if denied.Code != http.StatusForbidden || api.count != 0 {
		t.Fatalf("denied request: status=%d upstream_calls=%d", denied.Code, api.count)
	}
	for index, wantHit := range []bool{false, true} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/test/1.1.1.1", nil)
		request.RemoteAddr = "127.0.0.1:1234"
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("request %d status=%d", index, response.Code)
		}
		var body map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["status"] != true || body["code"] != float64(0) {
			t.Fatalf("request %d response envelope=%v, want status=true code=0", index, body)
		}
		if body["cache_hit"] != wantHit {
			t.Fatalf("request %d cache_hit=%v, want %v", index, body["cache_hit"], wantHit)
		}
		if body["query"] != "1.1.1.1" {
			t.Fatalf("request %d query=%v", index, body["query"])
		}
	}
	if api.count != 1 {
		t.Fatalf("upstream calls=%d, want 1", api.count)
	}
}

func TestTestEndpointCanSimulateClientIPAndReportsRuleState(t *testing.T) {
	config, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	api := &handlerTestAPI{}
	config.Upstream.API = api
	config.Upstream.TimeoutExpr = "2"
	config.Server.TestAllow = []string{"127.0.0.0/8"}
	config.RuleSet = newParsedRules([]ParsedRule{{Rule: &Rule{Name: "test-region", Actions: []Action{{Type: ACTION_REPLACE, Value: map[Key]any{"region_code": "XZ"}}}}}})
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/test/1.1.1.1?client_ip=203.0.113.7", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["client_ip"] != "203.0.113.7" {
		t.Fatalf("client_ip=%v, want simulated IP", body["client_ip"])
	}
	if body["region_code"] != "XZ" {
		t.Fatalf("region_code=%v, want rule replacement", body["region_code"])
	}
	rules, ok := body["matched_rules"].([]any)
	if !ok || len(rules) != 1 || rules[0] != "test-region" {
		t.Fatalf("matched_rules=%v, want [test-region]", body["matched_rules"])
	}
	state, ok := body["replace_state"].(map[string]any)
	if !ok {
		t.Fatalf("replace_state=%v, want object", body["replace_state"])
	}
	before, _ := state["before"].(map[string]any)
	after, _ := state["after"].(map[string]any)
	if before["region_code"] != "XX" || after["region_code"] != "XZ" {
		t.Fatalf("replace_state=%v, want normalized XX before and XZ after", state)
	}
}

func TestPublicLookupUsesForwardedAddressOnlyFromTrustedProxy(t *testing.T) {
	config, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	api := &handlerTestAPI{}
	config.Upstream.API = api
	config.Upstream.TimeoutExpr = "2"
	config.Server.ProxyAllow = []string{"192.0.2.0/24"}
	config.Server.ProxyHeaders = []string{"X-Forwarded-For"}
	config.RuleSet = newParsedRules([]ParsedRule{{Rule: &Rule{Actions: []Action{{Type: ACTION_REPLACE, Value: map[Key]any{"region_code": "XZ"}}}}}})
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/ipinfo", nil)
	request.RemoteAddr = "1.0.0.1:4321"
	request.Header.Set("X-Forwarded-For", "1.1.1.1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if api.requested != netip.MustParseAddr("1.0.0.1") {
		t.Fatalf("upstream target=%s; untrusted forwarding header must be ignored", api.requested)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["region_code"] != "XZ" {
		t.Fatalf("region_code=%v, want applied subdivision-code rule", body["region_code"])
	}
	if body["status"] != true || body["code"] != float64(0) {
		t.Fatalf("response envelope=%v, want status=true code=0", body)
	}

	request = httptest.NewRequest(http.MethodGet, "/ipinfo", nil)
	request.RemoteAddr = "192.0.2.10:4321"
	request.Header.Set("X-Forwarded-For", "1.1.1.2")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || api.requested != netip.MustParseAddr("1.1.1.2") {
		t.Fatalf("trusted proxy lookup: status=%d target=%s, want 200 and 1.1.1.2", response.Code, api.requested)
	}
}

func TestUnknownRouteAndMethodReturnJSON(t *testing.T) {
	config, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	config.Upstream.API = &handlerTestAPI{}
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		method     string
		path       string
		wantStatus int
	}{{"unknown route", http.MethodGet, "/missing/path", http.StatusNotFound}, {"unknown one-segment route", http.MethodGet, "/not-an-ip", http.StatusNotFound}, {"unsupported method", http.MethodPost, "/ipinfo/1.1.1.1", http.StatusMethodNotAllowed}} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(test.method, test.path, nil)
			request.RemoteAddr = "127.0.0.1:1234"
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d, want %d", response.Code, test.wantStatus)
			}
			if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
				t.Fatalf("Content-Type=%q, want application/json", got)
			}
			var body map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatalf("response is not JSON: %v (%q)", err, response.Body.String())
			}
			if body["status"] != false || body["code"] != float64(test.wantStatus) {
				t.Fatalf("response envelope=%v, want false/%d", body, test.wantStatus)
			}
		})
	}
}

func TestProviderChainSelectsLeftmostAdmittedProvider(t *testing.T) {
	config, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	primary := &limitedHandlerTestAPI{allowed: false, retryAt: time.Now().Add(time.Minute)}
	backup := &limitedHandlerTestAPI{allowed: true}
	config.Upstream.APIs = []upstream.IPAPI{primary, backup}
	config.Upstream.TimeoutExpr = "2"
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/ipinfo/1.1.1.1", nil)
	request.RemoteAddr = "192.0.2.5:1234"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if primary.count != 0 || backup.count != 1 {
		t.Fatalf("provider calls primary=%d backup=%d, want 0/1", primary.count, backup.count)
	}
}

func TestNonPublicAddressReturnsJSONErrorWithoutCallingUpstream(t *testing.T) {
	config, _ := NewConfig()
	api := &handlerTestAPI{}
	config.Upstream.API = api
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/ipinfo/127.0.0.1", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d, want %d; body=%s", response.Code, http.StatusBadRequest, response.Body.String())
	}
	if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type=%q, want application/json", got)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if api.count != 0 {
		t.Fatalf("upstream calls = %d, want 0", api.count)
	}
	if body["status"] != false || body["code"] != float64(http.StatusBadRequest) || body["error"] != "private or reserved IP address" {
		t.Fatalf("body = %#v, want private/reserved JSON error", body)
	}
}

func TestRootIPRedirectsToIPInfo(t *testing.T) {
	config, _ := NewConfig()
	config.Upstream.API = &handlerTestAPI{}
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/1.1.1.1", nil)
	request.RemoteAddr = "127.0.0.1:1234"
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusFound || response.Header().Get("Location") != "/ipinfo/1.1.1.1" {
		t.Fatalf("status=%d location=%q", response.Code, response.Header().Get("Location"))
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != false || body["code"] != float64(http.StatusFound) {
		t.Fatalf("redirect JSON = %#v", body)
	}
}

func TestIsNonPublicIP(t *testing.T) {
	for _, value := range []string{"127.0.0.1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.1.1", "100.64.0.1", "203.0.113.1", "::1", "fc00::1", "fe80::1"} {
		if !isNonPublicIP(netip.MustParseAddr(value)) {
			t.Errorf("%s should be non-public", value)
		}
	}
	for _, value := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if isNonPublicIP(netip.MustParseAddr(value)) {
			t.Errorf("%s should be public", value)
		}
	}
}
