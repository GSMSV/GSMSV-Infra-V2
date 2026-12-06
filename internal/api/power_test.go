package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// power는 POST /vms/{id}/power를 보낸다.
func power(t *testing.T, h http.Handler, key, id, action string, extra map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	header := authed(map[string]string{"Idempotency-Key": key})
	for k, v := range extra {
		header[k] = v
	}
	return send(t, h, "POST", "/vms/"+id+"/power", header, fmt.Sprintf(`{"action":%q}`, action))
}

// putVM은 다 만들어진 VM 하나를 node-a에 둔다. 켜진 VM은 적용을 기다리는 사양이 있는 것으로 둔다.
func putVM(px *proxmox.Fake, running bool) {
	px.Put(proxmox.VM{
		Ref: proxmox.Ref{Node: "node-a", VMID: 101}, Name: vmID, Running: running, Pending: running,
		VCPU: 2, MemoryMB: 4096, DiskGB: 20, Provisioned: true,
	})
}

// silentShutdown은 운영체제가 종료 요청에 답하지 않는 Proxmox다.
type silentShutdown struct{ *proxmox.Fake }

func (silentShutdown) Shutdown(ctx context.Context, _ proxmox.Ref) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestPowerVM(t *testing.T) {
	// 명세 powerVm의 표. 켜진 VM은 적용을 기다리는 사양이 있어서, 실제로 껐다 켰는지가 restart_required로 드러난다.
	for _, tc := range []struct {
		action      string
		running     bool
		wantPower   string
		wantRestart bool
	}{
		{"start", false, "running", false},
		{"start", true, "running", true}, // 이미 켜져 있으면 아무것도 하지 않는다
		{"stop", true, "stopped", false},
		{"stop", false, "stopped", false},
		{"shutdown", true, "stopped", false},
		{"shutdown", false, "stopped", false},
		{"reboot", true, "running", false},
		{"reboot", false, "running", false}, // 꺼진 VM이면 켠다
	} {
		t.Run(fmt.Sprintf("%s running=%v", tc.action, tc.running), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				px := newFake()
				putVM(px, tc.running)
				h := vmAPI(px)

				rec, body := power(t, h, "op-7w8k9q0p1a2s", vmID, tc.action, nil)
				stages, last := follow(t, h, accepted(t, rec, body, 0))
				if !slices.Equal(stages, []string{"queued", "running"}) || last["status"] != "succeeded" ||
					last["type"] != "vm.power" || last["resource_id"] != vmID {
					t.Fatalf("stages %v, last %v; want queued → running then succeeded", stages, last)
				}
				_, st := call(t, h, "GET", "/vms/"+vmID, authed(nil))
				if st["power"] != tc.wantPower || st["restart_required"] != tc.wantRestart {
					t.Fatalf("after %s: power %v restart_required %v, want %s %v", tc.action, st["power"], st["restart_required"], tc.wantPower, tc.wantRestart)
				}
			})
		})
	}
}

func TestRebootGoesThroughStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putVM(px, true)
		h := vmAPI(px)

		rec, body := power(t, h, "op-7w8k9q0p1a2s", vmID, "reboot", nil)
		jobID := accepted(t, rec, body, 0)
		// 작업이 끝날 때까지 VM 전원을 지켜본다. 한 번 꺼진 뒤 다시 켜져야 한다 (명세 powerVm).
		seen := []string{"running"}
		for range 1000 {
			// 작업을 먼저 읽는다. 끝난 것을 본 뒤에 읽은 전원이 마지막 상태라서, 다시 켜진 것을 놓치지 않는다.
			_, j := call(t, h, "GET", "/jobs/"+jobID, authed(nil))
			_, st := call(t, h, "GET", "/vms/"+vmID, authed(nil))
			if p := st["power"].(string); seen[len(seen)-1] != p {
				seen = append(seen, p)
			}
			if j["status"] == "succeeded" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !slices.Equal(seen, []string{"running", "stopped", "running"}) {
			t.Fatalf("power went %v, want running → stopped → running", seen)
		}
	})
}

func TestPowerVMRejects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putVM(px, true)
		// Proxmox가 잠금을 건 VM (예 백업 중).
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: "vm-2b3c4d5e6f7g", Running: true, Lock: "backup", Provisioned: true})
		h := vmAPI(px)

		rec, body := power(t, h, "op-1", vmID, "hibernate", nil)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFieldDetail(t, body, "action", "invalid_format")
		rec, body = power(t, h, "op-1", vmID, "", nil)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFieldDetail(t, body, "action", "required")

		rec, body = send(t, h, "POST", "/vms/"+vmID+"/power", authed(nil), `{"action":"stop"}`)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFieldDetail(t, body, "Idempotency-Key", "required")

		rec, body = power(t, h, "op-1", "vm-k3m9x2p7q4tl", "stop", nil)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)

		rec, body = power(t, h, "op-1", "vm-3c4d5e6f7g8h", "stop", nil)
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)

		rec, body = power(t, h, "op-1", "vm-2b3c4d5e6f7g", "stop", nil)
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)

		// 같은 키·같은 본문은 같은 작업, 다른 본문은 422 (규약 4.3).
		rec, body = power(t, h, "op-2", vmID, "stop", nil)
		first := accepted(t, rec, body, 0)
		if _, body := power(t, h, "op-2", vmID, "stop", nil); body["job_id"] != first {
			t.Fatalf("same key and body: job %v, want %s", body["job_id"], first)
		}
		rec, body = power(t, h, "op-2", vmID, "start", nil)
		wantError(t, rec, body, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED", false)

		// 그 VM에 끝나지 않은 작업이 있으면 409다.
		rec, body = power(t, h, "op-3", vmID, "start", nil)
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)
		follow(t, h, first)

		// 닿지 않는 노드에 그 VM이 있을 수 있어서 없다고 하지 않는다 (규약 2.1).
		px.SetDown("node-b", true)
		rec, body = power(t, h, "op-4", "vm-3c4d5e6f7g8h", "stop", nil)
		wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
	})
}

func TestPowerVMFailures(t *testing.T) {
	failFor := func(code string) map[string]string { return map[string]string{"X-Fake-Fail": code} }

	t.Run("start without capacity leaves vm stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			px := newFake()
			putVM(px, false)
			h := vmAPI(px)
			rec, body := power(t, h, "op-1", vmID, "start", failFor("NODE_CAPACITY"))
			_, last := follow(t, h, accepted(t, rec, body, 0))
			if e := jobError(t, last); last["status"] != "failed" || e["code"] != "NODE_CAPACITY" || e["retryable"] != false {
				t.Fatalf("last %v, want failed NODE_CAPACITY", last)
			}
			if _, st := call(t, h, "GET", "/vms/"+vmID, authed(nil)); st["power"] != "stopped" {
				t.Fatalf("power %v, want stopped", st["power"])
			}
		})
	})

	t.Run("reboot that cannot start again leaves vm stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			px := newFake()
			putVM(px, true)
			h := vmAPI(px)
			rec, body := power(t, h, "op-1", vmID, "reboot", failFor("NODE_CAPACITY"))
			_, last := follow(t, h, accepted(t, rec, body, 0))
			if e := jobError(t, last); last["status"] != "failed" || e["code"] != "NODE_CAPACITY" {
				t.Fatalf("last %v, want failed NODE_CAPACITY", last)
			}
			// Server는 GET /vms의 power로 전원 상태를 맞춘다 (명세 powerVm).
			if _, st := call(t, h, "GET", "/vms/"+vmID, authed(nil)); st["power"] != "stopped" {
				t.Fatalf("power %v, want stopped", st["power"])
			}
		})
	})

	for _, action := range []string{"shutdown", "reboot"} {
		t.Run(action+" times out without forcing", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				px := newFake()
				putVM(px, true)
				h := vmAPI(silentShutdown{px})
				rec, body := power(t, h, "op-1", vmID, action, nil)
				_, last := follow(t, h, accepted(t, rec, body, 0))
				if e := jobError(t, last); last["status"] != "failed" || e["code"] != "UPSTREAM_TIMEOUT" || e["retryable"] != true {
					t.Fatalf("last %v, want failed UPSTREAM_TIMEOUT", last)
				}
				if _, st := call(t, h, "GET", "/vms/"+vmID, authed(nil)); st["power"] != "running" {
					t.Fatalf("power %v, want still running (no forced stop)", st["power"])
				}
			})
		})
	}

	// 작업 오류로만 알리는 code가 아니면 규약 9장대로 바로 답한다.
	t.Run("other codes answer right away", func(t *testing.T) {
		px := newFake()
		putVM(px, true)
		h := vmAPI(px)
		for code, status := range map[string]int{"UPSTREAM_TIMEOUT": 504, "VMID_TAKEN": 409} {
			rec, body := power(t, h, "op-1", vmID, "stop", failFor(code))
			wantError(t, rec, body, status, code, status == 504)
		}
	})
}
