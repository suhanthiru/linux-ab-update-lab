package device

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/release"
)

const testArtifactBytes = 256 << 10

type rig struct {
	store     Store
	publisher release.Publisher
	root      string
}

func newRig(t *testing.T) rig {
	t.Helper()
	root := t.TempDir()
	publisher, err := release.NewPublisher()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publisher.Publish(filepath.Join(root, "v2"), "v2", 2, testArtifactBytes, 12); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(filepath.Join(root, "v2", release.VerifierFilename))
	if err != nil {
		t.Fatal(err)
	}
	store := Store{Root: filepath.Join(root, "device")}
	if err := store.Init(key); err != nil {
		t.Fatal(err)
	}
	return rig{store: store, publisher: publisher, root: root}
}

func (r rig) client(t *testing.T, dir string, profile release.TransferProfile, timeout time.Duration) *release.Client {
	t.Helper()
	server := httptest.NewServer(release.Handler(filepath.Join(r.root, dir), profile))
	t.Cleanup(server.Close)
	client, err := release.NewClient(server.URL, timeout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestInterruptedTransferIsResumedByNewClient(t *testing.T) {
	ctx := context.Background()
	rig := newRig(t)
	profile := release.TransferProfile{InterruptFirstAfter: 80 << 10}
	firstClient := rig.client(t, "v2", profile, 5*time.Second)
	first, err := rig.store.Update(ctx, firstClient, Options{})
	if !errors.Is(err, release.ErrIncompleteTransfer) || first.DownloadedBytes != profile.InterruptFirstAfter ||
		first.State.Phase != Downloading || first.State.ActiveSlot != slotA {
		t.Fatalf("first result %+v, %v", first, err)
	}
	firstClient.Close()
	client := rig.client(t, "v2", release.TransferProfile{}, 5*time.Second)
	final, err := rig.store.Update(ctx, client, Options{})
	if err != nil || final.ResumeOffset != profile.InterruptFirstAfter ||
		final.DownloadedBytes != testArtifactBytes-profile.InterruptFirstAfter ||
		final.State.Phase != Confirmed || final.State.ActiveSlot != slotB {
		t.Fatalf("resume result %+v, %v", final, err)
	}
	repeated, err := rig.store.Update(ctx, client, Options{})
	if err != nil || !repeated.AlreadyCurrent || repeated.State.Generation != final.State.Generation {
		t.Fatalf("repeated update %+v, %v", repeated, err)
	}
}

func TestChangedReleaseDiscardsPartialAndAdvancesSequence(t *testing.T) {
	ctx := context.Background()
	rig := newRig(t)
	previous := rig.client(t, "v2", release.TransferProfile{InterruptFirstAfter: 80 << 10}, 5*time.Second)
	if _, err := rig.store.Update(ctx, previous, Options{}); !errors.Is(err, release.ErrIncompleteTransfer) {
		t.Fatalf("expected interrupted v2 transfer, got %v", err)
	}
	if _, err := rig.publisher.Publish(filepath.Join(rig.root, "v3"), "v3", 3, testArtifactBytes, 13); err != nil {
		t.Fatal(err)
	}
	updated := rig.client(t, "v3", release.TransferProfile{}, 5*time.Second)
	result, err := rig.store.Update(ctx, updated, Options{})
	if err != nil || result.ResumeOffset != 0 || result.DownloadedBytes != testArtifactBytes ||
		result.State.Confirmed.Version != "v3" {
		t.Fatalf("replacement result %+v, %v", result, err)
	}
	if _, err := rig.store.Update(ctx, previous, Options{}); err == nil {
		t.Fatal("accepted a release older than the last confirmed installation")
	}
	if state, err := rig.store.Status(); err != nil || state.Confirmed.Version != "v3" {
		t.Fatalf("unexpected state after refusal: %+v, %v", state, err)
	}
}

func TestHealthFailureRestoresAndCleansInactiveSlot(t *testing.T) {
	ctx := context.Background()
	rig := newRig(t)
	client := rig.client(t, "v2", release.TransferProfile{}, 5*time.Second)
	result, err := rig.store.Update(ctx, client, Options{
		HealthCheck: func(_ context.Context, install Installation) error {
			during, err := rig.store.Status()
			if err != nil || during.Phase != Trial || during.ActiveSlot != slotB || during.Confirmed.Slot != slotA {
				t.Fatalf("unexpected trial state: %+v, %v", during, err)
			}
			if err := rig.store.validatePayload(install); err != nil {
				t.Fatal(err)
			}
			return errors.New("mock health failure")
		},
	})
	if !errors.Is(err, ErrUnhealthy) || result.State.Phase != RolledBack || result.State.ActiveSlot != slotA ||
		result.State.Confirmed.Version != "factory" || result.State.Candidate != nil {
		t.Fatalf("unexpected rollback: %+v, %v", result, err)
	}
	if _, err := os.Stat(rig.store.payloadPath(slotB)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate payload should be gone, stat error: %v", err)
	}
	recovered, err := rig.store.Recover()
	if err != nil || recovered.Generation != result.State.Generation {
		t.Fatalf("repeated recovery: %+v, %v", recovered, err)
	}
}

func TestSpaceLimitPreservesCheckpoint(t *testing.T) {
	rig := newRig(t)
	client := rig.client(t, "v2", release.TransferProfile{}, 5*time.Second)
	result, err := rig.store.Update(context.Background(), client, Options{SpaceLimit: testArtifactBytes - 1})
	if !errors.Is(err, ErrSpaceLimit) || result.State.Generation != 1 || result.State.ActiveSlot != slotA ||
		result.DownloadedBytes != 0 {
		t.Fatalf("unexpected space-limit outcome: %+v, %v", result, err)
	}
}

func TestTransferDeadlinePreservesConfirmedSlot(t *testing.T) {
	rig := newRig(t)
	client := rig.client(t, "v2", release.TransferProfile{ChunkDelay: 2 * time.Second}, 200*time.Millisecond)
	result, err := rig.store.Update(context.Background(), client, Options{})
	if !errors.Is(err, release.ErrIncompleteTransfer) || result.State.ActiveSlot != slotA ||
		result.State.Phase != Downloading {
		t.Fatalf("unexpected deadline outcome: %+v, %v", result, err)
	}
}

func TestConcurrentUpdaterCannotMutateDuringTrial(t *testing.T) {
	rig := newRig(t)
	client := rig.client(t, "v2", release.TransferProfile{}, 5*time.Second)
	ready := make(chan struct{})
	proceed := make(chan struct{})
	complete := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		_, err := rig.store.Update(ctx, client, Options{
			HealthCheck: func(ctx context.Context, _ Installation) error {
				close(ready)
				select {
				case <-proceed:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		})
		complete <- err
	}()
	select {
	case <-ready:
	case err := <-complete:
		t.Fatalf("first update did not reach trial: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, err := rig.store.Update(ctx, client, Options{})
	close(proceed)
	if !errors.Is(err, ErrBusy) {
		t.Errorf("second update returned %v instead of busy", err)
	}
	if err := <-complete; err != nil {
		t.Fatal(err)
	}
}
