package repository_impl

import (
	"context"
	"errors"
	"testing"
	"time"

	"fc_server/internal/domain/rank/entity/vo"
	"fc_server/internal/domain/rank/repository"
)

func setResetWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := resetWait
	resetWait = d
	t.Cleanup(func() { resetWait = old })
}

func TestResetLockBlocksUploadsAndSyncReads(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	setResetWait(t, 300*time.Millisecond)
	mustUpload(t, s, locFull, userA, sc(5, 1, 1))

	ok, err := s.AcquireResetLock(ctx, "tok", time.Minute)
	if err != nil || !ok {
		t.Fatalf("AcquireResetLock = %v, %v", ok, err)
	}
	if gen, _ := s.ResetGeneration(ctx); gen != 1 {
		t.Errorf("generation = %d, want 1", gen)
	}
	if ok, _ := s.AcquireResetLock(ctx, "other", time.Minute); ok {
		t.Fatal("second reset must not get the lock")
	}

	start := time.Now()
	if _, _, err := s.UploadBest(ctx, locFull, userA, sc(9, 1, 1), "203.0.113.9"); !errors.Is(err, repository.ErrRankResetting) {
		t.Fatalf("upload during reset: err = %v, want ErrRankResetting", err)
	}
	if waited := time.Since(start); waited < 200*time.Millisecond {
		t.Errorf("upload should wait for the reset before giving up, waited %v", waited)
	}
	if _, ok, err := s.GetUserBest(ctx, userA.UserId); ok || err != nil {
		t.Errorf("GetUserBest during reset = %v, %v; want nothing", ok, err)
	}
	if ub := s.Client().HGet(ctx, userKey(userA.UserId), "stage").Val(); ub != "5" {
		t.Errorf("blocked upload must not write, stage = %q", ub)
	}

	if err := s.ReleaseResetLock(ctx, "other"); err != nil {
		t.Fatal(err)
	}
	if s.Client().Exists(ctx, keyResetLock).Val() != 1 {
		t.Fatal("releasing with a foreign token must not drop the lock")
	}
	if err := s.ReleaseResetLock(ctx, "tok"); err != nil {
		t.Fatal(err)
	}
	if updated, _ := mustUpload(t, s, locFull, userA, sc(9, 1, 1)); !updated {
		t.Error("upload after the reset should succeed")
	}
	if _, ok, _ := s.GetUserBest(ctx, userA.UserId); !ok {
		t.Error("GetUserBest after the reset should read again")
	}
}

func TestUploadWaitsForShortReset(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	setResetWait(t, 3*time.Second)
	if ok, _ := s.AcquireResetLock(ctx, "tok", time.Minute); !ok {
		t.Fatal("lock")
	}
	time.AfterFunc(300*time.Millisecond, func() { _ = s.ReleaseResetLock(context.Background(), "tok") })
	if updated, _ := mustUpload(t, s, locFull, userA, sc(3, 1, 1)); !updated {
		t.Error("upload should succeed once the reset finishes")
	}
}

func TestDeleteAllBoardsOnlyTouchesRankKeys(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	mustUpload(t, s, locFull, userA, sc(5, 1, 1))
	mustUpload(t, s, &vo.Location{Province: "广东省"}, &vo.UserInfo{UserId: "u_b", UserName: "乙"}, sc(6, 1, 1))
	others := []string{"player:u_a", "auth:session:x", "game_record:history:u_a", "achievements:u_a", "run:r1", keyResetGen}
	for _, k := range others {
		s.Client().Set(ctx, k, "1", 0)
	}
	before := s.Client().Keys(ctx, baseAll+"*").Val()
	if len(before) < 10 {
		t.Fatalf("seed should create board, window and metadata keys, got %v", before)
	}

	n, err := s.DeleteAllBoards(ctx)
	if err != nil || n != int64(len(before)) {
		t.Fatalf("DeleteAllBoards = %d, %v; want %d", n, err, len(before))
	}
	if left := s.Client().Keys(ctx, baseAll+"*").Val(); len(left) != 0 {
		t.Errorf("rank keys left: %v", left)
	}
	for _, k := range others {
		if s.Client().Exists(ctx, k).Val() != 1 {
			t.Errorf("%s must not be deleted", k)
		}
	}
	if n, err := s.DeleteAllBoards(ctx); n != 0 || err != nil {
		t.Errorf("second DeleteAllBoards = %d, %v; want 0", n, err)
	}
}
