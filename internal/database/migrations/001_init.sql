CREATE TABLE IF NOT EXISTS wa_gateway_sessions (
    name VARCHAR(50) PRIMARY KEY,
    device_jid TEXT UNIQUE,
    status VARCHAR(30) NOT NULL DEFAULT 'pending',
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS wa_gateway_message_logs (
    id BIGSERIAL PRIMARY KEY,
    session_name VARCHAR(50) NOT NULL,
    recipient VARCHAR(32) NOT NULL,
    message_type VARCHAR(20) NOT NULL,
    status VARCHAR(20) NOT NULL,
    whatsapp_message_id TEXT,
    error_message TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_wa_gateway_message_logs_created_at
    ON wa_gateway_message_logs (created_at DESC);

CREATE INDEX IF NOT EXISTS idx_wa_gateway_message_logs_session
    ON wa_gateway_message_logs (session_name, created_at DESC);
