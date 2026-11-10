package vod

import (
	"context"
	_ "embed"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormlogger "gorm.io/gorm/logger"
)

//go:embed schema.sql
var schemaSQL string

//go:embed filename.sql
var filenameSQL string

func AutoMigrate(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(schemaSQL).Error; err != nil {
			return err
		}
		return tx.Exec(filenameSQL).Error
	})
}

type Job struct {
	ID               uuid.UUID `gorm:"type:uuid;primaryKey"`
	UserID           uuid.UUID `gorm:"type:uuid"`
	Status           string
	Progress         int
	CreatedAt        time.Time
	UpdatedAt        time.Time
	QueuedAt         time.Time
	CompletedAt      *time.Time
	OriginalDeleteAt *time.Time
	ResultExpiresAt  *time.Time
	OriginalFilename *string
	DeletedAt        *time.Time
	DurationSec      float64
	FramesDone       uint64
	FramesTotal      uint64
	SegmentsDone     uint32
	ProcessingFPS    float64 `gorm:"column:processing_fps"`
	CheckpointToken  string
	WorkerTarget     string
	FailureCode      string
	Version          int64
}

func (Job) TableName() string { return "vod_jobs" }

var terminalStatuses = []string{"done", "failed", "cancelled", "expired"}

func (j Job) Terminal() bool {
	return slices.Contains(terminalStatuses, j.Status)
}

type DeletionLog struct {
	ID        int64
	JobID     uuid.UUID `gorm:"type:uuid"`
	FileKind  string
	PathHash  string
	DeletedAt time.Time
	Reason    string
}

func (DeletionLog) TableName() string { return "vod_deletion_logs" }

var ErrConflict = errors.New("VOD job changed concurrently")

type Store struct{ DB *gorm.DB }

func NewStore(db *gorm.DB) *Store {
	return &Store{DB: db.Session(&gorm.Session{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})}
}
func (s *Store) Create(ctx context.Context, j *Job) error {
	return s.DB.WithContext(ctx).Create(j).Error
}
func (s *Store) Get(ctx context.Context, id, user uuid.UUID) (Job, error) {
	var j Job
	err := s.DB.WithContext(ctx).Where("id = ? AND user_id = ? AND deleted_at IS NULL", id, user).Take(&j).Error
	return j, err
}

// CountActive는 사용자의 끝나지 않은 작업 수다.
func (s *Store) CountActive(ctx context.Context, user uuid.UUID) (int64, error) {
	var n int64
	err := s.DB.WithContext(ctx).Model(&Job{}).
		Where("user_id = ? AND deleted_at IS NULL AND status NOT IN ?", user, terminalStatuses).Count(&n).Error
	return n, err
}
func (s *Store) All(ctx context.Context) ([]Job, error) {
	var jobs []Job
	err := s.DB.WithContext(ctx).Order("queued_at, id").Find(&jobs).Error
	return jobs, err
}

var queueStatuses = []string{"uploaded", "queued", "processing", "paused"}

// Find는 삭제 표시와 소유자에 관계없이 작업 하나를 읽는다.
func (s *Store) Find(ctx context.Context, id uuid.UUID) (Job, error) {
	var j Job
	err := s.DB.WithContext(ctx).Where("id = ?", id).Take(&j).Error
	return j, err
}

// Queue는 대기 순서와 예상 시간 계산에 쓰는 작업이다. 끝나지 않은 작업과, 처리
// 속도 표본이 되는 최근 갱신 작업만 읽는다(V-7).
func (s *Store) Queue(ctx context.Context, since time.Time) ([]Job, error) {
	var jobs []Job
	err := s.DB.WithContext(ctx).
		Where("status IN ? OR (processing_fps > 0 AND updated_at > ?)", queueStatuses, since).
		Order("queued_at, id").Find(&jobs).Error
	return jobs, err
}

// Schedulable은 Tick이 다룰 작업이다. 끝나지 않은 작업과, 워커에 취소를 알려야 하는
// 삭제된 작업만 읽는다(V-7).
func (s *Store) Schedulable(ctx context.Context) ([]Job, error) {
	var jobs []Job
	err := s.DB.WithContext(ctx).
		Where("status IN ? OR (deleted_at IS NOT NULL AND worker_target <> '')", queueStatuses).
		Order("queued_at, id").Find(&jobs).Error
	return jobs, err
}

// Page는 사용자의 작업 목록 한 쪽이다. 최신순이고 after가 있으면 그 뒤부터 읽는다.
func (s *Store) Page(ctx context.Context, user uuid.UUID, upper time.Time, afterAt time.Time, afterID string, limit int) ([]Job, error) {
	q := s.DB.WithContext(ctx).Where("user_id = ? AND deleted_at IS NULL AND created_at <= ?", user, upper)
	if !afterAt.IsZero() {
		q = q.Where("(created_at < ? OR (created_at = ? AND id < ?))", afterAt, afterAt, afterID)
	}
	var jobs []Job
	err := q.Order("created_at DESC, id DESC").Limit(limit).Find(&jobs).Error
	return jobs, err
}

// sweepBatch는 한 쿼리에 넣는 작업 ID 수의 상한이다.
const sweepBatch = 1000

// SweepCandidates는 스위퍼가 다룰 작업이다. 디렉터리가 남은 작업, 지울 원본 파일명이
// 남은 작업, 만료로 바꿀 done 작업만 읽는다(V-8). 디렉터리가 없는 끝난 작업은
// 파기와 감사 기록을 이미 마쳤다.
func (s *Store) SweepCandidates(ctx context.Context, dirs []uuid.UUID, now time.Time) ([]Job, error) {
	seen := map[uuid.UUID]bool{}
	var jobs []Job
	add := func(batch []Job) {
		for _, j := range batch {
			if !seen[j.ID] {
				seen[j.ID] = true
				jobs = append(jobs, j)
			}
		}
	}
	for start := 0; start < len(dirs); start += sweepBatch {
		var batch []Job
		if err := s.DB.WithContext(ctx).Where("id IN ?", dirs[start:min(start+sweepBatch, len(dirs))]).Find(&batch).Error; err != nil {
			return nil, err
		}
		add(batch)
	}
	var batch []Job
	err := s.DB.WithContext(ctx).
		Where("original_filename IS NOT NULL OR (status = 'done' AND result_expires_at <= ?)", now).
		Find(&batch).Error
	if err != nil {
		return nil, err
	}
	add(batch)
	slices.SortFunc(jobs, func(a, b Job) int {
		if c := a.QueuedAt.Compare(b.QueuedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	return jobs, nil
}

// NextDeadline은 now 뒤의 가장 이른 파기 기한이다. 없으면 0이다.
func (s *Store) NextDeadline(ctx context.Context, now time.Time) (time.Time, error) {
	var next struct{ At *time.Time }
	err := s.DB.WithContext(ctx).Raw(`SELECT LEAST(
		(SELECT min(original_delete_at) FROM vod_jobs WHERE original_delete_at > ?),
		(SELECT min(result_expires_at) FROM vod_jobs WHERE result_expires_at > ?)) AS at`, now, now).Scan(&next).Error
	if err != nil || next.At == nil {
		return time.Time{}, err
	}
	return *next.At, nil
}

// Purged는 작업별로 감사 기록이 있는 파일 종류다.
func (s *Store) Purged(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]map[string]bool, error) {
	out := map[uuid.UUID]map[string]bool{}
	for start := 0; start < len(ids); start += sweepBatch {
		var rows []DeletionLog
		err := s.DB.WithContext(ctx).Select("job_id", "file_kind").
			Where("job_id IN ?", ids[start:min(start+sweepBatch, len(ids))]).Find(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if out[row.JobID] == nil {
				out[row.JobID] = map[string]bool{}
			}
			out[row.JobID][row.FileKind] = true
		}
	}
	return out, nil
}

// Version compare-and-swap keeps late worker messages from resurrecting deleted jobs.
func (s *Store) Save(ctx context.Context, j *Job) error {
	old := j.Version
	j.Version++
	r := s.DB.WithContext(ctx).Model(&Job{}).Where("id = ? AND version = ?", j.ID, old).Select("*").Updates(j)
	if r.Error != nil {
		j.Version = old
		return r.Error
	}
	if r.RowsAffected != 1 {
		j.Version = old
		return ErrConflict
	}
	return nil
}
func (s *Store) RecordDeletion(ctx context.Context, l *DeletionLog) error {
	return s.DB.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(l).Error
}
