package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func makeImportZIP(t *testing.T, manifest archiveManifest, files map[string][]byte) []byte {
	t.Helper()
	var data bytes.Buffer
	writer := zip.NewWriter(&data)
	entry, err := writer.Create(archiveManifestName)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(entry).Encode(manifest); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func sendImportZIP(t *testing.T, h http.Handler, data []byte, status int) importResult {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/archives/import", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/zip")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != status {
		t.Fatalf("import status %d, expected %d: %s", resp.Code, status, resp.Body.String())
	}
	if status == 200 {
		return decode[importResult](t, resp)
	}
	return importResult{}
}

func TestArchiveImportRollback(t *testing.T) {
	s, err := openStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	h := newHandler(s, "")
	clip := archiveMedia{Name: "clip.mp4", Kind: "video", Path: "media/0001.mp4"}
	content := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	valid := archiveRecipe{Title: "New dish", Steps: []archiveStep{{Media: []archiveMedia{clip}}}}
	stored := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{Title: "Existing"}, 201))
	for _, tc := range []struct {
		name    string
		recipes []archiveRecipe
		files   map[string][]byte
	}{
		{"missing-reference", []archiveRecipe{valid, {Title: "Broken", Cover: &archiveMedia{Kind: "image", Name: "unknown.jpg", Path: "media/absent.jpg"}}}, map[string][]byte{clip.Path: content}},
		{"video-cover", []archiveRecipe{valid, {Title: "Broken", Cover: &clip}}, map[string][]byte{clip.Path: content}},
		{"conflicting-metadata", []archiveRecipe{valid, {Title: "Broken", Steps: []archiveStep{{Media: []archiveMedia{{Name: "different.mp4", Kind: clip.Kind, Path: clip.Path}}}}}}, map[string][]byte{clip.Path: content}},
		{"missing-file", []archiveRecipe{valid}, map[string][]byte{}},
		{"unexpected-path", []archiveRecipe{valid}, map[string][]byte{"../" + clip.Path: content}},
		{"wrong-media", []archiveRecipe{valid}, map[string][]byte{clip.Path: []byte("not a video")}},
		{"extra-file", []archiveRecipe{valid}, map[string][]byte{clip.Path: content, "media/extra.mp4": content}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := archiveManifest{Version: archiveVersion, Recipes: tc.recipes}
			sendImportZIP(t, h, makeImportZIP(t, m, tc.files), 400)
			recipes, err := s.list(context.Background(), "", "", "", "")
			if err != nil || len(recipes) != 1 || recipes[0].ID != stored.ID {
				t.Fatalf("import modified existing recipes: %v %v", recipes, err)
			}
			var count int
			if err := s.db.QueryRow("SELECT count(*) FROM media").Scan(&count); err != nil || count != 0 {
				t.Fatal(count, err)
			}
			if files, err := os.ReadDir(s.uploads); err != nil || len(files) != 0 {
				t.Fatalf("import left files: %v %v", files, err)
			}
		})
	}
	// A storage failure after media installation must roll back the files and all rows.
	_, err = s.db.Exec("CREATE TRIGGER fail_import BEFORE INSERT ON recipes WHEN NEW.search_text LIKE 'broken%' BEGIN SELECT RAISE(ABORT, 'simulated storage failure'); END")
	if err != nil {
		t.Fatal(err)
	}
	m := archiveManifest{Version: archiveVersion, Recipes: []archiveRecipe{{Title: "Broken"}, valid}}
	sendImportZIP(t, h, makeImportZIP(t, m, map[string][]byte{clip.Path: content}), 500)
	recipes, err := s.list(context.Background(), "", "", "", "")
	if err != nil || len(recipes) != 1 || recipes[0].ID != stored.ID {
		t.Fatal(recipes, err)
	}
	if files, err := os.ReadDir(s.uploads); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
}

func TestArchiveImportCreatesIndependentCopies(t *testing.T) {
	ctx := context.Background()
	s, err := openStore(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	h := newHandler(s, "")
	original := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	local := decode[Media](t, upload(t, h, "local.mp4", original, 201))
	preserved := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{Title: "Original", Steps: []Step{{Media: []Media{local}}}}, 201))
	imported := append(bytes.Clone(original), []byte("other bytes")...)
	clip := archiveMedia{Name: "other.mp4", Kind: "video", Path: "media/0001.mp4"}
	item := archiveRecipe{Title: "Original", Steps: []archiveStep{{Media: []archiveMedia{clip, clip}}}}
	archive := makeImportZIP(t, archiveManifest{Version: archiveVersion, Recipes: []archiveRecipe{item, item}}, map[string][]byte{clip.Path: imported})
	ids := map[string]bool{preserved.ID: true}
	mediaIDs := map[string]bool{local.ID: true}
	for round := 1; round <= 2; round++ {
		result := sendImportZIP(t, h, archive, 200)
		recipes, err := s.list(ctx, "", "", "", "")
		if result.Imported != 2 || err != nil || len(recipes) != 1+round*2 {
			t.Fatal(result, recipes, err)
		}
		var newMedia Media
		for _, r := range recipes[:2] {
			if ids[r.ID] || r.Title != preserved.Title {
				t.Fatal("not a separate recipe", r)
			}
			ids[r.ID] = true
			refs := r.Steps[0].Media
			if len(refs) != 2 || refs[0] != refs[1] || mediaIDs[refs[0].ID] || refs[0].Name != clip.Name {
				t.Fatal(refs)
			}
			if newMedia.ID != "" && newMedia != refs[0] {
				t.Fatal("not shared within import", refs)
			}
			newMedia = refs[0]
		}
		mediaIDs[newMedia.ID] = true
		for _, pair := range []struct {
			url  string
			want []byte
		}{{newMedia.URL, imported}, {local.URL, original}} {
			req := httptest.NewRequest("GET", pair.url, nil)
			resp := httptest.NewRecorder()
			h.ServeHTTP(resp, req)
			if resp.Code != 200 || !bytes.Equal(resp.Body.Bytes(), pair.want) {
				t.Fatal(pair.url, resp.Code)
			}
		}
		if files, err := os.ReadDir(s.uploads); err != nil || len(files) != 1+round {
			t.Fatal(files, err)
		}
	}
}
