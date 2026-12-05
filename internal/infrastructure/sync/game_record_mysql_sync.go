package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"fc_server/internal/domain/record/entity"
	"fc_server/internal/infrastructure/repository_impl"
	"fc_server/internal/util"

	"go.uber.org/zap"
)

// player_game_record 只追加;record_id 唯一键保证队列重放(如提交后、删除队头前崩溃)不会重复插入。
// client_run_id 仅结构化历史摘要(specs/006)非空;idx_user_history_order 服务历史修剪的排序。
//
// 软删除:status=0 是在线历史,status=1 是已删除;超出 100 局保留窗口的结构化摘要由修剪置为 status=1,
// updated_at_ms 记修剪时刻,行留在表里。生成列 active_client_run_id 只在 status=0 时等于 client_run_id
// (否则为 NULL),唯一键 uk_user_active_run 只约束在线行:同一对局 ID 被淘汰后重新接收时新增一行在线记录,
// 不覆盖已淘汰的旧行;旧版任意 JSON 行(client_run_id 为 NULL)不受约束,也不参与修剪,status 恒为 0。
// updated_at_ms:写入或状态变更时刻(Unix 毫秒)。
const createGameRecordTableDDL = `
CREATE TABLE IF NOT EXISTS player_game_record (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  record_id     CHAR(32)        NOT NULL,
  user_id       VARCHAR(64)     NOT NULL,
  data          JSON            NOT NULL,
  created_at_ms BIGINT          NOT NULL,
  client_ip     VARCHAR(45)     NOT NULL DEFAULT '',
  client_run_id VARCHAR(96)     NULL,
  status        TINYINT         NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(超出 100 局保留窗口的历史摘要)',
  updated_at_ms BIGINT          NOT NULL DEFAULT 0 COMMENT '写入或状态变更时刻(Unix 毫秒)',
  active_client_run_id VARCHAR(96) AS (IF(status = 0, client_run_id, NULL)) STORED COMMENT '仅正常行非空,用于在线历史按对局 ID 去重',
  PRIMARY KEY (id),
  UNIQUE KEY uk_record_id (record_id),
  KEY idx_user_created (user_id, created_at_ms),
  UNIQUE KEY uk_user_active_run (user_id, active_client_run_id),
  KEY idx_user_history_order (user_id, status, created_at_ms, record_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`

// 不用 INSERT IGNORE:它会把数据错误降级为警告并写入残缺数据。
// 冲突有两种且只会命中同一行或互不相干的行:record_id 相同是队列重放,更新为相同值等于无操作
// (被修剪软删除的行重放后仍是 status=1,updated_at_ms 也不变,仍是删除时刻);
// uk_user_active_run 冲突(同一账号同一对局 ID 的在线行,record_id 不同)只发生在 Redis 已淘汰旧记录
// 而 MySQL 仍在保留窗口内时,同一对局 ID 被当作新记录重新接收(specs/006),此时用新记录更新这条在线行。
// MySQL 也已淘汰(status=1)时旧行的 active_client_run_id 为 NULL,不冲突,新增一行。
const insertGameRecordSQL = `
INSERT INTO player_game_record (record_id, user_id, data, created_at_ms, client_ip, client_run_id, updated_at_ms)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE updated_at_ms = IF(status = 0, ?, updated_at_ms),
  record_id = ?, data = ?, created_at_ms = ?, client_ip = ?`

// 历史修剪:只软删除结构化摘要行(client_run_id 非空),旧版任意 JSON 行永不因此标记(specs/006)。
// 先取第 100 新的在线行作为保留窗口下界,再把严格更旧的在线结构化行置为 status=1、updated_at_ms 记修剪时刻;
// 不足 100 行时无事可做。行不删除。
var selectHistoryBoundarySQL = fmt.Sprintf(`
SELECT created_at_ms, record_id FROM player_game_record
WHERE user_id = ? AND status = 0 AND client_run_id IS NOT NULL
ORDER BY created_at_ms DESC, record_id DESC
LIMIT 1 OFFSET %d`, repository_impl.GameHistoryRetention-1)

const softDeleteHistoryBeyondSQL = `
UPDATE player_game_record SET status = 1, updated_at_ms = ?
WHERE user_id = ? AND status = 0 AND client_run_id IS NOT NULL
  AND (created_at_ms < ? OR (created_at_ms = ? AND record_id < ?))`

// 重建在线历史:按唯一键 (user_id, active_client_run_id) 游标分页读在线结构化摘要行(scanByCursor)。
// active_client_run_id 非空等价于 status=0 且 client_run_id 非空;旧版行与已软删除的行在索引内就被过滤,不回表;
// 同一账号的行在结果中连续,Go 侧按新→旧排序后每账号只保留前 100 条。
// FORCE INDEX 固定执行计划,避免优化器改选全表扫描 + filesort,让每页都重新排序整表。
const (
	selectHistoryColumns = `
SELECT user_id, record_id, client_run_id, data, created_at_ms
FROM player_game_record FORCE INDEX (uk_user_active_run)`
	selectHistoryFirstPageSQL = selectHistoryColumns + `
WHERE active_client_run_id IS NOT NULL
ORDER BY user_id, active_client_run_id LIMIT ?`
	selectHistoryNextPageSQL = selectHistoryColumns + `
WHERE active_client_run_id IS NOT NULL
  AND (user_id > ? OR (user_id = ? AND active_client_run_id > ?))
ORDER BY user_id, active_client_run_id LIMIT ?`
)

// GameRecordSyncer 把 Redis 队列中的游戏记录批量追加进 MySQL(流程见 drainQueue),
// 并在每批写入后把各账号的结构化历史摘要修剪到最近 100 条(超出的软删除)。
type GameRecordSyncer struct {
	db          *sql.DB // nil 表示停用
	queue       *repository_impl.GameRecordRedisQueue
	history     *repository_impl.GameHistoryRedisStorage // 重建在线历史时回填的目标
	interval    time.Duration
	now         func() time.Time // 写入与修剪时刻(updated_at_ms);测试注入
	schemaReady bool
	started     bool
	stopCh      chan struct{}
	doneCh      chan struct{}
}

func NewGameRecordSyncer(db *sql.DB, queue *repository_impl.GameRecordRedisQueue, history *repository_impl.GameHistoryRedisStorage, interval time.Duration) *GameRecordSyncer {
	return &GameRecordSyncer{
		db:       db,
		queue:    queue,
		history:  history,
		interval: interval,
		now:      time.Now,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

func (s *GameRecordSyncer) Enabled() bool {
	return s.db != nil
}

func (s *GameRecordSyncer) Start() {
	if !s.Enabled() {
		util.Logger().Warn("game record persistence disabled: MYSQL_DSN not set; records accumulate in redis up to GAME_RECORD_QUEUE_MAX")
		return
	}
	s.started = true
	go s.run()
}

func (s *GameRecordSyncer) run() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.syncRound(context.Background())
		case <-s.stopCh:
			s.syncRound(context.Background())
			return
		}
	}
}

// Stop 停止循环并等待最后一轮 flush 完成。
func (s *GameRecordSyncer) Stop() {
	if !s.started {
		return
	}
	close(s.stopCh)
	<-s.doneCh
}

func (s *GameRecordSyncer) ensureSchema(ctx context.Context) error {
	if s.schemaReady {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, createGameRecordTableDDL); err != nil {
		return fmt.Errorf("ensure game record schema: %w", err)
	}
	// 已有表不自动 ALTER(schema_check.go):缺 updated_at_ms 或索引定义不符时报错,等手工迁移。
	// 唯一键若仍是 (user_id, client_run_id),重新接收的对局会更新到已软删除的行上而丢失,所以按索引定义核对。
	if err := requireColumn(ctx, s.db, "player_game_record", "updated_at_ms"); err != nil {
		return err
	}
	if err := requireIndex(ctx, s.db, "player_game_record", "uk_user_active_run", "user_id", "active_client_run_id"); err != nil {
		return err
	}
	if err := requireIndex(ctx, s.db, "player_game_record", "idx_user_history_order", "user_id", "status", "created_at_ms", "record_id"); err != nil {
		return err
	}
	s.schemaReady = true
	return nil
}

func (s *GameRecordSyncer) syncRound(ctx context.Context) {
	if err := s.ensureSchema(ctx); err != nil {
		util.Logger().Error("game record sync: schema not ready", zap.Error(err))
		return
	}
	drainQueue(ctx, "game record", s.queue, s.insertBatch)
}

// insertBatch 在一个事务中追加一批记录并修剪受影响账号的历史摘要,返回因内容非法被丢弃的条数。
// 事务提交后队头才会被删除(drainQueue);提交后崩溃导致的重放由 record_id 唯一键去重。
func (s *GameRecordSyncer) insertBatch(ctx context.Context, records []*entity.GameRecord) (int, error) {
	if len(records) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	nowMs := s.now().UnixMilli()
	dropped, err := execRows(ctx, tx, "game record", insertGameRecordSQL, len(records),
		func(i int) []any {
			r := records[i]
			clientRunID := sql.NullString{String: r.ClientRunID, Valid: r.ClientRunID != ""}
			return []any{r.ID, r.UserID, string(r.Data), r.CreatedAtMs, r.ClientIP, clientRunID, nowMs,
				nowMs, r.ID, string(r.Data), r.CreatedAtMs, r.ClientIP}
		},
		func(i int) []zap.Field {
			return []zap.Field{zap.String("record_id", records[i].ID), zap.String("user_id", records[i].UserID)}
		})
	if err != nil {
		return 0, err
	}
	if err := s.pruneHistory(ctx, tx, records); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return dropped, nil
}

// pruneHistory 把本批涉及结构化摘要的账号修剪到保留上限(specs/006),与插入同一事务。
// 超出保留窗口的行软删除:status 置为 1,updated_at_ms 记本次修剪时刻。
func (s *GameRecordSyncer) pruneHistory(ctx context.Context, tx *sql.Tx, records []*entity.GameRecord) error {
	prunedAtMs := s.now().UnixMilli()
	users := make(map[string]bool)
	for _, r := range records {
		if r.ClientRunID != "" {
			users[r.UserID] = true
		}
	}
	for user := range users {
		var boundaryMs int64
		var boundaryID string
		err := tx.QueryRowContext(ctx, selectHistoryBoundarySQL, user).Scan(&boundaryMs, &boundaryID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // 结构化摘要不足保留上限
		}
		if err != nil {
			return fmt.Errorf("history retention boundary for %s: %w", user, err)
		}
		if _, err := tx.ExecContext(ctx, softDeleteHistoryBeyondSQL, prunedAtMs, user, boundaryMs, boundaryMs, boundaryID); err != nil {
			return fmt.Errorf("prune history for %s: %w", user, err)
		}
	}
	return nil
}

// RebuildHistoryFromDB 从 MySQL 读取每个账号最近 100 条结构化摘要并回填 Redis 在线历史
// (specs/006 恢复路径,REBUILD_GAME_HISTORY_FROM_DB)。返回回填的账号数。
// 与其他 Rebuild 一样只在启动时、开放 HTTP 之前调用,不走在线查询路径。
func (s *GameRecordSyncer) RebuildHistoryFromDB(ctx context.Context) (int, error) {
	if !s.Enabled() {
		return 0, errors.New("mysql is not configured")
	}
	if s.history == nil {
		return 0, errors.New("history storage is not configured")
	}
	if err := s.ensureSchema(ctx); err != nil {
		return 0, err
	}
	users := 0
	currentUser, started := "", false
	var batch []*entity.GameHistoryRecord
	// flush 写入上一个账号:同一账号的行可能跨页,只在账号切换或读完时整体回填。
	// 修剪与插入同事务,每账号在线结构化行不超过保留上限,batch 有界。
	flush := func() error {
		if !started {
			return nil
		}
		sort.Slice(batch, func(i, j int) bool {
			if batch[i].CreatedAtMs != batch[j].CreatedAtMs {
				return batch[i].CreatedAtMs > batch[j].CreatedAtMs
			}
			return batch[i].ID > batch[j].ID
		})
		if len(batch) > repository_impl.GameHistoryRetention {
			batch = batch[:repository_impl.GameHistoryRetention] // 超出保留上限的更旧行,等后台修剪软删除
		}
		if err := s.history.RestoreUser(ctx, currentUser, batch); err != nil {
			return err
		}
		users++
		return nil
	}
	err := scanByCursor(ctx, s.db, selectHistoryFirstPageSQL, selectHistoryNextPageSQL, func(rows *sql.Rows) ([]any, error) {
		var userID, recordID, clientRunID, data string
		var createdAtMs int64
		if err := rows.Scan(&userID, &recordID, &clientRunID, &data, &createdAtMs); err != nil {
			return nil, fmt.Errorf("scan history record: %w", err)
		}
		if !started || userID != currentUser {
			if err := flush(); err != nil {
				return nil, err
			}
			currentUser, started, batch = userID, true, nil
		}
		cursor := []any{userID, userID, clientRunID}
		summary, err := repository_impl.DecodeGameHistorySummary([]byte(data))
		if err != nil || summary.ClientRunID != clientRunID {
			util.Logger().Error("game history rebuild: skipping malformed row",
				zap.String("record_id", recordID), zap.String("user_id", userID), zap.Error(err))
			return cursor, nil
		}
		batch = append(batch, &entity.GameHistoryRecord{
			ID:          recordID,
			UserID:      userID,
			Summary:     summary,
			CreatedAtMs: createdAtMs,
		})
		return cursor, nil
	})
	if err != nil {
		return users, fmt.Errorf("rebuild history records: %w", err)
	}
	if err := flush(); err != nil {
		return users, err
	}
	return users, nil
}
