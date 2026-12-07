package processor

import (
	"context"
	"fmt"

	"fc_server/internal/domain/person/application"
	personimpl "fc_server/internal/domain/person/application/impl"
	"fc_server/internal/domain/person/entity"
	"fc_server/internal/domain/rank/application/impl"
	"fc_server/internal/domain/rank/entity/vo"
	runimpl "fc_server/internal/domain/run/application/impl"
	"fc_server/internal/processor/dto"
)

// UploadScore 为已认证玩家凭对局票上报一局成绩。成绩进哪类榜单只由票据的 mode 决定:普通局进天榜/地榜/人榜,
// 梦蝶局只进冥榜(请求里没有、也不接受 mode)。请求带 profile 时先保存头像昵称
// (不合法或审核未通过则整体失败、不记分),否则沿用已保存的资料;榜单身份、昵称与地区都来自服务端。
//
// 带 profile 时的顺序(specs/007 REQ-004):格式校验 → 只读校验对局票 → 微信审核昵称 → 原子占票
// → 保存资料 → 记分。审核拒绝或失败时票未被占用,可用同一张票重试;占票冲突的请求不会写资料。
func UploadScore(ctx context.Context, userID, clientIP string, request *dto.UploadScoreRequest) (*dto.UploadScoreResponse, error) {
	if err := request.Validate(maxStage); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidParam, err.Error())
	}
	score := request.ToScore()
	runs := runimpl.GetRunApplicationImpl()
	users := personimpl.GetUserApplicationImpl()
	fingerprint := score.Fingerprint()

	if request.Profile != nil {
		profile := request.Profile.ToProfile()
		if err := profile.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %s", application.ErrInvalidProfile, err.Error())
		}
		if err := runs.PrecheckScore(ctx, userID, request.RunId, score.Stage, fingerprint); err != nil {
			return nil, err
		}
		if err := users.ReviewProfile(ctx, userID, profile); err != nil {
			return nil, err
		}
	}
	run, err := runs.AuthorizeScore(ctx, userID, request.RunId, score.Stage, fingerprint)
	if err != nil {
		return nil, err
	}
	score.Seed = run.Seed
	var player *entity.Person
	if request.Profile != nil {
		player, err = users.SaveReviewedProfile(ctx, userID, request.Profile.ToProfile())
	} else {
		player, err = users.GetPlayer(ctx, userID)
	}
	if err != nil {
		return nil, err
	}
	user := &vo.UserInfo{UserId: player.ID, UserName: player.DisplayName()}
	ranks := impl.GetRankApplicationImpl()
	if run.IsDream() {
		updated, best, err := ranks.UploadDreamScore(ctx, user, score, clientIP)
		if err != nil {
			return nil, err
		}
		return dto.NewUploadScoreResponse(dto.LeaderboardDream, updated, best), nil
	}
	updated, best, err := ranks.UploadScore(ctx, rankLocation(player), user, score, clientIP)
	if err != nil {
		return nil, err
	}
	return dto.NewUploadScoreResponse(dto.LeaderboardGlobal, updated, best), nil
}

// rankLocation 玩家保存的省市(specs/004);没有地区时为零值,成绩只进天榜。
func rankLocation(p *entity.Person) *vo.Location {
	return &vo.Location{Province: p.Location.Province, City: p.Location.City}
}
