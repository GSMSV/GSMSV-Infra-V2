package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

var requestIDPattern = regexp.MustCompile(`^req-[A-Za-z0-9_-]{1,64}$`)

type requestIDKey struct{}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

// withRequestID는 요청 id를 정해 응답 헤더와 context에 싣고, 요청마다 로그 한 줄을 남긴다.
// 헤더·본문은 비밀값이 섞일 수 있어 로그에 남기지 않는다.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := r.Header.Get("X-Request-Id")
		if !requestIDPattern.MatchString(id) {
			b := make([]byte, 16)
			rand.Read(b)
			id = "req-" + hex.EncodeToString(b)
		}
		w.Header().Set("X-Request-Id", id)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id))
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		// r.Pattern은 ServeMux가 같은 요청에 채워 넣는다.
		slog.Info("request",
			"method", r.Method,
			"route", r.Pattern,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"request_id", id,
		)
	})
}

// deferredCodes는 경로마다 명세가 작업 오류로만 알리는 code다. X-Fake-Fail에 이 code를 실으면
// 접수한 뒤 작업을 그 code로 실패시킨다 (규약 9장). 동기로 답하면 Server가 실제와 다른 길을 시험하게 된다.
// 동기 오류이기도 한 code(UPSTREAM_TIMEOUT 등)는 넣지 않는다.
var deferredCodes = map[string][]string{
	"POST /vms":               {"VMID_TAKEN", "NODE_CAPACITY", "TEMPLATE_NOT_FOUND", "DISK_SHRINK_NOT_ALLOWED", "GUEST_INIT_FAILED"},
	"POST /vms/{vm_id}/power": {"NODE_CAPACITY"},
	"PATCH /vms/{vm_id}/spec": {"NODE_CAPACITY"},
	"POST /vms/{vm_id}/snapshots/{snap_id}/restore": {"NODE_CAPACITY"},
}

// fakeFail은 X-Fake-Fail에 적힌 code의 오류로 답한다. Server가 오류 처리를 시험할 때 쓴다.
func fakeFail(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := r.Header.Get("X-Fake-Fail")
		if code == "" {
			mux.ServeHTTP(w, r)
			return
		}
		if _, ok := codeStatus[code]; !ok {
			writeErr(w, r, job.Invalid("INVALID_REQUEST", job.Field{Field: "X-Fake-Fail", Reason: "unknown_code"}))
			return
		}
		if _, pattern := mux.Handler(r); slices.Contains(deferredCodes[pattern], code) {
			if ctx, ok := proxmox.WithFakeFail(r.Context(), code); ok {
				fr := r.WithContext(ctx)
				mux.ServeHTTP(w, fr)
				// ServeMux는 받은 요청 사본에 경로를 적으므로, 요청 로그가 읽는 r에 옮겨 둔다.
				r.Pattern = fr.Pattern
				return
			}
		}
		writeError(w, r, code, nil)
	})
}

func requireSecret(secret string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 시크릿이 비어 있으면 헤더 없는 요청과 같아지므로, 설정이 비었을 때도 열리지 않게 모두 거절한다.
		if secret == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Internal-Secret")), []byte(secret)) != 1 {
			writeError(w, r, "UNAUTHENTICATED", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}
