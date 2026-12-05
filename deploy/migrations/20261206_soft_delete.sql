-- fc_server 表结构变更:user_best_score 与 player_game_record 增加 status(软删除)与 updated_at_ms(2026-12-06)
-- 服务不会自动执行任何 ALTER;发布新版本之前,由运维手工执行本脚本。需要 MySQL 5.7 及以上(生成列)。
-- 只改表结构与索引,不删除任何数据:已有行的 status 都是 0(正常)。两条 ALTER 都会重建整张表,大表请在低峰期执行。
--
-- status:0 正常,1 已删除(软删除)。删除时刻记在 updated_at_ms。
-- active_*:存储生成列(STORED),只在 status=0 时有值、否则为 NULL;唯一键建在它上面,只约束正常行,
--           已删除的行可以有任意多条(MySQL 唯一键允许多个 NULL)。
--
-- 执行前先确认现状(USE 正式库后):
--   SELECT TABLE_NAME, COLUMN_NAME FROM information_schema.COLUMNS
--   WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('user_best_score', 'player_game_record')
--     AND COLUMN_NAME IN ('seed', 'client_run_id', 'status', 'updated_at_ms');
-- 正常应有 seed、client_run_id,没有 status、updated_at_ms。

-- 本脚本基于线上现有结构(2026-12-06 核对):user_best_score 主键 user_id、已有 seed 列;
-- player_game_record 已有 client_run_id 列与 uk_user_client_run、idx_user_history_order 索引。

-- 1. 排行榜最好成绩:主键改为自增 id(同一玩家会有多行:一行正常 + 历次清榜软删除的行),
--    每人一行当前成绩由 uk_active_user 保证
ALTER TABLE user_best_score
  ADD COLUMN id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT FIRST,
  ADD COLUMN status TINYINT NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(清榜软删除)',
  ADD COLUMN updated_at_ms BIGINT NOT NULL DEFAULT 0 COMMENT '最近一次写入或状态变更时刻(Unix 毫秒)',
  ADD COLUMN active_user_id VARCHAR(64) AS (IF(status = 0, user_id, NULL)) STORED COMMENT '仅正常行非空,用于每人一行当前成绩的唯一约束',
  DROP PRIMARY KEY,
  ADD PRIMARY KEY (id),
  ADD UNIQUE KEY uk_active_user (active_user_id),
  ADD KEY idx_status_user (status, user_id);

-- 2. 游戏记录:在线历史按对局 ID 去重改由 uk_user_active_run 保证(只约束正常行)
ALTER TABLE player_game_record
  ADD COLUMN status TINYINT NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(超出 100 局保留窗口的历史摘要)',
  ADD COLUMN updated_at_ms BIGINT NOT NULL DEFAULT 0 COMMENT '写入或状态变更时刻(Unix 毫秒)',
  ADD COLUMN active_client_run_id VARCHAR(96) AS (IF(status = 0, client_run_id, NULL)) STORED COMMENT '仅正常行非空,用于在线历史按对局 ID 去重',
  DROP INDEX uk_user_client_run,
  ADD UNIQUE KEY uk_user_active_run (user_id, active_client_run_id),
  DROP INDEX idx_user_history_order,
  ADD KEY idx_user_history_order (user_id, status, created_at_ms, record_id);

-- 3. 可选:回填已有行的 updated_at_ms(不回填则为 0,表示变更前写入;代码不依赖它)。整表 UPDATE,大表可分批
-- UPDATE user_best_score SET updated_at_ms = UNIX_TIMESTAMP(updated_at) * 1000 WHERE updated_at_ms = 0;
-- UPDATE player_game_record SET updated_at_ms = created_at_ms WHERE updated_at_ms = 0;

-- 执行后核对(服务按这几项判断结构是否就绪,不符时同步报错并在日志里提示本脚本):
--   SELECT TABLE_NAME, INDEX_NAME, GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX) AS cols
--   FROM information_schema.STATISTICS
--   WHERE TABLE_SCHEMA = DATABASE()
--     AND ((TABLE_NAME = 'user_best_score' AND INDEX_NAME IN ('PRIMARY', 'uk_active_user', 'idx_status_user'))
--       OR (TABLE_NAME = 'player_game_record' AND INDEX_NAME IN ('uk_user_active_run', 'idx_user_history_order')))
--   GROUP BY TABLE_NAME, INDEX_NAME;
-- 期望:user_best_score      PRIMARY                = id
--       user_best_score      uk_active_user         = active_user_id
--       user_best_score      idx_status_user        = status,user_id
--       player_game_record   uk_user_active_run     = user_id,active_client_run_id
--       player_game_record   idx_user_history_order = user_id,status,created_at_ms,record_id
