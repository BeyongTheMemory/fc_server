// Package daofriendtest 提供 daofriend 领域接口的内存实现,供各层测试隔离 Redis。
package daofriendtest

import (
	"context"
	"sync"
	"time"

	"fc_server/internal/domain/daofriend/entity"
	"fc_server/internal/domain/daofriend/repository"
)

// InviteCodes 内存邀请码存储,语义与 Redis 实现一致。
type InviteCodes struct {
	mu     sync.Mutex
	ByUser map[string]string
	ByCode map[string]string
	Err    error
}

func NewInviteCodes() *InviteCodes {
	return &InviteCodes{ByUser: map[string]string{}, ByCode: map[string]string{}}
}

func (s *InviteCodes) GetOrCreate(_ context.Context, c *entity.InviteCode) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return "", s.Err
	}
	if code, ok := s.ByUser[c.UserID]; ok {
		return code, nil
	}
	if _, taken := s.ByCode[c.Code]; taken {
		return "", repository.ErrInviteCodeTaken
	}
	s.ByUser[c.UserID] = c.Code
	s.ByCode[c.Code] = c.UserID
	return c.Code, nil
}

func (s *InviteCodes) Owner(_ context.Context, code string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return "", s.Err
	}
	return s.ByCode[code], nil
}

// Relations 内存道友关系存储,按 (UserLow, UserHigh) 去重。
type Relations struct {
	mu   sync.Mutex
	Data map[[2]string]entity.Relation
	Err  error
}

func NewRelations() *Relations {
	return &Relations{Data: map[[2]string]entity.Relation{}}
}

func (s *Relations) Bind(_ context.Context, r *entity.Relation) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Err != nil {
		return false, s.Err
	}
	key := [2]string{r.UserLow, r.UserHigh}
	if _, ok := s.Data[key]; ok {
		return false, nil
	}
	s.Data[key] = *r
	return true, nil
}

// Len 关系条数。
func (s *Relations) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Data)
}

// Limiter 内存固定窗口计数(不模拟窗口过期)。
type Limiter struct {
	mu     sync.Mutex
	counts map[string]int
	Err    error
}

func NewLimiter() *Limiter { return &Limiter{counts: map[string]int{}} }

func (l *Limiter) Allow(_ context.Context, key string, limit int, _ time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Err != nil {
		return false, l.Err
	}
	l.counts[key]++
	return l.counts[key] <= limit, nil
}
