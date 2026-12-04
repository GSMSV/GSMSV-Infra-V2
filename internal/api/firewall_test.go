package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
)

// 명세 syncVmFirewall 예시의 규칙 id다.
const (
	ruleA = "fwrule-7m3k9p2x"
	ruleB = "fwrule-4n8q2w6z"
	ruleC = "fwrule-9c3v5b7x"
)

var vmRef = proxmox.Ref{Node: "node-a", VMID: 101}

// specRules는 명세 예시의 규칙 셋이다.
var specRules = []string{
	`{"id":"` + ruleA + `","action":"accept","direction":"in","protocol":"tcp","dport":"80","source":"203.0.113.0/24"}`,
	`{"id":"` + ruleB + `","action":"accept","direction":"in","protocol":"tcp","dport":"8000:8100","source":null}`,
	`{"id":"` + ruleC + `","action":"drop","direction":"in","protocol":"icmp","dport":null,"source":null}`,
}

// 위 규칙을 Proxmox가 보고하는 모양이다. null은 빈 문자열이다.
var specState = []proxmox.FirewallRule{
	{ID: ruleA, Action: "accept", Direction: "in", Protocol: "tcp", DPort: "80", Source: "203.0.113.0/24"},
	{ID: ruleB, Action: "accept", Direction: "in", Protocol: "tcp", DPort: "8000:8100"},
	{ID: ruleC, Action: "drop", Direction: "in", Protocol: "icmp"},
}

func firewallBody(enabled bool, rules ...string) string {
	return fmt.Sprintf(`{"enabled":%v,"rules":[%s]}`, enabled, strings.Join(rules, ","))
}

func putFirewall(t *testing.T, h http.Handler, id, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return send(t, h, "PUT", "/network/vms/"+id+"/firewall", authed(nil), body)
}

// wantSynced는 200 FirewallSyncResult인지 확인한다.
func wantSynced(t *testing.T, rec *httptest.ResponseRecorder, body map[string]any, added, removed int) {
	t.Helper()
	want := map[string]any{"applied": true, "added": float64(added), "removed": float64(removed)}
	if rec.Code != http.StatusOK || !reflect.DeepEqual(body, want) {
		t.Fatalf("got %d %v, want 200 %v", rec.Code, body, want)
	}
}

// wantFirewall은 Proxmox에 있는 VM 방화벽이 want인지 확인한다.
func wantFirewall(t *testing.T, px proxmox.Client, want proxmox.Firewall) {
	t.Helper()
	got, err := px.Firewall(t.Context(), vmRef)
	if err != nil {
		t.Fatalf("Firewall: %v", err)
	}
	if got.Rules == nil {
		got.Rules = []proxmox.FirewallRule{}
	}
	if want.Rules == nil {
		want.Rules = []proxmox.FirewallRule{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("firewall = %+v, want %+v", got, want)
	}
}

func TestSyncFirewall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putVM(px, true)
		h := vmAPI(px)

		// 처음에는 모두 넣고, 같은 본문을 다시 보내면 아무것도 하지 않는다 (규약 4.1).
		rec, body := putFirewall(t, h, vmID, firewallBody(true, specRules...))
		wantSynced(t, rec, body, 3, 0)
		wantFirewall(t, px, proxmox.Firewall{Enabled: true, Rules: specState})
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules...))
		wantSynced(t, rec, body, 0, 0)
		wantFirewall(t, px, proxmox.Firewall{Enabled: true, Rules: specState})

		// 목록에서 빠진 규칙은 지워진다. 켜짐 여부만 바뀌면 규칙은 그대로다.
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules[1]))
		wantSynced(t, rec, body, 0, 2)
		wantFirewall(t, px, proxmox.Firewall{Enabled: true, Rules: specState[1:2]})
		rec, body = putFirewall(t, h, vmID, firewallBody(false, specRules[1]))
		wantSynced(t, rec, body, 0, 0)
		wantFirewall(t, px, proxmox.Firewall{Enabled: false, Rules: specState[1:2]})

		// 빈 목록은 모두 지운다 (VM을 지울 때).
		rec, body = putFirewall(t, h, vmID, firewallBody(false))
		wantSynced(t, rec, body, 0, 1)
		wantFirewall(t, px, proxmox.Firewall{})
	})
}

func TestSyncFirewallKeepsListOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putVM(px, false)
		h := vmAPI(px)
		// 앞서 B만 못 넣은 채 끝난 상태에서 같은 본문을 다시 보내면, B는 목록의 자리인 가운데로 들어간다.
		for i, r := range []proxmox.FirewallRule{specState[0], specState[2]} {
			if err := px.AddFirewallRule(t.Context(), vmRef, i, r); err != nil {
				t.Fatal(err)
			}
		}
		rec, body := putFirewall(t, h, vmID, firewallBody(true, specRules...))
		wantSynced(t, rec, body, 1, 0)
		wantFirewall(t, px, proxmox.Firewall{Enabled: true, Rules: specState})

		// 새 규칙이 앞과 가운데에 끼고 옛 규칙 하나가 빠져도 목록 그대로가 된다.
		ruleD := proxmox.FirewallRule{ID: "fwrule-2d3f4g5h", Action: "drop", Direction: "out", Protocol: "udp", DPort: "53"}
		ruleE := proxmox.FirewallRule{ID: "fwrule-6j7k8m9n", Action: "reject", Direction: "in", Protocol: "tcp"}
		jsonD := `{"id":"` + ruleD.ID + `","action":"drop","direction":"out","protocol":"udp","dport":"53"}`
		jsonE := `{"id":"` + ruleE.ID + `","action":"reject","direction":"in","protocol":"tcp"}`
		rec, body = putFirewall(t, h, vmID, firewallBody(true, jsonD, specRules[0], jsonE, specRules[2]))
		wantSynced(t, rec, body, 2, 1)
		wantFirewall(t, px, proxmox.Firewall{Enabled: true, Rules: []proxmox.FirewallRule{ruleD, specState[0], ruleE, specState[2]}})

		// 같은 id가 또 와도 한 번만 들어가고, 뒤에 오는 새 규칙의 자리가 밀리지 않는다.
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules[2]))
		wantSynced(t, rec, body, 0, 3)
		rec, body = putFirewall(t, h, vmID, firewallBody(true, jsonD, jsonD, jsonE, specRules[2]))
		wantSynced(t, rec, body, 2, 0)
		wantFirewall(t, px, proxmox.Firewall{Enabled: true, Rules: []proxmox.FirewallRule{ruleD, ruleE, specState[2]}})
	})
}

func TestSyncFirewallValues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putVM(px, true)
		h := vmAPI(px)
		rule := func(id, rest string) string {
			return `{"id":"` + id + `","action":"reject","direction":"out",` + rest + `}`
		}
		rec, body := putFirewall(t, h, vmID, firewallBody(true,
			rule(ruleA, `"protocol":"udp","dport":"0080","source":"2001:db8::/32"`), // 앞쪽 0은 뗀다
			rule(ruleB, `"protocol":"tcp","dport":"1:65535","source":"2001:db8::1"`),
			rule(ruleC, `"protocol":"icmp"`), // 빠진 칸은 null과 같다
		))
		wantSynced(t, rec, body, 3, 0)
		wantFirewall(t, px, proxmox.Firewall{Enabled: true, Rules: []proxmox.FirewallRule{
			{ID: ruleA, Action: "reject", Direction: "out", Protocol: "udp", DPort: "80", Source: "2001:db8::/32"},
			{ID: ruleB, Action: "reject", Direction: "out", Protocol: "tcp", DPort: "1:65535", Source: "2001:db8::1"},
			{ID: ruleC, Action: "reject", Direction: "out", Protocol: "icmp"},
		}})
	})
}

func TestSyncFirewallRejects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putVM(px, true)
		h := vmAPI(px)
		tcp := func(rest string) string {
			return `{"id":"` + ruleA + `","action":"accept","direction":"in","protocol":"tcp",` + rest + `}`
		}
		for _, tc := range []struct{ name, body, field, reason string }{
			{"no enabled", `{"rules":[]}`, "enabled", "required"},
			{"no rules", `{"enabled":true}`, "rules", "required"},
			{"null rules", `{"enabled":true,"rules":null}`, "rules", "required"},
			{"no id", `{"enabled":true,"rules":[{"action":"accept","direction":"in","protocol":"tcp"}]}`, "rules[0].id", "required"},
			{"bad id", firewallBody(true, strings.Replace(tcp(`"dport":"80"`), ruleA, "fwrule-7m3k9p2l", 1)), "rules[0].id", "invalid_format"},
			{"bad action", firewallBody(true, strings.Replace(tcp(`"dport":"80"`), `"accept"`, `"allow"`, 1)), "rules[0].action", "invalid_format"},
			{"bad direction", firewallBody(true, strings.Replace(tcp(`"dport":"80"`), `"in"`, `"inout"`, 1)), "rules[0].direction", "invalid_format"},
			{"bad protocol", firewallBody(true, strings.Replace(tcp(`"dport":"80"`), `"tcp"`, `"all"`, 1)), "rules[0].protocol", "invalid_format"},
			{"no protocol", firewallBody(true, `{"id":"`+ruleA+`","action":"accept","direction":"in"}`), "rules[0].protocol", "required"},
			{"second rule", firewallBody(true, tcp(`"dport":"80"`), tcp(`"dport":"x"`)), "rules[1].dport", "invalid_format"},

			{"dport zero", firewallBody(true, tcp(`"dport":"0"`)), "rules[0].dport", "out_of_range"},
			{"dport too big", firewallBody(true, tcp(`"dport":"65536"`)), "rules[0].dport", "out_of_range"},
			{"dport range end too big", firewallBody(true, tcp(`"dport":"80:70000"`)), "rules[0].dport", "out_of_range"},
			{"dport range reversed", firewallBody(true, tcp(`"dport":"90:80"`)), "rules[0].dport", "out_of_range"},
			{"dport text", firewallBody(true, tcp(`"dport":"http"`)), "rules[0].dport", "invalid_format"},
			{"dport open range", firewallBody(true, tcp(`"dport":"80:"`)), "rules[0].dport", "invalid_format"},
			{"dport list", firewallBody(true, tcp(`"dport":"80,443"`)), "rules[0].dport", "invalid_format"},
			{"dport empty", firewallBody(true, tcp(`"dport":""`)), "rules[0].dport", "invalid_format"},
			{"icmp with dport", firewallBody(true, strings.Replace(tcp(`"dport":"80"`), `"tcp"`, `"icmp"`, 1)), "rules[0].dport", "not_allowed"},

			{"source text", firewallBody(true, tcp(`"source":"anywhere"`)), "rules[0].source", "invalid_format"},
			{"source octet", firewallBody(true, tcp(`"source":"203.0.113.256"`)), "rules[0].source", "invalid_format"},
			{"source prefix", firewallBody(true, tcp(`"source":"203.0.113.0/33"`)), "rules[0].source", "invalid_format"},
			{"source zone", firewallBody(true, tcp(`"source":"fe80::1%eth0"`)), "rules[0].source", "invalid_format"},
			{"source list", firewallBody(true, tcp(`"source":"203.0.113.1,203.0.113.2"`)), "rules[0].source", "invalid_format"},
			{"source option", firewallBody(true, tcp(`"source":"203.0.113.1 -log nolog"`)), "rules[0].source", "invalid_format"},
			{"source empty", firewallBody(true, tcp(`"source":""`)), "rules[0].source", "invalid_format"},
			{"enabled text", `{"enabled":"yes","rules":[]}`, "enabled", "invalid_type"},
			{"dport number", firewallBody(true, tcp(`"dport":80`)), "rules[0].dport", "invalid_type"},
		} {
			rec, body := putFirewall(t, h, vmID, tc.body)
			wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
			if tc.field != "" {
				wantFieldDetail(t, body, tc.field, tc.reason)
			}
		}
		// 목록이 틀려도 아무것도 바뀌지 않는다.
		wantFirewall(t, px, proxmox.Firewall{})

		rec, body := putFirewall(t, h, vmID, ``)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		rec, body = putFirewall(t, h, vmID, firewallBody(true, tcp(`"dport":"80"`), strings.Replace(tcp(`"dport":"0"`), `"in"`, `"x"`, 1)))
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
		wantFields(t, body, job.Field{Field: "rules[1].direction", Reason: "invalid_format"}, job.Field{Field: "rules[1].dport", Reason: "out_of_range"})

		rec, body = putFirewall(t, h, "vm-k3m9x2p7q4tl", firewallBody(true))
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
		wantFieldDetail(t, body, "vm_id", "invalid_format")
	})
}

func TestSyncFirewallVMState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		putVM(px, true)
		// Proxmox가 잠금을 건 VM (예 백업 중).
		px.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: "vm-2b3c4d5e6f7g", Lock: "backup", Provisioned: true})
		h := vmAPI(px)
		const missing = "vm-3c4d5e6f7g8h"

		rec, body := putFirewall(t, h, "vm-2b3c4d5e6f7g", firewallBody(true, specRules[0]))
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)

		// 없는 VM은 404다. 지울 것만 있는 요청은 VM이 이미 지워졌어도 200이다.
		rec, body = putFirewall(t, h, missing, firewallBody(true))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
		rec, body = putFirewall(t, h, missing, firewallBody(false, specRules[0]))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)
		rec, body = putFirewall(t, h, missing, firewallBody(false))
		wantSynced(t, rec, body, 0, 0)

		// 닿지 않는 노드에 그 VM이 있을 수 있어서 없다고 하지 않는다 (규약 2.1). 지울 것만 있어도 같다.
		px.SetDown("node-b", true)
		for _, b := range []string{firewallBody(true, specRules[0]), firewallBody(false)} {
			rec, body = putFirewall(t, h, missing, b)
			wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
		}
		// 만들기·지우기가 아닌 작업(예 전원)이 도는 중에는 바꿀 수 있다.
		rec, body = power(t, h, "op-1", vmID, "stop", nil)
		jobID := accepted(t, rec, body, 0)
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules[0]))
		wantSynced(t, rec, body, 1, 0)
		follow(t, h, jobID)
	})
}

func TestSyncFirewallWhileCreatingOrDeleting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		px := newFake()
		h := vmAPI(px)

		// 만들기 작업이 끝나지 않았으면 VM이 아직 Proxmox에 없어도 404가 아니라 409다.
		rec, body := create(t, h, "op-1", createBody(nil), nil)
		jobID := accepted(t, rec, body, 0)
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules[0]))
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)
		follow(t, h, jobID)
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules[0]))
		wantSynced(t, rec, body, 1, 0)

		// 지우기 작업이 끝나지 않았으면 VM이 있어도 409다. 끝난 뒤 지울 것만 있는 요청은 200이다.
		rec, body = del(t, h, "op-2", vmID)
		jobID = accepted(t, rec, body, 0)
		rec, body = putFirewall(t, h, vmID, firewallBody(false))
		wantError(t, rec, body, http.StatusConflict, "INVALID_STATE", false)
		follow(t, h, jobID)
		rec, body = putFirewall(t, h, vmID, firewallBody(false))
		wantSynced(t, rec, body, 0, 0)
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules[0]))
		wantError(t, rec, body, http.StatusNotFound, "RESOURCE_NOT_FOUND", false)

		// VM이 지워지면 방화벽도 함께 사라져서, 같은 자리에 새로 만든 VM은 빈 방화벽에서 시작한다.
		rec, body = create(t, h, "op-3", createBody(nil), nil)
		follow(t, h, accepted(t, rec, body, 0))
		wantFirewall(t, px, proxmox.Firewall{})
	})
}

// partialFailure는 AddFirewallRule이 failAt번째 불렀을 때 실패하는 Proxmox다.
type partialFailure struct {
	*proxmox.Fake
	calls, failAt int
}

func (p *partialFailure) AddFirewallRule(ctx context.Context, ref proxmox.Ref, pos int, r proxmox.FirewallRule) error {
	if p.calls++; p.calls == p.failAt {
		return &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
	}
	return p.Fake.AddFirewallRule(ctx, ref, pos, r)
}

func TestSyncFirewallPartialFailureThenRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFake()
		putVM(fake, true)
		h := vmAPI(&partialFailure{Fake: fake, failAt: 2})

		// 둘째 규칙에서 실패하면 첫째만 들어간다. 같은 본문을 다시 보내면 나머지가 맞춰진다 (명세 syncVmFirewall).
		rec, body := putFirewall(t, h, vmID, firewallBody(true, specRules...))
		wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
		wantFirewall(t, fake, proxmox.Firewall{Enabled: true, Rules: specState[:1]})
		rec, body = putFirewall(t, h, vmID, firewallBody(true, specRules...))
		wantSynced(t, rec, body, 2, 0)
		wantFirewall(t, fake, proxmox.Firewall{Enabled: true, Rules: specState})
	})
}

// gatedFirewall은 VM 101의 방화벽 조회를 release가 오기까지 붙잡는 Proxmox다. 조회에 들어온 VM 번호를 entered에 남긴다.
// stubborn이면 ctx가 끝나도 놓지 않는다 (시간 제한을 못 지키는 느린 Proxmox).
type gatedFirewall struct {
	*proxmox.Fake
	entered  chan int
	release  chan struct{}
	stubborn bool
}

func (g gatedFirewall) Firewall(ctx context.Context, ref proxmox.Ref) (proxmox.Firewall, error) {
	g.entered <- ref.VMID
	if ref.VMID == 101 {
		var done <-chan struct{} = ctx.Done()
		if g.stubborn {
			done = nil
		}
		select {
		case <-g.release:
		case <-done:
			return proxmox.Firewall{}, ctx.Err()
		}
	}
	return g.Fake.Firewall(ctx, ref)
}

// pending은 goroutine에서 보낸 요청이다. 끝나면 done이 닫힌다. goroutine 안에서는 t.Fatal을 쓸 수 없어서 응답 기록만 받는다.
type pending struct {
	rec  *httptest.ResponseRecorder
	done chan struct{}
}

func putAsync(h http.Handler, path, body string) pending {
	p := pending{httptest.NewRecorder(), make(chan struct{})}
	go func() {
		defer close(p.done)
		req := httptest.NewRequest("PUT", path, strings.NewReader(body))
		req.Header.Set("X-Internal-Secret", secret)
		h.ServeHTTP(p.rec, req)
	}()
	return p
}

func (p pending) finished() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func TestSyncFirewallOneAtATimePerVM(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFake()
		putVM(fake, true)
		fake.Put(proxmox.VM{Ref: proxmox.Ref{Node: "node-b", VMID: 102}, Name: "vm-2b3c4d5e6f7g", Provisioned: true})
		g := gatedFirewall{Fake: fake, entered: make(chan int, 10), release: make(chan struct{})}
		h := vmAPI(g)
		body := firewallBody(true, specRules[0])

		first := putAsync(h, "/network/vms/"+vmID+"/firewall", body)
		synctest.Wait()
		second := putAsync(h, "/network/vms/"+vmID+"/firewall", body)
		other := putAsync(h, "/network/vms/vm-2b3c4d5e6f7g/firewall", body)
		synctest.Wait()
		// 같은 VM의 둘째 요청은 첫째가 끝나기를 기다리고, 다른 VM의 요청은 막히지 않는다.
		if len(g.entered) != 2 || !other.finished() || other.rec.Code != http.StatusOK || first.finished() || second.finished() {
			t.Fatalf("entered %d, other done %v, first done %v, second done %v; want the second request waiting and the other VM done",
				len(g.entered), other.finished(), first.finished(), second.finished())
		}

		g.release <- struct{}{}
		synctest.Wait()
		if !first.finished() || first.rec.Code != http.StatusOK || len(g.entered) != 3 || second.finished() {
			t.Fatalf("after first release: first done %v, entered %d, second done %v", first.finished(), len(g.entered), second.finished())
		}
		g.release <- struct{}{}
		synctest.Wait()
		// 둘째 요청은 첫째가 넣은 규칙을 보고 아무것도 하지 않는다.
		if !second.finished() || second.rec.Code != http.StatusOK || second.rec.Body.String() != `{"applied":true,"added":0,"removed":0}`+"\n" {
			t.Fatalf("second: done %v, %d %s", second.finished(), second.rec.Code, second.rec.Body)
		}
	})
}

func TestSyncFirewallWaitingTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFake()
		putVM(fake, true)
		g := gatedFirewall{Fake: fake, entered: make(chan int, 10), release: make(chan struct{}), stubborn: true}
		h := vmAPI(g)
		first := putAsync(h, "/network/vms/"+vmID+"/firewall", firewallBody(true))
		synctest.Wait()

		// 앞 요청이 끝나지 않으면 기다리다 8초 안에 504로 답한다 (규약 6장).
		start := time.Now()
		rec, body := putFirewall(t, h, vmID, firewallBody(true))
		if elapsed := time.Since(start); elapsed >= 8*time.Second {
			t.Fatalf("took %v, contract 6 requires under 8s", elapsed)
		}
		wantError(t, rec, body, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", true)
		if len(g.entered) != 1 || first.finished() {
			t.Fatalf("entered %d, first done %v; want the first request still holding its turn", len(g.entered), first.finished())
		}

		// 기다리다 포기한 요청은 앞 요청의 차례를 가져가지 않는다.
		g.release <- struct{}{}
		synctest.Wait()
		if !first.finished() {
			t.Fatal("first request did not finish after release")
		}
		third := putAsync(h, "/network/vms/"+vmID+"/firewall", firewallBody(true))
		synctest.Wait()
		g.release <- struct{}{}
		synctest.Wait()
		if !third.finished() || third.rec.Code != http.StatusOK {
			t.Fatalf("third: done %v, %d, want 200", third.finished(), third.rec.Code)
		}
	})
}
