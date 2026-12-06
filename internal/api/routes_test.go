package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/api"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/caddy"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/routes"
)

// domainA는 명세 syncHttpsRoutes 예시의 라우트 id다.
const (
	domainA = "domain-4k8m2q9t"
	domainB = "domain-7x2c9v5b"
)

// specRoute는 명세 예시의 라우트가 Caddy에 들어간 모양이다.
var specRoute = caddy.Route{ID: domainA, Host: "my-app.example.com", Upstream: netip.MustParseAddrPort("192.0.2.23:8080")}

func routesAPI(c caddy.Client) http.Handler {
	return api.New(api.Config{Secret: secret, Fake: true, Jobs: job.NewManager(time.Now), Routes: routes.New(c)})
}

// routeJSON은 명세 예시 라우트에 change를 한 JSON이다.
func routeJSON(change func(r map[string]any)) string {
	r := map[string]any{"id": domainA, "host": "my-app.example.com", "upstream": "192.0.2.23:8080"}
	if change != nil {
		change(r)
	}
	out, _ := json.Marshal(r)
	return string(out)
}

func routesBody(rs ...string) string { return fmt.Sprintf(`{"routes":[%s]}`, strings.Join(rs, ",")) }

func putRoutes(t *testing.T, h http.Handler, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	return send(t, h, "PUT", "/https/routes", authed(nil), body)
}

// wantRoutes는 200 RouteSyncResult로 답했고 Caddy 사용자 라우트가 순서까지 want인지 확인한다.
func wantRoutes(t *testing.T, rec *httptest.ResponseRecorder, body map[string]any, c *caddy.Fake, want ...caddy.Route) {
	t.Helper()
	if rec.Code != http.StatusOK || !reflect.DeepEqual(body, map[string]any{"applied": true}) {
		t.Fatalf("got %d %v, want 200 {applied: true}", rec.Code, body)
	}
	if got := c.Routes(); len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
		t.Fatalf("caddy routes = %+v, want %+v", got, want)
	}
}

func TestSyncRoutes(t *testing.T) {
	c := caddy.NewFake()
	h := routesAPI(c)
	rec, body := putRoutes(t, h, routesBody(routeJSON(nil)))
	wantRoutes(t, rec, body, c, specRoute)
	rec, body = putRoutes(t, h, routesBody(routeJSON(nil)))
	wantRoutes(t, rec, body, c, specRoute)

	// 목록 순서대로 둔다. 같은 id가 또 오면 첫 라우트만 쓴다.
	other := routeJSON(func(r map[string]any) {
		r["id"], r["host"], r["upstream"] = domainB, "api.example.com", "[2001:db8::7]:443"
	})
	dup := routeJSON(func(r map[string]any) { r["host"] = "dup.example.com" })
	rec, body = putRoutes(t, h, routesBody(other, routeJSON(nil), dup))
	wantRoutes(t, rec, body, c, caddy.Route{ID: domainB, Host: "api.example.com", Upstream: netip.MustParseAddrPort("[2001:db8::7]:443")}, specRoute)

	// 빈 목록이면 사용자 라우트를 모두 뺀다.
	rec, body = putRoutes(t, h, routesBody())
	wantRoutes(t, rec, body, c)
}

func TestSyncRoutesRejects(t *testing.T) {
	c := caddy.NewFake()
	h := routesAPI(c)
	putRoutes(t, h, routesBody(routeJSON(nil)))
	set := func(k string, v any) string { return routeJSON(func(r map[string]any) { r[k] = v }) }
	drop := func(k string) string { return routeJSON(func(r map[string]any) { delete(r, k) }) }
	for _, tc := range []struct {
		name, body, field, reason string
	}{
		{"no routes", `{}`, "routes", "required"},
		// 칸 이름은 대소문자까지 같아야 한다. 다른 이름은 모르는 칸이라 무시하고, 그러면 routes가 없다 (규약 2장).
		{"upper case name", `{"ROUTES":[]}`, "routes", "required"},
		{"null routes", `{"routes":null}`, "routes", "required"},
		{"no id", routesBody(drop("id")), "routes[0].id", "required"},
		{"no host", routesBody(drop("host")), "routes[0].host", "required"},
		{"upper case host", routesBody(set("host", "My-App.example.com")), "routes[0].host", "invalid_format"},
		{"wildcard host", routesBody(set("host", "*.example.com")), "routes[0].host", "invalid_format"},
		{"single label", routesBody(set("host", "localhost")), "routes[0].host", "invalid_format"},
		{"ip host", routesBody(set("host", "192.0.2.23")), "routes[0].host", "invalid_format"},
		{"trailing dot", routesBody(set("host", "my-app.example.com.")), "routes[0].host", "invalid_format"},
		{"leading hyphen", routesBody(set("host", "-app.example.com")), "routes[0].host", "invalid_format"},
		{"label too long", routesBody(set("host", strings.Repeat("a", 64)+".example.com")), "routes[0].host", "invalid_format"},
		{"host too long", routesBody(set("host", strings.Repeat(strings.Repeat("a", 63)+".", 4)+"com")), "routes[0].host", "invalid_format"},
		{"host with path", routesBody(set("host", "my-app.example.com/admin")), "routes[0].host", "invalid_format"},
		{"host with newline", routesBody(set("host", "my-app.example.com\n")), "routes[0].host", "invalid_format"},
		{"no upstream", routesBody(drop("upstream")), "routes[0].upstream", "required"},
		{"upstream without port", routesBody(set("upstream", "192.0.2.23")), "routes[0].upstream", "invalid_format"},
		{"upstream by name", routesBody(set("upstream", "web:8080")), "routes[0].upstream", "invalid_format"},
		{"upstream with zone", routesBody(set("upstream", "[fe80::1%eth0]:8080")), "routes[0].upstream", "invalid_format"},
		{"upstream port too big", routesBody(set("upstream", "192.0.2.23:65536")), "routes[0].upstream", "invalid_format"},
		{"upstream port zero", routesBody(set("upstream", "192.0.2.23:0")), "routes[0].upstream", "out_of_range"},
		{"loopback upstream", routesBody(set("upstream", "127.0.0.1:2019")), "routes[0].upstream", "out_of_range"},
		{"mapped loopback upstream", routesBody(set("upstream", "[::ffff:127.0.0.1]:2019")), "routes[0].upstream", "out_of_range"},
		{"ipv6 loopback upstream", routesBody(set("upstream", "[::1]:2019")), "routes[0].upstream", "out_of_range"},
		{"unspecified upstream", routesBody(set("upstream", "0.0.0.0:8080")), "routes[0].upstream", "out_of_range"},
		{"link-local upstream", routesBody(set("upstream", "169.254.169.254:80")), "routes[0].upstream", "out_of_range"},
		{"upstream as number", routesBody(set("upstream", 8080)), "routes[0].upstream", "invalid_type"},
		{"second route", routesBody(routeJSON(nil), routeJSON(func(r map[string]any) { r["id"], r["host"] = domainB, "" })), "routes[1].host", "required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, body := putRoutes(t, h, tc.body)
			wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
			wantFieldDetail(t, body, tc.field, tc.reason)
		})
	}
	// 형식이 틀린 id는 INVALID_RESOURCE_ID다 (규약 2.1·5.3). code가 달라 다른 칸이 틀려도 id만 알린다.
	for _, id := range []string{"domain-4k8m2q9l", "port-5q8w3n7z"} {
		rec, body := putRoutes(t, h, routesBody(routeJSON(func(r map[string]any) { r["id"], r["upstream"] = id, "" })))
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_RESOURCE_ID", false)
		wantFieldDetail(t, body, "routes[0].id", "invalid_format")
	}
	// JSON 값 하나가 아니면 칸을 가리킬 수 없는 400이다.
	for _, b := range []string{`{"routes":[]} x`, `{"routes":[]}{"routes":[]}`, `{"routes":[],"routes":[]}`} {
		rec, body := putRoutes(t, h, b)
		wantError(t, rec, body, http.StatusBadRequest, "INVALID_REQUEST", false)
	}
	// 틀린 칸이 여럿이면 모두 알리고, 거절하면 이전 라우트가 그대로다.
	rec, body := putRoutes(t, h, routesBody(routeJSON(func(r map[string]any) { r["id"], r["upstream"] = "", "192.0.2.23:0" })))
	wantFields(t, body, job.Field{Field: "routes[0].id", Reason: "required"}, job.Field{Field: "routes[0].upstream", Reason: "out_of_range"})
	if got := c.Routes(); !reflect.DeepEqual(got, []caddy.Route{specRoute}) || rec.Code != http.StatusBadRequest {
		t.Fatalf("after rejects: %d, routes %+v, want the previous route kept", rec.Code, got)
	}
}

// gatedRoutes는 라우트 바꾸기를 open이 닫힐 때까지 붙잡는 Caddy다. ctx가 끝나도 놓지 않고, 들어온 횟수를 entered에 남긴다.
type gatedRoutes struct {
	*caddy.Fake
	open    chan struct{}
	entered chan struct{}
}

func (g gatedRoutes) SetRoutes(ctx context.Context, rs []caddy.Route) error {
	g.entered <- struct{}{}
	<-g.open
	return g.Fake.SetRoutes(ctx, rs)
}

func TestSyncRoutesOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := gatedRoutes{Fake: caddy.NewFake(), open: make(chan struct{}), entered: make(chan struct{}, 10)}
		h := routesAPI(g)
		first := putAsync(h, "/https/routes", routesBody(routeJSON(nil)))
		synctest.Wait()

		// 앞 요청이 Caddy를 바꾸는 동안 다음 요청은 Caddy에 들어가지 않고 기다리다, 8초 안에 504로 답한다 (규약 4.1·6장).
		start := time.Now()
		rec, body := putRoutes(t, h, routesBody())
		if elapsed := time.Since(start); elapsed >= 8*time.Second {
			t.Fatalf("took %v, contract 6 requires under 8s", elapsed)
		}
		wantError(t, rec, body, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", true)
		if len(g.entered) != 1 {
			t.Fatalf("SetRoutes entered %d times, want only the first request", len(g.entered))
		}
		close(g.open)
		synctest.Wait()
		if !first.finished() || first.rec.Code != http.StatusOK {
			t.Fatalf("first: done %v, %d, want 200", first.finished(), first.rec.Code)
		}
	})
}

// failingCaddy는 라우트 바꾸기에 늘 실패하는 Caddy다. 실패하면 이전 설정이 그대로다.
type failingCaddy struct{ *caddy.Fake }

func (failingCaddy) SetRoutes(context.Context, []caddy.Route) error {
	return &job.Error{Code: "UPSTREAM_UNAVAILABLE"}
}

func TestSyncRoutesCaddyFails(t *testing.T) {
	c := caddy.NewFake()
	h := routesAPI(failingCaddy{c})
	// 반영에 실패하면 2xx가 아닌 상태로 답한다. Server는 503을 다시 보낸다 (규약 4.1·6장).
	rec, body := putRoutes(t, h, routesBody(routeJSON(nil)))
	wantError(t, rec, body, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", true)
}

func TestSyncRoutesLongList(t *testing.T) {
	// 라우트 목록은 활성 도메인 연결 전체라 VM 본문보다 훨씬 크다. 2000개는 170KB쯤이다.
	const chars = "0123456789abcdefghjkmnpqrstvwxyz"
	rs := make([]string, 2000)
	for i := range rs {
		id := []byte("domain-00000000")
		for j, k := len(id)-1, i; k > 0; j, k = j-1, k/32 {
			id[j] = chars[k%32]
		}
		rs[i] = routeJSON(func(r map[string]any) { r["id"], r["host"] = string(id), fmt.Sprintf("app-%d.example.com", i) })
	}
	c := caddy.NewFake()
	rec, body := putRoutes(t, routesAPI(c), routesBody(rs...))
	if rec.Code != http.StatusOK || len(c.Routes()) != len(rs) {
		t.Fatalf("got %d %v with %d routes in caddy, want 200 and %d routes", rec.Code, body, len(c.Routes()), len(rs))
	}
}
