# HTTP API 契约：玩家成就（004）

日期：2026-10-31 · 通用约定（响应包裹、Bearer token、16 KiB 请求体上限、错误码）同 [002 契约](../../002-wechat-login/contracts/http-api.md)

## POST /upload_achievement

需要 token。结构化请求：

```json
{"achievement_id":"daluo_10","unlocked_at_ms":1793380000000,"detail":{"stage":37}}
```

| 字段 | 规则 |
|---|---|
| `achievement_id` | 必填，1～64 个字符，只能是字母、数字与 `_ . : -`。由客户端统一定义，发布后不改名；分档成就用不同 ID（如 `daluo_10`、`daluo_20`） |
| `unlocked_at_ms` | 可选，客户端解锁时间（Unix 毫秒）；省略或 0 时用服务端接收时间。早于 2020 年或领先服务端超过 24 小时返回 400 |
| `detail` | 可选，附加信息，必须是 JSON 对象，序列化后 ≤ 4 KiB、嵌套 ≤ 64 层；服务端原样保存，不解析 |

成功 200：

```json
{"code":200,"msg":"","data":{"achievement_id":"daluo_10","newly_unlocked":true,"unlocked_at_ms":1793380000000}}
```

## POST /achievement_stats

需要 token。客户端传入当前成就页展示的成就 ID，服务端返回每项成就的全局达成玩家数和达成率。使用 POST body 传 ID 列表，支持成就页面批量查询（客户端当前约有 81 项）。

```json
{"achievement_ids":["first_cultivation","first_tribulation"]}
```

| 字段 | 规则 |
|---|---|
| `achievement_ids` | 必填，1～100 个不重复的 ID；每个 ID 遵循 `/upload_achievement` 的字符和长度规则 |

成功 200：

```json
{"code":200,"msg":"","data":{"total_players":1200,"items":[
  {"achievement_id":"first_cultivation","unlocked_players":480,"unlock_rate_pct":40.0},
  {"achievement_id":"first_tribulation","unlocked_players":96,"unlock_rate_pct":8.0}
]}}
```

| 响应字段 | 规则 |
|---|---|
| `total_players` | 已创建的唯一玩家账号数，包含当前请求玩家，是达成率分母 |
| `items` | 每个请求 ID 恰好返回一项，顺序与请求相同；合法但无人解锁的 ID 也必须返回，计数和比率为 0。例外：第一份快照尚未算好、或服务端读取 Redis 失败（只记日志，不返回错误）时返回 `total_players: 0`、`items: []`，客户端不展示达成率 |
| `items[].achievement_id` | 与请求中的成就 ID 一致 |
| `items[].unlocked_players` | 解锁过该成就的唯一玩家账号数，范围为 0～`total_players` |
| `items[].unlock_rate_pct` | 百分比数值，范围 0～100，按 `unlocked_players / total_players × 100` 计算并四舍五入到小数点后一位；`total_players` 为 0 时返回 0 |

`first_cultivation`（初窥天机，完成第一次修行）恒返回 `unlocked_players = total_players`、`unlock_rate_pct = 100`（`total_players` 为 0 时为 0），不使用实际解锁计数。

响应仅包含全局聚合数，不包含玩家 ID、昵称、头像或个人解锁列表。

| 情况 | HTTP |
|---|---:|
| ID 列表为空、超过 100 个、重复或 ID 不合法 | 400 |
| 未登录或 token 失效 | 401 |

响应使用统一 `no-store` 缓存策略。统计每天计算一次，同一天内多次查询结果相同。

## 语义

- 每位玩家的每项成就只记录**首次解锁**。重复上传返回 200、`newly_unlocked: false` 与首次的 `unlocked_at_ms`，不覆盖、不报错，所以客户端可以放心重试。
- 归属玩家只取自 token；`detail` 里即使有 `user_id` 也只是普通数据。
- `newly_unlocked` 只表示服务端此前有没有这条记录（换设备后第一次补报也是 `true`），客户端是否弹“新解锁”提示以本地判断为准。

| 情况 | HTTP |
|---|---:|
| 字段不合法 | 400 |
| 未登录或 token 失效 | 401 |
| 请求体超过 16 KiB | 413 |
| 待写入积压已满（`GAME_RECORD_QUEUE_MAX`）或 Redis 不可用 | 503（稍后重试） |

## 存储

请求先写 Redis（`achievements:{user_id}` 判重，`achievement:queue` 待持久化，两步在同一个 Lua 脚本中原子完成），后台任务按 `RANK_SYNC_INTERVAL` 批量写入 MySQL：

```sql
CREATE TABLE player_achievement (
  id             BIGINT UNSIGNED AUTO_INCREMENT PRIMARY KEY,
  user_id        VARCHAR(64) NOT NULL,
  achievement_id VARCHAR(64) NOT NULL,
  unlocked_at_ms BIGINT      NOT NULL,
  received_at_ms BIGINT      NOT NULL,
  detail         JSON        NULL,
  client_ip      VARCHAR(45) NOT NULL DEFAULT '',  -- 首次上报请求的来源 IP
  UNIQUE KEY uk_user_achievement (user_id, achievement_id),
  KEY idx_achievement (achievement_id)
);
```

查询某玩家的成就：`SELECT achievement_id, unlocked_at_ms, detail FROM player_achievement WHERE user_id = ?`。
写入流程与游戏记录相同（持锁消费、提交后删除队头、唯一键去重重放、单条坏数据丢弃不阻塞）。

### 达成率计数

- 达成率为**每日快照**，不在每次请求或每次解锁时计算。快照保存在 Redis `achievement:stats:snapshot`（JSON：日期、计算时间、玩家总数、各成就解锁人数；TTL 7 天）。
- 快照日期按北京时间自然日划分。请求路径只读快照、从不等待统计：今天的快照存在则直接返回；只有旧快照时返回旧快照；一份都没有时返回空结果（见上）。后两种情况都会触发一次后台重新统计后立即返回。
- 每个实例同一时间最多一个后台统计；多实例用 `achievement:stats:lock`（SET NX，5 分钟）互斥，拿不到锁的实例直接放弃，不等待。
- 全量统计扫描 Redis（SCAN）：玩家总数 = `player:wx_*` 的唯一 key 数；某成就解锁人数 = 各 `achievements:{user_id}` 哈希中含该成就字段的玩家数。按 key 去重，计数按唯一账号统计，不按设备、请求次数或解锁事件次数统计。
- 不在 HTTP 请求路径查询 MySQL。
