package resourceid_test

import (
	"testing"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/resourceid"
)

// 경우는 상수 값 6장의 표에서 옮겼다 (각 저장소의 파서 테스트는 그 목록을 그대로 쓴다).
func TestIsVM(t *testing.T) {
	for id, want := range map[string]bool{
		"vm-k3m9x2p7q4ta":   true,
		"VM-k3m9x2p7q4ta":   false, // 대문자
		"vm-k3m9x2p7q4tl":   false, // l은 쓰지 않는 글자
		"vm-k3m9x2p7":       false, // 12자가 아니다
		"k3m9x2p7q4ta":      false, // 접두사가 없다
		"vm_k3m9x2p7q4ta":   false, // 구분자는 하이픈이다
		"snap-7qz3m8k2":     false, // VM이 아닌 자원
		"vm-k3m9x2p7q4ta\n": false, // 끝에 줄바꿈
		"":                  false,
	} {
		if got := resourceid.IsVM(id); got != want {
			t.Errorf("IsVM(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestIsSnap(t *testing.T) {
	for id, want := range map[string]bool{
		"snap-7qz3m8k2":   true,
		"snap-7qz3m8kl":   false, // l은 쓰지 않는 글자
		"snap-7qz3m8k":    false, // 8자가 아니다
		"before-upgrade":  false, // Proxmox에서 직접 만든 이름
		"vm-k3m9x2p7q4ta": false, // 스냅샷이 아닌 자원
		"":                false,
	} {
		if got := resourceid.IsSnap(id); got != want {
			t.Errorf("IsSnap(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestIsFirewallRule(t *testing.T) {
	for id, want := range map[string]bool{
		"fwrule-7m3k9p2x":   true,
		"fwrule-7m3k9p2l":   false, // l은 쓰지 않는 글자
		"fwrule-7m3k9p2":    false, // 8자가 아니다
		"fwrule-7m3k9p2x\n": false, // 끝에 줄바꿈
		"snap-7qz3m8k2":     false, // 방화벽 규칙이 아닌 자원
		"":                  false,
	} {
		if got := resourceid.IsFirewallRule(id); got != want {
			t.Errorf("IsFirewallRule(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestIsPort(t *testing.T) {
	for id, want := range map[string]bool{
		"port-5q8w3n7z":   true,
		"port-5q8w3n7l":   false, // l은 쓰지 않는 글자
		"port-5q8w3n7":    false, // 8자가 아니다
		"port-5q8w3n7z\n": false, // 끝에 줄바꿈
		"fwrule-7m3k9p2x": false, // 포트포워딩이 아닌 자원
		"":                false,
	} {
		if got := resourceid.IsPort(id); got != want {
			t.Errorf("IsPort(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestIsDomain(t *testing.T) {
	for id, want := range map[string]bool{
		"domain-4k8m2q9t":   true,
		"domain-4k8m2q9l":   false, // l은 쓰지 않는 글자
		"domain-4k8m2q9":    false, // 8자가 아니다
		"domain-4k8m2q9t\n": false, // 끝에 줄바꿈
		"port-5q8w3n7z":     false, // 도메인 연결이 아닌 자원
		"":                  false,
	} {
		if got := resourceid.IsDomain(id); got != want {
			t.Errorf("IsDomain(%q) = %v, want %v", id, got, want)
		}
	}
}
