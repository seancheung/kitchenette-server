package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"
)

const ingredientSchemaSQL = `
CREATE TABLE IF NOT EXISTS ingredients (
	id INTEGER PRIMARY KEY,
	name_key TEXT NOT NULL UNIQUE CHECK(name_key <> ''),
	name TEXT NOT NULL CHECK(name <> '')
) STRICT;
CREATE TABLE IF NOT EXISTS measurement_units (
	code TEXT PRIMARY KEY NOT NULL,
	dimension TEXT NOT NULL CHECK(dimension <> ''),
	to_base_num INTEGER NOT NULL CHECK(to_base_num > 0),
	to_base_den INTEGER NOT NULL CHECK(to_base_den > 0)
) STRICT;
INSERT INTO measurement_units(code, dimension, to_base_num, to_base_den) VALUES
	('mg', 'mass', 1, 1000), ('g', 'mass', 1, 1), ('kg', 'mass', 1000, 1),
	('mL', 'volume', 1, 1), ('L', 'volume', 1000, 1)
ON CONFLICT(code) DO NOTHING;
CREATE TABLE IF NOT EXISTS recipe_ingredients (
	recipe_id TEXT NOT NULL REFERENCES recipes(id) ON DELETE CASCADE,
	position INTEGER NOT NULL CHECK(position >= 0),
	ingredient_id INTEGER NOT NULL REFERENCES ingredients(id),
	name_override TEXT,
	amount_text TEXT NOT NULL,
	unit_text TEXT NOT NULL,
	quantity_num INTEGER,
	quantity_den INTEGER,
	unit_code TEXT REFERENCES measurement_units(code),
	CHECK((quantity_num IS NULL AND quantity_den IS NULL) OR
		(quantity_num IS NOT NULL AND quantity_num >= 0 AND quantity_den IS NOT NULL AND quantity_den > 0)),
	PRIMARY KEY(recipe_id, position)
) WITHOUT ROWID, STRICT;
CREATE INDEX IF NOT EXISTS recipe_ingredients_food ON recipe_ingredients(ingredient_id, recipe_id);
`

const recipeIngredientsSQL = `(
	SELECT json_group_array(json_object(
		'name', coalesce(ri.name_override, i.name), 'amount', ri.amount_text, 'unit', ri.unit_text
	) ORDER BY ri.position)
	FROM recipe_ingredients ri JOIN ingredients i ON i.id=ri.ingredient_id WHERE ri.recipe_id=r.id
)`

//go:embed i18n/measurement_units.json
var unitNamesJSON []byte

var unitNames = func() map[string]string {
	var names map[string]string
	if err := json.Unmarshal(unitNamesJSON, &names); err != nil {
		panic(err)
	}
	return names
}()

func measurementCode(unit string) *string {
	code, ok := unitNames[unit]
	if !ok && len(unit) > 2 {
		// Spelled-out names are case-insensitive. Short SI symbols distinguish prefixes by case.
		code, ok = unitNames[strings.ToLower(unit)]
	}
	if !ok {
		return nil
	}
	return &code
}

var (
	decimalAmount   = regexp.MustCompile(`^(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)$`)
	fractionAmount  = regexp.MustCompile(`^(?:([0-9]+) )?([0-9]+) */ *([0-9]+)$`)
	vulgarFractions = map[rune]string{
		'¼': "1/4", '½': "1/2", '¾': "3/4", '⅓': "1/3", '⅔': "2/3",
		'⅛': "1/8", '⅜': "3/8", '⅝': "5/8", '⅞': "7/8",
	}
)

// exactQuantity keeps arithmetic optional. A range, an instruction or an
// out-of-range number remains available verbatim through amount_text.
func exactQuantity(text string) (*int64, *int64) {
	if text == "" || len(text) > 256 {
		return nil, nil
	}
	text = strings.TrimSpace(strings.Map(func(r rune) rune {
		switch {
		case r >= '\uff10' && r <= '\uff19':
			return '0' + r - '\uff10'
		case r == '\uff0e':
			return '.'
		case r == '\u2044' || r == '\uff0f':
			return '/'
		}
		return r
	}, text))
	last, size := utf8.DecodeLastRuneInString(text)
	if fraction, ok := vulgarFractions[last]; ok {
		whole := strings.TrimSpace(text[:len(text)-size])
		if strings.Trim(whole, "0123456789") != "" {
			return nil, nil
		}
		text = whole + " " + fraction
	}
	text = strings.Join(strings.Fields(text), " ")
	var quantity big.Rat
	if decimalAmount.MatchString(text) {
		if _, ok := quantity.SetString(text); !ok {
			return nil, nil
		}
	} else {
		parts := fractionAmount.FindStringSubmatch(text)
		if parts == nil {
			return nil, nil
		}
		var num, den, whole big.Int
		num.SetString(parts[2], 10)
		den.SetString(parts[3], 10)
		if den.Sign() == 0 {
			return nil, nil
		}
		if parts[1] != "" {
			whole.SetString(parts[1], 10)
			num.Add(&num, whole.Mul(&whole, &den))
		}
		quantity.SetFrac(&num, &den)
	}
	if !quantity.Num().IsInt64() || !quantity.Denom().IsInt64() {
		return nil, nil
	}
	num, den := quantity.Num().Int64(), quantity.Denom().Int64()
	return &num, &den
}

func writeRecipeIngredients(ctx context.Context, tx *sql.Tx, recipe *Recipe) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM recipe_ingredients WHERE recipe_id=?", recipe.ID); err != nil {
		return err
	}
	for position, line := range recipe.Ingredients {
		key := strings.ToLower(strings.TrimSpace(line.Name))
		_, err := tx.ExecContext(ctx, `INSERT INTO ingredients(name_key, name) VALUES(?,?)
			ON CONFLICT(name_key) DO NOTHING`, key, line.Name)
		if err != nil {
			return err
		}
		num, den := exactQuantity(line.Amount)
		_, err = tx.ExecContext(ctx, `INSERT INTO recipe_ingredients(
				recipe_id, position, ingredient_id, name_override, amount_text, unit_text, quantity_num, quantity_den, unit_code
			)
			SELECT ?, ?, id, nullif(?, name), ?, ?, ?, ?, ? FROM ingredients WHERE name_key=?`,
			recipe.ID, position, line.Name, line.Amount, line.Unit, num, den, measurementCode(line.Unit), key)
		if err != nil {
			return err
		}
	}
	return nil
}
