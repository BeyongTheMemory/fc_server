package impl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"fc_server/internal/domain/achievement/application"
	"fc_server/internal/domain/achievement/entity"
	"fc_server/internal/domain/achievement/repository"
)

const (
	// statsLockTTL 多实例计算锁的有效期,需大于一次全量统计的耗时。
	statsLockTTL = 5 * time.Minute
	// statsRefreshTimeout 后台重新统计的超时。
	statsRefreshTimeout = 3 * time.Minute
)

var (
	achievementApplicationImpl *AchievementApplicationImpl
	_                          application.AchievementApplication = (*AchievementApplicationImpl)(nil)
)

// onStatsError 记录达成率相关的错误(读取快照、后台统计);这些错误不返回给客户端。
func Init(repo repository.AchievementRepository, stats repository.StatsRepository, onStatsError func(error)) {
	achievementApplicationImpl = New(repo, stats)
	achievementApplicationImpl.onStatsError = onStatsError
}

func GetAchievementApplicationImpl() application.AchievementApplication {
	if achievementApplicationImpl == nil {
		panic("achievementApplicationImpl is not initialized")
	}
	return achievementApplicationImpl
}

type AchievementApplicationImpl struct {
	repo  repository.AchievementRepository
	stats repository.StatsRepository
	now   func() time.Time

	// onStatsError 报告达成率的错误(只记日志,客户端拿到空结果)。
	onStatsError func(error)
	refreshing   atomic.Bool // 本实例已有后台刷新在进行
}

func New(repo repository.AchievementRepository, stats repository.StatsRepository) *AchievementApplicationImpl {
	return &AchievementApplicationImpl{repo: repo, stats: stats, now: time.Now}
}

func (a *AchievementApplicationImpl) Unlock(ctx context.Context, userID, achievementID string, unlockedAtMs int64, detail []byte, clientIP string) (*entity.Achievement, bool, error) {
	now := a.now().UnixMilli()
	if unlockedAtMs == 0 {
		unlockedAtMs = now
	}
	saved, created, err := a.repo.Unlock(ctx, &entity.Achievement{
		UserID:        userID,
		AchievementID: achievementID,
		UnlockedAtMs:  unlockedAtMs,
		ReceivedAtMs:  now,
		Detail:        detail,
		ClientIP:      clientIP,
	})
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", application.ErrUnavailable, err)
	}
	return saved, created, nil
}

func (a *AchievementApplicationImpl) Stats(ctx context.Context, ids []string) (*application.StatsResult, error) {
	snap := a.statsSnapshot(ctx)
	if snap == nil {
		// 第一份快照还在后台计算,或 Redis 读取失败(已记日志):返回空结果,客户端不展示达成率
		return &application.StatsResult{Items: []application.StatItem{}}, nil
	}
	total := max(snap.TotalPlayers, 0)
	items := make([]application.StatItem, 0, len(ids))
	for _, id := range ids {
		unlocked := min(max(snap.Unlocked[id], 0), total)
		if id == entity.AlwaysUnlockedAchievementID {
			unlocked = total
		}
		items = append(items, application.StatItem{AchievementID: id, UnlockedPlayers: unlocked, UnlockRatePct: unlockRatePct(unlocked, total)})
	}
	return &application.StatsResult{TotalPlayers: total, Items: items}, nil
}

// unlockRatePct unlocked/total×100,四舍五入到一位小数;total 为 0 时为 0。
func unlockRatePct(unlocked, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return math.Round(float64(unlocked)*1000/float64(total)) / 10
}

// statsSnapshot 只读 Redis 中已有的快照,从不在请求路径上统计:快照不是今天的(或还没有)时
// 触发一次后台刷新并立即返回现有快照(可能为 nil)。全量统计因此每天只做一次。
// 读取失败只记日志并返回 nil。
func (a *AchievementApplicationImpl) statsSnapshot(ctx context.Context) *entity.Stats {
	snap, err := a.stats.LoadStats(ctx)
	if err != nil {
		a.reportStatsError(err)
		return nil
	}
	if snap == nil || snap.Day != statsDay(a.now()) {
		a.refreshInBackground()
	}
	return snap
}

func (a *AchievementApplicationImpl) reportStatsError(err error) {
	if a.onStatsError != nil {
		a.onStatsError(err)
	}
}

// refreshInBackground 本实例同一时间最多一个刷新 goroutine;已在刷新时直接返回。
func (a *AchievementApplicationImpl) refreshInBackground() {
	if !a.refreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer a.refreshing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), statsRefreshTimeout)
		defer cancel()
		if err := a.refresh(ctx); err != nil {
			a.reportStatsError(fmt.Errorf("refresh: %w", err))
		}
	}()
}

// refresh 持有计算锁时重新统计并保存今天的快照;快照已是今天的或另一实例正在计算时什么也不做。
func (a *AchievementApplicationImpl) refresh(ctx context.Context) error {
	today := statsDay(a.now())
	snap, err := a.stats.LoadStats(ctx)
	if err != nil {
		return err
	}
	if snap != nil && snap.Day == today {
		return nil // 已被其他实例刷新
	}

	token, err := newLockToken()
	if err != nil {
		return err
	}
	locked, err := a.stats.AcquireStatsLock(ctx, token, statsLockTTL)
	if err != nil || !locked {
		return err
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.stats.ReleaseStatsLock(releaseCtx, token)
	}()

	fresh, err := a.stats.CountStats(ctx)
	if err != nil {
		return fmt.Errorf("count achievement stats: %w", err)
	}
	fresh.Day = today
	fresh.ComputedAtMs = a.now().UnixMilli()
	if err := a.stats.SaveStats(ctx, fresh); err != nil {
		return fmt.Errorf("save achievement stats: %w", err)
	}
	return nil
}

var cnZone = loadCNZone()

func loadCNZone() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

// statsDay 快照按北京时间的自然日划分。
func statsDay(t time.Time) string {
	return t.In(cnZone).Format("2006-01-02")
}

func newLockToken() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
