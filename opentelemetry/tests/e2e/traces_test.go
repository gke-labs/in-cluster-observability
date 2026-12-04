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

package e2e

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.17.0"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const maxSavedTraces = 200

type traceSummary struct {
	TotalSpans               int
	TotalTraces              int
	ServiceSpanCounts        map[string]int
	LinkedClientServerTraces int
}

func queryTraces(client *http.Client, queryURL string) ([]*coltracepb.ExportTraceServiceRequest, error) {
	body := bytes.NewBufferString(`{"query":"type=traces"}`)
	resp, err := client.Post(queryURL, "application/json", body)
	if err != nil {
		return nil, fmt.Errorf("POST %s failed: %w", queryURL, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body (status %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d, body: %s", resp.StatusCode, string(respBytes))
	}

	var parsed struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("failed to unmarshal query response: %w", err)
	}

	traces := make([]*coltracepb.ExportTraceServiceRequest, 0, len(parsed.Results))
	for _, raw := range parsed.Results {
		var req coltracepb.ExportTraceServiceRequest
		if err := protojson.Unmarshal(raw, &req); err != nil {
			return nil, fmt.Errorf("failed to unmarshal trace result: %w", err)
		}
		if len(req.ResourceSpans) > 0 {
			traces = append(traces, &req)
		}
	}
	return traces, nil
}

func pollTraces(client *http.Client, queryURL string, timeout time.Duration) ([]*coltracepb.ExportTraceServiceRequest, traceSummary, error) {
	deadline := time.Now().Add(timeout)
	var lastReqs []*coltracepb.ExportTraceServiceRequest
	var lastSummary traceSummary
	var lastErr error

	for time.Now().Before(deadline) {
		reqs, err := queryTraces(client, queryURL)
		if err != nil {
			lastErr = err
			time.Sleep(2 * time.Second)
			continue
		}
		lastErr = nil
		lastReqs = reqs
		lastSummary = analyzeTraces(reqs)
		if lastSummary.ServiceSpanCounts["test-client"] > 0 &&
			lastSummary.ServiceSpanCounts["test-app"] > 0 &&
			lastSummary.LinkedClientServerTraces > 0 {
			return lastReqs, lastSummary, nil
		}
		time.Sleep(2 * time.Second)
	}

	if lastErr != nil {
		return lastReqs, lastSummary, fmt.Errorf("timed out after %s: %w", timeout, lastErr)
	}
	return lastReqs, lastSummary, fmt.Errorf("timed out after %s waiting for linked test-client -> test-app traces (got summary: %+v)", timeout, lastSummary)
}

func serviceNameFromResource(res *resourcepb.Resource) string {
	if res == nil {
		return ""
	}
	for _, attr := range res.Attributes {
		if attr.Key == "service.name" {
			return attr.Value.GetStringValue()
		}
	}
	return ""
}

func analyzeTraces(reqs []*coltracepb.ExportTraceServiceRequest) traceSummary {
	summary := traceSummary{
		ServiceSpanCounts: make(map[string]int),
	}

	traceIDs := make(map[string]struct{})
	seenSpans := make(map[string]struct{})
	clientSpanIDs := make(map[string]map[string]struct{})
	serverParentIDs := make(map[string]map[string]struct{})

	for _, req := range reqs {
		for _, rs := range req.ResourceSpans {
			svc := serviceNameFromResource(rs.Resource)
			for _, ss := range rs.ScopeSpans {
				for _, span := range ss.Spans {
					tid := hex.EncodeToString(span.TraceId)
					sid := hex.EncodeToString(span.SpanId)
					if tid == "" || sid == "" {
						continue
					}
					spanKey := tid + ":" + sid
					if _, dup := seenSpans[spanKey]; dup {
						continue
					}
					seenSpans[spanKey] = struct{}{}

					summary.TotalSpans++
					traceIDs[tid] = struct{}{}
					if svc != "" {
						summary.ServiceSpanCounts[svc]++
					}

					if svc == "test-client" && span.Kind == tracepb.Span_SPAN_KIND_CLIENT {
						if clientSpanIDs[tid] == nil {
							clientSpanIDs[tid] = make(map[string]struct{})
						}
						clientSpanIDs[tid][sid] = struct{}{}
					}
					if svc == "test-app" && span.Kind == tracepb.Span_SPAN_KIND_SERVER && len(span.ParentSpanId) > 0 {
						if serverParentIDs[tid] == nil {
							serverParentIDs[tid] = make(map[string]struct{})
						}
						serverParentIDs[tid][hex.EncodeToString(span.ParentSpanId)] = struct{}{}
					}
				}
			}
		}
	}

	summary.TotalTraces = len(traceIDs)
	for tid, parents := range serverParentIDs {
		clients := clientSpanIDs[tid]
		for pid := range parents {
			if _, ok := clients[pid]; ok {
				summary.LinkedClientServerTraces++
				break
			}
		}
	}

	return summary
}

type capturedSpan struct {
	resource        *resourcepb.Resource
	resourceSchema  string
	scope           *commonpb.InstrumentationScope
	scopeSchema     string
	span            *tracepb.Span
	serviceName     string
	traceIDHex      string
	spanIDHex       string
	parentSpanIDHex string
}

type capturedTrace struct {
	traceID   string
	startNano uint64
	linked    bool
	spans     []capturedSpan
}

// formatTracesArtifact merges captured OTLP trace batches into a single bounded
// OTLP/JSON ExportTraceServiceRequest document with standard lowercase hex trace/span IDs.
func formatTracesArtifact(reqs []*coltracepb.ExportTraceServiceRequest, maxTraces int) ([]byte, error) {
	byTrace := make(map[string]*capturedTrace)
	seenSpans := make(map[string]struct{})

	for _, req := range reqs {
		for _, rs := range req.ResourceSpans {
			svc := serviceNameFromResource(rs.Resource)
			for _, ss := range rs.ScopeSpans {
				for _, span := range ss.Spans {
					tid := hex.EncodeToString(span.TraceId)
					sid := hex.EncodeToString(span.SpanId)
					if tid == "" || sid == "" {
						continue
					}
					spanKey := tid + ":" + sid
					if _, dup := seenSpans[spanKey]; dup {
						continue
					}
					seenSpans[spanKey] = struct{}{}

					ct := byTrace[tid]
					if ct == nil {
						ct = &capturedTrace{traceID: tid, startNano: span.StartTimeUnixNano}
						byTrace[tid] = ct
					}
					if span.StartTimeUnixNano < ct.startNano {
						ct.startNano = span.StartTimeUnixNano
					}
					ct.spans = append(ct.spans, capturedSpan{
						resource:        rs.Resource,
						resourceSchema:  rs.SchemaUrl,
						scope:           ss.Scope,
						scopeSchema:     ss.SchemaUrl,
						span:            span,
						serviceName:     svc,
						traceIDHex:      tid,
						spanIDHex:       sid,
						parentSpanIDHex: hex.EncodeToString(span.ParentSpanId),
					})
				}
			}
		}
	}

	var linkedTraces, otherTraces []*capturedTrace
	for _, ct := range byTrace {
		clientIDs := make(map[string]struct{})
		for _, cs := range ct.spans {
			if cs.serviceName == "test-client" && cs.span.Kind == tracepb.Span_SPAN_KIND_CLIENT {
				clientIDs[cs.spanIDHex] = struct{}{}
			}
		}
		for _, cs := range ct.spans {
			if cs.serviceName == "test-app" && cs.span.Kind == tracepb.Span_SPAN_KIND_SERVER {
				if _, ok := clientIDs[cs.parentSpanIDHex]; ok {
					ct.linked = true
					break
				}
			}
		}
		if ct.linked {
			linkedTraces = append(linkedTraces, ct)
		} else {
			otherTraces = append(otherTraces, ct)
		}
	}

	sortTraces := func(list []*capturedTrace) {
		sort.Slice(list, func(i, j int) bool {
			if list[i].startNano != list[j].startNano {
				return list[i].startNano < list[j].startNano
			}
			return list[i].traceID < list[j].traceID
		})
	}
	sortTraces(linkedTraces)
	sortTraces(otherTraces)

	var selected []*capturedTrace
	if maxTraces <= 0 || len(linkedTraces)+len(otherTraces) <= maxTraces {
		selected = append(selected, linkedTraces...)
		selected = append(selected, otherTraces...)
	} else {
		otherQuota := maxTraces / 4
		if otherQuota > len(otherTraces) {
			otherQuota = len(otherTraces)
		}
		linkedQuota := maxTraces - otherQuota
		if linkedQuota > len(linkedTraces) {
			linkedQuota = len(linkedTraces)
			otherQuota = maxTraces - linkedQuota
			if otherQuota > len(otherTraces) {
				otherQuota = len(otherTraces)
			}
		}
		selected = append(selected, linkedTraces[:linkedQuota]...)
		selected = append(selected, otherTraces[:otherQuota]...)
	}
	sortTraces(selected)

	type scopeGroup struct {
		ss *tracepb.ScopeSpans
	}
	type resourceGroup struct {
		rs         *tracepb.ResourceSpans
		scopeIndex map[string]*scopeGroup
	}
	resIndex := make(map[string]*resourceGroup)
	var merged coltracepb.ExportTraceServiceRequest

	for _, ct := range selected {
		for _, cs := range ct.spans {
			resBytes, _ := proto.MarshalOptions{Deterministic: true}.Marshal(cs.resource)
			resKey := string(resBytes) + "|" + cs.resourceSchema
			rg := resIndex[resKey]
			if rg == nil {
				rs := &tracepb.ResourceSpans{
					Resource:  cs.resource,
					SchemaUrl: cs.resourceSchema,
				}
				rg = &resourceGroup{
					rs:         rs,
					scopeIndex: make(map[string]*scopeGroup),
				}
				resIndex[resKey] = rg
				merged.ResourceSpans = append(merged.ResourceSpans, rs)
			}

			scopeBytes, _ := proto.MarshalOptions{Deterministic: true}.Marshal(cs.scope)
			scopeKey := string(scopeBytes) + "|" + cs.scopeSchema
			sg := rg.scopeIndex[scopeKey]
			if sg == nil {
				ss := &tracepb.ScopeSpans{
					Scope:     cs.scope,
					SchemaUrl: cs.scopeSchema,
				}
				sg = &scopeGroup{ss: ss}
				rg.scopeIndex[scopeKey] = sg
				rg.rs.ScopeSpans = append(rg.rs.ScopeSpans, ss)
			}
			sg.ss.Spans = append(sg.ss.Spans, cs.span)
		}
	}

	protoJSONBytes, err := protojson.Marshal(&merged)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal merged traces: %w", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(protoJSONBytes, &doc); err != nil {
		return nil, fmt.Errorf("failed to decode protojson document: %w", err)
	}
	convertTraceIDsToHex(doc)

	pretty, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to format traces JSON: %w", err)
	}
	return append(pretty, '\n'), nil
}

func base64ToHexField(m map[string]any, key string) {
	raw, ok := m[key].(string)
	if !ok || raw == "" {
		return
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return
	}
	m[key] = hex.EncodeToString(b)
}

func convertTraceIDsToHex(doc map[string]any) {
	resourceSpans, _ := doc["resourceSpans"].([]any)
	for _, rsRaw := range resourceSpans {
		rs, _ := rsRaw.(map[string]any)
		scopeSpans, _ := rs["scopeSpans"].([]any)
		for _, ssRaw := range scopeSpans {
			ss, _ := ssRaw.(map[string]any)
			spans, _ := ss["spans"].([]any)
			for _, spRaw := range spans {
				sp, _ := spRaw.(map[string]any)
				base64ToHexField(sp, "traceId")
				base64ToHexField(sp, "spanId")
				base64ToHexField(sp, "parentSpanId")
				links, _ := sp["links"].([]any)
				for _, lRaw := range links {
					l, _ := lRaw.(map[string]any)
					base64ToHexField(l, "traceId")
					base64ToHexField(l, "spanId")
				}
			}
		}
	}
}

func TestAnalyzeAndFormatTracesArtifact(t *testing.T) {
	mkRes := func(service string) *resourcepb.Resource {
		return &resourcepb.Resource{
			Attributes: []*commonpb.KeyValue{
				{
					Key:   "service.name",
					Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: service}},
				},
			},
		}
	}

	traceID1 := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	clientSpanID1 := []byte{1, 1, 1, 1, 1, 1, 1, 1}
	serverSpanID1 := []byte{2, 2, 2, 2, 2, 2, 2, 2}

	traceID2 := []byte{2, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	querySpanID2 := []byte{3, 3, 3, 3, 3, 3, 3, 3}

	reqs := []*coltracepb.ExportTraceServiceRequest{
		{
			ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: mkRes("test-client"),
				ScopeSpans: []*tracepb.ScopeSpans{{
					Spans: []*tracepb.Span{{
						TraceId:           traceID1,
						SpanId:            clientSpanID1,
						Name:              "HTTP GET",
						Kind:              tracepb.Span_SPAN_KIND_CLIENT,
						StartTimeUnixNano: 1000,
						EndTimeUnixNano:   2000,
					}},
				}},
			}},
		},
		{
			ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: mkRes("test-app"),
				ScopeSpans: []*tracepb.ScopeSpans{{
					Spans: []*tracepb.Span{{
						TraceId:           traceID1,
						SpanId:            serverSpanID1,
						ParentSpanId:      clientSpanID1,
						Name:              "GET /",
						Kind:              tracepb.Span_SPAN_KIND_SERVER,
						StartTimeUnixNano: 1100,
						EndTimeUnixNano:   1900,
					}},
				}},
			}},
		},
		{
			ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: mkRes("opentelemetry-query-server"),
				ScopeSpans: []*tracepb.ScopeSpans{{
					Spans: []*tracepb.Span{{
						TraceId:           traceID2,
						SpanId:            querySpanID2,
						Name:              "query-server",
						Kind:              tracepb.Span_SPAN_KIND_SERVER,
						StartTimeUnixNano: 3000,
						EndTimeUnixNano:   4000,
					}},
				}},
			}},
		},
	}

	summary := analyzeTraces(reqs)
	if summary.TotalTraces != 2 {
		t.Fatalf("expected 2 traces, got %d", summary.TotalTraces)
	}
	if summary.TotalSpans != 3 {
		t.Fatalf("expected 3 spans, got %d", summary.TotalSpans)
	}
	if summary.LinkedClientServerTraces != 1 {
		t.Fatalf("expected 1 linked client-server trace, got %d", summary.LinkedClientServerTraces)
	}

	data, err := formatTracesArtifact(reqs, 10)
	if err != nil {
		t.Fatalf("formatTracesArtifact failed: %v", err)
	}

	var decoded struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []struct {
					TraceID      string `json:"traceId"`
					SpanID       string `json:"spanId"`
					ParentSpanID string `json:"parentSpanId"`
				} `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("failed to unmarshal artifact JSON: %v", err)
	}

	wantTraceID := hex.EncodeToString(traceID1)
	wantClientSpanID := hex.EncodeToString(clientSpanID1)
	foundLinked := false
	for _, rs := range decoded.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				if sp.TraceID == wantTraceID && sp.ParentSpanID == wantClientSpanID {
					foundLinked = true
				}
			}
		}
	}
	if !foundLinked {
		t.Fatalf("expected hex-encoded linked trace %s with parent %s in output:\n%s", wantTraceID, wantClientSpanID, string(data))
	}
}

type memoryTraceCollector struct {
	coltracepb.UnimplementedTraceServiceServer
	mu   sync.Mutex
	reqs []*coltracepb.ExportTraceServiceRequest
}

func (m *memoryTraceCollector) Export(_ context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reqs = append(m.reqs, proto.Clone(req).(*coltracepb.ExportTraceServiceRequest))
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

func TestTraceContextPropagationEndToEnd(t *testing.T) {
	ctx := t.Context()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	collector := &memoryTraceCollector{}
	grpcServer := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(grpcServer, collector)
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	newTP := func(serviceName string, sampler sdktrace.Sampler) *sdktrace.TracerProvider {
		res, err := resource.New(ctx, resource.WithAttributes(semconv.ServiceNameKey.String(serviceName)))
		if err != nil {
			t.Fatalf("resource.New(%s): %v", serviceName, err)
		}
		exp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithInsecure(), otlptracegrpc.WithEndpoint(lis.Addr().String()))
		if err != nil {
			t.Fatalf("otlptracegrpc.New(%s): %v", serviceName, err)
		}
		return sdktrace.NewTracerProvider(
			sdktrace.WithSampler(sampler),
			sdktrace.WithResource(res),
			sdktrace.WithSyncer(exp),
		)
	}

	prop := propagation.TraceContext{}
	otel.SetTextMapPropagator(prop)

	serverTP := newTP("test-app", sdktrace.ParentBased(sdktrace.AlwaysSample()))
	defer serverTP.Shutdown(ctx)

	clientTP := newTP("test-client", sdktrace.ParentBased(sdktrace.AlwaysSample()))
	defer clientTP.Shutdown(ctx)

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "OK")
	})
	srv := httptest.NewServer(otelhttp.NewHandler(mux, "test-app",
		otelhttp.WithTracerProvider(serverTP),
		otelhttp.WithPropagators(prop),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
			return r.Method + " " + r.URL.Path
		}),
	))
	defer srv.Close()

	httpClient := &http.Client{
		Transport: otelhttp.NewTransport(http.DefaultTransport,
			otelhttp.WithTracerProvider(clientTP),
			otelhttp.WithPropagators(prop),
		),
	}

	resp, err := httpClient.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	_ = clientTP.ForceFlush(ctx)
	_ = serverTP.ForceFlush(ctx)

	collector.mu.Lock()
	captured := append([]*coltracepb.ExportTraceServiceRequest(nil), collector.reqs...)
	collector.mu.Unlock()

	summary := analyzeTraces(captured)
	if summary.ServiceSpanCounts["test-client"] != 1 {
		t.Fatalf("expected 1 test-client span, got %d (summary=%+v)", summary.ServiceSpanCounts["test-client"], summary)
	}
	if summary.ServiceSpanCounts["test-app"] != 1 {
		t.Fatalf("expected 1 test-app span, got %d (summary=%+v)", summary.ServiceSpanCounts["test-app"], summary)
	}
	if summary.LinkedClientServerTraces != 1 {
		t.Fatalf("expected 1 linked client-server trace via W3C TraceContext, got %d", summary.LinkedClientServerTraces)
	}
}
