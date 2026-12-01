package repository

import (
	"context"
	"errors"
	"time"

	"fc_server/internal/domain/achievement/entity"
)

// ErrQueueFull 待持久化的成就积压已达上限(通常是 MySQL 长时间不可用或未配置)。
var ErrQueueFull = errors.New("achievement queue full")

type AchievementRepository interface {
	// Unlock 原子地:该玩家尚未解锁此成就时保存并加入持久化队列,返回 (a, true);
	// 已解锁时不做任何修改,返回 (首次解锁的记录, false)。
	Unlock(ctx context.Context, a *entity.Achievement) (*entity.Achievement, bool, error)
}

// StatsRepository 全局达成率快照的存取与重新计算。
type StatsRepository interface {
	// LoadStats 读取已保存的快照;从未计算过(或已过期)时返回 (nil, nil)。
	LoadStats(ctx context.Context) (*entity.Stats, error)
	// SaveStats 保存快照,覆盖旧快照。
	SaveStats(ctx context.Context, s *entity.Stats) error
	// CountStats 全量统计玩家总数与各成就解锁人数(开销较大,每天调用一次);不填 Day/ComputedAtMs。
	CountStats(ctx context.Context) (*entity.Stats, error)
	// AcquireStatsLock 多实例间互斥的计算锁;token 用于 ReleaseStatsLock。
	AcquireStatsLock(ctx context.Context, token string, ttl time.Duration) (bool, error)
	ReleaseStatsLock(ctx context.Context, token string) error
}
