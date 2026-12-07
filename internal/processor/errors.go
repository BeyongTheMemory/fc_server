package processor

import (
	"errors"
	"net/http"

	achievementapp "fc_server/internal/domain/achievement/application"
	daofriendapp "fc_server/internal/domain/daofriend/application"
	"fc_server/internal/domain/person/application"
	"fc_server/internal/domain/person/provider"
	rankrepo "fc_server/internal/domain/rank/repository"
	recordapp "fc_server/internal/domain/record/application"
	runapp "fc_server/internal/domain/run/application"
	"fc_server/internal/processor/middleware"
)

// ErrBodyTooLarge 请求体超过上限,HTTP 层返回 413。
var ErrBodyTooLarge = errors.New("request body too large")

// ErrorStatus 把错误映射为 HTTP 状态码与对客户端安全的提示(specs/002 plan §5 错误行为)。
// 只有参数类错误回显原文;认证、上游与存储错误一律使用固定文案,细节只写服务端日志。
func ErrorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, ErrInvalidParam), errors.Is(err, application.ErrInvalidProfile):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, provider.ErrContentRejected):
		// specs/007 REQ-003:固定文案供客户端识别,不回显昵称或命中词。
		return http.StatusBadRequest, "nickname rejected by content check"
	case errors.Is(err, provider.ErrContentCheckUnavailable):
		return http.StatusServiceUnavailable, "service unavailable"
	case errors.Is(err, provider.ErrInvalidEncryptedData):
		return http.StatusBadRequest, "invalid encrypted data, retry with a fresh wx.login code"
	case errors.Is(err, application.ErrInvalidFriendData):
		return http.StatusBadRequest, "friend data does not belong to current player"
	case errors.Is(err, runapp.ErrRunNotFound), errors.Is(err, runapp.ErrRunTooFast), errors.Is(err, runapp.ErrInvalidSeed):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, runapp.ErrRunConflict), errors.Is(err, recordapp.ErrHistoryConflict):
		return http.StatusConflict, err.Error()
	case errors.Is(err, runapp.ErrTooManyRuns):
		return http.StatusTooManyRequests, "too many runs started, retry later"
	case errors.Is(err, middleware.ErrAdminDisabled):
		return http.StatusNotFound, "not found"
	case errors.Is(err, middleware.ErrAdminDenied):
		return http.StatusForbidden, "admin authorization failed"
	case errors.Is(err, rankrepo.ErrResetRunning):
		return http.StatusConflict, "leaderboard reset already in progress"
	case errors.Is(err, rankrepo.ErrMySQLNotConfigured):
		return http.StatusConflict, "mysql is not configured"
	case errors.Is(err, rankrepo.ErrRankResetting):
		return http.StatusServiceUnavailable, "leaderboard is being reset, retry later"
	case errors.Is(err, ErrBodyTooLarge):
		return http.StatusRequestEntityTooLarge, "request body too large"
	case errors.Is(err, provider.ErrInvalidCode):
		return http.StatusUnauthorized, "invalid or expired login code"
	case errors.Is(err, application.ErrUnauthenticated):
		return http.StatusUnauthorized, "unauthorized"
	case errors.Is(err, provider.ErrLocationUnresolvable):
		return http.StatusUnprocessableEntity, "location is outside the supported area"
	case errors.Is(err, provider.ErrLocationBusy):
		return http.StatusServiceUnavailable, "location service is busy, retry later"
	case errors.Is(err, provider.ErrRiskBlocked):
		return http.StatusForbidden, "login is temporarily unavailable"
	case errors.Is(err, provider.ErrRateLimited), errors.Is(err, application.ErrTooManyAttempts),
		errors.Is(err, daofriendapp.ErrTooManyBinds):
		return http.StatusTooManyRequests, "too many requests, retry later"
	case errors.Is(err, provider.ErrUpstreamTimeout):
		return http.StatusGatewayTimeout, "upstream timeout"
	case errors.Is(err, provider.ErrUpstream):
		return http.StatusBadGateway, "upstream service error"
	case errors.Is(err, application.ErrUnavailable), errors.Is(err, recordapp.ErrUnavailable),
		errors.Is(err, achievementapp.ErrUnavailable), errors.Is(err, runapp.ErrUnavailable),
		errors.Is(err, daofriendapp.ErrUnavailable):
		return http.StatusServiceUnavailable, "service unavailable"
	default:
		return http.StatusInternalServerError, "internal server error"
	}
}
