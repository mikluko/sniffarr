package sniff

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/RoaringBitmap/roaring/v2"
	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"sarak.sh/mikluko/sniffarr/internal/container"
	"sarak.sh/mikluko/sniffarr/internal/rules"
)

// piecePoll is how often a probe looks whether a requested piece is done.
const piecePoll = 250 * time.Millisecond

// announceFor bounds one DHT announce of a seeded torrent.
const announceFor = 2 * time.Minute

// openSeeds opens the storage of probed torrents in Seed.Dir, with the piece
// completion kept beside it, and restores the seeded torrents.
func (n *Network) openSeeds() error {
	dir := n.cfg.Seed.Dir
	if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
		return err
	}
	pc, err := storage.NewBoltPieceCompletion(dir)
	if err != nil {
		return fmt.Errorf("piece completion: %w", err)
	}
	pc = completeOnly(pc)
	n.completion = pc
	n.seedStorage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: filepath.Join(dir, "data"),
		TorrentDirMaker: func(base string, _ *metainfo.Info, ih metainfo.Hash) string {
			return filepath.Join(base, ih.HexString())
		},
		PieceCompletion: pc,
		UsePartFiles:    g.Some(false),
	})
	return n.seeder.Restore(n.openSeed, n.discardSeed)
}

// openSeed adds the probed torrent of h with the info dictionary info to
// the client, wanting none of its pieces.
func (n *Network) openSeed(h Hash, info []byte) (seedTorrent, error) {
	t, _ := n.client.AddTorrentOpt(torrent.AddTorrentOpts{InfoHash: metainfo.Hash(h), InfoBytes: info, Storage: n.seedStorage})
	if t.Info() == nil {
		_ = n.dropSeed(t, h)
		return nil, errors.New("info does not match the infohash")
	}
	t.CancelPieces(0, t.NumPieces())
	return n.clientSeed(t, h), nil
}

// discardSeed deletes the data and piece completion of the probed torrent
// of h, which the client does not have, reading its pieces from the info
// dictionary info; nil info leaves the piece completion.
func (n *Network) discardSeed(h Hash, info []byte) error {
	if info == nil {
		return n.deleteSeed(h, 0)
	}
	var mi metainfo.Info
	if err := bencode.Unmarshal(info, &mi); err != nil {
		return errors.Join(fmt.Errorf("info: %w", err), n.deleteSeed(h, 0))
	}
	return n.deleteSeed(h, mi.NumPieces())
}

// dropSeed drops the probed torrent t of h and deletes its data and piece
// completion.
func (n *Network) dropSeed(t *torrent.Torrent, h Hash) error {
	pieces := 0
	if t.Info() != nil {
		pieces = t.NumPieces()
	}
	t.Drop()
	return n.deleteSeed(h, pieces)
}

// deleteSeed deletes the data of the probed torrent of h and the piece
// completion of its first pieces pieces.
func (n *Network) deleteSeed(h Hash, pieces int) error {
	var errs []error
	for i := range pieces {
		errs = append(errs, n.completion.Set(metainfo.PieceKey{InfoHash: metainfo.Hash(h), Index: i}, g.None[bool]()))
	}
	errs = append(errs, os.RemoveAll(filepath.Join(n.cfg.Seed.Dir, "data", metainfo.Hash(h).HexString())))
	return errors.Join(errs...)
}

// Probe reads the tracks of the torrent's main video file, the largest of a
// format container reads, downloading the pieces it needs from the peers the
// DHT names and keeping the torrent seeded when it downloaded any. A seed
// Seeder.Restore refused fails as its verdict does, and is left as it is. It
// needs NetworkConfig.Seed.Dir.
func (n *Network) Probe(ctx context.Context, h Hash, maxBytes int64) (Probed, error) {
	if n.seeder == nil {
		return Probed{}, errors.New("probing needs a seed directory")
	}
	if reason, ok := n.seeder.refusal(h); ok {
		return Probed{}, unprobeable(reason)
	}
	if err := n.wait(ctx); err != nil {
		return Probed{}, err
	}
	seeded := n.seeder.Has(h)
	peers := n.findPeers(ctx, h, max(n.cfg.MinPeers, enoughPeers))
	if len(peers) < n.cfg.MinPeers && !seeded {
		return Probed{}, ErrNoPeers
	}
	t, added := n.client.AddTorrentOpt(torrent.AddTorrentOpts{InfoHash: metainfo.Hash(h), Storage: n.seedStorage})
	t.AddPeers(peers)
	keep := !added
	defer func() {
		if !keep {
			_ = n.dropSeed(t, h)
		}
	}()
	timer := time.NewTimer(n.cfg.FetchTimeout)
	defer timer.Stop()
	select {
	case <-t.GotInfo():
	case <-timer.C:
		return Probed{}, ErrNoMetadata
	case <-ctx.Done():
		return Probed{}, ctx.Err()
	}
	tfs := t.Files()
	files := make([]File, len(tfs))
	for i, f := range tfs {
		files[i] = File{Path: f.DisplayPath(), Size: f.Length()}
	}
	if reason := judge(t.Name(), files); reason != rules.Accept {
		return Probed{}, unprobeable(reason)
	}
	i, ok := mainFile(files)
	if !ok {
		return Probed{}, fmt.Errorf("%w: no Matroska or MP4 file", ErrTracksUnknown)
	}
	f := tfs[i]
	r := &pieceReader{ctx: ctx, src: torrentPieces{t}, base: f.Offset(), size: f.Length(), max: maxBytes}
	info, err := container.Probe(r, f.Length())
	t.CancelPieces(0, t.NumPieces())
	probed := Probed{Path: files[i].Path, Downloaded: r.downloaded}
	if r.downloaded > 0 {
		if serr := n.seeder.Add(ctx, h, n.clientSeed(t, h), r.downloaded, t.Metainfo().InfoBytes); serr != nil {
			n.seeder.cfg.Log.Warn("seed", "err", serr)
		} else {
			keep = true
		}
	}
	switch {
	case err == nil:
		probed.Format, probed.Tracks = info.Format, info.Tracks
		return probed, nil
	case ctx.Err() != nil:
		return probed, ctx.Err()
	}
	return probed, fmt.Errorf("%w: %w", ErrTracksUnknown, err)
}

// unprobeable is the error Probe fails with for a torrent of the verdict, one
// other than rules.Accept.
func unprobeable(reason rules.Reason) error {
	if reason == rules.TooLong {
		return fmt.Errorf("%w: names too long to be judged", ErrTracksUnknown)
	}
	return ErrRefused
}

// torrentPieces is the piece layer of a client's torrent with its info.
type torrentPieces struct{ t *torrent.Torrent }

func (p torrentPieces) pieceLength() int64    { return p.t.Info().PieceLength }
func (p torrentPieces) numPieces() int        { return p.t.NumPieces() }
func (p torrentPieces) pieceSize(i int) int64 { return p.t.Info().Piece(i).Length() }
func (p torrentPieces) complete(i int) bool   { return p.t.Piece(i).State().Complete }
func (p torrentPieces) request(i int)         { p.t.Piece(i).SetPriority(torrent.PiecePriorityNow) }

func (p torrentPieces) wait(ctx context.Context, i int) error {
	tick := time.NewTicker(piecePoll)
	defer tick.Stop()
	for !p.complete(i) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	return nil
}

func (p torrentPieces) readAt(ctx context.Context, b []byte, off int64) (int, error) {
	r := p.t.NewReader()
	defer r.Close()
	r.SetReadahead(0)
	r.SetContext(ctx)
	if _, err := r.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(r, b)
}

// clientSeed is a probed torrent the client seeds.
type clientSeed struct {
	t *torrent.Torrent
	n *Network
	h Hash
	// have is the pieces t had complete when the clientSeed was made.
	have *roaring.Bitmap
}

// clientSeed returns the clientSeed of t, of h, with the pieces t has
// complete now; it takes the client's lock once per piece.
func (n *Network) clientSeed(t *torrent.Torrent, h Hash) clientSeed {
	have := roaring.New()
	for i := range t.NumPieces() {
		if t.Piece(i).State().Complete {
			have.Add(uint32(i))
		}
	}
	have.RunOptimize()
	return clientSeed{t: t, n: n, h: h, have: have}
}

func (s clientSeed) uploaded() int64 {
	st := s.t.Stats()
	return st.BytesWrittenData.Int64()
}

func (s clientSeed) needed() bool {
	if s.have.IsEmpty() {
		return false
	}
	pieces, have := s.t.NumPieces(), s.have.GetCardinality()
	for _, pc := range s.t.PeerConns() {
		if pc.Stats().RemotePieceCount >= pieces {
			continue
		}
		if pc.PeerPieces().AndCardinality(s.have) < have {
			return true
		}
	}
	return false
}

func (s clientSeed) announce() {
	done, stop, err := s.t.AnnounceToDht(explicitPort{torrent.AnacrolixDhtServerWrapper{Server: s.n.dht}})
	if err != nil {
		return
	}
	go func() {
		defer stop()
		select {
		case <-done:
		case <-time.After(announceFor):
		case <-s.n.stop:
		}
	}()
}

func (s clientSeed) remove() error { return s.n.dropSeed(s.t, s.h) }

// explicitPort announces the port the client listens on, where the
// torrent client asks for the query's source port, which a NAT in front of
// the node rewrites: Cilium's masquerade behind a NodePort, for one. Port 0,
// no listener, still asks for the source port.
type explicitPort struct{ torrent.DhtServer }

func (s explicitPort) Announce(h [20]byte, port int, implied bool) (torrent.DhtAnnounce, error) {
	return s.DhtServer.Announce(h, port, implied && port == 0)
}
