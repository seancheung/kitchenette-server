package main

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestExactIngredientQuantity(t *testing.T) {
	for _, example := range []struct {
		input    string
		num, den int64
	}{
		{"0", 0, 1}, {"01.20", 6, 5}, {".75", 3, 4}, {"2.", 2, 1},
		{"01/08", 1, 8}, {"2  4 / 6", 8, 3}, {"1½", 3, 2},
		{"⅔", 2, 3}, {"\uff12\uff0e\uff15", 5, 2}, {"1\u20442", 1, 2},
		{"9223372036854775807", 9223372036854775807, 1},
	} {
		num, den := exactQuantity(example.input)
		if num == nil || den == nil || *num != example.num || *den != example.den {
			t.Errorf("expected %q to represent %d/%d", example.input, example.num, example.den)
		}
	}
	for _, input := range []string{"", "to taste", "1-2", "about 1", "1 kg", "1/0", "1e2", "0x10", "salt½", "-2", strings.Repeat("9", 100)} {
		num, den := exactQuantity(input)
		if num != nil || den != nil {
			t.Errorf("unexpected numeric quantity for %q", input)
		}
	}
}

func TestMeasurementCodes(t *testing.T) {
	for input, want := range map[string]string{
		"mg": "mg", "milligrams": "mg", "Kilogram": "kg", "\u516c\u65a4": "kg",
		"ml": "mL", "\u6beb\u5347": "mL", "litres": "L",
	} {
		if got := measurementCode(input); got == nil || *got != want {
			t.Errorf("expected unit %q to resolve to %s", input, want)
		}
	}
	for _, unit := range []string{"", "ML", "Mg", "cup", "handful", "pieces"} {
		if got := measurementCode(unit); got != nil {
			t.Errorf("unexpected automatic conversion for %q", unit)
		}
	}
}

func TestIngredientReferencesAndMeasurementBasis(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`PRAGMA foreign_keys=ON; CREATE TABLE recipes(id TEXT PRIMARY KEY);
		INSERT INTO recipes VALUES('a'),('b');` + ingredientSchemaSQL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	put := func(id string, lines []Ingredient) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if err := writeRecipeIngredients(ctx, tx, &Recipe{ID: id, Ingredients: lines}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	original := []Ingredient{{"Flour", "1/2", "kg"}, {"FLOUR", "to taste", ""}, {"Eggs", "2", "pieces"}}
	put("a", original)
	put("b", []Ingredient{{"flour", "250", "Grams"}, {"Flour", "1", "L"}})
	var document []byte
	if err := db.QueryRow("SELECT " + recipeIngredientsSQL + " FROM recipes r WHERE id='a'").Scan(&document); err != nil {
		t.Fatal(err)
	}
	var read []Ingredient
	if err := json.Unmarshal(document, &read); err != nil || !slices.Equal(read, original) {
		t.Fatalf("wrong ingredient lines: %v (%v)", read, err)
	}
	var foods, lines, overrides, measured int
	var grams float64
	err = db.QueryRow(`SELECT (SELECT count(*) FROM ingredients), count(*), count(name_override),
		count(unit_code), sum(CASE WHEN u.dimension='mass'
		THEN (1.0 * ri.quantity_num / ri.quantity_den) * u.to_base_num / u.to_base_den ELSE 0 END)
		FROM recipe_ingredients ri LEFT JOIN measurement_units u ON u.code=ri.unit_code`).
		Scan(&foods, &lines, &overrides, &measured, &grams)
	if err != nil || foods != 2 || lines != 5 || overrides != 2 || measured != 3 || grams != 750 {
		t.Fatalf("unexpected food totals: %d, %d, %d, %d, %g (%v)", foods, lines, overrides, measured, grams, err)
	}
	// A plan can scale each recipe independently before grouping by food and dimension.
	var unquantified int
	err = db.QueryRow(`WITH planned(recipe_id, batches) AS (VALUES ('a', 1.5), ('b', 0.5))
		SELECT sum(CASE WHEN u.dimension='mass' THEN p.batches * ri.quantity_num / ri.quantity_den
			* u.to_base_num / u.to_base_den END), count(*) FILTER (WHERE ri.quantity_num IS NULL)
		FROM planned p JOIN recipe_ingredients ri ON ri.recipe_id=p.recipe_id
		JOIN ingredients i ON i.id=ri.ingredient_id
		LEFT JOIN measurement_units u ON u.code=ri.unit_code
		WHERE i.name_key='flour'`).Scan(&grams, &unquantified)
	if err != nil || grams != 875 || unquantified != 1 {
		t.Fatalf("expected 875 grams plus an unquantified line: %g, %d (%v)", grams, unquantified, err)
	}
	var foodID, reusedID int64
	if err := db.QueryRow("SELECT id FROM ingredients WHERE name_key='flour'").Scan(&foodID); err != nil {
		t.Fatal(err)
	}
	put("b", nil)
	if _, err := db.Exec("DELETE FROM recipes WHERE id='a'"); err != nil {
		t.Fatal(err)
	}
	put("b", []Ingredient{{"Flour", "a pinch", "handful"}})
	if err := db.QueryRow("SELECT ingredient_id FROM recipe_ingredients WHERE recipe_id='b'").Scan(&reusedID); err != nil || reusedID != foodID {
		t.Fatalf("lost catalog identity: got %d, want %d (%v)", reusedID, foodID, err)
	}
	_, err = db.Exec("UPDATE recipe_ingredients SET quantity_num=1, quantity_den=NULL")
	if err == nil {
		t.Fatal("accepted a half-specified numeric quantity")
	}
}
