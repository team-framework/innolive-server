package vod

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"inno-live-server/internal/auth"
	"inno-live-server/internal/plan"
)

func TestAccountMergeMovesVODJobsToSurvivingUser(t *testing.T) {
	s := testService(t)
	db := s.store.Load()
	if err := db.DB.AutoMigrate(&auth.User{}, &auth.OAuthAccount{}, &auth.EmailAccount{}, &auth.StreamingAccount{}, &auth.RefreshSession{}); err != nil {
		t.Fatal(err)
	}
	now := s.Now()
	member, legacy := uuid.New(), uuid.New()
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
	jobs := map[string]Job{}
	for _, status := range []string{"done", "processing"} {
		j := Job{ID: uuid.New(), UserID: legacy, Status: status, CreatedAt: now, UpdatedAt: now, QueuedAt: now, DurationSec: 60, Version: 1}
		if err := db.Create(context.Background(), &j); err != nil {
			t.Fatal(err)
		}
		jobs[status] = j
	}

	if _, err := auth.NewAccountLinkStore(db.DB).Link(context.Background(), member, auth.LinkIdentity{Provider: auth.OAuthProviderGoogle, Subject: "legacy-google"}); err != nil {
		t.Fatalf("merge link: %v", err)
	}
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
