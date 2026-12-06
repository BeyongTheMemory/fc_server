# 008 人榜镜像版本号（friend_board_version）

日期：2026-12-06。前端仓库 `five_card` 的对应记录见 `specs/015-leaderboards/integration.md`（四）。

## 背景：人榜为什么不走后端

`/fetch_rank.friend` 由 `users.GetFriendIDs` 决定，好友关系只能由 `POST /friends/sync` 写入 Redis `friends:{user_id}`，而 `/friends/sync` 依赖客户端的 `wx.getRelationFriendList`。

该接口属于微信后台「游戏能力地图 → 社交能力 → 游戏互动信息」，开通条件是 **A 级及以上游戏**。本游戏目前资质不足，开通不了；开发者工具实测返回 `errno 1423001`（官方 Errno 总表查无此号，errMsg 为空，不属于隐私未声明 112 / 1025 / 1026，也不是用户拒绝 -12006）。

结果是后端拿不到好友关系，`friend` 恒为 null。人榜只能由前端开放数据域通过 `wx.getFriendCloudStorage` 读取各玩家自己写进微信云存储的成绩镜像。`/friends/sync` 与 `friend` 字段保持不动，资质达标后前端无需改代码即可切回后端人榜。

## 问题：后端无法作废好友端的旧镜像

镜像是每个玩家自己写的，后端没有写权限。`POST /admin/rank/reset` 只清 Redis 与 MySQL，对微信云里的镜像无效。月榜、周榜镜像跨期会被前端丢弃，但总榜的周期标记恒为 `"all"`，清榜后好友的旧总榜成绩会一直显示，直到对方再次上线覆盖。

## 方案

新增环境变量 `FRIEND_BOARD_VERSION`（字符串，默认空），由 `fetch_rank` 原样下发为 `friend_board_version`：

- 客户端把它写进每条成绩镜像；读取好友镜像时只认版本完全相同的记录，不同或缺失一律丢弃。
- 为空时不校验，前端沿用旧行为，所以该字段可以先上线、后配置。
- 内容不透明，客户端只做相等比较。建议用不易猜到的串，例如日期加随机后缀，而不是递增数字。

只有一个全局值，不需要落库。改值并重启即生效；多实例滚动重启期间可能短暂返回新旧两个值，影响等同于一次版本切换，可以接受。

运营流程：清榜（`POST /admin/rank/reset`）后改 `FRIEND_BOARD_VERSION` 并重启。所有旧镜像随即失效，人榜暂时只剩玩家自己；好友各自上线后用新版本重写，逐步恢复。尚未升级的旧客户端不写版本号，在它们升级前对新客户端不可见。

代码：`internal/config/config.go`、`internal/processor/processor.go`、`internal/initer.go`、`internal/processor/dto/fetch_rank_list.go`、`internal/processor/fetch_rank_list.go`。测试：`TestFetchRankReturnsFriendBoardVersion`，以及 `config_test.go` 的默认值与裁剪断言。

## 结论：人榜暂不支持封禁

讨论过“发现某个玩家数据有问题，让他从人榜消失”，结论是先不做。各方案及原因：

1. 后端黑名单 + 对被封者返回 `self_score: null`：被封者上线后会写 null 覆盖自己的镜像；但他不上线时，旧镜像一直留在好友端，后端碰不到。
2. 黑名单 + 每次封禁都改版本号：版本号在环境变量里要重启，与即时生效的 admin 接口不同步；而且封一个人会让所有人的人榜清空重来。
3. 黑名单随 `fetch_rank` 下发、前端过滤：可行（镜像里写有 `user_id`），且 `score_meta_list` 本就下发 `user_id`，不新增泄露；但列表可能很长。
4. 前端读到好友镜像后调后端接口做后过滤：不可行。开放数据域是单向的，子域不能发网络请求，也不能向主域回传数据；主域连共享画布的像素都读不到。
5. 镜像有效期：镜像写服务端时间，前端只认 N 天内的记录；N 天前封禁的玩家镜像已自然过期，所以黑名单只需下发最近 N 天的部分，长度有界。可行，未实施。

黑名单整体不做，天榜、地榜也不加：没有黑名单表、缓存或 admin 接口，以后要做再单独立项。人榜将来需要时优先考虑方案 5。

## 限制

开放数据域的数据由客户端写入。改过的客户端可以往自己的镜像写任意成绩和当前版本号，版本号和任何黑名单都挡不住。本方案提供的是运营作废手段，不保证人榜数据可信；只有后端人榜（需 A 级资质）才能做到。
