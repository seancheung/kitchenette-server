package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	CreatedAt   time.Time    `json:"createdAt,omitzero"`
	UpdatedAt   time.Time    `json:"updatedAt,omitzero"`
	Title       string       `json:"title"`
	Description string       `json:"description"`
	Tags        []string     `json:"tags,omitzero"`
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
	err = initializeSchema(ctx, db)
	if err != nil {
		db.Close()
		return nil, err
	}
	s := &store{db: db, uploads: uploads}
	// This statement also queues the filenames atomically through queue_file_delete.
	if _, err := db.ExecContext(ctx, "DELETE FROM media WHERE "+unreferencedMediaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("clean unreferenced uploads on startup: %w", err)
	}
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

const recipeTagsSQL = `(
	SELECT json_group_array(t.label ORDER BY rt.position)
	FROM recipe_tags rt JOIN tags t ON t.id=rt.tag_id WHERE rt.recipe_id=r.id
)`

const selectRecipesSQL = `SELECT r.id, r.title, r.description, r.minutes, r.created_at, r.updated_at, ` +
	recipeCoverSQL + ", " + recipeTagsSQL + ", " + recipeIngredientsSQL + ", " + recipeStepsSQL + " FROM recipes r"

func scanRecipe(row interface{ Scan(...any) error }) (Recipe, error) {
	var recipe Recipe
	var cover, tags, ingredients, steps []byte
	var createdAt, updatedAt int64
	if err := row.Scan(&recipe.ID, &recipe.Title, &recipe.Description, &recipe.Minutes, &createdAt, &updatedAt,
		&cover, &tags, &ingredients, &steps); err != nil {
		return recipe, err
	}
	if cover != nil {
		if err := json.Unmarshal(cover, &recipe.Cover); err != nil {
			return recipe, err
		}
	}
	recipe.CreatedAt = time.Unix(0, createdAt).UTC()
	recipe.UpdatedAt = time.Unix(0, updatedAt).UTC()
	if err := json.Unmarshal(tags, &recipe.Tags); err != nil {
		return recipe, err
	}
	if err := json.Unmarshal(ingredients, &recipe.Ingredients); err != nil {
		return recipe, err
	}
	err := json.Unmarshal(steps, &recipe.Steps)
	return recipe, err
}

type recipeListQuery struct {
	search, tag       string
	column, direction string
}

func newRecipeListQuery(query, tag, sort, order string) (recipeListQuery, error) {
	q := recipeListQuery{search: strings.ToLower(strings.TrimSpace(query)), tag: strings.ToLower(strings.TrimSpace(tag))}
	switch sort {
	case "", "updatedAt":
		q.column = "r.updated_at"
	case "createdAt":
		q.column = "r.created_at"
	case "name":
		q.column = "r.name_key"
	case "minutes":
		q.column = "r.minutes"
	case "ingredientCount":
		q.column = "r.ingredient_count"
	default:
		return q, inputError("Unknown recipe sort field.")
	}
	switch order {
	case "", "desc":
		q.direction = " DESC"
	case "asc":
		q.direction = " ASC"
	default:
		return q, inputError("Unknown recipe sort direction.")
	}
	return q, nil
}

func (q recipeListQuery) filters() (string, []any) {
	where := " WHERE 1"
	var args []any
	if q.search != "" {
		where += ` AND (instr(r.search_text, ?) > 0 OR EXISTS (
			SELECT 1 FROM recipe_tags rt JOIN tags t ON t.id=rt.tag_id
			WHERE rt.recipe_id=r.id AND instr(t.tag_key, ?) > 0))`
		args = append(args, q.search, q.search)
	}
	if q.tag != "" {
		where += ` AND r.id IN (
			SELECT rt.recipe_id FROM tags t JOIN recipe_tags rt ON rt.tag_id=t.id WHERE t.tag_key=?)`
		args = append(args, q.tag)
	}
	return where, args
}

func (q recipeListQuery) orderBy(key, id string) string {
	return " ORDER BY " + key + q.direction + " NULLS LAST, " + id + q.direction
}

func (s *store) list(ctx context.Context, query, tag, sort, order string) ([]Recipe, error) {
	q, err := newRecipeListQuery(query, tag, sort, order)
	if err != nil {
		return nil, err
	}
	where, args := q.filters()
	rows, err := s.db.QueryContext(ctx, selectRecipesSQL+where+q.orderBy(q.column, "r.id"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Recipe{}
	for rows.Next() {
		r, err := scanRecipe(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	return items, rows.Err()
}

func (s *store) recipe(ctx context.Context, id string) (Recipe, error) {
	return scanRecipe(s.db.QueryRowContext(ctx, selectRecipesSQL+" WHERE r.id=?", id))
}

func (s *store) tags(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT label FROM tags ORDER BY tag_key")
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

type tagCount struct {
	Label string `json:"label"`
	Count int    `json:"count"`
}

func (s *store) tagCounts(ctx context.Context) ([]tagCount, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.label,
		(SELECT count(*) FROM recipe_tags rt WHERE rt.tag_id=t.id)
		FROM tags t ORDER BY t.tag_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []tagCount{}
	for rows.Next() {
		var item tagCount
		if err := rows.Scan(&item.Label, &item.Count); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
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
	now := time.Now().UnixNano()
	if err := writeRecipe(ctx, tx, recipe, create, now, now); err != nil {
		return err
	}
	return s.finishMutation(ctx, tx)
}

func writeRecipe(ctx context.Context, tx *sql.Tx, recipe *Recipe, create bool, createdAt, updatedAt int64) error {
	refs := map[string]Media{}
	var coverID *string
	if recipe.Cover != nil {
		if err := canonicalMedia(ctx, tx, refs, recipe.Cover, true); err != nil {
			return err
		}
		coverID = &recipe.Cover.ID
	}
	for i := range recipe.Steps {
		for j := range recipe.Steps[i].Media {
			if err := canonicalMedia(ctx, tx, refs, &recipe.Steps[i].Media[j], false); err != nil {
				return err
			}
		}
	}
	fields := []string{recipe.Title, recipe.Description}
	for _, ing := range recipe.Ingredients {
		fields = append(fields, ing.Name)
	}
	search := strings.ToLower(strings.Join(fields, "\n"))
	nameKey := strings.ToLower(recipe.Title)
	var err error
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO recipes(id, title, description, minutes, cover_media_id, search_text, name_key, created_at, updated_at)
VALUES(?,?,?,?,?,?,?,?,?)`, recipe.ID, recipe.Title, recipe.Description, recipe.Minutes, coverID, search, nameKey, createdAt, updatedAt)
	} else {
		err = tx.QueryRowContext(ctx, `UPDATE recipes SET title=?, description=?, minutes=?, cover_media_id=?, search_text=?, name_key=?,
updated_at=max(updated_at, ?) WHERE id=? RETURNING created_at, updated_at`, recipe.Title, recipe.Description, recipe.Minutes,
			coverID, search, nameKey, updatedAt, recipe.ID).Scan(&createdAt, &updatedAt)
	}
	if err != nil {
		return err
	}
	recipe.CreatedAt = time.Unix(0, createdAt).UTC()
	recipe.UpdatedAt = time.Unix(0, updatedAt).UTC()
	if err := writeRecipeTags(ctx, tx, recipe); err != nil {
		return err
	}
	if err := writeRecipeIngredients(ctx, tx, recipe); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE recipes SET ingredient_count=(
		SELECT count(DISTINCT ingredient_id) FROM recipe_ingredients WHERE recipe_id=?1
	) WHERE id=?1`, recipe.ID); err != nil {
		return err
	}
	return writeRecipeSteps(ctx, tx, recipe)
}

func writeRecipeTags(ctx context.Context, tx *sql.Tx, recipe *Recipe) error {
	tagIDs := make([]int64, len(recipe.Tags))
	for position, label := range recipe.Tags {
		key := strings.ToLower(label)
		var id int64
		err := tx.QueryRowContext(ctx, "SELECT id,label FROM tags WHERE tag_key=?", key).Scan(&id, &recipe.Tags[position])
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, "INSERT INTO tags(tag_key,label) VALUES(?,?) RETURNING id", key, label).Scan(&id)
		}
		if err != nil {
			return err
		}
		tagIDs[position] = id
		_, err = tx.ExecContext(ctx, `INSERT INTO recipe_tags(recipe_id,tag_id,position) VALUES(?,?,?)
ON CONFLICT(recipe_id,tag_id) DO UPDATE SET position=excluded.position`, recipe.ID, id, position)
		if err != nil {
			return err
		}
	}
	// Only unlink removed tags so retained tags keep their identity when reordered.
	keep, err := json.Marshal(tagIDs)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM recipe_tags WHERE recipe_id=?
AND tag_id NOT IN (SELECT value FROM json_each(?))`, recipe.ID, string(keep))
	return err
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
	_, err := tx.ExecContext(ctx, deleteDetachedMediaSQL)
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
		if name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name {
			log.Printf("Invalid upload filename in deletion queue: %q", name)
			continue
		}
		if err := os.Remove(filepath.Join(s.uploads, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Print(err)
			continue
		}
		if _, err := s.db.Exec("DELETE FROM pending_file_deletes WHERE name=?", name); err != nil {
			log.Print(err)
		}
	}
}
