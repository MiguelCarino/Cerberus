package downloads

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Hugging Face repo references for llama.cpp, written the way llama-server
// takes them (llama-server -hf <owner>/<repo>[:<quant>]): the repo's .gguf
// file for that quantization (Q4_K_M when none is named, as llama-server
// does), the first file of a split set, projectors (mmproj) left out. The
// file is looked up in the repo's file list, then downloaded like a link.

// DefaultQuant is the quantization taken when a reference names none
// (llama-server -hf's default).
const DefaultQuant = "Q4_K_M"

// hfRepoRef matches owner/repo[:quant].
var hfRepoRef = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]{0,95})/([A-Za-z0-9][A-Za-z0-9._-]{0,95})(?::([A-Za-z0-9._-]{1,40}))?$`)

// isHFRepoRef reports whether ref looks like owner/repo[:quant].
func isHFRepoRef(ref string) bool {
	m := hfRepoRef.FindStringSubmatch(ref)
	return m != nil && !strings.Contains(m[1]+m[2], "..")
}

// parseHFRepoRef splits owner/repo[:quant]; quant is "" when none is named.
func parseHFRepoRef(ref string) (owner, repo, quant string, err error) {
	m := hfRepoRef.FindStringSubmatch(strings.TrimSpace(ref))
	if m == nil || strings.Contains(m[1]+m[2], "..") {
		return "", "", "", fmt.Errorf("%w: a Hugging Face model looks like owner/repo or owner/repo:Q4_K_M (as llama-server -hf takes it), or paste a .gguf link", ErrBadRef)
	}
	return m[1], m[2], m[3], nil
}

// hfRepoFile is one entry of a repo's file list.
type hfRepoFile struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

// quantOf is the quantization a .gguf file name carries after its last
// '-', '.' or '_' separator ("Qwen3-8B-Q4_K_M.gguf" is Q4_K_M; a split
// file's -00001-of-00003 is left out first). "" when the name has none.
func quantOf(file string) string {
	stem := strings.TrimSuffix(path.Base(file), path.Ext(file))
	if m := shardRe.FindStringSubmatch(stem); m != nil {
		stem = strings.TrimSuffix(stem, m[0])
	}
	i := strings.LastIndexAny(stem, "-.")
	if i < 0 {
		return ""
	}
	return stem[i+1:]
}

// pickGGUF chooses the file for quant from a repo's paths: the first
// (sorted) .gguf whose quantization is quant, ignoring case, or else
// whose name contains it; a split set's first file; never a projector.
// With quant "" it takes DefaultQuant, else the first model file. The
// quantizations on offer come back when none matches.
func pickGGUF(paths []string, quant string) (file string, offered []string) {
	var models []string
	for _, p := range paths {
		low := strings.ToLower(path.Base(p))
		if !strings.HasSuffix(low, ".gguf") || strings.Contains(low, "mmproj") {
			continue
		}
		stem := strings.TrimSuffix(path.Base(p), path.Ext(p))
		if m := shardRe.FindStringSubmatch(stem); m != nil && m[1] != "00001" {
			continue // a split set is asked for by its first file
		}
		models = append(models, p)
	}
	slices.Sort(models)
	for _, p := range models {
		if q := quantOf(p); q != "" && !slices.ContainsFunc(offered, func(o string) bool { return strings.EqualFold(o, q) }) {
			offered = append(offered, q)
		}
	}
	want := quant
	if want == "" {
		want = DefaultQuant
	}
	for _, p := range models {
		if strings.EqualFold(quantOf(p), want) {
			return p, offered
		}
	}
	for _, p := range models {
		if strings.Contains(strings.ToUpper(path.Base(p)), strings.ToUpper(want)) {
			return p, offered
		}
	}
	if quant == "" && len(models) > 0 {
		return models[0], offered
	}
	return "", offered
}

// resolveHFRepo turns owner/repo[:quant] into the download link of its
// .gguf file. A repo without that quantization fails, and the item
// suggests the ones it has.
func (m *Manager) resolveHFRepo(ctx context.Context, j *job, ref string) (hfSource, error) {
	owner, repo, quant, err := parseHFRepoRef(ref)
	if err != nil {
		return hfSource{}, err
	}
	m.update(j, true, func(it *Item) { it.Status = "looking for the file on Hugging Face" })
	u := "https://huggingface.co/api/models/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/tree/main?recursive=true"
	if err := m.checkURL(u, false); err != nil {
		return hfSource{}, err
	}
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(lctx, http.MethodGet, u, nil)
	if err != nil {
		return hfSource{}, err
	}
	req.Header.Set("User-Agent", "cerberus")
	resp, err := m.hfClient(&linkedInfo{}).Do(req)
	if err != nil {
		return hfSource{}, fmt.Errorf("Hugging Face: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized:
		m.suggestRepos(ctx, j, owner+"/"+repo)
		return hfSource{}, fmt.Errorf("%w: Hugging Face has no public repo %s/%s", ErrBadRef, owner, repo)
	case resp.StatusCode != http.StatusOK:
		return hfSource{}, fmt.Errorf("Hugging Face %s/%s: %s", owner, repo, resp.Status)
	}
	var files []hfRepoFile
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&files); err != nil {
		return hfSource{}, fmt.Errorf("Hugging Face %s/%s: %w", owner, repo, err)
	}
	var paths []string
	for _, f := range files {
		if f.Type == "file" {
			paths = append(paths, f.Path)
		}
	}
	file, offered := pickGGUF(paths, quant)
	if file == "" {
		if len(offered) == 0 {
			m.suggestRepos(ctx, j, owner+"/"+repo)
			return hfSource{}, fmt.Errorf("%w: %s/%s has no .gguf model file (llama.cpp runs GGUF models)", ErrBadRef, owner, repo)
		}
		sug := make([]string, 0, min(len(offered), 6))
		for _, q := range offered[:min(len(offered), 6)] {
			sug = append(sug, owner+"/"+repo+":"+q)
		}
		m.update(j, true, func(it *Item) { it.Suggest = sug })
		return hfSource{}, fmt.Errorf("%w: %s/%s has no %s file; it has %s", ErrBadRef, owner, repo, quant, strings.Join(offered, ", "))
	}
	segs := strings.Split(file, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	src, err := parseHFURL("https://huggingface.co/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/resolve/main/" + strings.Join(segs, "/"))
	if err != nil {
		return hfSource{}, err
	}
	m.update(j, true, func(it *Item) { it.Status = ""; it.Name = src.file })
	return src, nil
}

// suggestRepos fills the item's suggestions after a repo with no GGUF:
// the most downloaded GGUF builds of it on Hugging Face and, when LM
// Studio is installed, the name for its catalogue (lms qwen/qwen3-8b).
func (m *Manager) suggestRepos(ctx context.Context, j *job, ref string) {
	sug := m.ggufRepos(ctx, ref)
	if c := m.opt.Config(); c.Engines.LMStudio.Enabled && m.opt.LMSBinary() != "" {
		sug = append(sug, "lms "+ref)
	}
	if len(sug) > 0 {
		m.update(j, true, func(it *Item) { it.Suggest = sug })
	}
}
