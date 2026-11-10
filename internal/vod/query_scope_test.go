package vod

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	"inno-live-server/internal/config"
)

// rowCounter는 store가 DB에서 읽어 들인 행 수를 센다.
type rowCounter struct{ rows atomic.Int64 }

func countRows(t *testing.T, s *Service) *rowCounter {
	t.Helper()
	c := &rowCounter{}
	err := s.store.Load().DB.Callback().Query().After("gorm:query").Register("test:count_rows", func(tx *gorm.DB) {
		c.rows.Add(tx.Statement.RowsAffected)
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *rowCounter) during(t *testing.T, run func()) int64 {
	t.Helper()
	before := c.rows.Load()
	run()
	return c.rows.Load() - before
}

// 다른 사용자의 끝난 작업이 쌓여도 상세·목록·Tick·스위퍼가 읽는 행 수는 늘지
// 않는다(V-7). 전에는 매 요청과 매초 Tick이 vod_jobs 전체를 읽었다.
func TestVODReadsDoNotScaleWithFinishedJobs(t *testing.T) {
	s, e, _, ctx := setupEngine(t)
	for range 30 {
		j := createJob(t, s, "processing")
		s.Finish(&j, "failed")
		saveJob(t, s, &j)
	}
	mine := createJob(t, s, "queued")
	counter := countRows(t, s)
	h := handler(s)

	if rows := counter.during(t, func() {
		if w := request(t, h, "GET", "/vod/jobs/"+mine.ID.String(), mine.UserID, nil, ""); w.Code != 200 {
			t.Fatalf("get = %d", w.Code)
		}
	}); rows > 2 {
		t.Errorf("GET job loaded %d rows, want at most 2", rows)
	}
	if rows := counter.during(t, func() {
		if w := request(t, h, "GET", "/vod/jobs", mine.UserID, nil, ""); w.Code != 200 {
			t.Fatalf("list = %d", w.Code)
		}
	}); rows > 2 {
		t.Errorf("list loaded %d rows, want at most 2", rows)
	}
	if rows := counter.during(t, func() {
		if err := s.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
	}); rows > 0 {
		t.Errorf("sweep loaded %d rows, want 0 without job directories", rows)
	}

	mine.Status = "failed"
	saveJob(t, s, &mine)
	if rows := counter.during(t, func() {
		if err := e.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}); rows > 0 {
		t.Errorf("tick loaded %d rows, want 0 without queued work", rows)
	}
}

// 보존 중인 done 작업은 두 번째 스윕부터 감사 기록을 다시 쓰지 않고, 파기를 마친
// 작업은 빈 디렉터리를 남기지 않는다(V-8).
func TestSweepSkipsAuditedFilesAndRemovesFinishedDirectories(t *testing.T) {
	s := testService(t)
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	var inserts atomic.Int64
	err := s.store.Load().DB.Callback().Create().After("gorm:create").Register("test:count_inserts", func(*gorm.DB) {
		inserts.Add(1)
	})
	if err != nil {
		t.Fatal(err)
	}

	done := createJob(t, s, "processing")
	s.Finish(&done, "done")
	saveJob(t, s, &done)
	failed := createJob(t, s, "processing")
	s.Finish(&failed, "failed")
	saveJob(t, s, &failed)
	for _, j := range []Job{done, failed} {
		for _, kind := range []string{"original", "result", "partial"} {
			writeFile(t, s.Path(j, kind))
		}
	}

	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Path(done, "result")); err != nil {
		t.Fatal("retained result removed early")
	}
	if _, err := os.Stat(filepath.Join(s.Config.Root, failed.ID.String())); !os.IsNotExist(err) {
		t.Errorf("failed job directory retained: %v", err)
	}

	inserts.Store(0)
	for range 3 {
		if err := s.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := inserts.Load(); n != 0 {
		t.Errorf("repeated sweeps inserted %d audit rows, want 0", n)
	}

	now = *done.ResultExpiresAt
	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Config.Root, done.ID.String())); !os.IsNotExist(err) {
		t.Errorf("expired job directory retained: %v", err)
	}
	for _, tc := range []struct {
		job  Job
		want int64
	}{{done, 4}, {failed, 4}} {
		var count int64
		s.store.Load().DB.Model(&DeletionLog{}).Where("job_id = ?", tc.job.ID).Count(&count)
		if count != tc.want {
			t.Errorf("job %s audit rows = %d, want %d", tc.job.Status, count, tc.want)
		}
	}
	got, _ := s.store.Load().Get(context.Background(), done.ID, done.UserID)
	if got.Status != "expired" {
		t.Errorf("status = %s, want expired", got.Status)
	}
}

// 기존 감사 기록이 있어도 파일이 남아 있으면 다시 지운다. 감사 기록만 보고 건너뛰면
// 삭제 실패 뒤 남은 파일이 영영 지워지지 않는다.
func TestSweepStillRemovesFileWithExistingAudit(t *testing.T) {
	s := testService(t)
	j := createJob(t, s, "processing")
	s.Finish(&j, "failed")
	saveJob(t, s, &j)
	writeFile(t, s.Path(j, "original"))
	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, s.Path(j, "original"))
	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Path(j, "original")); !os.IsNotExist(err) {
		t.Fatalf("recreated original retained: %v", err)
	}
}

// 다운로드는 64 KiB마다가 아니라 큰 단위로 권한을 다시 본다(V-7). 2 GiB 전송이
// 수만 번 DB를 조회하던 것을 수백 번으로 줄인다.
func TestResultRechecksAuthorizationInLargeChunks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.mp4")
	const size = 64 << 20
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	var checks int
	body := &authorizedResult{file: f, check: func() error { checks++; return nil }}
	n, err := io.Copy(io.Discard, body)
	if err != nil || n != size {
		t.Fatalf("copy = %d, %v", n, err)
	}
	if limit := size/(4<<20) + 1; checks > limit {
		t.Fatalf("authorization checks = %d, want at most %d", checks, limit)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	revoked := &authorizedResult{file: f, check: func() error { return errResultRevoked }}
	if n, err := io.Copy(io.Discard, revoked); n != 0 || err == nil {
		t.Fatalf("revoked copy = %d, %v", n, err)
	}
}

// noticeDB는 PostgreSQL이 보낸 WARNING을 센다.
func noticeDB(t *testing.T) (*gorm.DB, *sql.DB, func() []string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL required for VOD PostgreSQL integration")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var notices []string
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		mu.Lock()
		defer mu.Unlock()
		notices = append(notices, n.Severity+": "+n.Message)
	}
	sqlDB := stdlib.OpenDB(*cfg)
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db, sqlDB, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), notices...)
	}
}

// 리더가 아닌 슬롯은 잡지 않은 advisory lock을 풀지 않는다(V-11). 전에는 매초
// unlock을 호출해 PostgreSQL WARNING이 쌓였다. 리더였던 슬롯은 종료할 때 풀어야
// 다른 슬롯이 이어받는다.
func TestEngineUnlocksAdvisoryLockOnlyWhenHeld(t *testing.T) {
	db, sqlDB, notices := noticeDB(t)
	holder, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(context.Background(), "SELECT pg_advisory_lock($1)", leaderKey); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultVOD()
	cfg.Enabled = true
	cfg.Root = t.TempDir()
	s := New(cfg, NewStore(db), slog.New(slog.NewTextHandler(io.Discard, nil)))
	follower := NewEngine(s, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	follower.Run(ctx)
	cancel()
	for _, n := range notices() {
		if strings.Contains(n, "advisory") || strings.Contains(n, "lock") {
			t.Errorf("follower produced %q", n)
		}
	}

	if _, err := holder.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", leaderKey); err != nil {
		t.Fatal(err)
	}
	leaderCtx, stopLeader := context.WithCancel(context.Background())
	led := make(chan struct{})
	go func() { defer close(led); follower.Run(leaderCtx) }()
	eventually(t, func() bool {
		var held bool
		_ = holder.QueryRowContext(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND granted
			AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid AND objsubid = 1)`, leaderKey).Scan(&held)
		return held
	})
	stopLeader()
	<-led
	var acquired bool
	if err := holder.QueryRowContext(context.Background(), "SELECT pg_try_advisory_lock($1)", leaderKey).Scan(&acquired); err != nil || !acquired {
		t.Fatalf("leader kept advisory lock after exit: acquired=%v err=%v", acquired, err)
	}
	_, _ = holder.ExecContext(context.Background(), "SELECT pg_advisory_unlock($1)", leaderKey)
	if got := notices(); len(got) != 0 {
		t.Errorf("notices = %v, want none", got)
	}
}

// 목록은 DB 정렬로 쪽을 나눈다. 생성 시각이 같아도 ID 역순으로 빠짐·중복 없이 이어진다.
func TestListPagesTiesByIDWithoutGapsOrDuplicates(t *testing.T) {
	s := testService(t)
	now := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	s.Now = func() time.Time { return now }
	user := uuid.New()
	var want []string
	for range 5 {
		j := createJob(t, s, "queued")
		j.UserID = user
		saveJob(t, s, &j)
		want = append(want, j.ID.String())
	}
	createJob(t, s, "queued")
	slices.Sort(want)
	slices.Reverse(want)
	h := handler(s)
	var got []string
	path := "/vod/jobs?limit=2"
	for range 5 {
		w := request(t, h, "GET", path, user, nil, "")
		var page struct {
			Jobs []View
			Next *string `json:"next_cursor"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil {
			t.Fatal(w.Code, w.Body.String())
		}
		for _, v := range page.Jobs {
			got = append(got, v.ID)
		}
		if page.Next == nil {
			break
		}
		path = "/vod/jobs?limit=2&cursor=" + url.QueryEscape(*page.Next)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}
}
