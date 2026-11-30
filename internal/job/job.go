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
// API는 이 값을 그 code의 오류 본문으로 답한다.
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

// Spec은 작업 하나의 내용이다.
type Spec struct {
	Type       string
	ResourceID string
	Steps      []Step
	// Cleanup은 실패하거나 실행 중에 취소됐을 때 만들다 만 것을 지운다. 정리할 것이 없으면 nil이다.
	Cleanup func(ctx context.Context) error
}

// Step은 작업의 단계 하나다. Stage가 "queued"인 동안 작업은 queued 상태이고, 그 밖의 단계는 running이다.
type Step struct {
	Stage string
	Run   func(ctx context.Context) error
}
