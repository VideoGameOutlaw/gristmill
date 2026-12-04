package store

import (
	"errors"
	"sort"
	"strings"
)

// --- listing ---

// ListResult is one page of a listing.
type ListResult struct {
	Objects     []ObjectInfo
	Prefixes    []string
	IsTruncated bool
	// Next is the key or common prefix to continue after.
	Next string
	// Unreadable counts keys in this page's range that were left out
	// because fewer than k copies of them remain (every drive answered,
	// so they are damaged, not merely out of reach).
	Unreadable int
}

// keys returns the union of object names in a bucket across drives, sorted.
func (s *Store) keys(bucket string) []string {
	set := map[string]bool{}
	for _, d := range s.drives {
		names, _ := d.ReadDir(bucket)
		for _, n := range names {
			if k, ok := unescapeKey(n); ok {
				set[k] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ListObjects lists up to max entries (objects plus common prefixes) with
// keys after `after` that start with prefix. With a delimiter, keys that
// contain it after the prefix are rolled up into one common prefix each.
// `after` may be a common prefix returned as Next, in which case all keys
// under it are skipped. An object that cannot be read because drives are
// silent makes the whole listing fail with ErrReadQuorum, since it may be
// an acknowledged object; one that every drive answered for but that has
// fewer than k copies left is left out and counted in Unreadable.
func (s *Store) ListObjects(bucket, prefix, delimiter, after string, max int) (ListResult, error) {
	var res ListResult
	if !s.BucketExists(bucket) {
		return res, ErrNoSuchBucket
	}
	if max <= 0 {
		return res, nil
	}
	skipUnder := ""
	if delimiter != "" && strings.HasSuffix(after, delimiter) && strings.HasPrefix(after, prefix) && len(after) > len(prefix) {
		skipUnder = after
	}
	for _, k := range s.keys(bucket) {
		if !strings.HasPrefix(k, prefix) || k <= after || (skipUnder != "" && strings.HasPrefix(k, skipUnder)) {
			continue
		}
		if delimiter != "" {
			if i := strings.Index(k[len(prefix):], delimiter); i >= 0 {
				cp := k[:len(prefix)+i+len(delimiter)]
				if len(res.Prefixes) > 0 && res.Prefixes[len(res.Prefixes)-1] == cp {
					continue
				}
				if len(res.Objects)+len(res.Prefixes) == max {
					res.IsTruncated = true
					return res, nil
				}
				res.Prefixes = append(res.Prefixes, cp)
				res.Next = cp
				skipUnder = cp
				continue
			}
		}
		info, err := s.StatObject(bucket, k)
		switch {
		case errors.Is(err, errDangling):
			res.Unreadable++
			continue
		case errors.Is(err, ErrNoSuchKey):
			continue
		case err != nil:
			return ListResult{}, err
		}
		if len(res.Objects)+len(res.Prefixes) == max {
			res.IsTruncated = true
			return res, nil
		}
		res.Objects = append(res.Objects, info)
		res.Next = k
	}
	return res, nil
}
