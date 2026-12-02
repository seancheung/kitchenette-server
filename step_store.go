package main

import (
	"context"
	"database/sql"
)

const stepSchemaSQL = `
CREATE TABLE IF NOT EXISTS recipe_steps (
	recipe_id TEXT NOT NULL REFERENCES recipes(id) ON DELETE CASCADE,
	position INTEGER NOT NULL CHECK(position >= 0),
	title TEXT NOT NULL,
	body TEXT NOT NULL,
	PRIMARY KEY(recipe_id, position)
) STRICT, WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS step_media (
	recipe_id TEXT NOT NULL,
	step_position INTEGER NOT NULL,
	position INTEGER NOT NULL CHECK(position >= 0),
	media_id TEXT NOT NULL REFERENCES media(id),
	PRIMARY KEY(recipe_id, step_position, position),
	FOREIGN KEY(recipe_id, step_position) REFERENCES recipe_steps(recipe_id, position) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS step_media_media ON step_media(media_id);
CREATE INDEX IF NOT EXISTS recipes_cover_media ON recipes(cover_media_id) WHERE cover_media_id IS NOT NULL;
CREATE TRIGGER IF NOT EXISTS validate_new_cover BEFORE INSERT ON recipes
WHEN EXISTS (SELECT 1 FROM media WHERE id=new.cover_media_id AND kind!='image') BEGIN
	SELECT RAISE(ABORT, 'The cover must be an image.');
END;
CREATE TRIGGER IF NOT EXISTS validate_changed_cover BEFORE UPDATE OF cover_media_id ON recipes
WHEN EXISTS (SELECT 1 FROM media WHERE id=new.cover_media_id AND kind!='image') BEGIN
	SELECT RAISE(ABORT, 'The cover must be an image.');
END;
CREATE TRIGGER IF NOT EXISTS preserve_cover_kind BEFORE UPDATE OF kind ON media
WHEN new.kind!='image' AND EXISTS (SELECT 1 FROM recipes WHERE cover_media_id=old.id) BEGIN
	SELECT RAISE(ABORT, 'The cover must be an image.');
END;
CREATE TABLE IF NOT EXISTS detached_media (
	media_id TEXT PRIMARY KEY REFERENCES media(id) ON DELETE CASCADE
) STRICT;
CREATE TABLE IF NOT EXISTS pending_file_deletes (name TEXT PRIMARY KEY) STRICT;
CREATE TRIGGER IF NOT EXISTS detach_cover_on_change AFTER UPDATE OF cover_media_id ON recipes
WHEN old.cover_media_id IS NOT NULL AND old.cover_media_id IS NOT new.cover_media_id BEGIN
	INSERT OR IGNORE INTO detached_media(media_id) VALUES (old.cover_media_id);
END;
CREATE TRIGGER IF NOT EXISTS detach_cover_on_delete AFTER DELETE ON recipes
WHEN old.cover_media_id IS NOT NULL BEGIN
	INSERT OR IGNORE INTO detached_media(media_id) VALUES (old.cover_media_id);
END;
CREATE TRIGGER IF NOT EXISTS detach_step_attachment AFTER DELETE ON step_media BEGIN
	INSERT OR IGNORE INTO detached_media(media_id) VALUES (old.media_id);
END;
CREATE TRIGGER IF NOT EXISTS detach_replaced_step_attachment AFTER UPDATE OF media_id ON step_media
WHEN old.media_id != new.media_id BEGIN
	INSERT OR IGNORE INTO detached_media(media_id) VALUES (old.media_id);
END;
CREATE TRIGGER IF NOT EXISTS queue_file_delete AFTER DELETE ON media BEGIN
	INSERT OR IGNORE INTO pending_file_deletes(name) VALUES (old.filename);
END;`

const mediaObjectSQL = `json_object('id',m.id, 'url','/api/media/' || m.id, 'kind',m.kind, 'name',m.name)`

const recipeCoverSQL = `(SELECT ` + mediaObjectSQL + ` FROM media m WHERE m.id=r.cover_media_id)`

const recipeStepsSQL = `(
	SELECT json_group_array(json_object('title',s.title, 'body',s.body, 'media',json((
		SELECT json_group_array(` + mediaObjectSQL + ` ORDER BY sm.position)
		FROM step_media sm JOIN media m ON m.id=sm.media_id
		WHERE sm.recipe_id=s.recipe_id AND sm.step_position=s.position
	))) ORDER BY s.position)
	FROM recipe_steps s WHERE s.recipe_id=r.id
)`

const unreferencedMediaSQL = `NOT EXISTS (SELECT 1 FROM recipes WHERE cover_media_id=media.id)
	AND NOT EXISTS (SELECT 1 FROM step_media WHERE media_id=media.id)`

// During normal operation uploads can be waiting for their first recipe save.
const deleteDetachedMediaSQL = `DELETE FROM media WHERE id IN (SELECT media_id FROM detached_media)
	AND ` + unreferencedMediaSQL + `; DELETE FROM detached_media;`

func writeRecipeSteps(ctx context.Context, tx *sql.Tx, recipe *Recipe) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM recipe_steps WHERE recipe_id=?", recipe.ID); err != nil {
		return err
	}
	for i, step := range recipe.Steps {
		if _, err := tx.ExecContext(ctx, "INSERT INTO recipe_steps(recipe_id, position, title, body) VALUES(?,?,?,?)",
			recipe.ID, i, step.Title, step.Body); err != nil {
			return err
		}
		for j, attachment := range step.Media {
			if _, err := tx.ExecContext(ctx, "INSERT INTO step_media(recipe_id, step_position, position, media_id) VALUES(?,?,?,?)",
				recipe.ID, i, j, attachment.ID); err != nil {
				return err
			}
		}
	}
	return nil
}
