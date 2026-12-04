// Command gristmill runs the object store's S3 server, signs presigned
// URLs, and measures throughput.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/VideoGameOutlaw/gristmill/s3"
	"github.com/VideoGameOutlaw/gristmill/store"
	"github.com/VideoGameOutlaw/gristmill/vfs"
)

const usage = `usage:
  gristmill serve   -dir DATA [-drives 6] [-k 4] [-m 2] [-listen 127.0.0.1:9000] [-scrub 1h]
  gristmill presign [-method GET] [-expires 1h] URL
  gristmill bench   -dir SCRATCH [-mb 64]

serve and presign read the key pair from GRISTMILL_ACCESS_KEY and
GRISTMILL_SECRET_KEY. The server only listens on loopback addresses.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "presign":
		err = presign(os.Args[2:])
	case "bench":
		err = bench(os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gristmill:", err)
		os.Exit(1)
	}
}

func keys() (string, string, error) {
	a, s := os.Getenv("GRISTMILL_ACCESS_KEY"), os.Getenv("GRISTMILL_SECRET_KEY")
	if a == "" || s == "" {
		return "", "", fmt.Errorf("set GRISTMILL_ACCESS_KEY and GRISTMILL_SECRET_KEY")
	}
	return a, s, nil
}

// openDrives makes n drive directories under dir.
func openDrives(dir string, n int) ([]vfs.FS, error) {
	var ds []vfs.FS
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, fmt.Sprintf("drive-%d", i))
		if err := os.MkdirAll(p, 0o755); err != nil {
			return nil, err
		}
		ds = append(ds, vfs.Dir{Root: p})
	}
	return ds, nil
}

func loopbackOnly(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("refusing to listen on %s: only loopback addresses are allowed", addr)
	}
	return nil
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	dir := fs.String("dir", "", "data directory (drives are made inside)")
	n := fs.Int("drives", 6, "number of drive directories")
	k := fs.Int("k", 4, "data shards")
	m := fs.Int("m", 2, "parity shards")
	listen := fs.String("listen", "127.0.0.1:9000", "loopback address to listen on")
	region := fs.String("region", "us-east-1", "region clients sign for")
	scrub := fs.Duration("scrub", time.Hour, "deep scrub interval (0 disables)")
	fs.Parse(args)
	if *dir == "" {
		return fmt.Errorf("-dir is required")
	}
	if err := loopbackOnly(*listen); err != nil {
		return err
	}
	access, secret, err := keys()
	if err != nil {
		return err
	}
	drives, err := openDrives(*dir, *n)
	if err != nil {
		return err
	}
	st, err := store.New(store.Config{Drives: drives, K: *k, M: *m})
	if err != nil {
		return err
	}
	if *scrub > 0 {
		stop := st.StartScrubber(*scrub, func(r store.HealReport) {
			log.Printf("scrub: %d objects, %d shards repaired, %d purged, %d failed in %v", r.Objects, r.ShardsRepaired, r.Purged, r.Failed, r.Duration)
		})
		defer stop()
	}
	srv := &s3.Server{Store: st, Auth: &s3.Verifier{Keys: map[string]string{access: secret}, Region: *region, Service: "s3"}, Log: func(s string) { log.Print(s) }}
	log.Printf("gristmill: %d drives in %s, %d+%d erasure coding, listening on http://%s", *n, *dir, *k, *m, *listen)
	return (&http.Server{Addr: *listen, Handler: srv, ReadHeaderTimeout: 10 * time.Second}).ListenAndServe()
}

func presign(args []string) error {
	fs := flag.NewFlagSet("presign", flag.ExitOnError)
	method := fs.String("method", "GET", "HTTP method the URL is for")
	expires := fs.Duration("expires", time.Hour, "validity")
	region := fs.String("region", "us-east-1", "region")
	fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("presign needs one URL")
	}
	access, secret, err := keys()
	if err != nil {
		return err
	}
	u, err := s3.Presign(strings.ToUpper(*method), fs.Arg(0), access, secret, *region, time.Now(), *expires)
	if err != nil {
		return err
	}
	fmt.Println(u)
	return nil
}
