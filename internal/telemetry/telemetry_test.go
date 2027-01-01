package telemetry

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"
)

func TestExportSendsWhatASpanMaySay(t *testing.T) {
	var path string
	var body []byte
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		body, _ = io.ReadAll(r.Body)
	}))
	defer collector.Close()
	tracer, err := Export(t.Context(), collector.URL)
	if err != nil {
		t.Fatal(err)
	}
	id := NewTraceID()
	ctx, run := tracer.Run(t.Context(), id, time.Now(), "vcs.repository.name", "a-repo", "token", "a-secret")
	_, step := Step(ctx, Scan, "zizmor")
	step.End(errors.New("an-error"), "version", strings.Repeat("v", 1000))
	run.End(nil)
	if err := tracer.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	raw, _ := trace.TraceIDFromHex(id)
	for _, want := range []string{string(raw[:]), "ci-check", "a-repo", "scan zizmor"} {
		if !bytes.Contains(body, []byte(want)) {
			t.Errorf("the collector did not get %q", want)
		}
	}
	for _, not := range []string{"a-secret", "an-error", strings.Repeat("v", maxValue+1)} {
		if bytes.Contains(body, []byte(not)) {
			t.Errorf("the collector got %q", not)
		}
	}
	if path != "/v1/traces" {
		t.Errorf("sent to %s", path)
	}
}

func TestExportRefusesWhatIsNoAddress(t *testing.T) {
	for _, endpoint := range []string{"tempo:4318", "grpc://tempo:4317", "/v1/traces"} {
		if _, err := Export(t.Context(), endpoint); err == nil {
			t.Errorf("%q was taken", endpoint)
		}
	}
}
