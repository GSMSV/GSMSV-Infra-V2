package proxmox

import (
	"context"
	"sync"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
)

// Fake는 Proxmox 없이 메모리에서 도는 Client다 (가짜 모드, 규약 9장).
type Fake struct {
	mu    sync.Mutex
	nodes map[string]*fakeNode
}

type fakeNode struct {
	down bool
	vms  map[int]*VM // VM 번호 → VM
}

// NewFake는 nodes를 맡은 빈 가짜 Proxmox를 만든다.
func NewFake(nodes ...string) *Fake {
	f := &Fake{nodes: map[string]*fakeNode{}}
	for _, n := range nodes {
		f.nodes[n] = &fakeNode{vms: map[int]*VM{}}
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
