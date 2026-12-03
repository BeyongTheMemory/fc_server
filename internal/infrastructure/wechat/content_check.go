package wechat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"fc_server/internal/domain/person/provider"
)

const (
	gameMsgSecCheckPath = "/wxa/game/content_spam/msg_sec_check"
	opGameMsgSecCheck   = "game_msg_sec_check"

	msgSecCheckVersion      = 2
	msgSecCheckSceneProfile = 1 // 资料;随成绩上报的昵称也属于资料

	suggestPass   = "pass"
	suggestRisky  = "risky"
	suggestReview = "review"

	maxTraceIDLength = 64
)

// gameMsgSecCheck 需要区别处理的错误码。
const (
	errCodeSystemBusy        = -1
	errCodeInvalidCredential = 40001
	errCodeInvalidToken      = 40014
	errCodeTokenExpired      = 42001
	errCodeDailyQuota        = 45009
	errCodeAPIFreqLimit      = 45011
)

// ContentChecker 调用微信小游戏文本内容安全识别(gameMsgSecCheck,specs/007 REQ-002)。
// 请求 URL 携带 access_token,因此本类型返回的错误从不包含原始 *url.Error、URL、昵称、
// openid 或上游原始报文;诊断只使用 errcode 与 trace_id。
type ContentChecker struct {
	baseURL      string
	http         *http.Client
	checkTimeout time.Duration
	tokens       *tokenSource
}

var _ provider.ContentChecker = (*ContentChecker)(nil)

// NewContentChecker tokenTimeout 为单次获取接口凭据的超时;checkTimeout 为单次审核请求的超时
// (微信建议 1 秒)。两者都同时受调用方 ctx 的取消与时限约束。
func NewContentChecker(appID, appSecret string, tokenTimeout, checkTimeout time.Duration) *ContentChecker {
	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &ContentChecker{
		baseURL:      defaultBaseURL,
		http:         httpClient,
		checkTimeout: checkTimeout,
		tokens: &tokenSource{
			appID:     appID,
			appSecret: appSecret,
			baseURL:   defaultBaseURL,
			http:      httpClient,
			timeout:   tokenTimeout,
			now:       time.Now,
		},
	}
}

type msgSecCheckRequest struct {
	OpenID  string `json:"openid"`
	Version int    `json:"version"`
	Scene   int    `json:"scene"`
	Content string `json:"content"`
}

// msgSecCheckResponse errcode 用指针区分"缺失"与 0:缺失不能放行。
type msgSecCheckResponse struct {
	ErrCode *int   `json:"errcode"`
	TraceID string `json:"trace_id"`
	Result  *struct {
		Suggest string `json:"suggest"`
	} `json:"result"`
}

func (c *ContentChecker) CheckNickname(ctx context.Context, openID, nickname string) error {
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, c.checkTimeout)
	defer cancel()

	r, err := c.post(ctx, token, msgSecCheckRequest{
		OpenID:  openID,
		Version: msgSecCheckVersion,
		Scene:   msgSecCheckSceneProfile,
		Content: nickname,
	})
	if err != nil {
		return err
	}
	traceID := sanitizeTraceID(r.TraceID)
	fail := func(kind error, errCode int, detail string) error {
		if traceID != "" {
			detail += " trace_id=" + traceID
		}
		return &provider.UpstreamError{Op: opGameMsgSecCheck, Kind: kind, ErrCode: errCode, Detail: detail}
	}
	if r.ErrCode == nil {
		return fail(provider.ErrUpstream, 0, "missing errcode")
	}
	if code := *r.ErrCode; code != 0 {
		switch code {
		case errCodeInvalidCredential, errCodeInvalidToken, errCodeTokenExpired:
			// 平台侧凭据失效:丢弃缓存,下次请求重新获取;不影响玩家登录态。
			c.tokens.Invalidate(token)
			return fail(provider.ErrUpstream, code, "invalid access token")
		case errCodeSystemBusy, errCodeDailyQuota, errCodeAPIFreqLimit:
			return fail(provider.ErrContentCheckUnavailable, code, "")
		default:
			return fail(provider.ErrUpstream, code, "")
		}
	}
	if r.Result == nil {
		return fail(provider.ErrUpstream, 0, "missing result")
	}
	switch r.Result.Suggest {
	case suggestPass:
		return nil
	case suggestRisky:
		return fail(provider.ErrContentRejected, 0, "suggest=risky")
	case suggestReview:
		// review 不是放行结论,且重试结果不变:与 risky 一样让玩家改名(偏离 spec 原文的 502,经确认)。
		return fail(provider.ErrContentRejected, 0, "suggest=review")
	default:
		// 空值或未知取值都不是放行结论。
		return fail(provider.ErrUpstream, 0, "unknown suggest")
	}
}

func (c *ContentChecker) post(ctx context.Context, token string, payload msgSecCheckRequest) (*msgSecCheckResponse, error) {
	upstream := func(detail string) error {
		return &provider.UpstreamError{Op: opGameMsgSecCheck, Kind: provider.ErrUpstream, Detail: detail}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, upstream("build request")
	}
	endpoint := c.baseURL + gameMsgSecCheckPath + "?" + url.Values{"access_token": {token}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, upstream("build request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, transportErrorOp(opGameMsgSecCheck, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, upstream(fmt.Sprintf("http status %d", resp.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, transportErrorOp(opGameMsgSecCheck, err)
	}
	if len(raw) > maxResponseBytes {
		return nil, upstream("response too large")
	}
	var r msgSecCheckResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, upstream("invalid json response")
	}
	return &r, nil
}

// sanitizeTraceID 只保留短的 [A-Za-z0-9_-] trace_id,避免把任意上游内容写进日志。
func sanitizeTraceID(id string) string {
	if len(id) > maxTraceIDLength {
		return ""
	}
	for _, r := range id {
		if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return ""
		}
	}
	return id
}
