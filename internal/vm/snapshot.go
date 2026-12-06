package vm

import (
	"context"
	"slices"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/resourceid"
)

// SnapshotRequest는 명세 SnapshotCreateRequest다.
type SnapshotRequest struct {
	ID string `json:"id"`
}

// snapLine은 id인 VM이 있는 노드의 스냅샷 줄 이름이다. 노드 이름에 `:`가 올 수 없어서 클론 줄(노드/저장소)과 섞이지 않는다.
// VM을 찾지 못하면 줄 없이 둔다. 그런 요청은 Precheck가 같은 오류로 막는다.
// shortcut: 노드당 동시 스냅샷 작업은 1개다 (명세는 Infra 설정으로 정한다). ③에서 설정으로 N을 받으려면 줄에 칸 수를 더한다
func (s *Service) snapLine(ctx context.Context, id string) string {
	// 오류를 여기서 답하면 스냅샷을 찍는 동안 같은 키로 다시 온 요청이 같은 작업 대신 Proxmox 잠금의 409를 받는다 (규약 4.3).
	v, _ := s.px.Find(ctx, id)
	if v.Node == "" {
		return ""
	}
	return "snap:" + v.Node
}

// checkSnapID는 경로의 snap_id를 검사한다 (규약 2.1).
func checkSnapID(id string) error {
	if !resourceid.IsSnap(id) {
		return job.Invalid("INVALID_RESOURCE_ID", job.Field{Field: "snap_id", Reason: "invalid_format"})
	}
	return nil
}

// snapshotOf는 unlocked에 더해 VM에 snap 스냅샷이 없으면 RESOURCE_NOT_FOUND다.
func (s *Service) snapshotOf(ctx context.Context, id, snap string) (proxmox.VM, error) {
	v, err := s.unlocked(ctx, id)
	if err == nil && !slices.Contains(v.Snapshots, snap) {
		return v, &job.Error{Code: "RESOURCE_NOT_FOUND"}
	}
	return v, err
}

// CreateSnapshot은 스냅샷 만들기 작업을 받는다 (명세 createSnapshot). key는 멱등 키다. 켜진 VM에서도 찍는다.
func (s *Service) CreateSnapshot(ctx context.Context, key, id string, r SnapshotRequest) (job.Job, error) {
	if err := checkPathID(id); err != nil {
		return job.Job{}, err
	}
	switch {
	case r.ID == "":
		return job.Job{}, job.Invalid("INVALID_REQUEST", job.Field{Field: "id", Reason: "required"})
	case !resourceid.IsSnap(r.ID):
		return job.Job{}, job.Invalid("INVALID_RESOURCE_ID", job.Field{Field: "id", Reason: "invalid_format"})
	}
	var ref proxmox.Ref
	return s.jobs.Submit(ctx, key, fingerprint("snap.create", struct{ ID, Snap string }{id, r.ID}), job.Spec{
		Type:       "snap.create",
		ResourceID: r.ID,
		Target:     id,
		Line:       s.snapLine(ctx, id),
		// 키 기억을 잃은 뒤 다시 온 요청도 막는다 (규약 4.3).
		Precheck: func(ctx context.Context) error {
			v, err := s.unlocked(ctx, id)
			if err == nil && slices.Contains(v.Snapshots, r.ID) {
				return &job.Error{Code: "ALREADY_EXISTS"}
			}
			return err
		},
		Steps: []job.Step{{Stage: "running", Run: func(ctx context.Context) error {
			v, err := s.px.Find(ctx, id)
			if err != nil {
				return err
			}
			ref = v.Ref
			return s.px.CreateSnapshot(ctx, ref, r.ID)
		}}},
		Cleanup: func(ctx context.Context) error {
			// VM을 찾기 전에 끝났으면 찍지 않았다.
			if ref == (proxmox.Ref{}) {
				return nil
			}
			return s.px.DeleteSnapshot(ctx, ref, r.ID)
		},
	})
}

// DeleteSnapshot은 스냅샷 지우기 작업을 받는다 (명세 deleteSnapshot). key는 멱등 키다.
func (s *Service) DeleteSnapshot(ctx context.Context, key, id, snap string) (job.Job, error) {
	if err := checkPathID(id); err != nil {
		return job.Job{}, err
	}
	if err := checkSnapID(snap); err != nil {
		return job.Job{}, err
	}
	var ref proxmox.Ref
	return s.jobs.Submit(ctx, key, fingerprint("snap.delete", struct{ ID, Snap string }{id, snap}), job.Spec{
		Type:       "snap.delete",
		ResourceID: snap,
		Target:     id,
		Line:       s.snapLine(ctx, id),
		Precheck: func(ctx context.Context) error {
			v, err := s.snapshotOf(ctx, id, snap)
			ref = v.Ref
			return err
		},
		// 작업 도중 스냅샷이 이미 사라졌어도 DeleteSnapshot이 nil이라 성공으로 끝난다 (명세 deleteSnapshot).
		Steps: []job.Step{{Stage: "running", Run: func(ctx context.Context) error { return s.px.DeleteSnapshot(ctx, ref, snap) }}},
	})
}

// RestoreRequest는 명세 SnapshotRestoreRequest다. 되돌린 뒤 맞출 사양이고, Server DB에 있는 값이다.
type RestoreRequest struct {
	VCPU     int `json:"vcpu"`
	MemoryMB int `json:"memory_mb"`
	SSDGB    int `json:"ssd_gb"`
}

// RestoreSnapshot은 스냅샷으로 되돌리기 작업을 받는다 (명세 restoreSnapshot). key는 멱등 키다. 꺼진 VM만 되돌리고, 꺼진 채로 둔다.
func (s *Service) RestoreSnapshot(ctx context.Context, key, id, snap string, r RestoreRequest) (job.Job, error) {
	if err := checkPathID(id); err != nil {
		return job.Job{}, err
	}
	if err := checkSnapID(snap); err != nil {
		return job.Job{}, err
	}
	var bad []job.Field
	for _, f := range []struct {
		name string
		v    int
	}{{"vcpu", r.VCPU}, {"memory_mb", r.MemoryMB}, {"ssd_gb", r.SSDGB}} {
		if f.v < 1 {
			bad = append(bad, job.Field{Field: f.name, Reason: "out_of_range"})
		}
	}
	if bad != nil {
		return job.Job{}, job.Invalid("INVALID_REQUEST", bad...)
	}
	return s.jobs.Submit(ctx, key, fingerprint("snap.restore", struct {
		ID, Snap string
		R        RestoreRequest
	}{id, snap, r}), job.Spec{
		Type:       "snap.restore",
		ResourceID: id,
		Line:       s.snapLine(ctx, id),
		Precheck: func(ctx context.Context) error {
			v, err := s.snapshotOf(ctx, id, snap)
			switch {
			case err != nil:
				return err
			case v.Running:
				return &job.Error{Code: "INVALID_STATE"}
			case r.SSDGB < v.DiskGB:
				return &job.Error{Code: "DISK_SHRINK_NOT_ALLOWED"}
			}
			return nil
		},
		Steps: []job.Step{{Stage: "running", Run: func(ctx context.Context) error {
			v, err := s.px.Find(ctx, id)
			if err != nil {
				return err
			}
			if err := s.px.RollbackSnapshot(ctx, v.Ref, snap); err != nil {
				return err
			}
			// Proxmox는 사양도 찍은 때로 되돌린다. 되돌리기 전 값이 아니라 본문 값으로 맞춰서, 여기서 실패한 뒤
			// 같은 본문으로 다시 와도 원래 사양으로 끝난다 (명세 restoreSnapshot).
			if v, err = s.px.Find(ctx, id); err != nil {
				return err
			}
			return s.setSpec(ctx, v, r.VCPU, r.MemoryMB, r.SSDGB)
		}}},
	})
}
