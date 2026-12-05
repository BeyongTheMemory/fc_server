package sync

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// 已迁移的表通过核对;索引定义或列不符时返回 errSchemaOutdated 并指向迁移脚本。核对只读,不改表。
func TestSchemaChecks(t *testing.T) {
	gs, _, db := newTestGameRecordSyncer(t)
	ctx := context.Background()
	gs.schemaReady = false
	if err := gs.ensureSchema(ctx); err != nil {
		t.Fatalf("game record schema check on migrated table: %v", err)
	}
	s, _, _ := newTestSyncer(t)
	s.schemaReady = false
	if err := s.ensureSchema(ctx); err != nil {
		t.Fatalf("rank schema check on migrated table: %v", err)
	}
	err := requireIndex(ctx, db, "player_game_record", "uk_user_active_run", "user_id", "client_run_id")
	if !errors.Is(err, errSchemaOutdated) || !strings.Contains(err.Error(), "deploy/migrations/") ||
		!strings.Contains(err.Error(), "(user_id,active_client_run_id)") {
		t.Errorf("mismatched index err = %v", err)
	}
	if err := requireIndex(ctx, db, "player_game_record", "no_such_index", "user_id"); !errors.Is(err, errSchemaOutdated) {
		t.Errorf("missing index err = %v", err)
	}
	if err := requireColumn(ctx, db, "user_best_score", "no_such_column"); !errors.Is(err, errSchemaOutdated) {
		t.Errorf("missing column err = %v", err)
	}
}
