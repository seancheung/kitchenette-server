package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func request(t *testing.T, h http.Handler, method, path string, body any, status int) *httptest.ResponseRecorder {
	t.Helper()
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		payload = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, payload)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("%s %s: status %d, expected %d: %s", method, path, rec.Code, status, rec.Body.String())
	}
	return rec
}

func decode[T any](t *testing.T, resp *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.NewDecoder(resp.Body).Decode(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func upload(t *testing.T, h http.Handler, name string, data []byte, status int) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/media", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != status {
		t.Fatalf("upload %s: %d expected %d: %s", name, rec.Code, status, rec.Body.String())
	}
	return rec
}

func TestRecipeLifecycle(t *testing.T) {
	dir := t.TempDir()
	open := func() *store {
		db, err := openStore(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	h := newHandler(db, "")
	request(t, h, "GET", "/api/health", nil, 200)
	if got := decode[[]Recipe](t, request(t, h, "GET", "/api/recipes", nil, 200)); got == nil || len(got) != 0 {
		t.Fatal(got)
	}
	item := Recipe{Title: " Herb noodles ", Description: "A weekday meal.", Tags: []string{" Quick ", "quick", "Pasta"}, Ingredients: []Ingredient{{"noodles", "200", "g"}, {"salt", "to taste", ""}}, Steps: []Step{{Title: "Boil", Body: "Cook the noodles."}}}
	created := decode[Recipe](t, request(t, h, "POST", "/api/recipes", item, 201))
	p := "/api/recipes/" + created.ID
	if created.ID == "" || created.Title != "Herb noodles" || created.Minutes != nil || created.Steps[0].Media == nil || len(created.Tags) != 2 {
		t.Fatal(created)
	}
	for _, filter := range []string{"?q=PASTA", "?q=salt", "?tag=QUICK&q=noodles", "?q=weekday"} {
		got := decode[[]Recipe](t, request(t, h, "GET", "/api/recipes"+filter, nil, 200))
		if len(got) != 1 {
			t.Fatal(filter, got)
		}
	}
	if got := decode[[]Recipe](t, request(t, h, "GET", "/api/recipes?tag=none", nil, 200)); len(got) != 0 {
		t.Fatal(got)
	}
	if got := decode[[]string](t, request(t, h, "GET", "/api/tags", nil, 200)); !reflect.DeepEqual(got, []string{"Pasta", "Quick"}) {
		t.Fatal(got)
	}
	if err := db.db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.db.Close()
	h = newHandler(db, "")
	if got := decode[Recipe](t, request(t, h, "GET", p, nil, 200)); !reflect.DeepEqual(got, created) {
		t.Fatal(got)
	}
	broken := created
	broken.Cover = &Media{ID: "missing"}
	request(t, h, "PUT", p, broken, 400)
	if got := decode[Recipe](t, request(t, h, "GET", p, nil, 200)); !reflect.DeepEqual(got, created) {
		t.Fatal(got)
	}
	created.Tags = []string{"Dinner"}
	minutes := 25
	created.Minutes = &minutes
	updated := decode[Recipe](t, request(t, h, "PUT", p, created, 200))
	if updated.ID != created.ID || *updated.Minutes != 25 || updated.Ingredients[1].Amount != "to taste" {
		t.Fatal(updated)
	}
	request(t, h, "PUT", "/api/recipes/missing", created, 404)
	request(t, h, "POST", "/api/recipes", Recipe{}, 400)
	request(t, h, "DELETE", p, nil, 204)
	request(t, h, "GET", p, nil, 404)
	request(t, h, "DELETE", p, nil, 404)
	if got := decode[[]string](t, request(t, h, "GET", "/api/tags", nil, 200)); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestCompressedMediaAndVideoRange(t *testing.T) {
	db, err := openStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	h := newHandler(db, "")
	var raw bytes.Buffer
	if err := png.Encode(&raw, image.NewNRGBA(image.Rect(0, 0, 3000, 4))); err != nil {
		t.Fatal(err)
	}
	photo := decode[Media](t, upload(t, h, "plate.png", raw.Bytes(), 201))
	if photo.Name != "plate.jpg" || photo.Kind != "image" || photo.URL != "/api/media/"+photo.ID {
		t.Fatal(photo)
	}
	resp := request(t, h, "GET", photo.URL, nil, 200)
	if resp.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatal(resp.Header())
	}
	img, err := jpeg.Decode(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	r, g, b, _ := img.At(0, 0).RGBA()
	if img.Bounds().Dx() != maxImageEdge || r < 64000 || g < 64000 || b < 64000 {
		t.Fatal(img.Bounds(), r, g, b)
	}
	files, err := os.ReadDir(db.uploads)
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	videoBytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	video := decode[Media](t, upload(t, h, "simmer.mp4", videoBytes, 201))
	req := httptest.NewRequest("GET", video.URL, nil)
	req.Header.Set("Range", "bytes=0-7")
	rng := httptest.NewRecorder()
	h.ServeHTTP(rng, req)
	if video.Kind != "video" || rng.Code != 206 || rng.Header().Get("Content-Type") != "video/mp4" || !bytes.Equal(rng.Body.Bytes(), videoBytes[:8]) {
		t.Fatalf("range %s %s", video.Kind, rng.Result().Status)
	}
	recipe := Recipe{Title: "Noodles", Cover: &photo, Steps: []Step{{Body: "Simmer.", Media: []Media{video}}}}
	got := decode[Recipe](t, request(t, h, "POST", "/api/recipes", recipe, 201))
	if !reflect.DeepEqual(*got.Cover, photo) || !reflect.DeepEqual(got.Steps[0].Media[0], video) {
		t.Fatal(got)
	}
	second := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{Title: "Another recipe", Cover: &photo}, 201))
	request(t, h, "DELETE", photo.URL, nil, 409)
	request(t, h, "DELETE", "/api/recipes/"+got.ID, nil, 204)
	request(t, h, "GET", photo.URL, nil, 200)
	request(t, h, "GET", video.URL, nil, 404)
	second.Cover = nil
	request(t, h, "PUT", "/api/recipes/"+second.ID, second, 200)
	request(t, h, "GET", photo.URL, nil, 404)
	staged := decode[Media](t, upload(t, h, "pending.png", raw.Bytes(), 201))
	request(t, h, "DELETE", staged.URL, nil, 204)
	request(t, h, "DELETE", staged.URL, nil, 204)
	if left, err := os.ReadDir(db.uploads); err != nil || len(left) != 0 {
		t.Fatal(left, err)
	}
	recipe.Cover = &video
	request(t, h, "POST", "/api/recipes", recipe, 400)
	upload(t, h, "invalid.png", []byte("not an image"), 415)
	upload(t, h, "broken.png", raw.Bytes()[:16], 400)
}

func TestSPADeepLinks(t *testing.T) {
	db, err := openStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	web := t.TempDir()
	if err := os.WriteFile(filepath.Join(web, "index.html"), []byte("<html>Kitchenette</html>"), 0600); err != nil {
		t.Fatal(err)
	}
	h := newHandler(db, web)
	for _, url := range []string{"/", "/recipes/abc/edit"} {
		resp := request(t, h, "GET", url, nil, 200)
		if !strings.Contains(resp.Body.String(), "Kitchenette") {
			t.Fatal(resp.Body.String())
		}
	}
	request(t, h, "GET", "/assets/missing.js", nil, 404)
	request(t, h, "GET", "/api/unknown", nil, 404)
}
