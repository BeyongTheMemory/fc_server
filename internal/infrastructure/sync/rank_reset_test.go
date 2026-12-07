package sync

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"fc_server/internal/domain/rank/entity/vo"
	"fc_server/internal/domain/rank/repository"
)

func countRows(t *testing.T, db *sql.DB, where string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM user_best_score WHERE "+where, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", where, err)
	}
	return n
}

func TestResetAllSoftDeletesAndStartsOver(t *testing.T) {
	syncer, storage, db := newTestSyncer(t)
	ctx := context.Background()
	loc := &vo.Location{Province: "浙江省", City: "杭州市"}
	high := vo.Score{Stage: 50, StageCultivation: "9", TotalCultivation: "9000"}
	for _, id := range []string{"u_1", "u_2"} {
		if _, _, err := storage.UploadBest(ctx, loc, &vo.UserInfo{UserId: id, UserName: id}, high, "203.0.113.9"); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := storage.UploadDreamBest(ctx, &vo.UserInfo{UserId: "u_1"}, high, ""); err != nil {
		t.Fatal(err)
	}
	syncer.syncRound(ctx)

	resetter := NewRankResetter(syncer, storage)
	resetter.now = func() time.Time { return time.UnixMilli(1793900000123) }
	result, err := resetter.ResetAll(ctx)
	if err != nil {
		t.Fatalf("ResetAll: %v", err)
	}
	if !result.MySQLEnabled || result.MySQLSoftDeleted != 2 || result.MySQLDreamSoftDeleted != 1 ||
		result.RedisKeysDeleted == 0 || result.ResetAtMs != 1793900000123 {
		t.Errorf("result = %+v", result)
	}
	if keys := storage.Client().Keys(ctx, "lb:*").Val(); len(keys) != 0 {
		t.Errorf("redis rank keys left: %v", keys)
	}
	// 软删除:行还在,status 置为 1,updated_at_ms 记清榜时刻
	if n := countRows(t, db, "status = 1 AND updated_at_ms = ?", int64(1793900000123)); n != 2 {
		t.Errorf("soft-deleted rows = %d, want 2", n)
	}
	if n := countRows(t, db, "status = 0"); n != 0 {
		t.Errorf("live rows after reset = %d, want 0", n)
	}
	if storage.Client().Exists(ctx, "admin:rank_reset:lock").Val() != 0 {
		t.Error("reset lock must be released")
	}

	// 重建不会把清掉的成绩恢复回来
	if r, err := syncer.RebuildFromDB(ctx); err != nil || r.Ranked.Players != 0 || r.Dream.Players != 0 {
		t.Errorf("RebuildFromDB after reset = %+v, %v; want 0 players", r, err)
	}

	// 清榜后从零开始:更低的成绩也能上榜,并成为新的当前行,旧行保留
	low := vo.Score{Stage: 2, StageCultivation: "1", TotalCultivation: "10"}
	if updated, _, err := storage.UploadBest(ctx, loc, &vo.UserInfo{UserId: "u_1", UserName: "u_1"}, low, "203.0.113.9"); err != nil || !updated {
		t.Fatalf("upload after reset = %v, %v", updated, err)
	}
	syncer.syncRound(ctx)
	if got, _, _ := readBest(t, db, "u_1"); got != low {
		t.Errorf("live row after reset = %+v, want %+v", got, low)
	}
	if n := countRows(t, db, "user_id = 'u_1'"); n != 2 {
		t.Errorf("u_1 rows = %d, want 2 (soft-deleted + live)", n)
	}

	// 再清一次:前一次软删除的行不受影响
	resetter.now = func() time.Time { return time.UnixMilli(1793900099999) }
	if result, err := resetter.ResetAll(ctx); err != nil || result.MySQLSoftDeleted != 1 {
		t.Errorf("second reset = %+v, %v; want 1 soft-deleted", result, err)
	}
	if n := countRows(t, db, "status = 1 AND updated_at_ms = ?", int64(1793900000123)); n != 2 {
		t.Errorf("first reset's rows = %d, want 2", n)
	}
}

func TestResetAllRejectsConcurrentReset(t *testing.T) {
	syncer, storage, _ := newTestSyncer(t)
	ctx := context.Background()
	if ok, _ := storage.AcquireResetLock(ctx, "someone-else", time.Minute); !ok {
		t.Fatal("lock")
	}
	if _, err := NewRankResetter(syncer, storage).ResetAll(ctx); !errors.Is(err, repository.ErrResetRunning) {
		t.Fatalf("err = %v, want ErrResetRunning", err)
	}
}

// 清榜前读出的同步批次在清榜开始后不得提交。
func TestSyncBatchSpanningResetIsNotCommitted(t *testing.T) {
	syncer, storage, db := newTestSyncer(t)
	ctx := context.Background()
	s := vo.Score{Stage: 8, StageCultivation: "1", TotalCultivation: "1"}
	if _, _, err := storage.UploadBest(ctx, &vo.Location{}, &vo.UserInfo{UserId: "u_old", UserName: "旧"}, s, "203.0.113.9"); err != nil {
		t.Fatal(err)
	}
	gen, _ := storage.ResetGeneration(ctx)
	ids, _ := storage.PopDirty(ctx, 10)

	// 取完脏集之后清榜开始(代数加 1)。这里随即放开锁,让 GetUserBest 仍读到旧成绩,
	// 模拟"清榜前读出、清榜后才提交"的批次;只靠代数校验拦住它。
	if ok, _ := storage.AcquireResetLock(ctx, "tok", time.Minute); !ok {
		t.Fatal("lock")
	}
	_ = storage.ReleaseResetLock(ctx, "tok")
	if err := syncer.upsertBatch(ctx, boardTables[0], ids, gen); !errors.Is(err, errResetDuringSync) {
		t.Fatalf("upsertBatch = %v, want errResetDuringSync", err)
	}
	if n := countRows(t, db, "user_id = 'u_old'"); n != 0 {
		t.Errorf("stale batch committed %d rows", n)
	}
}
