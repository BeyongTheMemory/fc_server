# 冥榜后端交接（2026-12-06）

前端已按本文实现，后端由另一 agent 修改。冥榜 UI 位于天榜、地榜、人榜之后；协议名称统一使用 `dream`（沿用现有梦蝶局 mode）。

## 业务边界

- 只有从化蝶／庄周梦蝶入口领取的 `dream` 票据可进入冥榜。普通新局、普通续局不进入冥榜。
- 梦蝶局只参加冥榜，不更新天榜、地榜、人榜及普通局个人最佳，也不写入普通好友云成绩。梦蝶仍不能解锁成就。
- 续局沿用原 `run_id` 和模式。陨落确认结束、坐化、放弃旧局等最终结算沿用现有上报时机，不新增中途上传。
- 每个用户在每个时间窗口只保留一条最佳成绩；总榜、本月、本周沿用现有榜单的时区、窗口边界、榜单上限、小时刷新周期。
- 按 `stage`、`stage_cultivation`、`total_cultivation` 依次降序，同分先达成者在前。大数用十进制字符串比较，不能转 float/JavaScript Number。
- 无票据的离线梦蝶局和历史梦蝶局不补造票据、不回填冥榜；旧票据无 mode 时按普通局处理。

## 1. 新增 POST /runs/dream/start

认证、归属校验、限流和票据有效期沿用 `/runs/start`。使用独立路由，避免旧后端忽略新参数后签发普通局票据。

请求：

```json
{ "seed": "梦蝶 000123-X" }
```

种子沿用现有前端规则：去掉首尾空白；非空；长度最多 128 个 UTF-16 code units；保留大小写、前导零、中文、内部空格；不含 U+0000–U+001F 或 U+007F。不要套用普通局的 8 位字母数字限制，也不要数值化或截断。

响应 `data`（沿用项目标准响应包络）：

```json
{
  "run_id": "0123456789abcdef0123456789abcdef",
  "mode": "dream",
  "seed": "梦蝶 000123-X",
  "started_at_ms": 1796500000000,
  "expires_at_ms": 1796586400000
}
```

`run_id` 是 32 位小写十六进制；时间为正的毫秒安全整数且到期时间大于开始时间。服务端保存不可变的 owner、mode、seed。客户端必须收到 `mode: "dream"` 和完全相同的种子才使用票据。

现有 `POST /runs/start` 请求和响应保持兼容，创建普通 `ranked` 票据。不要由客户端在上传时自由选择成绩归属。

## 2. 扩展 POST /upload_score

请求不变：`run_id`、`stage`、`stage_cultivation`、`total_cultivation`。客户端不发送用于分榜的 mode；以数据库中的票据为准。

梦蝶票据：按已有 owner／有效期／重复提交规则校验，成绩写入独立冥榜记录，响应：

```json
{
  "ranked": true,
  "leaderboard": "dream",
  "updated": true,
  "best": {
    "stage": 12,
    "stage_cultivation": "9007199254740993",
    "total_cultivation": "19007199254740993"
  }
}
```

`updated` 和 `best` 都针对该用户的**冥榜总榜最佳**，不能返回普通榜最佳。未刷新时 `updated: false`，仍返回冥榜最佳；成绩成功入榜时 `best` 非空。冥榜成功响应必须含 `leaderboard: "dream"`，不要沿用旧梦蝶逻辑返回 `ranked: false`。

普通局可新增 `leaderboard: "global"`，也可暂时省略该字段，旧客户端保持可用。

同一 run_id 相同成绩重传幂等，不能重复计入；不同成绩重传按已有 409 规则拒绝。客户端持久化补传队列也保存目标榜，重启后仍校验响应归属。建议同分幂等重传保留首次提交时间。

## 3. 扩展 POST /fetch_rank

请求 `{}` 不变。现有 `global`、`region`、`friend`、`friend_board_version` 保持原义，新增 `dream`：

```json
{
  "dream": {
    "all": { "scope": "dream", "address": "", "address_level": 0, "window": "all", "self_rank": 0, "self_score": null, "score_meta_list": [] },
    "month": { "scope": "dream", "address": "", "address_level": 0, "window": "month", "self_rank": 0, "self_score": null, "score_meta_list": [] },
    "week": { "scope": "dream", "address": "", "address_level": 0, "window": "week", "self_rank": 0, "self_score": null, "score_meta_list": [] }
  }
}
```

此例仅展示新增字段，不能用它替代完整响应。冥榜为所有用户可查的全服榜，不依赖好友或位置授权。每个窗口结构与现有榜一致：

- 列表条目：`rank`、`user_id`、`user_name`、`avatar_url`、`create_time`、`stage`、`stage_cultivation`、`total_cultivation`、`seed`。
- `self_score` 含同样的成绩三字段及 seed；无成绩时严格为 `self_rank: 0, self_score: null`，有成绩时排名为正整数，包括榜外个人排名。
- `seed` 必须来自该条成绩原始票据，可为上述 128 字符内任意合法种子。列表显示省略文本，点击复制完整种子。
- 上线且无成绩时返回三个完整空榜；尚未启用时可省略 `dream` 或返回 `null`，前端显示“冥榜暂未开放”，原有榜单正常显示。
- 如果现有 `hidden: true` 全局关闭榜单，它仍覆盖冥榜；不要透出被隐藏的成绩。

## 验收建议

1. 普通票据只改变普通榜；梦蝶票据只改变冥榜；同一个用户在两榜的最佳成绩独立。
2. 梦蝶结算、续局后结算和离线重试均保留正确模式；离线无票据梦蝶不上传。
3. 长中文种子、大小写、前导零原样往返；无效种子返回 400，不生成票据。
4. 非本人票据、过期票据沿用现有拒绝规则；重复上报幂等且不改首次达成时间。
5. 大于 2^53 的修为逐位保留，三个窗口独立选最佳、排序，并提供榜外个人排名。
6. 无地区／好友授权照常读取冥榜；旧客户端、旧票据和普通榜云镜像不受影响。

前端本地验证不会创建真实对局、提交虚构成绩或改动用户存档。真实接口联调待后端部署后完成。

## 后端实现说明（2026-12-07）

- 票据：Redis `run:{run_id}` 新增 `mode` 字段（`ranked` / `dream`）；没有 `mode` 的旧票据按普通局处理。`/runs/start` 响应新增 `mode: "ranked"`。
- `/runs/dream/start` 与 `/runs/start` 共用开局频率计数（`RUN_START_LIMIT`）与有效期（`RUN_TICKET_TTL`）。种子按 JavaScript `trim` 的字符集去首尾空白后校验，响应返回规范化后的种子；种子不合法返回 400 且不签发、不计入频率限制。
- 冥榜存储：Redis `lb:dream:` 前缀，只有全国一级（`lb:dream:global`、`lb:dream:w:{YYYY-Www}:global`、`lb:dream:m:{YYYY-MM}:global`），元数据 `lb:dream:{user,wuser,muser}:{id}`；比较、窗口、同分规则与普通榜共用同一 Lua 脚本。
- 冥榜总榜最好成绩同步 MySQL 新表 `user_dream_best_score`（`deploy/migrations/20261207_dream_board.sql`）：Redis 脏集 `lb:dream:dirty`，与普通榜同一个同步器、同样只升不降；周/月榜不落库。
- 管理员清榜（`/admin/rank/reset`）一并清空冥榜 Redis 并软删除 `user_dream_best_score`（响应新增 `mysql_dream_soft_deleted`）；管理员重建（`/admin/rank/rebuild`）同时恢复冥榜（响应新增 `dream_players_restored` / `dream_weekly_restored` / `dream_monthly_restored`）。
- `/upload_score` 普通局响应也带 `ranked: true, leaderboard: "global"`。
