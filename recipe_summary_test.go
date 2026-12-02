package main

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"reflect"
	"testing"
)

func TestLibraryCardProjection(t *testing.T) {
	_, h := aiTestServer(t, t.TempDir())
	var photo bytes.Buffer
	if err := png.Encode(&photo, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	cover := decode[Media](t, upload(t, h, "cover.png", photo.Bytes(), 201))
	minutes := 25
	first := Recipe{Title: "Winter soup", Tags: []string{"Dinner"}, Cover: &cover, Minutes: &minutes,
		Ingredients: []Ingredient{{Name: "Peas", Amount: "1", Unit: "cup"}, {Name: "Salt"}}}
	second := Recipe{Title: "Stew", Tags: []string{"Dinner"}, Ingredients: []Ingredient{{Name: "Peas"}}}
	request(t, h, "POST", "/api/recipes", first, 201)
	request(t, h, "POST", "/api/recipes", second, 201)
	request(t, h, "POST", "/api/recipes", Recipe{Title: "Toast"}, 201)
	const path = "/api/recipes?q=peas&tag=dinner&sort=ingredientCount&order=desc"
	full := decode[[]map[string]json.RawMessage](t, request(t, h, "GET", path, nil, 200))
	cards := decode[[]map[string]json.RawMessage](t, request(t, h, "GET", path+"&view=summary", nil, 200))
	if len(cards) != 2 || len(full) != 2 || string(cards[0]["title"]) != `"Winter soup"` {
		t.Fatalf("unexpected filtered card order: %v", cards)
	}
	for i, recipe := range full {
		for _, key := range []string{"description", "ingredients", "steps"} {
			delete(recipe, key)
		}
		if !reflect.DeepEqual(cards[i], recipe) {
			t.Errorf("card %d differs from the detail projection: got %s, want %s", i, cards[i], recipe)
		}
	}
}
