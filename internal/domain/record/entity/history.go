package entity

// GameHistorySummary 一局结束的结构化摘要(specs/006):字段均来自客户端,服务端校验后原样保存。
// 不含种子、手牌与玩家身份;修为为规范非负十进制整数字符串(规则同 rank vo.Cultivation)。
type GameHistorySummary struct {
	ClientRunID      string // 客户端对局 ID:1~96 个 ASCII 字母、数字或连字符,同一局所有重试中不变
	FinishedAtMs     int64  // 客户端完成时间,Unix 毫秒,仅用于展示
	Mode             string // ranked / offline / dream
	Outcome          string // stopped(止步) / retired(坐化留宝)
	Stage            int64  // 到达的最高关卡,从 1 开始
	StageName        string // 展示用境界名称
	TotalCultivation string // 整局修为
}

// GameHistoryRecord 玩家账号下保留的一条历史摘要,每账号只保留最近 100 条(specs/006)。
type GameHistoryRecord struct {
	ID          string // 服务端生成的 32 位十六进制 record_id
	UserID      string
	Summary     GameHistorySummary
	CreatedAtMs int64  // 服务端接收时间,Unix 毫秒;负责排序、分页与淘汰
	ClientIP    string // 上报请求的来源 IP,只随持久化保存,不对客户端返回
}

// HistoryCursor 历史分页游标:指向上一页最后一条的 (created_at_ms, record_id),
// 查询返回严格在其之后(更旧)的记录。对客户端编码为不透明字符串(dto 层)。
type HistoryCursor struct {
	CreatedAtMs int64
	RecordID    string
}
