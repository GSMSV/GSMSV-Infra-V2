package node

import (
	"context"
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

// observeTimeout은 노드 하나를 묻는 시간 한도다. 관측은 요청과 따로 돌아서 요청의 한도를 쓰지 않는다.
// 끝나지 않는 관측이 남으면 그 노드를 묻는 요청이 모두 거기에 묶이므로 늘 한도를 둔다. 동기 응답 시간(5초)과 같다.
const observeTimeout = 5 * time.Second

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

	mu    sync.Mutex
	cache map[string]Status // 노드 → 마지막으로 물은 값. clone_queue_length는 담지 않는다
	// flying은 노드 → 지금 묻고 있는 관측이다. 같은 노드를 동시에 묻지 않고, 그동안 온 요청은 그 결과를 함께 받는다.
	// 그래서 오래된 캐시에 요청이 몰려도 노드마다 한 번만 묻는다 (경계 7.4).
	flying map[string]*flight
}

// flight는 노드 하나를 묻는 관측이다. done이 닫힌 뒤 st가 결과다.
type flight struct {
	done chan struct{}
	st   Status
}

// New는 px로 노드를 묻는 Service를 만든다. queue는 노드의 클론 줄에서 기다리는 작업 수를 준다.
func New(px proxmox.Client, queue func(node string) int, now func() time.Time) *Service {
	return &Service{px: px, queue: queue, now: now, cache: map[string]Status{}, flying: map[string]*flight{}}
}

// List는 맡은 노드 전부의 현황이다 (명세 listNodes). 캐시가 cacheTTL보다 오래됐거나 refresh면 그 노드를 다시 묻는다.
// 그 노드를 묻고 있는 관측이 있으면 새로 묻지 않고 그 결과를 받는다. refresh여도 받는 값은 이 요청이 온 뒤에 끝난 관측이다.
// 닿지 않거나 ctx 안에 답하지 않은 노드는 online: false로 넣고, 전체를 실패로 답하지 않는다.
func (s *Service) List(ctx context.Context, refresh bool) []Status {
	names := s.px.Nodes()
	out := make([]Status, len(names))
	flights := make([]*flight, len(names))
	s.mu.Lock()
	now := s.now()
	for i, name := range names {
		if c, ok := s.cache[name]; ok && !refresh && now.Sub(c.ObservedAt) < cacheTTL {
			out[i] = c
			continue
		}
		flights[i] = s.join(ctx, name)
	}
	s.mu.Unlock()
	for i, f := range flights {
		if f == nil {
			continue
		}
		select {
		case <-f.done:
			out[i] = f.st
		case <-ctx.Done():
			// 이 요청의 시간 안에 답하지 않았다. 관측은 계속 돌아 그 결과를 캐시에 남긴다.
			out[i] = Status{Node: names[i], ObservedAt: s.now().UTC()}
		}
	}
	for i := range out {
		// 클론 줄은 Infra 메모리의 값이라 캐시하지 않고 늘 지금 값을 준다.
		out[i].CloneQueueLength = s.queue(out[i].Node)
	}
	return out
}

// join은 name을 묻고 있는 관측을 주고, 없으면 새로 시작한다. s.mu를 쥐고 부른다.
// 관측은 시작한 요청이 끊겨도 함께 기다리는 요청을 위해 끝까지 돈다.
func (s *Service) join(ctx context.Context, name string) *flight {
	if f, ok := s.flying[name]; ok {
		return f
	}
	f := &flight{done: make(chan struct{})}
	s.flying[name] = f
	octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), observeTimeout)
	go func() {
		defer cancel()
		st := s.observe(octx, name)
		s.mu.Lock()
		s.cache[name] = st
		delete(s.flying, name)
		f.st = st
		s.mu.Unlock()
		close(f.done)
	}()
	return f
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
