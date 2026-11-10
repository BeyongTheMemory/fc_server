package application

import (
	"context"
	"errors"

	"fc_server/internal/domain/record/entity"
)

// ErrUnavailable 记录无法入队(存储不可用或积压已满)→ 503。
var ErrUnavailable = errors.New("game record storage unavailable")

// ErrHistoryConflict 同一账号同一 client_run_id 已上报过不同的摘要 → 409,原记录不变。
var ErrHistoryConflict = errors.New("client_run_id was already uploaded with a different summary")

type GameRecordApplication interface {
	// Append 为玩家追加一条游戏记录;data 须是已校验的 JSON 对象。
	// 成功只表示已进入待持久化队列,写入 MySQL 是异步的。
	// clientIP 为上报请求的来源 IP,随记录保存。
	Append(ctx context.Context, userID string, data []byte, clientIP string) (*entity.GameRecord, error)
	// AppendHistory 保存一条结构化历史摘要(specs/006);summary 须已通过 DTO 校验。
	// duplicate=true 表示同对局 ID 的相同摘要已存在,返回首次记录;摘要不同返回 ErrHistoryConflict。
	AppendHistory(ctx context.Context, userID string, summary entity.GameHistorySummary, clientIP string) (record *entity.GameHistoryRecord, duplicate bool, err error)
	// ListHistory 查询该账号 cursor 之后(不含)至多 limit 条历史摘要,
	// 顺序 created_at_ms DESC, record_id DESC;hasMore 表示其后仍有记录。
	ListHistory(ctx context.Context, userID string, cursor *entity.HistoryCursor, limit int) (records []*entity.GameHistoryRecord, hasMore bool, err error)
}
