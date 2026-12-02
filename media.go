package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/disintegration/imaging"
	_ "golang.org/x/image/webp"
)

const maxFileSize = 256 << 20
const maxImagePixels = 40_000_000
const maxImageEdge = 2560

type mediaFormat struct {
	ext, mime, kind string
}

func identifyMedia(head []byte) (mediaFormat, bool) {
	mime := http.DetectContentType(head)
	switch mime {
	case "image/jpeg":
		return mediaFormat{".jpg", mime, "image"}, true
	case "image/png":
		return mediaFormat{".png", mime, "image"}, true
	case "image/gif":
		return mediaFormat{".gif", mime, "image"}, true
	case "image/webp":
		return mediaFormat{".webp", mime, "image"}, true
	}
	if len(head) >= 12 && string(head[4:8]) == "ftyp" {
		brand := string(head[8:12])
		if brand == "qt  " {
			return mediaFormat{".mov", "video/quicktime", "video"}, true
		}
		if mime == "video/mp4" || strings.HasPrefix(brand, "iso") || brand == "avc1" || brand == "M4V " {
			return mediaFormat{".mp4", "video/mp4", "video"}, true
		}
	}
	if bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}) && bytes.Contains(head, []byte("webm")) {
		return mediaFormat{".webm", "video/webm", "video"}, true
	}
	return mediaFormat{}, false
}

func filePart(reader *multipart.Reader) (*multipart.Part, error) {
	for {
		part, err := reader.NextPart()
		if err != nil {
			return nil, err
		}
		if part.FormName() == "file" && part.FileName() != "" {
			return part, nil
		}
		if err := part.Close(); err != nil {
			return nil, err
		}
	}
}

func compressPhoto(src *os.File, dir string, format mediaFormat) (string, mediaFormat, error) {
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return "", format, err
	}
	config, _, err := image.DecodeConfig(src)
	if err != nil || config.Width <= 0 || config.Height <= 0 || int64(config.Width) > maxImagePixels/int64(config.Height) {
		return "", format, inputError("Invalid image or image exceeds 40 megapixels.")
	}
	if format.ext != ".png" && format.ext != ".jpg" {
		return src.Name(), format, nil
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return "", format, err
	}
	img, err := imaging.Decode(src, imaging.AutoOrientation(true))
	if err != nil {
		return "", format, inputError("Could not decode this image.")
	}
	if img.Bounds().Dx() > maxImageEdge || img.Bounds().Dy() > maxImageEdge {
		img = imaging.Fit(img, maxImageEdge, maxImageEdge, imaging.Linear)
	}
	if format.ext == ".png" {
		flat := image.NewRGBA(img.Bounds())
		draw.Draw(flat, flat.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
		draw.Draw(flat, flat.Bounds(), img, img.Bounds().Min, draw.Over)
		img = flat
	}
	out, err := os.CreateTemp(dir, ".converted-*")
	if err != nil {
		return "", format, err
	}
	err = jpeg.Encode(out, img, &jpeg.Options{Quality: 82})
	closeErr := out.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(out.Name())
		return "", format, err
	}
	// Keep a compact JPEG at its original quality if recompression would make it larger.
	if format.ext == ".jpg" && config.Width <= maxImageEdge && config.Height <= maxImageEdge {
		before, e1 := src.Stat()
		after, e2 := os.Stat(out.Name())
		if e1 == nil && e2 == nil && before.Size() <= after.Size() {
			os.Remove(out.Name())
			return src.Name(), format, nil
		}
	}
	return out.Name(), mediaFormat{".jpg", "image/jpeg", "image"}, nil
}

func (a *api) upload(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFileSize+(1<<20))
	reader, err := r.MultipartReader()
	if err != nil {
		problem(w, http.StatusBadRequest, "Expected a multipart file upload.")
		return
	}
	part, err := filePart(reader)
	if err != nil {
		problem(w, http.StatusBadRequest, "Missing file field.")
		return
	}
	defer part.Close()
	src, err := os.CreateTemp(a.store.uploads, ".upload-*")
	if err != nil {
		fail(w, err)
		return
	}
	defer os.Remove(src.Name())
	defer src.Close()
	count, err := io.Copy(src, io.LimitReader(part, maxFileSize+1))
	var tooLarge *http.MaxBytesError
	if count > maxFileSize || errors.As(err, &tooLarge) {
		problem(w, http.StatusRequestEntityTooLarge, "File exceeds 256 MiB.")
		return
	}
	if err != nil {
		problem(w, http.StatusBadRequest, "File upload was interrupted.")
		return
	}
	head := make([]byte, 512)
	n, err := src.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		fail(w, err)
		return
	}
	format, ok := identifyMedia(head[:n])
	if !ok {
		problem(w, http.StatusUnsupportedMediaType, "Unsupported media type.")
		return
	}
	ready := src.Name()
	if format.kind == "image" {
		select {
		case a.imageSlots <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		ready, format, err = compressPhoto(src, a.store.uploads, format)
		<-a.imageSlots
		if err != nil {
			fail(w, err)
			return
		}
		if ready != src.Name() {
			defer os.Remove(ready)
		}
	}
	if err = src.Close(); err != nil {
		fail(w, err)
		return
	}
	name := filepath.Base(strings.ReplaceAll(part.FileName(), "\\", "/"))
	if format.ext == ".jpg" {
		name = strings.TrimSuffix(name, filepath.Ext(name)) + ".jpg"
	}
	id := newID()
	filename := id + format.ext
	finalPath := filepath.Join(a.store.uploads, filename)
	if err := os.Rename(ready, finalPath); err != nil {
		fail(w, err)
		return
	}
	_, err = a.store.db.ExecContext(r.Context(), "INSERT INTO media(id,kind,name,filename,content_type) VALUES(?,?,?,?,?)", id, format.kind, name, filename, format.mime)
	if err != nil {
		os.Remove(finalPath)
		fail(w, err)
		return
	}
	m := Media{ID: id, URL: "/api/media/" + id, Kind: format.kind, Name: name}
	w.Header().Set("Location", m.URL)
	sendJSON(w, http.StatusCreated, m)
}

func (a *api) serveMedia(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var name, mime string
	err := a.store.db.QueryRowContext(r.Context(), "SELECT filename,content_type FROM media WHERE id=?", id).Scan(&name, &mime)
	if err != nil {
		fail(w, err)
		return
	}
	f, err := os.Open(filepath.Join(a.store.uploads, name))
	if errors.Is(err, os.ErrNotExist) {
		log.Printf("Media file missing: %s", id)
		problem(w, http.StatusNotFound, "Media file not found.")
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", mime)
	w.Header().Set("ETag", `"`+id+`"`)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func (a *api) discardMedia(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tx, err := a.store.db.BeginTx(ctx, nil)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback()
	id := r.PathValue("id")
	var linked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM recipes WHERE cover_media_id=?1)
		OR EXISTS (SELECT 1 FROM step_media WHERE media_id=?1)`, id).Scan(&linked); err != nil {
		fail(w, err)
		return
	}
	if linked {
		problem(w, http.StatusConflict, "This file is attached to a saved recipe.")
		return
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM media WHERE id=?", id); err != nil {
		fail(w, err)
		return
	}
	if err := a.store.finishMutation(ctx, tx); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
