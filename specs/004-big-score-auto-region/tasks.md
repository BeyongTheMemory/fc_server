# 004 任务与验收

项目未上线，不做 v1/v2 兼容与数据迁移（见 plan.md）。

## 后端（fc_server，已完成 2026-11-10）

- [x] 修为规范十进制字符串解析，`MAX_CULTIVATION_DIGITS` 默认 1024、范围 16～4096；拒绝 JSON 数字、前导零、科学计数法等。
- [x] 排行榜成员编码长度前缀扩为 4 位；Lua 只做字节比较；全国/省/市及 all/month/week 一致；移除区县榜。
- [x] MySQL 备份列宽扩至 4096 位，去掉超限索引；4096 位往返测试。
- [x] `/upload_score`、`/fetch_rank` 不再接受客户端地区，统一使用玩家保存的服务端地区；未定位时天榜、人榜照常。
- [x] 腾讯位置服务逆地址解析 provider：坐标系、直辖市、仅省、海外、无结果、配额、坏响应、超时、签名测试；错误不泄露密钥/坐标/URL。
- [x] `POST /location/resolve`、`GET /users/me/location`、`POST /users/me/location/clear`：鉴权、no-store、限流、422/429/502/503/504；失败保留原地区；清除幂等。
- [x] 地区持久化到 Redis player hash 与 MySQL player_profile（revision/dirty 备份与恢复）；坐标不落库、不写日志。
- [x] `gofmt`、`go vet ./...`、`go test ./...`；隔离 MySQL 库上的 sync 集成测试。
- [x] README、`.env.example`、契约更新。

## 待办

- [ ] 部署环境清空 `lb:*`、重建 `user_best_score`、给 `player_profile` 加列（plan.md「Deployment」），配置 `LOCATION_API_KEY` 后重启。
- [ ] 用真实 Key 验证 `/location/resolve`（城市、直辖市、海外各一例）。
- [ ] 前端：模糊定位授权/拒绝/撤销流程、地榜空态与重试、请求体不再带 location；昵称头像无回归。
- [ ] 前端精确计分与存档迁移完成后，单独验收超过安全整数的真实成绩全链路；不能用 String(Number) 代替。
