CREATE TABLE payment_cards (
    id INTEGER PRIMARY KEY,
    telegram_id INTEGER NOT NULL,
    user_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    occurrence_id TEXT NOT NULL,
    version INTEGER NOT NULL,
    UNIQUE(telegram_id, user_id, tenant_id, occurrence_id, version)
);
CREATE TABLE payment_deliveries (
    telegram_id INTEGER NOT NULL,
    user_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    occurrence_id TEXT NOT NULL,
    due_date TEXT NOT NULL,
    PRIMARY KEY(telegram_id,user_id,tenant_id,occurrence_id,due_date)
);
CREATE TABLE payment_reminder_preferences (
    telegram_id INTEGER NOT NULL,
    user_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    local_hour INTEGER NOT NULL CHECK(local_hour BETWEEN 0 AND 23),
    PRIMARY KEY(telegram_id,user_id,tenant_id)
);
CREATE TABLE payment_prompts (
    telegram_id INTEGER NOT NULL,
    message_id INTEGER NOT NULL,
    card_id INTEGER NOT NULL REFERENCES payment_cards(id),
    PRIMARY KEY(telegram_id,message_id)
);
