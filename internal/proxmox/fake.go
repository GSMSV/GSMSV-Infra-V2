package proxmox

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
)

const (
	fakeStorage = "local"
	// fakeTemplateGB는 가짜 템플릿의 디스크 크기다. 웹 API 예시 운영체제의 최소 SSD(4GiB)와 같아서
	// 최소 사양 요청이 DISK_SHRINK_NOT_ALLOWED로 실패하지 않는다.
	fakeTemplateGB = 4
)

// fakeFails는 가짜 동작이 X-Fake-Fail로 흉내 내는 code와 그 code로 실패하는 동작들이다.
// 명령형 요청이 작업 오류로만 알리는 code들이다 (명세 createVm·powerVm·resizeVm).
var fakeFails = map[string][]string{
	"VMID_TAKEN":              {"clone"},
	"NODE_CAPACITY":           {"clone", "start", "resize"},
	"TEMPLATE_NOT_FOUND":      {"clone"},
	"DISK_SHRINK_NOT_ALLOWED": {"resize"},
	"GUEST_INIT_FAILED":       {"guest_init"},
}

type fakeFailKey struct{}

// WithFakeFail은 ctx로 부르는 가짜 동작이 code로 실패하게 한다 (규약 9장 X-Fake-Fail).
// 가짜 동작이 흉내 내지 않는 code면 false다.
func WithFakeFail(ctx context.Context, code string) (context.Context, bool) {
	if _, ok := fakeFails[code]; !ok {
		return ctx, false
	}
	return context.WithValue(ctx, fakeFailKey{}, code), true
}

// Fake는 Proxmox 없이 메모리에서 도는 Client다 (가짜 모드, 규약 9장). 모든 노드에 모든 이미지의 템플릿이 있다.
type Fake struct {
	delay    time.Duration
	mu       sync.Mutex
	nodes    map[string]*fakeNode
	storages map[[2]string]string // {노드, 이미지} → 저장소. 없으면 fakeStorage다
}

type fakeNode struct {
	down  bool
	vms   map[int]*VM           // VM 번호 → VM
	fw    map[int]*Firewall     // VM 번호 → 방화벽. 없으면 꺼져 있고 규칙이 없다
	snaps map[int]map[string]VM // VM 번호 → 스냅샷 이름 → 찍은 때의 VM
}

// NewFake는 nodes를 맡은 빈 가짜 Proxmox를 만든다. 바꾸는 동작은 하나에 delay씩 걸린다.
func NewFake(delay time.Duration, nodes ...string) *Fake {
	f := &Fake{delay: delay, nodes: map[string]*fakeNode{}, storages: map[[2]string]string{}}
	for _, n := range nodes {
		f.nodes[n] = &fakeNode{vms: map[int]*VM{}, fw: map[int]*Firewall{}, snaps: map[int]map[string]VM{}}
	}
	return f
}

// Put은 v를 그 노드에 둔다. 테스트가 이미 있는 VM을 만들 때 쓴다.
func (f *Fake) Put(v VM) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes[v.Node].vms[v.VMID] = &v
}

// SetDown은 노드를 닿지 않게(down) 하거나 다시 닿게 한다.
func (f *Fake) SetDown(node string, down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nodes[node].down = down
}

// SetStorage는 node에서 image 템플릿이 있는 저장소를 정한다.
func (f *Fake) SetStorage(node, image, storage string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.storages[[2]string{node, image}] = storage
}

func (f *Fake) Nodes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.nodes))
}

func (f *Fake) Storage(node, image string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.storages[[2]string{node, image}]; ok {
		return s
	}
	return fakeStorage
}

func (f *Fake) Find(_ context.Context, name string) (VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	unreachable := false
	for _, n := range f.nodes {
		if n.down {
			unreachable = true
			continue
		}
		for _, v := range n.vms {
			if v.Name == name {
				return *v, nil
			}
		}
	}
	if unreachable {
		return VM{}, &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
	}
	return VM{}, &job.Error{Code: "RESOURCE_NOT_FOUND"}
}

// fakeNodeStatus는 가짜 노드 하나의 총량·실사용량이다. 값은 명세 listNodes 예시와 같다.
var fakeNodeStatus = NodeStatus{
	CPUCores: 16, CPUThreads: 32, MemoryMB: 131072, SSDGB: 1800,
	CPUPercent: 23.5, MemoryUsedMB: 61440, UptimeSec: 1209600,
}

func (f *Fake) NodeStatus(_ context.Context, node string) (NodeStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.reachable(node); err != nil {
		return NodeStatus{}, err
	}
	return fakeNodeStatus, nil
}

func (f *Fake) VMs(_ context.Context, node string) ([]VM, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.reachable(node)
	if err != nil {
		return nil, err
	}
	vms := make([]VM, 0, len(n.vms))
	for _, id := range slices.Sorted(maps.Keys(n.vms)) {
		vms = append(vms, *n.vms[id])
	}
	return vms, nil
}

// reachable은 맡은 노드 중 닿는 node를 준다. f.mu를 쥐고 부른다.
func (f *Fake) reachable(node string) (*fakeNode, error) {
	n, ok := f.nodes[node]
	switch {
	case !ok:
		return nil, &job.Error{Code: "RESOURCE_NOT_FOUND"}
	case n.down:
		return nil, &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
	}
	return n, nil
}

// op은 바꾸는 가짜 동작 하나다. delay만큼 걸린 뒤, X-Fake-Fail code가 이 동작의 것이면 그 code로
// 실패하고, 아니면 노드에 apply를 한다.
func (f *Fake) op(ctx context.Context, name string, node string, apply func(n *fakeNode) error) error {
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return ctx.Err()
	}
	if code, _ := ctx.Value(fakeFailKey{}).(string); slices.Contains(fakeFails[code], name) {
		return &job.Error{Code: code}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.nodes[node]
	if n.down {
		return &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
	}
	return apply(n)
}

// change는 ref 자리의 VM을 바꾸는 가짜 동작이다. 자리가 비었으면 RESOURCE_NOT_FOUND다.
func (f *Fake) change(ctx context.Context, name string, ref Ref, apply func(v *VM) error) error {
	return f.op(ctx, name, ref.Node, func(n *fakeNode) error {
		v, ok := n.vms[ref.VMID]
		if !ok {
			return &job.Error{Code: "RESOURCE_NOT_FOUND"}
		}
		return apply(v)
	})
}

func (f *Fake) Clone(ctx context.Context, ref Ref, _ string, name string) error {
	return f.op(ctx, "clone", ref.Node, func(n *fakeNode) error {
		if _, taken := n.vms[ref.VMID]; taken {
			return &job.Error{Code: "VMID_TAKEN", Details: map[string]any{"vmid": ref.VMID}}
		}
		n.vms[ref.VMID] = &VM{Ref: ref, Name: name, VCPU: 1, MemoryMB: 512, DiskGB: fakeTemplateGB}
		return nil
	})
}

func (f *Fake) Configure(ctx context.Context, ref Ref, c Config) error {
	return f.change(ctx, "configure", ref, func(v *VM) error {
		v.VCPU, v.MemoryMB = c.VCPU, c.MemoryMB
		return nil
	})
}

func (f *Fake) ResizeDisk(ctx context.Context, ref Ref, gb int) error {
	return f.change(ctx, "resize", ref, func(v *VM) error {
		if gb < v.DiskGB {
			return &job.Error{Code: "DISK_SHRINK_NOT_ALLOWED"}
		}
		v.DiskGB = gb
		return nil
	})
}

func (f *Fake) SetCPUMemory(ctx context.Context, ref Ref, vcpu, memoryMB int) error {
	return f.change(ctx, "set_cpu_memory", ref, func(v *VM) error {
		v.VCPU, v.MemoryMB = vcpu, memoryMB
		v.Pending = v.Pending || v.Running
		return nil
	})
}

// Start·Stop·Shutdown은 적용을 기다리던 설정 값을 적용한다 (Proxmox는 켤 때와 API로 끌 때 적용한다).
// 가짜 운영체제는 종료 요청에 늘 바로 따른다.

func (f *Fake) Start(ctx context.Context, ref Ref) error {
	return f.change(ctx, "start", ref, func(v *VM) error {
		v.Running, v.Pending = true, false
		return nil
	})
}

func (f *Fake) Stop(ctx context.Context, ref Ref) error {
	return f.change(ctx, "stop", ref, func(v *VM) error {
		v.Running, v.Pending = false, false
		return nil
	})
}

func (f *Fake) Shutdown(ctx context.Context, ref Ref) error {
	return f.change(ctx, "shutdown", ref, func(v *VM) error {
		v.Running, v.Pending = false, false
		return nil
	})
}

func (f *Fake) WaitGuestInit(ctx context.Context, ref Ref) error {
	return f.change(ctx, "guest_init", ref, func(*VM) error { return nil })
}

func (f *Fake) MarkProvisioned(ctx context.Context, ref Ref) error {
	return f.change(ctx, "mark", ref, func(v *VM) error {
		v.Provisioned = true
		return nil
	})
}

func (f *Fake) Delete(ctx context.Context, ref Ref, name string) error {
	return f.op(ctx, "delete", ref.Node, func(n *fakeNode) error {
		if v, ok := n.vms[ref.VMID]; ok && v.Name == name {
			delete(n.vms, ref.VMID)
			delete(n.fw, ref.VMID)
			delete(n.snaps, ref.VMID)
		}
		return nil
	})
}

// 스냅샷 동작은 v.Snapshots를 제자리에서 바꾸지 않고 새 슬라이스로 바꿔 끼운다. Find·VMs가 준 사본이 같은 배열을 본다.

// CreateSnapshot은 지금 VM을 그대로 적어 둔다. 가짜 디스크에는 내용이 없어서 되돌릴 때 쓰는 것은 사양뿐이다.
func (f *Fake) CreateSnapshot(ctx context.Context, ref Ref, name string) error {
	return f.op(ctx, "snapshot", ref.Node, func(n *fakeNode) error {
		v, ok := n.vms[ref.VMID]
		switch {
		case !ok:
			return &job.Error{Code: "RESOURCE_NOT_FOUND"}
		case slices.Contains(v.Snapshots, name):
			return &job.Error{Code: "ALREADY_EXISTS"}
		}
		if n.snaps[ref.VMID] == nil {
			n.snaps[ref.VMID] = map[string]VM{}
		}
		n.snaps[ref.VMID][name] = *v
		v.Snapshots = append(slices.Clip(v.Snapshots), name)
		return nil
	})
}

func (f *Fake) DeleteSnapshot(ctx context.Context, ref Ref, name string) error {
	return f.op(ctx, "delete_snapshot", ref.Node, func(n *fakeNode) error {
		if v, ok := n.vms[ref.VMID]; ok {
			v.Snapshots = slices.DeleteFunc(slices.Clone(v.Snapshots), func(s string) bool { return s == name })
		}
		delete(n.snaps[ref.VMID], name)
		return nil
	})
}

func (f *Fake) RollbackSnapshot(ctx context.Context, ref Ref, name string) error {
	return f.op(ctx, "rollback", ref.Node, func(n *fakeNode) error {
		v, ok := n.vms[ref.VMID]
		snap, taken := n.snaps[ref.VMID][name]
		if !ok || !taken {
			return &job.Error{Code: "RESOURCE_NOT_FOUND"}
		}
		v.VCPU, v.MemoryMB, v.DiskGB = snap.VCPU, snap.MemoryMB, snap.DiskGB
		v.Running, v.Pending = false, false
		return nil
	})
}

// edit은 ref 자리의 VM에 apply를 한다. 지연도 X-Fake-Fail도 없다. 방화벽 고치기는 동기 응답 안에서 끝나야 해서
// 규칙 하나마다 delay가 걸리면 8초를 넘는다 (규약 6장).
func (f *Fake) edit(ref Ref, apply func(fw *Firewall)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.reachable(ref.Node)
	if err != nil {
		return err
	}
	if _, ok := n.vms[ref.VMID]; !ok {
		return &job.Error{Code: "RESOURCE_NOT_FOUND"}
	}
	fw, ok := n.fw[ref.VMID]
	if !ok {
		fw = &Firewall{}
		n.fw[ref.VMID] = fw
	}
	apply(fw)
	return nil
}

func (f *Fake) Firewall(_ context.Context, ref Ref) (fw Firewall, err error) {
	err = f.edit(ref, func(cur *Firewall) { fw = Firewall{Enabled: cur.Enabled, Rules: slices.Clone(cur.Rules)} })
	return fw, err
}

func (f *Fake) SetFirewallEnabled(_ context.Context, ref Ref, enabled bool) error {
	return f.edit(ref, func(fw *Firewall) { fw.Enabled = enabled })
}

func (f *Fake) AddFirewallRule(_ context.Context, ref Ref, pos int, r FirewallRule) error {
	return f.edit(ref, func(fw *Firewall) { fw.Rules = slices.Insert(fw.Rules, min(pos, len(fw.Rules)), r) })
}

func (f *Fake) DeleteFirewallRule(_ context.Context, ref Ref, id string) error {
	return f.edit(ref, func(fw *Firewall) {
		fw.Rules = slices.DeleteFunc(fw.Rules, func(r FirewallRule) bool { return r.ID == id })
	})
}
