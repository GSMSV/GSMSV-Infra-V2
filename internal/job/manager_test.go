package job_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GSMSV/GSMSV-Infra-V2/internal/job"
)

// 단계 진행은 채널로 쥐고, 고루틴이 멈출 때까지는 synctest.Wait로 기다린다.

var t0 = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

const line = "node-a/local"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// gate는 테스트가 release로 결과를 보낼 때까지 기다리는 단계다.
func gate() (func(context.Context) error, chan<- error) {
	release := make(chan error)
	return func(ctx context.Context) error {
		select {
		case err := <-release:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}, release
}

// counted는 불린 횟수를 세는 단계·정리 함수다.
func counted(n *atomic.Int32, err error) func(context.Context) error {
	return func(context.Context) error {
		n.Add(1)
		return err
	}
}

func get(t *testing.T, m *job.Manager, id string) job.Job {
	t.Helper()
	j, ok := m.Get(id)
	if !ok {
		t.Fatalf("Get(%q): not found", id)
	}
	return j
}

func submit(t *testing.T, m *job.Manager, key string, spec job.Spec) job.Job {
	t.Helper()
	j, err := m.Submit(t.Context(), key, "body-"+key, spec)
	if err != nil {
		t.Fatalf("Submit(%q): %v", key, err)
	}
	return j
}

func newManager() (*job.Manager, *clock) {
	c := &clock{t: t0}
	return job.NewManager(c.now), c
}

// wantState는 작업의 status·stage·queue_position을 확인한다.
func wantState(t *testing.T, m *job.Manager, id string, status job.Status, stage string, pos int) {
	t.Helper()
	if got := get(t, m, id); got.Status != status || got.Stage != stage || got.QueuePosition != pos {
		t.Fatalf("job %s: got %s/%s position %d, want %s/%s position %d", id, got.Status, got.Stage, got.QueuePosition, status, stage, pos)
	}
}

func TestStatusFollowsStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, c := newManager()
		ahead, aheadDone := gate()
		submit(t, m, "op-0", job.Spec{Type: "vm.create", ResourceID: "vm-2b3c4d5e6f7g", Line: line, Steps: []job.Step{{Stage: "cloning", Run: ahead}}})
		clone, cloneDone := gate()
		j := submit(t, m, "op-1", job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Line: line, Steps: []job.Step{
			{Stage: "cloning", Run: clone},
		}})
		synctest.Wait()
		wantState(t, m, j.ID, job.StatusQueued, "queued", 1)

		c.advance(20 * time.Second)
		aheadDone <- nil
		synctest.Wait()
		got := get(t, m, j.ID)
		if got.Status != job.StatusRunning || got.Stage != "cloning" || !got.UpdatedAt.Equal(t0.Add(20*time.Second)) {
			t.Fatalf("got %s/%s updated %v, want running/cloning updated at +20s", got.Status, got.Stage, got.UpdatedAt)
		}

		cloneDone <- nil
		synctest.Wait()
		got = get(t, m, j.ID)
		if got.Status != job.StatusSucceeded || got.Stage != "cloning" || got.Error != nil || !got.CreatedAt.Equal(t0) {
			t.Fatalf("got %+v, want succeeded keeping the last stage", got)
		}
	})
}

func TestLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		var later atomic.Int32
		// a는 클론 뒤 설정 단계에서 멈춰, 줄이 첫 단계만 차례로 하는지 본다.
		aClone, aCloneDone := gate()
		aConf, aConfDone := gate()
		a := submit(t, m, "op-a", job.Spec{Type: "vm.create", ResourceID: "vm-2b3c4d5e6f7g", Line: line, Steps: []job.Step{
			{Stage: "cloning", Run: aClone}, {Stage: "configuring", Run: aConf},
		}})
		bClone, bCloneDone := gate()
		b := submit(t, m, "op-b", job.Spec{Type: "vm.create", ResourceID: "vm-3c4d5e6f7g8h", Line: line, Steps: []job.Step{
			{Stage: "cloning", Run: bClone}, {Stage: "configuring", Run: counted(&later, nil)},
		}})
		cClone, _ := gate()
		c := submit(t, m, "op-c", job.Spec{Type: "vm.create", ResourceID: "vm-4d5e6f7g8h9j", Line: line, Steps: []job.Step{{Stage: "cloning", Run: cClone}}})
		dClone, dCloneDone := gate()
		d := submit(t, m, "op-d", job.Spec{Type: "vm.create", ResourceID: "vm-5e6f7g8h9j2k", Line: "node-a/fast", Steps: []job.Step{{Stage: "cloning", Run: dClone}}})

		// 접수 응답(202 본문)부터 줄 위치가 맞다.
		for _, tc := range []struct {
			j   job.Job
			pos int
		}{{a, 0}, {b, 1}, {c, 2}, {d, 0}} {
			if tc.j.Status != job.StatusQueued || tc.j.QueuePosition != tc.pos {
				t.Fatalf("Submit %s = %s position %d, want queued position %d", tc.j.ResourceID, tc.j.Status, tc.j.QueuePosition, tc.pos)
			}
		}
		synctest.Wait()
		wantState(t, m, a.ID, job.StatusRunning, "cloning", 0)
		wantState(t, m, b.ID, job.StatusQueued, "queued", 1)
		wantState(t, m, c.ID, job.StatusQueued, "queued", 2)
		// 다른 저장소의 줄은 기다리지 않는다.
		wantState(t, m, d.ID, job.StatusRunning, "cloning", 0)

		// 앞 작업의 클론이 끝나면 그 작업이 다음 단계에 있어도 다음 클론이 시작된다.
		aCloneDone <- nil
		synctest.Wait()
		wantState(t, m, a.ID, job.StatusRunning, "configuring", 0)
		wantState(t, m, b.ID, job.StatusRunning, "cloning", 0)
		wantState(t, m, c.ID, job.StatusQueued, "queued", 1)

		eClone, eCloneDone := gate()
		e := submit(t, m, "op-e", job.Spec{Type: "vm.create", ResourceID: "vm-6f7g8h9j2k3m", Line: line, Steps: []job.Step{{Stage: "cloning", Run: eClone}}})
		if e.QueuePosition != 2 {
			t.Fatalf("Submit e: position %d, want 2", e.QueuePosition)
		}
		// 줄에서 기다리던 작업을 취소하면 뒤 작업이 바로 당겨진다.
		m.Cancel(c.ID)
		wantState(t, m, e.ID, job.StatusQueued, "queued", 1)

		bCloneDone <- nil
		synctest.Wait()
		wantState(t, m, b.ID, job.StatusSucceeded, "configuring", 0)
		wantState(t, m, e.ID, job.StatusRunning, "cloning", 0)
		wantState(t, m, c.ID, job.StatusCanceled, "queued", 0)

		aConfDone <- nil
		dCloneDone <- nil
		eCloneDone <- nil
		synctest.Wait()
	})
}

func TestSubmitIdempotency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		var runs atomic.Int32
		clone, cloneDone := gate()
		spec := job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Steps: []job.Step{
			{Stage: "cloning", Run: func(ctx context.Context) error { runs.Add(1); return clone(ctx) }},
		}}

		first, err := m.Submit(t.Context(), "op-1", "body-a", spec)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		again, err := m.Submit(t.Context(), "op-1", "body-a", spec)
		if err != nil || again.ID != first.ID || again.Status != job.StatusRunning {
			t.Fatalf("same key while running: %+v, %v; want job %s", again, err, first.ID)
		}
		if _, err := m.Submit(t.Context(), "op-1", "body-b", spec); !errors.Is(err, job.ErrKeyReused) {
			t.Fatalf("same key, other body: err = %v, want ErrKeyReused", err)
		}

		cloneDone <- nil
		synctest.Wait()
		after, err := m.Submit(t.Context(), "op-1", "body-a", spec)
		if err != nil || after.ID != first.ID || after.Status != job.StatusSucceeded {
			t.Fatalf("same key after finish: %+v, %v; want succeeded job %s", after, err, first.ID)
		}
		if runs.Load() != 1 {
			t.Fatalf("step ran %d times, want 1", runs.Load())
		}
	})
}

func TestSubmitBusyResource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		clone, cloneDone := gate()
		submit(t, m, "op-1", job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Steps: []job.Step{{Stage: "cloning", Run: clone}}})
		synctest.Wait()

		if _, err := m.Submit(t.Context(), "op-2", "body", job.Spec{Type: "vm.delete", ResourceID: "vm-k3m9x2p7q4ta"}); !errors.Is(err, job.ErrResourceBusy) {
			t.Fatalf("err = %v, want ErrResourceBusy", err)
		}
		submit(t, m, "op-3", job.Spec{Type: "vm.delete", ResourceID: "vm-2b3c4d5e6f7g"})

		cloneDone <- nil
		synctest.Wait()
		submit(t, m, "op-4", job.Spec{Type: "vm.delete", ResourceID: "vm-k3m9x2p7q4ta"})
		synctest.Wait()
	})
}

func TestSubmitBusyTarget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		const vm = "vm-k3m9x2p7q4ta"
		snap, snapDone := gate()
		submit(t, m, "op-1", job.Spec{Type: "snap.create", ResourceID: "snap-7qz3m8k2", Target: vm, Steps: []job.Step{{Stage: "running", Run: snap}}})
		synctest.Wait()

		for _, spec := range []job.Spec{
			// 다른 스냅샷이어도 같은 VM을 바꾸면 막는다.
			{Type: "snap.delete", ResourceID: "snap-2b3c4d5e", Target: vm},
			// Target이 비면 ResourceID가 바꾸는 자원이다.
			{Type: "vm.power", ResourceID: vm},
		} {
			if _, err := m.Submit(t.Context(), "op-2", "body", spec); !errors.Is(err, job.ErrResourceBusy) {
				t.Fatalf("%s %s: err = %v, want ErrResourceBusy", spec.Type, spec.ResourceID, err)
			}
		}
		submit(t, m, "op-3", job.Spec{Type: "snap.create", ResourceID: "snap-3c4d5e6f", Target: "vm-2b3c4d5e6f7g"})

		snapDone <- nil
		synctest.Wait()
		submit(t, m, "op-4", job.Spec{Type: "vm.power", ResourceID: vm})
		synctest.Wait()
	})
}

func TestUnfinished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		const vm = "vm-k3m9x2p7q4ta"
		if m.Unfinished(vm) {
			t.Fatal("no jobs yet, but Unfinished is true")
		}
		power, powerDone := gate()
		submit(t, m, "op-1", job.Spec{Type: "vm.power", ResourceID: vm, Steps: []job.Step{{Stage: "running", Run: power}}})
		synctest.Wait()

		for _, tc := range []struct {
			id    string
			types []string
			want  bool
		}{
			{vm, nil, true},
			{vm, []string{"vm.power"}, true},
			{vm, []string{"vm.create", "vm.delete"}, false}, // 다른 종류의 작업은 보지 않는다
			{"vm-2b3c4d5e6f7g", nil, false},                 // 다른 자원
		} {
			if got := m.Unfinished(tc.id, tc.types...); got != tc.want {
				t.Errorf("Unfinished(%q, %v) = %v, want %v", tc.id, tc.types, got, tc.want)
			}
		}

		powerDone <- nil
		synctest.Wait()
		if m.Unfinished(vm) {
			t.Fatal("job finished, but Unfinished is true")
		}
	})
}

func TestSubmitPrecheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		var checks atomic.Int32
		exists := &job.Error{Code: "ALREADY_EXISTS"}
		clone, cloneDone := gate()
		spec := func(checkErr error) job.Spec {
			return job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Precheck: counted(&checks, checkErr), Steps: []job.Step{{Stage: "cloning", Run: clone}}}
		}

		// 검사가 실패하면 접수하지 않고 키도 기억하지 않는다.
		if _, err := m.Submit(t.Context(), "op-1", "a", spec(exists)); err != exists {
			t.Fatalf("failing precheck: err = %v, want it returned as is", err)
		}
		first, err := m.Submit(t.Context(), "op-1", "a", spec(nil))
		if err != nil {
			t.Fatalf("same key after a failed precheck: %v, want accepted", err)
		}

		// 같은 키 재전송과 끝나지 않은 작업은 검사(Proxmox 조회)보다 먼저 답한다.
		if again, err := m.Submit(t.Context(), "op-1", "a", spec(exists)); err != nil || again.ID != first.ID {
			t.Fatalf("retry: %+v, %v; want job %s without precheck", again, err, first.ID)
		}
		if _, err := m.Submit(t.Context(), "op-2", "b", spec(exists)); !errors.Is(err, job.ErrResourceBusy) {
			t.Fatalf("busy: err = %v, want ErrResourceBusy before precheck", err)
		}
		if checks.Load() != 2 {
			t.Fatalf("precheck ran %d times, want 2", checks.Load())
		}

		synctest.Wait()
		cloneDone <- nil
		synctest.Wait()
	})
}

func TestJobOutlivesRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		type key struct{}
		ctx, endRequest := context.WithCancel(context.WithValue(t.Context(), key{}, "from request"))
		var seen atomic.Value
		clone, cloneDone := gate()
		j, err := m.Submit(ctx, "op-1", "a", job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Steps: []job.Step{
			{Stage: "cloning", Run: func(ctx context.Context) error { seen.Store(ctx.Value(key{})); return clone(ctx) }},
		}})
		if err != nil {
			t.Fatal(err)
		}
		endRequest()
		synctest.Wait()

		cloneDone <- nil
		synctest.Wait()
		if got := get(t, m, j.ID); got.Status != job.StatusSucceeded || seen.Load() != "from request" {
			t.Fatalf("got %s with value %v, want succeeded with the request's value", got.Status, seen.Load())
		}
	})
}

func TestStepFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		stepErr error
		want    job.Error
	}{
		"job error keeps its code": {
			stepErr: &job.Error{Code: "VMID_TAKEN", Details: map[string]any{"vmid": 101}},
			want:    job.Error{Code: "VMID_TAKEN", Details: map[string]any{"vmid": 101}},
		},
		"other error is INTERNAL": {
			stepErr: errors.New("proxmox said no"),
			want:    job.Error{Code: "INTERNAL"},
		},
		"timeout is UPSTREAM_TIMEOUT": {
			stepErr: fmt.Errorf("wait guest: %w", context.DeadlineExceeded),
			want:    job.Error{Code: "UPSTREAM_TIMEOUT", Retryable: true},
		},
		// 규약 5.2: 503·504 code만 retryable이다. 단계가 정한 값은 보지 않는다.
		"unreachable is retryable": {
			stepErr: &job.Error{Code: "UPSTREAM_UNAVAILABLE"},
			want:    job.Error{Code: "UPSTREAM_UNAVAILABLE", Retryable: true},
		},
		"4xx is never retryable": {
			stepErr: &job.Error{Code: "NODE_CAPACITY", Retryable: true},
			want:    job.Error{Code: "NODE_CAPACITY"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _ := newManager()
				var cleanups, later atomic.Int32
				j := submit(t, m, "op-1", job.Spec{
					Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta",
					Steps: []job.Step{
						{Stage: "cloning", Run: counted(new(atomic.Int32), tc.stepErr)},
						{Stage: "configuring", Run: counted(&later, nil)},
					},
					Cleanup: counted(&cleanups, nil),
				})
				synctest.Wait()

				got := get(t, m, j.ID)
				if got.Status != job.StatusFailed || got.Stage != "cloning" || got.Error == nil {
					t.Fatalf("got %+v, want failed at cloning", got)
				}
				if got.Error.Code != tc.want.Code || got.Error.Retryable != tc.want.Retryable || len(got.Error.Details) != len(tc.want.Details) || got.Error.Details["vmid"] != tc.want.Details["vmid"] {
					t.Fatalf("error = %+v, want %+v", *got.Error, tc.want)
				}
				if cleanups.Load() != 1 || later.Load() != 0 {
					t.Fatalf("cleanup ran %d times and next step %d times, want 1 and 0", cleanups.Load(), later.Load())
				}
			})
		})
	}
}

func TestPanicFailsOnlyThatJob(t *testing.T) {
	for name, tc := range map[string]struct {
		cleanup     func(context.Context) error
		wantDetails map[string]any
	}{
		"step panics":        {counted(new(atomic.Int32), nil), nil},
		"cleanup panics too": {func(context.Context) error { panic("cleanup bug") }, map[string]any{"cleanup": "failed"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _ := newManager()
				j := submit(t, m, "op-1", job.Spec{
					Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta",
					Steps: []job.Step{{Stage: "cloning", Run: func(context.Context) error {
						var vms map[int]string
						vms[101] = "boom"
						return nil
					}}},
					Cleanup: tc.cleanup,
				})
				synctest.Wait()

				got := get(t, m, j.ID)
				if got.Status != job.StatusFailed || got.Error.Code != "INTERNAL" || len(got.Error.Details) != len(tc.wantDetails) || got.Error.Details["cleanup"] != tc.wantDetails["cleanup"] {
					t.Fatalf("got %s error %+v, want failed INTERNAL with details %v", got.Status, got.Error, tc.wantDetails)
				}
				// 엔진은 살아 있고 다음 작업을 받는다.
				next := submit(t, m, "op-2", job.Spec{Type: "vm.delete", ResourceID: "vm-2b3c4d5e6f7g", Steps: []job.Step{{Stage: "running", Run: counted(new(atomic.Int32), nil)}}})
				synctest.Wait()
				if got := get(t, m, next.ID); got.Status != job.StatusSucceeded {
					t.Fatalf("next job: %s, want succeeded", got.Status)
				}
			})
		})
	}
}

func TestCleanupFailureIsReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		j := submit(t, m, "op-1", job.Spec{
			Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta",
			Steps:   []job.Step{{Stage: "cloning", Run: counted(new(atomic.Int32), &job.Error{Code: "NODE_CAPACITY"})}},
			Cleanup: counted(new(atomic.Int32), errors.New("disk still there")),
		})
		synctest.Wait()

		got := get(t, m, j.ID)
		if got.Status != job.StatusFailed || got.Error.Code != "NODE_CAPACITY" || got.Error.Details["cleanup"] != "failed" {
			t.Fatalf("got %+v error %+v, want failed NODE_CAPACITY with details.cleanup=failed", got, got.Error)
		}
	})
}

func TestCancelQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		ahead, aheadDone := gate()
		submit(t, m, "op-0", job.Spec{Type: "vm.create", ResourceID: "vm-2b3c4d5e6f7g", Line: line, Steps: []job.Step{{Stage: "cloning", Run: ahead}}})
		var cleanups, later atomic.Int32
		j := submit(t, m, "op-1", job.Spec{
			Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Line: line,
			Steps:   []job.Step{{Stage: "cloning", Run: counted(&later, nil)}},
			Cleanup: counted(&cleanups, nil),
		})
		synctest.Wait()

		got, ok := m.Cancel(j.ID)
		if !ok || got.Status != job.StatusCanceled {
			t.Fatalf("Cancel = %+v, %v; want canceled at once", got, ok)
		}
		synctest.Wait()
		got = get(t, m, j.ID)
		if got.Status != job.StatusCanceled || got.Stage != "queued" || got.Error != nil {
			t.Fatalf("got %+v, want canceled at queued", got)
		}

		// 앞 작업이 줄을 비워도 취소한 작업은 돌지 않는다.
		aheadDone <- nil
		synctest.Wait()
		if cleanups.Load() != 0 || later.Load() != 0 {
			t.Fatalf("cleanup ran %d times and step %d times, want 0 and 0", cleanups.Load(), later.Load())
		}
	})
}

func TestCancelRunning(t *testing.T) {
	for name, tc := range map[string]struct {
		cleanupErr error
		wantStatus job.Status
		wantError  *job.Error
	}{
		"cleans up and cancels": {nil, job.StatusCanceled, nil},
		"cleanup failure fails the job": {
			errors.New("disk still there"), job.StatusFailed,
			&job.Error{Code: "INTERNAL", Details: map[string]any{"cleanup": "failed"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _ := newManager()
				var cleanups, later atomic.Int32
				clone, cloneDone := gate()
				j := submit(t, m, "op-1", job.Spec{
					Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta",
					Steps: []job.Step{
						{Stage: "cloning", Run: clone},
						{Stage: "configuring", Run: counted(&later, nil)},
					},
					Cleanup: counted(&cleanups, tc.cleanupErr),
				})
				synctest.Wait()

				got, ok := m.Cancel(j.ID)
				if !ok || got.Status != job.StatusRunning {
					t.Fatalf("Cancel = %+v, %v; want still running until the step ends", got, ok)
				}
				synctest.Wait()
				// 지금 단계는 끝까지 한다. ctx가 취소되지 않아 아직 단계 안에 있다.
				if got := get(t, m, j.ID); got.Status != job.StatusRunning || cleanups.Load() != 0 {
					t.Fatalf("got %s with %d cleanups, want running with none before the step ends", got.Status, cleanups.Load())
				}

				cloneDone <- nil
				synctest.Wait()
				got = get(t, m, j.ID)
				if got.Status != tc.wantStatus || got.Stage != "cloning" {
					t.Fatalf("got %s/%s, want %s/cloning", got.Status, got.Stage, tc.wantStatus)
				}
				if (got.Error == nil) != (tc.wantError == nil) || got.Error != nil && (got.Error.Code != tc.wantError.Code || got.Error.Details["cleanup"] != "failed") {
					t.Fatalf("error = %+v, want %+v", got.Error, tc.wantError)
				}
				if cleanups.Load() != 1 || later.Load() != 0 {
					t.Fatalf("cleanup ran %d times and next step %d times, want 1 and 0", cleanups.Load(), later.Load())
				}
			})
		})
	}
}

// 마지막 단계를 하는 동안 받은 취소는, 되돌릴 것(Cleanup)이 있으면 정리하고 canceled로 끝낸다 (명세 cancelJob).
// 되돌릴 것이 없으면 일이 이미 다 됐으므로 succeeded다. canceled로 답하면 Server가 바뀌지 않았다고 본다.
func TestCancelLastStep(t *testing.T) {
	for name, tc := range map[string]struct {
		cleanup      bool
		wantStatus   job.Status
		wantCleanups int32
	}{
		"with cleanup":    {true, job.StatusCanceled, 1},
		"without cleanup": {false, job.StatusSucceeded, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _ := newManager()
				var cleanups atomic.Int32
				step, stepDone := gate()
				spec := job.Spec{Type: "snap.create", ResourceID: "snap-7qz3m8k2", Target: "vm-k3m9x2p7q4ta", Steps: []job.Step{{Stage: "running", Run: step}}}
				if tc.cleanup {
					spec.Cleanup = counted(&cleanups, nil)
				}
				j := submit(t, m, "op-1", spec)
				synctest.Wait()

				if got, _ := m.Cancel(j.ID); got.Status != job.StatusRunning {
					t.Fatalf("Cancel = %s, want running until the step ends", got.Status)
				}
				stepDone <- nil
				synctest.Wait()
				if got := get(t, m, j.ID); got.Status != tc.wantStatus || got.Error != nil || cleanups.Load() != tc.wantCleanups {
					t.Fatalf("got %s (error %+v) with %d cleanups, want %s", got.Status, got.Error, cleanups.Load(), tc.wantStatus)
				}
			})
		})
	}
}

func TestCancelFinishedOrUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, c := newManager()
		var cleanups atomic.Int32
		j := submit(t, m, "op-1", job.Spec{Type: "vm.delete", ResourceID: "vm-k3m9x2p7q4ta",
			Steps: []job.Step{{Stage: "running", Run: counted(new(atomic.Int32), nil)}}, Cleanup: counted(&cleanups, nil)})
		synctest.Wait()
		done := get(t, m, j.ID)

		c.advance(time.Minute)
		for range 2 {
			got, ok := m.Cancel(j.ID)
			if !ok || got != done {
				t.Fatalf("Cancel = %+v, want unchanged %+v", got, done)
			}
		}
		synctest.Wait()
		if got := get(t, m, j.ID); got != done || cleanups.Load() != 0 {
			t.Fatalf("got %+v with %d cleanups, want unchanged %+v", got, cleanups.Load(), done)
		}

		if _, ok := m.Cancel("job-nosuchjob00"); ok {
			t.Fatal("Cancel on unknown job reported found")
		}
		if _, ok := m.Get("job-nosuchjob00"); ok {
			t.Fatal("Get on unknown job reported found")
		}
	})
}

func TestFinishedJobsExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, c := newManager()
		spec := job.Spec{Type: "vm.delete", ResourceID: "vm-k3m9x2p7q4ta"}
		old := submit(t, m, "op-1", spec)
		synctest.Wait()

		// 끝난 뒤 정확히 1시간까지는 남는다.
		c.advance(time.Hour)
		submit(t, m, "op-2", job.Spec{Type: "vm.delete", ResourceID: "vm-2b3c4d5e6f7g"})
		synctest.Wait()
		get(t, m, old.ID)

		c.advance(time.Second)
		submit(t, m, "op-3", job.Spec{Type: "vm.delete", ResourceID: "vm-3c4d5e6f7g8h"})
		synctest.Wait()
		if _, ok := m.Get(old.ID); ok {
			t.Fatalf("job %s still kept after retention", old.ID)
		}
		// 키 기억도 같이 지워져 같은 키가 새 작업이 된다.
		if again := submit(t, m, "op-1", spec); again.ID == old.ID {
			t.Fatalf("expired key returned the old job %s", old.ID)
		}
		synctest.Wait()
	})
}
