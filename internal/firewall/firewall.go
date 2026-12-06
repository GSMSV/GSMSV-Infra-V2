package firewall

import (
	"context"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/resourceid"
)

// dportPattern은 명세 FirewallRule.dport의 정규식이다. 범위(1~65535, 시작 ≤ 끝)는 따로 본다.
var dportPattern = regexp.MustCompile(`^[0-9]{1,5}(:[0-9]{1,5})?$`)

// Service는 VM 방화벽 맞추기 요청을 Proxmox 동작으로 옮긴다.
type Service struct {
	px   proxmox.Client
	jobs *job.Manager

	mu sync.Mutex
	// turns는 VM마다 맞추기를 하나씩 하게 하는 칸 하나짜리 채널이다. 차례를 쥔 요청이 채워 두고, 끝나면 비운다.
	// shortcut: VM 하나마다 채널 하나가 남고 지워지지 않는다. VM이 수천 대를 넘으면 쓰지 않는 것부터 지운다
	turns map[string]chan struct{}
}

// New는 px로 Proxmox를 부르고 jobs에서 VM의 만들기·지우기 작업을 찾는 Service를 만든다.
func New(px proxmox.Client, jobs *job.Manager) *Service {
	return &Service{px: px, jobs: jobs, turns: map[string]chan struct{}{}}
}

// Request는 명세 VmFirewallRequest다. 칸이 빠졌는지 알려고 포인터와 nil 배열로 읽는다.
type Request struct {
	Enabled *bool  `json:"enabled"`
	Rules   []Rule `json:"rules"`
}

// Rule은 명세 FirewallRule이다.
type Rule struct {
	ID        string  `json:"id"`
	Action    string  `json:"action"`
	Direction string  `json:"direction"`
	Protocol  string  `json:"protocol"`
	DPort     *string `json:"dport"`
	Source    *string `json:"source"`
}

// Result는 명세 FirewallSyncResult다.
type Result struct {
	Applied bool `json:"applied"`
	Added   int  `json:"added"`
	Removed int  `json:"removed"`
}

// Sync는 id인 VM의 방화벽을 r에 맞춘다 (명세 syncVmFirewall). id로만 비교해서 목록에 없는 id의 규칙은 지우고,
// 없는 id의 규칙은 목록에서의 자리에 넣는다. 같은 VM의 요청은 하나씩 차례로 처리한다 (규약 4.1).
// shortcut: 기존 규칙끼리 순서가 목록과 다른 것은 고치지 않는다. Server는 만든 순서로만 보내고 규칙 값은 바뀌지 않아서 생기지 않는다
func (s *Service) Sync(ctx context.Context, id string, r Request) (Result, error) {
	if !resourceid.IsVM(id) {
		return Result{}, job.Invalid("INVALID_RESOURCE_ID", job.Field{Field: "vm_id", Reason: "invalid_format"})
	}
	rules, err := check(r)
	if err != nil {
		return Result{}, err
	}
	release, err := s.acquire(ctx, id)
	if err != nil {
		return Result{}, err
	}
	defer release()

	// 만들거나 지우는 중인 VM은 바꿀 수 없다. 만들기가 줄에서 기다리느라 VM이 아직 없어도 같다.
	if s.jobs.Unfinished(id, "vm.create", "vm.delete") {
		return Result{}, &job.Error{Code: "INVALID_STATE"}
	}
	v, err := s.px.Find(ctx, id)
	switch {
	case err != nil && job.Cause(err).Code == "RESOURCE_NOT_FOUND" && !*r.Enabled && len(rules) == 0:
		// 지울 것만 있는 요청이 VM이 지워진 뒤 다시 와도 같은 결과다.
		return Result{Applied: true}, nil
	case err != nil:
		return Result{}, err
	case v.Lock != "":
		return Result{}, &job.Error{Code: "INVALID_STATE"}
	}

	cur, err := s.px.Firewall(ctx, v.Ref)
	if err != nil {
		return Result{}, err
	}
	if err := s.px.SetFirewallEnabled(ctx, v.Ref, *r.Enabled); err != nil {
		return Result{}, err
	}
	want := map[string]bool{}
	for _, rule := range rules {
		want[rule.ID] = true
	}
	res := Result{Applied: true}
	have := map[string]bool{}
	for _, c := range cur.Rules {
		if want[c.ID] {
			have[c.ID] = true
			continue
		}
		if err := s.px.DeleteFirewallRule(ctx, v.Ref, c.ID); err != nil {
			return Result{}, err
		}
		res.Removed++
	}
	// 지운 뒤 남은 규칙은 목록의 부분 순서라서, 앞에서부터 목록의 자리에 넣으면 목록과 같아진다.
	for i, rule := range rules {
		if have[rule.ID] {
			continue
		}
		if err := s.px.AddFirewallRule(ctx, v.Ref, i, rule); err != nil {
			return Result{}, err
		}
		res.Added++
	}
	return res, nil
}

// acquire는 id의 차례를 받는다. 기다리다 ctx가 끝나면 그 오류다. 돌려주는 함수로 차례를 넘긴다.
func (s *Service) acquire(ctx context.Context, id string) (release func(), err error) {
	s.mu.Lock()
	turn, ok := s.turns[id]
	if !ok {
		turn = make(chan struct{}, 1)
		s.turns[id] = turn
	}
	s.mu.Unlock()
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// check는 r을 명세 형식으로 검사하고 규칙을 Proxmox 쪽 모양으로 준다.
// 틀린 칸은 모두 details.fields[]에 담는다. source·dport는 가상화 서버 명령의 인자로 넘어가서 값의 모양을 엄격하게 본다.
func check(r Request) ([]proxmox.FirewallRule, error) {
	// 형식이 틀린 id는 다른 칸과 code가 달라 따로 모은다 (규약 2.1·5.3).
	var bad, badID []job.Field
	add := func(field, reason string) { bad = append(bad, job.Field{Field: field, Reason: reason}) }
	if r.Enabled == nil {
		add("enabled", "required")
	}
	if r.Rules == nil {
		add("rules", "required")
	}
	rules := make([]proxmox.FirewallRule, 0, len(r.Rules))
	seen := map[string]bool{}
	for i, in := range r.Rules {
		field := func(name string) string { return fmt.Sprintf("rules[%d].%s", i, name) }
		oneOf := func(name, v string, allowed ...string) {
			switch {
			case v == "":
				add(field(name), "required")
			case !slices.Contains(allowed, v):
				add(field(name), "invalid_format")
			}
		}
		switch {
		case in.ID == "":
			add(field("id"), "required")
		case !resourceid.IsFirewallRule(in.ID):
			badID = append(badID, job.Field{Field: field("id"), Reason: "invalid_format"})
		}
		oneOf("action", in.Action, "accept", "drop", "reject")
		oneOf("direction", in.Direction, "in", "out")
		oneOf("protocol", in.Protocol, "tcp", "udp", "icmp")

		out := proxmox.FirewallRule{ID: in.ID, Action: in.Action, Direction: in.Direction, Protocol: in.Protocol}
		if in.DPort != nil {
			dport, reason := parseDPort(*in.DPort, in.Protocol)
			if reason != "" {
				add(field("dport"), reason)
			}
			out.DPort = dport
		}
		if in.Source != nil {
			if !validSource(*in.Source) {
				add(field("source"), "invalid_format")
			}
			out.Source = *in.Source
		}
		// 같은 id가 또 오면 첫 규칙만 쓴다. 건너뛴 규칙이 자리를 차지하면 뒤 규칙이 한 칸씩 밀린다.
		if !seen[in.ID] {
			seen[in.ID] = true
			rules = append(rules, out)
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

// parseDPort는 단일 포트나 `시작:끝` 범위를 검사하고 앞쪽 0을 뗀 모양을 준다. 틀리면 이유를 준다.
func parseDPort(s, protocol string) (dport, reason string) {
	switch {
	case protocol == "icmp":
		return "", "not_allowed"
	case !dportPattern.MatchString(s):
		return "", "invalid_format"
	}
	lo, hi, isRange := strings.Cut(s, ":")
	start, _ := strconv.Atoi(lo)
	end := start
	if isRange {
		end, _ = strconv.Atoi(hi)
	}
	if start < 1 || end > 65535 || start > end {
		return "", "out_of_range"
	}
	if isRange {
		return strconv.Itoa(start) + ":" + strconv.Itoa(end), ""
	}
	return strconv.Itoa(start), ""
}

// validSource는 s가 IPv4·IPv6 주소나 CIDR인지 본다. 구역(%eth0)은 받지 않는다.
func validSource(s string) bool {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Zone() == ""
	}
	_, err := netip.ParsePrefix(s)
	return err == nil
}
