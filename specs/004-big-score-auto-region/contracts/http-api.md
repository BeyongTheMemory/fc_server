# HTTP API Contract: 大数修为与自动地区榜（004）

**Status**: 已在 fc_server 实现（2026-11-10）。项目尚未上线，本契约**不保留任何旧行为兼容**：没有 v1/v2 双路由，没有数据迁移；旧的客户端 location、科学计数法、JSON 数字修为、区县榜全部移除。

## 1. Common rules

- Content-Type: application/json; charset=utf-8.
- 成功：HTTP 200，`{code:200,msg:"",data:<payload>}`；错误：HTTP 状态与 body.code 相同，data 为 null。
- 受保护接口需要 `Authorization: Bearer <token>`，身份只取自 token。
- `/users/*` 与 `/location/*` 响应 `Cache-Control: no-store`。
- 请求体上限 16 KiB，超出 413。
- 错误码：
  - 400 JSON 格式错误、字段缺失/非法、修为不是规范十进制字符串或超过位数上限。
  - 401 token 缺失、过期或无效（含玩家记录不存在）。
  - 409 同一 run_id 提交不同成绩（被拒绝的重试没有任何副作用）。
  - 413 请求体过大。
  - 422 坐标无法解析为受支持的省份（海外、海域、无省级行政区）。
  - 429 超出每个玩家的地区解析限频。
  - 502 地图服务失败或返回不可用的数据。
  - 503 地图服务繁忙（全局每秒/每日额度用完，或供应商返回超并发/超日配额），或未配置地图服务（`LOCATION_API_KEY` 为空），或依赖不可用。繁忙时 msg 为 `location service is busy, retry later`。
  - 504 地图服务超时。
- 5xx 文案固定，不回显供应商响应、URL、密钥或坐标。请求日志不记录请求体。

## 2. Scores

### POST /upload_score

需要 token 和本局 `POST /runs/start` 签发的 run_id（票据所有权、过期、最短耗时、重复提交、profile 语义不变，见 specs/005）。

Request:

~~~json
{
  "run_id": "ticket-from-runs-start",
  "stage": 39,
  "stage_cultivation": "9007199254740993",
  "total_cultivation": "19007199254740993",
  "profile": {"nickname": "道友", "avatar_url": "https://thirdwx.qlogo.cn/example/132"}
}
~~~

Rules:

- `stage`：JSON 整数，范围 [1, MAX_STAGE]。
- `stage_cultivation`、`total_cultivation`：必填 JSON **字符串**，匹配 `0|[1-9][0-9]*`。不接受 JSON 数字、正负号、空白、前导零、小数、科学计数法、全角数字。
- 每项最多 `MAX_CULTIVATION_DIGITS` 位（默认 1024，可配 16～4096）。
- `total_cultivation` ≥ `stage_cultivation`（精确十进制比较）。
- 请求**不带地区**；即使带了 `location` 也被忽略。成绩进入哪个地区榜由玩家已保存的服务端地区决定（§4）。
- 任一字段非法则整个请求 400，不改资料、不消耗票据、不记分。
- 相同 run_id + 相同成绩重试返回原结果；相同 run_id + 不同成绩 409。

Success data:

~~~json
{"updated":true,"best":{"stage":39,"stage_cultivation":"9007199254740993","total_cultivation":"19007199254740993"}}
~~~

### POST /fetch_rank

需要 token。请求体 `{}`，内容被忽略（不接受客户端地区）。

Response：`hidden`、`friend_board_version`（见 specs/008）、`global`、`region`、`friend`；每个可用类别含 `all`/`month`/`week` 三个窗口，不可用为 null。

- `region` 按玩家已保存的省市计算；没有保存地区时为 null，天榜与人榜照常返回。
- 每个窗口独立判断：该城市人数 ≥ `REGION_MIN_PLAYERS`（默认 10）用城市榜（`scope:"city"`、`address:"杭州市"`、`address_level:2`），否则用省榜（`scope:"province"`、`address:"浙江省"`、`address_level:1`）。只有省份没有城市时直接用省榜。
- 隐藏开关、好友榜、榜单长度、同分排序、窗口边界不变。
- `score_meta_list[*]` 与 `self_score` 中的修为都是规范十进制字符串，服务端不经过浮点。

## 3. Precision and storage invariants

- 修为内部是规范十进制字符串，比较为“先比位数，再逐字节比较”。
- Redis 榜单 ZSET 的 score 恒为 0，排序完全由成员字符串的字节序决定：
  `stage(10 位) + len(stage_cultivation)(4 位) + stage_cultivation + len(total_cultivation)(4 位) + total_cultivation + (9999999999 - achieved_at)(10 位) + ":" + user_id`。
  依次为关卡降序、本关修为降序、整局修为降序、先达成者在前。Lua 只做字节比较，不用 `tonumber` 处理修为。
- MySQL `user_best_score` 仅做异步备份/恢复：修为列 `VARCHAR(4096)`，`score_key VARCHAR(8210)`，不建 score_key 索引。
- 旧格式 Redis 榜单与旧 MySQL 表结构**不做迁移**；部署本版本前清空 `lb:*` 并重建相关表（见 plan.md）。

## 4. Location APIs

### POST /location/resolve

需要 token。玩家主动开启地区榜位置用途授权后，客户端调用 `wx.getFuzzyLocation({type:'gcj02'})`，把坐标提交给服务端。

Request:

~~~json
{"latitude":30.2,"longitude":120.1,"coordinate_type":"gcj02"}
~~~

Rules:

- `latitude` ∈ [-90,90]、`longitude` ∈ [-180,180]，必须是 JSON 数字。
- `coordinate_type` 必填，`"gcj02"` 或 `"wgs84"`（服务端把 wgs84 转换为 gcj02 后再查询）。
- 地图服务为腾讯位置服务逆地址解析，地址与密钥只在服务端配置，客户端无法选择。
- 只接受中国境内（nation_code 156）且有省级行政区的结果；保存标准省、市。直辖市的省市同名；没有地级市的位置（如省直辖县级市）只保存省份。不保存区县。
- 解析失败、超时、不受支持的区域或供应商数据异常都**不覆盖**已保存的有效地区。
- 已保存地区在 `LOCATION_REFRESH_INTERVAL`（默认 24 小时）内视为有效：期内再次调用直接返回已保存的地区和原 `resolved_at`，不请求地图服务、不计入下面的限流。玩家清除地区后下一次调用立即重新解析。
- 限流（只对真正请求地图服务的调用计数，均在 Redis 中，多实例共享）：
  - 每个玩家默认每 24 小时最多 5 次（`LOCATION_RESOLVE_LIMIT`/`LOCATION_RESOLVE_WINDOW`），超出 429。
  - 全局每秒最多 `LOCATION_QPS` 次（默认 5，对应腾讯 Key 并发配额）；名额用完时服务端最多等待约 1 秒抢下一秒的名额，仍没有则 503。
  - 全局每日（北京时间）最多 `LOCATION_DAILY_LIMIT` 次（默认 6000，对应 Key 日配额），用完 503，次日恢复。
  - 地图请求总超时默认 3 秒（`LOCATION_HTTP_TIMEOUT`）。
- 坐标只作为本次请求输入：不落库、不缓存、不写日志、不出现在错误或响应里。

Success data（解析结果对该账号所有设备共享）:

~~~json
{"location":{"province":"浙江省","city":"杭州市"},"resolved_at":1793400000}
~~~

`resolved_at` 为 Unix 秒。

### GET /users/me/location

需要 token。返回已保存地区，格式同上；没有地区时：

~~~json
{"location":null,"resolved_at":null}
~~~

### POST /users/me/location/clear

需要 token。幂等清除省、市与解析时间，返回 `data=null`。不删除成绩、资料、会话、好友，不撤销微信授权。之后的成绩只进入天榜与人榜。

## 5. Ownership and ranking semantics

- 地区属于玩家记录，与昵称头像独立：登录刷新、`PATCH /users/me/profile`、上传成绩时的 `profile` 都不会改变地区。
- Redis 是在线数据源；地区随玩家资料的 revision/dirty 机制备份到 MySQL `player_profile`（`province`、`city`、`location_at`），`REBUILD_PLAYER_FROM_DB` 时恢复。
- 同一玩家的 `/upload_score` 与 `/fetch_rank` 读取同一份服务端地区。
- 地区变化只影响之后的查询与之后**刷新纪录**的成绩；不会把历史最好成绩复制到新地区。玩家刷新纪录时，旧纪录从原地区榜移除，新纪录进入当时的地区榜（“上报时地区”语义）。

## 6. Client integration notes

- 已授权模糊定位时，可在进入排行榜前自动调用 `/location/resolve`。服务端 24 小时内不会重复请求地图服务，前端重复调用是安全的；为省一次 wx.getFuzzyLocation，也可以只在地区为空或 `resolved_at` 超过 1 天时调用。
- 429/503 不需要立即重试，下次进入排行榜时再试即可。
- 拒绝授权、422、502/503/504 时：不填虚构城市，地榜显示空态与“开启地区榜/重试”入口；天榜、人榜、单机不受影响。
- 玩家撤回位置用途时调用 `/users/me/location/clear`。
- 修为必须由客户端精确整数计分得到；不要用 `String(Number)` 生成超过 `Number.MAX_SAFE_INTEGER` 的值。展示时按位数格式化，比较时先比长度再比字典序，不要转 Number。
