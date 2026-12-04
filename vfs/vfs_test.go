package vfs

import (
	"errors"
	"io/fs"
	"math/rand"
	"reflect"
	"syscall"
	"testing"
)

// Both drives must behave the same for the operations the store uses.
func TestDirAndMemAgree(t *testing.T) {
	for name, d := range map[string]FS{"dir": Dir{Root: t.TempDir()}, "mem": NewMem()} {
		t.Run(name, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(d.MkdirAll("a/tmp/x"))
			must(WriteFile(d, "a/tmp/x/part.1", []byte("hello")))
			must(WriteFile(d, "a/tmp/meta", []byte("m1")))
			must(d.MkdirAll("a/obj"))
			must(d.Rename("a/tmp/x", "a/obj/data"))
			must(d.Rename("a/tmp/meta", "a/obj/meta"))
			must(WriteFile(d, "a/tmp/meta2", []byte("m2")))
			must(d.Rename("a/tmp/meta2", "a/obj/meta"))
			b, err := d.ReadFile("a/obj/meta")
			must(err)
			if string(b) != "m2" {
				t.Fatal(string(b))
			}
			r, err := d.Open("a/obj/data/part.1")
			must(err)
			buf := make([]byte, 3)
			if _, err := r.ReadAt(buf, 2); err != nil || string(buf) != "llo" || r.Size() != 5 {
				t.Fatal(err, string(buf))
			}
			r.Close()
			names, err := d.ReadDir("a/obj")
			must(err)
			if !reflect.DeepEqual(names, []string{"data", "meta"}) {
				t.Fatal(names)
			}
			if _, err := d.ReadFile("a/none"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if _, err := d.ReadDir("nothing"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			must(d.RemoveAll("a/obj"))
			if _, err := d.Open("a/obj/data/part.1"); !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			names, _ = d.ReadDir("a")
			if !reflect.DeepEqual(names, []string{"tmp"}) {
				t.Fatal(names)
			}
		})
	}
}

func TestMemFaults(t *testing.T) {
	m := NewMem()
	m.MkdirAll("d")
	m.SetSpace(4)
	if err := WriteFile(m, "d/f", []byte("abcdef")); !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	if b, _ := m.ReadFile("d/f"); string(b) != "abcd" {
		t.Fatal(string(b))
	}
	m.Heal()
	m.SetTorn(true)
	if err := WriteFile(m, "d/g", []byte("abcdef")); err != nil {
		t.Fatal("torn writes must report success")
	}
	if b, _ := m.ReadFile("d/g"); string(b) != "abc" {
		t.Fatal(string(b))
	}
	m.Heal()
	m.SetOffline(true)
	if _, err := m.ReadFile("d/g"); !errors.Is(err, ErrOffline) {
		t.Fatal(err)
	}
	m.SetOffline(false)
	before, _ := m.ReadFile("d/g")
	r, _ := m.Open("d/g")
	if p := m.FlipBit(rand.New(rand.NewSource(1)), "d/g"); p != "d/g" {
		t.Fatal(p)
	}
	after, _ := m.ReadFile("d/g")
	diff := 0
	for i := range after {
		for x := after[i] ^ before[i]; x != 0; x &= x - 1 {
			diff++
		}
	}
	if diff != 1 {
		t.Fatalf("%d bits differ", diff)
	}
	old := make([]byte, 3)
	r.ReadAt(old, 0)
	if string(old) != string(before) {
		t.Fatal("open reader changed")
	}
	m.Wipe()
	if len(m.Files()) != 0 {
		t.Fatal("wipe")
	}
}
