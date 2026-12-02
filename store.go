package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

type Media struct {
	ID   string `json:"id"`
	URL  string `json:"url"`
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type Ingredient struct {
	Name   string `json:"name"`
	Amount string `json:"amount"`
	Unit   string `json:"unit"`
}

type Step struct {
	Title string  `json:"title"`
	Body  string  `json:"body"`
	Media []Media `json:"media"`
}

type Recipe struct {
	ID          string       `json:"id"`
	Title       string       `json:"title"`
	Description string       `json:"description"`
	Tags        []string     `json:"tags"`
	Minutes     *int         `json:"minutes"`
	Cover       *Media       `json:"cover"`
	Ingredients []Ingredient `json:"ingredients"`
	Steps       []Step       `json:"steps"`
}

type store struct {
	db      *sql.DB
	uploads string
}

func openStore(ctx context.Context, dir string) (*store, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	uploads := filepath.Join(absolute, "uploads")
	if err := os.MkdirAll(uploads, 0750); err != nil {
		return nil, err
	}
	path := filepath.ToSlash(filepath.Join(absolute, "cookbook.db"))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, `
PRAGMA journal_mode=WAL;
CREATE TABLE IF NOT EXISTS recipes (
	id TEXT PRIMARY KEY,
	document TEXT NOT NULL,
	search_text TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS recipe_tags (
	recipe_id TEXT NOT NULL REFERENCES recipes(id) ON DELETE CASCADE,
	tag_key TEXT NOT NULL,
	label TEXT NOT NULL,
	PRIMARY KEY(recipe_id, tag_key)
);
CREATE INDEX IF NOT EXISTS recipe_tags_key ON recipe_tags(tag_key);
CREATE TABLE IF NOT EXISTS media (
	id TEXT PRIMARY KEY,
	kind TEXT NOT NULL,
	name TEXT NOT NULL,
	filename TEXT NOT NULL UNIQUE,
	content_type TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS recipe_media (
	recipe_id TEXT NOT NULL REFERENCES recipes(id) ON DELETE CASCADE,
	media_id TEXT NOT NULL REFERENCES media(id),
	PRIMARY KEY(recipe_id, media_id)
);
CREATE INDEX IF NOT EXISTS recipe_media_media ON recipe_media(media_id);
CREATE TABLE IF NOT EXISTS detached_media (
	media_id TEXT PRIMARY KEY REFERENCES media(id) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS pending_file_deletes (name TEXT PRIMARY KEY);
CREATE TRIGGER IF NOT EXISTS queue_detached_media AFTER DELETE ON recipe_media BEGIN
	INSERT OR IGNORE INTO detached_media(media_id) VALUES (old.media_id);
END;
CREATE TRIGGER IF NOT EXISTS queue_file_delete AFTER DELETE ON media BEGIN
	INSERT OR IGNORE INTO pending_file_deletes(name) VALUES (old.filename);
END;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	s := &store{db: db, uploads: uploads}
	s.cleanDeletedFiles()
	return s, nil
}

func newID() string {
	var bytes [16]byte
	rand.Read(bytes[:])
	return hex.EncodeToString(bytes[:])
}

type inputError string

func (e inputError) Error() string { return string(e) }

func (r *Recipe) normalize() error {
	r.Title = strings.TrimSpace(r.Title)
	if r.Title == "" || utf8.RuneCountInString(r.Title) > 300 {
		return inputError("Title must contain 1 to 300 characters.")
	}
	if r.Minutes != nil && (*r.Minutes < 1 || *r.Minutes > 100000) {
		return inputError("Time must be a positive whole number of minutes, up to 100000.")
	}
	if len(r.Tags) > 100 || len(r.Ingredients) > 300 || len(r.Steps) > 300 {
		return inputError("Recipe has too many tags, ingredients or steps.")
	}
	seen := make(map[string]bool)
	tags := []string{}
	for _, tag := range r.Tags {
		tag = strings.TrimSpace(tag)
		key := strings.ToLower(tag)
		if utf8.RuneCountInString(tag) > 100 {
			return inputError("Tags may contain up to 100 characters.")
		}
		if tag != "" && !seen[key] {
			tags = append(tags, tag)
			seen[key] = true
		}
	}
	r.Tags = tags
	if r.Ingredients == nil {
		r.Ingredients = []Ingredient{}
	}
	for i := range r.Ingredients {
		ing := &r.Ingredients[i]
		ing.Name = strings.TrimSpace(ing.Name)
		ing.Amount = strings.TrimSpace(ing.Amount)
		ing.Unit = strings.TrimSpace(ing.Unit)
		if ing.Name == "" {
			return inputError("Each ingredient needs a name.")
		}
	}
	if r.Steps == nil {
		r.Steps = []Step{}
	}
	for i := range r.Steps {
		step := &r.Steps[i]
		step.Title = strings.TrimSpace(step.Title)
		step.Body = strings.TrimSpace(step.Body)
		if step.Media == nil {
			step.Media = []Media{}
		}
		if len(step.Media) > 60 {
			return inputError("A step can have up to 60 attachments.")
		}
		if step.Title == "" && step.Body == "" && len(step.Media) == 0 {
			return inputError("Each step needs text or an attachment.")
		}
	}
	return nil
}

func (s *store) list(ctx context.Context, query, tag string) ([]Recipe, error) {
	query = strings.ToLower(strings.TrimSpace(query))
	tag = strings.ToLower(strings.TrimSpace(tag))
	rows, err := s.db.QueryContext(ctx, `SELECT document FROM recipes r
WHERE instr(search_text, ?) > 0 AND (? = '' OR EXISTS (
	SELECT 1 FROM recipe_tags t WHERE t.recipe_id = r.id AND t.tag_key = ?))
ORDER BY updated_at DESC, id`, query, tag, tag)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Recipe{}
	for rows.Next() {
		var document []byte
		var r Recipe
		if err := rows.Scan(&document); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(document, &r); err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	return items, rows.Err()
}

func (s *store) recipe(ctx context.Context, id string) (Recipe, error) {
	var doc []byte
	var r Recipe
	if err := s.db.QueryRowContext(ctx, "SELECT document FROM recipes WHERE id=?", id).Scan(&doc); err != nil {
		return r, err
	}
	err := json.Unmarshal(doc, &r)
	return r, err
}

func (s *store) tags(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT min(label) FROM recipe_tags GROUP BY tag_key ORDER BY tag_key")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := []string{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		tags = append(tags, t)
	}
	return tags, rows.Err()
}

func canonicalMedia(ctx context.Context, tx *sql.Tx, refs map[string]Media, src *Media, cover bool) error {
	m, ok := refs[src.ID]
	if !ok {
		if src.ID == "" {
			return inputError("An attachment is missing its upload ID.")
		}
		err := tx.QueryRowContext(ctx, "SELECT id,kind,name FROM media WHERE id=?", src.ID).Scan(&m.ID, &m.Kind, &m.Name)
		if errors.Is(err, sql.ErrNoRows) {
			return inputError("An attachment no longer exists.")
		}
		if err != nil {
			return err
		}
		m.URL = "/api/media/" + m.ID
		refs[m.ID] = m
	}
	if cover && m.Kind != "image" {
		return inputError("The cover must be an image.")
	}
	*src = m
	return nil
}

func (s *store) save(ctx context.Context, recipe *Recipe, create bool) error {
	if err := recipe.normalize(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	refs := map[string]Media{}
	if recipe.Cover != nil {
		if err := canonicalMedia(ctx, tx, refs, recipe.Cover, true); err != nil {
			return err
		}
	}
	for i := range recipe.Steps {
		for j := range recipe.Steps[i].Media {
			if err := canonicalMedia(ctx, tx, refs, &recipe.Steps[i].Media[j], false); err != nil {
				return err
			}
		}
	}
	data, err := json.Marshal(recipe)
	if err != nil {
		return err
	}
	fields := []string{recipe.Title, recipe.Description}
	fields = append(fields, recipe.Tags...)
	for _, ing := range recipe.Ingredients {
		fields = append(fields, ing.Name)
	}
	search := strings.ToLower(strings.Join(fields, "\n"))
	if create {
		_, err = tx.ExecContext(ctx, "INSERT INTO recipes(id,document,search_text,updated_at) VALUES(?,?,?,?)", recipe.ID, string(data), search, time.Now().UnixNano())
	} else {
		var res sql.Result
		res, err = tx.ExecContext(ctx, "UPDATE recipes SET document=?,search_text=?,updated_at=? WHERE id=?", string(data), search, time.Now().UnixNano(), recipe.ID)
		if err == nil {
			if n, e := res.RowsAffected(); e != nil {
				return e
			} else if n == 0 {
				return sql.ErrNoRows
			}
		}
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM recipe_tags WHERE recipe_id=?", recipe.ID); err != nil {
		return err
	}
	for _, tag := range recipe.Tags {
		if _, err := tx.ExecContext(ctx, "INSERT INTO recipe_tags(recipe_id,tag_key,label) VALUES(?,?,?)", recipe.ID, strings.ToLower(tag), tag); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM recipe_media WHERE recipe_id=?", recipe.ID); err != nil {
		return err
	}
	for id := range refs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO recipe_media(recipe_id,media_id) VALUES(?,?)", recipe.ID, id); err != nil {
			return err
		}
	}
	return s.finishMutation(ctx, tx)
}

func (s *store) remove(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "DELETE FROM recipes WHERE id=?", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return s.finishMutation(ctx, tx)
}

func (s *store) finishMutation(ctx context.Context, tx *sql.Tx) error {
	// Replacing a recipe can detach and reattach the same file within one transaction.
	_, err := tx.ExecContext(ctx, `DELETE FROM media WHERE id IN (SELECT media_id FROM detached_media)
AND NOT EXISTS (SELECT 1 FROM recipe_media WHERE media_id=media.id);
DELETE FROM detached_media;`)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.cleanDeletedFiles()
	return nil
}

func (s *store) cleanDeletedFiles() {
	// Only remove files after commit. Records survive a crash or an open Windows file.
	rows, err := s.db.Query("SELECT name FROM pending_file_deletes")
	if err != nil {
		log.Print(err)
		return
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			log.Print(err)
			break
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		log.Print(err)
	}
	rows.Close()
	for _, name := range names {
		if err := os.Remove(filepath.Join(s.uploads, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Print(err)
			continue
		}
		if _, err := s.db.Exec("DELETE FROM pending_file_deletes WHERE name=?", name); err != nil {
			log.Print(err)
		}
	}
}
