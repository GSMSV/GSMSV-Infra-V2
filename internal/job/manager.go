package job

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

// retention은 끝난 작업을 남겨 두는 시간이다 (규약 4.2: 끝난 뒤 1시간 이상).
const retention = time.Hour

var (
	// ErrKeyReused는 같은 멱등 키에 다른 요청이 왔다는 뜻이다 (규약 4.3).
	ErrKeyReused = &Error{Code: "IDEMPOTENCY_KEY_REUSED"}
	// ErrResourceBusy는 그 자원에 아직 끝나지 않은 작업이 있다는 뜻이다.
	ErrResourceBusy = &Error{Code: "INVALID_STATE"}
)

// Manager는 모든 작업 상태의 주인이다. 상태는 Manager 메서드로만 바뀐다.
type Manager struct {
	now   func() time.Time
	mu    sync.Mutex
	jobs  map[string]*entry   // job id → 작업
	keys  map[string]*entry   // 멱등 키 → 작업
	lines map[string][]*entry // 줄 이름 → 줄에 선 작업. [0]이 지금 첫 단계를 하는 작업이다
}

type entry struct {
	job         Job
	key         string
	fingerprint string
	spec        Spec
	cancel      context.CancelFunc
	// canceling은 실행 중에 취소를 받았다는 뜻이다. 지금 단계가 끝나면 멈춘다.
	canceling bool
	// turn은 첫 단계를 해도 될 차례가 오면 닫힌다.
	turn chan struct{}
}

// NewManager는 빈 Manager를 만든다. now는 지금 시각을 준다 (보통 time.Now).
func NewManager(now func() time.Time) *Manager {
	return &Manager{now: now, jobs: map[string]*entry{}, keys: map[string]*entry{}, lines: map[string][]*entry{}}
}

// Submit은 작업을 접수하고 뒤에서 실행한다. 같은 key·같은 fingerprint면 새로 실행하지 않고
// 처음 작업을 준다. 같은 key에 fingerprint가 다르면 ErrKeyReused, 같은 Target에 끝나지 않은
// 작업이 있으면 ErrResourceBusy, 그다음 spec.Precheck가 실패하면 그 오류다.
// 작업은 ctx의 값을 물려받지만 ctx가 끝나도 멈추지 않는다.
func (m *Manager) Submit(ctx context.Context, key, fingerprint string, spec Spec) (Job, error) {
	if spec.Target == "" {
		spec.Target = spec.ResourceID
	}
	m.mu.Lock()
	j, found, err := m.prior(key, fingerprint, spec.Target)
	m.mu.Unlock()
	if found || err != nil {
		return j, err
	}
	// Proxmox를 부를 수 있어서 잠금 밖에서 한다.
	if spec.Precheck != nil {
		if err := spec.Precheck(ctx); err != nil {
			return Job{}, err
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// 검사하는 동안 같은 키나 같은 자원의 요청이 먼저 접수됐을 수 있다.
	if j, found, err := m.prior(key, fingerprint, spec.Target); found || err != nil {
		return j, err
	}
	now := m.now().UTC()
	jctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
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
		turn:        make(chan struct{}),
	}
	m.jobs[e.job.ID] = e
	m.keys[key] = e
	if spec.Line != "" {
		m.lines[spec.Line] = append(m.lines[spec.Line], e)
	}
	if spec.Line == "" || len(m.lines[spec.Line]) == 1 {
		close(e.turn)
	}
	go m.run(jctx, e)
	return m.view(e), nil
}

// prior는 key로 먼저 받은 작업(found)이나 접수를 막는 오류를 준다. 오래된 작업도 여기서 지운다.
// m.mu를 쥐고 부른다.
func (m *Manager) prior(key, fingerprint, target string) (Job, bool, error) {
	now := m.now().UTC()
	for id, e := range m.jobs {
		if e.job.Status.done() && now.Sub(e.job.UpdatedAt) > retention {
			delete(m.jobs, id)
			delete(m.keys, e.key)
		}
	}
	if e, ok := m.keys[key]; ok {
		if e.fingerprint != fingerprint {
			return Job{}, false, ErrKeyReused
		}
		return m.view(e), true, nil
	}
	for _, e := range m.jobs {
		if e.spec.Target == target && !e.job.Status.done() {
			return Job{}, false, ErrResourceBusy
		}
	}
	return Job{}, false, nil
}

// Unfinished는 resourceID에 끝나지 않은 작업이 있는지 본다. types를 주면 그 종류의 작업만 본다.
func (m *Manager) Unfinished(resourceID string, types ...string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.jobs {
		if e.job.ResourceID == resourceID && !e.job.Status.done() && (len(types) == 0 || slices.Contains(types, e.job.Type)) {
			return true
		}
	}
	return false
}

// Waiting은 이름이 prefix로 시작하는 줄들에서 차례를 기다리는 작업 수다.
// 줄마다 맨 앞([0], 지금 첫 단계를 하는 작업)은 세지 않는다.
func (m *Manager) Waiting(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for name, line := range m.lines {
		if strings.HasPrefix(name, prefix) {
			n += len(line) - 1
		}
	}
	return n
}

// view는 바깥에 줄 작업 복사본이다. queued면 queue_position을 지금 줄 위치로 채운다. m.mu를 쥐고 부른다.
func (m *Manager) view(e *entry) Job {
	j := e.job
	if j.Status == StatusQueued {
		j.QueuePosition = max(0, slices.Index(m.lines[e.spec.Line], e))
	}
	return j
}

// Get은 작업의 지금 상태를 준다.
func (m *Manager) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	return m.view(e), true
}

// Cancel은 작업을 취소한다. queued면 바로 canceled, running이면 지금 단계가 끝난 뒤
// 정리하고 canceled가 된다. 마지막 단계였고 되돌릴 것(Cleanup)이 없으면 일이 이미 다 됐으므로 succeeded다.
// 끝난 작업은 바꾸지 않는다. 여러 번 불러도 같다.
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
		m.leaveLocked(e)
		e.job.Status, e.job.UpdatedAt = StatusCanceled, m.now().UTC()
	case StatusRunning:
		e.canceling = true
	}
	return m.view(e), true
}

func (m *Manager) run(ctx context.Context, e *entry) {
	defer e.cancel()
	defer m.leave(e)
	select {
	case <-e.turn:
	case <-ctx.Done():
		// 줄에서 기다리다 취소됐다. Cancel이 이미 끝냈다.
		return
	}
	for i, s := range e.spec.Steps {
		if !m.enter(e, s.Stage) {
			m.finish(e, StatusCanceled, nil)
			return
		}
		err := call(ctx, s.Run, "job_id", e.job.ID, "stage", s.Stage)
		if i == 0 {
			m.leave(e)
		}
		if err != nil {
			m.finish(e, StatusFailed, err)
			return
		}
	}
	m.finish(e, StatusSucceeded, nil)
}

// call은 f를 부르고, f가 panic하면 오류로 바꾼다. 단계 하나의 panic이 엔진 전체를 죽이지 않게 한다.
func call(ctx context.Context, f func(context.Context) error, logAttrs ...any) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("job function panicked", append(logAttrs, "panic", r, "stack", string(debug.Stack()))...)
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return f(ctx)
}

func (m *Manager) leave(e *entry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.leaveLocked(e)
}

// leaveLocked는 e를 줄에서 빼고, 줄 맨 앞이 바뀌었으면 새 맨 앞에 차례를 준다. 여러 번 불러도 같다.
func (m *Manager) leaveLocked(e *entry) {
	line := m.lines[e.spec.Line]
	i := slices.Index(line, e)
	if i < 0 {
		return
	}
	line = slices.Delete(line, i, i+1)
	if len(line) == 0 {
		delete(m.lines, e.spec.Line)
		return
	}
	m.lines[e.spec.Line] = line
	if i == 0 {
		close(line[0].turn)
	}
}

// enter는 다음 단계로 넘어간다. 작업이 이미 끝났거나 취소를 받았으면 넘어가지 않는다.
func (m *Manager) enter(e *entry, stage string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.job.Status.done() || e.canceling {
		return false
	}
	e.job.Stage, e.job.Status, e.job.UpdatedAt = stage, StatusRunning, m.now().UTC()
	return true
}

// finish는 작업을 끝낸다. failed·canceled면 먼저 Cleanup을 돌린다.
// 대기 중에 취소돼 이미 끝난 작업은 정리할 것이 없으므로 그대로 둔다.
func (m *Manager) finish(e *entry, status Status, cause error) {
	m.mu.Lock()
	done := e.job.Status.done()
	if status == StatusSucceeded && e.canceling && e.spec.Cleanup != nil {
		// 마지막 단계를 하는 동안 받은 취소다. 다음 단계 앞에서 받은 것처럼 정리하고 끝낸다 (명세 cancelJob).
		status = StatusCanceled
	}
	m.mu.Unlock()
	if done {
		return
	}

	var jerr *Error
	if cause != nil {
		src := Cause(cause)
		if src.Code == "INTERNAL" {
			slog.Error("job failed", "job_id", e.job.ID, "err", cause)
		}
		jerr = &Error{Code: src.Code, Retryable: retryable(src.Code), Details: maps.Clone(src.Details)}
	}
	if status != StatusSucceeded && e.spec.Cleanup != nil && call(context.Background(), e.spec.Cleanup, "job_id", e.job.ID, "stage", "cleanup") != nil {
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
