-- +goose Up
SET lock_timeout = '5s';
CREATE TABLE trial_orders (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id    bigint      NOT NULL REFERENCES users (id),
    note       text,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX trial_orders_user_id ON trial_orders (user_id);

-- +goose Down
DROP TABLE trial_orders;
