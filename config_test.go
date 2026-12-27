package main

import (
	"io"
	"log/slog"
	"net/url"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/require"

	libtmdb "sarak.sh/mikluko/libarr/tmdb"
	"sarak.sh/mikluko/sniffarr/internal/app/api"
	"sarak.sh/mikluko/sniffarr/internal/app/broker"
	"sarak.sh/mikluko/sniffarr/internal/app/client"
	"sarak.sh/mikluko/sniffarr/internal/app/db"
	"sarak.sh/mikluko/sniffarr/internal/app/dht"
	"sarak.sh/mikluko/sniffarr/internal/app/fetch"
	"sarak.sh/mikluko/sniffarr/internal/app/sniff"
	"sarak.sh/mikluko/sniffarr/internal/app/ui"
	"sarak.sh/mikluko/sniffarr/internal/audio"
	"sarak.sh/mikluko/sniffarr/internal/classify"
	"sarak.sh/mikluko/sniffarr/internal/ingest"
	"sarak.sh/mikluko/sniffarr/internal/orders"
	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/search"
	sniffer "sarak.sh/mikluko/sniffarr/internal/sniff"
	"sarak.sh/mikluko/sniffarr/internal/sources"
	"sarak.sh/mikluko/sniffarr/internal/store"
	"sarak.sh/mikluko/sniffarr/internal/stun"
	"sarak.sh/mikluko/sniffarr/internal/tmdb"
	"sarak.sh/mikluko/sniffarr/internal/version"
)

// env is a lookup over kv pairs.
func env(kv ...string) func(string) (string, bool) {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

// defaultNetwork is the DHT node's configuration from the flags' defaults,
// passive unless -sniff is on.
func defaultNetwork(passive bool) sniffer.NetworkConfig {
	return sniffer.NetworkConfig{
		Port:         sniffer.DefaultPort,
		Passive:      passive,
		Rate:         sniffer.DefaultRate,
		Fetchers:     sniffer.DefaultFetchers,
		PeerWait:     sniffer.DefaultPeerWait,
		MinPeers:     sniffer.DefaultMinPeers,
		FetchTimeout: sniffer.DefaultFetchTimeout,
	}
}

func TestLoadComponents(t *testing.T) {
	apiEnv := []string{"SNIFFARR_DB", "/data/sniffarr.db"}
	tests := []struct {
		name string
		args []string
		env  []string
		want func(*testing.T, config)
		err  string
	}{
		{name: "nothing on", err: "-api, -ui, -sniff and -fetch are all off: nothing to do"},
		{name: "api alone", args: []string{"-api"}, env: apiEnv, want: func(t *testing.T, c config) {
			require.Equal(t, components{api: true}, c.on)
			require.Equal(t, "/data/sniffarr.db", c.db.Path)
			require.Equal(t, ":8080", c.api.Addr)
			require.Equal(t, broker.Config{Dir: "/data/nats"}, c.broker)
			require.Equal(t, client.Config{}, c.client, "clients would reach this process")
			require.Equal(t, ui.Config{}, c.ui, "the UI's variables are not read")
			require.Equal(t, slog.LevelInfo, c.logLevel)
		}},
		{name: "api and ui in one process", args: []string{"-api", "-ui"}, env: apiEnv, want: func(t *testing.T, c config) {
			require.Equal(t, components{api: true, ui: true}, c.on)
			require.Nil(t, c.client.URL, "memconn")
			require.Equal(t, ui.Config{Addr: defaultUIAddr, Languages: []string{"en"}}, c.ui)
		}},
		{name: "api with a URL", args: []string{"-api", "-ui"}, env: append(apiEnv, "SNIFFARR_URL", "http://api:8080"), err: "SNIFFARR_URL is set, but -api serves the API in this process: unset it"},
		{name: "ui alone", args: []string{"-ui"}, env: []string{"SNIFFARR_URL", "http://api:8080", "SNIFFARR_UI_ADDR", ":9001", "SNIFFARR_OIDC_ISSUER", "https://id.example.com", "SNIFFARR_SEERR_URL", "https://seerr.example.com", "SNIFFARR_AUDIO_LANGUAGES", "xx", "SNIFFARR_UI_LANGUAGES", "ru,en"},
			want: func(t *testing.T, c config) {
				require.Equal(t, client.Config{URL: &url.URL{Scheme: "http", Host: "api:8080"}}, c.client)
				require.Equal(t, ui.Config{Addr: ":9001", OIDCIssuer: "https://id.example.com", SeerrURL: "https://seerr.example.com", Languages: []string{"ru", "en"}}, c.ui)
				require.Equal(t, api.Config{}, c.api, "the API's variables are not read, the unknown audio language among them")
				require.Equal(t, db.Config{}, c.db)
				require.Equal(t, broker.Config{}, c.broker)
			}},
		{name: "ui with Radarr and Sonarr", args: []string{"-ui"}, env: []string{"SNIFFARR_URL", "http://api:8080", "SNIFFARR_RADARR_URL", "https://radarr.example.com", "SNIFFARR_SONARR_URL", "https://example.com/sonarr/"},
			want: func(t *testing.T, c config) {
				require.Equal(t, ui.Config{Addr: defaultUIAddr, Languages: []string{"en"}, RadarrURL: "https://radarr.example.com", SonarrURL: "https://example.com/sonarr/"}, c.ui, "no API key: the UI only links them")
			}},
		{name: "ui with a Sonarr that is not a URL", args: []string{"-ui"}, env: []string{"SNIFFARR_URL", "http://api:8080", "SNIFFARR_SONARR_URL", "sonarr:8989"},
			err: "SNIFFARR_SONARR_URL: want an http or https URL"},
		{name: "ui with a language it has no messages in", args: []string{"-ui"}, env: []string{"SNIFFARR_URL", "http://api:8080", "SNIFFARR_UI_LANGUAGES", "en,de"},
			err: `SNIFFARR_UI_LANGUAGES: de has no messages; en, ru do`},
		{name: "ui with no language", args: []string{"-ui"}, env: []string{"SNIFFARR_URL", "http://api:8080", "SNIFFARR_UI_LANGUAGES", ""},
			err: `SNIFFARR_UI_LANGUAGES: names no language; en, ru have messages`},
		{name: "ui with a C locale", args: []string{"-ui"}, env: []string{"SNIFFARR_URL", "http://api:8080", "SNIFFARR_UI_LANGUAGES", "C,ru"},
			want: func(t *testing.T, c config) {
				require.Equal(t, []string{"en", "ru"}, c.ui.Languages)
			}},
		{name: "ui without a URL", args: []string{"-ui"}, err: "SNIFFARR_URL is not set"},
		{name: "sniff and fetch", args: []string{"-sniff", "-fetch"}, env: []string{"SNIFFARR_URL", "https://api.example.com"}, want: func(t *testing.T, c config) {
			require.Equal(t, components{sniff: true, fetch: true}, c.on)
			require.Equal(t, dht.Config{Network: defaultNetwork(false), STUN: stun.DefaultServer}, c.dht, "a discovering node is not passive")
			require.Equal(t, sniff.Config{Walkers: sniffer.DefaultWalkers}, c.sniff)
			require.Equal(t, fetch.Config{Workers: sniffer.DefaultFetchers}, c.fetch)
			require.Equal(t, client.Config{URL: &url.URL{Scheme: "https", Host: "api.example.com"}}, c.client)
		}},
		{name: "fetch alone", args: []string{"-fetch", "-port", "0", "-fetchers", "100", "-upnp"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			want := defaultNetwork(true)
			want.Port, want.Fetchers, want.UPnP = 0, 100, true
			require.Equal(t, dht.Config{Network: want, STUN: stun.DefaultServer}, c.dht, "a node that does not discover is passive")
			require.Equal(t, fetch.Config{Workers: 100}, c.fetch)
		}},
		{name: "port with an offset", args: []string{"-fetch", "-port", "30070", "-port-offset", "2"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			require.Equal(t, 30072, c.dht.Network.Port, "a StatefulSet pod's index added to the port")
		}},
		{name: "fetch with probes", args: []string{"-fetch", "-probe", "-probe-dir", "/var/lib/sniffarr", "-probers", "2", "-probe-timeout", "5m", "-seed-max-size", "50GiB", "-seed-max-age", "72h", "-seed-idle", "5m"},
			env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
				require.Equal(t, sniffer.SeederConfig{Dir: "/var/lib/sniffarr", MaxBytes: 50 << 30, MaxAge: 72 * time.Hour, Idle: 5 * time.Minute}, c.dht.Network.Seed)
				require.False(t, c.dht.TempSeed)
				require.Equal(t, fetch.Config{Workers: sniffer.DefaultFetchers, Probe: true, Probers: 2, ProbeTimeout: 5 * time.Minute}, c.fetch)
			}},
		{name: "probe defaults", args: []string{"-fetch", "-probe"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			require.Equal(t, sniffer.SeederConfig{MaxBytes: sniffer.DefaultSeedMaxBytes, MaxAge: sniffer.DefaultSeedMaxAge, Idle: sniffer.DefaultSeedIdle}, c.dht.Network.Seed)
			require.True(t, c.dht.TempSeed, "no -probe-dir: a temporary directory")
			require.Equal(t, fetch.Config{Workers: sniffer.DefaultFetchers, Probe: true, Probers: sniffer.DefaultProbers, ProbeTimeout: sniffer.DefaultProbeTimeout}, c.fetch)
		}},
		{name: "probes off", args: []string{"-fetch", "-sniff"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			require.Equal(t, sniffer.SeederConfig{}, c.dht.Network.Seed)
			require.False(t, c.dht.TempSeed)
			require.False(t, c.fetch.Probe)
		}},
		{name: "probe dir without probe", args: []string{"-fetch", "-probe-dir", "/var/lib/sniffarr"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, err: "-probe-dir: probes are off without -probe"},
		{name: "probers without probe", args: []string{"-fetch", "-probers", "2"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, err: "-probers: probes are off without -probe"},
		{name: "seed age without probe", args: []string{"-fetch", "-seed-max-age", "0s"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, err: "-seed-max-age: probes are off without -probe"},
		{name: "seed idle without probe", args: []string{"-fetch", "-seed-idle", "5m"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, err: "-seed-idle: probes are off without -probe"},
		{name: "probe dir without fetch", args: []string{"-sniff", "-probe", "-probe-dir", "/var/lib/sniffarr"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, err: "-probe-dir: probes are taken by -fetch, which is off"},
		{name: "probe without fetch", args: []string{"-sniff", "-probe"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			require.Equal(t, sniffer.SeederConfig{}, c.dht.Network.Seed, "a node that does not fetch seeds nothing")
			require.False(t, c.dht.TempSeed)
		}},
		{name: "seed size in decimal units", args: []string{"-fetch", "-probe", "-seed-max-size", "10GB"}, err: `invalid value "10GB" for flag -seed-max-size`},
		{name: "zero probers", args: []string{"-fetch", "-probe", "-probers", "0"}, err: "-probers: want a positive integer"},
		{name: "zero seed age", args: []string{"-fetch", "-probe", "-seed-max-age", "0s"}, err: "-probe-timeout, -seed-max-age and -seed-idle: want positive durations"},
		{name: "zero seed idle", args: []string{"-fetch", "-probe", "-seed-idle", "0s"}, err: "-probe-timeout, -seed-max-age and -seed-idle: want positive durations"},
		{name: "api with probes", args: []string{"-api", "-probe"}, env: apiEnv, want: func(t *testing.T, c config) {
			require.True(t, c.api.Probes)
		}},
		{name: "api without probes", args: []string{"-api"}, env: apiEnv, want: func(t *testing.T, c config) {
			require.False(t, c.api.Probes)
		}},
		{name: "sniff with another STUN server", args: []string{"-sniff", "-stun", "stun.example.net:3478"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			require.Equal(t, dht.Config{Network: defaultNetwork(false), STUN: "stun.example.net:3478"}, c.dht)
		}},
		{name: "sniff without STUN", args: []string{"-sniff", "-stun", ""}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			require.Equal(t, dht.Config{Network: defaultNetwork(false)}, c.dht, "an empty -stun asks no server")
		}},
		{name: "sniff without a URL", args: []string{"-sniff"}, err: "SNIFFARR_URL is not set"},
		{name: "bad scheme", args: []string{"-fetch"}, env: []string{"SNIFFARR_URL", "api:8080"}, err: "SNIFFARR_URL: want an http or https URL"},
		{name: "everything in one process", args: []string{"-api", "-ui", "-sniff", "-fetch"}, env: apiEnv, want: func(t *testing.T, c config) {
			require.Equal(t, components{api: true, ui: true, sniff: true, fetch: true}, c.on)
			require.Nil(t, c.client.URL)
			require.False(t, c.dht.Network.Passive)
		}},
		{name: "level from the flag", args: []string{"-api", "-log-level", "warn"}, env: append(apiEnv, "SNIFFARR_LOG_LEVEL", "debug"), want: func(t *testing.T, c config) {
			require.Equal(t, slog.LevelWarn, c.logLevel, "the flag wins")
		}},
		{name: "level from the environment", args: []string{"-api"}, env: append(apiEnv, "SNIFFARR_LOG_LEVEL", "debug"), want: func(t *testing.T, c config) {
			require.Equal(t, slog.LevelDebug, c.logLevel)
		}},
		{name: "unknown level in the environment", args: []string{"-api"}, env: append(apiEnv, "SNIFFARR_LOG_LEVEL", "loud"), err: "SNIFFARR_LOG_LEVEL: want debug, info, warn or error"},
		{name: "unknown level flag", args: []string{"-api", "-log-level", "loud"}, env: apiEnv, err: `invalid value "loud" for flag -log-level`},
		{name: "wait for the API", args: []string{"-wait-api"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, want: func(t *testing.T, c config) {
			require.True(t, c.waitAPI)
			require.Equal(t, components{}, c.on)
			require.Equal(t, client.Config{URL: &url.URL{Scheme: "http", Host: "api:8080"}}, c.client)
		}},
		{name: "wait for the API without a URL", args: []string{"-wait-api"}, err: "SNIFFARR_URL is not set"},
		{name: "wait for the API at a bad URL", args: []string{"-wait-api"}, env: []string{"SNIFFARR_URL", "api:8080"}, err: "SNIFFARR_URL: want an http or https URL"},
		{name: "wait for the API with a component", args: []string{"-wait-api", "-ui"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, err: "-wait-api runs alone: drop -api, -ui, -sniff, -fetch and -probe"},
		{name: "wait for the API with the API", args: []string{"-wait-api", "-api"}, env: apiEnv, err: "-wait-api runs alone"},
		{name: "wait for the API with probes", args: []string{"-wait-api", "-probe"}, env: []string{"SNIFFARR_URL", "http://api:8080"}, err: "-wait-api runs alone"},
		{name: "count the banned", args: []string{"-count-banned"}, env: apiEnv, want: func(t *testing.T, c config) {
			require.True(t, c.banned.count)
			require.False(t, c.banned.remove)
			require.Equal(t, apiEnv[1], c.banned.db)
		}},
		{name: "remove the banned of a seed directory", args: []string{"-remove-banned", "-probe-dir", "/seeds/a"}, want: func(t *testing.T, c config) {
			require.True(t, c.banned.remove)
			require.Equal(t, "/seeds/a", c.banned.seeds)
		}},
		{name: "count the banned of nothing", args: []string{"-count-banned"}, err: "set SNIFFARR_DB, -probe-dir or both"},
		{name: "count and remove the banned", args: []string{"-count-banned", "-remove-banned"}, env: apiEnv, err: "want one"},
		{name: "count the banned with a component", args: []string{"-count-banned", "-api"}, env: apiEnv, err: "run alone"},
		{name: "unknown flag", args: []string{"-discover"}, err: "flag provided but not defined: -discover"},
		{name: "not a number", args: []string{"-fetch", "-fetchers", "many"}, err: `invalid value "many" for flag -fetchers`},
		{name: "zero rate", args: []string{"-fetch", "-rate", "0"}, err: "-fetchers, -rate, -walkers and -min-peers: want positive integers"},
		{name: "zero peers", args: []string{"-fetch", "-min-peers", "0"}, err: "-fetchers, -rate, -walkers and -min-peers: want positive integers"},
		{name: "port out of range", args: []string{"-sniff", "-port", "70000"}, err: "-port: want 0 to 65535"},
		{name: "port out of range by its offset", args: []string{"-sniff", "-port", "65535", "-port-offset", "1"}, err: "-port: want 0 to 65535, with -port-offset added"},
		{name: "offset of a free port", args: []string{"-fetch", "-port", "0", "-port-offset", "1"}, err: "-port-offset: want 0 or more, and 0 with -port 0"},
		{name: "negative offset", args: []string{"-fetch", "-port-offset", "-1"}, err: "-port-offset: want 0 or more"},
		{name: "negative wait", args: []string{"-fetch", "-peer-wait", "-1s"}, err: "-fetch-timeout and -peer-wait: want positive durations"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := load(tt.args, env(tt.env...), io.Discard)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			tt.want(t, c)
		})
	}
}

func TestLoadAPI(t *testing.T) {
	defaultScripts := rules.Scripts{unicode.Latin, unicode.Cyrillic}
	defaultProbe := ingest.ProbeConfig{DailyBytes: ingest.DefaultProbeDailyBytes, SearchReserve: ingest.DefaultProbeSearchReserve,
		MaxBytes: ingest.DefaultProbeMaxBytes, Lease: ingest.DefaultProbeLease, Attempts: ingest.DefaultProbeAttempts, Backoff: ingest.DefaultProbeBackoff}
	russian, err := audio.Parse("ru")
	require.NoError(t, err)
	required := []string{"SNIFFARR_DB", "/data/sniffarr.db"}
	with := func(kv ...string) []string { return append(append([]string{}, required...), kv...) }
	defaults := func() (api.Config, db.Config) {
		return api.Config{Addr: ":8080", TMDBKey: libtmdb.DefaultKey(), ClassifyConcurrency: 4,
				DailyTokens: classify.DefaultDailyTokens, SearchReserve: classify.DefaultSearchReserve, LazyMax: search.DefaultLazyMax, LazyWait: search.DefaultLazyWait,
				LazyTMDB: search.DefaultLazyTMDB, TMDBConcurrency: tmdb.DefaultConcurrency, TMDBRate: tmdb.DefaultRate, TMDBRetry: tmdb.DefaultRetry,
				Lease: orders.DefaultLease, Attempts: ingest.DefaultAttempts, Backoff: ingest.DefaultBackoff, DeadFor: store.DefaultDeadFor, NoPeersFor: store.DefaultNoPeersFor,
				Retention: defaultRetention, RetentionIdle: defaultRetentionIdle, RetentionJournal: defaultRetentionJournal, StatsInterval: defaultStatsInterval, Scripts: defaultScripts,
				Probe: defaultProbe, ReleaseCheck: true},
			db.Config{Path: "/data/sniffarr.db",
				Store: store.Options{MaxFiles: store.DefaultMaxFiles, TMDB: true}}
	}
	tests := []struct {
		name string
		env  []string
		want func(*api.Config, *db.Config)
		err  string
	}{
		{name: "defaults", env: required, want: func(*api.Config, *db.Config) {}},
		{name: "tmdb key empty", env: with("TMDB_API_KEY", ""), want: func(*api.Config, *db.Config) {}},
		{name: "everything set", env: with("SNIFFARR_ADDR", ":9000", "SNIFFARR_CLASSIFY_API_KEY", "ck", "SNIFFARR_CLASSIFY_CONCURRENCY", "8", "SNIFFARR_CLASSIFY_DAILY_TOKENS", "1000000",
			"SNIFFARR_CLASSIFY_SEARCH_RESERVE", "40",
			"SNIFFARR_FETCH_LEASE", "2m", "SNIFFARR_FETCH_ATTEMPTS", "5", "SNIFFARR_FETCH_BACKOFF", "1h",
			"SNIFFARR_PROBE_DAILY_BYTES", "20GiB", "SNIFFARR_PROBE_SEARCH_RESERVE", "10", "SNIFFARR_PROBE_MAX_BYTES", "32MiB",
			"SNIFFARR_PROBE_LEASE", "5m", "SNIFFARR_PROBE_ATTEMPTS", "2", "SNIFFARR_PROBE_BACKOFF", "12h",
			"SNIFFARR_QUEUE_DEAD_FOR", "48h", "SNIFFARR_QUEUE_NO_PEERS_FOR", "12h",
			"SNIFFARR_STORE_MAX_FILES", "50", "SNIFFARR_RETENTION", "720h", "SNIFFARR_RETENTION_IDLE", "72h", "SNIFFARR_RETENTION_JOURNAL", "168h", "SNIFFARR_STATS_INTERVAL", "1m",
			"SNIFFARR_SEARCH_CLASSIFY_MAX", "5", "SNIFFARR_SEARCH_CLASSIFY_WAIT", "500ms",
			"SNIFFARR_SCRIPTS", "Latin,Cyrillic,Greek", "SNIFFARR_AUDIO_LANGUAGES", "ru",
			"TMDB_API_KEY", "tm", "SNIFFARR_TORZNAB_TOKEN", "tz", "SNIFFARR_TMDB_CONCURRENCY", "3", "SNIFFARR_TMDB_RATE", "10", "SNIFFARR_TMDB_RETRY", "240h", "SNIFFARR_SEARCH_TMDB_MAX", "7"),
			want: func(a *api.Config, d *db.Config) {
				*a = api.Config{Addr: ":9000", ClassifyKey: "ck", TMDBKey: "tm", TorznabToken: "tz", ClassifyConcurrency: 8,
					TMDBConcurrency: 3, TMDBRate: 10, TMDBRetry: 240 * time.Hour, LazyTMDB: 7, DailyTokens: 1000000, SearchReserve: 40,
					Lease: 2 * time.Minute, Attempts: 5, Backoff: time.Hour, DeadFor: 48 * time.Hour, NoPeersFor: 12 * time.Hour, Retention: 720 * time.Hour, RetentionIdle: 72 * time.Hour, RetentionJournal: 168 * time.Hour,
					StatsInterval: time.Minute, LazyMax: 5, LazyWait: 500 * time.Millisecond,
					Scripts: rules.Scripts{unicode.Latin, unicode.Cyrillic, unicode.Greek}, Languages: russian,
					Probe: ingest.ProbeConfig{DailyBytes: 20 << 30, SearchReserve: 10, MaxBytes: 32 << 20, Lease: 5 * time.Minute, Attempts: 2, Backoff: 12 * time.Hour}, ReleaseCheck: true}
				d.Store = store.Options{MaxFiles: 50, Languages: []string{"ru"}, TMDB: true}
			}},
		{name: "classifier endpoint", env: with("SNIFFARR_CLASSIFY_URL", "http://laya:8000/v1/systemone"),
			want: func(a *api.Config, _ *db.Config) { a.ClassifyURL = "http://laya:8000/v1/systemone" }},
		{name: "classifier key", env: with("SNIFFARR_CLASSIFY_API_KEY", "ck"), want: func(a *api.Config, _ *db.Config) { a.ClassifyKey = "ck" }},
		{name: "classifier endpoint not a URL", env: with("SNIFFARR_CLASSIFY_URL", "laya:8000"), err: "SNIFFARR_CLASSIFY_URL: want an http or https URL"},
		{name: "unlimited budget", env: with("SNIFFARR_CLASSIFY_DAILY_TOKENS", "0"), want: func(a *api.Config, _ *db.Config) { a.DailyTokens = 0 }},
		{name: "no reserve", env: with("SNIFFARR_CLASSIFY_SEARCH_RESERVE", "0"), want: func(a *api.Config, _ *db.Config) { a.SearchReserve = 0 }},
		{name: "unlimited downloads", env: with("SNIFFARR_PROBE_DAILY_BYTES", "0"), want: func(a *api.Config, _ *db.Config) { a.Probe.DailyBytes = 0 }},
		{name: "download budget in bytes", env: with("SNIFFARR_PROBE_DAILY_BYTES", "1000"), want: func(a *api.Config, _ *db.Config) { a.Probe.DailyBytes = 1000 }},
		{name: "download budget in a unit not known", env: with("SNIFFARR_PROBE_DAILY_BYTES", "100GB"), err: "SNIFFARR_PROBE_DAILY_BYTES: want a non-negative size in B, KiB, MiB, GiB or TiB"},
		{name: "probe size zero", env: with("SNIFFARR_PROBE_MAX_BYTES", "0"), err: "SNIFFARR_PROBE_MAX_BYTES: want a positive size in B, KiB, MiB, GiB or TiB"},
		{name: "probe reserve over 100", env: with("SNIFFARR_PROBE_SEARCH_RESERVE", "101"), err: "SNIFFARR_PROBE_SEARCH_RESERVE: want an integer from 0 to 100"},
		{name: "audio languages set but empty", env: with("SNIFFARR_AUDIO_LANGUAGES", ""), want: func(*api.Config, *db.Config) {}},
		{name: "audio languages", env: with("SNIFFARR_AUDIO_LANGUAGES", "ru"), want: func(a *api.Config, d *db.Config) { a.Languages, d.Store.Languages = russian, []string{"ru"} }},
		{name: "unknown audio language", env: with("SNIFFARR_AUDIO_LANGUAGES", "ru,xx"), err: `SNIFFARR_AUDIO_LANGUAGES: unknown audio language "xx"`},
		{name: "nothing set", err: "SNIFFARR_DB is not set"},
		{name: "release check off", env: with("SNIFFARR_RELEASE_CHECK", "off"), want: func(a *api.Config, _ *db.Config) { a.ReleaseCheck = false }},
		{name: "release check no", env: with("SNIFFARR_RELEASE_CHECK", "no"), want: func(a *api.Config, _ *db.Config) { a.ReleaseCheck = false }},
		{name: "release check lazy", env: with("SNIFFARR_RELEASE_CHECK", "lazy"), want: func(*api.Config, *db.Config) {}},
		{name: "release check eager", env: with("SNIFFARR_RELEASE_CHECK", "eager"), want: func(a *api.Config, _ *db.Config) { a.ReleaseNotice = version.Eager }},
		{name: "release check unknown", env: with("SNIFFARR_RELEASE_CHECK", "false"), err: `SNIFFARR_RELEASE_CHECK: want no, off, lazy or eager, got "false"`},
		{name: "concurrency not a number", env: with("SNIFFARR_CLASSIFY_CONCURRENCY", "four"), err: "SNIFFARR_CLASSIFY_CONCURRENCY: want a positive integer"},
		{name: "zero concurrency", env: with("SNIFFARR_CLASSIFY_CONCURRENCY", "0"), err: "SNIFFARR_CLASSIFY_CONCURRENCY: want a positive integer"},
		{name: "negative budget", env: with("SNIFFARR_CLASSIFY_DAILY_TOKENS", "-1"), err: "SNIFFARR_CLASSIFY_DAILY_TOKENS: want a non-negative integer"},
		{name: "budget not a number", env: with("SNIFFARR_CLASSIFY_DAILY_TOKENS", "1e6"), err: "SNIFFARR_CLASSIFY_DAILY_TOKENS: want a non-negative integer"},
		{name: "lease not a duration", env: with("SNIFFARR_FETCH_LEASE", "60"), err: "SNIFFARR_FETCH_LEASE: want a positive duration"},
		{name: "zero attempts", env: with("SNIFFARR_FETCH_ATTEMPTS", "0"), err: "SNIFFARR_FETCH_ATTEMPTS: want a positive integer"},
		{name: "negative backoff", env: with("SNIFFARR_FETCH_BACKOFF", "-1m"), err: "SNIFFARR_FETCH_BACKOFF: want a positive duration"},
		{name: "idle retention not a duration", env: with("SNIFFARR_RETENTION_IDLE", "7d"), err: "SNIFFARR_RETENTION_IDLE: want a positive duration"},
		{name: "journal retention zero", env: with("SNIFFARR_RETENTION_JOURNAL", "0"), err: "SNIFFARR_RETENTION_JOURNAL: want a positive duration"},
		{name: "stats interval zero", env: with("SNIFFARR_STATS_INTERVAL", "0s"), err: "SNIFFARR_STATS_INTERVAL: want a positive duration"},
		{name: "no-peers window not a duration", env: with("SNIFFARR_QUEUE_NO_PEERS_FOR", "1d"), err: "SNIFFARR_QUEUE_NO_PEERS_FOR: want a positive duration"},
		{name: "reserve over 100", env: with("SNIFFARR_CLASSIFY_SEARCH_RESERVE", "101"), err: "SNIFFARR_CLASSIFY_SEARCH_RESERVE: want an integer from 0 to 100"},
		{name: "reserve a fraction", env: with("SNIFFARR_CLASSIFY_SEARCH_RESERVE", "0.25"), err: "SNIFFARR_CLASSIFY_SEARCH_RESERVE: want an integer from 0 to 100"},
		{name: "unknown script", env: with("SNIFFARR_SCRIPTS", "Latin,Elvish"), err: `SNIFFARR_SCRIPTS: unknown script "Elvish"`},
		{name: "zero tmdb rate", env: with("SNIFFARR_TMDB_RATE", "0"), err: "SNIFFARR_TMDB_RATE: want a positive integer"},
		{name: "arr", env: with("SNIFFARR_WEBHOOK_TOKEN", "wh", "SNIFFARR_RADARR_URL", "http://radarr:7878", "SNIFFARR_RADARR_API_KEY", "rk",
			"SNIFFARR_SONARR_URL", "https://example.org/sonarr", "SNIFFARR_SONARR_API_KEY", "sk"),
			want: func(a *api.Config, _ *db.Config) {
				a.WebhookToken = "wh"
				a.Radarr = api.ArrHistory{URL: "http://radarr:7878/api/v3", APIKey: "rk"}
				a.Sonarr = api.ArrHistory{URL: "https://example.org/sonarr/api/v3", APIKey: "sk"}
			}},
		{name: "arr API URL over the root", env: with("SNIFFARR_RADARR_URL", "https://radarr.example.com/", "SNIFFARR_RADARR_API_URL", "http://radarr.media:7878/api/v3", "SNIFFARR_RADARR_API_KEY", "rk"),
			want: func(a *api.Config, _ *db.Config) {
				a.Radarr = api.ArrHistory{URL: "http://radarr.media:7878/api/v3", APIKey: "rk"}
			}},
		{name: "arr API URL alone", env: with("SNIFFARR_SONARR_API_URL", "http://sonarr.media:8989/api/v3", "SNIFFARR_SONARR_API_KEY", "sk"),
			want: func(a *api.Config, _ *db.Config) {
				a.Sonarr = api.ArrHistory{URL: "http://sonarr.media:8989/api/v3", APIKey: "sk"}
			}},
		{name: "arr root with a slash", env: with("SNIFFARR_RADARR_URL", "https://radarr.example.com/", "SNIFFARR_RADARR_API_KEY", "rk"),
			want: func(a *api.Config, _ *db.Config) {
				a.Radarr = api.ArrHistory{URL: "https://radarr.example.com/api/v3", APIKey: "rk"}
			}},
		{name: "arr API URL without key", env: with("SNIFFARR_RADARR_API_URL", "http://radarr:7878/api/v3"),
			err: "SNIFFARR_RADARR_URL or SNIFFARR_RADARR_API_URL, and SNIFFARR_RADARR_API_KEY: set a URL with the key or neither"},
		{name: "arr API URL not http", env: with("SNIFFARR_SONARR_API_URL", "sonarr:8989/api/v3", "SNIFFARR_SONARR_API_KEY", "sk"), err: "SNIFFARR_SONARR_API_URL: want an http or https URL"},
		{name: "arr url without key", env: with("SNIFFARR_SONARR_URL", "http://sonarr:8989"), err: "SNIFFARR_SONARR_URL or SNIFFARR_SONARR_API_URL, and SNIFFARR_SONARR_API_KEY: set a URL with the key or neither"},
		{name: "arr key without url", env: with("SNIFFARR_RADARR_API_KEY", "rk"), err: "SNIFFARR_RADARR_URL or SNIFFARR_RADARR_API_URL, and SNIFFARR_RADARR_API_KEY: set a URL with the key or neither"},
		{name: "arr url not http", env: with("SNIFFARR_RADARR_URL", "radarr:7878", "SNIFFARR_RADARR_API_KEY", "rk"), err: "SNIFFARR_RADARR_URL: want an http or https URL"},
		{name: "sources", env: with("SNIFFARR_SOURCES", "spidarr, jackett_1", "SNIFFARR_SOURCES_INTERVAL", "5m",
			"SNIFFARR_SOURCE_SPIDARR_URL", "http://spidarr.spidarr:8080/api", "SNIFFARR_SOURCE_SPIDARR_TOKEN_FILE", "/var/run/secrets/tokens/spidarr",
			"SNIFFARR_SOURCE_JACKETT_1_URL", "https://jackett.example.com/api/v2.0/indexers/x/results/torznab/", "SNIFFARR_SOURCE_JACKETT_1_API_KEY", "jk",
			"SNIFFARR_SOURCE_JACKETT_1_MODE", "active", "SNIFFARR_SOURCE_UNLISTED_URL", "not read"),
			want: func(a *api.Config, _ *db.Config) {
				a.Sources = []sources.Source{
					{Name: "spidarr", URL: "http://spidarr.spidarr:8080/api", TokenFile: "/var/run/secrets/tokens/spidarr", Mode: sources.Passive},
					{Name: "jackett_1", URL: "https://jackett.example.com/api/v2.0/indexers/x/results/torznab/", APIKey: "jk", Mode: sources.Active},
				}
				a.SourcesInterval = 5 * time.Minute
			}},
		{name: "a source without credentials", env: with("SNIFFARR_SOURCES", "open", "SNIFFARR_SOURCE_OPEN_URL", "http://open/api"),
			want: func(a *api.Config, _ *db.Config) {
				a.Sources = []sources.Source{{Name: "open", URL: "http://open/api", Mode: sources.Passive}}
				a.SourcesInterval = sources.DefaultInterval
			}},
		{name: "sources empty", env: with("SNIFFARR_SOURCES", " , ", "SNIFFARR_SOURCES_INTERVAL", "x"), want: func(*api.Config, *db.Config) {}},
		{name: "a source without a URL", env: with("SNIFFARR_SOURCES", "spidarr"), err: "SNIFFARR_SOURCE_SPIDARR_URL is not set"},
		{name: "a source URL not http", env: with("SNIFFARR_SOURCES", "spidarr", "SNIFFARR_SOURCE_SPIDARR_URL", "spidarr:8080"),
			err: "SNIFFARR_SOURCE_SPIDARR_URL: want an http or https URL"},
		{name: "a source name in capitals", env: with("SNIFFARR_SOURCES", "Spidarr"),
			err: `SNIFFARR_SOURCES: "Spidarr" is not a source name: want lower-case letters, digits and _, a letter first`},
		{name: "a source name with a dash", env: with("SNIFFARR_SOURCES", "spid-arr"),
			err: `SNIFFARR_SOURCES: "spid-arr" is not a source name: want lower-case letters, digits and _, a letter first`},
		{name: "a source name with a digit first", env: with("SNIFFARR_SOURCES", "1x"),
			err: `SNIFFARR_SOURCES: "1x" is not a source name: want lower-case letters, digits and _, a letter first`},
		{name: "a source named twice", env: with("SNIFFARR_SOURCES", "a,a", "SNIFFARR_SOURCE_A_URL", "http://a/api"), err: `SNIFFARR_SOURCES: "a" is named twice`},
		{name: "a source with both credentials", env: with("SNIFFARR_SOURCES", "a", "SNIFFARR_SOURCE_A_URL", "http://a/api", "SNIFFARR_SOURCE_A_API_KEY", "k",
			"SNIFFARR_SOURCE_A_TOKEN_FILE", "/t"), err: "SNIFFARR_SOURCE_A_API_KEY and SNIFFARR_SOURCE_A_TOKEN_FILE are both set: set one"},
		{name: "a source mode not known", env: with("SNIFFARR_SOURCES", "a", "SNIFFARR_SOURCE_A_URL", "http://a/api", "SNIFFARR_SOURCE_A_MODE", "search"),
			err: `SNIFFARR_SOURCE_A_MODE: want passive or active, got "search"`},
		{name: "sources interval zero", env: with("SNIFFARR_SOURCES", "a", "SNIFFARR_SOURCE_A_URL", "http://a/api", "SNIFFARR_SOURCES_INTERVAL", "0"),
			err: "SNIFFARR_SOURCES_INTERVAL: want a positive duration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := load([]string{"-api"}, env(tt.env...), io.Discard)
			if tt.err != "" {
				require.EqualError(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			a, d := defaults()
			tt.want(&a, &d)
			require.Equal(t, a, c.api)
			require.Equal(t, d, c.db)
		})
	}
}

func TestLoadBroker(t *testing.T) {
	with := func(kv ...string) []string { return append([]string{"SNIFFARR_DB", "/data/sniffarr.db"}, kv...) }
	tests := []struct {
		name string
		args []string
		env  []string
		want broker.Config
		err  string
	}{
		{name: "defaults", env: with(), want: broker.Config{Dir: "/data/nats"}},
		{name: "relative database", env: []string{"SNIFFARR_DB", "sniffarr.db"}, want: broker.Config{Dir: "nats"}},
		{name: "store directory", env: with("SNIFFARR_NATS_DIR", "/var/lib/nats"), want: broker.Config{Dir: "/var/lib/nats"}},
		{name: "upstream with a password", env: with("SNIFFARR_NATS_URL", "nats-leaf://leaf@hub:7422", "SNIFFARR_NATS_PASSWORD", "pw"),
			want: broker.Config{Dir: "/data/nats", Upstream: &url.URL{Scheme: "nats-leaf", User: url.User("leaf"), Host: "hub:7422"}, Password: "pw"}},
		{name: "upstream with creds", env: with("SNIFFARR_NATS_URL", "tls://hub:7422", "SNIFFARR_NATS_CREDS", "/run/leaf.creds"),
			want: broker.Config{Dir: "/data/nats", Upstream: &url.URL{Scheme: "tls", Host: "hub:7422"}, Creds: "/run/leaf.creds"}},
		{name: "upstream alone", env: with("SNIFFARR_NATS_URL", "nats://hub:7422"),
			want: broker.Config{Dir: "/data/nats", Upstream: &url.URL{Scheme: "nats", Host: "hub:7422"}}},
		{name: "password without url", env: with("SNIFFARR_NATS_PASSWORD", "pw"), err: "SNIFFARR_NATS_PASSWORD is set without SNIFFARR_NATS_URL"},
		{name: "creds without url", env: with("SNIFFARR_NATS_CREDS", "/run/leaf.creds"), err: "SNIFFARR_NATS_CREDS is set without SNIFFARR_NATS_URL"},
		{name: "password and creds", env: with("SNIFFARR_NATS_URL", "nats-leaf://leaf@hub:7422", "SNIFFARR_NATS_PASSWORD", "pw", "SNIFFARR_NATS_CREDS", "/run/leaf.creds"),
			err: "SNIFFARR_NATS_PASSWORD and SNIFFARR_NATS_CREDS are both set: set one"},
		{name: "http url", env: with("SNIFFARR_NATS_URL", "http://hub:7422"), err: "SNIFFARR_NATS_URL: want a nats-leaf, tls or nats URL with a host"},
		{name: "no host", env: with("SNIFFARR_NATS_URL", "nats-leaf://"), err: "SNIFFARR_NATS_URL: want a nats-leaf, tls or nats URL with a host"},
		{name: "password in the url", env: with("SNIFFARR_NATS_URL", "nats-leaf://leaf:pw@hub:7422"), err: "SNIFFARR_NATS_URL carries a password: set SNIFFARR_NATS_PASSWORD"},
		{name: "password without a user", env: with("SNIFFARR_NATS_URL", "nats-leaf://hub:7422", "SNIFFARR_NATS_PASSWORD", "pw"),
			err: "SNIFFARR_NATS_PASSWORD is set, but SNIFFARR_NATS_URL names no user"},
		{name: "other processes ignore them", args: []string{"-sniff", "-fetch"},
			env: []string{"SNIFFARR_URL", "http://api:8080", "SNIFFARR_NATS_PASSWORD", "pw", "SNIFFARR_NATS_URL", "http://nowhere"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := tt.args
			if args == nil {
				args = []string{"-api"}
			}
			c, err := load(args, env(tt.env...), io.Discard)
			if tt.err != "" {
				require.EqualError(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, c.broker)
		})
	}
}
