package release

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/atomicfile"
)

var ErrIncompleteTransfer = errors.New("artifact transfer incomplete")

// TransferProfile is used only in the lab to implement a repeatable
// interruption and optionally pace fixture responses.
type TransferProfile struct {
	InterruptFirstAfter int64
	ChunkSize           int
	ChunkDelay          time.Duration
}

func Handler(root string, profile TransferProfile) http.Handler {
	var artifactGets atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /"+MetadataFilename, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.ServeFile(w, r, filepath.Join(root, MetadataFilename))
	})
	mux.HandleFunc("GET /artifacts/{digest}", func(w http.ResponseWriter, r *http.Request) {
		digest := r.PathValue("digest")
		if !ValidDigest(digest) {
			http.NotFound(w, r)
			return
		}
		file, err := os.Open(filepath.Join(root, "artifacts", digest))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.Error(w, "fixture unavailable", http.StatusInternalServerError)
			return
		}
		reader := &fixtureReader{file: file, ctx: r.Context(), profile: profile}
		if r.Method == http.MethodGet && artifactGets.Add(1) == 1 {
			reader.cutoff = profile.InterruptFirstAfter
		}
		w.Header().Set("ETag", tag(digest))
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, digest, info.ModTime(), reader)
	})
	return mux
}

// ValidateLoopbackAddr applies to both the client and the server.
func ValidateLoopbackAddr(host string) error {
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("use a literal loopback address, for example 127.0.0.1")
	}
	return nil
}

type fixtureReader struct {
	file    *os.File
	ctx     context.Context
	profile TransferProfile
	cutoff  int64
	read    int64
}

// Forward only Read and Seek. Exposing the file's descriptor would let
// net/http use a sendfile path that bypasses the lab's pacing and interruption.
func (r *fixtureReader) Seek(offset int64, whence int) (int64, error) {
	return r.file.Seek(offset, whence)
}

func (r *fixtureReader) Read(p []byte) (int, error) {
	if r.cutoff > 0 {
		remaining := r.cutoff - r.read
		if remaining <= 0 {
			return 0, io.EOF
		}
		if int64(len(p)) > remaining {
			p = p[:remaining]
		}
	}
	if r.profile.ChunkSize > 0 && len(p) > r.profile.ChunkSize {
		p = p[:r.profile.ChunkSize]
	}
	if r.profile.ChunkDelay > 0 {
		timer := time.NewTimer(r.profile.ChunkDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		}
	}
	n, err := r.file.Read(p)
	r.read += int64(n)
	return n, err
}

type Client struct {
	base string
	http *http.Client
}

func NewClient(server string, timeout time.Duration) (*Client, error) {
	return NewClientWithCA(server, timeout, nil)
}

// NewClientWithCA uses the supplied local CA for HTTPS fixture validation.
// If the CA is omitted, the OS trust configuration applies.
func NewClientWithCA(server string, timeout time.Duration, localCA []byte) (*Client, error) {
	base, err := url.Parse(server)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil ||
		(base.Path != "" && base.Path != "/") || base.RawQuery != "" || base.Fragment != "" ||
		base.Port() == "" {
		return nil, errors.New("expected a loopback HTTP(S) origin with an explicit port")
	}
	if err := ValidateLoopbackAddr(base.Hostname()); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		return nil, errors.New("timeout must be positive")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DisableCompression = true
	if len(localCA) > 0 {
		if base.Scheme != "https" {
			return nil, errors.New("a local TLS CA requires an HTTPS origin")
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(localCA) {
			return nil, errors.New("local TLS CA file contained no certificates")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	base.Path = ""
	return &Client{
		base: base.String(),
		http: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("release redirects are disabled")
			},
		},
	}, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) Fetch(ctx context.Context, verifier string) (Manifest, error) {
	request, err := http.NewRequestWithContext(ctx, "GET", c.base+"/"+MetadataFilename, nil)
	if err != nil {
		return Manifest{}, err
	}
	response, err := c.http.Do(request)
	if err != nil {
		return Manifest{}, fmt.Errorf("get release metadata: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return Manifest{}, fmt.Errorf("get release metadata: HTTP %d", response.StatusCode)
	}
	message, err := io.ReadAll(io.LimitReader(response.Body, MaxMetadataBytes+1))
	if err != nil {
		return Manifest{}, fmt.Errorf("read release metadata: %w", err)
	}
	return OpenManifest(message, verifier, time.Now())
}

func (c *Client) Download(ctx context.Context, manifest Manifest, path string, offset int64) (int64, error) {
	if offset < 0 || offset >= manifest.Size {
		return 0, errors.New("partial download offset is invalid")
	}
	request, err := http.NewRequestWithContext(ctx, "GET", c.base+"/artifacts/"+manifest.SHA256, nil)
	if err != nil {
		return 0, err
	}
	if offset > 0 {
		request.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		request.Header.Set("If-Range", tag(manifest.SHA256))
	}
	response, err := c.http.Do(request)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrIncompleteTransfer, err)
	}
	defer response.Body.Close()
	if err := checkResponse(response, manifest, offset); err != nil {
		return 0, err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	if offset > 0 {
		flags = os.O_WRONLY | os.O_APPEND
	}
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != offset {
		return 0, errors.New("partial file changed before transfer")
	}
	remaining := manifest.Size - offset
	written, copyErr := io.Copy(file, io.LimitReader(response.Body, remaining+1))
	if err := errors.Join(file.Sync(), atomicfile.SyncDir(filepath.Dir(path))); err != nil {
		return written, fmt.Errorf("persist received bytes: %w", err)
	}
	if written > remaining {
		return written, errors.Join(errors.New("response exceeded the signed artifact size"), atomicfile.Remove(path))
	}
	if copyErr != nil || written != remaining {
		if copyErr == nil {
			copyErr = io.ErrUnexpectedEOF
		}
		return written, fmt.Errorf("%w: received %d of %d bytes: %w", ErrIncompleteTransfer, written, remaining, copyErr)
	}
	return written, file.Close()
}

func checkResponse(response *http.Response, manifest Manifest, offset int64) error {
	if response.Header.Get("ETag") != tag(manifest.SHA256) {
		return errors.New("artifact response has an unexpected ETag")
	}
	if offset > 0 {
		expectedRange := fmt.Sprintf("bytes %d-%d/%d", offset, manifest.Size-1, manifest.Size)
		if response.StatusCode != http.StatusPartialContent || response.Header.Get("Content-Range") != expectedRange {
			return errors.New("origin did not honor the requested range")
		}
	} else if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected artifact response HTTP %d", response.StatusCode)
	}
	if response.ContentLength != -1 && response.ContentLength != manifest.Size-offset {
		return errors.New("artifact response length conflicts with signed metadata")
	}
	return nil
}

func tag(digest string) string { return `"` + digest + `"` }
