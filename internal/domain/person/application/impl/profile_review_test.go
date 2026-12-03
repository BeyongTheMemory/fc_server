package impl

import (
	"context"
	"errors"
	"testing"

	"fc_server/internal/domain/person/application"
	"fc_server/internal/domain/person/entity/vo"
	"fc_server/internal/domain/person/persontest"
	"fc_server/internal/domain/person/provider"
)

func TestUpdateProfileSendsEachPlayersOwnOpenID(t *testing.T) {
	f := newFixture(t)
	a, b := f.login(t, "code-a1"), f.login(t, "code-b")
	ctx := context.Background()
	for _, id := range []string{a.Player.ID, b.Player.ID} {
		if _, err := f.app.UpdateProfile(ctx, id, vo.Profile{Nickname: "同名道友"}); err != nil {
			t.Fatalf("UpdateProfile(%s): %v", id, err)
		}
	}
	want := []persontest.ContentCall{{OpenID: "openid-a", Nickname: "同名道友"}, {OpenID: "openid-b", Nickname: "同名道友"}}
	if len(f.checker.Calls) != 2 || f.checker.Calls[0] != want[0] || f.checker.Calls[1] != want[1] {
		t.Errorf("checker calls = %+v, want %+v", f.checker.Calls, want)
	}
}

func TestUpdateProfileChecksEvenWhenUnchangedOrAvatarOnly(t *testing.T) {
	f := newFixture(t)
	res := f.login(t, "code-a1")
	ctx := context.Background()
	p, err := f.app.UpdateProfile(ctx, res.Player.ID, vo.Profile{Nickname: "阿甘"})
	if err != nil {
		t.Fatal(err)
	}
	rev := p.Revision
	// 完全相同:仍送审,成功且不递增版本
	if p, err = f.app.UpdateProfile(ctx, res.Player.ID, vo.Profile{Nickname: "阿甘"}); err != nil || p.Revision != rev {
		t.Fatalf("identical = (rev %d, %v), want rev %d", p.Revision, err, rev)
	}
	// 只改头像:昵称照样送审
	if _, err = f.app.UpdateProfile(ctx, res.Player.ID, vo.Profile{Nickname: "阿甘", AvatarURL: "https://a.com/x"}); err != nil {
		t.Fatal(err)
	}
	if n := f.checker.CallCount(); n != 3 {
		t.Errorf("checker calls = %d, want 3 (every submitted profile is checked)", n)
	}
}

func TestUpdateProfileRejectedOrFailedCheckWritesNothing(t *testing.T) {
	failures := map[string]error{
		"risky":       nil, // 由 Rejected 触发
		"timeout":     &provider.UpstreamError{Op: "x", Kind: provider.ErrUpstreamTimeout},
		"upstream":    &provider.UpstreamError{Op: "x", Kind: provider.ErrUpstream},
		"unavailable": &provider.UpstreamError{Op: "x", Kind: provider.ErrContentCheckUnavailable},
	}
	for name, checkErr := range failures {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			res := f.login(t, "code-a1")
			ctx := context.Background()
			if _, err := f.app.UpdateProfile(ctx, res.Player.ID, vo.Profile{Nickname: "旧名"}); err != nil {
				t.Fatal(err)
			}
			before, _ := f.players.Get(ctx, res.Player.ID)
			updates := f.players.Updates

			f.checker.Err = checkErr
			f.checker.Rejected["坏名字"] = true
			_, err := f.app.UpdateProfile(ctx, res.Player.ID, vo.Profile{Nickname: "坏名字", AvatarURL: "https://a.com/new"})
			want := checkErr
			if want == nil {
				want = provider.ErrContentRejected
			}
			if !errors.Is(err, want) {
				t.Fatalf("err = %v, want %v", err, want)
			}
			after, _ := f.players.Get(ctx, res.Player.ID)
			if f.players.Updates != updates || after.Profile != before.Profile || after.Revision != before.Revision {
				t.Errorf("profile written despite failed check: %+v → %+v", before, after)
			}
		})
	}
}

func TestUpdateProfileFormatErrorsSkipCheck(t *testing.T) {
	f := newFixture(t)
	res := f.login(t, "code-a1")
	ctx := context.Background()
	for _, p := range []vo.Profile{{Nickname: ""}, {Nickname: "   "}, {Nickname: "a\x00"}, {Nickname: "ok", AvatarURL: "http://a.com/x"}} {
		if _, err := f.app.UpdateProfile(ctx, res.Player.ID, p); !errors.Is(err, application.ErrInvalidProfile) {
			t.Errorf("%+v: err = %v, want ErrInvalidProfile", p, err)
		}
	}
	if _, err := f.app.UpdateProfile(ctx, "wx_missing", vo.Profile{Nickname: "x"}); !errors.Is(err, application.ErrUnauthenticated) {
		t.Errorf("missing player err = %v", err)
	}
	if n := f.checker.CallCount(); n != 0 {
		t.Errorf("checker calls = %d, want 0 for format/auth failures", n)
	}
}

func TestUpdateProfileWithoutCheckerFailsClosed(t *testing.T) {
	f := newFixture(t)
	res := f.login(t, "code-a1")
	f.app.opts.ContentChecker = nil
	if _, err := f.app.UpdateProfile(context.Background(), res.Player.ID, vo.Profile{Nickname: "阿甘"}); !errors.Is(err, application.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if f.players.Updates != 0 {
		t.Error("profile must not be saved without a content check")
	}
}
