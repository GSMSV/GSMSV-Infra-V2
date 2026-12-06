package vm

import (
	"context"
	"encoding/json"
	"math"
	"net/netip"
	"regexp"
	"slices"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/node"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/resourceid"
)

// guestInitTimeout은 networking 단계에서 VM 안의 cloud-init이 끝나기를 기다리는 최대 시간이다.
// shortcut: 실제 Proxmox에서 재기 전의 임시값이다. 계획서 ③의 실제 Proxmox 시험에서 잰 값으로 바꾼다 (규약 12장)
const guestInitTimeout = 10 * time.Minute

// 명세 VmCreateRequest·VmCloudInit의 정규식이다. 노드 이름은 node.NamePattern이다.
var (
	imagePattern    = regexp.MustCompile(`^[a-z0-9]+([.-][a-z0-9]+)*$`)
	userPattern     = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	hashPattern     = regexp.MustCompile(`^\$6\$(rounds=[0-9]+\$)?[./0-9A-Za-z]{1,16}\$[./0-9A-Za-z]{86}$`)
	hostnamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Service는 VM 요청을 Proxmox 동작과 작업으로 옮긴다.
type Service struct {
	px       proxmox.Client
	jobs     *job.Manager
	internal netip.Prefix
}

// New는 px로 Proxmox를 부르고 jobs에 작업을 맡기는 Service를 만든다. internal은 VM 내부 IP가 들어가야 하는 대역이다.
func New(px proxmox.Client, jobs *job.Manager, internal netip.Prefix) *Service {
	return &Service{px: px, jobs: jobs, internal: internal}
}

// CreateRequest는 명세 VmCreateRequest다.
type CreateRequest struct {
	ID         string    `json:"id"`
	Node       string    `json:"node"`
	VMID       int       `json:"vmid"`
	Image      string    `json:"image"`
	VCPU       int       `json:"vcpu"`
	MemoryMB   int       `json:"memory_mb"`
	SSDGB      int       `json:"ssd_gb"`
	InternalIP string    `json:"internal_ip"`
	CloudInit  CloudInit `json:"cloud_init"`
}

// CloudInit은 명세 VmCloudInit이다.
type CloudInit struct {
	User         string `json:"user"`
	PasswordHash string `json:"password_hash"`
	Hostname     string `json:"hostname"`
}

// Create는 VM 만들기 작업을 받는다 (명세 createVm). key는 멱등 키다.
func (s *Service) Create(ctx context.Context, key string, r CreateRequest) (job.Job, error) {
	ip, err := s.check(r)
	if err != nil {
		return job.Job{}, err
	}
	ref := proxmox.Ref{Node: r.Node, VMID: r.VMID}
	conf := proxmox.Config{
		VCPU: r.VCPU, MemoryMB: r.MemoryMB, IP: netip.PrefixFrom(ip, s.internal.Bits()),
		User: r.CloudInit.User, Hostname: r.CloudInit.Hostname, PasswordHash: r.CloudInit.PasswordHash,
	}
	return s.jobs.Submit(ctx, key, fingerprint("vm.create", r), job.Spec{
		Type:       "vm.create",
		ResourceID: r.ID,
		Line:       cloneLine(r.Node, s.px.Storage(r.Node, r.Image)),
		// 키 기억을 잃은 뒤 다시 온 요청도 막는다 (규약 4.3).
		Precheck: func(ctx context.Context) error {
			_, err := s.px.Find(ctx, r.ID)
			switch {
			case err == nil:
				return &job.Error{Code: "ALREADY_EXISTS"}
			case job.Cause(err).Code == "RESOURCE_NOT_FOUND":
				return nil
			}
			return err
		},
		Steps: []job.Step{
			{Stage: "cloning", Run: func(ctx context.Context) error { return s.px.Clone(ctx, ref, r.Image, r.ID) }},
			{Stage: "configuring", Run: func(ctx context.Context) error {
				if err := s.px.Configure(ctx, ref, conf); err != nil {
					return err
				}
				return s.px.ResizeDisk(ctx, ref, r.SSDGB)
			}},
			{Stage: "booting", Run: func(ctx context.Context) error { return s.px.Start(ctx, ref) }},
			{Stage: "networking", Run: func(ctx context.Context) error {
				wait, cancel := context.WithTimeout(ctx, guestInitTimeout)
				defer cancel()
				if err := s.px.WaitGuestInit(wait, ref); err != nil {
					return err
				}
				return s.px.MarkProvisioned(ctx, ref)
			}},
		},
		// 이름이 맞을 때만 지워서, VM 번호가 겹쳐 실패했을 때 그 번호의 다른 VM을 지우지 않는다.
		Cleanup: func(ctx context.Context) error { return s.px.Delete(ctx, ref, r.ID) },
	})
}

// cloneLine은 VM 만들기의 클론 줄 이름이다. 같은 노드·저장소의 클론은 한 줄로 선다.
func cloneLine(nodeName, storage string) string { return nodeName + "/" + storage }

// CloneQueue는 nodeName의 클론 줄들에서 차례를 기다리는 만들기 작업 수다. 지금 클론 중인 작업은 세지 않는다
// (명세 NodeStatus.clone_queue_length).
func (s *Service) CloneQueue(nodeName string) int { return s.jobs.Waiting(cloneLine(nodeName, "")) }

// check는 r을 명세 형식과 이 엔진의 설정(맡은 노드, 내부 대역)으로 검사하고 내부 IP를 준다.
// 틀린 칸은 모두 details.fields[]에 담는다. 값은 담지 않는다 (password_hash가 오류 본문에 나가지 않게).
func (s *Service) check(r CreateRequest) (netip.Addr, error) {
	// id가 없으면 다른 빠진 칸과 함께 INVALID_REQUEST로 답한다. 형식이 틀려야 id 오류다 (규약 5.3).
	if r.ID != "" && !resourceid.IsVM(r.ID) {
		return netip.Addr{}, job.Invalid("INVALID_RESOURCE_ID", job.Field{Field: "id", Reason: "invalid_format"})
	}
	var bad []job.Field
	add := func(field, reason string) { bad = append(bad, job.Field{Field: field, Reason: reason}) }
	if r.ID == "" {
		add("id", "required")
	}
	match := func(field, v string, re *regexp.Regexp) bool {
		switch {
		case v == "":
			add(field, "required")
		case !re.MatchString(v):
			add(field, "invalid_format")
		default:
			return true
		}
		return false
	}
	within := func(field string, v, lo, hi int) {
		if v < lo || v > hi {
			add(field, "out_of_range")
		}
	}

	if match("node", r.Node, node.NamePattern) && !slices.Contains(s.px.Nodes(), r.Node) {
		add("node", "unknown")
	}
	within("vmid", r.VMID, 100, 999999999)
	if match("image", r.Image, imagePattern) && len(r.Image) > 64 {
		add("image", "invalid_format")
	}
	within("vcpu", r.VCPU, 1, math.MaxInt)
	within("memory_mb", r.MemoryMB, 1, math.MaxInt)
	within("ssd_gb", r.SSDGB, 1, math.MaxInt)
	ip, err := netip.ParseAddr(r.InternalIP)
	switch {
	case r.InternalIP == "":
		add("internal_ip", "required")
	case err != nil || !ip.Is4():
		add("internal_ip", "invalid_format")
	case !s.internal.Contains(ip):
		// Server의 IP 대역과 이 엔진 설정이 어긋난 것을 만들기 전에 드러낸다 (명세 internal_ip).
		add("internal_ip", "out_of_range")
	}
	match("cloud_init.user", r.CloudInit.User, userPattern)
	// $6$만 받는다. 다른 모양은 Proxmox가 평문으로 보고 다시 해시해 로그인할 수 없게 된다 (명세 password_hash).
	match("cloud_init.password_hash", r.CloudInit.PasswordHash, hashPattern)
	match("cloud_init.hostname", r.CloudInit.Hostname, hostnamePattern)
	if bad != nil {
		return netip.Addr{}, job.Invalid("INVALID_REQUEST", bad...)
	}
	return ip, nil
}

// fingerprint는 같은 멱등 키에 같은 요청이 왔는지 가리는 값이다. 파싱한 값으로 만들어 JSON 칸 순서·모르는 칸은 보지 않는다.
func fingerprint(kind string, body any) string {
	b, _ := json.Marshal(body)
	return kind + " " + string(b)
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

// checkPathID는 경로의 vm_id를 검사한다 (규약 2.1).
func checkPathID(id string) error {
	if !resourceid.IsVM(id) {
		return job.Invalid("INVALID_RESOURCE_ID", job.Field{Field: "vm_id", Reason: "invalid_format"})
	}
	return nil
}

// Delete는 VM 지우기 작업을 받는다 (명세 deleteVm). key는 멱등 키다.
func (s *Service) Delete(ctx context.Context, key, id string) (job.Job, error) {
	if err := checkPathID(id); err != nil {
		return job.Job{}, err
	}
	var ref proxmox.Ref
	return s.jobs.Submit(ctx, key, fingerprint("vm.delete", id), job.Spec{
		Type:       "vm.delete",
		ResourceID: id,
		// 없으면 404, 닿지 않는 노드가 있으면 503으로 접수 전에 답한다 (규약 2.1).
		Precheck: func(ctx context.Context) error {
			v, err := s.px.Find(ctx, id)
			ref = v.Ref
			return err
		},
		// 작업 도중 VM이 이미 사라졌어도 Delete가 nil이라 성공으로 끝난다 (명세 deleteVm).
		Steps: []job.Step{{Stage: "running", Run: func(ctx context.Context) error { return s.px.Delete(ctx, ref, id) }}},
	})
}

// PowerRequest는 명세 VmPowerRequest다.
type PowerRequest struct {
	Action string `json:"action"`
}

// powerOp은 전원 작업이 Proxmox에 하는 동작 하나다.
type powerOp func(ctx context.Context, px proxmox.Client, ref proxmox.Ref) error

// powerPlans는 동작마다 켜진 VM과 꺼진 VM에서 차례로 할 일이다 (명세 powerVm의 표). 비어 있으면 이미 그 상태라 바로 성공이다.
// reboot는 Proxmox의 reboot 대신 종료 요청 뒤 켜기로 한다. Proxmox의 reboot는 끄기까지만 하고 다시 켜기는 따로 일어나서
// 켜기가 실패해도 그 오류를 받을 수 없다. 끄고 켜도 적용을 기다리던 설정 값은 똑같이 적용된다.
var powerPlans = map[string]struct{ running, stopped []powerOp }{
	"start":    {stopped: []powerOp{start}},
	"stop":     {running: []powerOp{stop}},
	"shutdown": {running: []powerOp{shutdown}},
	"reboot":   {running: []powerOp{shutdown, start}, stopped: []powerOp{start}},
}

// shutdownTimeout은 shutdown·reboot에서 운영체제가 꺼지기를 기다리는 최대 시간이다.
// shortcut: 실제 Proxmox에서 재기 전의 임시값이다. 계획서 ③의 실제 Proxmox 시험에서 잰 값으로 바꾼다 (규약 12장)
const shutdownTimeout = 3 * time.Minute

func start(ctx context.Context, px proxmox.Client, ref proxmox.Ref) error { return px.Start(ctx, ref) }

func stop(ctx context.Context, px proxmox.Client, ref proxmox.Ref) error { return px.Stop(ctx, ref) }

// shutdown은 운영체제가 shutdownTimeout 안에 꺼지지 않으면 UPSTREAM_TIMEOUT으로 끝난다. 강제로 끄지 않는다 (명세 powerVm).
func shutdown(ctx context.Context, px proxmox.Client, ref proxmox.Ref) error {
	wait, cancel := context.WithTimeout(ctx, shutdownTimeout)
	defer cancel()
	return px.Shutdown(wait, ref)
}

// Power는 전원 작업을 받는다 (명세 powerVm). key는 멱등 키다.
func (s *Service) Power(ctx context.Context, key, id string, r PowerRequest) (job.Job, error) {
	if err := checkPathID(id); err != nil {
		return job.Job{}, err
	}
	plan, ok := powerPlans[r.Action]
	if !ok {
		reason := "invalid_format"
		if r.Action == "" {
			reason = "required"
		}
		return job.Job{}, job.Invalid("INVALID_REQUEST", job.Field{Field: "action", Reason: reason})
	}
	return s.jobs.Submit(ctx, key, fingerprint("vm.power", struct{ ID, Action string }{id, r.Action}), job.Spec{
		Type:       "vm.power",
		ResourceID: id,
		Precheck: func(ctx context.Context) error {
			_, err := s.unlocked(ctx, id)
			return err
		},
		Steps: []job.Step{{Stage: "running", Run: func(ctx context.Context) error {
			// 접수와 실행 사이에 전원이 바뀌었을 수 있어서 지금 상태로 할 일을 고른다.
			v, err := s.px.Find(ctx, id)
			if err != nil {
				return err
			}
			ops := plan.stopped
			if v.Running {
				ops = plan.running
			}
			for _, op := range ops {
				if err := op(ctx, s.px, v.Ref); err != nil {
					return err
				}
			}
			return nil
		}}},
	})
}

// unlocked는 바꾸는 작업의 접수 전 검사다. VM이 없으면 RESOURCE_NOT_FOUND(닿지 않는 노드가 있으면 UPSTREAM_UNAVAILABLE),
// Proxmox가 VM에 잠금을 걸었으면 INVALID_STATE다 (명세 powerVm).
func (s *Service) unlocked(ctx context.Context, id string) (proxmox.VM, error) {
	v, err := s.px.Find(ctx, id)
	if err != nil {
		return v, err
	}
	if v.Lock != "" {
		return v, &job.Error{Code: "INVALID_STATE"}
	}
	return v, nil
}

// ResizeRequest는 명세 VmSpecRequest다. 바꾸지 않는 칸은 nil이고, 값은 바꾼 뒤의 크기다.
type ResizeRequest struct {
	VCPU     *int `json:"vcpu"`
	MemoryMB *int `json:"memory_mb"`
	SSDGB    *int `json:"ssd_gb"`
}

// Resize는 사양 바꾸기 작업을 받는다 (명세 resizeVm). key는 멱등 키다.
// 노드 자리·할당량은 Server가 판단한다. 받은 값을 넣고 노드는 옮기지 않는다.
func (s *Service) Resize(ctx context.Context, key, id string, r ResizeRequest) (job.Job, error) {
	if err := checkPathID(id); err != nil {
		return job.Job{}, err
	}
	if r.VCPU == nil && r.MemoryMB == nil && r.SSDGB == nil {
		return job.Job{}, &job.Error{Code: "INVALID_REQUEST"}
	}
	var bad []job.Field
	for _, f := range []struct {
		name string
		v    *int
	}{{"vcpu", r.VCPU}, {"memory_mb", r.MemoryMB}, {"ssd_gb", r.SSDGB}} {
		if f.v != nil && *f.v < 1 {
			bad = append(bad, job.Field{Field: f.name, Reason: "out_of_range"})
		}
	}
	if bad != nil {
		return job.Job{}, job.Invalid("INVALID_REQUEST", bad...)
	}
	return s.jobs.Submit(ctx, key, fingerprint("vm.resize", struct {
		ID string
		R  ResizeRequest
	}{id, r}), job.Spec{
		Type:       "vm.resize",
		ResourceID: id,
		Precheck: func(ctx context.Context) error {
			v, err := s.unlocked(ctx, id)
			if err == nil && r.SSDGB != nil && *r.SSDGB < v.DiskGB {
				return &job.Error{Code: "DISK_SHRINK_NOT_ALLOWED"}
			}
			return err
		},
		Steps: []job.Step{{Stage: "running", Run: func(ctx context.Context) error {
			v, err := s.px.Find(ctx, id)
			if err != nil {
				return err
			}
			// 실패해도 되돌리지 않는다. Server는 GET /vms/{vm_id}로 실제 사양을 읽는다 (명세 resizeVm).
			return s.setSpec(ctx, v, or(r.VCPU, v.VCPU), or(r.MemoryMB, v.MemoryMB), or(r.SSDGB, v.DiskGB))
		}}},
	})
}

// setSpec은 v를 vcpu·mem·disk로 맞춘다. 실패하기 쉬운 디스크를 먼저 늘려서, 디스크에서 실패하면 아무것도
// 바뀌지 않게 한다. 디스크는 줄이지 않는다.
func (s *Service) setSpec(ctx context.Context, v proxmox.VM, vcpu, mem, disk int) error {
	if disk > v.DiskGB {
		if err := s.px.ResizeDisk(ctx, v.Ref, disk); err != nil {
			return err
		}
	}
	if vcpu == v.VCPU && mem == v.MemoryMB {
		return nil
	}
	return s.px.SetCPUMemory(ctx, v.Ref, vcpu, mem)
}

// or는 p가 가리키는 값이고, p가 nil이면 d다.
func or(p *int, d int) int {
	if p == nil {
		return d
	}
	return *p
}

// Get은 캐시 없이 Proxmox에 바로 물어 VM id의 지금 상태를 준다.
func (s *Service) Get(ctx context.Context, id string) (State, error) {
	if err := checkPathID(id); err != nil {
		return State{}, err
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
