-- 20261207 分享邀请码与道友关系(specs/009):只新增两张表,不改动已有表,可重复执行。
-- 服务在第一轮同步时也会 CREATE TABLE IF NOT EXISTS;也可以在部署前手工执行本脚本。
-- 用法:mysql -h <数据库地址> -u <用户名> -p --default-character-set=utf8mb4 fc < 20261207_dao_friend.sql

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
