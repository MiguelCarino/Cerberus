package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"carino.systems/cerberus/internal/config"
)

// llamaServerProbeTTL is how long a reachability check is trusted.
const llamaServerProbeTTL = 30 * time.Second

// DefaultLlamaServerURL is where llama-server listens unless told otherwise
// (its --port default).
const DefaultLlamaServerURL = "http://127.0.0.1:8080"

// llamaServer drives a llama-server that runs on its own (engines.llamacpp.url):
// in router mode (--models-dir) it lists every model with its status from
// GET /models and loads and unloads them with POST /models/load and
// /models/unload; a server started with one model (-m, -hf) has that model
// loaded for as long as it runs. Its models are llama.cpp models
// (BackendLlamaCpp), so the gateway's llama.cpp features (prompt progress,
// the /slots stall probe, token counting) apply to them as well.
type llamaServer struct {
	cfg     *config.Config
	live    atomic.Pointer[config.Config] // set by reload
	url     string
	timeout time.Duration
	log     *slog.Logger
	http    *http.Client // injectable for tests
	poll    time.Duration

	mu        sync.Mutex
	up        bool
	probed    time.Time
	loggedOff bool // "unreachable" already logged since the last success
	router    bool // the last listing came from GET /models (router mode)
	slots     map[string]int
	paths     map[string]string // model ID -> its .gguf file, when Cerberus can see it
	ours      map[string]bool   // router models Cerberus loaded (unloaded on Shutdown)
}

func newLlamaServer(cfg *config.Config, log *slog.Logger) *llamaServer {
	timeout := time.Duration(cfg.Engines.LoadTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 180 * time.Second
	}
	return &llamaServer{cfg: cfg, url: trimSlash(strings.TrimSuffix(trimSlash(cfg.Engines.LlamaCpp.URL), "/v1")),
		timeout: timeout, log: log, http: defaultHTTPClient, poll: 250 * time.Millisecond,
		slots: map[string]int{}, ours: map[string]bool{}}
}

func (b *llamaServer) Name() string { return BackendLlamaCpp }

func (b *llamaServer) reload(cfg *config.Config) { b.live.Store(cfg) }

func (b *llamaServer) conf() *config.Config {
	if c := b.live.Load(); c != nil {
		return c
	}
	return b.cfg
}

// Available probes GET /health (cached); unreachable is logged once at debug.
func (b *llamaServer) Available() bool {
	if !b.cfg.Engines.LlamaCpp.Enabled || b.url == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.probed.IsZero() && time.Since(b.probed) < llamaServerProbeTTL {
		return b.up
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b.up = getOK(ctx, b.http, b.url+"/health", nil)
	b.probed = time.Now()
	if b.up {
		b.loggedOff = false
	} else if !b.loggedOff {
		b.loggedOff = true
		b.log.Debug("llama-server unreachable", "url", b.url)
	}
	return b.up
}

// markDown forgets a positive probe after a failed request.
func (b *llamaServer) markDown() {
	b.mu.Lock()
	b.probed = time.Time{}
	b.mu.Unlock()
}

// routerModel is one entry of a router's GET /models.
type routerModel struct {
	ID     string `json:"id"`
	Status struct {
		Value    string   `json:"value"` // loaded | loading | unloaded | …
		Args     []string `json:"args"`
		Failed   bool     `json:"failed"`
		ExitCode int      `json:"exit_code"`
	} `json:"status"`
	Architecture struct {
		InputModalities []string `json:"input_modalities"`
	} `json:"architecture"`
	Meta *struct {
		Size int64 `json:"size"`
	} `json:"meta"`
}

// argValue is the value of the first of names in a llama-server command line.
func argValue(args []string, names ...string) string {
	for i, a := range args {
		for _, n := range names {
			if a == n && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(a, n+"="); ok {
				return v
			}
		}
	}
	return ""
}

// info turns a router entry into a ModelInfo. The context is the one the
// server starts the model with (--ctx-size); without it the context is not
// known (context_length is what the model was trained for, often far more
// than the server allocates, and would swell the VRAM estimate);
// the size and Path are the .gguf file's when Cerberus can see it (the
// server runs on this machine, or shares the folder).
func (m routerModel) info() ModelInfo {
	args := m.Status.Args
	info := ModelInfo{ID: m.ID, Backend: BackendLlamaCpp, Name: m.ID, Local: true,
		Loaded: m.Status.Value == "loaded",
		Vision: slices.Contains(m.Architecture.InputModalities, "image") || argValue(args, "--mmproj", "-mm") != ""}
	if n, err := strconv.Atoi(argValue(args, "--ctx-size", "-c")); err == nil && n > 0 {
		info.Ctx = n
	}
	if m.Meta != nil && m.Meta.Size > 0 {
		info.SizeMiB = mib(m.Meta.Size)
	}
	if p := argValue(args, "--model", "-m"); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			if info.SizeMiB == 0 {
				info.SizeMiB = mib(st.Size())
			}
			info.Path = p
		}
	}
	return info
}

// parallel is the --parallel the server starts the model with (0 unknown).
func (m routerModel) parallel() int {
	n, _ := strconv.Atoi(argValue(m.Status.Args, "--parallel", "-np"))
	return max(n, 0)
}

// get fetches path into out. A 404 is errNoRoute.
func (b *llamaServer) get(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.url+path, nil)
	if err != nil {
		return err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		b.markDown()
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return errNoRoute
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("llama-server %s: %s", path, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil {
		return fmt.Errorf("llama-server %s: %w", path, err)
	}
	return nil
}

var errNoRoute = errors.New("no such route")

// models is GET /models (GET /v1/models on a server without it). router
// is true when the entries carry a status: a router (--models-dir) lists
// every model it can load; a server started with one model lists that one,
// loaded for as long as it runs.
func (b *llamaServer) models(ctx context.Context) (ms []routerModel, router bool, err error) {
	var body struct {
		Data []routerModel `json:"data"`
	}
	err = b.get(ctx, "/models", &body)
	if errors.Is(err, errNoRoute) {
		err = b.get(ctx, "/v1/models", &body)
	}
	if err != nil {
		return nil, false, err
	}
	for _, m := range body.Data {
		if m.Status.Value != "" {
			router = true
		}
	}
	return body.Data, router, nil
}

// List reads the router's models with their status, or the one model of a
// single-model server (always loaded; its context and slots from /props).
func (b *llamaServer) List(ctx context.Context) ([]ModelInfo, error) {
	ms, router, err := b.models(ctx)
	if err != nil {
		return nil, err
	}
	var props struct {
		TotalSlots int `json:"total_slots"`
		Settings   struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		Modalities struct {
			Vision bool `json:"vision"`
		} `json:"modalities"`
	}
	if !router && len(ms) > 0 {
		if err := b.get(ctx, "/props", &props); err != nil {
			b.log.Debug("llama-server props failed", "err", err)
		}
	}
	out := make([]ModelInfo, 0, len(ms))
	slots := make(map[string]int, len(ms))
	paths := map[string]string{}
	for _, m := range ms {
		if m.ID == "" {
			continue
		}
		info := m.info()
		n := m.parallel()
		if !router {
			info.Loaded = true
			info.Ctx = max(props.Settings.NCtx, info.Ctx)
			info.Vision = info.Vision || props.Modalities.Vision
			n = props.TotalSlots
		}
		out = append(out, info)
		if n > 0 {
			slots[m.ID] = n
		}
		if info.Path != "" {
			paths[m.ID] = info.Path
		}
	}
	b.mu.Lock()
	b.router, b.slots, b.paths = router, slots, paths
	b.mu.Unlock()
	return out, nil
}

// isRouter reports whether the last listing came from a router.
func (b *llamaServer) isRouter() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.router
}

// post sends POST path {"model": name} and returns the status and body.
func (b *llamaServer) post(ctx context.Context, path, name string) (int, string, error) {
	raw, _ := json.Marshal(map[string]string{"model": name})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.url+path, bytes.NewReader(raw))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.http.Do(req)
	if err != nil {
		b.markDown()
		return 0, "", err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, errorMessage(msg), nil
}

// errorMessage is llama-server's {"error":{"message":…}}, else the body.
func errorMessage(raw []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return strings.TrimSpace(string(raw))
}

// status is name's entry in the server's list (ok false when it is not
// there). A single-model server's entry has no status: it is loaded.
func (b *llamaServer) status(ctx context.Context, name string) (routerModel, bool, error) {
	ms, _, err := b.models(ctx)
	if err != nil {
		return routerModel{}, false, err
	}
	for _, m := range ms {
		if m.ID == name {
			return m, true, nil
		}
	}
	return routerModel{}, false, nil
}

// Load asks a router to load m (POST /models/load) and waits until its
// status is "loaded". A single-model server has its model loaded already.
func (b *llamaServer) Load(ctx context.Context, m ModelInfo) (Endpoint, error) {
	name := modelName(m)
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	st, found, err := b.status(ctx, name)
	switch {
	case err != nil:
		return Endpoint{}, fmt.Errorf("llamacpp load %s: %w", m.ID, err)
	case !found:
		return Endpoint{}, fmt.Errorf("llamacpp: %w: %s", ErrUnknownModel, m.ID)
	case st.Status.Value == "loaded", st.Status.Value == "":
		return b.Endpoint(m), nil // "": one model, loaded while the server runs
	}
	if st.Status.Value != "loading" {
		code, msg, err := b.post(ctx, "/models/load", name)
		if err != nil {
			return Endpoint{}, fmt.Errorf("llamacpp load %s: %w", m.ID, err)
		}
		if code/100 != 2 {
			// Someone else may have asked for it meanwhile: the status says.
			if cur, ok, _ := b.status(ctx, name); !ok || (cur.Status.Value != "loaded" && cur.Status.Value != "loading") {
				if code == http.StatusBadRequest && strings.Contains(strings.ToLower(msg), "not found") {
					return Endpoint{}, fmt.Errorf("llamacpp: %w: %s", ErrUnknownModel, m.ID)
				}
				return Endpoint{}, fmt.Errorf("llamacpp load %s: HTTP %d: %s", m.ID, code, msg)
			}
		}
	}
	if err := b.waitLoaded(ctx, name); err != nil {
		return Endpoint{}, fmt.Errorf("llamacpp load %s: %w", m.ID, err)
	}
	b.mu.Lock()
	b.ours[name] = true
	b.mu.Unlock()
	b.log.Info("model loaded", "backend", BackendLlamaCpp, "server", b.url, "model", m.ID)
	return b.Endpoint(m), nil
}

// waitLoaded polls the router until name is loaded, its load failed, or
// ctx ends.
func (b *llamaServer) waitLoaded(ctx context.Context, name string) error {
	delay := b.poll
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for the model to load: %w", ctx.Err())
		case <-t.C:
		}
		st, found, err := b.status(ctx, name)
		switch {
		case err != nil && ctx.Err() != nil:
			return fmt.Errorf("waiting for the model to load: %w", ctx.Err())
		case err != nil:
			b.log.Debug("llama-server status failed", "model", name, "err", err)
		case !found:
			return fmt.Errorf("%w: %s", ErrUnknownModel, name)
		case st.Status.Value == "loaded":
			return nil
		case st.Status.Failed:
			return fmt.Errorf("llama-server could not load it (exit code %d; see llama-server's log)", st.Status.ExitCode)
		}
		delay = min(delay*2, 2*time.Second)
		t.Reset(delay)
	}
}

// Unload asks a router to unload m (POST /models/unload). A single-model
// server cannot unload its model: that is not an error.
func (b *llamaServer) Unload(ctx context.Context, m ModelInfo) error {
	if !b.isRouter() {
		return nil
	}
	name := modelName(m)
	b.mu.Lock()
	delete(b.ours, name)
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	code, msg, err := b.post(ctx, "/models/unload", name)
	if err != nil {
		return fmt.Errorf("llamacpp unload %s: %w", m.ID, err)
	}
	if code/100 != 2 {
		// Already unloaded (by its idle timer or another client) is fine.
		if st, ok, serr := b.status(ctx, name); serr == nil && (!ok || st.Status.Value == "unloaded") {
			return nil
		}
		return fmt.Errorf("llamacpp unload %s: HTTP %d: %s", m.ID, code, msg)
	}
	b.log.Info("model unloaded", "backend", BackendLlamaCpp, "server", b.url, "model", m.ID)
	return nil
}

// Shutdown unloads the router models Cerberus loaded (shutdowner), as the
// idle reaper would have: a server with no idle timer of its own would
// otherwise keep them in memory after Cerberus stops.
func (b *llamaServer) Shutdown(ctx context.Context) {
	b.mu.Lock()
	names := make([]string, 0, len(b.ours))
	for n := range b.ours {
		names = append(names, n)
	}
	b.mu.Unlock()
	slices.Sort(names)
	for _, n := range names {
		if ctx.Err() != nil {
			return
		}
		if err := b.Unload(ctx, ModelInfo{ID: n, Name: n}); err != nil {
			b.log.Warn("unload on shutdown failed", "backend", BackendLlamaCpp, "model", n, "err", err)
		}
	}
}

// Slots is models[].parallel, else the --parallel the server gives the
// model (router) or its total_slots (one model), else 1.
func (b *llamaServer) Slots(m ModelInfo) int {
	if mc := modelConfig(b.conf(), m.ID); mc != nil && mc.Parallel > 0 {
		return mc.Parallel
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := b.slots[m.ID]; n > 0 {
		return n
	}
	return 1
}

func (b *llamaServer) Endpoint(m ModelInfo) Endpoint {
	return Endpoint{BaseURL: b.url + "/v1", Model: modelName(m), Local: true, Backend: BackendLlamaCpp}
}

// Delete removes a router model's .gguf file when it lies in one of
// engines.llamacpp.model_dirs (the folder the server's --models-dir shares
// with Cerberus, where Get models saves). Anything else stays: the server
// owns it.
func (b *llamaServer) Delete(ctx context.Context, m ModelInfo) error {
	b.mu.Lock()
	path := b.paths[m.ID]
	b.mu.Unlock()
	if path == "" {
		return fmt.Errorf("%w: Cerberus cannot see the file of %s (remove it where llama-server keeps its models)", ErrNotDeletable, m.ID)
	}
	for _, root := range b.conf().Engines.LlamaCpp.ModelDirs {
		root = expandHome(root)
		if root == "" || !within(filepath.Clean(root), filepath.Clean(path)) {
			continue
		}
		_ = removeInside(root, path+SourceSuffix, false)
		if err := removeInside(root, path, false); err != nil {
			return err
		}
		b.mu.Lock()
		delete(b.paths, m.ID)
		b.mu.Unlock()
		return nil
	}
	return fmt.Errorf("%w: %s is not in a llamacpp.model_dirs folder (remove it where llama-server keeps its models)", ErrNotDeletable, path)
}
