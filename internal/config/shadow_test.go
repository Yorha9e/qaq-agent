package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestShadowDefaultsOffAndCanBeEnabled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	base := `[llm]
base_url="http://llm"
model="m"
[embedding]
base_url="http://embed"
model="e"
dimension=8
`
	if err := os.WriteFile(path, []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Shadow.Enable {
		t.Fatal("shadow must default to disabled")
	}

	enabled := base + `[shadow]
enable=true
`
	if err := os.WriteFile(path, []byte(enabled), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Shadow.Enable {
		t.Fatal("explicit [shadow] enable=true must be loaded")
	}
}
