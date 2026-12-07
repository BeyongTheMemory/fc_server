package entity

// ResetResult 一次清榜的结果。
type ResetResult struct {
	ResetAtMs        int64 // 清榜时刻(Unix 毫秒),也是本次被软删除行的 updated_at_ms
	RedisKeysDeleted int64 // 删除的 Redis 排行榜 key 数(榜单 + 玩家最好成绩元数据 + 待同步集合)
	MySQLEnabled     bool  // 未配置 MySQL 时只清 Redis
	MySQLSoftDeleted int64 // user_best_score 中被软删除(status 置为 1)的行数
	// MySQLDreamSoftDeleted user_dream_best_score(冥榜)中被软删除的行数
	MySQLDreamSoftDeleted int64
}
