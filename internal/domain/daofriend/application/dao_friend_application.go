package application

import (
	"context"
	"errors"

	"fc_server/internal/domain/daofriend/entity"
)

var (
	ErrTooManyBinds = errors.New("too many dao friend binds")      // → 429
	ErrUnavailable  = errors.New("dao friend storage unavailable") // → 503
)

type DaoFriendApplication interface {
	// InviteCode 返回玩家固定的邀请码,没有时创建(老账号在首次登录时补建)。
	// 跨设备、续签、重新登录都返回同一个码。
	InviteCode(ctx context.Context, userID string) (string, error)
	// Bind 用分享人的邀请码为当前玩家(接收人)建立道友关系。格式错误的码由调用方先行拒绝(400);
	// 格式正确但查不到的码返回 BindInvalidInvite 而不是错误,避免客户端当作暂时故障重复投递。
	Bind(ctx context.Context, userID, inviteCode string) (entity.BindStatus, error)
}
