package main

import (
	"bytes"
	"image"
	"image/png"
	"reflect"
	"testing"
)

func TestOrderedStepAttachmentsAndCoverSharing(t *testing.T) {
	s, h := aiTestServer(t, t.TempDir())
	var raw bytes.Buffer
	if err := png.Encode(&raw, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	picture := decode[Media](t, upload(t, h, "pan.png", raw.Bytes(), 201))
	clip := decode[Media](t, upload(t, h, "mix.mp4", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), 201))
	staged := decode[Media](t, upload(t, h, "staged.png", raw.Bytes(), 201))
	recipe := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{
		Title: "Bread", Cover: &picture, Steps: []Step{
			{Title: "Mix", Media: []Media{clip, picture, clip}},
			{Body: "Rest the dough."},
		},
	}, 201))
	path := "/api/recipes/" + recipe.ID
	shared := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{
		Title: "Rolls", Steps: []Step{{Media: []Media{clip}}},
	}, 201))
	got := decode[Recipe](t, request(t, h, "GET", path, nil, 200))
	if !reflect.DeepEqual(got.Steps, recipe.Steps) || got.Cover == nil || *got.Cover != picture {
		t.Fatalf("ordered steps or cover changed on read: %+v", got)
	}
	request(t, h, "DELETE", clip.URL, nil, 409)
	if _, err := s.db.Exec("UPDATE recipes SET cover_media_id=? WHERE id=?", clip.ID, recipe.ID); err == nil {
		t.Fatal("video accepted as a cover")
	}
	if _, err := s.db.Exec("UPDATE media SET kind='video' WHERE id=?", picture.ID); err == nil {
		t.Fatal("changed the kind of a referenced cover")
	}

	// A failed replacement must restore both old attachments and their references.
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER fail_step BEFORE INSERT ON recipe_steps
		WHEN new.title='Fail' BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	request(t, h, "PUT", path, Recipe{Title: "Bread", Steps: []Step{{Title: "Fail"}}}, 500)
	if saved := decode[Recipe](t, request(t, h, "GET", path, nil, 200)); !reflect.DeepEqual(saved, got) {
		t.Fatal("failed replacement changed the recipe")
	}

	recipe.Cover = nil
	recipe.Steps[0], recipe.Steps[1] = recipe.Steps[1], recipe.Steps[0]
	request(t, h, "PUT", path, recipe, 200)
	got = decode[Recipe](t, request(t, h, "GET", path, nil, 200))
	if got.Cover != nil || !reflect.DeepEqual(got.Steps, recipe.Steps) {
		t.Fatalf("incorrect step order after replacement: %+v", got)
	}
	request(t, h, "GET", picture.URL, nil, 200)
	request(t, h, "DELETE", path, nil, 204)
	request(t, h, "GET", picture.URL, nil, 404)
	request(t, h, "GET", clip.URL, nil, 200)
	request(t, h, "DELETE", "/api/recipes/"+shared.ID, nil, 204)
	request(t, h, "GET", clip.URL, nil, 404)
	request(t, h, "GET", staged.URL, nil, 200)
}
