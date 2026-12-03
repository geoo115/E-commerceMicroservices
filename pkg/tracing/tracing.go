// Package tracing configures OpenTelemetry distributed tracing over OTLP gRPC.
package tracing

import (
	"context"
	"log/slog"
	"os"
	"strconv"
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
// Sampling ratio is controlled via OTEL_TRACES_SAMPLER_ARG (0.0–1.0, default 1.0) using
// ParentBased(TraceIDRatioBased) so high-RPS clusters can cap tracing overhead cleanly.
// When OTEL_EXPORTER_OTLP_ENDPOINT is unset, it installs W3C propagators and returns a no-op shutdown.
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

	ratio := parseSampleRatio(os.Getenv("OTEL_TRACES_SAMPLER_ARG"))
	sampler := sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sampler),
	)
	otel.SetTracerProvider(tp)
	log.Info("OpenTelemetry tracing enabled", "service", serviceName, "endpoint", endpoint, "sample_ratio", ratio)

	return func(shutdownCtx context.Context) {
		c, cancel := context.WithTimeout(context.WithoutCancel(shutdownCtx), 5*time.Second)
		defer cancel()
		if err := tp.Shutdown(c); err != nil {
			log.Warn("failed to flush traces on shutdown", "error", err)
		}
	}
}

func parseSampleRatio(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1.0
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 1.0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
