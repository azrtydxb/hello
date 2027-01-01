package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/azrtydxb/hello/internal/migrate"
)

// printStatus writes `hello-control migrate status`: one line per momo
// migration, "<version> <state> <name>" (Engine.Status), after a note when
// the database is a goose one the next `migrate up` takes over.
func printStatus(w io.Writer, rep *migrate.Report) {
	if rep.Goose > 0 && !rep.TakenOver {
		_, _ = fmt.Fprintf(w, "goose schema at %05d: the next migrate up takes it over (the frozen goose migrations, then %s is recorded as applied)\n",
			rep.Goose, migrate.TakeoverName)
	}
	for _, v := range rep.Versions {
		_, _ = fmt.Fprintf(w, "%s %-8s %s\n", v.Version, v.State, v.Name)
	}
}

// databasePoll is how often migrateOnStart tries a database that does not
// answer yet. A variable so the test does not wait.
var databasePoll = 2 * time.Second

// migrateOnStart waits until the database answers and applies the pending
// migrations (HELLO_MIGRATE_ON_START). A database that is still starting is
// waited for until ctx ends; a migration that fails is the caller's error, so
// the service exits instead of serving on an old schema.
func migrateOnStart(ctx context.Context, db *sql.DB, log *slog.Logger) error {
	if err := awaitDatabase(ctx, db.PingContext, log); err != nil {
		return err
	}
	n, err := migrate.Up(ctx, db)
	if err != nil {
		return err
	}
	log.Info("migrations applied", "count", n)
	return nil
}

// awaitDatabase calls ping until it succeeds or ctx ends.
func awaitDatabase(ctx context.Context, ping func(context.Context) error, log *slog.Logger) error {
	for {
		pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := ping(pctx)
		cancel()
		if err == nil {
			return nil
		}
		log.Info("waiting for the database", "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(databasePoll):
		}
	}
}
