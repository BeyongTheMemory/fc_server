package impl

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"fc_server/internal/domain/achievement/application"
	"fc_server/internal/domain/achievement/entity"
)

type fakeStats struct {
	mu      sync.Mutex
	snap    *entity.Stats
	counted entity.Stats
	counts  int
	locked  bool // 模拟另一实例持有计算锁
	loadErr error
	done    chan struct{} // 每次 SaveStats 后发送一次
}

func (f *fakeStats) LoadStats(context.Context) (*entity.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, f.loadErr
}

func (f *fakeStats) SaveStats(_ context.Context, s *entity.Stats) error {
	f.mu.Lock()
	f.snap = s
	f.mu.Unlock()
	if f.done != nil {
		f.done <- struct{}{}
	}
	return nil
}

func (f *fakeStats) CountStats(context.Context) (*entity.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts++
	c := f.counted
	return &c, nil
}

func (f *fakeStats) AcquireStatsLock(context.Context, string, time.Duration) (bool, error) {
	return !f.locked, nil
}

func (f *fakeStats) ReleaseStatsLock(context.Context, string) error { return nil }

// 2026-12-01 10:00 北京时间
var statsNow = time.Date(2026, 12, 1, 10, 0, 0, 0, cnZone)

func newStatsApp(st *fakeStats) *AchievementApplicationImpl {
	app := New(&fakeRepo{data: map[string]*entity.Achievement{}}, st)
	app.now = func() time.Time { return statsNow }
	return app
}

func itemsByID(r *application.StatsResult) map[string]application.StatItem {
	m := map[string]application.StatItem{}
	for _, it := range r.Items {
		m[it.AchievementID] = it
	}
	return m
}

// waitSaved 等待后台刷新保存快照。
func waitSaved(t *testing.T, st *fakeStats) {
	t.Helper()
	select {
	case <-st.done:
	case <-time.After(2 * time.Second):
		t.Fatal("background refresh did not save a snapshot")
	}
}

func TestStatsFirstRequestReturnsEmptyAndRefreshesInBackground(t *testing.T) {
	st := &fakeStats{counted: entity.Stats{TotalPlayers: 7, Unlocked: map[string]int64{"a": 2, "first_cultivation": 5, "over": 9}}, done: make(chan struct{}, 1)}
	app := newStatsApp(st)
	ctx := context.Background()

	// 没有快照:不等待统计,立即返回空结果
	r, err := app.Stats(ctx, []string{"a", "first_cultivation"})
	if err != nil || r.TotalPlayers != 0 || r.Items == nil || len(r.Items) != 0 {
		t.Fatalf("first request = (%+v, %v), want empty result", r, err)
	}
	waitSaved(t, st)

	r, err = app.Stats(ctx, []string{"a", "first_cultivation", "none", "over"})
	if err != nil {
		t.Fatal(err)
	}
	if r.TotalPlayers != 7 || len(r.Items) != 4 || r.Items[0].AchievementID != "a" {
		t.Fatalf("result = %+v", r)
	}
	got := itemsByID(r)
	if got["a"].UnlockedPlayers != 2 || got["a"].UnlockRatePct != 28.6 {
		t.Errorf("a = %+v, want 2 / 28.6", got["a"])
	}
	if got["first_cultivation"].UnlockedPlayers != 7 || got["first_cultivation"].UnlockRatePct != 100 {
		t.Errorf("first_cultivation = %+v, want always 100%%", got["first_cultivation"])
	}
	if got["none"].UnlockedPlayers != 0 || got["none"].UnlockRatePct != 0 {
		t.Errorf("none = %+v", got["none"])
	}
	if got["over"].UnlockedPlayers != 7 || got["over"].UnlockRatePct != 100 {
		t.Errorf("over = %+v, unlocked must be clamped to total", got["over"])
	}
	if st.snap.Day != "2026-12-01" {
		t.Errorf("saved snapshot = %+v", st.snap)
	}

	// 同一天(北京时间 23:59)不再统计
	app.now = func() time.Time { return time.Date(2026, 12, 1, 23, 59, 0, 0, cnZone) }
	st.counted.TotalPlayers = 100
	if r, _ := app.Stats(ctx, []string{"a"}); r.TotalPlayers != 7 {
		t.Errorf("same day total = %d", r.TotalPlayers)
	}
	time.Sleep(50 * time.Millisecond)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.counts != 1 {
		t.Errorf("CountStats called %d times, want once per day", st.counts)
	}
}

func TestStatsStaleSnapshotServedWhileRefreshing(t *testing.T) {
	st := &fakeStats{
		snap:    &entity.Stats{Day: "2026-11-30", TotalPlayers: 4, Unlocked: map[string]int64{"a": 1}},
		counted: entity.Stats{TotalPlayers: 10, Unlocked: map[string]int64{"a": 5}},
		done:    make(chan struct{}, 1),
	}
	app := newStatsApp(st)
	r, err := app.Stats(context.Background(), []string{"a"})
	if err != nil || r.TotalPlayers != 4 || r.Items[0].UnlockRatePct != 25 {
		t.Fatalf("stale read = (%+v, %v), want yesterday's snapshot", r, err)
	}
	waitSaved(t, st)
	r, _ = app.Stats(context.Background(), []string{"a"})
	if r.TotalPlayers != 10 || r.Items[0].UnlockRatePct != 50 {
		t.Errorf("after refresh = %+v", r)
	}
}

func TestStatsLockHeldElsewhereDoesNotBlock(t *testing.T) {
	// 另一实例持有计算锁:本实例的后台刷新直接放弃,请求立即返回空结果
	st := &fakeStats{locked: true}
	app := newStatsApp(st)
	for i := 0; i < 3; i++ {
		r, err := app.Stats(context.Background(), []string{"a"})
		if err != nil || len(r.Items) != 0 {
			t.Fatalf("request %d = (%+v, %v), want empty", i, r, err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.counts != 0 || st.snap != nil {
		t.Errorf("must not count without the lock: counts %d", st.counts)
	}
}

func TestStatsRedisDownLogsAndReturnsEmpty(t *testing.T) {
	app := newStatsApp(&fakeStats{loadErr: errors.New("redis down")})
	var logged []error
	app.onStatsError = func(err error) { logged = append(logged, err) }
	r, err := app.Stats(context.Background(), []string{"a"})
	if err != nil || r.TotalPlayers != 0 || r.Items == nil || len(r.Items) != 0 {
		t.Errorf("redis down = (%+v, %v), want empty result without error", r, err)
	}
	if len(logged) != 1 || !strings.Contains(logged[0].Error(), "redis down") {
		t.Errorf("logged = %v, want the redis error", logged)
	}
}

func TestStatsZeroPlayers(t *testing.T) {
	st := &fakeStats{snap: &entity.Stats{Day: "2026-12-01"}}
	app := newStatsApp(st)
	r, err := app.Stats(context.Background(), []string{"first_cultivation", "a"})
	if err != nil || r.TotalPlayers != 0 || len(r.Items) != 2 || r.Items[0].UnlockRatePct != 0 || r.Items[1].UnlockRatePct != 0 {
		t.Errorf("zero players = (%+v, %v)", r, err)
	}
}
