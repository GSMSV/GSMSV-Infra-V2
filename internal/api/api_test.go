package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/api"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
)

const secret = "test-secret"

// call은 핸들러에 본문 없는 요청 하나를 보내고 응답과 JSON 본문을 돌려준다.
func call(t *testing.T, h http.Handler, method, path string, header map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return send(t, h, method, path, header, "")
}

// send는 call에 요청 본문을 더한 것이다.
func send(t *testing.T, h http.Handler, method, path string, header map[string]string, reqBody string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(reqBody))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s %s: Content-Type = %q, want application/json", method, path, ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s %s: body is not JSON: %v (%q)", method, path, err, rec.Body.String())
	}
	return rec, body
}

func keys(m map[string]any) []string {
	return slices.Sorted(maps.Keys(m))
}

func authed(extra map[string]string) map[string]string {
	h := map[string]string{"X-Internal-Secret": secret}
	maps.Copy(h, extra)
	return h
}

// wantError는 InternalError 본문(규약 5.1)인지 확인한다.
func wantError(t *testing.T, rec *httptest.ResponseRecorder, body map[string]any, status int, code string, retryable bool) {
	t.Helper()
	if rec.Code != status || body["code"] != code || body["retryable"] != retryable {
		t.Fatalf("got %d %v, want %d code=%s retryable=%v", rec.Code, body, status, code, retryable)
	}
	if _, ok := body["message"]; ok {
		t.Fatalf("error body has a message field: %v", body)
	}
	if body["request_id"] == nil || body["request_id"] != rec.Header().Get("X-Request-Id") {
		t.Fatalf("request_id %v differs from X-Request-Id header %q", body["request_id"], rec.Header().Get("X-Request-Id"))
	}
}

// wantFieldDetail은 details가 웹 API의 fields[] 모양으로 잘못된 입력 하나를 가리키는지 확인한다.
func wantFieldDetail(t *testing.T, body map[string]any, field, reason string) {
	t.Helper()
	got, _ := json.Marshal(body["details"])
	want, _ := json.Marshal(map[string]any{"fields": []map[string]string{{"field": field, "reason": reason}}})
	if string(got) != string(want) {
		t.Fatalf("details = %s, want %s", got, want)
	}
}

// wantSynced는 개수를 세는 선언형 맞추기의 200 응답(방화벽·포트)인지 확인한다.
func wantSynced(t *testing.T, rec *httptest.ResponseRecorder, body map[string]any, added, removed int) {
	t.Helper()
	want := map[string]any{"applied": true, "added": float64(added), "removed": float64(removed)}
	if rec.Code != http.StatusOK || !reflect.DeepEqual(body, want) {
		t.Fatalf("got %d %v, want 200 %v", rec.Code, body, want)
	}
}

// pending은 goroutine에서 보낸 요청이다. 끝나면 done이 닫힌다. goroutine 안에서는 t.Fatal을 쓸 수 없어서 응답 기록만 받는다.
type pending struct {
	rec  *httptest.ResponseRecorder
	done chan struct{}
}

// putAsync는 path로 PUT을 goroutine에서 보낸다.
func putAsync(h http.Handler, path, body string) pending {
	p := pending{httptest.NewRecorder(), make(chan struct{})}
	go func() {
		defer close(p.done)
		req := httptest.NewRequest("PUT", path, strings.NewReader(body))
		req.Header.Set("X-Internal-Secret", secret)
		h.ServeHTTP(p.rec, req)
	}()
	return p
}

func (p pending) finished() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func TestHealthzNeedsNoAuth(t *testing.T) {
	h := api.New(api.Config{Secret: secret, BootID: "boot-k3m9x2p7q4ta"})
	rec, body := call(t, h, "GET", "/healthz", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := keys(body); !slices.Equal(got, []string{"boot_id", "status"}) {
		t.Fatalf("fields = %v, want the spec example's [boot_id status]", got)
	}
	if body["status"] != "up" || body["boot_id"] != "boot-k3m9x2p7q4ta" {
		t.Fatalf("body = %v", body)
	}
}

func TestReadyz(t *testing.T) {
	up := func(context.Context) error { return nil }
	down := func(context.Context) error { return errors.New("unreachable") }

	t.Run("all up", func(t *testing.T) {
		h := api.New(api.Config{Secret: secret, Checks: map[string]func(context.Context) error{"proxmox": up, "gateway": up}})
		rec, body := call(t, h, "GET", "/readyz", nil)
		if rec.Code != http.StatusOK || body["status"] != "up" {
			t.Fatalf("got %d %v, want 200 up", rec.Code, body)
		}
		if got := keys(body); !slices.Equal(got, []string{"checks", "status"}) {
			t.Fatalf("fields = %v, want [checks status]", got)
		}
	})

	t.Run("one down", func(t *testing.T) {
		h := api.New(api.Config{Secret: secret, Checks: map[string]func(context.Context) error{"proxmox": up, "gateway": down}})
		rec, body := call(t, h, "GET", "/readyz", nil)
		want := map[string]any{"proxmox": "up", "gateway": "down"}
		if rec.Code != http.StatusServiceUnavailable || body["status"] != "down" || !maps.Equal(body["checks"].(map[string]any), want) {
			t.Fatalf("got %d %v, want 503 down with checks %v", rec.Code, body, want)
		}
	})

	t.Run("hanging check still answers within 8s", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			hang := func(context.Context) error { <-release; return nil }
			h := api.New(api.Config{Secret: secret, Checks: map[string]func(context.Context) error{"proxmox": up, "caddy": hang}})

			start := time.Now()
			rec, body := call(t, h, "GET", "/readyz", nil)
			elapsed := time.Since(start)
			close(release)

			if elapsed >= 8*time.Second {
				t.Fatalf("readyz took %v, contract 6 requires under 8s", elapsed)
			}
			if rec.Code != http.StatusServiceUnavailable || body["checks"].(map[string]any)["caddy"] != "down" {
				t.Fatalf("got %d %v, want 503 with caddy down", rec.Code, body)
			}
		})
	})
}

func TestAuth(t *testing.T) {
	h := api.New(api.Config{Secret: secret})
	for name, header := range map[string]map[string]string{
		"missing": nil,
		"wrong":   {"X-Internal-Secret": "not-the-secret"},
	} {
		t.Run(name, func(t *testing.T) {
			rec, body := call(t, h, "GET", "/jobs/job-5f6g7h8j9k2m", header)
			wantError(t, rec, body, http.StatusUnauthorized, "UNAUTHENTICATED", false)
			if _, ok := body["details"]; ok {
				t.Fatalf("details should be omitted when empty: %v", body)
			}
		})
	}

	t.Run("empty secret rejects everything", func(t *testing.T) {
		open := api.New(api.Config{Secret: ""})
		for _, header := range []map[string]string{nil, {"X-Internal-Secret": ""}} {
			rec, body := call(t, open, "GET", "/jobs/job-5f6g7h8j9k2m", header)
			wantError(t, rec, body, http.StatusUnauthorized, "UNAUTHENTICATED", false)
		}
	})
}

func TestUnknownPathIsJSON404(t *testing.T) {
	h := api.New(api.Config{Secret: secret})
	rec, body := call(t, h, "GET", "/no/such/path", authed(nil))
	wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
}

func TestFakeFail(t *testing.T) {
	fake := api.New(api.Config{Secret: secret, Fake: true})

	// 기댓값은 규약 5.3의 표와 5.2(503·504만 retryable)에서 옮겼다.
	for code, want := range map[string]struct {
		status    int
		retryable bool
	}{
		"INVALID_REQUEST":         {400, false},
		"INVALID_RESOURCE_ID":     {400, false},
		"UNAUTHENTICATED":         {401, false},
		"RESOURCE_NOT_FOUND":      {404, false},
		"JOB_NOT_FOUND":           {404, false},
		"ALREADY_EXISTS":          {409, false},
		"VMID_TAKEN":              {409, false},
		"PORT_TAKEN":              {409, false},
		"INVALID_STATE":           {409, false},
		"IDEMPOTENCY_KEY_REUSED":  {422, false},
		"NODE_CAPACITY":           {422, false},
		"TEMPLATE_NOT_FOUND":      {422, false},
		"DISK_SHRINK_NOT_ALLOWED": {422, false},
		"GUEST_INIT_FAILED":       {422, false},
		"INTERNAL":                {500, false},
		"UPSTREAM_UNAVAILABLE":    {503, true},
		"UPSTREAM_TIMEOUT":        {504, true},
	} {
		t.Run(code, func(t *testing.T) {
			rec, body := call(t, fake, "GET", "/jobs/job-5f6g7h8j9k2m", authed(map[string]string{"X-Fake-Fail": code}))
			wantError(t, rec, body, want.status, code, want.retryable)
		})
	}

	t.Run("unknown code is 400", func(t *testing.T) {
		rec, body := call(t, fake, "GET", "/jobs/job-5f6g7h8j9k2m", authed(map[string]string{"X-Fake-Fail": "NO_SUCH_CODE"}))
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFieldDetail(t, body, "X-Fake-Fail", "unknown_code")
	})

	t.Run("authentication comes first", func(t *testing.T) {
		rec, body := call(t, fake, "GET", "/jobs/job-5f6g7h8j9k2m", map[string]string{"X-Fake-Fail": "UPSTREAM_TIMEOUT"})
		wantError(t, rec, body, http.StatusUnauthorized, "UNAUTHENTICATED", false)
	})

	t.Run("health checks ignore it", func(t *testing.T) {
		for _, path := range []string{"/healthz", "/readyz"} {
			rec, _ := call(t, fake, "GET", path, map[string]string{"X-Fake-Fail": "UPSTREAM_UNAVAILABLE"})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s: status = %d, want 200", path, rec.Code)
			}
		}
	})

	t.Run("ignored outside fake mode", func(t *testing.T) {
		plain := api.New(api.Config{Secret: secret})
		rec, body := call(t, plain, "GET", "/no/such/path", authed(map[string]string{"X-Fake-Fail": "UPSTREAM_UNAVAILABLE"}))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
	})
}

func TestJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		created := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
		m := job.NewManager(func() time.Time { return created })
		h := api.New(api.Config{Secret: secret, Jobs: m})

		release := make(chan struct{})
		running, _ := m.Submit(t.Context(), "op-1", "a", job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Steps: []job.Step{
			{Stage: "cloning", Run: func(context.Context) error { <-release; return nil }},
		}})
		failed, _ := m.Submit(t.Context(), "op-2", "b", job.Spec{Type: "vm.create", ResourceID: "vm-2b3c4d5e6f7g", Steps: []job.Step{
			{Stage: "cloning", Run: func(context.Context) error {
				return &job.Error{Code: "VMID_TAKEN", Details: map[string]any{"vmid": 101}}
			}},
		}})
		synctest.Wait()

		// 명세 Job 예시의 칸이다.
		jobFields := []string{"created_at", "error", "job_id", "queue_position", "resource_id", "stage", "status", "type", "updated_at"}

		// synctest 안에서는 t.Run을 쓸 수 없어 차례로 확인한다.
		rec, body := call(t, h, "GET", "/jobs/"+running.ID, authed(nil))
		if rec.Code != http.StatusOK || !slices.Equal(keys(body), jobFields) {
			t.Fatalf("running job: got %d with fields %v, want 200 with %v", rec.Code, keys(body), jobFields)
		}
		want := map[string]any{
			"job_id": running.ID, "type": "vm.create", "resource_id": "vm-k3m9x2p7q4ta",
			"status": "running", "stage": "cloning", "queue_position": float64(0),
			"created_at": "2026-11-12T09:00:00Z", "updated_at": "2026-11-12T09:00:00Z", "error": nil,
		}
		if !maps.Equal(body, want) {
			t.Fatalf("running job: body = %v, want %v", body, want)
		}

		_, body = call(t, h, "GET", "/jobs/"+failed.ID, authed(nil))
		e, _ := body["error"].(map[string]any)
		if body["status"] != "failed" || !slices.Equal(keys(e), []string{"code", "details", "retryable"}) {
			t.Fatalf("failed job: body = %v, want failed with error {code details retryable}", body)
		}
		if e["code"] != "VMID_TAKEN" || e["retryable"] != false || !maps.Equal(e["details"].(map[string]any), map[string]any{"vmid": float64(101)}) {
			t.Fatalf("failed job: error = %v", e)
		}

		rec, body = call(t, h, "POST", "/jobs/"+running.ID+"/cancel", authed(nil))
		if rec.Code != http.StatusAccepted || !slices.Equal(keys(body), jobFields) || body["job_id"] != running.ID {
			t.Fatalf("cancel: got %d %v, want 202 with the Job", rec.Code, body)
		}

		for _, suffix := range []string{"", "/cancel"} {
			method := map[string]string{"": "GET", "/cancel": "POST"}[suffix]
			rec, body := call(t, h, method, "/jobs/job-nosuchjob00"+suffix, authed(nil))
			wantError(t, rec, body, http.StatusNotFound, "JOB_NOT_FOUND", false)
			for _, bad := range []string{"bad.id", strings.Repeat("a", 65)} {
				rec, body := call(t, h, method, "/jobs/"+bad+suffix, authed(nil))
				wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
				wantFieldDetail(t, body, "job_id", "invalid_format")
			}
		}

		close(release)
		synctest.Wait()
	})
}

func TestRequestID(t *testing.T) {
	h := api.New(api.Config{Secret: secret})
	generated := regexp.MustCompile(`^req-[0-9a-f]{32}$`)

	t.Run("valid id is passed through", func(t *testing.T) {
		const id = "req-3f2a9c1e7b6d4a58b0e2c4d6f8a1b3c5"
		rec, body := call(t, h, "GET", "/nowhere", map[string]string{"X-Request-Id": id})
		if rec.Header().Get("X-Request-Id") != id || body["request_id"] != id {
			t.Fatalf("header %q, body %v; want %q in both", rec.Header().Get("X-Request-Id"), body["request_id"], id)
		}
	})

	for name, id := range map[string]string{
		"missing":    "",
		"no prefix":  "3f2a9c1e",
		"bad char":   "req-a.b",
		"too long":   "req-" + strings.Repeat("a", 65),
		"empty tail": "req-",
	} {
		t.Run("new id when "+name, func(t *testing.T) {
			rec, body := call(t, h, "GET", "/nowhere", map[string]string{"X-Request-Id": id})
			got := rec.Header().Get("X-Request-Id")
			if !generated.MatchString(got) {
				t.Fatalf("X-Request-Id = %q, want %s", got, generated)
			}
			if body["request_id"] != got {
				t.Fatalf("body request_id %v differs from header %q", body["request_id"], got)
			}
		})
	}

	t.Run("health checks carry it too", func(t *testing.T) {
		const id = "req-abc_DEF-123"
		rec, _ := call(t, h, "GET", "/healthz", map[string]string{"X-Request-Id": id})
		if rec.Header().Get("X-Request-Id") != id {
			t.Fatalf("X-Request-Id = %q, want %q", rec.Header().Get("X-Request-Id"), id)
		}
	})
}
