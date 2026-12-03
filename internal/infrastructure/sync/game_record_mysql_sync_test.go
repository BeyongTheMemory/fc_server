package sync

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"fc_server/internal/domain/record/entity"
	"fc_server/internal/infrastructure/repository_impl"
	"fc_server/internal/util"
)

// 集成测试:仅在 TEST_MYSQL_DSN 设置时运行;Redis 部分使用本地 DB 15。
func newTestGameRecordSyncer(t *testing.T) (*GameRecordSyncer, *repository_impl.GameRecordRedisQueue, *sql.DB) {
	t.Helper()
	_, rankStorage, db := newTestSyncer(t)
	queue := repository_impl.NewGameRecordRedisQueue(rankStorage.Client(), 1000)
	gs := NewGameRecordSyncer(db, queue, repository_impl.NewGameHistoryRedisStorage(rankStorage.Client(), 1000), time.Second)
	ctx := context.Background()
	if err := gs.ensureSchema(ctx); err != nil {
		t.Fatalf("ensure game record schema: %v", err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM player_game_record"); err != nil {
		t.Fatalf("clean player_game_record: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), "DELETE FROM player_game_record") })
	return gs, queue, db
}

func gameRec(id, user, data string, at int64) *entity.GameRecord {
	return &entity.GameRecord{ID: fmt.Sprintf("%032s", id), UserID: user, Data: []byte(data), CreatedAtMs: at, ClientIP: "2001:db8::1"}
}

func countRecords(t *testing.T, db *sql.DB, userID string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM player_game_record WHERE user_id = ?", userID).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

func TestGameRecordSyncAppendsAndDrainsQueue(t *testing.T) {
	gs, queue, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	for i, r := range []*entity.GameRecord{
		gameRec("1", "wx_a", `{"stage":1,"note":"胜利🎴"}`, 1000),
		gameRec("2", "wx_a", `{"stage":2}`, 2000),
		gameRec("3", "wx_b", `{"stage":1}`, 3000),
	} {
		if err := queue.Append(ctx, r); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	gs.syncRound(ctx)

	if a, b := countRecords(t, db, "wx_a"), countRecords(t, db, "wx_b"); a != 2 || b != 1 {
		t.Errorf("rows a=%d b=%d, want 2/1", a, b)
	}
	var note string
	if err := db.QueryRowContext(ctx,
		"SELECT JSON_UNQUOTE(JSON_EXTRACT(data, '$.note')) FROM player_game_record WHERE record_id = ?",
		fmt.Sprintf("%032s", "1")).Scan(&note); err != nil || note != "胜利🎴" {
		t.Errorf("stored json note = %q (%v)", note, err)
	}
	if n, _ := queue.Len(ctx); n != 0 {
		t.Errorf("queue len after sync = %d, want 0", n)
	}
	var ip string
	if err := db.QueryRowContext(ctx, "SELECT client_ip FROM player_game_record LIMIT 1").Scan(&ip); err != nil || ip != "2001:db8::1" {
		t.Errorf("client_ip = %q (%v)", ip, err)
	}
}

func TestGameRecordReplayIsDeduplicated(t *testing.T) {
	gs, queue, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	r := gameRec("9", "wx_a", `{"stage":9}`, 1000)
	if _, err := gs.insertBatch(ctx, []*entity.GameRecord{r}); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	// 模拟"已提交但未删除队头"后重放同一记录
	if err := queue.Append(ctx, r); err != nil {
		t.Fatalf("append: %v", err)
	}
	gs.syncRound(ctx)
	if n := countRecords(t, db, "wx_a"); n != 1 {
		t.Errorf("rows after replay = %d, want 1", n)
	}
}

func TestGameRecordPoisonRecordIsDropped(t *testing.T) {
	gs, queue, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	tooDeep := strings.Repeat(`{"a":`, 120) + `1` + strings.Repeat(`}`, 120)
	_ = queue.Append(ctx, gameRec("1", "wx_a", tooDeep, 1000))
	_ = queue.Append(ctx, gameRec("2", "wx_a", `{"ok":true}`, 2000))

	gs.syncRound(ctx)

	if n := countRecords(t, db, "wx_a"); n != 1 {
		t.Errorf("rows = %d, want only the valid record", n)
	}
	if n, _ := queue.Len(ctx); n != 0 {
		t.Errorf("poison record must not block the queue, len = %d", n)
	}
}

func TestGameRecordSyncSkipsWhenLockHeld(t *testing.T) {
	gs, queue, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	_ = queue.Append(ctx, gameRec("1", "wx_a", `{}`, 1000))
	if ok, _ := queue.AcquireFlushLock(ctx, "another-instance", time.Minute); !ok {
		t.Fatal("seed lock")
	}
	gs.syncRound(ctx)
	if n := countRecords(t, db, "wx_a"); n != 0 {
		t.Errorf("rows = %d, want 0 while another instance holds the lock", n)
	}
	if n, _ := queue.Len(ctx); n != 1 {
		t.Errorf("queue len = %d, want 1", n)
	}
}

// historyRow 一条结构化历史摘要的队列元素;data 用存储层的规范编码,与线上一致。
func historyRow(t *testing.T, id, user, runID string, at int64, stage int64) *entity.GameRecord {
	t.Helper()
	data, err := repository_impl.EncodeGameHistorySummary(entity.GameHistorySummary{
		ClientRunID: runID, FinishedAtMs: at - 5, Mode: "ranked", Outcome: "stopped",
		Stage: stage, StageName: "大乘 - 圆满", TotalCultivation: "864000",
	})
	if err != nil {
		t.Fatal(err)
	}
	r := gameRec(id, user, string(data), at)
	r.ClientRunID = runID
	return r
}

func countHistoryRows(t *testing.T, db *sql.DB, userID string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM player_game_record WHERE user_id = ? AND client_run_id IS NOT NULL", userID).Scan(&n); err != nil {
		t.Fatalf("count history: %v", err)
	}
	return n
}

func TestGameHistoryPrunedToRetentionLegacyRowsKept(t *testing.T) {
	gs, _, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	retention := repository_impl.GameHistoryRetention

	var batch []*entity.GameRecord
	batch = append(batch, gameRec("legacy1", "wx_a", `{"stage":1}`, 1)) // 旧版记录,最旧也不能被修剪
	for i := 1; i <= retention+5; i++ {
		batch = append(batch, historyRow(t, fmt.Sprintf("h%d", i), "wx_a", fmt.Sprintf("run-%d", i), int64(1000+i), int64(i)))
	}
	batch = append(batch, historyRow(t, "b1", "wx_b", "run-1", 1000, 1)) // 其他账号同名对局 ID 不冲突
	if _, err := gs.insertBatch(ctx, batch); err != nil {
		t.Fatalf("insertBatch: %v", err)
	}

	if n := countHistoryRows(t, db, "wx_a"); n != retention {
		t.Errorf("history rows = %d, want %d", n, retention)
	}
	if n := countRecords(t, db, "wx_a"); n != retention+1 {
		t.Errorf("all rows = %d, want %d (history + legacy)", n, retention+1)
	}
	var oldest string
	if err := db.QueryRowContext(ctx, `SELECT client_run_id FROM player_game_record
		WHERE user_id = 'wx_a' AND client_run_id IS NOT NULL ORDER BY created_at_ms ASC LIMIT 1`).Scan(&oldest); err != nil || oldest != "run-6" {
		t.Errorf("oldest kept = %q (%v), want run-6", oldest, err)
	}
	if n := countHistoryRows(t, db, "wx_b"); n != 1 {
		t.Errorf("wx_b history rows = %d, want 1", n)
	}
}

func TestGameHistoryReuploadAfterEvictionReplacesRow(t *testing.T) {
	gs, _, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	if _, err := gs.insertBatch(ctx, []*entity.GameRecord{historyRow(t, "old", "wx_a", "run-1", 1000, 1)}); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	// Redis 已淘汰旧记录后,同对局 ID 以新 record_id 重新接收
	again := historyRow(t, "new", "wx_a", "run-1", 9000, 7)
	if _, err := gs.insertBatch(ctx, []*entity.GameRecord{again}); err != nil {
		t.Fatalf("re-upload insert: %v", err)
	}
	var recordID string
	var at int64
	if err := db.QueryRowContext(ctx, "SELECT record_id, created_at_ms FROM player_game_record WHERE user_id = 'wx_a'").Scan(&recordID, &at); err != nil ||
		recordID != again.ID || at != 9000 {
		t.Errorf("row = %s/%d (%v), want %s/9000", recordID, at, err, again.ID)
	}
	// 新记录的队列重放仍然幂等
	if _, err := gs.insertBatch(ctx, []*entity.GameRecord{again}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n := countRecords(t, db, "wx_a"); n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
}

func TestGameRecordSchemaMigratesLegacyTable(t *testing.T) {
	gs, _, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	// 还原成 003 时期的表结构并留一条旧数据
	if _, err := db.ExecContext(ctx, "DROP TABLE player_game_record"); err != nil {
		t.Fatal(err)
	}
	legacyDDL := strings.NewReplacer(
		"  client_run_id VARCHAR(96)     NULL,\n", "",
		",\n  UNIQUE KEY uk_user_client_run (user_id, client_run_id),\n  KEY idx_user_history_order (user_id, created_at_ms, record_id)", "",
	).Replace(createGameRecordTableDDL)
	if strings.Contains(legacyDDL, "client_run_id") {
		t.Fatalf("legacy DDL still mentions client_run_id:\n%s", legacyDDL)
	}
	if _, err := db.ExecContext(ctx, legacyDDL); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO player_game_record (record_id, user_id, data, created_at_ms) VALUES (?, 'wx_a', '{}', 1)",
		fmt.Sprintf("%032s", "legacy")); err != nil {
		t.Fatal(err)
	}

	gs.schemaReady = false
	if err := gs.ensureSchema(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	gs.schemaReady = false
	if err := gs.ensureSchema(ctx); err != nil {
		t.Fatalf("second ensureSchema must be a no-op: %v", err)
	}
	if _, err := gs.insertBatch(ctx, []*entity.GameRecord{historyRow(t, "h1", "wx_a", "run-1", 1000, 1)}); err != nil {
		t.Fatalf("insert after migration: %v", err)
	}
	if n, h := countRecords(t, db, "wx_a"), countHistoryRows(t, db, "wx_a"); n != 2 || h != 1 {
		t.Errorf("rows = %d, history = %d, want 2/1", n, h)
	}
}

func TestGameHistoryRebuildFromDB(t *testing.T) {
	gs, _, _ := newTestGameRecordSyncer(t)
	ctx := context.Background()
	// 每页 2 行:按 (user_id, client_run_id) 分页为 [a/run-1 a/run-2] [a/run-3 b/run-b] [],
	// wx_a 跨页、页内按对局 ID 而非时间排序,回填时须整体按新→旧重排
	setRebuildPageSize(t, 2)
	batch := []*entity.GameRecord{gameRec("legacy", "wx_a", `{"stage":1}`, 1)}
	for i := 1; i <= 3; i++ {
		batch = append(batch, historyRow(t, fmt.Sprintf("a%d", i), "wx_a", fmt.Sprintf("run-%d", i), int64(1000*i), int64(i)))
	}
	batch = append(batch, historyRow(t, "b1", "wx_b", "run-b", 500, 4))
	if _, err := gs.insertBatch(ctx, batch); err != nil {
		t.Fatalf("insertBatch: %v", err)
	}

	users, err := gs.RebuildHistoryFromDB(ctx)
	if err != nil || users != 2 {
		t.Fatalf("RebuildHistoryFromDB = (%d, %v), want 2 users", users, err)
	}
	records, hasMore, err := gs.history.List(ctx, "wx_a", nil, 10)
	if err != nil || hasMore || len(records) != 3 {
		t.Fatalf("rebuilt wx_a = %d records (hasMore %v, %v)", len(records), hasMore, err)
	}
	if records[0].Summary.ClientRunID != "run-3" || records[0].Summary.Stage != 3 || records[0].Summary.StageName != "大乘 - 圆满" || records[2].Summary.ClientRunID != "run-1" {
		t.Errorf("rebuilt order/content = %+v ... %+v", records[0], records[2])
	}
	// 重建后的幂等判定:MySQL JSON 列回读后重新规范化,相同摘要仍判为重复
	dup := historyRow(t, "zz", "wx_a", "run-2", 1, 2)
	summary, _ := repository_impl.DecodeGameHistorySummary(dup.Data)
	summary.FinishedAtMs = 2000 - 5
	saved, isDup, err := gs.history.Save(ctx, &entity.GameHistoryRecord{ID: fmt.Sprintf("%032s", "zz"), UserID: "wx_a", Summary: summary, CreatedAtMs: 9999})
	if err != nil || !isDup || saved.ID != fmt.Sprintf("%032s", "a2") {
		t.Errorf("duplicate after rebuild = (%+v, %v, %v)", saved, isDup, err)
	}
}

func TestDisabledGameRecordSyncerIsSafe(t *testing.T) {
	util.InitLogger()
	gs := NewGameRecordSyncer(nil, nil, nil, time.Second)
	if gs.Enabled() {
		t.Error("syncer without db should be disabled")
	}
	gs.Start()
	gs.Stop()
}
