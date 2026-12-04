package store

import (
	"fmt"

	"github.com/VideoGameOutlaw/gristmill/erasure"
	"github.com/VideoGameOutlaw/gristmill/placement"
	"github.com/VideoGameOutlaw/gristmill/rs"
)

// ShardState is what one placement drive holds for an object, for display.
type ShardState struct {
	Drive int
	// Meta is "ok", "missing", "stale" (an older or other version),
	// "corrupt" or "offline".
	Meta string
	// Blocks[p][b] is true when block b of part p is present and its
	// checksum holds. Nil when the drive has no usable copy.
	Blocks [][]bool
}

// Inspection describes an object's layout and the state of every shard.
type Inspection struct {
	Info   ObjectInfo
	Dist   []int
	Shards []ShardState
	// BlocksPerPart lists the number of stripes in each part.
	BlocksPerPart []int
	ShardBlock    int64 // bytes per shard of a full block
	Readable      bool
}

// Inspect reads every placement drive's metadata and verifies every shard
// block of the current version. It is meant for small objects (the browser
// page); it reads everything.
func (s *Store) Inspect(bucket, key string) (*Inspection, error) {
	dir, err := escapeKey(key)
	if err != nil {
		return nil, err
	}
	l := s.lock(bucket, key)
	l.RLock()
	defer l.RUnlock()
	ms, err := s.readMetas(bucket, key)
	if err != nil {
		return nil, err
	}
	v, _, perr := s.pick(ms)
	if v == nil {
		// Unreadable: show the newest copy that is left.
		for _, m := range ms.metas {
			if m != nil && (v == nil || m.newer(v)) {
				v = m
			}
		}
		if v == nil {
			return nil, perr
		}
	}
	in := &Inspection{Info: infoOf(bucket, key, v), Dist: ms.dist, Readable: perr == nil}
	lay := erasure.Layout{K: v.K, M: v.M, BlockSize: v.BlockSize}
	in.ShardBlock = lay.ShardBlock(v.BlockSize)
	for _, p := range v.Parts {
		in.BlocksPerPart = append(in.BlocksPerPart, int((p.Size+v.BlockSize-1)/v.BlockSize))
	}
	dec, err := erasure.NewDecoder(lay)
	if err != nil {
		return nil, err
	}
	for i, d := range ms.dist {
		st := ShardState{Drive: d}
		switch {
		case !ms.online[i]:
			st.Meta = "offline"
		case ms.metas[i] == nil:
			b, err := s.drives[d].ReadFile(bucket + "/" + dir + "/" + metaFile)
			if err != nil {
				st.Meta = "missing"
			} else if _, err := DecodeMeta(b); err != nil {
				st.Meta = "corrupt"
			} else {
				st.Meta = "stale"
			}
		case !ms.metas[i].sameVersion(v):
			st.Meta = "stale"
		default:
			st.Meta = "ok"
		}
		if st.Meta == "ok" && !v.Deleted {
			for pi, p := range v.Parts {
				blocks := make([]bool, in.BlocksPerPart[pi])
				r, err := s.drives[d].Open(fmt.Sprintf("%s/%s/%s/part.%d", bucket, dir, hexID(v.DataDir), p.Number))
				if err == nil {
					for b := range blocks {
						blocks[b] = dec.BlockOK(r, p.Size, int64(b))
					}
					r.Close()
				}
				st.Blocks = append(st.Blocks, blocks)
			}
		}
		in.Shards = append(in.Shards, st)
	}
	return in, nil
}

// RingPoints returns the placement ring for drawing: hash points and the
// drive each belongs to.
func (s *Store) RingPoints() (hashes []uint64, drives []int) { return s.ring.Points() }

// PlacementHash is the ring position of an object name.
func PlacementHash(bucket, key string) uint64 { return placement.Hash(bucket + "/" + key) }

// Coefficient returns the Reed-Solomon generator entry used for a k+m code.
func Coefficient(k, m, row, col int) byte {
	c, err := rs.New(k, m)
	if err != nil {
		return 0
	}
	return c.Coefficient(row, col)
}

// Keys returns every object name found on any drive, readable or not.
func (s *Store) Keys(bucket string) []string { return s.keys(bucket) }
