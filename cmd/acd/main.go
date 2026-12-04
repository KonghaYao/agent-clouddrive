// Command acd serves the generic Agent CloudDrive V2 REST and MCP APIs and
// provides migration, lifecycle and inspection commands.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentclouddrive/agent-clouddrive/core"
	"github.com/agentclouddrive/agent-clouddrive/core/blob"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdauth"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdhttp"
	"github.com/agentclouddrive/agent-clouddrive/internal/acdmcp"
	"github.com/jackc/pgx/v5/pgxpool"
)

const version = "2.0.1"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "acd:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return usageError("command is required")
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "migrate":
		return migrate(args[1:])
	case "space":
		return spaceCommand(args[1:])
	case "grant":
		return grantCommand(args[1:])
	case "revoke":
		return revokeCommand(args[1:])
	case "gc":
		return gcCommand(args[1:])
	case "reindex":
		return reindexCommand(args[1:])
	case "inspect":
		return inspectCommand(args[1:])
	case "verify":
		return verifyCommand(args[1:])
	case "migrate-library":
		return migrateLibraryCommand(args[1:])
	case "version", "--version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		printUsage()
		return nil
	default:
		return usageError("unknown command " + args[0])
	}
}

func usageError(message string) error {
	printUsage()
	return errors.New(message)
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `acd - Agent CloudDrive V2

  serve                 run REST /v2 and MCP /mcp in one process
  migrate               apply the embedded database schema
  space create          create a space (admin)
  grant                 grant a space role (admin)
  revoke                revoke a space grant (admin)
  gc                    reclaim unreferenced blobs; --apply to delete
  reindex               rebuild search documents
  inspect               print counts
  verify                verify stored content
  migrate-library       migrate prototype acd_library data

Environment: ACD_DATABASE_URL (required), ACD_BLOB_DIR, ACD_ACTORS_FILE,
ACD_ADDR, ACD_LOG_LEVEL.`)
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func logger() *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(env("ACD_LOG_LEVEL", "info")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func connect(ctx context.Context, log *slog.Logger) (*pgxpool.Pool, *blob.Store, error) {
	dsn := os.Getenv("ACD_DATABASE_URL")
	if dsn == "" {
		return nil, nil, errors.New("ACD_DATABASE_URL is required")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, nil, err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("database ping: %w", err)
	}
	bs, err := blob.New(env("ACD_BLOB_DIR", "./data/blobs"))
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	log.Debug("database connected")
	return pool, bs, nil
}

func openStore(ctx context.Context, log *slog.Logger) (*pgxpool.Pool, *core.Store, error) {
	pool, bs, err := connect(ctx, log)
	if err != nil {
		return nil, nil, err
	}
	if err := core.Migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, nil, err
	}
	return pool, core.New(pool, bs), nil
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	actorsFile := os.Getenv("ACD_ACTORS_FILE")
	if actorsFile == "" {
		return errors.New("ACD_ACTORS_FILE is required")
	}
	auth, err := acdauth.Load(actorsFile)
	if err != nil {
		return err
	}
	mcpHandler := acdmcp.Handler(store, auth, log)
	handler := acdhttp.New(store, auth, log, mcpHandler).Handler()
	addr := env("ACD_ADDR", "127.0.0.1:8090")
	server := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("acd listening", "addr", addr, "version", version)
		errCh <- server.ListenAndServe()
	}()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-signals:
		log.Info("shutdown signal", "signal", sig.String())
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
	timeout := 10 * time.Second
	if raw := os.Getenv("ACD_SHUTDOWN_TIMEOUT"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			timeout = parsed
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		return err
	}
	return nil
}

func migrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := logger()
	ctx := context.Background()
	pool, _, err := connect(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := core.Migrate(ctx, pool); err != nil {
		return err
	}
	version, err := core.SchemaVersion(ctx, pool)
	if err != nil {
		return err
	}
	fmt.Printf("schema version %d\n", version)
	return nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(value string) error {
	*s = append(*s, value)
	return nil
}

func spaceCommand(args []string) error {
	if len(args) == 0 || args[0] != "create" {
		return usageError("space create is required")
	}
	fs := flag.NewFlagSet("space create", flag.ContinueOnError)
	name := fs.String("name", "", "display name")
	mode := fs.String("mode", "free", "free or fixed")
	actor := fs.String("actor", "", "owner actor id")
	requestID := fs.String("request-id", "", "idempotency key")
	var folders stringList
	fs.Var(&folders, "folder", "fixed folder (repeatable)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *name == "" || *actor == "" {
		return usageError("--name and --actor are required")
	}
	if *requestID == "" {
		*requestID = "cli-" + randomID()
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	space, err := store.CreateSpace(ctx, core.Principal{ID: *actor, CreateSpace: true}, core.SpaceInput{
		RequestID: *requestID, Name: *name, Mode: *mode, Folders: folders,
	})
	if err != nil {
		return err
	}
	return printJSON(space)
}

func grantCommand(args []string) error {
	fs := flag.NewFlagSet("grant", flag.ContinueOnError)
	space := fs.String("space", "", "space id")
	actor := fs.String("actor", "", "actor id")
	role := fs.String("role", "reader", "reader, writer or owner")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *space == "" || *actor == "" {
		return usageError("--space and --actor are required")
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.GrantRole(ctx, *space, *actor, core.Role(*role)); err != nil {
		return err
	}
	fmt.Println("granted")
	return nil
}

func revokeCommand(args []string) error {
	fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
	space := fs.String("space", "", "space id")
	actor := fs.String("actor", "", "actor id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *space == "" || *actor == "" {
		return usageError("--space and --actor are required")
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.RevokeGrant(ctx, *space, *actor); err != nil {
		return err
	}
	fmt.Println("revoked")
	return nil
}

func gcCommand(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "actually delete unreferenced blobs")
	grace := fs.Duration("grace", 7*24*time.Hour, "minimum age before reclaim")
	limit := fs.Int("limit", 1000, "maximum candidates")
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	report, err := store.GC(ctx, core.GCInput{DryRun: !*apply, Grace: *grace, Limit: *limit})
	if err != nil {
		return err
	}
	return printJSON(report)
}

func reindexCommand(args []string) error {
	fs := flag.NewFlagSet("reindex", flag.ContinueOnError)
	space := fs.String("space", "", "optional space id")
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	report, err := store.Reindex(ctx, *space)
	if err != nil {
		return err
	}
	return printJSON(report)
}

func inspectCommand(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	report, err := store.Inspect(ctx)
	if err != nil {
		return err
	}
	return printJSON(report)
}

func verifyCommand(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	space := fs.String("space", "", "optional space id")
	full := fs.Bool("full", false, "verify every historical version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	log := logger()
	ctx := context.Background()
	pool, store, err := openStore(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()
	report, err := store.Verify(ctx, *space, *full)
	if err != nil {
		return err
	}
	if err := printJSON(report); err != nil {
		return err
	}
	if report.Failed > 0 {
		return fmt.Errorf("%d verification failures", report.Failed)
	}
	return nil
}

func printJSON(value any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(value)
}

func randomID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(raw[:])
}
