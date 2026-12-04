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
	"bytes"
	"cmp"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

//go:embed ui/index.html
var indexHTML []byte

// Bundle is the normalized trace JSON format consumed by the static trace explorer.
type Bundle struct {
	SchemaVersion string   `json:"schemaVersion"`
	TraceCount    int      `json:"traceCount"`
	SpanCount     int      `json:"spanCount"`
	Services      []string `json:"services"`
	Traces        []Trace  `json:"traces"`
}

// Trace is a single normalized trace with deterministically ordered spans.
type Trace struct {
	TraceID       string   `json:"traceId"`
	RootService   string   `json:"rootService"`
	RootOperation string   `json:"rootOperation"`
	StartTimeNano int64    `json:"startTimeUnixNano"`
	EndTimeNano   int64    `json:"endTimeUnixNano"`
	DurationMs    float64  `json:"durationMs"`
	SpanCount     int      `json:"spanCount"`
	Services      []string `json:"services"`
	HasError      bool     `json:"hasError"`
	ErrorCount    int      `json:"errorCount"`
	Spans         []Span   `json:"spans"`
}

// Span is a single normalized OpenTelemetry span.
type Span struct {
	TraceID            string         `json:"traceId"`
	SpanID             string         `json:"spanId"`
	ParentSpanID       string         `json:"parentSpanId,omitempty"`
	Service            string         `json:"service"`
	Name               string         `json:"name"`
	Kind               string         `json:"kind"`
	StartTimeNano      int64          `json:"startTimeUnixNano"`
	EndTimeNano        int64          `json:"endTimeUnixNano"`
	DurationMs         float64        `json:"durationMs"`
	Status             string         `json:"status"`
	StatusMessage      string         `json:"statusMessage,omitempty"`
	Scope              string         `json:"scope,omitempty"`
	Attributes         map[string]any `json:"attributes,omitempty"`
	ResourceAttributes map[string]any `json:"resourceAttributes,omitempty"`
	Events             []SpanEvent    `json:"events,omitempty"`
}

// SpanEvent is a normalized span event.
type SpanEvent struct {
	TimeNano   int64          `json:"timeUnixNano"`
	Name       string         `json:"name"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

// Analyses holds all canned analysis summaries derived from a trace bundle.
type Analyses struct {
	Services ServiceSummary `json:"services"`
	Latency  LatencySummary `json:"latency"`
	Errors   ErrorSummary   `json:"errors"`
}

// ServiceSummary summarizes spans, traces, errors, and latencies by service and operation.
type ServiceSummary struct {
	TotalTraces int              `json:"totalTraces"`
	TotalSpans  int              `json:"totalSpans"`
	TotalErrors int              `json:"totalErrors"`
	Services    []OperationStats `json:"services"`
	Operations  []OperationStats `json:"operations"`
}

// OperationStats holds aggregate metrics for a service or (service, operation) pair.
type OperationStats struct {
	Service       string  `json:"service"`
	Operation     string  `json:"operation,omitempty"`
	SpanCount     int     `json:"spanCount"`
	TraceCount    int     `json:"traceCount,omitempty"`
	ErrorCount    int     `json:"errorCount"`
	ErrorRate     float64 `json:"errorRate"`
	AvgDurationMs float64 `json:"avgDurationMs"`
	P95DurationMs float64 `json:"p95DurationMs"`
	MaxDurationMs float64 `json:"maxDurationMs"`
}

// LatencySummary summarizes trace-level latency percentiles, buckets, and slowest traces.
type LatencySummary struct {
	TraceCount    int             `json:"traceCount"`
	AvgMs         float64         `json:"avgMs"`
	MinMs         float64         `json:"minMs"`
	P50Ms         float64         `json:"p50Ms"`
	P90Ms         float64         `json:"p90Ms"`
	P95Ms         float64         `json:"p95Ms"`
	P99Ms         float64         `json:"p99Ms"`
	MaxMs         float64         `json:"maxMs"`
	Buckets       []LatencyBucket `json:"buckets"`
	SlowestTraces []TraceRef      `json:"slowestTraces"`
}

// LatencyBucket counts traces in a millisecond duration range.
type LatencyBucket struct {
	Label string  `json:"label"`
	MinMs float64 `json:"minMs"`
	MaxMs float64 `json:"maxMs,omitempty"`
	Count int     `json:"count"`
}

// TraceRef identifies a trace in summary lists.
type TraceRef struct {
	TraceID       string  `json:"traceId"`
	RootService   string  `json:"rootService"`
	RootOperation string  `json:"rootOperation"`
	DurationMs    float64 `json:"durationMs"`
	SpanCount     int     `json:"spanCount"`
	HasError      bool    `json:"hasError"`
	ErrorCount    int     `json:"errorCount,omitempty"`
	SampleMessage string  `json:"sampleMessage,omitempty"`
}

// ErrorSummary summarizes error counts and erroring traces.
type ErrorSummary struct {
	ErrorTraceCount int          `json:"errorTraceCount"`
	ErrorSpanCount  int          `json:"errorSpanCount"`
	TotalTraceCount int          `json:"totalTraceCount"`
	TotalSpanCount  int          `json:"totalSpanCount"`
	ByOperation     []ErrorGroup `json:"byOperation"`
	ErrorTraces     []TraceRef   `json:"errorTraces"`
}

// ErrorGroup aggregates error counts for a (service, operation) pair.
type ErrorGroup struct {
	Service       string `json:"service"`
	Operation     string `json:"operation"`
	ErrorCount    int    `json:"errorCount"`
	SampleMessage string `json:"sampleMessage,omitempty"`
}

// ExportFile reads an OTLP/JSON trace artifact and writes a self-contained static explorer directory.
func ExportFile(inputPath, outDir string) (*Bundle, *Analyses, error) {
	data, err := os.ReadFile(inputPath)
	if err != nil {
		return nil, nil, fmt.Errorf("read input %s: %w", inputPath, err)
	}
	return Export(data, outDir)
}

// Export converts OTLP/JSON trace bytes into a self-contained static directory containing
// index.html, normalized traces.json, canned analyses/*.json, and a file:// fallback bundle.js.
func Export(data []byte, outDir string) (*Bundle, *Analyses, error) {
	bundle, err := ParseOTLPJSON(data)
	if err != nil {
		return nil, nil, err
	}
	analyses := BuildAnalyses(bundle)
	if err := WriteDir(outDir, bundle, analyses); err != nil {
		return nil, nil, err
	}
	return bundle, analyses, nil
}

// WriteDir writes index.html, traces.json, analyses/*.json, and bundle.js into outDir.
func WriteDir(outDir string, bundle *Bundle, analyses *Analyses) error {
	analysesDir := filepath.Join(outDir, "analyses")
	if err := os.MkdirAll(analysesDir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "index.html"), indexHTML, 0o644); err != nil {
		return fmt.Errorf("write index.html: %w", err)
	}
	for path, val := range map[string]any{
		filepath.Join(outDir, "traces.json"):        bundle,
		filepath.Join(analysesDir, "services.json"): analyses.Services,
		filepath.Join(analysesDir, "latency.json"):  analyses.Latency,
		filepath.Join(analysesDir, "errors.json"):   analyses.Errors,
	} {
		raw, err := json.MarshalIndent(val, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal %s: %w", path, err)
		}
		if err := os.WriteFile(path, fmt.Appendln(raw), 0o644); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
	}
	embedded, err := json.Marshal(struct {
		Bundle   *Bundle   `json:"bundle"`
		Analyses *Analyses `json:"analyses"`
	}{Bundle: bundle, Analyses: analyses})
	if err != nil {
		return fmt.Errorf("marshal bundle.js: %w", err)
	}
	js := append([]byte("window.__TRACE_EXPLORER_BUNDLE__="), embedded...)
	if err := os.WriteFile(filepath.Join(outDir, "bundle.js"), fmt.Appendln(append(js, ';')), 0o644); err != nil {
		return fmt.Errorf("write bundle.js: %w", err)
	}
	return nil
}

type otlpKV struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string         `json:"stringValue"`
	BoolValue   *bool           `json:"boolValue"`
	IntValue    json.RawMessage `json:"intValue"`
	DoubleValue *float64        `json:"doubleValue"`
	BytesValue  *string         `json:"bytesValue"`
	ArrayValue  *struct {
		Values []otlpAnyValue `json:"values"`
	} `json:"arrayValue"`
	KVListValue *struct {
		Values []otlpKV `json:"values"`
	} `json:"kvlistValue"`
}

type otlpDoc struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []otlpKV `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Scope struct {
				Name string `json:"name"`
			} `json:"scope"`
			Spans []otlpSpan `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

type otlpSpan struct {
	TraceID           string          `json:"traceId"`
	SpanID            string          `json:"spanId"`
	ParentSpanID      string          `json:"parentSpanId"`
	Name              string          `json:"name"`
	Kind              json.RawMessage `json:"kind"`
	StartTimeUnixNano json.RawMessage `json:"startTimeUnixNano"`
	EndTimeUnixNano   json.RawMessage `json:"endTimeUnixNano"`
	Attributes        []otlpKV        `json:"attributes"`
	Events            []otlpEvent     `json:"events"`
	Status            struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	} `json:"status"`
}

type otlpEvent struct {
	TimeUnixNano json.RawMessage `json:"timeUnixNano"`
	Name         string          `json:"name"`
	Attributes   []otlpKV        `json:"attributes"`
}

// ParseOTLPJSON parses one or more OTLP/JSON ExportTraceServiceRequest documents into a normalized Bundle.
func ParseOTLPJSON(data []byte) (*Bundle, error) {
	docs, err := decodeOTLPDocs(data)
	if err != nil {
		return nil, err
	}

	byTrace := make(map[string][]Span)
	seenSpans := make(map[string]struct{})
	allServices := make(map[string]struct{})

	for _, doc := range docs {
		for _, rs := range doc.ResourceSpans {
			resAttrs, err := decodeAttrs(rs.Resource.Attributes)
			if err != nil {
				return nil, fmt.Errorf("decode resource attributes: %w", err)
			}
			svc, _ := resAttrs["service.name"].(string)
			if svc == "" {
				svc = "unknown"
			}
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					span, err := convertOTLPSpan(sp, svc, ss.Scope.Name, resAttrs)
					if err != nil {
						return nil, err
					}
					if span.TraceID == "" || span.SpanID == "" {
						continue
					}
					key := span.TraceID + ":" + span.SpanID
					if _, dup := seenSpans[key]; dup {
						continue
					}
					seenSpans[key] = struct{}{}
					allServices[svc] = struct{}{}
					byTrace[span.TraceID] = append(byTrace[span.TraceID], span)
				}
			}
		}
	}

	traces, totalSpans := buildTraces(byTrace)
	return &Bundle{
		SchemaVersion: "v1",
		TraceCount:    len(traces),
		SpanCount:     totalSpans,
		Services:      slices.Sorted(maps.Keys(allServices)),
		Traces:        traces,
	}, nil
}

func buildTraces(byTrace map[string][]Span) ([]Trace, int) {
	traces := make([]Trace, 0, len(byTrace))
	totalSpans := 0
	for traceID, spans := range byTrace {
		slices.SortFunc(spans, func(a, b Span) int {
			return cmp.Or(cmp.Compare(a.StartTimeNano, b.StartTimeNano), cmp.Compare(a.SpanID, b.SpanID))
		})
		totalSpans += len(spans)
		traces = append(traces, buildTrace(traceID, spans))
	}
	slices.SortFunc(traces, func(a, b Trace) int {
		return cmp.Or(cmp.Compare(b.StartTimeNano, a.StartTimeNano), cmp.Compare(a.TraceID, b.TraceID))
	})
	return traces, totalSpans
}

func decodeOTLPDocs(data []byte) ([]otlpDoc, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var docs []otlpDoc
	for {
		var doc otlpDoc
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return docs, nil
		} else if err != nil {
			return nil, fmt.Errorf("decode OTLP trace JSON: %w", err)
		}
		docs = append(docs, doc)
	}
}

func convertOTLPSpan(sp otlpSpan, svc, scope string, resAttrs map[string]any) (Span, error) {
	traceID, err := normalizeID(sp.TraceID)
	if err != nil {
		return Span{}, fmt.Errorf("invalid traceId: %w", err)
	}
	spanID, err := normalizeID(sp.SpanID)
	if err != nil {
		return Span{}, fmt.Errorf("invalid spanId: %w", err)
	}
	parentID, err := normalizeID(sp.ParentSpanID)
	if err != nil {
		return Span{}, fmt.Errorf("invalid parentSpanId: %w", err)
	}
	if traceID == "" || spanID == "" {
		return Span{}, nil
	}
	startNano, err := parseInt64JSON(sp.StartTimeUnixNano)
	if err != nil {
		return Span{}, fmt.Errorf("invalid startTimeUnixNano: %w", err)
	}
	endNano, err := parseInt64JSON(sp.EndTimeUnixNano)
	if err != nil {
		return Span{}, fmt.Errorf("invalid endTimeUnixNano: %w", err)
	}
	kind, err := normalizeEnum(sp.Kind, "SPAN_KIND_", []string{"UNSPECIFIED", "INTERNAL", "SERVER", "CLIENT", "PRODUCER", "CONSUMER"})
	if err != nil {
		return Span{}, fmt.Errorf("invalid span kind: %w", err)
	}
	status, err := normalizeEnum(sp.Status.Code, "STATUS_CODE_", []string{"UNSET", "OK", "ERROR"})
	if err != nil {
		return Span{}, fmt.Errorf("invalid span status: %w", err)
	}
	attrs, err := decodeAttrs(sp.Attributes)
	if err != nil {
		return Span{}, fmt.Errorf("decode span attributes: %w", err)
	}
	events, err := decodeEvents(sp.Events)
	if err != nil {
		return Span{}, err
	}
	return Span{
		TraceID: traceID, SpanID: spanID, ParentSpanID: parentID,
		Service: svc, Name: sp.Name, Kind: kind,
		StartTimeNano: startNano, EndTimeNano: endNano, DurationMs: nanoMs(startNano, endNano),
		Status: status, StatusMessage: sp.Status.Message, Scope: scope,
		Attributes: attrs, ResourceAttributes: resAttrs, Events: events,
	}, nil
}

func decodeEvents(raw []otlpEvent) ([]SpanEvent, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	events := make([]SpanEvent, 0, len(raw))
	for _, ev := range raw {
		ts, err := parseInt64JSON(ev.TimeUnixNano)
		if err != nil {
			return nil, fmt.Errorf("invalid event timeUnixNano: %w", err)
		}
		evAttrs, err := decodeAttrs(ev.Attributes)
		if err != nil {
			return nil, fmt.Errorf("decode event attributes: %w", err)
		}
		events = append(events, SpanEvent{TimeNano: ts, Name: ev.Name, Attributes: evAttrs})
	}
	return events, nil
}

// BuildAnalyses computes the canned service, latency, and error summaries for a Bundle.
func BuildAnalyses(bundle *Bundle) *Analyses {
	return &Analyses{
		Services: buildServiceSummary(bundle),
		Latency:  buildLatencySummary(bundle),
		Errors:   buildErrorSummary(bundle),
	}
}

type spanAgg struct {
	spans, errors int
	traces        map[string]struct{}
	durs          []float64
}

func (a *spanAgg) toStats(svc, op string) OperationStats {
	slices.Sort(a.durs)
	return OperationStats{
		Service: svc, Operation: op, SpanCount: a.spans, TraceCount: len(a.traces),
		ErrorCount: a.errors, ErrorRate: round3(float64(a.errors) / float64(a.spans)),
		AvgDurationMs: avg(a.durs), P95DurationMs: pct(a.durs, 0.95), MaxDurationMs: a.durs[len(a.durs)-1],
	}
}

func buildServiceSummary(bundle *Bundle) ServiceSummary {
	svcAgg := make(map[string]*spanAgg)
	opAgg := make(map[[2]string]*spanAgg)
	totalErrors := 0

	for _, t := range bundle.Traces {
		for _, s := range t.Spans {
			sa := svcAgg[s.Service]
			if sa == nil {
				sa = &spanAgg{traces: make(map[string]struct{})}
				svcAgg[s.Service] = sa
			}
			sa.spans++
			sa.traces[t.TraceID] = struct{}{}
			sa.durs = append(sa.durs, s.DurationMs)

			key := [2]string{s.Service, s.Name}
			oa := opAgg[key]
			if oa == nil {
				oa = &spanAgg{}
				opAgg[key] = oa
			}
			oa.spans++
			oa.durs = append(oa.durs, s.DurationMs)

			if s.Status == "ERROR" {
				sa.errors++
				oa.errors++
				totalErrors++
			}
		}
	}

	services := make([]OperationStats, 0, len(svcAgg))
	for svc, a := range svcAgg {
		services = append(services, a.toStats(svc, ""))
	}
	ops := make([]OperationStats, 0, len(opAgg))
	for key, a := range opAgg {
		ops = append(ops, a.toStats(key[0], key[1]))
	}
	sortOpStats := func(a, b OperationStats) int {
		return cmp.Or(cmp.Compare(b.SpanCount, a.SpanCount), cmp.Compare(a.Service, b.Service), cmp.Compare(a.Operation, b.Operation))
	}
	slices.SortFunc(services, sortOpStats)
	slices.SortFunc(ops, sortOpStats)

	return ServiceSummary{
		TotalTraces: bundle.TraceCount, TotalSpans: bundle.SpanCount, TotalErrors: totalErrors,
		Services: services, Operations: ops,
	}
}

func buildLatencySummary(bundle *Bundle) LatencySummary {
	buckets := []LatencyBucket{
		{Label: "< 1ms", MinMs: 0, MaxMs: 1},
		{Label: "1-5ms", MinMs: 1, MaxMs: 5},
		{Label: "5-25ms", MinMs: 5, MaxMs: 25},
		{Label: "25-100ms", MinMs: 25, MaxMs: 100},
		{Label: "100-500ms", MinMs: 100, MaxMs: 500},
		{Label: ">= 500ms", MinMs: 500},
	}
	traceDurs := make([]float64, 0, len(bundle.Traces))
	slowest := make([]TraceRef, 0, len(bundle.Traces))

	for _, t := range bundle.Traces {
		traceDurs = append(traceDurs, t.DurationMs)
		for i := range buckets {
			if t.DurationMs >= buckets[i].MinMs && (buckets[i].MaxMs == 0 || t.DurationMs < buckets[i].MaxMs) {
				buckets[i].Count++
				break
			}
		}
		slowest = append(slowest, traceRef(t))
	}

	slices.SortFunc(slowest, func(a, b TraceRef) int {
		return cmp.Or(cmp.Compare(b.DurationMs, a.DurationMs), cmp.Compare(a.TraceID, b.TraceID))
	})
	if len(slowest) > 10 {
		slowest = slowest[:10]
	}

	slices.Sort(traceDurs)
	lat := LatencySummary{TraceCount: len(traceDurs), Buckets: buckets, SlowestTraces: slowest}
	if len(traceDurs) > 0 {
		lat.AvgMs, lat.MinMs, lat.MaxMs = avg(traceDurs), traceDurs[0], traceDurs[len(traceDurs)-1]
		lat.P50Ms, lat.P90Ms, lat.P95Ms, lat.P99Ms = pct(traceDurs, 0.50), pct(traceDurs, 0.90), pct(traceDurs, 0.95), pct(traceDurs, 0.99)
	}
	return lat
}

func buildErrorSummary(bundle *Bundle) ErrorSummary {
	byOp := make(map[[2]string]*ErrorGroup)
	errTraces := make([]TraceRef, 0)
	totalErrors := 0

	for _, t := range bundle.Traces {
		for _, s := range t.Spans {
			if s.Status != "ERROR" {
				continue
			}
			totalErrors++
			key := [2]string{s.Service, s.Name}
			g := byOp[key]
			if g == nil {
				g = &ErrorGroup{Service: s.Service, Operation: s.Name}
				byOp[key] = g
			}
			g.ErrorCount++
			if g.SampleMessage == "" {
				g.SampleMessage = s.StatusMessage
			}
		}
		if t.HasError {
			errTraces = append(errTraces, traceRef(t))
		}
	}

	errGroups := make([]ErrorGroup, 0, len(byOp))
	for _, g := range byOp {
		errGroups = append(errGroups, *g)
	}
	slices.SortFunc(errGroups, func(a, b ErrorGroup) int {
		return cmp.Or(cmp.Compare(b.ErrorCount, a.ErrorCount), cmp.Compare(a.Service, b.Service), cmp.Compare(a.Operation, b.Operation))
	})

	return ErrorSummary{
		ErrorTraceCount: len(errTraces), ErrorSpanCount: totalErrors,
		TotalTraceCount: bundle.TraceCount, TotalSpanCount: bundle.SpanCount,
		ByOperation: errGroups, ErrorTraces: errTraces,
	}
}

func traceRef(t Trace) TraceRef {
	ref := TraceRef{
		TraceID: t.TraceID, RootService: t.RootService, RootOperation: t.RootOperation,
		DurationMs: t.DurationMs, SpanCount: t.SpanCount, HasError: t.HasError, ErrorCount: t.ErrorCount,
	}
	for _, s := range t.Spans {
		if s.Status == "ERROR" && s.StatusMessage != "" {
			ref.SampleMessage = s.StatusMessage
			break
		}
	}
	return ref
}

func buildTrace(traceID string, spans []Span) Trace {
	startNano, endNano := spans[0].StartTimeNano, spans[0].EndTimeNano
	spanIDs := make(map[string]struct{}, len(spans))
	svcSet := make(map[string]struct{})
	errCount := 0
	for _, s := range spans {
		spanIDs[s.SpanID] = struct{}{}
		svcSet[s.Service] = struct{}{}
		startNano = min(startNano, s.StartTimeNano)
		endNano = max(endNano, s.EndTimeNano)
		if s.Status == "ERROR" {
			errCount++
		}
	}
	root := spans[0]
	for _, s := range spans {
		if _, hasParent := spanIDs[s.ParentSpanID]; s.ParentSpanID == "" || !hasParent {
			root = s
			break
		}
	}
	return Trace{
		TraceID: traceID, RootService: root.Service, RootOperation: root.Name,
		StartTimeNano: startNano, EndTimeNano: endNano, DurationMs: nanoMs(startNano, endNano),
		SpanCount: len(spans), Services: slices.Sorted(maps.Keys(svcSet)),
		HasError: errCount > 0, ErrorCount: errCount, Spans: spans,
	}
}

func normalizeID(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if len(s)%2 == 0 && !strings.ContainsFunc(s, func(r rune) bool {
		return !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F'))
	}) {
		return strings.ToLower(s), nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", fmt.Errorf("id %q is neither hex nor base64: %w", s, err)
	}
	return hex.EncodeToString(b), nil
}

func parseInt64JSON(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, err
		}
		if s == "" {
			return 0, nil
		}
		return strconv.ParseInt(s, 10, 64)
	}
	return strconv.ParseInt(string(trimmed), 10, 64)
}

func normalizeEnum(raw json.RawMessage, prefix string, names []string) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return names[0], nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", err
		}
		tok := strings.TrimPrefix(strings.ToUpper(s), prefix)
		if slices.Contains(names, tok) {
			return tok, nil
		}
		return names[0], nil
	}
	var n int
	if err := json.Unmarshal(trimmed, &n); err != nil {
		return "", err
	}
	if n >= 0 && n < len(names) {
		return names[n], nil
	}
	return names[0], nil
}

func decodeAttrs(kvs []otlpKV) (map[string]any, error) {
	if len(kvs) == 0 {
		return nil, nil
	}
	out := make(map[string]any, len(kvs))
	for _, kv := range kvs {
		v, err := decodeAnyValue(kv.Value)
		if err != nil {
			return nil, fmt.Errorf("attribute %q: %w", kv.Key, err)
		}
		out[kv.Key] = v
	}
	return out, nil
}

func decodeAnyValue(v otlpAnyValue) (any, error) {
	switch {
	case v.StringValue != nil:
		return *v.StringValue, nil
	case v.BoolValue != nil:
		return *v.BoolValue, nil
	case len(bytes.TrimSpace(v.IntValue)) > 0:
		return parseInt64JSON(v.IntValue)
	case v.DoubleValue != nil:
		return *v.DoubleValue, nil
	case v.BytesValue != nil:
		return *v.BytesValue, nil
	case v.ArrayValue != nil:
		arr := make([]any, 0, len(v.ArrayValue.Values))
		for _, item := range v.ArrayValue.Values {
			decoded, err := decodeAnyValue(item)
			if err != nil {
				return nil, err
			}
			arr = append(arr, decoded)
		}
		return arr, nil
	case v.KVListValue != nil:
		return decodeAttrs(v.KVListValue.Values)
	default:
		return nil, nil
	}
}

func nanoMs(start, end int64) float64 {
	if end <= start {
		return 0
	}
	return round3(float64(end-start) / 1e6)
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }

func avg(vals []float64) float64 {
	sum := 0.0
	for _, v := range vals {
		sum += v
	}
	return round3(sum / float64(len(vals)))
}

func pct(sorted []float64, p float64) float64 {
	idx := min(max(int(math.Ceil(p*float64(len(sorted))))-1, 0), len(sorted)-1)
	return round3(sorted[idx])
}
