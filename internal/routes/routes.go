package routes

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/caddy"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/resourceid"
)

// hostPattern은 소문자 도메인 이름이다. 칸이 둘 이상이고 마지막 칸은 글자로 시작한다 (IP·와일드카드는 받지 않는다).
var hostPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Service는 HTTPS 라우트 맞추기 요청을 Caddy 동작으로 옮긴다.
type Service struct {
	caddy caddy.Client
	// turn은 라우트 목록을 한 번에 한 요청만 바꾸게 하는 칸 하나짜리 채널이다. 대상이 목록 전체 하나다 (규약 4.1).
	turn chan struct{}
}

// New는 c로 Caddy를 부르는 Service를 만든다.
func New(c caddy.Client) *Service {
	return &Service{caddy: c, turn: make(chan struct{}, 1)}
}

// Request는 명세 HttpsRoutesRequest다. 칸이 빠졌는지 알려고 nil 배열로 읽는다.
type Request struct {
	Routes []Route `json:"routes"`
}

// Route는 명세 HttpsRoute다.
type Route struct {
	ID       string `json:"id"`
	Host     string `json:"host"`
	Upstream string `json:"upstream"`
}

// Result는 명세 RouteSyncResult다.
type Result struct {
	Applied bool `json:"applied"`
}

// Sync는 Caddy 사용자 라우트를 r의 목록 전체로 한 번에 바꾼다 (명세 syncHttpsRoutes).
func (s *Service) Sync(ctx context.Context, r Request) (Result, error) {
	routes, err := check(r)
	if err != nil {
		return Result{}, err
	}
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	if err := s.caddy.SetRoutes(ctx, routes); err != nil {
		return Result{}, err
	}
	return Result{Applied: true}, nil
}

// check는 r을 명세 형식으로 검사하고 Caddy 라우트로 바꾼다. 틀린 칸은 모두 details.fields[]에 담는다.
// 값이 Caddy 설정에 들어가서 모양을 엄격하게 본다.
func check(r Request) ([]caddy.Route, error) {
	// 형식이 틀린 id는 다른 칸과 code가 달라 따로 모은다 (규약 2.1·5.3).
	var bad, badID []job.Field
	add := func(field, reason string) { bad = append(bad, job.Field{Field: field, Reason: reason}) }
	if r.Routes == nil {
		add("routes", "required")
	}
	routes := make([]caddy.Route, 0, len(r.Routes))
	seen := map[string]bool{}
	for i, in := range r.Routes {
		field := func(name string) string { return fmt.Sprintf("routes[%d].%s", i, name) }
		switch {
		case in.ID == "":
			add(field("id"), "required")
		case !resourceid.IsDomain(in.ID):
			badID = append(badID, job.Field{Field: field("id"), Reason: "invalid_format"})
		}
		switch {
		case in.Host == "":
			add(field("host"), "required")
		case len(in.Host) > 253 || !hostPattern.MatchString(in.Host):
			add(field("host"), "invalid_format")
		}
		up, err := netip.ParseAddrPort(in.Upstream)
		switch {
		case in.Upstream == "":
			add(field("upstream"), "required")
		case err != nil || up.Addr().Zone() != "":
			add(field("upstream"), "invalid_format")
		case up.Port() == 0 || !up.Addr().IsGlobalUnicast():
			// 루프백·링크 로컬 같은 주소로 넘기면 Caddy 관리 포트나 메타데이터 주소가 공개 도메인으로 열린다.
			add(field("upstream"), "out_of_range")
		}
		// 같은 id가 또 오면 첫 라우트만 쓴다. 400은 다시 보내지 않는 오류라 거절하면 모든 라우트가 계속 맞춰지지 않는다.
		if !seen[in.ID] {
			seen[in.ID] = true
			routes = append(routes, caddy.Route{ID: in.ID, Host: in.Host, Upstream: up})
		}
	}
	if badID != nil {
		return nil, job.Invalid("INVALID_RESOURCE_ID", badID...)
	}
	if bad != nil {
		return nil, job.Invalid("INVALID_REQUEST", bad...)
	}
	return routes, nil
}
