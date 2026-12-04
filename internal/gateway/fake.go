package gateway

import (
	"context"
	"slices"
	"sync"
)

// Fake는 게이트웨이 없이 메모리에서 도는 Client다 (가짜 모드, 규약 9장). 규칙을 기억만 하고 패킷은 넘기지 않는다.
// 동작에 지연이 없다. 포트 맞추기는 동기 응답 안에서 끝나야 해서 규칙 하나마다 지연이 걸리면 8초를 넘을 수 있다 (규약 6장).
type Fake struct {
	mu    sync.Mutex
	rules []PortRule
}

// NewFake는 규칙이 없는 가짜 게이트웨이를 만든다.
func NewFake() *Fake { return &Fake{} }

func (f *Fake) Ports(context.Context) ([]PortRule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.rules), nil
}

func (f *Fake) AddPort(_ context.Context, r PortRule) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = append(f.rules, r)
	return nil
}

func (f *Fake) DeletePort(_ context.Context, r PortRule) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules = slices.DeleteFunc(f.rules, func(x PortRule) bool { return x == r })
	return nil
}
