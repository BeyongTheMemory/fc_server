package processor

import (
	"context"
	"fmt"

	"fc_server/internal/domain/daofriend/application/impl"
	"fc_server/internal/processor/dto"
)

// BindDaoFriend 用分享人的邀请码为当前玩家建立道友关系(specs/009)。
func BindDaoFriend(ctx context.Context, userID string, req *dto.DaoFriendBindRequest) (*dto.DaoFriendBindResponse, error) {
	if err := req.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidParam, err.Error())
	}
	status, err := impl.GetDaoFriendApplicationImpl().Bind(ctx, userID, req.InviteCode)
	if err != nil {
		return nil, err
	}
	return &dto.DaoFriendBindResponse{Status: status}, nil
}
