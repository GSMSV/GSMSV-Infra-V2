package gateway

import (
	"context"
	"net/netip"
)

// PortRule은 포트포워딩 규칙 하나다. 같은 값이면 같은 규칙이라서 ==로 비교한다.
type PortRule struct {
	// ID는 port-… 자원 id이고, VM은 규칙이 가리키는 vm-… 자원 id다. 게이트웨이 규칙 주석에 적는다 (규약 2.1).
	ID string
	VM string
	// External은 공인 주소에서 받는 포트, Internal은 VM에서 받는 포트다.
	External int
	Internal int
	// Protocol은 tcp·udp다.
	Protocol   string
	InternalIP netip.Addr
	// AllowedSource는 허용할 출발 대역이다. 단일 IP는 /32(/128)이고, 0값이면 모두 허용한다.
	AllowedSource netip.Prefix
}

// Client는 게이트웨이에 하는 동작이다. 오류는 규약 5.3의 code를 담은 *job.Error다.
type Client interface {
	// Ports는 Infra가 넣은 포트포워딩 규칙 전부다 (모든 VM). 사람이 게이트웨이에서 직접 넣은 규칙은 넣지 않는다.
	// 값은 AddPort로 넣은 값과 ==로 같아야 한다. 다르면 맞출 때마다 규칙을 지우고 다시 넣어 연결이 끊긴다.
	Ports(ctx context.Context) ([]PortRule, error)
	// AddPort는 r을 넣는다.
	AddPort(ctx context.Context, r PortRule) error
	// DeletePort는 r과 값이 같은 규칙을 지운다. 없으면 아무것도 하지 않는다.
	DeletePort(ctx context.Context, r PortRule) error
}
