package dto

import (
	"errors"
	"regexp"

	"fc_server/internal/domain/run/entity"
)

// StartDreamRunRequest POST /runs/dream/start 的请求体,需要 `Authorization: Bearer <token>`。
// 从化蝶/庄周梦蝶入口开梦蝶局时调用一次,领取 mode=dream 的对局票;该局成绩只进冥榜。
//
//	{"seed":"梦蝶 000123-X"}
//
// 种子规则(与前端一致):去掉首尾空白(JavaScript trim 的字符集)后非空,最多 128 个 UTF-16 code unit,
// 不含 U+0000–U+001F、U+007F;保留大小写、前导零、中文与内部空格,不数值化、不截断。不合法返回 400,不签发票据。
// 响应同 StartRunResponse,mode 为 "dream",seed 为规范化后的种子;客户端须核对 mode 与 seed 完全一致才使用票据。
// 开局频率限制与有效期同 /runs/start(两个接口共用开局次数)。
type StartDreamRunRequest struct {
	Seed *string `json:"seed"`

	seed string
}

// Validate 校验并规范化种子;成功后 NormalizedSeed 返回结果。
func (r *StartDreamRunRequest) Validate() error {
	if r == nil || r.Seed == nil {
		return errors.New("seed is required")
	}
	seed, err := entity.NormalizeDreamSeed(*r.Seed)
	if err != nil {
		return err
	}
	r.seed = seed
	return nil
}

func (r *StartDreamRunRequest) NormalizedSeed() string { return r.seed }

var runIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// StartRunResponse POST /runs/start 的响应,需要 `Authorization: Bearer <token>`,无请求体。
// 每开一局要上榜的对局(普通局)调用一次,领取对局票。
//
//	{"run_id":"<32 位十六进制>","seed":"Ab3dE9xQ","started_at_ms":1793380000000,"expires_at_ms":1795972000000}
//
// 客户端要求:
//   - 普通局必须用响应里的 seed 初始化随机流(GameRandom.initialize(seed)),不能用本地生成的种子。
//   - 梦蝶局(玩家自行输入种子)改用 POST /runs/dream/start(见 StartDreamRunRequest),成绩只进冥榜。
//   - 把 run_id 与种子一起存进本局存档(five_card_save_v1),续局后结束时用同一个 run_id 上报;
//     对局票有效期见 expires_at_ms(默认 30 天),过期后该局成绩无法上报。
//   - 只在真正开新局时调用;读档续局不要重新领票(新票的种子不同,也会让旧局成绩无法提交)。
//   - 开局有频率限制(默认每小时 60 次),超出返回 429,此时可以提示稍后再试。
//   - 领票失败(网络、5xx、429)时可以让玩家离线开局,但这一局没有 run_id,结束时不上报成绩。
//
// mode:普通局为 "ranked",梦蝶局(POST /runs/dream/start)为 "dream"。
type StartRunResponse struct {
	RunId       string `json:"run_id"`
	Mode        string `json:"mode"`
	Seed        string `json:"seed"`
	StartedAtMs int64  `json:"started_at_ms"`
	ExpiresAtMs int64  `json:"expires_at_ms"`
}

func NewStartRunResponse(run *entity.Run) *StartRunResponse {
	return &StartRunResponse{RunId: run.ID, Mode: entity.NormalizeMode(run.Mode), Seed: run.Seed, StartedAtMs: run.StartedAtMs, ExpiresAtMs: run.ExpiresAtMs}
}

func validateRunID(id string) error {
	if !runIDPattern.MatchString(id) {
		return errors.New("run_id is required (from POST /runs/start)")
	}
	return nil
}
