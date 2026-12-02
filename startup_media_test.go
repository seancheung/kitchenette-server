package main

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestStartupReclaimsOnlyUnreferencedUploads(t *testing.T) {
	dir := t.TempDir()
	s, h := aiTestServer(t, dir)
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	video := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	cover := decode[Media](t, upload(t, h, "cover.png", photo.Bytes(), 201))
	step := decode[Media](t, upload(t, h, "step.mp4", video, 201))
	unusedPhoto := decode[Media](t, upload(t, h, "unused.png", photo.Bytes(), 201))
	unusedVideo := decode[Media](t, upload(t, h, "unused.mp4", video, 201))
	request(t, h, "POST", "/api/recipes", Recipe{Title: "Soup", Cover: &cover, Steps: []Step{{Media: []Media{step}}}}, 201)
	request(t, h, "POST", "/api/recipes", Recipe{Title: "Stew", Cover: &cover}, 201)

	var orphanPaths []string
	for _, orphan := range []Media{unusedPhoto, unusedVideo} {
		request(t, h, "GET", orphan.URL, nil, 200)
		var name string
		if err := s.db.QueryRow("SELECT filename FROM media WHERE id=?", orphan.ID).Scan(&name); err != nil {
			t.Fatal(err)
		}
		orphanPaths = append(orphanPaths, filepath.Join(s.uploads, name))
	}
	for range 2 {
		if err := s.db.Close(); err != nil {
			t.Fatal(err)
		}
		s, h = aiTestServer(t, dir)
		request(t, h, "GET", cover.URL, nil, 200)
		request(t, h, "GET", step.URL, nil, 200)
		var mediaCount int
		if err := s.db.QueryRow("SELECT count(*) FROM media").Scan(&mediaCount); err != nil || mediaCount != 2 {
			t.Fatalf("expected only the two referenced media rows, got %d (%v)", mediaCount, err)
		}
		for _, path := range orphanPaths {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("expected removed upload %s, got %v", filepath.Base(path), err)
			}
		}
	}
}

func TestStartupRetriesPendingFileDeletion(t *testing.T) {
	dir := t.TempDir()
	s, _ := aiTestServer(t, dir)
	const filename = "pending.jpg"
	target := filepath.Join(s.uploads, filename)
	// A nonempty directory makes os.Remove fail on all supported platforms.
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(target, "in-use")
	if err := os.WriteFile(blocker, []byte("busy"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO media(id,kind,name,filename,content_type) VALUES('pending','image',?,?, 'image/jpeg')", filename, filename); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ = aiTestServer(t, dir)
	var name string
	if err := s.db.QueryRow("SELECT name FROM pending_file_deletes WHERE name=?", filename).Scan(&name); err != nil {
		t.Fatalf("failed deletion was not queued: %v", err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ = aiTestServer(t, dir)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("expected pending deletion to succeed, got %v", err)
	}
	var pending int
	if err := s.db.QueryRow("SELECT count(*) FROM pending_file_deletes").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("unexpected pending deletes after retry: %d (%v)", pending, err)
	}
}
