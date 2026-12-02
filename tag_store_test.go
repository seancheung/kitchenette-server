package main

import (
	"slices"
	"strings"
	"testing"
)

func assertTagNames(t *testing.T, got []string, want ...string) {
	t.Helper()
	if got == nil || !slices.Equal(got, want) {
		t.Fatalf("tag names: got %#v, want %v", got, want)
	}
}

func assertTagCounts(t *testing.T, s *store, tags, links int) {
	t.Helper()
	var actualTags, actualLinks int
	err := s.db.QueryRow("SELECT (SELECT count(*) FROM tags), (SELECT count(*) FROM recipe_tags)").Scan(&actualTags, &actualLinks)
	if err != nil {
		t.Fatal(err)
	}
	if actualTags != tags || actualLinks != links {
		t.Fatalf("got %d tags and %d recipe links, want %d and %d", actualTags, actualLinks, tags, links)
	}
}

func TestNormalizedTagReferences(t *testing.T) {
	s, h := aiTestServer(t, t.TempDir())
	const recipes = "/api/recipes"
	first := decode[Recipe](t, request(t, h, "POST", recipes, Recipe{Title: "Soup", Tags: []string{"Weeknight", "One pot"}}, 201))
	second := decode[Recipe](t, request(t, h, "POST", recipes, Recipe{Title: "Stew", Tags: []string{"  ONE POT", "one pot", "Slow"}}, 201))
	assertTagNames(t, second.Tags, "One pot", "Slow")
	assertTagCounts(t, s, 3, 4)

	var search string
	if err := s.db.QueryRow("SELECT search_text FROM recipes WHERE id=?", first.ID).Scan(&search); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(search, "weeknight") || strings.Contains(search, "one pot") {
		t.Fatalf("duplicated tags in search text: %q", search)
	}

	firstPath := recipes + "/" + first.ID
	assertTagNames(t, decode[Recipe](t, request(t, h, "GET", firstPath, nil, 200)).Tags, "Weeknight", "One pot")
	filtered := decode[[]Recipe](t, request(t, h, "GET", recipes+"?q=KNIGH&tag=ONE+POT", nil, 200))
	if len(filtered) != 1 || filtered[0].ID != first.ID {
		t.Fatalf("combined tag filter and tag substring search: %v", filtered)
	}
	assertTagNames(t, filtered[0].Tags, "Weeknight", "One pot")

	first.Tags = []string{"One pot", "WEEKNIGHT"}
	first = decode[Recipe](t, request(t, h, "PUT", firstPath, first, 200))
	assertTagNames(t, first.Tags, "One pot", "Weeknight")
	if _, err := s.db.Exec("CREATE TEMP TRIGGER fail_tag_link BEFORE INSERT ON recipe_tags BEGIN SELECT RAISE(ABORT, 'test failure'); END"); err != nil {
		t.Fatal(err)
	}
	request(t, h, "PUT", firstPath, Recipe{Title: "Soup", Tags: []string{"Rollback"}}, 500)
	assertTagNames(t, decode[Recipe](t, request(t, h, "GET", firstPath, nil, 200)).Tags, "One pot", "Weeknight")
	assertTagCounts(t, s, 3, 4)
	if _, err := s.db.Exec("DROP TRIGGER fail_tag_link"); err != nil {
		t.Fatal(err)
	}

	first.Tags = []string{"One pot"}
	request(t, h, "PUT", firstPath, first, 200)
	assertTagCounts(t, s, 2, 3)
	assertTagNames(t, decode[[]string](t, request(t, h, "GET", "/api/tags", nil, 200)), "One pot", "Slow")
	request(t, h, "DELETE", recipes+"/"+second.ID, nil, 204)
	assertTagCounts(t, s, 1, 1)
	first.Tags = nil
	request(t, h, "PUT", firstPath, first, 200)
	assertTagNames(t, decode[Recipe](t, request(t, h, "GET", firstPath, nil, 200)).Tags)
	assertTagCounts(t, s, 0, 0)
}

func TestArchiveReusesTagsByNameAcrossLibraries(t *testing.T) {
	_, source := aiTestServer(t, t.TempDir())
	target, destination := aiTestServer(t, t.TempDir())
	const recipes = "/api/recipes"
	shared := decode[Recipe](t, request(t, source, "POST", recipes, Recipe{Title: "Soup", Tags: []string{"Winter", "lunch"}}, 201))
	request(t, destination, "POST", recipes, Recipe{Title: "Stew", Tags: []string{"Lunch"}}, 201)
	data := request(t, source, "GET", recipes+"/"+shared.ID+"/export", nil, 200).Body.Bytes()
	manifest, _ := inspectExport(t, data)
	if len(manifest.Recipes) != 1 {
		t.Fatalf("exported %d recipes, want 1", len(manifest.Recipes))
	}
	assertTagNames(t, manifest.Recipes[0].Tags, "Winter", "lunch")

	for range 2 {
		if result := sendImportZIP(t, destination, data, 200); result.Imported != 1 {
			t.Fatalf("unexpected import result: %v", result)
		}
	}
	assertTagCounts(t, target, 2, 5)
	imported := decode[[]Recipe](t, request(t, destination, "GET", recipes+"?tag=winter", nil, 200))
	if len(imported) != 2 || imported[0].ID == imported[1].ID {
		t.Fatalf("expected two independent recipes: %v", imported)
	}
	for _, recipe := range imported {
		assertTagNames(t, recipe.Tags, "Winter", "Lunch")
	}
}

func TestLibraryTagCounts(t *testing.T) {
	_, h := aiTestServer(t, t.TempDir())
	const counts = "/api/tags?view=counts"
	getCounts := func() []tagCount { return decode[[]tagCount](t, request(t, h, "GET", counts, nil, 200)) }
	if empty := getCounts(); empty == nil || len(empty) != 0 {
		t.Fatalf("unexpected empty library counts: %v", empty)
	}
	first := decode[Recipe](t, request(t, h, "POST", "/api/recipes", Recipe{Title: "Rice", Tags: []string{"Dinner", "Quick"}}, 201))
	request(t, h, "POST", "/api/recipes", Recipe{Title: "Soup", Tags: []string{"quick", "QUICK"}}, 201)
	if got := getCounts(); !slices.Equal(got, []tagCount{{"Dinner", 1}, {"Quick", 2}}) {
		t.Fatalf("unexpected library counts: %v", got)
	}
	request(t, h, "DELETE", "/api/recipes/"+first.ID, nil, 204)
	if got := getCounts(); !slices.Equal(got, []tagCount{{"Quick", 1}}) {
		t.Fatalf("unexpected counts after delete: %v", got)
	}
}
