package processor

import (
	"context"
	"fmt"

	"fc_server/internal/domain/record/application/impl"
	"fc_server/internal/domain/record/entity"
	"fc_server/internal/processor/dto"
)

// UploadGameRecord 为已认证玩家追加一条游戏记录;body 是原始请求体(JSON 对象)。
func UploadGameRecord(ctx context.Context, userID, clientIP string, body []byte) (*dto.GameRecordResponse, error) {
	data, err := dto.NormalizeGameRecord(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidParam, err.Error())
	}
	record, err := impl.GetGameRecordApplicationImpl().Append(ctx, userID, data, clientIP)
	if err != nil {
		return nil, err
	}
	return &dto.GameRecordResponse{RecordId: record.ID, CreatedAtMs: record.CreatedAtMs}, nil
}

// UploadGameHistory 为已认证玩家保存一局结构化历史摘要(POST /game_records,specs/006);
// body 是原始请求体,校验与幂等/冲突语义见 dto/game_history.go。
func UploadGameHistory(ctx context.Context, userID, clientIP string, body []byte) (*dto.GameHistoryUploadResponse, error) {
	summary, err := dto.ParseGameHistoryUpload(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidParam, err.Error())
	}
	record, duplicate, err := impl.GetGameRecordApplicationImpl().AppendHistory(ctx, userID, summary, clientIP)
	if err != nil {
		return nil, err
	}
	return &dto.GameHistoryUploadResponse{RecordId: record.ID, CreatedAtMs: record.CreatedAtMs, Duplicate: duplicate}, nil
}

// FetchGameRecords 分页查询已认证玩家的历史摘要(GET /game_records,specs/006)。
// limitStr、cursorStr 来自 query string,校验规则见 dto.ParseHistoryQuery。
func FetchGameRecords(ctx context.Context, userID, limitStr, cursorStr string) (*dto.GameHistoryListResponse, error) {
	limit, cursor, err := dto.ParseHistoryQuery(limitStr, cursorStr)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidParam, err.Error())
	}
	records, hasMore, err := impl.GetGameRecordApplicationImpl().ListHistory(ctx, userID, cursor, limit)
	if err != nil {
		return nil, err
	}
	resp := &dto.GameHistoryListResponse{Records: make([]*dto.GameHistoryRecordDto, 0, len(records)), HasMore: hasMore}
	for _, r := range records {
		resp.Records = append(resp.Records, dto.NewGameHistoryRecordDto(r))
	}
	if hasMore && len(records) > 0 {
		last := records[len(records)-1]
		next := dto.EncodeHistoryCursor(entity.HistoryCursor{CreatedAtMs: last.CreatedAtMs, RecordID: last.ID})
		resp.NextCursor = &next
	}
	return resp, nil
}
