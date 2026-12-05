package wechat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fc_server/internal/domain/person/provider"
)

const (
	testOpenID   = "openid-player-a"
	testNickname = "违规道号"
	testToken    = "ACCESS_TOKEN_VALUE"
)

// fakeWechatAPI 模拟 stable_token 与 gameMsgSecCheck 两个接口。
type fakeWechatAPI struct {
	t           *testing.T
	tokenCalls  atomic.Int32
	checkCalls  atomic.Int32
	tokenBody   func(n int32) string
	tokenStatus func(n int32) int // 非 nil 且返回非 0 时作为 stable_token 的 HTTP 状态码
	checkBody   string
	checkStatus int
	checkDelay  time.Duration
	tokenDelay  time.Duration

	mu        sync.Mutex
	lastCheck map[string]any
	lastToken string
}

func newFakeWechatAPI(t *testing.T) *fakeWechatAPI {
	return &fakeWechatAPI{
		t:         t,
		tokenBody: func(int32) string { return `{"access_token":"` + testToken + `","expires_in":7200}` },
		checkBody: `{"errcode":0,"errmsg":"ok","trace_id":"trace-1","result":{"suggest":"pass","label":100}}`,
	}
}

func (f *fakeWechatAPI) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case stableTokenPath:
		n := f.tokenCalls.Add(1)
		var body stableTokenRequest
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil ||
			body.GrantType != "client_credential" || body.AppID != testAppID || body.Secret != testSecret || body.ForceRefresh {
			f.t.Errorf("unexpected stable_token request: %s %+v", r.Method, body)
		}
		if f.tokenDelay > 0 {
			time.Sleep(f.tokenDelay)
		}
		if f.tokenStatus != nil {
			if status := f.tokenStatus(n); status != 0 {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "<html>502 Bad Gateway</html>")
				return
			}
		}
		_, _ = io.WriteString(w, f.tokenBody(n))
	case gameMsgSecCheckPath:
		f.checkCalls.Add(1)
		var body map[string]any
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
			f.t.Errorf("unexpected check request: %s", r.Method)
		}
		f.mu.Lock()
		f.lastCheck, f.lastToken = body, r.URL.Query().Get("access_token")
		f.mu.Unlock()
		if f.checkDelay > 0 {
			select {
			case <-time.After(f.checkDelay):
			case <-r.Context().Done():
				return
			}
		}
		if f.checkStatus != 0 {
			w.WriteHeader(f.checkStatus)
		}
		_, _ = io.WriteString(w, f.checkBody)
	default:
		f.t.Errorf("unexpected path %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func newTestChecker(t *testing.T, api *fakeWechatAPI) *ContentChecker {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	t.Cleanup(srv.Close)
	c := NewContentChecker(testAppID, testSecret, time.Second, 200*time.Millisecond)
	c.baseURL, c.tokens.baseURL = srv.URL, srv.URL
	return c
}

// assertNoLeak 错误文本不得包含昵称、openid、AppSecret、access_token 或带凭据的 URL。
func assertNoLeak(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		return
	}
	for _, s := range []string{testSecret, testToken, testNickname, testOpenID, "access_token=", "http://127.0.0.1"} {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error text leaks %q: %v", s, err)
		}
	}
}

func TestContentCheckPassSendsSpecParameters(t *testing.T) {
	api := newFakeWechatAPI(t)
	c := newTestChecker(t, api)
	if err := c.CheckNickname(context.Background(), testOpenID, testNickname); err != nil {
		t.Fatalf("CheckNickname: %v", err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.lastToken != testToken {
		t.Errorf("access_token = %q", api.lastToken)
	}
	// JSON 数字解码为 float64:version 与 scene 必须是数字而不是字符串
	if api.lastCheck["openid"] != testOpenID || api.lastCheck["content"] != testNickname ||
		api.lastCheck["version"] != float64(2) || api.lastCheck["scene"] != float64(1) || len(api.lastCheck) != 4 {
		t.Errorf("check body = %v", api.lastCheck)
	}
}

func TestContentCheckVerdicts(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"risky", 0, `{"errcode":0,"trace_id":"t1","result":{"suggest":"risky","label":20001}}`, provider.ErrContentRejected},
		{"risky with star replacement still rejected", 0,
			`{"errcode":0,"result":{"suggest":"risky","label":20001},"detail":[{"strategy":"content_model","replace_keyword":"**"}]}`,
			provider.ErrContentRejected},
		{"review is rejected", 0, `{"errcode":0,"result":{"suggest":"review"}}`, provider.ErrContentRejected},
		{"unknown suggest", 0, `{"errcode":0,"result":{"suggest":"maybe"}}`, provider.ErrUpstream},
		{"empty suggest", 0, `{"errcode":0,"result":{}}`, provider.ErrUpstream},
		{"missing result", 0, `{"errcode":0,"errmsg":"ok"}`, provider.ErrUpstream},
		{"missing errcode", 0, `{"result":{"suggest":"pass"}}`, provider.ErrUpstream},
		{"null errcode", 0, `{"errcode":null,"result":{"suggest":"pass"}}`, provider.ErrUpstream},
		{"nonzero errcode with pass", 0, `{"errcode":40003,"result":{"suggest":"pass"}}`, provider.ErrUpstream},
		{"unparseable", 0, `not json ` + testNickname, provider.ErrUpstream},
		{"http 200 empty body", 0, ``, provider.ErrUpstream},
		{"http 500", http.StatusInternalServerError, `{"errcode":0,"result":{"suggest":"pass"}}`, provider.ErrUpstream},
		{"daily quota", 0, `{"errcode":45009,"errmsg":"reach max api daily quota limit"}`, provider.ErrContentCheckUnavailable},
		{"frequency limit", 0, `{"errcode":45011}`, provider.ErrContentCheckUnavailable},
		{"system busy", 0, `{"errcode":-1}`, provider.ErrContentCheckUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeWechatAPI(t)
			api.checkStatus, api.checkBody = tt.status, tt.body
			err := newTestChecker(t, api).CheckNickname(context.Background(), testOpenID, testNickname)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			assertNoLeak(t, err)
		})
	}
}

func TestContentCheckErrorCarriesDiagnostics(t *testing.T) {
	api := newFakeWechatAPI(t)
	api.checkBody = `{"errcode":45009,"trace_id":"abc-123"}`
	err := newTestChecker(t, api).CheckNickname(context.Background(), testOpenID, testNickname)
	if err == nil || !strings.Contains(err.Error(), "errcode=45009") || !strings.Contains(err.Error(), "trace_id=abc-123") {
		t.Errorf("err = %v, want errcode and trace_id for diagnosis", err)
	}
	// 非法 trace_id 不写入错误文本
	api.checkBody = `{"errcode":45009,"trace_id":"<` + testNickname + `>"}`
	err = newTestChecker(t, api).CheckNickname(context.Background(), testOpenID, testNickname)
	assertNoLeak(t, err)
}

func TestContentCheckTimeout(t *testing.T) {
	api := newFakeWechatAPI(t)
	api.checkDelay = time.Second // 超过 200ms 审核超时
	start := time.Now()
	err := newTestChecker(t, api).CheckNickname(context.Background(), testOpenID, testNickname)
	if !errors.Is(err, provider.ErrUpstreamTimeout) {
		t.Fatalf("err = %v, want ErrUpstreamTimeout", err)
	}
	if time.Since(start) > 800*time.Millisecond {
		t.Errorf("check did not respect its timeout: %v", time.Since(start))
	}
	assertNoLeak(t, err)
}

func TestContentCheckRespectsCallerDeadline(t *testing.T) {
	api := newFakeWechatAPI(t)
	api.tokenDelay = 500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := newTestChecker(t, api).CheckNickname(ctx, testOpenID, testNickname)
	if !errors.Is(err, provider.ErrUpstreamTimeout) {
		t.Fatalf("err = %v, want ErrUpstreamTimeout", err)
	}
	if api.checkCalls.Load() != 0 {
		t.Error("check must not be called without a token")
	}
}

func TestContentCheckTokenFailures(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"bad secret", `{"errcode":40125,"errmsg":"invalid appsecret"}`},
		{"missing token", `{"expires_in":7200}`},
		{"missing expiry", `{"access_token":"x"}`},
		{"not json", `<html>`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeWechatAPI(t)
			api.tokenBody = func(int32) string { return tt.body }
			err := newTestChecker(t, api).CheckNickname(context.Background(), testOpenID, testNickname)
			if !errors.Is(err, provider.ErrUpstream) || errors.Is(err, provider.ErrInvalidCode) {
				t.Fatalf("err = %v, want ErrUpstream (never a login error)", err)
			}
			if api.checkCalls.Load() != 0 {
				t.Error("check must not be called when the token fetch fails")
			}
			if n := api.tokenCalls.Load(); n != 1 {
				t.Errorf("token calls = %d, want 1 (permanent failures are not retried)", n)
			}
			assertNoLeak(t, err)
		})
	}
}

// 线上曾出现 stable_token 偶发 HTTP 502:临时故障应在一次请求内重试成功,而不是直接返回 502。
func TestContentCheckTokenRetriesTransientFailures(t *testing.T) {
	tests := []struct {
		name   string
		status func(n int32) int
		body   func(n int32) string
	}{
		{"http 502 once", func(n int32) int {
			if n == 1 {
				return http.StatusBadGateway
			}
			return 0
		}, nil},
		{"http 503 twice", func(n int32) int {
			if n <= 2 {
				return http.StatusServiceUnavailable
			}
			return 0
		}, nil},
		{"system busy once", nil, func(n int32) string {
			if n == 1 {
				return `{"errcode":-1,"errmsg":"system error"}`
			}
			return `{"access_token":"` + testToken + `","expires_in":7200}`
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeWechatAPI(t)
			api.tokenStatus = tt.status
			if tt.body != nil {
				api.tokenBody = tt.body
			}
			if err := newTestChecker(t, api).CheckNickname(context.Background(), testOpenID, "好名字"); err != nil {
				t.Fatalf("err = %v, want success after retry", err)
			}
			if api.checkCalls.Load() != 1 {
				t.Errorf("check calls = %d, want 1", api.checkCalls.Load())
			}
		})
	}
}

func TestContentCheckTokenGivesUpAfterMaxAttempts(t *testing.T) {
	api := newFakeWechatAPI(t)
	api.tokenStatus = func(int32) int { return http.StatusBadGateway }
	err := newTestChecker(t, api).CheckNickname(context.Background(), testOpenID, testNickname)
	if !errors.Is(err, provider.ErrUpstream) || !strings.Contains(err.Error(), "http status 502") {
		t.Fatalf("err = %v, want ErrUpstream with http status 502", err)
	}
	if n := api.tokenCalls.Load(); n != tokenFetchAttempts {
		t.Errorf("token calls = %d, want %d", n, tokenFetchAttempts)
	}
	if api.checkCalls.Load() != 0 {
		t.Error("check must not be called without a token")
	}
	assertNoLeak(t, err)
}

// 提前刷新失败时,在微信给出的真正过期时刻之前沿用旧凭据;过期后不再沿用。
func TestContentCheckKeepsUnexpiredTokenWhenRefreshFails(t *testing.T) {
	api := newFakeWechatAPI(t)
	c := newTestChecker(t, api)
	clock := time.Unix(1_800_000_000, 0)
	var clockMu sync.Mutex
	c.tokens.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	advance := func(d time.Duration) { clockMu.Lock(); clock = clock.Add(d); clockMu.Unlock() }
	ctx := context.Background()

	if err := c.CheckNickname(ctx, testOpenID, "好名字"); err != nil {
		t.Fatal(err)
	}
	api.tokenStatus = func(int32) int { return http.StatusBadGateway }

	advance(7200*time.Second - 30*time.Second) // 进入刷新余量,旧凭据仍有效
	if err := c.CheckNickname(ctx, testOpenID, "好名字"); err != nil {
		t.Fatalf("err = %v, want the unexpired token to be reused", err)
	}
	api.mu.Lock()
	lastToken := api.lastToken
	api.mu.Unlock()
	if lastToken != testToken {
		t.Errorf("check used token %q, want the cached one", lastToken)
	}
	if n := api.tokenCalls.Load(); n != 1+tokenFetchAttempts {
		t.Errorf("token calls = %d, want a refresh attempt", n)
	}

	advance(time.Minute) // 已真正过期
	if err := c.CheckNickname(ctx, testOpenID, "好名字"); !errors.Is(err, provider.ErrUpstream) {
		t.Fatalf("err = %v, want ErrUpstream once the token has expired", err)
	}
}

func TestContentCheckReusesTokenAndRefreshesAfterInvalidCredential(t *testing.T) {
	api := newFakeWechatAPI(t)
	api.tokenBody = func(n int32) string {
		if n == 1 {
			return `{"access_token":"` + testToken + `","expires_in":7200}`
		}
		return `{"access_token":"fresh-token","expires_in":7200}`
	}
	c := newTestChecker(t, api)
	ctx := context.Background()
	for range 3 {
		if err := c.CheckNickname(ctx, testOpenID, "好名字"); err != nil {
			t.Fatal(err)
		}
	}
	if n := api.tokenCalls.Load(); n != 1 {
		t.Fatalf("token fetched %d times, want reuse until expiry", n)
	}

	api.checkBody = `{"errcode":40001,"errmsg":"invalid credential"}`
	err := c.CheckNickname(ctx, testOpenID, "好名字")
	if !errors.Is(err, provider.ErrUpstream) {
		t.Fatalf("invalid credential err = %v, want ErrUpstream", err)
	}
	assertNoLeak(t, err)

	api.checkBody = `{"errcode":0,"result":{"suggest":"pass"}}`
	if err := c.CheckNickname(ctx, testOpenID, "好名字"); err != nil {
		t.Fatal(err)
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.tokenCalls.Load() != 2 || api.lastToken != "fresh-token" {
		t.Errorf("token calls = %d, last token = %q; want a refetch after invalid credential", api.tokenCalls.Load(), api.lastToken)
	}
}

func TestContentCheckTokenExpiresAndConcurrentFetchesMerge(t *testing.T) {
	api := newFakeWechatAPI(t)
	api.tokenDelay = 50 * time.Millisecond
	c := newTestChecker(t, api)
	clock := time.Unix(1_800_000_000, 0)
	var clockMu sync.Mutex
	c.tokens.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }

	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.CheckNickname(context.Background(), testOpenID, "好名字"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := api.tokenCalls.Load(); n != 1 {
		t.Fatalf("concurrent token fetches = %d, want 1", n)
	}

	clockMu.Lock()
	clock = clock.Add(7200*time.Second - 30*time.Second) // 进入到期前的刷新余量
	clockMu.Unlock()
	if err := c.CheckNickname(context.Background(), testOpenID, "好名字"); err != nil {
		t.Fatal(err)
	}
	if n := api.tokenCalls.Load(); n != 2 {
		t.Errorf("token calls after expiry = %d, want 2", n)
	}
}
