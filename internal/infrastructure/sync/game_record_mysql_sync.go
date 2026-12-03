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
// client_run_id 仅结构化历史摘要(specs/006)非空:uk_user_client_run 对 NULL 不生效,旧版任意 JSON
// 行不受影响;idx_user_history_order 服务历史修剪与重建的排序。
const createGameRecordTableDDL = `
CREATE TABLE IF NOT EXISTS player_game_record (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  record_id     CHAR(32)        NOT NULL,
  user_id       VARCHAR(64)     NOT NULL,
  data          JSON            NOT NULL,
  created_at_ms BIGINT          NOT NULL,
  client_ip     VARCHAR(45)     NOT NULL DEFAULT '',
  client_run_id VARCHAR(96)     NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_record_id (record_id),
  KEY idx_user_created (user_id, created_at_ms),
  UNIQUE KEY uk_user_client_run (user_id, client_run_id),
  KEY idx_user_history_order (user_id, created_at_ms, record_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`

// 003 时期建的表没有 client_run_id;MySQL 的 ADD COLUMN 不支持 IF NOT EXISTS,先查 information_schema。
const (
	checkClientRunColumnSQL = `
SELECT COUNT(*) FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'player_game_record' AND COLUMN_NAME = 'client_run_id'`
	addClientRunColumnDDL = `
ALTER TABLE player_game_record
  ADD COLUMN client_run_id VARCHAR(96) NULL,
  ADD UNIQUE KEY uk_user_client_run (user_id, client_run_id),
  ADD KEY idx_user_history_order (user_id, created_at_ms, record_id)`
)

// 不用 INSERT IGNORE:它会把数据错误降级为警告并写入残缺数据。
// 冲突有两种且只会命中同一行或互不相干的行:record_id 相同是队列重放,更新为相同值等于无操作;
// (user_id, client_run_id) 相同而 record_id 不同,只发生在原记录已被 100 局留存策略淘汰、
// 同一对局 ID 被当作新记录重新接收之后(specs/006),此时用新记录覆盖已淘汰的旧行。
const insertGameRecordSQL = `
INSERT INTO player_game_record (record_id, user_id, data, created_at_ms, client_ip, client_run_id)
VALUES (?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE record_id = ?, data = ?, created_at_ms = ?, client_ip = ?`

// 历史修剪:只删结构化摘要行(client_run_id 非空),旧版任意 JSON 行永不因此删除(specs/006)。
// 先取第 100 新的行作为保留窗口下界,再删除严格更旧的结构化行;不足 100 行时无事可做。
var selectHistoryBoundarySQL = fmt.Sprintf(`
SELECT created_at_ms, record_id FROM player_game_record
WHERE user_id = ? AND client_run_id IS NOT NULL
ORDER BY created_at_ms DESC, record_id DESC
LIMIT 1 OFFSET %d`, repository_impl.GameHistoryRetention-1)

const deleteHistoryBeyondSQL = `
DELETE FROM player_game_record
WHERE user_id = ? AND client_run_id IS NOT NULL
  AND (created_at_ms < ? OR (created_at_ms = ? AND record_id < ?))`

// 重建在线历史:按唯一键 (user_id, client_run_id) 游标分页读结构化摘要行(scanByCursor)。
// 走 uk_user_client_run 范围扫描:client_run_id 为 NULL 的旧版行在索引内就被过滤,不回表;
// 同一账号的行在结果中连续,Go 侧按新→旧排序后每账号只保留前 100 条。
// FORCE INDEX 固定执行计划,避免优化器改选全表扫描 + filesort,让每页都重新排序整表。
const (
	selectHistoryColumns = `
SELECT user_id, record_id, client_run_id, data, created_at_ms
FROM player_game_record FORCE INDEX (uk_user_client_run)`
	selectHistoryFirstPageSQL = selectHistoryColumns + `
WHERE client_run_id IS NOT NULL
ORDER BY user_id, client_run_id LIMIT ?`
	selectHistoryNextPageSQL = selectHistoryColumns + `
WHERE client_run_id IS NOT NULL
  AND (user_id > ? OR (user_id = ? AND client_run_id > ?))
ORDER BY user_id, client_run_id LIMIT ?`
)

// GameRecordSyncer 把 Redis 队列中的游戏记录批量追加进 MySQL(流程见 drainQueue),
// 并在每批写入后把各账号的结构化历史摘要修剪到最近 100 条。
type GameRecordSyncer struct {
	db          *sql.DB // nil 表示停用
	queue       *repository_impl.GameRecordRedisQueue
	history     *repository_impl.GameHistoryRedisStorage // 重建在线历史时回填的目标
	interval    time.Duration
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
	var hasColumn int
	if err := s.db.QueryRowContext(ctx, checkClientRunColumnSQL).Scan(&hasColumn); err != nil {
		return fmt.Errorf("check game record schema: %w", err)
	}
	if hasColumn == 0 {
		if _, err := s.db.ExecContext(ctx, addClientRunColumnDDL); err != nil {
			return fmt.Errorf("migrate game record schema (client_run_id): %w", err)
		}
		util.Logger().Info("game record sync: added client_run_id column and history indexes")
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
	dropped, err := execRows(ctx, tx, "game record", insertGameRecordSQL, len(records),
		func(i int) []any {
			r := records[i]
			clientRunID := sql.NullString{String: r.ClientRunID, Valid: r.ClientRunID != ""}
			return []any{r.ID, r.UserID, string(r.Data), r.CreatedAtMs, r.ClientIP, clientRunID,
				r.ID, string(r.Data), r.CreatedAtMs, r.ClientIP}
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
func (s *GameRecordSyncer) pruneHistory(ctx context.Context, tx *sql.Tx, records []*entity.GameRecord) error {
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
		if _, err := tx.ExecContext(ctx, deleteHistoryBeyondSQL, user, boundaryMs, boundaryMs, boundaryID); err != nil {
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
	// 修剪与插入同事务,每账号结构化行不超过保留上限,batch 有界。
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
			batch = batch[:repository_impl.GameHistoryRetention] // 超出保留上限的更旧行,等后台修剪删除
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
