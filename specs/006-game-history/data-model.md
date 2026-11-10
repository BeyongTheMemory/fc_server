# 数据模型：玩家历史游戏记录（006）

日期：2026-10-31 · 本文描述待实现的存储期望，不是数据库迁移脚本。

## 历史摘要

| 字段 | 归属 | 用途 |
|---|---|---|
| `record_id` | 服务端 | 当前记录的服务端 ID，沿用 003 的 32 位随机十六进制 ID |
| `user_id` | 服务端 token | 账号归属；请求体不得决定该值 |
| `client_run_id` | 客户端 | 一局的稳定唯一 ID，用于保留窗口内幂等写入 |
| `finished_at_ms` | 客户端 | 实际结束时间，用于客户端展示日期 |
| `created_at_ms` | 服务端 | 接收时间，用于服务端新旧顺序、分页和淘汰 |
| `mode` | 客户端 | `ranked`、`offline`、`dream` |
| `outcome` | 客户端 | `stopped` 或 `retired` |
| `stage` | 客户端 | 最高到达关卡，1 起始 |
| `stage_name` | 客户端 | 最高关卡对应的境界显示名 |
| `total_cultivation` | 客户端 | 与 004 兼容的精确非负十进制整数文本 |

客户端 `client_run_id` 在 `RunState` 中生成；同一局续玩、重试或网络重传不得变更。历史摘要不保存种子、牌序、手牌、账号资料或客户端声称的玩家 ID。

## Redis 在线数据

Redis 是新增查询 API 的在线数据源；HTTP 查询路径不得访问 MySQL。

| Key | 类型 | 内容 |
|---|---|---|
| `game_record:history:{user_id}:recent` | ZSET | member 为 `record_id`，score 为服务端 `created_at_ms`；只保留最近 100 个 member |
| `game_record:history:{user_id}:data` | HASH | field 为 `record_id`，value 为结构化摘要及服务端元数据的 JSON |
| `game_record:history:{user_id}:run:{client_run_id}` | STRING | 指向当前保留摘要的 `record_id`，用于写入幂等判定 |
| `game_record:queue` | LIST | 沿用 003 的异步 MySQL 持久化队列 |

一次新摘要接收应原子完成：检查已有 run ID、确认队列容量、生成记录 ID、将摘要写入在线索引与 payload、追加持久化队列，并将每账号索引裁剪到最新 100 条。重复的相同摘要应在检查队列容量前返回原结果；队列满或 Redis 操作失败时不得留下“已查询但未排队”的半成功状态。

淘汰旧 member 时同步删除对应 payload 和 run ID 映射，避免在线索引之外的摘要继续被查询。服务端创建时间相同时以 `record_id DESC` 作为稳定次序；不透明 cursor 至少包含两个边界字段并由服务端编码。

## MySQL 持久副本

沿用 003 的 `player_game_record`，不新增存储引擎、不让 HTTP 请求同步查 MySQL。结构化摘要可在现有表上新增 nullable `client_run_id` 列：旧版任意 JSON 行保持 `NULL`，不参与历史摘要的 100 局限制；结构化行写入稳定 `client_run_id`。建议约束与索引：

```sql
ALTER TABLE player_game_record
  ADD COLUMN client_run_id VARCHAR(96) NULL,
  ADD UNIQUE KEY uk_user_client_run (user_id, client_run_id),
  ADD KEY idx_user_history_order (user_id, created_at_ms, record_id);
```

MySQL 对 nullable 复合唯一键允许多条旧记录的 `client_run_id` 为 NULL。历史摘要幂等以 `(user_id, client_run_id)` 为键；`record_id` 仍保持全局唯一，用于队列重放去重。

后台批处理在事务中插入摘要并清理每个受影响账号中超出最近 100 局的**结构化摘要行**。旧版通用 JSON 行不因新功能被删除。事务成功后才确认 Redis 队列消费；队列重放仍由 `record_id` 唯一键保护。清理以服务端 `created_at_ms DESC, record_id DESC` 顺序进行。

## 恢复、迁移与保留

- 正常请求从 Redis recent ZSET 和 payload HASH 读取，最多返回 100 条；游标分页在这一有界集合内完成。
- Redis 在线数据重建或恢复时，由后台恢复路径从 MySQL 读取每个账号最近 100 条结构化摘要并回填 Redis；不可把恢复查询放到单次 HTTP 查询的同步路径。
- 第一次引入时，003 中的旧记录缺少稳定客户端 run ID 和固定字段。保留原始行，不猜测字段、不伪造模式或结束原因；新历史查询只返回新增结构化摘要。
- 每账号 100 条只约束结构化历史摘要的 Redis 在线集与 MySQL 持久副本，不改变当前对不含 `client_run_id` 的旧通用日志上传语义。
- 玩家新账号、切换账号或卸载本机客户端不改变服务端账号历史归属。客户端本机历史单独最多保留 100 局；二者通过后续客户端同步流程衔接。
