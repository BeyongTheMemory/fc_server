package repository_impl

import (
	"context"
	"errors"
	"sync"
	"testing"

	"fc_server/internal/domain/daofriend/entity"
	"fc_server/internal/domain/daofriend/repository"
)

func newTestDaoFriendStorage(t *testing.T) *DaoFriendRedisStorage {
	t.Helper()
	return NewDaoFriendRedisStorage(newTestStorage(t).Client())
}

const (
	codeA = "dY8z2rFvS3mK9pWq6uH4Xg"
	codeB = "Qm7Hn2Lp9Xr4Tv6Wy8Za1b"
)

func TestInviteCodeGetOrCreate(t *testing.T) {
	s := newTestDaoFriendStorage(t)
	ctx := context.Background()

	got, err := s.GetOrCreate(ctx, &entity.InviteCode{UserID: "wx_a", Code: codeA, CreatedAtMs: 1000})
	if err != nil || got != codeA {
		t.Fatalf("create = %q, %v", got, err)
	}
	// 已有码时忽略新候选
	got, err = s.GetOrCreate(ctx, &entity.InviteCode{UserID: "wx_a", Code: codeB, CreatedAtMs: 2000})
	if err != nil || got != codeA {
		t.Fatalf("second login = %q, %v; want %q", got, err, codeA)
	}
	if owner, _ := s.Owner(ctx, codeB); owner != "" {
		t.Errorf("unused candidate must not be registered, owner = %q", owner)
	}
	// 候选已被别人占用
	if _, err := s.GetOrCreate(ctx, &entity.InviteCode{UserID: "wx_b", Code: codeA, CreatedAtMs: 3000}); !errors.Is(err, repository.ErrInviteCodeTaken) {
		t.Errorf("taken err = %v", err)
	}
	if owner, err := s.Owner(ctx, codeA); err != nil || owner != "wx_a" {
		t.Errorf("Owner = %q, %v", owner, err)
	}
	// 大小写敏感
	if owner, _ := s.Owner(ctx, "DY8Z2RFVS3MK9PWQ6UH4XG"); owner != "" {
		t.Errorf("upper-cased code resolved to %q", owner)
	}

	pending, malformed, _, err := s.ScanPendingInvites(ctx, 0)
	if err != nil || len(malformed) != 0 || len(pending) != 1 {
		t.Fatalf("pending = %+v malformed = %v err = %v", pending, malformed, err)
	}
	if p := pending[0]; p.UserID != "wx_a" || p.Code != codeA || p.CreatedAtMs != 1000 {
		t.Errorf("pending = %+v", p)
	}
	if err := s.AckPendingInvite(ctx, "wx_a", pending[0].Raw); err != nil {
		t.Fatal(err)
	}
	if pending, _, _, _ = s.ScanPendingInvites(ctx, 0); len(pending) != 0 {
		t.Errorf("pending after ack = %+v", pending)
	}
}

func TestInviteCodeConcurrentCreate(t *testing.T) {
	s := newTestDaoFriendStorage(t)
	ctx := context.Background()
	candidates := []string{codeA, codeB, "Rr7Hn2Lp9Xr4Tv6Wy8Za1c", "Ss7Hn2Lp9Xr4Tv6Wy8Za1d"}
	got := make([]string, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Add(1)
		go func(i int, c string) {
			defer wg.Done()
			got[i], _ = s.GetOrCreate(ctx, &entity.InviteCode{UserID: "wx_a", Code: c, CreatedAtMs: 1})
		}(i, c)
	}
	wg.Wait()
	registered := 0
	for i, c := range candidates {
		if got[i] != got[0] {
			t.Fatalf("concurrent creates returned %v", got)
		}
		if owner, _ := s.Owner(ctx, c); owner != "" {
			registered++
		}
	}
	if registered != 1 {
		t.Errorf("registered codes = %d, want 1", registered)
	}
}

func TestDaoFriendBind(t *testing.T) {
	s := newTestDaoFriendStorage(t)
	ctx := context.Background()

	created, err := s.Bind(ctx, entity.NewRelation("wx_b", "wx_a", 5000))
	if err != nil || !created {
		t.Fatalf("first bind = %v, %v", created, err)
	}
	// 重试、互点都不再写入
	for _, r := range []*entity.Relation{entity.NewRelation("wx_b", "wx_a", 6000), entity.NewRelation("wx_a", "wx_b", 7000)} {
		if created, err := s.Bind(ctx, r); err != nil || created {
			t.Errorf("repeat bind = %v, %v", created, err)
		}
	}
	for _, pair := range [][2]string{{"wx_a", "wx_b"}, {"wx_b", "wx_a"}} {
		friends, err := s.Friends(ctx, pair[0])
		if err != nil || len(friends) != 1 || friends[pair[1]] != 5000 {
			t.Errorf("Friends(%s) = %v, %v", pair[0], friends, err)
		}
	}

	pending, malformed, _, err := s.ScanPendingDaoFriends(ctx, 0)
	if err != nil || len(malformed) != 0 || len(pending) != 1 {
		t.Fatalf("pending = %+v malformed = %v err = %v", pending, malformed, err)
	}
	want := entity.Relation{UserLow: "wx_a", UserHigh: "wx_b", InviterID: "wx_b", CreatedAtMs: 5000}
	if pending[0].Relation != want {
		t.Errorf("pending = %+v, want %+v", pending[0].Relation, want)
	}
	if err := s.AckPendingDaoFriend(ctx, pending[0].Field, pending[0].Raw); err != nil {
		t.Fatal(err)
	}
	if pending, _, _, _ = s.ScanPendingDaoFriends(ctx, 0); len(pending) != 0 {
		t.Errorf("pending after ack = %+v", pending)
	}
}

func TestDaoFriendRestoreDoesNotOverwrite(t *testing.T) {
	s := newTestDaoFriendStorage(t)
	ctx := context.Background()

	if restored, conflict, err := s.RestoreInvite(ctx, &entity.InviteCode{UserID: "wx_a", Code: codeA}); err != nil || !restored || conflict {
		t.Fatalf("restore = %v/%v/%v", restored, conflict, err)
	}
	if restored, conflict, _ := s.RestoreInvite(ctx, &entity.InviteCode{UserID: "wx_a", Code: codeA}); restored || conflict {
		t.Errorf("restore same mapping = %v/%v, want no-op", restored, conflict)
	}
	if restored, conflict, _ := s.RestoreInvite(ctx, &entity.InviteCode{UserID: "wx_a", Code: codeB}); restored || !conflict {
		t.Errorf("restore other code = %v/%v, want conflict", restored, conflict)
	}
	if got, _ := s.GetOrCreate(ctx, &entity.InviteCode{UserID: "wx_a", Code: codeB}); got != codeA {
		t.Errorf("login after restore = %q, want restored %q", got, codeA)
	}

	r := &entity.Relation{UserLow: "wx_a", UserHigh: "wx_b", InviterID: "wx_a", CreatedAtMs: 100}
	if restored, err := s.RestoreDaoFriend(ctx, r); err != nil || !restored {
		t.Fatalf("restore relation = %v, %v", restored, err)
	}
	if created, _ := s.Bind(ctx, entity.NewRelation("wx_b", "wx_a", 999)); created {
		t.Error("bind after restore must report already bound")
	}
	// 恢复的数据不进入待持久化集合
	invites, _, _, _ := s.ScanPendingInvites(ctx, 0)
	relations, _, _, _ := s.ScanPendingDaoFriends(ctx, 0)
	if len(invites) != 0 || len(relations) != 0 {
		t.Errorf("restore marked pending: invites=%v relations=%v", invites, relations)
	}
}

func TestDaoFriendPendingMalformed(t *testing.T) {
	s := newTestDaoFriendStorage(t)
	ctx := context.Background()
	s.client.HSet(ctx, keyDaoFriendPending, "no-separator", `{}`, "wx_b|wx_a", `{"inviter_id":"wx_a"}`, "wx_a|wx_b", `not json`)
	s.client.HSet(ctx, keyInvitePending, "wx_a", `{"code":"bad"}`)
	_, malformed, _, err := s.ScanPendingDaoFriends(ctx, 0)
	if err != nil || len(malformed) != 3 {
		t.Errorf("relations malformed = %v, %v", malformed, err)
	}
	if err := s.DropPendingDaoFriends(ctx, malformed); err != nil {
		t.Fatal(err)
	}
	_, malformed, _, _ = s.ScanPendingInvites(ctx, 0)
	if len(malformed) != 1 {
		t.Errorf("invite malformed = %v", malformed)
	}
	if n := s.client.HLen(ctx, keyDaoFriendPending).Val(); n != 0 {
		t.Errorf("pending relations after drop = %d", n)
	}
}
