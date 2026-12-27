// Command sniffarr is a private classification database of BitTorrent
// torrents discovered on the DHT. Its components are switched on by flags:
// -api serves the store, -ui the web UI, -sniff walks the DHT and -fetch
// fetches metadata; the clients reach an API in the same process over
// memconn and one elsewhere at SNIFFARR_URL. It runs until SIGINT or SIGTERM
// and is configured by flags and environment variables; see the README. Alone,
// -wait-api exits once the API at SNIFFARR_URL serves this release, and
// -count-banned and -remove-banned count or delete what is stored and seeded
// of torrents whose names advertise child sexual abuse material.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"go.uber.org/fx"

	"sarak.sh/mikluko/libarr/cli"
	"sarak.sh/mikluko/libarr/version"
	"sarak.sh/mikluko/sniffarr/internal/app"
	"sarak.sh/mikluko/sniffarr/internal/app/api"
	"sarak.sh/mikluko/sniffarr/internal/app/broker"
	"sarak.sh/mikluko/sniffarr/internal/app/client"
	"sarak.sh/mikluko/sniffarr/internal/app/db"
	"sarak.sh/mikluko/sniffarr/internal/app/dht"
	"sarak.sh/mikluko/sniffarr/internal/app/fetch"
	"sarak.sh/mikluko/sniffarr/internal/app/peers"
	"sarak.sh/mikluko/sniffarr/internal/app/sniff"
	"sarak.sh/mikluko/sniffarr/internal/app/ui"
	"sarak.sh/mikluko/sniffarr/internal/waitapi"
)

func main() {
	cli.Main(func() (config, error) { return load(os.Args[1:], os.LookupEnv, os.Stderr) }, run)
}

// options is the fx graph of the components cfg switches on.
func options(cfg config, log *slog.Logger) []fx.Option {
	opts := []fx.Option{fx.Supply(log), app.Logging, app.Telemetry, fx.StartTimeout(startTimeout(cfg.on))}
	if cfg.pprof != "" {
		opts = append(opts, app.Profiling(cfg.pprof))
	}
	if cfg.on.api {
		opts = append(opts, fx.Supply(cfg.db, cfg.api, cfg.broker), db.Module, broker.Module, api.Module)
	}
	if cfg.on.clients() {
		opts = append(opts, fx.Supply(cfg.client), client.Module)
	}
	if cfg.on.ui {
		opts = append(opts, fx.Supply(cfg.ui), ui.Module)
	}
	if cfg.on.dht() {
		opts = append(opts, fx.Supply(cfg.dht), dht.Module, peers.Module)
	}
	if cfg.on.sniff {
		opts = append(opts, fx.Supply(cfg.sniff), sniff.Module)
	}
	if cfg.on.fetch {
		opts = append(opts, fx.Supply(cfg.fetch), fetch.Module)
	}
	return opts
}

// startTimeout is fx's default, with -api plus broker.RecoveryBudget.
func startTimeout(on components) time.Duration {
	if on.api {
		return fx.DefaultTimeout + broker.RecoveryBudget
	}
	return fx.DefaultTimeout
}

// run starts the components and stops them when ctx ends or one of them
// fails.
func run(ctx context.Context, cfg config, log *slog.Logger) error {
	build := version.Get()
	log.Info("sniffarr", "version", build.Version, "commit", build.Commit, "built", build.Built)
	if cfg.banned.count || cfg.banned.remove {
		return runBanned(ctx, cfg.banned, log)
	}
	if cfg.waitAPI {
		return waitapi.Run(ctx, &http.Client{Timeout: waitapi.Interval}, cfg.client.URL, build.Server("sniffarr"), waitapi.Interval, log)
	}
	opts := options(cfg, log)
	var b *broker.Broker
	if cfg.on.api {
		opts = append(opts, fx.Populate(&b))
	}
	a := fx.New(opts...)
	if err := a.Err(); err != nil {
		return err
	}
	start, cancel := context.WithTimeout(ctx, a.StartTimeout())
	defer cancel()
	if err := a.Start(start); err != nil {
		return err
	}
	var failed error
	select {
	case <-ctx.Done():
	case sig := <-a.Wait():
		if sig.ExitCode != 0 {
			failed = fmt.Errorf("a component failed: exit code %d", sig.ExitCode)
		}
	}
	if err := stop(ctx, a, b); err != nil {
		return err
	}
	return failed
}

// stop stops a within its stop timeout and then closes b, which may be nil:
// fx runs no stop hook past the timeout, the broker's among them.
func stop(ctx context.Context, a *fx.App, b *broker.Broker) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.StopTimeout())
	defer cancel()
	defer b.Close()
	return a.Stop(ctx)
}
