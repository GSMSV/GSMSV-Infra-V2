package caddy

import (
	"context"
	"net/netip"
)

// Route는 사용자 HTTPS 라우트 하나다. Host로 들어온 요청을 Upstream으로 넘긴다.
type Route struct {
	// ID는 domain-… 자원 id다. Caddy 라우트의 식별값으로 적는다 (규약 2.1, 자원 이름 규칙 9장).
	ID       string
	Host     string
	Upstream netip.AddrPort
}

// Client는 Caddy에 하는 동작이다. 오류는 규약 5.3의 code를 담은 *job.Error다.
type Client interface {
	// SetRoutes는 사용자 라우트 전체를 routes로 한 번에 바꾼다. routes의 순서대로 캐치올 라우트보다 앞에 둔다.
	// 실패하면 이전 설정이 그대로 남아야 한다 (명세 syncHttpsRoutes).
	// routes가 지금 설정과 같으면 Caddy를 다시 불러오지 않아야 한다. 다시 불러오면 프록시 중인 WebSocket이 끊기는데,
	// Server는 같은 목록을 주기적으로 다시 보낸다 (규약 7장).
	// shortcut: 지금은 클라이언트가 지킬 일로 둔다. Caddy의 POST /load는 같은 설정이면 다시 불러오지 않는다. 그 길을 쓰지 않으면 서비스에서 지금 라우트와 비교한다
	SetRoutes(ctx context.Context, routes []Route) error
}
