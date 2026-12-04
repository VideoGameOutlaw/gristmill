package store

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"github.com/VideoGameOutlaw/gristmill/erasure"
	"github.com/VideoGameOutlaw/gristmill/vfs"
)

// absent marks "no object" among a key's possible values.
const absent = "\x00absent"

// modelRun drives a store and a map model with the same random operations
// while injecting drive faults. Faults are applied to at most m drives per
// epoch; between epochs every drive is repaired and the store healed.
//
// Within an epoch every drive outside the faulty set is healthy throughout,
// so every acknowledged write is on at least k healthy drives. The test
// therefore demands that every read succeeds and returns exactly the last
// acknowledged value: an error is a failure, and so is wrong data. A write
// that fails may or may not have taken effect; the model keeps both
// outcomes until a read decides.
func modelRun(t *testing.T, seed int64, steps int) (stats map[string]int) {
	r := rand.New(rand.NewSource(seed))
	shapes := [][2]int{{4, 2}, {3, 3}, {5, 3}, {2, 1}, {6, 2}}
	sh := shapes[r.Intn(len(shapes))]
	k, m := sh[0], sh[1]
	n := k + m + r.Intn(3)
	s, mems := memStore(t, n, k, m, int64(16+r.Intn(64)))
	keys := []string{"a", "b/c", "b/d", "flour", "sack/7", "z"}
	model := map[string][]string{}
	for _, key := range keys {
		model[key] = []string{absent}
	}
	faulty := map[int]bool{}
	stats = map[string]int{}
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("seed %d %d+%d on %d drives, faulty %v: %s", seed, k, m, n, faulty, fmt.Sprintf(format, args...))
	}
	check := func(key string) {
		data, _, err := s.GetObject("mill", key)
		got := string(data)
		if errors.Is(err, ErrNoSuchKey) {
			got = absent
		} else if err != nil {
			fail("get %s: %v (possible %q)", key, err, model[key])
		}
		for _, v := range model[key] {
			if v == got {
				model[key] = []string{got}
				return
			}
		}
		fail("get %s returned %q, possible %q", key, got, model[key])
	}
	endEpoch := func() {
		for d := range faulty {
			mems[d].Heal()
		}
		clear(faulty)
		rep := s.HealAll(true)
		stats["repaired"] += rep.ShardsRepaired
		if rep.Failed > 0 {
			fail("heal failed for %d objects", rep.Failed)
		}
		for _, key := range keys {
			check(key)
		}
		checkRedundancy(t, s, mems, keys, model)
		// Full redundancy means any m drives may now vanish.
		off := r.Perm(n)[:m]
		for _, d := range off {
			mems[d].SetOffline(true)
		}
		for _, key := range keys {
			check(key)
		}
		for _, d := range off {
			mems[d].SetOffline(false)
		}
		stats["epochs"]++
	}
	for step := 0; step < steps; step++ {
		key := keys[r.Intn(len(keys))]
		switch op := r.Intn(20); {
		case op < 6:
			size := r.Intn(300)
			if r.Intn(10) == 0 {
				size = 0
			}
			data := make([]byte, size)
			r.Read(data)
			_, err := s.PutObject("mill", key, bytes.NewReader(data), PutOptions{})
			if err == nil {
				model[key] = []string{string(data)}
				stats["put"]++
			} else {
				model[key] = append(model[key], string(data))
				stats["put failed"]++
			}
		case op < 11:
			check(key)
			stats["get"]++
		case op < 12:
			if err := s.DeleteObject("mill", key); err == nil {
				model[key] = []string{absent}
			} else {
				model[key] = append(model[key], absent)
			}
			stats["delete"]++
		case op < 13:
			// Healing in the middle of faults must not break anything.
			s.HealObject("mill", key, r.Intn(2) == 0)
		case op < 16 && len(faulty) < m:
			d := r.Intn(n)
			if faulty[d] {
				break
			}
			faulty[d] = true
			switch r.Intn(5) {
			case 0:
				mems[d].SetOffline(true)
				stats["fault offline"]++
			case 1:
				mems[d].Wipe()
				stats["fault wipe"]++
			case 2:
				mems[d].SetSpace(int64(r.Intn(400)))
				stats["fault enospc"]++
			case 3:
				mems[d].SetTorn(true)
				stats["fault torn"]++
			case 4:
				if mems[d].FlipBit(r, "mill/") != "" {
					stats["fault bitflip"]++
				}
			}
		case op < 18 && len(faulty) > 0:
			// More damage on a drive that is already faulty: flip a bit or
			// bring an offline drive back with stale contents.
			for d := range faulty {
				if r.Intn(2) == 0 {
					mems[d].SetOffline(false)
				} else {
					mems[d].FlipBit(r, "mill/")
				}
				break
			}
		case op < 19 && r.Intn(3) == 0:
			endEpoch()
		}
	}
	endEpoch()
	return stats
}

// checkRedundancy verifies, without using the store's own healing code,
// that every live object has a valid xl.meta of one version and a shard
// file passing every checksum on each of its k+m placement drives.
func checkRedundancy(t *testing.T, s *Store, mems []*vfs.Mem, keys []string, model map[string][]string) {
	t.Helper()
	for _, key := range keys {
		if model[key][0] == absent {
			continue
		}
		dir, _ := escapeKey(key)
		var first *Meta
		for i, d := range s.place("mill", key) {
			b, err := mems[d].ReadFile("mill/" + dir + "/" + metaFile)
			if err != nil {
				t.Fatalf("%s: shard %d: no xl.meta on drive %d", key, i, d)
			}
			meta, err := DecodeMeta(b)
			if err != nil || meta.Index != i {
				t.Fatalf("%s: drive %d xl.meta %v", key, d, err)
			}
			if first == nil {
				first = meta
			} else if !first.sameVersion(meta) {
				t.Fatalf("%s: drives disagree on the version", key)
			}
			dec, _ := erasure.NewDecoder(erasure.Layout{K: meta.K, M: meta.M, BlockSize: meta.BlockSize})
			for _, p := range meta.Parts {
				f, err := mems[d].Open(fmt.Sprintf("mill/%s/%s/part.%d", dir, hexID(meta.DataDir), p.Number))
				if err != nil || !dec.VerifyShard(f, p.Size) {
					t.Fatalf("%s: shard %d on drive %d missing or corrupt after healing", key, i, d)
				}
			}
		}
	}
}

func TestModelWithFaults(t *testing.T) {
	seeds, steps := 40, 400
	if testing.Short() {
		seeds, steps = 10, 300
	}
	total := map[string]int{}
	for seed := int64(1); seed <= int64(seeds); seed++ {
		for k, v := range modelRun(t, seed, steps) {
			total[k] += v
		}
	}
	t.Logf("operations and faults over %d runs: %v", seeds, total)
	for _, need := range []string{"put", "get", "fault offline", "fault wipe", "fault enospc", "fault torn", "fault bitflip", "repaired"} {
		if total[need] == 0 {
			t.Errorf("the run never exercised %q", need)
		}
	}
}

// The scrubber must find and repair a single flipped bit in a shard file.
func TestScrubRepairsBitRot(t *testing.T) {
	s, mems := memStore(t, 6, 4, 2, 32)
	data := bytes.Repeat([]byte("millstone "), 30)
	put(t, s, "stone", data)
	dir, _ := escapeKey("stone")
	d := s.place("mill", "stone")[1]
	var shard string
	for _, f := range mems[d].Files() {
		if bytes.Contains([]byte(f), []byte("/part.1")) && bytes.Contains([]byte(f), []byte(dir)) {
			shard = f
		}
	}
	if shard == "" || mems[d].FlipBit(rand.New(rand.NewSource(1)), shard) != shard {
		t.Fatal("no shard file to damage")
	}
	// A shallow heal only checks presence and size, so it cannot see this.
	if r, _ := s.HealObject("mill", "stone", false); len(r.Repaired) != 0 {
		t.Fatal("shallow heal repaired something")
	}
	if r, _ := s.HealObject("mill", "stone", true); len(r.Repaired) != 1 || r.Repaired[0] != 1 {
		t.Fatalf("deep heal repaired %v", r.Repaired)
	}
	checkRedundancy(t, s, mems, []string{"stone"}, map[string][]string{"stone": {string(data)}})
}

// Losing more than m drives makes reads fail cleanly, never return
// different data; writes fail without changing the object.
func TestBeyondFaultBudget(t *testing.T) {
	s, mems := memStore(t, 6, 4, 2, 32)
	put(t, s, "k", []byte("old value"))
	p := s.place("mill", "k")
	for _, d := range p[:3] {
		mems[d].SetOffline(true)
	}
	if _, _, err := s.GetObject("mill", "k"); !errors.Is(err, ErrReadQuorum) {
		t.Fatal(err)
	}
	if _, err := s.PutObject("mill", "k", bytes.NewReader([]byte("new")), PutOptions{}); !errors.Is(err, ErrWriteQuorum) {
		t.Fatal(err)
	}
	for _, d := range p[:3] {
		mems[d].SetOffline(false)
	}
	if string(get(t, s, "k")) != "old value" {
		t.Fatal("failed write changed the object")
	}
	// Two drives down: still readable, and a write needs k+1 = 5 of the
	// remaining 4, so it fails.
	mems[p[0]].SetOffline(true)
	mems[p[5]].SetOffline(true)
	if string(get(t, s, "k")) != "old value" {
		t.Fatal("read with m drives down")
	}
	if _, err := s.PutObject("mill", "k", bytes.NewReader([]byte("new")), PutOptions{}); !errors.Is(err, ErrWriteQuorum) {
		t.Fatal(err)
	}
}
