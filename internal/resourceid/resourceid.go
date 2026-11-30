package resourceid

import "regexp"

// vmPattern은 내부 API 명세의 VmId 정규식이다. [0-9a-hjkmnp-tv-z]는 상수 값 1장의 글자 32개다.
var vmPattern = regexp.MustCompile(`^vm-[0-9a-hjkmnp-tv-z]{12}$`)

// IsVM은 id가 VM 자원 id(vm-…) 형식인지 본다.
func IsVM(id string) bool { return vmPattern.MatchString(id) }
