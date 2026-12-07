package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fc_server/internal/domain/person/application"
	personimpl "fc_server/internal/domain/person/application/impl"
	personvo "fc_server/internal/domain/person/entity/vo"
	"fc_server/internal/domain/person/persontest"
	"fc_server/internal/domain/rank/application/impl"
	"fc_server/internal/domain/rank/entity"
	"fc_server/internal/domain/rank/entity/vo"
	"fc_server/internal/domain/rank/repository"
	runapp "fc_server/internal/domain/run/application"
	runimpl "fc_server/internal/domain/run/application/impl"
	runentity "fc_server/internal/domain/run/entity"
	"fc_server/internal/domain/run/runtest"
	"fc_server/internal/processor/dto"
)

type fakeStorage struct {
	uploadUpdated bool
	uploadBest    vo.Score
	uploadErr     error
	boards        []*entity.RankResult // 按 GetBoards 的 refs 顺序依次返回
	memberBests   map[string][]*vo.ScoreMeta
	boardsErr     error
	gotLocation   *vo.Location
	gotUser       *vo.UserInfo
	gotScore      vo.Score
	gotUserId     string
	gotRefs       []repository.BoardRef
	gotIP         string
	dreamCalls    int
	dreamUpdated  bool
	dreamBest     vo.Score
	gotDreamScore vo.Score
}

func (f *fakeStorage) UploadDreamBest(_ context.Context, user *vo.UserInfo, score vo.Score, clientIP string) (bool, vo.Score, error) {
	f.dreamCalls++
	f.gotUser, f.gotDreamScore, f.gotIP = user, score, clientIP
	return f.dreamUpdated, f.dreamBest, f.uploadErr
}

func (f *fakeStorage) UploadBest(_ context.Context, loc *vo.Location, user *vo.UserInfo, score vo.Score, clientIP string) (bool, vo.Score, error) {
	f.gotLocation, f.gotUser, f.gotScore, f.gotIP = loc, user, score, clientIP
	return f.uploadUpdated, f.uploadBest, f.uploadErr
}

func (f *fakeStorage) CountMembers(_ context.Context, refs []repository.BoardRef) ([]int64, error) {
	return make([]int64, len(refs)), f.boardsErr
}

func (f *fakeStorage) GetBoards(_ context.Context, refs []repository.BoardRef, userId string, _ int) ([]*entity.RankResult, error) {
	f.gotUserId, f.gotRefs = userId, refs
	if f.boardsErr != nil {
		return nil, f.boardsErr
	}
	out := make([]*entity.RankResult, len(refs))
	for i, r := range refs {
		if i < len(f.boards) {
			out[i] = f.boards[i]
			continue
		}
		b := entity.NewRankResult("", r.Level)
		b.Window = r.Window
		out[i] = b
	}
	return out, nil
}

func (f *fakeStorage) GetMemberBests(_ context.Context, window string, _ []string) ([]*vo.ScoreMeta, error) {
	return f.memberBests[window], f.boardsErr
}

const (
	testUserID   = "wx_u1"
	unnamedUser  = "wx_unnamed"
	testNickname = "阿甘"
)

// testLocation testUserID 已解析保存的地区;unnamedUser 没有地区。
var testLocation = personvo.Location{Province: "浙江省", City: "杭州市"}

// setupPlayers 初始化 person 应用:testUserID 已授权昵称,unnamedUser 未授权资料。
func setupPlayers(t *testing.T) *persontest.Players {
	t.Helper()
	players, _ := setupPerson(t)
	return players
}

// testChecker setupPerson 注入的昵称审核替身;各测试可设置拒绝词或错误。
var testChecker *persontest.FakeContentChecker

func setupPerson(t *testing.T) (*persontest.Players, *persontest.Friends) {
	t.Helper()
	ctx := context.Background()
	players := persontest.NewPlayers()
	friends := persontest.NewFriends()
	testChecker = persontest.NewFakeContentChecker()
	personimpl.Init(persontest.NewFakeWechat(), players, persontest.NewSessions(), persontest.NewLimiter(), friends,
		personimpl.Options{AppID: "wx_app", SessionTTL: time.Hour, LoginRateLimit: 10, LoginRateWindow: time.Minute,
			FriendTTL: time.Hour, MaxFriends: 100, ContentChecker: testChecker})
	for _, id := range []string{testUserID, unnamedUser} {
		if _, err := players.UpsertOnLogin(ctx, id, "wx_app", "openid-"+id, 1); err != nil {
			t.Fatalf("seed player: %v", err)
		}
	}
	if _, err := players.UpdateProfile(ctx, testUserID, personvo.Profile{Nickname: testNickname}, 2); err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	if _, err := players.SetLocation(ctx, testUserID, testLocation, 3); err != nil {
		t.Fatalf("seed location: %v", err)
	}
	return players, friends
}

var (
	testRuns *runtest.Runs
	runSeq   int
)

func initRank(fake *fakeStorage) {
	impl.Init(fake, 100, 10)
	Init(100_000, false, "")
	testRuns = runtest.NewRuns()
	runimpl.Init(testRuns, runtest.NewLimiter(), runimpl.Options{TicketTTL: time.Hour, StartLimit: 1000, StartWindow: time.Hour})
}

// newRun 为 user 签发一张对局票。
func newRun(user string) string {
	runSeq++
	id := fmt.Sprintf("%032x", runSeq)
	testRuns.Data[id] = &runentity.Run{ID: id, UserID: user}
	return id
}

func validUploadReq() *dto.UploadScoreRequest {
	return validUploadReqFor(testUserID)
}

func validUploadReqFor(user string) *dto.UploadScoreRequest {
	return &dto.UploadScoreRequest{
		RunId:            newRun(user),
		Stage:            12,
		StageCultivation: "3400",
		TotalCultivation: "98000",
	}
}

func TestUploadScoreValidationErrors(t *testing.T) {
	initRank(&fakeStorage{})
	setupPlayers(t)

	tests := []struct {
		name   string
		mutate func(r *dto.UploadScoreRequest)
	}{
		{"zero stage", func(r *dto.UploadScoreRequest) { r.Stage = 0 }},
		{"stage above max", func(r *dto.UploadScoreRequest) { r.Stage = 100_001 }},
		{"missing stage cultivation", func(r *dto.UploadScoreRequest) { r.StageCultivation = "" }},
		{"negative", func(r *dto.UploadScoreRequest) { r.TotalCultivation = "-5" }},
		{"plus sign", func(r *dto.UploadScoreRequest) { r.TotalCultivation = "+98000" }},
		{"fraction", func(r *dto.UploadScoreRequest) { r.StageCultivation = "1.5" }},
		{"js scientific notation", func(r *dto.UploadScoreRequest) { r.TotalCultivation = "9.31009731811524e+23" }},
		{"exponent", func(r *dto.UploadScoreRequest) { r.TotalCultivation = "1e21" }},
		{"leading zero", func(r *dto.UploadScoreRequest) { r.StageCultivation = "03400" }},
		{"whitespace", func(r *dto.UploadScoreRequest) { r.TotalCultivation = " 98000" }},
		{"fullwidth digits", func(r *dto.UploadScoreRequest) { r.TotalCultivation = "９８０００" }},
		{"too many digits", func(r *dto.UploadScoreRequest) {
			r.TotalCultivation = strings.Repeat("9", vo.DefaultCultivationDigits+1)
		}},
		{"total below last", func(r *dto.UploadScoreRequest) { r.TotalCultivation = "3399" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validUploadReq()
			tt.mutate(req)
			if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", req); !errors.Is(err, ErrInvalidParam) {
				t.Errorf("err = %v, want ErrInvalidParam", err)
			}
		})
	}
	if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", nil); !errors.Is(err, ErrInvalidParam) {
		t.Errorf("nil request: err = %v, want ErrInvalidParam", err)
	}
	// 修为为 0 合法
	req := validUploadReq()
	req.StageCultivation, req.TotalCultivation = "0", "0"
	if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", req); err != nil {
		t.Errorf("zero cultivation should be valid: %v", err)
	}
}

func TestUploadScoreKeepsBigCultivationExact(t *testing.T) {
	maxDigits := "1" + strings.Repeat("0", vo.DefaultCultivationDigits-1)
	tests := []struct{ last, total string }{
		{"9007199254740992", "9007199254740993"}, // 2^53 相邻值
		{"931009731811524", "123456789012345678901234567890"},
		{"9223372036854775808", "18446744073709551616"}, // 超过 int64 / uint64
		{"1", maxDigits},
	}
	for _, tt := range tests {
		t.Run(tt.total[:8], func(t *testing.T) {
			fake := &fakeStorage{uploadUpdated: true}
			initRank(fake)
			setupPlayers(t)
			req := validUploadReq()
			req.StageCultivation, req.TotalCultivation = tt.last, tt.total
			if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", req); err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if string(fake.gotScore.StageCultivation) != tt.last || string(fake.gotScore.TotalCultivation) != tt.total {
				t.Errorf("parsed = %+v", fake.gotScore)
			}
		})
	}
}

func TestUploadScoreJSONRejectsNumericCultivation(t *testing.T) {
	var req dto.UploadScoreRequest
	for _, body := range []string{
		`{"stage_cultivation":3400,"total_cultivation":"98000"}`,
		`{"stage_cultivation":"3400","total_cultivation":9007199254740993}`,
	} {
		if err := json.Unmarshal([]byte(body), &req); err == nil {
			t.Errorf("numeric cultivation must not decode: %s", body)
		}
	}
}

func TestUploadScoreUsesAuthenticatedIdentityAndServerNickname(t *testing.T) {
	best := vo.Score{Stage: 20, StageCultivation: "1", TotalCultivation: vo.Cultivation("2" + strings.Repeat("0", 30))}
	fake := &fakeStorage{uploadUpdated: false, uploadBest: best}
	initRank(fake)
	setupPlayers(t)

	resp, err := UploadScore(context.Background(), testUserID, "203.0.113.9", validUploadReq())
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if resp.Updated || resp.Best == nil || resp.Best.Stage != 20 || resp.Best.StageCultivation != "1" ||
		resp.Best.TotalCultivation != "2"+strings.Repeat("0", 30) {
		t.Errorf("resp = %+v / best %+v", resp, resp.Best)
	}
	if fake.gotScore != (vo.Score{Stage: 12, StageCultivation: "3400", TotalCultivation: "98000"}) ||
		fake.gotUser.UserId != testUserID || fake.gotUser.UserName != testNickname ||
		*fake.gotLocation != (vo.Location{Province: "浙江省", City: "杭州市"}) ||
		fake.gotIP != "203.0.113.9" {
		t.Errorf("storage received: score=%+v user=%+v loc=%+v", fake.gotScore, fake.gotUser, fake.gotLocation)
	}
}

func TestUploadScoreUnnamedPlayerUsesDefaultNickname(t *testing.T) {
	fake := &fakeStorage{uploadUpdated: true}
	initRank(fake)
	setupPlayers(t)
	if _, err := UploadScore(context.Background(), unnamedUser, "203.0.113.9", validUploadReqFor(unnamedUser)); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if fake.gotUser.UserName != "无名" {
		t.Errorf("user name = %q, want 无名", fake.gotUser.UserName)
	}
}

func TestUploadScoreWithoutSavedLocationOnlyEntersGlobal(t *testing.T) {
	fake := &fakeStorage{uploadUpdated: true}
	initRank(fake)
	setupPlayers(t)
	if _, err := UploadScore(context.Background(), unnamedUser, "203.0.113.9", validUploadReqFor(unnamedUser)); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if *fake.gotLocation != (vo.Location{}) {
		t.Errorf("location = %+v, want empty", fake.gotLocation)
	}
}

func TestUploadScoreFollowsLatestSavedLocation(t *testing.T) {
	fake := &fakeStorage{uploadUpdated: true}
	initRank(fake)
	players := setupPlayers(t)
	ctx := context.Background()
	if _, err := players.SetLocation(ctx, testUserID, personvo.Location{Province: "北京市", City: "北京市"}, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", validUploadReq()); err != nil {
		t.Fatal(err)
	}
	if *fake.gotLocation != (vo.Location{Province: "北京市", City: "北京市"}) {
		t.Errorf("location = %+v, want the re-resolved one", fake.gotLocation)
	}
	if _, err := players.ClearLocation(ctx, testUserID, 11); err != nil {
		t.Fatal(err)
	}
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", validUploadReq()); err != nil {
		t.Fatal(err)
	}
	if *fake.gotLocation != (vo.Location{}) {
		t.Errorf("location after clear = %+v, want empty", fake.gotLocation)
	}
}

func TestUploadScoreUnknownPlayerIsUnauthenticated(t *testing.T) {
	fake := &fakeStorage{}
	initRank(fake)
	setupPlayers(t)
	if _, err := UploadScore(context.Background(), "wx_ghost", "203.0.113.9", validUploadReqFor("wx_ghost")); !errors.Is(err, application.ErrUnauthenticated) {
		t.Fatalf("err = %v, want ErrUnauthenticated", err)
	}
	if fake.gotUser != nil {
		t.Error("score must not be written for an unknown player")
	}
}

func TestUploadScoreInternalErrorIsNotInvalidParam(t *testing.T) {
	initRank(&fakeStorage{uploadErr: errors.New("redis down")})
	setupPlayers(t)
	_, err := UploadScore(context.Background(), testUserID, "203.0.113.9", validUploadReq())
	if err == nil || errors.Is(err, ErrInvalidParam) {
		t.Errorf("err = %v, want internal error (not ErrInvalidParam)", err)
	}
}

func TestUploadScoreWithProfileSavesBeforeRanking(t *testing.T) {
	fake := &fakeStorage{uploadUpdated: true}
	initRank(fake)
	players := setupPlayers(t)

	req := validUploadReqFor(unnamedUser)
	req.Profile = &dto.ProfileDto{Nickname: "新昵称🎴", AvatarUrl: "https://thirdwx.qlogo.cn/n/132"}
	if _, err := UploadScore(context.Background(), unnamedUser, "203.0.113.9", req); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if fake.gotUser.UserName != "新昵称🎴" {
		t.Errorf("rank name = %q, want the submitted profile nickname", fake.gotUser.UserName)
	}
	saved, _ := players.Get(context.Background(), unnamedUser)
	if saved.Profile.Nickname != "新昵称🎴" || saved.Profile.AvatarURL != "https://thirdwx.qlogo.cn/n/132" {
		t.Errorf("profile not saved: %+v", saved.Profile)
	}
	updates := players.Updates
	if _, err := UploadScore(context.Background(), unnamedUser, "203.0.113.9", req); err != nil {
		t.Fatalf("repeat upload: %v", err)
	}
	if players.Updates != updates {
		t.Error("identical profile must not create a new revision")
	}
}

func TestUploadScoreInvalidProfileRejectsWholeRequest(t *testing.T) {
	fake := &fakeStorage{}
	initRank(fake)
	players := setupPlayers(t)

	req := validUploadReq()
	req.Profile = &dto.ProfileDto{Nickname: "x", AvatarUrl: "http://insecure.example/a.png"}
	if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", req); !errors.Is(err, application.ErrInvalidProfile) {
		t.Fatalf("err = %v, want ErrInvalidProfile", err)
	}
	if fake.gotUser != nil {
		t.Error("score must not be written when profile is invalid")
	}
	req = validUploadReq()
	req.Stage = 0
	req.Profile = &dto.ProfileDto{Nickname: "不该保存"}
	if _, err := UploadScore(context.Background(), testUserID, "203.0.113.9", req); !errors.Is(err, ErrInvalidParam) {
		t.Fatalf("err = %v, want ErrInvalidParam", err)
	}
	if p, _ := players.Get(context.Background(), testUserID); p.Profile.Nickname != testNickname {
		t.Errorf("profile saved despite invalid score: %+v", p.Profile)
	}
}

func TestUploadScoreRunTicketRules(t *testing.T) {
	fake := &fakeStorage{uploadUpdated: true, uploadBest: vo.Score{Stage: 12, StageCultivation: "3400", TotalCultivation: "98000"}}
	initRank(fake)
	setupPlayers(t)
	ctx := context.Background()

	// 首次成功;相同成绩重试仍成功;换成绩 409
	req := validUploadReq()
	if resp, err := UploadScore(ctx, testUserID, "203.0.113.9", req); err != nil || !resp.Updated {
		t.Fatalf("upload = (%+v, %v)", resp, err)
	}
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", req); err != nil {
		t.Errorf("retry with the same score should succeed: %v", err)
	}
	changed := *req
	changed.Stage = 13
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", &changed); !errors.Is(err, runapp.ErrRunConflict) {
		t.Errorf("different score for the same run err = %v, want ErrRunConflict", err)
	}

	// 别人的票、伪造的票、缺少 run_id
	others := validUploadReqFor(unnamedUser)
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", others); !errors.Is(err, runapp.ErrRunNotFound) {
		t.Errorf("another player's run err = %v", err)
	}
	forged := validUploadReq()
	forged.RunId = fmt.Sprintf("%032x", 999999)
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", forged); !errors.Is(err, runapp.ErrRunNotFound) {
		t.Errorf("unknown run err = %v", err)
	}
	missing := validUploadReq()
	missing.RunId = ""
	if _, err := UploadScore(ctx, testUserID, "203.0.113.9", missing); !errors.Is(err, ErrInvalidParam) {
		t.Errorf("missing run_id err = %v", err)
	}
}

func TestUploadScoreRoutesByTicketMode(t *testing.T) {
	dreamBest := vo.Score{Seed: "梦蝶 1", Stage: 12, StageCultivation: "9007199254740993", TotalCultivation: "19007199254740993"}
	fake := &fakeStorage{uploadUpdated: true, uploadBest: vo.Score{Stage: 40, StageCultivation: "1", TotalCultivation: "1"},
		dreamUpdated: false, dreamBest: dreamBest}
	initRank(fake)
	setupPlayers(t)
	ctx := context.Background()

	// 梦蝶票据:只进冥榜,返回冥榜最佳
	req := validUploadReq()
	testRuns.Data[req.RunId].Mode = runentity.ModeDream
	testRuns.Data[req.RunId].Seed = "梦蝶 1"
	resp, err := UploadScore(ctx, testUserID, "203.0.113.9", req)
	if err != nil {
		t.Fatalf("dream upload: %v", err)
	}
	if !resp.Ranked || resp.Leaderboard != dto.LeaderboardDream || resp.Updated || resp.Best == nil ||
		resp.Best.Stage != 12 || resp.Best.StageCultivation != "9007199254740993" {
		t.Errorf("dream resp = %+v best %+v", resp, resp.Best)
	}
	if fake.dreamCalls != 1 || fake.gotLocation != nil || fake.gotDreamScore.Seed != "梦蝶 1" || fake.gotIP != "203.0.113.9" {
		t.Errorf("dream storage call = %d loc %+v score %+v", fake.dreamCalls, fake.gotLocation, fake.gotDreamScore)
	}

	// 普通票据(含无 mode 的旧票据):只进普通榜
	resp, err = UploadScore(ctx, testUserID, "203.0.113.9", validUploadReq())
	if err != nil || !resp.Ranked || resp.Leaderboard != dto.LeaderboardGlobal || !resp.Updated || resp.Best.Stage != 40 {
		t.Fatalf("ranked resp = %+v, %v", resp, err)
	}
	if fake.dreamCalls != 1 || fake.gotLocation == nil {
		t.Errorf("ranked upload went to dream board: %d", fake.dreamCalls)
	}
}
