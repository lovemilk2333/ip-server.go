package ipserver

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
)

// logger is the package-wide logger. Every file logs through it, so the whole
// server can be configured from one place with Config.ApplyLog.
var logger = newLogger(slog.LevelInfo, false)

// SetLogger replaces the package-wide logger. A nil logger is ignored, so
// callers can pass an optional logger without checking it first.
func SetLogger(l *slog.Logger) {
	if l != nil {
		logger = l
	}
}

func newLogger(level slog.Level, json bool) *slog.Logger {
	options := &slog.HandlerOptions{Level: level}

	var handler slog.Handler
	if json {
		handler = slog.NewJSONHandler(os.Stderr, options)
	} else {
		handler = slog.NewTextHandler(os.Stderr, options)
	}

	return slog.New(&contextHandler{Handler: handler})
}

// parseLogLevel converts a config value into a slog level. Matching is
// case-insensitive and "warning" is accepted as an alias of "warn".
func parseLogLevel(value string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("unknown log level: %q (want debug, info, warn or error)", value)
	}
}

type logContextKey uint8

const (
	LOG_REQ_SRC_KEY logContextKey = iota
	LOG_DST_KEY
)

// WithTarget attaches dst to ctx. Any log written with that context displays it
// as dst=<IP>.
func WithTarget(ctx context.Context, dst IPAddr) context.Context {
	return context.WithValue(ctx, LOG_DST_KEY, dst.Addr)
}

// WithReqSrc attaches the request source to ctx. Any log written with that
// context displays its address, user agent, URL and formatted URI:
//
//	src, errs := new(ReqSrc).FromReq(r)
//	ctx = WithReqSrc(ctx, src)
//	logger.InfoContext(ctx, "request")
//
// The output contains src=<IP:port>, ua=<user-agent>, url=<url> and
// uri=<method request-uri>.
func WithReqSrc(ctx context.Context, src *ReqSrc) context.Context {
	if src == nil {
		return ctx
	}

	return context.WithValue(ctx, LOG_REQ_SRC_KEY, src)
}

// contextHandler adds the source and target addresses carried by the context
// to every record, so request logs show which IP they belong to without
// repeating the attributes at each call site.
type contextHandler struct {
	slog.Handler
}

func (this contextHandler) Handle(ctx context.Context, record slog.Record) error {
	reqSrc, _ := ctx.Value(LOG_REQ_SRC_KEY).(*ReqSrc)

	if reqSrc != nil && reqSrc.Addr != nil {
		record.AddAttrs(slog.String("src", reqSrc.Addr.String()))
	}

	addLogAddr(&record, "dst", ctx.Value(LOG_DST_KEY))
	addReqSrc(&record, reqSrc)

	return this.Handler.Handle(ctx, record)
}

func (this contextHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return contextHandler{Handler: this.Handler.WithAttrs(attrs)}
}

func (this contextHandler) WithGroup(name string) slog.Handler {
	return contextHandler{Handler: this.Handler.WithGroup(name)}
}

func addLogAddr(record *slog.Record, key string, value any) {
	addr, ok := value.(netip.Addr)
	if !ok || !addr.IsValid() {
		return
	}

	record.AddAttrs(slog.String(key, addr.String()))
}

func addReqSrc(record *slog.Record, src *ReqSrc) {
	if src == nil {
		return
	}

	attrs := make([]slog.Attr, 0, 3)
	if src.UserAgent != "" {
		attrs = append(attrs, slog.String("ua", src.UserAgent))
	}
	if src.URL != "" {
		attrs = append(attrs, slog.String("url", src.URL))
	}
	if src.FormattedURI != "" {
		attrs = append(attrs, slog.String("uri", src.FormattedURI))
	}

	record.AddAttrs(attrs...)
}

type ReqSrc struct {
	Addr         *netip.AddrPort
	UserAgent    string
	URL          string
	FormattedURI string
}

func (this *ReqSrc) FromReq(r *http.Request) (*ReqSrc, []error) {
	errs := make([]error, 0, 2)

	addr, err := netip.ParseAddrPort(r.RemoteAddr)
	if err == nil {
		this.Addr = &addr
	} else {
		errs = append(errs, err)
	}

	this.UserAgent = r.Header.Get("User-Agent")
	this.URL = r.URL.String()
	// like `GET /path?query`
	this.FormattedURI = fmt.Sprintf("%s %s", r.Method, r.URL.RequestURI())

	return this, errs
}
