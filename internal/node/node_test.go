package node_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/node"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// hungB는 node-b가 ctx가 끝날 때까지 답하지 않는 Proxmox다. 다른 노드는 실제 HTTP 클라이언트처럼 ctx가 이미 끝났으면 실패한다.
type hungB struct {
	*proxmox.Fake
	asked atomic.Int64 // node-b를 물은 횟수
}

func (p *hungB) NodeStatus(ctx context.Context, name string) (proxmox.NodeStatus, error) {
	if name == "node-b" {
		p.asked.Add(1)
		<-ctx.Done()
		return proxmox.NodeStatus{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return proxmox.NodeStatus{}, err
	}
	return p.Fake.NodeStatus(ctx, name)
}

// TestListConcurrentWithHungNode는 답하지 않는 노드가 있을 때 조회가 겹쳐도, 시간 안에 답한 노드는 online이고
// 답하지 않는 노드는 한 번만 묻는지 본다 (명세 listNodes, 경계 7.4).
// 잠금을 기다리는 동안 시간을 다 쓰는 회귀는 synctest에서 멈춘 채 끝나지 않아서 실제 시계로 짧게 돈다.
func TestListConcurrentWithHungNode(t *testing.T) {
	px := &hungB{Fake: proxmox.NewFake(0, "node-a", "node-b")}
	s := node.New(px, func(string) int { return 0 }, time.Now)
	const timeout = 300 * time.Millisecond

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			if got := s.List(ctx, true); !got[0].Online || got[1].Online {
				t.Errorf("node-a online %v, node-b online %v; want node-a online and node-b offline", got[0].Online, got[1].Online)
			}
		})
	}
	wg.Wait()
	if n := px.asked.Load(); n != 1 {
		t.Errorf("node-b asked %d times, want 1 shared by every request", n)
	}
	// 캐시에도 닿는 노드는 online으로 남는다.
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	if got := s.List(ctx, false); !got[0].Online {
		t.Errorf("cached node-a offline, want online")
	}
}

// TestListJoinerKeepsItsOwnTime는 다른 요청이 시작한 관측을 함께 기다려도 자기 시간이 끝나면 답하는지 본다.
func TestListJoinerKeepsItsOwnTime(t *testing.T) {
	px := &hungB{Fake: proxmox.NewFake(0, "node-a", "node-b")}
	s := node.New(px, func(string) int { return 0 }, time.Now)
	long, cancelLong := context.WithTimeout(t.Context(), time.Second)
	defer cancelLong()
	go s.List(long, true)
	for px.asked.Load() == 0 {
		time.Sleep(time.Millisecond)
	}

	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	got := s.List(short, true)
	if took := time.Since(start); took > 500*time.Millisecond || got[1].Online {
		t.Errorf("took %v with node-b online %v, want offline within its own 50ms", took, got[1].Online)
	}
}

// TestListWithoutDeadline는 시간 한도 없이 온 요청도 노드 하나를 묻는 데는 한도가 있어서, 답하지 않는 노드의 관측이
// 끝나고 다음 요청이 새로 묻는지 본다. 끝나지 않는 관측이 남으면 그 노드를 묻는 요청이 모두 거기에 묶인다.
func TestListWithoutDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := &hungB{Fake: proxmox.NewFake(0, "node-a", "node-b")}
		s := node.New(px, func(string) int { return 0 }, time.Now)
		if got := s.List(context.Background(), true); !got[0].Online || got[1].Online {
			t.Fatalf("node-a online %v, node-b online %v; want node-a online and node-b offline", got[0].Online, got[1].Online)
		}
		s.List(context.Background(), true)
		if n := px.asked.Load(); n != 2 {
			t.Errorf("node-b asked %d times, want 2 (a new observation after the first one ended)", n)
		}
	})
}
