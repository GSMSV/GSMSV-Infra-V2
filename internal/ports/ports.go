package ports

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/gateway"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/resourceid"
)

// Service는 VM 포트 집합 맞추기 요청을 게이트웨이 동작으로 옮긴다.
type Service struct {
	gw       gateway.Client
	internal netip.Prefix
	// turn은 게이트웨이 규칙을 한 번에 한 요청만 바꾸게 하는 칸 하나짜리 채널이다. VM마다가 아니라 전체가 한 줄이라서
	// 다른 VM이 외부 포트를 쓰는지 보고 넣는 사이에 다른 VM의 요청이 끼어들지 않는다.
	// shortcut: 여러 VM의 요청이 한꺼번에 오면 앞 요청을 모두 기다린다. 실제 게이트웨이가 느려 504가 잦으면 VM마다 차례를 두고 외부 포트 검사와 넣기만 묶는다
	turn chan struct{}
}

// New는 gw로 게이트웨이를 부르는 Service를 만든다. internal은 VM 내부 IP 대역이다.
func New(gw gateway.Client, internal netip.Prefix) *Service {
	return &Service{gw: gw, internal: internal, turn: make(chan struct{}, 1)}
}

// Request는 명세 VmPortsRequest다. 칸이 빠졌는지 알려고 nil 배열로 읽는다.
type Request struct {
	InternalIP string `json:"internal_ip"`
	Ports      []Port `json:"ports"`
}

// Port는 명세 VmPortRule이다.
type Port struct {
	ID            string  `json:"id"`
	External      int     `json:"external"`
	Internal      int     `json:"internal"`
	Protocol      string  `json:"protocol"`
	AllowedSource *string `json:"allowed_source"`
}

// Result는 명세 PortSyncResult다.
type Result struct {
	Applied bool `json:"applied"`
	Added   int  `json:"added"`
	Removed int  `json:"removed"`
}

// Sync는 vm의 포트포워딩 규칙을 r에 맞춘다 (명세 syncVmPorts). 값이 모두 같은 규칙은 그대로 두고, 목록에 없거나 값이 바뀐 규칙은
// 지우고, 새 규칙을 넣는다. VM이 Proxmox에 없어도 규칙은 들어간다 (명세 createVm).
// 넣을 외부 포트를 다른 VM의 규칙이 쓰고 있으면 아무것도 바꾸지 않고 409 PORT_TAKEN이다.
func (s *Service) Sync(ctx context.Context, vm string, r Request) (Result, error) {
	if !resourceid.IsVM(vm) {
		return Result{}, job.Invalid("INVALID_RESOURCE_ID", job.Field{Field: "vm_id", Reason: "invalid_format"})
	}
	want, err := s.check(vm, r)
	if err != nil {
		return Result{}, err
	}
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}

	all, err := s.gw.Ports(ctx)
	if err != nil {
		return Result{}, err
	}
	keep := map[gateway.PortRule]bool{}
	for _, p := range want {
		keep[p] = true
	}
	have := map[gateway.PortRule]bool{}
	taken := map[int]bool{} // 다른 VM의 규칙이 쓰는 외부 포트
	var stale []gateway.PortRule
	for _, p := range all {
		switch {
		case p.VM != vm:
			taken[p.External] = true
		case keep[p]:
			have[p] = true
		default:
			stale = append(stale, p)
		}
	}
	for _, p := range want {
		if !have[p] && taken[p.External] {
			return Result{}, &job.Error{Code: "PORT_TAKEN", Details: map[string]any{"external": p.External}}
		}
	}

	res := Result{Applied: true}
	for _, p := range stale {
		if err := s.gw.DeletePort(ctx, p); err != nil {
			return Result{}, err
		}
		res.Removed++
	}
	for _, p := range want {
		if have[p] {
			continue
		}
		if err := s.gw.AddPort(ctx, p); err != nil {
			return Result{}, err
		}
		res.Added++
	}
	return res, nil
}

// check는 r을 명세 형식으로 검사하고 vm의 게이트웨이 규칙으로 바꾼다. 틀린 칸은 모두 details.fields[]에 담는다.
// 값이 게이트웨이 규칙의 인자로 넘어가서 모양을 엄격하게 본다.
func (s *Service) check(vm string, r Request) ([]gateway.PortRule, error) {
	// 형식이 틀린 id는 다른 칸과 code가 달라 따로 모은다 (규약 2.1·5.3).
	var bad, badID []job.Field
	add := func(field, reason string) { bad = append(bad, job.Field{Field: field, Reason: reason}) }
	ip, err := netip.ParseAddr(r.InternalIP)
	switch {
	case r.InternalIP == "":
		add("internal_ip", "required")
	case err != nil || !ip.Is4():
		add("internal_ip", "invalid_format")
	case len(r.Ports) > 0 && !s.internal.Contains(ip):
		// 대역 밖이면 공인 포트가 VM이 아닌 곳(관리망 등)으로 넘어간다. 비우는 요청은 넘길 것이 없어서 보지 않는다.
		// 대역 설정이 바뀐 뒤 지운 VM의 규칙이 남으면, 그 IP를 다시 받은 VM의 포트가 열린다.
		add("internal_ip", "out_of_range")
	}
	if r.Ports == nil {
		add("ports", "required")
	}
	rules := make([]gateway.PortRule, 0, len(r.Ports))
	seen := map[string]bool{}
	for i, in := range r.Ports {
		field := func(name string) string { return fmt.Sprintf("ports[%d].%s", i, name) }
		switch {
		case in.ID == "":
			add(field("id"), "required")
		case !resourceid.IsPort(in.ID):
			badID = append(badID, job.Field{Field: field("id"), Reason: "invalid_format"})
		}
		// shortcut: 외부 포트는 1~65535만 본다. 게이트웨이가 직접 쓰는 포트와 겹치는지는 보지 않는다 (명세 external: 고르는 규칙은 비공개 문서).
		// 진짜 게이트웨이(③)에서 허용 범위를 환경 변수로 받아 범위 밖을 400으로 거절한다. 그때까지는 가짜라서 패킷이 새지 않는다
		if in.External < 1 || in.External > 65535 {
			add(field("external"), "out_of_range")
		}
		if in.Internal < 1 || in.Internal > 65535 {
			add(field("internal"), "out_of_range")
		}
		switch in.Protocol {
		case "":
			add(field("protocol"), "required")
		case "tcp", "udp":
		default:
			add(field("protocol"), "invalid_format")
		}
		rule := gateway.PortRule{ID: in.ID, VM: vm, External: in.External, Internal: in.Internal, Protocol: in.Protocol, InternalIP: ip}
		if in.AllowedSource != nil {
			src, ok := parseSource(*in.AllowedSource)
			if !ok {
				add(field("allowed_source"), "invalid_format")
			}
			rule.AllowedSource = src
		}
		// 같은 id가 또 오면 첫 규칙만 쓴다. 400은 다시 보내지 않는 오류라 거절하면 이 VM의 규칙이 계속 맞춰지지 않는다.
		if !seen[in.ID] {
			seen[in.ID] = true
			rules = append(rules, rule)
		}
	}
	if badID != nil {
		return nil, job.Invalid("INVALID_RESOURCE_ID", badID...)
	}
	if bad != nil {
		return nil, job.Invalid("INVALID_REQUEST", bad...)
	}
	return rules, nil
}

// parseSource는 IP나 CIDR을 대역으로 읽는다. 단일 IP는 그 주소 하나의 대역이고, CIDR은 호스트 비트를 지운다.
// 같은 뜻의 값이 늘 같은 모양이 되어야 게이트웨이 규칙과 값으로 비교할 수 있다. 구역(%eth0)은 받지 않는다.
func parseSource(s string) (netip.Prefix, bool) {
	if a, err := netip.ParseAddr(s); err == nil {
		return netip.PrefixFrom(a, a.BitLen()), a.Zone() == ""
	}
	p, err := netip.ParsePrefix(s)
	return p.Masked(), err == nil
}
