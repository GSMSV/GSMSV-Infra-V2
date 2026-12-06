package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/api"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/gateway"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/ports"
)

// 명세 syncVmPorts 예시의 규칙 id와, 다른 VM의 id다.
const (
	portA   = "port-5q8w3n7z"
	portB   = "port-2x7c5v9b"
	portC   = "port-9c3v5b7x"
	otherVM = "vm-2b3c4d5e6f7g"
)

var vmIP = netip.MustParseAddr("192.0.2.23")

// specPorts는 명세 예시의 규칙이고, specPortState는 그 규칙이 게이트웨이에 들어간 모양이다.
var (
	specPorts = []string{
		`{"id":"` + portA + `","external":40001,"internal":22,"protocol":"tcp","allowed_source":null}`,
		`{"id":"` + portB + `","external":40002,"internal":8080,"protocol":"tcp","allowed_source":"203.0.113.0/24"}`,
	}
	specPortState = []gateway.PortRule{
		{ID: portA, VM: vmID, External: 40001, Internal: 22, Protocol: "tcp", InternalIP: vmIP},
		{ID: portB, VM: vmID, External: 40002, Internal: 8080, Protocol: "tcp", InternalIP: vmIP, AllowedSource: netip.MustParsePrefix("203.0.113.0/24")},
	}
)

// portsAPI는 gw를 게이트웨이로 쓰는 내부 API다. VM 내부 대역은 192.0.2.0/24다.
func portsAPI(gw gateway.Client) http.Handler {
	return api.New(api.Config{
		Secret: secret, Fake: true, Jobs: job.NewManager(time.Now), Ports: ports.New(gw, netip.MustParsePrefix("192.0.2.0/24")),
	})
}

func portsBody(ip string, rules ...string) string {
	return fmt.Sprintf(`{"internal_ip":%q,"ports":[%s]}`, ip, strings.Join(rules, ","))
}

func portsPath(vm string) string { return "/network/vms/" + vm + "/ports" }

func putPorts(t *testing.T, h http.Handler, vm, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return send(t, h, "PUT", portsPath(vm), authed(nil), body)
}

// portJSON은 명세 예시 첫 규칙에 change를 한 JSON이다.
func portJSON(change func(p map[string]any)) string {
	p := map[string]any{"id": portA, "external": 40001, "internal": 22, "protocol": "tcp", "allowed_source": nil}
	if change != nil {
		change(p)
	}
	out, _ := json.Marshal(p)
	return string(out)
}

// wantPorts는 게이트웨이에 있는 규칙이 순서와 관계없이 want인지 확인한다.
func wantPorts(t *testing.T, gw gateway.Client, want ...gateway.PortRule) {
	t.Helper()
	got, err := gw.Ports(t.Context())
	if err != nil {
		t.Fatalf("Ports: %v", err)
	}
	byID := func(a, b gateway.PortRule) int { return strings.Compare(a.VM+a.ID, b.VM+b.ID) }
	got, want = slices.SortedFunc(slices.Values(got), byID), slices.SortedFunc(slices.Values(want), byID)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("gateway ports = %+v, want %+v", got, want)
	}
}

func TestSyncPorts(t *testing.T) {
	gw := gateway.NewFake()
	h := portsAPI(gw)
	other := gateway.PortRule{ID: portC, VM: otherVM, External: 40003, Internal: 22, Protocol: "udp", InternalIP: netip.MustParseAddr("192.0.2.24")}
	rec, body := putPorts(t, h, otherVM, portsBody("192.0.2.24", `{"id":"`+portC+`","external":40003,"internal":22,"protocol":"udp"}`))
	wantSynced(t, rec, body, 1, 0)

	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", specPorts...))
	wantSynced(t, rec, body, 2, 0)
	wantPorts(t, gw, other, specPortState[0], specPortState[1])

	// 같은 본문을 다시 보내면 바뀌는 것이 없다 (명세 syncVmPorts).
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", specPorts...))
	wantSynced(t, rec, body, 0, 0)

	// 값이 바뀐 규칙은 지우고 다시 넣는다. 외부 포트가 같아도 이 VM의 규칙이라 PORT_TAKEN이 아니다.
	changed := portJSON(func(p map[string]any) { p["internal"] = 2222 })
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", changed, specPorts[1]))
	wantSynced(t, rec, body, 1, 1)
	moved := specPortState[0]
	moved.Internal = 2222
	wantPorts(t, gw, other, moved, specPortState[1])

	// 목록에 없는 규칙은 지운다. 빈 목록이면 이 VM의 규칙을 모두 지우고, 다른 VM의 규칙은 그대로다.
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", specPorts[1]))
	wantSynced(t, rec, body, 0, 1)
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23"))
	wantSynced(t, rec, body, 0, 1)
	wantPorts(t, gw, other)
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23"))
	wantSynced(t, rec, body, 0, 0)
}

func TestSyncPortsValues(t *testing.T) {
	gw := gateway.NewFake()
	h := portsAPI(gw)
	rules := []string{
		portJSON(func(p map[string]any) { delete(p, "allowed_source") }),
		portJSON(func(p map[string]any) { p["id"], p["external"], p["allowed_source"] = portB, 40002, "198.51.100.7" }),
		portJSON(func(p map[string]any) { p["id"], p["external"], p["allowed_source"] = portC, 40003, "203.0.113.9/24" }),
		// 같은 id가 또 오면 첫 규칙만 쓴다.
		portJSON(func(p map[string]any) { p["external"] = 40009 }),
	}
	rec, body := putPorts(t, h, vmID, portsBody("192.0.2.23", rules...))
	wantSynced(t, rec, body, 3, 0)
	// 빠진 allowed_source는 모두 허용, 단일 IP는 그 주소 하나, CIDR은 호스트 비트를 지운 대역이다.
	wantPorts(t, gw,
		gateway.PortRule{ID: portA, VM: vmID, External: 40001, Internal: 22, Protocol: "tcp", InternalIP: vmIP},
		gateway.PortRule{ID: portB, VM: vmID, External: 40002, Internal: 22, Protocol: "tcp", InternalIP: vmIP, AllowedSource: netip.MustParsePrefix("198.51.100.7/32")},
		gateway.PortRule{ID: portC, VM: vmID, External: 40003, Internal: 22, Protocol: "tcp", InternalIP: vmIP, AllowedSource: netip.MustParsePrefix("203.0.113.0/24")},
	)
	// 같은 뜻의 다른 모양을 보내도 바뀌는 것이 없다.
	rules[2] = portJSON(func(p map[string]any) { p["id"], p["external"], p["allowed_source"] = portC, 40003, "203.0.113.0/24" })
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", rules...))
	wantSynced(t, rec, body, 0, 0)
}

func TestSyncPortsTaken(t *testing.T) {
	gw := gateway.NewFake()
	h := portsAPI(gw)
	theirs := gateway.PortRule{ID: portC, VM: otherVM, External: 40001, Internal: 22, Protocol: "udp", InternalIP: netip.MustParseAddr("192.0.2.24")}
	rec, body := putPorts(t, h, otherVM, portsBody("192.0.2.24", `{"id":"`+portC+`","external":40001,"internal":22,"protocol":"udp"}`))
	wantSynced(t, rec, body, 1, 0)
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", specPorts[1]))
	wantSynced(t, rec, body, 1, 0)

	// 다른 VM이 쓰는 외부 포트면 프로토콜이 달라도 409이고, 지울 규칙도 지우지 않는다 (규약 5.3 PORT_TAKEN).
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", specPorts[0]))
	wantError(t, rec, body, http.StatusConflict, "PORT_TAKEN", false)
	if d, _ := body["details"].(map[string]any); d["external"] != float64(40001) {
		t.Fatalf("details %v, want external 40001", body["details"])
	}
	wantPorts(t, gw, theirs, specPortState[1])

	// 다른 VM이 그 포트를 놓으면 들어간다.
	rec, body = putPorts(t, h, otherVM, portsBody("192.0.2.24"))
	wantSynced(t, rec, body, 0, 1)
	rec, body = putPorts(t, h, vmID, portsBody("192.0.2.23", specPorts[0]))
	wantSynced(t, rec, body, 1, 1)
	wantPorts(t, gw, specPortState[0])
}

func TestSyncPortsRejects(t *testing.T) {
	gw := gateway.NewFake()
	h := portsAPI(gw)
	ok := portJSON(nil)
	set := func(k string, v any) string { return portJSON(func(p map[string]any) { p[k] = v }) }
	drop := func(k string) string { return portJSON(func(p map[string]any) { delete(p, k) }) }
	for _, tc := range []struct {
		name, body, field, reason string
	}{
		{"no internal_ip", `{"ports":[]}`, "internal_ip", "required"},
		{"ipv6 internal_ip", portsBody("2001:db8::1"), "internal_ip", "invalid_format"},
		{"mapped internal_ip", portsBody("::ffff:192.0.2.23"), "internal_ip", "invalid_format"},
		{"short internal_ip", portsBody("192.0.2"), "internal_ip", "invalid_format"},
		{"internal_ip outside range", portsBody("198.51.100.23", ok), "internal_ip", "out_of_range"},
		{"no ports", `{"internal_ip":"192.0.2.23"}`, "ports", "required"},
		{"null ports", `{"internal_ip":"192.0.2.23","ports":null}`, "ports", "required"},
		{"no id", portsBody("192.0.2.23", drop("id")), "ports[0].id", "required"},
		{"no external", portsBody("192.0.2.23", drop("external")), "ports[0].external", "out_of_range"},
		{"external too big", portsBody("192.0.2.23", set("external", 65536)), "ports[0].external", "out_of_range"},
		{"internal zero", portsBody("192.0.2.23", set("internal", 0)), "ports[0].internal", "out_of_range"},
		{"external as string", portsBody("192.0.2.23", set("external", "40001")), "ports[0].external", "invalid_type"},
		{"no protocol", portsBody("192.0.2.23", drop("protocol")), "ports[0].protocol", "required"},
		{"icmp", portsBody("192.0.2.23", set("protocol", "icmp")), "ports[0].protocol", "invalid_format"},
		{"upper case protocol", portsBody("192.0.2.23", set("protocol", "TCP")), "ports[0].protocol", "invalid_format"},
		{"empty source", portsBody("192.0.2.23", set("allowed_source", "")), "ports[0].allowed_source", "invalid_format"},
		{"source with zone", portsBody("192.0.2.23", set("allowed_source", "fe80::1%eth0")), "ports[0].allowed_source", "invalid_format"},
		{"source bits too long", portsBody("192.0.2.23", set("allowed_source", "203.0.113.0/33")), "ports[0].allowed_source", "invalid_format"},
		{"source list", portsBody("192.0.2.23", set("allowed_source", "203.0.113.0/24,198.51.100.0/24")), "ports[0].allowed_source", "invalid_format"},
		{"second rule", portsBody("192.0.2.23", ok, portJSON(func(p map[string]any) { p["id"], p["protocol"] = portB, "sctp" })), "ports[1].protocol", "invalid_format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, body := putPorts(t, h, vmID, tc.body)
			wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
			wantFieldDetail(t, body, tc.field, tc.reason)
		})
	}

	// 형식이 틀린 id는 INVALID_RESOURCE_ID다 (규약 2.1·5.3). code가 달라 다른 칸이 틀려도 id만 알린다.
	for _, id := range []string{"port-5q8w3n7l", "fwrule-7m3k9p2x"} {
		rec, body := putPorts(t, h, vmID, portsBody("192.0.2.23", portJSON(func(p map[string]any) { p["id"], p["protocol"] = id, "icmp" })))
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
		wantFieldDetail(t, body, "ports[0].id", "invalid_format")
	}
	rec, body := putPorts(t, h, "vm-k3m9x2p7q4tl", portsBody("192.0.2.23", ok))
	wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
	wantFieldDetail(t, body, "vm_id", "invalid_format")
	rec, body = putPorts(t, h, vmID, "")
	wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
	// 틀린 칸이 여럿이면 모두 알린다.
	rec, body = putPorts(t, h, vmID, portsBody("198.51.100.23", set("internal", 0)))
	wantFields(t, body, job.Field{Field: "internal_ip", Reason: "out_of_range"}, job.Field{Field: "ports[0].internal", Reason: "out_of_range"})
	wantPorts(t, gw)
}

// flakyGateway는 fail 동작(ports·add·delete)을 failAt번째 불렀을 때 실패하는 게이트웨이다.
type flakyGateway struct {
	*gateway.Fake
	fail          string
	calls, failAt int
}

func (f *flakyGateway) hit(op string) error {
	if op != f.fail {
		return nil
	}
	if f.calls++; f.calls == f.failAt {
		return &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
	}
	return nil
}

func (f *flakyGateway) Ports(ctx context.Context) ([]gateway.PortRule, error) {
	if err := f.hit("ports"); err != nil {
		return nil, err
	}
	return f.Fake.Ports(ctx)
}

func (f *flakyGateway) AddPort(ctx context.Context, r gateway.PortRule) error {
	if err := f.hit("add"); err != nil {
		return err
	}
	return f.Fake.AddPort(ctx, r)
}

func (f *flakyGateway) DeletePort(ctx context.Context, r gateway.PortRule) error {
	if err := f.hit("delete"); err != nil {
		return err
	}
	return f.Fake.DeletePort(ctx, r)
}

func TestSyncPortsGatewayFails(t *testing.T) {
	full, empty := portsBody("192.0.2.23", specPorts...), portsBody("192.0.2.23")
	for _, tc := range []struct {
		fail         string
		failAt       int
		before, body string             // before는 실패하기 전에 맞춰 둘 본문이다. fail 동작을 부르지 않는다
		left         []gateway.PortRule // 실패한 뒤 게이트웨이에 남은 규칙
		added, gone  int                // 같은 본문을 다시 보냈을 때
	}{
		{"ports", 1, "", full, nil, 2, 0},
		{"add", 2, "", full, specPortState[:1], 1, 0},
		// 지우지 못한 규칙은 남는다. 다시 보내면 지운다.
		{"delete", 1, full, empty, specPortState, 0, 2},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			g := &flakyGateway{Fake: gateway.NewFake(), fail: tc.fail, failAt: tc.failAt}
			h := portsAPI(g)
			if tc.before != "" {
				rec, body := putPorts(t, h, vmID, tc.before)
				wantSynced(t, rec, body, 2, 0)
			}
			// 반영에 실패하면 2xx가 아닌 상태로 답한다. 같은 본문을 다시 보내면 나머지가 맞춰진다.
			rec, body := putPorts(t, h, vmID, tc.body)
			wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
			wantPorts(t, g, tc.left...)
			rec, body = putPorts(t, h, vmID, tc.body)
			wantSynced(t, rec, body, tc.added, tc.gone)
		})
	}
}

// gatedPorts는 규칙 조회를 open이 닫힐 때까지 붙잡는 게이트웨이다. ctx가 끝나도 놓지 않는다 (느린 게이트웨이).
type gatedPorts struct {
	*gateway.Fake
	open chan struct{}
}

func (g gatedPorts) Ports(ctx context.Context) ([]gateway.PortRule, error) {
	<-g.open
	return g.Fake.Ports(ctx)
}

func TestSyncPortsSameExternalAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := gateway.NewFake()
		g := gatedPorts{Fake: fake, open: make(chan struct{})}
		h := portsAPI(g)
		rule := `{"id":"` + portA + `","external":40001,"internal":22,"protocol":"tcp"}`
		mine := putAsync(h, portsPath(vmID), portsBody("192.0.2.23", rule))
		synctest.Wait()
		theirs := putAsync(h, portsPath(otherVM), portsBody("192.0.2.24", strings.Replace(rule, portA, portC, 1)))
		synctest.Wait()

		// 두 VM이 같은 외부 포트를 한꺼번에 보내도 하나만 들어간다. 둘 다 빈 게이트웨이를 읽고 넣으면 둘 다 200이 된다.
		close(g.open)
		synctest.Wait()
		if mine.rec.Code != http.StatusOK || theirs.rec.Code != http.StatusConflict || !strings.Contains(theirs.rec.Body.String(), "PORT_TAKEN") {
			t.Fatalf("first %d %s, second %d %s; want 200 then 409 PORT_TAKEN", mine.rec.Code, mine.rec.Body, theirs.rec.Code, theirs.rec.Body)
		}
		wantPorts(t, fake, gateway.PortRule{ID: portA, VM: vmID, External: 40001, Internal: 22, Protocol: "tcp", InternalIP: vmIP})
	})
}

func TestSyncPortsWaitingTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := gatedPorts{Fake: gateway.NewFake(), open: make(chan struct{})}
		h := portsAPI(g)
		first := putAsync(h, portsPath(vmID), portsBody("192.0.2.23"))
		synctest.Wait()

		// 앞 요청이 끝나지 않으면 기다리다 8초 안에 504로 답한다 (규약 6장).
		start := time.Now()
		rec, body := putPorts(t, h, vmID, portsBody("192.0.2.23"))
		if elapsed := time.Since(start); elapsed >= 8*time.Second {
			t.Fatalf("took %v, contract 6 requires under 8s", elapsed)
		}
		wantError(t, rec, body, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", true)
		close(g.open)
		synctest.Wait()
		if !first.finished() {
			t.Fatal("first request did not finish after the gateway answered")
		}
	})
}

func TestSyncPortsClearOutsideRange(t *testing.T) {
	gw := gateway.NewFake()
	rec, body := putPorts(t, portsAPI(gw), vmID, portsBody("192.0.2.23", specPorts...))
	wantSynced(t, rec, body, 2, 0)

	// 엔진의 내부 대역 설정이 바뀐 뒤에 VM을 지워도 그 VM의 규칙은 지워진다. 남으면 그 IP를 다시 받은 VM의 포트가 열린다.
	moved := api.New(api.Config{Secret: secret, Fake: true, Jobs: job.NewManager(time.Now), Ports: ports.New(gw, netip.MustParsePrefix("198.51.100.0/24"))})
	rec, body = putPorts(t, moved, vmID, portsBody("192.0.2.23"))
	wantSynced(t, rec, body, 0, 2)
	wantPorts(t, gw)
	// 넣을 규칙이 있으면 대역 밖은 여전히 400이다.
	rec, body = putPorts(t, moved, vmID, portsBody("192.0.2.23", specPorts...))
	wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
	wantFieldDetail(t, body, "internal_ip", "out_of_range")
}
