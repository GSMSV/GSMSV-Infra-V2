package api

import (
	"context"
	"net/http"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/node"
)

func listNodes(nodes *node.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var refresh bool
		switch r.URL.Query().Get("refresh") {
		case "", "false":
		case "true":
			refresh = true
		default:
			writeErr(w, r, job.Invalid("INVALID_REQUEST", job.Field{Field: "refresh", Reason: "invalid_format"}))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()
		writeJSON(w, http.StatusOK, map[string]any{"items": nodes.List(ctx, refresh)})
	}
}

func listNodeVMs(nodes *node.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()
		l, err := nodes.VMs(ctx, r.PathValue("node"))
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, l)
	}
}
