package vod

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	pb "inno-live-server/api/gen/aiv1"
	"inno-live-server/internal/ai"
)

type fakeMemory struct{}

func (fakeMemory) FreeMiB(context.Context) (map[string]int64, error) {
	return map[string]int64{"GPU-0": 8192, "GPU-1": 8192}, nil
}

type fakeWorker struct {
	mu           sync.Mutex
	jobs         map[string]*pb.VodJobStatus
	starts       []*pb.StartVodJobRequest
	pauseGate    <-chan struct{}
	startErr     error
	startFailure string
	remoteLive   map[string]uint64
}

func newFakeWorker() *fakeWorker { return &fakeWorker{jobs: map[string]*pb.VodJobStatus{}} }
func (f *fakeWorker) Start(_ context.Context, target string, r *pb.StartVodJobRequest) (*pb.VodJobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return nil, f.startErr
	}
	f.starts = append(f.starts, proto.Clone(r).(*pb.StartVodJobRequest))
	v := &pb.VodJobStatus{JobId: r.JobId, State: pb.VodJobState_VOD_JOB_STATE_PROCESSING, CheckpointToken: r.CheckpointToken, Progress: &pb.VodProgress{FramesDone: 300, FramesTotal: 1800, Fraction: 1.0 / 6, ProcessingFps: 30}, WorkerTarget: target}
	if f.startFailure != "" {
		v.State = pb.VodJobState_VOD_JOB_STATE_FAILED
		v.ErrorCode = f.startFailure
		v.ErrorMessage = "private path"
		v.CheckpointToken = "runtime-checkpoint"
	}
	f.jobs[r.JobId] = v
	return proto.Clone(v).(*pb.VodJobStatus), nil
}
func (f *fakeWorker) Get(_ context.Context, _ string, id string) (*pb.VodJobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.jobs[id]
	if v == nil {
		return nil, status.Error(codes.NotFound, "unknown")
	}
	return proto.Clone(v).(*pb.VodJobStatus), nil
}
func (f *fakeWorker) Watch(ctx context.Context, _ string, _ string, _ func(*pb.VodJobStatus) error) error {
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeWorker) Pause(ctx context.Context, _ string, id string) (*pb.VodJobStatus, error) {
	if f.pauseGate != nil {
		select {
		case <-f.pauseGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.jobs[id]
	if v == nil {
		return nil, status.Error(codes.NotFound, "unknown")
	}
	v.State = pb.VodJobState_VOD_JOB_STATE_PAUSED
	v.CheckpointToken = "opaque-checkpoint-300"
	v.Progress.SegmentsDone = 1
	return proto.Clone(v).(*pb.VodJobStatus), nil
}
func (f *fakeWorker) Cancel(_ context.Context, _ string, id string) (*pb.VodJobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := &pb.VodJobStatus{JobId: id, State: pb.VodJobState_VOD_JOB_STATE_CANCELLED}
	f.jobs[id] = v
	return proto.Clone(v).(*pb.VodJobStatus), nil
}
func (f *fakeWorker) List(_ context.Context, target string) ([]*pb.VodJobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*pb.VodJobStatus
	for _, v := range f.jobs {
		if v.WorkerTarget == target {
			out = append(out, proto.Clone(v).(*pb.VodJobStatus))
		}
	}
	return out, nil
}
func (f *fakeWorker) Whitelist(context.Context, string) (*pb.VodWhitelist, error) {
	return &pb.VodWhitelist{EmbeddingModel: "test-model", Entries: []*pb.WhitelistEmbedding{{EntryId: "registered-person", Values: []float32{1, 0}}}}, nil
}
func eventually(t *testing.T, check func() bool) {
	t.Helper()
	until := time.Now().Add(6 * time.Second)
	for time.Now().Before(until) {
		if check() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition timed out")
}
func setupEngine(t *testing.T) (*Service, *Engine, *fakeWorker, context.Context) {
	t.Helper()
	s := testService(t)
	p, _ := ai.NewPool([]string{"a:1", "b:1", "c:1"}, time.Second)
	s.Config.WorkerGPUs = map[string]string{"a:1": "GPU-0", "b:1": "GPU-0", "c:1": "GPU-1"}
	f := newFakeWorker()
	e := NewEngine(s, p, f, fakeMemory{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); e.wg.Wait(); _ = p.Close() })
	return s, e, f, ctx
}
func TestSchedulerLivePreemptionCheckpointResume(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	gate := make(chan struct{})
	f.pauseGate = gate
	j := createJob(t, s, "uploaded")
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.starts) == 1 })
	// VOD가 없는 GPU의 대상(c:1)이 비어 있으면 라이브는 그쪽으로 간다(V-5). 라이브가
	// VOD GPU를 써야 하는 경우를 만든다.
	e.Pool.SetTargetReady("c:1", false)
	done := make(chan func(), 1)
	go func() { _, release := e.Pool.Acquire(false); done <- release }()
	var release func()
	select {
	case release = <-done:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("live blocked on Pause RPC")
	}
	close(gate)
	eventually(t, func() bool {
		current, _ := s.store.Load().Get(ctx, j.ID, j.UserID)
		return current.Status == "paused" && current.CheckpointToken == "opaque-checkpoint-300" && current.SegmentsDone == 1
	})
	release()
	eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return len(e.running) == 0 })
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.starts) == 2 })
	f.mu.Lock()
	last := f.starts[1]
	f.mu.Unlock()
	if !last.Resume || last.CheckpointToken != "opaque-checkpoint-300" || len(last.GetWhitelist().Entries) != 1 {
		t.Fatalf("resume lost checkpoint or whitelist: %v", last)
	}
}
func TestSchedulerGlobalAndGPUConcurrency(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	s.Config.Concurrency = 2
	for range 4 {
		createJob(t, s, "queued")
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.starts) == 2 })
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.starts) != 2 {
		t.Fatal("global concurrency exceeded")
	}
	gpus := map[string]bool{}
	for _, v := range f.jobs {
		g := s.Config.WorkerGPUs[v.WorkerTarget]
		if gpus[g] {
			t.Fatal("two jobs on one GPU")
		}
		gpus[g] = true
	}
}
func TestSchedulerResourceExhaustedRequeues(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	f.startErr = status.Error(codes.ResourceExhausted, "busy")
	j := createJob(t, s, "queued")
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		current, _ := s.store.Load().Get(ctx, j.ID, j.UserID)
		return current.Status == "paused" && current.WorkerTarget == ""
	})
}
func TestSchedulerReconcilesWorkerRestart(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	j := createJob(t, s, "processing")
	j.WorkerTarget = "a:1"
	j.CheckpointToken = "old"
	saveJob(t, s, &j)
	f.jobs[j.ID.String()] = &pb.VodJobStatus{JobId: j.ID.String(), State: pb.VodJobState_VOD_JOB_STATE_PROCESSING, WorkerTarget: "a:1", Progress: &pb.VodProgress{FramesDone: 300, FramesTotal: 1800}}
	if err := e.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	current, _ := s.store.Load().Get(ctx, j.ID, j.UserID)
	if current.Status != "paused" || current.CheckpointToken != "opaque-checkpoint-300" {
		t.Fatal(current)
	}
}
func TestWorkerStatusTransitionsAndMonotonicProgress(t *testing.T) {
	s, e, _, ctx := setupEngine(t)
	j := createJob(t, s, "processing")
	v := &pb.VodJobStatus{JobId: j.ID.String(), State: pb.VodJobState_VOD_JOB_STATE_PROCESSING, Progress: &pb.VodProgress{FramesDone: 900, FramesTotal: 1800, SegmentsDone: 3, Fraction: .5, ProcessingFps: 30}}
	if err := e.apply(ctx, &j, v); err != nil {
		t.Fatal(err)
	}
	v.State = pb.VodJobState_VOD_JOB_STATE_PAUSED
	v.Progress.Fraction = .3
	v.CheckpointToken = "last-durable"
	if err := e.apply(ctx, &j, v); err != nil {
		t.Fatal(err)
	}
	if j.Progress != 50 || j.Status != "paused" {
		t.Fatal(j)
	}
	writeFile(t, s.Path(j, "result"))
	v.State = pb.VodJobState_VOD_JOB_STATE_DONE
	if err := e.apply(ctx, &j, v); err != nil {
		t.Fatal(err)
	}
	if j.Progress != 100 || j.CompletedAt == nil || j.ResultExpiresAt == nil {
		t.Fatal(j)
	}
	v.State = pb.VodJobState_VOD_JOB_STATE_PROCESSING
	if err := e.apply(ctx, &j, v); err != nil || j.Status != "done" {
		t.Fatal("terminal state resurrected")
	}
}
func TestQueuePositionAndETA(t *testing.T) {
	s := testService(t)
	a := createJob(t, s, "processing")
	a.ProcessingFPS = 30
	a.FramesDone = 900
	saveJob(t, s, &a)
	b := createJob(t, s, "queued")
	c := createJob(t, s, "paused")
	jobs, _ := s.store.Load().All(context.Background())
	v := s.View(c, jobs)
	if v.QueuePosition == nil || *v.QueuePosition != 2 || v.ETA == nil || *v.ETA != 150 {
		t.Fatalf("queue=%v ETA=%v", v.QueuePosition, v.ETA)
	}
	v = s.View(b, []Job{b, c})
	if v.ETA != nil {
		t.Fatal("invented ETA without throughput")
	}
}
func TestMigrationIsAdditiveAndRollback(t *testing.T) {
	s := testService(t)
	db := s.store.Load().DB
	if err := db.Exec("CREATE TABLE existing_sentinel (id integer PRIMARY KEY); INSERT INTO existing_sentinel VALUES (42)").Error; err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile("../database/migration/sql/000018_create_vod_jobs.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if string(up) != schemaSQL {
		t.Fatal("auto/versioned drift")
	}
	if err = db.Exec(string(up)).Error; err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("../database/migration/sql/000018_create_vod_jobs.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(string(down)).Error; err != nil {
		t.Fatal(err)
	}
	var id int
	if err = db.Raw("SELECT id FROM existing_sentinel").Scan(&id).Error; err != nil || id != 42 {
		t.Fatal("existing table changed", err)
	}
	if db.Migrator().HasTable(&Job{}) {
		t.Fatal("rollback failed")
	}
	if err = AutoMigrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	j := createJob(t, s, "queued")
	stale := j
	j.Status = "paused"
	saveJob(t, s, &j)
	if err = s.store.Load().Save(context.Background(), &stale); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func (f *fakeWorker) LiveStreams(_ context.Context, target string) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.remoteLive[target], nil
}

func TestSchedulerObservesLiveFromOtherServerSlot(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	j := createJob(t, s, "queued")
	f.remoteLive = map[string]uint64{"a:1": 1, "c:1": 1}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	starts := len(f.starts)
	f.remoteLive = map[string]uint64{}
	f.mu.Unlock()
	if starts != 0 {
		t.Fatal("ignored other slot live streams")
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.starts) == 1 })
	f.mu.Lock()
	f.remoteLive["a:1"] = 1
	f.mu.Unlock()
	eventually(t, func() bool { current, _ := s.store.Load().Get(ctx, j.ID, j.UserID); return current.Status == "paused" })
}

func TestSchedulerPostgresLeaderExclusive(t *testing.T) {
	s, e, f, _ := setupEngine(t)
	createJob(t, s, "queued")
	pool2, err := ai.NewPool([]string{"a:1", "b:1", "c:1"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer pool2.Close()
	other := NewEngine(s, pool2, f, fakeMemory{})
	ctx, cancel := context.WithCancel(context.Background())
	done1, done2 := make(chan struct{}), make(chan struct{})
	go func() { defer close(done1); e.Run(ctx) }()
	go func() { defer close(done2); other.Run(ctx) }()
	defer func() { cancel(); <-done1; <-done2 }()
	eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.starts) == 1 })
	time.Sleep(1200 * time.Millisecond)
	f.mu.Lock()
	starts := len(f.starts)
	f.mu.Unlock()
	if starts != 1 {
		t.Fatalf("multiple leaders admitted %d jobs", starts)
	}
}

func TestRuntimeFailureResumesOnDifferentWorker(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	f.startFailure = "RUNTIME_FAILED"
	j := createJob(t, s, "queued")
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.wg.Wait()
	current, err := s.store.Load().Get(ctx, j.ID, j.UserID)
	if err != nil || current.Status != "paused" || current.WorkerTarget == "" || current.CompletedAt != nil {
		t.Fatal(current, err)
	}
	failedTarget := current.WorkerTarget
	// A new engine demonstrates that the excluded worker is persisted in DB.
	e = NewEngine(s, e.Pool, f, fakeMemory{})
	f.mu.Lock()
	f.startFailure = ""
	f.mu.Unlock()
	retryCtx, cancel := context.WithCancel(ctx)
	defer func() { cancel(); e.wg.Wait() }()
	if err := e.Tick(retryCtx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.starts) != 2 {
			return false
		}
		req := f.starts[1]
		snapshot := f.jobs[j.ID.String()]
		return req.Resume && req.CheckpointToken == "runtime-checkpoint" && snapshot.WorkerTarget != failedTarget
	})
}

func TestRPCAdmissionFailureOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name           string
		code           codes.Code
		state, failure string
	}{
		{"invalid", codes.InvalidArgument, "failed", "bad_request"},
		{"precondition", codes.FailedPrecondition, "failed", "processing_unsupported"},
		{"unimplemented", codes.Unimplemented, "failed", "processing_unsupported"},
		{"not_found", codes.NotFound, "paused", ""},
		{"unavailable", codes.Unavailable, "paused", ""},
		{"deadline", codes.DeadlineExceeded, "paused", ""},
		{"cancelled_rpc", codes.Canceled, "paused", ""},
		{"unknown", codes.Unknown, "failed", "processing_failed"},
		{"internal", codes.Internal, "failed", "processing_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, e, f, ctx := setupEngine(t)
			f.startErr = status.Error(tc.code, "private worker path")
			j := createJob(t, s, "queued")
			if err := e.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			e.wg.Wait()
			current, err := s.store.Load().Get(ctx, j.ID, j.UserID)
			if err != nil || current.Status != tc.state || current.FailureCode != tc.failure || current.WorkerTarget != "" {
				t.Fatal(current, err)
			}
		})
	}
}

func TestAlreadyExistsReconcilesExistingJob(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	j := createJob(t, s, "queued")
	f.startErr = status.Error(codes.AlreadyExists, "private existing job")
	f.jobs[j.ID.String()] = &pb.VodJobStatus{JobId: j.ID.String(), State: pb.VodJobState_VOD_JOB_STATE_PAUSED, CheckpointToken: "existing-checkpoint"}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.wg.Wait()
	current, err := s.store.Load().Get(ctx, j.ID, j.UserID)
	if err != nil || current.Status != "paused" || current.CheckpointToken != "existing-checkpoint" || current.FailureCode != "" {
		t.Fatal(current, err)
	}
}

func TestRuntimeFailureDoesNotBlockOtherQueuedJobs(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	// Only the failed target is available. The retry waits, the next job can run.
	e.Pool.SetTargetReady("b:1", false)
	e.Pool.SetTargetReady("c:1", false)
	first := createJob(t, s, "paused")
	first.WorkerTarget = "a:1"
	first.CheckpointToken = "saved"
	saveJob(t, s, &first)
	second := createJob(t, s, "queued")
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.starts) == 1 && f.starts[0].JobId == second.ID.String()
	})
	current, err := s.store.Load().Get(ctx, first.ID, first.UserID)
	if err != nil || current.Status != "paused" || current.WorkerTarget != "a:1" {
		t.Fatal(current, err)
	}
}

type staleRuntimeWorker struct {
	*fakeWorker
	id string
}

func (w staleRuntimeWorker) List(_ context.Context, target string) ([]*pb.VodJobStatus, error) {
	if target != "a:1" {
		return nil, nil
	}
	return []*pb.VodJobStatus{{JobId: w.id, State: pb.VodJobState_VOD_JOB_STATE_FAILED, ErrorCode: "RUNTIME_FAILED", CheckpointToken: "stale"}}, nil
}
func TestReconcileIgnoresRuntimeFailureFromPreviousWorker(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	j := createJob(t, s, "paused")
	j.CheckpointToken = "new-checkpoint"
	saveJob(t, s, &j)
	e.Worker = staleRuntimeWorker{f, j.ID.String()}
	if err := e.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	current, err := s.store.Load().Get(ctx, j.ID, j.UserID)
	if err != nil || current.CheckpointToken != "new-checkpoint" || current.WorkerTarget != "" {
		t.Fatal(current, err)
	}
}

// poolWorker는 GRPCWorker처럼 풀에 없는 대상과 막힌 대상에 Unavailable을 돌려준다.
type poolWorker struct {
	*fakeWorker
	pool *ai.Pool
	mu   sync.Mutex
	down map[string]bool
}

func (w *poolWorker) setDown(target string, down bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.down[target] = down
}
func (w *poolWorker) reach(target string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.pool.Target(target) == nil {
		return status.Error(codes.Unavailable, "worker removed")
	}
	if w.down[target] {
		return status.Error(codes.Unavailable, "worker unreachable")
	}
	return nil
}
func (w *poolWorker) Start(ctx context.Context, target string, r *pb.StartVodJobRequest) (*pb.VodJobStatus, error) {
	if err := w.reach(target); err != nil {
		return nil, err
	}
	return w.fakeWorker.Start(ctx, target, r)
}
func (w *poolWorker) Get(ctx context.Context, target, id string) (*pb.VodJobStatus, error) {
	if err := w.reach(target); err != nil {
		return nil, err
	}
	return w.fakeWorker.Get(ctx, target, id)
}
func (w *poolWorker) Pause(ctx context.Context, target, id string) (*pb.VodJobStatus, error) {
	if err := w.reach(target); err != nil {
		return nil, err
	}
	return w.fakeWorker.Pause(ctx, target, id)
}
func (w *poolWorker) Cancel(ctx context.Context, target, id string) (*pb.VodJobStatus, error) {
	if err := w.reach(target); err != nil {
		return nil, err
	}
	return w.fakeWorker.Cancel(ctx, target, id)
}
func (w *poolWorker) List(ctx context.Context, target string) ([]*pb.VodJobStatus, error) {
	if err := w.reach(target); err != nil {
		return nil, err
	}
	return w.fakeWorker.List(ctx, target)
}
func (w *poolWorker) LiveStreams(ctx context.Context, target string) (uint64, error) {
	if err := w.reach(target); err != nil {
		return 0, err
	}
	return w.fakeWorker.LiveStreams(ctx, target)
}
func usePoolWorker(e *Engine, f *fakeWorker) *poolWorker {
	w := &poolWorker{fakeWorker: f, pool: e.Pool, down: map[string]bool{}}
	e.Worker = w
	return w
}
func currentJob(t *testing.T, s *Service, j Job) Job {
	t.Helper()
	var got Job
	if err := s.store.Load().DB.Where("id = ?", j.ID).Take(&got).Error; err != nil {
		t.Fatal(err)
	}
	return got
}

func TestReconcileReleasesJobsOnRemovedWorker(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	usePoolWorker(e, f)
	orphan := createJob(t, s, "processing")
	orphan.WorkerTarget = "removed:1"
	orphan.CheckpointToken = "saved"
	saveJob(t, s, &orphan)
	deleted := createJob(t, s, "processing")
	deleted.WorkerTarget = "removed:1"
	deleted.DeletedAt = &deleted.CreatedAt
	s.Finish(&deleted, "cancelled")
	saveJob(t, s, &deleted)

	if err := e.Reconcile(ctx); err != nil {
		t.Fatalf("a removed worker blocked reconciliation: %v", err)
	}
	got := currentJob(t, s, orphan)
	if got.Status != "paused" || got.WorkerTarget != "" || got.CheckpointToken != "saved" {
		t.Fatalf("removed worker job = status %s target %q checkpoint %q", got.Status, got.WorkerTarget, got.CheckpointToken)
	}
	if got := currentJob(t, s, deleted); got.WorkerTarget != "" {
		t.Fatalf("deleted job kept removed target %q", got.WorkerTarget)
	}
	// 놓은 작업은 체크포인트부터 다른 워커에서 다시 시작한다.
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.starts) == 1 && f.starts[0].JobId == orphan.ID.String() && f.starts[0].CheckpointToken == "saved"
	})
}

func TestReconcileIsolatesUnresponsiveWorker(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	w := usePoolWorker(e, f)
	stuck := createJob(t, s, "processing")
	stuck.WorkerTarget = "a:1"
	saveJob(t, s, &stuck)
	f.jobs[stuck.ID.String()] = &pb.VodJobStatus{JobId: stuck.ID.String(), State: pb.VodJobState_VOD_JOB_STATE_PROCESSING, WorkerTarget: "a:1", Progress: &pb.VodProgress{FramesTotal: 1800}}
	queued := createJob(t, s, "queued")
	w.setDown("a:1", true)

	if err := e.Reconcile(ctx); err != nil {
		t.Fatalf("an unresponsive worker blocked reconciliation: %v", err)
	}
	// 응답 없는 워커는 GPU를 쓰고 있을 수 있어 그 작업은 processing으로 둔다.
	if got := currentJob(t, s, stuck); got.Status != "processing" || got.WorkerTarget != "a:1" {
		t.Fatalf("unresponsive worker job = status %s target %q", got.Status, got.WorkerTarget)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.starts) == 1 && f.starts[0].JobId == queued.ID.String() && f.jobs[queued.ID.String()].WorkerTarget == "c:1"
	})

	w.setDown("a:1", false)
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := currentJob(t, s, stuck); got.Status != "paused" || got.WorkerTarget != "" {
		t.Fatalf("recovered worker job = status %s target %q", got.Status, got.WorkerTarget)
	}
}

func TestRunnerReleasesLeaseWhenWorkerRemoved(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	usePoolWorker(e, f)
	first := createJob(t, s, "queued")
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	var target string
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if v := f.jobs[first.ID.String()]; v != nil {
			target = v.WorkerTarget
		}
		return target != ""
	})
	if err := e.Pool.RemoveTarget(target); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		got := currentJob(t, s, first)
		return got.Status == "paused" && got.WorkerTarget == ""
	})
	// 동시성 1인 큐의 lease가 풀려, 놓인 작업이 남은 워커에서 다시 돈다.
	eventually(t, func() bool {
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		v := f.jobs[first.ID.String()]
		return len(f.starts) == 2 && v.WorkerTarget != target
	})
}

func TestProcessingJobRecoversAfterFailedStatusSave(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	db := s.store.Load().DB
	if err := db.Exec(`CREATE FUNCTION reject_failed_status() RETURNS trigger AS $$
		BEGIN RAISE EXCEPTION 'injected status save failure'; END $$ LANGUAGE plpgsql`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TRIGGER reject_failed_status BEFORE UPDATE ON vod_jobs
		FOR EACH ROW WHEN (NEW.status = 'failed') EXECUTE FUNCTION reject_failed_status()`).Error; err != nil {
		t.Fatal(err)
	}
	f.startErr = status.Error(codes.InvalidArgument, "rejected")
	j := createJob(t, s, "queued")
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.wg.Wait()
	if got := currentJob(t, s, j); got.Status != "processing" || got.WorkerTarget == "" {
		t.Fatalf("setup: failed save left status %s target %q", got.Status, got.WorkerTarget)
	}

	if err := db.Exec("DROP TRIGGER reject_failed_status ON vod_jobs").Error; err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	e.wg.Wait()
	if got := currentJob(t, s, j); got.Status == "processing" {
		t.Fatalf("job stayed processing after its runner exited: target %q", got.WorkerTarget)
	}
}

type adjustableMemory struct {
	mu   sync.Mutex
	free int64
}

func (m *adjustableMemory) set(free int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.free = free
}
func (m *adjustableMemory) FreeMiB(context.Context) (map[string]int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return map[string]int64{"GPU-0": m.free, "GPU-1": m.free}, nil
}

func TestRunningVODYieldsOnlyBelowLowerMemoryThreshold(t *testing.T) {
	s, e, _, ctx := setupEngine(t)
	memory := &adjustableMemory{free: 8192}
	e.Memory = memory
	j := createJob(t, s, "queued")
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return currentJob(t, s, j).Status == "processing" })

	// VOD 자신이 메모리를 써서 진입 기준(4096) 아래로 내려가도 양보 기준 위면 계속 돈다.
	memory.set(s.Config.MinFreeMiB - 1)
	time.Sleep(1500 * time.Millisecond)
	if got := currentJob(t, s, j); got.Status != "processing" {
		t.Fatalf("VOD yielded at %d MiB free, between the yield and admission thresholds: status %s", s.Config.MinFreeMiB-1, got.Status)
	}
	memory.set(s.Config.MinFreeMiB/2 - 1)
	eventually(t, func() bool { return currentJob(t, s, j).Status == "paused" })
}
