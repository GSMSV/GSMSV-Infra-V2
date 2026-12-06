package api

import (
	"context"
	"net/http"
)

// syncHandler는 선언형 맞추기 엔드포인트다. 멱등 키 없이 동기로 200을 답한다 (규약 4.1).
// apply는 읽은 본문으로 대상을 맞추고 응답 본문을 준다.
func syncHandler[B, R any](apply func(ctx context.Context, r *http.Request, body B) (R, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body B
		if err := decode(w, r, &body); err != nil {
			writeErr(w, r, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()
		res, err := apply(ctx, r, body)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}
