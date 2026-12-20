package ipserver

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
	"go.yaml.in/yaml/v4"
)

// errorPaths returns every ParseError path found in err, mapped to its message.
func errorPaths(err error) map[string]string {
	paths := make(map[string]string)

	var walk func(error)
	walk = func(err error) {
		if err == nil {
			return
		}

		if parseErr, ok := err.(*ParseError); ok {
			paths[parseErr.Path] = parseErr.Err.Error()
			return
		}

		switch wrapped := err.(type) {
		case interface{ Unwrap() []error }:
			for _, err := range wrapped.Unwrap() {
				walk(err)
			}
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap())
		}
	}

	walk(err)
	return paths
}

func requireErrorPath(t *testing.T, err error, path, contains string) {
	t.Helper()

	if err == nil {
		t.Fatalf("expected an error at %q, got nil", path)
	}

	paths := errorPaths(err)
	message, ok := paths[path]
	if !ok {
		t.Fatalf("no error at %q; got paths %v", path, paths)
	}

	if !strings.Contains(message, contains) {
		t.Fatalf("error at %q = %q, want it to contain %q", path, message, contains)
	}
}

func mustParseConfig(t *testing.T, source string) *Config {
	t.Helper()

	config, err := ParseConfig([]byte(source))
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}

	return config
}

// parseConfigPartial returns the config built so far together with the errors,
// which ParseConfig would discard.
func parseConfigPartial(t *testing.T, source string) (*Config, error) {
	t.Helper()

	var node yaml.Node
	if err := yaml.Unmarshal([]byte(source), &node); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	config, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() error = %v", err)
	}

	return config, config.Parse(NewParseContext(&node))
}

func TestNewConfigDefaults(t *testing.T) {
	config, err := NewConfig()
	if err != nil {
		t.Fatalf("NewConfig() error = %v", err)
	}

	if config.Log.Level != "info" {
		t.Fatalf("Log.Level = %q, want info", config.Log.Level)
	}
	if config.Log.JSON {
		t.Fatal("Log.JSON = true, want false")
	}
	if config.Database.GeoPath != "geo.db" {
		t.Fatalf("Database.GeoPath = %q, want geo.db", config.Database.GeoPath)
	}
	if config.Database.GeoIPPath != "geoip.db" {
		t.Fatalf("Database.GeoIPPath = %q, want geoip.db", config.Database.GeoIPPath)
	}
	if config.Geo.DefaultLang != "en" {
		t.Fatalf("Geo.DefaultLang = %q, want en", config.Geo.DefaultLang)
	}
	if config.Geo.FallbackLang != "en" {
		t.Fatalf("Geo.FallbackLang = %q, want en", config.Geo.FallbackLang)
	}
	if config.Server.Listen != ":8080" {
		t.Fatalf("Server.Listen = %q, want :8080", config.Server.Listen)
	}
	if config.Server.CacheTTL != 10*time.Minute {
		t.Fatalf("Server.CacheTTL = %s, want 10m", config.Server.CacheTTL)
	}
	if config.Server.CacheSize != 10000 {
		t.Fatalf("Server.CacheSize = %d, want 10000", config.Server.CacheSize)
	}
}

func TestShippedConfigMapsTaiwanToChinaSubdivision(t *testing.T) {
	config, err := ParseConfig([]byte("geo:\n  rules:\n    - name: map-taiwan-region\n      post-match: dst.ISOCode() == \"TW\"\n      actions:\n        - type: replace\n          value:\n            isocode: CN\n            region_code: TW\n"))
	if err != nil {
		t.Fatal(err)
	}

	target := netip.MustParseAddr("1.35.255.255")
	// Taiwan normalization must work for a loopback client even when the
	// source country is unknown; this rule is independent of source geography.
	src := NewIPAddr(netip.MustParseAddr("127.0.0.1"), func(netip.Addr) upstream.ISOCode { return "XX" })
	dst := NewIPAddr(target, func(netip.Addr) upstream.ISOCode { return "TW" })
	info := upstream.IPInfo{ISOCode: "TW"}
	dst.regionCode = info.RegionCode
	bitmap := config.RuleSet.NewBitmap()
	if err := config.RuleSet.PreMatch(bitmap, src); err != nil {
		t.Fatal(err)
	}
	matched := false
	if err := config.RuleSet.PostMatch(bitmap, src, dst, func(rule *ParsedRule) error {
		matched = true
		for _, action := range rule.Actions {
			if action.Type != ACTION_REPLACE {
				continue
			}
			for key, value := range action.Value {
				replaceIPField(&info, string(key), value)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !matched {
		t.Fatalf("Taiwan target did not match its configured replacement rule: rules=%+v, src=%s dst=%s", config.Geo.Rules, src.ISOCode(), dst.ISOCode())
	}
	if info.ISOCode != "CN" || info.RegionCode != "TW" {
		t.Fatalf("Taiwan replacement = %s/%s, want CN/TW", info.ISOCode, info.RegionCode)
	}
	response := responseMap(info, localizedIPNames{})
	if response["isocode"] != "CN" || response["region_code"] != "TW" {
		t.Fatalf("Taiwan response codes = %v/%v, want CN/TW", response["isocode"], response["region_code"])
	}
}

func TestIndiaARNetworkMapsToChinaTibetSubdivision(t *testing.T) {
	prefix := netip.MustParsePrefix("14.139.209.0/24")
	config := mustParseConfig(t, "geo:\n  rules:\n    - name: map-in\n      post-match: dst.ISOCode() == \"IN\" && (dst.RegionCode() == \"AR\" || dst.RegionCode() == \"LA\")\n      actions:\n        - type: replace\n          value:\n            isocode: CN\n            region_code: XZ\n")

	resolve := func(addr netip.Addr) upstream.ISOCode {
		if prefix.Contains(addr) {
			return "IN"
		}
		return "XX"
	}
	source := netip.MustParseAddr("223.5.5.5")
	targets := []struct {
		addr        string
		wantMatched bool
	}{
		{addr: "14.139.209.0", wantMatched: true},
		{addr: "14.139.209.127", wantMatched: true},
		{addr: "14.139.209.255", wantMatched: true},
		{addr: "14.139.210.0", wantMatched: false},
	}
	for _, test := range targets {
		t.Run(test.addr, func(t *testing.T) {
			target := netip.MustParseAddr(test.addr)
			src := NewIPAddr(source, func(netip.Addr) upstream.ISOCode { return "CN" })
			dst := NewIPAddr(target, resolve)
			info := upstream.IPInfo{IP: &target, ISOCode: resolve(target)}
			if prefix.Contains(target) {
				info.RegionCode = "AR"
			}
			dst.regionCode = info.RegionCode

			bitmap := config.RuleSet.NewBitmap()
			if err := config.RuleSet.PreMatch(bitmap, src); err != nil {
				t.Fatal(err)
			}
			matched := false
			if err := config.RuleSet.PostMatch(bitmap, src, dst, func(rule *ParsedRule) error {
				matched = true
				for _, action := range rule.Actions {
					if action.Type != ACTION_REPLACE {
						continue
					}
					for key, value := range action.Value {
						replaceIPField(&info, string(key), value)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if matched != test.wantMatched {
				t.Fatalf("rule matched = %v, want %v for target %s (prefix %s)", matched, test.wantMatched, target, prefix)
			}
			if test.wantMatched && (info.ISOCode != "CN" || info.RegionCode != "XZ") {
				t.Fatalf("replacement = %s/%s, want CN/XZ", info.ISOCode, info.RegionCode)
			}
		})
	}
}

func TestGeoRulesCanMatchCIDRAndPrivateAddresses(t *testing.T) {
	config := mustParseConfig(t, "geo:\n  rules:\n    - name: private-client-and-destination-cidrs\n      pre-match: src.IsPrivate() && src.InCIDR(\"10.0.0.0/8\")\n      post-match: dst.IsPrivate() && dst.InCIDR(\"fc00::/7\")\n      actions:\n        - type: replace\n          value:\n            region_code: matched\n    - name: invalid-cidr-never-matches\n      post-match: dst.InCIDR(\"not-a-cidr\")\n      actions:\n        - type: replace\n          value:\n            region_code: invalid-cidr-matched\n")

	assertMatch := func(source, target string, want bool) {
		t.Helper()
		bitmap := config.RuleSet.NewBitmap()
		src := NewIPAddr(netip.MustParseAddr(source), nil)
		dst := NewIPAddr(netip.MustParseAddr(target), nil)
		if err := config.RuleSet.PreMatch(bitmap, src); err != nil {
			t.Fatal(err)
		}
		matched := false
		if err := config.RuleSet.PostMatch(bitmap, src, dst, func(*ParsedRule) error {
			matched = true
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if matched != want {
			t.Errorf("rule match for src=%s dst=%s = %v, want %v", source, target, matched, want)
		}
	}

	assertMatch("10.2.3.4", "fd12::1", true)
	assertMatch("192.0.2.1", "fd12::1", false)
	assertMatch("10.2.3.4", "2001:db8::1", false)
}

func TestParseServerConfiguration(t *testing.T) {
	config := mustParseConfig(t, "server:\n  listen: 127.0.0.1:9090\n  cache-ttl: 30s\n  cache-size: 25\n  test-allows:\n    - 127.0.0.0/8\n    - ::1/128\n  proxy-allows:\n    - 192.0.2.0/24\n  proxy-headers:\n    - X-Forwarded-For\n")
	if config.Server.Listen != "127.0.0.1:9090" || config.Server.CacheTTL != 30*time.Second || config.Server.CacheSize != 25 {
		t.Fatalf("Server = %+v, want configured listen/cache values", config.Server)
	}
	if len(config.Server.TestAllow) != 2 || config.Server.TestAllow[1] != "::1/128" {
		t.Fatalf("Server.TestAllow = %#v, want both CIDRs", config.Server.TestAllow)
	}
	if len(config.Server.ProxyAllow) != 1 || config.Server.ProxyAllow[0] != "192.0.2.0/24" || len(config.Server.ProxyHeaders) != 1 || config.Server.ProxyHeaders[0] != "X-Forwarded-For" {
		t.Fatalf("proxy settings = %#v/%#v, want configured CIDR and header", config.Server.ProxyAllow, config.Server.ProxyHeaders)
	}
}

func TestParseServerRejectsInvalidCacheTTL(t *testing.T) {
	_, err := ParseConfig([]byte("server:\n  cache-ttl: never\n"))
	requireErrorPath(t, err, "server.cache-ttl", "time: invalid duration")
}

func TestParseKeyedUpstreamDefinition(t *testing.T) {
	config := mustParseConfig(t, "upstream:\n  providers: example\n  timeout: 5\n  definitions:\n    example:\n      url: https://geo.example/{addr}\n      limits:\n        1m: 100\n        1s: 5\n      headers:\n        User-Agent: test-agent\n      result-mapping:\n        country_code: ISOCode\n        latitude: Lat\n")
	if config.Upstream.Name != "example" || config.Upstream.API == nil {
		t.Fatalf("upstream = %+v, expected selected generic provider", config.Upstream)
	}
	if len(config.Upstream.Definitions["example"].Limit) != 2 {
		t.Fatalf("definition limits = %#v, want two rolling windows", config.Upstream.Definitions["example"].Limit)
	}
	if config.Upstream.Definitions["example"].Headers["User-Agent"] != "test-agent" {
		t.Fatalf("definition headers = %#v", config.Upstream.Definitions["example"].Headers)
	}
}

func TestParseGlobalAndProviderHTTPHeaders(t *testing.T) {
	config := mustParseConfig(t, "upstream:\n  providers: [primary, backup]\n  http-client:\n    headers:\n      Accept: application/json\n      X-Shared: global\n      X-Override: global\n  definitions:\n    primary:\n      url: https://primary.example/{addr}\n      headers:\n        x-override: primary\n        X-Provider: only-primary\n    backup:\n      url: https://backup.example/{addr}\n")

	for _, provider := range []string{"primary", "backup"} {
		definition := config.Upstream.Definitions[provider]
		if definition.Headers["Accept"] != "application/json" || definition.Headers["X-Shared"] != "global" {
			t.Errorf("%s headers = %#v, want inherited global headers", provider, definition.Headers)
		}
	}
	primary := config.Upstream.Definitions["primary"].Headers
	if primary["X-Override"] != "primary" || primary["X-Provider"] != "only-primary" {
		t.Errorf("primary headers = %#v, want case-insensitive provider overrides", primary)
	}
	if _, exists := primary["x-override"]; exists {
		t.Errorf("provider override retained duplicate case variant: %#v", primary)
	}
	if got := config.Upstream.Config.(*upstream.Definition).Headers; got["X-Override"] != "primary" || got["X-Shared"] != "global" {
		t.Errorf("headers passed to initialized provider = %#v, want merged headers", got)
	}
}

func TestParseConfigRejectsSnakeCaseAndSingularCollectionKeys(t *testing.T) {
	tests := []struct{ source, path string }{
		{"server:\n  cache_ttl: 1m\n", "server.cache_ttl"},
		{"geo:\n  rule: []\n", "geo.rule"},
		{"upstream:\n  providers: example\n  definitions:\n    example:\n      url: https://geo.example/{addr}\n      result_mapping: {}\n", "upstream.definitions.example.result_mapping"},
	}
	for _, test := range tests {
		t.Run(test.path, func(t *testing.T) {
			_, err := ParseConfig([]byte(test.source))
			requireErrorPath(t, err, test.path, "unknown configuration key")
		})
	}
}

func TestParseOrderedUpstreamProviderDefinitions(t *testing.T) {
	config := mustParseConfig(t, "upstream:\n  providers: [primary, backup]\n  definitions:\n    primary:\n      url: https://primary.example/{addr}\n    backup:\n      url: https://backup.example/{addr}\n")
	if len(config.Upstream.Providers) != 2 || config.Upstream.Providers[0] != "primary" || config.Upstream.Providers[1] != "backup" {
		t.Fatalf("providers = %#v, want [primary backup]", config.Upstream.Providers)
	}
	if len(config.Upstream.APIs) != 2 {
		t.Fatalf("initialized APIs = %d, want 2", len(config.Upstream.APIs))
	}
	if got := config.Upstream.APIs[0].Register().Name; got != "primary" {
		t.Fatalf("first API name = %q, want primary", got)
	}
}

func TestParseEmptyConfigBuildsEmptyRuleSet(t *testing.T) {
	config := mustParseConfig(t, "{}\n")

	if config.RuleSet == nil {
		t.Fatal("RuleSet is nil, want an empty rule set")
	}
	if len(config.RuleSet.Rules) != 0 {
		t.Fatalf("RuleSet.Rules = %d, want 0", len(config.RuleSet.Rules))
	}
}

func TestParseConfigFull(t *testing.T) {
	config := mustParseConfig(t, `
log:
  level: DeBuG
  json: true
database:
  geo: custom.db
  geoip: custom-geoip.db
geo:
  default-lang: zh
  fallback-lang: en
  global: let cn = ["CN", "HK"]
  rules:
    - name: to-cn
      pre-match: src.ISOCode() in cn
      post-match: dst.ISOCode() == "CN"
      actions:
        - type: replace
          value:
            isocode: CN
            region: XZ
        - type: overwrite
          value:
            country:
              isocode: CN
              zh: 中国
              en: China
`)

	if config.Log.Level != "DeBuG" {
		t.Fatalf("Log.Level = %q, want DeBuG", config.Log.Level)
	}
	if !config.Log.JSON {
		t.Fatal("Log.JSON = false, want true")
	}
	if config.Database.GeoPath != "custom.db" || config.Database.GeoIPPath != "custom-geoip.db" {
		t.Fatalf("database paths = %q, %q", config.Database.GeoPath, config.Database.GeoIPPath)
	}
	if config.Geo.DefaultLang != "zh" || config.Geo.FallbackLang != "en" {
		t.Fatalf("languages = %q, %q", config.Geo.DefaultLang, config.Geo.FallbackLang)
	}
	if config.Geo.Global != `let cn = ["CN", "HK"]` {
		t.Fatalf("Geo.Global = %q", config.Geo.Global)
	}
	if len(config.Geo.Rules) != 1 {
		t.Fatalf("Geo.Rules = %d rules, want 1", len(config.Geo.Rules))
	}

	rule := config.Geo.Rules[0]
	if rule.Name != "to-cn" {
		t.Fatalf("rule.Name = %q", rule.Name)
	}
	if rule.PreMatch != "src.ISOCode() in cn" || rule.PostMatch != `dst.ISOCode() == "CN"` {
		t.Fatalf("matches = %q, %q", rule.PreMatch, rule.PostMatch)
	}
	if len(rule.Actions) != 2 {
		t.Fatalf("rule.Actions = %d, want 2", len(rule.Actions))
	}
	if rule.Actions[0].Type != ACTION_REPLACE {
		t.Fatalf("action[0].Type = %q", rule.Actions[0].Type)
	}
	if got := rule.Actions[0].Value["isocode"]; got != "CN" {
		t.Fatalf("action[0].Value[isocode] = %v", got)
	}
	if rule.Actions[1].Type != ACTION_OVERWRITE {
		t.Fatalf("action[1].Type = %q", rule.Actions[1].Type)
	}

	rows, ok := rule.Actions[1].Value[Key(LOCATION_META_COUNTRY)].(map[LocationMetaKey]any)
	if !ok {
		t.Fatalf("action[1].country = %T, want map[LocationMetaKey]any", rule.Actions[1].Value[Key(LOCATION_META_COUNTRY)])
	}
	if rows[LocationMetaKey("isocode")] != "CN" || rows[LocationMetaKey("zh")] != "中国" || rows[LocationMetaKey("en")] != "China" {
		t.Fatalf("action[1].country = %v", rows)
	}

	if config.RuleSet == nil || len(config.RuleSet.Rules) != 1 {
		t.Fatalf("RuleSet = %+v, want one compiled rule", config.RuleSet)
	}
	if config.RuleSet.Rules[0].Pre == nil {
		t.Fatal("compiled pre-match is nil")
	}
	if config.RuleSet.Rules[0].Post == nil {
		t.Fatal("compiled post-match is nil")
	}
	if !config.RuleSet.NewBitmap().Has(0) {
		t.Fatal("valid rule is not enabled in the base bitmap")
	}
}

func TestParseConfigSingleAction(t *testing.T) {
	config := mustParseConfig(t, `
geo:
  rules:
    - actions:
        type: replace
        value:
          isocode: CN
`)

	if len(config.Geo.Rules) != 1 {
		t.Fatalf("Geo.Rules = %d, want 1", len(config.Geo.Rules))
	}

	actions := config.Geo.Rules[0].Actions
	if len(actions) != 1 {
		t.Fatalf("Actions = %d, want 1", len(actions))
	}
	if actions[0].Type != ACTION_REPLACE {
		t.Fatalf("Action.Type = %q", actions[0].Type)
	}
}

func TestParseConfigReportsEveryError(t *testing.T) {
	_, err := ParseConfig([]byte(`
log:
  level: verbose
  json: nope
database: nope
geo:
  default-lang: xx
  fallback-lang: zz
  global: "let broken ="
  rules:
    - name: bad
      actions:
        type: unknown
`))

	requireErrorPath(t, err, "log.level", "unknown log level")
	requireErrorPath(t, err, "log.json", "bool")
	requireErrorPath(t, err, "database", "must be a mapping")
	requireErrorPath(t, err, "geo.default-lang", "unknown language")
	requireErrorPath(t, err, "geo.fallback-lang", "unknown language")
	requireErrorPath(t, err, "geo.global", "")
	requireErrorPath(t, err, "geo.rules[0].actions", "unknown action type")

	if got := len(errorPaths(err)); got < 7 {
		t.Fatalf("collected %d errors, want at least 7: %v", got, errorPaths(err))
	}
}

func TestParseConfigErrorPosition(t *testing.T) {
	_, err := ParseConfig([]byte("log:\n  level: verbose\n"))
	if err == nil {
		t.Fatal("expected an error")
	}

	var parseErr *ParseError
	if !errors.As(err, &parseErr) {
		t.Fatalf("error type = %T, want *ParseError", err)
	}
	if parseErr.Path != "log.level" {
		t.Fatalf("Path = %q, want log.level", parseErr.Path)
	}
	if parseErr.Line != 2 {
		t.Fatalf("Line = %d, want 2", parseErr.Line)
	}
	if parseErr.Column == 0 {
		t.Fatal("Column = 0, want the position of the value")
	}
	if !strings.Contains(parseErr.Error(), "log.level:2:") {
		t.Fatalf("Error() = %q, want it to include the path and position", parseErr.Error())
	}
}

func TestParseConfigMissingAction(t *testing.T) {
	config, err := parseConfigPartial(t, `
geo:
  rules:
    - name: no-action
`)

	requireErrorPath(t, err, "geo.rules[0]", "missing actions")

	if len(config.RuleSet.Rules) != 1 {
		t.Fatalf("RuleSet.Rules = %d, want the broken rule kept", len(config.RuleSet.Rules))
	}
	if config.RuleSet.NewBitmap().Has(0) {
		t.Fatal("broken rule must not be enabled")
	}
}

func TestParseConfigBadExpression(t *testing.T) {
	config, err := parseConfigPartial(t, `
geo:
  rules:
    - pre-match: src.ISOCode( == "CN"
      actions:
        type: replace
        value:
          isocode: CN
`)

	requireErrorPath(t, err, "geo.rules[0].pre-match", "")

	if config.RuleSet.NewBitmap().Has(0) {
		t.Fatal("rule with a broken expression must not be enabled")
	}
}

func TestParseConfigUnknownOverwriteColumn(t *testing.T) {
	_, err := ParseConfig([]byte(`
geo:
  rules:
    - actions:
        type: overwrite
        value:
          country:
            isocode: CN
            xx: nope
`))

	requireErrorPath(t, err, "geo.rules[0].actions.value.country.xx", "unknown geo column or language")
}

func TestParseConfigBadRuleShape(t *testing.T) {
	_, err := ParseConfig([]byte(`
geo:
  rules: nope
`))

	requireErrorPath(t, err, "geo.rules", "must be a sequence")
}

func TestParseConfigEmptyAndNonMapping(t *testing.T) {
	if _, err := ParseConfig([]byte("null\n")); err == nil {
		t.Fatal("ParseConfig(null) error = nil, want config is empty")
	} else if !strings.Contains(err.Error(), "config is empty") {
		t.Fatalf("ParseConfig(null) error = %v", err)
	}

	if _, err := ParseConfig(nil); err == nil {
		t.Fatal("ParseConfig(nil) error = nil, want config must be a mapping")
	} else if !strings.Contains(err.Error(), "config must be a mapping") {
		t.Fatalf("ParseConfig(nil) error = %v", err)
	}

	if _, err := ParseConfig([]byte("- not\n- a\n- mapping\n")); err == nil {
		t.Fatal("ParseConfig(sequence) error = nil, want config must be a mapping")
	} else if !strings.Contains(err.Error(), "config must be a mapping") {
		t.Fatalf("ParseConfig(sequence) error = %v", err)
	}
}

func TestParseConfigEmptyLogBlockKeepsDefaults(t *testing.T) {
	config := mustParseConfig(t, "log:\n")

	if config.Log.Level != "info" {
		t.Fatalf("Log.Level = %q, want info", config.Log.Level)
	}
	if config.Log.JSON {
		t.Fatal("Log.JSON = true, want false")
	}
}

func TestUpstreamTimeoutDefault(t *testing.T) {
	config := mustParseConfig(t, "{}\n")

	timeout, err := config.Upstream.Timeout(nil)
	if err != nil {
		t.Fatalf("Timeout() error = %v", err)
	}
	if timeout != 10*time.Second {
		t.Fatalf("Timeout() = %s, want 10s", timeout)
	}
}

func TestUpstreamTimeoutNumberLiteral(t *testing.T) {
	config := mustParseConfig(t, "upstream:\n  timeout: 2.5\n")

	timeout, err := config.Upstream.Timeout(nil)
	if err != nil {
		t.Fatalf("Timeout() error = %v", err)
	}
	if timeout != 2500*time.Millisecond {
		t.Fatalf("Timeout() = %s, want 2.5s", timeout)
	}
}

func TestUpstreamTimeoutFromAPIReqs(t *testing.T) {
	config := mustParseConfig(t, `
upstream:
  timeout: api.reqs[len(api.reqs)-1] * 2
`)

	timeout, err := config.Upstream.Timeout([]time.Duration{
		500 * time.Millisecond,
		2 * time.Second,
	})
	if err != nil {
		t.Fatalf("Timeout() error = %v", err)
	}
	if timeout != 4*time.Second {
		t.Fatalf("Timeout() = %s, want 4s", timeout)
	}
}

func TestUpstreamTimeoutBadExpression(t *testing.T) {
	_, err := ParseConfig([]byte("upstream:\n  timeout: api.\n"))

	requireErrorPath(t, err, "upstream.timeout", "")
}

func TestUpstreamTimeoutMustBeScalar(t *testing.T) {
	_, err := ParseConfig([]byte("upstream:\n  timeout: [1, 2]\n"))

	requireErrorPath(t, err, "upstream.timeout", "must be a scalar expression")
}

func TestUpstreamTimeoutBadResultType(t *testing.T) {
	config := mustParseConfig(t, "upstream:\n  timeout: '\"5\"'\n")

	if _, err := config.Upstream.Timeout(nil); err == nil {
		t.Fatal("Timeout() error = nil, want a result type error")
	}
}

func TestConfigApplyLogAcceptsAnyCase(t *testing.T) {
	old := logger
	defer SetLogger(old)

	for _, level := range []string{"debug", "DEBUG", "Info", "WARN", "warning", "Error"} {
		config := mustParseConfig(t, "log:\n  level: "+level+"\n")
		if err := config.ApplyLog(); err != nil {
			t.Fatalf("ApplyLog(%q) error = %v", level, err)
		}
	}
}
