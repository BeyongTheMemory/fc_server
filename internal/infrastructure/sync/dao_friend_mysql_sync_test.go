package sync

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"fc_server/internal/domain/daofriend/entity"
	"fc_server/internal/infrastructure/repository_impl"

	"github.com/redis/go-redis/v9"
)

// 集成测试:仅在 TEST_MYSQL_DSN 设置时运行;Redis 部分使用本地 DB 15。
func newTestDaoFriendSyncer(t *testing.T) (*DaoFriendSyncer, *repository_impl.DaoFriendRedisStorage, *sql.DB, *redis.Client) {
	t.Helper()
	_, rankStorage, db := newTestSyncer(t)
	storage := repository_impl.NewDaoFriendRedisStorage(rankStorage.Client())
	ds := NewDaoFriendSyncer(db, storage, time.Second)
	ctx := context.Background()
	if err := ds.ensureSchema(ctx); err != nil {
		t.Fatalf("ensure dao friend schema: %v", err)
	}
	clean := func() {
		for _, table := range []string{"player_invite_code", "dao_friend"} {
			_, _ = db.ExecContext(context.Background(), "DELETE FROM "+table)
		}
	}
	clean()
	t.Cleanup(clean)
	return ds, storage, db, rankStorage.Client()
}

const (
	syncCodeA = "dY8z2rFvS3mK9pWq6uH4Xg"
	syncCodeB = "Qm7Hn2Lp9Xr4Tv6Wy8Za1b"
)

func TestDaoFriendSyncWritesAndRebuilds(t *testing.T) {
	ds, storage, db, client := newTestDaoFriendSyncer(t)
	ctx := context.Background()

	for _, c := range []*entity.InviteCode{
		{UserID: "wx_a", Code: syncCodeA, CreatedAtMs: 1000},
		{UserID: "wx_b", Code: syncCodeB, CreatedAtMs: 2000},
	} {
		if _, err := storage.GetOrCreate(ctx, c); err != nil {
			t.Fatalf("create invite: %v", err)
		}
	}
	for _, r := range []*entity.Relation{
		entity.NewRelation("wx_a", "wx_b", 3000),
		entity.NewRelation("wx_a", "wx_c", 4000),
	} {
		if _, err := storage.Bind(ctx, r); err != nil {
			t.Fatalf("bind: %v", err)
		}
	}

	ds.syncRound(ctx)
	ds.syncRound(ctx) // 重放幂等

	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM player_invite_code").Scan(&n); err != nil || n != 2 {
		t.Fatalf("invite rows = %d (%v), want 2", n, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM dao_friend").Scan(&n); err != nil || n != 2 {
		t.Fatalf("relation rows = %d (%v), want 2", n, err)
	}
	var low, high, inviter string
	var at int64
	if err := db.QueryRowContext(ctx, `SELECT user_id_low, user_id_high, inviter_user_id, created_at_ms
		FROM dao_friend WHERE user_id_high = 'wx_c'`).Scan(&low, &high, &inviter, &at); err != nil {
		t.Fatalf("read relation: %v", err)
	}
	if low != "wx_a" || high != "wx_c" || inviter != "wx_a" || at != 4000 {
		t.Errorf("relation = %s/%s/%s/%d", low, high, inviter, at)
	}
	// 邀请码大小写敏感:只差大小写的码是另一个码
	if _, err := db.ExecContext(ctx, `INSERT INTO player_invite_code (user_id, invite_code, created_at_ms)
		VALUES ('wx_z', 'DY8Z2RFVS3MK9PWQ6UH4XG', 1)`); err != nil {
		t.Errorf("case-variant code rejected by unique key: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM player_invite_code WHERE user_id = 'wx_z'"); err != nil {
		t.Fatal(err)
	}
	invites, _, _, _ := storage.ScanPendingInvites(ctx, 0)
	relations, _, _, _ := storage.ScanPendingDaoFriends(ctx, 0)
	if len(invites) != 0 || len(relations) != 0 {
		t.Errorf("pending after sync: invites=%v relations=%v", invites, relations)
	}

	// Redis 丢失后从 MySQL 恢复:老玩家登录仍拿到原来的码,已有关系仍是 already bound
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	gotInvites, gotRelations, err := ds.RebuildFromDB(ctx)
	if err != nil || gotInvites != 2 || gotRelations != 2 {
		t.Fatalf("rebuild = %d invites, %d relations, %v", gotInvites, gotRelations, err)
	}
	if code, _ := storage.GetOrCreate(ctx, &entity.InviteCode{UserID: "wx_a", Code: "Zz7Hn2Lp9Xr4Tv6Wy8Za1q"}); code != syncCodeA {
		t.Errorf("code after rebuild = %q, want %q", code, syncCodeA)
	}
	if owner, _ := storage.Owner(ctx, syncCodeB); owner != "wx_b" {
		t.Errorf("owner after rebuild = %q", owner)
	}
	if created, _ := storage.Bind(ctx, entity.NewRelation("wx_c", "wx_a", 9000)); created {
		t.Error("restored relation must report already bound")
	}
}
