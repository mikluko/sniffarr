package sniff

import (
	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// completeOnly wraps pc to store only complete pieces: a piece without a
// record is known incomplete, so a torrent added on it gets no initial piece
// check, and marking a piece incomplete or unknown writes only to forget a
// record. A probe downloads a few pieces of a torrent of thousands.
//
// A complete piece is written through a pc that buffers, as bolt's does, so
// it survives the process being killed once Set returns.
func completeOnly(pc storage.PieceCompletion) storage.PieceCompletion {
	return completeOnlyCompletion{pc}
}

type completeOnlyCompletion struct {
	storage.PieceCompletion
}

func (c completeOnlyCompletion) Get(pk metainfo.PieceKey) (storage.Completion, error) {
	got, err := c.PieceCompletion.Get(pk)
	if err != nil || got.Err != nil {
		return got, err
	}
	return storage.Completion{Ok: true, Complete: got.Ok && got.Complete}, nil
}

func (c completeOnlyCompletion) Set(pk metainfo.PieceKey, complete g.Option[bool]) error {
	if complete.Ok && complete.Value {
		return c.setComplete(pk)
	}
	got, err := c.PieceCompletion.Get(pk)
	if err != nil {
		return err
	}
	if !got.Ok {
		return nil
	}
	return c.PieceCompletion.Set(pk, g.None[bool]())
}

func (c completeOnlyCompletion) setComplete(pk metainfo.PieceKey) error {
	if err := c.PieceCompletion.Set(pk, g.Some(true)); err != nil {
		return err
	}
	if cp, ok := c.PieceCompletion.(storage.PieceCompletionCheckpointer); ok {
		return cp.Checkpoint([]metainfo.PieceKey{pk})
	}
	return nil
}

func (c completeOnlyCompletion) Persistent() bool {
	if p, ok := c.PieceCompletion.(storage.PieceCompletionPersistenter); ok {
		return p.Persistent()
	}
	return true
}
