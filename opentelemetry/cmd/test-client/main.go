// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
)

func main() {
	target := flag.String("target", "http://test-app:8080", "Target URL")
	qps := flag.Int("qps", 10, "Requests per second")
	endpoint := flag.String("endpoint", "opentelemetry-node-agent.observability-system:4317", "OTLP endpoint")
	traceSampleRate := flag.Float64("trace-sample-rate", 0.05, "Trace sampling ratio between 0 and 1")
	flag.Parse()

	if *qps <= 0 {
		log.Fatal("qps must be greater than 0")
	}
	if *traceSampleRate < 0 || *traceSampleRate > 1 {
		log.Fatal("trace-sample-rate must be between 0 and 1")
	}

	podName := os.Getenv("POD_NAME")
	if podName == "" {
		podName = "test-client-pod"
	}
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		namespace = "default"
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceNameKey.String("test-client"),
			semconv.K8SPodNameKey.String(podName),
			semconv.K8SNamespaceNameKey.String(namespace),
		),
	)
	if err != nil {
		log.Fatalf("failed to create resource: %v", err)
	}

	traceExporter, err := otlptracegrpc.New(ctx,
		otlptracegrpc.WithInsecure(),
		otlptracegrpc.WithEndpoint(*endpoint),
	)
	if err != nil {
		log.Fatalf("failed to create trace exporter: %v", err)
	}

	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(*traceSampleRate))),
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(traceExporter, sdktrace.WithBatchTimeout(2*time.Second)),
	)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tracerProvider.Shutdown(shutdownCtx); err != nil {
			log.Printf("failed to shut down tracer provider: %v", err)
		}
	}()
	otel.SetTracerProvider(tracerProvider)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	httpClient := &http.Client{
		Transport: otelhttp.NewTransport(http.DefaultTransport),
		Timeout:   5 * time.Second,
	}

	interval := time.Second / time.Duration(*qps)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	log.Printf("Starting test-client, targeting %s at %d QPS (OTLP endpoint %s, sample rate %.2f)", *target, *qps, *endpoint, *traceSampleRate)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			go func() {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, *target, nil)
				if err != nil {
					log.Printf("Error creating request: %v", err)
					return
				}
				resp, err := httpClient.Do(req)
				if err != nil {
					log.Printf("Error sending request: %v", err)
					return
				}
				if _, err := io.Copy(io.Discard, resp.Body); err != nil {
					log.Printf("Error reading response body: %v", err)
				}
				resp.Body.Close()
			}()
		}
	}
}
