package exam

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// DefaultSource is where the task packages come from.
const DefaultSource = "https://itdrills.de/kubedrill"

// SourceEnv overrides the source (like --source).
const SourceEnv = "KUBEDRILL_EXAM_URL"

// Source downloads the index and the packages and keeps the last good copy
// in a cache directory, so a round can start offline after the first time.
type Source struct {
	// Base is the base URL: https://..., file:///... or, for tests, http://
	// on a loopback address.
	Base string
	// Cache is the directory for the downloaded files.
	Cache string
	// UserAgent identifies the client (no personal data).
	UserAgent string
	// Client is the HTTP client; nil means a client with a timeout.
	Client *http.Client
}

// NewSource resolves the base URL: flag, then $KUBEDRILL_EXAM_URL, then the
// default. Only https is accepted, http only on loopback addresses.
func NewSource(flag, cache, userAgent string) (*Source, error) {
	base := flag
	if base == "" {
		base = os.Getenv(SourceEnv)
	}
	if base == "" {
		base = DefaultSource
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("exam source %q: %w", base, err)
	}
	switch u.Scheme {
	case "https":
	case "file":
		if u.Path == "" || u.Host != "" && u.Host != "localhost" {
			return nil, fmt.Errorf("exam source %q: use file:///absolute/path", base)
		}
	case "http":
		if !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("exam source %q: only https is allowed (http only on localhost)", base)
		}
	default:
		return nil, fmt.Errorf("exam source %q: unsupported scheme %q", base, u.Scheme)
	}
	return &Source{Base: strings.TrimSuffix(base, "/"), Cache: cache, UserAgent: userAgent}, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// fetch downloads one file below the base, at most limit bytes.
func (s *Source) fetch(ctx context.Context, name string, limit int64) ([]byte, error) {
	target := s.Base + "/" + name
	if strings.HasPrefix(s.Base, "file://") {
		u, err := url.Parse(target)
		if err != nil {
			return nil, err
		}
		return readLimited(u.Path, limit)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if s.UserAgent != "" {
		req.Header.Set("User-Agent", s.UserAgent)
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", target, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GET %s: larger than %d bytes", target, limit)
	}
	return data, nil
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the user chose this source
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, limit)
	}
	return data, nil
}

func (s *Source) cachePath(name string) string { return filepath.Join(s.Cache, name) }

func (s *Source) save(name string, data []byte) error {
	if err := os.MkdirAll(s.Cache, 0o700); err != nil {
		return err
	}
	tmp := s.cachePath(name) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.cachePath(name))
}

// Index returns the list of exams. offline is set when the download failed
// and the cached copy was used.
func (s *Source) Index(ctx context.Context) (ix *Index, offline error, err error) {
	data, ferr := s.fetch(ctx, "exams.json", MaxIndexBytes)
	if ferr == nil {
		if ix, err = ParseIndex(data); err != nil {
			return nil, nil, err
		}
		_ = s.save("exams.json", data)
		return ix, nil, nil
	}
	data, cerr := readLimited(s.cachePath("exams.json"), MaxIndexBytes)
	if cerr != nil {
		return nil, nil, fmt.Errorf("cannot load the list of exams (%w) and there is no cached copy", ferr)
	}
	if ix, err = ParseIndex(data); err != nil {
		return nil, nil, fmt.Errorf("cached list of exams: %w", err)
	}
	return ix, ferr, nil
}

// Package returns the package of an exam: the cached copy if it has the
// version of the index, else a fresh download. Without network the cached
// copy is used (offline is then set).
func (s *Source) Package(ctx context.Context, id string) (e *Exam, offline error, err error) {
	if !idRe.MatchString(id) {
		return nil, nil, fmt.Errorf("invalid exam id %q", id)
	}
	name := id + ".json"
	cached := func() (*Exam, error) {
		data, err := readLimited(s.cachePath(name), MaxPackageBytes)
		if err != nil {
			return nil, err
		}
		return Parse(data)
	}
	ix, offline, err := s.Index(ctx)
	if err == nil && offline == nil {
		var want *IndexEntry
		for i := range ix.Exams {
			if ix.Exams[i].ID == id {
				want = &ix.Exams[i]
			}
		}
		if want == nil {
			return nil, nil, fmt.Errorf("unknown exam %q (see `kubedrill exam list`)", id)
		}
		if c, err := cached(); err == nil && c.Version == want.Version && c.ID == id {
			return c, nil, nil
		}
		data, ferr := s.fetch(ctx, "exams/"+name, MaxPackageBytes)
		if ferr != nil {
			offline = ferr
		} else {
			e, err := Parse(data)
			if err != nil {
				return nil, nil, err
			}
			if e.ID != id {
				return nil, nil, fmt.Errorf("exam package: id %q, expected %q", e.ID, id)
			}
			if e.Version != want.Version {
				return nil, nil, fmt.Errorf("exam package %s: version %s, the index announces %s (try again in a minute)", id, e.Version, want.Version)
			}
			if err := s.save(name, data); err != nil {
				return nil, nil, fmt.Errorf("caching the exam package: %w", err)
			}
			return e, nil, nil
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		offline = err
	}
	c, cerr := cached()
	if cerr != nil {
		if errors.Is(cerr, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("cannot download the exam %q (%v) and it was never downloaded before", id, offline)
		}
		return nil, nil, fmt.Errorf("cached exam package: %w", cerr)
	}
	if c.ID != id {
		return nil, nil, fmt.Errorf("cached exam package: id %q, expected %q", c.ID, id)
	}
	return c, offline, nil
}

// Cached returns the cached package of an exam without any download.
func (s *Source) Cached(id string) (*Exam, error) {
	if !idRe.MatchString(id) {
		return nil, fmt.Errorf("invalid exam id %q", id)
	}
	data, err := readLimited(s.cachePath(id+".json"), MaxPackageBytes)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}
