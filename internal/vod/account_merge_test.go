package vod

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
	pb "inno-live-server/api/gen/aiv1"
	"inno-live-server/internal/auth"
	"inno-live-server/internal/plan"
)

// mergeableUsers creates an email member and a Google-only legacy user, and
// returns a func that links the legacy Google identity to the member, merging
// legacy into member.
func mergeableUsers(t *testing.T, s *Service) (member, legacy uuid.UUID, merge func()) {
	t.Helper()
	db := s.store.Load()
	if err := db.DB.AutoMigrate(&auth.User{}, &auth.OAuthAccount{}, &auth.EmailAccount{}, &auth.StreamingAccount{}, &auth.RefreshSession{}); err != nil {
		t.Fatal(err)
	}
	now := s.Now()
	member, legacy = uuid.New(), uuid.New()
	email := "member@example.com"
	for _, user := range []auth.User{
		{ID: member, Email: &email, Status: auth.UserStatusActive, Plan: plan.Spark, CreatedAt: now, UpdatedAt: now},
		{ID: legacy, Status: auth.UserStatusActive, Plan: plan.Spark, CreatedAt: now, UpdatedAt: now},
	} {
		if err := db.DB.Create(&user).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.DB.Create(&auth.EmailAccount{UserID: member, Email: email, PasswordHash: "hash", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.DB.Create(&auth.OAuthAccount{ID: uuid.New(), UserID: legacy, Provider: auth.OAuthProviderGoogle, ProviderSubject: "legacy-google", LastLoginAt: now, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	return member, legacy, func() {
		t.Helper()
		if _, err := auth.NewAccountLinkStore(db.DB).Link(context.Background(), member, auth.LinkIdentity{Provider: auth.OAuthProviderGoogle, Subject: "legacy-google"}); err != nil {
			t.Fatalf("merge link: %v", err)
		}
	}
}

func TestAccountMergeMovesVODJobsToSurvivingUser(t *testing.T) {
	s := testService(t)
	db := s.store.Load()
	member, legacy, merge := mergeableUsers(t, s)
	now := s.Now()
	jobs := map[string]Job{}
	for _, status := range []string{"done", "processing"} {
		j := Job{ID: uuid.New(), UserID: legacy, Status: status, CreatedAt: now, UpdatedAt: now, QueuedAt: now, DurationSec: 60, Version: 1}
		if err := db.Create(context.Background(), &j); err != nil {
			t.Fatal(err)
		}
		jobs[status] = j
	}

	merge()
	for status, j := range jobs {
		owned, err := db.Get(context.Background(), j.ID, member)
		if err != nil || owned.Status != status {
			t.Fatalf("%s job for surviving user = %+v, %v", status, owned, err)
		}
		if _, err := db.Get(context.Background(), j.ID, legacy); !errors.Is(err, gorm.ErrRecordNotFound) {
			t.Fatalf("%s job still owned by merged user: %v", status, err)
		}
	}

	stale := jobs["processing"]
	stale.FramesDone = 10
	if err := db.Save(context.Background(), &stale); !errors.Is(err, ErrConflict) {
		t.Fatalf("save from pre-merge snapshot = %v, want ErrConflict so it cannot restore the merged owner", err)
	}
	if owned, err := db.Get(context.Background(), stale.ID, member); err != nil {
		t.Fatalf("processing job lost by stale save: %v", err)
	} else if owned.UserID != member {
		t.Fatalf("processing job owner = %s, want member", owned.UserID)
	}
}

func TestAccountMergeDuringProcessingFinishesForSurvivingUser(t *testing.T) {
	s, e, f, ctx := setupEngine(t)
	db := s.store.Load()
	member, legacy, merge := mergeableUsers(t, s)
	now := s.Now()
	j := Job{ID: uuid.New(), UserID: legacy, Status: "queued", CreatedAt: now, UpdatedAt: now, QueuedAt: now, DurationSec: 60, FramesTotal: 1800, Version: 1}
	if err := db.Create(ctx, &j); err != nil {
		t.Fatal(err)
	}
	if err := e.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		current, err := db.Get(ctx, j.ID, legacy)
		return err == nil && current.Status == "processing" && current.WorkerTarget != ""
	})

	merge()
	writeFile(t, s.Path(j, "result"))
	f.mu.Lock()
	f.jobs[j.ID.String()].State = pb.VodJobState_VOD_JOB_STATE_DONE
	f.mu.Unlock()

	eventually(t, func() bool {
		current, err := db.Get(ctx, j.ID, member)
		return err == nil && current.Status == "done"
	})
	eventually(t, func() bool { e.mu.Lock(); defer e.mu.Unlock(); return len(e.running) == 0 })
	var orphans int64
	if err := db.DB.Model(&Job{}).Where("user_id = ?", legacy).Count(&orphans).Error; err != nil || orphans != 0 {
		t.Fatalf("jobs left with merged user = %d, %v", orphans, err)
	}
}
