package upstream

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v4"
)

// Definition describes one configurable upstream provider. Limit keys are
// rolling-window durations and values are request counts.
type Definition struct {
	URL           string                `yaml:"url" json:"url"`
	Limit         map[time.Duration]int `yaml:"limits" json:"limits"`
	ResultMapping map[string]string     `yaml:"result-mapping" json:"result-mapping"`
	Headers       map[string]string     `yaml:"headers" json:"headers"`
}

// UnmarshalYAML accepts duration strings (for example, 1m) as YAML limit keys.
func (d *Definition) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Kind != yaml.MappingNode {
		return fmt.Errorf("provider definition must be a mapping")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		if key.Kind != yaml.ScalarNode {
			return fmt.Errorf("provider definition keys must be strings")
		}
		switch key.Value {
		case "url", "limits", "result-mapping", "headers":
		default:
			return fmt.Errorf("unknown provider configuration key %q", key.Value)
		}
	}
	var wire struct {
		URL           string            `yaml:"url"`
		Limits        map[string]int    `yaml:"limits"`
		ResultMapping map[string]string `yaml:"result-mapping"`
		Headers       map[string]string `yaml:"headers"`
	}
	if err := node.Decode(&wire); err != nil {
		return err
	}
	limits := make(map[time.Duration]int, len(wire.Limits))
	for text, count := range wire.Limits {
		duration, err := time.ParseDuration(text)
		if err != nil {
			return fmt.Errorf("invalid rate-limit duration %q: %w", text, err)
		}
		limits[duration] = count
	}
	d.URL, d.Limit, d.ResultMapping, d.Headers = wire.URL, limits, wire.ResultMapping, wire.Headers
	return nil
}

type rollingLimit struct {
	window time.Duration
	count  int
}

var defaultUserAgent = fmt.Sprintf(
	"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%d.0.0.0 Safari/537.36",
	96+rand.IntN(45),
)

// Provider implements IPAPI using a URL template and response field mapping.
// Construct it with NewProvider, then pass the definition to Init.
type GenericProvider struct {
	mu       sync.Mutex
	name     string
	url      string
	limits   []rollingLimit
	requests []time.Time
	mapping  map[string]string
	headers  map[string]string
}

// ResponseError preserves bounded upstream response metadata and body for
// diagnostic logging. Callers should only log Body at debug level.
type ResponseError struct {
	Provider    string
	StatusCode  int
	Status      string
	ContentType string
	Body        string
	Err         error
}

func (e *ResponseError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: decode response: %v", e.Provider, e.Err)
	}
	return fmt.Sprintf("%s: unexpected HTTP status %s", e.Provider, e.Status)
}

func (e *ResponseError) Unwrap() error { return e.Err }

var _ IPAPI = (*GenericProvider)(nil)

// NewProvider returns a generic provider with the supplied configuration name.
func NewProvider(name string) *GenericProvider { return &GenericProvider{name: name} }

func (p *GenericProvider) Register() Register {
	definition := Definition{}
	return Register{Name: p.name, Config: &definition}
}

func (p *GenericProvider) Init(raw any) error {
	var definition Definition
	switch value := raw.(type) {
	case nil:
	case Definition:
		definition = value
	case *Definition:
		if value != nil {
			definition = *value
		}
	default:
		return fmt.Errorf("%s: unsupported config type %T", p.providerName(), raw)
	}
	if strings.TrimSpace(definition.URL) == "" {
		return fmt.Errorf("%s: url is required", p.providerName())
	}
	if !strings.Contains(definition.URL, "{addr}") {
		return fmt.Errorf("%s: url template must contain {addr}", p.providerName())
	}
	templateURL := strings.ReplaceAll(definition.URL, "{addr}", "192.0.2.1")
	parsed, err := url.Parse(templateURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("%s: invalid url template %q", p.providerName(), definition.URL)
	}
	limits := make([]rollingLimit, 0, len(definition.Limit))
	for duration, count := range definition.Limit {
		if duration <= 0 || count <= 0 {
			return fmt.Errorf("%s: invalid rate limit %s: duration and count must be positive", p.providerName(), duration)
		}
		limits = append(limits, rollingLimit{window: duration, count: count})
	}
	// Shortest first makes Limit deterministic and allows pruning by the
	// longest configured window.
	sortLimits(limits)
	mapping := make(map[string]string, len(definition.ResultMapping))
	for source, target := range definition.ResultMapping {
		if strings.TrimSpace(source) == "" {
			return fmt.Errorf("%s: empty result-mapping source", p.providerName())
		}
		if strings.EqualFold(source, "ip") {
			continue
		}
		if !validIPInfoField(target) {
			return fmt.Errorf("%s: unknown IPInfo result-mapping target %q for source %q", p.providerName(), target, source)
		}
		mapping[normalizeName(source)] = target
	}
	p.mu.Lock()
	headers := make(map[string]string, len(definition.Headers))
	for name, value := range definition.Headers {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%s: empty HTTP header name", p.providerName())
		}
		if strings.ContainsAny(name, "\r\n") || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("%s: invalid HTTP header %q", p.providerName(), name)
		}
		headers[http.CanonicalHeaderKey(name)] = value
	}
	p.url, p.limits, p.mapping, p.headers, p.requests = definition.URL, limits, mapping, headers, nil
	p.mu.Unlock()
	return nil
}

func (p *GenericProvider) providerName() string {
	if p.name == "" {
		return "upstream"
	}
	return p.name
}

func (p *GenericProvider) Limit(now time.Time) (bool, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.limits) == 0 {
		return true, time.Time{}
	}
	longest := p.limits[len(p.limits)-1].window
	cutoff := now.Add(-longest)
	kept := p.requests[:0]
	for _, request := range p.requests {
		if request.After(cutoff) {
			kept = append(kept, request)
		}
	}
	p.requests = kept
	var next time.Time
	for _, limit := range p.limits {
		cut := now.Add(-limit.window)
		count := 0
		for _, request := range p.requests {
			if request.After(cut) {
				count++
			}
		}
		if count >= limit.count {
			seen := 0
			for _, request := range p.requests {
				if request.After(cut) {
					seen++
					if seen == count-limit.count+1 {
						retry := request.Add(limit.window)
						if next.IsZero() || retry.After(next) {
							next = retry
						}
						break
					}
				}
			}
		}
	}
	if !next.IsZero() {
		return false, next
	}
	p.requests = append(p.requests, now)
	return true, time.Time{}
}

func (p *GenericProvider) Fetch(client *http.Client, info *IPInfo) error {
	if info == nil {
		return errors.New("nil IPInfo")
	}
	if info.IP == nil {
		return errors.New("nil IPInfo.IP")
	}
	if client == nil {
		client = http.DefaultClient
	}
	p.mu.Lock()
	template, mapping, headers := p.url, cloneMapping(p.mapping), cloneMapping(p.headers)
	p.mu.Unlock()
	if template == "" {
		return fmt.Errorf("%s: provider is not initialized", p.providerName())
	}
	requestURL := strings.ReplaceAll(template, "{addr}", url.PathEscape(info.IP.String()))
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return fmt.Errorf("%s: create request: %w", p.providerName(), err)
	}
	parsedURL, _ := url.Parse(requestURL) // URL was validated during Init.
	defaults := map[string]string{
		"Origin":  parsedURL.Scheme + "://" + parsedURL.Host,
		"Referer": parsedURL.Scheme + "://" + parsedURL.Host + "/",
	}
	for name, value := range defaults {
		request.Header.Set(name, value)
	}
	request.Header.Set("User-Agent", defaultUserAgent)
	for name, value := range headers {
		if strings.EqualFold(name, "Host") {
			request.Host = value
			continue
		}
		request.Header.Set(name, value)
	}
	resp, err := client.Do(request)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%s: read response: %w", p.providerName(), err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return &ResponseError{Provider: p.providerName(), StatusCode: resp.StatusCode, Status: resp.Status, ContentType: resp.Header.Get("Content-Type"), Body: string(body)}
	}
	values, err := decodeResponse(resp.Header.Get("Content-Type"), body)
	if err != nil {
		return &ResponseError{Provider: p.providerName(), StatusCode: resp.StatusCode, Status: resp.Status, ContentType: resp.Header.Get("Content-Type"), Body: string(body), Err: err}
	}
	return applyMappedValues(info, values, mapping)
}

func decodeResponse(contentType string, body []byte) (map[string]any, error) {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, fmt.Errorf("invalid Content-Type %q: %w", contentType, err)
	}
	mediaType = strings.ToLower(mediaType)
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		var values map[string]any
		if err := json.Unmarshal(body, &values); err != nil {
			return nil, err
		}
		if values == nil {
			return nil, errors.New("expected a JSON object")
		}
		return values, nil
	case mediaType == "application/xml" || mediaType == "text/xml" || strings.HasSuffix(mediaType, "+xml"):
		var root xmlNode
		if err := xml.Unmarshal(body, &root); err != nil {
			return nil, err
		}
		values := make(map[string]any)
		flattenXML(root, values)
		return values, nil
	default:
		return nil, fmt.Errorf("unsupported Content-Type %q (expected JSON or XML)", contentType)
	}
}

type xmlNode struct {
	XMLName  xml.Name
	Text     string    `xml:",chardata"`
	Children []xmlNode `xml:",any"`
}

func flattenXML(node xmlNode, values map[string]any) {
	if len(node.Children) == 0 {
		values[node.XMLName.Local] = strings.TrimSpace(node.Text)
		return
	}
	for _, child := range node.Children {
		flattenXML(child, values)
	}
}

func applyMappedValues(info *IPInfo, values map[string]any, explicit map[string]string) error {
	fields := reflect.ValueOf(info).Elem()
	typeOfInfo := fields.Type()
	for index := 0; index < fields.NumField(); index++ {
		fieldType := typeOfInfo.Field(index)
		if fieldType.Name == "IP" {
			continue
		}
		targetName := normalizeName(fieldType.Name)
		var value any
		var found bool
		for name, candidate := range values {
			if strings.EqualFold(name, "ip") {
				continue
			}
			configuredTarget, mapped := explicit[normalizeName(name)]
			if mapped && strings.EqualFold(configuredTarget, fieldType.Name) || !mapped && normalizeName(name) == targetName {
				value, found = candidate, true
				break
			}
		}
		if !found || value == nil {
			continue
		}
		converted, err := convertValue(value, fieldType.Type)
		if err != nil {
			return fmt.Errorf("field %s: %w", fieldType.Name, err)
		}
		fields.Field(index).Set(converted)
	}
	return nil
}

func convertValue(value any, target reflect.Type) (reflect.Value, error) {
	if target == reflect.TypeOf(ISOCode("")) {
		text, err := valueString(value)
		if err != nil {
			return reflect.Value{}, err
		}
		return reflect.ValueOf(ISOCode(strings.ToUpper(text))), nil
	}
	if target == reflect.TypeOf((*time.Location)(nil)) {
		text, err := valueString(value)
		if err != nil {
			return reflect.Value{}, err
		}
		location, err := time.LoadLocation(text)
		if err != nil {
			return reflect.Value{}, fmt.Errorf("invalid timezone %q: %w", text, err)
		}
		return reflect.ValueOf(location), nil
	}
	switch target.Kind() {
	case reflect.String:
		text, err := valueString(value)
		if err != nil {
			return reflect.Value{}, err
		}
		return reflect.ValueOf(text).Convert(target), nil
	case reflect.Uint32:
		number, err := valueUint(value, target.Bits())
		if err != nil {
			return reflect.Value{}, err
		}
		result := reflect.New(target).Elem()
		result.SetUint(number)
		return result, nil
	case reflect.Float32, reflect.Float64:
		number, err := valueFloat(value, target.Bits())
		if err != nil {
			return reflect.Value{}, err
		}
		result := reflect.New(target).Elem()
		result.SetFloat(number)
		return result, nil
	default:
		return reflect.Value{}, fmt.Errorf("unsupported IPInfo field type %s", target)
	}
}
func valueString(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case json.Number:
		return string(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case bool:
		return strconv.FormatBool(v), nil
	default:
		return "", fmt.Errorf("expected string-compatible value, got %T", value)
	}
}
func valueFloat(value any, bits int) (float64, error) {
	switch v := value.(type) {
	case float64:
		return v, nil
	case json.Number:
		return strconv.ParseFloat(string(v), bits)
	case string:
		return strconv.ParseFloat(strings.TrimSpace(v), bits)
	default:
		return 0, fmt.Errorf("expected number, got %T", value)
	}
}
func valueUint(value any, bits int) (uint64, error) {
	text, err := valueString(value)
	if err != nil {
		if f, ok := value.(float64); ok {
			if f < 0 || f != float64(uint64(f)) {
				return 0, errors.New("expected unsigned integer")
			}
			return uint64(f), nil
		}
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(text), 10, bits)
}
func normalizeName(value string) string {
	value = strings.ToLower(value)
	value = strings.ReplaceAll(value, "_", "")
	value = strings.ReplaceAll(value, "-", "")
	return value
}
func validIPInfoField(name string) bool {
	t := reflect.TypeOf(IPInfo{})
	for i := 1; i < t.NumField(); i++ {
		if strings.EqualFold(t.Field(i).Name, name) {
			return true
		}
	}
	return false
}
func cloneMapping(input map[string]string) map[string]string {
	result := make(map[string]string, len(input))
	for k, v := range input {
		result[k] = v
	}
	return result
}
func sortLimits(limits []rollingLimit) {
	for i := 1; i < len(limits); i++ {
		for j := i; j > 0 && limits[j].window < limits[j-1].window; j-- {
			limits[j], limits[j-1] = limits[j-1], limits[j]
		}
	}
}
