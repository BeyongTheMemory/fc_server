package entity

// RebuildResult 从 MySQL 重建排行榜的结果。
type RebuildResult struct {
	Ranked RebuildCounts // user_best_score → 天榜、地榜
	Dream  RebuildCounts // user_dream_best_score → 冥榜
}

// RebuildCounts 一类榜单的恢复数量。
type RebuildCounts struct {
	Players int64 // 恢复进总榜的玩家数
	Weekly  int64 // 其中同时恢复进本周周榜的玩家数(个人最好成绩达成于本周)
	Monthly int64 // 其中同时恢复进本月月榜的玩家数(个人最好成绩达成于本月)
}
