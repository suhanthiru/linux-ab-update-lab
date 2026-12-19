// Package release handles local fixture publication and authenticated metadata.
package release

import (
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/atomicfile"
	"golang.org/x/mod/sumdb/note"
)

const (
	MaxMetadataBytes = 16 << 10
	MaxArtifactBytes = 128 << 20
	VerifierFilename = "fixture-verifier.pub"
	MetadataFilename = "release.note"
)

var labelPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,47}$`)

type Manifest struct {
	Schema   int       `json:"schema"`
	Version  string    `json:"version"`
	Sequence int       `json:"sequence"`
	Size     int64     `json:"size_bytes"`
	SHA256   string    `json:"sha256"`
	Expires  time.Time `json:"expires_at"`
}

func ValidDigest(value string) bool {
	if len(value) != sha256.Size*2 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (m Manifest) Validate(now time.Time) error {
	if m.Schema != 1 || !labelPattern.MatchString(m.Version) || m.Sequence < 1 {
		return errors.New("invalid release schema, version, or sequence")
	}
	if m.Size < 1 || m.Size > MaxArtifactBytes || !ValidDigest(m.SHA256) {
		return errors.New("invalid artifact size or digest")
	}
	if !m.Expires.After(now) {
		return errors.New("release metadata expired")
	}
	return nil
}

func OpenManifest(message []byte, key string, now time.Time) (Manifest, error) {
	if len(message) > MaxMetadataBytes {
		return Manifest{}, errors.New("release metadata exceeds limit")
	}
	verifier, err := note.NewVerifier(strings.TrimSpace(key))
	if err != nil {
		return Manifest{}, fmt.Errorf("load pinned verifier: %w", err)
	}
	verified, err := note.Open(message, note.VerifierList(verifier))
	if err != nil {
		return Manifest{}, fmt.Errorf("verify signed release note: %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(verified.Text))
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, fmt.Errorf("decode release manifest: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return Manifest{}, errors.New("unexpected data after release manifest")
	}
	return manifest, manifest.Validate(now)
}

func CheckVerifier(key string) error {
	_, err := note.NewVerifier(strings.TrimSpace(key))
	return err
}

// Publisher holds a fixture-only signing identity in memory.
type Publisher struct {
	signer   note.Signer
	verifier string
}

func NewPublisher() (Publisher, error) {
	privateKey, verifier, err := note.GenerateKey(cryptorand.Reader, "ab-lab-fixture")
	if err != nil {
		return Publisher{}, err
	}
	signer, err := note.NewSigner(privateKey)
	return Publisher{signer: signer, verifier: verifier}, err
}

// Publish writes a self-contained local release. Only the public verifier is
// written alongside the fixture. A device pins it at initialization.
func (p Publisher) Publish(root, version string, sequence int, size, seed int64) (Manifest, error) {
	manifest := Manifest{Schema: 1, Version: version, Sequence: sequence, Size: size,
		Expires: time.Now().UTC().Add(7 * 24 * time.Hour)}
	if size < 1 || size > MaxArtifactBytes {
		return Manifest{}, errors.New("fixture size out of range")
	}
	data := make([]byte, int(size))
	// This generator creates synthetic data only. The signing key uses crypto/rand.
	if _, err := mathrand.New(mathrand.NewSource(seed)).Read(data); err != nil {
		return Manifest{}, err
	}
	manifest.SHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	if err := manifest.Validate(time.Now()); err != nil {
		return Manifest{}, err
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		return Manifest{}, err
	}
	signed, err := note.Sign(&note.Note{Text: string(body) + "\n"}, p.signer)
	if err != nil {
		return Manifest{}, err
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		return Manifest{}, fmt.Errorf("make fresh release directory: %w", err)
	}
	artifacts := filepath.Join(root, "artifacts")
	if err := os.Mkdir(artifacts, 0o700); err != nil {
		return Manifest{}, err
	}
	if err := atomicfile.Write(filepath.Join(artifacts, manifest.SHA256), data, 0o600); err != nil {
		return Manifest{}, err
	}
	if err := atomicfile.Write(filepath.Join(root, VerifierFilename), []byte(p.verifier+"\n"), 0o600); err != nil {
		return Manifest{}, err
	}
	if err := atomicfile.Write(filepath.Join(root, MetadataFilename), signed, 0o600); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func VerifyArtifact(path, expectedDigest string, expectedSize int64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	read, err := io.Copy(hash, io.LimitReader(file, expectedSize+1))
	if err != nil {
		return err
	}
	if read != expectedSize || hex.EncodeToString(hash.Sum(nil)) != expectedDigest {
		return errors.New("artifact does not match its signed size and digest")
	}
	return nil
}
