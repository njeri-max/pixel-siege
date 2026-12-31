// Package telemetry shows what is going on inside. It has two views: metrics say
// how the whole system is doing, and traces follow a single request through it.
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// Start serves metrics on addr, unless it is empty, and sends traces to the
// address in OTEL_EXPORTER_OTLP_ENDPOINT, if there is one. Neither can stop the
// game: if nobody is looking, the data is dropped. stop sends what is left.
func Start(service, addr string) (stop func()) {
	if addr != "" {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", promhttp.Handler())
		srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				slog.Error("no metrics", "err", err)
			}
		}()
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" {
		return func() {}
	}
	exp, err := otlptracegrpc.New(context.Background(), otlptracegrpc.WithInsecure(),
		otlptracegrpc.WithRetry(otlptracegrpc.RetryConfig{Enabled: false}), otlptracegrpc.WithTimeout(2*time.Second),
		otlptracegrpc.WithDialOption(grpc.WithDisableServiceConfig()))
	if err != nil {
		slog.Error("no traces", "err", err)
		return func() {}
	}
	host, _ := os.Hostname()
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(2*time.Second)),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", service), attribute.String("service.instance.id", host))))
	otel.SetTracerProvider(tp)
	var once sync.Once // the tracing screen is optional, so one complaint is enough
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		once.Do(func() { slog.Info("nobody is collecting traces", "err", err) })
	}))
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		tp.Shutdown(ctx)
	}
}

var (
	tracer = otel.Tracer("pixel-siege")
	format = propagation.TraceContext{}
)

// Begin starts a new trace.
func Begin(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return tracer.Start(ctx, name, trace.WithAttributes(attrs...))
}

// Step adds a step to the trace in ctx. Without one it does nothing, so that only
// the requests we chose to follow cost anything.
func Step(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !trace.SpanContextFromContext(ctx).IsSampled() {
		return ctx, trace.SpanFromContext(context.Background())
	}
	return tracer.Start(ctx, name, trace.WithAttributes(attrs...))
}

// End finishes a step and notes whether it failed.
func End(s trace.Span, err error) {
	if err != nil {
		s.SetStatus(otelcodes.Error, err.Error())
	}
	s.End()
}

// Pack turns the trace in ctx into text that can travel in a message or wait in a
// database, and Unpack continues it on the other side.
func Pack(ctx context.Context) string {
	c := propagation.MapCarrier{}
	format.Inject(ctx, c)
	return c["traceparent"]
}

func Unpack(ctx context.Context, s string) context.Context {
	if s == "" {
		return ctx
	}
	return format.Extract(ctx, propagation.MapCarrier{"traceparent": s})
}

// Client and Server carry traces over ordinary gRPC calls.
func Client(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, call grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if s := Pack(ctx); s != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "traceparent", s)
	}
	return call(ctx, method, req, reply, cc, opts...)
}

func Server(ctx context.Context, req any, info *grpc.UnaryServerInfo, handle grpc.UnaryHandler) (any, error) {
	if s := metadata.ValueFromIncomingContext(ctx, "traceparent"); len(s) > 0 {
		ctx = Unpack(ctx, s[0])
	}
	ctx, span := Step(ctx, info.FullMethod)
	reply, err := handle(ctx, req)
	End(span, err)
	return reply, err
}
