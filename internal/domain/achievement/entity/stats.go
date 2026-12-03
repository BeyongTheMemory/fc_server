package entity

// AlwaysUnlockedAchievementID "初窥天机"(完成第一次修行),客户端定义见
// five_card assets/meta_data/achievement_manager.ts。每个玩家开局即会解锁,
// 达成率按产品要求恒为 100%,不使用实际解锁计数。
const AlwaysUnlockedAchievementID = "first_cultivation"

// Stats 全局成就达成计数的快照,每天计算一次。
type Stats struct {
	Day          string           // 快照所属日期(Asia/Shanghai,YYYY-MM-DD)
	ComputedAtMs int64            // 计算完成时间,Unix 毫秒
	TotalPlayers int64            // 唯一玩家账号数
	Unlocked     map[string]int64 // achievement_id → 解锁过该成就的唯一玩家数;无人解锁的 ID 不出现
}
