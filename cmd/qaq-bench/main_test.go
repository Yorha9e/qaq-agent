package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Yorha9e/qaq-agent/internal/bench"
	"github.com/Yorha9e/qaq-agent/internal/gov"
)

func TestCmdGovMetricsUsesActualManifestScope(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	cfg := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	storeManifest := gov.NewManifest("global", gov.StoreSourceSystem, "store", "a.md")
	gitManifest := gov.NewManifest("project:p", "local_git", "repo", "b.md")

	tests := []struct {
		name      string
		manifests []gov.Manifest
		flagScope string
		wantScope string
	}{
		{name: "infer_store", manifests: []gov.Manifest{storeManifest}, wantScope: "store"},
		{name: "infer_mixed", manifests: []gov.Manifest{storeManifest, gitManifest}, wantScope: "mixed"},
		{name: "explicit_override", manifests: []gov.Manifest{storeManifest}, flagScope: "experiment-x", wantScope: "experiment-x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manifestPath := filepath.Join(dir, tc.name+".jsonl")
			if err := gov.WriteManifestJSONL(manifestPath, tc.manifests); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, tc.name+".json")
			args := []string{"-config", cfgPath, "-manifest", manifestPath, "-labels", "", "-out", out}
			if tc.flagScope != "" {
				args = append(args, "-scope", tc.flagScope)
			}
			if err := cmdGovMetrics(args); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			var payload bench.GovBenchMetrics
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatal(err)
			}
			if payload.Scope != tc.wantScope {
				t.Fatalf("report scope=%q, want %q", payload.Scope, tc.wantScope)
			}
			report, err := os.ReadFile(strings.TrimSuffix(out, ".json") + ".md")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(report), "- scope: "+tc.wantScope) {
				t.Fatalf("markdown 未使用实际 scope: %s", report)
			}
		})
	}
}
