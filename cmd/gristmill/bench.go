package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/VideoGameOutlaw/gristmill/rs"
	"github.com/VideoGameOutlaw/gristmill/s3"
	"github.com/VideoGameOutlaw/gristmill/store"
)

func mbps(bytes int64, d time.Duration) float64 { return float64(bytes) / d.Seconds() / (1 << 20) }

// codecBench encodes 1 MiB stripes for about a second, then reconstructs
// with m data shards lost (the costliest pattern).
func codecBench(k, m int) (enc, dec float64) {
	c, _ := rs.New(k, m)
	const stripe = 1 << 20
	n := stripe / k
	r := rand.New(rand.NewSource(1))
	shards := make([][]byte, k+m)
	for i := range shards {
		shards[i] = make([]byte, n)
		if i < k {
			r.Read(shards[i])
		}
	}
	var done int64
	start := time.Now()
	for time.Since(start) < time.Second {
		c.Encode(shards)
		done += int64(n * k)
	}
	enc = mbps(done, time.Since(start))
	work := make([][]byte, k+m)
	done = 0
	start = time.Now()
	for time.Since(start) < time.Second {
		copy(work, shards)
		for i := 0; i < m; i++ {
			work[i] = nil
		}
		c.ReconstructData(work)
		done += int64(n * k)
	}
	return enc, mbps(done, time.Since(start))
}

func bench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	dir := fs.String("dir", "", "scratch directory for drive directories (emptied first)")
	mb := fs.Int("mb", 64, "megabytes per PUT/GET object")
	fs.Parse(args)
	fmt.Printf("GOMAXPROCS=%d %s/%s\n\n", runtime.GOMAXPROCS(0), runtime.GOOS, runtime.GOARCH)
	fmt.Println("Reed-Solomon codec, one goroutine, 1 MiB stripes (MiB/s of data):")
	for _, sh := range [][2]int{{4, 2}, {8, 4}, {12, 4}} {
		e, d := codecBench(sh[0], sh[1])
		fmt.Printf("  %2d+%d  encode %7.0f   reconstruct %d lost data shards %7.0f\n", sh[0], sh[1], e, sh[1], d)
	}
	if *dir == "" {
		return nil
	}
	os.RemoveAll(*dir)
	drives, err := openDrives(*dir, 6)
	if err != nil {
		return err
	}
	defer os.RemoveAll(*dir)
	st, err := store.New(store.Config{Drives: drives, K: 4, M: 2})
	if err != nil {
		return err
	}
	st.MakeBucket("bench")
	const access, secret = "BENCHACCESSKEY000001", "bench-secret-made-up-for-this-run-only"
	srv := &s3.Server{Store: st, Auth: &s3.Verifier{Keys: map[string]string{access: secret}, Region: "us-east-1", Service: "s3"}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	hs := &http.Server{Handler: srv}
	go hs.Serve(ln)
	defer hs.Close()
	base := "http://" + ln.Addr().String()
	size := int64(*mb) << 20
	data := make([]byte, size)
	rand.New(rand.NewSource(2)).Read(data)
	const objects = 4
	start := time.Now()
	for i := 0; i < objects; i++ {
		req, _ := http.NewRequest("PUT", fmt.Sprintf("%s/bench/obj-%d", base, i), bytes.NewReader(data))
		s3.SignRequest(req, access, secret, "us-east-1", "UNSIGNED-PAYLOAD", time.Now())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("PUT status %d", resp.StatusCode)
		}
	}
	put := time.Since(start)
	start = time.Now()
	for i := 0; i < objects; i++ {
		req, _ := http.NewRequest("GET", fmt.Sprintf("%s/bench/obj-%d", base, i), nil)
		s3.SignRequest(req, access, secret, "us-east-1", "UNSIGNED-PAYLOAD", time.Now())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if n != size {
			return fmt.Errorf("GET returned %d bytes", n)
		}
	}
	get := time.Since(start)
	fmt.Printf("\nS3 over loopback, 4+2 on 6 drive directories, %d objects of %d MiB, unsigned payload:\n", objects, *mb)
	fmt.Printf("  PUT %6.0f MiB/s   GET %6.0f MiB/s\n", mbps(objects*size, put), mbps(objects*size, get))
	// Replace one drive with an empty one and heal everything.
	os.RemoveAll(filepath.Join(*dir, "drive-0"))
	os.MkdirAll(filepath.Join(*dir, "drive-0"), 0o755)
	rep := st.HealAll(false)
	fmt.Printf("\nHealing after replacing drive-0: %d objects, %d shards rebuilt in %v", rep.Objects, rep.ShardsRepaired, rep.Duration.Round(time.Millisecond))
	if rep.ShardsRepaired > 0 {
		perGB := rep.Duration.Seconds() / (float64(int64(rep.ShardsRepaired)*size/4) / (1 << 30))
		fmt.Printf(" (%.1f s per GiB of rebuilt shards, %.1f s per GiB of object data healed)\n", perGB, rep.Duration.Seconds()/(float64(int64(rep.ShardsRepaired)*size)/(1<<30)))
	} else {
		fmt.Println()
	}
	rep = st.HealAll(true)
	fmt.Printf("Deep scrub of everything afterwards: %d objects, %d repaired, %v\n", rep.Objects, rep.ShardsRepaired, rep.Duration.Round(time.Millisecond))
	return nil
}
