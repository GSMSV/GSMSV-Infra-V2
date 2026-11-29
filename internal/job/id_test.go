package job_test

import (
	"regexp"
	"testing"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
)

func TestNewID(t *testing.T) {
	// 계약의 자원 id 정규식과 같은 글자 집합이다.
	format := regexp.MustCompile(`^job-[0-9a-hjkmnp-tv-z]{12}$`)
	a, b := job.NewID("job-"), job.NewID("job-")
	if !format.MatchString(a) || !format.MatchString(b) {
		t.Fatalf("NewID = %q, %q; want %s", a, b, format)
	}
	if a == b {
		t.Fatalf("NewID returned the same id twice: %q", a)
	}
}
