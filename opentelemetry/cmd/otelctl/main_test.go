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
	"os"
	"path/filepath"
	"testing"
)

func TestRunExportTraces(t *testing.T) {
	tmp := t.TempDir()
	inPath := filepath.Join(tmp, "traces.json")
	outDir := filepath.Join(tmp, "site")

	sample := `{"resourceSpans":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"demo"}}]},"scopeSpans":[{"spans":[{"traceId":"0123456789abcdef0123456789abcdef","spanId":"0123456789abcdef","name":"GET /","kind":"SPAN_KIND_SERVER","startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000000005000000"}]}]}]}`
	if err := os.WriteFile(inPath, []byte(sample), 0o644); err != nil {
		t.Fatalf("write sample traces: %v", err)
	}

	if err := runExportTraces([]string{"--input", inPath, "--output", outDir}); err != nil {
		t.Fatalf("runExportTraces failed: %v", err)
	}

	for _, rel := range []string{
		"index.html",
		"traces.json",
		"bundle.js",
		filepath.Join("analyses", "services.json"),
		filepath.Join("analyses", "latency.json"),
		filepath.Join("analyses", "errors.json"),
	} {
		if _, err := os.Stat(filepath.Join(outDir, rel)); err != nil {
			t.Fatalf("expected output file %s: %v", rel, err)
		}
	}

	if err := runExportTraces([]string{}); err == nil {
		t.Fatalf("expected error when --input/--output flags are missing")
	}
}
