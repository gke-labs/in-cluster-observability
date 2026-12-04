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

package traceexplorer

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleOTLPTracesJSON = `{
  "resourceSpans": [
    {
      "resource": {
        "attributes": [
          { "key": "service.name", "value": { "stringValue": "test-client" } },
          { "key": "k8s.namespace.name", "value": { "stringValue": "default" } }
        ]
      },
      "scopeSpans": [
        {
          "scope": { "name": "go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp" },
          "spans": [
            {
              "traceId": "000102030405060708090a0b0c0d0e0f",
              "spanId": "1111111111111111",
              "name": "HTTP GET",
              "kind": "SPAN_KIND_CLIENT",
              "startTimeUnixNano": "1700000000000000000",
              "endTimeUnixNano": "1700000000012000000",
              "attributes": [
                { "key": "http.request.method", "value": { "stringValue": "GET" } },
                { "key": "http.response.status_code", "value": { "intValue": "200" } },
                { "key": "retry", "value": { "boolValue": false } },
                { "key": "sample.rate", "value": { "doubleValue": 1.0 } },
                { "key": "tags", "value": { "arrayValue": { "values": [{ "stringValue": "e2e" }] } } }
              ],
              "status": { "code": "STATUS_CODE_OK" }
            },
            {
              "traceId": "000102030405060708090a0b0c0d0e0f",
              "spanId": "1111111111111111",
              "name": "HTTP GET",
              "kind": "SPAN_KIND_CLIENT",
              "startTimeUnixNano": "1700000000000000000",
              "endTimeUnixNano": "1700000000012000000",
              "status": { "code": "STATUS_CODE_OK" }
            },
            {
              "traceId": "ff0102030405060708090a0b0c0d0e0f",
              "spanId": "3333333333333333",
              "name": "HTTP GET",
              "kind": "SPAN_KIND_CLIENT",
              "startTimeUnixNano": "1700000001000000000",
              "endTimeUnixNano": "1700000001060000000",
              "attributes": [
                { "key": "http.response.status_code", "value": { "intValue": "503" } }
              ],
              "status": { "code": "STATUS_CODE_ERROR", "message": "upstream unavailable" }
            }
          ]
        }
      ]
    },
    {
      "resource": {
        "attributes": [
          { "key": "service.name", "value": { "stringValue": "test-app" } }
        ]
      },
      "scopeSpans": [
        {
          "scope": { "name": "test-app" },
          "spans": [
            {
              "traceId": "000102030405060708090a0b0c0d0e0f",
              "spanId": "2222222222222222",
              "parentSpanId": "1111111111111111",
              "name": "GET /hello",
              "kind": "SPAN_KIND_SERVER",
              "startTimeUnixNano": "1700000000002000000",
              "endTimeUnixNano": "1700000000010000000",
              "events": [
                {
                  "timeUnixNano": "1700000000005000000",
                  "name": "db.query",
                  "attributes": [
                    { "key": "rows", "value": { "intValue": "3" } }
                  ]
                }
              ],
              "status": { "code": "STATUS_CODE_OK" }
            },
            {
              "traceId": "ff0102030405060708090a0b0c0d0e0f",
              "spanId": "4444444444444444",
              "parentSpanId": "3333333333333333",
              "name": "GET /hello",
              "kind": "SPAN_KIND_SERVER",
              "startTimeUnixNano": "1700000001005000000",
              "endTimeUnixNano": "1700000001055000000",
              "status": { "code": "STATUS_CODE_ERROR", "message": "db timeout" }
            }
          ]
        }
      ]
    }
  ]
}`

func TestExportBundleAndAnalyses(t *testing.T) {
	outDir := t.TempDir()
	inPath := filepath.Join(t.TempDir(), "traces.json")
	if err := os.WriteFile(inPath, []byte(sampleOTLPTracesJSON), 0o644); err != nil {
		t.Fatalf("write input: %v", err)
	}

	bundle, analyses, err := ExportFile(inPath, outDir)
	if err != nil {
		t.Fatalf("ExportFile failed: %v", err)
	}

	if bundle.TraceCount != 2 || bundle.SpanCount != 4 {
		t.Fatalf("expected 2 traces and 4 deduplicated spans, got %d traces and %d spans", bundle.TraceCount, bundle.SpanCount)
	}
	if len(bundle.Services) != 2 || bundle.Services[0] != "test-app" || bundle.Services[1] != "test-client" {
		t.Fatalf("unexpected services list: %v", bundle.Services)
	}

	// Verify emitted static files exist and parse cleanly.
	htmlBytes, err := os.ReadFile(filepath.Join(outDir, "index.html"))
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(htmlBytes)
	if strings.Contains(html, "https://") || strings.Contains(html, "http://") {
		t.Fatalf("index.html must not reference external CDN URLs")
	}
	for _, needle := range []string{"URLSearchParams", "file-input", "drop", "traces.json"} {
		if !strings.Contains(html, needle) {
			t.Fatalf("index.html missing expected feature hook %q", needle)
		}
	}

	var diskBundle Bundle
	readJSONFile(t, filepath.Join(outDir, "traces.json"), &diskBundle)
	if diskBundle.TraceCount != 2 || diskBundle.SpanCount != 4 {
		t.Fatalf("disk traces.json mismatch: %+v", diskBundle)
	}
	// Traces are ordered newest first.
	slowTrace := diskBundle.Traces[0]
	fastTrace := diskBundle.Traces[1]
	if slowTrace.TraceID != "ff0102030405060708090a0b0c0d0e0f" || slowTrace.DurationMs != 60 || !slowTrace.HasError || slowTrace.ErrorCount != 2 {
		t.Fatalf("unexpected slow error trace: %+v", slowTrace)
	}
	if fastTrace.TraceID != "000102030405060708090a0b0c0d0e0f" || fastTrace.DurationMs != 12 || fastTrace.HasError {
		t.Fatalf("unexpected fast trace: %+v", fastTrace)
	}
	if fastTrace.RootService != "test-client" || fastTrace.RootOperation != "HTTP GET" {
		t.Fatalf("unexpected root span summary: %s / %s", fastTrace.RootService, fastTrace.RootOperation)
	}
	if len(fastTrace.Spans) != 2 || fastTrace.Spans[1].ParentSpanID != "1111111111111111" {
		t.Fatalf("unexpected parent-child span linkage: %+v", fastTrace.Spans)
	}
	if len(fastTrace.Spans[1].Events) != 1 || fastTrace.Spans[1].Events[0].Name != "db.query" {
		t.Fatalf("expected span event db.query, got %+v", fastTrace.Spans[1].Events)
	}
	if got := fastTrace.Spans[0].Attributes["http.request.method"]; got != "GET" {
		t.Fatalf("expected attribute http.request.method=GET, got %v", got)
	}

	var svcSummary ServiceSummary
	readJSONFile(t, filepath.Join(outDir, "analyses", "services.json"), &svcSummary)
	if svcSummary.TotalTraces != 2 || svcSummary.TotalSpans != 4 || svcSummary.TotalErrors != 2 {
		t.Fatalf("unexpected service summary totals: %+v", svcSummary)
	}
	if len(svcSummary.Services) != 2 || len(svcSummary.Operations) != 2 {
		t.Fatalf("expected 2 services and 2 operations, got %+v", svcSummary)
	}
	if svcSummary.Services[0].Service != "test-app" || svcSummary.Services[0].ErrorCount != 1 || svcSummary.Services[0].ErrorRate != 0.5 {
		t.Fatalf("unexpected test-app stats: %+v", svcSummary.Services[0])
	}

	var latSummary LatencySummary
	readJSONFile(t, filepath.Join(outDir, "analyses", "latency.json"), &latSummary)
	if latSummary.TraceCount != 2 || latSummary.MinMs != 12 || latSummary.MaxMs != 60 || latSummary.AvgMs != 36 {
		t.Fatalf("unexpected latency stats: %+v", latSummary)
	}
	if len(latSummary.SlowestTraces) != 2 || latSummary.SlowestTraces[0].TraceID != slowTrace.TraceID {
		t.Fatalf("unexpected slowest traces: %+v", latSummary.SlowestTraces)
	}
	bucketCounts := make(map[string]int)
	for _, b := range latSummary.Buckets {
		bucketCounts[b.Label] = b.Count
	}
	if bucketCounts["5-25ms"] != 1 || bucketCounts["25-100ms"] != 1 {
		t.Fatalf("unexpected latency bucket counts: %v", bucketCounts)
	}

	var errSummary ErrorSummary
	readJSONFile(t, filepath.Join(outDir, "analyses", "errors.json"), &errSummary)
	if errSummary.ErrorTraceCount != 1 || errSummary.ErrorSpanCount != 2 {
		t.Fatalf("unexpected error summary counts: %+v", errSummary)
	}
	if len(errSummary.ByOperation) != 2 || len(errSummary.ErrorTraces) != 1 {
		t.Fatalf("unexpected error breakdown: %+v", errSummary)
	}
	if errSummary.ErrorTraces[0].SampleMessage != "upstream unavailable" {
		t.Fatalf("expected sample error message, got %q", errSummary.ErrorTraces[0].SampleMessage)
	}
	if analyses.Errors.ErrorSpanCount != errSummary.ErrorSpanCount {
		t.Fatalf("returned analyses should match disk analyses")
	}

	// Verify file:// fallback bundle.js wraps valid JSON.
	jsBytes, err := os.ReadFile(filepath.Join(outDir, "bundle.js"))
	if err != nil {
		t.Fatalf("read bundle.js: %v", err)
	}
	js := strings.TrimSpace(string(jsBytes))
	if !strings.HasPrefix(js, "window.__TRACE_EXPLORER_BUNDLE__=") || !strings.HasSuffix(js, ";") {
		t.Fatalf("unexpected bundle.js wrapper")
	}
	payload := strings.TrimSuffix(strings.TrimPrefix(js, "window.__TRACE_EXPLORER_BUNDLE__="), ";")
	var embedded struct {
		Bundle   Bundle   `json:"bundle"`
		Analyses Analyses `json:"analyses"`
	}
	if err := json.Unmarshal([]byte(payload), &embedded); err != nil {
		t.Fatalf("bundle.js payload is not valid JSON: %v", err)
	}
	if embedded.Bundle.TraceCount != 2 || embedded.Analyses.Errors.ErrorSpanCount != 2 {
		t.Fatalf("unexpected embedded bundle.js contents: %+v", embedded)
	}
}

func TestParseOTLPJSONVariants(t *testing.T) {
	tidBytes, err := hex.DecodeString("0a0b0c0d0e0f10111213141516171819")
	if err != nil {
		t.Fatalf("decode trace id hex: %v", err)
	}
	sidBytes, err := hex.DecodeString("a1b2c3d4e5f60708")
	if err != nil {
		t.Fatalf("decode span id hex: %v", err)
	}
	tidB64 := base64.StdEncoding.EncodeToString(tidBytes)
	sidB64 := base64.StdEncoding.EncodeToString(sidBytes)

	// NDJSON with base64 IDs, numeric enums, numeric timestamps, and missing service.name.
	ndjson := strings.Join([]string{
		`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + tidB64 + `","spanId":"` + sidB64 + `","name":"op1","kind":2,"startTimeUnixNano":1700000000000000000,"endTimeUnixNano":1700000000004000000,"status":{"code":2,"message":"boom"}}]}]}]}`,
		`{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"svc-b"}}]},"scopeSpans":[{"spans":[{"traceId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","spanId":"bbbbbbbbbbbbbbbb","name":"op2","kind":1,"startTimeUnixNano":"1700000002000000000","endTimeUnixNano":"1700000002001000000"}]}]}]}`,
	}, string(rune(10)))

	bundle, err := ParseOTLPJSON([]byte(ndjson))
	if err != nil {
		t.Fatalf("ParseOTLPJSON failed: %v", err)
	}
	if bundle.TraceCount != 2 || bundle.SpanCount != 2 {
		t.Fatalf("expected 2 traces and 2 spans, got %d / %d", bundle.TraceCount, bundle.SpanCount)
	}
	// Trace at t=1700000000 is second (older).
	older := bundle.Traces[1]
	if older.TraceID != "0a0b0c0d0e0f10111213141516171819" || older.Spans[0].SpanID != "a1b2c3d4e5f60708" {
		t.Fatalf("base64 IDs not decoded to lowercase hex: trace=%s span=%s", older.TraceID, older.Spans[0].SpanID)
	}
	if older.RootService != "unknown" || older.Spans[0].Kind != "SERVER" || older.Spans[0].Status != "ERROR" || older.DurationMs != 4 {
		t.Fatalf("unexpected decoded span fields: %+v", older.Spans[0])
	}

	emptyBundle, err := ParseOTLPJSON([]byte("   "))
	if err != nil {
		t.Fatalf("empty input should succeed: %v", err)
	}
	if emptyBundle.TraceCount != 0 || emptyBundle.SpanCount != 0 {
		t.Fatalf("expected empty bundle, got %+v", emptyBundle)
	}

	if _, err := ParseOTLPJSON([]byte("{invalid json")); err == nil {
		t.Fatalf("expected error for invalid JSON")
	}
}

func readJSONFile(t *testing.T, path string, dst any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
}
