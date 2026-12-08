package gov

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestManifestJSONLMultiProcessWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gov.jsonl")
	initial := NewManifest("project:beta-gov", "local_git", "r", "docs/initial.md")
	if err := WriteManifestJSONL(path, []Manifest{initial}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var procs []*exec.Cmd
	for i := 0; i < 2; i++ {
		cmd := exec.Command(exe, "-test.run=^TestGovJSONLChildProcess$")
		cmd.Env = append(os.Environ(), "GOV_JSONL_CHILD="+path, fmt.Sprintf("GOV_JSONL_WORKER=%d", i))
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		procs = append(procs, cmd)
	}
	for i, cmd := range procs {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	got, err := LoadManifestJSONL(path)
	if err != nil || len(got) != 1 {
		t.Fatalf("multi-process final reopen failed: len=%d err=%v", len(got), err)
	}
}

func TestGovJSONLChildProcess(t *testing.T) {
	path := os.Getenv("GOV_JSONL_CHILD")
	if path == "" {
		return
	}
	worker := os.Getenv("GOV_JSONL_WORKER")
	for i := 0; i < 25; i++ {
		m := NewManifest("project:beta-gov", "local_git", "r", fmt.Sprintf("docs/%s-%02d.md", worker, i))
		if err := WriteManifestJSONL(path, []Manifest{m}); err != nil {
			t.Fatal(err)
		}
	}
}
