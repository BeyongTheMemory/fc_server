package dto

import (
	"errors"
	"fmt"

	"fc_server/internal/domain/rank/entity/vo"
)

// UploadScoreRequest POST /upload_score,需要 `Authorization: Bearer <token>`。
//
//	{"run_id":"<POST /runs/start 返回的 run_id>",
//	 "stage":39,"stage_cultivation":"9007199254740993","total_cultivation":"19007199254740993",
//	 "profile":{"nickname":"阿甘","avatar_url":"https://thirdwx.qlogo.cn/.../132"}}
//
// 排名规则:先比到达的关卡数(stage),相同再比最后一关修为(stage_cultivation),
// 再相同比整局修为总数(total_cultivation),仍相同则先达成者在前。
// 每个榜只保留玩家的最好一局:新成绩按上述规则更好才会替换(总榜、本月、本周各自比较)。
//
// 修为数值协议(specs/004,大罗无尽模式的修为可超过 JavaScript 安全整数与 int64):
//   - stage_cultivation、total_cultivation 必须是 JSON **字符串**,规范十进制非负整数:`0` 或 `[1-9][0-9]*`。
//     不接受 JSON 数字、正负号、空白、前导零、小数、科学计数法、全角数字;最多 MAX_CULTIVATION_DIGITS 位
//     (默认 1024)。服务端逐位精确比较,不做浮点换算。
//   - 不要用 String(Number) 生成超过 Number.MAX_SAFE_INTEGER 的值(已失真,且 ≥1e21 会变成科学计数法);
//     超过安全整数的修为须由客户端精确整数计分得到。
//   - 响应中的修为一律是规范十进制字符串。展示时可按位数格式化为万/亿;比较两个成绩先比字符串长度
//     再比字典序,不要转成 Number 比较。
//
// 地区:请求不带地区。服务端使用当前玩家通过 POST /location/resolve 保存的省市;没有地区时
// 成绩只进入天榜与人榜。地区变化只影响之后刷新的纪录,不会把历史成绩复制进新地区。
//
// 对局票(防刷分):
//   - run_id 必填,来自本局开局时的 POST /runs/start;只能由领票的玩家使用,过期或不存在返回 400。
//   - 每局只能提交一份成绩:同一份成绩重试返回 200(updated=false,best 为当前最好成绩),
//     同一局提交不同成绩返回 409。
//   - 成绩归属(普通榜/冥榜)只由 run_id 对应票据的 mode 决定,请求里不传 mode:
//     POST /runs/start 的票进天榜/地榜/人榜,POST /runs/dream/start 的票只进冥榜。
//     没有对局票的离线局(含离线梦蝶局)不要调用本接口。
//   - 服务端可配置每关最短耗时(MIN_SECONDS_PER_STAGE),快于此返回 400。
//
// 客户端要求:
//   - 每局结束(陨落)时上报一次:stage = 本局到达的关卡数(≥1),stage_cultivation = 最后一关获得的修为,
//     total_cultivation = 整局获得的修为总数(含最后一关,必须 ≥ stage_cultivation)。不要上报账号累计修为。
//   - 玩家身份只取自 token,请求里不传 user_id;token 失效(401)时重新 wx.login 登录后重试一次。
//   - profile 可选,见 ProfileDto:玩家已授权头像昵称时带上,服务端先保存资料再记分;
//     玩家拒绝或尚未授权时省略,服务端沿用已保存的资料(从未授权则榜单显示“无名”与默认头像)。
//   - 带 profile 时昵称须先通过微信内容审核(specs/007),规则与 PATCH /users/me/profile 相同:
//     被拒返回 400 "nickname rejected by content check",审核超时/异常返回 504/502/503。
//     这些失败都不记分、不改资料、不消耗对局票,可用同一个 run_id 修正昵称或省略 profile 后重试。
//   - 任一字段不合法时整个请求返回 400,不记分、不改资料、不消耗对局票,修正后重试。
//   - 重复上传同一局是安全的(updated=false,不会产生新纪录)。
type UploadScoreRequest struct {
	RunId            string      `json:"run_id"`
	Stage            int64       `json:"stage"`
	StageCultivation string      `json:"stage_cultivation"`
	TotalCultivation string      `json:"total_cultivation"`
	Profile          *ProfileDto `json:"profile"`

	score vo.Score
}

// Validate 校验并解析成绩;成功后 ToScore 返回解析结果。
func (r *UploadScoreRequest) Validate(maxStage int64) error {
	if r == nil {
		return errors.New("request body is required")
	}
	if err := validateRunID(r.RunId); err != nil {
		return err
	}
	if r.Stage < 1 || r.Stage > maxStage {
		return fmt.Errorf("stage must be between 1 and %d", maxStage)
	}
	last, err := vo.ParseCultivation(r.StageCultivation)
	if err != nil {
		return fmt.Errorf("stage_cultivation %s", err.Error())
	}
	total, err := vo.ParseCultivation(r.TotalCultivation)
	if err != nil {
		return fmt.Errorf("total_cultivation %s", err.Error())
	}
	if total.Compare(last) < 0 {
		return errors.New("total_cultivation must not be less than stage_cultivation")
	}
	r.score = vo.Score{Stage: r.Stage, StageCultivation: last, TotalCultivation: total}
	return nil
}

func (r *UploadScoreRequest) ToScore() vo.Score {
	return r.score
}

// 成绩写入的榜单类别(UploadScoreResponse.Leaderboard)。
const (
	LeaderboardGlobal = "global" // 普通局:天榜/地榜/人榜
	LeaderboardDream  = "dream"  // 梦蝶局:冥榜
)

// UploadScoreResponse ranked 恒为 true(成绩已按票据计入榜单);leaderboard 为成绩所属榜单类别。
// updated 表示本局刷新了该类榜单的总榜最好成绩;best 为该类榜单的总榜最好成绩
// (梦蝶局为冥榜最好成绩,不是普通榜最好成绩)。
//
//	普通局 {"ranked":true,"leaderboard":"global","updated":true,"best":{...}}
//	梦蝶局 {"ranked":true,"leaderboard":"dream","updated":false,"best":{...}}
//
// 客户端要求:梦蝶局补传须核对 leaderboard 为 "dream" 再认定成功;旧客户端可忽略新增字段。
type UploadScoreResponse struct {
	Ranked      bool      `json:"ranked"`
	Leaderboard string    `json:"leaderboard"`
	Updated     bool      `json:"updated"`
	Best        *ScoreDto `json:"best"`
}

func NewUploadScoreResponse(leaderboard string, updated bool, best vo.Score) *UploadScoreResponse {
	return &UploadScoreResponse{Ranked: true, Leaderboard: leaderboard, Updated: updated, Best: NewScoreDto(best)}
}

// ScoreDto 一局成绩。修为为规范化的十进制字符串(见 UploadScoreRequest 的数值协议)。
type ScoreDto struct {
	Seed             string `json:"seed,omitempty"`
	Stage            int64  `json:"stage"`
	StageCultivation string `json:"stage_cultivation"`
	TotalCultivation string `json:"total_cultivation"`
}

// NewScoreDto 零值成绩(未上榜)返回 nil,序列化为 null。
func NewScoreDto(s vo.Score) *ScoreDto {
	if s.IsZero() {
		return nil
	}
	return &ScoreDto{Seed: s.Seed, Stage: s.Stage, StageCultivation: s.StageCultivation.String(), TotalCultivation: s.TotalCultivation.String()}
}
