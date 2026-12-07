package sync

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"fc_server/internal/domain/daofriend/entity"
	"fc_server/internal/infrastructure/repository_impl"
	"fc_server/internal/util"

	"go.uber.org/zap"
)

// player_invite_code 每个玩家一个邀请码:user_id 主键、invite_code 唯一(ascii_bin,大小写敏感)。
const createInviteCodeTableDDL = `
CREATE TABLE IF NOT EXISTS player_invite_code (
  user_id       VARCHAR(64) NOT NULL,
  invite_code   VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  created_at_ms BIGINT      NOT NULL,
  PRIMARY KEY (user_id),
  UNIQUE KEY uk_invite_code (invite_code)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`

// dao_friend 每对玩家一行:(user_id_low, user_id_high) 为按字节序排序后的两个 user_id,唯一键保证只有一条。
// 按玩家查道友:WHERE user_id_low = ? 走 uk_pair,WHERE user_id_high = ? 走 idx_high。
const createDaoFriendTableDDL = `
CREATE TABLE IF NOT EXISTS dao_friend (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id_low     VARCHAR(64)     NOT NULL,
  user_id_high    VARCHAR(64)     NOT NULL,
  inviter_user_id VARCHAR(64)     NOT NULL,
  created_at_ms   BIGINT          NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_pair (user_id_low, user_id_high),
  KEY idx_high (user_id_high)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`

// 两张表的数据创建后不再修改:已存在时保留原行,重放幂等。
const (
	insertInviteCodeSQL = `
INSERT INTO player_invite_code (user_id, invite_code, created_at_ms) VALUES (?, ?, ?)
ON DUPLICATE KEY UPDATE user_id = user_id`
	insertDaoFriendSQL = `
INSERT INTO dao_friend (user_id_low, user_id_high, inviter_user_id, created_at_ms) VALUES (?, ?, ?, ?)
ON DUPLICATE KEY UPDATE id = id`
)

// 重建按唯一键游标分页(scanByCursor)。
const (
	selectInviteCodeFirstPageSQL = `SELECT user_id, invite_code, created_at_ms FROM player_invite_code
ORDER BY user_id LIMIT ?`
	selectInviteCodeNextPageSQL = `SELECT user_id, invite_code, created_at_ms FROM player_invite_code
WHERE user_id > ? ORDER BY user_id LIMIT ?`
	selectDaoFriendFirstPageSQL = `SELECT id, user_id_low, user_id_high, inviter_user_id, created_at_ms FROM dao_friend
ORDER BY id LIMIT ?`
	selectDaoFriendNextPageSQL = `SELECT id, user_id_low, user_id_high, inviter_user_id, created_at_ms FROM dao_friend
WHERE id > ? ORDER BY id LIMIT ?`
)

// DaoFriendSyncer 把 Redis 中待持久化的邀请码与道友关系写入 MySQL。
// 与玩家资料同步相同:写入成功后才按值比较删除待持久化标记,失败或崩溃都留待下轮重试;
// 多实例同时写同一条由唯一键去重。
type DaoFriendSyncer struct {
	db          *sql.DB // nil 表示停用
	storage     *repository_impl.DaoFriendRedisStorage
	interval    time.Duration
	schemaReady bool
	started     bool
	stopCh      chan struct{}
	doneCh      chan struct{}
}

func NewDaoFriendSyncer(db *sql.DB, storage *repository_impl.DaoFriendRedisStorage, interval time.Duration) *DaoFriendSyncer {
	return &DaoFriendSyncer{
		db:       db,
		storage:  storage,
		interval: interval,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

func (s *DaoFriendSyncer) Enabled() bool {
	return s.db != nil
}

func (s *DaoFriendSyncer) Start() {
	if !s.Enabled() {
		util.Logger().Warn("dao friend persistence disabled: MYSQL_DSN not set; invite codes and dao friends live only in redis")
		return
	}
	s.started = true
	go s.run()
}

func (s *DaoFriendSyncer) run() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.syncRound(context.Background())
		case <-s.stopCh:
			s.syncRound(context.Background())
			return
		}
	}
}

// Stop 停止同步循环并等待最后一轮 flush 完成。
func (s *DaoFriendSyncer) Stop() {
	if !s.started {
		return
	}
	close(s.stopCh)
	<-s.doneCh
}

func (s *DaoFriendSyncer) ensureSchema(ctx context.Context) error {
	if s.schemaReady {
		return nil
	}
	for _, ddl := range []string{createInviteCodeTableDDL, createDaoFriendTableDDL} {
		if _, err := s.db.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("ensure dao friend schema: %w", err)
		}
	}
	s.schemaReady = true
	return nil
}

func (s *DaoFriendSyncer) syncRound(ctx context.Context) {
	if err := s.ensureSchema(ctx); err != nil {
		util.Logger().Error("dao friend sync: schema not ready", zap.Error(err))
		return
	}
	invites, err := s.flushInvites(ctx)
	if err != nil {
		util.Logger().Error("dao friend sync: invite codes failed, will retry", zap.Error(err))
	}
	relations, err := s.flushRelations(ctx)
	if err != nil {
		util.Logger().Error("dao friend sync: relations failed, will retry", zap.Error(err))
	}
	if invites > 0 || relations > 0 {
		util.Logger().Info("dao friend sync: completed", zap.Int("invite_codes", invites), zap.Int("relations", relations))
	}
}

// flushInvites 遍历一遍待持久化邀请码;任一批失败即返回,未确认的留待下轮。
func (s *DaoFriendSyncer) flushInvites(ctx context.Context) (int, error) {
	total := 0
	var cursor uint64
	for {
		items, malformed, next, err := s.storage.ScanPendingInvites(ctx, cursor)
		if err != nil {
			return total, err
		}
		if len(malformed) > 0 {
			util.Logger().Error("dao friend sync: dropping undecodable pending invite codes", zap.Strings("user_ids", malformed))
			if err := s.storage.DropPendingInvites(ctx, malformed); err != nil {
				return total, err
			}
		}
		if len(items) > 0 {
			if _, err := insertRows(ctx, s.db, "invite code", insertInviteCodeSQL, len(items),
				func(i int) []any { return []any{items[i].UserID, items[i].Code, items[i].CreatedAtMs} },
				func(i int) []zap.Field { return []zap.Field{zap.String("user_id", items[i].UserID)} },
			); err != nil {
				return total, err
			}
			for _, it := range items {
				if err := s.storage.AckPendingInvite(ctx, it.UserID, it.Raw); err != nil {
					return total, err
				}
			}
			total += len(items)
		}
		if next == 0 {
			return total, nil
		}
		cursor = next
	}
}

// flushRelations 遍历一遍待持久化道友关系,约定同 flushInvites。
func (s *DaoFriendSyncer) flushRelations(ctx context.Context) (int, error) {
	total := 0
	var cursor uint64
	for {
		items, malformed, next, err := s.storage.ScanPendingDaoFriends(ctx, cursor)
		if err != nil {
			return total, err
		}
		if len(malformed) > 0 {
			util.Logger().Error("dao friend sync: dropping undecodable pending relations", zap.Strings("pairs", malformed))
			if err := s.storage.DropPendingDaoFriends(ctx, malformed); err != nil {
				return total, err
			}
		}
		if len(items) > 0 {
			if _, err := insertRows(ctx, s.db, "dao friend", insertDaoFriendSQL, len(items),
				func(i int) []any {
					r := items[i]
					return []any{r.UserLow, r.UserHigh, r.InviterID, r.CreatedAtMs}
				},
				func(i int) []zap.Field { return []zap.Field{zap.String("pair", items[i].Field)} },
			); err != nil {
				return total, err
			}
			for _, it := range items {
				if err := s.storage.AckPendingDaoFriend(ctx, it.Field, it.Raw); err != nil {
					return total, err
				}
			}
			total += len(items)
		}
		if next == 0 {
			return total, nil
		}
		cursor = next
	}
}

// RebuildFromDB 把 MySQL 中的邀请码与道友关系恢复进 Redis(不覆盖 Redis 中已有的数据)。
// Redis 丢失后必须在开放登录前执行,否则老玩家登录会拿到新的邀请码,已发出的卡片失效。
func (s *DaoFriendSyncer) RebuildFromDB(ctx context.Context) (invites, relations int, err error) {
	if !s.Enabled() {
		return 0, 0, fmt.Errorf("dao friend rebuild requested but MYSQL_DSN is not set")
	}
	if err := s.ensureSchema(ctx); err != nil {
		return 0, 0, err
	}
	err = scanByCursor(ctx, s.db, selectInviteCodeFirstPageSQL, selectInviteCodeNextPageSQL, func(rows *sql.Rows) ([]any, error) {
		c := &entity.InviteCode{}
		if err := rows.Scan(&c.UserID, &c.Code, &c.CreatedAtMs); err != nil {
			return nil, err
		}
		restored, conflict, err := s.storage.RestoreInvite(ctx, c)
		if err != nil {
			return nil, err
		}
		if restored {
			invites++
		}
		if conflict {
			util.Logger().Error("dao friend rebuild: redis has a different invite code mapping, kept redis",
				zap.String("user_id", c.UserID))
		}
		return []any{c.UserID}, nil
	})
	if err != nil {
		return invites, relations, fmt.Errorf("rebuild from player_invite_code: %w", err)
	}
	err = scanByCursor(ctx, s.db, selectDaoFriendFirstPageSQL, selectDaoFriendNextPageSQL, func(rows *sql.Rows) ([]any, error) {
		var id uint64
		r := &entity.Relation{}
		if err := rows.Scan(&id, &r.UserLow, &r.UserHigh, &r.InviterID, &r.CreatedAtMs); err != nil {
			return nil, err
		}
		restored, err := s.storage.RestoreDaoFriend(ctx, r)
		if err != nil {
			return nil, err
		}
		if restored {
			relations++
		}
		return []any{id}, nil
	})
	if err != nil {
		return invites, relations, fmt.Errorf("rebuild from dao_friend: %w", err)
	}
	return invites, relations, nil
}
