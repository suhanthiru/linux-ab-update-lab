package release

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSignedFixtureMetadata(t *testing.T) {
	publisher, err := NewPublisher()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "origin")
	expected, err := publisher.Publish(dir, "v2", 2, 64<<10, 2027)
	if err != nil {
		t.Fatal(err)
	}
	message, err := os.ReadFile(filepath.Join(dir, MetadataFilename))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	t.Run("valid signed note", func(t *testing.T) {
		got, err := OpenManifest(message, publisher.verifier, now)
		if err != nil || got.Version != expected.Version || got.SHA256 != expected.SHA256 {
			t.Fatalf("verify returned %+v, %v", got, err)
		}
		path := filepath.Join(dir, "artifacts", got.SHA256)
		if err := VerifyArtifact(path, got.SHA256, got.Size); err != nil {
			t.Fatal(err)
		}
	})
	other, err := NewPublisher()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		note []byte
		key  string
		now  time.Time
	}{
		{"wrong pinned verifier", message, other.verifier, now},
		{"expired note", message, publisher.verifier, expected.Expires.Add(time.Second)},
		{"changed note", bytes.Replace(message, []byte(`"version":"v2"`), []byte(`"version":"v3"`), 1), publisher.verifier, now},
		{"oversized note", bytes.Repeat([]byte("x"), MaxMetadataBytes+1), publisher.verifier, now},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := OpenManifest(c.note, c.key, c.now); err == nil {
				t.Fatal("expected note rejection")
			}
		})
	}
}

func TestClientRequiresLocalOrigin(t *testing.T) {
	for _, origin := range []string{
		"http://example.org:80", "http://127.0.0.1", "http://127.0.0.1:80/other",
		"http://127.0.0.1:80?query=1", "http://user@127.0.0.1:80",
	} {
		if _, err := NewClient(origin, time.Second); err == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
	client, err := NewClient("http://127.0.0.1:12345", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
}
