-- fc_server 建库建表(与代码中的建表语句一致,可重复执行;只用于新库,已有库的结构变更见 deploy/migrations/)
-- 用法:在能访问数据库内网地址的服务器上执行
--   mysql -h <数据库地址> -u <用户名> -p --default-character-set=utf8mb4 < schema.sql

CREATE DATABASE IF NOT EXISTS fc DEFAULT CHARACTER SET utf8mb4;
USE fc;

-- 排行榜最好成绩:status=0 为当前成绩(每人一行,由 uk_active_user 保证);管理员清榜时软删除(status=1,updated_at_ms 记清榜时刻),行保留
CREATE TABLE IF NOT EXISTS user_best_score (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id           VARCHAR(64)  NOT NULL,
  user_name         VARCHAR(64)  NOT NULL DEFAULT '',
  stage             BIGINT       NOT NULL,
  stage_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  total_cultivation VARCHAR(4096) CHARACTER SET ascii NOT NULL,
  score_key         VARCHAR(8210) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  achieved_at       BIGINT       NOT NULL,
  seed              VARCHAR(8) CHARACTER SET ascii NOT NULL DEFAULT '',
  client_ip         VARCHAR(45)  NOT NULL DEFAULT '',
  province          VARCHAR(64)  NOT NULL DEFAULT '',
  city              VARCHAR(64)  NOT NULL DEFAULT '',
  updated_at        TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP
                                 ON UPDATE CURRENT_TIMESTAMP,
  status            TINYINT      NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(清榜软删除)',
  updated_at_ms     BIGINT       NOT NULL DEFAULT 0 COMMENT '最近一次写入或状态变更时刻(Unix 毫秒)',
  active_user_id    VARCHAR(64)  AS (IF(status = 0, user_id, NULL)) STORED COMMENT '仅正常行非空,用于每人一行当前成绩的唯一约束',
  PRIMARY KEY (id),
  UNIQUE KEY uk_active_user (active_user_id),
  KEY idx_status_user (status, user_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

-- 冥榜(梦蝶局)最好成绩:规则同 user_best_score,没有地区;seed 为玩家输入的种子(utf8mb4_bin 原样保存)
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

-- 玩家资料(微信身份、昵称头像、服务端解析的省市;不保存坐标)
CREATE TABLE IF NOT EXISTS player_profile (
  user_id       VARCHAR(64)   NOT NULL,
  appid         VARCHAR(64)   NOT NULL,
  openid        VARCHAR(128)  NOT NULL,
  nickname      VARCHAR(64)   NOT NULL DEFAULT '',
  avatar_url    VARCHAR(2048) NOT NULL DEFAULT '',
  created_at    BIGINT        NOT NULL,
  last_login_at BIGINT        NOT NULL,
  updated_at    BIGINT        NOT NULL,
  revision      BIGINT        NOT NULL,
  province      VARCHAR(64)   NOT NULL DEFAULT '',
  city          VARCHAR(64)   NOT NULL DEFAULT '',
  location_at   BIGINT        NOT NULL DEFAULT 0,
  synced_at     TIMESTAMP     NOT NULL DEFAULT CURRENT_TIMESTAMP
                              ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (user_id),
  UNIQUE KEY uk_appid_openid (appid, openid)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 游戏记录(一人多条,只追加)。client_run_id 仅结构化历史摘要(specs/006)非空:
-- 在线行(status=0)按 (user_id, client_run_id) 唯一(uk_user_active_run)。历史摘要每账号在线保留最近 100 条:
-- 后台修剪把更旧的行软删除(status=1,updated_at_ms 记修剪时刻),行保留。
-- 已有的旧表不会被服务自动修改,结构变更见 deploy/migrations/。
CREATE TABLE IF NOT EXISTS player_game_record (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  record_id     CHAR(32)        NOT NULL,
  user_id       VARCHAR(64)     NOT NULL,
  data          JSON            NOT NULL,
  created_at_ms BIGINT          NOT NULL,
  client_ip     VARCHAR(45)     NOT NULL DEFAULT '',
  client_run_id VARCHAR(96)     NULL,
  status        TINYINT         NOT NULL DEFAULT 0 COMMENT '0 正常 1 已删除(超出 100 局保留窗口的历史摘要)',
  updated_at_ms BIGINT          NOT NULL DEFAULT 0 COMMENT '写入或状态变更时刻(Unix 毫秒)',
  active_client_run_id VARCHAR(96) AS (IF(status = 0, client_run_id, NULL)) STORED COMMENT '仅正常行非空,用于在线历史按对局 ID 去重',
  PRIMARY KEY (id),
  UNIQUE KEY uk_record_id (record_id),
  KEY idx_user_created (user_id, created_at_ms),
  UNIQUE KEY uk_user_active_run (user_id, active_client_run_id),
  KEY idx_user_history_order (user_id, status, created_at_ms, record_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 成就(每人每项一行,保留首次解锁)
CREATE TABLE IF NOT EXISTS player_achievement (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id        VARCHAR(64)     NOT NULL,
  achievement_id VARCHAR(64)     NOT NULL,
  unlocked_at_ms BIGINT          NOT NULL,
  received_at_ms BIGINT          NOT NULL,
  detail         JSON            NULL,
  client_ip      VARCHAR(45)     NOT NULL DEFAULT '',
  PRIMARY KEY (id),
  UNIQUE KEY uk_user_achievement (user_id, achievement_id),
  KEY idx_achievement (achievement_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 玩家邀请码:每个玩家一个(主键 user_id),每个码只属于一个玩家(uk_invite_code,ascii_bin 区分大小写)
CREATE TABLE IF NOT EXISTS player_invite_code (
  user_id       VARCHAR(64) NOT NULL,
  invite_code   VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
  created_at_ms BIGINT      NOT NULL,
  PRIMARY KEY (user_id),
  UNIQUE KEY uk_invite_code (invite_code)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- 道友关系:每对玩家一行,(user_id_low, user_id_high) 为按字节序排序后的两个 user_id;inviter_user_id 为分享卡片的一方
CREATE TABLE IF NOT EXISTS dao_friend (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id_low     VARCHAR(64)     NOT NULL,
  user_id_high    VARCHAR(64)     NOT NULL,
  inviter_user_id VARCHAR(64)     NOT NULL,
  created_at_ms   BIGINT          NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_pair (user_id_low, user_id_high),
  KEY idx_high (user_id_high)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
