package proxmox

import "context"

// Ref는 Proxmox VM 하나의 자리다. 노드끼리 VM 번호가 겹칠 수 있어 노드와 함께 쓴다 (규약 2.1).
type Ref struct {
	Node string
	VMID int
}

// VM은 Proxmox가 보고하는 VM 하나의 지금 상태다.
type VM struct {
	Ref
	// Name은 Proxmox VM 이름이고, 자원 id(vm-…)와 같다 (규약 2.1).
	Name     string
	Running  bool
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
}

// Client는 Proxmox에 하는 동작이다. 오류는 규약 5.3의 code를 담은 *job.Error다.
type Client interface {
	// Find는 이름이 name인 VM을 맡은 노드에서 찾는다. 모든 노드가 답했는데 없을 때만
	// RESOURCE_NOT_FOUND이고, 닿지 않는 노드가 있으면 UPSTREAM_UNAVAILABLE이다 (규약 2.1).
	Find(ctx context.Context, name string) (VM, error)
}
