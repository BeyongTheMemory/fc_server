package repository_impl

import (
	"context"
	"fmt"
	"testing"
	"time"

	"fc_server/internal/domain/achievement/entity"
)

func TestAchievementCountStats(t *testing.T) {
	client := newTestStorage(t).Client()
	s := NewAchievementRedisStorage(client, 100_000)
	ctx := context.Background()

	// 2500 名玩家(超过一次 SCAN 的数量),其中前 1200 名解锁 a,前 3 名还解锁 b
	for i := 0; i < 2500; i++ {
		uid := fmt.Sprintf("wx_%04d", i)
		client.HSet(ctx, playerKey(uid), "nickname", "")
		if i < 1200 {
			if _, _, err := s.Unlock(ctx, &entity.Achievement{UserID: uid, AchievementID: "a", UnlockedAtMs: 1, ReceivedAtMs: 1}); err != nil {
				t.Fatal(err)
			}
		}
		if i < 3 {
			_, _, _ = s.Unlock(ctx, &entity.Achievement{UserID: uid, AchievementID: "b", UnlockedAtMs: 1, ReceivedAtMs: 1})
		}
	}
	client.HSet(ctx, keyPlayerDirty, "wx_0000", 1) // player:dirty 不是玩家

	st, err := s.CountStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.TotalPlayers != 2500 || st.Unlocked["a"] != 1200 || st.Unlocked["b"] != 3 || len(st.Unlocked) != 2 {
		t.Errorf("CountStats = total %d, unlocked %v", st.TotalPlayers, st.Unlocked)
	}
}

func TestAchievementStatsSnapshotAndLock(t *testing.T) {
	s := NewAchievementRedisStorage(newTestStorage(t).Client(), 100)
	ctx := context.Background()

	if got, err := s.LoadStats(ctx); got != nil || err != nil {
		t.Fatalf("empty LoadStats = (%+v, %v)", got, err)
	}
	want := &entity.Stats{Day: "2026-12-01", ComputedAtMs: 42, TotalPlayers: 9, Unlocked: map[string]int64{"a": 3}}
	if err := s.SaveStats(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadStats(ctx)
	if err != nil || got.Day != want.Day || got.ComputedAtMs != 42 || got.TotalPlayers != 9 || got.Unlocked["a"] != 3 {
		t.Errorf("LoadStats = (%+v, %v)", got, err)
	}
	if ttl := s.client.TTL(ctx, keyAchievementStatsSnapshot).Val(); ttl <= 0 {
		t.Errorf("snapshot TTL = %v", ttl)
	}

	if ok, _ := s.AcquireStatsLock(ctx, "t1", time.Minute); !ok {
		t.Fatal("first lock should succeed")
	}
	if ok, _ := s.AcquireStatsLock(ctx, "t2", time.Minute); ok {
		t.Error("second lock should fail while held")
	}
	_ = s.ReleaseStatsLock(ctx, "t2") // 非持有者释放无效
	if ok, _ := s.AcquireStatsLock(ctx, "t3", time.Minute); ok {
		t.Error("lock released by non-owner")
	}
	_ = s.ReleaseStatsLock(ctx, "t1")
	if ok, _ := s.AcquireStatsLock(ctx, "t4", time.Minute); !ok {
		t.Error("lock should be free after owner releases")
	}
}
