package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"github.com/agentclouddrive/agent-clouddrive/internal/acdmigrate"
)

func migrateLibraryCommand(args []string) error {
	fs := flag.NewFlagSet("migrate-library", flag.ContinueOnError)
	apply := fs.Bool("apply", false, "write the migration (default is a dry-run)")
	verify := fs.Bool("verify", false, "verify an applied migration against the source")
	resume := fs.Bool("resume", false, "resume an interrupted apply (same as --apply)")
	source := fs.String("source-schema", "acd_library", "prototype schema to read")
	actors := fs.String("actors-file", "", "old actors JSON file used to derive grants")
	reportPath := fs.String("report", "", "optional path for the JSON report")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *apply && *verify {
		return fmt.Errorf("--apply and --verify are mutually exclusive")
	}
	log := logger()
	ctx := context.Background()
	pool, blobs, err := connect(ctx, log)
	if err != nil {
		return err
	}
	defer pool.Close()

	report, runErr := acdmigrate.Run(ctx, pool, blobs, acdmigrate.Options{
		Apply: *apply, Verify: *verify, Resume: *resume,
		SourceSchema: *source, ActorsFile: *actors,
	})
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if _, err := os.Stdout.Write(encoded); err != nil {
		return err
	}
	if *reportPath != "" {
		if err := os.WriteFile(*reportPath, encoded, 0o600); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}
	return runErr
}
