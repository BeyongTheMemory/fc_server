package middleware

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	"fc_server/internal/config"
	"fc_server/internal/domain/person/application"

	"github.com/gin-gonic/gin"
)

// 管理员接口的通用校验(README "管理员接口 SOP")。所有 /admin/* 路由都必须挂 RequireAdmin,
// 调用方在请求头里带上日期与密码:
//
//	X-Admin-Date:     与机器配置 ADMIN_DATE 相同的日期(YYYY-MM-DD)
//	X-Admin-Password: 与机器配置 ADMIN_PASSWORD 相同的密码
//
// 只有两项都与配置一致,且服务器当天(北京时间)就是 ADMIN_DATE 时才放行;
// 因此日常只保留密码,要操作的那天再把 ADMIN_DATE 配成当天并重启,过了当天接口自动失效。
const (
	AdminDateHeader     = "X-Admin-Date"
	AdminPasswordHeader = "X-Admin-Password"

	adminRateLimit  = 10 // 每个来源 IP 每小时最多调用管理员接口的次数(成功与失败都计入)
	adminRateWindow = time.Hour
)

var (
	// ErrAdminDisabled ADMIN_DATE 或 ADMIN_PASSWORD 未配置,HTTP 层返回 404。
	ErrAdminDisabled = errors.New("admin api disabled")
	// ErrAdminDenied 日期或密码不匹配,HTTP 层返回 403;包裹的原因只写日志,不回给调用方。
	ErrAdminDenied = errors.New("admin authorization failed")
)

// AdminLimiter 管理员接口限流;与登录限流同一实现。
type AdminLimiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, error)
}

var adminLimiter AdminLimiter

// InitAdmin 注入管理员接口限流器(Redis,多实例共享);未注入时不限流(仅测试)。
func InitAdmin(limiter AdminLimiter) {
	adminLimiter = limiter
}

// AdminOptions 管理员校验所需配置,取自 ADMIN_DATE / ADMIN_PASSWORD。
type AdminOptions struct {
	Date     string           // YYYY-MM-DD;为空表示关闭
	Password string           // 为空表示关闭
	Now      func() time.Time // 测试注入;nil 为 time.Now
}

// RequireAdmin 管理员接口的统一入口校验,失败时交给 onError 输出统一错误包裹并中止。
func RequireAdmin(opts AdminOptions, onError func(*gin.Context, error)) gin.HandlerFunc {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	wantPassword := sha256.Sum256([]byte(opts.Password))
	enabled := opts.Date != "" && opts.Password != ""
	return func(c *gin.Context) {
		if err := checkAdmin(c, opts.Date, wantPassword, enabled, now()); err != nil {
			onError(c, err)
			c.Abort()
			return
		}
		c.Next()
	}
}

func checkAdmin(c *gin.Context, date string, wantPassword [sha256.Size]byte, enabled bool, now time.Time) error {
	if !enabled {
		return ErrAdminDisabled
	}
	if adminLimiter != nil {
		ok, err := adminLimiter.Allow(c.Request.Context(), "admin:"+c.ClientIP(), adminRateLimit, adminRateWindow)
		if err != nil {
			return fmt.Errorf("%w: admin rate limit: %w", application.ErrUnavailable, err)
		}
		if !ok {
			return application.ErrTooManyAttempts
		}
	}
	if c.GetHeader(AdminDateHeader) != date {
		return fmt.Errorf("%w: %s does not match ADMIN_DATE", ErrAdminDenied, AdminDateHeader)
	}
	if today := now.In(cnZone).Format(config.AdminDateLayout); today != date {
		return fmt.Errorf("%w: today (%s, Asia/Shanghai) is not ADMIN_DATE", ErrAdminDenied, today)
	}
	// 比较摘要:耗时与密码长度、内容都无关
	got := sha256.Sum256([]byte(c.GetHeader(AdminPasswordHeader)))
	if subtle.ConstantTimeCompare(got[:], wantPassword[:]) != 1 {
		return fmt.Errorf("%w: password mismatch", ErrAdminDenied)
	}
	return nil
}

var cnZone = loadCNZone()

func loadCNZone() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}
