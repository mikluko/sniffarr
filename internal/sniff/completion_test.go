package sniff

import (
	"testing"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"github.com/stretchr/testify/require"
)

// countingCompletion counts the writes reaching a PieceCompletion.
type countingCompletion struct {
	storage.PieceCompletion
	sets int
}

func (c *countingCompletion) Set(pk metainfo.PieceKey, complete g.Option[bool]) error {
	c.sets++
	return c.PieceCompletion.Set(pk, complete)
}

func TestCompleteOnlyAbsentIsIncomplete(t *testing.T) {
	under := &countingCompletion{PieceCompletion: storage.NewMapPieceCompletion()}
	pc := completeOnly(under)
	pk := metainfo.PieceKey{Index: 3}

	c, err := pc.Get(pk)
	require.NoError(t, err)
	require.Equal(t, storage.Completion{Ok: true, Complete: false}, c, "known incomplete, so no initial check")

	require.NoError(t, pc.Set(pk, g.Some(false)))
	require.NoError(t, pc.Set(pk, g.None[bool]()))
	require.Zero(t, under.sets, "nothing recorded, nothing to write")
}

func TestCompleteOnlyRecordsComplete(t *testing.T) {
	under := &countingCompletion{PieceCompletion: storage.NewMapPieceCompletion()}
	pc := completeOnly(under)
	pk := metainfo.PieceKey{Index: 1}

	require.NoError(t, pc.Set(pk, g.Some(true)))
	c, err := pc.Get(pk)
	require.NoError(t, err)
	require.Equal(t, storage.Completion{Ok: true, Complete: true}, c)

	require.NoError(t, pc.Set(pk, g.Some(false)))
	c, err = pc.Get(pk)
	require.NoError(t, err)
	require.Equal(t, storage.Completion{Ok: true, Complete: false}, c)
	raw, err := under.Get(pk)
	require.NoError(t, err)
	require.False(t, raw.Ok, "the record is forgotten, not overwritten")
	require.Equal(t, 2, under.sets)
}

func TestCompleteOnlyForgetsStoredIncomplete(t *testing.T) {
	under := &countingCompletion{PieceCompletion: storage.NewMapPieceCompletion()}
	pk := metainfo.PieceKey{Index: 2}
	require.NoError(t, under.PieceCompletion.Set(pk, g.Some(false)))

	require.NoError(t, completeOnly(under).Set(pk, g.None[bool]()))
	raw, err := under.Get(pk)
	require.NoError(t, err)
	require.False(t, raw.Ok, "an incomplete record left by bolt is dropped")
}

func TestCompleteOnlyPersistent(t *testing.T) {
	p, ok := completeOnly(storage.NewMapPieceCompletion()).(storage.PieceCompletionPersistenter)
	require.True(t, ok)
	require.False(t, p.Persistent(), "follows the store it wraps")
}

// BenchmarkProbeCompletion replays what a probe does to the piece completion
// of a torrent of 8192 pieces: the initial check fails each piece, a few are
// downloaded, and dropSeed forgets them all.
func BenchmarkProbeCompletion(b *testing.B) {
	const pieces, downloaded = 8192, 16
	for _, bc := range []struct {
		name string
		wrap func(storage.PieceCompletion) storage.PieceCompletion
	}{
		{"bolt", func(pc storage.PieceCompletion) storage.PieceCompletion { return pc }},
		{"completeOnly", completeOnly},
	} {
		b.Run(bc.name, func(b *testing.B) {
			bolt, err := storage.NewBoltPieceCompletion(b.TempDir())
			require.NoError(b, err)
			b.Cleanup(func() { _ = bolt.Close() })
			pc := bc.wrap(bolt)
			var ih metainfo.Hash
			b.ResetTimer()
			for n := range b.N {
				ih[0], ih[1] = byte(n), byte(n>>8)
				for i := range pieces {
					if _, err := pc.Get(metainfo.PieceKey{InfoHash: ih, Index: i}); err != nil {
						b.Fatal(err)
					}
					if i >= downloaded {
						if err := pc.Set(metainfo.PieceKey{InfoHash: ih, Index: i}, g.Some(false)); err != nil {
							b.Fatal(err)
						}
					}
				}
				for i := range downloaded {
					if err := pc.Set(metainfo.PieceKey{InfoHash: ih, Index: i}, g.Some(true)); err != nil {
						b.Fatal(err)
					}
				}
				for i := range pieces {
					if err := pc.Set(metainfo.PieceKey{InfoHash: ih, Index: i}, g.None[bool]()); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
