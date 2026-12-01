package application

import (
	"context"
	"errors"

	"fc_server/internal/domain/achievement/entity"
)

// ErrUnavailable 成就无法保存(存储不可用或积压已满)→ 503。
var ErrUnavailable = errors.New("achievement storage unavailable")

type AchievementApplication interface {
	// Unlock 为玩家解锁成就;unlockedAtMs 为 0 时使用服务端时间,detail 为已校验的 JSON 对象或 nil。
	// 返回生效的成就记录(重复解锁时为首次那条)与本次是否为首次解锁。
	// clientIP 为上报请求的来源 IP,随首次解锁记录保存。
	Unlock(ctx context.Context, userID, achievementID string, unlockedAtMs int64, detail []byte, clientIP string) (*entity.Achievement, bool, error)

	// Stats 返回请求的每个成就 ID 的全局解锁人数与达成率(来自每日快照),顺序与 ids 一致。
	// ids 须已校验(非空、不重复、格式合法)。从不等待统计、不返回错误:第一份快照尚未算好
	// 或 Redis 读取失败(只记日志)时返回 TotalPlayers 0、空 Items。
	Stats(ctx context.Context, ids []string) (*StatsResult, error)
}

// StatsResult 达成率查询结果。
type StatsResult struct {
	TotalPlayers int64
	Items        []StatItem
}

type StatItem struct {
	AchievementID   string
	UnlockedPlayers int64
	UnlockRatePct   float64 // 0~100,保留一位小数
}
