package impl

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"fc_server/internal/domain/record/application"
	"fc_server/internal/domain/record/entity"
	"fc_server/internal/domain/record/repository"
)

type fakeQueue struct {
	records []*entity.GameRecord
	err     error
}

func (q *fakeQueue) Append(_ context.Context, r *entity.GameRecord) error {
	if q.err != nil {
		return q.err
	}
	q.records = append(q.records, r)
	return nil
}

type fakeHistory struct {
	saved     []*entity.GameHistoryRecord
	duplicate bool
	hasMore   bool
	err       error
}

func (h *fakeHistory) Save(_ context.Context, r *entity.GameHistoryRecord) (*entity.GameHistoryRecord, bool, error) {
	if h.err != nil {
		return nil, false, h.err
	}
	h.saved = append(h.saved, r)
	return r, h.duplicate, nil
}

func (h *fakeHistory) List(_ context.Context, _ string, _ *entity.HistoryCursor, _ int) ([]*entity.GameHistoryRecord, bool, error) {
	if h.err != nil {
		return nil, false, h.err
	}
	return h.saved, h.hasMore, nil
}

func TestAppendAssignsIDAndTime(t *testing.T) {
	q := &fakeQueue{}
	app := New(q, &fakeHistory{})
	app.now = func() time.Time { return time.UnixMilli(1_800_000_000_123) }

	r1, err := app.Append(context.Background(), "wx_u", []byte(`{"stage":3}`), "203.0.113.9")
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	r2, _ := app.Append(context.Background(), "wx_u", []byte(`{"stage":4}`), "203.0.113.9")
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(r1.ID) || r1.ID == r2.ID {
		t.Errorf("ids = %q, %q; want distinct 32-hex", r1.ID, r2.ID)
	}
	if r1.UserID != "wx_u" || string(r1.Data) != `{"stage":3}` || r1.CreatedAtMs != 1_800_000_000_123 || r1.ClientIP != "203.0.113.9" {
		t.Errorf("record = %+v", r1)
	}
	if len(q.records) != 2 {
		t.Errorf("queued = %d, want 2", len(q.records))
	}
}

func TestAppendQueueErrorsAreUnavailable(t *testing.T) {
	for _, qerr := range []error{repository.ErrQueueFull, errors.New("redis down")} {
		app := New(&fakeQueue{err: qerr}, &fakeHistory{})
		if _, err := app.Append(context.Background(), "wx_u", []byte(`{}`), "203.0.113.9"); !errors.Is(err, application.ErrUnavailable) {
			t.Errorf("queue err %v → %v, want ErrUnavailable", qerr, err)
		}
	}
}

var testSummary = entity.GameHistorySummary{
	ClientRunID: "run-1", FinishedAtMs: 1_793_380_000_000, Mode: "ranked",
	Outcome: "stopped", Stage: 12, StageName: "大乘 - 圆满", TotalCultivation: "864000",
}

func TestAppendHistoryAssignsIDAndTime(t *testing.T) {
	h := &fakeHistory{}
	app := New(&fakeQueue{}, h)
	app.now = func() time.Time { return time.UnixMilli(1_800_000_000_123) }

	r1, dup, err := app.AppendHistory(context.Background(), "wx_u", testSummary, "203.0.113.9")
	if err != nil || dup {
		t.Fatalf("AppendHistory = (%v, %v)", dup, err)
	}
	r2, _, _ := app.AppendHistory(context.Background(), "wx_u", testSummary, "203.0.113.9")
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(r1.ID) || r1.ID == r2.ID {
		t.Errorf("ids = %q, %q; want distinct 32-hex", r1.ID, r2.ID)
	}
	if r1.UserID != "wx_u" || r1.Summary != testSummary || r1.CreatedAtMs != 1_800_000_000_123 || r1.ClientIP != "203.0.113.9" {
		t.Errorf("record = %+v", r1)
	}
	if len(h.saved) != 2 {
		t.Errorf("saved = %d, want 2", len(h.saved))
	}
}

func TestAppendHistoryDuplicateIsPassedThrough(t *testing.T) {
	app := New(&fakeQueue{}, &fakeHistory{duplicate: true})
	if _, dup, err := app.AppendHistory(context.Background(), "wx_u", testSummary, ""); err != nil || !dup {
		t.Errorf("AppendHistory = (%v, %v), want duplicate=true", dup, err)
	}
}

func TestAppendHistoryErrorMapping(t *testing.T) {
	for serr, want := range map[error]error{
		repository.ErrHistoryConflict: application.ErrHistoryConflict,
		repository.ErrQueueFull:       application.ErrUnavailable,
		errors.New("redis down"):      application.ErrUnavailable,
	} {
		app := New(&fakeQueue{}, &fakeHistory{err: serr})
		if _, _, err := app.AppendHistory(context.Background(), "wx_u", testSummary, ""); !errors.Is(err, want) {
			t.Errorf("store err %v → %v, want %v", serr, err, want)
		}
	}
}

func TestListHistory(t *testing.T) {
	h := &fakeHistory{hasMore: true}
	app := New(&fakeQueue{}, h)
	saved, _, err := app.AppendHistory(context.Background(), "wx_u", testSummary, "")
	if err != nil {
		t.Fatalf("AppendHistory: %v", err)
	}
	records, hasMore, err := app.ListHistory(context.Background(), "wx_u", &entity.HistoryCursor{CreatedAtMs: 1, RecordID: saved.ID}, 20)
	if err != nil || !hasMore || len(records) != 1 || records[0].ID != saved.ID {
		t.Errorf("ListHistory = (%d records, hasMore %v, %v)", len(records), hasMore, err)
	}

	app = New(&fakeQueue{}, &fakeHistory{err: errors.New("redis down")})
	if _, _, err := app.ListHistory(context.Background(), "wx_u", nil, 20); !errors.Is(err, application.ErrUnavailable) {
		t.Errorf("ListHistory err = %v, want ErrUnavailable", err)
	}
}
