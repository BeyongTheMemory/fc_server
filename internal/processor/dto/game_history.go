package dto

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"fc_server/internal/domain/rank/entity/vo"
	"fc_server/internal/domain/record/entity"
)

// 结构化历史摘要 POST /game_records(specs/006),需要 `Authorization: Bearer <token>`。
// 保存进账号历史(每账号保留最近 100 局),可立即从 GET /game_records 查询;MySQL 异步持久化。
// 与 POST /upload_game_record(003 任意 JSON 记录)互相独立,后者的记录不会出现在历史里。
//
//	{"client_run_id":"m5v8v8q0-1","finished_at_ms":1793380000000,"mode":"ranked",
//	 "outcome":"stopped","stage":12,"stage_name":"大乘 - 圆满","total_cultivation":"864000"}
//
// 字段(全部必填,且不接受列表之外的字段;种子、手牌、玩家身份不属于历史摘要):
//   - client_run_id:1~96 个 ASCII 字母、数字或连字符,同一局的所有重试中保持不变。
//   - finished_at_ms:客户端完成时间,Unix 毫秒,正整数;仅用于展示,排序分页用服务端接收时间。
//   - mode:ranked(普通局)/ offline(离线局)/ dream(梦蝶局)。
//   - outcome:stopped(止步)/ retired(坐化留宝)。
//   - stage:到达的最高关卡,从 1 开始的安全整数。
//   - stage_name:展示用境界名称,非空,最长 128 个字符。
//   - total_cultivation:整局修为向下取整后的非负十进制整数字符串;必须来自精确的客户端计分值,
//     不接受符号、前导零、小数或科学计数法,最长 320 位(同 004 大数成绩上限)。
//
// 语义与客户端要求:
//   - 一局真正结束(止步或坐化留宝)时才生成摘要;同账号同 client_run_id 的相同摘要重试返回原
//     record_id 且 duplicate=true,摘要不同返回 409(原记录不变)。记录被 100 局留存策略淘汰后,
//     该对局 ID 不再承诺永久去重。
//   - 任一字段不合法整个请求返回 400,不入队、不改变已有记录。
const (
	maxStageNameChars   = 128
	historyDefaultLimit = 20
	historyMaxLimit     = 50
)

var (
	clientRunIDPattern          = regexp.MustCompile(`^[A-Za-z0-9-]{1,96}$`)
	canonicalCultivationPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)
	historyRecordIDPattern      = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

type gameHistoryUploadRequest struct {
	ClientRunId      string          `json:"client_run_id"`
	FinishedAtMs     int64           `json:"finished_at_ms"`
	Mode             string          `json:"mode"`
	Outcome          string          `json:"outcome"`
	Stage            int64           `json:"stage"`
	StageName        string          `json:"stage_name"`
	TotalCultivation json.RawMessage `json:"total_cultivation"`
}

// GameHistoryUploadResponse 生效的历史记录:duplicate=true 表示同对局 ID 的相同摘要已存在,
// record_id 与 created_at_ms 为首次接收时的值。
type GameHistoryUploadResponse struct {
	RecordId    string `json:"record_id"`
	CreatedAtMs int64  `json:"created_at_ms"`
	Duplicate   bool   `json:"duplicate"`
}

// ParseGameHistoryUpload 校验结构化历史摘要请求体(规则见本文件开头),返回领域摘要。
func ParseGameHistoryUpload(body []byte) (entity.GameHistorySummary, error) {
	var zero entity.GameHistorySummary
	if len(bytes.TrimSpace(body)) == 0 {
		return zero, errors.New("request body is required")
	}
	if !utf8.Valid(body) {
		return zero, errors.New("body must be valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var req gameHistoryUploadRequest
	if err := dec.Decode(&req); err != nil {
		return zero, fmt.Errorf("body must be a history summary object: %s", err.Error())
	}
	if dec.Decode(&json.RawMessage{}) != io.EOF {
		return zero, errors.New("body must be a single JSON object")
	}
	if !clientRunIDPattern.MatchString(req.ClientRunId) {
		return zero, errors.New("client_run_id must be 1-96 ASCII letters, digits or hyphens")
	}
	if req.FinishedAtMs < 1 {
		return zero, errors.New("finished_at_ms must be a positive integer (unix milliseconds)")
	}
	if req.Mode != "ranked" && req.Mode != "offline" && req.Mode != "dream" {
		return zero, errors.New("mode must be one of ranked, offline, dream")
	}
	if req.Outcome != "stopped" && req.Outcome != "retired" {
		return zero, errors.New("outcome must be one of stopped, retired")
	}
	if req.Stage < 1 || req.Stage > maxJSONSafeInteger {
		return zero, fmt.Errorf("stage must be a safe integer between 1 and %d", int64(maxJSONSafeInteger))
	}
	if req.StageName == "" || utf8.RuneCountInString(req.StageName) > maxStageNameChars {
		return zero, fmt.Errorf("stage_name must be 1-%d characters", maxStageNameChars)
	}
	cultivation, err := parseCanonicalCultivation(req.TotalCultivation)
	if err != nil {
		return zero, err
	}
	return entity.GameHistorySummary{
		ClientRunID:      req.ClientRunId,
		FinishedAtMs:     req.FinishedAtMs,
		Mode:             req.Mode,
		Outcome:          req.Outcome,
		Stage:            req.Stage,
		StageName:        req.StageName,
		TotalCultivation: cultivation,
	}, nil
}

// parseCanonicalCultivation 历史摘要只接受规范十进制整数字符串(不同于 /upload_score 的兼容解析):
// 大数成绩改造后客户端持有精确值,不再需要科学计数法或 JSON 整数兼容。
func parseCanonicalCultivation(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return "", errors.New("total_cultivation is required")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", errors.New("total_cultivation must be a decimal integer string")
	}
	if !canonicalCultivationPattern.MatchString(s) {
		return "", errors.New("total_cultivation must be a canonical non-negative decimal integer string (no sign, leading zeros, fractions or exponents)")
	}
	if len(s) > vo.MaxCultivationDigits {
		return "", fmt.Errorf("total_cultivation exceeds %d digits", vo.MaxCultivationDigits)
	}
	return s, nil
}

// GET /game_records 查询当前账号的历史摘要(需要 token;归属只取自 token,不接受 user_id 参数)。
//
//	GET /game_records?limit=20&cursor=<上一页返回的 next_cursor>
//
// Query:
//   - limit(可选):每页条数,默认 20,范围 1~50。
//   - cursor(可选):不透明游标,取上一页响应的 next_cursor;客户端不要解析或拼造。
//
// 返回按 created_at_ms DESC, record_id DESC 排列,只含结构化历史摘要(旧版任意 JSON 记录不返回),
// 每账号最多可翻到最近 100 局。没有记录时 records 为空数组、next_cursor 为 null、has_more=false。
// limit 或 cursor 非法返回 400,不会退化为第一页。

// ParseHistoryQuery 解析并校验 GET /game_records 的 query 参数。
func ParseHistoryQuery(limitStr, cursorStr string) (int, *entity.HistoryCursor, error) {
	limit := historyDefaultLimit
	if limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 || n > historyMaxLimit {
			return 0, nil, fmt.Errorf("limit must be an integer between 1 and %d", historyMaxLimit)
		}
		limit = n
	}
	var cursor *entity.HistoryCursor
	if cursorStr != "" {
		c, err := decodeHistoryCursor(cursorStr)
		if err != nil {
			return 0, nil, err
		}
		cursor = c
	}
	return limit, cursor, nil
}

// EncodeHistoryCursor 把分页位置编码为不透明游标(created_at_ms 与 record_id 两个边界字段)。
func EncodeHistoryCursor(c entity.HistoryCursor) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.CreatedAtMs, 10) + ":" + c.RecordID))
}

func decodeHistoryCursor(s string) (*entity.HistoryCursor, error) {
	invalid := errors.New("cursor is invalid; use next_cursor from the previous page")
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, invalid
	}
	ms, id, ok := strings.Cut(string(raw), ":")
	if !ok || !historyRecordIDPattern.MatchString(id) {
		return nil, invalid
	}
	createdAtMs, err := strconv.ParseInt(ms, 10, 64)
	if err != nil || createdAtMs < 1 {
		return nil, invalid
	}
	return &entity.HistoryCursor{CreatedAtMs: createdAtMs, RecordID: id}, nil
}

// GameHistoryRecordDto 一条历史摘要。created_at_ms 为服务端接收时间(排序、分页依据),
// finished_at_ms 为客户端完成时间(展示用对局日期)。
type GameHistoryRecordDto struct {
	RecordId         string `json:"record_id"`
	ClientRunId      string `json:"client_run_id"`
	CreatedAtMs      int64  `json:"created_at_ms"`
	FinishedAtMs     int64  `json:"finished_at_ms"`
	Mode             string `json:"mode"`
	Outcome          string `json:"outcome"`
	Stage            int64  `json:"stage"`
	StageName        string `json:"stage_name"`
	TotalCultivation string `json:"total_cultivation"`
}

func NewGameHistoryRecordDto(r *entity.GameHistoryRecord) *GameHistoryRecordDto {
	return &GameHistoryRecordDto{
		RecordId:         r.ID,
		ClientRunId:      r.Summary.ClientRunID,
		CreatedAtMs:      r.CreatedAtMs,
		FinishedAtMs:     r.Summary.FinishedAtMs,
		Mode:             r.Summary.Mode,
		Outcome:          r.Summary.Outcome,
		Stage:            r.Summary.Stage,
		StageName:        r.Summary.StageName,
		TotalCultivation: r.Summary.TotalCultivation,
	}
}

// GameHistoryListResponse 历史摘要列表。has_more=true 时 next_cursor 非空,
// 作为下一页的 cursor;最后一页 next_cursor 为 null。
type GameHistoryListResponse struct {
	Records    []*GameHistoryRecordDto `json:"records"`
	NextCursor *string                 `json:"next_cursor"`
	HasMore    bool                    `json:"has_more"`
}
