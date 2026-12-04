package downloads

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestPickGGUF(t *testing.T) {
	paths := []string{
		"README.md",
		"Qwen3-8B-Q8_0.gguf",
		"Qwen3-8B-Q4_K_M.gguf",
		"Qwen3-8B-Q4_K_S.gguf",
		"mmproj-Qwen3-8B-F16.gguf",
		"BF16/Qwen3-8B-BF16-00001-of-00002.gguf",
		"BF16/Qwen3-8B-BF16-00002-of-00002.gguf",
	}
	for quant, want := range map[string]string{
		"":       "Qwen3-8B-Q4_K_M.gguf", // llama-server -hf's default
		"q8_0":   "Qwen3-8B-Q8_0.gguf",   // any case
		"Q4_K_S": "Qwen3-8B-Q4_K_S.gguf",
		"BF16":   "BF16/Qwen3-8B-BF16-00001-of-00002.gguf", // a split set by its first file
		"Q2_K":   "",
	} {
		got, offered := pickGGUF(paths, quant)
		if got != want {
			t.Errorf("pickGGUF(%q) = %q, want %q", quant, got, want)
		}
		if !slices.Equal(offered, []string{"BF16", "Q4_K_M", "Q4_K_S", "Q8_0"}) {
			t.Errorf("offered %v", offered)
		}
	}
	// No Q4_K_M and no quant asked: the first model file, never a projector.
	if got, _ := pickGGUF([]string{"mmproj-x.gguf", "x-IQ4_NL.gguf", "x-F16.gguf"}, ""); got != "x-F16.gguf" {
		t.Errorf("fallback %q", got)
	}
	if got, offered := pickGGUF([]string{"model.safetensors"}, ""); got != "" || len(offered) != 0 {
		t.Errorf("no gguf: %q %v", got, offered)
	}
}

// owner/repo[:quant], as llama-server -hf takes it, downloads the repo's
// file for that quantization into <models>/<owner>/<repo>/.
func TestHFRepoRefDownload(t *testing.T) {
	e := newEnv(t, nil)
	content, sum := blob(1<<20 + 7)
	f := &hfFake{content: content, sha: sum, tree: `[
		{"type":"directory","path":"BF16"},
		{"type":"file","path":"tiny-Q8_0.gguf"},
		{"type":"file","path":"tiny-Q4_K_M.gguf"},
		{"type":"file","path":"mmproj-tiny-F16.gguf"}]`}
	e.serveHF(f)
	it, err := e.m.Add(ParseRef("acme/tiny-GGUF"))
	if err != nil {
		t.Fatal(err)
	}
	if it.Engine != EngineLlamaCpp || it.Ref != "acme/tiny-GGUF" {
		t.Fatalf("item %+v", it)
	}
	it = e.final(it.ID)
	if it.State != StateDone || !it.Verified || it.Name != "tiny-Q4_K_M.gguf" || it.Path != e.dest() {
		t.Fatalf("final %+v", it)
	}
	got, err := os.ReadFile(e.dest())
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("file differs (%d bytes, %v)", len(got), err)
	}
	src, _ := os.ReadFile(e.dest() + SourceSuffix)
	if strings.TrimSpace(string(src)) != "https://huggingface.co/acme/tiny-GGUF/resolve/main/tiny-Q4_K_M.gguf" {
		t.Fatalf("source note %q", src)
	}
	f.mu.Lock()
	tree := f.treeURL
	f.mu.Unlock()
	if tree != "/api/models/acme/tiny-GGUF/tree/main?recursive=true" {
		t.Fatalf("file list asked at %q", tree)
	}

	// A quantization the repo does not have: the item names the ones it has.
	it, err = e.m.Add(ParseRef("acme/tiny-GGUF:Q2_K"))
	if err != nil {
		t.Fatal(err)
	}
	it = e.final(it.ID)
	if it.State != StateFailed || !strings.Contains(it.Error, "Q4_K_M, Q8_0") ||
		!slices.Equal(it.Suggest, []string{"acme/tiny-GGUF:Q4_K_M", "acme/tiny-GGUF:Q8_0"}) {
		t.Fatalf("missing quant %+v", it)
	}

	// No such repo.
	f.mu.Lock()
	f.tree = ""
	f.mu.Unlock()
	it, _ = e.m.Add(ParseRef("acme/nothing:Q4_K_M"))
	if it = e.final(it.ID); it.State != StateFailed || !strings.Contains(it.Error, "no public repo") {
		t.Fatalf("no repo %+v", it)
	}
}

func TestHFRepoRefValidation(t *testing.T) {
	e := newEnv(t, nil)
	_, sum := blob(10)
	if _, err := e.m.Add(Request{Engine: EngineLlamaCpp, Ref: "acme/tiny-GGUF", SHA256: sum}); !errors.Is(err, ErrBadRef) {
		t.Errorf("checksum with a repo: %v", err)
	}
	for _, bad := range []string{"acme", "acme/../x", "a/b/c", "a/b:Q4 K"} {
		if _, err := e.m.Add(Request{Engine: EngineLlamaCpp, Ref: bad}); !errors.Is(err, ErrBadRef) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	e.cfg.Engines.LlamaCpp.ModelDirs = []string{""}
	if _, err := e.m.Add(Request{Ref: "acme/tiny-GGUF"}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("no models folder: %v", err)
	}
}
