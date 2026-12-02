# Kitchenette server

A single-process Go HTTP API for a personal recipe library. SQLite stores recipes, searchable tags and attachment metadata. Uploaded media lives on the local filesystem. The service uses the same library for all clients and has no accounts or sign-in.

## Run

Use Go 1.26 or newer. From the repository root:

```sh
go run .
```

The default address is `http://localhost:8080`. Health is available at `/api/health`.

| Environment variable | Default | Purpose |
| --- | --- | --- |
| `LISTEN_ADDR` | `:8080` | HTTP bind address. Use `127.0.0.1:8080` for loopback only. |
| `DATA_DIR` | `./data` | Directory containing `cookbook.db` and `uploads/`. |
| `WEB_DIR` | unset | Optional directory containing a built SPA and its `index.html`. |

Keep the whole data directory together when moving the service. For a straightforward backup, stop the service and copy that directory, including any SQLite WAL files.

## Docker

```sh
docker build -t kitchenette-server .
docker network create kitchenette
docker run --rm --name kitchenette-server --network kitchenette -p 127.0.0.1:8080:8080 -v kitchenette-data:/data kitchenette-server
```

Create the network once. A separate web container on the same network can reach this API at `http://kitchenette-server:8080`. The image runs as UID and GID 65532. A named volume persists data between containers. For a bind mount, make the target writable by that UID.

## API

| Method | Endpoint | Result |
| --- | --- | --- |
| GET | `/api/health` | Service and database status |
| GET | `/api/archives/export` | Download the complete recipe library as a ZIP |
| GET | `/api/recipes/{id}/export` | Download one recipe and its attachments as a ZIP |
| POST | `/api/archives/import` | Import a ZIP sent as `application/zip` and return the number of recipes added in `imported` |
| GET | `/api/ai/settings` | Provider, base URL, model and whether a key is stored |
| PUT | `/api/ai/settings` | Update the AI service configuration |
| POST | `/api/ai/assist` | Extract or reorganize a recipe and return a proposed draft |
| GET | `/api/recipes?q=onion&tag=dinner` | Filtered, sorted recipes. Add `view=summary` for library cards. |
| GET | `/api/recipes/{id}` | One recipe |
| POST | `/api/recipes` | Newly created recipe, status 201 |
| PUT | `/api/recipes/{id}` | Replaced recipe |
| DELETE | `/api/recipes/{id}` | Status 204 |
| GET | `/api/tags` | Tags currently in use. Add `view=counts` for each label and its library-wide recipe count. |
| POST | `/api/media` | Uploaded media metadata, status 201 |
| GET | `/api/media/{id}` | Media content, supporting byte-range requests |
| DELETE | `/api/media/{id}` | Discard an unreferenced upload, status 204; status 409 if a recipe uses it |

Create and update requests use JSON. Supply the original ingredient quantities. Serving multipliers and ingredient checklist state belong to the cooking view. Recipe and media IDs are assigned by the server.

```json
{
  "title": "Scallion noodles",
  "description": "Prepare the scallion oil ahead and toss just before serving.",
  "tags": ["Noodles", "Quick"],
  "minutes": null,
  "cover": null,
  "ingredients": [
    {"name": "Noodles", "amount": "200", "unit": "g"},
    {"name": "Salt", "amount": "to taste", "unit": ""}
  ],
  "steps": [
    {"title": "Toss", "body": "Drain the noodles and mix with scallion oil.", "media": []}
  ]
}
```

Search matches titles, descriptions, ingredients and tags using case-insensitive literal substrings. Tag filtering matches one complete tag. Cooking time is optional and uses whole minutes from 1 to 100000.

Each recipe has server-managed `createdAt` and `updatedAt` timestamps in RFC 3339 UTC. Editing a recipe preserves its creation time. A list request accepts `sort` (`name`, `createdAt`, `updatedAt`, `minutes` or `ingredientCount`) and `order` (`asc` or `desc`). The default is `updatedAt` descending. Name sorting uses case-insensitive Unicode order. Recipes without cooking times appear last in either direction. Ingredient count is the number of distinct trimmed, case-insensitive ingredient names in a recipe.

The recipe API accepts and returns tag names in recipe order. It trims whitespace and treats case variants as the same tag. Removing a tag from its last recipe, or deleting that recipe, also removes the tag.

For paged cards, request `GET /api/recipes?view=summary&limit=24`. The response contains `items` and `nextCursor`. Send that cursor on the next request with the same search, tag and sorting options. A null cursor marks the end of the results. The page size can range from 1 to 100.

Upload using `multipart/form-data` with a file field named `file`. The response contains `id`, `url`, `kind` and `name`. Use that object as the image `cover` or in a step's `media` array. Recipes reference uploaded IDs, and the server resolves the metadata.

The per-file limit is 256 MiB. PNG and JPEG photos are auto-oriented and resized when the longest edge exceeds 2560 pixels. JPEG encoding uses quality 82; an already smaller, compact JPEG can keep its original encoding. Transparent PNG areas are composited on white. GIF and WebP images retain their original formats. Images are limited to 40 megapixels. Supported video containers are MP4, QuickTime MOV and WebM. Video playback depends on the browser's codec support.

Saving a recipe update or deleting a recipe releases files that lose their last recipe reference. Files shared by other recipes stay available. A client can discard a pending upload through the media DELETE endpoint when it cancels editing.

On startup the server removes registered uploads that have no cover or step references, including uploads left behind by an interrupted save. SQLite queues the filenames before the server deletes the files from disk. If a file is locked, the queue retains it for the next recipe save, deletion or server startup.

## SQLite data model

| Table | What one row represents |
| --- | --- |
| `recipes` | A recipe with a stable ID, title, description, optional cooking time and cover, and creation and update timestamps. |
| `ingredients` | A food with a stable local ID, display name and unique case-insensitive name key. It stays in the catalog after its last recipe is removed. |
| `recipe_ingredients` | One ordered occurrence of a food in a recipe. Several lines can refer to the same food. A spelling override preserves the original display text where needed. |
| `measurement_units` | A recognized unit, its dimension, and an exact conversion factor to that dimension's base unit. The initial bases are grams for mass and milliliters for volume. |
| `recipe_steps`, `step_media` | An ordered step and its ordered attachments. Text-only steps and repeated uses of the same file are supported. |
| `media` | Metadata for a local file. Covers and step attachments reference the same media table. |
| `tags`, `recipe_tags` | A shared tag and its ordered associations with recipes. |

Ingredient lines keep the entered amount and unit. A computable quantity also has an integer numerator and denominator. For example, `1 1/2` is stored as `3/2` for calculations. Blank amounts, ranges and instructions such as “to taste” retain their text and have a null numeric quantity. Known units link to the unit table. An unrecognized unit retains its original spelling. Local food and unit keys are resolved when importing an archive.

A meal plan can refer to a recipe ID and apply a batch multiplier. Shopping totals can group its ingredient lines by food ID and compatible unit, carrying unquantified lines alongside the total. Nutrient profiles can reference the same food ID with a stated basis such as 100 g of raw edible food. Converting a volume or a household portion to grams requires a density or portion weight specific to that food. Foods with different names stay separate until an explicit mapping is supplied. A future meal log can snapshot quantities and nutrient values at consumption time to preserve history across recipe edits.

The recipe writer derives the search text, name sort key and distinct ingredient count in the same transaction as the ingredient and step rows. The name key and count have sorting indexes. Library cards can be read without loading the ingredient lines or steps. SQLite records the storage format in `PRAGMA user_version`.

## Recipe archives

Both export endpoints produce the same portable format. The root `recipes.json` manifest contains the format version and recipes. Each recipe lists its tags by name in recipe order. Import reuses matching local tags and creates any missing ones. Cover and step attachments carry their name, type and a relative path to a file under `media/`. The archive omits server IDs, server URLs, AI settings and keys.

Import accepts a single-recipe or full-library ZIP. Every import creates fresh local recipes and media files, including when the same ZIP is imported repeatedly. Within each import, references to the same attachment path share a single restored file.

Archives preserve recipe creation and update times. Import assigns timestamps to recipes from older archives that lack them.

An archive can contain up to 100,000 entries and 8 GiB of data, both compressed and unpacked. The JSON manifest limit is 64 MiB, and each attachment uses the usual 256 MiB media limit.

## AI service

Configure the service in the web app under Preferences. Choose the API format supported by the provider, enter its model ID, and set its base URL including any version prefix. The OpenAI format sends requests to `<baseUrl>/chat/completions` and the Anthropic format sends requests to `<baseUrl>/messages`. For the official services, use `https://api.openai.com/v1` or `https://api.anthropic.com/v1`. A local service running on a Docker Desktop host is reachable from the server container via `host.docker.internal`.

Settings apply to this server. The API key is stored in the SQLite database and is omitted from responses. Protect the data directory and its backups as credentials. When updating settings, omit `apiKey` to retain it for the same provider and URL, or send an empty string to clear it. Keyless local endpoints are supported.

The assistant sends pasted text or the current recipe's text fields to the configured service. A `polish` request also accepts an optional `instructions` string for that draft, such as “Keep the original order and separate the preparation from the cooking.” Uploaded media stays local. The endpoint returns an editable suggestion. The normal recipe save endpoint persists the user's changes.

## Checks

```sh
go test ./...
go vet ./...
docker build -t kitchenette-server:local .
```

GitHub Actions verifies modules, runs static checks and race-enabled tests, and builds the Docker image. Pull requests build locally on the runner. Pushes publish to `ghcr.io/<owner>/<repository>:sha-<commit>` after checks pass. Pushes to `main` also update `latest`.

