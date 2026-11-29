CREATE TABLE amount_edits (
    telegram_id INTEGER NOT NULL,
    prompt_id INTEGER NOT NULL,
    tenant_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    transaction_id TEXT NOT NULL,
    operation_id TEXT NOT NULL,
    receipt_message INTEGER NOT NULL,
    expected_version INTEGER NOT NULL,
    expected_account TEXT NOT NULL,
    reply_id INTEGER NOT NULL DEFAULT 0,
    minor INTEGER NOT NULL DEFAULT 0,
    currency TEXT NOT NULL DEFAULT '',
    account TEXT NOT NULL DEFAULT '',
    saving INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(telegram_id, prompt_id)
);
