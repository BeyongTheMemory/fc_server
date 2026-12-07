package repository_impl

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"fc_server/internal/domain/run/entity"
	"fc_server/internal/domain/run/repository"
)

func TestRunStorageRoundTripAndTTL(t *testing.T) {
	client := newTestStorage(t).Client()
	s := NewRunRedisStorage(client)
	ctx := context.Background()
	run := &entity.Run{ID: "r1", UserID: "wx_u", Mode: entity.ModeRanked, Seed: "Ab3dE9xQ", StartedAtMs: 1000, ExpiresAtMs: 2000}

	if err := s.Create(ctx, run, time.Hour); err != nil {
		t.Fatalf("Create: %v", err)
	}
	got, err := s.Get(ctx, "r1")
	if err != nil || *got != *run {
		t.Fatalf("Get = (%+v, %v), want %+v", got, err, run)
	}
	if ttl := client.PTTL(ctx, runKey("r1")).Val(); ttl <= 0 || ttl > time.Hour {
		t.Errorf("TTL = %v", ttl)
	}
	if _, err := s.Get(ctx, "missing"); !errors.Is(err, repository.ErrRunNotFound) {
		t.Errorf("missing run err = %v", err)
	}
}

func TestRunClaimSubmission(t *testing.T) {
	s := NewRunRedisStorage(newTestStorage(t).Client())
	ctx := context.Background()
	if err := s.Create(ctx, &entity.Run{ID: "r1", UserID: "wx_u"}, time.Hour); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if run, err := s.Get(ctx, "r1"); err != nil || run.SubmittedFingerprint != "" {
		t.Fatalf("Get before claim = (%+v, %v), want no submission", run, err)
	}
	steps := []struct {
		fp   string
		want repository.ClaimResult
	}{
		{"fp-a", repository.ClaimNew},
		{"fp-a", repository.ClaimReplay},
		{"fp-b", repository.ClaimConflict},
		{"fp-a", repository.ClaimReplay},
	}
	for i, st := range steps {
		got, err := s.ClaimSubmission(ctx, "r1", st.fp, 5000)
		if err != nil || got != st.want {
			t.Errorf("step %d (%s) = (%v, %v), want %v", i, st.fp, got, err, st.want)
		}
	}
	if _, err := s.ClaimSubmission(ctx, "missing", "fp", 1); !errors.Is(err, repository.ErrRunNotFound) {
		t.Errorf("missing run err = %v", err)
	}
	// 只读预检(specs/007 REQ-004)依赖 Get 返回已占用的成绩指纹
	if run, err := s.Get(ctx, "r1"); err != nil || run.SubmittedFingerprint != "fp-a" {
		t.Errorf("Get after claim = (%+v, %v), want submitted fp-a", run, err)
	}
}

func TestRunConcurrentClaimsOnlyOneWins(t *testing.T) {
	s := NewRunRedisStorage(newTestStorage(t).Client())
	ctx := context.Background()
	_ = s.Create(ctx, &entity.Run{ID: "r1", UserID: "wx_u"}, time.Hour)

	var mu sync.Mutex
	counts := map[repository.ClaimResult]int{}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			fp := "fp-a"
			if i%2 == 1 {
				fp = "fp-b"
			}
			res, err := s.ClaimSubmission(ctx, "r1", fp, int64(i))
			if err != nil {
				t.Errorf("claim: %v", err)
				return
			}
			mu.Lock()
			counts[res]++
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if counts[repository.ClaimNew] != 1 || counts[repository.ClaimReplay] != 9 || counts[repository.ClaimConflict] != 10 {
		t.Errorf("claims = %v, want exactly one new, 9 replays, 10 conflicts", counts)
	}
}

func TestRunStorageDreamModeAndLegacyTicket(t *testing.T) {
	client := newTestStorage(t).Client()
	s := NewRunRedisStorage(client)
	ctx := context.Background()
	seed := "梦蝶 000123-X " + strings.Repeat("蝶", 100)
	dream := &entity.Run{ID: "d1", UserID: "wx_u", Mode: entity.ModeDream, Seed: seed, StartedAtMs: 1, ExpiresAtMs: 2}
	if err := s.Create(ctx, dream, time.Hour); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got, err := s.Get(ctx, "d1"); err != nil || *got != *dream || !got.IsDream() {
		t.Fatalf("Get dream = (%+v, %v)", got, err)
	}
	// 上线前签发的旧票据没有 mode 字段,按普通局处理
	client.HSet(ctx, runKey("old"), "user_id", "wx_u", "seed", "Ab3dE9xQ", "started_at_ms", 1, "expires_at_ms", 2)
	if got, err := s.Get(ctx, "old"); err != nil || got.Mode != entity.ModeRanked || got.IsDream() {
		t.Fatalf("Get legacy = (%+v, %v)", got, err)
	}
}
