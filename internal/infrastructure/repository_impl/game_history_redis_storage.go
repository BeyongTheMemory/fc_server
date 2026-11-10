package repository_impl

import (
	"context"
	"encoding/json"
	"fmt"

	"fc_server/internal/domain/record/entity"
	"fc_server/internal/domain/record/repository"

	"github.com/redis/go-redis/v9"
)

// GameHistoryRetention 每账号保留的结构化历史摘要条数(specs/006)。
const GameHistoryRetention = 100

// Redis key 方案(结构化历史摘要,specs/006):
//
//	在线索引:   game_record:history:{user_id}:recent              ZSET member=record_id score=created_at_ms,只保留最近 100 个
//	摘要内容:   game_record:history:{user_id}:data                HASH record_id → storedHistoryRecord(JSON)
//	幂等映射:   game_record:history:{user_id}:run:{client_run_id} STRING → record_id,随淘汰一起删除
//	持久化队列: 复用 game_record:queue(game_record_redis_queue.go)
const keyPrefixGameHistory = "game_record:history:"

// luaSaveHistory 原子保存一条摘要。顺序(specs/006 data-model):先按 run 映射判重
// (相同摘要幂等返回、不同摘要拒绝,都发生在队列容量检查之前),再检查队列容量,
// 然后一次性写入 run 映射、摘要内容、在线索引与持久化队列,最后把索引裁剪到保留上限,
// 被淘汰记录的摘要内容与 run 映射同步删除。run 映射指向的摘要已不存在时视为过期残留,照常接收新摘要。
// 返回 {状态, 内容}:1 新记录 / 0 幂等重复(内容为已有记录 JSON) / -2 摘要冲突 / -1 队列已满;非 0 时内容为空串。
const luaSaveHistory = `
local existingId = redis.call('GET', KEYS[3])
if existingId then
  local raw = redis.call('HGET', KEYS[2], existingId)
  if raw then
    if cjson.decode(raw)['summary'] == ARGV[5] then
      return {0, raw}
    end
    return {-2, ''}
  end
  redis.call('DEL', KEYS[3])
end
if redis.call('LLEN', KEYS[4]) >= tonumber(ARGV[6]) then
  return {-1, ''}
end
redis.call('SET', KEYS[3], ARGV[1])
redis.call('HSET', KEYS[2], ARGV[1], ARGV[3])
redis.call('ZADD', KEYS[1], ARGV[2], ARGV[1])
redis.call('RPUSH', KEYS[4], ARGV[4])
local over = redis.call('ZCARD', KEYS[1]) - tonumber(ARGV[7])
if over > 0 then
  local evicted = redis.call('ZRANGE', KEYS[1], 0, over - 1)
  for i = 1, #evicted do
    local raw = redis.call('HGET', KEYS[2], evicted[i])
    if raw then
      local runKey = ARGV[8] .. cjson.decode(raw)['client_run_id']
      if redis.call('GET', runKey) == evicted[i] then
        redis.call('DEL', runKey)
      end
      redis.call('HDEL', KEYS[2], evicted[i])
    end
    redis.call('ZREM', KEYS[1], evicted[i])
  end
end
return {1, ''}
`

// luaListHistory 按 created_at_ms DESC, record_id DESC 返回游标之后(不含)至多 limit 条摘要 JSON。
// 集合最多只有保留上限条,整扫一遍即可;游标为 (ARGV[1] 创建时间, ARGV[2] record_id),ARGV[1] 为 0 表示第一页。
// 返回 {是否还有更多, 摘要 JSON 数组}。
const luaListHistory = `
local entries = redis.call('ZREVRANGE', KEYS[1], 0, -1, 'WITHSCORES')
local curMs = tonumber(ARGV[1])
local curId = ARGV[2]
local limit = tonumber(ARGV[3])
local out = {}
local more = 0
for i = 1, #entries, 2 do
  local id = entries[i]
  local ms = tonumber(entries[i + 1])
  local after = true
  if curMs > 0 and (ms > curMs or (ms == curMs and id >= curId)) then
    after = false
  end
  if after then
    if #out >= limit then
      more = 1
      break
    end
    local raw = redis.call('HGET', KEYS[2], id)
    if raw then
      out[#out + 1] = raw
    end
  end
end
return {more, out}
`

var (
	saveHistoryScript = redis.NewScript(luaSaveHistory)
	listHistoryScript = redis.NewScript(luaListHistory)
)

// storedHistoryRecord 摘要内容 HASH 的值。Summary 是规范化的客户端摘要 JSON 文本:
// 幂等判定对它做字节级比较(规范形式由 EncodeGameHistorySummary 保证),查询时再解码为字段。
type storedHistoryRecord struct {
	RecordID    string `json:"record_id"`
	ClientRunID string `json:"client_run_id"`
	CreatedAtMs int64  `json:"created_at_ms"`
	ClientIP    string `json:"client_ip,omitempty"`
	Summary     string `json:"summary"`
}

// historySummaryJSON 客户端摘要的规范 JSON 形式:字段顺序固定,由 json.Marshal 保证字节确定性;
// 同时作为持久化队列元素的 data,写入 MySQL 的 data 列(sync/game_record_mysql_sync.go)。
type historySummaryJSON struct {
	ClientRunID      string `json:"client_run_id"`
	FinishedAtMs     int64  `json:"finished_at_ms"`
	Mode             string `json:"mode"`
	Outcome          string `json:"outcome"`
	Stage            int64  `json:"stage"`
	StageName        string `json:"stage_name"`
	TotalCultivation string `json:"total_cultivation"`
}

// EncodeGameHistorySummary 摘要的规范 JSON,作为幂等比较与持久化的内容。
func EncodeGameHistorySummary(s entity.GameHistorySummary) ([]byte, error) {
	data, err := json.Marshal(historySummaryJSON{
		ClientRunID:      s.ClientRunID,
		FinishedAtMs:     s.FinishedAtMs,
		Mode:             s.Mode,
		Outcome:          s.Outcome,
		Stage:            s.Stage,
		StageName:        s.StageName,
		TotalCultivation: s.TotalCultivation,
	})
	if err != nil {
		return nil, fmt.Errorf("encode history summary: %w", err)
	}
	return data, nil
}

// DecodeGameHistorySummary 解析摘要 JSON。兼容 MySQL JSON 列回读的等价形式(键序、空白可能不同),
// 重建在线数据时须经 EncodeGameHistorySummary 重新规范化后再存储。
func DecodeGameHistorySummary(data []byte) (entity.GameHistorySummary, error) {
	var s historySummaryJSON
	if err := json.Unmarshal(data, &s); err != nil {
		return entity.GameHistorySummary{}, fmt.Errorf("decode history summary: %w", err)
	}
	if s.ClientRunID == "" {
		return entity.GameHistorySummary{}, fmt.Errorf("decode history summary: client_run_id is empty")
	}
	return entity.GameHistorySummary{
		ClientRunID:      s.ClientRunID,
		FinishedAtMs:     s.FinishedAtMs,
		Mode:             s.Mode,
		Outcome:          s.Outcome,
		Stage:            s.Stage,
		StageName:        s.StageName,
		TotalCultivation: s.TotalCultivation,
	}, nil
}

var _ repository.GameHistoryStore = (*GameHistoryRedisStorage)(nil)

// GameHistoryRedisStorage 结构化历史摘要的在线存储:每账号最近 100 条可查询,
// 写入复用游戏记录持久化队列(同一个积压上限)。
type GameHistoryRedisStorage struct {
	client    *redis.Client
	queueMax  int
	retention int
}

func NewGameHistoryRedisStorage(client *redis.Client, queueMaxLen int) *GameHistoryRedisStorage {
	return &GameHistoryRedisStorage{client: client, queueMax: queueMaxLen, retention: GameHistoryRetention}
}

func (s *GameHistoryRedisStorage) recentKey(userID string) string {
	return keyPrefixGameHistory + userID + ":recent"
}

func (s *GameHistoryRedisStorage) dataKey(userID string) string {
	return keyPrefixGameHistory + userID + ":data"
}

func (s *GameHistoryRedisStorage) runKeyPrefix(userID string) string {
	return keyPrefixGameHistory + userID + ":run:"
}

func (s *GameHistoryRedisStorage) runKey(userID, clientRunID string) string {
	return s.runKeyPrefix(userID) + clientRunID
}

func (s *GameHistoryRedisStorage) Save(ctx context.Context, record *entity.GameHistoryRecord) (*entity.GameHistoryRecord, bool, error) {
	summary, err := EncodeGameHistorySummary(record.Summary)
	if err != nil {
		return nil, false, err
	}
	payload, err := json.Marshal(storedHistoryRecord{
		RecordID:    record.ID,
		ClientRunID: record.Summary.ClientRunID,
		CreatedAtMs: record.CreatedAtMs,
		ClientIP:    record.ClientIP,
		Summary:     string(summary),
	})
	if err != nil {
		return nil, false, fmt.Errorf("encode history record: %w", err)
	}
	queueItem, err := json.Marshal(queuedGameRecord{
		ID:          record.ID,
		UserID:      record.UserID,
		CreatedAtMs: record.CreatedAtMs,
		ClientIP:    record.ClientIP,
		Data:        json.RawMessage(summary),
		ClientRunID: record.Summary.ClientRunID,
	})
	if err != nil {
		return nil, false, fmt.Errorf("encode history queue item: %w", err)
	}
	res, err := saveHistoryScript.Run(ctx, s.client,
		[]string{s.recentKey(record.UserID), s.dataKey(record.UserID), s.runKey(record.UserID, record.Summary.ClientRunID), keyGameRecordQueue},
		record.ID, record.CreatedAtMs, payload, queueItem, string(summary), s.queueMax, s.retention, s.runKeyPrefix(record.UserID),
	).Slice()
	if err != nil {
		return nil, false, fmt.Errorf("save history record: %w", err)
	}
	if len(res) != 2 {
		return nil, false, fmt.Errorf("save history record: unexpected script reply %v", res)
	}
	status, _ := res[0].(int64)
	switch status {
	case 1:
		return record, false, nil
	case 0:
		raw, _ := res[1].(string)
		existing, err := decodeStoredHistory(record.UserID, []byte(raw))
		if err != nil {
			return nil, false, fmt.Errorf("decode existing history record: %w", err)
		}
		return existing, true, nil
	case -1:
		return nil, false, repository.ErrQueueFull
	case -2:
		return nil, false, repository.ErrHistoryConflict
	default:
		return nil, false, fmt.Errorf("save history record: unexpected status %d", status)
	}
}

func (s *GameHistoryRedisStorage) List(ctx context.Context, userID string, cursor *entity.HistoryCursor, limit int) ([]*entity.GameHistoryRecord, bool, error) {
	curMs, curID := int64(0), ""
	if cursor != nil {
		curMs, curID = cursor.CreatedAtMs, cursor.RecordID
	}
	res, err := listHistoryScript.Run(ctx, s.client,
		[]string{s.recentKey(userID), s.dataKey(userID)}, curMs, curID, limit).Slice()
	if err != nil {
		return nil, false, fmt.Errorf("list history records: %w", err)
	}
	if len(res) != 2 {
		return nil, false, fmt.Errorf("list history records: unexpected script reply %v", res)
	}
	more, _ := res[0].(int64)
	items, _ := res[1].([]interface{})
	records := make([]*entity.GameHistoryRecord, 0, len(items))
	for _, item := range items {
		raw, _ := item.(string)
		record, err := decodeStoredHistory(userID, []byte(raw))
		if err != nil {
			return nil, false, fmt.Errorf("decode history record: %w", err)
		}
		records = append(records, record)
	}
	return records, more == 1, nil
}

// RestoreUser 用持久副本重建该账号的在线历史(specs/006 恢复路径):覆盖 recent 索引与 data 内容,
// 并重建 run 映射。records 按新→旧给出,数量不超过保留上限;重建不写持久化队列。
// 旧 run 映射若指向已不存在的记录,会在该对局 ID 下次写入时按过期残留清理(见 luaSaveHistory)。
func (s *GameHistoryRedisStorage) RestoreUser(ctx context.Context, userID string, records []*entity.GameHistoryRecord) error {
	pipe := s.client.TxPipeline()
	pipe.Del(ctx, s.recentKey(userID), s.dataKey(userID))
	for _, record := range records {
		summary, err := EncodeGameHistorySummary(record.Summary)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(storedHistoryRecord{
			RecordID:    record.ID,
			ClientRunID: record.Summary.ClientRunID,
			CreatedAtMs: record.CreatedAtMs,
			ClientIP:    record.ClientIP,
			Summary:     string(summary),
		})
		if err != nil {
			return fmt.Errorf("encode history record: %w", err)
		}
		pipe.ZAdd(ctx, s.recentKey(userID), redis.Z{Score: float64(record.CreatedAtMs), Member: record.ID})
		pipe.HSet(ctx, s.dataKey(userID), record.ID, string(payload))
		pipe.Set(ctx, s.runKey(userID, record.Summary.ClientRunID), record.ID, 0)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("restore history for %s: %w", userID, err)
	}
	return nil
}

func decodeStoredHistory(userID string, raw []byte) (*entity.GameHistoryRecord, error) {
	var stored storedHistoryRecord
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	summary, err := DecodeGameHistorySummary([]byte(stored.Summary))
	if err != nil {
		return nil, err
	}
	return &entity.GameHistoryRecord{
		ID:          stored.RecordID,
		UserID:      userID,
		Summary:     summary,
		CreatedAtMs: stored.CreatedAtMs,
		ClientIP:    stored.ClientIP,
	}, nil
}
