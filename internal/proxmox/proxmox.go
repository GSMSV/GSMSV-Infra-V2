package proxmox

import (
	"context"
	"net/netip"
)

// Ref는 Proxmox VM 하나의 자리다. 노드끼리 VM 번호가 겹칠 수 있어 노드와 함께 쓴다 (규약 2.1).
type Ref struct {
	Node string
	VMID int
}

// VM은 Proxmox가 보고하는 VM 하나의 지금 상태다.
type VM struct {
	Ref
	// Name은 Proxmox VM 이름이고, 자원 id(vm-…)와 같다 (규약 2.1).
	Name    string
	Running bool
	// VCPU·MemoryMB는 마지막으로 설정한 값이다. 켜진 VM에서 바꿔 적용을 기다리는 값이면 그 값이다
	// (명세 VmState. Proxmox 설정 조회도 기본으로 적용 대기 값을 준다).
	VCPU     int
	MemoryMB int
	// DiskGB는 루트 디스크 크기(GiB)다.
	DiskGB int
	// Lock은 Proxmox가 이 VM 설정에 건 잠금(예 clone)이다. 없으면 빈 문자열이다.
	Lock string
	// Provisioned는 만들기를 끝까지 마쳤다는 표시가 VM에 있는지다.
	Provisioned bool
	// Pending은 다시 켜야 적용되는 설정 값(바꾼 vCPU·메모리)이 Proxmox에 남아 있는지다.
	Pending bool
	// Snapshots는 이 VM에 있는 스냅샷 이름이다. Proxmox에서 직접 만든 것도 들어 있다.
	Snapshots []string
	// Template은 클론의 원본이 되는 템플릿인지다.
	Template bool
}

// NodeStatus는 노드 하나의 물리 총량과 Proxmox가 모아 둔 실사용량이다.
type NodeStatus struct {
	// CPUCores는 물리 코어 수, CPUThreads는 논리 스레드 수다.
	CPUCores   int
	CPUThreads int
	MemoryMB   int
	// SSDGB는 VM 디스크를 두는 저장소 풀의 크기(GiB)다.
	SSDGB int
	// CPUPercent는 노드 전체 CPU 사용률(0~100)이다.
	CPUPercent   float64
	MemoryUsedMB int
	UptimeSec    int
}

// Config는 Configure가 VM에 넣는 값이다.
type Config struct {
	VCPU     int
	MemoryMB int
	// IP는 내부 IP와 내부 대역의 접두 길이다. 게이트웨이·DNS는 운영 정보라 클라이언트 설정에서 가져온다.
	IP       netip.Prefix
	User     string
	Hostname string
	// PasswordHash는 해시여도 비밀값이다. 로그·오류에 넣지 않는다.
	PasswordHash string
}

// FirewallRule은 VM 방화벽 규칙 하나다. 값은 명세 FirewallRule의 값 그대로다 (action은 accept·drop·reject,
// direction은 in·out, protocol은 tcp·udp·icmp). 가상화 서버의 값으로 바꾸는 일은 실제 클라이언트가 한다.
// direction이 out이면 Source는 가상화 서버 규칙의 dest가 된다.
type FirewallRule struct {
	// ID는 fwrule-… 자원 id다.
	ID        string
	Action    string
	Direction string
	Protocol  string
	// DPort는 단일 포트나 `시작:끝` 범위다. 비어 있으면 모든 포트이고, icmp는 늘 비어 있다.
	DPort string
	// Source는 상대편 IP 또는 CIDR이다. 비어 있으면 모든 주소다.
	Source string
}

// Firewall은 VM 방화벽의 지금 상태다.
type Firewall struct {
	Enabled bool
	// Rules는 Infra가 넣은 규칙(fwrule- id가 있는 것)이고, 앞에 있는 것부터 검사한다.
	// 사람이 Proxmox에서 직접 넣은 규칙은 넣지 않고 건드리지도 않는다.
	Rules []FirewallRule
}

// Client는 Proxmox에 하는 동작이다. 오류는 규약 5.3의 code를 담은 *job.Error다.
type Client interface {
	// Nodes는 이 엔진이 맡은 노드 이름이다.
	Nodes() []string
	// Storage는 node에서 image 템플릿을 복제할 때 쓰는 저장소다. 같은 노드·저장소의 클론은 한 줄로 선다.
	Storage(node, image string) string
	// Find는 이름이 name인 VM을 맡은 노드에서 찾는다. 모든 노드가 답했는데 없을 때만
	// RESOURCE_NOT_FOUND이고, 닿지 않는 노드가 있으면 UPSTREAM_UNAVAILABLE이다 (규약 2.1).
	Find(ctx context.Context, name string) (VM, error)
	// NodeStatus는 node의 총량과 실사용량이다. 닿지 않으면 UPSTREAM_UNAVAILABLE이다.
	NodeStatus(ctx context.Context, node string) (NodeStatus, error)
	// VMs는 node에 실제로 있는 VM 전부다. 관리 밖 VM과 템플릿도 넣는다. 닿지 않으면 UPSTREAM_UNAVAILABLE이다.
	// 목록 한 번으로 답해도 되도록 Pending·Provisioned·Snapshots는 채우지 않아도 되고, VCPU·MemoryMB는 적용을 기다리는 값이
	// 아니라 지금 적용된 값이어도 된다. VM 하나의 모든 칸은 Find가 준다.
	VMs(ctx context.Context, node string) ([]VM, error)
	// Clone은 ref의 노드에 있는 image 템플릿을 ref 자리로 복제하고 name을 붙인다.
	// VMID_TAKEN, TEMPLATE_NOT_FOUND, NODE_CAPACITY로 실패할 수 있다.
	Clone(ctx context.Context, ref Ref, image, name string) error
	// Configure는 c를 넣고, 방화벽 규칙이 걸리도록 네트워크 장치의 방화벽 사용 표시를 켠다.
	Configure(ctx context.Context, ref Ref, c Config) error
	// ResizeDisk는 루트 디스크를 gb(GiB)로 늘린다. 켜진 VM에서도 바로 늘어난다. 지금보다 작으면 DISK_SHRINK_NOT_ALLOWED,
	// 저장소 자리가 모자라면 NODE_CAPACITY다.
	ResizeDisk(ctx context.Context, ref Ref, gb int) error
	// SetCPUMemory는 vCPU·메모리 설정을 바꾼다. 핫플러그를 쓰지 않아서 켜진 VM이면 적용 대기(VM.Pending)가 되고
	// 다시 켤 때 적용된다. 꺼진 VM은 바로 들어간다.
	SetCPUMemory(ctx context.Context, ref Ref, vcpu, memoryMB int) error
	// Start는 VM을 켠다. 적용을 기다리던 설정 값이 이때 적용된다. 노드 자원이 모자라면 NODE_CAPACITY다.
	Start(ctx context.Context, ref Ref) error
	// Stop은 VM을 바로 끈다 (전원 플러그를 뽑는 것과 같다). 적용을 기다리던 설정 값은 끌 때 적용된다.
	Stop(ctx context.Context, ref Ref) error
	// Shutdown은 운영체제에 종료를 요청하고 꺼질 때까지 기다린다. 게스트 에이전트가 없으면 ACPI로 요청한다.
	// 기다리는 시간은 ctx로 정하고, 그 안에 꺼지지 않아도 강제로 끄지 않는다.
	Shutdown(ctx context.Context, ref Ref) error
	// WaitGuestInit은 VM 안의 첫 부팅 설정(cloud-init)이 끝날 때까지 게스트 에이전트로 기다린다.
	// 오류로 끝났으면 GUEST_INIT_FAILED다. 기다리는 시간은 ctx로 정한다.
	WaitGuestInit(ctx context.Context, ref Ref) error
	// MarkProvisioned는 만들기를 끝까지 마쳤다는 표시를 VM에 남긴다 (VM.Provisioned).
	MarkProvisioned(ctx context.Context, ref Ref) error
	// Delete는 ref 자리의 VM 이름이 name일 때만 끄고, 디스크·스냅샷·cloud-init 데이터와 함께 지운다.
	// 자리가 비었거나 다른 VM이면 아무것도 하지 않고 nil이다. 여러 번 불러도 같다.
	Delete(ctx context.Context, ref Ref, name string) error
	// CreateSnapshot은 ref VM 디스크의 스냅샷을 name으로 만든다. 메모리 상태는 담지 않는다.
	// 게스트 에이전트가 있으면 VM 안의 파일시스템을 잠깐 멈춘 뒤 찍는다. 같은 이름이 있으면 ALREADY_EXISTS다.
	CreateSnapshot(ctx context.Context, ref Ref, name string) error
	// DeleteSnapshot은 ref VM의 name 스냅샷을 지운다. VM이나 스냅샷이 없으면 아무것도 하지 않고 nil이다.
	DeleteSnapshot(ctx context.Context, ref Ref, name string) error
	// RollbackSnapshot은 ref VM을 name 스냅샷을 찍은 때로 되돌린다. 디스크 내용과 함께 그때의 vCPU·메모리·디스크 크기 설정도
	// 되돌리고, 켜져 있었으면 끈다 (메모리 상태가 없는 스냅샷). 스냅샷이 없으면 RESOURCE_NOT_FOUND다.
	RollbackSnapshot(ctx context.Context, ref Ref, name string) error
	// Firewall은 ref VM 방화벽의 지금 상태다.
	Firewall(ctx context.Context, ref Ref) (Firewall, error)
	// SetFirewallEnabled는 VM 방화벽을 켜거나 끄고, 기본 정책을 들어오는 쪽·나가는 쪽 모두 ACCEPT로 둔다.
	// 가상화 서버의 기본값은 들어오는 쪽이 DROP이라 규칙 하나만 넣어도 포트포워딩으로 들어오는 연결이 끊긴다 (명세 syncVmFirewall).
	SetFirewallEnabled(ctx context.Context, ref Ref, enabled bool) error
	// AddFirewallRule은 r을 Firewall.Rules의 pos번째(0부터) 자리에 넣는다. pos가 규칙 수 이상이면 맨 끝이다.
	AddFirewallRule(ctx context.Context, ref Ref, pos int, r FirewallRule) error
	// DeleteFirewallRule은 id인 규칙을 지운다. 없으면 아무것도 하지 않는다.
	DeleteFirewallRule(ctx context.Context, ref Ref, id string) error
}
