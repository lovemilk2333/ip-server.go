package ipserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"testing"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
)

func TestGeoNameEndpointReturnsNamesAtEachLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE TABLE geo_countries (isocode TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_countries VALUES ('US', 'United States', '美国')",
		"CREATE TABLE geo_region_AU (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_region_AU VALUES ('AU-NSW', 'New South Wales', '新南威尔士州')",
		"CREATE TABLE geo_city_AU_NSW (city_id INTEGER PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_city_AU_NSW VALUES (1, 'Sydney', '悉尼')",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadGeo(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := CloseGeo(); err != nil {
			t.Errorf("CloseGeo(): %v", err)
		}
	})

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
		path string
		want string
	}{
		{path: "/geo/US?lang=zh", want: "美国"},
		{path: "/geo/AU/NSW?lang=zh", want: "新南威尔士州"},
		{path: "/geo/AU/NSW/Sydney?lang=zh", want: "悉尼"},
	} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", test.path, response.Code, response.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET %s response is not JSON: %v", test.path, err)
		}
		if body["status"] != true || body["code"] != float64(0) || body["name"] != test.want {
			t.Errorf("GET %s response=%#v, want name %q", test.path, body, test.want)
		}
	}
}

func TestRequestLanguageQueryOverridesAcceptLanguage(t *testing.T) {
	request := httptest.NewRequest("GET", "/ipinfo/1.1.1.1?lang=fr", nil)
	request.Header.Set("Accept-Language", "zh-CN, en;q=0.8")
	if got := requestLanguage(request, "en", "en"); got != "fr" {
		t.Fatalf("requestLanguage() = %q, want explicit lang=fr", got)
	}
	request = httptest.NewRequest("GET", "/ipinfo/1.1.1.1", nil)
	request.Header.Set("Accept-Language", "en-US;q=0.7, zh-CN;q=0.9")
	if got := requestLanguage(request, "en", "en"); got != "zh" {
		t.Fatalf("requestLanguage() = %q, want negotiated zh", got)
	}
}

func TestLocalizedNamesReadGeoDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{
		"CREATE TABLE geo_countries (isocode TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_countries VALUES ('US', 'United States', '美国')",
		"CREATE TABLE geo_region_US (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_region_US VALUES ('US-CA', 'California', '加利福尼亚州')",
		"CREATE TABLE geo_city_US_CA (city_id INTEGER PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_city_US_CA VALUES (1, 'Oakland', '奥克兰')",
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadGeo(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := CloseGeo(); err != nil {
			t.Errorf("CloseGeo(): %v", err)
		}
	})

	info := upstream.IPInfo{ISOCode: "US", RegionCode: "CA", City: "Oakland"}
	names, err := localizedNames(context.Background(), info, "zh", "en", "en")
	if err != nil {
		t.Fatal(err)
	}
	if names.country != "美国" || names.region != "加利福尼亚州" || names.city != "奥克兰" {
		t.Fatalf("localizedNames() = %#v", names)
	}
}

func TestExplicitLanguageLocalizesHTTPResponseAndPreservesCodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE TABLE geo_countries (isocode TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_countries VALUES ('US', 'United States', '美国')",
		"CREATE TABLE geo_region_US (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_region_US VALUES ('US-CA', 'California', '加利福尼亚州')",
		"CREATE TABLE geo_city_US_CA (city_id INTEGER PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_city_US_CA VALUES (1, 'Oakland', '奥克兰')",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadGeo(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := CloseGeo(); err != nil {
			t.Errorf("CloseGeo(): %v", err)
		}
	})

	config, err := NewConfig()
	if err != nil {
		t.Fatal(err)
	}
	api := &handlerTestAPI{city: "Oakland"}
	config.Upstream.API = api
	handler, err := NewHTTPHandler(config)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("GET", "/ipinfo/1.1.1.1?lang=zh", nil)
	request.Header.Set("Accept-Language", "en")
	request.RemoteAddr = "127.0.0.1:1234"
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != 200 {
		t.Fatalf("HTTP status = %d; body=%s", response.Code, response.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{
		"isocode": "US", "region_code": "CA",
		"country": "美国", "region": "加利福尼亚州", "city": "奥克兰", "city_code": "Oakland",
	} {
		if body[key] != want {
			t.Errorf("response[%q] = %#v, want %#v", key, body[key], want)
		}
	}
}

func TestResponseUsesDatabaseHumanNamesAndStableCodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE TABLE geo_countries (isocode TEXT PRIMARY KEY, en TEXT, zh TEXT, fr TEXT)",
		"INSERT INTO geo_countries VALUES ('CN', 'China', '中国', 'Chine')",
		"CREATE TABLE geo_region_CN (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT, fr TEXT)",
		"INSERT INTO geo_region_CN VALUES ('CN-ZJ', 'Zhejiang', '浙江', 'Zhejiang-fr')",
		"CREATE TABLE geo_city_CN_ZJ (city_id INTEGER PRIMARY KEY, en TEXT, zh TEXT, fr TEXT)",
		"INSERT INTO geo_city_CN_ZJ VALUES (1, 'Hangzhou', '杭州', 'Hangzhou-fr')",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadGeo(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := CloseGeo(); err != nil {
			t.Errorf("CloseGeo(): %v", err)
		}
	})

	info := upstream.IPInfo{ISOCode: "CN", RegionCode: "ZJ", City: "Hangzhou"}
	names, err := localizedNames(context.Background(), info, "zh", "en", "en")
	if err != nil {
		t.Fatal(err)
	}
	got := responseMap(info, names)
	for key, want := range map[string]any{
		"isocode": "CN", "country": "中国", "region_code": "ZJ",
		"region": "浙江", "city": "杭州", "city_code": "Hangzhou",
	} {
		if got[key] != want {
			t.Errorf("response[%q] = %#v, want %#v", key, got[key], want)
		}
	}
	for _, test := range []struct {
		table  string
		filter map[string]string
		french string
	}{
		{table: "geo_countries", filter: map[string]string{"isocode": "CN"}, french: "Chine"},
		{table: "geo_region_CN", filter: map[string]string{"region_code": "CN-ZJ"}, french: "Zhejiang-fr"},
		{table: "geo_city_CN_ZJ", filter: map[string]string{"en": "Hangzhou"}, french: "Hangzhou-fr"},
	} {
		if got := geoName(context.Background(), test.table, "fr", test.filter); got != test.french {
			t.Errorf("cached %s row French value = %q, want %q", test.table, got, test.french)
		}
		cacheKey := test.table
		for key, value := range test.filter {
			cacheKey += "\x00" + key + "=" + value
		}
		geoRows.RLock()
		row := geoRows.rows[cacheKey]
		geoRows.RUnlock()
		if row["en"] == "" || row["zh"] == "" || row["fr"] != test.french {
			t.Errorf("cached full %s row = %#v, want all three language values", test.table, row)
		}
		if test.table == "geo_region_CN" && row["region_code"] != "CN-ZJ" {
			t.Errorf("cached region identity = %#v, want CN-ZJ", row["region_code"])
		}
	}
}

func TestMissingGeoRowsFallBackToOriginalCodesAndCity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE TABLE geo_countries (isocode TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"CREATE TABLE geo_region_CN (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"CREATE TABLE geo_city_CN_ZJ (city_id INTEGER PRIMARY KEY, en TEXT, zh TEXT)",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadGeo(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := CloseGeo(); err != nil {
			t.Errorf("CloseGeo(): %v", err)
		}
	})

	info := upstream.IPInfo{ISOCode: "CN", RegionCode: "ZJ", City: "Hangzhou"}
	names, err := localizedNames(context.Background(), info, "zh", "en", "en")
	if err != nil {
		t.Fatal(err)
	}
	got := responseMap(info, names)
	for key, want := range map[string]any{
		"isocode": "CN", "country": "CN", "region_code": "ZJ",
		"region": "ZJ", "city": "Hangzhou", "city_code": "XX",
	} {
		if got[key] != want {
			t.Errorf("response[%q] = %#v, want %#v", key, got[key], want)
		}
	}
}

func TestRegionCodeCanDriveReplacementRule(t *testing.T) {
	config, err := ParseConfig([]byte("geo:\n  rules:\n    - name: normalize-region\n      post-match: dst.RegionCode() == \"CA\"\n      actions:\n        - type: replace\n          value:\n            region_code: US-WEST\n"))
	if err != nil {
		t.Fatal(err)
	}
	info := upstream.IPInfo{ISOCode: "US", RegionCode: "CA"}
	got := applyRules(info, netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("203.0.113.1"), config.RuleSet)
	if got.ISOCode != "US" || got.RegionCode != "US-WEST" {
		t.Fatalf("replacement result = %s/%s, want US/US-WEST", got.ISOCode, got.RegionCode)
	}
}

func TestDollarPrefixedReplacementValuesEvaluateExpressions(t *testing.T) {
	config := mustParseConfig(t, "geo:\n  rules:\n    - name: map-taiwan-to-china\n      post-match: dst.ISOCode() == \"TW\"\n      actions:\n        - type: replace\n          value:\n            isocode: CN\n            region_code: \"$dst.ISOCode()\"\n            city: \"$dst.Region()\"\n            isp: \"dst.ISOCode()\"")

	resolve := func(netip.Addr) upstream.ISOCode { return "TW" }
	info := upstream.IPInfo{ISOCode: "TW", Region: "Taiwan", RegionCode: "TW"}
	got := applyRulesWithResolver(info, netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("1.35.255.255"), config.RuleSet, resolve)
	if got.ISOCode != "CN" || got.RegionCode != "TW" || got.City != "Taiwan" {
		t.Fatalf("evaluated replacement = isocode:%q region_code:%q city:%q, want CN/TW/Taiwan", got.ISOCode, got.RegionCode, got.City)
	}
	if got.ISP != "dst.ISOCode()" {
		t.Fatalf("unprefixed string evaluated unexpectedly: ISP=%q", got.ISP)
	}
}

func TestTaiwanRuleUsesOriginalCountryRegionTableAfterCountryReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE TABLE geo_countries (isocode TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_countries VALUES ('CN', 'China', '中国')",
		"CREATE TABLE geo_region_CN (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_region_CN VALUES ('CN-TW', 'Taiwan Sheng', '台湾地区')",
		"CREATE TABLE geo_region_TW (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"CREATE TABLE geo_city_TW_TPE (city_id INTEGER PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_countries VALUES ('TW', 'Taiwan', '台灣')",
		"INSERT INTO geo_city_TW_TPE VALUES (1, 'Taipei', '台北')",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadGeo(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := CloseGeo(); err != nil {
			t.Errorf("CloseGeo(): %v", err)
		}
	})

	upstreamInfo := normalizeRegion(context.Background(), upstream.IPInfo{ISOCode: "TW", Region: "Taiwan", City: "Taipei"})
	config := mustParseConfig(t, "geo:\n  rules:\n    - name: map-taiwan-to-china\n      post-match: dst.ISOCode() == \"TW\"\n      actions:\n        - type: replace\n          value:\n            isocode: CN\n            region_code: \"$dst.ISOCode()\"\n        - type: overwrite\n          value:\n            country: \"$geo.country('CN')\"\n            region: \"$geo.region('CN', dst.ISOCode())\"\n            city: \"$geo.city(dst.ISOCode(), dst.RegionCode(), dst.City())\"")
	// Model an upstream that supplied the human-readable region but an
	// unrecognized subdivision code, which normalization marks as XX.
	upstreamInfo.RegionCode = "XX"
	got := applyRulesWithResolver(upstreamInfo, netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("1.35.255.255"), config.RuleSet, func(netip.Addr) upstream.ISOCode { return "TW" })
	names, err := localizedNames(context.Background(), got, "zh", "en", "en")
	if err != nil {
		t.Fatal(err)
	}
	geo := geoExpression(context.Background(), "zh", "en", "en")
	if got := geo.Region("CN", "TW"); got != "台湾地区" {
		t.Fatalf("geo.region(CN, TW) = %q, want 台湾地区", got)
	}
	if got := geo.City("TW", "XX", "Taipei"); got != "台北" {
		t.Fatalf("geo.city(TW, XX, Taipei) = %q, want 台北", got)
	}
	// Simulate unresolved/stale upstream codes: successful $geo.* overwrites
	// should recover each code from the matched database row.
	got.ISOCode = "TW"
	got.RegionCode = "XX"
	applyOverwriteRulesWithResolver(context.Background(), got, upstreamInfo, netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("1.35.255.255"), "zh", "en", "en", geo, config.RuleSet, &names, func(netip.Addr) upstream.ISOCode { return "TW" })
	response := responseMap(got, names)
	if response["isocode"] != "CN" || response["region_code"] != "TW" || response["country"] != "中国" || response["region"] != "台湾地区" || response["city"] != "台北" || response["city_code"] != "Taipei" {
		t.Fatalf("localized Taiwan remap = %#v, want CN/TW/中国/台湾地区/台北/Taipei", response)
	}
}

func TestRegionNameNormalizesToCodeBeforeReplacementRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geo.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		"CREATE TABLE geo_region_AU (region_code TEXT PRIMARY KEY, en TEXT, zh TEXT)",
		"INSERT INTO geo_region_AU VALUES ('AU-NSW', 'New South Wales', '新南威尔士州')",
	} {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := LoadGeo(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := CloseGeo(); err != nil {
			t.Errorf("CloseGeo(): %v", err)
		}
	})

	info := normalizeRegion(context.Background(), upstream.IPInfo{ISOCode: "AU", Region: "New South Wales"})
	if info.Region != "New South Wales" || info.RegionCode != "NSW" {
		t.Fatalf("normalized region = %q/%q, want New South Wales/NSW", info.Region, info.RegionCode)
	}
	byCode := normalizeRegion(context.Background(), upstream.IPInfo{ISOCode: "AU", Region: "NSW"})
	if byCode.RegionCode != "NSW" {
		t.Fatalf("uppercase region code normalized to %q, want NSW", byCode.RegionCode)
	}
	config := mustParseConfig(t, "geo:\n  rules:\n    - name: match-normalized-region\n      post-match: dst.RegionCode() == \"NSW\"\n      actions:\n        - type: replace\n          value:\n            region_code: NSW-MATCHED\n")
	got := applyRules(info, netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("203.0.113.1"), config.RuleSet)
	if got.RegionCode != "NSW-MATCHED" {
		t.Fatalf("replacement rule saw region code %q, want NSW-MATCHED", got.RegionCode)
	}
}

func TestUnknownRegionKeepsUpstreamNameAndAlwaysReturnsRegionFields(t *testing.T) {
	info := normalizeRegion(context.Background(), upstream.IPInfo{ISOCode: "AU", Region: "New Atlantis"})
	got := responseMap(info, localizedIPNames{})
	if got["region"] != "New Atlantis" || got["region_code"] != "XX" {
		t.Fatalf("region fallback = %#v/%#v, want New Atlantis/XX", got["region"], got["region_code"])
	}
	withoutUpstreamRegion := responseMap(normalizeRegion(context.Background(), upstream.IPInfo{ISOCode: "AU"}), localizedIPNames{})
	if _, ok := withoutUpstreamRegion["region"]; !ok {
		t.Fatal("response omitted region when upstream had no region")
	}
	if withoutUpstreamRegion["region_code"] != "XX" {
		t.Fatalf("empty region_code = %#v, want XX", withoutUpstreamRegion["region_code"])
	}
}
