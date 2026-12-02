package node

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// NamePattern은 명세 NodeName의 정규식이다.
var NamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// cacheTTL은 노드 현황을 다시 묻지 않고 주는 시간이다. Proxmox가 약 10초마다 값을 갱신한다 (경계 7.4).
const cacheTTL = 10 * time.Second

// Status는 명세 NodeStatus다. 닿지 않은 노드는 Total·Usage·Configured가 nil이다.
type Status struct {
	Node             string      `json:"node"`
	Online           bool        `json:"online"`
	ObservedAt       time.Time   `json:"observed_at"`
	Total            *Total      `json:"total"`
	Usage            *Usage      `json:"usage"`
	Configured       *Configured `json:"configured"`
	CloneQueueLength int         `json:"clone_queue_length"`
}

// Total은 명세 NodeTotal이다.
type Total struct {
	CPUCores   int `json:"cpu_cores"`
	CPUThreads int `json:"cpu_threads"`
	MemoryMB   int `json:"memory_mb"`
	SSDGB      int `json:"ssd_gb"`
}

// Usage는 명세 NodeUsage다.
type Usage struct {
	CPUPercent   float64 `json:"cpu_percent"`
	MemoryUsedMB int     `json:"memory_used_mb"`
	UptimeSec    int     `json:"uptime_sec"`
}

// Configured는 명세 NodeConfigured다.
type Configured struct {
	VCPU     int `json:"vcpu"`
	MemoryMB int `json:"memory_mb"`
	SSDGB    int `json:"ssd_gb"`
}

// VMList는 명세 NodeVmList다.
type VMList struct {
	Node       string    `json:"node"`
	ObservedAt time.Time `json:"observed_at"`
	Items      []VM      `json:"items"`
}

// VM은 명세 NodeVm이다.
type VM struct {
	VMID     int    `json:"vmid"`
	Name     string `json:"name"`
	Template bool   `json:"template"`
}

// Service는 노드 조회를 Proxmox 호출로 옮긴다.
type Service struct {
	px    proxmox.Client
	queue func(node string) int
	now   func() time.Time

	// mu는 캐시를 지키고, 캐시를 다시 채우는 요청을 한 번에 하나만 돌게 한다.
	// 그래서 오래된 캐시에 요청이 몰려도 노드마다 한 번만 묻는다 (경계 7.4).
	mu    sync.Mutex
	cache map[string]Status // 노드 → 마지막으로 물은 값. clone_queue_length는 담지 않는다
}

// New는 px로 노드를 묻는 Service를 만든다. queue는 노드의 클론 줄에서 기다리는 작업 수를 준다.
func New(px proxmox.Client, queue func(node string) int, now func() time.Time) *Service {
	return &Service{px: px, queue: queue, now: now, cache: map[string]Status{}}
}

// List는 맡은 노드 전부의 현황이다 (명세 listNodes). 캐시가 cacheTTL보다 오래됐거나 refresh면 그 노드를 다시 묻는다.
// 닿지 않거나 ctx 안에 답하지 않은 노드는 online: false로 넣고, 전체를 실패로 답하지 않는다.
func (s *Service) List(ctx context.Context, refresh bool) []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := s.px.Nodes()
	now := s.now()
	out := make([]Status, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		if c, ok := s.cache[name]; ok && !refresh && now.Sub(c.ObservedAt) < cacheTTL {
			out[i] = c
			continue
		}
		wg.Go(func() { out[i] = s.observe(ctx, name) })
	}
	wg.Wait()
	// 요청이 끊겨 멈춘 관측은 노드 상태가 아니라서 캐시에 남기지 않는다. 시간 초과(답하지 않는 노드)는 남긴다.
	keep := !errors.Is(ctx.Err(), context.Canceled)
	for i := range out {
		if keep {
			s.cache[out[i].Node] = out[i]
		}
		// 클론 줄은 Infra 메모리의 값이라 캐시하지 않고 늘 지금 값을 준다.
		out[i].CloneQueueLength = s.queue(out[i].Node)
	}
	return out
}

// observe는 노드 하나를 묻는다. 실패하면 이유를 로그에 남기고 online: false로 준다.
func (s *Service) observe(ctx context.Context, name string) Status {
	ns, err := s.px.NodeStatus(ctx, name)
	var vms []proxmox.VM
	if err == nil {
		vms, err = s.px.VMs(ctx, name)
	}
	st := Status{Node: name, ObservedAt: s.now().UTC()}
	if err != nil {
		slog.Warn("node unreachable", "node", name, "err", err)
		return st
	}
	st.Online = true
	st.Total = &Total{CPUCores: ns.CPUCores, CPUThreads: ns.CPUThreads, MemoryMB: ns.MemoryMB, SSDGB: ns.SSDGB}
	st.Usage = &Usage{CPUPercent: math.Round(ns.CPUPercent*10) / 10, MemoryUsedMB: ns.MemoryUsedMB, UptimeSec: ns.UptimeSec}
	st.Configured = configured(vms)
	return st
}

// configured는 노드에 있는 모든 VM의 설정 사양 합계다. 꺼진 VM도 넣고, 템플릿은 디스크만 넣는다 (명세 NodeConfigured).
func configured(vms []proxmox.VM) *Configured {
	c := &Configured{}
	for _, v := range vms {
		c.SSDGB += v.DiskGB
		if !v.Template {
			c.VCPU += v.VCPU
			c.MemoryMB += v.MemoryMB
		}
	}
	return c
}

// VMs는 nodeName에 실제로 있는 VM이다 (명세 listNodeVms). 고아 VM을 찾는 데 쓰여서 캐시를 쓰지 않는다.
// 맡지 않은 노드면 RESOURCE_NOT_FOUND, 닿지 않으면 UPSTREAM_UNAVAILABLE이다.
func (s *Service) VMs(ctx context.Context, nodeName string) (VMList, error) {
	if !NamePattern.MatchString(nodeName) {
		return VMList{}, job.Invalid("INVALID_REQUEST", job.Field{Field: "node", Reason: "invalid_format"})
	}
	if !slices.Contains(s.px.Nodes(), nodeName) {
		return VMList{}, &job.Error{Code: "RESOURCE_NOT_FOUND"}
	}
	vms, err := s.px.VMs(ctx, nodeName)
	if err != nil {
		return VMList{}, err
	}
	l := VMList{Node: nodeName, ObservedAt: s.now().UTC(), Items: make([]VM, 0, len(vms))}
	for _, v := range vms {
		l.Items = append(l.Items, VM{VMID: v.VMID, Name: v.Name, Template: v.Template})
	}
	return l, nil
}
