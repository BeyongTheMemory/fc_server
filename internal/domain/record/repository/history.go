package repository

import (
	"context"
	"errors"

	"fc_server/internal/domain/record/entity"
)

// ErrHistoryConflict 同账号同 client_run_id 已保存了不同的摘要(→ 409,原记录不变)。
var ErrHistoryConflict = errors.New("a different summary already exists for this client_run_id")

// GameHistoryStore 结构化历史摘要的在线存储(specs/006):
// Redis 保存每账号最近 100 条供查询,并复用游戏记录队列异步写入 MySQL。
type GameHistoryStore interface {
	// Save 原子保存一条摘要:同账号同 client_run_id 的相同摘要幂等返回已有记录(duplicate=true,
	// 且不重复入队);摘要不同返回 ErrHistoryConflict;持久化队列积压已满返回 ErrQueueFull。
	// 成功写入后把该账号的在线历史裁剪到保留上限,被淘汰的记录不再可查、其对局 ID 不再去重。
	Save(ctx context.Context, record *entity.GameHistoryRecord) (saved *entity.GameHistoryRecord, duplicate bool, err error)
	// List 返回 cursor 之后(不含)至多 limit 条记录,顺序 created_at_ms DESC, record_id DESC;
	// cursor 为 nil 时从最新开始。hasMore 表示其后仍有记录。
	List(ctx context.Context, userID string, cursor *entity.HistoryCursor, limit int) (records []*entity.GameHistoryRecord, hasMore bool, err error)
}
