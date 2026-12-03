package processor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"fc_server/internal/domain/person/application"
	"fc_server/internal/domain/person/provider"
	runapp "fc_server/internal/domain/run/application"
	"fc_server/internal/processor/dto"
)

// 审核拒绝或失败时:不占票、不改资料、不记分;同一张票修正昵称或省略资料后可正常记分(REQ-004)。
func TestUploadScoreFailedCheckKeepsTicketUsable(t *testing.T) {
	failures := map[string]error{
		"risky":       nil,
		"timeout":     &provider.UpstreamError{Op: "x", Kind: provider.ErrUpstreamTimeout},
		"unavailable": &provider.UpstreamError{Op: "x", Kind: provider.ErrContentCheckUnavailable},
	}
	for name, checkErr := range failures {
		for _, retryWithProfile := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				fake := &fakeStorage{uploadUpdated: true}
				initRank(fake)
				players := setupPlayers(t)
				ctx := context.Background()
				before, _ := players.Get(ctx, testUserID)

				testChecker.Rejected["坏名字"] = true
				testChecker.Err = checkErr
				req := validUploadReq()
				req.Profile = &dto.ProfileDto{Nickname: "坏名字", AvatarUrl: "https://a.com/new"}
				_, err := UploadScore(ctx, testUserID, "203.0.113.9", req)
				want := checkErr
				if want == nil {
					want = provider.ErrContentRejected
				}
				if !errors.Is(err, want) {
					t.Fatalf("err = %v, want %v", err, want)
				}
				if _, claimed := testRuns.Submitted[req.RunId]; claimed {
					t.Error("failed check must not claim the run ticket")
				}
				if after, _ := players.Get(ctx, testUserID); after.Profile != before.Profile || after.Revision != before.Revision {
					t.Errorf("profile changed: %+v → %+v", before, after)
				}
				if fake.gotUser != nil {
					t.Error("score must not be written when the check fails")
				}

				testChecker.Err = nil
				if retryWithProfile {
					req.Profile = &dto.ProfileDto{Nickname: "好名字"}
				} else {
					req.Profile = nil
				}
				if _, err := UploadScore(ctx, testUserID, "203.0.113.9", req); err != nil {
					t.Fatalf("retry with the same ticket: %v", err)
				}
				wantName := testNickname
				if retryWithProfile {
					wantName = "好名字"
				}
				if fake.gotUser == nil || fake.gotUser.UserName != wantName {
					t.Errorf("rank user = %+v, want name %q", fake.gotUser, wantName)
				}
			})
		}
	}
}

func TestUploadScoreWithoutProfileSkipsCheck(t *testing.T) {
	fake := &fakeStorage{uploadUpdated: true}
	initRank(fake)
	setupPlayers(t)
	testChecker.Err = &provider.UpstreamError{Op: "x", Kind: provider.ErrContentCheckUnavailable}
	if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", validUploadReq()); err != nil {
		t.Fatalf("upload without profile should not depend on the content check: %v", err)
	}
	if n := testChecker.CallCount(); n != 0 {
		t.Errorf("checker calls = %d, want 0", n)
	}
}

func TestUploadScoreInvalidTicketOrProfileSkipsCheck(t *testing.T) {
	initRank(&fakeStorage{uploadUpdated: true})
	players := setupPlayers(t)
	ctx := context.Background()

	// 已提交不同成绩的票不能借本次请求改资料
	req := validUploadReq()
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", req); err != nil {
		t.Fatal(err)
	}
	conflict := *req
	conflict.Stage = 13
	conflict.Profile = &dto.ProfileDto{Nickname: "借票改名"}
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", &conflict); !errors.Is(err, runapp.ErrRunConflict) {
		t.Errorf("conflicting ticket err = %v, want ErrRunConflict", err)
	}
	// 别人的票 / 格式错误的资料
	others := validUploadReqFor(unnamedUser)
	others.Profile = &dto.ProfileDto{Nickname: "借票改名"}
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", others); !errors.Is(err, runapp.ErrRunNotFound) {
		t.Errorf("another player's ticket err = %v", err)
	}
	bad := validUploadReq()
	bad.Profile = &dto.ProfileDto{Nickname: " "}
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", bad); !errors.Is(err, application.ErrInvalidProfile) {
		t.Errorf("blank nickname err = %v", err)
	}
	if _, claimed := testRuns.Submitted[bad.RunId]; claimed {
		t.Error("invalid profile must not consume the ticket")
	}
	if n := testChecker.CallCount(); n != 0 {
		t.Errorf("checker calls = %d, want 0", n)
	}
	if p, _ := players.Get(ctx, testUserID); p.Profile.Nickname != testNickname {
		t.Errorf("profile changed to %q", p.Profile.Nickname)
	}
}

func TestUploadScoreSameTicketSameScoreWithProfileIsIdempotent(t *testing.T) {
	initRank(&fakeStorage{uploadUpdated: true})
	players := setupPlayers(t)
	req := validUploadReq()
	req.Profile = &dto.ProfileDto{Nickname: "新名"}
	for i := range 2 {
		if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", req); err != nil {
			t.Fatalf("upload %d: %v", i, err)
		}
	}
	if p, _ := players.Get(context.Background(), testUserID); p.Profile.Nickname != "新名" {
		t.Errorf("nickname = %q", p.Profile.Nickname)
	}
}

// 两个请求用同一张票、不同成绩与不同昵称并发上报,都通过审核:只有占到票的一方能写资料。
func TestUploadScoreConcurrentConflictDoesNotOverwriteProfile(t *testing.T) {
	initRank(&fakeStorage{uploadUpdated: true})
	players := setupPlayers(t)
	ctx := context.Background()
	runID := newRun(testUserID)
	testChecker.Block = make(chan struct{})

	names := []string{"甲", "乙"}
	reqs := make([]*dto.UploadScoreRequest, 2)
	for i := range reqs {
		reqs[i] = validUploadReq()
		reqs[i].RunId, reqs[i].Stage = runID, int64(10+i)
		reqs[i].Profile = &dto.ProfileDto{Nickname: names[i]}
	}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = UploadScore(ctx, testUserID, "203.0.113.9", reqs[i])
		}()
	}
	// 两个请求都通过只读预检、进入审核后再放行
	deadline := time.Now().Add(2 * time.Second)
	for testChecker.CallCount() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(testChecker.Block)
	wg.Wait()

	winner := -1
	for i, err := range errs {
		switch {
		case err == nil:
			winner = i
		case !errors.Is(err, runapp.ErrRunConflict):
			t.Fatalf("request %d err = %v, want nil or ErrRunConflict", i, err)
		}
	}
	if winner < 0 || errs[1-winner] == nil {
		t.Fatalf("errs = %v, want exactly one success", errs)
	}
	if p, _ := players.Get(ctx, testUserID); p.Profile.Nickname != names[winner] {
		t.Errorf("nickname = %q, want the winner's %q", p.Profile.Nickname, names[winner])
	}
}
