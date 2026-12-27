package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	libtmdb "sarak.sh/mikluko/libarr/tmdb"
	libui "sarak.sh/mikluko/libarr/ui"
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
	webui "sarak.sh/mikluko/sniffarr/internal/ui"
	"sarak.sh/mikluko/sniffarr/internal/version"
)

// components are the flags that switch each component on.
type components struct {
	api, ui, sniff, fetch bool
}

// clients reports whether a component that reads the API is on.
func (c components) clients() bool { return c.ui || c.sniff || c.fetch }

// dht reports whether a component that needs the DHT node is on.
func (c components) dht() bool { return c.sniff || c.fetch }

type config struct {
	on components
	// probe is -probe: probes run in the components that are on.
	probe    bool
	api      api.Config
	db       db.Config
	broker   broker.Config
	ui       ui.Config
	client   client.Config
	dht      dht.Config
	sniff    sniff.Config
	fetch    fetch.Config
	logLevel slog.Level
	// pprof is -pprof: the address the profiles are served on, "" for none.
	pprof string
	// waitAPI is -wait-api: wait for the API at client.URL to serve this
	// release, and run nothing else.
	waitAPI bool
	// banned is -count-banned or -remove-banned: do that, and run nothing
	// else.
	banned bannedConfig
}

func (c config) LogLevel() slog.Level { return c.logLevel }

// defaultRetention is how long a stored torrent is kept without being seen.
const defaultRetention = 90 * 24 * time.Hour

// defaultRetentionIdle is defaultRetention for a torrent with no TMDB work.
const defaultRetentionIdle = 7 * 24 * time.Hour

// defaultRetentionJournal is how long a torrent's journal entries are kept.
const defaultRetentionJournal = 30 * 24 * time.Hour

// defaultStatsInterval is how often the API recomputes the counts of the
// data and home pages.
const defaultStatsInterval = 5 * time.Minute

// defaultUIAddr is the UI's listen address when SNIFFARR_UI_ADDR is unset.
const defaultUIAddr = ":8081"

// load reads the configuration from args and lookup, writing flag usage and
// errors to output. Each component's variables are read only when it is on.
func load(args []string, lookup func(string) (string, bool), output io.Writer) (config, error) {
	getenv := func(name string) string {
		v, _ := lookup(name)
		return v
	}
	var c config
	fs := flag.NewFlagSet("sniffarr", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.BoolVar(&c.on.api, "api", false, "serve the API over the SQLite store, with Torznab and the classify and TMDB workers")
	fs.BoolVar(&c.on.ui, "ui", false, "serve the web UI, a client of the browse API")
	fs.BoolVar(&c.on.sniff, "sniff", false, "walk the DHT and report the infohashes it reveals to the ingest API")
	fs.BoolVar(&c.on.fetch, "fetch", false, "take fetch tasks from the ingest API and return their metadata")
	fs.BoolVar(&c.waitAPI, "wait-api", false, "wait until the API at SNIFFARR_URL serves this release, then exit; alone, without the components")
	fs.BoolVar(&c.banned.count, "count-banned", false, "count what the database at SNIFFARR_DB and the seed directory at -probe-dir, either or both, hold of torrents whose names advertise child sexual abuse material, then exit; alone, without the components; reads only")
	fs.BoolVar(&c.banned.remove, "remove-banned", false, "delete what -count-banned counts, at once and for good, and clear it from the database file, then exit; alone, without the components")
	fs.BoolVar(&c.probe, "probe", false, "probe stored releases for their tracks: -api queues probes, -fetch takes them and seeds; off, no component probes")
	fs.IntVar(&c.dht.Network.Port, "port", sniffer.DefaultPort, "TCP and UDP port for peers and the DHT; 0 picks a free one")
	var portOffset int
	fs.IntVar(&portOffset, "port-offset", 0, "added to -port, such as a StatefulSet pod's index, so that replicas run from one set of flags listen apart; 0 with -port 0")
	fs.BoolVar(&c.dht.Network.UPnP, "upnp", false, "ask the gateways on the local network to forward the listening port, TCP and UDP, by UPnP")
	fs.StringVar(&c.dht.STUN, "stun", stun.DefaultServer, "STUN server that tells -sniff its public address, which gives its node ID the BEP 42 prefix; empty leaves the ID as stored")
	fs.IntVar(&c.dht.Network.Fetchers, "fetchers", sniffer.DefaultFetchers, "metadata fetches at once")
	fs.IntVar(&c.dht.Network.Rate, "rate", sniffer.DefaultRate, "DHT queries, and new peer connections, a second")
	fs.DurationVar(&c.dht.Network.FetchTimeout, "fetch-timeout", sniffer.DefaultFetchTimeout, "how long to wait for a torrent's metadata once it has peers")
	fs.DurationVar(&c.dht.Network.PeerWait, "peer-wait", sniffer.DefaultPeerWait, "how long to look for a torrent's peers on the DHT")
	fs.IntVar(&c.dht.Network.MinPeers, "min-peers", sniffer.DefaultMinPeers, "peers a torrent needs within -peer-wait to have its metadata fetched")
	fs.IntVar(&c.sniff.Walkers, "walkers", sniffer.DefaultWalkers, "sample_infohashes queries at once")
	var probeDir string
	probers, probeTimeout, seedMaxAge, seedIdle := sniffer.DefaultProbers, sniffer.DefaultProbeTimeout, sniffer.DefaultSeedMaxAge, sniffer.DefaultSeedIdle
	seedMaxSize := sizeFlag(sniffer.DefaultSeedMaxBytes)
	fs.StringVar(&probeDir, "probe-dir", "", "directory where -fetch keeps the pieces it probes and seeds; empty is a fresh temporary directory, removed at stop")
	fs.IntVar(&probers, "probers", probers, "probes at once")
	fs.DurationVar(&probeTimeout, "probe-timeout", probeTimeout, "how long one probe may take, from looking for peers to the tracks")
	fs.Var(&seedMaxSize, "seed-max-size", "piece data kept for seeding, such as 200GiB; beyond it refused torrents go first, then the oldest")
	fs.DurationVar(&seedMaxAge, "seed-max-age", seedMaxAge, "how long a probed torrent is seeded at most")
	fs.DurationVar(&seedIdle, "seed-idle", seedIdle, "how long a probed torrent no connected peer needs is seeded without uploading")
	fs.StringVar(&c.pprof, "pprof", "", "address to serve the Go runtime's profiles on, under /debug/pprof/, such as 127.0.0.1:6060; empty serves none")
	fs.TextVar(&c.logLevel, "log-level", slog.LevelInfo, "level to log at: debug, info, warn or error; SNIFFARR_LOG_LEVEL when not given")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if v := getenv("SNIFFARR_LOG_LEVEL"); v != "" && !set["log-level"] {
		if err := c.logLevel.UnmarshalText([]byte(v)); err != nil {
			return c, errors.New("SNIFFARR_LOG_LEVEL: want debug, info, warn or error")
		}
	}
	if c.banned.count || c.banned.remove {
		return loadBanned(c, probeDir, getenv)
	}
	if c.waitAPI {
		return loadWaitAPI(c, getenv)
	}
	switch {
	case c.on == (components{}):
		return c, errors.New("-api, -ui, -sniff and -fetch are all off: nothing to do")
	case portOffset < 0 || portOffset > 0 && c.dht.Network.Port == 0:
		return c, errors.New("-port-offset: want 0 or more, and 0 with -port 0")
	case c.dht.Network.Port < 0 || c.dht.Network.Port+portOffset > 65535:
		return c, errors.New("-port: want 0 to 65535, with -port-offset added")
	case c.dht.Network.Fetchers < 1, c.dht.Network.Rate < 1, c.sniff.Walkers < 1, c.dht.Network.MinPeers < 1:
		return c, errors.New("-fetchers, -rate, -walkers and -min-peers: want positive integers")
	case c.dht.Network.FetchTimeout <= 0, c.dht.Network.PeerWait <= 0:
		return c, errors.New("-fetch-timeout and -peer-wait: want positive durations")
	}
	c.dht.Network.Port += portOffset
	c.dht.Network.Passive = !c.on.sniff
	c.fetch.Workers = c.dht.Network.Fetchers
	switch {
	case !c.probe && probeFlag(set) != "":
		return c, fmt.Errorf("-%s: probes are off without -probe", probeFlag(set))
	case !c.probe:
	case probers < 1:
		return c, errors.New("-probers: want a positive integer")
	case probeTimeout <= 0, seedMaxAge <= 0, seedIdle <= 0:
		return c, errors.New("-probe-timeout, -seed-max-age and -seed-idle: want positive durations")
	case probeDir != "" && !c.on.fetch:
		return c, errors.New("-probe-dir: probes are taken by -fetch, which is off")
	case c.on.fetch:
		c.dht.Network.Seed = sniffer.SeederConfig{Dir: probeDir, MaxBytes: int64(seedMaxSize), MaxAge: seedMaxAge, Idle: seedIdle}
		c.dht.TempSeed = probeDir == ""
		c.fetch.Probe, c.fetch.Probers, c.fetch.ProbeTimeout = true, probers, probeTimeout
	}

	for _, name := range required(c.on) {
		if getenv(name) == "" {
			return c, fmt.Errorf("%s is not set", name)
		}
	}
	var err error
	if c.client, err = loadClient(c.on, getenv); err != nil {
		return c, err
	}
	if c.on.ui {
		c.ui = ui.Config{Addr: or(getenv("SNIFFARR_UI_ADDR"), defaultUIAddr), OIDCIssuer: getenv("SNIFFARR_OIDC_ISSUER"), SeerrURL: getenv("SNIFFARR_SEERR_URL")}
		langs, set := lookup("SNIFFARR_UI_LANGUAGES")
		if c.ui.Languages, err = libui.ParseLanguages("SNIFFARR_UI_LANGUAGES", langs, set, webui.DefaultLanguages, webui.Languages); err != nil {
			return c, err
		}
		if c.ui.RadarrURL, err = rootURL(getenv, "SNIFFARR_RADARR_URL"); err != nil {
			return c, err
		}
		if c.ui.SonarrURL, err = rootURL(getenv, "SNIFFARR_SONARR_URL"); err != nil {
			return c, err
		}
	}
	if c.on.api {
		if c.api, c.db, err = loadAPI(lookup); err != nil {
			return c, err
		}
		if c.broker, err = loadBroker(getenv, c.db.Path); err != nil {
			return c, err
		}
		c.api.Probes = c.probe
	}
	return c, nil
}

// loadBanned completes c for -count-banned or -remove-banned, which run
// alone and need SNIFFARR_DB or -probe-dir.
func loadBanned(c config, probeDir string, getenv func(string) string) (config, error) {
	c.banned.db, c.banned.seeds = getenv("SNIFFARR_DB"), probeDir
	switch {
	case c.banned.count && c.banned.remove:
		return c, errors.New("-count-banned and -remove-banned: want one")
	case c.on != (components{}) || c.probe || c.waitAPI:
		return c, errors.New("-count-banned and -remove-banned run alone: drop -api, -ui, -sniff, -fetch, -probe and -wait-api")
	case c.banned.db == "" && c.banned.seeds == "":
		return c, errors.New("-count-banned and -remove-banned: set SNIFFARR_DB, -probe-dir or both")
	}
	return c, nil
}

// loadWaitAPI completes c for -wait-api, which runs alone and needs
// SNIFFARR_URL.
func loadWaitAPI(c config, getenv func(string) string) (config, error) {
	if c.on != (components{}) || c.probe {
		return c, errors.New("-wait-api runs alone: drop -api, -ui, -sniff, -fetch and -probe")
	}
	if getenv("SNIFFARR_URL") == "" {
		return c, errors.New("SNIFFARR_URL is not set")
	}
	var err error
	c.client, err = loadClient(c.on, getenv)
	return c, err
}

// probeFlags are the flags that tune probes, which need -probe.
var probeFlags = []string{"probe-dir", "probers", "probe-timeout", "seed-max-size", "seed-max-age", "seed-idle"}

// probeFlag returns the first of probeFlags that set holds, or "".
func probeFlag(set map[string]bool) string {
	for _, name := range probeFlags {
		if set[name] {
			return name
		}
	}
	return ""
}

// required lists the variables the components that are on need, each once.
func required(on components) []string {
	var names []string
	add := func(name string) {
		for _, n := range names {
			if n == name {
				return
			}
		}
		names = append(names, name)
	}
	if on.api {
		add("SNIFFARR_DB")
	}
	if on.clients() && !on.api {
		add("SNIFFARR_URL")
	}
	return names
}

// loadClient reads where the clients reach the API: in this process with
// -api, where SNIFFARR_URL must be unset, else at SNIFFARR_URL.
func loadClient(on components, getenv func(string) string) (client.Config, error) {
	var c client.Config
	raw := getenv("SNIFFARR_URL")
	switch {
	case raw == "":
		return c, nil
	case on.api:
		return c, errors.New("SNIFFARR_URL is set, but -api serves the API in this process: unset it")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return c, fmt.Errorf("SNIFFARR_URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return c, errors.New("SNIFFARR_URL: want an http or https URL")
	}
	c.URL = u
	return c, nil
}

// loadAPI reads the API's and the store's configuration. An unset or empty
// SNIFFARR_AUDIO_LANGUAGES leaves the audio extension off.
func loadAPI(lookup func(string) (string, bool)) (api.Config, db.Config, error) {
	getenv := func(name string) string {
		v, _ := lookup(name)
		return v
	}
	a := api.Config{
		Addr:         or(getenv("SNIFFARR_ADDR"), ":8080"),
		ClassifyKey:  getenv("SNIFFARR_CLASSIFY_API_KEY"),
		TorznabToken: getenv("SNIFFARR_TORZNAB_TOKEN"),
		WebhookToken: getenv("SNIFFARR_WEBHOOK_TOKEN"),
	}
	d := db.Config{Path: getenv("SNIFFARR_DB")}
	var err error
	if a.Languages, err = audio.Parse(getenv("SNIFFARR_AUDIO_LANGUAGES")); err != nil {
		return a, d, fmt.Errorf("SNIFFARR_AUDIO_LANGUAGES: %w", err)
	}
	if err = loadClassify(getenv, &a); err != nil {
		return a, d, err
	}
	if a.Attempts, err = positive(getenv, "SNIFFARR_FETCH_ATTEMPTS", ingest.DefaultAttempts); err != nil {
		return a, d, err
	}
	if a.Lease, err = duration(getenv, "SNIFFARR_FETCH_LEASE", orders.DefaultLease); err != nil {
		return a, d, err
	}
	if a.Backoff, err = duration(getenv, "SNIFFARR_FETCH_BACKOFF", ingest.DefaultBackoff); err != nil {
		return a, d, err
	}
	if a.Probe, err = loadProbe(getenv); err != nil {
		return a, d, err
	}
	if a.DeadFor, err = duration(getenv, "SNIFFARR_QUEUE_DEAD_FOR", store.DefaultDeadFor); err != nil {
		return a, d, err
	}
	if a.NoPeersFor, err = duration(getenv, "SNIFFARR_QUEUE_NO_PEERS_FOR", store.DefaultNoPeersFor); err != nil {
		return a, d, err
	}
	if d.Store, err = loadStore(getenv); err != nil {
		return a, d, err
	}
	if a.Retention, err = duration(getenv, "SNIFFARR_RETENTION", defaultRetention); err != nil {
		return a, d, err
	}
	if a.RetentionIdle, err = duration(getenv, "SNIFFARR_RETENTION_IDLE", defaultRetentionIdle); err != nil {
		return a, d, err
	}
	if a.RetentionJournal, err = duration(getenv, "SNIFFARR_RETENTION_JOURNAL", defaultRetentionJournal); err != nil {
		return a, d, err
	}
	if a.StatsInterval, err = duration(getenv, "SNIFFARR_STATS_INTERVAL", defaultStatsInterval); err != nil {
		return a, d, err
	}
	if a.LazyMax, err = positive(getenv, "SNIFFARR_SEARCH_CLASSIFY_MAX", search.DefaultLazyMax); err != nil {
		return a, d, err
	}
	if a.LazyWait, err = duration(getenv, "SNIFFARR_SEARCH_CLASSIFY_WAIT", search.DefaultLazyWait); err != nil {
		return a, d, err
	}
	if a.LazyTMDB, err = positive(getenv, "SNIFFARR_SEARCH_TMDB_MAX", search.DefaultLazyTMDB); err != nil {
		return a, d, err
	}
	if a.TMDBConcurrency, err = positive(getenv, "SNIFFARR_TMDB_CONCURRENCY", tmdb.DefaultConcurrency); err != nil {
		return a, d, err
	}
	if a.TMDBRate, err = positive(getenv, "SNIFFARR_TMDB_RATE", tmdb.DefaultRate); err != nil {
		return a, d, err
	}
	if a.TMDBRetry, err = duration(getenv, "SNIFFARR_TMDB_RETRY", tmdb.DefaultRetry); err != nil {
		return a, d, err
	}
	if a.Radarr, err = arrHistory(getenv, "RADARR"); err != nil {
		return a, d, err
	}
	if a.Sonarr, err = arrHistory(getenv, "SONARR"); err != nil {
		return a, d, err
	}
	if a.Scripts, err = rules.ParseScripts(getenv("SNIFFARR_SCRIPTS")); err != nil {
		return a, d, fmt.Errorf("SNIFFARR_SCRIPTS: %w", err)
	}
	if a.ReleaseCheck, a.ReleaseNotice, err = releaseCheck(getenv("SNIFFARR_RELEASE_CHECK")); err != nil {
		return a, d, err
	}
	if a.Sources, a.SourcesInterval, err = loadSources(getenv); err != nil {
		return a, d, err
	}
	if a.TMDBKey = getenv("TMDB_API_KEY"); a.TMDBKey == "" {
		a.TMDBKey = libtmdb.DefaultKey()
	}
	d.Store.TMDB = a.TMDBKey != ""
	d.Store.Languages = audio.Tags(a.Languages)
	return a, d, nil
}

// loadBroker reads the embedded NATS server's settings: its store, nats
// beside the database unless SNIFFARR_NATS_DIR is set, and the upstream it
// connects to as a leaf node, none unless SNIFFARR_NATS_URL is set.
func loadBroker(getenv func(string) string, dbPath string) (broker.Config, error) {
	b := broker.Config{Dir: or(getenv("SNIFFARR_NATS_DIR"), filepath.Join(filepath.Dir(dbPath), "nats")),
		Password: getenv("SNIFFARR_NATS_PASSWORD"), Creds: getenv("SNIFFARR_NATS_CREDS")}
	raw := getenv("SNIFFARR_NATS_URL")
	switch {
	case raw == "" && b.Password != "":
		return b, errors.New("SNIFFARR_NATS_PASSWORD is set without SNIFFARR_NATS_URL")
	case raw == "" && b.Creds != "":
		return b, errors.New("SNIFFARR_NATS_CREDS is set without SNIFFARR_NATS_URL")
	case b.Password != "" && b.Creds != "":
		return b, errors.New("SNIFFARR_NATS_PASSWORD and SNIFFARR_NATS_CREDS are both set: set one")
	case raw == "":
		return b, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "nats-leaf" && u.Scheme != "tls" && u.Scheme != "nats" || u.Host == "" {
		return b, errors.New("SNIFFARR_NATS_URL: want a nats-leaf, tls or nats URL with a host")
	}
	if _, ok := u.User.Password(); ok {
		return b, errors.New("SNIFFARR_NATS_URL carries a password: set SNIFFARR_NATS_PASSWORD")
	}
	if b.Password != "" && u.User.Username() == "" {
		return b, errors.New("SNIFFARR_NATS_PASSWORD is set, but SNIFFARR_NATS_URL names no user")
	}
	b.Upstream = u
	return b, nil
}

// loadStore reads the store's settings that the environment sets.
func loadStore(getenv func(string) string) (store.Options, error) {
	var o store.Options
	var err error
	o.MaxFiles, err = positive(getenv, "SNIFFARR_STORE_MAX_FILES", store.DefaultMaxFiles)
	return o, err
}

// loadClassify reads the classifier's settings into a.
func loadClassify(getenv func(string) string, a *api.Config) error {
	var err error
	if a.ClassifyURL, err = rootURL(getenv, "SNIFFARR_CLASSIFY_URL"); err != nil {
		return err
	}
	if a.ClassifyConcurrency, err = positive(getenv, "SNIFFARR_CLASSIFY_CONCURRENCY", 4); err != nil {
		return err
	}
	if a.DailyTokens, err = strconv.ParseInt(or(getenv("SNIFFARR_CLASSIFY_DAILY_TOKENS"), strconv.Itoa(classify.DefaultDailyTokens)), 10, 64); err != nil || a.DailyTokens < 0 {
		return errors.New("SNIFFARR_CLASSIFY_DAILY_TOKENS: want a non-negative integer")
	}
	a.SearchReserve, err = percent(getenv, "SNIFFARR_CLASSIFY_SEARCH_RESERVE", classify.DefaultSearchReserve)
	return err
}

// loadProbe reads the probe tasks' settings.
func loadProbe(getenv func(string) string) (ingest.ProbeConfig, error) {
	var p ingest.ProbeConfig
	var err error
	if p.DailyBytes, err = size(getenv, "SNIFFARR_PROBE_DAILY_BYTES", ingest.DefaultProbeDailyBytes, false); err != nil {
		return p, err
	}
	if p.SearchReserve, err = percent(getenv, "SNIFFARR_PROBE_SEARCH_RESERVE", ingest.DefaultProbeSearchReserve); err != nil {
		return p, err
	}
	if p.MaxBytes, err = size(getenv, "SNIFFARR_PROBE_MAX_BYTES", ingest.DefaultProbeMaxBytes, true); err != nil {
		return p, err
	}
	if p.Lease, err = duration(getenv, "SNIFFARR_PROBE_LEASE", ingest.DefaultProbeLease); err != nil {
		return p, err
	}
	if p.Attempts, err = positive(getenv, "SNIFFARR_PROBE_ATTEMPTS", ingest.DefaultProbeAttempts); err != nil {
		return p, err
	}
	p.Backoff, err = duration(getenv, "SNIFFARR_PROBE_BACKOFF", ingest.DefaultProbeBackoff)
	return p, err
}

// loadSources reads SNIFFARR_SOURCES, the comma-separated names of the
// Torznab sources in their order, each one's settings under
// SNIFFARR_SOURCE_<NAME>_, and, with any source, SNIFFARR_SOURCES_INTERVAL.
func loadSources(getenv func(string) string) ([]sources.Source, time.Duration, error) {
	var out []sources.Source
	seen := map[string]bool{}
	for _, name := range strings.Split(getenv("SNIFFARR_SOURCES"), ",") {
		name = strings.TrimSpace(name)
		switch {
		case name == "":
			continue
		case !sourceName(name):
			return nil, 0, fmt.Errorf("SNIFFARR_SOURCES: %q is not a source name: want lower-case letters, digits and _, a letter first", name)
		case seen[name]:
			return nil, 0, fmt.Errorf("SNIFFARR_SOURCES: %q is named twice", name)
		}
		seen[name] = true
		src, err := loadSource(getenv, name)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, src)
	}
	if len(out) == 0 {
		return nil, 0, nil
	}
	interval, err := duration(getenv, "SNIFFARR_SOURCES_INTERVAL", sources.DefaultInterval)
	return out, interval, err
}

// loadSource reads the source's URL, required, its credentials, an API key
// or a token file but not both, and its mode, passive by default.
func loadSource(getenv func(string) string, name string) (sources.Source, error) {
	prefix := "SNIFFARR_SOURCE_" + strings.ToUpper(name) + "_"
	s := sources.Source{Name: name, APIKey: getenv(prefix + "API_KEY"), TokenFile: getenv(prefix + "TOKEN_FILE"), Mode: or(getenv(prefix+"MODE"), sources.Passive)}
	var err error
	switch s.URL, err = rootURL(getenv, prefix+"URL"); {
	case err != nil:
		return s, err
	case s.URL == "":
		return s, fmt.Errorf("%sURL is not set", prefix)
	case s.APIKey != "" && s.TokenFile != "":
		return s, fmt.Errorf("%sAPI_KEY and %sTOKEN_FILE are both set: set one", prefix, prefix)
	case s.Mode != sources.Passive && s.Mode != sources.Active:
		return s, fmt.Errorf("%sMODE: want passive or active, got %q", prefix, s.Mode)
	}
	return s, nil
}

// sourceName reports whether s names a source: lower-case letters, digits
// and _, a letter first, so that it reads in a variable's name.
func sourceName(s string) bool {
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case i > 0 && (r >= '0' && r <= '9' || r == '_'):
		default:
			return false
		}
	}
	return s != ""
}

// arrHistory reads where the app's v3 API is: SNIFFARR_<app>_API_URL, or
// else /api/v3 under SNIFFARR_<app>_URL, with SNIFFARR_<app>_API_KEY; the
// key is set with either URL or not at all.
func arrHistory(getenv func(string) string, app string) (api.ArrHistory, error) {
	rootName, apiName, keyName := "SNIFFARR_"+app+"_URL", "SNIFFARR_"+app+"_API_URL", "SNIFFARR_"+app+"_API_KEY"
	root, err := rootURL(getenv, rootName)
	if err != nil {
		return api.ArrHistory{}, err
	}
	h := api.ArrHistory{APIKey: getenv(keyName)}
	if h.URL, err = rootURL(getenv, apiName); err != nil {
		return api.ArrHistory{}, err
	}
	if h.URL == "" && root != "" {
		h.URL = strings.TrimSuffix(root, "/") + "/api/v3"
	}
	if (h.URL == "") != (h.APIKey == "") {
		return api.ArrHistory{}, fmt.Errorf("%s or %s, and %s: set a URL with the key or neither", rootName, apiName, keyName)
	}
	return h, nil
}

// rootURL reads the variable as the root URL of a web app, or another
// endpoint: "" when unset, else an http or https URL with a host.
func rootURL(getenv func(string) string, name string) (string, error) {
	raw := getenv(name)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("%s: want an http or https URL", name)
	}
	return raw, nil
}

func positive(getenv func(string) string, name string, def int) (int, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s: want a positive integer", name)
	}
	return n, nil
}

// releaseCheck reads SNIFFARR_RELEASE_CHECK: "no" or "off" checks nothing,
// "lazy", the default, and "eager" check and set the notice's policy.
func releaseCheck(v string) (bool, version.Policy, error) {
	switch v {
	case "", "lazy":
		return true, version.Lazy, nil
	case "eager":
		return true, version.Eager, nil
	case "no", "off":
		return false, version.Lazy, nil
	}
	return false, version.Lazy, fmt.Errorf("SNIFFARR_RELEASE_CHECK: want no, off, lazy or eager, got %q", v)
}

func percent(getenv func(string) string, name string, def int) (int, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 100 {
		return 0, fmt.Errorf("%s: want an integer from 0 to 100", name)
	}
	return n, nil
}

// size reads a variable of bytes, such as 100GiB; 0 is refused when
// positive.
func size(getenv func(string) string, name string, def int64, positive bool) (int64, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := parseSize(v)
	if err != nil || positive && n == 0 {
		want := "non-negative"
		if positive {
			want = "positive"
		}
		return 0, fmt.Errorf("%s: want a %s size in B, KiB, MiB, GiB or TiB", name, want)
	}
	return n, nil
}

// sizeFlag is a flag of bytes, such as 200GiB.
type sizeFlag int64

func (f *sizeFlag) String() string { return strconv.FormatInt(int64(*f), 10) }

func (f *sizeFlag) Set(s string) error {
	n, err := parseSize(s)
	if err != nil || n == 0 {
		return errors.New("want a positive size in B, KiB, MiB, GiB or TiB")
	}
	*f = sizeFlag(n)
	return nil
}

// sizeUnits are the units parseSize takes, longest first.
var sizeUnits = []struct {
	suffix string
	shift  uint
}{{"TiB", 40}, {"GiB", 30}, {"MiB", 20}, {"KiB", 10}, {"B", 0}}

// parseSize parses a non-negative count of bytes with an optional binary
// unit, such as 100GiB or 4096.
func parseSize(s string) (int64, error) {
	var shift uint
	for _, u := range sizeUnits {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			s, shift = num, u.shift
			break
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n > math.MaxInt64>>shift {
		return 0, fmt.Errorf("size %q", s)
	}
	return n << shift, nil
}

func duration(getenv func(string) string, name string, def time.Duration) (time.Duration, error) {
	v := getenv(name)
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s: want a positive duration", name)
	}
	return d, nil
}

func or(v, def string) string {
	if v != "" {
		return v
	}
	return def
}
