package repository

import (
	"context"
	"errors"
	"time"

	"fc_server/internal/domain/daofriend/entity"
)

// ErrInviteCodeTaken 候选邀请码已归属其他玩家(随机码碰撞),调用方换一个候选重试。
var ErrInviteCodeTaken = errors.New("invite code already taken")

// InviteCodeRepository 玩家 ↔ 邀请码的一对一映射。
type InviteCodeRepository interface {
	// GetOrCreate 原子地:玩家已有邀请码时原样返回(忽略 candidate);没有时以 candidate 创建并标记待持久化。
	// 并发首次登录只会有一个候选生效。candidate.Code 已归属其他玩家时返回 ErrInviteCodeTaken。
	GetOrCreate(ctx context.Context, candidate *entity.InviteCode) (code string, err error)
	// Owner 返回邀请码所属玩家;不存在返回 ("", nil)。
	Owner(ctx context.Context, code string) (string, error)
}

// RelationRepository 道友关系(双向,每对玩家一条)。
type RelationRepository interface {
	// Bind 原子地:关系不存在时双向写入并标记待持久化,返回 true;已存在时不做任何修改,返回 false。
	Bind(ctx context.Context, r *entity.Relation) (created bool, err error)
}

// BindLimiter 绑定频率限制(固定窗口计数)。
type BindLimiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, error)
}
