package wechat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"fc_server/internal/domain/person/provider"
)

const (
	stableTokenPath = "/cgi-bin/stable_token"
	opStableToken   = "stable_token"
	// 到期前预留的刷新余量,上限 maxTokenRefreshMargin,且不超过有效期的十分之一。
	maxTokenRefreshMargin = time.Minute
)

// tokenSource 获取并缓存小游戏的稳定版接口调用凭据(getStableAccessToken)。
// 凭据按 expires_in 复用;并发的获取请求合并为一次上游调用。access_token 只在本包内使用,
// 不写日志、不出现在返回的错误中。
type tokenSource struct {
	appID     string
	appSecret string
	baseURL   string
	http      *http.Client
	timeout   time.Duration // 单次取凭据的上游超时,与调用方的请求时限无关
	now       func() time.Time

	mu        sync.Mutex
	token     string
	expiresAt time.Time
	inflight  *tokenCall
}

type tokenCall struct {
	done  chan struct{}
	token string
	err   error
}

type stableTokenRequest struct {
	GrantType    string `json:"grant_type"`
	AppID        string `json:"appid"`
	Secret       string `json:"secret"`
	ForceRefresh bool   `json:"force_refresh"`
}

type stableTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
	ErrCode     int    `json:"errcode"`
}

// Token 返回有效的 access_token。已有获取在进行时等待它完成;调用方的 ctx 结束时立即返回,
// 但不取消共享的上游请求,其结果仍会被缓存给后续请求使用。
func (s *tokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.token != "" && s.now().Before(s.expiresAt) {
		token := s.token
		s.mu.Unlock()
		return token, nil
	}
	call := s.inflight
	if call == nil {
		call = &tokenCall{done: make(chan struct{})}
		s.inflight = call
		// 共享请求脱离单个调用方的取消,只受自身超时约束。
		go s.fetch(context.WithoutCancel(ctx), call)
	}
	s.mu.Unlock()

	select {
	case <-call.done:
		return call.token, call.err
	case <-ctx.Done():
		return "", transportErrorOp(opStableToken, ctx.Err())
	}
}

// Invalidate 丢弃已知失效的凭据;只有缓存仍是该凭据时才清除,避免误删已刷新的新凭据。
func (s *tokenSource) Invalidate(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token == token {
		s.token, s.expiresAt = "", time.Time{}
	}
}

func (s *tokenSource) fetch(ctx context.Context, call *tokenCall) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	start := s.now()
	token, ttl, err := s.request(ctx)

	s.mu.Lock()
	if err == nil {
		s.token, s.expiresAt = token, start.Add(ttl-refreshMargin(ttl))
	}
	s.inflight = nil
	s.mu.Unlock()

	call.token, call.err = token, err
	close(call.done)
}

func refreshMargin(ttl time.Duration) time.Duration {
	return min(maxTokenRefreshMargin, ttl/10)
}

func (s *tokenSource) request(ctx context.Context) (string, time.Duration, error) {
	upstream := func(detail string) error {
		return &provider.UpstreamError{Op: opStableToken, Kind: provider.ErrUpstream, Detail: detail}
	}
	body, err := json.Marshal(stableTokenRequest{GrantType: "client_credential", AppID: s.appID, Secret: s.appSecret})
	if err != nil {
		return "", 0, upstream("build request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+stableTokenPath, bytes.NewReader(body))
	if err != nil {
		return "", 0, upstream("build request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", 0, transportErrorOp(opStableToken, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", 0, upstream(fmt.Sprintf("http status %d", resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return "", 0, transportErrorOp(opStableToken, err)
	}
	if len(raw) > maxResponseBytes {
		return "", 0, upstream("response too large")
	}
	var r stableTokenResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", 0, upstream("invalid json response")
	}
	if r.ErrCode != 0 {
		// 凭据获取失败(含 AppSecret 错误)一律按上游错误处理,不影响玩家的登录态。
		return "", 0, &provider.UpstreamError{Op: opStableToken, Kind: provider.ErrUpstream, ErrCode: r.ErrCode}
	}
	if r.AccessToken == "" || r.ExpiresIn <= 0 {
		return "", 0, upstream("missing access_token or expires_in")
	}
	return r.AccessToken, time.Duration(r.ExpiresIn) * time.Second, nil
}
