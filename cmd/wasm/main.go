//go:build js && wasm

// Command wasm exposes the real store, running on in-memory drives, to the
// browser page.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"syscall/js"

	"github.com/VideoGameOutlaw/gristmill/store"
	"github.com/VideoGameOutlaw/gristmill/vfs"
)

const bucket = "mill"

var (
	st   *store.Store
	mems []*vfs.Mem
	rng  = rand.New(rand.NewSource(1))
)

func reply(v any) any {
	b, _ := json.Marshal(v)
	return string(b)
}

func fail(err error) any { return reply(map[string]string{"error": err.Error()}) }

func initMill(k, m, n int) error {
	mems = make([]*vfs.Mem, n)
	drives := make([]vfs.FS, n)
	for i := range mems {
		mems[i] = vfs.NewMem()
		drives[i] = mems[i]
	}
	var err error
	// Small stripes so that a short text already spans several of them.
	st, err = store.New(store.Config{Drives: drives, K: k, M: m, BlockSize: 16 * int64(k)})
	if err != nil {
		return err
	}
	return st.MakeBucket(bucket)
}

func state() any {
	type drive struct {
		ID      string `json:"id"`
		Offline bool   `json:"offline"`
	}
	type obj struct {
		Key    string             `json:"key"`
		Size   int64              `json:"size"`
		ETag   string             `json:"etag"`
		Hash   float64            `json:"hash"` // ring position in [0,1)
		Dist   []int              `json:"dist"`
		Shards []store.ShardState `json:"shards"`
		Blocks int                `json:"blocks"`
		Read   bool               `json:"readable"`
	}
	out := struct {
		Drives []drive   `json:"drives"`
		Ring   []float64 `json:"ring"`
		RingD  []int     `json:"ringDrive"`
		Objs   []obj     `json:"objects"`
	}{}
	for i, m := range mems {
		_, err := m.ReadDir("")
		out.Drives = append(out.Drives, drive{ID: fmt.Sprintf("drive-%d", i), Offline: err != nil})
	}
	hs, ds := st.RingPoints()
	for i, h := range hs {
		out.Ring = append(out.Ring, float64(h>>11)/float64(1<<53))
		out.RingD = append(out.RingD, ds[i])
	}
	out.Objs = []obj{}
	// Keys includes objects that cannot be read at the moment.
	for _, k := range st.Keys(bucket) {
		in, err := st.Inspect(bucket, k)
		if err != nil {
			continue
		}
		o := obj{Key: k, Size: in.Info.Size, ETag: in.Info.ETag, Hash: float64(store.PlacementHash(bucket, k)>>11) / float64(1<<53),
			Dist: in.Dist, Shards: in.Shards, Read: in.Readable}
		if len(in.BlocksPerPart) > 0 {
			o.Blocks = in.BlocksPerPart[0]
		}
		out.Objs = append(out.Objs, o)
	}
	return reply(out)
}

func main() {
	g := js.Global()
	g.Set("gmInit", js.FuncOf(func(_ js.Value, a []js.Value) any {
		if err := initMill(a[0].Int(), a[1].Int(), a[2].Int()); err != nil {
			return fail(err)
		}
		return state()
	}))
	g.Set("gmPut", js.FuncOf(func(_ js.Value, a []js.Value) any {
		data := make([]byte, a[1].Get("length").Int())
		js.CopyBytesToGo(data, a[1])
		_, err := st.PutObject(bucket, a[0].String(), bytes.NewReader(data), store.PutOptions{ContentType: a[2].String()})
		if err != nil {
			return fail(err)
		}
		return state()
	}))
	g.Set("gmGet", js.FuncOf(func(_ js.Value, a []js.Value) any {
		o, err := st.Open(bucket, a[0].String())
		if err != nil {
			return fail(err)
		}
		defer o.Close()
		var buf bytes.Buffer
		if err := o.ReadRange(0, o.Info.Size, &buf); err != nil {
			return fail(err)
		}
		arr := js.Global().Get("Uint8Array").New(buf.Len())
		js.CopyBytesToJS(arr, buf.Bytes())
		js.Global().Set("gmLastRead", arr)
		return reply(map[string]any{"size": buf.Len(), "type": o.Info.ContentType, "bad": o.Bad})
	}))
	g.Set("gmState", js.FuncOf(func(js.Value, []js.Value) any { return state() }))
	g.Set("gmToggle", js.FuncOf(func(_ js.Value, a []js.Value) any {
		m := mems[a[0].Int()]
		_, err := m.ReadDir("")
		m.SetOffline(err == nil)
		return state()
	}))
	g.Set("gmWipe", js.FuncOf(func(_ js.Value, a []js.Value) any {
		mems[a[0].Int()].Wipe()
		return state()
	}))
	g.Set("gmFlip", js.FuncOf(func(_ js.Value, a []js.Value) any {
		p := mems[a[0].Int()].FlipBit(rng, "/part.")
		return reply(map[string]string{"path": p})
	}))
	g.Set("gmScrub", js.FuncOf(func(js.Value, []js.Value) any {
		r := st.HealAll(true)
		return reply(map[string]any{"objects": r.Objects, "repaired": r.ShardsRepaired, "failed": r.Failed})
	}))
	g.Set("gmCoeff", js.FuncOf(func(_ js.Value, a []js.Value) any {
		k, m := st.K(), st.M()
		rows := [][]int{}
		for i := 0; i < m; i++ {
			row := []int{}
			for j := 0; j < k; j++ {
				row = append(row, int(store.Coefficient(k, m, k+i, j)))
			}
			rows = append(rows, row)
		}
		return reply(rows)
	}))
	g.Get("document").Get("documentElement").Call("setAttribute", "data-wasm", "yes")
	select {}
}
