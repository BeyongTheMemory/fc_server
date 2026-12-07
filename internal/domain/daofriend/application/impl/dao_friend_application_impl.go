package impl

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"fc_server/internal/domain/daofriend/application"
	"fc_server/internal/domain/daofriend/entity"
	"fc_server/internal/domain/daofriend/repository"
)

const (
	// inviteCodeBytes 16 个随机字节,无填充 base64url 编码后为 22 个字符。
	inviteCodeBytes = 16
	// inviteCodeAttempts 随机码碰撞(概率可忽略)时最多换几次候选。
	inviteCodeAttempts = 3
	bindLimitKey       = "dao_bind:"
)

// Options 绑定频率限制。
type Options struct {
	BindLimit  int // 每个玩家在 BindWindow 内最多调用绑定的次数
	BindWindow time.Duration
}

var (
	daoFriendApplicationImpl *DaoFriendApplicationImpl
	_                        application.DaoFriendApplication = (*DaoFriendApplicationImpl)(nil)
)

func Init(codes repository.InviteCodeRepository, relations repository.RelationRepository,
	limiter repository.BindLimiter, opts Options) {
	daoFriendApplicationImpl = New(codes, relations, limiter, opts)
}

func GetDaoFriendApplicationImpl() application.DaoFriendApplication {
	if daoFriendApplicationImpl == nil {
		panic("daoFriendApplicationImpl is not initialized")
	}
	return daoFriendApplicationImpl
}

type DaoFriendApplicationImpl struct {
	codes     repository.InviteCodeRepository
	relations repository.RelationRepository
	limiter   repository.BindLimiter
	opts      Options
	now       func() time.Time
	// newCode 生成候选邀请码;测试中替换以覆盖碰撞重试。
	newCode func() (string, error)
}

func New(codes repository.InviteCodeRepository, relations repository.RelationRepository,
	limiter repository.BindLimiter, opts Options) *DaoFriendApplicationImpl {
	return &DaoFriendApplicationImpl{
		codes:     codes,
		relations: relations,
		limiter:   limiter,
		opts:      opts,
		now:       time.Now,
		newCode:   randomInviteCode,
	}
}

func (a *DaoFriendApplicationImpl) InviteCode(ctx context.Context, userID string) (string, error) {
	for attempt := 0; attempt < inviteCodeAttempts; attempt++ {
		candidate, err := a.newCode()
		if err != nil {
			return "", fmt.Errorf("generate invite code: %w", err)
		}
		code, err := a.codes.GetOrCreate(ctx, &entity.InviteCode{
			UserID: userID, Code: candidate, CreatedAtMs: a.now().UnixMilli(),
		})
		if errors.Is(err, repository.ErrInviteCodeTaken) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("%w: invite code: %w", application.ErrUnavailable, err)
		}
		return code, nil
	}
	return "", fmt.Errorf("%w: invite code collided %d times", application.ErrUnavailable, inviteCodeAttempts)
}

func (a *DaoFriendApplicationImpl) Bind(ctx context.Context, userID, inviteCode string) (entity.BindStatus, error) {
	allowed, err := a.limiter.Allow(ctx, bindLimitKey+userID, a.opts.BindLimit, a.opts.BindWindow)
	if err != nil {
		return "", fmt.Errorf("%w: bind limiter: %w", application.ErrUnavailable, err)
	}
	if !allowed {
		return "", application.ErrTooManyBinds
	}
	if !entity.ValidInviteCode(inviteCode) {
		return entity.BindInvalidInvite, nil
	}
	inviterID, err := a.codes.Owner(ctx, inviteCode)
	if err != nil {
		return "", fmt.Errorf("%w: resolve invite code: %w", application.ErrUnavailable, err)
	}
	if inviterID == "" {
		return entity.BindInvalidInvite, nil
	}
	if inviterID == userID {
		return entity.BindSelf, nil
	}
	created, err := a.relations.Bind(ctx, entity.NewRelation(inviterID, userID, a.now().UnixMilli()))
	if err != nil {
		return "", fmt.Errorf("%w: bind: %w", application.ErrUnavailable, err)
	}
	if !created {
		return entity.BindAlreadyBound, nil
	}
	return entity.BindCreated, nil
}

func randomInviteCode() (string, error) {
	buf := make([]byte, inviteCodeBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
