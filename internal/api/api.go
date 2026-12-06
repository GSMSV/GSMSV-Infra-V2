package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/firewall"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/node"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/ports"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/routes"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/vm"
)

// syncTimeout은 동기 응답 하나가 외부 시스템을 기다리는 시간 제한이다. 규약 6장의 8초 안에 답하려고 여유를 둔다.
const syncTimeout = 5 * time.Second

// Config는 내부 API를 만드는 데 필요한 값이다.
type Config struct {
	// Secret은 서비스 사이 인증의 공유 시크릿이다. 비어 있으면 안 된다.
	Secret string
	// BootID는 프로세스가 뜰 때마다 새로 정한 값이다 (규약 7장).
	BootID string
	// Checks는 readyz가 돌리는 외부 시스템 검사다. 키가 응답의 checks 이름이 된다.
	Checks map[string]func(context.Context) error
	// Fake면 가짜 모드다. X-Fake-Fail 헤더를 받는다 (규약 9장).
	Fake bool
	// Jobs는 작업 조회·취소가 읽는 작업 기록이다.
	Jobs *job.Manager
	// VMs는 VM 엔드포인트가 부르는 VM 서비스다.
	VMs *vm.Service
	// Nodes는 노드 조회 엔드포인트가 부르는 노드 서비스다.
	Nodes *node.Service
	// Firewall은 VM 방화벽 맞추기가 부르는 방화벽 서비스다.
	Firewall *firewall.Service
	// Ports는 VM 포트 집합 맞추기가 부르는 포트 서비스다.
	Ports *ports.Service
	// Routes는 HTTPS 라우트 맞추기가 부르는 라우트 서비스다.
	Routes *routes.Service
}

// opaqueIDPattern은 job_id와 Idempotency-Key의 모양이다 (명세 JobId·IdempotencyKey).
var opaqueIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// New는 내부 API 핸들러를 만든다. 헬스 체크 두 경로만 인증 없이 열고, 나머지는 모두 인증 뒤에 둔다.
func New(cfg Config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, "RESOURCE_NOT_FOUND", nil)
	})
	mux.Handle("GET /jobs/{job_id}", jobRoute(http.StatusOK, cfg.Jobs.Get))
	mux.Handle("POST /jobs/{job_id}/cancel", jobRoute(http.StatusAccepted, cfg.Jobs.Cancel))
	mux.Handle("POST /vms", createVM(cfg.VMs))
	mux.Handle("GET /vms/{vm_id}", getVM(cfg.VMs))
	mux.Handle("DELETE /vms/{vm_id}", deleteVM(cfg.VMs))
	mux.Handle("POST /vms/{vm_id}/power", powerVM(cfg.VMs))
	mux.Handle("PATCH /vms/{vm_id}/spec", resizeVM(cfg.VMs))
	mux.Handle("POST /vms/{vm_id}/snapshots", createSnapshot(cfg.VMs))
	mux.Handle("DELETE /vms/{vm_id}/snapshots/{snap_id}", deleteSnapshot(cfg.VMs))
	mux.Handle("POST /vms/{vm_id}/snapshots/{snap_id}/restore", restoreSnapshot(cfg.VMs))
	mux.Handle("GET /nodes", listNodes(cfg.Nodes))
	mux.Handle("GET /nodes/{node}/vms", listNodeVMs(cfg.Nodes))
	mux.Handle("PUT /network/vms/{vm_id}/ports", syncHandler(func(ctx context.Context, r *http.Request, b ports.Request) (ports.Result, error) {
		return cfg.Ports.Sync(ctx, r.PathValue("vm_id"), b)
	}))
	mux.Handle("PUT /network/vms/{vm_id}/firewall", syncHandler(func(ctx context.Context, r *http.Request, b firewall.Request) (firewall.Result, error) {
		return cfg.Firewall.Sync(ctx, r.PathValue("vm_id"), b)
	}))
	mux.Handle("PUT /https/routes", syncHandler(func(ctx context.Context, _ *http.Request, b routes.Request) (routes.Result, error) {
		return cfg.Routes.Sync(ctx, b)
	}))
	var protected http.Handler = mux
	if cfg.Fake {
		protected = fakeFail(mux)
	}

	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "up", "boot_id": cfg.BootID})
	})
	root.HandleFunc("GET /readyz", ready(cfg.Checks))
	root.Handle("/", requireSecret(cfg.Secret, protected))
	return withRequestID(root)
}

// jobRoute는 job_id 하나로 작업을 찾아 Job 본문으로 답한다.
func jobRoute(status int, find func(id string) (job.Job, bool)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("job_id")
		if !opaqueIDPattern.MatchString(id) {
			writeErr(w, r, job.Invalid("INVALID_REQUEST", job.Field{Field: "job_id", Reason: "invalid_format"}))
			return
		}
		j, ok := find(id)
		if !ok {
			writeError(w, r, "JOB_NOT_FOUND", nil)
			return
		}
		writeJSON(w, status, j)
	}
}

func ready(checks map[string]func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()

		type result struct {
			name string
			err  error
		}
		results := make(chan result, len(checks))
		states := make(map[string]string, len(checks))
		for name, check := range checks {
			states[name] = "down"
			go func() { results <- result{name, check(ctx)} }()
		}

		up := 0
	collect:
		for range checks {
			select {
			case res := <-results:
				if res.err == nil {
					states[res.name] = "up"
					up++
				}
			case <-ctx.Done():
				// 시간 안에 답하지 않은 검사는 down으로 둔다.
				break collect
			}
		}

		status, code := "up", http.StatusOK
		if up < len(checks) {
			status, code = "down", http.StatusServiceUnavailable
		}
		writeJSON(w, code, map[string]any{"status": status, "checks": states})
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}
