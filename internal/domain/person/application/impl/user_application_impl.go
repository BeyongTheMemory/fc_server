package impl

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"fc_server/internal/domain/person/application"
	"fc_server/internal/domain/person/entity"
	"fc_server/internal/domain/person/entity/vo"
	"fc_server/internal/domain/person/provider"
	"fc_server/internal/domain/person/repository"
)

const (
	tokenBytes     = 32
	maxTokenLength = 256
	loginLimitKey  = "login:"
	// locationLimitKey 地区解析按玩家限流,与登录限流共用计数存储、不同前缀。
	locationLimitKey = "location:"
	// 地图服务全局预算(所有实例共享):每秒请求数与每日调用数,对应供应商的并发与日配额。
	locationQPSKey      = "location-global:qps"
	locationDailyPrefix = "location-global:day:"
	locationDailyTTL    = 48 * time.Hour
	// 每秒名额用完时最多等待 locationQPSRetries × locationQPSRetryDelay 抢下一秒的名额。
	locationQPSRetries    = 10
	locationQPSRetryDelay = 100 * time.Millisecond
)

// cnZone 每日预算按北京时间自然日计数(与供应商日配额的重置时间一致)。
var cnZone = time.FixedZone("CST", 8*3600)

// Options 用户应用服务的运行参数。
type Options struct {
	AppID           string
	SessionTTL      time.Duration
	LoginRateLimit  int
	LoginRateWindow time.Duration
	FriendTTL       time.Duration // 好友列表有效期,过期后需重新同步
	MaxFriends      int           // 每个玩家最多保存的好友数
	// ContentChecker 昵称审核(specs/007);nil 时资料写入一律返回 ErrUnavailable(不放行未审核昵称)。
	ContentChecker provider.ContentChecker

	// LocationResolver 逆地址解析;nil 表示未配置地图服务,解析接口返回 503。
	LocationResolver   provider.LocationResolver
	LocationRateLimit  int           // 每个玩家在一个窗口内允许的解析次数
	LocationRateWindow time.Duration // 解析限流窗口
	LocationQPS        int           // 全局每秒最多调用地图服务的次数
	LocationDailyLimit int           // 全局每日最多调用地图服务的次数
	// LocationRefreshInterval 已保存地区在此时长内视为有效,重复解析直接返回已保存地区、不调用地图服务;
	// 0 表示每次都重新解析。
	LocationRefreshInterval time.Duration
}

var (
	userApplicationImpl *UserApplicationImpl
	_                   application.UserApplication = (*UserApplicationImpl)(nil)
)

func Init(identity provider.WechatIdentityProvider, players repository.PlayerRepository,
	sessions repository.SessionRepository, limiter repository.AttemptLimiter,
	friends repository.FriendRepository, opts Options) {
	userApplicationImpl = New(identity, players, sessions, limiter, friends, opts)
}

func GetUserApplicationImpl() application.UserApplication {
	if userApplicationImpl == nil {
		panic("userApplicationImpl is not initialized")
	}
	return userApplicationImpl
}

type UserApplicationImpl struct {
	identity provider.WechatIdentityProvider
	players  repository.PlayerRepository
	sessions repository.SessionRepository
	limiter  repository.AttemptLimiter
	friends  repository.FriendRepository
	opts     Options
	now      func() time.Time
	// sleep 等待 d 或 ctx 结束;返回 false 表示 ctx 已结束。测试中替换为不等待。
	sleep func(ctx context.Context, d time.Duration) bool
}

func New(identity provider.WechatIdentityProvider, players repository.PlayerRepository,
	sessions repository.SessionRepository, limiter repository.AttemptLimiter,
	friends repository.FriendRepository, opts Options) *UserApplicationImpl {
	return &UserApplicationImpl{
		identity: identity,
		players:  players,
		sessions: sessions,
		limiter:  limiter,
		friends:  friends,
		opts:     opts,
		now:      time.Now,
		sleep:    sleepCtx,
	}
}

func (a *UserApplicationImpl) LoginWithWechat(ctx context.Context, code, clientKey string) (*entity.LoginResult, error) {
	if clientKey != "" {
		allowed, err := a.limiter.Allow(ctx, loginLimitKey+clientKey, a.opts.LoginRateLimit, a.opts.LoginRateWindow)
		if err != nil {
			return nil, fmt.Errorf("%w: login limiter: %w", application.ErrUnavailable, err)
		}
		if !allowed {
			return nil, application.ErrTooManyAttempts
		}
	}

	identity, err := a.identity.Code2Session(ctx, code)
	if err != nil {
		return nil, err
	}
	if identity == nil || identity.OpenID == "" {
		return nil, &provider.UpstreamError{Kind: provider.ErrUpstream, Detail: "empty openid"}
	}

	now := a.now()
	userID := entity.PlayerID(a.opts.AppID, identity.OpenID)
	player, err := a.players.UpsertOnLogin(ctx, userID, a.opts.AppID, identity.OpenID, now.Unix())
	if err != nil {
		if errors.Is(err, repository.ErrIdentityMismatch) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: upsert player: %w", application.ErrUnavailable, err)
	}

	token, err := newToken()
	if err != nil {
		return nil, fmt.Errorf("generate token: %w", err)
	}
	session := &entity.Session{
		UserID:    userID,
		AppID:     a.opts.AppID,
		IssuedAt:  now.Unix(),
		ExpiresAt: now.Add(a.opts.SessionTTL).Unix(),
	}
	if err := a.sessions.Create(ctx, entity.HashToken(token), session, a.opts.SessionTTL); err != nil {
		return nil, fmt.Errorf("%w: create session: %w", application.ErrUnavailable, err)
	}
	return &entity.LoginResult{Token: token, ExpiresAt: session.ExpiresAt, Player: player}, nil
}

func (a *UserApplicationImpl) Authenticate(ctx context.Context, token string) (*entity.Session, error) {
	if token == "" || len(token) > maxTokenLength {
		return nil, application.ErrUnauthenticated
	}
	session, err := a.sessions.Get(ctx, entity.HashToken(token))
	if errors.Is(err, repository.ErrSessionNotFound) {
		return nil, application.ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("%w: get session: %w", application.ErrUnavailable, err)
	}
	if session.AppID != a.opts.AppID || session.UserID == "" || session.ExpiresAt <= a.now().Unix() {
		return nil, application.ErrUnauthenticated
	}
	return session, nil
}

func (a *UserApplicationImpl) GetPlayer(ctx context.Context, userID string) (*entity.Person, error) {
	player, err := a.players.Get(ctx, userID)
	if errors.Is(err, repository.ErrPlayerNotFound) {
		return nil, application.ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("%w: get player: %w", application.ErrUnavailable, err)
	}
	return player, nil
}

func (a *UserApplicationImpl) GetPlayers(ctx context.Context, userIDs []string) (map[string]*entity.Person, error) {
	players, err := a.players.GetMany(ctx, userIDs)
	if err != nil {
		return nil, fmt.Errorf("%w: get players: %w", application.ErrUnavailable, err)
	}
	return players, nil
}

func (a *UserApplicationImpl) UpdateProfile(ctx context.Context, userID string, profile vo.Profile) (*entity.Person, error) {
	if err := a.ReviewProfile(ctx, userID, profile); err != nil {
		return nil, err
	}
	return a.SaveReviewedProfile(ctx, userID, profile)
}

func (a *UserApplicationImpl) ReviewProfile(ctx context.Context, userID string, profile vo.Profile) error {
	if err := profile.Validate(); err != nil {
		return fmt.Errorf("%w: %s", application.ErrInvalidProfile, err.Error())
	}
	player, err := a.GetPlayer(ctx, userID)
	if err != nil {
		return err
	}
	if a.opts.ContentChecker == nil {
		// 未配置审核时拒绝写入,而不是放行未审核的昵称。
		return fmt.Errorf("%w: content checker is not configured", application.ErrUnavailable)
	}
	if player.OpenID == "" || player.AppID != a.opts.AppID {
		return fmt.Errorf("%w: player has no openid for this app", application.ErrUnavailable)
	}
	// 历史资料没有审核标记,与现值相同的昵称也要送审。
	return a.opts.ContentChecker.CheckNickname(ctx, player.OpenID, profile.Nickname)
}

func (a *UserApplicationImpl) SaveReviewedProfile(ctx context.Context, userID string, profile vo.Profile) (*entity.Person, error) {
	if err := profile.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", application.ErrInvalidProfile, err.Error())
	}
	player, err := a.players.UpdateProfile(ctx, userID, profile, a.now().Unix())
	if errors.Is(err, repository.ErrPlayerNotFound) {
		return nil, application.ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("%w: update profile: %w", application.ErrUnavailable, err)
	}
	return player, nil
}

func (a *UserApplicationImpl) SyncWechatFriends(ctx context.Context, userID, code, encryptedData, iv string) (int, error) {
	player, err := a.GetPlayer(ctx, userID)
	if err != nil {
		return 0, err
	}
	data, err := a.identity.RelationFriends(ctx, code, encryptedData, iv)
	if err != nil {
		return 0, err
	}
	if data.OpenID != player.OpenID {
		return 0, application.ErrInvalidFriendData
	}
	seen := map[string]struct{}{userID: {}}
	friendIDs := make([]string, 0, len(data.FriendOpenIDs))
	for _, openID := range data.FriendOpenIDs {
		id := entity.PlayerID(a.opts.AppID, openID)
		if _, dup := seen[id]; dup || openID == "" {
			continue
		}
		seen[id] = struct{}{}
		friendIDs = append(friendIDs, id)
		if len(friendIDs) >= a.opts.MaxFriends {
			break
		}
	}
	if err := a.friends.Replace(ctx, userID, friendIDs, a.opts.FriendTTL); err != nil {
		return 0, fmt.Errorf("%w: save friends: %w", application.ErrUnavailable, err)
	}
	return len(friendIDs), nil
}

func (a *UserApplicationImpl) GetFriendIDs(ctx context.Context, userID string) ([]string, error) {
	ids, synced, err := a.friends.List(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("%w: list friends: %w", application.ErrUnavailable, err)
	}
	if !synced {
		return nil, nil
	}
	if ids == nil {
		ids = []string{}
	}
	return ids, nil
}

func (a *UserApplicationImpl) ResolveLocation(ctx context.Context, userID string, coord provider.Coordinate) (*entity.Person, error) {
	if a.opts.LocationRefreshInterval > 0 {
		player, err := a.GetPlayer(ctx, userID)
		if err != nil {
			return nil, err
		}
		if player.Location.Province != "" &&
			a.now().Unix()-player.LocationResolvedAt < int64(a.opts.LocationRefreshInterval/time.Second) {
			return player, nil
		}
	}
	if a.opts.LocationResolver == nil {
		return nil, fmt.Errorf("%w: location resolver is not configured", application.ErrUnavailable)
	}
	allowed, err := a.limiter.Allow(ctx, locationLimitKey+userID, a.opts.LocationRateLimit, a.opts.LocationRateWindow)
	if err != nil {
		return nil, fmt.Errorf("%w: location limiter: %w", application.ErrUnavailable, err)
	}
	if !allowed {
		return nil, application.ErrTooManyAttempts
	}
	if err := a.acquireLocationBudget(ctx); err != nil {
		return nil, err
	}
	location, err := a.opts.LocationResolver.Resolve(ctx, coord)
	if err != nil {
		return nil, err
	}
	if err := location.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %s", provider.ErrLocationUnresolvable, err.Error())
	}
	player, err := a.players.SetLocation(ctx, userID, location, a.now().Unix())
	if errors.Is(err, repository.ErrPlayerNotFound) {
		return nil, application.ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("%w: save location: %w", application.ErrUnavailable, err)
	}
	return player, nil
}

// acquireLocationBudget 先占全局每秒名额(用完时短暂等待下一秒),再占当日名额;
// 任一预算耗尽返回 ErrLocationBusy,不调用地图服务。
func (a *UserApplicationImpl) acquireLocationBudget(ctx context.Context) error {
	for attempt := 0; ; attempt++ {
		ok, err := a.limiter.Allow(ctx, locationQPSKey, a.opts.LocationQPS, time.Second)
		if err != nil {
			return fmt.Errorf("%w: location qps limiter: %w", application.ErrUnavailable, err)
		}
		if ok {
			break
		}
		if attempt >= locationQPSRetries || !a.sleep(ctx, locationQPSRetryDelay) {
			return fmt.Errorf("%w: qps budget exhausted", provider.ErrLocationBusy)
		}
	}
	day := locationDailyPrefix + a.now().In(cnZone).Format("2006-01-02")
	ok, err := a.limiter.Allow(ctx, day, a.opts.LocationDailyLimit, locationDailyTTL)
	if err != nil {
		return fmt.Errorf("%w: location daily limiter: %w", application.ErrUnavailable, err)
	}
	if !ok {
		return fmt.Errorf("%w: daily budget exhausted", provider.ErrLocationBusy)
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (a *UserApplicationImpl) ClearLocation(ctx context.Context, userID string) (*entity.Person, error) {
	player, err := a.players.ClearLocation(ctx, userID, a.now().Unix())
	if errors.Is(err, repository.ErrPlayerNotFound) {
		return nil, application.ErrUnauthenticated
	}
	if err != nil {
		return nil, fmt.Errorf("%w: clear location: %w", application.ErrUnavailable, err)
	}
	return player, nil
}

func (a *UserApplicationImpl) Logout(ctx context.Context, token string) error {
	if err := a.sessions.Delete(ctx, entity.HashToken(token)); err != nil {
		return fmt.Errorf("%w: delete session: %w", application.ErrUnavailable, err)
	}
	return nil
}

func newToken() (string, error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
