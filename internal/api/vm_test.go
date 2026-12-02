package api_test

import (
	"context"
	"net/http"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/api"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/vm"
)

// 시간은 synctest 거품의 가짜 시계다. 거품 안의 시계는 2000-01-01T00:00:00Z에서 시작한다.

const vmID = "vm-k3m9x2p7q4ta"

func vmAPI(px proxmox.Client) http.Handler {
	return api.New(api.Config{Secret: secret, Jobs: job.NewManager(time.Now), VMs: vm.New(px)})
}

func TestGetVM(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := proxmox.NewFake("node-a", "node-b")
		running := proxmox.VM{
			Ref: proxmox.Ref{Node: "node-a", VMID: 101}, Name: vmID, Running: true, VCPU: 2, MemoryMB: 4096, DiskGB: 20, Provisioned: true,
			// Proxmox에서 직접 만든 스냅샷은 응답에 넣지 않는다.
			Snapshots: []string{"before-upgrade", "snap-7qz3m8k2"},
		}
		px.Put(running)
		// 노드끼리 VM 번호가 겹쳐도 이름으로 찾는다.
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 101}, Name: "vm-2b3c4d5e6f7g", VCPU: 1, MemoryMB: 1024, DiskGB: 4, Lock: "clone"})
		h := vmAPI(px)

		rec, body := call(t, h, "GET", "/vms/"+vmID, authed(nil))
		// 명세 VmState 예시와 칸·값이 같다.
		want := map[string]any{
			"id": vmID, "node": "node-a", "vmid": float64(101), "power": "running",
			"vcpu": float64(2), "memory_mb": float64(4096), "ssd_gb": float64(20),
			"lock": nil, "provisioned": true, "restart_required": false, "snapshots": []any{"snap-7qz3m8k2"},
			"observed_at": "2000-01-01T00:00:00Z",
		}
		if rec.Code != http.StatusOK || !reflect.DeepEqual(body, want) {
			t.Fatalf("got %d %v, want 200 %v", rec.Code, body, want)
		}

		// 바꾼 vCPU·메모리가 다시 켜기를 기다리면 restart_required다 (13.4).
		running.Pending = true
		px.Put(running)
		if _, body := call(t, h, "GET", "/vms/"+vmID, authed(nil)); body["restart_required"] != true {
			t.Fatalf("pending config: restart_required = %v, want true", body["restart_required"])
		}

		_, body = call(t, h, "GET", "/vms/vm-2b3c4d5e6f7g", authed(nil))
		if body["node"] != "node-b" || body["power"] != "stopped" || body["lock"] != "clone" || body["provisioned"] != false ||
			!reflect.DeepEqual(body["snapshots"], []any{}) {
			t.Fatalf("locked half-made vm: body = %v", body)
		}

		rec, body = call(t, h, "GET", "/vms/vm-3c4d5e6f7g8h", authed(nil))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)

		// 닿지 않는 노드에 그 VM이 있을 수 있어서 없다고 하지 않는다 (규약 2.1).
		px.SetDown("node-b", true)
		rec, body = call(t, h, "GET", "/vms/vm-3c4d5e6f7g8h", authed(nil))
		wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
		if rec, _ := call(t, h, "GET", "/vms/"+vmID, authed(nil)); rec.Code != http.StatusOK {
			t.Fatalf("vm on a reachable node: status = %d, want 200", rec.Code)
		}

		rec, body = call(t, h, "GET", "/vms/vm-k3m9x2p7q4tl", authed(nil))
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
		wantFieldDetail(t, body, "vm_id", "invalid_format")
	})
}

// hangingFind는 Find가 ctx가 끝날 때까지 답하지 않는 Proxmox다.
type hangingFind struct{ proxmox.Client }

func (hangingFind) Find(ctx context.Context, _ string) (proxmox.VM, error) {
	<-ctx.Done()
	return proxmox.VM{}, ctx.Err()
}

func TestGetVMAnswersWithin8s(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := vmAPI(hangingFind{proxmox.NewFake("node-a")})
		start := time.Now()
		rec, body := call(t, h, "GET", "/vms/"+vmID, authed(nil))
		if elapsed := time.Since(start); elapsed >= 8*time.Second {
			t.Fatalf("took %v, contract 6 requires under 8s", elapsed)
		}
		wantError(t, rec, body, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", true)
	})
}
