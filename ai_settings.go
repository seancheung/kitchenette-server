package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

type aiSettings struct {
	Provider  string `json:"provider"`
	BaseURL   string `json:"baseUrl"`
	Model     string `json:"model"`
	HasAPIKey bool   `json:"hasApiKey"`
	apiKey    string
}

func (s *store) aiSettings(ctx context.Context) (aiSettings, error) {
	var cfg aiSettings
	err := s.db.QueryRowContext(ctx, "SELECT provider, base_url, model, api_key FROM ai_settings WHERE id=1").
		Scan(&cfg.Provider, &cfg.BaseURL, &cfg.Model, &cfg.apiKey)
	cfg.HasAPIKey = cfg.apiKey != ""
	return cfg, err
}

func (a *api) getAISettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	cfg, err := a.store.aiSettings(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	sendJSON(w, http.StatusOK, cfg)
}

func readAIRequest(w http.ResponseWriter, r *http.Request, limit int64, value any) bool {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		problem(w, http.StatusUnsupportedMediaType, "Expected application/json.")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	err := decoder.Decode(value)
	if err == nil {
		err = decoder.Decode(&json.RawMessage{})
		if err == io.EOF {
			return true
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		problem(w, http.StatusRequestEntityTooLarge, "Request is too large.")
	} else {
		problem(w, http.StatusBadRequest, "Expected one valid request object.")
	}
	return false
}

func (a *api) putAISettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var input struct {
		Provider string  `json:"provider"`
		BaseURL  string  `json:"baseUrl"`
		Model    string  `json:"model"`
		APIKey   *string `json:"apiKey"`
	}
	if !readAIRequest(w, r, 32<<10, &input) {
		return
	}
	if input.Provider != "openai" && input.Provider != "anthropic" {
		problem(w, http.StatusBadRequest, "Unsupported AI provider.")
		return
	}
	base, err := url.Parse(strings.TrimSpace(input.BaseURL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Hostname() == "" ||
		base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		problem(w, http.StatusBadRequest, "Enter an HTTP or HTTPS API base URL without credentials, query or fragment.")
		return
	}
	base.Host = strings.ToLower(base.Host)
	baseURL := strings.TrimRight(base.String(), "/")
	model := strings.TrimSpace(input.Model)
	if strings.ContainsFunc(model, unicode.IsControl) {
		problem(w, http.StatusBadRequest, "Invalid model identifier.")
		return
	}
	if input.APIKey != nil {
		key := strings.TrimSpace(*input.APIKey)
		if strings.ContainsFunc(key, unicode.IsControl) {
			problem(w, http.StatusBadRequest, "Invalid API key.")
			return
		}
		input.APIKey = &key
	}
	// Keep a secret only for the endpoint and provider it was entered for.
	var hasKey bool
	err = a.store.db.QueryRowContext(r.Context(), `
UPDATE ai_settings SET api_key=COALESCE(?, CASE WHEN provider=? AND base_url=? THEN api_key ELSE '' END),
provider=?, base_url=?, model=? WHERE id=1 RETURNING api_key <> ''`,
		input.APIKey, input.Provider, baseURL, input.Provider, baseURL, model).Scan(&hasKey)
	if err != nil {
		fail(w, err)
		return
	}
	sendJSON(w, http.StatusOK, aiSettings{Provider: input.Provider, BaseURL: baseURL, Model: model, HasAPIKey: hasKey})
}
