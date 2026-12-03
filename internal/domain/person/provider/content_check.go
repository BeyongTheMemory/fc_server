package provider

import (
	"context"
	"errors"
)

// 昵称审核结论(specs/007)。超时与其余上游失败沿用 ErrUpstreamTimeout / ErrUpstream。
var (
	// ErrContentRejected 微信给出有效结论 risky 或 review → 400,玩家需自行改名。
	ErrContentRejected = errors.New("nickname rejected by content check")
	// ErrContentCheckUnavailable 审核依赖暂不可用(如微信审核配额耗尽、系统繁忙)→ 503。
	ErrContentCheckUnavailable = errors.New("content check unavailable")
)

// ContentChecker 调用微信小游戏文本审核(gameMsgSecCheck)审核玩家资料中的昵称。
// 只有微信显式放行时返回 nil;risky / review 返回 ErrContentRejected;其余情况(超时、凭据失败、
// 非零 errcode、响应异常、结论未知)返回可重试的上游错误。
// 返回的错误文本不包含昵称、openid、凭据或上游原始报文。
type ContentChecker interface {
	CheckNickname(ctx context.Context, openID, nickname string) error
}
