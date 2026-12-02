package api

import (
	"context"
	"net/http"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/firewall"
)

// syncFirewall은 선언형 맞추기라 멱등 키 없이 동기로 200을 답한다 (규약 4.1).
func syncFirewall(fw *firewall.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body firewall.Request
		if err := decode(w, r, &body); err != nil {
			writeErr(w, r, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()
		res, err := fw.Sync(ctx, r.PathValue("vm_id"), body)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}
