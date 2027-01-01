// Package telemetry traces each head from its delivery to its check runs. Its
// spans have the names that a collector gives to the runs of GitHub Actions,
// "run <name>", "job <name>" and "<phase> <step>", so that the two compare.
//
// A span never says why something failed: an error may quote a file of the
// repository or an internal address. The log line with the same trace_id does.
package telemetry

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	scope = "github.com/depthmark/ci-check"
	// maxValue cuts a value: a scanner's version comes from its pod.
	maxValue      = 100
	exportTimeout = 10 * time.Second
)

// The phases a step can be in.
const (
	Queue   = "queue"
	Setup   = "setup"
	Scan    = "scan"
	Report  = "report"
	Cleanup = "cleanup"
)

// keys are all that a span may say. One that is not here is left out, so that a
// new one, which could carry a secret or a repository's text, is reviewed.
var keys = []string{
	"vcs.repository.name", "vcs.ref.head.revision", "pull_request",
	"conclusion", "class",
	"version", "exit_code", "timed_out", "findings", "cpu_ms", "max_rss_kib",
}

// NewTraceID returns the ID of a trace, for the log lines of its job too.
func NewTraceID() string {
	var id trace.TraceID
	_, _ = rand.Read(id[:]) // it never fails
	return hex.EncodeToString(id[:])
}

// Tracer makes one trace per head.
type Tracer struct {
	tracer trace.Tracer
	stop   func(context.Context) error
}

// NoTracer returns a Tracer that records nothing.
func NoTracer() *Tracer {
	return &Tracer{tracer: noop.NewTracerProvider().Tracer(scope), stop: func(context.Context) error { return nil }}
}

// NewTracer returns a Tracer that gives its spans to processor.
func NewTracer(processor sdktrace.SpanProcessor) *Tracer {
	limits := sdktrace.NewSpanLimits()
	limits.AttributeValueLengthLimit = maxValue
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(processor),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithIDGenerator(ids{}),
		sdktrace.WithRawSpanLimits(limits),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", "ci-check"))),
	)
	return &Tracer{tracer: provider.Tracer(scope), stop: provider.Shutdown}
}

// Export returns a Tracer that sends its spans to the collector at endpoint, an
// OTLP over HTTP address, in the background: no check waits for it, and spans
// are dropped when it does not keep up.
func Export(ctx context.Context, endpoint string) (*Tracer, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("%q is not an http or https address", endpoint)
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/traces"
	}
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(u.String()), otlptracehttp.WithTimeout(exportTimeout))
	if err != nil {
		return nil, fmt.Errorf("building the exporter: %w", err)
	}
	return NewTracer(sdktrace.NewBatchSpanProcessor(exporter)), nil
}

// Shutdown sends the spans that are left, until ctx ends.
func (t *Tracer) Shutdown(ctx context.Context) error { return t.stop(ctx) }

// Run starts the trace of a head, under traceID, at the time its delivery came.
// It never continues a trace that the delivery names: anyone can send one. The
// other functions of this package add to it through the context.
func (t *Tracer) Run(ctx context.Context, traceID string, received time.Time, args ...any) (context.Context, Span) {
	if id, err := trace.TraceIDFromHex(traceID); err == nil {
		ctx = context.WithValue(ctx, traceIDKey{}, id)
	}
	ctx, span := t.tracer.Start(ctx, "run ci-check", trace.WithNewRoot(), trace.WithTimestamp(received),
		trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attributes(args)...))
	return ctx, Span{span}
}

// Job starts the span of a check, now.
func Job(ctx context.Context, name string) (context.Context, Span) {
	return start(ctx, "job "+name, time.Now())
}

// Step starts the span of a step, now.
func Step(ctx context.Context, phase, name string) (context.Context, Span) {
	return start(ctx, phase+" "+name, time.Now())
}

// Record adds the span of a step that is over.
func Record(ctx context.Context, phase, name string, from, to time.Time, err error, args ...any) {
	_, span := start(ctx, phase+" "+name, from)
	span.end(to, err, args)
}

func start(ctx context.Context, name string, at time.Time) (context.Context, Span) {
	ctx, span := trace.SpanFromContext(ctx).TracerProvider().Tracer(scope).Start(ctx, name, trace.WithTimestamp(at))
	return ctx, Span{span}
}

// Span is a part of a trace that has started.
type Span struct{ span trace.Span }

// End ends the span now, as failed if err is not nil. The args are keys and
// values, as on a log line.
func (s Span) End(err error, args ...any) { s.end(time.Now(), err, args) }

func (s Span) end(at time.Time, err error, args []any) {
	s.span.SetAttributes(attributes(args)...)
	if err != nil {
		s.span.SetStatus(codes.Error, "")
	} else {
		s.span.SetStatus(codes.Ok, "")
	}
	s.span.End(trace.WithTimestamp(at))
}

func attributes(args []any) []attribute.KeyValue {
	var out []attribute.KeyValue
	for i := 0; i+1 < len(args); i += 2 {
		name, _ := args[i].(string)
		if !slices.Contains(keys, name) {
			continue
		}
		key := attribute.Key(name)
		switch v := args[i+1].(type) {
		case int:
			out = append(out, key.Int(v))
		case int64:
			out = append(out, key.Int64(v))
		case bool:
			out = append(out, key.Bool(v))
		default:
			out = append(out, key.String(fmt.Sprint(v)))
		}
	}
	return out
}

type traceIDKey struct{}

// ids gives a trace the ID that its context holds.
type ids struct{}

func (g ids) NewIDs(ctx context.Context) (trace.TraceID, trace.SpanID) {
	id, ok := ctx.Value(traceIDKey{}).(trace.TraceID)
	if !ok {
		_, _ = rand.Read(id[:])
	}
	return id, g.NewSpanID(ctx, id)
}

func (ids) NewSpanID(context.Context, trace.TraceID) trace.SpanID {
	var id trace.SpanID
	_, _ = rand.Read(id[:])
	return id
}
