package broker

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"
)

const fetchBudget = 5 * time.Minute

func (g *githubAccess) serveFetch(w http.ResponseWriter, r *http.Request) {
	requested := r.PathValue("owner") + "/" + strings.TrimSuffix(r.PathValue("repository"), ".git")
	if g.spec.GitHubUser == "" || !strings.EqualFold(requested, g.spec.Repository) {
		http.Error(w, "this run can fetch only its configured GitHub repository", http.StatusForbidden)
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
	token, status, err := g.obtain(r.Context(), "github.fetch_authorized")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	var input io.Reader
	if r.Method == http.MethodPost {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err != nil {
			http.Error(w, "Git fetch request could not be read within its limits", http.StatusBadRequest)
			return
		}
		input = bytes.NewReader(data)
	}
	response, err := g.daemon.gateway.FetchPack(r.Context(), g.spec.Repository, token.Value, r.Header.Get("Git-Protocol") == "version=2", input, fetchBudget)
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
