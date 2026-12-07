package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"fc_server/internal/config"
	achievementimpl "fc_server/internal/domain/achievement/application/impl"
	achievemententity "fc_server/internal/domain/achievement/entity"
	daofriendimpl "fc_server/internal/domain/daofriend/application/impl"
	"fc_server/internal/domain/daofriend/daofriendtest"
	personimpl "fc_server/internal/domain/person/application/impl"
	"fc_server/internal/domain/person/entity"
	personvo "fc_server/internal/domain/person/entity/vo"
	"fc_server/internal/domain/person/persontest"
	"fc_server/internal/domain/person/provider"
	"fc_server/internal/domain/rank/application/impl"
	rankentity "fc_server/internal/domain/rank/entity"
	"fc_server/internal/domain/rank/entity/vo"
	rankrepo "fc_server/internal/domain/rank/repository"
	recordimpl "fc_server/internal/domain/record/application/impl"
	recordentity "fc_server/internal/domain/record/entity"
	recordrepo "fc_server/internal/domain/record/repository"
	runimpl "fc_server/internal/domain/run/application/impl"
	"fc_server/internal/domain/run/runtest"
	"fc_server/internal/infrastructure/repository_impl"
	"fc_server/internal/processor"
	"fc_server/internal/util"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const testAppID = "wx_app_test"

type fakeRankStorage struct {
	best      map[string]vo.Score
	dreamBest map[string]vo.Score
	names     map[string]string
	ips       map[string]string
	locs      map[string]vo.Location   // 每个玩家最近一次上报时服务端使用的地区
	boards    []*rankentity.RankResult // 依次作为 GetBoards 前几个榜单的结果
	gotUserId string
}

func (f *fakeRankStorage) UploadBest(_ context.Context, loc *vo.Location, user *vo.UserInfo, score vo.Score, clientIP string) (bool, vo.Score, error) {
	if f.best == nil {
		f.best, f.names, f.ips, f.locs = map[string]vo.Score{}, map[string]string{}, map[string]string{}, map[string]vo.Location{}
	}
	f.locs[user.UserId] = *loc
	f.names[user.UserId] = user.UserName
	f.ips[user.UserId] = clientIP
	if cur, ok := f.best[user.UserId]; ok && cur.Compare(score) >= 0 {
		return false, cur, nil
	}
	f.best[user.UserId] = score
	return true, score, nil
}

func (f *fakeRankStorage) UploadDreamBest(_ context.Context, user *vo.UserInfo, score vo.Score, _ string) (bool, vo.Score, error) {
	if f.dreamBest == nil {
		f.dreamBest = map[string]vo.Score{}
	}
	if cur, ok := f.dreamBest[user.UserId]; ok && cur.Compare(score) >= 0 {
		return false, cur, nil
	}
	f.dreamBest[user.UserId] = score
	return true, score, nil
}

func (f *fakeRankStorage) CountMembers(_ context.Context, refs []rankrepo.BoardRef) ([]int64, error) {
	return make([]int64, len(refs)), nil
}

func (f *fakeRankStorage) GetBoards(_ context.Context, refs []rankrepo.BoardRef, userId string, _ int) ([]*rankentity.RankResult, error) {
	f.gotUserId = userId
	out := make([]*rankentity.RankResult, len(refs))
	for i, r := range refs {
		if i < len(f.boards) {
			out[i] = f.boards[i]
			continue
		}
		loc := r.Location
		if loc == nil {
			loc = &vo.Location{}
		}
		out[i] = rankentity.NewRankResult(r.Level.GetLocationValue(loc), r.Level)
		out[i].Window = r.Window
	}
	return out, nil
}

func (f *fakeRankStorage) GetMemberBests(_ context.Context, _ string, _ []string) ([]*vo.ScoreMeta, error) {
	return nil, nil
}

type fakeRecordQueue struct {
	records []*recordentity.GameRecord
	err     error
}

func (q *fakeRecordQueue) Append(_ context.Context, r *recordentity.GameRecord) error {
	if q.err != nil {
		return q.err
	}
	q.records = append(q.records, r)
	return nil
}

// fakeHistoryStore 按 GameHistoryStore 语义的内存实现:同对局 ID 相同摘要幂等、不同摘要冲突,
// List 按保存逆序(新→旧)返回。
type fakeHistoryStore struct {
	saved []*recordentity.GameHistoryRecord
	err   error
}

func (f *fakeHistoryStore) Save(_ context.Context, r *recordentity.GameHistoryRecord) (*recordentity.GameHistoryRecord, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	for _, cur := range f.saved {
		if cur.UserID == r.UserID && cur.Summary.ClientRunID == r.Summary.ClientRunID {
			if cur.Summary == r.Summary {
				return cur, true, nil
			}
			return nil, false, recordrepo.ErrHistoryConflict
		}
	}
	f.saved = append(f.saved, r)
	return r, false, nil
}

func (f *fakeHistoryStore) List(_ context.Context, userID string, cursor *recordentity.HistoryCursor, limit int) ([]*recordentity.GameHistoryRecord, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	out := []*recordentity.GameHistoryRecord{}
	hasMore := false
	passed := cursor == nil
	for i := len(f.saved) - 1; i >= 0; i-- {
		r := f.saved[i]
		if r.UserID != userID {
			continue
		}
		if !passed {
			if r.ID == cursor.RecordID {
				passed = true
			}
			continue
		}
		if len(out) >= limit {
			hasMore = true
			break
		}
		out = append(out, r)
	}
	return out, hasMore, nil
}

type fakeAchievements struct {
	data map[string]*achievemententity.Achievement
	err  error
}

func (f *fakeAchievements) Unlock(_ context.Context, a *achievemententity.Achievement) (*achievemententity.Achievement, bool, error) {
	if f.err != nil {
		return nil, false, f.err
	}
	key := a.UserID + "/" + a.AchievementID
	if cur, ok := f.data[key]; ok {
		return cur, false, nil
	}
	f.data[key] = a
	return a, true, nil
}

// fakeAchievementStats 内存中的达成率快照;CountStats 返回 counted,并记录调用次数。
// 后台刷新在其他 goroutine 中运行,字段访问需加锁。
type fakeAchievementStats struct {
	mu      sync.Mutex
	snap    *achievemententity.Stats
	counted achievemententity.Stats
	counts  int
	err     error
}

func (f *fakeAchievementStats) LoadStats(context.Context) (*achievemententity.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, f.err
}

func (f *fakeAchievementStats) SaveStats(_ context.Context, s *achievemententity.Stats) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snap = s
	return nil
}

func (f *fakeAchievementStats) CountStats(context.Context) (*achievemententity.Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.counts++
	c := f.counted
	return &c, nil
}

// eventually 轮询 cond 直到为真(后台刷新完成),超时则失败。
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *fakeAchievementStats) AcquireStatsLock(context.Context, string, time.Duration) (bool, error) {
	return true, nil
}

func (f *fakeAchievementStats) ReleaseStatsLock(context.Context, string) error { return nil }

type harness struct {
	router   *gin.Engine
	wechat   *persontest.FakeWechat
	players  *persontest.Players
	sessions *persontest.Sessions
	limiter  *persontest.Limiter
	friends  *persontest.Friends
	locator  *persontest.FakeLocationResolver
	checker  *persontest.FakeContentChecker
	rank     *fakeRankStorage
	records  *fakeRecordQueue
	history  *fakeHistoryStore
	achieved *fakeAchievements
	stats    *fakeAchievementStats
	runs     *runtest.Runs
	invites  *daofriendtest.InviteCodes
	daoPairs *daofriendtest.Relations
	logs     *observer.ObservedLogs
}

func setup(t *testing.T, cfg *config.Config) *harness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	core, logs := observer.New(zapcore.DebugLevel)
	util.SetLogger(zap.New(core))

	h := &harness{
		wechat:   persontest.NewFakeWechat(),
		players:  persontest.NewPlayers(),
		sessions: persontest.NewSessions(),
		limiter:  persontest.NewLimiter(),
		friends:  persontest.NewFriends(),
		locator:  &persontest.FakeLocationResolver{Location: personvo.Location{Province: "浙江省", City: "杭州市"}},
		checker:  persontest.NewFakeContentChecker(),
		rank:     &fakeRankStorage{},
		records:  &fakeRecordQueue{},
		history:  &fakeHistoryStore{},
		achieved: &fakeAchievements{data: map[string]*achievemententity.Achievement{}},
		stats:    &fakeAchievementStats{},
		runs:     runtest.NewRuns(),
		invites:  daofriendtest.NewInviteCodes(),
		daoPairs: daofriendtest.NewRelations(),
		logs:     logs,
	}
	h.wechat.OpenIDs["code-a"] = "openid-a"
	h.wechat.OpenIDs["code-a2"] = "openid-a"
	h.wechat.OpenIDs["code-b"] = "openid-b"
	personimpl.Init(h.wechat, h.players, h.sessions, h.limiter, h.friends, personimpl.Options{
		AppID: testAppID, SessionTTL: time.Hour, LoginRateLimit: 5, LoginRateWindow: time.Minute,
		FriendTTL: time.Hour, MaxFriends: 100, ContentChecker: h.checker,
		LocationResolver: h.locator, LocationRateLimit: 5, LocationRateWindow: time.Minute, LocationQPS: 100, LocationDailyLimit: 1000,
	})
	impl.Init(h.rank, 100, 10)
	recordimpl.Init(h.records, h.history)
	achievementimpl.Init(h.achieved, h.stats, nil)
	runimpl.Init(h.runs, runtest.NewLimiter(), runimpl.Options{TicketTTL: time.Hour, StartLimit: 100, StartWindow: time.Hour})
	daofriendimpl.Init(h.invites, h.daoPairs, daofriendtest.NewLimiter(), daofriendimpl.Options{BindLimit: 100, BindWindow: time.Hour})
	processor.Init(100_000, false, "")
	if cfg == nil {
		cfg = &config.Config{}
	}
	h.router = newRouter(cfg)
	return h
}

// tryStartRun 领取一张普通局对局票,失败(如 token 无效)时返回空串。
func (h *harness) tryStartRun(token string) string {
	req := httptest.NewRequest(http.MethodPost, "/runs/start", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	var env struct {
		Data struct {
			RunId string `json:"run_id"`
		} `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &env) != nil {
		return ""
	}
	return env.Data.RunId
}

func (h *harness) do(t *testing.T, method, path, token, body string, headers ...string) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	// 和真实客户端一样:未指定 run_id 的成绩上报先开一局普通局(规则本身由 TestRun* 显式覆盖)
	if path == "/upload_score" && token != "" && strings.HasPrefix(body, "{") && !strings.Contains(body, `"run_id"`) {
		runField := `"run_id":"` + h.tryStartRun(token) + `"`
		if body == "{}" {
			body = "{" + runField + "}"
		} else {
			body = "{" + runField + "," + body[1:]
		}
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	envelope := map[string]interface{}{}
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("response is not JSON: %v (%s)", err, w.Body.String())
		}
	}
	return w, envelope
}

// login 登录并返回 token 与 user_id。
func (h *harness) login(t *testing.T, code string) (string, string) {
	t.Helper()
	w, env := h.do(t, http.MethodPost, "/auth/wechat", "", fmt.Sprintf(`{"code":%q}`, code))
	if w.Code != http.StatusOK {
		t.Fatalf("login(%s) status = %d body = %s", code, w.Code, w.Body.String())
	}
	data := env["data"].(map[string]interface{})
	user := data["user"].(map[string]interface{})
	return data["token"].(string), user["user_id"].(string)
}

func assertEnvelope(t *testing.T, w *httptest.ResponseRecorder, env map[string]interface{}, status int) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("http status = %d, want %d (body %s)", w.Code, status, w.Body.String())
	}
	if code, _ := env["code"].(float64); int(code) != status {
		t.Errorf("envelope code = %v, want %d", env["code"], status)
	}
}

const (
	uploadBody  = `{"stage":12,"stage_cultivation":"3400","total_cultivation":"98000"}`
	resolveBody = `{"latitude":30.274085,"longitude":120.155070,"coordinate_type":"gcj02"}`
)

// board 取 fetch_rank 响应中某类榜单的某个窗口,例如 board(t, env, "global", "all")。
func board(t *testing.T, env map[string]interface{}, kind, window string) map[string]interface{} {
	t.Helper()
	set, ok := env["data"].(map[string]interface{})[kind].(map[string]interface{})
	if !ok {
		t.Fatalf("%s boards missing: %v", kind, env["data"])
	}
	b, ok := set[window].(map[string]interface{})
	if !ok {
		t.Fatalf("%s.%s missing: %v", kind, window, set)
	}
	return b
}

func entries(b map[string]interface{}) []map[string]interface{} {
	var out []map[string]interface{}
	for _, e := range b["score_meta_list"].([]interface{}) {
		out = append(out, e.(map[string]interface{}))
	}
	return out
}

func TestWechatLoginSuccess(t *testing.T) {
	h := setup(t, nil)
	w, env := h.do(t, http.MethodPost, "/auth/wechat", "", `{"code":"code-a"}`)
	assertEnvelope(t, w, env, http.StatusOK)

	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	data := env["data"].(map[string]interface{})
	user := data["user"].(map[string]interface{})
	if user["user_id"] != entity.PlayerID(testAppID, "openid-a") || user["nickname"] != "无名" || user["avatar_url"] != "" {
		t.Errorf("user = %v", user)
	}
	if tok, _ := data["token"].(string); len(tok) < 43 {
		t.Errorf("token = %q", tok)
	}
	if exp, _ := data["expires_at"].(float64); int64(exp) <= time.Now().Unix() {
		t.Errorf("expires_at = %v, want future unix seconds", data["expires_at"])
	}
	body := w.Body.String()
	for _, leak := range []string{"openid", "session_key", "appid"} {
		if strings.Contains(body, leak) {
			t.Errorf("login response leaks %q: %s", leak, body)
		}
	}
}

func TestRepeatedLoginSameUserAcrossDevices(t *testing.T) {
	h := setup(t, nil)
	tokA1, idA1 := h.login(t, "code-a")
	tokA2, idA2 := h.login(t, "code-a2")
	_, idB := h.login(t, "code-b")
	if idA1 != idA2 || idA1 == idB {
		t.Fatalf("ids: a1=%s a2=%s b=%s", idA1, idA2, idB)
	}
	for _, tok := range []string{tokA1, tokA2} {
		w, env := h.do(t, http.MethodGet, "/users/me", tok, "")
		assertEnvelope(t, w, env, http.StatusOK)
	}
}

func TestLoginErrorMapping(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		err    error
		status int
	}{
		{"missing code", `{}`, nil, http.StatusBadRequest},
		{"malformed json", `{"code":`, nil, http.StatusBadRequest},
		{"unknown code", `{"code":"bogus"}`, nil, http.StatusUnauthorized},
		{"risk blocked", `{"code":"code-a"}`, &provider.UpstreamError{Kind: provider.ErrRiskBlocked, ErrCode: 40226}, http.StatusForbidden},
		{"wechat rate limit", `{"code":"code-a"}`, &provider.UpstreamError{Kind: provider.ErrRateLimited, ErrCode: 45011}, http.StatusTooManyRequests},
		{"bad secret", `{"code":"code-a"}`, &provider.UpstreamError{Kind: provider.ErrUpstream, ErrCode: 40125}, http.StatusBadGateway},
		{"timeout", `{"code":"code-a"}`, &provider.UpstreamError{Kind: provider.ErrUpstreamTimeout}, http.StatusGatewayTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := setup(t, nil)
			h.wechat.Err = tt.err
			w, env := h.do(t, http.MethodPost, "/auth/wechat", "", tt.body)
			assertEnvelope(t, w, env, tt.status)
			if env["data"] != nil {
				t.Errorf("data = %v, want null on error", env["data"])
			}
			if strings.Contains(env["msg"].(string), "errcode") {
				t.Errorf("msg leaks upstream detail: %q", env["msg"])
			}
		})
	}
}

func TestLoginStorageDownReturns503WithoutToken(t *testing.T) {
	h := setup(t, nil)
	h.sessions.Err = errors.New("dial tcp 127.0.0.1:6379: connection refused")
	w, env := h.do(t, http.MethodPost, "/auth/wechat", "", `{"code":"code-a"}`)
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)
	if env["msg"] != "service unavailable" || env["data"] != nil {
		t.Errorf("envelope = %v", env)
	}
}

func TestLoginRateLimitUsesDirectClientIP(t *testing.T) {
	h := setup(t, nil)
	for i := 0; i < 5; i++ {
		// 未配置可信代理时,伪造的 X-Forwarded-For 不能绕开限流
		w, env := h.do(t, http.MethodPost, "/auth/wechat", "", `{"code":"code-a"}`, "X-Forwarded-For", fmt.Sprintf("10.0.0.%d", i))
		assertEnvelope(t, w, env, http.StatusOK)
	}
	w, env := h.do(t, http.MethodPost, "/auth/wechat", "", `{"code":"code-a"}`, "X-Forwarded-For", "10.9.9.9")
	assertEnvelope(t, w, env, http.StatusTooManyRequests)
	if len(h.limiter.Counts) != 1 {
		t.Errorf("limiter keys = %v, want a single direct-IP key", h.limiter.Counts)
	}
}

func TestLoginRateLimitHonorsConfiguredProxy(t *testing.T) {
	h := setup(t, &config.Config{TrustedProxies: []string{"192.0.2.0/24"}})
	h.do(t, http.MethodPost, "/auth/wechat", "", `{"code":"code-a"}`, "X-Forwarded-For", "203.0.113.7")
	if _, ok := h.limiter.Counts["login:203.0.113.7"]; !ok {
		t.Errorf("limiter keys = %v, want forwarded client IP from trusted proxy", h.limiter.Counts)
	}
}

func TestProtectedEndpointsRequireToken(t *testing.T) {
	h := setup(t, nil)
	routes := []struct{ method, path, body string }{
		{http.MethodPost, "/upload_score", uploadBody},
		{http.MethodPost, "/fetch_rank", `{}`},
		{http.MethodGet, "/users/me", ""},
		{http.MethodPatch, "/users/me/profile", `{"nickname":"x"}`},
		{http.MethodPost, "/auth/logout", ""},
		{http.MethodPost, "/upload_game_record", `{"stage":1}`},
		{http.MethodPost, "/game_records", `{}`},
		{http.MethodGet, "/game_records", ""},
		{http.MethodPost, "/upload_achievement", `{"achievement_id":"a"}`},
		{http.MethodPost, "/achievement_stats", `{"achievement_ids":["a"]}`},
		{http.MethodPost, "/runs/start", ""},
		{http.MethodPost, "/runs/dream/start", `{"seed":"x"}`},
		{http.MethodPost, "/location/resolve", resolveBody},
		{http.MethodGet, "/users/me/location", ""},
		{http.MethodPost, "/users/me/location/clear", ""},
	}
	for _, r := range routes {
		for name, tok := range map[string]string{"missing": "", "forged": "forged-token"} {
			w, env := h.do(t, r.method, r.path, tok, r.body)
			if w.Code != http.StatusUnauthorized || env["code"].(float64) != 401 {
				t.Errorf("%s %s with %s token: status %d", r.method, r.path, name, w.Code)
			}
		}
	}
	if len(h.rank.best) != 0 || len(h.records.records) != 0 {
		t.Error("unauthenticated requests must not reach storage")
	}

	req := httptest.NewRequest(http.MethodGet, "/users/me", nil)
	req.Header.Set("Authorization", "Basic abc")
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("non-bearer scheme status = %d, want 401", w.Code)
	}
}

func TestUploadIgnoresForgedUserIdInBody(t *testing.T) {
	h := setup(t, nil)
	tokA, idA := h.login(t, "code-a")
	_, idB := h.login(t, "code-b")

	forged := fmt.Sprintf(`{"user_id":%q,"user_name":"冒充者","location":{"province":"浙江省"},"stage":50,"stage_cultivation":"0","total_cultivation":"0"}`, idB)
	w, env := h.do(t, http.MethodPost, "/upload_score", tokA, forged)
	assertEnvelope(t, w, env, http.StatusOK)

	if _, ok := h.rank.best[idB]; ok {
		t.Fatal("A's token must not write a score for B")
	}
	if h.rank.best[idA].Stage != 50 || h.rank.names[idA] != "无名" || h.rank.ips[idA] != "192.0.2.1" {
		t.Errorf("score stored as %v / name %q, want A with server nickname", h.rank.best, h.rank.names[idA])
	}
	if h.rank.locs[idA] != (vo.Location{}) {
		t.Errorf("client-supplied location must be ignored, got %+v", h.rank.locs[idA])
	}

	w, env = h.do(t, http.MethodPost, "/fetch_rank", tokA,
		fmt.Sprintf(`{"user_id":%q,"location":{"province":"浙江省"}}`, idB))
	assertEnvelope(t, w, env, http.StatusOK)
	if h.rank.gotUserId != idA {
		t.Errorf("self rank computed for %s, want %s", h.rank.gotUserId, idA)
	}
	if env["data"].(map[string]interface{})["region"] != nil {
		t.Error("client-supplied location must not create a region board")
	}
}

func TestUploadScoreValidationAndEnvelope(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")

	w, env := h.do(t, http.MethodPost, "/upload_score", tok, uploadBody)
	assertEnvelope(t, w, env, http.StatusOK)
	data := env["data"].(map[string]interface{})
	best, _ := data["best"].(map[string]interface{})
	if data["updated"] != true || best["stage"].(float64) != 12 || best["stage_cultivation"] != "3400" ||
		best["total_cultivation"] != "98000" {
		t.Errorf("data = %v (cultivation must be returned as decimal strings)", data)
	}
	// 超过安全整数与 int64 的修为逐位保留
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, `{"stage":40,"stage_cultivation":"9007199254740993","total_cultivation":"123456789012345678901234567890"}`)
	assertEnvelope(t, w, env, http.StatusOK)
	if best := env["data"].(map[string]interface{})["best"].(map[string]interface{}); best["stage_cultivation"] != "9007199254740993" ||
		best["total_cultivation"] != "123456789012345678901234567890" {
		t.Errorf("big best = %v", best)
	}
	// 修为只接受规范十进制字符串
	for _, bad := range []string{
		`{"stage":41,"stage_cultivation":1,"total_cultivation":"1"}`,
		`{"stage":41,"stage_cultivation":"1","total_cultivation":9007199254740993}`,
		`{"stage":41,"stage_cultivation":"1","total_cultivation":"9.31009731811524e+23"}`,
		`{"stage":41,"stage_cultivation":"01","total_cultivation":"1"}`,
		`{"stage":41,"stage_cultivation":"1","total_cultivation":"1` + strings.Repeat("0", 1024) + `"}`,
	} {
		w, env = h.do(t, http.MethodPost, "/upload_score", tok, bad)
		assertEnvelope(t, w, env, http.StatusBadRequest)
	}

	w, env = h.do(t, http.MethodPost, "/upload_score", tok, strings.Replace(uploadBody, `"stage":12`, `"stage":0`, 1))
	assertEnvelope(t, w, env, http.StatusBadRequest)
	// 小数不是合法的整数成绩
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, strings.Replace(uploadBody, `"stage":12`, `"stage":1.5`, 1))
	assertEnvelope(t, w, env, http.StatusBadRequest)
	if env["msg"].(string) == "" {
		t.Error("msg should describe the validation failure")
	}

	w, env = h.do(t, http.MethodPost, "/upload_score", tok, `{"location":`)
	assertEnvelope(t, w, env, http.StatusBadRequest)
}

func TestFetchRankEnvelopeAndPayload(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")
	global := rankentity.NewRankResult("", vo.Nation)
	global.Window = rankentity.WindowAll
	global.SelfRank = 1
	global.SelfScore = vo.Score{Stage: 12, StageCultivation: "3400", TotalCultivation: "98000"}
	global.ScoreMetaList = []*vo.ScoreMeta{
		{UserInfo: &vo.UserInfo{UserId: id, UserName: "阿甘"}, Score: global.SelfScore, CreateTime: 123},
	}
	h.rank.boards = []*rankentity.RankResult{global}
	h.do(t, http.MethodPost, "/location/resolve", tok, resolveBody)

	w, env := h.do(t, http.MethodPost, "/fetch_rank", tok, `{}`)
	assertEnvelope(t, w, env, http.StatusOK)
	data := env["data"].(map[string]interface{})
	if hidden, ok := data["hidden"]; !ok || hidden != false {
		t.Errorf("hidden = %v (present=%v), want explicit false", hidden, ok)
	}
	if data["friend"] != nil {
		t.Errorf("friend must be null before /friends/sync: %v", data["friend"])
	}
	all := board(t, env, "global", "all")
	if all["scope"] != "global" || all["window"] != "all" || all["self_rank"].(float64) != 1 {
		t.Errorf("global all = %v", all)
	}
	if self := all["self_score"].(map[string]interface{}); self["stage"].(float64) != 12 {
		t.Errorf("self_score = %v", self)
	}
	e := entries(all)[0]
	// 榜单里存的是旧名,展示以玩家当前资料为准(尚未授权 → 无名、空头像)
	if e["rank"].(float64) != 1 || e["user_id"] != id || e["user_name"] != "无名" || e["avatar_url"] != "" ||
		e["stage"].(float64) != 12 || e["stage_cultivation"] != "3400" || e["total_cultivation"] != "98000" {
		t.Errorf("entry = %v", e)
	}
	// 城市人数不足(fake 计数为 0)→ 地榜退回玩家保存地区的省份
	if region := board(t, env, "region", "week"); region["scope"] != "province" || region["address"] != "浙江省" || region["self_score"] != nil {
		t.Errorf("region week = %v", region)
	}
	if week := board(t, env, "global", "week"); week["self_rank"].(float64) != 0 || week["self_score"] != nil {
		t.Errorf("empty global week = %v", week)
	}
}

func TestFriendSyncAndFriendBoardFlow(t *testing.T) {
	h := setup(t, nil)
	tokA, idA := h.login(t, "code-a")
	h.wechat.Friends["openid-a"] = []string{"openid-b", "openid-c"}

	body := `{"code":"code-a2","encrypted_data":"ZW5j","iv":"aXY="}`
	w, env := h.do(t, http.MethodPost, "/friends/sync", tokA, body)
	assertEnvelope(t, w, env, http.StatusOK)
	if n := env["data"].(map[string]interface{})["friend_count"].(float64); n != 2 {
		t.Errorf("friend_count = %v, want 2", n)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("friend sync response must be no-store")
	}
	if ids := h.friends.Data[idA]; len(ids) != 2 {
		t.Errorf("stored friends = %v", ids)
	}

	// code 属于另一个微信号 → 400,不覆盖已有好友
	w, env = h.do(t, http.MethodPost, "/friends/sync", tokA, `{"code":"code-b","encrypted_data":"ZW5j","iv":"aXY="}`)
	assertEnvelope(t, w, env, http.StatusBadRequest)
	if len(h.friends.Data[idA]) != 2 {
		t.Error("mismatched sync must not change friends")
	}
	// 解密失败 → 400
	h.wechat.FriendErr = &provider.UpstreamError{Kind: provider.ErrInvalidEncryptedData}
	w, env = h.do(t, http.MethodPost, "/friends/sync", tokA, body)
	assertEnvelope(t, w, env, http.StatusBadRequest)
	h.wechat.FriendErr = nil
	// 过期 code → 401,提示是 code 问题而不是 token 问题
	w, env = h.do(t, http.MethodPost, "/friends/sync", tokA, `{"code":"stale","encrypted_data":"ZW5j","iv":"aXY="}`)
	assertEnvelope(t, w, env, http.StatusUnauthorized)
	if env["msg"] != "invalid or expired login code" {
		t.Errorf("msg = %v", env["msg"])
	}

	// 同步后 fetch_rank 返回人榜
	w, env = h.do(t, http.MethodPost, "/fetch_rank", tokA, `{}`)
	assertEnvelope(t, w, env, http.StatusOK)
	if b := board(t, env, "friend", "all"); b["scope"] != "friend" {
		t.Errorf("friend board = %v", b)
	}
	if env["data"].(map[string]interface{})["region"] != nil {
		t.Error("region must be null without location")
	}
}

func TestFriendSyncBodyLimitIsLarger(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")
	h.wechat.Friends["openid-a"] = []string{"openid-b"}
	// 大于普通接口的 16 KiB 上限,但在好友同步的上限内
	big := `{"code":"code-a2","encrypted_data":"` + strings.Repeat("A", 100<<10) + `","iv":"aXY="}`
	w, env := h.do(t, http.MethodPost, "/friends/sync", tok, big)
	assertEnvelope(t, w, env, http.StatusOK)
	huge := `{"code":"code-a2","encrypted_data":"` + strings.Repeat("A", maxFriendSyncBodyBytes) + `","iv":"aXY="}`
	w, env = h.do(t, http.MethodPost, "/friends/sync", tok, huge)
	assertEnvelope(t, w, env, http.StatusRequestEntityTooLarge)
}

func TestProfileUpdateFlow(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")

	w, env := h.do(t, http.MethodPatch, "/users/me/profile", tok,
		`{"nickname":"阿甘🎴","avatar_url":"https://thirdwx.qlogo.cn/mmopen/a/132"}`)
	assertEnvelope(t, w, env, http.StatusOK)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("profile response must be no-store")
	}
	user := env["data"].(map[string]interface{})
	if user["user_id"] != id || user["nickname"] != "阿甘🎴" || user["avatar_url"] != "https://thirdwx.qlogo.cn/mmopen/a/132" {
		t.Errorf("updated user = %v", user)
	}

	w, env = h.do(t, http.MethodGet, "/users/me", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	if env["data"].(map[string]interface{})["nickname"] != "阿甘🎴" {
		t.Errorf("/users/me = %v", env["data"])
	}

	// 重新登录不覆盖已授权资料;后续成绩使用服务端昵称
	tok2, _ := h.login(t, "code-a2")
	h.do(t, http.MethodPost, "/upload_score", tok2, uploadBody)
	if h.rank.names[id] != "阿甘🎴" {
		t.Errorf("rank name = %q, want server nickname", h.rank.names[id])
	}

	for name, body := range map[string]string{
		"empty nickname": `{"nickname":"","avatar_url":""}`,
		"http avatar":    `{"nickname":"x","avatar_url":"http://thirdwx.qlogo.cn/a"}`,
		"too long":       fmt.Sprintf(`{"nickname":%q}`, strings.Repeat("名", 65)),
	} {
		w, env := h.do(t, http.MethodPatch, "/users/me/profile", tok, body)
		if w.Code != http.StatusBadRequest || env["code"].(float64) != 400 {
			t.Errorf("%s: status = %d", name, w.Code)
		}
	}
}

func TestLogoutRevokesOnlyCurrentToken(t *testing.T) {
	h := setup(t, nil)
	tok1, _ := h.login(t, "code-a")
	tok2, _ := h.login(t, "code-a2")

	w, env := h.do(t, http.MethodPost, "/auth/logout", tok1, "")
	assertEnvelope(t, w, env, http.StatusOK)
	w, env = h.do(t, http.MethodGet, "/users/me", tok1, "")
	assertEnvelope(t, w, env, http.StatusUnauthorized)
	w, env = h.do(t, http.MethodGet, "/users/me", tok2, "")
	assertEnvelope(t, w, env, http.StatusOK)
}

func TestRequestBodyLimit(t *testing.T) {
	h := setup(t, nil)
	big := `{"code":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`
	w, env := h.do(t, http.MethodPost, "/auth/wechat", "", big)
	assertEnvelope(t, w, env, http.StatusRequestEntityTooLarge)
	if h.wechat.Calls != 0 {
		t.Error("oversized request must not reach wechat")
	}
}

func TestCORSPreflightWhitelist(t *testing.T) {
	h := setup(t, &config.Config{CORSAllowOrigins: []string{"http://localhost:7456"}})

	req := httptest.NewRequest(http.MethodOptions, "/users/me/profile", nil)
	req.Header.Set("Origin", "http://localhost:7456")
	req.Header.Set("Access-Control-Request-Method", "PATCH")
	w := httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:7456" ||
		!strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("allowed preflight: status %d headers %v", w.Code, w.Header())
	}

	req = httptest.NewRequest(http.MethodOptions, "/users/me/profile", nil)
	req.Header.Set("Origin", "https://evil.example")
	w = httptest.NewRecorder()
	h.router.ServeHTTP(w, req)
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("unlisted origin got CORS headers: %v", w.Header())
	}
}

func TestLogsContainNoSecretsOrProfileText(t *testing.T) {
	h := setup(t, nil)
	h.wechat.OpenIDs["secret-login-code"] = "openid-secret"
	tok, _ := h.login(t, "secret-login-code")
	h.do(t, http.MethodPatch, "/users/me/profile", tok, `{"nickname":"隐私昵称","avatar_url":"https://thirdwx.qlogo.cn/private"}`)
	h.do(t, http.MethodPost, "/upload_score", tok, uploadBody)
	h.do(t, http.MethodGet, "/users/me", "bogus-token-value", "")
	h.wechat.Err = &provider.UpstreamError{Kind: provider.ErrUpstream, ErrCode: 40125}
	h.do(t, http.MethodPost, "/auth/wechat", "", `{"code":"secret-login-code"}`)

	entries := h.logs.All()
	if len(entries) == 0 {
		t.Fatal("expected request logs")
	}
	var dump strings.Builder
	for _, e := range entries {
		dump.WriteString(e.Message)
		for k, v := range e.ContextMap() {
			fmt.Fprintf(&dump, " %s=%v", k, v)
		}
		dump.WriteString("\n")
	}
	logText := dump.String()
	for _, secret := range []string{
		"secret-login-code", tok, "bogus-token-value", "openid-secret", "Bearer",
		"隐私昵称", "thirdwx.qlogo.cn/private", "浙江省",
	} {
		if strings.Contains(logText, secret) {
			t.Errorf("logs leak %q:\n%s", secret, logText)
		}
	}
	if !strings.Contains(logText, "errcode=40125") {
		t.Errorf("upstream failure should be logged with its errcode:\n%s", logText)
	}
}

// 集成测试:真实 Redis 存储 + 假微信,验证完整链路;Redis 不可达时跳过。
// 使用 DB 14:repository_impl 包的测试并行地清空 DB 15。
func TestEndToEndWithRedis(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", DB: 14})
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("redis not available: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	t.Cleanup(func() {
		_ = client.FlushDB(context.Background()).Err()
		_ = client.Close()
	})

	h := setup(t, nil)
	personimpl.Init(h.wechat,
		repository_impl.NewPlayerRedisStorage(client),
		repository_impl.NewSessionRedisStorage(client),
		repository_impl.NewRateLimiterRedis(client),
		repository_impl.NewFriendRedisStorage(client),
		personimpl.Options{AppID: testAppID, SessionTTL: time.Hour, LoginRateLimit: 5, LoginRateWindow: time.Minute,
			FriendTTL: time.Hour, MaxFriends: 100, ContentChecker: h.checker,
			LocationResolver: h.locator, LocationRateLimit: 5, LocationRateWindow: time.Minute, LocationQPS: 100, LocationDailyLimit: 1000})
	impl.Init(repository_impl.NewRankRedisStorage(client), 100, 1)
	runimpl.Init(repository_impl.NewRunRedisStorage(client), repository_impl.NewRateLimiterRedis(client),
		runimpl.Options{TicketTTL: time.Hour, StartLimit: 100, StartWindow: time.Hour})
	daoFriendStorage := repository_impl.NewDaoFriendRedisStorage(client)
	daofriendimpl.Init(daoFriendStorage, daoFriendStorage, repository_impl.NewRateLimiterRedis(client),
		daofriendimpl.Options{BindLimit: 100, BindWindow: time.Hour})

	tok, id := h.login(t, "code-a")
	if n := client.Exists(ctx, "auth:session:"+tok).Val(); n != 0 {
		t.Error("plaintext token must not be a redis key")
	}
	w, env := h.do(t, http.MethodPatch, "/users/me/profile", tok, `{"nickname":"阿甘🎴"}`)
	assertEnvelope(t, w, env, http.StatusOK)
	w, env = h.do(t, http.MethodPost, "/location/resolve", tok, resolveBody)
	assertEnvelope(t, w, env, http.StatusOK)
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, uploadBody)
	assertEnvelope(t, w, env, http.StatusOK)

	w, env = h.do(t, http.MethodPost, "/fetch_rank", tok, `{}`)
	assertEnvelope(t, w, env, http.StatusOK)
	top := board(t, env, "global", "all")
	if e := entries(top)[0]; e["user_id"] != id || e["user_name"] != "阿甘🎴" || e["stage"].(float64) != 12 || top["self_rank"].(float64) != 1 {
		t.Errorf("global top = %v", top)
	}
	// 杭州已有 1 人,达到阈值 1 → 地榜为城市榜
	if r := board(t, env, "region", "all"); r["scope"] != "city" || r["address"] != "杭州市" || r["self_rank"].(float64) != 1 {
		t.Errorf("region all = %v", r)
	}
	if rev := client.HGet(ctx, "player:dirty", id).Val(); rev != "3" {
		t.Errorf("player dirty revision = %q, want 3 (login + profile + location)", rev)
	}
	if vals := client.HMGet(ctx, "player:"+id, "province", "city").Val(); vals[0] != "浙江省" || vals[1] != "杭州市" {
		t.Errorf("saved location = %v", vals)
	}

	tokB, idB := h.login(t, "code-b")
	h.locator.Location = personvo.Location{Province: "上海市", City: "上海市"}
	w, env = h.do(t, http.MethodPost, "/location/resolve", tokB, resolveBody)
	assertEnvelope(t, w, env, http.StatusOK)
	// B 关卡相同但最后一关修为更高 → 排在 A 前面
	w, env = h.do(t, http.MethodPost, "/upload_score", tokB,
		`{"stage":12,"stage_cultivation":"3401","total_cultivation":"3401","profile":{"nickname":"小B","avatar_url":"https://thirdwx.qlogo.cn/b/132"}}`)
	assertEnvelope(t, w, env, http.StatusOK)
	w, env = h.do(t, http.MethodPost, "/fetch_rank", tok, `{}`)
	assertEnvelope(t, w, env, http.StatusOK)
	top = board(t, env, "global", "all")
	first := entries(top)[0]
	if first["user_id"] != idB || first["user_name"] != "小B" || first["avatar_url"] != "https://thirdwx.qlogo.cn/b/132" {
		t.Errorf("B's entry = %v, want nickname and avatar from upload profile", first)
	}
	if top["self_rank"].(float64) != 2 {
		t.Errorf("A self_rank = %v, want 2", top["self_rank"])
	}

	// B 改资料后,无需重新上传,榜单立即显示新昵称
	h.do(t, http.MethodPatch, "/users/me/profile", tokB, `{"nickname":"大B","avatar_url":""}`)
	_, env = h.do(t, http.MethodPost, "/fetch_rank", tok, `{}`)
	first = entries(board(t, env, "global", "all"))[0]
	if first["user_name"] != "大B" || first["avatar_url"] != "" {
		t.Errorf("B's entry after profile change = %v", first)
	}
	// B 不在浙江,地榜只有 A
	if r := entries(board(t, env, "region", "all")); len(r) != 1 || r[0]["user_id"] != id {
		t.Errorf("region entries = %v", r)
	}

	// 人榜:A 同步好友 B 后,好友榜按成绩排序
	h.wechat.Friends["openid-a"] = []string{"openid-b"}
	w, env = h.do(t, http.MethodPost, "/friends/sync", tok, `{"code":"code-a2","encrypted_data":"ZW5j","iv":"aXY="}`)
	assertEnvelope(t, w, env, http.StatusOK)
	_, env = h.do(t, http.MethodPost, "/fetch_rank", tok, `{}`)
	friend := board(t, env, "friend", "week")
	if fe := entries(friend); len(fe) != 2 || fe[0]["user_id"] != idB || fe[1]["user_id"] != id || friend["self_rank"].(float64) != 2 {
		t.Errorf("friend week = %v", friend)
	}

	achievementStorage := repository_impl.NewAchievementRedisStorage(client, 100)
	achievementimpl.Init(achievementStorage, achievementStorage, nil)
	w, env = h.do(t, http.MethodPost, "/upload_achievement", tok, `{"achievement_id":"first_ascension","detail":{"stage":19}}`)
	assertEnvelope(t, w, env, http.StatusOK)
	w, env = h.do(t, http.MethodPost, "/upload_achievement", tok, `{"achievement_id":"first_ascension"}`)
	assertEnvelope(t, w, env, http.StatusOK)
	if env["data"].(map[string]interface{})["newly_unlocked"] != false {
		t.Errorf("repeat unlock = %v", env["data"])
	}
	if q := client.LRange(ctx, "achievement:queue", 0, -1).Val(); len(q) != 1 || !strings.Contains(q[0], `"user_id":"`+id+`"`) ||
		!strings.Contains(q[0], `"detail":{"stage":19}`) {
		t.Errorf("achievement queue = %v", q)
	}
	// 达成率:首次查询触发后台统计;之后从真实 Redis 快照返回两名玩家(A 解锁 first_ascension),
	// first_cultivation 恒为 100%
	statsBody := `{"achievement_ids":["first_ascension","first_cultivation"]}`
	w, env = h.do(t, http.MethodPost, "/achievement_stats", tok, statsBody)
	assertEnvelope(t, w, env, http.StatusOK)
	eventually(t, "stats snapshot", func() bool { return client.Exists(ctx, "achievement:stats:snapshot").Val() == 1 })
	w, env = h.do(t, http.MethodPost, "/achievement_stats", tok, statsBody)
	assertEnvelope(t, w, env, http.StatusOK)
	if b, _ := json.Marshal(env["data"]); string(b) != `{"items":[{"achievement_id":"first_ascension","unlock_rate_pct":50,"unlocked_players":1},`+
		`{"achievement_id":"first_cultivation","unlock_rate_pct":100,"unlocked_players":2}],"total_players":2}` {
		t.Errorf("achievement stats = %s", b)
	}

	recordimpl.Init(repository_impl.NewGameRecordRedisQueue(client, 100), repository_impl.NewGameHistoryRedisStorage(client, 100))
	w, env = h.do(t, http.MethodPost, "/upload_game_record", tok, `{"stage":3,"result":"win"}`)
	assertEnvelope(t, w, env, http.StatusOK)
	queued := client.LRange(ctx, "game_record:queue", 0, -1).Val()
	if len(queued) != 1 || !strings.Contains(queued[0], `"user_id":"`+id+`"`) ||
		!strings.Contains(queued[0], `"data":{"stage":3,"result":"win"}`) {
		t.Errorf("queued records = %v", queued)
	}

	// 结构化历史摘要(specs/006):同一请求重试幂等,并能从 GET /game_records 查询到
	summary := `{"client_run_id":"e2e-run-1","finished_at_ms":1793380000000,"mode":"ranked","outcome":"stopped","stage":12,"stage_name":"大乘 - 圆满","total_cultivation":"864000"}`
	w, env = h.do(t, http.MethodPost, "/game_records", tok, summary)
	assertEnvelope(t, w, env, http.StatusOK)
	historyID := env["data"].(map[string]interface{})["record_id"].(string)
	if env["data"].(map[string]interface{})["duplicate"] != false {
		t.Errorf("first structured upload = %v", env["data"])
	}
	w, env = h.do(t, http.MethodPost, "/game_records", tok, summary)
	assertEnvelope(t, w, env, http.StatusOK)
	if d := env["data"].(map[string]interface{}); d["duplicate"] != true || d["record_id"] != historyID {
		t.Errorf("retried structured upload = %v", d)
	}
	if n := client.LLen(ctx, "game_record:queue").Val(); n != 2 {
		t.Errorf("queue after structured retry = %d, want 2 (legacy + structured)", n)
	}
	w, env = h.do(t, http.MethodGet, "/game_records", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	listData := env["data"].(map[string]interface{})
	history := listData["records"].([]interface{})
	if len(history) != 1 || listData["has_more"] != false || listData["next_cursor"] != nil {
		t.Fatalf("game_records = %v", listData)
	}
	got := history[0].(map[string]interface{})
	if got["record_id"] != historyID || got["client_run_id"] != "e2e-run-1" || got["stage"].(float64) != 12 ||
		got["total_cultivation"] != "864000" || got["stage_name"] != "大乘 - 圆满" {
		t.Errorf("history record = %v", got)
	}

	w, env = h.do(t, http.MethodPost, "/auth/logout", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	w, env = h.do(t, http.MethodGet, "/users/me", tok, "")
	assertEnvelope(t, w, env, http.StatusUnauthorized)
}

func TestLocationRoutes(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")
	location := func(env map[string]interface{}) interface{} { return env["data"].(map[string]interface{})["location"] }

	// 尚未解析:location 与 resolved_at 均为 null,响应不可缓存
	w, env := h.do(t, http.MethodGet, "/users/me/location", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	if d := env["data"].(map[string]interface{}); d["location"] != nil || d["resolved_at"] != nil {
		t.Errorf("empty location = %v", d)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("location response must be no-store")
	}

	for _, bad := range []string{
		`{"latitude":30.2,"longitude":120.1}`,
		`{"latitude":30.2,"longitude":120.1,"coordinate_type":"bd09"}`,
		`{"latitude":91,"longitude":120.1,"coordinate_type":"gcj02"}`,
		`{"latitude":30.2,"longitude":-181,"coordinate_type":"gcj02"}`,
		`{"longitude":120.1,"coordinate_type":"gcj02"}`,
		`{"latitude":"30.2","longitude":120.1,"coordinate_type":"gcj02"}`,
	} {
		w, env = h.do(t, http.MethodPost, "/location/resolve", tok, bad)
		assertEnvelope(t, w, env, http.StatusBadRequest)
	}
	if h.locator.Calls != 0 {
		t.Fatal("invalid requests must not reach the map provider")
	}

	w, env = h.do(t, http.MethodPost, "/location/resolve", tok, resolveBody)
	assertEnvelope(t, w, env, http.StatusOK)
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Error("resolve response must be no-store")
	}
	loc, _ := location(env).(map[string]interface{})
	if loc["province"] != "浙江省" || loc["city"] != "杭州市" || env["data"].(map[string]interface{})["resolved_at"] == nil {
		t.Errorf("resolved = %v", env["data"])
	}
	if c := h.locator.Last; c.Type != "gcj02" || c.Latitude != 30.274085 || c.Longitude != 120.155070 {
		t.Errorf("provider got %+v", c)
	}
	w, env = h.do(t, http.MethodGet, "/users/me/location", tok, "")
	if loc, _ := location(env).(map[string]interface{}); loc["city"] != "杭州市" {
		t.Errorf("saved location = %v", env["data"])
	}
	// 成绩使用服务端保存的地区,忽略请求中的 location
	h.do(t, http.MethodPost, "/upload_score", tok, `{"location":{"province":"上海市"},"stage":3,"stage_cultivation":"1","total_cultivation":"1"}`)
	if h.rank.locs[id] != (vo.Location{Province: "浙江省", City: "杭州市"}) {
		t.Errorf("upload used location %+v", h.rank.locs[id])
	}

	// 解析失败按类别返回,且保留原地区
	for err, status := range map[error]int{
		provider.ErrLocationUnresolvable: http.StatusUnprocessableEntity,
		provider.ErrUpstream:             http.StatusBadGateway,
		provider.ErrUpstreamTimeout:      http.StatusGatewayTimeout,
	} {
		h.locator.Err = fmt.Errorf("reverse geocode: %w", err)
		w, env = h.do(t, http.MethodPost, "/location/resolve", tok, resolveBody)
		assertEnvelope(t, w, env, status)
	}
	h.locator.Err = nil
	if p, _ := h.players.Get(context.Background(), id); p.Location.City != "杭州市" {
		t.Errorf("failed resolve replaced location: %+v", p.Location)
	}
	// 供应商返回不可用的地区(无省份)→ 422
	h.locator.Location = personvo.Location{City: "某市"}
	w, env = h.do(t, http.MethodPost, "/location/resolve", tok, resolveBody)
	assertEnvelope(t, w, env, http.StatusUnprocessableEntity)
	h.locator.Location = personvo.Location{Province: "浙江省", City: "杭州市"}

	// 按玩家限流:每窗口 5 次(前面已调用 5 次)
	w, env = h.do(t, http.MethodPost, "/location/resolve", tok, resolveBody)
	assertEnvelope(t, w, env, http.StatusTooManyRequests)
	if _, ok := h.limiter.Counts["location:"+id]; !ok {
		t.Errorf("limiter keys = %v, want per-player location key", h.limiter.Counts)
	}

	// 清除幂等;之后成绩只进天榜,profile 不受影响
	for i := 0; i < 2; i++ {
		w, env = h.do(t, http.MethodPost, "/users/me/location/clear", tok, "")
		assertEnvelope(t, w, env, http.StatusOK)
		if env["data"] != nil {
			t.Errorf("clear data = %v", env["data"])
		}
	}
	_, env = h.do(t, http.MethodGet, "/users/me/location", tok, "")
	if location(env) != nil {
		t.Errorf("location after clear = %v", env["data"])
	}
	h.do(t, http.MethodPost, "/upload_score", tok, `{"stage":4,"stage_cultivation":"1","total_cultivation":"1"}`)
	if h.rank.locs[id] != (vo.Location{}) {
		t.Errorf("upload after clear used location %+v", h.rank.locs[id])
	}

	// 坐标不得出现在日志中
	for _, entry := range h.logs.All() {
		text := fmt.Sprintf("%s %v", entry.Message, entry.ContextMap())
		if strings.Contains(text, "30.274085") || strings.Contains(text, "120.15507") {
			t.Errorf("log leaks coordinates: %s", text)
		}
	}

	// 未配置地图服务 → 503
	personimpl.Init(h.wechat, h.players, h.sessions, h.limiter, h.friends, personimpl.Options{
		AppID: testAppID, SessionTTL: time.Hour, LoginRateLimit: 100, LoginRateWindow: time.Minute,
		LocationRateLimit: 5, LocationRateWindow: time.Minute, LocationQPS: 100, LocationDailyLimit: 1000,
	})
	tokB, _ := h.login(t, "code-b")
	w, env = h.do(t, http.MethodPost, "/location/resolve", tokB, resolveBody)
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)

	// 地图服务额度用完(全局预算或供应商 120/121)→ 503,提示稍后重试
	h.locator.Err = fmt.Errorf("reverse geocode: %w", provider.ErrLocationBusy)
	personimpl.Init(h.wechat, h.players, h.sessions, h.limiter, h.friends, personimpl.Options{
		AppID: testAppID, SessionTTL: time.Hour, LoginRateLimit: 100, LoginRateWindow: time.Minute,
		LocationResolver: h.locator, LocationRateLimit: 100, LocationRateWindow: time.Minute, LocationQPS: 100, LocationDailyLimit: 1000,
	})
	w, env = h.do(t, http.MethodPost, "/location/resolve", tokB, resolveBody)
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)
	if env["msg"] != "location service is busy, retry later" {
		t.Errorf("busy msg = %v", env["msg"])
	}
}

func TestUploadWithInvalidProfileReturns400(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")
	w, env := h.do(t, http.MethodPost, "/upload_score", tok,
		`{"stage":1,"stage_cultivation":"0","total_cultivation":"0","profile":{"nickname":"","avatar_url":""}}`)
	assertEnvelope(t, w, env, http.StatusBadRequest)
	if _, ok := h.rank.best[id]; ok {
		t.Error("score must not be stored when profile is invalid")
	}
}

func TestUploadGameRecord(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")

	body := "{\n  \"user_id\": \"wx_someone_else\",\n  \"stage\": 3,\n  \"cards\": [\"A\", \"K\"]\n}"
	w, env := h.do(t, http.MethodPost, "/upload_game_record", tok, body)
	assertEnvelope(t, w, env, http.StatusOK)
	data := env["data"].(map[string]interface{})
	recordID, _ := data["record_id"].(string)
	if len(recordID) != 32 {
		t.Errorf("record_id = %q", recordID)
	}
	if at, _ := data["created_at_ms"].(float64); int64(at) < time.Now().Add(-time.Minute).UnixMilli() {
		t.Errorf("created_at_ms = %v", data["created_at_ms"])
	}

	if len(h.records.records) != 1 {
		t.Fatalf("queued = %d, want 1", len(h.records.records))
	}
	r := h.records.records[0]
	// 归属取自 token;body 里的 user_id 只是普通数据
	if r.UserID != id || r.ID != recordID || r.ClientIP != "192.0.2.1" {
		t.Errorf("record owner/id = %s/%s, want %s/%s", r.UserID, r.ID, id, recordID)
	}
	if string(r.Data) != `{"user_id":"wx_someone_else","stage":3,"cards":["A","K"]}` {
		t.Errorf("stored data = %s", r.Data)
	}

	// 同一玩家可以有多条记录
	h.do(t, http.MethodPost, "/upload_game_record", tok, `{"stage":4}`)
	if len(h.records.records) != 2 || h.records.records[1].ID == recordID {
		t.Errorf("second record not appended separately: %+v", h.records.records)
	}
}

func TestUploadGameRecordErrors(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")

	for name, body := range map[string]string{
		"array":   `[1,2,3]`,
		"empty":   ``,
		"invalid": `{"stage":`,
	} {
		w, env := h.do(t, http.MethodPost, "/upload_game_record", tok, body)
		if w.Code != http.StatusBadRequest || env["code"].(float64) != 400 {
			t.Errorf("%s: status = %d", name, w.Code)
		}
	}

	big := `{"pad":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`
	w, env := h.do(t, http.MethodPost, "/upload_game_record", tok, big)
	assertEnvelope(t, w, env, http.StatusRequestEntityTooLarge)

	h.records.err = recordrepo.ErrQueueFull
	w, env = h.do(t, http.MethodPost, "/upload_game_record", tok, `{"stage":1}`)
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)
	if env["msg"] != "service unavailable" {
		t.Errorf("msg = %v", env["msg"])
	}
	if len(h.records.records) != 0 {
		t.Error("nothing should be queued on errors")
	}
}

const historySummaryBody = `{"client_run_id":"run-001","finished_at_ms":1793380000000,"mode":"ranked","outcome":"stopped","stage":12,"stage_name":"大乘 - 圆满","total_cultivation":"864000"}`

func TestUploadGameHistorySummary(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")

	w, env := h.do(t, http.MethodPost, "/game_records", tok, historySummaryBody)
	assertEnvelope(t, w, env, http.StatusOK)
	data := env["data"].(map[string]interface{})
	recordID, _ := data["record_id"].(string)
	if len(recordID) != 32 || data["duplicate"] != false {
		t.Errorf("structured upload = %v", data)
	}
	if len(h.history.saved) != 1 || h.history.saved[0].UserID != id || h.history.saved[0].Summary.ClientRunID != "run-001" {
		t.Fatalf("saved history = %+v", h.history.saved)
	}
	if len(h.records.records) != 0 {
		t.Error("structured summary must not go through the legacy queue path")
	}

	// 相同摘要重试:幂等返回原记录
	w, env = h.do(t, http.MethodPost, "/game_records", tok, historySummaryBody)
	assertEnvelope(t, w, env, http.StatusOK)
	if d := env["data"].(map[string]interface{}); d["duplicate"] != true || d["record_id"] != recordID {
		t.Errorf("duplicate upload = %v", d)
	}
	if len(h.history.saved) != 1 {
		t.Errorf("history after retry = %d records, want 1", len(h.history.saved))
	}

	// 同对局 ID 不同摘要:409 且原记录不变
	conflict := strings.Replace(historySummaryBody, `"stage":12`, `"stage":13`, 1)
	w, env = h.do(t, http.MethodPost, "/game_records", tok, conflict)
	assertEnvelope(t, w, env, http.StatusConflict)
	if len(h.history.saved) != 1 || h.history.saved[0].Summary.Stage != 12 {
		t.Errorf("history after conflict = %+v", h.history.saved)
	}

	// 存储不可用:503
	h.history.err = recordrepo.ErrQueueFull
	w, env = h.do(t, http.MethodPost, "/game_records", tok,
		strings.Replace(historySummaryBody, "run-001", "run-002", 1))
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)

	// 请求体超限:413
	big := strings.Replace(historySummaryBody, `"大乘 - 圆满"`, `"`+strings.Repeat("a", maxRequestBodyBytes)+`"`, 1)
	w, env = h.do(t, http.MethodPost, "/game_records", tok, big)
	assertEnvelope(t, w, env, http.StatusRequestEntityTooLarge)
}

// /upload_game_record 保持 003 语义:即使请求体长得像历史摘要,也只是一条任意 JSON 记录,不进入历史。
func TestUploadGameRecordIgnoresHistoryShape(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")
	for i := 0; i < 2; i++ {
		w, env := h.do(t, http.MethodPost, "/upload_game_record", tok, historySummaryBody)
		assertEnvelope(t, w, env, http.StatusOK)
		if _, ok := env["data"].(map[string]interface{})["duplicate"]; ok {
			t.Errorf("legacy response must not carry duplicate: %v", env["data"])
		}
	}
	if len(h.records.records) != 2 || len(h.history.saved) != 0 {
		t.Errorf("legacy queue = %d, history = %d; want 2/0", len(h.records.records), len(h.history.saved))
	}
	if h.records.records[0].ClientRunID != "" {
		t.Errorf("legacy record must not be tagged with client_run_id: %+v", h.records.records[0])
	}
}

func TestUploadGameHistorySummaryValidation(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")

	for name, body := range map[string]string{
		"null client_run_id": strings.Replace(historySummaryBody, `"run-001"`, `null`, 1),
		"bad run id charset": strings.Replace(historySummaryBody, `"run-001"`, `"run_001"`, 1),
		"missing mode":       strings.Replace(historySummaryBody, `"mode":"ranked",`, ``, 1),
		"bad outcome":        strings.Replace(historySummaryBody, `"stopped"`, `"escaped"`, 1),
		"zero stage":         strings.Replace(historySummaryBody, `"stage":12`, `"stage":0`, 1),
		"float stage":        strings.Replace(historySummaryBody, `"stage":12`, `"stage":1.5`, 1),
		"empty stage_name":   strings.Replace(historySummaryBody, `"大乘 - 圆满"`, `""`, 1),
		"cultivation number": strings.Replace(historySummaryBody, `"864000"`, `864000`, 1),
		"leading zero":       strings.Replace(historySummaryBody, `"864000"`, `"0864000"`, 1),
		"scientific":         strings.Replace(historySummaryBody, `"864000"`, `"8.64e+5"`, 1),
		"unknown field":      strings.Replace(historySummaryBody, `"stage":12`, `"seed":"abc","stage":12`, 1),
	} {
		w, env := h.do(t, http.MethodPost, "/game_records", tok, body)
		if w.Code != http.StatusBadRequest || env["code"].(float64) != 400 {
			t.Errorf("%s: status = %d, body = %v", name, w.Code, env)
		}
	}
	if len(h.history.saved) != 0 || len(h.records.records) != 0 {
		t.Error("nothing should be stored on validation errors")
	}
}

func TestFetchGameRecords(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")
	tokB, _ := h.login(t, "code-b")

	// 空历史:空数组而不是 null
	w, env := h.do(t, http.MethodGet, "/game_records", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	data := env["data"].(map[string]interface{})
	if recs, ok := data["records"].([]interface{}); !ok || len(recs) != 0 || data["has_more"] != false || data["next_cursor"] != nil {
		t.Fatalf("empty history = %v", data)
	}

	for i := 1; i <= 3; i++ {
		body := strings.Replace(historySummaryBody, "run-001", fmt.Sprintf("run-%03d", i), 1)
		w, env = h.do(t, http.MethodPost, "/game_records", tok, body)
		assertEnvelope(t, w, env, http.StatusOK)
	}
	// 另一个账号的记录不能混入
	w, env = h.do(t, http.MethodPost, "/game_records", tokB, strings.Replace(historySummaryBody, "run-001", "run-b", 1))
	assertEnvelope(t, w, env, http.StatusOK)

	// 第一页(新→旧)带游标,第二页收尾
	w, env = h.do(t, http.MethodGet, "/game_records?limit=2", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	data = env["data"].(map[string]interface{})
	page1 := data["records"].([]interface{})
	if len(page1) != 2 || data["has_more"] != true || data["next_cursor"] == nil {
		t.Fatalf("page1 = %v", data)
	}
	if first := page1[0].(map[string]interface{}); first["client_run_id"] != "run-003" {
		t.Errorf("page1 first = %v, want newest (run-003)", first)
	}
	cursor := data["next_cursor"].(string)
	w, env = h.do(t, http.MethodGet, "/game_records?limit=2&cursor="+cursor, tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	data = env["data"].(map[string]interface{})
	page2 := data["records"].([]interface{})
	if len(page2) != 1 || data["has_more"] != false || data["next_cursor"] != nil {
		t.Fatalf("page2 = %v", data)
	}
	if rec := page2[0].(map[string]interface{}); rec["client_run_id"] != "run-001" || rec["user_id"] != nil {
		t.Errorf("page2 record = %v (must be oldest, without user_id)", rec)
	}

	// 参数非法:400;未登录:401;存储不可用:503
	for _, path := range []string{"/game_records?limit=0", "/game_records?limit=51", "/game_records?limit=abc", "/game_records?cursor=%21%21"} {
		if w, _ := h.do(t, http.MethodGet, path, tok, ""); w.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", path, w.Code)
		}
	}
	if w, _ := h.do(t, http.MethodGet, "/game_records", "", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated status = %d, want 401", w.Code)
	}
	h.history.err = errors.New("redis down")
	w, env = h.do(t, http.MethodGet, "/game_records", tok, "")
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)
}

func TestPanicIsLoggedAndReturns500(t *testing.T) {
	h := setup(t, nil)
	h.router.GET("/boom", func(*gin.Context) { panic("kaboom") })

	w, env := h.do(t, http.MethodGet, "/boom", "", "")
	assertEnvelope(t, w, env, http.StatusInternalServerError)
	if env["msg"] != "internal server error" {
		t.Errorf("msg = %v", env["msg"])
	}
	found := false
	for _, e := range h.logs.All() {
		if e.Message == "panic recovered" && e.Level == zapcore.ErrorLevel && e.ContextMap()["panic"] == "kaboom" {
			found = true
		}
	}
	if !found {
		t.Error("panic should be logged at error level")
	}
}

func TestUploadAchievement(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")

	body := `{"achievement_id":"daluo_10","unlocked_at_ms":` + fmt.Sprint(time.Now().Add(-time.Minute).UnixMilli()) +
		`,"detail":{"stage":37,"user_id":"wx_someone_else"}}`
	w, env := h.do(t, http.MethodPost, "/upload_achievement", tok, body)
	assertEnvelope(t, w, env, http.StatusOK)
	data := env["data"].(map[string]interface{})
	if data["achievement_id"] != "daluo_10" || data["newly_unlocked"] != true || data["unlocked_at_ms"].(float64) == 0 {
		t.Errorf("data = %v", data)
	}
	saved := h.achieved.data[id+"/daluo_10"]
	if saved == nil || saved.UserID != id || string(saved.Detail) != `{"stage":37,"user_id":"wx_someone_else"}` || saved.ClientIP != "192.0.2.1" {
		t.Fatalf("saved = %+v (owner must come from token)", saved)
	}
	first := data["unlocked_at_ms"]

	// 重复上传:200,返回首次解锁时间
	w, env = h.do(t, http.MethodPost, "/upload_achievement", tok, `{"achievement_id":"daluo_10"}`)
	assertEnvelope(t, w, env, http.StatusOK)
	data = env["data"].(map[string]interface{})
	if data["newly_unlocked"] != false || data["unlocked_at_ms"] != first {
		t.Errorf("repeat = %v", data)
	}
}

func TestUploadAchievementErrors(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")
	for name, body := range map[string]string{
		"missing id":   `{}`,
		"bad id":       `{"achievement_id":"飞升"}`,
		"detail array": `{"achievement_id":"a","detail":[1]}`,
		"bad time":     `{"achievement_id":"a","unlocked_at_ms":123}`,
		"wrong type":   `{"achievement_id":123}`,
	} {
		w, env := h.do(t, http.MethodPost, "/upload_achievement", tok, body)
		if w.Code != http.StatusBadRequest || env["code"].(float64) != 400 {
			t.Errorf("%s: status = %d", name, w.Code)
		}
	}
	h.achieved.err = errors.New("redis down")
	w, env := h.do(t, http.MethodPost, "/upload_achievement", tok, `{"achievement_id":"a"}`)
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)
	if len(h.achieved.data) != 0 {
		t.Error("nothing should be saved on errors")
	}
}

func TestAchievementStats(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")
	h.stats.counted = achievemententity.Stats{TotalPlayers: 3, Unlocked: map[string]int64{"first_tribulation": 1, "first_cultivation": 2}}
	body := `{"achievement_ids":["first_cultivation","first_tribulation","nobody_yet"]}`

	// 还没有快照:立即返回空结果,统计在后台进行
	w, env := h.do(t, http.MethodPost, "/achievement_stats", tok, body)
	assertEnvelope(t, w, env, http.StatusOK)
	if b, _ := json.Marshal(env["data"]); string(b) != `{"items":[],"total_players":0}` {
		t.Errorf("before snapshot = %s", b)
	}
	eventually(t, "stats snapshot", func() bool { s, _ := h.stats.LoadStats(context.Background()); return s != nil })

	w, env = h.do(t, http.MethodPost, "/achievement_stats", tok, body)
	assertEnvelope(t, w, env, http.StatusOK)
	if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("Cache-Control = %q", cc)
	}
	data := env["data"].(map[string]interface{})
	if data["total_players"].(float64) != 3 {
		t.Errorf("total_players = %v", data["total_players"])
	}
	got := map[string][2]float64{}
	for _, it := range data["items"].([]interface{}) {
		m := it.(map[string]interface{})
		got[m["achievement_id"].(string)] = [2]float64{m["unlocked_players"].(float64), m["unlock_rate_pct"].(float64)}
	}
	want := map[string][2]float64{
		"first_cultivation": {3, 100}, // 初窥天机恒为 100%
		"first_tribulation": {1, 33.3},
		"nobody_yet":        {0, 0},
	}
	if len(got) != len(want) {
		t.Fatalf("items = %v", got)
	}
	for id, v := range want {
		if got[id] != v {
			t.Errorf("%s = %v, want %v", id, got[id], v)
		}
	}

	// 同一天再次查询直接用快照,不重新统计
	w, env = h.do(t, http.MethodPost, "/achievement_stats", tok, `{"achievement_ids":["first_tribulation"]}`)
	assertEnvelope(t, w, env, http.StatusOK)
	h.stats.mu.Lock()
	defer h.stats.mu.Unlock()
	if h.stats.counts != 1 {
		t.Errorf("CountStats called %d times, want 1 per day", h.stats.counts)
	}
}

func TestAchievementStatsErrors(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")
	tooMany := make([]string, 101)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf(`"a%d"`, i)
	}
	for name, body := range map[string]string{
		"missing":   `{}`,
		"empty":     `{"achievement_ids":[]}`,
		"duplicate": `{"achievement_ids":["a","a"]}`,
		"bad id":    `{"achievement_ids":["飞升"]}`,
		"too long":  `{"achievement_ids":["` + strings.Repeat("a", 65) + `"]}`,
		"too many":  `{"achievement_ids":[` + strings.Join(tooMany, ",") + `]}`,
	} {
		w, env := h.do(t, http.MethodPost, "/achievement_stats", tok, body)
		if w.Code != http.StatusBadRequest || env["code"].(float64) != 400 {
			t.Errorf("%s: status = %d", name, w.Code)
		}
	}
	// Redis 读取失败:不把错误给客户端,返回空结果
	h.stats.mu.Lock()
	h.stats.err = errors.New("redis down")
	h.stats.mu.Unlock()
	w, env := h.do(t, http.MethodPost, "/achievement_stats", tok, `{"achievement_ids":["a"]}`)
	assertEnvelope(t, w, env, http.StatusOK)
	if b, _ := json.Marshal(env["data"]); string(b) != `{"items":[],"total_players":0}` {
		t.Errorf("redis down = %s", b)
	}
}

func TestRunStartAndTicketRules(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")
	tokB, _ := h.login(t, "code-b")

	w, env := h.do(t, http.MethodPost, "/runs/start", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	run := env["data"].(map[string]interface{})
	seed, _ := run["seed"].(string)
	if len(seed) != 8 || len(run["run_id"].(string)) != 32 || run["expires_at_ms"].(float64) <= run["started_at_ms"].(float64) {
		t.Fatalf("run = %v", run)
	}
	runID := run["run_id"].(string)

	body := func(runID string, stage int) string {
		return fmt.Sprintf(`{"run_id":%q,"stage":%d,"stage_cultivation":"10","total_cultivation":"100"}`, runID, stage)
	}
	// 首次成功,相同成绩重试成功,换成绩 409
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(runID, 5))
	assertEnvelope(t, w, env, http.StatusOK)
	if d := env["data"].(map[string]interface{}); d["updated"] != true {
		t.Errorf("upload = %v", d)
	}
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(runID, 5))
	assertEnvelope(t, w, env, http.StatusOK)
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(runID, 6))
	assertEnvelope(t, w, env, http.StatusConflict)

	// 别人的票、伪造的票、缺 run_id
	w, env = h.do(t, http.MethodPost, "/upload_score", tokB, body(runID, 5))
	assertEnvelope(t, w, env, http.StatusBadRequest)
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(strings.Repeat("a", 32), 5))
	assertEnvelope(t, w, env, http.StatusBadRequest)
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, `{"run_id":"","stage":5,"stage_cultivation":"1","total_cultivation":"1"}`)
	assertEnvelope(t, w, env, http.StatusBadRequest)
	if h.rank.best[id].Stage != 5 {
		t.Errorf("best stage = %d, want 5", h.rank.best[id].Stage)
	}
}

func TestRunStartRateLimit(t *testing.T) {
	h := setup(t, nil)
	tok, _ := h.login(t, "code-a")
	runimpl.Init(h.runs, runtest.NewLimiter(), runimpl.Options{TicketTTL: time.Hour, StartLimit: 2, StartWindow: time.Hour})
	for i := 0; i < 2; i++ {
		w, env := h.do(t, http.MethodPost, "/runs/start", tok, "")
		assertEnvelope(t, w, env, http.StatusOK)
	}
	w, env := h.do(t, http.MethodPost, "/runs/start", tok, "")
	assertEnvelope(t, w, env, http.StatusTooManyRequests)
}

func TestDreamRunFlow(t *testing.T) {
	h := setup(t, nil)
	tok, id := h.login(t, "code-a")

	// 无效种子 400,不签发票据
	for _, body := range []string{`{}`, `{"seed":"   "}`, `{"seed":"a\u0001b"}`, `{"seed":123}`,
		fmt.Sprintf(`{"seed":%q}`, strings.Repeat("蝶", 129))} {
		w, env := h.do(t, http.MethodPost, "/runs/dream/start", tok, body)
		assertEnvelope(t, w, env, http.StatusBadRequest)
	}
	if len(h.runs.Data) != 0 {
		t.Fatalf("invalid seeds must not issue tickets: %d", len(h.runs.Data))
	}

	w, env := h.do(t, http.MethodPost, "/runs/dream/start", tok, `{"seed":"  梦蝶 000123-X  "}`)
	assertEnvelope(t, w, env, http.StatusOK)
	run := env["data"].(map[string]interface{})
	runID, _ := run["run_id"].(string)
	if run["mode"] != "dream" || run["seed"] != "梦蝶 000123-X" || len(runID) != 32 ||
		run["expires_at_ms"].(float64) <= run["started_at_ms"].(float64) {
		t.Fatalf("dream run = %v", run)
	}
	w, env = h.do(t, http.MethodPost, "/runs/start", tok, "")
	assertEnvelope(t, w, env, http.StatusOK)
	rankedID := env["data"].(map[string]interface{})["run_id"].(string)
	if env["data"].(map[string]interface{})["mode"] != "ranked" {
		t.Errorf("ranked run = %v", env["data"])
	}

	body := func(runID string, stage int) string {
		return fmt.Sprintf(`{"run_id":%q,"stage":%d,"stage_cultivation":"9007199254740993","total_cultivation":"19007199254740993"}`, runID, stage)
	}
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(runID, 12))
	assertEnvelope(t, w, env, http.StatusOK)
	d := env["data"].(map[string]interface{})
	best, _ := d["best"].(map[string]interface{})
	if d["ranked"] != true || d["leaderboard"] != "dream" || d["updated"] != true || best["stage_cultivation"] != "9007199254740993" {
		t.Errorf("dream upload = %v", d)
	}
	if _, ok := h.rank.best[id]; ok {
		t.Error("dream score must not reach the ranked board")
	}
	// 同成绩重传幂等,换成绩 409
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(runID, 12))
	assertEnvelope(t, w, env, http.StatusOK)
	if d := env["data"].(map[string]interface{}); d["updated"] != false || d["leaderboard"] != "dream" || d["best"] == nil {
		t.Errorf("dream replay = %v", d)
	}
	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(runID, 13))
	assertEnvelope(t, w, env, http.StatusConflict)

	w, env = h.do(t, http.MethodPost, "/upload_score", tok, body(rankedID, 3))
	assertEnvelope(t, w, env, http.StatusOK)
	if d := env["data"].(map[string]interface{}); d["ranked"] != true || d["leaderboard"] != "global" {
		t.Errorf("ranked upload = %v", d)
	}
	if h.rank.best[id].Stage != 3 || h.rank.dreamBest[id].Stage != 12 {
		t.Errorf("ranked/dream best = %+v / %+v", h.rank.best[id], h.rank.dreamBest[id])
	}

	w, env = h.do(t, http.MethodPost, "/fetch_rank", tok, `{}`)
	assertEnvelope(t, w, env, http.StatusOK)
	dream, _ := env["data"].(map[string]interface{})["dream"].(map[string]interface{})
	for _, win := range []string{"all", "month", "week"} {
		b, _ := dream[win].(map[string]interface{})
		if b["scope"] != "dream" || b["window"] != win {
			t.Errorf("fetch_rank dream.%s = %v", win, b)
		}
	}
}

// loginInvite 登录并返回 (token, user_id, invite_code)。
func (h *harness) loginInvite(t *testing.T, code string) (string, string, string) {
	t.Helper()
	w, env := h.do(t, http.MethodPost, "/auth/wechat", "", fmt.Sprintf(`{"code":%q}`, code))
	assertEnvelope(t, w, env, http.StatusOK)
	data := env["data"].(map[string]interface{})
	user := data["user"].(map[string]interface{})
	invite, _ := data["invite_code"].(string)
	return data["token"].(string), user["user_id"].(string), invite
}

// bindStatus 调用 POST /dao_friends/bind,返回 data.status。
func (h *harness) bindStatus(t *testing.T, token, inviteCode string) string {
	t.Helper()
	w, env := h.do(t, http.MethodPost, "/dao_friends/bind", token, fmt.Sprintf(`{"invite_code":%q}`, inviteCode))
	assertEnvelope(t, w, env, http.StatusOK)
	status, _ := env["data"].(map[string]interface{})["status"].(string)
	return status
}

// specs/009 联调验收 1–5 的服务端部分。
func daoFriendAcceptance(t *testing.T, h *harness) {
	t.Helper()
	h.wechat.OpenIDs["code-c"] = "openid-c"

	// 1. A 登录两次返回相同邀请码,B 得到不同的码
	tokA, _, inviteA := h.loginInvite(t, "code-a")
	_, _, inviteA2 := h.loginInvite(t, "code-a2")
	tokB, _, inviteB := h.loginInvite(t, "code-b")
	if len(inviteA) != 22 || inviteA != inviteA2 {
		t.Fatalf("A invite codes = %q, %q; want the same 22-char code", inviteA, inviteA2)
	}
	if inviteB == "" || inviteB == inviteA {
		t.Fatalf("B invite code = %q (A %q)", inviteB, inviteA)
	}

	// 2/5. B 点 A 的卡片 → created;重试(响应丢失)→ already_bound;A 点 B 的卡片 → already_bound
	if got := h.bindStatus(t, tokB, inviteA); got != "created" {
		t.Errorf("B binds A = %q, want created", got)
	}
	if got := h.bindStatus(t, tokB, inviteA); got != "already_bound" {
		t.Errorf("B retries = %q, want already_bound", got)
	}
	if got := h.bindStatus(t, tokA, inviteB); got != "already_bound" {
		t.Errorf("A binds B = %q, want already_bound", got)
	}

	// 3. C 点同一张 A 的卡片 → created;C 点 B 自己发的新卡片 → created(绑定到 B)
	tokC, _, _ := h.loginInvite(t, "code-c")
	if got := h.bindStatus(t, tokC, inviteA); got != "created" {
		t.Errorf("C binds A = %q, want created", got)
	}
	if got := h.bindStatus(t, tokC, inviteB); got != "created" {
		t.Errorf("C binds B = %q, want created", got)
	}

	// 4. 打开自己的卡片 → self;格式正确但不存在 → invalid_invite(200);格式错误 → 400;无 token → 401
	if got := h.bindStatus(t, tokA, inviteA); got != "self" {
		t.Errorf("A binds self = %q, want self", got)
	}
	if got := h.bindStatus(t, tokA, "ZZZZZZZZZZZZZZZZZZZZZZ"); got != "invalid_invite" {
		t.Errorf("unknown code = %q, want invalid_invite", got)
	}
	for _, body := range []string{`{"invite_code":"short"}`, `{"invite_code":"has space in the code!!"}`, `{}`, `not json`} {
		w, env := h.do(t, http.MethodPost, "/dao_friends/bind", tokA, body)
		assertEnvelope(t, w, env, http.StatusBadRequest)
	}
	w, env := h.do(t, http.MethodPost, "/dao_friends/bind", "", `{"invite_code":"`+inviteB+`"}`)
	assertEnvelope(t, w, env, http.StatusUnauthorized)
}

func TestDaoFriendBindFlow(t *testing.T) {
	h := setup(t, nil)
	daoFriendAcceptance(t, h)
	if n := h.daoPairs.Len(); n != 3 {
		t.Errorf("relations = %d, want 3 (A-B, A-C, B-C)", n)
	}
}

func TestDaoFriendErrors(t *testing.T) {
	h := setup(t, nil)
	tokA, _, inviteA := h.loginInvite(t, "code-a")
	tokB, _, _ := h.loginInvite(t, "code-b")

	// 存储不可用:绑定 503;登录取不到邀请码也是 503
	h.daoPairs.Err = errors.New("redis down")
	w, env := h.do(t, http.MethodPost, "/dao_friends/bind", tokB, `{"invite_code":"`+inviteA+`"}`)
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)
	h.invites.Err = errors.New("redis down")
	w, env = h.do(t, http.MethodPost, "/auth/wechat", "", `{"code":"code-a"}`)
	assertEnvelope(t, w, env, http.StatusServiceUnavailable)

	// 限流 → 429
	h.invites.Err, h.daoPairs.Err = nil, nil
	daofriendimpl.Init(h.invites, h.daoPairs, daofriendtest.NewLimiter(), daofriendimpl.Options{BindLimit: 1, BindWindow: time.Hour})
	h.bindStatus(t, tokA, inviteA)
	w, env = h.do(t, http.MethodPost, "/dao_friends/bind", tokA, `{"invite_code":"`+inviteA+`"}`)
	assertEnvelope(t, w, env, http.StatusTooManyRequests)
}

// 集成测试:真实 Redis(DB 14)跑完整绑定流程,验证 Lua 脚本与双向写入;Redis 不可达时跳过。
func TestDaoFriendBindFlowWithRedis(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379", DB: 14})
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("redis not available: %v", err)
	}
	if err := client.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	t.Cleanup(func() {
		_ = client.FlushDB(context.Background()).Err()
		_ = client.Close()
	})
	h := setup(t, nil)
	storage := repository_impl.NewDaoFriendRedisStorage(client)
	daofriendimpl.Init(storage, storage, repository_impl.NewRateLimiterRedis(client),
		daofriendimpl.Options{BindLimit: 100, BindWindow: time.Hour})
	daoFriendAcceptance(t, h)

	idA, idB := entity.PlayerID(testAppID, "openid-a"), entity.PlayerID(testAppID, "openid-b")
	friendsA, err := storage.Friends(ctx, idA)
	if err != nil || len(friendsA) != 2 {
		t.Errorf("A friends = %v, %v; want B and C", friendsA, err)
	}
	if _, ok := friendsA[idB]; !ok {
		t.Errorf("A friends %v missing B", friendsA)
	}
	if n := client.HLen(ctx, "dao_friend:pending").Val(); n != 3 {
		t.Errorf("pending relations = %d, want 3", n)
	}
}
