# 009 分享邀请码与道友关系

日期：2026-12-07。前端契约原文：《分享邀请码与道友关系 · 后端接入契约》（dao-friends-backend.md）。

## 背景

玩家从任何分享入口发出的卡片都带本人的邀请码（卡片参数 `source=share&invite=<码>`）。其他玩家点开卡片并完成微信登录后，客户端调用绑定接口，游戏为双方建立双向道友关系。同一张卡片可以发给多人，也可以继续转发：通过原卡片进入的玩家与原邀请人结缘。道友关系留给以后查询道友遗宝使用。绑定本身不发道具，不占用传承次数，也与人榜的微信好友列表（`/friends/sync`）无关。

**发布顺序**：先部署本服务，再发布新版客户端。否则新版分享入口等不到有效的邀请码。

## 接口

### POST /auth/wechat 增加 invite_code

成功响应的 `data` 下增加 `invite_code`，与 `token`、`expires_at`、`user` 同级。

- 每个账号固定一个码，跨设备、续签、重新登录都返回同一个。老账号在首次登录时创建。
- 码由 16 个随机字节做无填充 base64url 编码，共 22 个字符。它独立于 token 和 OpenID，大小写敏感。
- 并发首次登录只会生效一个候选码（Redis Lua 原子创建）。随机码碰撞时最多换 3 次候选。
- 取不到邀请码（如 Redis 不可用）时，整个登录返回 503，客户端重新登录即可。

### POST /dao_friends/bind

需要 `Authorization: Bearer <token>`。请求体为 `{"invite_code":"<分享人的码>"}`，接收人身份只取自 token。

| data.status | 含义 |
| --- | --- |
| `created` | 两个不同账号首次结缘 |
| `already_bound` | 关系已存在：重复请求、响应丢失后重试、双方互点 |
| `self` | 打开了本人的卡片，不写入 |
| `invalid_invite` | 码格式正确但不存在 |

以上四种都返回 HTTP 200，业务 code 为 200。其他情况：

- 码格式不符（16–64 个 `[A-Za-z0-9_-]`）或请求体格式错误：400。
- token 无效：401。
- 每个玩家每小时超过 60 次：429。
- 存储不可用：503。

## 存储

### Redis（在线读写）

| key | 类型 | 内容 |
| --- | --- | --- |
| `invite:user:{user_id}` | STRING | 玩家的邀请码 |
| `invite:code:{邀请码}` | STRING | 邀请码所属的 user_id |
| `invite:pending` | HASH | user_id → `{"code","created_at_ms"}`，等待写入 MySQL |
| `dao_friends:{user_id}` | HASH | 道友 user_id → 结缘时间（毫秒），双向各存一份 |
| `dao_friend:pending` | HASH | `{user_low}\|{user_high}` → `{"inviter_id","created_at_ms"}`，等待写入 MySQL |

所有 key 都没有 TTL。关系的唯一键是按字节序排序后的两个 user_id，由 Lua 脚本原子判重并双向写入，所以并发请求和互点只会写一条。

### MySQL（持久备份）

`DaoFriendSyncer` 每 `RANK_SYNC_INTERVAL` 扫描一遍两个 pending HASH，用 `INSERT … ON DUPLICATE KEY UPDATE` 写入下面两张新表：

- `player_invite_code`：主键 `user_id`，`uk_invite_code` 唯一（ascii_bin，大小写敏感）。
- `dao_friend`：`uk_pair (user_id_low, user_id_high)` 唯一，`idx_high (user_id_high)` 用于按玩家反查，`inviter_user_id` 记分享卡片的一方。

写入成功后，按值比较删除 pending 中的条目。失败或进程崩溃时条目留在 pending 里，下一轮重试；重复写入由唯一键去重。建表语句见 `deploy/migrations/20261207_dao_friend.sql`，只新增表，不改动已有表。

### 恢复

Redis 丢失后，以 `REBUILD_PLAYER_FROM_DB=true` 启动。启动时会在恢复玩家资料之后，一起从 MySQL 恢复邀请码和道友关系。恢复不覆盖 Redis 中已有的数据，也不写入 pending。如果 Redis 里同一玩家已经有另一个码，服务记 error 日志并保留 Redis 中的值。

## 代码

- 领域：`internal/domain/daofriend/`（entity、repository、application、daofriendtest）
- Redis：`internal/infrastructure/repository_impl/dao_friend_redis_storage.go`
- MySQL：`internal/infrastructure/sync/dao_friend_mysql_sync.go`
- HTTP：`main.go`（路由）、`internal/processor/dao_friend.go`、`internal/processor/auth.go`（登录补 invite_code）、`internal/processor/dto/dao_friend.go`

## 测试

- 应用层：`dao_friend_application_impl_test.go`。覆盖码稳定性、并发首次登录、碰撞重试、四种状态、大小写敏感和限流。
- Redis：`dao_friend_redis_storage_test.go`，使用本地 DB 15。
- MySQL：`dao_friend_mysql_sync_test.go`，需要设置 `TEST_MYSQL_DSN`。
- HTTP：`main_test.go` 的 `TestDaoFriendBindFlow*`，按联调验收 1–5 的服务端部分逐条断言，并有一份走真实 Redis 的版本。
