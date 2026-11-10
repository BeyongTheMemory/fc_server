package impl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"fc_server/internal/domain/record/application"
	"fc_server/internal/domain/record/entity"
	"fc_server/internal/domain/record/repository"
)

var (
	gameRecordApplicationImpl *GameRecordApplicationImpl
	_                         application.GameRecordApplication = (*GameRecordApplicationImpl)(nil)
)

func Init(queue repository.GameRecordQueue, history repository.GameHistoryStore) {
	gameRecordApplicationImpl = New(queue, history)
}

func GetGameRecordApplicationImpl() application.GameRecordApplication {
	if gameRecordApplicationImpl == nil {
		panic("gameRecordApplicationImpl is not initialized")
	}
	return gameRecordApplicationImpl
}

type GameRecordApplicationImpl struct {
	queue   repository.GameRecordQueue
	history repository.GameHistoryStore
	now     func() time.Time
}

func New(queue repository.GameRecordQueue, history repository.GameHistoryStore) *GameRecordApplicationImpl {
	return &GameRecordApplicationImpl{queue: queue, history: history, now: time.Now}
}

func (a *GameRecordApplicationImpl) Append(ctx context.Context, userID string, data []byte, clientIP string) (*entity.GameRecord, error) {
	id, err := newRecordID()
	if err != nil {
		return nil, fmt.Errorf("generate record id: %w", err)
	}
	record := &entity.GameRecord{
		ID:          id,
		UserID:      userID,
		Data:        data,
		CreatedAtMs: a.now().UnixMilli(),
		ClientIP:    clientIP,
	}
	if err := a.queue.Append(ctx, record); err != nil {
		return nil, fmt.Errorf("%w: %w", application.ErrUnavailable, err)
	}
	return record, nil
}

func (a *GameRecordApplicationImpl) AppendHistory(ctx context.Context, userID string, summary entity.GameHistorySummary, clientIP string) (*entity.GameHistoryRecord, bool, error) {
	id, err := newRecordID()
	if err != nil {
		return nil, false, fmt.Errorf("generate record id: %w", err)
	}
	record := &entity.GameHistoryRecord{
		ID:          id,
		UserID:      userID,
		Summary:     summary,
		CreatedAtMs: a.now().UnixMilli(),
		ClientIP:    clientIP,
	}
	saved, duplicate, err := a.history.Save(ctx, record)
	switch {
	case errors.Is(err, repository.ErrHistoryConflict):
		return nil, false, fmt.Errorf("%w: %s", application.ErrHistoryConflict, summary.ClientRunID)
	case err != nil:
		return nil, false, fmt.Errorf("%w: %w", application.ErrUnavailable, err)
	}
	return saved, duplicate, nil
}

func (a *GameRecordApplicationImpl) ListHistory(ctx context.Context, userID string, cursor *entity.HistoryCursor, limit int) ([]*entity.GameHistoryRecord, bool, error) {
	records, hasMore, err := a.history.List(ctx, userID, cursor, limit)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", application.ErrUnavailable, err)
	}
	return records, hasMore, nil
}

func newRecordID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
