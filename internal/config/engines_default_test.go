package config

import (
	"os"
	"path/filepath"
	"testing"
)

// llama.cpp is the default engine; Ollama is an extra, off in a new config.
// A config that names Ollama keeps it working.
func TestEnginesDefaultsLlamaCppFirst(t *testing.T) {
	d := Defaults()
	if !d.Engines.LlamaCpp.Enabled || d.Engines.LlamaCpp.URL != "" || d.Engines.Ollama.Enabled {
		t.Fatalf("defaults %+v", d.Engines)
	}
	for name, tc := range map[string]struct {
		raw  string
		want bool
	}{
		"new config":             {`{}`, false},
		"other engines only":     {`{"engines":{"llamacpp":{"url":"http://127.0.0.1:8080"}}}`, false},
		"ollama url, no enabled": {`{"engines":{"ollama":{"url":"http://box:11434"}}}`, true},
		"empty ollama block":     {`{"engines":{"ollama":{}}}`, true},
		"saved by cerberus, on":  {`{"engines":{"ollama":{"enabled":true,"url":"http://127.0.0.1:11434"}}}`, true},
		"saved by cerberus, off": {`{"engines":{"ollama":{"enabled":false,"url":"http://127.0.0.1:11434"}}}`, false},
		"an ollama model entry":  {`{"models":[{"id":"qwen3:8b","backend":"ollama"}]}`, true},
	} {
		c, err := Parse("config.json", []byte(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.Engines.Ollama.Enabled != tc.want {
			t.Errorf("%s: Parse: ollama enabled %v, want %v", name, c.Engines.Ollama.Enabled, tc.want)
		}
		p := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(p, []byte(tc.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err = Load(p)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.Engines.Ollama.Enabled != tc.want {
			t.Errorf("%s: Load: ollama enabled %v, want %v", name, c.Engines.Ollama.Enabled, tc.want)
		}
		// Load saved the config (a fresh token): the choice is now written
		// out, so it survives the next load.
		again, err := Load(p)
		if err != nil || again.Engines.Ollama.Enabled != tc.want {
			t.Errorf("%s: reloaded: %v %v", name, again.Engines.Ollama.Enabled, err)
		}
	}
}
