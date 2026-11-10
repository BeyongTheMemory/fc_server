package repository_impl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"fc_server/internal/domain/record/entity"
	"fc_server/internal/domain/record/repository"
)

func newTestHistoryStorage(t *testing.T, queueMax int) *GameHistoryRedisStorage {
	t.Helper()
	return NewGameHistoryRedisStorage(newTestStorage(t).Client(), queueMax)
}

func historyRec(i int, user, runID string, ms int64) *entity.GameHistoryRecord {
	return &entity.GameHistoryRecord{
		ID:     fmt.Sprintf("%032d", i),
		UserID: user,
		Summary: entity.GameHistorySummary{
			ClientRunID: runID, FinishedAtMs: ms - 10, Mode: "ranked",
			Outcome: "stopped", Stage: int64(i), StageName: "大乘 - 圆满", TotalCultivation: "864000",
		},
		CreatedAtMs: ms,
		ClientIP:    "203.0.113.9",
	}
}

func mustSaveHistory(t *testing.T, s *GameHistoryRedisStorage, r *entity.GameHistoryRecord) {
	t.Helper()
	if _, dup, err := s.Save(context.Background(), r); err != nil || dup {
		t.Fatalf("Save(%s/%s) = (dup %v, %v)", r.UserID, r.Summary.ClientRunID, dup, err)
	}
}

func TestHistorySaveWritesIndexPayloadRunAndQueue(t *testing.T) {
	s := newTestHistoryStorage(t, 100)
	ctx := context.Background()
	rec := historyRec(1, "wx_u", "run-1", 1000)
	mustSaveHistory(t, s, rec)

	if ids := s.client.ZRevRange(ctx, s.recentKey("wx_u"), 0, -1).Val(); len(ids) != 1 || ids[0] != rec.ID {
		t.Errorf("recent = %v", ids)
	}
	if v := s.client.Get(ctx, s.runKey("wx_u", "run-1")).Val(); v != rec.ID {
		t.Errorf("run key = %q, want %q", v, rec.ID)
	}
	queued := s.client.LRange(ctx, keyGameRecordQueue, 0, -1).Val()
	if len(queued) != 1 {
		t.Fatalf("queue = %v", queued)
	}
	var item queuedGameRecord
	if err := json.Unmarshal([]byte(queued[0]), &item); err != nil {
		t.Fatalf("queue item: %v", err)
	}
	if item.ID != rec.ID || item.UserID != "wx_u" || item.ClientRunID != "run-1" || item.CreatedAtMs != 1000 || item.ClientIP != "203.0.113.9" {
		t.Errorf("queue item = %+v", item)
	}
	summary, err := DecodeGameHistorySummary(item.Data)
	if err != nil || summary != rec.Summary {
		t.Errorf("queued summary = %+v (%v), want %+v", summary, err, rec.Summary)
	}

	// 队列元素能被同步消费端解码(与旧版记录共用一个队列)
	queue := NewGameRecordRedisQueue(s.client, 100)
	records, count, malformed, err := queue.Peek(ctx, 10)
	if err != nil || count != 1 || malformed != 0 || len(records) != 1 || records[0].ClientRunID != "run-1" {
		t.Errorf("Peek = (%d records, count %d, malformed %d, %v)", len(records), count, malformed, err)
	}
}

func TestHistorySaveDuplicateAndConflict(t *testing.T) {
	s := newTestHistoryStorage(t, 100)
	ctx := context.Background()
	rec := historyRec(1, "wx_u", "run-1", 1000)
	mustSaveHistory(t, s, rec)

	// 相同摘要重试:返回首次记录,不再入队
	retry := historyRec(2, "wx_u", "run-1", 2000)
	retry.Summary = rec.Summary
	saved, dup, err := s.Save(ctx, retry)
	if err != nil || !dup {
		t.Fatalf("duplicate Save = (dup %v, %v)", dup, err)
	}
	if saved.ID != rec.ID || saved.CreatedAtMs != rec.CreatedAtMs || saved.Summary != rec.Summary {
		t.Errorf("duplicate returned = %+v, want original %+v", saved, rec)
	}
	if n := s.client.LLen(ctx, keyGameRecordQueue).Val(); n != 1 {
		t.Errorf("queue after duplicate = %d, want 1", n)
	}

	// 同对局 ID 不同摘要:冲突,原记录不变
	conflict := historyRec(3, "wx_u", "run-1", 3000)
	if _, _, err := s.Save(ctx, conflict); !errors.Is(err, repository.ErrHistoryConflict) {
		t.Fatalf("conflict Save err = %v, want ErrHistoryConflict", err)
	}
	records, _, err := s.List(ctx, "wx_u", nil, 10)
	if err != nil || len(records) != 1 || records[0].ID != rec.ID || records[0].Summary.Stage != 1 {
		t.Errorf("after conflict = %+v (%v)", records, err)
	}

	// 其他账号同名对局 ID 互不影响
	other := historyRec(4, "wx_v", "run-1", 1000)
	mustSaveHistory(t, s, other)
}

func TestHistorySaveQueueFullButDuplicateStillAnswered(t *testing.T) {
	s := newTestHistoryStorage(t, 1)
	ctx := context.Background()
	rec := historyRec(1, "wx_u", "run-1", 1000)
	mustSaveHistory(t, s, rec) // 占满队列(上限 1)

	next := historyRec(2, "wx_u", "run-2", 2000)
	if _, _, err := s.Save(ctx, next); !errors.Is(err, repository.ErrQueueFull) {
		t.Fatalf("Save on full queue err = %v, want ErrQueueFull", err)
	}
	if s.client.Exists(ctx, s.runKey("wx_u", "run-2")).Val() != 0 {
		t.Error("failed save must not leave a run mapping behind")
	}
	// 幂等重试在容量检查之前返回,队列满也能拿到原记录
	retry := historyRec(3, "wx_u", "run-1", 3000)
	retry.Summary = rec.Summary
	if saved, dup, err := s.Save(ctx, retry); err != nil || !dup || saved.ID != rec.ID {
		t.Errorf("duplicate on full queue = (%+v, %v, %v)", saved, dup, err)
	}
}

func TestHistoryRetentionEvictsOldest(t *testing.T) {
	s := newTestHistoryStorage(t, 100)
	s.retention = 3
	ctx := context.Background()
	for i := 1; i <= 4; i++ {
		mustSaveHistory(t, s, historyRec(i, "wx_u", fmt.Sprintf("run-%d", i), int64(1000*i)))
	}
	records, hasMore, err := s.List(ctx, "wx_u", nil, 10)
	if err != nil || hasMore || len(records) != 3 || records[0].Summary.ClientRunID != "run-4" || records[2].Summary.ClientRunID != "run-2" {
		t.Fatalf("after eviction = %+v (hasMore %v, %v)", records, hasMore, err)
	}
	evictedID := fmt.Sprintf("%032d", 1)
	if s.client.HExists(ctx, s.dataKey("wx_u"), evictedID).Val() {
		t.Error("evicted payload must be deleted")
	}
	if s.client.Exists(ctx, s.runKey("wx_u", "run-1")).Val() != 0 {
		t.Error("evicted run mapping must be deleted")
	}

	// 被淘汰的对局 ID 不再去重:同 ID 再次上报按新记录接收
	again := historyRec(9, "wx_u", "run-1", 9000)
	saved, dup, err := s.Save(ctx, again)
	if err != nil || dup || saved.ID != again.ID {
		t.Errorf("re-upload evicted run = (%+v, %v, %v)", saved, dup, err)
	}
}

func TestHistoryListPagination(t *testing.T) {
	s := newTestHistoryStorage(t, 100)
	ctx := context.Background()
	// 1000ms 一条,2000ms 三条(验证同毫秒的 record_id DESC 稳定次序),3000ms 一条
	mustSaveHistory(t, s, historyRec(1, "wx_u", "run-1", 1000))
	mustSaveHistory(t, s, historyRec(3, "wx_u", "run-3", 2000))
	mustSaveHistory(t, s, historyRec(4, "wx_u", "run-4", 2000))
	mustSaveHistory(t, s, historyRec(5, "wx_u", "run-5", 2000))
	mustSaveHistory(t, s, historyRec(7, "wx_u", "run-7", 3000))

	wantOrder := []string{"run-7", "run-5", "run-4", "run-3", "run-1"}
	got := []string{}
	var cursor *entity.HistoryCursor
	pages := 0
	for {
		records, hasMore, err := s.List(ctx, "wx_u", cursor, 2)
		if err != nil {
			t.Fatalf("List page %d: %v", pages, err)
		}
		for _, r := range records {
			got = append(got, r.Summary.ClientRunID)
		}
		pages++
		if !hasMore {
			break
		}
		if len(records) == 0 {
			t.Fatal("hasMore with empty page")
		}
		last := records[len(records)-1]
		cursor = &entity.HistoryCursor{CreatedAtMs: last.CreatedAtMs, RecordID: last.ID}
	}
	if pages != 3 || fmt.Sprint(got) != fmt.Sprint(wantOrder) {
		t.Errorf("pages = %d, order = %v, want 3 pages %v", pages, got, wantOrder)
	}

	// 空账号:空结果
	if records, hasMore, err := s.List(ctx, "wx_none", nil, 10); err != nil || hasMore || len(records) != 0 {
		t.Errorf("empty user List = (%v, %v, %v)", records, hasMore, err)
	}
	// 恰好取完最后一条时 hasMore=false
	if _, hasMore, err := s.List(ctx, "wx_u", nil, 5); err != nil || hasMore {
		t.Errorf("exact page hasMore = %v (%v)", hasMore, err)
	}
}

func TestHistoryStaleRunMappingIsReplaced(t *testing.T) {
	s := newTestHistoryStorage(t, 100)
	ctx := context.Background()
	// run 映射指向不存在的 payload(如历史残留),应按过期处理并接收新摘要
	if err := s.client.Set(ctx, s.runKey("wx_u", "run-1"), "ffffffffffffffffffffffffffffffff", 0).Err(); err != nil {
		t.Fatal(err)
	}
	rec := historyRec(1, "wx_u", "run-1", 1000)
	if saved, dup, err := s.Save(ctx, rec); err != nil || dup || saved.ID != rec.ID {
		t.Errorf("Save over stale mapping = (%+v, %v, %v)", saved, dup, err)
	}
	if v := s.client.Get(ctx, s.runKey("wx_u", "run-1")).Val(); v != rec.ID {
		t.Errorf("run key = %q, want %q", v, rec.ID)
	}
}

func TestHistoryRestoreUser(t *testing.T) {
	s := newTestHistoryStorage(t, 100)
	ctx := context.Background()
	// 先留一条旧在线数据,重建必须整体覆盖
	mustSaveHistory(t, s, historyRec(1, "wx_u", "run-old", 500))

	restored := []*entity.GameHistoryRecord{historyRec(3, "wx_u", "run-3", 3000), historyRec(2, "wx_u", "run-2", 2000)}
	// 重建输入模拟 MySQL 回读:ClientIP 不在 data 列中
	for _, r := range restored {
		r.ClientIP = ""
	}
	if err := s.RestoreUser(ctx, "wx_u", restored); err != nil {
		t.Fatalf("RestoreUser: %v", err)
	}
	records, hasMore, err := s.List(ctx, "wx_u", nil, 10)
	if err != nil || hasMore || len(records) != 2 || records[0].ID != restored[0].ID || records[1].ID != restored[1].ID {
		t.Fatalf("after restore = %+v (hasMore %v, %v)", records, hasMore, err)
	}
	// 重建不触碰持久化队列
	if n := s.client.LLen(ctx, keyGameRecordQueue).Val(); n != 1 {
		t.Errorf("queue after restore = %d, want 1 (only the pre-restore save)", n)
	}
	// 重建后的幂等判定仍然成立:相同摘要返回原记录,不同摘要冲突
	retry := historyRec(8, "wx_u", "run-2", 8000)
	retry.Summary = restored[1].Summary
	if saved, dup, err := s.Save(ctx, retry); err != nil || !dup || saved.ID != restored[1].ID {
		t.Errorf("duplicate after restore = (%+v, %v, %v)", saved, dup, err)
	}
	if _, _, err := s.Save(ctx, historyRec(9, "wx_u", "run-3", 9000)); !errors.Is(err, repository.ErrHistoryConflict) {
		t.Errorf("conflict after restore err = %v, want ErrHistoryConflict", err)
	}
}
