package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/api"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/firewall"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/node"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/vm"
)

// 시간은 synctest 거품의 가짜 시계다. 거품 안의 시계는 2000-01-01T00:00:00Z에서 시작하고,
// 거품 안의 time.Sleep은 실제로 기다리지 않고 가짜 시계만 앞으로 돌린다.

const (
	vmID = "vm-k3m9x2p7q4ta"
	// hash는 명세 예시의 password_hash다. 응답·로그 어디에도 나오면 안 된다.
	hash = "$6$examplesalt0$2JfM0Ti.cvqr0bvAF6JTKw/umeKwk/d/Uv0fdIgBrV3HbBIBe0ciYjL7ka3fdoccr02qCQWzCTTyogwoLOoED0"
)

// newFake는 node-a·node-b를 맡고, 바꾸는 동작 하나에 1초 걸리는 가짜 Proxmox다.
func newFake() *proxmox.Fake { return proxmox.NewFake(time.Second, "node-a", "node-b") }

// vmAPI는 px에 붙은 가짜 모드 내부 API다 (VM·노드·방화벽 엔드포인트). 내부 대역은 192.0.2.0/24다.
func vmAPI(px proxmox.Client) http.Handler {
	jobs := job.NewManager(time.Now)
	vms := vm.New(px, jobs, netip.MustParsePrefix("192.0.2.0/24"))
	return api.New(api.Config{
		Secret: secret, Fake: true, Jobs: jobs, VMs: vms, Nodes: node.New(px, vms.CloneQueue, time.Now), Firewall: firewall.New(px, jobs),
	})
}

// createBody는 명세 createVm 예시 본문이다. change가 있으면 칸을 바꾼다.
func createBody(change func(b map[string]any)) string {
	b := map[string]any{
		"id": vmID, "node": "node-a", "vmid": 101, "image": "ubuntu-24.04",
		"vcpu": 2, "memory_mb": 4096, "ssd_gb": 20, "internal_ip": "192.0.2.23",
		"cloud_init": map[string]any{"user": "ubuntu", "password_hash": hash, "hostname": "web"},
	}
	if change != nil {
		change(b)
	}
	out, _ := json.Marshal(b)
	return string(out)
}

func create(t *testing.T, h http.Handler, key, body string, extra map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	header := authed(map[string]string{"Idempotency-Key": key})
	maps.Copy(header, extra)
	return send(t, h, "POST", "/vms", header, body)
}

// accepted는 명세 JobAccepted 본문(202, queued)인지 확인하고 job_id를 준다.
func accepted(t *testing.T, rec *httptest.ResponseRecorder, body map[string]any, pos int) string {
	t.Helper()
	if rec.Code != http.StatusAccepted || !slices.Equal(keys(body), []string{"job_id", "queue_position", "status"}) ||
		body["status"] != "queued" || body["queue_position"] != float64(pos) {
		t.Fatalf("got %d %v, want 202 queued with queue_position %d", rec.Code, body, pos)
	}
	return body["job_id"].(string)
}

// follow는 작업이 끝날 때까지 100ms마다 GET /jobs로 물어, 거친 단계와 마지막 본문을 준다.
// 접수(202) 때 작업은 queued다.
func follow(t *testing.T, h http.Handler, jobID string) ([]string, map[string]any) {
	t.Helper()
	stages := []string{"queued"}
	for range 10000 {
		_, body := call(t, h, "GET", "/jobs/"+jobID, authed(nil))
		if s := body["stage"].(string); stages[len(stages)-1] != s {
			stages = append(stages, s)
		}
		if st := body["status"]; st != "queued" && st != "running" {
			return stages, body
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish", jobID)
	return nil, nil
}

// jobState는 작업의 status/stage/queue_position이다.
func jobState(t *testing.T, h http.Handler, jobID string) string {
	t.Helper()
	_, b := call(t, h, "GET", "/jobs/"+jobID, authed(nil))
	return fmt.Sprintf("%v/%v/%v", b["status"], b["stage"], b["queue_position"])
}

// wantFields는 details.fields[]가 want와 같은지 확인한다.
func wantFields(t *testing.T, body map[string]any, want ...job.Field) {
	t.Helper()
	got, _ := json.Marshal(body["details"])
	exp, _ := json.Marshal(map[string]any{"fields": want})
	if string(got) != string(exp) {
		t.Fatalf("details = %s, want %s", got, exp)
	}
}

// jobError는 실패한 작업의 error 칸이다.
func jobError(t *testing.T, last map[string]any) map[string]any {
	t.Helper()
	e, ok := last["error"].(map[string]any)
	if !ok {
		t.Fatalf("job has no error: %v", last)
	}
	return e
}

func TestGetVM(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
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
		h := vmAPI(hangingFind{newFake()})
		start := time.Now()
		rec, body := call(t, h, "GET", "/vms/"+vmID, authed(nil))
		if elapsed := time.Since(start); elapsed >= 8*time.Second {
			t.Fatalf("took %v, contract 6 requires under 8s", elapsed)
		}
		wantError(t, rec, body, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", true)
	})
}

func del(t *testing.T, h http.Handler, key, id string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return call(t, h, "DELETE", "/vms/"+id, authed(map[string]string{"Idempotency-Key": key}))
}

// TestVMFlow는 Server가 VM 한 대를 만들고 지우는 한 줄기다 (경계 6.8).
func TestVMFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		defer slog.SetDefault(slog.Default())
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		h := vmAPI(newFake())

		rec, body := create(t, h, "op-7w8k9q0p1a2s", createBody(nil), nil)
		stages, created := follow(t, h, accepted(t, rec, body, 0))
		// 명세 createVm의 단계 순서다.
		want := []string{"queued", "cloning", "configuring", "booting", "networking"}
		if !slices.Equal(stages, want) || created["status"] != "succeeded" || created["error"] != nil || created["type"] != "vm.create" || created["resource_id"] != vmID {
			t.Fatalf("create: stages %v, last %v; want %v then succeeded", stages, created, want)
		}

		rec, st := call(t, h, "GET", "/vms/"+vmID, authed(nil))
		delete(st, "observed_at")
		wantVM := map[string]any{
			"id": vmID, "node": "node-a", "vmid": float64(101), "power": "running",
			"vcpu": float64(2), "memory_mb": float64(4096), "ssd_gb": float64(20), "lock": nil, "provisioned": true,
			"restart_required": false, "snapshots": []any{},
		}
		if rec.Code != http.StatusOK || !reflect.DeepEqual(st, wantVM) {
			t.Fatalf("GET after create: %d %v, want %v", rec.Code, st, wantVM)
		}

		rec, body = del(t, h, "op-8q4n6c3v2k7m", vmID)
		delJob := accepted(t, rec, body, 0)
		stages, deleted := follow(t, h, delJob)
		// 명세: 만들기 밖의 작업은 queued → running이다.
		if !slices.Equal(stages, []string{"queued", "running"}) || deleted["status"] != "succeeded" || deleted["type"] != "vm.delete" || deleted["resource_id"] != vmID {
			t.Fatalf("delete: stages %v, last %v; want queued, running then succeeded", stages, deleted)
		}
		// 같은 키로 다시 보내면 새로 지우지 않고 처음 작업을 준다 (규약 4.3).
		rec, body = del(t, h, "op-8q4n6c3v2k7m", vmID)
		if rec.Code != http.StatusAccepted || body["job_id"] != delJob || body["status"] != "succeeded" {
			t.Fatalf("delete again: %d %v, want 202 with succeeded job %s", rec.Code, body, delJob)
		}
		rec, body = call(t, h, "GET", "/vms/"+vmID, authed(nil))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)

		// password_hash는 해시여도 비밀값이라 로그·작업 상태에 넣지 않는다 (명세 createVm).
		if !strings.Contains(logs.String(), "POST /vms") {
			t.Fatalf("request log was not captured: %q", logs.String())
		}
		if strings.Contains(logs.String(), hash) || strings.Contains(fmt.Sprint(created), hash) {
			t.Fatal("password_hash leaked into logs or job state")
		}
	})
}

func TestDeleteVM(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-a", VMID: 101}, Name: vmID, Running: true, VCPU: 2, MemoryMB: 4096, DiskGB: 20, Provisioned: true})
		h := vmAPI(px)

		rec, body := del(t, h, "op-1", vmID)
		if _, last := follow(t, h, accepted(t, rec, body, 0)); last["status"] != "succeeded" {
			t.Fatalf("delete: %v, want succeeded", last)
		}
		// Infra가 멱등 키 기억을 잃은 뒤 같은 지우기가 다시 오면 404다. Server는 이미 지워진 것으로 끝낸다 (명세 deleteVm).
		rec, body = del(t, h, "op-2", vmID)
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)

		px.SetDown("node-b", true)
		rec, body = del(t, h, "op-3", "vm-3c4d5e6f7g8h")
		wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
		px.SetDown("node-b", false)

		rec, body = del(t, h, "op-4", "vm-k3m9x2p7q4tl")
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
		wantFieldDetail(t, body, "vm_id", "invalid_format")
		rec, body = del(t, h, "", vmID)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFieldDetail(t, body, "Idempotency-Key", "required")

		// 지우는 중에 노드가 닿지 않으면 작업이 재시도할 수 있는 실패로 끝난다.
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: "vm-2b3c4d5e6f7g", VCPU: 1, MemoryMB: 1024, DiskGB: 4})
		rec, body = del(t, h, "op-5", "vm-2b3c4d5e6f7g")
		id := accepted(t, rec, body, 0)
		px.SetDown("node-b", true)
		_, last := follow(t, h, id)
		if e := jobError(t, last); last["status"] != "failed" || last["stage"] != "running" || e["code"] != "UPSTREAM_UNAVAILABLE" || e["retryable"] != true {
			t.Fatalf("delete on a lost node: %v, want failed UPSTREAM_UNAVAILABLE (retryable)", last)
		}
	})
}

func TestDeleteWhileCreating(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := vmAPI(newFake())
		rec, body := create(t, h, "op-1", createBody(nil), nil)
		created := accepted(t, rec, body, 0)
		// 클론이 끝나기 전이라 Proxmox에 VM이 아직 없어도 404가 아니라 409다 (명세 deleteVm).
		rec, body = del(t, h, "op-2", vmID)
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)

		follow(t, h, created)
		rec, body = del(t, h, "op-3", vmID)
		if _, last := follow(t, h, accepted(t, rec, body, 0)); last["status"] != "succeeded" {
			t.Fatalf("delete after create: %v, want succeeded", last)
		}
	})
}

func TestCreateVMRejects(t *testing.T) {
	h := vmAPI(newFake())
	set := func(k string, v any) func(map[string]any) { return func(b map[string]any) { b[k] = v } }
	setInit := func(k string, v any) func(map[string]any) {
		return func(b map[string]any) { b["cloud_init"].(map[string]any)[k] = v }
	}
	field := func(f, reason string) []job.Field { return []job.Field{{Field: f, Reason: reason}} }
	for name, tc := range map[string]struct {
		key, body, fakeFail string
		status              int
		code                string
		fields              []job.Field // nil이면 details를 보지 않는다
	}{
		"no idempotency key":  {"", createBody(nil), "", 400, "INVALID_REQUEST", field("Idempotency-Key", "required")},
		"bad idempotency key": {"op 1", createBody(nil), "", 400, "INVALID_REQUEST", field("Idempotency-Key", "invalid_format")},
		"not json":            {"op-1", "{", "", 400, "INVALID_REQUEST", nil},
		"wrong type":          {"op-1", createBody(set("vmid", "101")), "", 400, "INVALID_REQUEST", field("vmid", "invalid_type")},
		"bad id":              {"op-1", createBody(set("id", "vm-k3m9x2p7q4tl")), "", 400, "INVALID_RESOURCE_ID", field("id", "invalid_format")},
		"missing id":          {"op-1", createBody(func(b map[string]any) { delete(b, "id") }), "", 400, "INVALID_REQUEST", field("id", "required")},
		"ip outside range":    {"op-1", createBody(set("internal_ip", "198.51.100.23")), "", 400, "INVALID_REQUEST", field("internal_ip", "out_of_range")},
		"ipv6 ip":             {"op-1", createBody(set("internal_ip", "2001:db8::23")), "", 400, "INVALID_REQUEST", field("internal_ip", "invalid_format")},
		"yescrypt hash":       {"op-1", createBody(setInit("password_hash", "$y$j9T$salt$hash")), "", 400, "INVALID_REQUEST", field("cloud_init.password_hash", "invalid_format")},
		"plain password":      {"op-1", createBody(setInit("password_hash", "hunter2")), "", 400, "INVALID_REQUEST", field("cloud_init.password_hash", "invalid_format")},
		"node not handled":    {"op-1", createBody(set("node", "node-z")), "", 400, "INVALID_REQUEST", field("node", "unknown")},
		"vmid below 100":      {"op-1", createBody(set("vmid", 99)), "", 400, "INVALID_REQUEST", field("vmid", "out_of_range")},
		"missing fields": {"op-1", `{"id":"vm-k3m9x2p7q4ta"}`, "", 400, "INVALID_REQUEST", []job.Field{
			{Field: "node", Reason: "required"}, {Field: "vmid", Reason: "out_of_range"}, {Field: "image", Reason: "required"},
			{Field: "vcpu", Reason: "out_of_range"}, {Field: "memory_mb", Reason: "out_of_range"}, {Field: "ssd_gb", Reason: "out_of_range"},
			{Field: "internal_ip", Reason: "required"}, {Field: "cloud_init.user", Reason: "required"},
			{Field: "cloud_init.password_hash", Reason: "required"}, {Field: "cloud_init.hostname", Reason: "required"},
		}},
		// 작업 오류가 아닌 code는 X-Fake-Fail이 와도 접수하지 않고 바로 그 오류로 답한다.
		"fake unavailable": {"op-1", createBody(nil), "UPSTREAM_UNAVAILABLE", 503, "UPSTREAM_UNAVAILABLE", nil},
		"fake exists":      {"op-1", createBody(nil), "ALREADY_EXISTS", 409, "ALREADY_EXISTS", nil},
	} {
		t.Run(name, func(t *testing.T) {
			extra := map[string]string{}
			if tc.fakeFail != "" {
				extra["X-Fake-Fail"] = tc.fakeFail
			}
			rec, body := create(t, h, tc.key, tc.body, extra)
			wantError(t, rec, body, tc.status, tc.code, tc.status >= 503)
			if tc.fields != nil {
				wantFields(t, body, tc.fields...)
			}
			if strings.Contains(rec.Body.String(), hash) {
				t.Fatalf("password_hash leaked into the error body: %s", rec.Body.String())
			}
		})
	}
}

func TestCreateVMConflicts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		h := vmAPI(px)
		rec, body := create(t, h, "op-1", createBody(nil), nil)
		id := accepted(t, rec, body, 0)
		time.Sleep(1500 * time.Millisecond)

		// 같은 키·같은 본문이면 진행 중이어도 같은 작업이다 (규약 4.3).
		rec, body = create(t, h, "op-1", createBody(nil), nil)
		if rec.Code != http.StatusAccepted || body["job_id"] != id || body["status"] != "running" {
			t.Fatalf("same key while running: %d %v, want 202 with job %s", rec.Code, body, id)
		}
		rec, body = create(t, h, "op-1", createBody(func(b map[string]any) { b["vcpu"] = 4 }), nil)
		wantError(t, rec, body, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED", false)
		rec, body = create(t, h, "op-2", createBody(nil), nil)
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)

		follow(t, h, id)
		rec, body = create(t, h, "op-1", createBody(nil), nil)
		if rec.Code != http.StatusAccepted || body["job_id"] != id || body["status"] != "succeeded" {
			t.Fatalf("same key after finish: %d %v, want 202 with succeeded job %s", rec.Code, body, id)
		}
		// 키 기억을 잃은 뒤처럼 다른 키로 와도, 같은 이름의 VM이 있으면 만들지 않는다.
		rec, body = create(t, h, "op-3", createBody(nil), nil)
		wantError(t, rec, body, http.StatusConflict, "ALREADY_EXISTS", false)

		// 맡은 노드 하나가 닿지 않으면 같은 이름이 없다고 단정할 수 없다 (규약 2.1).
		px.SetDown("node-b", true)
		rec, body = create(t, h, "op-4", createBody(func(b map[string]any) { b["id"], b["vmid"] = "vm-2b3c4d5e6f7g", 102 }), nil)
		wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
	})
}

func TestCreateVMFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		fakeFail string
		change   func(map[string]any)
		stage    string
		code     string
	}{
		"vmid taken":          {"VMID_TAKEN", nil, "cloning", "VMID_TAKEN"},
		"node capacity":       {"NODE_CAPACITY", nil, "cloning", "NODE_CAPACITY"},
		"template not found":  {"TEMPLATE_NOT_FOUND", nil, "cloning", "TEMPLATE_NOT_FOUND"},
		"disk shrink":         {"DISK_SHRINK_NOT_ALLOWED", nil, "configuring", "DISK_SHRINK_NOT_ALLOWED"},
		"guest init failed":   {"GUEST_INIT_FAILED", nil, "networking", "GUEST_INIT_FAILED"},
		"disk below template": {"", func(b map[string]any) { b["ssd_gb"] = 2 }, "configuring", "DISK_SHRINK_NOT_ALLOWED"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := vmAPI(newFake())
				extra := map[string]string{}
				if tc.fakeFail != "" {
					extra["X-Fake-Fail"] = tc.fakeFail
				}
				rec, body := create(t, h, "op-1", createBody(tc.change), extra)
				_, last := follow(t, h, accepted(t, rec, body, 0))
				e := jobError(t, last)
				if last["status"] != "failed" || last["stage"] != tc.stage || e["code"] != tc.code || e["retryable"] != false || e["details"] != nil {
					t.Fatalf("got %v, want failed at %s with %s and a clean cleanup", last, tc.stage, tc.code)
				}
				// 만들다 만 VM은 지워졌다 (규약 4.2).
				rec, body = call(t, h, "GET", "/vms/"+vmID, authed(nil))
				wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
			})
		})
	}
}

func TestCreateVMVmidTakenKeepsOtherVM(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		const other = "vm-2b3c4d5e6f7g"
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-a", VMID: 101}, Name: other, Running: true, VCPU: 1, MemoryMB: 1024, DiskGB: 10, Provisioned: true})
		h := vmAPI(px)

		rec, body := create(t, h, "op-1", createBody(nil), nil)
		_, last := follow(t, h, accepted(t, rec, body, 0))
		e := jobError(t, last)
		// 명세 Job 실패 예시와 같은 error다.
		if last["status"] != "failed" || e["code"] != "VMID_TAKEN" || !maps.Equal(e["details"].(map[string]any), map[string]any{"vmid": float64(101)}) {
			t.Fatalf("got %v, want failed VMID_TAKEN with details {vmid: 101}", last)
		}
		// 정리가 그 번호를 쓰던 다른 VM을 지우지 않는다.
		if rec, _ := call(t, h, "GET", "/vms/"+other, authed(nil)); rec.Code != http.StatusOK {
			t.Fatalf("the vm already using vmid 101: status = %d, want 200", rec.Code)
		}
	})
}

func TestCreateVMCleanupFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		h := vmAPI(px)
		rec, body := create(t, h, "op-1", createBody(nil), nil)
		id := accepted(t, rec, body, 0)
		// 클론(1초)이 끝나 설정하는 중에 노드가 닿지 않게 된다.
		time.Sleep(1500 * time.Millisecond)
		px.SetDown("node-a", true)

		_, last := follow(t, h, id)
		e := jobError(t, last)
		if last["status"] != "failed" || last["stage"] != "configuring" || e["code"] != "UPSTREAM_UNAVAILABLE" || e["retryable"] != true ||
			!maps.Equal(e["details"].(map[string]any), map[string]any{"cleanup": "failed"}) {
			t.Fatalf("got %v, want failed UPSTREAM_UNAVAILABLE (retryable) with details.cleanup failed", last)
		}
		// 지우지 못한 VM은 provisioned가 false라 Server가 만들다 만 VM으로 알아본다 (규약 4.2).
		px.SetDown("node-a", false)
		if _, st := call(t, h, "GET", "/vms/"+vmID, authed(nil)); st["provisioned"] != false || st["lock"] != nil {
			t.Fatalf("left-over vm: %v, want provisioned false and no lock", st)
		}
	})
}

// silentGuest는 VM 안의 cloud-init이 끝났다고 답하지 않는 Proxmox다.
type silentGuest struct{ *proxmox.Fake }

func (silentGuest) WaitGuestInit(ctx context.Context, _ proxmox.Ref) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestCreateVMGuestInitTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := vmAPI(silentGuest{newFake()})
		rec, body := create(t, h, "op-1", createBody(nil), nil)
		_, last := follow(t, h, accepted(t, rec, body, 0))
		e := jobError(t, last)
		if last["status"] != "failed" || last["stage"] != "networking" || e["code"] != "UPSTREAM_TIMEOUT" || e["retryable"] != true {
			t.Fatalf("got %v, want failed UPSTREAM_TIMEOUT (retryable) at networking", last)
		}
		rec, body = call(t, h, "GET", "/vms/"+vmID, authed(nil))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
	})
}

func TestCancelCreateCleansUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := vmAPI(newFake())
		rec, body := create(t, h, "op-1", createBody(nil), nil)
		id := accepted(t, rec, body, 0)
		// 클론이 끝나 VM이 생긴 뒤 취소한다.
		time.Sleep(1500 * time.Millisecond)
		if rec, _ := call(t, h, "GET", "/vms/"+vmID, authed(nil)); rec.Code != http.StatusOK {
			t.Fatalf("vm during configuring: status = %d, want 200", rec.Code)
		}
		if rec, _ := call(t, h, "POST", "/jobs/"+id+"/cancel", authed(nil)); rec.Code != http.StatusAccepted {
			t.Fatalf("cancel: status = %d, want 202", rec.Code)
		}

		_, last := follow(t, h, id)
		if last["status"] != "canceled" || last["error"] != nil {
			t.Fatalf("got %v, want canceled without error", last)
		}
		rec, body = call(t, h, "GET", "/vms/"+vmID, authed(nil))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
	})
}

func TestCreateVMQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		px.SetStorage("node-a", "debian-13", "fast")
		h := vmAPI(px)

		ids := map[string]string{}
		for _, tc := range []struct {
			name, id string
			vmid     int
			change   func(map[string]any)
			pos      int
		}{
			{"a", "vm-2b3c4d5e6f7g", 101, nil, 0},
			{"b", "vm-3c4d5e6f7g8h", 102, nil, 1},
			{"c", "vm-4d5e6f7g8h9j", 103, nil, 2},
			// 같은 노드라도 템플릿이 다른 저장소에 있으면 다른 줄이다.
			{"d", "vm-5e6f7g8h9j2k", 104, func(b map[string]any) { b["image"] = "debian-13" }, 0},
			{"e", "vm-6f7g8h9j2k3m", 105, func(b map[string]any) { b["node"] = "node-b" }, 0},
		} {
			rec, body := create(t, h, "op-"+tc.name, createBody(func(b map[string]any) {
				b["id"], b["vmid"] = tc.id, tc.vmid
				if tc.change != nil {
					tc.change(b)
				}
			}), nil)
			ids[tc.name] = accepted(t, rec, body, tc.pos)
		}
		wantJobs := func(want map[string]string) {
			t.Helper()
			for name, w := range want {
				if got := jobState(t, h, ids[name]); got != w {
					t.Fatalf("job %s: %s, want %s", name, got, w)
				}
			}
		}

		synctest.Wait()
		wantJobs(map[string]string{"a": "running/cloning/0", "b": "queued/queued/1", "c": "queued/queued/2", "d": "running/cloning/0", "e": "running/cloning/0"})
		// 클론은 1초다. a가 설정하는 동안 b가 클론한다.
		time.Sleep(1500 * time.Millisecond)
		wantJobs(map[string]string{"a": "running/configuring/0", "b": "running/cloning/0", "c": "queued/queued/1"})
		time.Sleep(time.Second)
		wantJobs(map[string]string{"b": "running/configuring/0", "c": "running/cloning/0"})

		for name, id := range ids {
			if _, last := follow(t, h, id); last["status"] != "succeeded" {
				t.Fatalf("job %s: %v, want succeeded", name, last)
			}
		}
	})
}
