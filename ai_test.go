package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func aiTestServer(t *testing.T, dir string) (*store, http.Handler) {
	t.Helper()
	s, err := openStore(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	return s, newHandler(s, "")
}

func TestAISettingsLifecycle(t *testing.T) {
	dir := t.TempDir()
	db, h := aiTestServer(t, dir)
	const path = "/api/ai/settings"
	const secret = "test-credential"
	initial := decode[aiSettings](t, request(t, h, "GET", path, nil, 200))
	if initial.Provider != "openai" || initial.Model != "" || initial.HasAPIKey {
		t.Fatal("unexpected initial settings")
	}
	edit := map[string]string{"provider": "openai", "baseUrl": "http://localhost:8000/api/v1/", "model": "example", "apiKey": secret}
	save := func(wantKey bool) {
		resp := request(t, h, "PUT", path, edit, 200)
		if strings.Contains(resp.Body.String(), secret) || decode[aiSettings](t, resp).HasAPIKey != wantKey {
			t.Fatal("unexpected public settings")
		}
	}
	save(true)
	if err := db.db.Close(); err != nil {
		t.Fatal(err)
	}
	db, h = aiTestServer(t, dir)
	read := request(t, h, "GET", path, nil, 200)
	if strings.Contains(read.Body.String(), secret) || !decode[aiSettings](t, read).HasAPIKey {
		t.Fatal("credential was exposed or not persisted")
	}
	delete(edit, "apiKey")
	edit["model"] = "another-model"
	save(true)
	saved, err := db.aiSettings(context.Background())
	if err != nil || saved.apiKey != secret || saved.BaseURL != "http://localhost:8000/api/v1" {
		t.Fatal("stored credential did not survive model change")
	}
	edit["baseUrl"] = "http://localhost:8000/other/v1"
	save(false)
	edit["apiKey"] = secret
	save(true)
	delete(edit, "apiKey")
	edit["provider"] = "anthropic"
	save(false)
	edit["apiKey"] = secret
	save(true)
	edit["apiKey"] = ""
	save(false)

	for _, invalid := range []string{"file:///tmp/model", "https://name:password@example.org/v1", "https://example.org/v1?key=secret"} {
		edit["baseUrl"] = invalid
		request(t, h, "PUT", path, edit, 400)
	}
	for _, tc := range []struct{ method, path string }{{"PUT", path}, {"POST", "/api/ai/assist"}} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://different.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatal(tc.method, rec.Code)
		}
	}
}

func TestAIProviders(t *testing.T) {
	const settings = "/api/ai/settings"
	const assist = "/api/ai/assist"
	const raw = "Bake the potatoes with oil until tender."
	const notes = "Merge the two prep steps.\nKeep the \"roast\" step separate."
	// The two original preparation steps merge. A combined roasting and finishing
	// step splits, and its oil is inferred from the instructions.
	source := aiRecipe{Title: "Roasted potatoes", Ingredients: []Ingredient{{Name: "potatoes", Amount: "2"}}, Steps: []aiStep{
		{SourceKeys: []string{"roast"}, Body: "Roast the potatoes in oil. Season them before serving."},
		{SourceKeys: []string{"wash"}, Body: "Wash the potatoes."},
		{SourceKeys: []string{"cut"}, Body: "Cut the potatoes."},
	}}
	result := aiRecipe{Title: source.Title, Tags: []string{}, Ingredients: []Ingredient{{Name: "potatoes", Amount: "2"}, {Name: "oil"}}, Steps: []aiStep{
		{SourceKeys: []string{"wash", "cut"}, Body: "Wash and cut the potatoes."},
		{SourceKeys: []string{"roast"}, Body: "Roast the potatoes in oil."},
		{SourceKeys: []string{}, Body: "Season before serving."},
	}}
	for _, tc := range []struct{ provider, mode string }{
		{"openai", "extract"}, {"openai", "polish"}, {"anthropic", "polish"},
	} {
		t.Run(tc.provider+"/"+tc.mode, func(t *testing.T) {
			provider := tc.provider
			_, h := aiTestServer(t, t.TempDir())
			operation := aiInput{Mode: "extract", Text: raw, Language: "en"}
			reply := result
			if tc.mode == "polish" {
				operation = aiInput{Mode: "polish", Recipe: &source, Language: "en", Instructions: "  " + notes + "\n"}
			} else {
				reply.Steps = []aiStep{{SourceKeys: []string{}, Body: raw}}
			}
			svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var in struct {
					Model     string
					System    string
					MaxTokens int `json:"max_tokens"`
					Messages  []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Method != "POST" || in.Model != "sample" {
					t.Error("invalid provider request")
				}
				if len(in.Messages) == 0 {
					t.Error("missing provider messages")
					return
				}
				user := in.Messages[len(in.Messages)-1]
				if user.Role != "user" {
					t.Error("expected recipe in a user message")
				}
				if tc.mode == "polish" {
					var content struct {
						Instructions string
						Recipe       aiRecipe
					}
					if err := json.Unmarshal([]byte(user.Content), &content); err != nil || content.Instructions != notes || !reflect.DeepEqual(content.Recipe, source) {
						t.Error("recipe and editing instructions were not delivered separately")
					}
					if strings.Contains(in.System, notes) || (provider == "openai" && strings.Contains(in.Messages[0].Content, notes)) {
						t.Error("user notes included in system instructions")
					}
				} else if user.Content != raw {
					t.Error("unexpected extraction input")
				}
				encoded, _ := json.Marshal(reply)
				if provider == "openai" {
					if r.URL.Path != "/gateway/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-secret" || len(in.Messages) != 2 || in.Messages[0].Role != "system" {
						t.Error("invalid OpenAI request")
					}
					sendJSON(w, 200, map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": "```json\n" + string(encoded) + "\n```"}}}})
				} else {
					if r.URL.Path != "/gateway/v1/messages" || r.Header.Get("x-api-key") != "test-secret" || r.Header.Get("anthropic-version") == "" || in.MaxTokens <= 0 || len(in.Messages) != 1 || in.System == "" {
						t.Error("invalid Anthropic request")
					}
					sendJSON(w, 200, map[string]any{"content": []any{map[string]string{"type": "thinking", "thinking": "internal"}, map[string]string{"type": "text", "text": string(encoded)}}})
				}
			}))
			defer svc.Close()
			request(t, h, "POST", assist, operation, 409)
			request(t, h, "PUT", settings, map[string]string{"provider": provider, "baseUrl": svc.URL + "/gateway/v1/", "model": "sample", "apiKey": "test-secret"}, 200)
			got := decode[aiRecipe](t, request(t, h, "POST", assist, operation, 200))
			if !reflect.DeepEqual(got, reply) {
				t.Fatalf("unexpected suggestion: %#v", got)
			}
			if recipes := decode[[]Recipe](t, request(t, h, "GET", "/api/recipes", nil, 200)); len(recipes) != 0 {
				t.Fatal("assist should return an unsaved draft")
			}
		})
	}
}

func TestOptionalEditingInstructions(t *testing.T) {
	recipe := &aiRecipe{Title: "Rice"}
	want, err := json.Marshal(recipe)
	if err != nil {
		t.Fatal(err)
	}
	for _, notes := range []string{"", " \n\t "} {
		op := aiInput{Mode: "polish", Language: "en", Recipe: recipe, Instructions: notes}
		if err := op.validate(); err != nil {
			t.Fatal(err)
		}
		if _, user, err := op.messages(); err != nil || user != string(want) {
			t.Fatal("blank instructions changed the recipe sent to the provider")
		}
	}
	extraction := aiInput{Mode: "extract", Language: "en", Text: "Boil rice.", Instructions: "Merge steps"}
	if extraction.validate() == nil {
		t.Fatal("editing instructions should only be accepted for polish")
	}
}

func TestAIFailures(t *testing.T) {
	_, h := aiTestServer(t, t.TempDir())
	var redirected atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Store(true) }))
	defer destination.Close()
	op := aiInput{Mode: "extract", Text: "One cup of cooked rice.", Language: "en"}
	for _, tc := range []struct {
		status, wantStatus int
		wantCode           string
	}{
		{http.StatusTemporaryRedirect, 502, "provider_error"}, {401, 502, "provider_auth"}, {429, 429, "provider_rate_limit"}, {200, 502, "invalid_result"},
	} {
		mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Error("unexpected credentials for keyless endpoint")
			}
			w.Header().Set("Location", destination.URL)
			http.Error(w, "private response details", tc.status)
		}))
		request(t, h, "PUT", "/api/ai/settings", map[string]string{"provider": "openai", "baseUrl": mock.URL, "model": "local"}, 200)
		resp := request(t, h, "POST", "/api/ai/assist", op, tc.wantStatus)
		mock.Close()
		if strings.Contains(resp.Body.String(), "private response details") || decode[map[string]string](t, resp)["code"] != tc.wantCode {
			t.Fatal("unexpected error response")
		}
	}
	if redirected.Load() {
		t.Fatal("provider redirect followed")
	}
	s := aiRecipe{Steps: []aiStep{{SourceKeys: []string{"a"}, Body: "Cook."}}}
	for _, keys := range [][]string{{}, {"unknown"}, {"a", "a"}} {
		answer := aiRecipe{Title: "Dish", Tags: []string{}, Ingredients: []Ingredient{}, Steps: []aiStep{{SourceKeys: keys, Body: "Cook."}}}
		data, _ := json.Marshal(answer)
		if _, err := parseAIRecipe(string(data), &s); err == nil {
			t.Fatal("accepted invalid source keys", keys)
		}
	}
}
