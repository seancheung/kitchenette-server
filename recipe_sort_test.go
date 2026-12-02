package main

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRecipeTimesAreServerOwned(t *testing.T) {
	s, h := aiTestServer(t, t.TempDir())
	foreign := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	created := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{
		Title: "Soup", CreatedAt: foreign, UpdatedAt: foreign,
	}, 201))
	if created.CreatedAt.IsZero() || created.CreatedAt != created.UpdatedAt || !created.CreatedAt.After(foreign) {
		t.Fatal("expected server creation timestamps", created)
	}
	// Use a known earlier edit to avoid relying on clock resolution.
	if _, err := s.db.Exec("UPDATE recipes SET created_at=?, updated_at=? WHERE id=?", foreign.UnixNano(), foreign.UnixNano(), created.ID); err != nil {
		t.Fatal(err)
	}
	path := "/api/recipes/" + created.ID
	updated := decode[Recipe](t, request(t, h, "PUT", path, Recipe{
		Title: "New soup", CreatedAt: foreign.AddDate(10, 0, 0), UpdatedAt: foreign.AddDate(60, 0, 0),
	}, 200))
	if updated.CreatedAt != foreign || !updated.UpdatedAt.After(foreign) || updated.UpdatedAt.After(time.Now().UTC()) {
		t.Fatal("edit accepted supplied timestamps", updated)
	}
	var storedCreated, storedUpdated int64
	if err := s.db.QueryRow("SELECT created_at, updated_at FROM recipes WHERE id=?", created.ID).Scan(&storedCreated, &storedUpdated); err != nil {
		t.Fatal(err)
	}
	if storedCreated != updated.CreatedAt.UnixNano() || storedUpdated != updated.UpdatedAt.UnixNano() {
		t.Fatal("stored timestamps differ from the update response")
	}
	reopened := decode[Recipe](t, request(t, h, "GET", path, nil, 200))
	if reopened.CreatedAt != updated.CreatedAt || reopened.UpdatedAt != updated.UpdatedAt {
		t.Fatal("saved timestamps differ on read")
	}
}

func TestRecipeListSorts(t *testing.T) {
	s, h := aiTestServer(t, t.TempDir())
	titles := []string{"bravo", "Alpha", "Dill", "curry"}
	ingredients := [][]string{{"Salt", " salt ", "OIL"}, {}, {"Rice", "Water", "Garlic"}, {"Pepper"}}
	minutes := []int{50, 25, 0, 75}
	created := []int64{5, 2, 8, 3}
	updated := []int64{12, 16, 10, 13}
	var curry string
	for i, title := range titles {
		recipe := Recipe{Title: title, Tags: []string{"Dinner"}}
		if minutes[i] > 0 {
			recipe.Minutes = &minutes[i]
		}
		for _, name := range ingredients[i] {
			recipe.Ingredients = append(recipe.Ingredients, Ingredient{Name: name, Amount: "10"})
		}
		saved := decode[Recipe](t, request(t, h, "POST", "/api/recipes", recipe, 201))
		if _, err := s.db.Exec("UPDATE recipes SET created_at=?, updated_at=? WHERE id=?", created[i], updated[i], saved.ID); err != nil {
			t.Fatal(err)
		}
		if title == "curry" {
			curry = saved.ID
		}
	}
	cases := []struct{ sort, order, titles string }{
		{"", "", "Alpha curry bravo Dill"},
		{"name", "asc", "Alpha bravo curry Dill"},
		{"name", "desc", "Dill curry bravo Alpha"},
		{"createdAt", "asc", "Alpha curry bravo Dill"},
		{"createdAt", "desc", "Dill bravo curry Alpha"},
		{"updatedAt", "asc", "Dill bravo curry Alpha"},
		{"updatedAt", "desc", "Alpha curry bravo Dill"},
		{"minutes", "asc", "Alpha bravo curry Dill"},
		{"minutes", "desc", "curry bravo Alpha Dill"},
		{"ingredientCount", "asc", "Alpha curry bravo Dill"},
		{"ingredientCount", "desc", "Dill bravo curry Alpha"},
	}
	for _, c := range cases {
		t.Run(c.sort+"-"+c.order, func(t *testing.T) {
			result := decode[[]Recipe](t, request(t, h, "GET", "/api/recipes?q=inn&tag=DINNER&sort="+c.sort+"&order="+c.order, nil, 200))
			var titles []string
			for _, r := range result {
				titles = append(titles, r.Title)
			}
			if !slices.Equal(titles, strings.Fields(c.titles)) {
				t.Fatal(titles)
			}
		})
	}
	request(t, h, "GET", "/api/recipes?sort=time", nil, 400)
	request(t, h, "GET", "/api/recipes?order=sideways", nil, 400)
	request(t, h, "PUT", "/api/recipes/"+curry, Recipe{Title: "Aardvark"}, 200)
	if got := decode[[]Recipe](t, request(t, h, "GET", "/api/recipes?sort=name&order=asc", nil, 200)); got[0].ID != curry {
		t.Fatal("title order was stale after edit")
	}
	var count int
	var duration *int
	if err := s.db.QueryRow("SELECT ingredient_count,minutes FROM recipes WHERE id=?", curry).Scan(&count, &duration); err != nil || count != 0 || duration != nil {
		t.Fatal("ingredient count or time was stale after edit", count, duration, err)
	}
}

func TestArchiveTimestampValidation(t *testing.T) {
	_, h := aiTestServer(t, t.TempDir())
	now := time.Now().UTC()
	for _, recipe := range []archiveRecipe{
		{Title: "Backwards", CreatedAt: now, UpdatedAt: now.Add(-time.Hour)},
		{Title: "Unsupported date", CreatedAt: now, UpdatedAt: now.AddDate(500, 0, 0)},
		{Title: "Missing date", UpdatedAt: now},
	} {
		sendImportZIP(t, h, makeImportZIP(t, archiveManifest{Version: 1, Recipes: []archiveRecipe{recipe}}, nil), 400)
	}
	recipe := archiveRecipe{Title: "Legacy recipe"}
	sendImportZIP(t, h, makeImportZIP(t, archiveManifest{Version: 1, Recipes: []archiveRecipe{recipe}}, nil), 200)
	recipes := decode[[]Recipe](t, request(t, h, "GET", "/api/recipes", nil, 200))
	if len(recipes) != 1 || recipes[0].CreatedAt.IsZero() || recipes[0].CreatedAt != recipes[0].UpdatedAt {
		t.Fatal("expected import-time fallback", recipes)
	}
}
