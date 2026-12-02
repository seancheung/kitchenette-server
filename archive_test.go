package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func inspectExport(t *testing.T, data []byte) (archiveManifest, map[string][]byte) {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte)
	for _, entry := range reader.File {
		f, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		if _, present := files[entry.Name]; present {
			t.Fatal("duplicate ZIP entry", entry.Name)
		}
		files[entry.Name] = content
	}
	var manifest archiveManifest
	if err := json.Unmarshal(files[archiveManifestName], &manifest); err != nil {
		t.Fatal(err)
	}
	return manifest, files
}

func TestArchiveRoundTrip(t *testing.T) {
	source, h := aiTestServer(t, t.TempDir())
	target, restored := aiTestServer(t, t.TempDir())
	const exportAll = "/api/archives/export"
	empty := request(t, h, "GET", exportAll, nil, 200)
	manifest, files := inspectExport(t, empty.Body.Bytes())
	if manifest.Version != 1 || manifest.Recipes == nil || len(files) != 1 {
		t.Fatal(manifest, len(files))
	}
	if result := sendImportZIP(t, restored, empty.Body.Bytes(), 200); result != (importResult{}) {
		t.Fatal(result)
	}
	request(t, h, "GET", "/api/recipes/missing/export", nil, 404)

	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewNRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	cover := decode[Media](t, upload(t, h, "plate.png", pngData.Bytes(), 201))
	jpg := request(t, h, "GET", cover.URL, nil, 200).Body.Bytes()
	video := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	clip := decode[Media](t, upload(t, h, "prep.mp4", video, 201))
	upload(t, h, "unattached.mp4", video, 201)
	if _, err := source.db.Exec("UPDATE ai_settings SET api_key='test-only-secret'"); err != nil {
		t.Fatal(err)
	}
	minutes := 12
	first := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{
		Title: "Crème / beans", Description: "A shared dish.", Minutes: &minutes,
		Ingredients: []Ingredient{{"beans", "1/2", "cup"}, {"salt", "to taste", ""}},
		Tags:        []string{"Lunch"}, Cover: &cover,
		Steps: []Step{{Title: "Mix", Body: "Add salt.", Media: []Media{cover, clip}}},
	}, 201))
	second := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{Title: "Soup", Cover: &cover}, 201))
	if _, err := source.db.Exec("UPDATE recipes SET created_at=1,updated_at=2 WHERE id=?", first.ID); err != nil {
		t.Fatal(err)
	}
	first = decode[Recipe](t, request(t, h, "GET", "/api/recipes/"+first.ID, nil, 200))

	single := request(t, h, "GET", "/api/recipes/"+second.ID+"/export", nil, 200)
	manifest, files = inspectExport(t, single.Body.Bytes())
	if len(manifest.Recipes) != 1 || manifest.Recipes[0].Title != second.Title || len(files) != 2 {
		t.Fatal("incorrect single recipe scope", manifest, len(files))
	}
	singleTarget, singleLibrary := aiTestServer(t, t.TempDir())
	if result := sendImportZIP(t, singleLibrary, single.Body.Bytes(), 200); result.Imported != 1 {
		t.Fatal(result)
	}
	if recipes, err := singleTarget.list(t.Context(), "", "", "", ""); err != nil || len(recipes) != 1 || recipes[0].ID == second.ID || recipes[0].Title != second.Title {
		t.Fatal(recipes, err)
	}
	named := request(t, h, "GET", "/api/recipes/"+first.ID+"/export", nil, 200)
	disposition, params, err := mime.ParseMediaType(named.Header().Get("Content-Disposition"))
	if err != nil || disposition != "attachment" || params["filename"] != "Crème - beans.zip" {
		t.Fatal(named.Header(), err)
	}

	all := request(t, h, "GET", exportAll, nil, 200)
	manifest, files = inspectExport(t, all.Body.Bytes())
	if len(manifest.Recipes) != 2 || len(files) != 3 || all.Header().Get("Content-Type") != "application/zip" {
		t.Fatal("incorrect library export", manifest, all.Header())
	}
	for _, internal := range []string{"test-only-secret", first.ID, second.ID, cover.ID, clip.ID, `"id":`, "/api/media/"} {
		if strings.Contains(string(files[archiveManifestName]), internal) {
			t.Fatal("internal identifier or configuration in manifest", internal)
		}
	}
	photoPath := manifest.Recipes[1].Cover.Path
	videoPath := manifest.Recipes[1].Steps[0].Media[1].Path
	if photoPath != "media/0001.jpg" || videoPath != "media/0002.mp4" || !bytes.Equal(files[photoPath], jpg) || !bytes.Equal(files[videoPath], video) {
		t.Fatal("portable media paths must resolve to the original attachment bytes")
	}
	if result := sendImportZIP(t, restored, all.Body.Bytes(), 200); result != (importResult{Imported: 2}) {
		t.Fatal(result)
	}
	recipes := decode[[]Recipe](t, request(t, restored, "GET", "/api/recipes", nil, 200))
	if len(recipes) != 2 || recipes[0].Title != second.Title || recipes[1].Title != first.Title {
		t.Fatal("unexpected restored recipe order", recipes)
	}
	seen := map[string]bool{first.ID: true, second.ID: true}
	photoRef := recipes[1].Cover
	if photoRef == nil || *recipes[0].Cover != *photoRef || recipes[1].Steps[0].Media[0] != *photoRef || photoRef.Name != cover.Name || photoRef.ID == cover.ID {
		t.Fatal("shared attachment was not restored", recipes)
	}
	videoRef := recipes[1].Steps[0].Media[1]
	if videoRef.Name != clip.Name || !bytes.Equal(request(t, restored, "GET", videoRef.URL, nil, 200).Body.Bytes(), video) ||
		!bytes.Equal(request(t, restored, "GET", photoRef.URL, nil, 200).Body.Bytes(), jpg) {
		t.Fatal("attachment bytes or filename changed")
	}
	first.ID = recipes[1].ID
	first.Cover = photoRef
	first.Steps[0].Media = []Media{*photoRef, videoRef}
	if !reflect.DeepEqual(first, recipes[1]) {
		t.Fatal("recipe fields changed", recipes[1])
	}
	if result := sendImportZIP(t, restored, all.Body.Bytes(), 200); result != (importResult{Imported: 2}) {
		t.Fatal(result)
	}
	copies := decode[[]Recipe](t, request(t, restored, "GET", "/api/recipes", nil, 200))
	if len(copies) != 4 {
		t.Fatal("expected four independently imported recipes", copies)
	}
	for _, recipe := range copies {
		if recipe.ID == "" || seen[recipe.ID] {
			t.Fatal("expected fresh recipe identity", recipe)
		}
		seen[recipe.ID] = true
	}
	if entries, err := os.ReadDir(target.uploads); err != nil || len(entries) != 4 {
		t.Fatal("unexpected stored files", entries, err)
	}

	if err := os.Remove(filepath.Join(source.uploads, clip.ID+".mp4")); err != nil {
		t.Fatal(err)
	}
	broken := request(t, h, "GET", exportAll, nil, 500)
	if broken.Header().Get("Content-Type") == "application/zip" {
		t.Fatal("missing referenced media produced a partial archive")
	}
}
