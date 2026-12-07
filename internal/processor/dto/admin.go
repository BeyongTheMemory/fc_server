package dto

import "fc_server/internal/domain/rank/entity"

// ResetRankResponse POST /admin/rank/reset 的结果。
type ResetRankResponse struct {
	ResetAtMs        int64 `json:"reset_at_ms"`        // 清榜时刻(Unix 毫秒),也是被软删除行的 updated_at_ms
	RedisKeysDeleted int64 `json:"redis_keys_deleted"` // 删除的 Redis 排行榜 key 数
	MySQLEnabled     bool  `json:"mysql_enabled"`      // false 表示未配置 MySQL,只清了 Redis
	MySQLSoftDeleted int64 `json:"mysql_soft_deleted"` // user_best_score 被软删除的行数
	// user_dream_best_score(冥榜)被软删除的行数
	MySQLDreamSoftDeleted int64 `json:"mysql_dream_soft_deleted"`
}

func NewResetRankResponse(r *entity.ResetResult) *ResetRankResponse {
	return &ResetRankResponse{
		ResetAtMs:        r.ResetAtMs,
		RedisKeysDeleted: r.RedisKeysDeleted,
		MySQLEnabled:     r.MySQLEnabled,
		MySQLSoftDeleted: r.MySQLSoftDeleted,

		MySQLDreamSoftDeleted: r.MySQLDreamSoftDeleted,
	}
}

// RebuildRankResponse POST /admin/rank/rebuild 的结果。
type RebuildRankResponse struct {
	PlayersRestored int64 `json:"players_restored"` // 恢复进总榜(含天榜、地榜)的玩家数
	WeeklyRestored  int64 `json:"weekly_restored"`  // 其中恢复进本周周榜的玩家数(个人最好成绩达成于本周)
	MonthlyRestored int64 `json:"monthly_restored"` // 其中恢复进本月月榜的玩家数(个人最好成绩达成于本月)

	// 冥榜(user_dream_best_score),含义同上
	DreamPlayersRestored int64 `json:"dream_players_restored"`
	DreamWeeklyRestored  int64 `json:"dream_weekly_restored"`
	DreamMonthlyRestored int64 `json:"dream_monthly_restored"`
}

func NewRebuildRankResponse(r *entity.RebuildResult) *RebuildRankResponse {
	return &RebuildRankResponse{
		PlayersRestored: r.Ranked.Players, WeeklyRestored: r.Ranked.Weekly, MonthlyRestored: r.Ranked.Monthly,
		DreamPlayersRestored: r.Dream.Players, DreamWeeklyRestored: r.Dream.Weekly, DreamMonthlyRestored: r.Dream.Monthly,
	}
}
