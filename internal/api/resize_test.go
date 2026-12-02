package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// resize는 PATCH /vms/{id}/spec을 보낸다.
func resize(t *testing.T, h http.Handler, key, id, body string, extra map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	header := authed(map[string]string{"Idempotency-Key": key})
	for k, v := range extra {
		header[k] = v
	}
	return send(t, h, "PATCH", "/vms/"+id+"/spec", header, body)
}

// putPlainVM은 적용을 기다리는 사양이 없는 VM 하나를 node-a에 둔다 (vCPU 2, 메모리 4096MiB, 디스크 20GiB).
func putPlainVM(px *proxmox.Fake, running bool) {
	px.Put(proxmox.VM{
		Ref: proxmox.Ref{Node: "node-a", VMID: 101}, Name: vmID, Running: running,
		VCPU: 2, MemoryMB: 4096, DiskGB: 20, Provisioned: true,
	})
}

// specOf는 GET /vms의 vcpu·memory_mb·ssd_gb·restart_required다.
func specOf(t *testing.T, h http.Handler) [4]any {
	t.Helper()
	_, st := call(t, h, "GET", "/vms/"+vmID, authed(nil))
	return [4]any{st["vcpu"], st["memory_mb"], st["ssd_gb"], st["restart_required"]}
}

// failingSetCPUMemory는 vCPU·메모리 설정에서 Proxmox에 닿지 않는다.
type failingSetCPUMemory struct{ *proxmox.Fake }

func (failingSetCPUMemory) SetCPUMemory(context.Context, proxmox.Ref, int, int) error {
	return &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
}

func TestResizeVM(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running bool
		body    string
		want    [4]any // vcpu, memory_mb, ssd_gb, restart_required
	}{
		// 켜진 VM의 vCPU·메모리는 다시 켤 때 적용되고, 디스크는 바로 늘어난다 (명세 resizeVm).
		{"running vm", true, `{"memory_mb":8192,"ssd_gb":40}`, [4]any{float64(2), float64(8192), float64(40), true}},
		// 꺼진 VM은 설정에 바로 들어가서 다시 켤 필요가 없다.
		{"stopped vm", false, `{"vcpu":4}`, [4]any{float64(4), float64(4096), float64(20), false}},
		// 디스크만 늘리면 다시 켤 필요가 없다.
		{"disk only", true, `{"ssd_gb":40}`, [4]any{float64(2), float64(4096), float64(40), false}},
		// 지금과 같은 값은 그대로 둔다.
		{"same values", true, `{"vcpu":2,"memory_mb":4096,"ssd_gb":20}`, [4]any{float64(2), float64(4096), float64(20), false}},
		// null은 칸이 없는 것과 같다 (명세 info).
		{"null field", true, `{"vcpu":null,"memory_mb":2048}`, [4]any{float64(2), float64(2048), float64(20), true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				px := newFake()
				putPlainVM(px, tc.running)
				h := vmAPI(px)

				rec, body := resize(t, h, "op-3e4r5t6y7v8p", vmID, tc.body, nil)
				stages, last := follow(t, h, accepted(t, rec, body, 0))
				if len(stages) != 2 || stages[1] != "running" || last["status"] != "succeeded" ||
					last["type"] != "vm.resize" || last["resource_id"] != vmID {
					t.Fatalf("stages %v, last %v; want queued → running then succeeded", stages, last)
				}
				if got := specOf(t, h); got != tc.want {
					t.Fatalf("vcpu·memory_mb·ssd_gb·restart_required = %v, want %v", got, tc.want)
				}
			})
		})
	}

	t.Run("restart applies pending spec", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			px := newFake()
			putPlainVM(px, true)
			h := vmAPI(px)
			rec, body := resize(t, h, "op-1", vmID, `{"vcpu":4}`, nil)
			follow(t, h, accepted(t, rec, body, 0))
			rec, body = power(t, h, "op-2", vmID, "reboot", nil)
			follow(t, h, accepted(t, rec, body, 0))
			if got, want := specOf(t, h), [4]any{float64(4), float64(4096), float64(20), false}; got != want {
				t.Fatalf("after reboot: %v, want %v", got, want)
			}
		})
	})
}

func TestResizeVMRejects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putPlainVM(px, true)
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: "vm-2b3c4d5e6f7g", Lock: "backup", DiskGB: 20, Provisioned: true})
		h := vmAPI(px)

		// 값이 있는 칸이 하나도 없으면 400이다.
		for _, b := range []string{`{}`, `{"vcpu":null}`} {
			rec, body := resize(t, h, "op-1", vmID, b, nil)
			wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		}
		rec, body := resize(t, h, "op-1", vmID, `{"vcpu":0}`, nil)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFieldDetail(t, body, "vcpu", "out_of_range")

		rec, body = send(t, h, "PATCH", "/vms/"+vmID+"/spec", authed(nil), `{"vcpu":4}`)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFieldDetail(t, body, "Idempotency-Key", "required")

		rec, body = resize(t, h, "op-1", "vm-k3m9x2p7q4tl", `{"vcpu":4}`, nil)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)

		// 디스크 줄이기는 작업 실패가 아니라 접수 전에 422다 (명세 resizeVm).
		rec, body = resize(t, h, "op-1", vmID, `{"vcpu":4,"ssd_gb":10}`, nil)
		wantError(t, rec, body, http.StatusUnprocessableEntity, "DISK_SHRINK_NOT_ALLOWED", false)
		if got := specOf(t, h); got[0] != float64(2) {
			t.Fatalf("rejected resize changed vcpu: %v", got)
		}

		rec, body = resize(t, h, "op-1", "vm-3c4d5e6f7g8h", `{"vcpu":4}`, nil)
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)

		rec, body = resize(t, h, "op-1", "vm-2b3c4d5e6f7g", `{"vcpu":4}`, nil)
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)

		// 같은 키·같은 본문은 같은 작업, 다른 본문은 422 (규약 4.3).
		rec, body = resize(t, h, "op-2", vmID, `{"vcpu":4}`, nil)
		first := accepted(t, rec, body, 0)
		if _, body := resize(t, h, "op-2", vmID, `{"vcpu":4}`, nil); body["job_id"] != first {
			t.Fatalf("same key and body: job %v, want %s", body["job_id"], first)
		}
		rec, body = resize(t, h, "op-2", vmID, `{"vcpu":8}`, nil)
		wantError(t, rec, body, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED", false)

		// 그 VM에 끝나지 않은 작업이 있으면 409다. 전원 작업도 같은 VM이면 막힌다.
		rec, body = power(t, h, "op-3", vmID, "reboot", nil)
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)
		follow(t, h, first)
	})
}

func TestResizeVMFailures(t *testing.T) {
	t.Run("no capacity for disk changes nothing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			px := newFake()
			putPlainVM(px, true)
			h := vmAPI(px)
			rec, body := resize(t, h, "op-1", vmID, `{"vcpu":4,"ssd_gb":40}`, map[string]string{"X-Fake-Fail": "NODE_CAPACITY"})
			_, last := follow(t, h, accepted(t, rec, body, 0))
			if e := jobError(t, last); last["status"] != "failed" || e["code"] != "NODE_CAPACITY" || e["retryable"] != false {
				t.Fatalf("last %v, want failed NODE_CAPACITY", last)
			}
			// 디스크를 먼저 늘리므로, 디스크에서 실패하면 vCPU도 바뀌지 않는다.
			if got, want := specOf(t, h), [4]any{float64(2), float64(4096), float64(20), false}; got != want {
				t.Fatalf("after failure: %v, want unchanged %v", got, want)
			}
		})
	})

	t.Run("failure after disk keeps the larger disk", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			px := newFake()
			putPlainVM(px, true)
			h := vmAPI(failingSetCPUMemory{px})
			rec, body := resize(t, h, "op-1", vmID, `{"vcpu":4,"ssd_gb":40}`, nil)
			_, last := follow(t, h, accepted(t, rec, body, 0))
			if e := jobError(t, last); last["status"] != "failed" || e["code"] != "UPSTREAM_UNAVAILABLE" || e["retryable"] != true {
				t.Fatalf("last %v, want failed UPSTREAM_UNAVAILABLE", last)
			}
			// 되돌리지 않는다. Server는 GET /vms로 실제 사양을 읽어 맞춘다 (명세 resizeVm).
			if got, want := specOf(t, h), [4]any{float64(2), float64(4096), float64(40), false}; got != want {
				t.Fatalf("after partial failure: %v, want %v", got, want)
			}
		})
	})
}
