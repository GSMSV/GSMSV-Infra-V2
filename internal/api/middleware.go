package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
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

// fakeFail은 X-Fake-Fail에 적힌 code의 오류로 답한다. Server가 오류 처리를 시험할 때 쓴다.
func fakeFail(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := r.Header.Get("X-Fake-Fail")
		if code == "" {
			next.ServeHTTP(w, r)
			return
		}
		if _, ok := codeStatus[code]; !ok {
			writeErr(w, r, job.Invalid("INVALID_REQUEST", job.Field{Field: "X-Fake-Fail", Reason: "unknown_code"}))
			return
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
