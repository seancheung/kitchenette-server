package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"testing"
)

const summaryListPath = "/api/recipes?view=summary"

func fetchSummaryPage(t *testing.T, h http.Handler, path string, limit int, after string) ([]RecipeSummary, string) {
	t.Helper()
	if limit > 0 {
		path += "&limit=" + strconv.Itoa(limit)
	}
	if after != "" {
		path += "&cursor=" + url.QueryEscape(after)
	}
	page := decode[struct {
		Items      []RecipeSummary `json:"items"`
		NextCursor json.RawMessage `json:"nextCursor"`
	}](t, request(t, h, "GET", path, nil, 200))
	if page.Items == nil {
		t.Fatal("expected an items array")
	}
	if string(page.NextCursor) == "null" {
		return page.Items, ""
	}
	var next string
	if err := json.Unmarshal(page.NextCursor, &next); err != nil || next == "" {
		t.Fatalf("expected a cursor string or null, got %s", page.NextCursor)
	}
	return page.Items, next
}

func TestRecipeSummaryPagesMatchSortedResults(t *testing.T) {
	s, h := aiTestServer(t, t.TempDir())
	titles := []string{"Pea soup", "Pea curry", "PEA SOUP", "Pea bowl", "Pea pie", "Pea soup", "Pea stew"}
	const nanos int64 = 1_800_000_000_000_000_000
	for i, title := range titles {
		recipe := Recipe{Title: title, Tags: []string{"Dinner"}}
		if i > 2 {
			minutes := 15 + i%2
			recipe.Minutes = &minutes
		}
		if i%2 == 1 {
			recipe.Ingredients = []Ingredient{{Name: "Peas"}}
		}
		saved := decode[Recipe](t, request(t, h, "POST", "/api/recipes", recipe, 201))
		// Sub-microsecond differences and ties exercise integer timestamp cursors.
		_, err := s.db.Exec("UPDATE recipes SET created_at=?, updated_at=? WHERE id=?",
			nanos+int64(i/3), nanos+10+int64(i%2), saved.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	request(t, h, "POST", "/api/recipes", Recipe{Title: "Rice", Tags: []string{"Dinner"}}, 201)
	request(t, h, "POST", "/api/recipes", Recipe{Title: "Pea toast", Tags: []string{"Lunch"}}, 201)
	for _, field := range []string{"name", "createdAt", "updatedAt", "minutes", "ingredientCount"} {
		for _, order := range []string{"asc", "desc"} {
			t.Run(field+"-"+order, func(t *testing.T) {
				path := summaryListPath + "&q=PeA&tag=DINNER&sort=" + field + "&order=" + order
				want := decode[[]RecipeSummary](t, request(t, h, "GET", path, nil, 200))
				if len(want) != len(titles) {
					t.Fatalf("unexpected filtered count %d", len(want))
				}
				var cursor string
				for start := 0; start < len(want); start += 2 {
					end := min(start+2, len(want))
					items, next := fetchSummaryPage(t, h, path, 2, cursor)
					if !reflect.DeepEqual(items, want[start:end]) {
						t.Fatalf("page starting at %d: got %+v, want %+v", start, items, want[start:end])
					}
					if (next == "") != (end == len(want)) {
						t.Fatalf("unexpected continuation at %d", end)
					}
					cursor = next
				}
			})
		}
	}
}

func TestRecipeSummaryPageBoundaries(t *testing.T) {
	_, h := aiTestServer(t, t.TempDir())
	const path = summaryListPath + "&sort=name&order=asc"
	items, next := fetchSummaryPage(t, h, path, 2, "")
	if len(items) != 0 || next != "" {
		t.Fatal("expected an empty final page")
	}
	for _, title := range []string{"Corn", "Peas", "Rice", "Salt"} {
		request(t, h, "POST", "/api/recipes", Recipe{Title: title}, 201)
	}
	items, next = fetchSummaryPage(t, h, path, 2, "")
	if len(items) != 2 || items[1].Title != "Peas" || next == "" {
		t.Fatal("unexpected first page", items)
	}
	request(t, h, "DELETE", "/api/recipes/"+items[1].ID, nil, 204)
	checkRemaining := func() {
		t.Helper()
		last, end := fetchSummaryPage(t, h, path, 2, next)
		if len(last) != 2 || last[0].Title != "Rice" || last[1].Title != "Salt" || end != "" {
			t.Fatalf("expected the final two recipes after the deleted anchor, got %+v", last)
		}
	}
	checkRemaining()
	request(t, h, "POST", "/api/recipes", Recipe{Title: "Beans"}, 201)
	checkRemaining()
}

func TestRecipeSummaryPageValidatesParameters(t *testing.T) {
	_, h := aiTestServer(t, t.TempDir())
	for _, title := range []string{"Pea soup", "Pea pie"} {
		request(t, h, "POST", "/api/recipes", Recipe{Title: title, Tags: []string{"Lunch"}}, 201)
	}
	const path = summaryListPath + "&q=pea&tag=lunch&sort=name&order=asc"
	_, next := fetchSummaryPage(t, h, path, 1, "")
	if next == "" {
		t.Fatal("expected continuation")
	}
	// A continuation can use the default page size.
	items, end := fetchSummaryPage(t, h, path, 0, next)
	if len(items) != 1 || end != "" {
		t.Fatal("unexpected continuation without an explicit limit", items)
	}
	for _, filters := range []string{
		"q=soup&tag=lunch&sort=name&order=asc", "q=pea&tag=dinner&sort=name&order=asc",
		"q=pea&tag=lunch&sort=createdAt&order=asc", "q=pea&tag=lunch&sort=name&order=desc",
	} {
		request(t, h, "GET", summaryListPath+"&"+filters+"&cursor="+url.QueryEscape(next), nil, 400)
	}
	for _, args := range []string{"limit=0", "limit=101", "limit=-1", "limit=1.5", "limit=", "cursor=", "cursor=!", "cursor=e30"} {
		request(t, h, "GET", summaryListPath+"&"+args, nil, 400)
	}
	request(t, h, "GET", "/api/recipes?limit=2", nil, 400)
}
