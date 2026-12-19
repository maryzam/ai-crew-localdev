package broker

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"

	"github.com/maryzam/ai-crew-localdev/internal/product/github"
)

func (g *githubAccess) serveRead(w http.ResponseWriter, r *http.Request) {
	if g.spec.GitHubUser == "" {
		http.Error(w, "this run uses the GitHub App read token", http.StatusForbidden)
		return
	}
	var args []string
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&args); err != nil {
		http.Error(w, "invalid GitHub read request", http.StatusBadRequest)
		return
	}
	if err := github.ValidateRead(args); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if !g.admit(r) {
		return
	}
	defer func() { <-g.job }()
	token, status, err := g.obtain(r.Context(), "github.read_authorized")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	if slices.Equal(args, []string{"api", "user", "--jq", ".login"}) {
		reply(w, github.ReadResult{Output: token.User + "\n"})
		return
	}
	if slices.Equal(args, []string{"api", "user"}) {
		user, _ := json.Marshal(map[string]string{"login": token.User})
		reply(w, github.ReadResult{Output: string(user) + "\n"})
		return
	}
	result, err := github.ReadWithCLI(r.Context(), filepath.Join(g.daemon.stateDir, "github-cli"), token, args)
	if err != nil {
		http.Error(w, hostFailure, http.StatusBadGateway)
		return
	}
	reply(w, result)
}
