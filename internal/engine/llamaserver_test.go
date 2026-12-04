package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"carino.systems/cerberus/internal/config"
)

// fakeRouter is a llama-server in router mode (--models-dir): GET /models
// with each model's status, POST /models/load (the model goes "loading",
// then "loaded" on the next listing) and POST /models/unload.
type fakeRouter struct {
	mu     sync.Mutex
	status map[string]string // id -> loaded | loading | unloaded
	failed map[string]bool   // load ends with failed:true
	args   map[string][]string
	calls  []string // "load <id>", "unload <id>"
}

func newFakeRouter() *fakeRouter {
	return &fakeRouter{
		status: map[string]string{"qwen3-8b": "unloaded", "gemma-3-4b": "loaded", "broken": "unloaded"},
		failed: map[string]bool{},
		args: map[string][]string{
			"qwen3-8b":   {"/app/llama-server", "--ctx-size", "16384", "--model", "/models/qwen3-8b.gguf", "--parallel", "2"},
			"gemma-3-4b": {"/app/llama-server", "-c", "8192", "-m", "/models/gemma.gguf", "--mmproj", "/models/mmproj.gguf"},
		},
	}
}

func (f *fakeRouter) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /models", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		type status struct {
			Value    string   `json:"value"`
			Args     []string `json:"args,omitempty"`
			Failed   bool     `json:"failed,omitempty"`
			ExitCode int      `json:"exit_code,omitempty"`
		}
		var data []map[string]any
		for _, id := range []string{"qwen3-8b", "gemma-3-4b", "broken"} {
			st := status{Value: f.status[id], Args: f.args[id]}
			switch {
			case st.Value == "loading" && f.failed[id]:
				f.status[id] = "unloaded"
				st = status{Value: "unloaded", Failed: true, ExitCode: 1}
			case st.Value == "loading":
				f.status[id] = "loaded" // loaded by the next look
			}
			mods := []string{"text"}
			if id == "gemma-3-4b" {
				mods = append(mods, "image")
			}
			data = append(data, map[string]any{"id": id, "status": st,
				"architecture": map[string]any{"input_modalities": mods}, "context_length": 131072})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	})
	for _, op := range []string{"load", "unload"} {
		mux.HandleFunc("POST /models/"+op, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, op+" "+body.Model)
			cur, ok := f.status[body.Model]
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":{"code":400,"message":"model is not found"}}`))
				return
			}
			if op == "unload" && cur != "loaded" {
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":{"code":400,"message":"model is not loaded"}}`))
				return
			}
			if op == "load" {
				f.status[body.Model] = "loading"
			} else {
				f.status[body.Model] = "unloaded"
			}
			w.Write([]byte(`{"success":true}`))
		})
	}
	return mux
}

func testLlamaServer(url string) *llamaServer {
	cfg := config.Defaults()
	cfg.Engines.LlamaCpp.URL = url
	cfg.Engines.LoadTimeoutSec = 5
	b := newLlamaServer(cfg, quietLog())
	b.poll = time.Millisecond
	return b
}

func TestLlamaServerRouterListLoadUnload(t *testing.T) {
	f := newFakeRouter()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	b := testLlamaServer(srv.URL + "/v1/") // a /v1 base is accepted too
	ctx := context.Background()
	if b.Name() != BackendLlamaCpp {
		t.Fatalf("name %q", b.Name())
	}
	if !b.Available() {
		t.Fatal("not available")
	}
	ms, err := b.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 3 {
		t.Fatalf("models: %+v", ms)
	}
	q, g := ms[0], ms[1]
	if q.ID != "qwen3-8b" || q.Loaded || q.Ctx != 16384 || q.Vision || !q.Local || q.Backend != BackendLlamaCpp {
		t.Errorf("qwen: %+v", q)
	}
	if g.ID != "gemma-3-4b" || !g.Loaded || g.Ctx != 8192 || !g.Vision {
		t.Errorf("gemma: %+v", g)
	}
	if ms[2].Ctx != 0 {
		t.Errorf("no --ctx-size: context unknown (not the trained context_length), got %+v", ms[2])
	}
	if n := b.Slots(q); n != 2 {
		t.Errorf("slots from --parallel: %d", n)
	}
	if n := b.Slots(g); n != 1 {
		t.Errorf("slots without --parallel: %d", n)
	}

	ep, err := b.Load(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if ep.BaseURL != srv.URL+"/v1" || ep.Model != "qwen3-8b" || !ep.Local || ep.Backend != BackendLlamaCpp {
		t.Errorf("endpoint %+v", ep)
	}
	// Already loaded: no second load request.
	if _, err := b.Load(ctx, g); err != nil {
		t.Fatal(err)
	}
	if err := b.Unload(ctx, q); err != nil {
		t.Fatal(err)
	}
	// Unloaded already (its idle timer, another client): not an error.
	if err := b.Unload(ctx, q); err != nil {
		t.Fatalf("second unload: %v", err)
	}
	f.mu.Lock()
	calls := strings.Join(f.calls, ",")
	f.mu.Unlock()
	if calls != "load qwen3-8b,unload qwen3-8b,unload qwen3-8b" {
		t.Errorf("calls %s", calls)
	}
}

// Shutdown unloads what Cerberus loaded on the router, nothing else.
func TestLlamaServerShutdown(t *testing.T) {
	f := newFakeRouter()
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	b := testLlamaServer(srv.URL)
	ctx := context.Background()
	if _, err := b.List(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Load(ctx, ModelInfo{ID: "qwen3-8b"}); err != nil {
		t.Fatal(err)
	}
	b.Shutdown(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	if calls := strings.Join(f.calls, ","); calls != "load qwen3-8b,unload qwen3-8b" {
		t.Errorf("calls %s (gemma-3-4b was loaded by someone else)", calls)
	}
	if f.status["gemma-3-4b"] != "loaded" {
		t.Errorf("gemma %s", f.status["gemma-3-4b"])
	}
}

func TestLlamaServerLoadErrors(t *testing.T) {
	f := newFakeRouter()
	f.failed["broken"] = true
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	b := testLlamaServer(srv.URL)
	ctx := context.Background()
	if _, err := b.List(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Load(ctx, ModelInfo{ID: "nope"}); !errors.Is(err, ErrUnknownModel) {
		t.Errorf("unknown model: %v", err)
	}
	_, err := b.Load(ctx, ModelInfo{ID: "broken"})
	if err == nil || !strings.Contains(err.Error(), "exit code 1") {
		t.Errorf("failed load: %v", err)
	}
}

// A llama-server started with one model (-m or -hf) has no /models: its
// model is listed from /v1/models and is always loaded.
func TestLlamaServerSingleModel(t *testing.T) {
	var loads int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	list := func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"object":"list","data":[{"id":"Qwen3-8B-Q4_K_M.gguf","object":"model","owned_by":"llamacpp","meta":{"size":5368709120}}]}`))
	}
	mux.HandleFunc("GET /v1/models", list)
	mux.HandleFunc("GET /models", list) // llama-server answers both
	mux.HandleFunc("GET /props", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"total_slots":4,"default_generation_settings":{"n_ctx":40960},"modalities":{"vision":false}}`))
	})
	mux.HandleFunc("POST /models/load", func(w http.ResponseWriter, r *http.Request) { loads++ })
	mux.HandleFunc("POST /models/unload", func(w http.ResponseWriter, r *http.Request) { loads++ })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	b := testLlamaServer(srv.URL)
	ctx := context.Background()
	ms, err := b.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 {
		t.Fatalf("models %+v", ms)
	}
	m := ms[0]
	if !m.Loaded || m.Ctx != 40960 || m.SizeMiB != 5120 || m.Backend != BackendLlamaCpp {
		t.Errorf("model %+v", m)
	}
	if b.Slots(m) != 4 {
		t.Errorf("slots %d", b.Slots(m))
	}
	if _, err := b.Load(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := b.Unload(ctx, m); err != nil {
		t.Fatal(err)
	}
	if loads != 0 {
		t.Errorf("a single-model server got %d load/unload requests", loads)
	}
}

func TestLlamaServerUnreachableAndDisabled(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + l.Addr().String()
	l.Close()
	if testLlamaServer(url).Available() {
		t.Error("available while nothing listens")
	}
	srv := httptest.NewServer(newFakeRouter().handler())
	defer srv.Close()
	b := testLlamaServer(srv.URL)
	b.cfg.Engines.LlamaCpp.Enabled = false
	if b.Available() {
		t.Error("available while llama.cpp is off")
	}
}

// Delete removes a router model's file only inside model_dirs.
func TestLlamaServerDelete(t *testing.T) {
	dir := t.TempDir()
	inside := filepath.Join(dir, "owner", "repo", "qwen3-8b.gguf")
	if err := os.MkdirAll(filepath.Dir(inside), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{inside, inside + SourceSuffix} {
		if err := os.WriteFile(p, []byte("GGUF"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "gemma.gguf")
	if err := os.WriteFile(outside, []byte("GGUF"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFakeRouter()
	f.args["qwen3-8b"] = []string{"--model", inside}
	f.args["gemma-3-4b"] = []string{"--model", outside}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	b := testLlamaServer(srv.URL)
	b.cfg.Engines.LlamaCpp.ModelDirs = []string{dir}
	ms, err := b.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ms[0].Path != inside || ms[0].SizeMiB != 1 {
		t.Errorf("visible file: %+v", ms[0])
	}
	if ms[2].Path != "" {
		t.Errorf("no file: %+v", ms[2])
	}
	if err := b.Delete(context.Background(), ms[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Errorf("file left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "owner")); !os.IsNotExist(err) {
		t.Errorf("empty folders left: %v", err)
	}
	if err := b.Delete(context.Background(), ms[1]); !errors.Is(err, ErrNotDeletable) {
		t.Errorf("outside model_dirs: %v", err)
	}
	if err := b.Delete(context.Background(), ms[2]); !errors.Is(err, ErrNotDeletable) {
		t.Errorf("unknown file: %v", err)
	}
}

// With engines.llamacpp.url set, the manager uses that server and starts
// no llama-server of its own.
func TestManagerUsesLlamaServerURL(t *testing.T) {
	srv := httptest.NewServer(newFakeRouter().handler())
	defer srv.Close()
	cfg := config.Defaults()
	cfg.Engines.LlamaCpp.URL = srv.URL
	cfg.Engines.LMStudio.Enabled = false
	m := NewManager(cfg, nil, quietLog())
	if len(m.backends) != 1 {
		t.Fatalf("backends %d", len(m.backends))
	}
	if _, ok := m.backends[0].(*llamaServer); !ok {
		t.Fatalf("backend %T, want *llamaServer", m.backends[0])
	}
	ms := m.Models(context.Background())
	if len(ms) != 3 || ms[1].ID != "gemma-3-4b" || !ms[1].Loaded {
		t.Fatalf("models %+v", ms)
	}

	cfg = config.Defaults()
	cfg.Engines.LMStudio.Enabled = false
	m = NewManager(cfg, nil, quietLog())
	if len(m.backends) != 1 {
		t.Fatalf("backends %d", len(m.backends))
	}
	if _, ok := m.backends[0].(*llamaCpp); !ok {
		t.Fatalf("without a URL: backend %T, want *llamaCpp", m.backends[0])
	}
}
