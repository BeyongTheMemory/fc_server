package processor

import (
	"context"
	"fmt"

	personimpl "fc_server/internal/domain/person/application/impl"
	"fc_server/internal/processor/dto"
)

// ResolveLocation 用玩家授权后的模糊坐标解析并保存省市(specs/004)。坐标只传给地图服务,
// 不出现在日志与错误中。
func ResolveLocation(ctx context.Context, userID string, request *dto.ResolveLocationRequest) (*dto.LocationResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidParam, err.Error())
	}
	player, err := personimpl.GetUserApplicationImpl().ResolveLocation(ctx, userID, request.ToCoordinate())
	if err != nil {
		return nil, err
	}
	return dto.NewLocationResponse(player), nil
}

// GetLocation 当前玩家保存的省市;没有时 location 与 resolved_at 均为 null。
func GetLocation(ctx context.Context, userID string) (*dto.LocationResponse, error) {
	player, err := personimpl.GetUserApplicationImpl().GetPlayer(ctx, userID)
	if err != nil {
		return nil, err
	}
	return dto.NewLocationResponse(player), nil
}

// ClearLocation 幂等清除当前玩家的省市;历史成绩、资料、会话与好友不受影响。
func ClearLocation(ctx context.Context, userID string) error {
	_, err := personimpl.GetUserApplicationImpl().ClearLocation(ctx, userID)
	return err
}
