-- 0098_gpu_watch_and_ssh_keys.sql：空卡提醒订阅与用户 SSH 公钥自助同步（可重复执行）。

-- user_gpu_watches：用户订阅的空卡提醒，每条只发送一次。target_type='node' 时 target_value 是节点编号，
-- 'gpu_model' 时是 GPU 型号（在订阅人已绑定的节点里匹配）。连续两次上报满足 min_free_gpus 后改为 triggered。
CREATE TABLE IF NOT EXISTS user_gpu_watches (
    id BIGSERIAL PRIMARY KEY,
    billing_username VARCHAR(50) NOT NULL,
    target_type VARCHAR(20) NOT NULL CHECK (target_type IN ('node', 'gpu_model')),
    target_value VARCHAR(160) NOT NULL,
    min_free_gpus INT NOT NULL CHECK (min_free_gpus >= 1),
    status VARCHAR(20) NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'triggered', 'cancelled')),
    triggered_node_id VARCHAR(50) NOT NULL DEFAULT '',
    triggered_free_gpus INT NOT NULL DEFAULT 0,
    triggered_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_user_gpu_watches_user
    ON user_gpu_watches(billing_username, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_user_gpu_watches_active_target
    ON user_gpu_watches(target_type, target_value)
    WHERE status = 'active';
CREATE UNIQUE INDEX IF NOT EXISTS uq_user_gpu_watches_active
    ON user_gpu_watches(billing_username, target_type, target_value, min_free_gpus)
    WHERE status = 'active';

-- user_ssh_public_keys：用户在网页上登记的 SSH 公钥。public_key 是规范化后的“类型 base64”，不含选项与注释；
-- fingerprint_sha256 与 ssh-keygen -l 的输出一致（SHA256:…）。
CREATE TABLE IF NOT EXISTS user_ssh_public_keys (
    id BIGSERIAL PRIMARY KEY,
    billing_username VARCHAR(50) NOT NULL,
    label VARCHAR(100) NOT NULL DEFAULT '',
    key_type VARCHAR(64) NOT NULL,
    public_key TEXT NOT NULL,
    fingerprint_sha256 VARCHAR(64) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_user_ssh_public_keys_fingerprint
    ON user_ssh_public_keys(billing_username, fingerprint_sha256);

-- 同一个节点账号同时只能有一个活动的公钥同步任务：再次同步时替换任务内容并更换 delivery_token
-- （与 uq_node_action_jobs_active_account 的处理一致）。
CREATE UNIQUE INDEX IF NOT EXISTS uq_node_action_jobs_active_ssh_keys
    ON node_action_jobs(node_id, local_username)
    WHERE action_type = 'sync_ssh_keys'
      AND status IN ('pending', 'leased');
