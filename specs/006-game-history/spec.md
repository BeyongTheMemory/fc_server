# Feature Specification: 玩家历史游戏记录

**Feature Branch**: `[006-game-history]`  
**Created**: 2026-10-31  
**Status**: Implemented (2026-11-10)  
**Input**: 用户要求在“修行纪事”页面切换成就和历史记录；历史最多保留 100 局，并在后端 SDD 记录 API 与存储方案。

## 背景与边界

当前客户端把最近对局记录保存在本机，最多 100 局。后端已有受鉴权保护的 `POST /upload_game_record`：请求体是任意 JSON 对象，服务端生成记录 ID 后写入 Redis 队列，并由后台任务异步写入 MySQL `player_game_record`。该通用接口没有历史查询能力、固定摘要结构、客户端对局 ID 去重或每用户留存上限。

本规格新增成对的 `POST /game_records` 与 `GET /game_records`，专门承载结构化账号历史记录；现有 `POST /upload_game_record` 保持原样。无账号或离线时，客户端本地 100 局记录仍可用；账号同步由客户端后续接入。普通局、离线局和梦蝶局均可成为历史条目，不上传种子或手牌等复盘数据。

本规格遵循 `.specify/memory/constitution.md`：DTO 显式定义、Redis 承担在线读写、MySQL 异步持久化，在线查询不直接访问 MySQL。

## User Scenarios & Testing

### User Story 1 — 登录玩家查看跨设备历史 (Priority: P1)

玩家登录后打开历史记录，可以从服务端读取最近 100 局，按服务端接收时间从新到旧浏览，并通过分页加载更早的条目。

**Why this priority**: 历史记录页面需要在设备更换或本地数据丢失后仍能恢复账号记录。

**Independent Test**: 为同一账号上传超过一页的记录，使用游标连续查询；确认返回顺序正确、没有跨账号数据，且总量不超过 100 局。

**Acceptance Scenarios**:

1. **Given** 登录账号有已保存记录，**When** 客户端请求历史列表，**Then** 只返回 token 对应账号的记录，按服务端接收时间倒序排列。
2. **Given** 记录数超过单页上限，**When** 客户端使用返回游标继续请求，**Then** 页面无重复、无遗漏，直到 `has_more` 为 false。
3. **Given** 账号没有记录，**When** 查询历史，**Then** 返回 200 和空数组。

### User Story 2 — 结束对局后安全上报摘要 (Priority: P1)

客户端在一局真正结束后上报一条摘要。网络超时重试同一局时，服务端返回原记录而不重复计数；同一客户端对局 ID 携带不同摘要时拒绝冲突更新。

**Why this priority**: 对局记录不能因重试重复，也不能被同一局的后续不同请求改写。

**Independent Test**: 对同一账号、同一 `client_run_id` 重复提交相同与不同的摘要，分别验证幂等返回和 409 冲突。

**Acceptance Scenarios**:

1. **Given** 合法且未见过的摘要，**When** 客户端上报，**Then** 服务端返回记录 ID 与服务端接收时间，并使记录可查询。
2. **Given** 同一账号和 `client_run_id` 的相同摘要已接收，**When** 客户端重试，**Then** 返回同一 `record_id` 和 `created_at_ms`，且不增加记录数。
3. **Given** 同一账号和 `client_run_id` 已存在但摘要不同，**When** 客户端再次提交，**Then** 返回 409，原记录保持不变。
4. **Given** 旧客户端提交不含 `client_run_id` 的任意 JSON 对象，**When** 调用现有上报接口，**Then** 维持现有追加语义。

### User Story 3 — 最近 100 局有界保留 (Priority: P1)

系统为每个账号仅提供最近 100 条结构化历史摘要；新记录进入后，较旧的摘要不再出现在历史查询中。

**Why this priority**: 客户端页面和账号侧存储都需要稳定、有界的历史长度。

**Independent Test**: 为一个账号提交 101 个不同对局 ID，确认只查询到最新 100 条；另一账号的数据不受影响。

**Acceptance Scenarios**:

1. **Given** 账号已有 100 条摘要，**When** 接收第 101 条摘要，**Then** 查询结果只含 100 条且最旧条目已被淘汰。
2. **Given** 相同时间戳的多条记录，**When** 查询分页，**Then** 通过稳定的次级排序键返回确定顺序。

### Edge Cases

- 查询游标无效、被篡改或与请求参数格式不符时返回 400，不退化为第一页。
- Redis 不可用或上报队列已满时返回 503，不返回成功但丢失记录。
- MySQL 尚未配置或异步写入暂时失败时，已接受的最近记录仍可从 Redis 查询；积压/恢复策略沿用游戏记录后台同步组件。
- 本机离线记录的完成时间可能与服务端接收时间不同：展示字段保留客户端完成时间，服务端接收时间负责稳定排序、分页和留存。
- 旧通用游戏记录不保证包含历史摘要字段；历史查询只返回具有合法 `client_run_id` 的结构化摘要。

## Requirements

### Functional Requirements

- **FR-001**: 系统 MUST 新增 `POST /game_records` 接收结构化历史摘要；现有 `POST /upload_game_record` 的任意 JSON 对象语义 MUST 保持不变。
- **FR-002**: 结构化历史摘要 MUST 包含客户端对局 ID、完成时间、对局模式、结束原因、最高关卡、关卡名和整局修为。
- **FR-003**: 服务端 MUST 从鉴权 token 推导账号归属，不得接受请求体中的用户 ID 作为记录归属。
- **FR-004**: 对同一账号、仍在 100 局保留窗口内的相同 `client_run_id`，相同摘要 MUST 幂等返回原记录；摘要不相同时 MUST 返回 409 且保留首次内容。
- **FR-005**: 系统 MUST 提供受鉴权保护的历史查询接口，返回当前账号最近记录，支持默认页长 20、最大页长 50 的游标分页，顺序为 `created_at_ms DESC, record_id DESC`。
- **FR-006**: 查询接口 MUST 只暴露 token 所属账号的数据，不接受用户 ID 查询参数；空历史 MUST 返回 200 与空记录列表。
- **FR-007**: 系统 MUST 为每个账号将结构化历史摘要限制为最近 100 条；较旧摘要 MUST 从在线历史索引和 MySQL 持久副本中淘汰。现有不含 `client_run_id` 的通用记录不计入该上限，也不由新历史查询返回。
- **FR-008**: Redis MUST 支持在线新增、去重和查询；MySQL MUST 通过现有后台队列异步持久化；历史查询请求 MUST NOT 直接依赖 MySQL 在线查询。
- **FR-009**: 客户端模式 MUST 限定为 `ranked`、`offline`、`dream`；结束原因 MUST 限定为 `stopped`、`retired`。对局种子、手牌和客户端 user ID 不属于历史摘要。
- **FR-010**: 修为字段 MUST 使用向下取整后的非负整数十进制字符串，不使用 JSON 浮点数或科学计数法，并遵循大数成绩能力的长度边界；实际精确生成依赖客户端大数计分方案。

### Key Entities

- **GameHistoryRecord**: 玩家账号下的一局结束摘要。包括服务端 `record_id`、客户端 `client_run_id`、客户端 `finished_at_ms`、服务端 `created_at_ms`、模式、结束原因、最高关卡、关卡名及整局修为。
- **HistoryCursor**: 不透明的分页位置，绑定记录创建时间与稳定次级排序键；客户端不解析其内部结构。

## Success Criteria

### Measurable Outcomes

- **SC-001**: 每个账号的历史查询最多返回 100 条结构化摘要。
- **SC-002**: 对同一条记录重复上报 10 次，持久记录与查询条目仍各只有一条。
- **SC-003**: 查询用户 A 的历史时，任何用户 B 的记录均不出现在响应中。
- **SC-004**: Redis 在线历史读写和 MySQL 后台持久化故障边界符合现有统一响应契约，不出现 MySQL 在线查询。

## Assumptions

- 账号历史服务面向已登录账号；未登录时客户端继续使用本机最近 100 局。
- 登录后可同步普通局、离线局和梦蝶局摘要；梦蝶种子、手牌和复盘细节不上传。
- 排序与留存以服务端接收时间为准，页面显示的对局日期使用客户端完成时间。
- `/upload_game_record` 中不含 `client_run_id` 的旧请求继续按现有通用日志记录兼容处理。
- 修为字符串使用与 004 大数成绩规格一致的规范表示；客户端精确大数改造不属于本 feature。

## Open Questions

- 若用户退出微信账号，客户端待同步的历史是否继续保留在本机，以及换账号后的归属提示，由客户端同步设计阶段确认。

## Existing Evidence

- `specs/003-game-record/contracts/http-api.md`: 现有通用记录 POST 契约、Redis 队列和 MySQL `player_game_record`。
- `specs/005-run-ticket/contracts/http-api.md`: `run_id`、票有效期与当前对局模式。
- `.specify/memory/constitution.md`: 分层、显式 DTO、Redis 在线存储与 MySQL 异步持久化约束。
- 用户指令（2026-10-31）: 历史最多保留 100 局，并为其 API 与存储方式新增 SDD 记录。
