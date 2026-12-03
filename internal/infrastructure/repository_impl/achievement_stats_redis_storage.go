package repository_impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"fc_server/internal/domain/achievement/entity"
	"fc_server/internal/domain/achievement/repository"
	personentity "fc_server/internal/domain/person/entity"

	"github.com/redis/go-redis/v9"
)

// Redis key 方案(成就达成率):
//
//	每日快照: achievement:stats:snapshot  STRING(JSON),TTL = statsSnapshotTTL
//	计算锁:   achievement:stats:lock      多实例间只让一个实例做全量统计
//
// 快照由全量扫描 player:{user_id} 与 achievements:{user_id} 得到,每天计算一次;
// 统计接口只读快照,不在请求路径上扫描。
const (
	keyAchievementStatsSnapshot = "achievement:stats:snapshot"
	keyAchievementStatsLock     = "achievement:stats:lock"

	// statsSnapshotTTL 快照长期没人查询时自动清理;下次查询会重新计算。
	statsSnapshotTTL = 7 * 24 * time.Hour
	// statsScanCount 每次 SCAN 的建议数量,也是一次 pipeline 中 HKEYS 的上限。
	statsScanCount = 1000
)

var _ repository.StatsRepository = (*AchievementRedisStorage)(nil)

type storedStats struct {
	Day          string           `json:"day"`
	ComputedAtMs int64            `json:"computed_at_ms"`
	TotalPlayers int64            `json:"total_players"`
	Unlocked     map[string]int64 `json:"unlocked"`
}

func (s *AchievementRedisStorage) LoadStats(ctx context.Context) (*entity.Stats, error) {
	raw, err := s.client.Get(ctx, keyAchievementStatsSnapshot).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load achievement stats: %w", err)
	}
	var st storedStats
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, nil // 损坏的快照视为不存在,会被重新计算覆盖
	}
	return &entity.Stats{Day: st.Day, ComputedAtMs: st.ComputedAtMs, TotalPlayers: st.TotalPlayers, Unlocked: st.Unlocked}, nil
}

func (s *AchievementRedisStorage) SaveStats(ctx context.Context, st *entity.Stats) error {
	raw, err := json.Marshal(storedStats{Day: st.Day, ComputedAtMs: st.ComputedAtMs, TotalPlayers: st.TotalPlayers, Unlocked: st.Unlocked})
	if err != nil {
		return fmt.Errorf("encode achievement stats: %w", err)
	}
	if err := s.client.Set(ctx, keyAchievementStatsSnapshot, raw, statsSnapshotTTL).Err(); err != nil {
		return fmt.Errorf("save achievement stats: %w", err)
	}
	return nil
}

// CountStats 扫描全部玩家资料与成就哈希。SCAN 可能重复返回同一个 key,按 key 去重,
// 保证按唯一账号计数。
func (s *AchievementRedisStorage) CountStats(ctx context.Context) (*entity.Stats, error) {
	players := make(map[string]struct{})
	if err := s.scanKeys(ctx, keyPrefixPlayer+personentity.PlayerIDPrefix+"*", func(keys []string) error {
		for _, k := range keys {
			players[k] = struct{}{}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("count players: %w", err)
	}

	seen := make(map[string]struct{})
	unlocked := make(map[string]int64)
	if err := s.scanKeys(ctx, keyPrefixAchievements+"*", func(keys []string) error {
		fresh := keys[:0:0]
		for _, k := range keys {
			if _, ok := seen[k]; !ok {
				seen[k] = struct{}{}
				fresh = append(fresh, k)
			}
		}
		if len(fresh) == 0 {
			return nil
		}
		pipe := s.client.Pipeline()
		cmds := make([]*redis.StringSliceCmd, len(fresh))
		for i, k := range fresh {
			cmds[i] = pipe.HKeys(ctx, k)
		}
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return err
		}
		for _, cmd := range cmds {
			for _, id := range cmd.Val() {
				unlocked[id]++
			}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("count achievements: %w", err)
	}
	return &entity.Stats{TotalPlayers: int64(len(players)), Unlocked: unlocked}, nil
}

func (s *AchievementRedisStorage) scanKeys(ctx context.Context, match string, fn func(keys []string) error) error {
	var cursor uint64
	for {
		keys, next, err := s.client.Scan(ctx, cursor, match, statsScanCount).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			if err := fn(keys); err != nil {
				return err
			}
		}
		if next == 0 {
			return nil
		}
		cursor = next
	}
}

func (s *AchievementRedisStorage) AcquireStatsLock(ctx context.Context, token string, ttl time.Duration) (bool, error) {
	ok, err := s.client.SetNX(ctx, keyAchievementStatsLock, token, ttl).Result()
	if err != nil {
		return false, fmt.Errorf("acquire achievement stats lock: %w", err)
	}
	return ok, nil
}

func (s *AchievementRedisStorage) ReleaseStatsLock(ctx context.Context, token string) error {
	if err := releaseLockScript.Run(ctx, s.client, []string{keyAchievementStatsLock}, token).Err(); err != nil {
		return fmt.Errorf("release achievement stats lock: %w", err)
	}
	return nil
}
