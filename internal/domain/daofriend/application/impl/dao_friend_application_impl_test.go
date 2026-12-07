package impl

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"fc_server/internal/domain/daofriend/application"
	"fc_server/internal/domain/daofriend/daofriendtest"
	"fc_server/internal/domain/daofriend/entity"
)

type fixture struct {
	app       *DaoFriendApplicationImpl
	codes     *daofriendtest.InviteCodes
	relations *daofriendtest.Relations
	limiter   *daofriendtest.Limiter
}

func newFixture(limit int) *fixture {
	f := &fixture{
		codes:     daofriendtest.NewInviteCodes(),
		relations: daofriendtest.NewRelations(),
		limiter:   daofriendtest.NewLimiter(),
	}
	f.app = New(f.codes, f.relations, f.limiter, Options{BindLimit: limit, BindWindow: time.Hour})
	return f
}

func (f *fixture) code(t *testing.T, userID string) string {
	t.Helper()
	code, err := f.app.InviteCode(context.Background(), userID)
	if err != nil {
		t.Fatalf("InviteCode(%s): %v", userID, err)
	}
	return code
}

func TestInviteCodeIsStablePerUserAndValid(t *testing.T) {
	f := newFixture(100)
	a1, a2, b := f.code(t, "wx_a"), f.code(t, "wx_a"), f.code(t, "wx_b")
	if a1 != a2 {
		t.Errorf("same user got %q then %q", a1, a2)
	}
	if a1 == b {
		t.Errorf("different users share code %q", a1)
	}
	for _, c := range []string{a1, b} {
		if len(c) != 22 || !entity.ValidInviteCode(c) {
			t.Errorf("code %q: want 22-char base64url", c)
		}
	}
}

func TestInviteCodeConcurrentFirstLoginCreatesOne(t *testing.T) {
	f := newFixture(100)
	var wg sync.WaitGroup
	got := make([]string, 20)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], _ = f.app.InviteCode(context.Background(), "wx_a")
		}(i)
	}
	wg.Wait()
	for _, c := range got {
		if c != got[0] || c == "" {
			t.Fatalf("concurrent logins returned different codes: %v", got)
		}
	}
	if len(f.codes.ByCode) != 1 {
		t.Errorf("codes stored = %d, want 1", len(f.codes.ByCode))
	}
}

func TestInviteCodeRetriesOnCollision(t *testing.T) {
	f := newFixture(100)
	f.codes.ByCode["AAAAAAAAAAAAAAAAAAAAAA"] = "wx_other"
	candidates := []string{"AAAAAAAAAAAAAAAAAAAAAA", "BBBBBBBBBBBBBBBBBBBBBB"}
	f.app.newCode = func() (string, error) {
		c := candidates[0]
		candidates = candidates[1:]
		return c, nil
	}
	if got := f.code(t, "wx_a"); got != "BBBBBBBBBBBBBBBBBBBBBB" {
		t.Errorf("code = %q, want the second candidate", got)
	}

	f.app.newCode = func() (string, error) { return "AAAAAAAAAAAAAAAAAAAAAA", nil }
	if _, err := f.app.InviteCode(context.Background(), "wx_c"); !errors.Is(err, application.ErrUnavailable) {
		t.Errorf("persistent collision err = %v, want ErrUnavailable", err)
	}
}

func TestInviteCodeStorageError(t *testing.T) {
	f := newFixture(100)
	f.codes.Err = errors.New("redis down")
	if _, err := f.app.InviteCode(context.Background(), "wx_a"); !errors.Is(err, application.ErrUnavailable) {
		t.Errorf("err = %v, want ErrUnavailable", err)
	}
}

func TestBindStatuses(t *testing.T) {
	f := newFixture(100)
	ctx := context.Background()
	codeA, codeB := f.code(t, "wx_a"), f.code(t, "wx_b")

	cases := []struct {
		name, user, code string
		want             entity.BindStatus
	}{
		{"B opens A's card", "wx_b", codeA, entity.BindCreated},
		{"B retries after lost response", "wx_b", codeA, entity.BindAlreadyBound},
		{"A opens B's card", "wx_a", codeB, entity.BindAlreadyBound},
		{"C opens the same card of A", "wx_c", codeA, entity.BindCreated},
		{"A opens own card", "wx_a", codeA, entity.BindSelf},
		{"unknown code", "wx_b", "ZZZZZZZZZZZZZZZZZZZZZZ", entity.BindInvalidInvite},
		{"malformed code", "wx_b", "short", entity.BindInvalidInvite},
	}
	for _, c := range cases {
		got, err := f.app.Bind(ctx, c.user, c.code)
		if err != nil || got != c.want {
			t.Errorf("%s: Bind = %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	if n := f.relations.Len(); n != 2 {
		t.Errorf("relations = %d, want 2 (A-B, A-C)", n)
	}
	rel := f.relations.Data[[2]string{"wx_a", "wx_b"}]
	if rel.InviterID != "wx_a" {
		t.Errorf("A-B inviter = %q, want wx_a", rel.InviterID)
	}
}

func TestBindCodeIsCaseSensitive(t *testing.T) {
	f := newFixture(100)
	f.app.newCode = func() (string, error) { return "dY8z2rFvS3mK9pWq6uH4Xg", nil }
	f.code(t, "wx_a")
	if got, _ := f.app.Bind(context.Background(), "wx_b", "DY8Z2RFVS3MK9PWQ6UH4XG"); got != entity.BindInvalidInvite {
		t.Errorf("upper-cased code = %q, want invalid_invite", got)
	}
}

func TestBindRateLimitAndErrors(t *testing.T) {
	f := newFixture(2)
	ctx := context.Background()
	codeA := f.code(t, "wx_a")
	for i := 0; i < 2; i++ {
		if _, err := f.app.Bind(ctx, "wx_b", codeA); err != nil {
			t.Fatalf("bind %d: %v", i, err)
		}
	}
	if _, err := f.app.Bind(ctx, "wx_b", codeA); !errors.Is(err, application.ErrTooManyBinds) {
		t.Errorf("over limit err = %v, want ErrTooManyBinds", err)
	}

	f = newFixture(100)
	codeA = f.code(t, "wx_a")
	f.relations.Err = errors.New("redis down")
	if _, err := f.app.Bind(ctx, "wx_b", codeA); !errors.Is(err, application.ErrUnavailable) {
		t.Errorf("storage err = %v, want ErrUnavailable", err)
	}
	f.limiter.Err = errors.New("redis down")
	if _, err := f.app.Bind(ctx, "wx_b", codeA); !errors.Is(err, application.ErrUnavailable) {
		t.Errorf("limiter err = %v, want ErrUnavailable", err)
	}
}
