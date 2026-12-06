package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/vm"
)

// maxBody는 요청 본문의 최대 크기다. 가장 큰 본문은 활성 도메인 연결 전체를 담는 HTTPS 라우트 목록으로, 라우트 하나에 100바이트쯤이다.
// 본문은 인증을 지난 요청만 읽는다.
// shortcut: 라우트 1만 개쯤에서 넘는다. 그보다 많아지면 라우트를 나눠 보내게 명세를 바꾼다 (자원 이름 규칙 9장의 단점)
const maxBody = 1 << 20

// arrayIndex는 encoding/json이 배열 칸 이름에 붙이는 `.0`이다. 내부 API는 `rules[0].dport`로 적는다.
var arrayIndex = regexp.MustCompile(`\.([0-9]+)\b`)

func getVM(vms *vm.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()
		st, err := vms.Get(ctx, r.PathValue("vm_id"))
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
	}
}

func createVM(vms *vm.Service) http.HandlerFunc {
	return command(func(ctx context.Context, key string, _ *http.Request, b vm.CreateRequest) (job.Job, error) {
		return vms.Create(ctx, key, b)
	})
}

func powerVM(vms *vm.Service) http.HandlerFunc {
	return command(func(ctx context.Context, key string, r *http.Request, b vm.PowerRequest) (job.Job, error) {
		return vms.Power(ctx, key, r.PathValue("vm_id"), b)
	})
}

func resizeVM(vms *vm.Service) http.HandlerFunc {
	return command(func(ctx context.Context, key string, r *http.Request, b vm.ResizeRequest) (job.Job, error) {
		return vms.Resize(ctx, key, r.PathValue("vm_id"), b)
	})
}

// command는 JSON 본문이 있는 명령형 작업 요청을 받아 202로 답한다. 멱등 키를 먼저 보고 본문을 T로 읽는다.
func command[T any](submit func(ctx context.Context, key string, r *http.Request, body T) (job.Job, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := idempotencyKey(r)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		var body T
		if err := decode(w, r, &body); err != nil {
			writeErr(w, r, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()
		j, err := submit(ctx, key, r, body)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeAccepted(w, j)
	}
}

func deleteVM(vms *vm.Service) http.HandlerFunc {
	return bodiless(func(ctx context.Context, key string, r *http.Request) (job.Job, error) {
		return vms.Delete(ctx, key, r.PathValue("vm_id"))
	})
}

func createSnapshot(vms *vm.Service) http.HandlerFunc {
	return command(func(ctx context.Context, key string, r *http.Request, b vm.SnapshotRequest) (job.Job, error) {
		return vms.CreateSnapshot(ctx, key, r.PathValue("vm_id"), b)
	})
}

func deleteSnapshot(vms *vm.Service) http.HandlerFunc {
	return bodiless(func(ctx context.Context, key string, r *http.Request) (job.Job, error) {
		return vms.DeleteSnapshot(ctx, key, r.PathValue("vm_id"), r.PathValue("snap_id"))
	})
}

func restoreSnapshot(vms *vm.Service) http.HandlerFunc {
	return command(func(ctx context.Context, key string, r *http.Request, b vm.RestoreRequest) (job.Job, error) {
		return vms.RestoreSnapshot(ctx, key, r.PathValue("vm_id"), r.PathValue("snap_id"), b)
	})
}

// bodiless는 본문 없는 명령형 작업 요청을 받아 202로 답한다. 본문이 와도 읽지 않는다.
func bodiless(submit func(ctx context.Context, key string, r *http.Request) (job.Job, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := idempotencyKey(r)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), syncTimeout)
		defer cancel()
		j, err := submit(ctx, key, r)
		if err != nil {
			writeErr(w, r, err)
			return
		}
		writeAccepted(w, j)
	}
}

// idempotencyKey는 명령형 작업 요청의 Idempotency-Key다. 없거나 형식이 틀리면 400이다 (규약 4.3).
func idempotencyKey(r *http.Request) (string, error) {
	k := r.Header.Get("Idempotency-Key")
	switch {
	case k == "":
		return "", job.Invalid("INVALID_REQUEST", job.Field{Field: "Idempotency-Key", Reason: "required"})
	case !opaqueIDPattern.MatchString(k):
		return "", job.Invalid("INVALID_REQUEST", job.Field{Field: "Idempotency-Key", Reason: "invalid_format"})
	}
	return k, nil
}

// decode는 JSON 본문을 v에 읽는다. 모르는 칸은 무시한다 (규약 2장).
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v)
	var typeErr *json.UnmarshalTypeError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &typeErr) && typeErr.Field != "":
		return job.Invalid("INVALID_REQUEST", job.Field{Field: arrayIndex.ReplaceAllString(typeErr.Field, "[$1]"), Reason: "invalid_type"})
	}
	return &job.Error{Code: "INVALID_REQUEST"}
}

// writeAccepted는 명세 JobAccepted 본문으로 202를 답한다.
func writeAccepted(w http.ResponseWriter, j job.Job) {
	writeJSON(w, http.StatusAccepted, map[string]any{"job_id": j.ID, "status": j.Status, "queue_position": j.QueuePosition})
}
