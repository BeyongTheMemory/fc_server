package middleware

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fc_server/internal/domain/person/application"
	"fc_server/internal/domain/person/persontest"

	"github.com/gin-gonic/gin"
)

const testAdminPassword = "correct-horse-battery-staple"

// 2026-12-05 00:30 北京时间 = 2026-12-04 16:30 UTC:按北京时间算日期。
var adminNow = time.Date(2026, 12, 4, 16, 30, 0, 0, time.UTC)

func adminRouter(t *testing.T, opts AdminOptions) (*gin.Engine, *error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	var gotErr error
	r := gin.New()
	r.POST("/admin/x", RequireAdmin(opts, func(c *gin.Context, err error) {
		gotErr = err
		c.Status(http.StatusTeapot)
	}), func(c *gin.Context) { c.Status(http.StatusOK) })
	return r, &gotErr
}

func callAdmin(r *gin.Engine, date, password string) int {
	req := httptest.NewRequest(http.MethodPost, "/admin/x", nil)
	if date != "" {
		req.Header.Set(AdminDateHeader, date)
	}
	if password != "" {
		req.Header.Set(AdminPasswordHeader, password)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code
}

func TestRequireAdmin(t *testing.T) {
	InitAdmin(nil)
	enabled := AdminOptions{Date: "2026-12-05", Password: testAdminPassword, Now: func() time.Time { return adminNow }}
	tests := []struct {
		name     string
		opts     AdminOptions
		date     string
		password string
		wantErr  error // nil 表示放行
	}{
		{"date and password match", enabled, "2026-12-05", testAdminPassword, nil},
		{"wrong password", enabled, "2026-12-05", testAdminPassword + "x", ErrAdminDenied},
		{"missing password", enabled, "2026-12-05", "", ErrAdminDenied},
		{"header date differs from config", enabled, "2026-12-06", testAdminPassword, ErrAdminDenied},
		{"missing date header", enabled, "", testAdminPassword, ErrAdminDenied},
		{"config date is not today", AdminOptions{Date: "2026-12-04", Password: testAdminPassword, Now: enabled.Now},
			"2026-12-04", testAdminPassword, ErrAdminDenied},
		{"date not configured", AdminOptions{Password: testAdminPassword, Now: enabled.Now}, "", testAdminPassword, ErrAdminDisabled},
		{"password not configured", AdminOptions{Date: "2026-12-05", Now: enabled.Now}, "2026-12-05", "", ErrAdminDisabled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, gotErr := adminRouter(t, tt.opts)
			code := callAdmin(r, tt.date, tt.password)
			if tt.wantErr == nil {
				if code != http.StatusOK || *gotErr != nil {
					t.Fatalf("code = %d err = %v, want pass", code, *gotErr)
				}
				return
			}
			if code != http.StatusTeapot || !errors.Is(*gotErr, tt.wantErr) {
				t.Fatalf("code = %d err = %v, want %v", code, *gotErr, tt.wantErr)
			}
		})
	}
}

func TestRequireAdminRateLimitsPerIP(t *testing.T) {
	limiter := persontest.NewLimiter()
	InitAdmin(limiter)
	t.Cleanup(func() { InitAdmin(nil) })
	r, gotErr := adminRouter(t, AdminOptions{Date: "2026-12-05", Password: testAdminPassword, Now: func() time.Time { return adminNow }})

	for i := 0; i < adminRateLimit; i++ {
		callAdmin(r, "2026-12-05", "wrong-password-guess")
	}
	if code := callAdmin(r, "2026-12-05", testAdminPassword); code != http.StatusTeapot || !errors.Is(*gotErr, application.ErrTooManyAttempts) {
		t.Fatalf("after %d attempts: code = %d err = %v, want rate limited", adminRateLimit, code, *gotErr)
	}

	limiter.Err = errors.New("redis down")
	if callAdmin(r, "2026-12-05", testAdminPassword); !errors.Is(*gotErr, application.ErrUnavailable) {
		t.Fatalf("limiter failure: err = %v, want ErrUnavailable", *gotErr)
	}
}
