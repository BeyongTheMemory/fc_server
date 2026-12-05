package processor

import (
	"context"

	"fc_server/internal/domain/rank/application/impl"
	"fc_server/internal/processor/dto"
)

// ResetRank 管理员清榜:清空天榜、地榜(总/月/周)与玩家最好成绩,MySQL 中的最好成绩软删除。
// 调用方已通过 middleware.RequireAdmin 校验。
func ResetRank(ctx context.Context) (*dto.ResetRankResponse, error) {
	result, err := impl.GetRankApplicationImpl().ResetAll(ctx)
	if err != nil {
		return nil, err
	}
	return dto.NewResetRankResponse(result), nil
}

// RebuildRank 管理员从 MySQL 重建排行榜:总榜全量恢复,周/月榜尽力恢复(个人最好成绩达成于本周/本月的玩家)。
// 只读 MySQL 当前成绩,不会恢复已被清榜软删除的成绩。调用方已通过 middleware.RequireAdmin 校验。
func RebuildRank(ctx context.Context) (*dto.RebuildRankResponse, error) {
	result, err := impl.GetRankApplicationImpl().RebuildFromDB(ctx)
	if err != nil {
		return nil, err
	}
	return dto.NewRebuildRankResponse(result), nil
}
