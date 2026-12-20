package ipserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
	"github.com/expr-lang/expr"
)

type HTTPServer struct {
	config       *Config
	cache        *ResultCache
	allow        []netip.Prefix
	proxyAllow   []netip.Prefix
	proxyHeaders []string
	providers    []upstream.IPAPI
}

type handlerReference struct{ handler http.Handler }

// ReloadableHandler atomically swaps the handler used by subsequent requests.
type ReloadableHandler struct {
	current atomic.Pointer[handlerReference]
}

func NewReloadableHandler(handler http.Handler) *ReloadableHandler {
	slot := &ReloadableHandler{}
	slot.Store(handler)
	return slot
}

func (slot *ReloadableHandler) Store(handler http.Handler) {
	if handler != nil {
		slot.current.Store(&handlerReference{handler: handler})
	}
}

func (slot *ReloadableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ref := slot.current.Load()
	if ref == nil || ref.handler == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "server is reloading")
		return
	}
	ref.handler.ServeHTTP(w, r)
}

// NewHTTPHandler creates the API routes and an independent bounded result cache.
func NewHTTPHandler(config *Config) (http.Handler, error) {
	if config == nil {
		return nil, fmt.Errorf("upstream API is not configured")
	}
	s := &HTTPServer{config: config, cache: NewResultCache(CacheOptions{TTL: config.Server.CacheTTL, MaxSize: config.Server.CacheSize})}
	if len(config.Upstream.APIs) > 0 {
		s.providers = append(s.providers, config.Upstream.APIs...)
	} else if len(config.Upstream.Providers) == 0 {
		if config.Upstream.API == nil {
			return nil, fmt.Errorf("upstream API is not configured")
		}
		s.providers = []upstream.IPAPI{config.Upstream.API}
	} else {
		return nil, fmt.Errorf("upstream provider chain is not initialized; parse config before creating the handler")
	}
	for _, raw := range config.Server.TestAllow {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("server.test-allows %q: %w", raw, err)
		}
		s.allow = append(s.allow, p.Masked())
	}
	for _, raw := range config.Server.ProxyAllow {
		p, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("server.proxy-allows %q: %w", raw, err)
		}
		s.proxyAllow = append(s.proxyAllow, p.Masked())
	}
	for _, name := range config.Server.ProxyHeaders {
		canonical := http.CanonicalHeaderKey(strings.TrimSpace(name))
		if canonical == "" {
			return nil, fmt.Errorf("server.proxy-headers contains invalid header name %q", name)
		}
		s.proxyHeaders = append(s.proxyHeaders, canonical)
	}
	if len(s.allow) == 0 {
		s.allow = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ipinfo", s.handlePublic)
	mux.HandleFunc("GET /ipinfo/", s.handlePublic)
	mux.HandleFunc("GET /ipinfo/{ip}", s.handleExplicit)
	mux.HandleFunc("GET /geo/{isocode}", s.handleGeoName)
	mux.HandleFunc("GET /geo/{isocode}/{region}", s.handleGeoName)
	mux.HandleFunc("GET /geo/{isocode}/{region}/{city}", s.handleGeoName)
	mux.HandleFunc("GET /test/{ip}", s.handleTest)
	mux.HandleFunc("GET /{addr}", s.handleRootAddress)
	return requestLogHandler(jsonFallbackHandler(mux)), nil
}

func (s *HTTPServer) handleGeoName(w http.ResponseWriter, r *http.Request) {
	iso := strings.ToUpper(strings.TrimSpace(r.PathValue("isocode")))
	if len(iso) != 2 || !isASCIIAlpha(iso) {
		writeAPIError(w, http.StatusBadRequest, "invalid country code")
		return
	}

	lang := requestLanguage(r, s.config.Geo.DefaultLang, s.config.Geo.FallbackLang)
	var row map[string]string
	switch {
	case r.PathValue("city") != "":
		row = geoCityRow(r.Context(), iso, r.PathValue("region"), "en", r.PathValue("city"))
	case r.PathValue("region") != "":
		row = geoRegionRow(r.Context(), iso, r.PathValue("region"))
	default:
		row = geoRow(r.Context(), "geo_countries", map[string]string{"isocode": iso})
	}
	name := rowNameFallback(row, lang, s.config.Geo.DefaultLang, s.config.Geo.FallbackLang)
	if name == "" {
		writeAPIError(w, http.StatusNotFound, "geo name not found")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(map[string]any{"status": true, "code": 0, "name": name}); err != nil {
		logger.ErrorContext(r.Context(), "write geo name response failed", "err", err)
	}
}

func isASCIIAlpha(value string) bool {
	for _, r := range value {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') {
			return false
		}
	}
	return true
}

func (s *HTTPServer) handleRootAddress(w http.ResponseWriter, r *http.Request) {
	addr, err := netip.ParseAddr(r.PathValue("addr"))
	if err != nil {
		logger.WarnContext(r.Context(), "unknown route", "path", r.URL.Path)
		writeAPIError(w, http.StatusNotFound, "not found")
		return
	}
	location := "/ipinfo/" + addr.Unmap().String()
	if r.URL.RawQuery != "" {
		location += "?" + r.URL.RawQuery
	}
	w.Header().Set("Location", location)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusFound)
	if err := json.NewEncoder(w).Encode(map[string]any{"status": false, "code": http.StatusFound, "error": "redirect", "location": location}); err != nil {
		logger.ErrorContext(r.Context(), "write redirect response failed", "err", err)
	}
}

// jsonFallbackHandler makes ServeMux-generated 404 and 405 responses follow
// the same JSON envelope as the API routes.
func jsonFallbackHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := &bufferedResponseWriter{header: make(http.Header)}
		next.ServeHTTP(ww, r)
		status := ww.status
		if status == 0 {
			status = http.StatusOK
		}
		if status >= http.StatusBadRequest && !strings.HasPrefix(strings.ToLower(ww.header.Get("Content-Type")), "application/json") {
			logger.WarnContext(r.Context(), "request rejected", "method", r.Method, "path", r.URL.Path, "status", status)
			writeAPIError(w, status, http.StatusText(status))
			return
		}
		for key, values := range ww.header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(status)
		if _, err := w.Write(ww.body.Bytes()); err != nil {
			logger.ErrorContext(r.Context(), "write API response failed", "err", err)
		}
	})
}

type bufferedResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

type requestLogWriter struct {
	http.ResponseWriter
	status int
}

func (w *requestLogWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *requestLogWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(body)
}

func requestLogHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		source, parseErrors := new(ReqSrc).FromReq(r)
		ctx := WithReqSrc(r.Context(), source)
		for _, err := range parseErrors {
			logger.WarnContext(ctx, "request source parse failed", "err", err)
		}
		started := time.Now()
		wrapper := &requestLogWriter{ResponseWriter: w}
		next.ServeHTTP(wrapper, r.WithContext(ctx))
		status := wrapper.status
		if status == 0 {
			status = http.StatusOK
		}
		logger.InfoContext(ctx, "HTTP request", "status", status, "duration", time.Since(started))
	})
}

func (w *bufferedResponseWriter) Header() http.Header { return w.header }

func (w *bufferedResponseWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
}

func (w *bufferedResponseWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}

func (s *HTTPServer) handlePublic(w http.ResponseWriter, r *http.Request) {
	peer, err := s.requestPeer(r)
	if err != nil {
		logger.WarnContext(r.Context(), "invalid client address", "remote_addr", r.RemoteAddr, "err", err)
		writeAPIError(w, 400, "invalid client address")
		return
	}
	s.lookupAndWrite(w, r, peer, peer, false)
}
func (s *HTTPServer) handleExplicit(w http.ResponseWriter, r *http.Request) {
	target, err := netip.ParseAddr(r.PathValue("ip"))
	if err != nil {
		logger.WarnContext(r.Context(), "invalid IP address", "ip", r.PathValue("ip"), "err", err)
		writeAPIError(w, 400, "invalid IP address")
		return
	}
	peer, err := s.requestPeer(r)
	if err != nil {
		logger.WarnContext(r.Context(), "invalid client address", "remote_addr", r.RemoteAddr, "err", err)
		writeAPIError(w, 400, "invalid client address")
		return
	}
	s.lookupAndWrite(w, r, target.Unmap(), peer, false)
}
func (s *HTTPServer) handleTest(w http.ResponseWriter, r *http.Request) {
	peer, err := s.requestPeer(r)
	if err != nil {
		logger.WarnContext(r.Context(), "invalid client address", "remote_addr", r.RemoteAddr, "err", err)
		writeAPIError(w, 400, "invalid client address")
		return
	}
	for _, p := range s.allow {
		if p.Contains(peer) {
			source := peer
			if raw := strings.TrimSpace(r.URL.Query().Get("client_ip")); raw != "" {
				simulated, parseErr := netip.ParseAddr(raw)
				if parseErr != nil {
					writeAPIError(w, http.StatusBadRequest, "invalid client_ip address")
					return
				}
				source = simulated.Unmap()
			}
			target, parseErr := netip.ParseAddr(r.PathValue("ip"))
			if parseErr != nil {
				logger.WarnContext(r.Context(), "invalid IP address", "ip", r.PathValue("ip"), "err", parseErr)
				writeAPIError(w, 400, "invalid IP address")
				return
			}
			s.lookupAndWrite(w, r, target.Unmap(), source, true)
			return
		}
	}
	logger.WarnContext(r.Context(), "test endpoint access denied", "remote_addr", peer)
	writeAPIError(w, 403, "test endpoint is restricted")
}
func (s *HTTPServer) requestPeer(r *http.Request) (netip.Addr, error) {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, err
	}
	peer := ap.Addr().Unmap()
	if !s.isTrustedProxy(peer) || len(s.proxyHeaders) == 0 {
		return peer, nil
	}
	for _, name := range s.proxyHeaders {
		values := r.Header.Values(name)
		if len(values) == 0 {
			continue
		}
		chain := make([]netip.Addr, 0, len(values)+1)
		for _, value := range values {
			for _, part := range strings.Split(value, ",") {
				addr, parseErr := netip.ParseAddr(strings.TrimSpace(part))
				if parseErr != nil {
					return netip.Addr{}, fmt.Errorf("invalid %s value: %w", name, parseErr)
				}
				chain = append(chain, addr.Unmap())
			}
		}
		if len(chain) == 0 {
			continue
		}
		// Walk from the trusted socket peer inward and stop at the first
		// forwarded address that is not itself a trusted proxy.
		for index := len(chain) - 1; index >= 0; index-- {
			if !s.isTrustedProxy(chain[index]) {
				return chain[index], nil
			}
		}
		return chain[0], nil
	}
	return peer, nil
}

func (s *HTTPServer) isTrustedProxy(addr netip.Addr) bool {
	for _, prefix := range s.proxyAllow {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
func (s *HTTPServer) lookupAndWrite(w http.ResponseWriter, r *http.Request, target, source netip.Addr, diagnostic bool) {
	lang := requestLanguage(r, s.config.Geo.DefaultLang, s.config.Geo.FallbackLang)
	logger.DebugContext(r.Context(), "request language selected", "lang", lang)
	if isNonPublicIP(target) {
		logger.WarnContext(WithTarget(r.Context(), NewIPAddr(target, GeoIPResolve)), "private or reserved IP address rejected")
		writeAPIError(w, http.StatusBadRequest, "private or reserved IP address")
		return
	}
	info, hit, err := s.lookup(r.Context(), target, source)
	if err != nil {
		logContext := WithTarget(r.Context(), NewIPAddr(target, GeoIPResolve))
		var responseErr *upstream.ResponseError
		if errors.As(err, &responseErr) && logger.Enabled(logContext, slog.LevelDebug) {
			logger.DebugContext(logContext, "upstream response",
				"provider", responseErr.Provider,
				"http_status", responseErr.StatusCode,
				"content_type", responseErr.ContentType,
				"body", responseErr.Body,
			)
		}
		logger.ErrorContext(logContext, "geolocation lookup failed", "err", err)
		writeAPIError(w, 502, "geolocation lookup failed")
		return
	}
	lookupInfo := info
	var beforeRules map[string]any
	if diagnostic {
		initialNames, namesErr := localizedNames(r.Context(), lookupInfo, lang, s.config.Geo.DefaultLang, s.config.Geo.FallbackLang)
		if namesErr != nil {
			writeAPIError(w, http.StatusBadGateway, "geolocation lookup failed")
			return
		}
		beforeRules = geoDisplayState(responseMap(lookupInfo, initialNames))
	}
	geo := geoExpression(r.Context(), lang, s.config.Geo.DefaultLang, s.config.Geo.FallbackLang)
	diagnostics := &ruleDiagnostics{}
	var trace *ruleDiagnostics
	if diagnostic {
		trace = diagnostics
	}
	info = applyRulesWithGeoTrace(info, source, target, s.config.RuleSet, geo, trace)
	names, err := localizedNames(r.Context(), info, lang, s.config.Geo.DefaultLang, s.config.Geo.FallbackLang)
	if err != nil {
		logContext := WithTarget(r.Context(), NewIPAddr(target, GeoIPResolve))
		logger.ErrorContext(logContext, "geolocation lookup failed", "err", err)
		writeAPIError(w, 502, "geolocation lookup failed")
		return
	}
	applyOverwriteRulesTrace(r.Context(), info, lookupInfo, source, target, lang, s.config.Geo.DefaultLang, s.config.Geo.FallbackLang, geo, s.config.RuleSet, &names, trace)
	response := responseMap(info, names)
	if diagnostic {
		response["cache_hit"] = hit
		response["client_ip"] = source.String()
		response["matched_rules"] = diagnostics.inConfigOrder(s.config.RuleSet)
		response["replace_state"] = map[string]any{"before": beforeRules, "after": geoDisplayState(response)}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		logger.ErrorContext(r.Context(), "write API response failed", "err", err)
	}
}
func (s *HTTPServer) lookup(parent context.Context, target, source netip.Addr) (upstream.IPInfo, bool, error) {
	info, hit := s.cache.Get(target)
	if !hit {
		timeout, err := s.config.Upstream.Timeout(nil)
		if err != nil {
			return info, false, err
		}
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		client := &http.Client{Timeout: timeout}
		var selected upstream.IPAPI
		for selected == nil {
			now := time.Now()
			var next time.Time
			for _, provider := range s.providers {
				ok, retryAt := provider.Limit(now)
				if ok {
					selected = provider
					break
				}
				if !retryAt.IsZero() && (next.IsZero() || retryAt.Before(next)) {
					next = retryAt
				}
			}
			if selected != nil {
				break
			}
			if next.IsZero() {
				return info, false, fmt.Errorf("all upstream providers are limited without a retry time")
			}
			wait := time.Until(next)
			if wait <= 0 {
				wait = time.Millisecond
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return info, false, ctx.Err()
			case <-timer.C:
			}
		}
		info.IP = &target
		if err := fetchUpstream(ctx, selected, client, &info); err != nil {
			return info, false, err
		}
		info.IP = &target
		s.cache.Set(target, info)
	}
	info = normalizeRegion(parent, info)
	return info, hit, nil
}

// normalizeRegion resolves subdivision names and codes against the
// country-specific region table before replacement rules are evaluated.
func normalizeRegion(ctx context.Context, info upstream.IPInfo) upstream.IPInfo {
	if info.ISOCode == "" {
		return info
	}
	upstreamRegion := strings.TrimSpace(info.Region)
	upstreamCode := strings.TrimSpace(info.RegionCode)
	row := geoRegionRow(ctx, string(info.ISOCode), upstreamCode)
	if row == nil {
		row = geoRegionRow(ctx, string(info.ISOCode), upstreamRegion)
	}
	if row != nil {
		if code := subdivisionCodeSuffix(row["region_code"]); code != "" {
			info.RegionCode = code
		} else {
			info.RegionCode = "XX"
		}
		if info.Region == "" {
			info.Region = row["en"]
		}
		return info
	}
	if upstreamRegion == "" {
		upstreamRegion = upstreamCode
	}
	info.Region = upstreamRegion
	info.RegionCode = "XX"
	return info
}

func isUpperSubdivisionCode(value string) bool {
	hasLetter := false
	for _, r := range value {
		if unicode.IsLetter(r) {
			hasLetter = true
			if !unicode.IsUpper(r) {
				return false
			}
		}
	}
	return hasLetter
}

// geoRegionRow resolves either a subdivision code (including a composite
// ISO-CODE) or an English subdivision name using the same rules as
// normalizeRegion. The returned row retains its composite region_code key.
func geoRegionRow(ctx context.Context, iso, region string) map[string]string {
	iso = strings.ToUpper(strings.TrimSpace(iso))
	region = strings.TrimSpace(region)
	if iso == "" || region == "" {
		return nil
	}
	table := "geo_region_" + iso
	if isUpperSubdivisionCode(region) {
		key := region
		if !strings.HasPrefix(strings.ToUpper(key), iso+"-") {
			key = iso + "-" + key
		}
		if row := geoRow(ctx, table, map[string]string{"region_code": key}); row != nil {
			return row
		}
		return nil
	}
	return geoRow(ctx, table, map[string]string{"en": region})
}

func subdivisionCodeSuffix(compositeCode string) string {
	_, code, found := strings.Cut(strings.TrimSpace(compositeCode), "-")
	if !found {
		return ""
	}
	return strings.TrimSpace(code)
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("2001:db8::/32"),
}

func isNonPublicIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() {
		return true
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// fetchUpstream carries request cancellation into the standard HTTP providers.
// IPAPI predates contexts, so preserve compatibility with existing adapters by
// wrapping the request transport and applying the context to outbound requests.
func fetchUpstream(ctx context.Context, api upstream.IPAPI, client *http.Client, info *upstream.IPInfo) error {
	if client == nil {
		client = http.DefaultClient
	}
	copyClient := *client
	transport := copyClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copyClient.Transport = contextRoundTripper{ctx: ctx, base: transport}
	return api.Fetch(&copyClient, info)
}

type contextRoundTripper struct {
	ctx  context.Context
	base http.RoundTripper
}

func (t contextRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(request.WithContext(t.ctx))
}
func applyRules(info upstream.IPInfo, source, target netip.Addr, rules *ParsedRules) upstream.IPInfo {
	return applyRulesWithGeo(info, source, target, rules, geoExpression(context.Background(), "en", "en", "en"))
}

func applyRulesWithResolver(info upstream.IPInfo, source, target netip.Addr, rules *ParsedRules, resolve GeoResolver) upstream.IPInfo {
	return applyRulesWithResolverAndGeo(info, source, target, rules, resolve, geoExpression(context.Background(), "en", "en", "en"))
}

func applyRulesWithGeo(info upstream.IPInfo, source, target netip.Addr, rules *ParsedRules, geo GeoExpr) upstream.IPInfo {
	return applyRulesWithResolverAndGeo(info, source, target, rules, GeoIPResolve, geo)
}

type ruleDiagnostics struct {
	MatchedRules []string
	seen         map[string]bool
}

func (trace *ruleDiagnostics) matched(name string) {
	if trace == nil {
		return
	}
	if trace.seen == nil {
		trace.seen = make(map[string]bool)
	}
	if !trace.seen[name] {
		trace.seen[name] = true
		trace.MatchedRules = append(trace.MatchedRules, name)
	}
}

func (trace *ruleDiagnostics) inConfigOrder(rules *ParsedRules) []string {
	if trace == nil || rules == nil {
		return []string{}
	}
	ordered := make([]string, 0, len(trace.MatchedRules))
	for i := range rules.Rules {
		name := rules.Rules[i].Name
		if trace.seen[name] {
			ordered = append(ordered, name)
		}
	}
	return ordered
}

func applyRulesWithGeoTrace(info upstream.IPInfo, source, target netip.Addr, rules *ParsedRules, geo GeoExpr, trace *ruleDiagnostics) upstream.IPInfo {
	return applyRulesWithResolverAndGeoTrace(info, source, target, rules, GeoIPResolve, geo, trace)
}

func applyRulesWithResolverAndGeo(info upstream.IPInfo, source, target netip.Addr, rules *ParsedRules, resolve GeoResolver, geo GeoExpr) upstream.IPInfo {
	return applyRulesWithResolverAndGeoTrace(info, source, target, rules, resolve, geo, nil)
}

func applyRulesWithResolverAndGeoTrace(info upstream.IPInfo, source, target netip.Addr, rules *ParsedRules, resolve GeoResolver, geo GeoExpr, trace *ruleDiagnostics) upstream.IPInfo {
	if rules == nil {
		return info
	}
	bits := rules.NewBitmap()
	src := NewIPAddr(source, resolve)
	dst := NewIPAddr(target, resolve)
	dst.regionCode = info.RegionCode
	dst.region = info.Region
	dst.city = info.City
	if err := rules.PreMatch(bits, src); err != nil {
		logger.Warn("geo rules pre-match failed", "err", err)
	}
	if err := rules.PostMatch(bits, src, dst, func(rule *ParsedRule) error {
		trace.matched(rule.Name)
		logger.Debug("geo replacement rule matched", "rule", rule.Name, "pre_match", rule.PreMatch, "post_match", rule.PostMatch)
		for _, action := range rule.Actions {
			if action.Type != ACTION_REPLACE {
				continue
			}
			for key, value := range action.Value {
				resolved, err := evaluateRuleValue(value, RuleEnv{Src: src, Dst: dst, Geo: geo})
				if err != nil {
					logger.Warn("geo replacement value evaluation failed", "rule", rule.Name, "field", key, "err", err)
					continue
				}
				replaceIPField(&info, string(key), resolved)
			}
		}
		return nil
	}); err != nil {
		logger.Warn("geo rules post-match failed", "err", err)
	}
	return info
}

type geoLookupCodes struct {
	country string
	region  string
	city    string
}

func (codes *geoLookupCodes) clear(level LocationMetaKey) {
	if codes == nil {
		return
	}
	switch level {
	case LOCATION_META_COUNTRY:
		codes.country = ""
	case LOCATION_META_REGION:
		codes.region = ""
	case LOCATION_META_CITY:
		codes.city = ""
	}
}

func geoExpression(ctx context.Context, lang, defaultLang, fallbackLang string) GeoExpr {
	codes := &geoLookupCodes{}
	return GeoExpr{
		lookupCodes: codes,
		Country: func(iso string) string {
			iso = strings.ToUpper(strings.TrimSpace(iso))
			row := geoRow(ctx, "geo_countries", map[string]string{"isocode": iso})
			label := rowNameFallback(row, lang, defaultLang, fallbackLang)
			if label != "" && row != nil {
				codes.country = iso
			}
			return label
		},
		Region: func(iso, regionCode string) string {
			iso = strings.ToUpper(strings.TrimSpace(iso))
			regionCode = strings.TrimSpace(regionCode)
			if iso == "" || regionCode == "" {
				return ""
			}
			row := geoRegionRow(ctx, iso, regionCode)
			label := rowNameFallback(row, lang, defaultLang, fallbackLang)
			if label != "" && row != nil {
				codes.region = subdivisionCodeSuffix(row["region_code"])
			}
			return label
		},
		City: func(iso, regionCode, englishName string) string {
			row := geoCityRow(ctx, iso, regionCode, "en", englishName)
			label := rowNameFallback(row, lang, defaultLang, fallbackLang)
			if label != "" && row != nil {
				codes.city = strings.TrimSpace(row["en"])
			}
			return label
		},
	}
}

// geoCityRow tries the region-derived city table first, then searches the
// country's city tables. City rows are identified by a name column, not an ID.
func geoCityRow(ctx context.Context, iso, regionCode, nameColumn, name string) map[string]string {
	iso = strings.ToUpper(strings.TrimSpace(iso))
	regionCode = strings.TrimSpace(regionCode)
	nameColumn = strings.TrimSpace(nameColumn)
	name = strings.TrimSpace(name)
	if iso == "" || nameColumn == "" || name == "" {
		return nil
	}
	filters := map[string]string{nameColumn: name}
	if regionCode != "" {
		if row := geoRegionRow(ctx, iso, regionCode); row != nil {
			if suffix := subdivisionCodeSuffix(row["region_code"]); suffix != "" {
				if city := geoRow(ctx, "geo_city_"+iso+"_"+suffix, filters); city != nil {
					return city
				}
			}
		} else if isUpperSubdivisionCode(regionCode) {
			suffix := strings.TrimPrefix(strings.ToUpper(regionCode), iso+"-")
			if city := geoRow(ctx, "geo_city_"+iso+"_"+suffix, filters); city != nil {
				return city
			}
		}
	}
	for _, table := range geoTables(ctx, "geo_city_"+iso+"_") {
		if city := geoRow(ctx, table, filters); city != nil {
			return city
		}
	}
	return nil
}

// evaluateRuleValue treats strings prefixed with $ as expressions over the
// same src/dst environment used by rule matching. Other strings remain
// literal configuration values.
func evaluateRuleValue(value any, env RuleEnv) (any, error) {
	text, ok := value.(string)
	if !ok || !strings.HasPrefix(text, "$") {
		return value, nil
	}
	program, err := expr.Compile(strings.TrimSpace(text[1:]), expr.Env(RuleEnv{}), expr.AsAny())
	if err != nil {
		return nil, err
	}
	return expr.Run(program, env)
}

func replaceIPField(info *upstream.IPInfo, name string, value any) {
	name = strings.ToLower(strings.ReplaceAll(name, "_", ""))
	text := fmt.Sprint(value)
	switch name {
	case "isocode":
		info.ISOCode = upstream.ISOCode(strings.ToUpper(text))
	case "regioncode":
		info.RegionCode = text
	case "city":
		info.City = text
	case "asn":
		if n, err := strconv.ParseUint(text, 10, 32); err == nil {
			info.ASN = uint32(n)
		}
	case "isp":
		info.ISP = text
	case "org", "organization":
		info.ORG = text
	case "lat", "latitude":
		if n, err := strconv.ParseFloat(text, 64); err == nil {
			info.Lat = n
		}
	case "lon", "longitude":
		if n, err := strconv.ParseFloat(text, 64); err == nil {
			info.Lon = n
		}
	case "timezone":
		if loc, err := time.LoadLocation(text); err == nil {
			info.Timezone = loc
		}
	}
}

type localizedIPNames struct {
	country     string
	countryCode string
	region      string
	regionCode  string
	city        string
	cityCode    string
}

func requestLanguage(r *http.Request, defaultLang, fallbackLang string) string {
	if requested, exists := r.URL.Query()["lang"]; exists {
		for _, value := range requested {
			if lang := normalizeLanguage(value); lang != "" {
				return lang
			}
		}
	}
	type preference struct {
		lang    string
		quality float64
	}
	var prefs []preference
	for _, item := range strings.Split(r.Header.Get("Accept-Language"), ",") {
		parts := strings.Split(strings.TrimSpace(item), ";")
		lang := normalizeLanguage(parts[0])
		if lang == "" {
			continue
		}
		quality := 1.0
		if len(parts) > 1 {
			for _, param := range parts[1:] {
				key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
				if ok && strings.EqualFold(key, "q") {
					parsed, err := strconv.ParseFloat(value, 64)
					if err != nil || parsed < 0 || parsed > 1 {
						quality = 0
					} else {
						quality = parsed
					}
				}
			}
		}
		if quality > 0 {
			prefs = append(prefs, preference{lang, quality})
		}
	}
	sort.SliceStable(prefs, func(i, j int) bool { return prefs[i].quality > prefs[j].quality })
	for _, pref := range prefs {
		if pref.lang != "" {
			return pref.lang
		}
	}
	if lang := normalizeLanguage(defaultLang); lang != "" {
		return lang
	}
	if lang := normalizeLanguage(fallbackLang); lang != "" {
		return lang
	}
	return "en"
}

func normalizeLanguage(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || value == "*" {
		return ""
	}
	if index := strings.IndexAny(value, "-_"); index >= 0 {
		value = value[:index]
	}
	if HasLanguage(Language(value)) {
		return value
	}
	return ""
}

func localizedNames(ctx context.Context, info upstream.IPInfo, lang, defaultLang, fallbackLang string) (localizedIPNames, error) {
	countryFilters := map[string]string{"isocode": string(info.ISOCode)}
	regionTable := "geo_region_" + string(info.ISOCode)
	cityTable := "geo_city_" + string(info.ISOCode) + "_" + info.RegionCode
	var cityRow map[string]string
	if info.City != "" && info.RegionCode != "" && info.ISOCode != "" {
		cityRow = geoRow(ctx, cityTable, map[string]string{"en": info.City})
	}
	names := localizedIPNames{
		country: geoNameFallback(ctx, "geo_countries", countryFilters, lang, defaultLang, fallbackLang),
	}
	if names.country == "" {
		names.country = string(info.ISOCode)
	}
	if info.RegionCode != "" {
		// Region rows use the same composite identity emitted by geo_region_XX:
		// country ISO code plus subdivision code (for example, CN-ZJ).
		regionKey := string(info.ISOCode) + "-" + info.RegionCode
		names.region = geoNameFallback(ctx, regionTable, map[string]string{"region_code": regionKey}, lang, defaultLang, fallbackLang)
		if names.region == "" {
			names.region = info.Region
			if names.region == "" {
				names.region = info.RegionCode
			}
		}
	} else {
		names.region = info.Region
	}
	if info.City != "" {
		if cityRow != nil {
			names.city = rowNameFallback(cityRow, lang, defaultLang, fallbackLang)
			names.cityCode = cityRow["en"]
		}
		if names.city == "" {
			names.city = info.City
		}
		if names.cityCode == "" {
			names.cityCode = "XX"
		}
	}
	return names, nil
}

func geoNameFallback(ctx context.Context, table string, filters map[string]string, langs ...string) string {
	seen := map[string]bool{}
	for _, lang := range langs {
		lang = normalizeLanguage(lang)
		if lang == "" || seen[lang] {
			continue
		}
		seen[lang] = true
		if name := geoName(ctx, table, lang, filters); name != "" {
			return name
		}
	}
	return ""
}

func rowNameFallback(row map[string]string, langs ...string) string {
	for _, lang := range langs {
		if lang = normalizeLanguage(lang); lang != "" && row[lang] != "" {
			return row[lang]
		}
	}
	return ""
}

func applyOverwriteRules(ctx context.Context, info, lookupInfo upstream.IPInfo, source, target netip.Addr, lang, defaultLang, fallbackLang string, geo GeoExpr, rules *ParsedRules, names *localizedIPNames) {
	applyOverwriteRulesTrace(ctx, info, lookupInfo, source, target, lang, defaultLang, fallbackLang, geo, rules, names, nil)
}

func applyOverwriteRulesTrace(ctx context.Context, info, lookupInfo upstream.IPInfo, source, target netip.Addr, lang, defaultLang, fallbackLang string, geo GeoExpr, rules *ParsedRules, names *localizedIPNames, trace *ruleDiagnostics) {
	applyOverwriteRulesWithResolverTrace(ctx, info, lookupInfo, source, target, lang, defaultLang, fallbackLang, geo, rules, names, GeoIPResolve, trace)
}

func applyOverwriteRulesWithResolver(ctx context.Context, info, lookupInfo upstream.IPInfo, source, target netip.Addr, lang, defaultLang, fallbackLang string, geo GeoExpr, rules *ParsedRules, names *localizedIPNames, resolve GeoResolver) {
	applyOverwriteRulesWithResolverTrace(ctx, info, lookupInfo, source, target, lang, defaultLang, fallbackLang, geo, rules, names, resolve, nil)
}

func applyOverwriteRulesWithResolverTrace(ctx context.Context, info, lookupInfo upstream.IPInfo, source, target netip.Addr, lang, defaultLang, fallbackLang string, geo GeoExpr, rules *ParsedRules, names *localizedIPNames, resolve GeoResolver, trace *ruleDiagnostics) {
	if rules == nil || names == nil {
		return
	}
	bits := rules.NewBitmap()
	src := NewIPAddr(source, GeoIPResolve)
	dst := NewIPAddr(target, resolve)
	dst.regionCode = lookupInfo.RegionCode
	dst.region = lookupInfo.Region
	dst.city = lookupInfo.City
	// If a provider's subdivision code could not be normalized, keep geo.region
	// useful when a rule passes dst.RegionCode(): retry the original upstream
	// region name against that same country's region table. A successful lookup
	// records the row's subdivision code for the response as well as its label.
	ruleGeo := geo
	if geo.Region != nil && strings.TrimSpace(lookupInfo.Region) != "" {
		lookupRegion := geo.Region
		upstreamRegion := lookupInfo.Region
		ruleGeo.Region = func(iso, region string) string {
			if label := lookupRegion(iso, region); label != "" {
				return label
			}
			return lookupRegion(iso, upstreamRegion)
		}
	}
	if err := rules.PreMatch(bits, src); err != nil {
		logger.Warn("geo rules pre-match failed", "err", err)
	}
	if err := rules.PostMatch(bits, src, dst, func(rule *ParsedRule) error {
		trace.matched(rule.Name)
		logger.Debug("geo overwrite rule matched", "rule", rule.Name, "pre_match", rule.PreMatch, "post_match", rule.PostMatch)
		for _, action := range rule.Actions {
			if action.Type != ACTION_OVERWRITE {
				continue
			}
			for key, raw := range action.Value {
				label := ""
				if expression, ok := raw.(string); ok && strings.HasPrefix(expression, "$") {
					level := LocationMetaKey(key)
					geo.lookupCodes.clear(level)
					labelValue, evalErr := evaluateRuleValue(expression, RuleEnv{Src: src, Dst: dst, Geo: ruleGeo})
					if evalErr != nil {
						logger.WarnContext(ctx, "geo overwrite value evaluation failed", "rule", rule.Name, "field", key, "err", evalErr)
						continue
					}
					label = fmt.Sprint(labelValue)
					if label != "" && geo.lookupCodes != nil {
						switch level {
						case LOCATION_META_COUNTRY:
							if geo.lookupCodes.country != "" {
								names.countryCode = geo.lookupCodes.country
							}
						case LOCATION_META_REGION:
							if geo.lookupCodes.region != "" {
								names.regionCode = geo.lookupCodes.region
							}
						case LOCATION_META_CITY:
							if geo.lookupCodes.city != "" {
								names.cityCode = geo.lookupCodes.city
							}
						}
					}
				} else {
					row, ok := stringValueMap(raw)
					if !ok || !overwriteIdentityMatches(key, row, info) {
						continue
					}
					for _, candidate := range []string{lang, defaultLang, fallbackLang} {
						if label = row[normalizeLanguage(candidate)]; label != "" {
							break
						}
					}
				}
				if label == "" {
					continue
				}
				switch LocationMetaKey(key) {
				case LOCATION_META_COUNTRY:
					names.country = label
				case LOCATION_META_REGION:
					names.region = label
				case LOCATION_META_CITY:
					names.city = label
					names.cityCode = geoCityCode(ctx, lookupInfo, label, lang, defaultLang, fallbackLang)
				}
			}
		}
		return nil
	}); err != nil {
		logger.Warn("geo rules post-match failed", "err", err)
	}
}

func geoCityCode(ctx context.Context, info upstream.IPInfo, label string, langs ...string) string {
	seen := make(map[string]bool, len(langs)+1)
	for _, candidate := range append(langs, "en") {
		column := normalizeLanguage(candidate)
		if column == "" || seen[column] {
			continue
		}
		seen[column] = true
		if row := geoCityRow(ctx, string(info.ISOCode), info.RegionCode, column, label); row != nil && row["en"] != "" {
			return row["en"]
		}
	}
	return "XX"
}

func stringValueMap(value any) (map[string]string, bool) {
	switch row := value.(type) {
	case map[string]string:
		return row, true
	case map[string]any:
		result := make(map[string]string, len(row))
		for key, value := range row {
			text, ok := value.(string)
			if !ok {
				return nil, false
			}
			result[key] = text
		}
		return result, true
	default:
		return nil, false
	}
}
func overwriteIdentityMatches(key Key, row map[string]string, info upstream.IPInfo) bool {
	if row["isocode"] == "" || !strings.EqualFold(row["isocode"], string(info.ISOCode)) {
		return false
	}
	if key != Key(LOCATION_META_COUNTRY) {
		if row["region_code"] == "" || !strings.EqualFold(row["region_code"], info.RegionCode) {
			return false
		}
	}
	if key == Key(LOCATION_META_CITY) {
		if row["city"] == "" || !strings.EqualFold(row["city"], info.City) {
			return false
		}
	}
	return true
}

func responseMap(info upstream.IPInfo, names localizedIPNames) map[string]any {
	region := names.region
	if region == "" {
		region = info.Region
	}
	regionCode := names.regionCode
	if regionCode == "" {
		regionCode = info.RegionCode
	}
	if regionCode == "" {
		regionCode = "XX"
	}
	response := map[string]any{"status": true, "code": 0, "region": region, "region_code": regionCode}
	countryCode := names.countryCode
	if countryCode == "" {
		countryCode = string(info.ISOCode)
	}
	if countryCode != "" {
		response["isocode"] = countryCode
	}
	if names.country != "" {
		response["country"] = names.country
	}
	if names.city != "" {
		response["city"] = names.city
	} else if info.City != "" {
		response["city"] = info.City
	}
	if names.cityCode != "" {
		response["city_code"] = names.cityCode
	} else if info.City != "" {
		response["city_code"] = info.City
	}
	if info.Lat != 0 {
		response["lat"] = info.Lat
	}
	if info.Lon != 0 {
		response["lon"] = info.Lon
	}
	if info.ISP != "" {
		response["isp"] = info.ISP
	}
	if info.ORG != "" {
		response["org"] = info.ORG
	}
	if info.Timezone != nil {
		response["timezone"] = info.Timezone.String()
	}
	if info.ASN != 0 {
		response["as"] = fmt.Sprintf("AS%d", info.ASN)
	}
	if info.IP != nil {
		response["query"] = info.IP.String()
	}
	return response
}

func geoDisplayState(response map[string]any) map[string]any {
	state := make(map[string]any)
	for _, key := range []string{"isocode", "country", "region", "region_code", "city", "city_code"} {
		if value, ok := response[key]; ok {
			state[key] = value
		}
	}
	return state
}
func writeAPIError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if status < 100 || status > 599 {
		status = http.StatusInternalServerError
	}
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]any{"status": false, "code": status, "error": message}); err != nil {
		logger.Error("write API error response failed", "err", err)
	}
}
