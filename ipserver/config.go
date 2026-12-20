package ipserver

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"time"

	"git.lovemilk.top/lovemilk/ip-server/ipserver/upstream"
	"github.com/creasty/defaults"
	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
	"go.yaml.in/yaml/v4"
)

type Key string
type LocationMetaKey string

const (
	LOCATION_META_COUNTRY LocationMetaKey = "country"
	LOCATION_META_REGION  LocationMetaKey = "region"
	LOCATION_META_CITY    LocationMetaKey = "city"
)

// Language is a column name of the geo tables.
type Language string

var Languages = map[Language]bool{
	"aa": true,
	"am": true,
	"ar": true,
	"az": true,
	"be": true,
	"bg": true,
	"bn": true,
	"bs": true,
	"ca": true,
	"cs": true,
	"da": true,
	"de": true,
	"dv": true,
	"dz": true,
	"el": true,
	"en": true,
	"es": true,
	"et": true,
	"fa": true,
	"fi": true,
	"fo": true,
	"fr": true,
	"he": true,
	"hr": true,
	"ht": true,
	"hu": true,
	"hy": true,
	"id": true,
	"is": true,
	"it": true,
	"ja": true,
	"ka": true,
	"kk": true,
	"kl": true,
	"km": true,
	"ko": true,
	"ky": true,
	"la": true,
	"lb": true,
	"lt": true,
	"lv": true,
	"mh": true,
	"mk": true,
	"mn": true,
	"ms": true,
	"mt": true,
	"my": true,
	"ne": true,
	"nl": true,
	"no": true,
	"ny": true,
	"pl": true,
	"pt": true,
	"ro": true,
	"ru": true,
	"rw": true,
	"si": true,
	"sk": true,
	"sl": true,
	"sm": true,
	"so": true,
	"sq": true,
	"sr": true,
	"sv": true,
	"sw": true,
	"tg": true,
	"th": true,
	"tk": true,
	"tl": true,
	"to": true,
	"tr": true,
	"uk": true,
	"ur": true,
	"uz": true,
	"vi": true,
	"zh": true,
	"zu": true,
}

// HasLanguage reports whether code is one of the language columns exposed by the
// geo tables.
func HasLanguage(code Language) bool {
	return Languages[code]
}

type ActionType string

const (
	// use `value` to replace IPInfo attrs
	ACTION_REPLACE ActionType = "replace"
	// use `value` as i18n names
	ACTION_OVERWRITE ActionType = "overwrite"
)

type Action struct {
	Type  ActionType  `yaml:"type"`
	Value map[Key]any `yaml:"value"`
}

type ActionOverwrite struct {
	Type ActionType `yaml:"type"`
	// Value maps a location meta field (country/region/city) to a full or
	// partial row of the matching geo table, keyed by column name, or to a
	// `$`-prefixed expression that resolves to the localized label:
	//
	//	country:
	//	  isocode: CN
	//	  zh: 中国
	//	  en: China
	Value map[LocationMetaKey]any `yaml:"value"`
}

type Rule struct {
	Name      string    `yaml:"name"`       // desc only
	PreMatch  string    `yaml:"pre-match"`  // expr expression *before ipinfo data (*before means not got the ip data, in real impl is the same time, while waiting the IP API response)
	PostMatch string    `yaml:"post-match"` // expr expression after ipinfo data
	Action    yaml.Node `yaml:"actions"`    // Action | []Action
	Actions   []Action  `yaml:"-"`          // parsed from Action by ParseActions
}

// ParseError is a single config problem bound to the yaml node it was found at.
type ParseError struct {
	Path   string // dotted path of the node, e.g. geo.rules[0].actions[1]
	Line   int    // 1-based line in the yaml source, 0 when unknown
	Column int    // 1-based column in the yaml source, 0 when unknown
	Err    error
}

func (err *ParseError) Error() string {
	path := err.Path
	if path == "" {
		path = "<root>"
	}

	switch {
	case err.Line <= 0:
		return fmt.Sprintf("%s: %v", path, err.Err)
	case err.Column <= 0:
		return fmt.Sprintf("%s:%d: %v", path, err.Line, err.Err)
	default:
		return fmt.Sprintf("%s:%d:%d: %v", path, err.Line, err.Column, err.Err)
	}
}

func (err *ParseError) Unwrap() error { return err.Err }

// ParseContext is the traversal state of a config parse: it points at the yaml
// node currently being decoded and collects every error met on the way, so all
// problems can be reported in one pass instead of failing at the first one.
type ParseContext struct {
	Node *yaml.Node // node currently being parsed (relative position in the yaml tree)
	Path string     // dotted path of Node, e.g. geo.rules[0].actions
	errs *[]error   // shared with every child context
}

// NewParseContext creates a parse context rooted at node.
func NewParseContext(node *yaml.Node) *ParseContext {
	errs := make([]error, 0, 4)
	return &ParseContext{Node: node, errs: &errs}
}

// Child derives a context for a nested node. field is the path segment of the
// child; a segment starting with "[" is appended without a dot, so
// ctx.Child("rule", n).Child("[0]", m) yields "rule[0]". The child shares the
// error collector with its parent.
func (ctx *ParseContext) Child(field string, node *yaml.Node) *ParseContext {
	child := NewParseContext(node)

	if ctx == nil {
		errs := make([]error, 0, 4)
		child.errs = &errs
		return child
	}

	child.Path = joinPath(ctx.Path, field)
	child.errs = ctx.initErrs()
	return child
}

func (ctx *ParseContext) initErrs() *[]error {
	if ctx.errs == nil {
		errs := make([]error, 0, 4)
		ctx.errs = &errs
	}

	return ctx.errs
}

// Add records err at the position of the current node. Nil errors are ignored.
func (ctx *ParseContext) Add(err error) {
	if ctx == nil || err == nil {
		return
	}

	parseErr := &ParseError{Path: ctx.Path, Err: err}
	if ctx.Node != nil {
		parseErr.Line = ctx.Node.Line
		parseErr.Column = ctx.Node.Column
	}

	errs := ctx.initErrs()
	*errs = append(*errs, parseErr)
}

// Errorf records a formatted error at the position of the current node.
func (ctx *ParseContext) Errorf(format string, args ...any) {
	ctx.Add(fmt.Errorf(format, args...))
}

// Errors returns all errors collected so far.
func (ctx *ParseContext) Errors() []error {
	if ctx == nil || ctx.errs == nil || len(*ctx.errs) == 0 {
		return nil
	}

	errs := make([]error, len(*ctx.errs))
	copy(errs, *ctx.errs)
	return errs
}

// ErrorCount returns the number of collected errors.
func (ctx *ParseContext) ErrorCount() int {
	if ctx == nil || ctx.errs == nil {
		return 0
	}

	return len(*ctx.errs)
}

// Err joins all collected errors, or returns nil when there are none.
func (ctx *ParseContext) Err() error {
	if ctx == nil || ctx.errs == nil || len(*ctx.errs) == 0 {
		return nil
	}

	return errors.Join(*ctx.errs...)
}

func joinPath(base, field string) string {
	switch {
	case field == "":
		return base
	case base == "":
		return field
	case strings.HasPrefix(field, "["):
		return base + field
	default:
		return base + "." + field
	}
}

// resolveNode follows aliases and unwraps documents until a concrete node is
// reached. It returns nil for nil/null nodes.

/*
resolveNode(node)
resolveNode(node, maxDepth)
*/
func resolveNode(node *yaml.Node, maxDepth ...uint) *yaml.Node {
	if len(maxDepth) == 0 {
		maxDepth = append(maxDepth, 255) // default max depth
	}

	for range maxDepth[0] {
		switch {
		case node == nil:
			return nil
		case node.Kind == yaml.DocumentNode:
			if len(node.Content) == 0 {
				return nil
			}
			node = node.Content[0]
		case node.Kind == yaml.AliasNode:
			node = node.Alias
		case node.Kind == yaml.ScalarNode && node.ShortTag() == "!!null":
			return nil
		default:
			return node
		}
	}

	return node
}

// fieldNode returns the value node of key in a mapping node, or nil when the
// mapping does not contain a usable value for it.
func fieldNode(node *yaml.Node, key string) *yaml.Node {
	node = resolveNode(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}

	for i := 0; i+1 < len(node.Content); i += 2 {
		k := resolveNode(node.Content[i])
		if k != nil && k.Value == key {
			return resolveNode(node.Content[i+1])
		}
	}

	return nil
}

// wantMapping records an error when node is not a mapping.
func (ctx *ParseContext) wantMapping() bool {
	if ctx.Node == nil || ctx.Node.Kind != yaml.MappingNode {
		ctx.Errorf("must be a mapping")
		return false
	}

	return true
}

// checkKeys reports keys that are not part of the kebab-case config schema.
// Config parsing is partly manual, so KnownFields cannot validate every node.
func (ctx *ParseContext) checkKeys(node *yaml.Node, allowed ...string) {
	node = resolveNode(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return
	}
	known := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		known[key] = struct{}{}
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		keyNode := resolveNode(node.Content[i])
		if keyNode == nil || keyNode.Kind != yaml.ScalarNode {
			ctx.Child("<key>", node.Content[i]).Errorf("mapping keys must be strings")
			continue
		}
		if _, ok := known[keyNode.Value]; !ok {
			ctx.Child(keyNode.Value, node.Content[i+1]).Errorf("unknown configuration key %q", keyNode.Value)
		}
	}
}

// checkOverwrite validates the raw action node so that errors point at the
// exact language column. Every overwrite row may only use geo table columns:
// the primary key `isocode` or one of the known language columns.
func (ctx *ParseContext) checkOverwrite(node *yaml.Node) {
	valuesNode := fieldNode(node, "value")
	if valuesNode == nil || valuesNode.Kind != yaml.MappingNode {
		return
	}
	ctx.Child("value", valuesNode).checkKeys(valuesNode, "country", "region", "city")

	for i := 0; i+1 < len(valuesNode.Content); i += 2 {
		metaNode := resolveNode(valuesNode.Content[i])
		entryNode := resolveNode(valuesNode.Content[i+1])
		if metaNode == nil || entryNode == nil {
			continue
		}

		metaCtx := ctx.Child("value", valuesNode).Child(metaNode.Value, entryNode)
		if entryNode.Kind == yaml.ScalarNode {
			if entryNode.Tag != "!!str" || !strings.HasPrefix(entryNode.Value, "$") {
				metaCtx.Errorf("overwrite value must be a language map or a $-prefixed expression")
				continue
			}
			if _, err := expr.Compile(strings.TrimSpace(entryNode.Value[1:]), expr.Env(RuleEnv{}), expr.AsAny()); err != nil {
				metaCtx.Add(err)
			}
			continue
		}
		if entryNode.Kind != yaml.MappingNode {
			metaCtx.Errorf("overwrite value must be a language map or a $-prefixed expression")
			continue
		}

		for j := 0; j+1 < len(entryNode.Content); j += 2 {
			columnNode := resolveNode(entryNode.Content[j])
			if columnNode == nil {
				continue
			}

			if columnNode.Value == "isocode" || HasLanguage(Language(columnNode.Value)) {
				continue
			}

			metaCtx.Child(columnNode.Value, columnNode).Errorf(
				"unknown geo column or language: %q", columnNode.Value)
		}
	}
}

func (this *Rule) ParseActions(ctx *ParseContext) []Action {
	if ctx == nil {
		ctx = NewParseContext(&this.Action)
	}

	action := resolveNode(&this.Action)
	if action == nil {
		ctx.Errorf("missing action")
		return nil
	}

	var (
		nodes   []*yaml.Node
		indexed bool
	)

	switch action.Kind {
	case yaml.MappingNode:
		nodes = []*yaml.Node{action}
	case yaml.SequenceNode:
		nodes = action.Content
		indexed = true
	default:
		ctx.Errorf("action must be a mapping or a sequence")
		return nil
	}

	actions := make([]Action, 0, len(nodes))

	for i, node := range nodes {
		node = resolveNode(node)

		nodeCtx := ctx
		if indexed {
			nodeCtx = ctx.Child(fmt.Sprintf("[%d]", i), node)
		} else {
			nodeCtx = ctx.Child("", node)
		}

		if node == nil || node.Kind != yaml.MappingNode {
			nodeCtx.Errorf("action must be a mapping")
			continue
		}
		nodeCtx.checkKeys(node, "type", "value")

		var header struct {
			Type ActionType `yaml:"type"`
		}

		if err := node.Decode(&header); err != nil {
			nodeCtx.Add(err)
			continue
		}

		var action Action

		switch header.Type {
		case ACTION_REPLACE:
			if err := node.Decode(&action); err != nil {
				nodeCtx.Add(err)
				continue
			}

		case ACTION_OVERWRITE:
			var overwrite ActionOverwrite
			if err := node.Decode(&overwrite); err != nil {
				nodeCtx.Add(err)
				continue
			}

			nodeCtx.checkOverwrite(node)

			action.Type = overwrite.Type
			action.Value = make(map[Key]any, len(overwrite.Value))

			for k, v := range overwrite.Value {
				action.Value[Key(k)] = v
			}

		default:
			nodeCtx.Errorf("unknown action type: %q", header.Type)
			continue
		}

		actions = append(actions, action)
	}

	this.Actions = actions
	return actions
}

// ParsedRule is a Rule with its expressions compiled at config load time.
type ParsedRule struct {
	*Rule
	Pre  *vm.Program // nil means always match
	Post *vm.Program // nil means always match

	broken bool // compile or decode failed; never enabled in the base bitmap
}

// ParsedRules is the compiled form of Config.Geo.Rules. It is immutable after
// loading; per-request state lives in a Bitmap copy.
type ParsedRules struct {
	Rules []ParsedRule
	base  Bitmap
}

// RuleEnv is the environment exposed to rule expressions. Src is the source
// (client) address; Dst is the target address. Both are always valid IP
// addresses.
//
//	pre-match:  src
//	post-match: src and dst
//
// IPAddr keeps all netip.Addr methods and adds geo lookups, e.g.
// src.IsPrivate() and src.ISOCode().
type RuleEnv struct {
	Src IPAddr  `expr:"src"`
	Dst IPAddr  `expr:"dst"`
	Geo GeoExpr `expr:"geo"`
}

// GeoExpr exposes localized geo database lookups to rule action expressions.
// Function fields are populated at request time; their types are available
// while expressions are validated during config parsing.
type GeoExpr struct {
	Country     func(string) string                 `expr:"country"`
	Region      func(string, string) string         `expr:"region"`
	City        func(string, string, string) string `expr:"city"`
	lookupCodes *geoLookupCodes
}

// Upstream is the configuration of the upstream IP API.
type Upstream struct {
	// Name selects the provider when the legacy single-provider syntax is used.
	Name string `yaml:"name"`
	// Provider is the provider identifier used by the keyed definitions syntax.
	// Name remains supported for compatibility with existing configs.
	Provider string `yaml:"-"`
	// Providers is an ordered fallback chain. A request uses the first provider
	// whose limiter admits it; an empty list falls back to Name/Provider.
	Providers []string `yaml:"-"`

	// Config is the provider-specific config decoded against the schema
	// returned by API.Register().Config.
	Config any `yaml:"-"`

	// API is the initialized upstream API implementation.
	API upstream.IPAPI `yaml:"-"`
	// APIs are the initialized providers in configured fallback order.
	APIs []upstream.IPAPI `yaml:"-"`

	// TimeoutExpr is an expr expression evaluated for every request. A numeric
	// result is interpreted as seconds; a time.Duration result, such as one
	// taken from api.reqs, is used as is.
	TimeoutExpr string `yaml:"timeout" default:"10"`

	// HTTPClient configures headers shared by generic HTTP provider definitions.
	HTTPClient struct {
		Headers map[string]string `yaml:"headers"`
	} `yaml:"http-client"`

	// TimeoutProgram is TimeoutExpr compiled at config load time.
	TimeoutProgram *vm.Program `yaml:"-"`

	// Definitions contains provider keyed URL, limit and result-mapping
	// declarations used by generic providers. Legacy named adapters remain
	// selectable through Name and Config.
	Definitions map[string]upstream.Definition `yaml:"-"`
}

// upstreamProviders maps provider identifiers to constructors. Each provider's
// Register result supplies the identifier and config schema used for config
// validation.
var upstreamProviders = map[string]func() upstream.IPAPI{}

// UpstreamEnv is the environment exposed to upstream expressions.
type UpstreamEnv struct {
	API UpstreamAPI `expr:"api"`
}

// UpstreamAPI exposes the history of requests made to the upstream API.
type UpstreamAPI struct {
	// Reqs holds the time of every previous request, oldest first.
	Reqs []time.Duration `expr:"reqs"`
}

type Config struct {
	Log struct {
		Level string `yaml:"level" default:"info"`
		JSON  bool   `yaml:"json" default:"false"`
	} `yaml:"log"`
	Database struct {
		GeoPath   string `yaml:"geo" default:"geo.db"`
		GeoIPPath string `yaml:"geoip" default:"geoip.db"`
	} `yaml:"database"`
	Server struct {
		Listen       string        `yaml:"listen" default:":8080"`
		CacheTTL     time.Duration `yaml:"cache-ttl" default:"600000000000"` // 10 minutes in nanoseconds
		CacheSize    int           `yaml:"cache-size" default:"10000"`
		TestAllow    []string      `yaml:"test-allows"`
		ProxyAllow   []string      `yaml:"proxy-allows"`
		ProxyHeaders []string      `yaml:"proxy-headers"`
	} `yaml:"server"`
	Upstream Upstream `yaml:"upstream"`
	Geo      struct {
		DefaultLang  string  `yaml:"default-lang" default:"en"`
		FallbackLang string  `yaml:"fallback-lang" default:"en"`
		Global       string  `yaml:"global"`
		Rules        []*Rule `yaml:"rules"`
	} `yaml:"geo"`

	// RuleSet is the compiled Geo.Rules. One request uses one bitmap:
	//
	//	bitmap := config.RuleSet.NewBitmap()
	//	go fetchIPInfo(dst)                          // upstream IP API
	//	config.RuleSet.PreMatch(bitmap, src)         // while waiting
	//	config.RuleSet.PostMatch(bitmap, src, dst, apply)
	RuleSet *ParsedRules `yaml:"-"`
}

// ApplyLog configures the package-wide logger from Config.Log. Level matching
// is case-insensitive, so "DEBUG", "debug" and "Debug" are the same level.
func (this *Config) ApplyLog() error {
	level, err := parseLogLevel(this.Log.Level)
	if err != nil {
		return err
	}

	SetLogger(newLogger(level, this.Log.JSON))
	return nil
}

func NewConfig() (*Config, error) {
	var config Config
	if err := defaults.Set(&config); err != nil {
		return nil, err
	} else {
		return &config, nil
	}
}

// ParseConfig decodes data on top of the default config and reports every
// problem it finds at once.
func ParseConfig(data []byte) (*Config, error) {
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		return nil, err
	}

	return ParseNode(&node)
}

// ParseNode decodes an already parsed yaml tree on top of the default config
// and reports every problem it finds at once.
func ParseNode(node *yaml.Node) (*Config, error) {
	config, err := NewConfig()
	if err != nil {
		return nil, err
	}

	if err := config.Parse(NewParseContext(node)); err != nil {
		return nil, err
	}

	return config, nil
}

// Parse fills config from the yaml node held by ctx and records every error in
// ctx instead of stopping at the first one. Config should be created with
// NewConfig so defaults are applied before parsing.
func (this *Config) Parse(ctx *ParseContext) error {
	if ctx == nil {
		ctx = NewParseContext(nil)
	}

	this.RuleSet = newParsedRules(nil)

	node := resolveNode(ctx.Node)
	if node == nil {
		ctx.Errorf("config is empty")
		return ctx.Err()
	}

	if node.Kind != yaml.MappingNode {
		ctx.Node = node
		ctx.Errorf("config must be a mapping")
		return ctx.Err()
	}
	ctx.checkKeys(node, "log", "database", "server", "upstream", "geo")

	if logNode := fieldNode(node, "log"); logNode != nil {
		logCtx := ctx.Child("log", logNode)
		if logCtx.wantMapping() {
			logCtx.checkKeys(logNode, "level", "json")
			this.decodeString(logCtx, logNode, "level", &this.Log.Level)
			logCtx.checkLogLevel(logNode, "level", this.Log.Level)

			if jsonNode := fieldNode(logNode, "json"); jsonNode != nil {
				if err := jsonNode.Decode(&this.Log.JSON); err != nil {
					logCtx.Child("json", jsonNode).Add(err)
				}
			}
		}
	}

	if dbNode := fieldNode(node, "database"); dbNode != nil {
		dbCtx := ctx.Child("database", dbNode)
		if dbCtx.wantMapping() {
			dbCtx.checkKeys(dbNode, "geo", "geoip")
			this.decodeString(dbCtx, dbNode, "geo", &this.Database.GeoPath)
			this.decodeString(dbCtx, dbNode, "geoip", &this.Database.GeoIPPath)
		}
	}
	if serverNode := fieldNode(node, "server"); serverNode != nil {
		serverCtx := ctx.Child("server", serverNode)
		if serverCtx.wantMapping() {
			serverCtx.checkKeys(serverNode, "listen", "cache-ttl", "cache-size", "test-allows", "proxy-allows", "proxy-headers")
			this.decodeString(serverCtx, serverNode, "listen", &this.Server.Listen)
			if ttlNode := fieldNode(serverNode, "cache-ttl"); ttlNode != nil {
				var ttl string
				if err := ttlNode.Decode(&ttl); err != nil {
					serverCtx.Child("cache-ttl", ttlNode).Add(err)
				} else if parsed, err := time.ParseDuration(ttl); err != nil || parsed <= 0 {
					if err == nil {
						err = fmt.Errorf("must be positive")
					}
					serverCtx.Child("cache-ttl", ttlNode).Add(err)
				} else {
					this.Server.CacheTTL = parsed
				}
			}
			if sizeNode := fieldNode(serverNode, "cache-size"); sizeNode != nil {
				if err := sizeNode.Decode(&this.Server.CacheSize); err != nil {
					serverCtx.Child("cache-size", sizeNode).Add(err)
				} else if this.Server.CacheSize < 1 {
					serverCtx.Child("cache-size", sizeNode).Errorf("must be positive")
				}
			}
			if allowNode := fieldNode(serverNode, "test-allows"); allowNode != nil {
				if err := allowNode.Decode(&this.Server.TestAllow); err != nil {
					serverCtx.Child("test-allows", allowNode).Add(err)
				}
			}
			if allowNode := fieldNode(serverNode, "proxy-allows"); allowNode != nil {
				if err := allowNode.Decode(&this.Server.ProxyAllow); err != nil {
					serverCtx.Child("proxy-allows", allowNode).Add(err)
				}
			}
			if headersNode := fieldNode(serverNode, "proxy-headers"); headersNode != nil {
				if err := headersNode.Decode(&this.Server.ProxyHeaders); err != nil {
					serverCtx.Child("proxy-headers", headersNode).Add(err)
				}
			}
		}
	}

	this.parseUpstream(ctx.Child("upstream", fieldNode(node, "upstream")))

	if geoNode := fieldNode(node, "geo"); geoNode != nil {
		this.parseGeo(ctx.Child("geo", geoNode))
	}

	return ctx.Err()
}

func (this *Config) parseUpstream(ctx *ParseContext) {
	if ctx.Node != nil {
		if !ctx.wantMapping() {
			return
		}
		ctx.checkKeys(ctx.Node, "name", "providers", "timeout", "definitions", "config", "http-client")

		this.decodeString(ctx, ctx.Node, "name", &this.Upstream.Name)
		if providersNode := fieldNode(ctx.Node, "providers"); providersNode != nil {
			if providersNode.Kind == yaml.SequenceNode {
				this.Upstream.Provider = ""
				this.Upstream.Providers = nil
				for index, item := range providersNode.Content {
					var name string
					itemCtx := ctx.Child("providers", providersNode).Child(fmt.Sprintf("[%d]", index), item)
					if err := item.Decode(&name); err != nil {
						itemCtx.Add(err)
						continue
					}
					if strings.TrimSpace(name) == "" {
						itemCtx.Errorf("provider name must not be empty")
						continue
					}
					this.Upstream.Providers = append(this.Upstream.Providers, name)
				}
			} else if providersNode.Kind == yaml.ScalarNode {
				this.Upstream.Providers = nil
				this.decodeString(ctx, ctx.Node, "providers", &this.Upstream.Provider)
			} else {
				ctx.Child("providers", providersNode).Errorf("must be a provider name or a sequence of provider names")
			}
		}
		this.decodeExpr(ctx, ctx.Node, "timeout", &this.Upstream.TimeoutExpr)
		if httpClientNode := fieldNode(ctx.Node, "http-client"); httpClientNode != nil {
			httpCtx := ctx.Child("http-client", httpClientNode)
			httpCtx.checkKeys(httpClientNode, "headers")
			if headersNode := fieldNode(httpClientNode, "headers"); headersNode != nil {
				if err := headersNode.Decode(&this.Upstream.HTTPClient.Headers); err != nil {
					httpCtx.Child("headers", headersNode).Add(err)
				}
			}
		}
	}
	if definitionsNode := fieldNode(ctx.Node, "definitions"); definitionsNode != nil {
		this.Upstream.Definitions = make(map[string]upstream.Definition)
		if definitionsNode.Kind != yaml.MappingNode {
			ctx.Child("definitions", definitionsNode).Errorf("must be a mapping")
		} else {
			for i := 0; i+1 < len(definitionsNode.Content); i += 2 {
				key, value := definitionsNode.Content[i], resolveNode(definitionsNode.Content[i+1])
				defCtx := ctx.Child("definitions", definitionsNode).Child(key.Value, value)
				var definition upstream.Definition
				if value == nil || value.Kind != yaml.MappingNode {
					defCtx.Errorf("must be a mapping")
					continue
				}
				defCtx.checkKeys(value, "url", "limits", "result-mapping", "headers")
				if err := value.Decode(&definition); err != nil {
					defCtx.Add(err)
					continue
				}
				definition.Headers = mergeHTTPHeaders(this.Upstream.HTTPClient.Headers, definition.Headers)
				this.Upstream.Definitions[key.Value] = definition
			}
		}
	}

	this.parseUpstreamAPI(ctx)

	this.Upstream.TimeoutProgram = nil

	timeoutNode := fieldNode(ctx.Node, "timeout")
	program, ok := compileTimeout(ctx.Child("timeout", timeoutNode), this.Upstream.TimeoutExpr)
	if ok {
		this.Upstream.TimeoutProgram = program
	}
}

func mergeHTTPHeaders(global, provider map[string]string) map[string]string {
	merged := make(map[string]string, len(global)+len(provider))
	for name, value := range global {
		merged[http.CanonicalHeaderKey(name)] = value
	}
	for name, value := range provider {
		canonical := http.CanonicalHeaderKey(name)
		for existing := range merged {
			if strings.EqualFold(existing, canonical) {
				delete(merged, existing)
			}
		}
		merged[canonical] = value
	}
	return merged
}

func (this *Config) parseUpstreamAPI(ctx *ParseContext) {
	this.Upstream.API = nil
	this.Upstream.Config = nil
	this.Upstream.APIs = nil

	name := this.Upstream.Name
	if this.Upstream.Provider != "" {
		name = this.Upstream.Provider
		this.Upstream.Name = name
	}
	providers := this.Upstream.Providers
	if len(providers) == 0 && name != "" {
		providers = []string{name}
	}
	if len(providers) == 0 {
		return
	}
	seen := make(map[string]bool, len(providers))
	var firstConfig any
	for index, providerName := range providers {
		providerCtx := ctx
		if len(this.Upstream.Providers) > 0 {
			providerNode := fieldNode(ctx.Node, "providers")
			if providerNode != nil && providerNode.Kind == yaml.SequenceNode && index < len(providerNode.Content) {
				providerCtx = ctx.Child("providers", providerNode).Child(fmt.Sprintf("[%d]", index), providerNode.Content[index])
			}
		}
		if seen[providerName] {
			providerCtx.Errorf("duplicate upstream provider %q", providerName)
			continue
		}
		seen[providerName] = true
		definitionNode := fieldNode(fieldNode(ctx.Node, "definitions"), providerName)
		newAPI := upstreamProviders[providerName]
		configNode := fieldNode(ctx.Node, "config")
		if definitionNode != nil {
			newAPI = func() upstream.IPAPI { return upstream.NewProvider(providerName) }
			configNode = definitionNode
		}
		if newAPI == nil {
			providerCtx.Errorf("unknown upstream: %q", providerName)
			continue
		}
		api := newAPI()
		parsed, err := decodeUpstreamConfig(configNode, api.Register().Config)
		if err != nil {
			providerCtx.Child("config", configNode).Add(err)
			continue
		}
		if definitionNode != nil {
			switch definition := parsed.(type) {
			case upstream.Definition:
				definition.Headers = mergeHTTPHeaders(this.Upstream.HTTPClient.Headers, definition.Headers)
				parsed = definition
				this.Upstream.Definitions[providerName] = definition
			case *upstream.Definition:
				if definition != nil {
					definition.Headers = mergeHTTPHeaders(this.Upstream.HTTPClient.Headers, definition.Headers)
					this.Upstream.Definitions[providerName] = *definition
				}
			}
		}
		if err := api.Init(parsed); err != nil {
			providerCtx.Child("config", configNode).Add(err)
			continue
		}
		if len(this.Upstream.APIs) == 0 {
			firstConfig = parsed
		}
		this.Upstream.APIs = append(this.Upstream.APIs, api)
	}
	if len(this.Upstream.APIs) > 0 {
		this.Upstream.API = this.Upstream.APIs[0]
		this.Upstream.Name = providers[0]
		this.Upstream.Config = firstConfig
	}
}

// decodeUpstreamConfig clones schema defaults and decodes node into a value of
// the schema's type, rejecting unknown fields.
func decodeUpstreamConfig(node *yaml.Node, schema any) (any, error) {
	if schema == nil {
		if node != nil {
			return nil, errors.New("upstream does not accept config")
		}
		return nil, nil
	}

	schemaValue := reflect.ValueOf(schema)
	schemaType := schemaValue.Type()

	var target reflect.Value
	if schemaType.Kind() == reflect.Pointer {
		target = reflect.New(schemaType.Elem())
		if !schemaValue.IsNil() {
			target.Elem().Set(schemaValue.Elem())
		}
	} else {
		target = reflect.New(schemaType)
		target.Elem().Set(schemaValue)
	}

	if node != nil {
		if err := node.Load(target.Interface(), yaml.WithKnownFields()); err != nil {
			return nil, err
		}
	}

	return target.Interface(), nil
}

// Timeout evaluates the timeout expression against the history of requests made
// to the upstream API. A numeric result is interpreted as seconds; a
// time.Duration result is used as is.
func (this *Upstream) Timeout(reqs []time.Duration) (time.Duration, error) {
	if this == nil || this.TimeoutProgram == nil {
		return 0, nil
	}

	result, err := expr.Run(this.TimeoutProgram, UpstreamEnv{
		API: UpstreamAPI{Reqs: reqs},
	})
	if err != nil {
		return 0, err
	}

	switch value := result.(type) {
	case time.Duration:
		return value, nil
	case int:
		return time.Duration(value) * time.Second, nil
	case int64:
		return time.Duration(value) * time.Second, nil
	case uint:
		return time.Duration(value) * time.Second, nil
	case uint64:
		return time.Duration(value) * time.Second, nil
	case float64:
		return time.Duration(value * float64(time.Second)), nil
	default:
		return 0, fmt.Errorf("timeout expression returned %T, want seconds or time.Duration", result)
	}
}

func compileTimeout(ctx *ParseContext, source string) (*vm.Program, bool) {
	if source == "" {
		return nil, true
	}

	program, err := expr.Compile(source, expr.Env(UpstreamEnv{}), expr.AsAny())
	if err != nil {
		ctx.Add(err)
		return nil, false
	}

	return program, true
}

func (this *Config) parseGeo(ctx *ParseContext) {
	if !ctx.wantMapping() {
		return
	}

	node := ctx.Node
	ctx.checkKeys(node, "default-lang", "fallback-lang", "global", "rules")

	this.decodeString(ctx, node, "default-lang", &this.Geo.DefaultLang)
	this.decodeString(ctx, node, "fallback-lang", &this.Geo.FallbackLang)
	ctx.checkLang(node, "default-lang", this.Geo.DefaultLang)
	ctx.checkLang(node, "fallback-lang", this.Geo.FallbackLang)

	globalNode := fieldNode(node, "global")
	if globalNode != nil {
		if err := globalNode.Decode(&this.Geo.Global); err != nil {
			ctx.Child("global", globalNode).Add(err)
		}
	}

	globalOK := checkGlobal(ctx, globalNode, this.Geo.Global)

	ruleNode := fieldNode(node, "rules")
	if ruleNode == nil {
		this.RuleSet = newParsedRules(nil)
		return
	}

	if ruleNode.Kind != yaml.SequenceNode {
		ctx.Child("rules", ruleNode).Errorf("must be a sequence")
		this.RuleSet = newParsedRules(nil)
		return
	}

	rules := make([]ParsedRule, 0, len(ruleNode.Content))

	for i, node := range ruleNode.Content {
		ruleCtx := ctx.Child(fmt.Sprintf("rules[%d]", i), node)
		if rule := parseRule(ruleCtx, this.Geo.Global, globalOK); rule != nil {
			this.Geo.Rules = append(this.Geo.Rules, rule.Rule)
			rules = append(rules, *rule)
		}
	}

	this.RuleSet = newParsedRules(rules)
}

func parseRule(ctx *ParseContext, global string, globalOK bool) *ParsedRule {
	ctx.Node = resolveNode(ctx.Node)
	if !ctx.wantMapping() {
		return nil
	}

	node := ctx.Node
	ctx.checkKeys(node, "name", "pre-match", "post-match", "actions")
	rule := &Rule{}
	parsed := &ParsedRule{Rule: rule}

	if nameNode := fieldNode(node, "name"); nameNode != nil {
		if err := nameNode.Decode(&rule.Name); err != nil {
			ctx.Child("name", nameNode).Add(err)
		}
	}

	preNode := fieldNode(node, "pre-match")
	if preNode == nil {
		// no pre-match: always match
	} else if err := preNode.Decode(&rule.PreMatch); err != nil {
		ctx.Child("pre-match", preNode).Add(err)
		parsed.broken = true
	} else if rule.PreMatch != "" {
		if !globalOK {
			parsed.broken = true
		} else if program, ok := compileExpr(ctx, preNode, "pre-match", global, rule.PreMatch); ok {
			parsed.Pre = program
		} else {
			parsed.broken = true
		}
	}

	postNode := fieldNode(node, "post-match")
	if postNode == nil {
		// no post-match: always match
	} else if err := postNode.Decode(&rule.PostMatch); err != nil {
		ctx.Child("post-match", postNode).Add(err)
		parsed.broken = true
	} else if rule.PostMatch != "" {
		if !globalOK {
			parsed.broken = true
		} else if program, ok := compileExpr(ctx, postNode, "post-match", global, rule.PostMatch); ok {
			parsed.Post = program
		} else {
			parsed.broken = true
		}
	}

	actionNode := fieldNode(node, "actions")
	if actionNode == nil {
		ctx.Errorf("missing actions")
		parsed.broken = true
		return parsed
	}

	rule.Action = *actionNode

	errorsBefore := ctx.ErrorCount()
	rule.ParseActions(ctx.Child("actions", actionNode))
	if ctx.ErrorCount() > errorsBefore {
		parsed.broken = true
	}

	return parsed
}

func (this *Config) decodeString(ctx *ParseContext, node *yaml.Node, key string, target *string) {
	valueNode := fieldNode(node, key)
	if valueNode == nil {
		return
	}

	if err := valueNode.Decode(target); err != nil {
		ctx.Child(key, valueNode).Add(err)
	}
}

// decodeExpr reads an expr expression. The node must be a scalar, but unlike
// decodeString a number is kept as its source text, so `timeout: 5` compiles the
// expression "5" instead of failing the string conversion.
func (this *Config) decodeExpr(ctx *ParseContext, node *yaml.Node, key string, target *string) {
	valueNode := fieldNode(node, key)
	if valueNode == nil {
		return
	}

	if valueNode.Kind != yaml.ScalarNode {
		ctx.Child(key, valueNode).Errorf("must be a scalar expression")
		return
	}

	*target = valueNode.Value
}

// checkLogLevel records an error when value is not a supported log level. The
// error is bound to the yaml node of key, or to ctx when the key is absent and
// the value comes from a default.
func (ctx *ParseContext) checkLogLevel(node *yaml.Node, key string, value string) {
	_, err := parseLogLevel(value)
	if err == nil {
		return
	}

	fieldCtx := ctx
	if valueNode := fieldNode(node, key); valueNode != nil {
		fieldCtx = ctx.Child(key, valueNode)
	}

	fieldCtx.Add(err)
}

// checkLang records an error when value is not one of the geo language columns.
// The error is bound to the yaml node of key, or to ctx when the key is absent
// and the value comes from a default.
func (ctx *ParseContext) checkLang(node *yaml.Node, key string, value string) {
	if HasLanguage(Language(value)) {
		return
	}

	fieldCtx := ctx
	if valueNode := fieldNode(node, key); valueNode != nil {
		fieldCtx = ctx.Child(key, valueNode)
	}

	fieldCtx.Errorf("unknown language: %q", value)
}
