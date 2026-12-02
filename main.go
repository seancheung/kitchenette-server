package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"
	"time"
)

type api struct {
	store      *store
	imageSlots chan struct{}
}

func newHandler(store *store, webDir string) http.Handler {
	a := &api{store: store, imageSlots: make(chan struct{}, 2)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		if err := store.db.PingContext(r.Context()); err != nil {
			fail(w, err)
			return
		}
		sendJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/recipes", a.list)
	mux.HandleFunc("GET /api/recipes/{id}", a.get)
	mux.HandleFunc("POST /api/recipes", a.save)
	mux.HandleFunc("PUT /api/recipes/{id}", a.save)
	mux.HandleFunc("DELETE /api/recipes/{id}", a.remove)
	mux.HandleFunc("GET /api/tags", a.tags)
	mux.HandleFunc("POST /api/media", a.upload)
	mux.HandleFunc("GET /api/media/{id}", a.serveMedia)
	mux.HandleFunc("DELETE /api/media/{id}", a.discardMedia)
	if webDir != "" {
		mux.HandleFunc("GET /", spa(os.DirFS(webDir)))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func spa(files fs.FS) http.HandlerFunc {
	server := http.FileServerFS(files)
	return func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/")
		if name == "api" || strings.HasPrefix(name, "api/") {
			http.NotFound(w, r)
			return
		}
		if name != "" {
			if !fs.ValidPath(name) {
				http.NotFound(w, r)
				return
			}
			if st, err := fs.Stat(files, name); err == nil && st.Mode().IsRegular() {
				server.ServeHTTP(w, r)
				return
			}
			if path.Ext(name) != "" {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFileFS(w, r, files, "index.html")
	}
}

func sendJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Print(err)
	}
}

func problem(w http.ResponseWriter, status int, message string) {
	sendJSON(w, status, map[string]string{"error": message})
}

func fail(w http.ResponseWriter, err error) {
	var invalid inputError
	switch {
	case errors.Is(err, sql.ErrNoRows):
		problem(w, http.StatusNotFound, "Not found.")
	case errors.As(err, &invalid):
		problem(w, http.StatusBadRequest, invalid.Error())
	default:
		log.Print(err)
		problem(w, http.StatusInternalServerError, "Internal server error.")
	}
}

func (a *api) list(w http.ResponseWriter, r *http.Request) {
	items, err := a.store.list(r.Context(), r.URL.Query().Get("q"), r.URL.Query().Get("tag"))
	if err != nil {
		fail(w, err)
		return
	}
	sendJSON(w, http.StatusOK, items)
}

func (a *api) get(w http.ResponseWriter, r *http.Request) {
	item, err := a.store.recipe(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	sendJSON(w, http.StatusOK, item)
}

func (a *api) tags(w http.ResponseWriter, r *http.Request) {
	items, err := a.store.tags(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	sendJSON(w, http.StatusOK, items)
}

func (a *api) save(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var doc Recipe
	err := decoder.Decode(&doc)
	if err == nil && decoder.Decode(&struct{}{}) != io.EOF {
		err = errors.New("unexpected trailing JSON")
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			problem(w, http.StatusRequestEntityTooLarge, "Recipe exceeds the 2 MiB limit.")
			return
		}
		problem(w, http.StatusBadRequest, "Expected one valid recipe object.")
		return
	}
	create := r.Method == http.MethodPost
	doc.ID = r.PathValue("id")
	status := http.StatusOK
	if create {
		doc.ID = newID()
		status = http.StatusCreated
	}
	if err := a.store.save(r.Context(), &doc, create); err != nil {
		fail(w, err)
		return
	}
	if create {
		w.Header().Set("Location", "/api/recipes/"+doc.ID)
	}
	sendJSON(w, status, doc)
}

func (a *api) remove(w http.ResponseWriter, r *http.Request) {
	if err := a.store.remove(r.Context(), r.PathValue("id")); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func run() error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	store, err := openStore(ctx, env("DATA_DIR", "data"))
	if err != nil {
		return err
	}
	defer store.db.Close()
	webDir := os.Getenv("WEB_DIR")
	if webDir != "" {
		if _, err := fs.Stat(os.DirFS(webDir), "index.html"); err != nil {
			return err
		}
	}
	server := &http.Server{Addr: env("LISTEN_ADDR", ":8080"), Handler: newHandler(store, webDir), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, ReadTimeout: 30 * time.Minute}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	log.Printf("Listening on %s", server.Addr)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return server.Shutdown(stop)
	}
}

func main() {
	if err := run(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
