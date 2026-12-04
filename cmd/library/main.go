// Command library serves the ACD Library REST and MCP APIs in a single process.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/agentclouddrive/agent-clouddrive/internal/libraryhttp"
	"github.com/agentclouddrive/agent-clouddrive/internal/librarymcp"
	"github.com/jackc/pgx/v5/pgxpool"
)

func identities(r io.Reader) (map[string]core.Actor, error) {
	var entries []struct {
		Token string `json:"token"`
		core.Actor
	}
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	invalid := errors.New("invalid ACD_ACTORS_FILE: expected unique tokens and nonempty space and id")
	if dec.Decode(&entries) != nil || len(entries) == 0 || dec.Decode(new(any)) != io.EOF {
		return nil, invalid
	}
	auth := map[string]core.Actor{}
	for _, e := range entries {
		if _, ok := auth[e.Token]; ok || len(e.Token) < 16 || strings.ContainsAny(e.Token, " \n\t\r") || !e.Actor.Valid() {
			return nil, invalid
		}
		auth[e.Token] = e.Actor
	}
	return auth, nil
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	addr := os.Getenv("ACD_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	dsn, dir := os.Getenv("DATABASE_URL"), os.Getenv("ACD_DATA")
	if dsn == "" || dir == "" || os.Getenv("ACD_ACTORS_FILE") == "" {
		return errors.New("set DATABASE_URL, ACD_DATA and ACD_ACTORS_FILE")
	}
	f, err := os.Open(os.Getenv("ACD_ACTORS_FILE"))
	if err != nil {
		return err
	}
	auth, err := identities(f)
	f.Close()
	if err != nil {
		return err
	}
	b, err := blob.New(dir)
	if err != nil {
		return err
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	if err = core.Migrate(ctx, db); err != nil {
		return err
	}
	store := core.New(db, b)
	mux := http.NewServeMux()
	mux.Handle("/", libraryhttp.New(auth, store))
	mux.Handle("/mcp", http.MaxBytesHandler(librarymcp.New(auth, store), 24<<20))
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if db.Ping(c) != nil {
			http.Error(w, "database unavailable", 503)
			return
		}
		w.WriteHeader(204)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 90 * time.Second, IdleTimeout: 90 * time.Second}
	done := make(chan error, 1)
	go func() { log.Printf("ACD Library listening on %s", addr); done <- srv.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return srv.Shutdown(drain)
	}
}
func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
