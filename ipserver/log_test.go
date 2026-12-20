package ipserver

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func TestWithReqSrc(t *testing.T) {
	var output bytes.Buffer

	old := logger
	SetLogger(slog.New(&contextHandler{
		Handler: slog.NewTextHandler(&output, nil),
	}))
	defer SetLogger(old)

	request, err := http.NewRequest("GET", "http://example.com/path?q=1", nil)
	if err != nil {
		t.Fatalf("NewRequest() error = %v", err)
	}
	request.RemoteAddr = "1.2.3.4:5678"
	request.Header.Set("User-Agent", "test-agent")

	src, errs := new(ReqSrc).FromReq(request)
	if len(errs) != 0 {
		t.Fatalf("FromReq() errors = %v", errs)
	}

	ctx := WithReqSrc(context.Background(), src)
	logger.InfoContext(ctx, "request")

	for _, want := range []string{
		"src=1.2.3.4:5678",
		"ua=test-agent",
		`url="http://example.com/path?q=1"`,
		`uri="GET /path?q=1"`,
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("log output %q does not contain %q", output.String(), want)
		}
	}
}

func TestWithReqSrcNil(t *testing.T) {
	ctx := context.Background()
	if got := WithReqSrc(ctx, nil); got != ctx {
		t.Fatal("WithReqSrc(nil) returned a different context")
	}
}
