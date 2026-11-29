CREATE TABLE photo_receipts (
    id INTEGER PRIMARY KEY,
    telegram_id INTEGER NOT NULL,
    photo_message INTEGER NOT NULL,
    user_id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    draft TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','saving','saved','cancelled')),
    transaction_id TEXT NOT NULL DEFAULT '',
    UNIQUE(telegram_id, photo_message)
);

CREATE TABLE photo_receipt_prompts (
    telegram_id INTEGER NOT NULL,
    message_id INTEGER NOT NULL,
    receipt_id INTEGER NOT NULL REFERENCES photo_receipts(id),
    version INTEGER NOT NULL,
    category_index INTEGER NOT NULL,
    PRIMARY KEY(telegram_id,message_id)
);
