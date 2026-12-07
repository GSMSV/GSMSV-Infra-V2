package proxmox_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// reader는 실제 클라이언트가 지금 갖춘 읽기 동작이다. 동작을 더할 때마다 넓혀서 proxmox.Client가 된다.
type reader interface {
	Nodes() []string
	NodeStatus(ctx context.Context, node string) (proxmox.NodeStatus, error)
	VMs(ctx context.Context, node string) ([]proxmox.VM, error)
	Find(ctx context.Context, name string) (proxmox.VM, error)
}

// TestReads는 가짜와 실제에 같은 읽기 시험을 돌린다. 실제 쪽은 Proxmox 환경 변수가 있을 때만 돈다 (README 실제 Proxmox 시험).
// 시험 풀을 바꾸지 않는다.
func TestReads(t *testing.T) {
	t.Run("fake", func(t *testing.T) {
		f := proxmox.NewFake(0, "node-a", "node-b")
		f.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 101}, Name: "vm-01jdx8m3k6r7p2q9w4t5y8z0ab", VCPU: 2, MemoryMB: 2048, DiskGB: 20})
		testReads(t, f)
	})
	t.Run("real", func(t *testing.T) {
		if os.Getenv("GSMSV_INFRA_PROXMOX_NODES") == "" {
			t.Skip("GSMSV_INFRA_PROXMOX_NODES is not set")
		}
		c, err := proxmox.FromEnv()
		if err != nil {
			t.Fatal(err)
		}
		testReads(t, c)
	})
}

func testReads(t *testing.T, c reader) {
	ctx := t.Context()
	nodes := c.Nodes()
	if len(nodes) == 0 {
		t.Fatal("Nodes() is empty")
	}
	found := false
	for _, node := range nodes {
		st, err := c.NodeStatus(ctx, node)
		if err != nil {
			t.Fatalf("NodeStatus(%s): %v", node, err)
		}
		if st.CPUCores < 1 || st.CPUThreads < st.CPUCores || st.MemoryMB < 1 || st.MemoryUsedMB > st.MemoryMB ||
			st.SSDGB < 1 || st.CPUPercent < 0 || st.CPUPercent > 100 || st.UptimeSec < 1 {
			t.Errorf("NodeStatus(%s) = %+v, want physical totals and usage within them", node, st)
		}
		vms, err := c.VMs(ctx, node)
		if err != nil {
			t.Fatalf("VMs(%s): %v", node, err)
		}
		for _, v := range vms {
			if v.Node != node || v.VMID < 1 {
				t.Errorf("VMs(%s) has %+v", node, v.Ref)
			}
			if found || v.Template || !strings.HasPrefix(v.Name, "vm-") {
				continue
			}
			found = true
			got, err := c.Find(ctx, v.Name)
			if err != nil || got.Ref != v.Ref || got.Name != v.Name || got.Running != v.Running || got.DiskGB != v.DiskGB || got.Lock != v.Lock {
				t.Errorf("Find(%s) = %+v, %v; want the VM VMs listed: %+v", v.Name, got, err, v)
			}
		}
	}
	if !found {
		t.Log("no vm- VM in the pool; Find of an existing VM not checked")
	}
	if _, err := c.Find(ctx, "vm-0000000000000000000000000z"); code(err) != "RESOURCE_NOT_FOUND" {
		t.Errorf("Find(missing) code %s (%v), want RESOURCE_NOT_FOUND", code(err), err)
	}
	if _, err := c.NodeStatus(ctx, "no-such-node"); code(err) != "RESOURCE_NOT_FOUND" {
		t.Errorf("NodeStatus(unmanaged) code %s (%v), want RESOURCE_NOT_FOUND", code(err), err)
	}
}
