// Package update finds a newer release of localci, installs it over the running binary and restarts the server in place.
//
// Only one thing can ever be installed: the maintainer's latest release, newer than what runs, whose checksums.txt
// carries the maintainer's signature. The key is in the binary, so neither the network nor whoever asks has a say.
package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Where releases live and the key that signs them (cosign.pub, DER in base64). Variables only so that a test build can
// point them at its own release with -ldflags -X; nothing reads them from the environment or the configuration.
var (
	latestURL   = "https://api.github.com/repos/nesolva/localci/releases/latest"
	downloadURL = "https://github.com/nesolva/localci/releases/download"
	releaseKey  = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEHVoQu1yOqeILpGMV57Pb9k66LNQz7op8Ft8TiBn8qV6a7iSvqjUoM4AgoJd8kAntiy8R+Me8zs1Ym68ebPcP2g=="
)

const (
	maxText    = 1 << 20
	maxArchive = 200 << 20
)

// Release is a published version.
type Release struct {
	Version string // 0.2.3
	Notes   string // the page that says what changed
}

var (
	released = regexp.MustCompile(`^(\d{1,6})\.(\d{1,6})\.(\d{1,6})$`)
	running  = regexp.MustCompile(`^(\d{1,6})\.(\d{1,6})\.(\d{1,6})(-rc\d+)?$`)
)

// Released reports whether v is a version that can be updated: a release or a release candidate, not a build of a
// checkout ("dev", a snapshot, a commit).
func Released(v string) bool { return running.MatchString(v) }

// Newer reports whether release is a later version than current.
func Newer(release, current string) bool {
	r, c := released.FindStringSubmatch(release), running.FindStringSubmatch(current)
	if r == nil || c == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		a, _ := strconv.Atoi(r[i])
		b, _ := strconv.Atoi(c[i])
		if a != b {
			return a > b
		}
	}
	return c[4] != "" // the release of the candidate that runs
}

// Latest asks GitHub for the newest release. It sends nothing about this machine or what it runs.
func Latest(ctx context.Context) (Release, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	b, err := fetch(ctx, latestURL, maxText)
	if err != nil {
		return Release{}, err
	}
	var d struct {
		Tag  string `json:"tag_name"`
		Page string `json:"html_url"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return Release{}, fmt.Errorf("the latest release: %w", err)
	}
	v := strings.TrimPrefix(d.Tag, "v")
	if !released.MatchString(v) {
		return Release{}, fmt.Errorf("the latest release has an unexpected tag %q", d.Tag)
	}
	r := Release{Version: v}
	if strings.HasPrefix(d.Page, "https://github.com/") {
		r.Notes = d.Page
	}
	return r, nil
}

func open(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "localci")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s answered %s", path.Base(url), resp.Status)
	}
	return resp.Body, nil
}

func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	body, err := open(ctx, url)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return io.ReadAll(io.LimitReader(body, limit))
}

// download writes the localci binary of a release for this machine to file, once the signature of the release's
// checksums and the archive's own checksum hold.
func download(ctx context.Context, version string, file *os.File) error {
	base := downloadURL + "/v" + version + "/"
	sums, err := fetch(ctx, base+"checksums.txt", maxText)
	if err != nil {
		return err
	}
	sig, err := fetch(ctx, base+"checksums.txt.sig", maxText)
	if err != nil {
		return err
	}
	if err := verify(sums, sig); err != nil {
		return err
	}
	// The version is part of the signed name, so an older release cannot be passed off as this one.
	name := fmt.Sprintf("localci_%s_%s_%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	want, err := checksumOf(sums, name)
	if err != nil {
		return err
	}
	archive, err := os.CreateTemp("", "localci-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	body, err := open(ctx, base+name)
	if err != nil {
		return err
	}
	defer body.Close()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(archive, h), io.LimitReader(body, maxArchive)); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s does not match its checksum; nothing was installed", name)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return unpack(archive, file)
}

// verify checks cosign's signature bundle of the checksums against the maintainer's key.
func verify(sums, bundle []byte) error {
	var b struct {
		MessageSignature struct {
			Signature []byte `json:"signature"`
		} `json:"messageSignature"`
	}
	if err := json.Unmarshal(bundle, &b); err != nil {
		return fmt.Errorf("the release's signature cannot be read: %w", err)
	}
	der, err := base64.StdEncoding.DecodeString(releaseKey)
	if err != nil {
		return err
	}
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return err
	}
	key, ok := pub.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("the release key is not an ECDSA key")
	}
	digest := sha256.Sum256(sums)
	if !ecdsa.VerifyASN1(key, digest[:], b.MessageSignature.Signature) {
		return errors.New("the release is not signed by the maintainer; nothing was installed")
	}
	return nil
}

func checksumOf(sums []byte, name string) (string, error) {
	for _, l := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[1] == name {
			return f[0], nil
		}
	}
	return "", fmt.Errorf("the release has no %s", name)
}

func unpack(archive io.Reader, file *os.File) error {
	gz, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return errors.New("the release archive has no localci in it")
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg || path.Clean(h.Name) != "localci" {
			continue
		}
		if _, err := io.Copy(file, io.LimitReader(tr, maxArchive)); err != nil {
			return err
		}
		return file.Sync()
	}
}
