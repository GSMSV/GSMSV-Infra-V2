// Command engine은 GSMSV v2의 Go 실행 엔진이다.
// Kotlin API 서버만 부르는 내부 HTTP API를 연다.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/api"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/caddy"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/firewall"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/gateway"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/node"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/ports"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/proxmox"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/routes"
	"github.com/GSMSV/GSMSV-Infra-V2/internal/vm"
)

func main() {
	if err := run(); err != nil {
		slog.Error("engine stopped", "err", err)
		os.Exit(1)
	}
}

func run() error {
	// 공개 저장소라 주소·포트 기본값을 코드에 두지 않는다.
	addr := os.Getenv("GSMSV_INFRA_ADDR")
	if addr == "" {
		return errors.New("GSMSV_INFRA_ADDR is required")
	}
	secret := os.Getenv("GSMSV_INFRA_SHARED_SECRET")
	if secret == "" {
		return errors.New("GSMSV_INFRA_SHARED_SECRET is required")
	}
	// 내부 대역은 운영 정보라 기본값을 두지 않는다.
	internal, err := netip.ParsePrefix(os.Getenv("GSMSV_INFRA_INTERNAL_CIDR"))
	if err != nil || !internal.Addr().Is4() {
		return errors.New("GSMSV_INFRA_INTERNAL_CIDR is required as an IPv4 prefix (e.g. 192.0.2.0/24)")
	}
	// shortcut: 실제 모드 없음, 실제 Proxmox 클라이언트(계획서 ③)가 생기면 바꾼다
	if os.Getenv("GSMSV_INFRA_FAKE") != "true" {
		return errors.New("only fake mode is implemented: set GSMSV_INFRA_FAKE=true")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 포트를 먼저 잡아야 바인드 실패가 「listening」 로그 없이 바로 드러난다.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           fakeHandler(secret, internal.Masked()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	slog.Info("engine listening", "addr", ln.Addr().String())

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	// 처리 중인 HTTP 요청만 기다린다. 작업 상태는 휘발성이고 Kotlin이 실제 상태로 복구한다.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// fakeNodes는 가짜 모드가 맡는 Proxmox 노드다. 이름은 명세 예시를 따랐다.
var fakeNodes = []string{"node-a", "node-b"}

// fakeStepDelay는 가짜 Proxmox 동작 하나가 걸리는 시간이다. 작업 조회에서 단계가 바뀌는 것이 보일 만큼만 둔다 (규약 9장).
const fakeStepDelay = time.Second

// fakeHandler는 가짜 모드의 내부 API다. 가짜 외부 시스템은 언제나 닿는다.
func fakeHandler(secret string, internal netip.Prefix) http.Handler {
	up := func(context.Context) error { return nil }
	jobs := job.NewManager(time.Now)
	px := proxmox.NewFake(fakeStepDelay, fakeNodes...)
	vms := vm.New(px, jobs, internal)
	return api.New(api.Config{
		Secret:   secret,
		BootID:   job.NewID("boot-"),
		Checks:   map[string]func(context.Context) error{"proxmox": up, "gateway": up, "caddy": up, "kubernetes": up},
		Fake:     true,
		Jobs:     jobs,
		VMs:      vms,
		Nodes:    node.New(px, vms.CloneQueue, time.Now),
		Firewall: firewall.New(px, jobs),
		Ports:    ports.New(gateway.NewFake(), internal),
		Routes:   routes.New(caddy.NewFake()),
	})
}
