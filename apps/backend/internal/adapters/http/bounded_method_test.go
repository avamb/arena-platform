package http_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	httpadapter "github.com/abhteam/arena_new/apps/backend/internal/adapters/http"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/logging"
	"github.com/abhteam/arena_new/apps/backend/internal/platform/observability"
)

// seriesByMethod counts the series of every metric family with a method label.
func seriesByMethod(t *testing.T, m *observability.Metrics) (total int, methods map[string]bool) {
	t.Helper()
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	methods = map[string]bool{}
	for _, f := range families {
		for _, metric := range f.GetMetric() {
			total++
			for _, l := range metric.GetLabel() {
				if l.GetName() == "method" {
					methods[l.GetValue()] = true
				}
			}
		}
	}
	return total, methods
}

// A request method is any token the client sends: the number of series must
// not depend on how many different ones arrive.
func TestMetrics_NonStandardMethodsShareOneSeries(t *testing.T) {
	m, err := observability.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	r := httpadapter.NewRouter(httpadapter.Deps{Metrics: m, Logger: logging.New(&bytes.Buffer{}, "json", "error")})
	r.Get("/probe", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	send := func(method string) {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/probe", nil))
	}

	send("PURGE")
	before, _ := seriesByMethod(t, m)
	for i := 0; i < 2000; i++ {
		send(fmt.Sprintf("M%dX", i))
	}
	send("get") // methods are case-sensitive
	after, methods := seriesByMethod(t, m)
	if after != before {
		t.Fatalf("series grew from %d to %d", before, after)
	}
	if len(methods) != 1 || !methods["OTHER"] {
		t.Fatalf("method labels = %v, want only OTHER", methods)
	}
}

func TestMetrics_StandardMethodsKeepTheirName(t *testing.T) {
	m, err := observability.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	r := httpadapter.NewRouter(httpadapter.Deps{Metrics: m, Logger: logging.New(&bytes.Buffer{}, "json", "error")})
	r.Get("/probe", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	want := []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE"}
	for _, method := range want {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, "/probe", nil))
	}
	_, methods := seriesByMethod(t, m)
	for _, method := range want {
		if !methods[method] {
			t.Errorf("method %s has no series: %v", method, methods)
		}
	}
	if len(methods) != len(want) {
		t.Errorf("method labels = %v, want exactly %v", methods, want)
	}
}

// The span and the request log lines carry the same bounded value.
func TestTraceAndLog_NonStandardMethodIsBounded(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	defer func() { _ = tp.Shutdown(context.Background()) }()

	var buf bytes.Buffer
	r := httpadapter.NewRouter(httpadapter.Deps{Logger: logging.New(&buf, "json", "debug"), Tracer: tp.Tracer("test")})
	r.Get("/probe", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	odd := "ODD" + strings.Repeat("X", 5000)
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(odd, "/probe", nil))

	if strings.Contains(buf.String(), "ODDX") {
		t.Error("the log carries the raw method")
	}
	if !strings.Contains(buf.String(), `"method":"OTHER"`) {
		t.Errorf("no bounded method in the log: %s", buf.String())
	}
	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	if got := spans[0].Name(); got != "OTHER /probe" {
		t.Errorf("span name = %.60q", got)
	}
	for _, a := range spans[0].Attributes() {
		if string(a.Key) == "http.method" && a.Value.AsString() != "OTHER" {
			t.Errorf("http.method = %.60q", a.Value.AsString())
		}
	}
}
