package main

import (
	"archive/zip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"image"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxArchiveSize    int64 = 8 << 30
	maxManifestSize         = 64 << 20
	maxArchiveEntries       = 100_000
)

var errArchiveSize = errors.New("Archive exceeds the size or entry limit.")

type importResult struct {
	Imported int `json:"imported"`
}

type stagedMedia struct {
	info     archiveMedia
	format   mediaFormat
	localID  string
	filename string
}

func (a *api) importArchive(w http.ResponseWriter, r *http.Request) {
	typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if typ != "application/zip" {
		problem(w, http.StatusUnsupportedMediaType, "Expected a ZIP archive.")
		return
	}
	if r.ContentLength > maxArchiveSize {
		problem(w, http.StatusRequestEntityTooLarge, errArchiveSize.Error())
		return
	}
	dir, err := os.MkdirTemp(a.store.uploads, ".import-*")
	if err != nil {
		fail(w, err)
		return
	}
	defer os.RemoveAll(dir)
	source, err := os.Create(filepath.Join(dir, "input.zip"))
	if err != nil {
		fail(w, err)
		return
	}
	defer source.Close()
	size, err := io.Copy(source, http.MaxBytesReader(w, r.Body, maxArchiveSize))
	if err != nil {
		var large *http.MaxBytesError
		if errors.As(err, &large) {
			problem(w, http.StatusRequestEntityTooLarge, errArchiveSize.Error())
		} else {
			fail(w, err)
		}
		return
	}
	reader, err := zip.NewReader(source, size)
	if err != nil {
		problem(w, http.StatusBadRequest, "Invalid ZIP archive.")
		return
	}
	result, err := a.store.restoreArchive(r.Context(), reader, dir)
	if errors.Is(err, errArchiveSize) {
		problem(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	sendJSON(w, http.StatusOK, result)
}

func parseArchiveManifest(reader *zip.Reader) (archiveManifest, map[string]*zip.File, error) {
	var manifest archiveManifest
	if len(reader.File) > maxArchiveEntries {
		return manifest, nil, errArchiveSize
	}
	files := make(map[string]*zip.File, len(reader.File))
	var total uint64
	for _, f := range reader.File {
		if f.Name == "media/" && f.FileInfo().IsDir() && f.UncompressedSize64 == 0 {
			continue
		}
		if !f.Mode().IsRegular() || files[f.Name] != nil || strings.Contains(f.Name, "\\") ||
			path.Clean(f.Name) != f.Name || (f.Name != archiveManifestName && path.Dir(f.Name) != "media") {
			return manifest, nil, inputError("Invalid or duplicate archive path.")
		}
		if f.UncompressedSize64 > uint64(maxArchiveSize)-total {
			return manifest, nil, errArchiveSize
		}
		total += f.UncompressedSize64
		files[f.Name] = f
	}
	doc := files[archiveManifestName]
	if doc == nil {
		return manifest, nil, inputError("The archive is missing recipes.json.")
	}
	if doc.UncompressedSize64 > maxManifestSize {
		return manifest, nil, errArchiveSize
	}
	rc, err := doc.Open()
	if err != nil {
		return manifest, nil, inputError("Could not open recipes.json.")
	}
	defer rc.Close()
	decoder := json.NewDecoder(io.LimitReader(rc, maxManifestSize+1))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return manifest, nil, inputError("Invalid recipes.json.")
	}
	if manifest.Version != archiveVersion || manifest.Recipes == nil {
		return manifest, nil, inputError("Unsupported recipe archive format.")
	}
	delete(files, archiveManifestName)
	return manifest, files, nil
}

type archiveReadContext struct {
	ctx context.Context
	io.Reader
}

func (r archiveReadContext) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func stageArchiveMedia(ctx context.Context, dir string, info archiveMedia, entry *zip.File) (stagedMedia, error) {
	var item stagedMedia
	if entry.UncompressedSize64 > maxFileSize {
		return item, errArchiveSize
	}
	src, err := entry.Open()
	if err != nil {
		return item, inputError("Could not open an archived attachment.")
	}
	defer src.Close()
	f, err := os.CreateTemp(dir, "media-*")
	if err != nil {
		return item, err
	}
	defer f.Close()
	size, err := io.Copy(f, io.LimitReader(archiveReadContext{ctx, src}, maxFileSize+1))
	if err != nil {
		var fileErr *os.PathError
		if errors.As(err, &fileErr) || ctx.Err() != nil {
			return item, err
		}
		return item, inputError("Could not read an archived attachment.")
	}
	if uint64(size) != entry.UncompressedSize64 {
		return item, inputError("Incorrect archived attachment size.")
	}
	head := make([]byte, 512)
	n, err := f.ReadAt(head, 0)
	if err != nil && err != io.EOF {
		return item, err
	}
	format, ok := identifyMedia(head[:n])
	if !ok || info.Kind != format.kind || !strings.EqualFold(path.Ext(info.Path), format.ext) {
		return item, inputError("Invalid archived attachment type or path.")
	}
	if format.kind == "image" {
		config, _, err := image.DecodeConfig(io.NewSectionReader(f, 0, size))
		if err != nil || config.Width <= 0 || config.Height <= 0 || int64(config.Width) > maxImagePixels/int64(config.Height) {
			return item, inputError("Invalid or oversized archived image.")
		}
	}
	if err := f.Close(); err != nil {
		return item, err
	}
	return stagedMedia{info: info, format: format, localID: newID(), filename: f.Name()}, nil
}

func (s *store) restoreArchive(ctx context.Context, archive *zip.Reader, dir string) (importResult, error) {
	var result importResult
	manifest, files, err := parseArchiveManifest(archive)
	if err != nil {
		return result, err
	}
	media := make(map[string]stagedMedia, len(files))
	resolve := func(ref archiveMedia) (Media, error) {
		item, seen := media[ref.Path]
		if seen && item.info != ref {
			return Media{}, inputError("Conflicting metadata for the same archived attachment.")
		}
		if !seen {
			entry := files[ref.Path]
			if entry == nil || ref.Name == "" || strings.ContainsAny(ref.Name, "/\\") {
				return Media{}, inputError("Invalid attachment in the manifest.")
			}
			var err error
			item, err = stageArchiveMedia(ctx, dir, ref, entry)
			if err != nil {
				return Media{}, err
			}
			media[ref.Path] = item
		}
		return Media{ID: item.localID}, nil
	}
	recipes := make([]Recipe, 0, len(manifest.Recipes))
	for _, source := range manifest.Recipes {
		recipe := Recipe{ID: newID(), Title: source.Title, Description: source.Description,
			Minutes: source.Minutes, Tags: source.Tags, Ingredients: source.Ingredients}
		if !source.CreatedAt.IsZero() || !source.UpdatedAt.IsZero() {
			// SQLite stores signed nanoseconds. Reject dates outside their exact range.
			if !time.Unix(0, source.CreatedAt.UnixNano()).Equal(source.CreatedAt) ||
				!time.Unix(0, source.UpdatedAt.UnixNano()).Equal(source.UpdatedAt) || source.CreatedAt.After(source.UpdatedAt) {
				return result, inputError("Invalid archived recipe timestamps.")
			}
			recipe.CreatedAt = source.CreatedAt
			recipe.UpdatedAt = source.UpdatedAt
		}
		if source.Cover != nil {
			if source.Cover.Kind != "image" {
				return result, inputError("An archived cover must be an image.")
			}
			cover, err := resolve(*source.Cover)
			if err != nil {
				return result, err
			}
			recipe.Cover = &cover
		}
		for _, archived := range source.Steps {
			step := Step{Title: archived.Title, Body: archived.Body}
			for _, info := range archived.Media {
				ref, err := resolve(info)
				if err != nil {
					return result, err
				}
				step.Media = append(step.Media, ref)
			}
			recipe.Steps = append(recipe.Steps, step)
		}
		if err := recipe.normalize(); err != nil {
			return result, err
		}
		recipes = append(recipes, recipe)
	}
	if len(media) != len(files) {
		return result, inputError("Archive contains unreferenced attachments.")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	var installed []string
	committed := false
	defer func() {
		if !committed {
			for _, name := range installed {
				os.Remove(name)
			}
		}
	}()
	for _, item := range media {
		final, err := installArchiveMedia(ctx, tx, s.uploads, item)
		if err != nil {
			return result, err
		}
		installed = append(installed, final)
	}
	// Older archives without timestamps keep their manifest order.
	newest := time.Now().UnixNano()
	for i := range recipes {
		created, updated := newest-int64(i), newest-int64(i)
		if !recipes[i].CreatedAt.IsZero() {
			created, updated = recipes[i].CreatedAt.UnixNano(), recipes[i].UpdatedAt.UnixNano()
		}
		if err := writeRecipe(ctx, tx, &recipes[i], true, created, updated); err != nil {
			return result, err
		}
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	committed = true
	return importResult{Imported: len(recipes)}, nil
}

func installArchiveMedia(ctx context.Context, tx *sql.Tx, uploads string, item stagedMedia) (string, error) {
	name := item.localID + item.format.ext
	_, err := tx.ExecContext(ctx, "INSERT INTO media(id,kind,name,filename,content_type) VALUES(?,?,?,?,?)",
		item.localID, item.format.kind, item.info.Name, name, item.format.mime)
	if err != nil {
		return "", err
	}
	final := filepath.Join(uploads, name)
	if err := os.Rename(item.filename, final); err != nil {
		return "", err
	}
	return final, nil
}
