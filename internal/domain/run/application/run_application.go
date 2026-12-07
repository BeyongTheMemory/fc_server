package application

import (
	"context"
	"errors"

	"fc_server/internal/domain/run/entity"
)

var (
	ErrRunNotFound = errors.New("invalid or expired run_id")                            // → 400
	ErrRunConflict = errors.New("a different score was already submitted for this run") // → 409
	ErrRunTooFast  = errors.New("run finished faster than possible")                    // → 400
	ErrTooManyRuns = errors.New("too many runs started")                                // → 429
	ErrInvalidSeed = errors.New("invalid seed")                                         // → 400
	ErrUnavailable = errors.New("run storage unavailable")                              // → 503
)

type RunApplication interface {
	// Start 签发普通局对局票(mode=ranked),种子由服务端生成。
	Start(ctx context.Context, userID string) (*entity.Run, error)
	// StartDream 签发梦蝶局对局票(mode=dream),种子为玩家输入、已由 entity.NormalizeDreamSeed 规范化。
	// 与 Start 共用开局频率限制与有效期。
	StartDream(ctx context.Context, userID, seed string) (*entity.Run, error)
	// AuthorizeScore 校验玩家凭 runID 上报到达 stage 关的成绩是否被允许,并占用本局唯一的提交名额。
	// fingerprint 唯一标识这份成绩(同一成绩重试返回成功,不同成绩返回 ErrRunConflict)。
	// 返回票据(含不可变的 mode 与 seed),调用方据 mode 决定成绩进哪类榜单。
	AuthorizeScore(ctx context.Context, userID, runID string, stage int64, fingerprint string) (*entity.Run, error)
	// PrecheckScore 只读地执行 AuthorizeScore 的同一组校验(票存在且属于玩家、耗时、已提交的成绩是否冲突),
	// 不占用提交名额。用于在昂贵或可能失败的前置步骤(如昵称审核)之前尽早拒绝;
	// 通过后仍须调用 AuthorizeScore 原子占票,并发下每张票只接受一种成绩由后者保证。
	PrecheckScore(ctx context.Context, userID, runID string, stage int64, fingerprint string) error
}
