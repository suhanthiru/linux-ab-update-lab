package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/device"
	"github.com/suhanthiru/linux-ab-update-lab/internal/release"
)

const CrashExitCode = 86

type matrixRow struct {
	Point             string       `json:"point"`
	ExitCode          int          `json:"exit_code"`
	ExitSignal        string       `json:"exit_signal,omitempty"`
	BaselineSlot      device.Slot  `json:"baseline_slot,omitempty"`
	BaselineVersion   string       `json:"baseline_version,omitempty"`
	CrashPhase        device.Phase `json:"phase_observed_after_exit"`
	CrashSlot         device.Slot  `json:"active_slot_after_exit"`
	RecoveryPhase     device.Phase `json:"phase_after_recovery"`
	RecoverySlot      device.Slot  `json:"active_slot_after_recovery"`
	RecoveryVersion   string       `json:"confirmed_version_after_recovery"`
	RecoverMS         float64      `json:"recovery_process_ms"`
	RetryBytes        int64        `json:"retry_bytes"`
	RetryVersion      string       `json:"confirmed_version_after_retry"`
	IdempotentRecover bool         `json:"idempotent_recovery"`
}

func Matrix(ctx context.Context, out string) error {
	root, err := os.MkdirTemp("", "ab-lab-crash-matrix-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	dist, verifier, err := fixture(root, 512<<10)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	rows := make([]matrixRow, 0, len(device.BenchmarkPoints()))
	for _, point := range device.BenchmarkPoints() {
		row, err := runCrashCase(ctx, exe, dist, root, verifier, point)
		if err != nil {
			return err
		}
		rows = append(rows, row)
	}
	return writeJSON(out, "crash-matrix.json", struct {
		Machine machine     `json:"machine"`
		Cases   []matrixRow `json:"cases"`
	}{environment(root), rows})
}

func runCrashCase(ctx context.Context, exe, dist, root string, verifier []byte, point string) (matrixRow, error) {
	server := httptest.NewServer(release.Handler(dist, checkpointTransfer(point)))
	defer server.Close()
	store := device.Store{Root: filepath.Join(root, point)}
	if err := store.Init(verifier); err != nil {
		return matrixRow{}, err
	}
	before, err := store.Status()
	if err != nil {
		return matrixRow{}, err
	}
	args := []string{"update", "-device", store.Root, "-origin", server.URL}
	log, err := exec.CommandContext(ctx, exe, append(args, "-terminate-at", point)...).CombinedOutput()
	var failure *exec.ExitError
	if !errors.As(err, &failure) || failure.ExitCode() != CrashExitCode {
		return matrixRow{}, fmt.Errorf("%s did not terminate as expected: %v (output: %s)", point, err, log)
	}
	row, err := recoverAndCheck(ctx, exe, args, store, point, before.Confirmed)
	row.ExitCode = failure.ExitCode()
	return row, err
}

func checkpointTransfer(point string) release.TransferProfile {
	if point == "partial-persisted" {
		return release.TransferProfile{InterruptFirstAfter: 128 << 10}
	}
	return release.TransferProfile{}
}

func recoverAndCheck(
	ctx context.Context, exe string, args []string, store device.Store, point string, baseline device.Installation,
) (matrixRow, error) {
	crash, err := store.Status()
	if err != nil {
		return matrixRow{}, err
	}
	start := time.Now()
	if out, err := exec.CommandContext(ctx, exe, "recover", "-device", store.Root).CombinedOutput(); err != nil {
		return matrixRow{}, fmt.Errorf("%s recovery failed: %w; output: %s", point, err, out)
	}
	elapsed := time.Since(start)
	recovered, err := store.Status()
	if err != nil {
		return matrixRow{}, err
	}
	wantPhase, wantSlot, wantVersion, wantRetryBytes := crashExpectations(point, baseline)
	if recovered.ActiveSlot != wantSlot || recovered.Phase != wantPhase ||
		recovered.Confirmed.Version != wantVersion || recovered.ActiveSlot != recovered.Confirmed.Slot {
		return matrixRow{}, fmt.Errorf("%s unexpected recovered checkpoint: %+v", point, recovered)
	}
	again, err := store.Recover()
	if err != nil {
		return matrixRow{}, err
	}
	if recovered.Generation != again.Generation {
		return matrixRow{}, fmt.Errorf("%s repeated recovery advanced the generation", point)
	}
	targetSlot := otherSlot(baseline.Slot)
	if recovered.Phase == device.RolledBack {
		for _, removed := range []string{filepath.Join("slots", string(targetSlot), "payload.bin"), "scratch/download.part"} {
			if _, err := os.Stat(filepath.Join(store.Root, removed)); !errors.Is(err, os.ErrNotExist) {
				return matrixRow{}, fmt.Errorf("%s left rollback file %s", point, removed)
			}
		}
	}
	output, err := exec.CommandContext(ctx, exe, args...).Output()
	if err != nil {
		return matrixRow{}, fmt.Errorf("%s retry failed: %w", point, err)
	}
	var final device.Result
	if err := json.Unmarshal(output, &final); err != nil {
		return matrixRow{}, err
	}
	if final.State.Phase != device.Confirmed || final.State.ActiveSlot != targetSlot ||
		final.State.Confirmed.Version != "v2" || final.DownloadedBytes != wantRetryBytes {
		return matrixRow{}, fmt.Errorf("%s unexpected retry result: %+v", point, final)
	}
	return matrixRow{
		Point: point, BaselineSlot: baseline.Slot, BaselineVersion: baseline.Version,
		CrashPhase: crash.Phase, CrashSlot: crash.ActiveSlot,
		RecoveryPhase: recovered.Phase, RecoverySlot: recovered.ActiveSlot, RecoveryVersion: recovered.Confirmed.Version,
		RecoverMS: millis(elapsed), RetryBytes: final.DownloadedBytes, RetryVersion: final.State.Confirmed.Version,
		IdempotentRecover: true,
	}, nil
}

func otherSlot(slot device.Slot) device.Slot {
	if slot == "A" {
		return "B"
	}
	return "A"
}

func crashExpectations(point string, baseline device.Installation) (device.Phase, device.Slot, string, int64) {
	switch point {
	case "download-recorded":
		return device.Downloading, baseline.Slot, baseline.Version, 512 << 10
	case "partial-persisted":
		return device.Downloading, baseline.Slot, baseline.Version, 384 << 10
	case "verified-recorded", "slot-renamed":
		return device.Verified, baseline.Slot, baseline.Version, 0
	case "confirmed-recorded":
		return device.Confirmed, otherSlot(baseline.Slot), "v2", 0
	default:
		return device.RolledBack, baseline.Slot, baseline.Version, 512 << 10
	}
}

type fleetEntry struct {
	Device  string       `json:"device"`
	Outcome string       `json:"outcome"`
	Phase   device.Phase `json:"phase"`
	Version string       `json:"confirmed_version"`
	Bytes   int64        `json:"downloaded_bytes"`
}

func Demo(ctx context.Context, out string) error {
	root, err := os.MkdirTemp("", "ab-lab-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	dist, verifier, err := fixture(root, 512<<10)
	if err != nil {
		return err
	}
	server := httptest.NewServer(release.Handler(dist, release.TransferProfile{InterruptFirstAfter: 128 << 10}))
	defer server.Close()
	client, err := release.NewClient(server.URL, 5*time.Second)
	if err != nil {
		return err
	}
	defer client.Close()
	resumable := device.Store{Root: filepath.Join(root, "resumable-example")}
	if err := resumable.Init(verifier); err != nil {
		return err
	}
	first, err := resumable.Update(ctx, client, device.Options{})
	if !errors.Is(err, release.ErrIncompleteTransfer) {
		return fmt.Errorf("demo expected a transfer interruption, got %v", err)
	}
	retry, err := resumable.Update(ctx, client, device.Options{})
	if err != nil {
		return err
	}
	var fleet []device.Store
	for i := 1; i <= 8; i++ {
		store := device.Store{Root: filepath.Join(root, fmt.Sprintf("device-%02d", i))}
		if err := store.Init(verifier); err != nil {
			return err
		}
		fleet = append(fleet, store)
	}
	failedWave, err := rollOut(ctx, client, fleet, 2, true)
	if err != nil {
		return err
	}
	verifiedWave, err := rollOut(ctx, client, fleet, 2, false)
	if err != nil {
		return err
	}
	return writeJSON(out, "demo.json", struct {
		Interrupted device.Result `json:"interrupted_transfer"`
		Resumed     device.Result `json:"resumed_transfer"`
		FirstWave   []fleetEntry  `json:"first_wave_health_gate"`
		RetryWave   []fleetEntry  `json:"retry_wave"`
	}{first, retry, failedWave, verifiedWave})
}

// The demo uses an all-canaries-healthy gate. Remaining devices are untouched
// if any canary fails. Re-running is safe because current versions are skipped.
func rollOut(
	ctx context.Context, client *release.Client, stores []device.Store, canary int, failSecond bool,
) ([]fleetEntry, error) {
	var rows []fleetEntry
	gateFailed := false
	for i, store := range stores {
		name := filepath.Base(store.Root)
		if i >= canary && gateFailed {
			status, err := store.Status()
			if err != nil {
				return nil, err
			}
			rows = append(rows, fleetEntry{name, "held_by_canary_gate", status.Phase, status.Confirmed.Version, 0})
			continue
		}
		options := device.Options{}
		if failSecond && i == 1 {
			options.HealthCheck = func(context.Context, device.Installation) error {
				return errors.New("fixture unhealthy")
			}
		}
		result, err := store.Update(ctx, client, options)
		outcome := "confirmed"
		switch {
		case errors.Is(err, device.ErrUnhealthy) && i < canary:
			gateFailed = true
			outcome = "rolled_back"
		case err != nil:
			return nil, err
		case result.AlreadyCurrent:
			outcome = "already_current"
		}
		rows = append(rows, fleetEntry{name, outcome, result.State.Phase, result.State.Confirmed.Version, result.DownloadedBytes})
	}
	return rows, nil
}
