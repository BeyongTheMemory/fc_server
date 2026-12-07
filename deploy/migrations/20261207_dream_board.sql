-- 20261207 冥榜(梦蝶局排行榜,specs/010):新增一张表 user_dream_best_score,不改动任何已有表,可重复执行。
-- 用法:mysql -h <数据库地址> -u <用户名> -p --default-character-set=utf8mb4 fc < 20261207_dream_board.sql
-- 需要 MySQL 5.7 及以上(生成列)。新建空表,不锁已有表、不迁移数据。
--
-- 结构与规则同 user_best_score(每人一行当前成绩、只升不降、管理员清榜时软删除 status=1),区别:
--   - 没有 province / city(冥榜只有全服一级);
--   - seed 为玩家输入的梦蝶种子,最多 128 个 UTF-16 code unit(含中文、emoji、内部空格),utf8mb4_bin 原样保存。
-- 服务只同步冥榜总榜最好成绩(Redis lb:dream:dirty → 本表);周/月榜不落库,重建时尽力恢复。

CREATE TABLE IF NOT EXISTS user_dream_best_score (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id           VARCHAR(64)  NOT NULL,
  user_name         VARCHAR(64)  NOT NULL DEFAULT '',
  stage             BIGINT       NOT NULL,
  stage_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  total_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  score_key         VARCHAR(8210) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  achieved_at       BIGINT       NOT NULL,
  seed              VARCHAR(128) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL DEFAULT '' COMMENT '梦蝶种子(玩家输入,原样保存)',
  client_ip         VARCHAR(45)  NOT NULL DEFAULT '',
  updated_at        TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP
                                 ON UPDATE CURRENT_TIMESTAMP,
  status            TINYINT      NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(清榜软删除)',
  updated_at_ms     BIGINT       NOT NULL DEFAULT 0 COMMENT '最近一次写入或状态变更时刻(Unix 毫秒)',
  active_user_id    VARCHAR(64)  AS (IF(status = 0, user_id, NULL)) STORED COMMENT '仅正常行非空,用于每人一行当前成绩的唯一约束',
  PRIMARY KEY (id),
  UNIQUE KEY uk_active_user (active_user_id),
  KEY idx_status_user (status, user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- 执行后核对:
--   SHOW CREATE TABLE user_dream_best_score;
