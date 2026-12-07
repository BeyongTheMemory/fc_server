package repository_impl

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"fc_server/internal/config"
	"fc_server/internal/domain/rank/entity"
	"fc_server/internal/domain/rank/entity/vo"
	"fc_server/internal/domain/rank/repository"

	"github.com/redis/go-redis/v9"
)

// luaUploadBest 原子完成一次成绩上报:
//   - ARGV[19] 为榜单类别的 key 前缀(普通榜 lb:,冥榜 lb:dream:,见 redis_keys.go),KEYS[1]/[2]/[3]/[4]
//     为同一类别的总榜元数据、待同步脏集、周/月元数据 key;两类成绩互不影响;
//   - 每个窗口都写全国榜({base}global,天榜)与省/市两级地区榜,成员编码见 encodeMember;
//   - 总榜:只升不降(比较成绩编码 skey,见 scoreKey,依次比较关卡、最后一关修为、修为总数);
//     刷新纪录时把旧成员从旧地区榜移除、
//     写入新成员、更新元数据并标脏;未刷新时仅在昵称变化时刷新昵称(并标脏,使 MySQL 侧跟进);
//   - 周榜/月榜:与总榜是否刷新无关,窗口内只升不降;期号变化视为无记录(窗口滚动重置);
//     窗口 key 每次写入 EXPIRE,旧窗口自动过期;
//   - 管理员清榜期间(KEYS[5] 清榜锁存在)不写任何数据,返回 resettingReply;
//     ARGV[18] 非空时(重建)还要求清榜代数 KEYS[6] 仍等于它,否则同样返回 resettingReply;
//   - 重建(ARGV[9] markDirty 为 '0')只在成绩更好时写入,不改昵称:Redis 里的昵称可能比 MySQL 新。
//
// 修为是任意长度的十进制字符串,脚本不把它们转成数字;比较按字节进行,不依赖 Lua 的
// 字符串比较(它受服务器 locale 影响)。
// 板 key 的构造规则与 redis_keys.go 保持一致,由集成测试守护;
// 脚本内动态构造 key,要求 Redis 为单实例(非 cluster)部署。
const luaUploadBest = `
local userKey, dirtyKey, wUserKey, mUserKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4]
if redis.call('EXISTS', KEYS[5]) == 1 then
  return redis.error_reply('` + resettingReply + `')
end
if ARGV[18] ~= '' and (redis.call('GET', KEYS[6]) or '0') ~= ARGV[18] then
  return redis.error_reply('` + resettingReply + `')
end
local uid, name = ARGV[1], ARGV[2]
local ts = ARGV[6]
local prov, city = ARGV[7], ARGV[8]
local markDirty = ARGV[9]
local wWin, mWin = ARGV[10], ARGV[11]
local wTTL, mTTL = tonumber(ARGV[12]), tonumber(ARGV[13])
local member = ARGV[14]
local skey = ARGV[15]
local ip = ARGV[16]
local base = ARGV[19]

local function boardKeys(base, p, c)
  local ks = {base .. 'global'}
  if p ~= '' then
    ks[#ks+1] = base .. 'prov:' .. p
    if c ~= '' then
      ks[#ks+1] = base .. 'city:' .. p .. '|' .. c
    end
  end
  return ks
end

-- 字节序比较 a > b
local function greater(a, b)
  local n = math.min(#a, #b)
  for i = 1, n do
    local x, y = string.byte(a, i), string.byte(b, i)
    if x ~= y then
      return x > y
    end
  end
  return #a > #b
end

local function better(key)
  local cur = redis.call('HGET', key, 'skey')
  if not cur then
    return true
  end
  return greater(skey, cur)
end

local function replaceEntry(uKey, base, ttl)
  local old = redis.call('HMGET', uKey, 'member', 'prov', 'city')
  if old[1] then
    for _, k in ipairs(boardKeys(base, old[2] or '', old[3] or '')) do
      redis.call('ZREM', k, old[1])
    end
  end
  for _, k in ipairs(boardKeys(base, prov, city)) do
    redis.call('ZADD', k, 0, member)
    if ttl then
      redis.call('EXPIRE', k, ttl)
    end
  end
  redis.call('HSET', uKey, 'name', name, 'stage', ARGV[3], 'scult', ARGV[4], 'tcult', ARGV[5],
    'skey', skey, 'achieved_at', ts, 'member', member, 'prov', prov, 'city', city, 'ip', ip, 'seed', ARGV[17])
end

local function updateWindow(uKey, base, win, ttl)
  local curWin = redis.call('HGET', uKey, 'win')
  if curWin == win and not better(uKey) then
    if markDirty == '1' and redis.call('HGET', uKey, 'name') ~= name then
      redis.call('HSET', uKey, 'name', name)
    end
    return
  end
  if curWin ~= win then
    redis.call('DEL', uKey)
  end
  replaceEntry(uKey, base, ttl)
  redis.call('HSET', uKey, 'win', win)
  redis.call('EXPIRE', uKey, ttl)
end

local updated = 0
if better(userKey) then
  replaceEntry(userKey, base, nil)
  if markDirty == '1' then
    redis.call('SADD', dirtyKey, uid)
  end
  updated = 1
elseif markDirty == '1' and redis.call('HGET', userKey, 'name') ~= name then
  redis.call('HSET', userKey, 'name', name)
  redis.call('SADD', dirtyKey, uid)
end

if wWin ~= '' then
  updateWindow(wUserKey, base .. 'w:' .. wWin .. ':', wWin, wTTL)
end
if mWin ~= '' then
  updateWindow(mUserKey, base .. 'm:' .. mWin .. ':', mWin, mTTL)
end

local best = redis.call('HMGET', userKey, 'stage', 'scult', 'tcult', 'seed')
return {updated, best[1], best[2], best[3], best[4] or ''}
`

var uploadBestScript = redis.NewScript(luaUploadBest)

type RankRedisStorage struct {
	client *redis.Client
}

var (
	rankRedisStorage *RankRedisStorage
	_                repository.RankStorage = (*RankRedisStorage)(nil)
)

func Init(cfg *config.Config) {
	client := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		panic("Failed to connect to Redis for rank: " + err.Error())
	}
	rankRedisStorage = NewRankRedisStorage(client)
}

func NewRankRedisStorage(client *redis.Client) *RankRedisStorage {
	return &RankRedisStorage{client: client}
}

func GetRankRedisStorage() *RankRedisStorage {
	if rankRedisStorage == nil {
		panic("rankRedisStorage is not initialized")
	}
	return rankRedisStorage
}

// Client 暴露底层连接给基础设施层内的其它组件(如 MySQL 同步器)复用。
func (r *RankRedisStorage) Client() *redis.Client {
	return r.client
}

// resetWait 清榜期间成绩上报最多等待的时长;清榜一般在几秒内完成,超时返回 ErrRankResetting。
var resetWait = 5 * time.Second

const resetPollInterval = 200 * time.Millisecond

func (r *RankRedisStorage) UploadBest(ctx context.Context, location *vo.Location, user *vo.UserInfo, score vo.Score, clientIP string) (bool, vo.Score, error) {
	return r.uploadLive(ctx, rankedNS, location, user, score, clientIP)
}

// UploadDreamBest 冥榜只有全国一级,不带地区;刷新纪录时放进冥榜自己的脏集,同步到 user_dream_best_score。
func (r *RankRedisStorage) UploadDreamBest(ctx context.Context, user *vo.UserInfo, score vo.Score, clientIP string) (bool, vo.Score, error) {
	return r.uploadLive(ctx, dreamNS, nil, user, score, clientIP)
}

// uploadLive 玩家实时上报:清榜期间最多等待 resetWait 后重试。
func (r *RankRedisStorage) uploadLive(ctx context.Context, ns boardNamespace, location *vo.Location, user *vo.UserInfo, score vo.Score, clientIP string) (bool, vo.Score, error) {
	deadline := time.Now().Add(resetWait)
	for {
		now := time.Now()
		updated, best, err := r.uploadBest(ctx, ns, location, user, score, clientIP, now.Unix(), weekWindowId(now), monthWindowId(now), true, "")
		if !errors.Is(err, repository.ErrRankResetting) || now.Add(resetPollInterval).After(deadline) {
			return updated, best, err
		}
		select {
		case <-ctx.Done():
			return false, vo.Score{}, err
		case <-time.After(resetPollInterval):
		}
	}
}

// uploadBest 空窗口期号表示跳过对应窗口榜(重建场景仅恢复总榜,R12)。
// expectedGen 非空时(重建)要求清榜代数仍是它,见 luaUploadBest。
func (r *RankRedisStorage) uploadBest(ctx context.Context, ns boardNamespace, location *vo.Location, user *vo.UserInfo, score vo.Score, clientIP string, achievedAt int64, wWin, mWin string, markDirty bool, expectedGen string) (bool, vo.Score, error) {
	loc := location
	if loc == nil {
		loc = &vo.Location{}
	}
	dirtyFlag := "0"
	if markDirty {
		dirtyFlag = "1"
	}
	res, err := uploadBestScript.Run(ctx, r.client,
		[]string{ns.userKey(user.UserId), ns.dirtyKey, ns.wUserKey(user.UserId), ns.mUserKey(user.UserId), keyResetLock, keyResetGen},
		user.UserId, user.UserName,
		strconv.FormatInt(score.Stage, 10),
		score.StageCultivation.String(),
		score.TotalCultivation.String(),
		achievedAt, loc.Province, loc.City, dirtyFlag,
		wWin, mWin, weekTTLSeconds, monthTTLSeconds,
		encodeMember(score, achievedAt, user.UserId),
		scoreKey(score),
		clientIP, score.Seed, expectedGen,
		ns.base,
	).Slice()
	if err != nil {
		if isResettingReply(err) {
			return false, vo.Score{}, repository.ErrRankResetting
		}
		return false, vo.Score{}, fmt.Errorf("upload best score: %w", err)
	}
	if len(res) != 5 {
		return false, vo.Score{}, fmt.Errorf("upload best score: unexpected script reply %v", res)
	}
	updated, _ := res[0].(int64)
	seed, _ := res[4].(string)
	return updated == 1, vo.Score{
		Seed:             seed,
		Stage:            parseInt64(res[1]),
		StageCultivation: parseCultivation(res[2]),
		TotalCultivation: parseCultivation(res[3]),
	}, nil
}

// windowContext 一个时间窗口当期的 key 前缀与元数据 key。
type windowContext struct {
	base    string
	metaKey func(string) string
	winID   string // 月/周当期期号;总榜为空
}

func windowContextAt(board repository.Board, window string, now time.Time) windowContext {
	ns := namespaceOf(board)
	switch window {
	case entity.WindowMonth:
		id := monthWindowId(now)
		return windowContext{base: ns.monthBase(id), metaKey: ns.mUserKey, winID: id}
	case entity.WindowWeek:
		id := weekWindowId(now)
		return windowContext{base: ns.weekBase(id), metaKey: ns.wUserKey, winID: id}
	default:
		return windowContext{base: ns.base, metaKey: ns.userKey}
	}
}

// contextKey 一次查询里的一类榜单的一个窗口;同一窗口的普通榜与冥榜元数据不同。
type contextKey struct {
	board  repository.Board
	window string
}

func contextKeyOf(ref repository.BoardRef) contextKey {
	return contextKey{board: ref.Board, window: ref.Window}
}

// boardKey 榜单的 Redis key 与展示地址;地区路径不全时 key 为空。
func boardKey(ref repository.BoardRef, wc windowContext) (string, string) {
	loc := ref.Location
	if loc == nil {
		loc = &vo.Location{}
	}
	if ref.Board == repository.BoardDream && ref.Level != vo.Nation {
		return "", "" // 冥榜没有地区榜
	}
	switch ref.Level {
	case vo.Nation:
		return globalKeyIn(wc.base), ""
	case vo.Province:
		return provKeyIn(wc.base, loc.Province), loc.Province
	case vo.City:
		return cityKeyIn(wc.base, loc.Province, loc.City), loc.City
	default:
		return "", ""
	}
}

func (r *RankRedisStorage) CountMembers(ctx context.Context, refs []repository.BoardRef) ([]int64, error) {
	now := time.Now()
	counts := make([]int64, len(refs))
	pipe := r.client.Pipeline()
	cmds := make([]*redis.IntCmd, len(refs))
	for i, ref := range refs {
		if key, _ := boardKey(ref, windowContextAt(ref.Board, ref.Window, now)); key != "" {
			cmds[i] = pipe.ZCard(ctx, key)
		}
	}
	if pipe.Len() == 0 {
		return counts, nil
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return nil, fmt.Errorf("count board members: %w", err)
	}
	for i, cmd := range cmds {
		if cmd != nil {
			counts[i] = cmd.Val()
		}
	}
	return counts, nil
}

// selfMembers 读取玩家在各窗口当期的榜单成员串(用于 ZREVRANK);当期无成绩为空串。
func (r *RankRedisStorage) selfMembers(ctx context.Context, userId string, contexts map[contextKey]windowContext) (map[contextKey]string, error) {
	out := make(map[contextKey]string, len(contexts))
	pipe := r.client.Pipeline()
	cmds := make(map[contextKey]*redis.SliceCmd, len(contexts))
	for w, wc := range contexts {
		cmds[w] = pipe.HMGet(ctx, wc.metaKey(userId), "member", "win")
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("fetch self members: %w", err)
	}
	for w, cmd := range cmds {
		vals := cmd.Val()
		if len(vals) != 2 || vals[0] == nil {
			continue
		}
		if wc := contexts[w]; wc.winID != "" && vals[1] != wc.winID {
			continue
		}
		out[w], _ = vals[0].(string)
	}
	return out, nil
}

func (r *RankRedisStorage) GetBoards(ctx context.Context, refs []repository.BoardRef, userId string, limit int) ([]*entity.RankResult, error) {
	now := time.Now()
	contexts := map[contextKey]windowContext{}
	for _, ref := range refs {
		contexts[contextKeyOf(ref)] = windowContextAt(ref.Board, ref.Window, now)
	}
	self, err := r.selfMembers(ctx, userId, contexts)
	if err != nil {
		return nil, err
	}

	type boardCmds struct {
		wc       windowContext
		key      string
		address  string
		entries  *redis.StringSliceCmd
		selfRank *redis.IntCmd
	}
	pipe := r.client.Pipeline()
	cmds := make([]boardCmds, len(refs))
	for i, ref := range refs {
		bc := boardCmds{wc: contexts[contextKeyOf(ref)]}
		bc.key, bc.address = boardKey(ref, bc.wc)
		if bc.key != "" {
			bc.entries = pipe.ZRevRange(ctx, bc.key, 0, int64(limit-1))
			if m := self[contextKeyOf(ref)]; m != "" {
				bc.selfRank = pipe.ZRevRank(ctx, bc.key, m)
			}
		}
		cmds[i] = bc
	}
	if pipe.Len() > 0 {
		if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("fetch boards: %w", err)
		}
	}

	// 昵称来自各窗口元数据；种子必须与这次 ZREVRANGE 读取的成绩对应。
	metaPipe := r.client.Pipeline()
	metadata := map[string]*redis.SliceCmd{}
	queueMeta := func(key string) {
		if metadata[key] == nil {
			metadata[key] = metaPipe.HMGet(ctx, key, "name", "member", "seed")
		}
	}
	for i, bc := range cmds {
		if bc.entries == nil {
			continue
		}
		for _, member := range bc.entries.Val() {
			if _, _, id, ok := decodeMember(member); ok {
				queueMeta(bc.wc.metaKey(id))
			}
		}
		if self[contextKeyOf(refs[i])] != "" {
			queueMeta(bc.wc.metaKey(userId))
		}
	}
	if metaPipe.Len() > 0 {
		if _, err := metaPipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("fetch rank metadata: %w", err)
		}
	}
	details := func(key, member string) (name, seed string) {
		if cmd := metadata[key]; cmd != nil {
			values := cmd.Val()
			if len(values) == 3 {
				name, _ = values[0].(string)
				if values[1] == member {
					seed, _ = values[2].(string)
				}
			}
		}
		return
	}

	results := make([]*entity.RankResult, 0, len(refs))
	for i, bc := range cmds {
		board := entity.NewRankResult(bc.address, refs[i].Level)
		board.Window = refs[i].Window
		if bc.entries != nil {
			for _, m := range bc.entries.Val() {
				score, at, id, ok := decodeMember(m)
				if !ok {
					continue
				}
				name, seed := details(bc.wc.metaKey(id), m)
				score.Seed = seed
				board.ScoreMetaList = append(board.ScoreMetaList, &vo.ScoreMeta{
					UserInfo:   &vo.UserInfo{UserId: id, UserName: name},
					Score:      score,
					CreateTime: at,
				})
			}
			if bc.selfRank != nil {
				if rank, err := bc.selfRank.Result(); err == nil {
					board.SelfRank = rank + 1
					member := self[contextKeyOf(refs[i])]
					board.SelfScore, _, _, _ = decodeMember(member)
					_, board.SelfScore.Seed = details(bc.wc.metaKey(userId), member)
				}
			}
		}
		results = append(results, board)
	}
	return results, nil
}

func (r *RankRedisStorage) GetMemberBests(ctx context.Context, window string, userIds []string) ([]*vo.ScoreMeta, error) {
	out := make([]*vo.ScoreMeta, 0, len(userIds))
	if len(userIds) == 0 {
		return out, nil
	}
	wc := windowContextAt(repository.BoardRanked, window, time.Now())
	pipe := r.client.Pipeline()
	cmds := make([]*redis.SliceCmd, len(userIds))
	for i, id := range userIds {
		cmds[i] = pipe.HMGet(ctx, wc.metaKey(id), "stage", "scult", "tcult", "achieved_at", "name", "win", "seed")
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("fetch member bests: %w", err)
	}
	for i, id := range userIds {
		vals := cmds[i].Val()
		if len(vals) != 7 || vals[0] == nil {
			continue
		}
		if wc.winID != "" && vals[5] != wc.winID {
			continue // 上一期的成绩不算当期
		}
		name, _ := vals[4].(string)
		seed, _ := vals[6].(string)
		out = append(out, &vo.ScoreMeta{
			UserInfo: &vo.UserInfo{UserId: id, UserName: name},
			Score: vo.Score{
				Seed:             seed,
				Stage:            parseInt64(vals[0]),
				StageCultivation: parseCultivation(vals[1]),
				TotalCultivation: parseCultivation(vals[2]),
			},
			CreateTime: parseInt64(vals[3]),
		})
	}
	return out, nil
}

func parseInt64(v interface{}) int64 {
	s, _ := v.(string)
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// parseCultivation 读取脚本写入的修为字符串;缺失或损坏时视为 0。
func parseCultivation(v interface{}) vo.Cultivation {
	s, _ := v.(string)
	c, err := vo.ParseCultivation(s)
	if err != nil {
		return "0"
	}
	return c
}

// UserBest 玩家历史最好成绩元数据快照,供 MySQL 同步与重建使用(仅总榜)。冥榜没有地区,Province/City 为空。
type UserBest struct {
	UserId     string
	UserName   string
	Score      vo.Score
	AchievedAt int64
	ClientIP   string // 创下该成绩的上报来源 IP
	Province   string
	City       string
}

// PopDirty 普通榜的 PopDirtyIn。
func (r *RankRedisStorage) PopDirty(ctx context.Context, n int64) ([]string, error) {
	return r.PopDirtyIn(ctx, repository.BoardRanked, n)
}

// PopDirtyIn 原子取走某类榜单至多 n 个待同步玩家 ID;脏集为空时返回空切片。
func (r *RankRedisStorage) PopDirtyIn(ctx context.Context, board repository.Board, n int64) ([]string, error) {
	ids, err := r.client.SPopN(ctx, namespaceOf(board).dirtyKey, n).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("pop dirty set: %w", err)
	}
	return ids, nil
}

// MarkDirty 普通榜的 MarkDirtyIn。
func (r *RankRedisStorage) MarkDirty(ctx context.Context, ids []string) error {
	return r.MarkDirtyIn(ctx, repository.BoardRanked, ids)
}

// MarkDirtyIn 将玩家 ID 放回某类榜单的脏集(同步失败时回补,重试安全)。
func (r *RankRedisStorage) MarkDirtyIn(ctx context.Context, board repository.Board, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	members := make([]interface{}, len(ids))
	for i, id := range ids {
		members[i] = id
	}
	if err := r.client.SAdd(ctx, namespaceOf(board).dirtyKey, members...).Err(); err != nil {
		return fmt.Errorf("mark dirty: %w", err)
	}
	return nil
}

// luaGetUserBest 清榜期间(清榜锁存在)不返回任何成绩,使 MySQL 同步读不到即将被清掉的旧数据。
var getUserBestScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[2]) == 1 then
  return {}
end
return redis.call('HGETALL', KEYS[1])
`)

// GetUserBest 普通榜的 GetUserBestIn。
func (r *RankRedisStorage) GetUserBest(ctx context.Context, userId string) (*UserBest, bool, error) {
	return r.GetUserBestIn(ctx, repository.BoardRanked, userId)
}

// GetUserBestIn 读取玩家在某类榜单的总榜最好成绩元数据;不存在或正在清榜时 ok=false。
func (r *RankRedisStorage) GetUserBestIn(ctx context.Context, board repository.Board, userId string) (*UserBest, bool, error) {
	pairs, err := getUserBestScript.Run(ctx, r.client, []string{namespaceOf(board).userKey(userId), keyResetLock}).StringSlice()
	if err != nil {
		return nil, false, fmt.Errorf("get user best %s: %w", userId, err)
	}
	m := make(map[string]string, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		m[pairs[i]] = pairs[i+1]
	}
	if len(m) == 0 || m["stage"] == "" {
		return nil, false, nil
	}
	return &UserBest{
		UserId:   userId,
		UserName: m["name"],
		Score: vo.Score{
			Seed:             m["seed"],
			Stage:            parseInt64(m["stage"]),
			StageCultivation: parseCultivation(m["scult"]),
			TotalCultivation: parseCultivation(m["tcult"]),
		},
		AchievedAt: parseInt64(m["achieved_at"]),
		ClientIP:   m["ip"],
		Province:   m["prov"],
		City:       m["city"],
	}, true, nil
}

// RestoreBest 用于从 MySQL 重建:保留原达成时间、不标脏、不改昵称,幂等只升不降。
//
// 周/月榜不持久化(R12),这里尽力恢复:MySQL 只有每人的历史最好成绩,达成时间(achieved_at)落在
// now 所在的周/月时,这条成绩就是该玩家本周/本月的最好成绩,同时写入当期周/月榜(返回 week/month 为 true)。
// 本周/本月打过但没刷新个人纪录的玩家,MySQL 里没有这期的成绩,恢复不了。
//
// expectedGen 是开始重建时读到的清榜代数:正在清榜或期间清过榜时返回 repository.ErrRankResetting,
// 不写入,防止清榜前从 MySQL 读出的成绩在清榜后写回。
func (r *RankRedisStorage) RestoreBest(ctx context.Context, ub *UserBest, expectedGen int64, now time.Time) (week, month bool, err error) {
	return r.RestoreBestIn(ctx, repository.BoardRanked, ub, expectedGen, now)
}

// RestoreBestIn 同 RestoreBest,写入指定类别的榜单;冥榜忽略地区。
func (r *RankRedisStorage) RestoreBestIn(ctx context.Context, board repository.Board, ub *UserBest, expectedGen int64, now time.Time) (week, month bool, err error) {
	ns := namespaceOf(board)
	loc := &vo.Location{Province: ub.Province, City: ub.City}
	if board == repository.BoardDream {
		loc = &vo.Location{}
	}
	user := &vo.UserInfo{UserId: ub.UserId, UserName: ub.UserName}
	at := time.Unix(ub.AchievedAt, 0)
	wWin, mWin := "", ""
	if id := weekWindowId(now); weekWindowId(at) == id {
		wWin, week = id, true
	}
	if id := monthWindowId(now); monthWindowId(at) == id {
		mWin, month = id, true
	}
	if _, _, err := r.uploadBest(ctx, ns, loc, user, ub.Score, ub.ClientIP, ub.AchievedAt, wWin, mWin, false, strconv.FormatInt(expectedGen, 10)); err != nil {
		return false, false, err
	}
	return week, month, nil
}
