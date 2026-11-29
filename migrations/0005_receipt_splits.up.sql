CREATE TABLE split_prompts (
    telegram_id INTEGER NOT NULL,
    message_id INTEGER NOT NULL,
    tenant_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    operation_id TEXT NOT NULL,
    transaction_id TEXT NOT NULL,
    split_version INTEGER NOT NULL,
    category_id TEXT NOT NULL,
    PRIMARY KEY(telegram_id,message_id)
);
