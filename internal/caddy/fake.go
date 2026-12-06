package caddy

import (
	"context"
	"slices"
	"sync"
)

// Fake는 Caddy 없이 메모리에서 도는 Client다 (가짜 모드, 규약 9장). 라우트를 기억만 하고 요청은 넘기지 않는다.
type Fake struct {
	mu     sync.Mutex
	routes []Route
}

// NewFake는 사용자 라우트가 없는 가짜 Caddy를 만든다.
func NewFake() *Fake { return &Fake{} }

func (f *Fake) SetRoutes(_ context.Context, routes []Route) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routes = slices.Clone(routes)
	return nil
}

// Routes는 지금 사용자 라우트다.
func (f *Fake) Routes() []Route {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.routes)
}
