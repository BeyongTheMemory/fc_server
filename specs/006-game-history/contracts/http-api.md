# HTTP API 契约：玩家历史游戏记录（006）

日期：2026-10-31（2026-11-10 已实现）。通用响应包裹、Bearer token、请求体上限和错误码沿用 [002 契约](../../002-wechat-login/contracts/http-api.md)。

实现补充：
- `POST /game_records` 只接受下表 7 个字段，全部必填；出现其他字段（如种子、手牌、`user_id`）返回 400。
- `POST /upload_game_record` 不做任何分流：请求体即使包含 `client_run_id`，也只作为 003 的任意 JSON 记录保存，不进入历史。
- 两个入口共用 Redis `game_record:queue` 与 MySQL `player_game_record`，以 `client_run_id` 列是否为 NULL 区分；积压上限同为 `GAME_RECORD_QUEUE_MAX`。
- 重建在线历史：以 `REBUILD_GAME_HISTORY_FROM_DB=true` 启动，开放 HTTP 前从 MySQL 回填每账号最近 100 条。
- 已有的 003 旧表在服务启动后的首轮同步中自动补齐 `client_run_id` 列与索引。

## POST /game_records

需要登录 token。该新入口只接受结构化历史摘要。现有 `POST /upload_game_record` 保持 003 中任意 JSON 对象的原有追加语义，与本历史查询集合分离。

```json
{
  "client_run_id": "m5v8v8q0-1",
  "finished_at_ms": 1793380000000,
  "mode": "ranked",
  "outcome": "stopped",
  "stage": 12,
  "stage_name": "大乘 - 圆满",
  "total_cultivation": "864000"
}
```

| 字段 | 类型 | 规则 |
|---|---|---|
| `client_run_id` | string | 1–96 个 ASCII 字母、数字或连字符；客户端一局内固定不变 |
| `finished_at_ms` | integer | 客户端完成时间，Unix 毫秒，正整数 |
| `mode` | string | `ranked`、`offline`、`dream` 之一 |
| `outcome` | string | `stopped`（止步）、`retired`（坐化留宝）之一 |
| `stage` | integer | 到达的最高关卡，从 1 开始的安全整数 |
| `stage_name` | string | 展示用境界名称，非空，最长 128 个字符 |
| `total_cultivation` | string | 整局修为向下取整后的非负规范十进制整数字符串；不接受符号、前导零、小数或科学计数法，长度遵循 004 的大数成绩上限 |

用户归属只取自 token。请求体不得携带可信 `user_id`。种子、手牌、牌序、IP、玩家头像昵称不属于这条历史摘要。`finished_at_ms` 用于展示；服务端生成的 `created_at_ms` 用于稳定排序、游标和留存。

首次接收成功 200：

```json
{"code":200,"msg":"","data":{"record_id":"9f1c…（32 位十六进制）","created_at_ms":1793380000000,"duplicate":false}}
```

200 表示摘要已进入 Redis 在线历史索引和异步 MySQL 持久化队列，因此可立即从历史查询接口读取；不等待 MySQL 同步完成。

同账号、同 `client_run_id`、摘要相同的重试返回原 `record_id` 和 `created_at_ms`，且 `duplicate:true`。如果该对局 ID 尚在保留窗口内但摘要不同，返回 409，不能覆盖原数据。记录被 100 局留存策略淘汰后，不再承诺该 ID 的永久幂等去重。

## GET /game_records

需要登录 token。账号归属从 token 得出；不接受 `user_id` 查询参数。

| Query | 类型 | 规则 |
|---|---|---|
| `limit` | integer | 默认 20，范围 1–50 |
| `cursor` | string | 可选不透明游标，由前一页响应返回；客户端不解析 |

成功 200：

```json
{
  "code": 200,
  "msg": "",
  "data": {
    "records": [
      {
        "record_id": "9f1c…（32 位十六进制）",
        "client_run_id": "m5v8v8q0-1",
        "created_at_ms": 1793380000000,
        "finished_at_ms": 1793379990000,
        "mode": "ranked",
        "outcome": "stopped",
        "stage": 12,
        "stage_name": "大乘 - 圆满",
        "total_cultivation": "864000"
      }
    ],
    "next_cursor": "opaque-cursor-or-null",
    "has_more": true
  }
}
```

- 返回次序固定为 `created_at_ms DESC, record_id DESC`；同毫秒记录仍有稳定次序。
- `records` 仅包含合法的结构化历史摘要，旧版通用 JSON 记录不返回。
- 单账号最多可查询最近 100 局。没有记录时返回 `records: []`、`next_cursor: null`、`has_more: false`。
- 游标边界应由服务端校验，不能仅以时间戳翻页导致同毫秒记录遗漏或重复。

## 错误

| 情况 | HTTP | 行为 |
|---|---:|---|
| POST 历史摘要字段缺失、类型或取值非法 | 400 | 不入队、不改变已有记录 |
| 同一保留窗口内的 `client_run_id` 已存在但摘要不同 | 409 | 原记录不变 |
| GET limit/cursor 非法 | 400 | 返回统一错误包裹 |
| 未登录或 token 失效 | 401 | 沿用 002 |
| POST 请求体超过既有上限 | 413 | 不入队 |
| Redis 不可用或持久化队列已满 | 503 | 不返回成功；客户端稍后重试 |

## 客户端期望

1. 一局真正结束（止步或坐化留宝）时才生成摘要并 POST `/game_records`；仅触发可重试失败时不提前上报结束记录。
2. `client_run_id` 在同一局所有重试中保持不变。客户端先保证本机最多保留 100 局，再按账号状态异步上报；本地历史不能因上报失败而删除。
3. 打开历史页后以 20 条为一页调用 `GET /game_records`，滚动到底后使用 `next_cursor` 拉下一页，最多展示服务端返回的 100 局。
4. 修为上报为十进制字符串时必须来自精确的客户端计分值，不能把已失真的 JavaScript `Number` 转成字符串冒充精确值；与 004 大数成绩改造共同验收。
