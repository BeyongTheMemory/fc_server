package internal

import (
	"context"
	"time"

	"fc_server/internal/config"
	achievementimpl "fc_server/internal/domain/achievement/application/impl"
	daofriendimpl "fc_server/internal/domain/daofriend/application/impl"
	personimpl "fc_server/internal/domain/person/application/impl"
	"fc_server/internal/domain/person/provider"
	"fc_server/internal/domain/rank/application/impl"
	rankvo "fc_server/internal/domain/rank/entity/vo"
	recordimpl "fc_server/internal/domain/record/application/impl"
	runimpl "fc_server/internal/domain/run/application/impl"
	"fc_server/internal/infrastructure/repository_impl"
	ranksync "fc_server/internal/infrastructure/sync"
	"fc_server/internal/infrastructure/tencentmap"
	"fc_server/internal/infrastructure/wechat"
	"fc_server/internal/processor"
	"fc_server/internal/processor/middleware"
	"fc_server/internal/util"

	"go.uber.org/zap"
)

// App 聚合需要生命周期管理的组件。
type App struct {
	Syncer            *ranksync.Syncer
	PlayerSyncer      *ranksync.PlayerSyncer
	GameRecordSyncer  *ranksync.GameRecordSyncer
	AchievementSyncer *ranksync.AchievementSyncer
	DaoFriendSyncer   *ranksync.DaoFriendSyncer
}

func Init(cfg *config.Config) *App {
	util.InitLogger()
	// 启动阶段的 panic(配置非法、Redis 连不上等)写入 error 日志后退出,而不是只打到 stderr。
	defer func() {
		if r := recover(); r != nil {
			util.Logger().Fatal("startup failed", zap.Any("error", r))
		}
	}()
	if err := util.SetupLogger(util.LogOptions{
		Dir:           cfg.LogDir,
		Console:       cfg.LogConsole,
		RetentionDays: cfg.LogRetentionDays,
	}); err != nil {
		panic("Failed to set up logging: " + err.Error())
	}
	if err := cfg.Validate(); err != nil {
		panic("Invalid config: " + err.Error())
	}

	if err := rankvo.SetMaxCultivationDigits(cfg.MaxCultivationDigits); err != nil {
		panic("Invalid config: " + err.Error())
	}
	var locationResolver provider.LocationResolver
	if cfg.LocationAPIKey != "" {
		locationResolver = tencentmap.NewClient(cfg.LocationAPIKey, cfg.LocationAPISK, cfg.LocationHTTPTimeout)
	} else {
		util.Logger().Warn("LOCATION_API_KEY not set: POST /location/resolve returns 503 and region boards stay empty")
	}

	repository_impl.Init(cfg)
	storage := repository_impl.GetRankRedisStorage()
	impl.Init(storage, cfg.RankLimit, cfg.RegionMinPlayers)
	processor.Init(cfg.MaxStage, cfg.LeaderboardHidden, cfg.FriendBoardVersion)

	redisClient := storage.Client()
	playerStorage := repository_impl.NewPlayerRedisStorage(redisClient)
	personimpl.Init(
		wechat.NewClient(cfg.WechatAppID, cfg.WechatAppSecret, cfg.WechatHTTPTimeout),
		playerStorage,
		repository_impl.NewSessionRedisStorage(redisClient),
		repository_impl.NewRateLimiterRedis(redisClient),
		repository_impl.NewFriendRedisStorage(redisClient),
		personimpl.Options{
			AppID:           cfg.WechatAppID,
			SessionTTL:      cfg.AuthSessionTTL,
			LoginRateLimit:  cfg.LoginRateLimit,
			LoginRateWindow: cfg.LoginRateWindow,
			FriendTTL:       30 * 24 * time.Hour,
			MaxFriends:      1000,
			// 取接口凭据沿用 WECHAT_HTTP_TIMEOUT;审核请求单独使用 1 秒级超时(specs/007)。
			ContentChecker: wechat.NewContentChecker(cfg.WechatAppID, cfg.WechatAppSecret,
				cfg.WechatHTTPTimeout, cfg.WechatContentCheckTimeout),

			LocationResolver:        locationResolver,
			LocationRateLimit:       cfg.LocationResolveLimit,
			LocationRateWindow:      cfg.LocationResolveWindow,
			LocationQPS:             cfg.LocationQPS,
			LocationDailyLimit:      cfg.LocationDailyLimit,
			LocationRefreshInterval: cfg.LocationRefreshInterval,
		},
	)

	runimpl.Init(
		repository_impl.NewRunRedisStorage(redisClient),
		repository_impl.NewRateLimiterRedis(redisClient),
		runimpl.Options{
			TicketTTL:     cfg.RunTicketTTL,
			StartLimit:    cfg.RunStartLimit,
			StartWindow:   time.Hour,
			MinMsPerStage: int64(cfg.MinSecondsPerStage) * 1000,
		},
	)

	// 道友关系(specs/009):每个玩家每小时最多调用 60 次绑定,足够覆盖正常点卡片与重试。
	daoFriendStorage := repository_impl.NewDaoFriendRedisStorage(redisClient)
	daofriendimpl.Init(daoFriendStorage, daoFriendStorage, repository_impl.NewRateLimiterRedis(redisClient),
		daofriendimpl.Options{BindLimit: 60, BindWindow: time.Hour})

	gameRecordQueue := repository_impl.NewGameRecordRedisQueue(redisClient, cfg.GameRecordQueueMax)
	gameHistoryStorage := repository_impl.NewGameHistoryRedisStorage(redisClient, cfg.GameRecordQueueMax)
	recordimpl.Init(gameRecordQueue, gameHistoryStorage)
	achievementStorage := repository_impl.NewAchievementRedisStorage(redisClient, cfg.GameRecordQueueMax)
	achievementimpl.Init(achievementStorage, achievementStorage, func(err error) {
		util.Logger().Error("achievement stats failed", zap.Error(err))
	})

	syncer, err := ranksync.New(cfg, storage)
	if err != nil {
		panic("Failed to init MySQL syncer: " + err.Error())
	}
	impl.InitResetter(ranksync.NewRankResetter(syncer, storage))
	impl.InitRebuilder(syncer)
	middleware.InitAdmin(repository_impl.NewRateLimiterRedis(redisClient))
	if cfg.AdminDate == "" || cfg.AdminPassword == "" {
		util.Logger().Info("admin api disabled: ADMIN_DATE or ADMIN_PASSWORD not set")
	}
	playerSyncer := ranksync.NewPlayerSyncer(syncer.DB(), playerStorage, cfg.RankSyncInterval)
	gameRecordSyncer := ranksync.NewGameRecordSyncer(syncer.DB(), gameRecordQueue, gameHistoryStorage, cfg.RankSyncInterval)
	achievementSyncer := ranksync.NewAchievementSyncer(syncer.DB(), achievementStorage, cfg.RankSyncInterval)
	daoFriendSyncer := ranksync.NewDaoFriendSyncer(syncer.DB(), daoFriendStorage, cfg.RankSyncInterval)

	ensureCtx, cancelEnsure := context.WithTimeout(context.Background(), 10*time.Second)
	if err := syncer.EnsureDatabase(ensureCtx); err != nil {
		util.Logger().Warn("could not ensure mysql database exists; backups will retry once it does", zap.Error(err))
	}
	cancelEnsure()

	// 恢复必须在开放 HTTP 之前完成(main 在 Init 返回后才监听端口)。
	if cfg.RebuildRankFromDB {
		result, err := syncer.RebuildFromDB(context.Background())
		if err != nil {
			panic("Failed to rebuild rank from MySQL: " + err.Error())
		}
		util.Logger().Info("rank rebuilt from MySQL", zap.Int64("players", result.Ranked.Players),
			zap.Int64("weekly", result.Ranked.Weekly), zap.Int64("monthly", result.Ranked.Monthly),
			zap.Int64("dream_players", result.Dream.Players), zap.Int64("dream_weekly", result.Dream.Weekly),
			zap.Int64("dream_monthly", result.Dream.Monthly))
	}
	if cfg.RebuildPlayerFromDB {
		count, err := playerSyncer.RebuildFromDB(context.Background())
		if err != nil {
			panic("Failed to rebuild player profiles from MySQL: " + err.Error())
		}
		util.Logger().Info("player profiles rebuilt from MySQL", zap.Int("players", count))
		// 邀请码属于账号身份:与玩家资料一起恢复,否则老玩家重新登录会拿到新码,已发出的卡片失效。
		invites, relations, err := daoFriendSyncer.RebuildFromDB(context.Background())
		if err != nil {
			panic("Failed to rebuild invite codes and dao friends from MySQL: " + err.Error())
		}
		util.Logger().Info("invite codes and dao friends rebuilt from MySQL",
			zap.Int("invite_codes", invites), zap.Int("relations", relations))
	}
	if cfg.RebuildGameHistoryFromDB {
		count, err := gameRecordSyncer.RebuildHistoryFromDB(context.Background())
		if err != nil {
			panic("Failed to rebuild game history from MySQL: " + err.Error())
		}
		util.Logger().Info("game history rebuilt from MySQL", zap.Int("players", count))
	}
	syncer.Start()
	playerSyncer.Start()
	gameRecordSyncer.Start()
	achievementSyncer.Start()
	daoFriendSyncer.Start()

	return &App{Syncer: syncer, PlayerSyncer: playerSyncer, GameRecordSyncer: gameRecordSyncer,
		AchievementSyncer: achievementSyncer, DaoFriendSyncer: daoFriendSyncer}
}

// Shutdown 按依赖逆序释放组件:先停各同步器(各自最后 flush 一轮),再关闭共享的数据库连接。
func (a *App) Shutdown() {
	if a.DaoFriendSyncer != nil {
		a.DaoFriendSyncer.Stop()
	}
	if a.AchievementSyncer != nil {
		a.AchievementSyncer.Stop()
	}
	if a.GameRecordSyncer != nil {
		a.GameRecordSyncer.Stop()
	}
	if a.PlayerSyncer != nil {
		a.PlayerSyncer.Stop()
	}
	if a.Syncer != nil {
		a.Syncer.Stop()
		if err := a.Syncer.Close(); err != nil {
			util.Logger().Warn("close mysql failed", zap.Error(err))
		}
	}
}
