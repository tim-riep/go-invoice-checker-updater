package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Limits on what a download may cost. They leave room above the largest
// artifacts known today.
const (
	maxDownload = 64 << 20  // bytes of one download
	maxFile     = 32 << 20  // unpacked bytes of one file in an archive
	maxArchive  = 256 << 20 // unpacked bytes of all files in an archive
	maxEntries  = 5000      // files in an archive
)

type web struct {
	client  *http.Client
	retries int
	wait    time.Duration // before the first retry; it doubles each time
}

func newWeb(client *http.Client) *web {
	if client == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = 30 * time.Second
		client = &http.Client{Transport: t, Timeout: 2 * time.Minute}
	}
	c := *client
	own := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("redirect to %s leaves https", req.URL.Redacted())
		}
		if own != nil {
			return own(req, via)
		}
		return nil
	}
	return &web{client: &c, retries: 2, wait: time.Second}
}

type response struct {
	body        []byte
	contentType string
}

type statusError struct {
	url    string
	status int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s: status %d %s", e.url, e.status, http.StatusText(e.status))
}

var errTooLarge = errors.New("larger than allowed")

// get downloads a link, up to a limit, and tries again after errors that may
// pass.
func (w *web) get(ctx context.Context, link string, limit int64) (response, error) {
	wait := w.wait
	for try := 0; ; try++ {
		r, err := w.once(ctx, link, limit)
		if err == nil || try >= w.retries || !temporary(err) {
			return r, err
		}
		select {
		case <-ctx.Done():
			return r, ctx.Err()
		case <-time.After(wait):
			wait *= 2
		}
	}
}

func temporary(err error) bool {
	var s *statusError
	if errors.As(err, &s) {
		return s.status >= 500 || s.status == http.StatusTooManyRequests || s.status == http.StatusRequestTimeout
	}
	return !errors.Is(err, errTooLarge) && !errors.Is(err, errNotHTTPS)
}

var errNotHTTPS = errors.New("not an https link")

func (w *web) once(ctx context.Context, link string, limit int64) (response, error) {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return response{}, fmt.Errorf("%q: %w", link, errNotHTTPS)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return response{}, err
	}
	req.Header.Set("User-Agent", "go-invoice-checker-updater")
	resp, err := w.client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return response{}, &statusError{link, resp.StatusCode}
	}
	data, err := readAll(resp.Body, limit)
	if err != nil {
		return response{}, fmt.Errorf("%s: %w", link, err)
	}
	return response{data, resp.Header.Get("Content-Type")}, nil
}

func readAll(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, fmt.Errorf("%w, %d bytes", errTooLarge, limit)
	}
	return data, err
}

// latest downloads the release marked as latest, which is always the highest
// number of the highest major.
func (u *Updater) latest(ctx context.Context) ([]byte, error) {
	r, err := u.web.get(ctx, "https://github.com/"+u.repo+"/releases/latest/download/"+assetName, maxDownload)
	return r.body, err
}

func (u *Updater) download(ctx context.Context, major, number int) ([]byte, error) {
	r, err := u.web.get(ctx, "https://github.com/"+u.repo+"/releases/download/"+tag(major, number)+"/"+assetName, maxDownload)
	return r.body, err
}

// highest returns the highest number released in a major. It asks the API of
// GitHub, which allows few requests without an account, so it is used only when
// the latest release does not do.
func (u *Updater) highest(ctx context.Context, major int) (int, error) {
	const size = 100
	highest := -1
	for page := 1; ; page++ {
		r, err := u.web.get(ctx, fmt.Sprintf("https://api.github.com/repos/%s/releases?per_page=%d&page=%d", u.repo, size, page), maxDownload)
		if err != nil {
			return 0, err
		}
		var releases []struct {
			Tag   string `json:"tag_name"`
			Draft bool   `json:"draft"`
		}
		if err := json.Unmarshal(r.body, &releases); err != nil {
			return 0, fmt.Errorf("list of releases: %w", err)
		}
		for _, r := range releases {
			if m, n, ok := parseTag(r.Tag); ok && !r.Draft && m == major {
				highest = max(highest, n)
			}
		}
		if len(releases) < size {
			break
		}
	}
	if highest < 0 {
		return 0, fmt.Errorf("%s has no release of major %d", u.repo, major)
	}
	return highest, nil
}

// unzip returns the files of an archive that want names. It refuses the whole
// archive if any path could leave it, a path occurs twice, a link is in it or
// it unpacks to more than allowed, whatever its directory claims.
func unzip(data []byte, want func(path string) bool) (map[string][]byte, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	if len(z.File) > maxEntries {
		return nil, fmt.Errorf("archive has %d entries, allowed are %d", len(z.File), maxEntries)
	}
	out, seen := map[string][]byte{}, map[string]bool{}
	left := uint64(maxArchive)
	for _, e := range z.File {
		if !safePath(strings.TrimSuffix(e.Name, "/")) {
			return nil, fmt.Errorf("archive has the unsafe path %q", e.Name)
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("archive has %q twice", e.Name)
		}
		seen[e.Name] = true
		if e.FileInfo().IsDir() {
			continue
		}
		if !e.Mode().IsRegular() {
			return nil, fmt.Errorf("archive has %q, which is not a regular file", e.Name)
		}
		if e.UncompressedSize64 > left {
			return nil, fmt.Errorf("archive unpacks to more than %d bytes", uint64(maxArchive))
		}
		left -= e.UncompressedSize64
		if !want(e.Name) {
			continue
		}
		// archive/zip fails if a file is longer than its directory entry says.
		r, err := e.Open()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		content, err := readAll(r, maxFile)
		r.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name, err)
		}
		out[e.Name] = content
	}
	return out, nil
}
