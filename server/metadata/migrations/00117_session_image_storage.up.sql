-- +goose Up
ALTER TABLE sessions ADD COLUMN image_storage_layout TEXT CHECK (image_storage_layout = 'external_webp');
