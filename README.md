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
| GET | `/api/recipes?q=onion&tag=dinner` | Recipes ordered by last edit; both query parameters are optional |
| GET | `/api/recipes/{id}` | One recipe |
| POST | `/api/recipes` | Newly created recipe, status 201 |
| PUT | `/api/recipes/{id}` | Replaced recipe |
| DELETE | `/api/recipes/{id}` | Status 204 |
| GET | `/api/tags` | Tags currently in use |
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

Search matches titles, descriptions, ingredients and tags using case-insensitive literal substrings. Tag filtering matches one complete tag. Tags are trimmed and deduplicated. Cooking time is optional and uses whole minutes from 1 to 100000.

Upload using `multipart/form-data` with a file field named `file`. The response contains `id`, `url`, `kind` and `name`. Use that object as the image `cover` or in a step's `media` array. Recipes reference uploaded IDs, and the server resolves the metadata.

The per-file limit is 256 MiB. PNG and JPEG photos are auto-oriented and resized when the longest edge exceeds 2560 pixels. JPEG encoding uses quality 82; an already smaller, compact JPEG can keep its original encoding. Transparent PNG areas are composited on white. GIF and WebP images retain their original formats. Images are limited to 40 megapixels. Supported video containers are MP4, QuickTime MOV and WebM. Video playback depends on the browser's codec support.

Saving a recipe update or deleting a recipe releases files that lose their last recipe reference. Files shared by other recipes stay available. A client can discard a pending upload through the media DELETE endpoint when it cancels editing.

## Checks

```sh
go test ./...
go vet ./...
docker build -t kitchenette-server:local .
```

GitHub Actions verifies modules, runs static checks and race-enabled tests, and builds the Docker image. Pull requests build locally on the runner. Pushes publish to `ghcr.io/<owner>/<repository>:sha-<commit>` after checks pass. Pushes to `main` also update `latest`.

