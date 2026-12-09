package handlers

import (
	"net/http"
	"time"

	"github.com/birdple/falco/internal/version"
)

// HandleHealth handles liveness probe requests for load balancers and
// orchestrators without performing backend storage I/O. Storage checks belong
// on /health/ready.
func (h *Handler) HandleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		return
	}

	health := map[string]any{
		"status":  "healthy",
		"version": version.Version,
		"commit":  version.Commit,
		"uptime":  time.Since(h.startTime).String(),
	}

	writeJSON(w, http.StatusOK, health)
}
