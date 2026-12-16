CREATE TABLE IF NOT EXISTS account_announcement_reads (
    role VARCHAR(20) NOT NULL CHECK (role IN ('admin', 'power_user', 'user')),
    username VARCHAR(50) NOT NULL,
    last_seen_announcement_id INT NOT NULL DEFAULT 0 CHECK (last_seen_announcement_id >= 0),
    updated_at TIMESTAMP NOT NULL DEFAULT NOW(),
    PRIMARY KEY (role, username)
);
