package repository_impl

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"fc_server/internal/domain/daofriend/entity"
	"fc_server/internal/domain/daofriend/repository"

	"github.com/redis/go-redis/v9"
)

// Redis key 方案(道友关系,specs/009):
//
//	邀请码:       invite:user:{user_id}  STRING → 邀请码;invite:code:{邀请码} STRING → user_id,均无 TTL
//	待持久化邀请码: invite:pending        HASH user_id → JSON{code, created_at_ms}
//	道友关系:     dao_friends:{user_id}  HASH 道友 user_id → 结缘时间(Unix 毫秒),双向各存一份
//	待持久化关系: dao_friend:pending     HASH "{user_low}|{user_high}" → JSON{inviter_id, created_at_ms}
//
// 邀请码与关系创建后不再修改;后台任务把 pending 写入 MySQL 后按值比较删除(见 ackDirtyScript)。
const (
	keyPrefixInviteUser   = "invite:user:"
	keyPrefixInviteCode   = "invite:code:"
	keyInvitePending      = "invite:pending"
	keyPrefixDaoFriends   = "dao_friends:"
	keyDaoFriendPending   = "dao_friend:pending"
	daoFriendPairSep      = "|"
	daoFriendPendingBatch = 128
)

func inviteUserKey(userID string) string { return keyPrefixInviteUser + userID }
func inviteCodeKey(code string) string   { return keyPrefixInviteCode + code }
func daoFriendsKey(userID string) string { return keyPrefixDaoFriends + userID }

// luaGetOrCreateInvite 玩家已有码则返回它;否则以候选码创建(码已被占用返回空串)。
// KEYS: invite:user:{uid}, invite:code:{code}, invite:pending;ARGV: uid, code, pending JSON
const luaGetOrCreateInvite = `
local cur = redis.call('GET', KEYS[1])
if cur then
  return cur
end
if not redis.call('SET', KEYS[2], ARGV[1], 'NX') then
  return ''
end
redis.call('SET', KEYS[1], ARGV[2])
redis.call('HSET', KEYS[3], ARGV[1], ARGV[3])
return ARGV[2]
`

// luaBindDaoFriend 关系不存在时双向写入并标记待持久化;返回 1 新建、0 已存在。
// KEYS: dao_friends:{low}, dao_friends:{high}, dao_friend:pending
// ARGV: low, high, created_at_ms, pending field, pending JSON
const luaBindDaoFriend = `
if redis.call('HEXISTS', KEYS[1], ARGV[2]) == 1 or redis.call('HEXISTS', KEYS[2], ARGV[1]) == 1 then
  return 0
end
redis.call('HSET', KEYS[1], ARGV[2], ARGV[3])
redis.call('HSET', KEYS[2], ARGV[1], ARGV[3])
redis.call('HSET', KEYS[3], ARGV[4], ARGV[5])
return 1
`

// luaRestoreInvite 从备份恢复邀请码,不标记待持久化。返回 1 写入;0 Redis 已有同一映射;
// -1 冲突(玩家已有别的码,或码已属于别的玩家),不覆盖。
const luaRestoreInvite = `
local cur, owner = redis.call('GET', KEYS[1]), redis.call('GET', KEYS[2])
if cur == ARGV[2] and owner == ARGV[1] then
  return 0
end
if cur or owner then
  return -1
end
redis.call('SET', KEYS[1], ARGV[2])
redis.call('SET', KEYS[2], ARGV[1])
return 1
`

// luaRestoreDaoFriend 从备份恢复关系:已存在的方向不覆盖,不标记待持久化;返回写入的方向数。
const luaRestoreDaoFriend = `
return redis.call('HSETNX', KEYS[1], ARGV[2], ARGV[3]) + redis.call('HSETNX', KEYS[2], ARGV[1], ARGV[3])
`

var (
	getOrCreateInviteScript = redis.NewScript(luaGetOrCreateInvite)
	bindDaoFriendScript     = redis.NewScript(luaBindDaoFriend)
	restoreInviteScript     = redis.NewScript(luaRestoreInvite)
	restoreDaoFriendScript  = redis.NewScript(luaRestoreDaoFriend)
)

type pendingInvite struct {
	Code        string `json:"code"`
	CreatedAtMs int64  `json:"created_at_ms"`
}

type pendingDaoFriend struct {
	InviterID   string `json:"inviter_id"`
	CreatedAtMs int64  `json:"created_at_ms"`
}

// DaoFriendRedisStorage 邀请码与道友关系的在线存储,同时为 MySQL 持久化提供待写入集合。
type DaoFriendRedisStorage struct {
	client *redis.Client
}

var (
	_ repository.InviteCodeRepository = (*DaoFriendRedisStorage)(nil)
	_ repository.RelationRepository   = (*DaoFriendRedisStorage)(nil)
)

func NewDaoFriendRedisStorage(client *redis.Client) *DaoFriendRedisStorage {
	return &DaoFriendRedisStorage{client: client}
}

func (s *DaoFriendRedisStorage) GetOrCreate(ctx context.Context, c *entity.InviteCode) (string, error) {
	pending, err := json.Marshal(pendingInvite{Code: c.Code, CreatedAtMs: c.CreatedAtMs})
	if err != nil {
		return "", fmt.Errorf("encode invite code: %w", err)
	}
	code, err := getOrCreateInviteScript.Run(ctx, s.client,
		[]string{inviteUserKey(c.UserID), inviteCodeKey(c.Code), keyInvitePending},
		c.UserID, c.Code, pending).Text()
	if err != nil {
		return "", fmt.Errorf("get or create invite code: %w", err)
	}
	if code == "" {
		return "", repository.ErrInviteCodeTaken
	}
	return code, nil
}

func (s *DaoFriendRedisStorage) Owner(ctx context.Context, code string) (string, error) {
	userID, err := s.client.Get(ctx, inviteCodeKey(code)).Result()
	if err == redis.Nil {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve invite code: %w", err)
	}
	return userID, nil
}

func (s *DaoFriendRedisStorage) Bind(ctx context.Context, r *entity.Relation) (bool, error) {
	pending, err := json.Marshal(pendingDaoFriend{InviterID: r.InviterID, CreatedAtMs: r.CreatedAtMs})
	if err != nil {
		return false, fmt.Errorf("encode dao friend: %w", err)
	}
	n, err := bindDaoFriendScript.Run(ctx, s.client,
		[]string{daoFriendsKey(r.UserLow), daoFriendsKey(r.UserHigh), keyDaoFriendPending},
		r.UserLow, r.UserHigh, r.CreatedAtMs, r.UserLow+daoFriendPairSep+r.UserHigh, pending).Int()
	if err != nil {
		return false, fmt.Errorf("bind dao friend: %w", err)
	}
	return n == 1, nil
}

// Friends 玩家的全部道友 user_id → 结缘时间(Unix 毫秒)。
func (s *DaoFriendRedisStorage) Friends(ctx context.Context, userID string) (map[string]int64, error) {
	m, err := s.client.HGetAll(ctx, daoFriendsKey(userID)).Result()
	if err != nil {
		return nil, fmt.Errorf("list dao friends: %w", err)
	}
	out := make(map[string]int64, len(m))
	for id, v := range m {
		out[id], _ = strconv.ParseInt(v, 10, 64)
	}
	return out, nil
}

// PendingInvite 一条待写入 MySQL 的邀请码;Raw 为 Redis 中的原值,确认时按值比较删除。
type PendingInvite struct {
	entity.InviteCode
	Raw string
}

// PendingDaoFriend 一条待写入 MySQL 的道友关系;Field/Raw 用于确认时按值比较删除。
type PendingDaoFriend struct {
	entity.Relation
	Field string
	Raw   string
}

// ScanPendingInvites 遍历待持久化邀请码(不移除);next 为 0 表示遍历结束。
// 无法解析的条目放入 malformed(field 列表),由调用方记录日志后确认删除。
func (s *DaoFriendRedisStorage) ScanPendingInvites(ctx context.Context, cursor uint64) (
	items []PendingInvite, malformed []string, next uint64, err error) {
	kvs, next, err := s.client.HScan(ctx, keyInvitePending, cursor, "", daoFriendPendingBatch).Result()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("scan pending invites: %w", err)
	}
	for i := 0; i+1 < len(kvs); i += 2 {
		var p pendingInvite
		if json.Unmarshal([]byte(kvs[i+1]), &p) != nil || !entity.ValidInviteCode(p.Code) {
			malformed = append(malformed, kvs[i])
			continue
		}
		items = append(items, PendingInvite{
			InviteCode: entity.InviteCode{UserID: kvs[i], Code: p.Code, CreatedAtMs: p.CreatedAtMs},
			Raw:        kvs[i+1],
		})
	}
	return items, malformed, next, nil
}

// ScanPendingDaoFriends 遍历待持久化道友关系(不移除),约定同 ScanPendingInvites。
func (s *DaoFriendRedisStorage) ScanPendingDaoFriends(ctx context.Context, cursor uint64) (
	items []PendingDaoFriend, malformed []string, next uint64, err error) {
	kvs, next, err := s.client.HScan(ctx, keyDaoFriendPending, cursor, "", daoFriendPendingBatch).Result()
	if err != nil {
		return nil, nil, 0, fmt.Errorf("scan pending dao friends: %w", err)
	}
	for i := 0; i+1 < len(kvs); i += 2 {
		field, raw := kvs[i], kvs[i+1]
		var p pendingDaoFriend
		low, high, ok := splitPair(field)
		if !ok || json.Unmarshal([]byte(raw), &p) != nil || (p.InviterID != low && p.InviterID != high) {
			malformed = append(malformed, field)
			continue
		}
		items = append(items, PendingDaoFriend{
			Relation: entity.Relation{UserLow: low, UserHigh: high, InviterID: p.InviterID, CreatedAtMs: p.CreatedAtMs},
			Field:    field,
			Raw:      raw,
		})
	}
	return items, malformed, next, nil
}

func splitPair(field string) (string, string, bool) {
	low, high, ok := strings.Cut(field, daoFriendPairSep)
	return low, high, ok && low != "" && low < high
}

// AckPendingInvite 已写入 MySQL 后删除待持久化标记(值未变时才删除)。
func (s *DaoFriendRedisStorage) AckPendingInvite(ctx context.Context, userID, raw string) error {
	if err := ackDirtyScript.Run(ctx, s.client, []string{keyInvitePending}, userID, raw).Err(); err != nil {
		return fmt.Errorf("ack pending invite: %w", err)
	}
	return nil
}

// AckPendingDaoFriend 已写入 MySQL 后删除待持久化标记(值未变时才删除)。
func (s *DaoFriendRedisStorage) AckPendingDaoFriend(ctx context.Context, field, raw string) error {
	if err := ackDirtyScript.Run(ctx, s.client, []string{keyDaoFriendPending}, field, raw).Err(); err != nil {
		return fmt.Errorf("ack pending dao friend: %w", err)
	}
	return nil
}

// DropPendingInvites 删除无法解析的待持久化邀请码条目。
func (s *DaoFriendRedisStorage) DropPendingInvites(ctx context.Context, fields []string) error {
	if len(fields) == 0 {
		return nil
	}
	if err := s.client.HDel(ctx, keyInvitePending, fields...).Err(); err != nil {
		return fmt.Errorf("drop pending invites: %w", err)
	}
	return nil
}

// DropPendingDaoFriends 删除无法解析的待持久化关系条目。
func (s *DaoFriendRedisStorage) DropPendingDaoFriends(ctx context.Context, fields []string) error {
	if len(fields) == 0 {
		return nil
	}
	if err := s.client.HDel(ctx, keyDaoFriendPending, fields...).Err(); err != nil {
		return fmt.Errorf("drop pending dao friends: %w", err)
	}
	return nil
}

// RestoreInvite 用备份恢复邀请码(不标记待持久化)。restored 表示写入;conflict 表示 Redis 中
// 玩家已有别的码或该码已属于别的玩家,此时不覆盖。Redis 已有同一映射时两者都为 false。
func (s *DaoFriendRedisStorage) RestoreInvite(ctx context.Context, c *entity.InviteCode) (restored, conflict bool, err error) {
	n, err := restoreInviteScript.Run(ctx, s.client,
		[]string{inviteUserKey(c.UserID), inviteCodeKey(c.Code)}, c.UserID, c.Code).Int()
	if err != nil {
		return false, false, fmt.Errorf("restore invite code: %w", err)
	}
	return n == 1, n == -1, nil
}

// RestoreDaoFriend 用备份恢复一对关系(不标记待持久化,不覆盖已有方向),返回是否写入。
func (s *DaoFriendRedisStorage) RestoreDaoFriend(ctx context.Context, r *entity.Relation) (bool, error) {
	n, err := restoreDaoFriendScript.Run(ctx, s.client,
		[]string{daoFriendsKey(r.UserLow), daoFriendsKey(r.UserHigh)}, r.UserLow, r.UserHigh, r.CreatedAtMs).Int()
	if err != nil {
		return false, fmt.Errorf("restore dao friend: %w", err)
	}
	return n > 0, nil
}
