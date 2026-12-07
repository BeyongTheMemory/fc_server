package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// 表结构变更只由运维手工执行(deploy/migrations/),服务启动和运行时都不 ALTER 已有表。
// 代码只在新库里 CREATE TABLE IF NOT EXISTS;已有表与代码期望不一致时,同步/重建返回 errSchemaOutdated
// 并在日志里写明缺什么、该执行哪个脚本,Redis 侧照常服务,待同步数据留在 Redis 里等结构就绪后再写。
var errSchemaOutdated = errors.New("mysql schema is outdated")

const schemaMigrationHint = "apply deploy/migrations/20261206_soft_delete.sql (user_best_score) or 20261207_dream_board.sql (user_dream_best_score)"

// requireColumn 确认已有表有某列。
func requireColumn(ctx context.Context, db *sql.DB, table, column string) error {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`, table, column).Scan(&n); err != nil {
		return fmt.Errorf("check %s.%s: %w", table, column, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s has no column %s; %s", errSchemaOutdated, table, column, schemaMigrationHint)
	}
	return nil
}

// requireIndex 确认已有表某索引(主键为 PRIMARY)的列与顺序与代码期望一致。
func requireIndex(ctx context.Context, db *sql.DB, table, index string, columns ...string) error {
	var got sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX)
FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ?`, table, index).Scan(&got); err != nil {
		return fmt.Errorf("check %s index %s: %w", table, index, err)
	}
	if want := strings.Join(columns, ","); got.String != want {
		return fmt.Errorf("%w: %s index %s is (%s), want (%s); %s", errSchemaOutdated, table, index, got.String, want, schemaMigrationHint)
	}
	return nil
}
