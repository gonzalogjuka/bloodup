package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	maxArchive = 512 << 20
	maxText    = 8 << 20
)

var repoRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// releases reads Blood's GitHub releases.
type releases struct {
	api, web string // base URLs
	repo     string
	client   *http.Client
	idle     time.Duration // give up after this long without data
}

func defaultReleases() releases {
	// The same variables, in the same order, as blood itself.
	repo := "anomalyco/blood"
	for _, name := range []string{"BLOOD_TOOLCHAIN_REPO", "BLOOD_RELEASE_REPO"} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			repo = v
			break
		}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: 30 * time.Second}).DialContext
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" {
				return errors.New("refusing a redirect that is not https")
			}
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
	return releases{api: "https://api.github.com", web: "https://github.com", repo: repo, client: client, idle: time.Minute}
}

// idleBody cancels its request when no data arrives for a while. A limit on the whole download
// would instead punish slow connections that are making progress.
type idleBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	idle   time.Duration
}

func (b idleBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.ctx.Err() != nil {
		return n, context.Cause(b.ctx)
	}
	b.timer.Reset(b.idle)
	return n, err
}

func (b idleBody) Close() error {
	b.timer.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}

// offline reads BLOOD_OFFLINE the way blood does.
func offline() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("BLOOD_OFFLINE"))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

func (r releases) get(ctx context.Context, url string) (*http.Response, error) {
	if offline() {
		return nil, errors.New("BLOOD_OFFLINE is set, so nothing was downloaded")
	}
	if !repoRE.MatchString(r.repo) || strings.Contains(r.repo, "..") {
		return nil, fmt.Errorf("invalid release repository %q: expected owner/repo", r.repo)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(r.idle, func() { cancel(fmt.Errorf("no data arrived for %v", r.idle)) })
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		cancel(nil)
		return nil, err
	}
	req.Header.Set("User-Agent", "bloodup")
	res, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		timer.Stop()
		cancel(nil)
		return nil, err
	}
	res.Body = idleBody{res.Body, ctx, cancel, timer, r.idle}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		if res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusTooManyRequests {
			return nil, fmt.Errorf("GitHub refused the request (%s), probably its hourly limit; try later or name a version", res.Status)
		}
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return res, nil
}

func (r releases) text(ctx context.Context, url string) ([]byte, error) {
	res, err := r.get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxText+1))
	if err == nil && len(b) > maxText {
		err = fmt.Errorf("%s: response is too big", url)
	}
	return b, err
}

func archiveName(v version) string { return fmt.Sprintf("blood-%s-windows-x86_64.zip", v) }

// available lists stable versions that have a Windows archive, newest first.
func (r releases) available(ctx context.Context) ([]version, error) {
	b, err := r.text(ctx, fmt.Sprintf("%s/repos/%s/releases?per_page=100", r.api, r.repo))
	if err != nil {
		return nil, err
	}
	var rels []struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(b, &rels); err != nil {
		return nil, fmt.Errorf("reading the release list: %w", err)
	}
	var out []version
	for _, rel := range rels {
		v, err := parseVersion(strings.TrimPrefix(rel.Tag, "v"))
		if err != nil || rel.Draft || rel.Prerelease {
			continue
		}
		for _, as := range rel.Assets {
			if as.Name == archiveName(v) {
				out = append(out, v)
				break
			}
		}
	}
	slices.SortFunc(out, newestFirst)
	return out, nil
}

func (r releases) latest(ctx context.Context) (version, error) {
	vs, err := r.available(ctx)
	if err != nil {
		return version{}, err
	}
	if len(vs) == 0 {
		return version{}, errors.New("no release has a Windows archive")
	}
	return vs[0], nil
}

// fetch downloads v's archive into f and checks it against the release's SHA256SUMS.txt.
func (r releases) fetch(ctx context.Context, v version, f *os.File) error {
	base := fmt.Sprintf("%s/%s/releases/download/v%s/", r.web, r.repo, v)
	sums, err := r.text(ctx, base+"SHA256SUMS.txt")
	if err != nil {
		return err
	}
	want, err := findSum(string(sums), archiveName(v))
	if err != nil {
		return err
	}
	res, err := r.get(ctx, base+archiveName(v))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(res.Body, maxArchive+1))
	if err != nil {
		return fmt.Errorf("downloading %s: %w", archiveName(v), err)
	}
	if n > maxArchive {
		return fmt.Errorf("%s is bigger than the %d MiB limit", archiveName(v), maxArchive>>20)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s does not match its checksum\n  expected %s\n  got      %s", archiveName(v), want, got)
	}
	return nil
}

func findSum(sums, name string) (string, error) {
	found := ""
	for line := range strings.Lines(sums) {
		f := strings.Fields(line)
		if len(f) != 2 || strings.TrimPrefix(f[1], "*") != name {
			continue
		}
		sum := strings.ToLower(f[0])
		if b, err := hex.DecodeString(sum); err != nil || len(b) != sha256.Size {
			return "", fmt.Errorf("SHA256SUMS.txt has an invalid checksum for %s", name)
		}
		if found != "" && found != sum {
			return "", fmt.Errorf("SHA256SUMS.txt lists %s twice", name)
		}
		found = sum
	}
	if found == "" {
		return "", fmt.Errorf("SHA256SUMS.txt does not list %s", name)
	}
	return found, nil
}
