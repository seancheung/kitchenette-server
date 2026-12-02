package main

import (
	"context"
	"database/sql"
	"fmt"
)

const schemaVersion = 1

const librarySchemaSQL = `
CREATE TABLE ai_settings (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	provider TEXT NOT NULL,
	base_url TEXT NOT NULL,
	model TEXT NOT NULL,
	api_key TEXT NOT NULL
) STRICT;
INSERT INTO ai_settings (id, provider, base_url, model, api_key)
VALUES (1, 'openai', 'https://api.openai.com/v1', '', '');

CREATE TABLE media (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL CHECK(kind IN ('image','video')),
	name TEXT NOT NULL,
	filename TEXT NOT NULL UNIQUE,
	content_type TEXT NOT NULL
) STRICT;
CREATE TABLE recipes (
	id TEXT PRIMARY KEY,
	title TEXT NOT NULL CHECK(title <> ''),
	description TEXT NOT NULL,
	minutes INTEGER CHECK(minutes BETWEEN 1 AND 100000),
	cover_media_id TEXT REFERENCES media(id),
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL CHECK(created_at <= updated_at),
	name_key TEXT NOT NULL,
	ingredient_count INTEGER NOT NULL DEFAULT 0 CHECK(ingredient_count >= 0),
	search_text TEXT NOT NULL
) STRICT;
CREATE INDEX recipes_updated ON recipes(updated_at, id);
CREATE INDEX recipes_created ON recipes(created_at, id);
CREATE INDEX recipes_name ON recipes(name_key, id);
CREATE INDEX recipes_minutes ON recipes(minutes, id);
CREATE INDEX recipes_ingredients ON recipes(ingredient_count, id);

CREATE TABLE tags (
	id INTEGER PRIMARY KEY,
	tag_key TEXT NOT NULL UNIQUE,
	label TEXT NOT NULL
) STRICT;
CREATE TABLE recipe_tags (
	recipe_id TEXT NOT NULL REFERENCES recipes(id) ON DELETE CASCADE,
	tag_id INTEGER NOT NULL REFERENCES tags(id),
	position INTEGER NOT NULL CHECK(position >= 0),
	PRIMARY KEY(recipe_id, tag_id)
) STRICT;
CREATE INDEX recipe_tags_tag ON recipe_tags(tag_id);
CREATE TRIGGER prune_unused_tag AFTER DELETE ON recipe_tags BEGIN
	DELETE FROM tags WHERE id=old.tag_id AND NOT EXISTS (
		SELECT 1 FROM recipe_tags WHERE tag_id=old.tag_id
	);
END;
` + ingredientSchemaSQL + stepSchemaSQL

func initializeSchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version == schemaVersion {
		return tx.Commit()
	}
	if version != 0 {
		return fmt.Errorf("unsupported recipe database version %d (expected %d)", version, schemaVersion)
	}
	var hasTables bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name NOT GLOB 'sqlite_*')").Scan(&hasTables); err != nil {
		return err
	}
	if hasTables {
		return fmt.Errorf("existing database has no schema version; expected version %d", schemaVersion)
	}
	if _, err := tx.ExecContext(ctx, librarySchemaSQL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}
