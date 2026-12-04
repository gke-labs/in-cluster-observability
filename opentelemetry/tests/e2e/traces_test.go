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
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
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

type capturedSpan struct {
	resource        *resourcepb.Resource
	resourceSchema  string
	scope           *commonpb.InstrumentationScope
	scopeSchema     string
	span            *tracepb.Span
	serviceName     string
	spanIDHex       string
	parentSpanIDHex string
}

type capturedTrace struct {
	traceID   string
	startNano uint64
	linked    bool
	spans     []capturedSpan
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

func pollTraces(client *http.Client, queryURL string, timeout time.Duration) ([]*capturedTrace, traceSummary, error) {
	deadline := time.Now().Add(timeout)
	var lastTraces []*capturedTrace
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
		lastTraces, lastSummary = collectTraces(reqs)
		if lastSummary.ServiceSpanCounts["test-client"] > 0 &&
			lastSummary.ServiceSpanCounts["test-app"] > 0 &&
			lastSummary.LinkedClientServerTraces > 0 {
			return lastTraces, lastSummary, nil
		}
		time.Sleep(2 * time.Second)
	}

	if lastErr != nil {
		return lastTraces, lastSummary, fmt.Errorf("timed out after %s: %w", timeout, lastErr)
	}
	return lastTraces, lastSummary, fmt.Errorf("timed out after %s waiting for linked test-client -> test-app traces (got summary: %+v)", timeout, lastSummary)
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

func isLinkedClientServerTrace(ct *capturedTrace) bool {
	clientIDs := make(map[string]struct{})
	for _, cs := range ct.spans {
		if cs.serviceName == "test-client" && cs.span.Kind == tracepb.Span_SPAN_KIND_CLIENT {
			clientIDs[cs.spanIDHex] = struct{}{}
		}
	}
	for _, cs := range ct.spans {
		if cs.serviceName == "test-app" && cs.span.Kind == tracepb.Span_SPAN_KIND_SERVER && cs.parentSpanIDHex != "" {
			if _, ok := clientIDs[cs.parentSpanIDHex]; ok {
				return true
			}
		}
	}
	return false
}

func collectTraces(reqs []*coltracepb.ExportTraceServiceRequest) ([]*capturedTrace, traceSummary) {
	summary := traceSummary{ServiceSpanCounts: make(map[string]int)}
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

					summary.TotalSpans++
					if svc != "" {
						summary.ServiceSpanCounts[svc]++
					}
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
						spanIDHex:       sid,
						parentSpanIDHex: hex.EncodeToString(span.ParentSpanId),
					})
				}
			}
		}
	}

	traces := make([]*capturedTrace, 0, len(byTrace))
	for _, ct := range byTrace {
		ct.linked = isLinkedClientServerTrace(ct)
		if ct.linked {
			summary.LinkedClientServerTraces++
		}
		traces = append(traces, ct)
	}
	summary.TotalTraces = len(traces)
	return traces, summary
}

func sortTraces(list []*capturedTrace) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].startNano != list[j].startNano {
			return list[i].startNano < list[j].startNano
		}
		return list[i].traceID < list[j].traceID
	})
}

func selectTraces(traces []*capturedTrace, maxTraces int) []*capturedTrace {
	var linked, other []*capturedTrace
	for _, ct := range traces {
		if ct.linked {
			linked = append(linked, ct)
		} else {
			other = append(other, ct)
		}
	}
	sortTraces(linked)
	sortTraces(other)

	if maxTraces <= 0 || len(linked)+len(other) <= maxTraces {
		selected := append(linked, other...)
		sortTraces(selected)
		return selected
	}

	otherQuota := min(maxTraces/4, len(other))
	linkedQuota := min(maxTraces-otherQuota, len(linked))
	otherQuota = min(maxTraces-linkedQuota, len(other))

	selected := make([]*capturedTrace, 0, linkedQuota+otherQuota)
	selected = append(selected, linked[:linkedQuota]...)
	selected = append(selected, other[:otherQuota]...)
	sortTraces(selected)
	return selected
}

func mergeTraces(traces []*capturedTrace) (*coltracepb.ExportTraceServiceRequest, error) {
	type resourceGroup struct {
		rs         *tracepb.ResourceSpans
		scopeIndex map[string]*tracepb.ScopeSpans
	}
	marshalOpts := proto.MarshalOptions{Deterministic: true}
	resIndex := make(map[string]*resourceGroup)
	merged := &coltracepb.ExportTraceServiceRequest{}

	for _, ct := range traces {
		for _, cs := range ct.spans {
			resBytes, err := marshalOpts.Marshal(cs.resource)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal span resource: %w", err)
			}
			resKey := string(resBytes) + "|" + cs.resourceSchema
			rg := resIndex[resKey]
			if rg == nil {
				rs := &tracepb.ResourceSpans{Resource: cs.resource, SchemaUrl: cs.resourceSchema}
				rg = &resourceGroup{rs: rs, scopeIndex: make(map[string]*tracepb.ScopeSpans)}
				resIndex[resKey] = rg
				merged.ResourceSpans = append(merged.ResourceSpans, rs)
			}

			scopeBytes, err := marshalOpts.Marshal(cs.scope)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal span scope: %w", err)
			}
			scopeKey := string(scopeBytes) + "|" + cs.scopeSchema
			ss := rg.scopeIndex[scopeKey]
			if ss == nil {
				ss = &tracepb.ScopeSpans{Scope: cs.scope, SchemaUrl: cs.scopeSchema}
				rg.scopeIndex[scopeKey] = ss
				rg.rs.ScopeSpans = append(rg.rs.ScopeSpans, ss)
			}
			ss.Spans = append(ss.Spans, cs.span)
		}
	}
	return merged, nil
}

func marshalOTLPTracesJSON(req *coltracepb.ExportTraceServiceRequest) ([]byte, error) {
	protoJSONBytes, err := protojson.Marshal(req)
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

// formatTracesArtifact merges captured OTLP traces into a single bounded
// OTLP/JSON ExportTraceServiceRequest document with standard lowercase hex trace/span IDs.
func formatTracesArtifact(traces []*capturedTrace, maxTraces int) ([]byte, error) {
	merged, err := mergeTraces(selectTraces(traces, maxTraces))
	if err != nil {
		return nil, err
	}
	return marshalOTLPTracesJSON(merged)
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
