package sync

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"

	"fc_server/internal/domain/rank/entity"
	"fc_server/internal/domain/rank/repository"
	"fc_server/internal/infrastructure/repository_impl"
	"fc_server/internal/util"

	"go.uber.org/zap"
)

const (
	// resetLockTTL 清榜锁的过期时间:进程在清榜中途退出时,最多这么久之后成绩上报自动恢复。
	resetLockTTL = 5 * time.Minute
	// resetTimeout 一次清榜的总时限,必须小于 resetLockTTL,保证锁不会在清榜途中过期。
	resetTimeout = 4 * time.Minute
	// resetLockWaitSeconds 软删除时等待行锁(进行中的同步事务)的最长秒数。
	resetLockWaitSeconds = 60
)

// RankResetter 管理员清榜(repository.RankResetter):
//
//  1. 获取 Redis 清榜锁并把清榜代数加 1。持锁期间成绩上报不写入(等待后返回 503),
//     MySQL 同步读不到成绩、已读出的旧批次放弃提交(见 Syncer.upsertBatch);
//  2. 删除 Redis 中全部 lb: key(天榜、地榜的总/月/周榜,玩家最好成绩元数据,待同步集合);
//  3. MySQL 已配置时软删除 user_best_score 与 user_dream_best_score(冥榜)的当前成绩:status 置为 1(已删除),
//     updated_at_ms 记清榜时刻,行保留在表里;
//  4. 释放锁。
//
// 任一步失败都返回错误并释放锁;再次调用会从头执行,已经清掉的部分不受影响。
type RankResetter struct {
	syncer  *Syncer
	storage *repository_impl.RankRedisStorage
	now     func() time.Time
}

var _ repository.RankResetter = (*RankResetter)(nil)

func NewRankResetter(syncer *Syncer, storage *repository_impl.RankRedisStorage) *RankResetter {
	return &RankResetter{syncer: syncer, storage: storage, now: time.Now}
}

func (r *RankResetter) ResetAll(ctx context.Context) (*entity.ResetResult, error) {
	// 调用方断开连接也要完整执行完,避免停在半途。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), resetTimeout)
	defer cancel()

	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	ok, err := r.storage.AcquireResetLock(ctx, token, resetLockTTL)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, repository.ErrResetRunning
	}
	defer func() {
		if err := r.storage.ReleaseResetLock(context.WithoutCancel(ctx), token); err != nil {
			util.Logger().Error("rank reset: release lock failed; uploads resume when it expires",
				zap.Error(err), zap.Duration("lock_ttl", resetLockTTL))
		}
	}()

	result := &entity.ResetResult{ResetAtMs: r.now().UnixMilli(), MySQLEnabled: r.syncer.Enabled()}
	// 先确认 MySQL 表结构已迁移,避免清完 Redis 才发现 MySQL 软删除做不了。
	if result.MySQLEnabled {
		if err := r.syncer.ensureSchema(ctx); err != nil {
			return nil, err
		}
	}
	if result.RedisKeysDeleted, err = r.storage.DeleteAllBoards(ctx); err != nil {
		return nil, err
	}
	if result.MySQLEnabled {
		if result.MySQLSoftDeleted, result.MySQLDreamSoftDeleted, err = r.syncer.softDeleteBestScores(ctx, result.ResetAtMs); err != nil {
			return nil, fmt.Errorf("redis cleared (%d keys) but mysql soft delete failed: %w", result.RedisKeysDeleted, err)
		}
	}
	return result, nil
}

// softDeleteSQL 把全部当前成绩标记为已删除;行不删除。
const (
	softDeleteSQL      = `UPDATE user_best_score SET status = 1, updated_at_ms = ? WHERE status = 0`
	softDeleteDreamSQL = `UPDATE user_dream_best_score SET status = 1, updated_at_ms = ? WHERE status = 0`
)

// softDeleteBestScores 在同一个事务里软删除 user_best_score 与 user_dream_best_score 的全部当前成绩,返回各自行数。
//
// 显式使用 REPEATABLE READ:UPDATE 的加锁扫描会等待进行中的同步事务(包括它新插入、尚未提交的行)
// 提交后再标记。通过了代数校验的同步事务,写入都发生在清榜加锁之前,因此一定先提交、随后被这里标记;
// 没通过校验的会回滚。两种情况都不会留下清榜前的成绩。
func (s *Syncer) softDeleteBestScores(ctx context.Context, deletedAtMs int64) (ranked, dream int64, err error) {
	if err := s.ensureSchema(ctx); err != nil {
		return 0, 0, err
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION innodb_lock_wait_timeout = %d", resetLockWaitSeconds)); err != nil {
		return 0, 0, fmt.Errorf("set lock wait timeout: %w", err)
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	exec := func(query, table string) (int64, error) {
		res, err := tx.ExecContext(ctx, query, deletedAtMs)
		if err != nil {
			return 0, fmt.Errorf("soft delete %s: %w", table, err)
		}
		return res.RowsAffected()
	}
	if ranked, err = exec(softDeleteSQL, "user_best_score"); err != nil {
		return 0, 0, err
	}
	if dream, err = exec(softDeleteDreamSQL, "user_dream_best_score"); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return ranked, dream, nil
}

func randomToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate reset token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

var cnZone = loadCNZone()

func loadCNZone() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}
