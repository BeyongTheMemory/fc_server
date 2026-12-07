// Package entity 道友关系(specs/009):玩家分享卡片携带自己的邀请码,
// 其他玩家点开卡片并登录后与分享人建立双向道友关系。
package entity

// BindStatus 绑定结果;四种结果都是业务成功(HTTP 200),客户端据此结束本次绑定、不再重试。
type BindStatus string

const (
	// BindCreated 两个不同账号首次结缘。
	BindCreated BindStatus = "created"
	// BindAlreadyBound 关系已存在(重复请求、响应丢失后重试、双方互点)。
	BindAlreadyBound BindStatus = "already_bound"
	// BindSelf 打开了本人的卡片,不写入。
	BindSelf BindStatus = "self"
	// BindInvalidInvite 邀请码不存在或失效。
	BindInvalidInvite BindStatus = "invalid_invite"
)

// 邀请码格式(契约):16–64 个 ASCII 字母、数字、下划线或连字符,大小写敏感。
// 服务端生成的码为 16 个随机字节的无填充 base64url 编码(22 个字符)。
const (
	InviteCodeMinLen = 16
	InviteCodeMaxLen = 64
)

// ValidInviteCode 判断 code 是否符合邀请码格式(不代表它存在)。
func ValidInviteCode(code string) bool {
	if len(code) < InviteCodeMinLen || len(code) > InviteCodeMaxLen {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// InviteCode 玩家固定的公开邀请码:每个玩家一个、每个码只属于一个玩家,创建后不变。
// 与登录 token、OpenID 无关。
type InviteCode struct {
	UserID      string
	Code        string
	CreatedAtMs int64
}

// Relation 一对道友关系(双向)。UserLow/UserHigh 是按字节序排序后的两个玩家 ID,
// 作为唯一关系键:同一对玩家无论谁邀请谁、互点几次都只有一条。
type Relation struct {
	UserLow     string
	UserHigh    string
	InviterID   string // 分享卡片(邀请码)的一方
	CreatedAtMs int64
}

// NewRelation 由邀请人与接收人构造关系;调用方保证两者不同。
func NewRelation(inviterID, inviteeID string, createdAtMs int64) *Relation {
	low, high := inviterID, inviteeID
	if high < low {
		low, high = high, low
	}
	return &Relation{UserLow: low, UserHigh: high, InviterID: inviterID, CreatedAtMs: createdAtMs}
}
