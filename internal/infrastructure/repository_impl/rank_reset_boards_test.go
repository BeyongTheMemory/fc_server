package repository_impl

import (
	"context"
	"testing"

	"fc_server/internal/domain/rank/application/impl"
	"fc_server/internal/domain/rank/entity"
	"fc_server/internal/domain/rank/entity/vo"
)

// 清榜后,玩家实际看到的三类榜(天榜、地榜、人榜)的总/月/周榜全部为空;好友关系不在 lb: 下,不受影响。
func TestDeleteAllBoardsEmptiesGlobalRegionAndFriendBoards(t *testing.T) {
	s := newTestStorage(t)
	ctx := context.Background()
	impl.Init(s, 100, 1)
	friend := &vo.UserInfo{UserId: "u_f", UserName: "好友"}
	mustUpload(t, s, locFull, userA, sc(5, 1, 1))
	mustUpload(t, s, locFull, friend, sc(6, 1, 1))

	count := func() (global, region, friends int) {
		t.Helper()
		boards, err := impl.GetRankApplicationImpl().GetRank(ctx, locFull, userA.UserId, []string{friend.UserId})
		if err != nil {
			t.Fatalf("GetRank: %v", err)
		}
		sum := func(rs []*entity.RankResult) (n int) {
			for _, r := range rs {
				n += len(r.ScoreMetaList)
			}
			return n
		}
		return sum(boards.Global), sum(boards.Region), sum(boards.Friend)
	}
	// 三个窗口(总/月/周)各 2 人
	if g, r, f := count(); g != 6 || r != 6 || f != 6 {
		t.Fatalf("before reset global/region/friend = %d/%d/%d, want 6/6/6", g, r, f)
	}
	if _, err := s.DeleteAllBoards(ctx); err != nil {
		t.Fatal(err)
	}
	if g, r, f := count(); g != 0 || r != 0 || f != 0 {
		t.Errorf("after reset global/region/friend = %d/%d/%d, want all empty", g, r, f)
	}
}
