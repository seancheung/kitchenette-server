package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
)

func summaryPageLimit(params url.Values) (int, error) {
	if !params.Has("limit") && !params.Has("cursor") {
		return 0, nil
	}
	if params.Get("view") != "summary" {
		return 0, inputError("Pagination is only available for recipe summaries.")
	}
	if params.Has("cursor") && params.Get("cursor") == "" {
		return 0, inputError("Invalid recipe page cursor.")
	}
	if !params.Has("limit") {
		return 24, nil
	}
	limit, err := strconv.Atoi(params.Get("limit"))
	if err != nil || limit < 1 || limit > 100 {
		return 0, inputError("Page size must be between 1 and 100.")
	}
	return limit, nil
}

type recipeCursor struct {
	Scope string  `json:"scope"`
	ID    string  `json:"id"`
	Key   *string `json:"key"`
}

func (q recipeListQuery) cursorScope() string {
	// A fixed-size scope keeps long search terms out of continuation URLs.
	fields, _ := json.Marshal([4]string{q.search, q.tag, q.column, q.direction})
	sum := sha256.Sum256(fields)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (c recipeCursor) encode() string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

func (q recipeListQuery) decodeCursor(token string) (recipeCursor, any, error) {
	const invalid = inputError("Invalid recipe page cursor.")
	var c recipeCursor
	if len(token) > 8192 {
		return c, nil, invalid
	}
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || json.Unmarshal(data, &c) != nil || c.Scope != q.cursorScope() || c.ID == "" {
		return c, nil, invalid
	}
	if c.Key == nil {
		if q.column != "r.minutes" {
			return c, nil, invalid
		}
		return c, nil, nil
	}
	if q.column == "r.name_key" {
		return c, *c.Key, nil
	}
	// Nanosecond timestamps must remain exact across the JSON round trip.
	number, err := strconv.ParseInt(*c.Key, 10, 64)
	if err != nil {
		return c, nil, invalid
	}
	return c, number, nil
}
