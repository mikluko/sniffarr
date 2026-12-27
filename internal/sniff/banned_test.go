package sniff

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/stretchr/testify/require"

	sniffarrv1 "sarak.sh/mikluko/sniffarr/internal/apis/sniffarr/v1"
	"sarak.sh/mikluko/sniffarr/internal/rules"
	"sarak.sh/mikluko/sniffarr/internal/rules/rulestest"
)

func TestFetcherLogsNoBannedName(t *testing.T) {
	var log bytes.Buffer
	f := NewFetcher(FetcherConfig{Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))}, nil)
	name := rulestest.BannedName()
	r, outcome := f.result(context.Background(), Hash{1}, Metadata{Name: name}, nil)
	require.Equal(t, "torrent", outcome)
	require.True(t, r.GetTorrent().GetName() == name, "the server is given the name to refuse")
	require.Contains(t, log.String(), "outcome=torrent")
	require.False(t, strings.Contains(log.String(), "Holiday"))
}

func TestFetcherLogsNoLongName(t *testing.T) {
	var log bytes.Buffer
	f := NewFetcher(FetcherConfig{Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))}, nil)
	name := strings.Repeat("Holiday ", rules.MaxName)
	r, _ := f.result(context.Background(), Hash{1}, Metadata{Name: name}, nil)
	require.True(t, r.GetTorrent().GetName() == name, "the server is given the name to reject")
	require.Contains(t, log.String(), "outcome=torrent")
	require.False(t, strings.Contains(log.String(), "Holiday"))
}

// tooLongInfo is the info of a torrent of one piece of 16 KiB with a
// banned name that is too long to be judged.
func tooLongInfo() metainfo.Info {
	return metainfo.Info{Name: rulestest.BannedName() + strings.Repeat(" a", rules.MaxName/2), PieceLength: 1 << 14, Pieces: make([]byte, 20),
		Files: []metainfo.FileInfo{{Path: []string{"a.mkv"}, Length: 1 << 14}}}
}

// A torrent too long to be judged is not refused as banned, and no piece of it
// is asked for either.
func TestProbeTooLong(t *testing.T) {
	h, peer := seed(t, tooLongInfo())
	n := started(t, NetworkConfig{Port: freePort(t), Passive: true, FetchTimeout: 20 * time.Second, Seed: SeederConfig{Dir: t.TempDir()}}, [20]byte{})
	n.swarm = peerSwarm{swarm: n.swarm, peer: peer.Addr.(netip.AddrPort)}

	probed, err := n.Probe(t.Context(), h, 1<<14)
	require.ErrorIs(t, err, ErrTracksUnknown)
	require.Zero(t, probed.Downloaded)
	require.False(t, n.seeder.Has(h))
	req, outcome := probeResult(h, probed, err)
	require.Equal(t, "unknown", outcome)
	require.Equal(t, sniffarrv1.ProbeFailure_PROBE_FAILURE_UNKNOWN, req.GetFailure(), "final")
}

// A seed too long to be judged is not opened again, and neither counted nor
// deleted as banned.
func TestTooLongSeed(t *testing.T) {
	dir := t.TempDir()
	h := Hash{1}
	info, err := bencode.Marshal(tooLongInfo())
	require.NoError(t, err)
	require.NoError(t, NewSeeder(SeederConfig{Dir: dir}).Add(t.Context(), h, &fakeSeed{}, 10, info))
	data := filepath.Join(dir, "data", hex.EncodeToString(h[:]))
	require.NoError(t, os.MkdirAll(data, 0o755))
	for range 2 {
		s := NewSeeder(SeederConfig{Dir: dir})
		require.NoError(t, s.Restore(func(Hash, []byte) (seedTorrent, error) { return &fakeSeed{}, nil }, keepAll(t)))
		require.False(t, s.Has(h))
		require.Len(t, s.refused, 1, "its state is kept")
		n, err := BannedSeeds(dir, true)
		require.NoError(t, err)
		require.Zero(t, n)
		require.DirExists(t, data)
		require.FileExists(t, filepath.Join(dir, "info", hex.EncodeToString(h[:])))
	}
}

func TestProbeRefusesBanned(t *testing.T) {
	const pieceLength = 1 << 14
	h, peer := dataSeed(t, rulestest.BannedName()+".mkv", testMKV(16*pieceLength), pieceLength)
	dir := t.TempDir()
	n := started(t, NetworkConfig{Port: freePort(t), Passive: true, FetchTimeout: 10 * time.Second, Seed: SeederConfig{Dir: dir}}, [20]byte{})
	n.swarm = peerSwarm{swarm: n.swarm, peer: peer.Addr.(netip.AddrPort)}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	probed, err := n.Probe(ctx, h, 4*pieceLength)
	require.ErrorIs(t, err, ErrRefused)
	require.Zero(t, probed.Downloaded)
	require.False(t, n.seeder.Has(h))
	_, ok := n.client.Torrent(metainfo.Hash(h))
	require.False(t, ok, "the swarm is left")

	req, outcome := probeResult(h, probed, err)
	require.Equal(t, "refused", outcome)
	require.Equal(t, sniffarrv1.ProbeFailure_PROBE_FAILURE_REFUSED, req.GetFailure())
	require.EqualValues(t, rules.BannedVersion, req.GetRuleVersion())
}

// A probe asked for a seed that was not opened again for what it is asks the
// swarm for nothing, and leaves the data and the state of the seed as they are.
func TestProbeKeepsRefusedSeed(t *testing.T) {
	const pieceLength = 1 << 14
	for name, tt := range map[string]struct {
		info metainfo.Info
		want error
	}{
		"banned":   {metainfo.Info{Name: rulestest.BannedName(), PieceLength: pieceLength, Length: 1}, ErrRefused},
		"too long": {tooLongInfo(), ErrTracksUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			// The torrent in the swarm is one a probe would read.
			h, peer := dataSeed(t, "Heat.1995.mkv", testMKV(16*pieceLength), pieceLength)
			dir := t.TempDir()
			infohash := hex.EncodeToString(h[:])
			info, err := bencode.Marshal(tt.info)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "info"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "info", infohash), info, 0o600))
			state, err := json.Marshal([]seedState{{Infohash: infohash, Added: time.Now(), Downloaded: pieceLength}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "seeds.json"), state, 0o600))
			data := filepath.Join(dir, "data", infohash, "kept")
			require.NoError(t, os.MkdirAll(filepath.Dir(data), 0o755))
			require.NoError(t, os.WriteFile(data, []byte("x"), 0o600))
			n := started(t, NetworkConfig{Port: freePort(t), Passive: true, FetchTimeout: 10 * time.Second, Seed: SeederConfig{Dir: dir}}, [20]byte{})
			n.swarm = peerSwarm{swarm: n.swarm, peer: peer.Addr.(netip.AddrPort)}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			probed, err := n.Probe(ctx, h, 4*pieceLength)
			require.ErrorIs(t, err, tt.want)
			require.Zero(t, probed.Downloaded)
			_, ok := n.client.Torrent(metainfo.Hash(h))
			require.False(t, ok, "the swarm is not joined")
			require.FileExists(t, data)
			require.FileExists(t, filepath.Join(dir, "info", infohash))
		})
	}
}

func TestBannedSeeds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	info := func(name string) []byte {
		b, err := bencode.Marshal(metainfo.Info{Name: name, PieceLength: 1 << 14, Length: 1})
		require.NoError(t, err)
		return b
	}
	s := NewSeeder(SeederConfig{Dir: dir})
	require.NoError(t, s.Add(ctx, Hash{1}, &fakeSeed{}, 10, info(rulestest.BannedName())))
	require.NoError(t, s.Add(ctx, Hash{2}, &fakeSeed{}, 10, info("Heat.1995")))
	data := filepath.Join(dir, "data", hex.EncodeToString([]byte{1, 19: 0}))
	require.NoError(t, os.MkdirAll(data, 0o755))

	restored := NewSeeder(SeederConfig{Dir: dir})
	require.NoError(t, restored.Restore(func(Hash, []byte) (seedTorrent, error) { return &fakeSeed{}, nil }, keepAll(t)))
	require.False(t, restored.Has(Hash{1}), "not seeded again")
	require.True(t, restored.Has(Hash{2}))
	require.DirExists(t, data, "nothing is deleted")

	for _, remove := range []bool{false, false, true} {
		n, err := BannedSeeds(dir, remove)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}
	require.NoDirExists(t, data)
	n, err := BannedSeeds(dir, false)
	require.NoError(t, err)
	require.Zero(t, n)
	forgetful := NewSeeder(SeederConfig{Dir: dir})
	require.NoError(t, forgetful.Restore(func(Hash, []byte) (seedTorrent, error) { return &fakeSeed{}, nil }, keepAll(t)))
	require.Empty(t, forgetful.refused, "removed, it is forgotten")
	require.True(t, forgetful.Has(Hash{2}))
	_, err = BannedSeeds(filepath.Join(dir, "absent"), false)
	require.Error(t, err)
}

// A seed refused by one version of the rule keeps its state, for another
// version to judge anew: it is seeded again once one accepts it.
func TestRefusedSeedIsJudgedByAnotherVersion(t *testing.T) {
	const downloaded, uploaded = 100, 40
	h := Hash{1}
	infohash := hex.EncodeToString(h[:])
	added := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	refusal := func(version int) *seedRefusal { return &seedRefusal{Infohash: infohash, Version: version} }
	for name, tt := range map[string]struct {
		torrent string
		before  *seedRefusal
		after   *seedRefusal
	}{
		"never judged":            {rulestest.BannedName(), nil, refusal(rules.BannedVersion)},
		"by this version":         {"Heat.1995", refusal(rules.BannedVersion), refusal(rules.BannedVersion)},
		"by an earlier, accepted": {"Heat.1995", refusal(rules.BannedVersion - 1), nil},
		"by a later, accepted":    {"Heat.1995", refusal(rules.BannedVersion + 1), nil},
		"by another, refused":     {rulestest.BannedName(), refusal(rules.BannedVersion + 1), refusal(rules.BannedVersion)},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			state := func(r *seedRefusal) seedState {
				st := seedState{Added: added, Downloaded: downloaded, Uploaded: uploaded, Refused: r}
				if r == nil {
					st.Infohash = infohash
				}
				return st
			}
			b, err := json.Marshal([]seedState{state(tt.before)})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "seeds.json"), b, 0o600))
			info, err := bencode.Marshal(metainfo.Info{Name: tt.torrent, PieceLength: 1 << 14, Length: 1})
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "info"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "info", infohash), info, 0o600))

			for range 2 {
				s := NewSeeder(SeederConfig{Dir: dir, Now: func() time.Time { return added.Add(time.Hour) }})
				require.NoError(t, s.Restore(func(Hash, []byte) (seedTorrent, error) { return &fakeSeed{}, nil }, keepAll(t)))
				require.Equal(t, tt.after == nil, s.Has(h), "seeded")
				s.check(t.Context())
				b, err = os.ReadFile(filepath.Join(dir, "seeds.json"))
				require.NoError(t, err)
				var saved []seedState
				require.NoError(t, json.Unmarshal(b, &saved))
				require.Equal(t, []seedState{state(tt.after)}, saved)
				require.FileExists(t, filepath.Join(dir, "info", infohash))
			}
		})
	}
}

// A torrent whose data cannot be deleted is not counted as removed, and keeps
// the info it is found by.
func TestBannedSeedsStuck(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root deletes from a read-only directory")
	}
	dir := t.TempDir()
	info, err := bencode.Marshal(metainfo.Info{Name: rulestest.BannedName(), PieceLength: 1 << 14, Length: 1})
	require.NoError(t, err)
	name := hex.EncodeToString([]byte{1, 19: 0})
	kept := filepath.Join(dir, "info", name)
	require.NoError(t, os.MkdirAll(filepath.Dir(kept), 0o755))
	require.NoError(t, os.WriteFile(kept, info, 0o600))
	stuck := filepath.Join(dir, "data", name, "sub")
	require.NoError(t, os.MkdirAll(stuck, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stuck, "piece"), nil, 0o600))
	require.NoError(t, os.Chmod(stuck, 0o500))
	t.Cleanup(func() { require.NoError(t, os.Chmod(stuck, 0o755)) })

	n, err := BannedSeeds(dir, true)
	require.Error(t, err)
	require.Zero(t, n)
	require.FileExists(t, kept)
}
