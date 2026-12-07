package dto

import (
	"errors"

	"fc_server/internal/domain/daofriend/entity"
)

// DaoFriendBindRequest POST /dao_friends/bind,需要 `Authorization: Bearer <token>`。
// 只含分享人的邀请码(卡片参数 invite=…);接收人身份只来自登录会话。
//
//	{"invite_code":"dY8z2rFvS3mK9pWq6uH4Xg"}
type DaoFriendBindRequest struct {
	InviteCode string `json:"invite_code"`
}

// Validate 格式不符(16–64 个 ASCII 字母、数字、`_`、`-`)返回错误 → 400;
// 格式正确但不存在的码不在这里拒绝,由绑定返回 invalid_invite。
func (r *DaoFriendBindRequest) Validate() error {
	if r == nil {
		return errors.New("request body is required")
	}
	if !entity.ValidInviteCode(r.InviteCode) {
		return errors.New("invite_code must be 16-64 characters of [A-Za-z0-9_-]")
	}
	return nil
}

// DaoFriendBindResponse status 取值:created / already_bound / self / invalid_invite,
// 均为业务成功(HTTP 200),客户端收到任一结果都结束本次绑定、不再重试。
type DaoFriendBindResponse struct {
	Status entity.BindStatus `json:"status"`
}
