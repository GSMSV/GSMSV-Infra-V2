package job

import (
	"context"
	"errors"
	"maps"
	"sync"
	"time"
)

// retention은 끝난 작업을 남겨 두는 시간이다 (규약 4.2: 끝난 뒤 1시간 이상).
const retention = time.Hour

var (
	// ErrKeyReused는 같은 멱등 키에 다른 요청이 왔다는 뜻이다.
	ErrKeyReused = errors.New("job: idempotency key reused with a different request")
	// ErrResourceBusy는 그 자원에 아직 끝나지 않은 작업이 있다는 뜻이다.
	ErrResourceBusy = errors.New("job: resource has an unfinished job")
)

// Manager는 모든 작업 상태의 주인이다. 상태는 Manager 메서드로만 바뀐다.
type Manager struct {
	now  func() time.Time
	mu   sync.Mutex
	jobs map[string]*entry // job id → 작업
	keys map[string]*entry // 멱등 키 → 작업
}

type entry struct {
	job         Job
	key         string
	fingerprint string
	spec        Spec
	cancel      context.CancelFunc
	// canceling은 실행 중에 취소를 받았다는 뜻이다. 지금 단계가 끝나면 멈춘다.
	canceling bool
}

// NewManager는 빈 Manager를 만든다. now는 지금 시각을 준다 (보통 time.Now).
func NewManager(now func() time.Time) *Manager {
	return &Manager{now: now, jobs: map[string]*entry{}, keys: map[string]*entry{}}
}

// Submit은 작업을 접수하고 뒤에서 실행한다. 같은 key·같은 fingerprint면 새로 실행하지 않고
// 처음 작업을 준다. 같은 key에 fingerprint가 다르면 ErrKeyReused, 같은 자원에 끝나지 않은
// 작업이 있으면 ErrResourceBusy다.
func (m *Manager) Submit(key, fingerprint string, spec Spec) (Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now().UTC()
	for id, e := range m.jobs {
		if e.job.Status.done() && now.Sub(e.job.UpdatedAt) > retention {
			delete(m.jobs, id)
			delete(m.keys, e.key)
		}
	}

	if e, ok := m.keys[key]; ok {
		if e.fingerprint != fingerprint {
			return Job{}, ErrKeyReused
		}
		return e.job, nil
	}
	for _, e := range m.jobs {
		if e.job.ResourceID == spec.ResourceID && !e.job.Status.done() {
			return Job{}, ErrResourceBusy
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	e := &entry{
		job: Job{
			ID:         NewID("job-"),
			Type:       spec.Type,
			ResourceID: spec.ResourceID,
			Status:     StatusQueued,
			Stage:      "queued",
			CreatedAt:  now,
			UpdatedAt:  now,
		},
		key:         key,
		fingerprint: fingerprint,
		spec:        spec,
		cancel:      cancel,
	}
	m.jobs[e.job.ID] = e
	m.keys[key] = e
	go m.run(ctx, e)
	return e.job, nil
}

// Get은 작업의 지금 상태를 준다.
func (m *Manager) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	return e.job, true
}

// Cancel은 작업을 취소한다. queued면 바로 canceled, running이면 지금 단계가 끝난 뒤
// 정리하고 canceled가 된다. 끝난 작업은 바꾸지 않는다. 여러 번 불러도 같다.
func (m *Manager) Cancel(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	switch e.job.Status {
	case StatusQueued:
		e.cancel()
		e.job.Status, e.job.UpdatedAt = StatusCanceled, m.now().UTC()
	case StatusRunning:
		e.canceling = true
	}
	return e.job, true
}

func (m *Manager) run(ctx context.Context, e *entry) {
	defer e.cancel()
	for _, s := range e.spec.Steps {
		if !m.enter(e, s.Stage) {
			m.finish(e, StatusCanceled, nil)
			return
		}
		if err := s.Run(ctx); err != nil {
			m.finish(e, StatusFailed, err)
			return
		}
	}
	m.finish(e, StatusSucceeded, nil)
}

// enter는 다음 단계로 넘어간다. 작업이 이미 끝났거나 취소를 받았으면 넘어가지 않는다.
func (m *Manager) enter(e *entry, stage string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.job.Status.done() || e.canceling {
		return false
	}
	e.job.Stage, e.job.Status, e.job.UpdatedAt = stage, StatusRunning, m.now().UTC()
	if stage == "queued" {
		e.job.Status = StatusQueued
	}
	return true
}

// finish는 작업을 끝낸다. failed·canceled면 먼저 Cleanup을 돌린다.
// 대기 중에 취소돼 이미 끝난 작업은 정리할 것이 없으므로 그대로 둔다.
func (m *Manager) finish(e *entry, status Status, cause error) {
	m.mu.Lock()
	done := e.job.Status.done()
	m.mu.Unlock()
	if done {
		return
	}

	var jerr *Error
	if cause != nil {
		var src *Error
		if !errors.As(cause, &src) {
			src = &Error{Code: "INTERNAL"}
		}
		jerr = &Error{Code: src.Code, Retryable: src.Retryable, Details: maps.Clone(src.Details)}
	}
	if status != StatusSucceeded && e.spec.Cleanup != nil && e.spec.Cleanup(context.Background()) != nil {
		if jerr == nil {
			// 취소 중 정리 실패: 만들다 만 것이 남았다는 것을 Server가 알아야 해서 failed로 끝낸다.
			status, jerr = StatusFailed, &Error{Code: "INTERNAL"}
		}
		if jerr.Details == nil {
			jerr.Details = map[string]any{}
		}
		jerr.Details["cleanup"] = "failed"
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// 정리하는 동안 대기 중 취소가 먼저 끝냈을 수 있다.
	if e.job.Status.done() {
		return
	}
	e.job.Status, e.job.Error, e.job.UpdatedAt = status, jerr, m.now().UTC()
}
