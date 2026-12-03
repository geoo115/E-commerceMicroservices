// Package tracing configures OpenTelemetry distributed tracing over OTLP gRPC.
package tracing

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// Init sets up the global OpenTelemetry TracerProvider when OTEL_EXPORTER_OTLP_ENDPOINT is set.
// When unset, it installs W3C propagators and returns a no-op shutdown function.
func Init(ctx context.Context, serviceName string, log *slog.Logger) func(context.Context) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if endpoint == "" {
		return func(context.Context) {}
	}
	endpoint = strings.TrimPrefix(strings.TrimPrefix(endpoint, "http://"), "https://")

	exp, err := otlptracegrpc.New(ctx,
		otlptracegrpc.WithEndpoint(endpoint),
		otlptracegrpc.WithInsecure(),
	)
	if err != nil {
		log.Warn("tracing disabled: failed to create OTLP exporter", "endpoint", endpoint, "error", err)
		return func(context.Context) {}
	}

	res := resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(serviceName),
	)

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	otel.SetTracerProvider(tp)
	log.Info("OpenTelemetry tracing enabled", "service", serviceName, "endpoint", endpoint)

	return func(shutdownCtx context.Context) {
		c, cancel := context.WithTimeout(context.WithoutCancel(shutdownCtx), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(c); err != nil {
			log.Warn("failed to flush traces on shutdown", "error", err)
		}
	}
}
