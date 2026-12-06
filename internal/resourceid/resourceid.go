package resourceid

import "regexp"

// 아래 정규식은 내부 API 명세의 VmId·SnapId·FirewallRule.id·VmPortRule.id·HttpsRoute.id 정규식이다.
// [0-9a-hjkmnp-tv-z]는 상수 값 1장의 글자 32개다.
var (
	vmPattern     = regexp.MustCompile(`^vm-[0-9a-hjkmnp-tv-z]{12}$`)
	snapPattern   = regexp.MustCompile(`^snap-[0-9a-hjkmnp-tv-z]{8}$`)
	fwrulePattern = regexp.MustCompile(`^fwrule-[0-9a-hjkmnp-tv-z]{8}$`)
	portPattern   = regexp.MustCompile(`^port-[0-9a-hjkmnp-tv-z]{8}$`)
	domainPattern = regexp.MustCompile(`^domain-[0-9a-hjkmnp-tv-z]{8}$`)
)

// IsVM은 id가 VM 자원 id(vm-…) 형식인지 본다.
func IsVM(id string) bool { return vmPattern.MatchString(id) }

// IsSnap은 id가 스냅샷 자원 id(snap-…) 형식인지 본다.
func IsSnap(id string) bool { return snapPattern.MatchString(id) }

// IsFirewallRule은 id가 방화벽 규칙 자원 id(fwrule-…) 형식인지 본다.
func IsFirewallRule(id string) bool { return fwrulePattern.MatchString(id) }

// IsPort는 id가 포트포워딩 자원 id(port-…) 형식인지 본다.
func IsPort(id string) bool { return portPattern.MatchString(id) }

// IsDomain은 id가 HTTPS 도메인 연결 자원 id(domain-…) 형식인지 본다.
func IsDomain(id string) bool { return domainPattern.MatchString(id) }
