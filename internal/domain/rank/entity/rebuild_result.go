package entity

// RebuildResult 从 MySQL 重建排行榜的结果。
type RebuildResult struct {
	Players int64 // 恢复进总榜(含天榜、地榜)的玩家数
	Weekly  int64 // 其中同时恢复进本周周榜的玩家数(个人最好成绩达成于本周)
	Monthly int64 // 其中同时恢复进本月月榜的玩家数(个人最好成绩达成于本月)
}
