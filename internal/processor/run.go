package processor

import (
	"context"
	"fmt"

	"fc_server/internal/domain/run/application/impl"
	"fc_server/internal/processor/dto"
)

// StartRun 为已认证玩家签发一张对局票(种子由服务端生成)。
func StartRun(ctx context.Context, userID string) (*dto.StartRunResponse, error) {
	run, err := impl.GetRunApplicationImpl().Start(ctx, userID)
	if err != nil {
		return nil, err
	}
	return dto.NewStartRunResponse(run), nil
}

// StartDreamRun 为已认证玩家签发一张梦蝶局对局票(种子为玩家输入,成绩只进冥榜)。
func StartDreamRun(ctx context.Context, userID string, request *dto.StartDreamRunRequest) (*dto.StartRunResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidParam, err.Error())
	}
	run, err := impl.GetRunApplicationImpl().StartDream(ctx, userID, request.NormalizedSeed())
	if err != nil {
		return nil, err
	}
	return dto.NewStartRunResponse(run), nil
}
