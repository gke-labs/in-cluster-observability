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

package capture_test

import (
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/gke-labs/in-cluster-observability/pkg/capture"
)

func TestNewPromMeterProvider_PreservesMetricNames(t *testing.T) {
	mp, reg, _, err := capture.NewPromMeterProvider()
	if err != nil {
		t.Fatalf("NewPromMeterProvider: %v", err)
	}
	defer func() { _ = mp.Shutdown(t.Context()) }()

	ctx := t.Context()

	m, err := capture.NewMetrics(mp)
	if err != nil {
		t.Fatalf("NewMetrics: %v", err)
	}
	m.EventsTotal.Add(ctx, 3)
	m.ActivePIDs.Add(ctx, 2)

	meter := mp.Meter("test/prom")

	// Counter without _total suffix and with a unit: neither _bytes nor _total should be appended.
	bytesCounter, err := meter.Int64Counter("ollie_test_bytes", metric.WithUnit("By"))
	if err != nil {
		t.Fatalf("Int64Counter: %v", err)
	}
	bytesCounter.Add(ctx, 128, metric.WithAttributes(attribute.String("http.method", "GET")))

	// Gauge with unit "1": _ratio must not be appended.
	ratioGauge, err := meter.Float64Gauge("ollie_agent_up", metric.WithUnit("1"))
	if err != nil {
		t.Fatalf("Float64Gauge: %v", err)
	}
	ratioGauge.Record(ctx, 1)

	// Dotted histogram with unit "s": dots become underscores and _seconds must not be appended.
	durHist, err := meter.Float64Histogram("ollie.request.duration", metric.WithUnit("s"))
	if err != nil {
		t.Fatalf("Float64Histogram: %v", err)
	}
	durHist.Record(ctx, 0.25)

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}

	var gotOllieNames []string
	byName := make(map[string][]string, len(families))
	for _, mf := range families {
		name := mf.GetName()
		if name == "target_info" {
			t.Fatalf("unexpected target_info metric exported")
		}
		if strings.HasPrefix(name, "ollie_") {
			gotOllieNames = append(gotOllieNames, name)
		}
		var labelNames []string
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if strings.HasPrefix(lp.GetName(), "otel_scope_") {
					t.Errorf("metric %q has unexpected scope label %q", name, lp.GetName())
				}
				labelNames = append(labelNames, lp.GetName())
			}
		}
		byName[name] = labelNames
	}

	wantNames := []string{
		"ollie_agent_up",
		"ollie_capture_active_pids",
		"ollie_capture_events_total",
		"ollie_request_duration",
		"ollie_test_bytes",
	}
	slices.Sort(gotOllieNames)
	if !slices.Equal(gotOllieNames, wantNames) {
		t.Fatalf("exported ollie metric names = %v, want %v", gotOllieNames, wantNames)
	}

	if labels := byName["ollie_test_bytes"]; !slices.Equal(labels, []string{"http_method"}) {
		t.Errorf("ollie_test_bytes labels = %v, want [http_method]", labels)
	}
}
