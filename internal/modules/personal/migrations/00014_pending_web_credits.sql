-- +goose Up
CREATE INDEX personal_pending_web_credits ON demo_credit_operations(scope)
    WHERE receipt IS NULL AND id LIKE 'web:%';

-- +goose Down
DROP INDEX personal_pending_web_credits;
