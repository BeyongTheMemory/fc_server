package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"fc_server/internal/config"
	"fc_server/internal/domain/rank/application/impl"
	rankentity "fc_server/internal/domain/rank/entity"
	rankrepo "fc_server/internal/domain/rank/repository"
	"fc_server/internal/processor/middleware"
)

const adminTestPassword = "admin-test-password-123"

type fakeResetter struct {
	calls  int
	result *rankentity.ResetResult
	err    error
}

func (f *fakeResetter) ResetAll(context.Context) (*rankentity.ResetResult, error) {
	f.calls++
	return f.result, f.err
}

type fakeRebuilder struct {
	calls  int
	result *rankentity.RebuildResult
	err    error
}

func (f *fakeRebuilder) RebuildFromDB(context.Context) (*rankentity.RebuildResult, error) {
	f.calls++
	return f.result, f.err
}

func todayCN(t *testing.T) string {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.FixedZone("CST", 8*3600)
	}
	return time.Now().In(loc).Format(config.AdminDateLayout)
}

func setupAdmin(t *testing.T, date, password string) (*harness, *fakeResetter) {
	t.Helper()
	middleware.InitAdmin(nil)
	h := setup(t, &config.Config{AdminDate: date, AdminPassword: password})
	r := &fakeResetter{result: &rankentity.ResetResult{ResetAtMs: 1793900000000, RedisKeysDeleted: 42, MySQLEnabled: true, MySQLSoftDeleted: 7}}
	impl.InitResetter(r)
	return h, r
}

func TestAdminRankResetSucceedsWithDateAndPassword(t *testing.T) {
	today := todayCN(t)
	h, r := setupAdmin(t, today, adminTestPassword)
	w, env := h.do(t, http.MethodPost, "/admin/rank/reset", "", "",
		middleware.AdminDateHeader, today, middleware.AdminPasswordHeader, adminTestPassword)
	if w.Code != http.StatusOK || r.calls != 1 {
		t.Fatalf("status = %d calls = %d body = %s", w.Code, r.calls, w.Body.String())
	}
	data := env["data"].(map[string]interface{})
	if data["redis_keys_deleted"].(float64) != 42 || data["mysql_soft_deleted"].(float64) != 7 ||
		data["mysql_enabled"] != true || data["reset_at_ms"].(float64) != 1793900000000 {
		t.Errorf("data = %v", data)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("admin response must not be cached")
	}
	for _, e := range h.logs.All() {
		for _, f := range e.Context {
			if strings.Contains(f.String, adminTestPassword) {
				t.Fatalf("password leaked into log %q", e.Message)
			}
		}
	}
}

func TestAdminRankResetRejected(t *testing.T) {
	today := todayCN(t)
	tomorrow := time.Now().Add(48 * time.Hour).Format(config.AdminDateLayout)
	tests := []struct {
		name               string
		cfgDate, cfgPass   string
		headDate, headPass string
		want               int
	}{
		{"wrong password", today, adminTestPassword, today, "nope", http.StatusForbidden},
		{"header date mismatch", today, adminTestPassword, tomorrow, adminTestPassword, http.StatusForbidden},
		{"configured date is not today", tomorrow, adminTestPassword, tomorrow, adminTestPassword, http.StatusForbidden},
		{"admin disabled", "", adminTestPassword, today, adminTestPassword, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, r := setupAdmin(t, tt.cfgDate, tt.cfgPass)
			w, env := h.do(t, http.MethodPost, "/admin/rank/reset", "", "",
				middleware.AdminDateHeader, tt.headDate, middleware.AdminPasswordHeader, tt.headPass)
			if w.Code != tt.want || r.calls != 0 {
				t.Fatalf("status = %d calls = %d, want %d and no reset", w.Code, r.calls, tt.want)
			}
			if msg, _ := env["msg"].(string); strings.Contains(msg, "password") || strings.Contains(msg, "today") {
				t.Errorf("response reveals which check failed: %q", msg)
			}
		})
	}
}

func TestAdminRankResetAlreadyRunning(t *testing.T) {
	today := todayCN(t)
	h, r := setupAdmin(t, today, adminTestPassword)
	r.err = rankrepo.ErrResetRunning
	w, _ := h.do(t, http.MethodPost, "/admin/rank/reset", "", "",
		middleware.AdminDateHeader, today, middleware.AdminPasswordHeader, adminTestPassword)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
}

func TestAdminRankRebuild(t *testing.T) {
	today := todayCN(t)
	h, _ := setupAdmin(t, today, adminTestPassword)
	rb := &fakeRebuilder{result: &rankentity.RebuildResult{Ranked: rankentity.RebuildCounts{Players: 120, Weekly: 9, Monthly: 31}, Dream: rankentity.RebuildCounts{Players: 5, Weekly: 2, Monthly: 3}}}
	impl.InitRebuilder(rb)

	w, env := h.do(t, http.MethodPost, "/admin/rank/rebuild", "", "",
		middleware.AdminDateHeader, today, middleware.AdminPasswordHeader, adminTestPassword)
	if w.Code != http.StatusOK || rb.calls != 1 {
		t.Fatalf("status = %d calls = %d body = %s", w.Code, rb.calls, w.Body.String())
	}
	data := env["data"].(map[string]interface{})
	if data["players_restored"].(float64) != 120 || data["weekly_restored"].(float64) != 9 || data["monthly_restored"].(float64) != 31 ||
		data["dream_players_restored"].(float64) != 5 || data["dream_weekly_restored"].(float64) != 2 || data["dream_monthly_restored"].(float64) != 3 {
		t.Errorf("data = %v", data)
	}

	// 同一套管理员校验
	w, _ = h.do(t, http.MethodPost, "/admin/rank/rebuild", "", "",
		middleware.AdminDateHeader, today, middleware.AdminPasswordHeader, "nope")
	if w.Code != http.StatusForbidden || rb.calls != 1 {
		t.Errorf("wrong password: status = %d calls = %d", w.Code, rb.calls)
	}

	for _, c := range []struct {
		err  error
		want int
	}{
		{rankrepo.ErrMySQLNotConfigured, http.StatusConflict},
		{rankrepo.ErrRankResetting, http.StatusServiceUnavailable},
	} {
		rb.err = c.err
		w, _ = h.do(t, http.MethodPost, "/admin/rank/rebuild", "", "",
			middleware.AdminDateHeader, today, middleware.AdminPasswordHeader, adminTestPassword)
		if w.Code != c.want {
			t.Errorf("%v: status = %d, want %d", c.err, w.Code, c.want)
		}
	}
}
