package dto

import (
	"errors"
	"fmt"
	"strings"
)

const maxLoginCodeBytes = 1024

type WechatLoginRequest struct {
	Code string `json:"code"`
}

func (r *WechatLoginRequest) Validate() error {
	if r == nil {
		return errors.New("request body is required")
	}
	if r.Code == "" {
		return errors.New("code is required")
	}
	if len(r.Code) > maxLoginCodeBytes {
		return fmt.Errorf("code exceeds %d bytes", maxLoginCodeBytes)
	}
	if strings.ContainsFunc(r.Code, func(c rune) bool { return c <= ' ' || c == 0x7f }) {
		return errors.New("code contains illegal characters")
	}
	return nil
}

// WechatLoginResponse invite_code 是该账号固定的公开邀请码(specs/009),跨设备、续签、重新登录都相同,
// 分享卡片以 invite=<invite_code> 携带;与 token、OpenID 无关。
type WechatLoginResponse struct {
	Token      string   `json:"token"`
	ExpiresAt  int64    `json:"expires_at"`
	User       *UserDto `json:"user"`
	InviteCode string   `json:"invite_code"`
}
