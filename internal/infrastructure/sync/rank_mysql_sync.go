// Package sync 将 Redis 中的玩家最高分增量定期同步到 MySQL 持久备份,
// 并支持从 MySQL 全量重建 Redis 榜单(specs/001 research.md R5~R8)。
// MySQL 不在在线请求路径上;MYSQL_DSN 未配置时同步器处于停用态。
package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"fc_server/internal/config"
	"fc_server/internal/domain/rank/entity"
	"fc_server/internal/domain/rank/entity/vo"
	"fc_server/internal/domain/rank/repository"
	"fc_server/internal/infrastructure/repository_impl"
	"fc_server/internal/util"

	"github.com/go-sql-driver/mysql"
	"go.uber.org/zap"
)

// 修为可超过任何整数类型,以十进制字符串保存(最多 vo.MaxCultivationDigitsLimit=4096 位);
// score_key 是三项成绩的有序编码(与 Redis 成员前缀相同,见 repository_impl.ScoreKey),
// 按字节比较即按成绩比较,最长 10+2*(4+4096)=8210 字节。MySQL 只做备份与恢复,不在线排序,
// 因此不为 score_key 建索引(也超出 InnoDB 3072 字节的索引上限)。
//
// 软删除:status=0 是当前榜单成绩,status=1 是已删除;管理员清榜(RankResetter)把当前行置为
// status=1,updated_at_ms 记清榜时刻,行留在表里。主键是自增 id,历次被清掉的成绩各占一行;
// 生成列 active_user_id 只在 status=0 时等于 user_id(否则为 NULL),它的唯一键保证每人只有一行
// 当前成绩,已删除的行不参与唯一约束。同步只写 status=0 的行,重建也只读这些行。
// updated_at_ms:最近一次写入成绩或变更状态的时刻(Unix 毫秒)。
const createTableDDL = `
CREATE TABLE IF NOT EXISTS user_best_score (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id           VARCHAR(64)  NOT NULL,
  user_name         VARCHAR(64)  NOT NULL DEFAULT '',
  stage             BIGINT       NOT NULL,
  stage_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  total_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  score_key         VARCHAR(8210) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  achieved_at       BIGINT       NOT NULL,
  seed              VARCHAR(8) CHARACTER SET ascii NOT NULL DEFAULT '',
  client_ip         VARCHAR(45)  NOT NULL DEFAULT '',
  province          VARCHAR(64)  NOT NULL DEFAULT '',
  city              VARCHAR(64)  NOT NULL DEFAULT '',
  updated_at        TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP
                                 ON UPDATE CURRENT_TIMESTAMP,
  status            TINYINT      NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(清榜软删除)',
  updated_at_ms     BIGINT       NOT NULL DEFAULT 0 COMMENT '最近一次写入或状态变更时刻(Unix 毫秒)',
  active_user_id    VARCHAR(64)  AS (IF(status = 0, user_id, NULL)) STORED COMMENT '仅正常行非空,用于每人一行当前成绩的唯一约束',
  PRIMARY KEY (id),
  UNIQUE KEY uk_active_user (active_user_id),
  KEY idx_status_user (status, user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

// upsertSQL 只接受更好的成绩,乱序批次不会回退成绩与其元数据(data-model.md)。
// 新行的 status 取默认值 0,只会在 uk_active_user 上与该玩家的当前行冲突,已删除的行不受影响。
// updated_at_ms 与昵称同条件(成绩不差于当前)才更新;score_key 必须最后赋值:前面各列的 IF 比较的仍是旧 score_key。
const upsertSQL = `
INSERT INTO user_best_score
  (user_id, user_name, stage, stage_cultivation, total_cultivation, score_key,
   achieved_at, client_ip, province, city, seed, updated_at_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  updated_at_ms     = IF(VALUES(score_key) >= score_key, VALUES(updated_at_ms), updated_at_ms),
  user_name         = IF(VALUES(score_key) >= score_key, VALUES(user_name), user_name),
  stage             = IF(VALUES(score_key) >  score_key, VALUES(stage), stage),
  stage_cultivation = IF(VALUES(score_key) >  score_key, VALUES(stage_cultivation), stage_cultivation),
  total_cultivation = IF(VALUES(score_key) >  score_key, VALUES(total_cultivation), total_cultivation),
  achieved_at       = IF(VALUES(score_key) >  score_key, VALUES(achieved_at), achieved_at),
  seed              = IF(VALUES(score_key) >  score_key, VALUES(seed), seed),
  client_ip         = IF(VALUES(score_key) >  score_key, VALUES(client_ip), client_ip),
  province          = IF(VALUES(score_key) >= score_key, VALUES(province), province),
  city              = IF(VALUES(score_key) >= score_key, VALUES(city), city),
  score_key         = GREATEST(score_key, VALUES(score_key))`

// createDreamTableDDL 冥榜(梦蝶局)最好成绩,结构与 user_best_score 相同,规则也相同(软删除、每人一行当前成绩、
// 只升不降),只是没有地区列;seed 为玩家输入的种子(最多 128 个 UTF-16 code unit,含中文),
// 用 utf8mb4_bin 原样保存。新表,与 deploy/migrations/20261207_dream_board.sql 一致。
const createDreamTableDDL = `
CREATE TABLE IF NOT EXISTS user_dream_best_score (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id           VARCHAR(64)  NOT NULL,
  user_name         VARCHAR(64)  NOT NULL DEFAULT '',
  stage             BIGINT       NOT NULL,
  stage_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  total_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  score_key         VARCHAR(8210) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  achieved_at       BIGINT       NOT NULL,
  seed              VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '' COMMENT '梦蝶种子(玩家输入,原样保存)',
  client_ip         VARCHAR(45)  NOT NULL DEFAULT '',
  updated_at        TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP
                                 ON UPDATE CURRENT_TIMESTAMP,
  status            TINYINT      NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(清榜软删除)',
  updated_at_ms     BIGINT       NOT NULL DEFAULT 0 COMMENT '最近一次写入或状态变更时刻(Unix 毫秒)',
  active_user_id    VARCHAR(64)  AS (IF(status = 0, user_id, NULL)) STORED COMMENT '仅正常行非空,用于每人一行当前成绩的唯一约束',
  PRIMARY KEY (id),
  UNIQUE KEY uk_active_user (active_user_id),
  KEY idx_status_user (status, user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

// upsertDreamSQL 同 upsertSQL,没有地区列。
const upsertDreamSQL = `
INSERT INTO user_dream_best_score
  (user_id, user_name, stage, stage_cultivation, total_cultivation, score_key,
   achieved_at, client_ip, seed, updated_at_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON DUPLICATE KEY UPDATE
  updated_at_ms     = IF(VALUES(score_key) >= score_key, VALUES(updated_at_ms), updated_at_ms),
  user_name         = IF(VALUES(score_key) >= score_key, VALUES(user_name), user_name),
  stage             = IF(VALUES(score_key) >  score_key, VALUES(stage), stage),
  stage_cultivation = IF(VALUES(score_key) >  score_key, VALUES(stage_cultivation), stage_cultivation),
  total_cultivation = IF(VALUES(score_key) >  score_key, VALUES(total_cultivation), total_cultivation),
  achieved_at       = IF(VALUES(score_key) >  score_key, VALUES(achieved_at), achieved_at),
  seed              = IF(VALUES(score_key) >  score_key, VALUES(seed), seed),
  client_ip         = IF(VALUES(score_key) >  score_key, VALUES(client_ip), client_ip),
  score_key         = GREATEST(score_key, VALUES(score_key))`

// boardTable 一类榜单在 MySQL 的备份表:普通榜 user_best_score(带地区),冥榜 user_dream_best_score(无地区)。
type boardTable struct {
	board     repository.Board
	name      string
	upsert    string
	selectAll [2]string // 重建用的首页/后续页 SQL
	regional  bool
}

var boardTables = []boardTable{
	{board: repository.BoardRanked, name: "user_best_score", upsert: upsertSQL,
		selectAll: [2]string{selectBestFirstPageSQL, selectBestNextPageSQL}, regional: true},
	{board: repository.BoardDream, name: "user_dream_best_score", upsert: upsertDreamSQL,
		selectAll: [2]string{selectDreamFirstPageSQL, selectDreamNextPageSQL}},
}

// upsertArgs upsert 语句的参数,列顺序见 upsertSQL / upsertDreamSQL。
func (t boardTable) upsertArgs(ub *repository_impl.UserBest, nowMs int64) []any {
	args := []any{ub.UserId, ub.UserName, ub.Score.Stage, ub.Score.StageCultivation.String(), ub.Score.TotalCultivation.String(),
		repository_impl.ScoreKey(ub.Score), ub.AchievedAt, ub.ClientIP}
	if t.regional {
		args = append(args, ub.Province, ub.City)
	}
	return append(args, ub.Score.Seed, nowMs)
}

const popBatchSize = 128

type Syncer struct {
	db          *sql.DB // nil 表示停用(MYSQL_DSN 未配置)
	dsn         string
	storage     *repository_impl.RankRedisStorage
	interval    time.Duration
	schemaReady bool
	started     bool
	stopCh      chan struct{}
	doneCh      chan struct{}
}

func New(cfg *config.Config, storage *repository_impl.RankRedisStorage) (*Syncer, error) {
	s := &Syncer{
		storage:  storage,
		interval: cfg.RankSyncInterval,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	if cfg.MySQLDSN == "" {
		return s, nil
	}
	db, err := sql.Open("mysql", cfg.MySQLDSN)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(time.Hour)
	s.db = db
	s.dsn = cfg.MySQLDSN
	return s, nil
}

var databaseNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// EnsureDatabase DSN 中指定的库不存在时创建(utf8mb4),用于云托管等只注入连接信息的环境;
// 停用态或 DSN 未指定库名时什么也不做。
func (s *Syncer) EnsureDatabase(ctx context.Context) error {
	if !s.Enabled() {
		return nil
	}
	mc, err := mysql.ParseDSN(s.dsn)
	if err != nil {
		return fmt.Errorf("parse mysql dsn: %w", err)
	}
	name := mc.DBName
	if name == "" {
		return nil
	}
	if !databaseNamePattern.MatchString(name) {
		return fmt.Errorf("database name %q must contain only letters, digits and underscores", name)
	}
	mc.DBName = ""
	server, err := sql.Open("mysql", mc.FormatDSN())
	if err != nil {
		return fmt.Errorf("open mysql server: %w", err)
	}
	defer server.Close()
	if _, err := server.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+name+"` DEFAULT CHARACTER SET utf8mb4"); err != nil {
		return fmt.Errorf("create database %s: %w", name, err)
	}
	return nil
}

func (s *Syncer) Enabled() bool {
	return s.db != nil
}

// DB 共享给其它备份任务(如玩家资料同步)的连接池;停用态为 nil。
func (s *Syncer) DB() *sql.DB {
	return s.db
}

// Close 释放数据库连接池,须在所有同步任务停止后调用。
func (s *Syncer) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Start 启动后台同步循环;停用态只打一条 Warn(research.md R7)。
func (s *Syncer) Start() {
	if !s.Enabled() {
		util.Logger().Warn("MySQL sync disabled: MYSQL_DSN not set; dirty players stay queued in redis")
		return
	}
	s.started = true
	go s.run()
}

func (s *Syncer) run() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.syncRound(context.Background())
		case <-s.stopCh:
			// 优雅停机:退出前最后 flush 一轮
			s.syncRound(context.Background())
			return
		}
	}
}

// Stop 停止同步循环并等待最后一轮 flush 完成。
func (s *Syncer) Stop() {
	if !s.started {
		return
	}
	close(s.stopCh)
	<-s.doneCh
}

func (s *Syncer) ensureSchema(ctx context.Context) error {
	if s.schemaReady {
		return nil
	}
	// 只建不存在的新表;已有表不自动 ALTER(schema_check.go):缺列或索引定义不符时报错,等手工迁移。
	for _, ddl := range []string{createTableDDL, createDreamTableDDL} {
		if _, err := s.db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("ensure schema: %w", err)
		}
	}
	for _, table := range boardTables {
		for _, col := range []string{"seed", "updated_at_ms"} {
			if err := requireColumn(ctx, s.db, table.name, col); err != nil {
				return err
			}
		}
		for _, idx := range []struct {
			name string
			cols []string
		}{
			{"PRIMARY", []string{"id"}},
			{"uk_active_user", []string{"active_user_id"}},
			{"idx_status_user", []string{"status", "user_id"}},
		} {
			if err := requireIndex(ctx, s.db, table.name, idx.name, idx.cols...); err != nil {
				return err
			}
		}
	}
	s.schemaReady = true
	return nil
}

// syncRound 依次消费普通榜与冥榜的脏集并 upsert;失败批次回补脏集,下轮重试(幂等)。
func (s *Syncer) syncRound(ctx context.Context) {
	if err := s.ensureSchema(ctx); err != nil {
		util.Logger().Error("rank sync: schema not ready", zap.Error(err))
		return
	}
	for _, table := range boardTables {
		s.syncTable(ctx, table)
	}
}

// syncTable 一类榜单的一轮同步;出错时本轮放弃该类,不影响另一类。
func (s *Syncer) syncTable(ctx context.Context, table boardTable) {
	log := util.Logger().With(zap.String("table", table.name))
	total := 0
	for {
		// 代数必须在取脏集之前读:清榜开始后的提交会因代数变化而放弃(见 upsertBatch)。
		gen, err := s.storage.ResetGeneration(ctx)
		if err != nil {
			log.Error("rank sync: read reset generation failed", zap.Error(err))
			return
		}
		ids, err := s.storage.PopDirtyIn(ctx, table.board, popBatchSize)
		if err != nil {
			log.Error("rank sync: pop dirty failed", zap.Error(err))
			return
		}
		if len(ids) == 0 {
			break
		}
		if err := s.upsertBatch(ctx, table, ids, gen); err != nil {
			if errors.Is(err, errResetDuringSync) {
				log.Info("rank sync: leaderboard reset during batch, batch re-queued", zap.Int("batch", len(ids)))
			} else {
				log.Error("rank sync: upsert failed, batch re-queued",
					zap.Error(err), zap.Int("batch", len(ids)))
			}
			// 回补是安全的:清榜后这些玩家的 Redis 成绩已不存在,下轮会被跳过;清榜后新上报的则正常同步。
			if markErr := s.storage.MarkDirtyIn(ctx, table.board, ids); markErr != nil {
				log.Error("rank sync: re-queue failed", zap.Error(markErr))
			}
			return
		}
		total += len(ids)
	}
	if total > 0 {
		log.Info("rank sync: completed", zap.Int("players", total))
	}
}

// errResetDuringSync 批次读取期间发生了清榜,放弃提交。
var errResetDuringSync = errors.New("leaderboard reset during sync batch")

// upsertBatch gen 为取这批脏集之前的清榜代数。提交前代数不变才提交:
//   - 代数已变:清榜已开始,这批可能是旧成绩,回滚;
//   - 代数未变:所有写入都发生在清榜开始之前,事务持有这些行的锁,
//     清榜的软删除 UPDATE 会等它提交后再把这些行一并标记为已删除(见 softDeleteBestScores)。
func (s *Syncer) upsertBatch(ctx context.Context, table boardTable, ids []string, gen int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, table.upsert)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, id := range ids {
		ub, ok, err := s.storage.GetUserBestIn(ctx, table.board, id)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if _, err := stmt.ExecContext(ctx, table.upsertArgs(ub, time.Now().UnixMilli())...); err != nil {
			return err
		}
	}
	cur, err := s.storage.ResetGeneration(ctx)
	if err != nil {
		return err
	}
	if cur != gen {
		return errResetDuringSync
	}
	return tx.Commit()
}

// RebuildFromDB 全量读 MySQL 当前最好成绩(status=0)重放进 Redis(repository.RankRebuilder),
// 先 user_best_score(天榜/地榜),再 user_dream_best_score(冥榜);
// 重放走只升不降 Lua,幂等、不标脏、不改昵称。总榜全量恢复;周/月榜尽力恢复,
// 只有个人最好成绩达成于本周/本月的玩家能进当期周/月榜(见 RankRedisStorage.RestoreBest)。
// 启动时(REBUILD_RANK_FROM_DB)与管理员接口 POST /admin/rank/rebuild 共用。
//
// 开始时记下清榜代数,每次写入都核对:重建期间发生清榜就中止(ErrRankResetting),
// 不会把清榜前读出的成绩写回。
var _ repository.RankRebuilder = (*Syncer)(nil)

func (s *Syncer) RebuildFromDB(ctx context.Context) (*entity.RebuildResult, error) {
	result := &entity.RebuildResult{}
	if !s.Enabled() {
		return result, fmt.Errorf("rebuild rank: %w (MYSQL_DSN is not set)", repository.ErrMySQLNotConfigured)
	}
	if err := s.ensureSchema(ctx); err != nil {
		return result, err
	}
	gen, err := s.storage.ResetGeneration(ctx)
	if err != nil {
		return result, err
	}
	now := time.Now()
	for _, table := range boardTables {
		counts := &result.Ranked
		if table.board == repository.BoardDream {
			counts = &result.Dream
		}
		if err := s.rebuildTable(ctx, table, gen, now, counts); err != nil {
			return result, fmt.Errorf("rebuild from %s: %w", table.name, err)
		}
	}
	return result, nil
}

func (s *Syncer) rebuildTable(ctx context.Context, table boardTable, gen int64, now time.Time, counts *entity.RebuildCounts) error {
	return scanByCursor(ctx, s.db, table.selectAll[0], table.selectAll[1], func(rows *sql.Rows) ([]any, error) {
		ub := &repository_impl.UserBest{}
		var last, total string
		dest := []any{&ub.UserId, &ub.UserName, &ub.Score.Stage, &last, &total, &ub.AchievedAt, &ub.ClientIP}
		if table.regional {
			dest = append(dest, &ub.Province, &ub.City)
		}
		if err := rows.Scan(append(dest, &ub.Score.Seed)...); err != nil {
			return nil, err
		}
		var err error
		if ub.Score.StageCultivation, err = vo.ParseCultivation(last); err != nil {
			return nil, fmt.Errorf("user %s stage_cultivation: %w", ub.UserId, err)
		}
		if ub.Score.TotalCultivation, err = vo.ParseCultivation(total); err != nil {
			return nil, fmt.Errorf("user %s total_cultivation: %w", ub.UserId, err)
		}
		week, month, err := s.storage.RestoreBestIn(ctx, table.board, ub, gen, now)
		if err != nil {
			return nil, err
		}
		counts.Players++
		if week {
			counts.Weekly++
		}
		if month {
			counts.Monthly++
		}
		return []any{ub.UserId}, nil
	})
}

// 重建只读当前成绩(status=0,不含被清榜软删除的行),走 idx_status_user,按 user_id 游标分页(scanByCursor)。
const (
	selectBestColumns = `SELECT user_id, user_name, stage, stage_cultivation, total_cultivation, achieved_at,
  client_ip, province, city, seed FROM user_best_score`
	selectBestFirstPageSQL = selectBestColumns + `
WHERE status = 0 ORDER BY user_id LIMIT ?`
	selectBestNextPageSQL = selectBestColumns + `
WHERE status = 0 AND user_id > ? ORDER BY user_id LIMIT ?`

	selectDreamColumns = `SELECT user_id, user_name, stage, stage_cultivation, total_cultivation, achieved_at,
  client_ip, seed FROM user_dream_best_score`
	selectDreamFirstPageSQL = selectDreamColumns + `
WHERE status = 0 ORDER BY user_id LIMIT ?`
	selectDreamNextPageSQL = selectDreamColumns + `
WHERE status = 0 AND user_id > ? ORDER BY user_id LIMIT ?`
)
