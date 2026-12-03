-- +goose Up
CREATE INDEX users_created_at ON users (created_at);

-- +goose Down
DROP TABLE users;
