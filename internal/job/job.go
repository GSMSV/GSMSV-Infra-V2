package job

import (
	"context"
	"errors"
	"time"
)

// Status는 작업 상태다. queued → running → succeeded / failed / canceled이고, 끝난 상태는 바뀌지 않는다.
type Status string

const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusSucceeded Status = "succeeded"
	StatusFailed    Status = "failed"
	StatusCanceled  Status = "canceled"
)

func (s Status) done() bool {
	return s == StatusSucceeded || s == StatusFailed || s == StatusCanceled
}

// Job은 바깥에 주는 작업 상태의 복사본이다. 칸은 내부 API 명세의 Job과 같다.
type Job struct {
	ID            string    `json:"job_id"`
	Type          string    `json:"type"`
	ResourceID    string    `json:"resource_id"`
	Status        Status    `json:"status"`
	Stage         string    `json:"stage"`
	QueuePosition int       `json:"queue_position"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	// Error는 failed일 때만 있다.
	Error *Error `json:"error"`
}

// Error는 규약 5.3의 code를 담은 오류다. 단계가 이 값을 돌려주면 작업이 그 code로 실패하고,
// API는 이 값을 그 code의 오류 본문으로 답한다. 작업 오류의 Retryable은 code로 정해진다.
type Error struct {
	Code      string         `json:"code"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Code }

// Field는 잘못된 입력 칸 하나다. 웹 API 오류의 details.fields[](FieldErrorDetail)와 같은 모양이다 (규약 5.1).
type Field struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// Invalid는 잘못된 입력 칸들을 details.fields[]에 담은 오류다.
func Invalid(code string, fields ...Field) *Error {
	return &Error{Code: code, Details: map[string]any{"fields": fields}}
}

// Cause는 err를 바깥에 알릴 오류로 바꾼다. *Error는 그대로, 시간 초과는 UPSTREAM_TIMEOUT, 그 밖은 INTERNAL이다.
func Cause(err error) *Error {
	var e *Error
	switch {
	case errors.As(err, &e):
		return e
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{Code: "UPSTREAM_TIMEOUT"}
	}
	return &Error{Code: "INTERNAL"}
}

// retryable은 규약 5.2를 따른다. 그대로 다시 보내도 되는 실패는 503·504의 code뿐이다.
func retryable(code string) bool {
	return code == "UPSTREAM_UNAVAILABLE" || code == "UPSTREAM_TIMEOUT"
}

// Spec은 작업 하나의 내용이다.
type Spec struct {
	Type       string
	ResourceID string
	// Target은 이 작업이 바꾸는 자원이다. 같은 Target에 끝나지 않은 작업이 있으면 접수하지 않는다.
	// 비어 있으면 ResourceID다. 스냅샷 만들기·지우기는 ResourceID가 스냅샷이고 Target이 VM이다.
	Target string
	// Line이 같은 작업끼리는 첫 단계를 접수 순서대로 하나씩 한다. 비어 있으면 기다리지 않는다.
	// 줄에서 기다리는 동안 작업은 queued이고, queue_position은 줄에서 앞에 선 작업 수다.
	Line  string
	Steps []Step
	// Precheck는 접수 직전에 요청 ctx로 하는 동기 검사다. 오류면 접수하지 않고 그 오류를 돌려준다.
	// 같은 키 재전송과 끝나지 않은 작업 검사보다 뒤에 돈다.
	Precheck func(ctx context.Context) error
	// Cleanup은 실패하거나 실행 중에 취소됐을 때 만들다 만 것을 지운다. 정리할 것이 없으면 nil이다.
	Cleanup func(ctx context.Context) error
}

// Step은 작업의 단계 하나다. 단계에 들어서면 작업은 running이다.
type Step struct {
	Stage string
	Run   func(ctx context.Context) error
}
