package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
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
	// free replaces freeRoom; nil keeps it.
	free func(dir string) (int64, error)
	// logWait is store.Options.LogWait.
	logWait time.Duration
	// every replaces reportEvery in a removal; 0 keeps it.
	every time.Duration
}

// reportEvery is how often a count and a removal say how far they have come:
// often enough to tell slow from stuck.
const reportEvery = 30 * time.Second

// clearStages are what a removal says as each stage of ClearDeleted begins.
var clearStages = map[store.ClearStage]string{
	store.ClearIndex:  "optimizing the full-text index of releases; nothing is reported until it ends",
	store.ClearLog:    "emptying the -wal of the database",
	store.ClearVacuum: "rewriting the database with VACUUM; nothing is reported until it ends",
}

// runBanned counts, or with -remove-banned removes, the banned torrents of
// the database and the seed directory of cfg, and logs the counts alone.
// Before the first delete it says what it is to delete from both, and after
// an error what it did delete. A removal from a database then clears the
// deleted names from its files, and deletes nothing without the free room
// that takes, or while a reader holds the -wal.
func runBanned(ctx context.Context, cfg bannedConfig, log *slog.Logger) error {
	if cfg.remove && cfg.seeds != "" {
		// An error here comes back from the removal, which goes on past it.
		n, _ := sniff.BannedSeeds(cfg.seeds, false)
		log.Info("to be removed from the seed directory, info and data, for good", "torrents", n)
	}
	switch {
	case cfg.db == "":
		return runBannedSeeds(cfg, log)
	case cfg.remove:
		return removeBanned(ctx, cfg, log)
	}
	counts, err := countBannedStore(ctx, cfg.db, log)
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	log.Info("banned in the database", append(removedAttrs(counts), "probed", counts.Probed, "downloaded", counts.Downloaded)...)
	if cfg.seeds == "" {
		return nil
	}
	return runBannedSeeds(cfg, log)
}

// removeBanned is runBanned for a removal from a database, past the plan of
// the seed directory. It deletes nothing of the seed directory unless the
// database's part succeeded whole, and clears the database last, which takes
// as long as the database is large.
func removeBanned(ctx context.Context, cfg bannedConfig, log *slog.Logger) error {
	kept := func(err error) error {
		if cfg.seeds != "" {
			log.Info("nothing removed from the seed directory")
		}
		return fmt.Errorf("database: %w", err)
	}
	// Opening for writing would create a database that is not there.
	if _, err := os.Stat(cfg.db); errors.Is(err, fs.ErrNotExist) {
		return kept(err)
	}
	db, err := database.Open(ctx, cfg.db, database.Options{Service: "sniffarr", Log: log})
	if err != nil {
		return kept(err)
	}
	defer db.Close()
	s, err := store.New(ctx, db, store.Options{LogWait: cfg.logWait})
	if err != nil {
		return kept(err)
	}
	if cfg.free == nil {
		cfg.free = freeRoom
	}
	log.Info("emptying the -wal of the database; its readers are waited for", "up_to", cmp.Or(cfg.logWait, store.DefaultLogWait))
	if err := s.EmptyLog(ctx); err != nil {
		return kept(fmt.Errorf("nothing deleted: %w", err))
	}
	room, err := roomToDelete(ctx, cfg, s, log)
	if err != nil {
		return kept(fmt.Errorf("nothing deleted: %w", err))
	}
	if err := removeRows(ctx, s, room, cmp.Or(cfg.every, reportEvery), log); err != nil {
		return kept(fmt.Errorf("run -remove-banned again to finish: %w", err))
	}
	var seeds error
	if cfg.seeds != "" {
		seeds = runBannedSeeds(cfg, log)
	}
	return errors.Join(seeds, clearDeleted(ctx, cfg, s, log))
}

// removeRows runs RemoveBanned and says how far it has come, what it is to
// delete and what it did.
func removeRows(ctx context.Context, s *store.Store, room func() error, every time.Duration, log *slog.Logger) error {
	log.Info("reading every stored name, also after a removal that was cut short: what that one found may be banned no longer")
	var progress store.BannedProgress
	stop := repeat(every, func() { logProgress(log, &progress) })
	defer func() { stop() }()
	counts, err := s.RemoveBanned(ctx, time.Now(), func(c store.BannedCounts) {
		stop()
		logRead(log, &progress)
		log.Info("to be removed from the database, journal entries included, for good", removedAttrs(c)...)
		if c != (store.BannedCounts{}) {
			log.Info("deleting from the database")
			stop = repeat(every, func() {
				log.Info("deleting what is banned", "done", progress.Deleted.Load(), "of", progress.Deletions.Load())
			})
		}
	}, room, &progress)
	stop()
	if err == nil || counts != (store.BannedCounts{}) {
		log.Info("removed from the database", removedAttrs(counts)...)
	}
	return err
}

// repeat calls say every interval until the function it returns is called,
// after which say is not running and is not called again.
func repeat(every time.Duration, say func()) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				say()
			}
		}
	})
	return sync.OnceFunc(func() {
		close(done)
		wg.Wait()
	})
}

func logProgress(log *slog.Logger, p *store.BannedProgress) {
	stored, read, counted := p.Stored.Load(), p.Read.Load(), p.Counted.Load()
	switch {
	case counted > 0:
		log.Info("counting what is stored of the banned torrents", "counted", counted, "torrents", p.Torrents.Load())
	case stored == 0 && read == 0:
		log.Info("counting the stored names, to say how many there are to read")
	default:
		log.Info("reading the stored names", "read", read, "of", stored, "torrents", p.Torrents.Load())
	}
}

// logRead says what the reading that has ended went through.
func logRead(log *slog.Logger, p *store.BannedProgress) {
	log.Info("read the stored names", "read", p.Read.Load(), "of", p.Stored.Load(), "torrents", p.Torrents.Load())
}

// roomToDelete fails unless the free room of ClearNeed is there, before
// anything is deleted. The function it returns fails once half of what is
// needed beside the database is all that is left: a full disk would keep the
// next run from emptying the -wal.
func roomToDelete(ctx context.Context, cfg bannedConfig, s *store.Store, log *slog.Logger) (func() error, error) {
	beside, temp, err := s.ClearNeed(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := databaseDir(cfg.db)
	if err != nil {
		return nil, err
	}
	return func() error {
		n, err := cfg.free(dir)
		if err == nil && n < beside/2 {
			err = fmt.Errorf("%w: %d bytes in %s", store.ErrNoRoom, n, dir)
		}
		return err
	}, checkRoom(dir, beside, temp, cfg.free, log)
}

// roomToClear fails unless the free room of ClearMinimum is there. It asks
// without the spare of roomToDelete, which the deletion may have taken. The
// function it returns is the room ClearDeleted asks for before VACUUM.
func roomToClear(ctx context.Context, cfg bannedConfig, s *store.Store, log *slog.Logger) (func(beside, temp int64) error, error) {
	beside, temp, err := s.ClearMinimum(ctx)
	if err != nil {
		return nil, err
	}
	dir, err := databaseDir(cfg.db)
	if err != nil {
		return nil, err
	}
	room := func(beside, temp int64) error { return checkRoom(dir, beside, temp, cfg.free, log) }
	return room, room(beside, temp)
}

// clearDeleted runs ClearDeleted and says what it left of the deleted words
// in the full-text index. A reader that came during the removal does not stop
// it while there is room for the -wal it keeps.
func clearDeleted(ctx context.Context, cfg bannedConfig, s *store.Store, log *slog.Logger) error {
	log.Info("clearing the deleted names from the database; other writes wait meanwhile")
	start := time.Now()
	tombstones, err := clearWithRoom(ctx, cfg, s, log)
	if err == nil || errors.Is(err, store.ErrLogHeld) {
		log.Info("tombstones left in the full-text index", "tombstones", tombstones, "took", time.Since(start))
	}
	if err != nil {
		return fmt.Errorf("clear the deleted names, run -remove-banned again: %w", err)
	}
	return nil
}

func clearWithRoom(ctx context.Context, cfg bannedConfig, s *store.Store, log *slog.Logger) (int64, error) {
	log.Info("emptying the -wal of the database; its readers are waited for", "up_to", cmp.Or(cfg.logWait, store.DefaultLogWait))
	held := s.EmptyLog(ctx)
	if held != nil && !errors.Is(held, store.ErrLogHeld) {
		return 0, held
	}
	room, err := roomToClear(ctx, cfg, s, log)
	switch {
	case err != nil && held != nil:
		return 0, fmt.Errorf("%w: %w", err, held)
	case err != nil:
		return 0, err
	}
	return s.ClearDeleted(ctx, func(stage store.ClearStage) { log.Info(clearStages[stage]) }, room)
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
	return []any{"torrents", c.Torrents, "releases", c.Releases, "listings", c.Listings, "events", c.Events, "journal", c.Journal,
		"searches", c.Searches, "matches", c.Matches}
}

// countBannedStore runs CountBanned and says how far it has come.
func countBannedStore(ctx context.Context, path string, log *slog.Logger) (store.BannedCounts, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return store.BannedCounts{}, err
	}
	log.Info("reading every stored name")
	var progress store.BannedProgress
	stop := repeat(reportEvery, func() { logProgress(log, &progress) })
	defer stop()
	counts, err := store.CountBanned(ctx, path, &progress)
	stop()
	if err == nil {
		logRead(log, &progress)
	}
	return counts, err
}
