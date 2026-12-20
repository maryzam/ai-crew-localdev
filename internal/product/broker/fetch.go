package broker

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	fetchBudget       = 5 * time.Minute
	fetchRequestLimit = 4 << 20
)

func (g *githubAccess) serveFetch(w http.ResponseWriter, r *http.Request) {
	requested := r.PathValue("owner") + "/" + strings.TrimSuffix(r.PathValue("repository"), ".git")
	if g.spec.GitHubUser == "" || !strings.EqualFold(requested, g.spec.Repository) {
		http.Error(w, "this run can fetch only its configured GitHub repository", http.StatusForbidden)
		return
	}
	if r.Method == http.MethodGet && r.URL.RawQuery != "service=git-upload-pack" {
		http.Error(w, "Git fetch requires the git-upload-pack service", http.StatusBadRequest)
		return
	}
	if !g.admit(r) {
		return
	}
	defer func() { <-g.job }()
	deadline := time.Now().Add(fetchBudget)
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline)
	var input io.Reader
	if r.Method == http.MethodPost {
		var status int
		input, status = fetchRequest(w, r)
		if status != 0 {
			http.Error(w, "Git fetch request has invalid encoding or exceeds its size limit", status)
			return
		}
	}
	token, status, err := g.obtain(r.Context(), "github.fetch_authorized")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	response, err := g.daemon.gateway.FetchPack(r.Context(), g.spec.Repository, token.Value, r.Header.Get("Git-Protocol"), input, fetchBudget)
	if err != nil {
		http.Error(w, hostFailure, http.StatusBadGateway)
		return
	}
	defer func() { _ = response.Body.Close() }()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", response.Header.Get("Content-Type"))
	if _, err := io.CopyN(w, response.Body, (1<<30)+1); err != io.EOF {
		_ = g.daemon.audit.run(g.spec.Run, "github.fetch_failed", map[string]string{"repository": g.spec.Repository})
		panic(http.ErrAbortHandler)
	}
}

func fetchRequest(w http.ResponseWriter, r *http.Request) (io.Reader, int) {
	var input io.Reader = http.MaxBytesReader(w, r.Body, fetchRequestLimit)
	switch strings.ToLower(r.Header.Get("Content-Encoding")) {
	case "", "identity":
	case "gzip":
		compressed, err := gzip.NewReader(input)
		if err != nil {
			return nil, http.StatusBadRequest
		}
		defer func() { _ = compressed.Close() }()
		input = compressed
	default:
		return nil, http.StatusUnsupportedMediaType
	}
	data, err := io.ReadAll(io.LimitReader(input, fetchRequestLimit+1))
	if err != nil || len(data) > fetchRequestLimit {
		return nil, http.StatusBadRequest
	}
	return bytes.NewReader(data), 0
}
