package repository

import (
	"context"
	"errors"

	"fc_server/internal/domain/rank/entity"
)

var (
	// ErrRankResetting 排行榜正在被管理员清空,成绩暂不能写入(HTTP 503,客户端稍后重试)。
	ErrRankResetting = errors.New("leaderboard is being reset")
	// ErrResetRunning 已有一次清榜在进行(HTTP 409)。
	ErrResetRunning = errors.New("leaderboard reset already in progress")
	// ErrMySQLNotConfigured 未配置 MySQL,无法从 MySQL 重建(HTTP 409)。
	ErrMySQLNotConfigured = errors.New("mysql is not configured")
)

// RankResetter 清空全部排行榜数据(管理员接口):Redis 中的天榜、地榜(总/月/周)与玩家最好成绩,
// 以及 MySQL 中的最好成绩备份。清空期间成绩上报等待或返回 ErrRankResetting。可重复执行。
type RankResetter interface {
	ResetAll(ctx context.Context) (*entity.ResetResult, error)
}

// RankRebuilder 从 MySQL 的当前最好成绩(未被清榜软删除的行)重建 Redis 排行榜:总榜全量恢复,
// 周/月榜尽力恢复(只有个人最好成绩达成于本周/本月的玩家)。只升不降、不改昵称,可在线重复执行;
// 重建期间发生清榜时中止并返回 ErrRankResetting。
type RankRebuilder interface {
	RebuildFromDB(ctx context.Context) (*entity.RebuildResult, error)
}
