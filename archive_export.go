package main

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const archiveVersion = 1
const archiveManifestName = "recipes.json"

type archiveMedia struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	Path string `json:"path"`
}

type archiveStep struct {
	Title string         `json:"title"`
	Body  string         `json:"body"`
	Media []archiveMedia `json:"media"`
}

type archiveRecipe struct {
	Title       string        `json:"title"`
	CreatedAt   time.Time     `json:"createdAt,omitzero"`
	UpdatedAt   time.Time     `json:"updatedAt,omitzero"`
	Description string        `json:"description"`
	Tags        []string      `json:"tags"`
	Minutes     *int          `json:"minutes"`
	Ingredients []Ingredient  `json:"ingredients"`
	Cover       *archiveMedia `json:"cover"`
	Steps       []archiveStep `json:"steps"`
}

type archiveManifest struct {
	Version int             `json:"version"`
	Recipes []archiveRecipe `json:"recipes"`
}

var errExportSize = errors.New("Library exceeds the size supported by a single archive.")

type exportMedia struct {
	path     string
	filename string
}

func buildArchiveManifest(ctx context.Context, tx *sql.Tx, recipeID string) (archiveManifest, []exportMedia, error) {
	manifest := archiveManifest{Version: archiveVersion, Recipes: []archiveRecipe{}}
	var files []exportMedia
	paths := make(map[string]string)
	reference := func(m Media) (archiveMedia, error) {
		name, found := paths[m.ID]
		if !found {
			if len(files)+2 > maxArchiveEntries {
				return archiveMedia{}, errExportSize
			}
			var filename string
			if err := tx.QueryRowContext(ctx, "SELECT filename FROM media WHERE id=?", m.ID).Scan(&filename); err != nil {
				return archiveMedia{}, err
			}
			if !filepath.IsLocal(filename) || filepath.Base(filename) != filename {
				return archiveMedia{}, fmt.Errorf("invalid stored filename for media %s", m.ID)
			}
			name = fmt.Sprintf("media/%04d%s", len(files)+1, filepath.Ext(filename))
			paths[m.ID] = name
			files = append(files, exportMedia{path: name, filename: filename})
		}
		return archiveMedia{Name: m.Name, Kind: m.Kind, Path: name}, nil
	}

	query := selectRecipesSQL + " ORDER BY r.updated_at DESC, r.id DESC"
	var args []any
	if recipeID != "" {
		query = selectRecipesSQL + " WHERE r.id=?"
		args = []any{recipeID}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return manifest, nil, err
	}
	defer rows.Close()
	var recipeBytes int64
	for rows.Next() {
		recipe, err := scanRecipe(rows)
		if err != nil {
			return manifest, nil, err
		}
		portable := archiveRecipe{
			Title: recipe.Title, Description: recipe.Description, Tags: recipe.Tags,
			CreatedAt: recipe.CreatedAt, UpdatedAt: recipe.UpdatedAt,
			Minutes: recipe.Minutes, Ingredients: recipe.Ingredients, Steps: make([]archiveStep, 0, len(recipe.Steps)),
		}
		if recipe.Cover != nil {
			cover, err := reference(*recipe.Cover)
			if err != nil {
				return manifest, nil, err
			}
			portable.Cover = &cover
		}
		for _, step := range recipe.Steps {
			out := archiveStep{Title: step.Title, Body: step.Body, Media: make([]archiveMedia, 0, len(step.Media))}
			for _, media := range step.Media {
				ref, err := reference(media)
				if err != nil {
					return manifest, nil, err
				}
				out.Media = append(out.Media, ref)
			}
			portable.Steps = append(portable.Steps, out)
		}
		encoded, err := json.Marshal(portable)
		if err != nil {
			return manifest, nil, err
		}
		recipeBytes += int64(len(encoded))
		if recipeBytes > maxManifestSize {
			return manifest, nil, errExportSize
		}
		manifest.Recipes = append(manifest.Recipes, portable)
	}
	if err := rows.Err(); err != nil {
		return manifest, nil, err
	}
	if recipeID != "" && len(manifest.Recipes) == 0 {
		return manifest, nil, sql.ErrNoRows
	}
	return manifest, files, nil
}

// Check cancellation and bound the actual ZIP size, including its central directory.
type exportWriter struct {
	ctx       context.Context
	out       io.Writer
	remaining int64
}

func (w *exportWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if int64(len(p)) > w.remaining {
		return 0, errExportSize
	}
	n, err := w.out.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func (s *store) writeArchive(ctx context.Context, dst io.Writer, recipeID string) (string, error) {
	// Files remain referenced until the archive has been built. Downloads can
	// then proceed independently of subsequent edits or deletion.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	manifest, files, err := buildArchiveManifest(ctx, tx, recipeID)
	if err != nil {
		return "", err
	}
	document, err := json.Marshal(manifest)
	if err != nil {
		return "", err
	}
	if len(document) > maxManifestSize {
		return "", errExportSize
	}
	zw := zip.NewWriter(&exportWriter{ctx: ctx, out: dst, remaining: maxArchiveSize})
	entry, err := zw.Create(archiveManifestName)
	if err != nil {
		return "", err
	}
	if _, err := entry.Write(document); err != nil {
		return "", err
	}
	remaining := int64(maxArchiveSize) - int64(len(document))
	for _, media := range files {
		entry, err := zw.CreateHeader(&zip.FileHeader{Name: media.path, Method: zip.Store})
		if err != nil {
			return "", err
		}
		file, err := os.Open(filepath.Join(s.uploads, media.filename))
		if err != nil {
			return "", err
		}
		n, err := io.Copy(entry, io.LimitReader(file, min(remaining, int64(maxFileSize))+1))
		file.Close()
		if err != nil {
			return "", err
		}
		if n > remaining || n > maxFileSize {
			return "", errExportSize
		}
		remaining -= n
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	name := "kitchenette-recipes.zip"
	if recipeID != "" {
		name = recipeArchiveName(manifest.Recipes[0].Title)
	}
	return name, tx.Commit()
}

func recipeArchiveName(title string) string {
	title = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, title)
	name := []rune(strings.Trim(title, ". "))
	if len(name) == 0 {
		return "recipe.zip"
	}
	return string(name[:min(len(name), 60)]) + ".zip"
}

func (a *api) exportArchive(w http.ResponseWriter, r *http.Request) {
	file, err := os.CreateTemp(a.store.uploads, ".export-*.zip")
	if err != nil {
		fail(w, err)
		return
	}
	defer os.Remove(file.Name())
	defer file.Close()
	name, err := a.store.writeArchive(r.Context(), file, r.PathValue("id"))
	if errors.Is(err, errExportSize) {
		problem(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, time.Time{}, file)
}
