package vod

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// Sweep removes originals and work immediately after acknowledged termination,
// leaving the configured deadline as an upper bound. Failed deletes retry on
// every sweep. Results remain until expiry; HTTP independently enforces expiry.
func (s *Service) Sweep(ctx context.Context) error {
	if !s.Config.Enabled {
		return nil
	}
	db := s.store.Load()
	if db == nil {
		return nil
	}
	dirs, err := s.jobDirs()
	if err != nil {
		return err
	}
	jobs, err := db.SweepCandidates(ctx, dirs, s.Now())
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, 0, len(jobs))
	for _, j := range jobs {
		if j.Terminal() {
			ids = append(ids, j.ID)
		}
	}
	purged, err := db.Purged(ctx, ids)
	if err != nil {
		return err
	}
	var errs []error
	for _, j := range jobs {
		// Metadata erasure must not wait for worker acknowledgement or successful
		// filesystem cleanup. CAS also prevents stale worker writes restoring it.
		if j.OriginalFilename != nil && j.filenameExpired(s.Now()) {
			j.OriginalFilename = nil
			j.UpdatedAt = s.Now()
			if err := db.Save(ctx, &j); err != nil {
				if !errors.Is(err, ErrConflict) {
					errs = append(errs, err)
				}
				continue
			}
		}
		if !j.Terminal() {
			continue
		}
		if j.WorkerTarget != "" {
			if j.OriginalDeleteAt == nil || s.Now().Before(*j.OriginalDeleteAt) {
				continue
			}
			// A failed worker acknowledgement cannot extend the promised
			// filesystem retention deadline. Keep retrying cancellation, but
			// remove its server-owned paths now and report the missing ack.
			s.Logger.Error("vod_retention_worker_unconfirmed", "job_id", j.ID, "deadline", *j.OriginalDeleteAt)
		}
		reason := "processing_completed"
		if j.DeletedAt != nil {
			reason = "user_deleted"
		} else if j.Status == "failed" {
			reason = "processing_failed"
		} else if j.Status == "cancelled" {
			reason = "cancelled"
		}
		clean := true
		for _, kind := range []string{"original", "work", "partial"} {
			if err := s.purge(ctx, j, kind, reason, purged[j.ID][kind]); err != nil {
				errs = append(errs, err)
				clean = false
			}
		}
		expired := j.ResultExpiresAt != nil && !s.Now().Before(*j.ResultExpiresAt)
		if expired || j.DeletedAt != nil || j.Status == "failed" || j.Status == "cancelled" {
			resultReason := reason
			if expired {
				resultReason = "result_expired"
			}
			if err := s.purge(ctx, j, "result", resultReason, purged[j.ID]["result"]); err != nil {
				errs = append(errs, err)
				clean = false
			}
			if clean && expired && j.DeletedAt == nil && j.Status == "done" {
				j.Status = "expired"
				j.UpdatedAt = s.Now()
				if err := db.Save(ctx, &j); err != nil && !errors.Is(err, ErrConflict) {
					errs = append(errs, err)
				}
			}
			// 파일과 감사 기록을 모두 마친 작업은 빈 디렉터리를 남기지 않는다(V-8).
			// 디렉터리가 없으면 다음 스윕부터 이 작업을 다시 읽지 않는다.
			if clean {
				if err := s.removeJobDir(j.ID); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	if err := s.sweepOrphans(ctx, jobs); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// jobDirs는 VOD 루트에 남은 작업 디렉터리의 ID다. 작업 디렉터리를 가장한 심볼릭
// 링크도 포함해 purge가 거부하게 한다.
func (s *Service) jobDirs() ([]uuid.UUID, error) {
	entries, err := os.ReadDir(s.Config.Root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for _, entry := range entries {
		if id, err := uuid.Parse(entry.Name()); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *Service) removeJobDir(id uuid.UUID) error {
	root, err := os.OpenRoot(s.Config.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.Remove(id.String()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// purge는 파일을 지우고 감사 기록을 남긴다. 이미 감사 기록이 있고 파일도 없으면
// 아무것도 하지 않는다(V-8). 파일이 다시 보이면 기록이 있어도 지운다.
func (s *Service) purge(ctx context.Context, j Job, kind, reason string, recorded bool) error {
	path := s.Path(j, kind)
	relative, err := filepath.Rel(s.Config.Root, path)
	if err != nil {
		return err
	}
	// OpenRoot also rejects a job directory symlink escaping the shared root.
	root, err := os.OpenRoot(s.Config.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	if recorded {
		if _, err := root.Lstat(relative); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	if err := root.RemoveAll(relative); err != nil {
		return err
	}
	relative, err = filepath.Rel(s.Config.Root, path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(relative))
	entry := DeletionLog{JobID: j.ID, FileKind: kind, PathHash: hex.EncodeToString(sum[:]), DeletedAt: s.Now(), Reason: reason}
	if err := s.store.Load().RecordDeletion(ctx, &entry); err != nil {
		return err
	}
	if entry.ID != 0 {
		s.Logger.Info("vod_file_destroyed", "job_id", j.ID, "file_kind", kind, "path_hash", entry.PathHash, "deleted_at", entry.DeletedAt, "reason", reason)
	}
	return nil
}

func (s *Service) RunSweeper(ctx context.Context) {
	if !s.Config.Enabled {
		return
	}
	for ctx.Err() == nil {
		if err := s.Sweep(ctx); err != nil {
			s.Logger.Error("vod retention retry required", "error", err)
		}
		wait := s.Config.SweepInterval
		if db := s.store.Load(); db != nil {
			now := s.Now()
			if deadline, err := db.NextDeadline(ctx, now); err == nil && !deadline.IsZero() {
				if remaining := deadline.Sub(now); remaining > 0 && remaining < wait {
					wait = remaining
				}
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.sweepWake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// A process can die after writing input but before accepting a DB row. Only UUID
// directories older than the entire upload deadline plus one sweep are eligible.
func (s *Service) sweepOrphans(ctx context.Context, jobs []Job) error {
	entries, err := os.ReadDir(s.Config.Root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	known := map[uuid.UUID]bool{}
	for _, j := range jobs {
		known[j.ID] = true
	}
	for _, entry := range entries {
		id, err := uuid.Parse(entry.Name())
		if err != nil || known[id] || !entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if s.Now().Sub(info.ModTime()) <= s.Config.UploadTimeout+s.Config.SweepInterval {
			continue
		}
		// Re-read after the directory scan so completed uploads do not become orphans
		// merely because they committed after the initial job snapshot.
		var count int64
		if err := s.store.Load().DB.WithContext(ctx).Model(&Job{}).Where("id = ?", id).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			continue
		}
		j := Job{ID: id}
		for _, kind := range []string{"original", "work", "partial", "result"} {
			if err := s.purge(ctx, j, kind, "abandoned_upload", false); err != nil {
				return err
			}
		}
		root, err := os.OpenRoot(s.Config.Root)
		if err != nil {
			return err
		}
		err = root.Remove(entry.Name())
		_ = root.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
