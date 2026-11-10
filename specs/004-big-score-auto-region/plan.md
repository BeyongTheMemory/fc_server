# Implementation Plan: 大数修为与自动地区榜

**Branch**: main | **Date**: 2026-11-10 | **Spec**: [spec.md](./spec.md) | **Contract**: [contracts/http-api.md](./contracts/http-api.md)

## Summary

项目尚未上线，按“不考虑任何兼容性”实施：直接修改现有 `/upload_score`、`/fetch_rank`，不新增 v2 路由、不保留旧解析行为、不写迁移工具。

1. 修为只接受规范十进制字符串，位数上限可配置（默认 1024，16～4096），排序编码长度前缀从 3 位扩为 4 位。
2. 地区改为服务端所有：玩家授权后提交模糊坐标，服务端用腾讯位置服务解析出标准省市并保存在玩家记录上；上传与拉榜都读这份地区。客户端 location 字段与区县榜移除。

## Technical Context

- Go 1.24、Gin、go-redis/v9、database/sql + go-sql-driver/mysql、zap；地图调用使用标准库 net/http，不引入 SDK。
- Redis 是在线数据源；MySQL 只做异步备份与恢复。
- 分层保持 processor → application → repository/provider interface ← infrastructure。

## What changed

### 大数修为

| 位置 | 变更 |
|------|------|
| `internal/domain/rank/entity/vo/score.go` | `ParseCultivation` 只接受 `0\|[1-9][0-9]*`；`SetMaxCultivationDigits` 由启动配置注入 |
| `internal/processor/dto/upload_score.go` | 修为字段改为 `string`（JSON 数字直接 400）；删除 location |
| `internal/processor/dto/game_history.go` | 历史摘要复用同一解析器与位数上限 |
| `internal/infrastructure/repository_impl/redis_keys.go` | 成员编码长度前缀 3→4 位；删除区县 key |
| `internal/infrastructure/repository_impl/rank_redis_storage.go` | Lua 只维护全国/省/市榜，删除 dist 字段 |
| `internal/infrastructure/sync/rank_mysql_sync.go`、`deploy/schema.sql` | 修为列 4096、score_key 8210，删除 district 列与超限的 score_key 索引 |
| `internal/config/config.go` | `MAX_CULTIVATION_DIGITS` |

### 自动地区

| 位置 | 变更 |
|------|------|
| `internal/domain/person/entity/vo/location.go` | 玩家地区值对象（省、市）与校验 |
| `internal/domain/person/provider/location.go` | `LocationResolver` 接口、`ErrLocationUnresolvable`（422）；超时/失败复用 `ErrUpstreamTimeout`/`ErrUpstream` |
| `internal/domain/person/repository/player.go` | `SetLocation`、`ClearLocation` |
| `internal/domain/person/application` | `ResolveLocation`（按玩家限流 → 全局每秒/每日预算 → 解析 → 校验 → 保存）、`ClearLocation` |
| `internal/infrastructure/tencentmap` | 腾讯位置服务逆地址解析：固定 HTTPS 地址、可选 SK 签名、WGS-84→GCJ-02、错误分类且不泄露 URL/密钥/坐标 |
| `internal/infrastructure/repository_impl/player_redis_storage.go` | player hash 增加 `province`、`city`、`location_at`；设置/清除递增 revision 并标脏，清除幂等 |
| `internal/infrastructure/sync/player_mysql_sync.go`、`deploy/schema.sql` | `player_profile` 增加 `province`、`city`、`location_at`，备份与恢复 |
| `internal/processor`、`main.go` | `POST /location/resolve`、`GET /users/me/location`、`POST /users/me/location/clear`；上传/拉榜从玩家记录取地区；422 映射 |
| `internal/config/config.go`、`.env.example`、README | `LOCATION_API_KEY`、`LOCATION_API_SK`、`LOCATION_HTTP_TIMEOUT`(3s)、`LOCATION_RESOLVE_LIMIT`(5)、`LOCATION_RESOLVE_WINDOW`(24h)、`LOCATION_QPS`(5)、`LOCATION_DAILY_LIMIT`(6000) |

### 地图服务额度控制

腾讯 Key 配额为并发 5 次/秒、6000 次/日。不做异步排队（解析需同步返回省市，排队还要持久化坐标），改为：

- 全局每秒预算：Redis 固定窗口计数 `auth:ratelimit:location-global:qps`（1 秒），用完时最多等 10×100ms 抢下一秒名额，仍无名额返回 `ErrLocationBusy`（503）。
- 全局每日预算：`auth:ratelimit:location-global:day:{北京日期}`（TTL 48h），用完返回 503，不再请求供应商。
- 供应商返回 120/121（超并发/超日配额）同样归为 `ErrLocationBusy`。
- 已保存地区 24 小时内有效（`LOCATION_REFRESH_INTERVAL`）：期内重复解析直接返回已保存地区，不请求供应商、不计入限流。不按坐标判断“位置未变”，因为那需要保存坐标。
- 每个玩家每 24 小时 5 次（只计真实请求），防止单个账号耗尽全局额度。

## Deployment（无迁移）

成员编码与表结构都变了，旧数据不兼容。已有环境部署前：

1. 清空 Redis 榜单：删除 `lb:*`（`player:*`、`auth:*` 等不受影响，玩家地区字段缺失即视为无地区）。
2. MySQL：`DROP TABLE user_best_score;` 并给 `player_profile` 加列（或直接重建表），服务启动时自动按新结构建表：

   ~~~sql
   ALTER TABLE player_profile
     ADD COLUMN province    VARCHAR(64) NOT NULL DEFAULT '' AFTER revision,
     ADD COLUMN city        VARCHAR(64) NOT NULL DEFAULT '' AFTER province,
     ADD COLUMN location_at BIGINT      NOT NULL DEFAULT 0  AFTER city;
   ~~~

3. 配置 `LOCATION_API_KEY`（腾讯位置服务 WebService Key，需开通逆地址解析；服务器出口 IP 白名单或配置 `LOCATION_API_SK` 签名）。未配置时服务照常启动，`/location/resolve` 返回 503，地榜为空。

## Validation

- `gofmt`、`go vet ./...`、`go build ./...`、`go test ./...` 通过（含本地 Redis 集成测试）。
- `TEST_MYSQL_DSN` 指向隔离库时 `go test ./internal/infrastructure/sync/` 通过（含 4096 位修为与地区备份/恢复）。
- 覆盖点：规范字符串边界（0、前导零、科学计数法、全角、1024/4096 位、2^53 相邻值、超 int64）；字节序与排名规则一致；地区解析成功/直辖市/仅省/海外/无结果/配额/坏响应/超时/签名/坐标系；限流、未配置 503、失败保留原地区、清除幂等、资料与地区互不影响；HTTP 层路由鉴权、no-store、错误码、客户端 location 被忽略、日志不含坐标。

## Not covered here

- 真实腾讯位置服务 Key 的联调（需要部署者提供 Key）。
- 前端：模糊定位授权与调用、地榜空态、精确大数计分与存档迁移（five_card 仓库）。
