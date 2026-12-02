package vm

import (
	"context"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/resourceid"
)

// Service는 VM 요청을 Proxmox 동작으로 옮긴다.
type Service struct {
	px proxmox.Client
}

// New는 px로 Proxmox를 부르는 Service를 만든다.
func New(px proxmox.Client) *Service {
	return &Service{px: px}
}

// State는 VM의 지금 상태다. 칸은 내부 API 명세의 VmState와 같다.
type State struct {
	ID              string    `json:"id"`
	Node            string    `json:"node"`
	VMID            int       `json:"vmid"`
	Power           string    `json:"power"`
	VCPU            int       `json:"vcpu"`
	MemoryMB        int       `json:"memory_mb"`
	SSDGB           int       `json:"ssd_gb"`
	Lock            *string   `json:"lock"`
	Provisioned     bool      `json:"provisioned"`
	RestartRequired bool      `json:"restart_required"`
	Snapshots       []string  `json:"snapshots"`
	ObservedAt      time.Time `json:"observed_at"`
}

// Get은 캐시 없이 Proxmox에 바로 물어 VM id의 지금 상태를 준다.
func (s *Service) Get(ctx context.Context, id string) (State, error) {
	if !resourceid.IsVM(id) {
		return State{}, job.Invalid("INVALID_RESOURCE_ID", job.Field{Field: "vm_id", Reason: "invalid_format"})
	}
	v, err := s.px.Find(ctx, id)
	if err != nil {
		return State{}, err
	}
	st := State{
		ID: id, Node: v.Node, VMID: v.VMID, Power: "stopped",
		VCPU: v.VCPU, MemoryMB: v.MemoryMB, SSDGB: v.DiskGB,
		Provisioned: v.Provisioned, RestartRequired: v.Pending,
		Snapshots: ownSnapshots(v.Snapshots), ObservedAt: time.Now().UTC(),
	}
	if v.Running {
		st.Power = "running"
	}
	if v.Lock != "" {
		st.Lock = &v.Lock
	}
	return st, nil
}

// ownSnapshots는 Infra가 만든 스냅샷(snap-…)만 남긴다. Proxmox에서 직접 만든 것은 Server가 모르는 자원이다.
// 스냅샷이 없어도 null이 아니라 빈 목록으로 답한다 (명세의 필수 배열).
func ownSnapshots(names []string) []string {
	own := []string{}
	for _, n := range names {
		if resourceid.IsSnap(n) {
			own = append(own, n)
		}
	}
	return own
}
