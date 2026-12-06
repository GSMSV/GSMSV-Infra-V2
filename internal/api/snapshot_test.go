package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// snapID는 명세 createSnapshot 예시의 스냅샷 id다.
const snapID = "snap-7qz3m8k2"

// snapshot은 POST /vms/{id}/snapshots를 보낸다.
func snapshot(t *testing.T, h http.Handler, key, id, snap string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return send(t, h, "POST", "/vms/"+id+"/snapshots", authed(map[string]string{"Idempotency-Key": key}), fmt.Sprintf(`{"id":%q}`, snap))
}

// delSnapshot은 DELETE /vms/{id}/snapshots/{snap}을 보낸다.
func delSnapshot(t *testing.T, h http.Handler, key, id, snap string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return call(t, h, "DELETE", "/vms/"+id+"/snapshots/"+snap, authed(map[string]string{"Idempotency-Key": key}))
}

// restoreBody는 Server DB에 있는 사양을 담은 되돌리기 본문이다. TestRestoreSnapshot에서 스냅샷 뒤에 바꾼 사양과 같다.
const restoreBody = `{"vcpu":4,"memory_mb":8192,"ssd_gb":40}`

// restore는 POST /vms/{id}/snapshots/{snap}/restore를 restoreBody로 보낸다.
func restore(t *testing.T, h http.Handler, key, id, snap string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return restoreWith(t, h, key, id, snap, restoreBody)
}

func restoreWith(t *testing.T, h http.Handler, key, id, snap, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return send(t, h, "POST", "/vms/"+id+"/snapshots/"+snap+"/restore", authed(map[string]string{"Idempotency-Key": key}), body)
}

// snapshotsOf는 GET /vms/{id}의 snapshots다.
func snapshotsOf(t *testing.T, h http.Handler, id string) any {
	t.Helper()
	_, st := call(t, h, "GET", "/vms/"+id, authed(nil))
	return st["snapshots"]
}

// succeeds는 작업이 queued → running을 거쳐 typ 작업으로 성공하는지 본다.
func succeeds(t *testing.T, h http.Handler, jobID, typ, resourceID string) {
	t.Helper()
	stages, last := follow(t, h, jobID)
	if !slices.Equal(stages, []string{"queued", "running"}) || last["status"] != "succeeded" || last["type"] != typ || last["resource_id"] != resourceID {
		t.Fatalf("stages %v, last %v; want queued → running then succeeded as %s of %s", stages, last, typ, resourceID)
	}
}

// TestSnapshotFlow는 켜진 VM에서 스냅샷을 만들고 지우는 한 줄기다.
func TestSnapshotFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putPlainVM(px, true)
		h := vmAPI(px)

		rec, body := snapshot(t, h, "op-1", vmID, snapID)
		created := accepted(t, rec, body, 0)
		succeeds(t, h, created, "snap.create", snapID)
		if got := snapshotsOf(t, h, vmID); !reflect.DeepEqual(got, []any{snapID}) {
			t.Fatalf("snapshots %v, want [%s]", got, snapID)
		}

		// 같은 키·같은 본문은 같은 작업, 다른 본문은 422다 (규약 4.3).
		if rec, body := snapshot(t, h, "op-1", vmID, snapID); rec.Code != http.StatusAccepted || body["job_id"] != created || body["status"] != "succeeded" {
			t.Fatalf("same key and body: %d %v, want 202 with succeeded job %s", rec.Code, body, created)
		}
		rec, body = snapshot(t, h, "op-1", vmID, "snap-2b3c4d5e")
		wantError(t, rec, body, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED", false)
		// 키 기억을 잃은 뒤처럼 다른 키로 와도 같은 id의 스냅샷이 있으면 만들지 않는다.
		rec, body = snapshot(t, h, "op-2", vmID, snapID)
		wantError(t, rec, body, http.StatusConflict, "ALREADY_EXISTS", false)

		rec, body = delSnapshot(t, h, "op-3", vmID, snapID)
		succeeds(t, h, accepted(t, rec, body, 0), "snap.delete", snapID)
		if got := snapshotsOf(t, h, vmID); !reflect.DeepEqual(got, []any{}) {
			t.Fatalf("snapshots after delete %v, want []", got)
		}
		// Server는 지우기의 404를 이미 지워진 것으로 보고 끝낸다 (명세 deleteSnapshot).
		rec, body = delSnapshot(t, h, "op-4", vmID, snapID)
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
	})
}

func TestSnapshotRejects(t *testing.T) {
	px := newFake()
	px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-a", VMID: 101}, Name: vmID, VCPU: 2, MemoryMB: 4096, DiskGB: 20, Provisioned: true, Snapshots: []string{snapID}})
	// Proxmox가 잠금을 건 VM (예 백업 중).
	const locked, running, missing = "vm-2b3c4d5e6f7g", "vm-4d5e6f7g8h9j", "vm-3c4d5e6f7g8h"
	px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: locked, Lock: "backup", DiskGB: 20, Provisioned: true, Snapshots: []string{snapID}})
	px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 103}, Name: running, Running: true, DiskGB: 20, Provisioned: true, Snapshots: []string{snapID}})
	h := vmAPI(px)

	type request func(t *testing.T, h http.Handler, key, id, snap string) (*httptest.ResponseRecorder, map[string]any)
	for name, send := range map[string]request{"create": snapshot, "delete": delSnapshot, "restore": restore} {
		t.Run(name, func(t *testing.T) {
			rec, body := send(t, h, "op-1", "vm-k3m9x2p7q4tl", "snap-2b3c4d5e")
			wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
			wantFieldDetail(t, body, "vm_id", "invalid_format")
			rec, body = send(t, h, "", vmID, "snap-2b3c4d5e")
			wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
			wantFieldDetail(t, body, "Idempotency-Key", "required")
			rec, body = send(t, h, "op-1", missing, snapID)
			wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
			rec, body = send(t, h, "op-1", locked, snapID)
			wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)
		})
	}

	t.Run("create body id", func(t *testing.T) {
		// 없으면 필수 칸이 빠진 것이고, 형식이 틀려야 id 오류다 (규약 5.3).
		for snap, want := range map[string]struct{ code, reason string }{
			"":                {"INVALID_REQUEST", "required"},
			"snap-7qz3m8kl":   {"INVALID_RESOURCE_ID", "invalid_format"},
			"vm-k3m9x2p7q4ta": {"INVALID_RESOURCE_ID", "invalid_format"},
		} {
			rec, body := snapshot(t, h, "op-1", vmID, snap)
			wantError(t, rec, body, http.StatusBadRequest, want.code, false)
			wantFieldDetail(t, body, "id", want.reason)
		}
	})

	t.Run("path snap_id", func(t *testing.T) {
		for _, send := range []request{delSnapshot, restore} {
			rec, body := send(t, h, "op-1", vmID, "snap-7qz3m8kl")
			wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
			wantFieldDetail(t, body, "snap_id", "invalid_format")
			rec, body = send(t, h, "op-1", vmID, "snap-2b3c4d5e")
			wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
		}
	})

	t.Run("restore body", func(t *testing.T) {
		rec, body := restoreWith(t, h, "op-1", vmID, snapID, `{}`)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFields(t, body, job.Field{Field: "vcpu", Reason: "out_of_range"}, job.Field{Field: "memory_mb", Reason: "out_of_range"}, job.Field{Field: "ssd_gb", Reason: "out_of_range"})
		// 디스크는 줄이지 않는다 (명세 restoreSnapshot, 사양 바꾸기와 같다).
		rec, body = restoreWith(t, h, "op-1", vmID, snapID, `{"vcpu":2,"memory_mb":4096,"ssd_gb":10}`)
		wantError(t, rec, body, http.StatusUnprocessableEntity, "DISK_SHRINK_NOT_ALLOWED", false)
	})

	t.Run("restore running vm", func(t *testing.T) {
		// 메모리 상태가 없는 스냅샷이라 꺼진 VM만 되돌린다. Server가 먼저 끈다 (명세 restoreSnapshot).
		rec, body := restore(t, h, "op-1", running, snapID)
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)
	})

	t.Run("unreachable node", func(t *testing.T) {
		// 닿지 않는 노드에 그 VM이 있을 수 있어서 없다고 하지 않는다 (규약 2.1).
		px.SetDown("node-b", true)
		defer px.SetDown("node-b", false)
		for _, send := range []request{snapshot, delSnapshot, restore} {
			rec, body := send(t, h, "op-1", missing, snapID)
			wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
		}
	})
}

func TestSnapshotBlocksOtherChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putPlainVM(px, false)
		const other = "vm-2b3c4d5e6f7g"
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: other, VCPU: 1, MemoryMB: 1024, DiskGB: 10, Provisioned: true})
		h := vmAPI(px)

		rec, body := snapshot(t, h, "op-1", vmID, snapID)
		first := accepted(t, rec, body, 0)
		// 스냅샷 작업이 끝나기 전에는 이 VM을 바꾸는 요청을 받지 않는다. 스냅샷 id가 달라도 VM이 같으면 막힌다.
		busy := func(rec *httptest.ResponseRecorder, body map[string]any) {
			t.Helper()
			wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)
		}
		busy(power(t, h, "op-2", vmID, "start", nil))
		busy(resize(t, h, "op-3", vmID, `{"vcpu":4}`, nil))
		busy(del(t, h, "op-4", vmID))
		busy(snapshot(t, h, "op-5", vmID, "snap-2b3c4d5e"))
		busy(delSnapshot(t, h, "op-6", vmID, snapID))
		busy(restore(t, h, "op-7", vmID, snapID))

		rec, body = snapshot(t, h, "op-8", other, "snap-3c4d5e6f")
		succeeds(t, h, accepted(t, rec, body, 0), "snap.create", "snap-3c4d5e6f")
		follow(t, h, first)
		rec, body = power(t, h, "op-2", vmID, "start", nil)
		follow(t, h, accepted(t, rec, body, 0))
	})
}

func TestSnapshotLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putPlainVM(px, true)
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-a", VMID: 102}, Name: "vm-2b3c4d5e6f7g", VCPU: 1, MemoryMB: 1024, DiskGB: 10, Provisioned: true})
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 103}, Name: "vm-3c4d5e6f7g8h", VCPU: 1, MemoryMB: 1024, DiskGB: 10, Provisioned: true})
		h := vmAPI(px)

		var jobs []string
		for i, tc := range []struct {
			vm, snap string
			pos      int
		}{
			{vmID, snapID, 0},
			{"vm-2b3c4d5e6f7g", "snap-2b3c4d5e", 1},
			// 다른 노드는 기다리지 않는다.
			{"vm-3c4d5e6f7g8h", "snap-3c4d5e6f", 0},
		} {
			rec, body := snapshot(t, h, fmt.Sprint("op-", i), tc.vm, tc.snap)
			jobs = append(jobs, accepted(t, rec, body, tc.pos))
		}
		synctest.Wait()
		for i, want := range []string{"running/running/0", "queued/queued/1", "running/running/0"} {
			if got := jobState(t, h, jobs[i]); got != want {
				t.Fatalf("job %d: %s, want %s", i, got, want)
			}
		}
		// 스냅샷 줄은 클론 줄이 아니다 (명세 clone_queue_length).
		_, body := call(t, h, "GET", "/nodes", authed(nil))
		if q := nodeItem(t, body, "node-a")["clone_queue_length"]; q != float64(0) {
			t.Fatalf("clone_queue_length %v while a snapshot waits, want 0", q)
		}
		for i, j := range jobs {
			if _, last := follow(t, h, j); last["status"] != "succeeded" {
				t.Fatalf("job %d: %v, want succeeded", i, last)
			}
		}
	})
}

// snapThenFail은 스냅샷을 찍은 뒤 Proxmox의 답을 받지 못한다.
type snapThenFail struct{ *proxmox.Fake }

func (p snapThenFail) CreateSnapshot(ctx context.Context, ref proxmox.Ref, name string) error {
	if err := p.Fake.CreateSnapshot(ctx, ref, name); err != nil {
		return err
	}
	return &job.Error{Code: "UPSTREAM_TIMEOUT"}
}

// snapCleanupFails는 snapThenFail에 더해 스냅샷을 지우지 못한다.
type snapCleanupFails struct{ snapThenFail }

func (snapCleanupFails) DeleteSnapshot(context.Context, proxmox.Ref, string) error {
	return &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
}

func TestCreateSnapshotFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		px          func(*proxmox.Fake) proxmox.Client
		wantDetails any
		wantSnaps   []any
	}{
		// 만들다 만 스냅샷은 지워진다 (규약 4.2).
		"cleans up": {func(f *proxmox.Fake) proxmox.Client { return snapThenFail{f} }, nil, []any{}},
		// 지우지 못하면 details.cleanup을 적는다. 남은 스냅샷은 snapshots에 보인다.
		"cleanup fails": {func(f *proxmox.Fake) proxmox.Client { return snapCleanupFails{snapThenFail{f}} }, map[string]any{"cleanup": "failed"}, []any{snapID}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				px := newFake()
				putPlainVM(px, true)
				h := vmAPI(tc.px(px))
				rec, body := snapshot(t, h, "op-1", vmID, snapID)
				_, last := follow(t, h, accepted(t, rec, body, 0))
				if e := jobError(t, last); last["status"] != "failed" || e["code"] != "UPSTREAM_TIMEOUT" || e["retryable"] != true || !reflect.DeepEqual(e["details"], tc.wantDetails) {
					t.Fatalf("last %v, want failed UPSTREAM_TIMEOUT with details %v", last, tc.wantDetails)
				}
				if got := snapshotsOf(t, h, vmID); !reflect.DeepEqual(got, tc.wantSnaps) {
					t.Fatalf("snapshots %v, want %v", got, tc.wantSnaps)
				}
			})
		})
	}
}

func TestRestoreSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putPlainVM(px, false)
		h := vmAPI(px)
		rec, body := snapshot(t, h, "op-1", vmID, snapID)
		follow(t, h, accepted(t, rec, body, 0))
		rec, body = resize(t, h, "op-2", vmID, `{"vcpu":4,"memory_mb":8192,"ssd_gb":40}`, nil)
		follow(t, h, accepted(t, rec, body, 0))

		rec, body = restore(t, h, "op-3", vmID, snapID)
		restored := accepted(t, rec, body, 0)
		// 되돌리는 동안 디스크 크기를 지켜본다. Proxmox가 찍은 때(20)로 되돌린 뒤 본문 값(40)으로 다시 맞춘다.
		seen := []any{float64(40)}
		for range 1000 {
			if d := specOf(t, h)[2]; seen[len(seen)-1] != d {
				seen = append(seen, d)
			}
			if _, j := call(t, h, "GET", "/jobs/"+restored, authed(nil)); j["status"] != "queued" && j["status"] != "running" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !slices.Equal(seen, []any{float64(40), float64(20), float64(40)}) {
			t.Fatalf("ssd_gb went %v, want 40 → 20 → 40", seen)
		}
		succeeds(t, h, restored, "snap.restore", vmID)
		// 본문의 사양(스냅샷 뒤에 바꾼 사양)으로 끝나고, VM은 꺼진 채다 (명세 restoreSnapshot).
		if got, want := specOf(t, h), [4]any{float64(4), float64(8192), float64(40), false}; got != want {
			t.Fatalf("after restore: %v, want %v", got, want)
		}
		if _, st := call(t, h, "GET", "/vms/"+vmID, authed(nil)); st["power"] != "stopped" || !reflect.DeepEqual(st["snapshots"], []any{snapID}) {
			t.Fatalf("after restore: %v, want stopped and the snapshot kept", st)
		}
		// 같은 키에 다른 사양이 오면 422다 (규약 4.3).
		rec, body = restoreWith(t, h, "op-3", vmID, snapID, `{"vcpu":2,"memory_mb":4096,"ssd_gb":40}`)
		wantError(t, rec, body, http.StatusUnprocessableEntity, "IDEMPOTENCY_KEY_REUSED", false)
	})
}

// TestRestoreSnapshotRetry는 되돌린 뒤 사양 맞추기에서 실패한 되돌리기를 같은 본문으로 다시 보내면
// 원래 사양으로 끝나는지 본다. 다시 온 요청이 읽는 VM 사양은 이미 스냅샷 때 값이다.
func TestRestoreSnapshotRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putPlainVM(px, false)
		h := vmAPI(px)
		rec, body := snapshot(t, h, "op-1", vmID, snapID)
		follow(t, h, accepted(t, rec, body, 0))
		rec, body = resize(t, h, "op-2", vmID, restoreBody, nil)
		follow(t, h, accepted(t, rec, body, 0))

		// 찍은 때(20)로 되돌린 뒤 디스크를 다시 늘리다 저장소 자리가 모자라 실패한다.
		rec, body = send(t, h, "POST", "/vms/"+vmID+"/snapshots/"+snapID+"/restore",
			authed(map[string]string{"Idempotency-Key": "op-3", "X-Fake-Fail": "NODE_CAPACITY"}), restoreBody)
		if _, last := follow(t, h, accepted(t, rec, body, 0)); last["status"] != "failed" || jobError(t, last)["code"] != "NODE_CAPACITY" {
			t.Fatalf("first restore: %v, want failed NODE_CAPACITY", last)
		}
		rec, body = restore(t, h, "op-4", vmID, snapID)
		succeeds(t, h, accepted(t, rec, body, 0), "snap.restore", vmID)
		if got, want := specOf(t, h), [4]any{float64(4), float64(8192), float64(40), false}; got != want {
			t.Fatalf("after the retried restore: %v, want %v", got, want)
		}
	})
}

func TestDeleteVMDropsSnapshots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := vmAPI(newFake())
		rec, body := create(t, h, "op-1", createBody(nil), nil)
		follow(t, h, accepted(t, rec, body, 0))
		rec, body = snapshot(t, h, "op-2", vmID, snapID)
		follow(t, h, accepted(t, rec, body, 0))
		rec, body = del(t, h, "op-3", vmID)
		follow(t, h, accepted(t, rec, body, 0))

		// 같은 이름으로 다시 만든 VM은 지운 VM의 스냅샷을 물려받지 않는다.
		rec, body = create(t, h, "op-4", createBody(nil), nil)
		follow(t, h, accepted(t, rec, body, 0))
		if got := snapshotsOf(t, h, vmID); !reflect.DeepEqual(got, []any{}) {
			t.Fatalf("snapshots of the new vm %v, want []", got)
		}
	})
}
