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
	j, err := m.Submit(key, "body-"+key, spec)
	if err != nil {
		t.Fatalf("Submit(%q): %v", key, err)
	}
	return j
}

func newManager() (*job.Manager, *clock) {
	c := &clock{t: t0}
	return job.NewManager(c.now), c
}

func TestStatusFollowsStage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, c := newManager()
		wait, waitDone := gate()
		clone, cloneDone := gate()
		j := submit(t, m, "op-1", job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Steps: []job.Step{
			{Stage: "queued", Run: wait},
			{Stage: "cloning", Run: clone},
		}})
		synctest.Wait()
		if got := get(t, m, j.ID); got.Status != job.StatusQueued || got.Stage != "queued" {
			t.Fatalf("got %s/%s, want queued/queued", got.Status, got.Stage)
		}

		c.advance(20 * time.Second)
		waitDone <- nil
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

func TestSubmitIdempotency(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newManager()
		var runs atomic.Int32
		clone, cloneDone := gate()
		spec := job.Spec{Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta", Steps: []job.Step{
			{Stage: "cloning", Run: func(ctx context.Context) error { runs.Add(1); return clone(ctx) }},
		}}

		first, err := m.Submit("op-1", "body-a", spec)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()

		again, err := m.Submit("op-1", "body-a", spec)
		if err != nil || again.ID != first.ID || again.Status != job.StatusRunning {
			t.Fatalf("same key while running: %+v, %v; want job %s", again, err, first.ID)
		}
		if _, err := m.Submit("op-1", "body-b", spec); !errors.Is(err, job.ErrKeyReused) {
			t.Fatalf("same key, other body: err = %v, want ErrKeyReused", err)
		}

		cloneDone <- nil
		synctest.Wait()
		after, err := m.Submit("op-1", "body-a", spec)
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

		if _, err := m.Submit("op-2", "body", job.Spec{Type: "vm.delete", ResourceID: "vm-k3m9x2p7q4ta"}); !errors.Is(err, job.ErrResourceBusy) {
			t.Fatalf("err = %v, want ErrResourceBusy", err)
		}
		submit(t, m, "op-3", job.Spec{Type: "vm.delete", ResourceID: "vm-2b3c4d5e6f7g"})

		cloneDone <- nil
		synctest.Wait()
		submit(t, m, "op-4", job.Spec{Type: "vm.delete", ResourceID: "vm-k3m9x2p7q4ta"})
		synctest.Wait()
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
			want:    job.Error{Code: "UPSTREAM_TIMEOUT"},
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
				if got.Error.Code != tc.want.Code || got.Error.Retryable || len(got.Error.Details) != len(tc.want.Details) || got.Error.Details["vmid"] != tc.want.Details["vmid"] {
					t.Fatalf("error = %+v, want %+v", *got.Error, tc.want)
				}
				if cleanups.Load() != 1 || later.Load() != 0 {
					t.Fatalf("cleanup ran %d times and next step %d times, want 1 and 0", cleanups.Load(), later.Load())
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
		var cleanups, later atomic.Int32
		wait, _ := gate()
		j := submit(t, m, "op-1", job.Spec{
			Type: "vm.create", ResourceID: "vm-k3m9x2p7q4ta",
			Steps: []job.Step{
				{Stage: "queued", Run: wait},
				{Stage: "cloning", Run: counted(&later, nil)},
			},
			Cleanup: counted(&cleanups, nil),
		})
		synctest.Wait()

		got, ok := m.Cancel(j.ID)
		if !ok || got.Status != job.StatusCanceled {
			t.Fatalf("Cancel = %+v, %v; want canceled at once", got, ok)
		}
		// 대기 단계의 ctx가 취소돼 그 단계가 끝나야 고루틴이 사라진다.
		synctest.Wait()
		got = get(t, m, j.ID)
		if got.Status != job.StatusCanceled || got.Stage != "queued" || got.Error != nil {
			t.Fatalf("got %+v, want canceled at queued", got)
		}
		if cleanups.Load() != 0 || later.Load() != 0 {
			t.Fatalf("cleanup ran %d times and next step %d times, want 0 and 0", cleanups.Load(), later.Load())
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
