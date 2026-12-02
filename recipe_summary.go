package main

import (
	"context"
	"encoding/json"
	"time"
)

// RecipeSummary contains the fields used by library cards.
type RecipeSummary struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Tags      []string  `json:"tags"`
	Minutes   *int      `json:"minutes"`
	Cover     *Media    `json:"cover"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type recipeSummaryPage struct {
	Items      []RecipeSummary `json:"items"`
	NextCursor *string         `json:"nextCursor"`
}

func (q recipeListQuery) summarySQL(limit int, token string) (string, []any, error) {
	where, filters := q.filters()
	base := `SELECT r.id AS recipe_id, r.title, r.minutes, ` + recipeCoverSQL +
		`, r.created_at, r.updated_at, ` + recipeTagsSQL +
		", " + q.column + " AS sort_value FROM recipes r" + where
	statement := base
	args := filters
	if token != "" {
		cursor, key, err := q.decodeCursor(token)
		if err != nil {
			return "", nil, err
		}
		op := ">"
		if q.direction == " DESC" {
			op = "<"
		}
		if key == nil {
			statement += " AND r.minutes IS NULL AND r.id " + op + " ?"
			args = append(args, cursor.ID)
		} else {
			statement += " AND (" + q.column + ", r.id) " + op + " (?, ?)"
			args = append(args, key, cursor.ID)
			if q.column == "r.minutes" {
				// NULLs follow all known durations. Separate index ranges let SQLite
				// seek into each without scanning pages the client has already seen.
				statement += " UNION ALL " + base + " AND r.minutes IS NULL"
				args = append(args, filters...)
			}
		}
	}
	statement += q.orderBy("sort_value", "recipe_id")
	if limit > 0 {
		statement += " LIMIT ?"
		args = append(args, limit+1)
	}
	return statement, args, nil
}

func (s *store) listSummaries(ctx context.Context, query, tag, sort, order string, limit int, token string) (recipeSummaryPage, error) {
	page := recipeSummaryPage{Items: []RecipeSummary{}}
	q, err := newRecipeListQuery(query, tag, sort, order)
	if err != nil {
		return page, err
	}
	statement, args, err := q.summarySQL(limit, token)
	if err != nil {
		return page, err
	}
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	var lastKey *string
	for rows.Next() {
		if limit > 0 && len(page.Items) == limit {
			next := recipeCursor{Scope: q.cursorScope(), ID: page.Items[limit-1].ID, Key: lastKey}.encode()
			page.NextCursor = &next
			break
		}
		var item RecipeSummary
		var cover, tags []byte
		var created, updated int64
		if err := rows.Scan(&item.ID, &item.Title, &item.Minutes, &cover, &created, &updated, &tags, &lastKey); err != nil {
			return page, err
		}
		if cover != nil {
			if err := json.Unmarshal(cover, &item.Cover); err != nil {
				return page, err
			}
		}
		if err := json.Unmarshal(tags, &item.Tags); err != nil {
			return page, err
		}
		item.CreatedAt = time.Unix(0, created).UTC()
		item.UpdatedAt = time.Unix(0, updated).UTC()
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}
