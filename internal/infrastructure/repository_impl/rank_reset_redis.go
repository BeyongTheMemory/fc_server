package repository_impl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// 管理员清榜(repository.RankResetter)在 Redis 侧的协调 key。刻意不放在 lb: 前缀下,清榜时不会被删掉。
//
//	admin:rank_reset:lock  清榜锁(值为本次清榜的随机 token,带过期时间)。存在期间成绩上报脚本拒绝写入,
//	                       GetUserBest 不返回成绩,MySQL 同步因此不会把旧成绩写回。
//	admin:rank_reset:gen   清榜代数,每次清榜加 1。MySQL 同步在提交前核对代数,
//	                       防止清榜前读出的旧成绩在 MySQL 软删除之后才提交;
//	                       管理员重建(RestoreBest)也核对代数,防止清榜前读出的成绩在清榜后写回 Redis。
const (
	keyResetLock = "admin:rank_reset:lock"
	keyResetGen  = "admin:rank_reset:gen"

	resettingReply = "RANK_RESETTING"
	resetScanCount = 1000
)

// isResettingReply 脚本的 error_reply;不同 Redis 版本可能加上 "ERR " 前缀。
func isResettingReply(err error) bool {
	var re redis.Error
	return errors.As(err, &re) && strings.Contains(re.Error(), resettingReply)
}

// 加锁与代数加 1 放在同一个脚本里:任何读到新代数的同步都一定能看到锁。
var acquireResetLockScript = redis.NewScript(`
if redis.call('SET', KEYS[1], ARGV[1], 'NX', 'PX', ARGV[2]) then
  redis.call('INCR', KEYS[2])
  return 1
end
return 0
`)

var releaseResetLockScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

// AcquireResetLock 获取清榜锁并把清榜代数加 1;已有清榜在进行时返回 false。
func (r *RankRedisStorage) AcquireResetLock(ctx context.Context, token string, ttl time.Duration) (bool, error) {
	n, err := acquireResetLockScript.Run(ctx, r.client, []string{keyResetLock, keyResetGen}, token, ttl.Milliseconds()).Int()
	if err != nil {
		return false, fmt.Errorf("acquire rank reset lock: %w", err)
	}
	return n == 1, nil
}

// ReleaseResetLock 释放自己持有的清榜锁(token 不符时什么也不做)。
func (r *RankRedisStorage) ReleaseResetLock(ctx context.Context, token string) error {
	if err := releaseResetLockScript.Run(ctx, r.client, []string{keyResetLock}, token).Err(); err != nil {
		return fmt.Errorf("release rank reset lock: %w", err)
	}
	return nil
}

// ResetGeneration 当前清榜代数,从未清过榜时为 0。
func (r *RankRedisStorage) ResetGeneration(ctx context.Context) (int64, error) {
	n, err := r.client.Get(ctx, keyResetGen).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get rank reset generation: %w", err)
	}
	return n, nil
}

// DeleteAllBoards 用 SCAN + UNLINK 删除全部 lb: 前缀的 key(各窗口各层级榜单、玩家最好成绩元数据、
// 待同步集合),返回删除数。应在持有清榜锁时调用。
func (r *RankRedisStorage) DeleteAllBoards(ctx context.Context) (int64, error) {
	var deleted int64
	var cursor uint64
	for {
		keys, next, err := r.client.Scan(ctx, cursor, baseAll+"*", resetScanCount).Result()
		if err != nil {
			return deleted, fmt.Errorf("scan rank keys: %w", err)
		}
		if len(keys) > 0 {
			n, err := r.client.Unlink(ctx, keys...).Result()
			if err != nil {
				return deleted, fmt.Errorf("unlink rank keys: %w", err)
			}
			deleted += n
		}
		if next == 0 {
			return deleted, nil
		}
		cursor = next
	}
}
