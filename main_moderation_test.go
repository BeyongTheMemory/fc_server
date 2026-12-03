package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"fc_server/internal/domain/person/provider"
)

// specs/007 REQ-003:四类审核结果在两个写入口上的状态码、固定文案与无写入。
func TestNicknameModerationErrorsOnBothEndpoints(t *testing.T) {
	cases := []struct {
		name   string
		err    error // nil 表示 risky(由 Rejected 触发)
		status int
		msg    string
	}{
		{"risky", nil, http.StatusBadRequest, "nickname rejected by content check"},
		{"timeout", &provider.UpstreamError{Op: "game_msg_sec_check", Kind: provider.ErrUpstreamTimeout}, http.StatusGatewayTimeout, "upstream timeout"},
		{"bad response", &provider.UpstreamError{Op: "game_msg_sec_check", Kind: provider.ErrUpstream, Detail: "missing errcode trace_id=t-1"},
			http.StatusBadGateway, "upstream service error"},
		{"token error", &provider.UpstreamError{Op: "stable_token", Kind: provider.ErrUpstream, ErrCode: 40125}, http.StatusBadGateway, "upstream service error"},
		{"quota", &provider.UpstreamError{Op: "game_msg_sec_check", Kind: provider.ErrContentCheckUnavailable, ErrCode: 45009},
			http.StatusServiceUnavailable, "service unavailable"},
	}
	for _, tc := range cases {
		for _, endpoint := range []string{"profile", "upload_score"} {
			t.Run(tc.name+"/"+endpoint, func(t *testing.T) {
				h := setup(t, nil)
				tok, id := h.login(t, "code-a")
				w, env := h.do(t, http.MethodPatch, "/users/me/profile", tok, `{"nickname":"旧道号","avatar_url":"https://a.com/old"}`)
				assertEnvelope(t, w, env, http.StatusOK)
				before, _ := h.players.Get(context.Background(), id)
				runID := h.tryStartRun(tok)

				h.checker.Rejected["违规道号"] = true
				h.checker.Err = tc.err
				profile := `{"nickname":"违规道号","avatar_url":"https://a.com/new"}`
				if endpoint == "profile" {
					w, env = h.do(t, http.MethodPatch, "/users/me/profile", tok, profile)
				} else {
					w, env = h.do(t, http.MethodPost, "/upload_score", tok,
						fmt.Sprintf(`{"run_id":%q,"stage":12,"stage_cultivation":"3400","total_cultivation":"98000","profile":%s}`, runID, profile))
				}
				assertEnvelope(t, w, env, tc.status)
				if env["msg"] != tc.msg || env["data"] != nil {
					t.Errorf("body = %s, want msg %q and data null", w.Body.String(), tc.msg)
				}
				if strings.Contains(w.Body.String(), "违规道号") || strings.Contains(w.Body.String(), "openid") {
					t.Errorf("response leaks nickname or openid: %s", w.Body.String())
				}
				after, _ := h.players.Get(context.Background(), id)
				if after.Profile != before.Profile || after.Revision != before.Revision {
					t.Errorf("profile written: %+v → %+v", before, after)
				}
				if _, claimed := h.runs.Submitted[runID]; claimed {
					t.Error("run ticket consumed by a rejected request")
				}
				if _, ranked := h.rank.names[id]; ranked {
					t.Error("score written by a rejected request")
				}
				w, env = h.do(t, http.MethodGet, "/users/me", tok, "")
				assertEnvelope(t, w, env, http.StatusOK)
				if env["data"].(map[string]interface{})["nickname"] != "旧道号" {
					t.Errorf("/users/me = %v", env["data"])
				}

				// 同一张票修正昵称后重试成功
				h.checker.Err = nil
				w, env = h.do(t, http.MethodPost, "/upload_score", tok,
					fmt.Sprintf(`{"run_id":%q,"stage":12,"stage_cultivation":"3400","total_cultivation":"98000","profile":{"nickname":"新道号"}}`, runID))
				assertEnvelope(t, w, env, http.StatusOK)
				if h.rank.names[id] != "新道号" {
					t.Errorf("rank name = %q, want 新道号", h.rank.names[id])
				}
			})
		}
	}
}

func TestNicknameModerationLogsHaveNoNicknameOrOpenID(t *testing.T) {
	h := setup(t, nil)
	h.wechat.OpenIDs["code-secret"] = "openid-secret"
	tok, _ := h.login(t, "code-secret")
	h.checker.Err = &provider.UpstreamError{Op: "game_msg_sec_check", Kind: provider.ErrUpstream, ErrCode: 40003, Detail: "trace_id=trace-xyz"}
	h.do(t, http.MethodPatch, "/users/me/profile", tok, `{"nickname":"隐私道号"}`)
	h.do(t, http.MethodPost, "/upload_score", tok, `{"stage":12,"stage_cultivation":"3400","total_cultivation":"98000","profile":{"nickname":"隐私道号"}}`)

	var dump strings.Builder
	for _, e := range h.logs.All() {
		dump.WriteString(e.Message)
		for k, v := range e.ContextMap() {
			fmt.Fprintf(&dump, " %s=%v", k, v)
		}
		dump.WriteString("\n")
	}
	logText := dump.String()
	for _, secret := range []string{"隐私道号", "openid-secret", tok} {
		if strings.Contains(logText, secret) {
			t.Errorf("logs leak %q:\n%s", secret, logText)
		}
	}
	if !strings.Contains(logText, "errcode=40003") || !strings.Contains(logText, "trace_id=trace-xyz") {
		t.Errorf("logs should keep errcode and trace_id for diagnosis:\n%s", logText)
	}
	if calls := h.checker.Calls; len(calls) != 2 || calls[0].OpenID != "openid-secret" {
		t.Errorf("checker calls = %+v, want the player's own openid", calls)
	}
}
