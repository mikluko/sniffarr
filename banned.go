package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"time"

	"sarak.sh/mikluko/libarr/database"
	"sarak.sh/mikluko/sniffarr/internal/sniff"
	"sarak.sh/mikluko/sniffarr/internal/store"
)

// bannedConfig is -count-banned and -remove-banned: where to look for torrents
// whose names advertise child sexual abuse material.
type bannedConfig struct {
	count, remove bool
	// db is SNIFFARR_DB and seeds -probe-dir; either may be empty.
	db, seeds string
}

// runBanned counts, or with -remove-banned removes, the banned torrents of
// the database and the seed directory of cfg, and logs the counts alone.
// Before the first delete it says what it is to delete from both, and after
// an error what it did delete.
func runBanned(ctx context.Context, cfg bannedConfig, log *slog.Logger) error {
	if cfg.remove && cfg.seeds != "" {
		// An error here comes back from the removal, which goes on past it.
		n, _ := sniff.BannedSeeds(cfg.seeds, false)
		log.Info("to be removed from the seed directory, info and data, for good", "torrents", n)
	}
	if cfg.db != "" {
		counts, err := bannedStore(ctx, cfg, log)
		switch {
		case cfg.remove && (err == nil || counts != store.BannedCounts{}):
			log.Info("removed from the database", removedAttrs(counts)...)
		case err == nil:
			log.Info("banned in the database", append(removedAttrs(counts), "probed", counts.Probed, "downloaded", counts.Downloaded)...)
		}
		if err != nil {
			if cfg.remove && cfg.seeds != "" {
				log.Info("nothing removed from the seed directory")
			}
			return fmt.Errorf("database: %w", err)
		}
	}
	if cfg.seeds == "" {
		return nil
	}
	return runBannedSeeds(cfg, log)
}

// runBannedSeeds is runBanned for the seed directory alone, past its plan.
func runBannedSeeds(cfg bannedConfig, log *slog.Logger) error {
	n, err := sniff.BannedSeeds(cfg.seeds, cfg.remove)
	switch {
	case cfg.remove && (err == nil || n > 0):
		log.Info("removed from the seed directory", "torrents", n)
	case err == nil:
		log.Info("banned in the seed directory", "torrents", n)
	}
	if err != nil {
		return fmt.Errorf("seed directory: %w", err)
	}
	return nil
}

// removedAttrs are the counts of what a removal deletes.
func removedAttrs(c store.BannedCounts) []any {
	return []any{"torrents", c.Torrents, "releases", c.Releases, "listings", c.Listings, "events", c.Events, "journal", c.Journal}
}

func bannedStore(ctx context.Context, cfg bannedConfig, log *slog.Logger) (store.BannedCounts, error) {
	var counts store.BannedCounts
	// Opening for writing would create a database that is not there.
	if _, err := os.Stat(cfg.db); errors.Is(err, fs.ErrNotExist) {
		return counts, err
	}
	if !cfg.remove {
		return store.CountBanned(ctx, cfg.db)
	}
	db, err := database.Open(ctx, cfg.db, database.Options{Service: "sniffarr", Log: log})
	if err != nil {
		return counts, err
	}
	defer db.Close()
	s, err := store.New(ctx, db, store.Options{})
	if err != nil {
		return counts, err
	}
	return s.RemoveBanned(ctx, time.Now(), func(c store.BannedCounts) {
		log.Info("to be removed from the database, journal entries included, for good", removedAttrs(c)...)
	})
}
