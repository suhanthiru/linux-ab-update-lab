package lab

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/device"
	"github.com/suhanthiru/linux-ab-update-lab/internal/release"
)

type systemCase struct {
	Pass int `json:"pass"`
	matrixRow
}

type slotTransition struct {
	Version string      `json:"confirmed_version"`
	Slot    device.Slot `json:"active_slot"`
	Bytes   int64       `json:"downloaded_bytes"`
}

type systemReport struct {
	Machine             machine          `json:"machine"`
	Transport           string           `json:"transport"`
	Passes              int              `json:"passes"`
	Cases               []systemCase     `json:"cases"`
	ServiceTransitions  []slotTransition `json:"separate_origin_process_transitions"`
	UntrustedCARejected bool             `json:"untrusted_ca_rejected"`
}

// SystemValidation runs built CLI processes against a selectable Linux
// filesystem and a normal, separately trusted TLS endpoint.
func SystemValidation(ctx context.Context, out, workDir string, passes int) error {
	if passes < 1 || passes > 10 {
		return errors.New("system validation passes must be between 1 and 10")
	}
	root, err := tempWorkTree(workDir, "ab-lab-system-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	publisher, err := release.NewPublisher()
	if err != nil {
		return err
	}
	initialDist := filepath.Join(root, "baseline-release")
	if _, err := publisher.Publish(initialDist, "v1", 1, 128<<10, fixtureSeed-1); err != nil {
		return err
	}
	dist := filepath.Join(root, "target-release")
	if _, err := publisher.Publish(dist, "v2", 2, 512<<10, fixtureSeed); err != nil {
		return err
	}
	verifier, err := os.ReadFile(filepath.Join(dist, release.VerifierFilename))
	if err != nil {
		return err
	}
	identity, err := newFixtureTLS()
	if err != nil {
		return err
	}
	ca := filepath.Join(root, "tls-fixture-cert.pem")
	if err := os.WriteFile(ca, identity.certPEM, 0o600); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	report := systemReport{
		Machine: environment(root), Transport: "loopback HTTPS with a locally trusted certificate",
		Passes: passes,
	}
	for pass := 1; pass <= passes; pass++ {
		baseline := ""
		if pass%2 == 0 {
			baseline = initialDist
		}
		for _, point := range device.BenchmarkPoints() {
			path := filepath.Join(root, fmt.Sprintf("%d-%s", pass, point))
			row, err := runSystemCase(ctx, exe, dist, baseline, path, verifier, point, ca, identity)
			if err != nil {
				return fmt.Errorf("pass %d checkpoint %s: %w", pass, point, err)
			}
			report.Cases = append(report.Cases, systemCase{pass, row})
		}
	}
	report.ServiceTransitions, err = exerciseServiceReleases(ctx, exe, root, ca, identity)
	if err != nil {
		return err
	}
	report.UntrustedCARejected = true
	return writeJSON(out, "system-validation.json", report)
}

func runSystemCase(
	ctx context.Context, exe, dist, seedDist, path string, verifier []byte, point, ca string, identity *fixtureTLS,
) (matrixRow, error) {
	server := fixtureServer(release.Handler(dist, checkpointTransfer(point)), identity)
	defer server.Close()
	store := device.Store{Root: path}
	if err := store.Init(verifier); err != nil {
		return matrixRow{}, err
	}
	if seedDist != "" {
		seed := fixtureServer(release.Handler(seedDist, release.TransferProfile{}), identity)
		defer seed.Close()
		args := []string{"update", "-device", store.Root, "-origin", seed.URL, "-tls-ca", ca, "-quiet"}
		if log, err := exec.CommandContext(ctx, exe, args...).CombinedOutput(); err != nil {
			return matrixRow{}, fmt.Errorf("prime slot B: %w (%s)", err, log)
		}
	}
	before, err := store.Status()
	if err != nil {
		return matrixRow{}, err
	}
	args := []string{"update", "-device", store.Root, "-origin", server.URL, "-tls-ca", ca}
	if err := killAtCheckpoint(ctx, exe, args, point); err != nil {
		return matrixRow{}, err
	}
	row, err := recoverAndCheck(ctx, exe, args, store, point, before.Confirmed)
	row.ExitCode = -1
	row.ExitSignal = "SIGKILL"
	return row, err
}

func killAtCheckpoint(ctx context.Context, exe string, args []string, point string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, exe, append(args, "-pause-at", point)...)
	command.Stdout = io.Discard
	events, err := command.StderrPipe()
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(events)
	for scanner.Scan() {
		var event device.Event
		if json.Unmarshal(scanner.Bytes(), &event) != nil || event.Point != point {
			continue
		}
		if err := command.Process.Kill(); err != nil {
			command.Wait()
			return fmt.Errorf("send SIGKILL: %w", err)
		}
		err := command.Wait()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || !killedBySIGKILL(exit.ProcessState) {
			return fmt.Errorf("updater did not exit after external SIGKILL: %v", err)
		}
		return nil
	}
	return fmt.Errorf("updater stopped before %q: %v", point, errors.Join(scanner.Err(), command.Wait(), ctx.Err()))
}

func killedBySIGKILL(state *os.ProcessState) bool {
	if state == nil {
		return false
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGKILL
}

func exerciseServiceReleases(ctx context.Context, exe, root, ca string, identity *fixtureTLS) ([]slotTransition, error) {
	key := filepath.Join(root, "tls-fixture-key.pem")
	if err := os.WriteFile(key, identity.keyPEM, 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(key)
	publisher, err := release.NewPublisher()
	if err != nil {
		return nil, err
	}
	store := device.Store{Root: filepath.Join(root, "alternating-device")}
	var rows []slotTransition
	for sequence := 2; sequence <= 9; sequence++ {
		version := fmt.Sprintf("v%d", sequence)
		dist := filepath.Join(root, version)
		manifest, err := publisher.Publish(dist, version, sequence, 128<<10, int64(sequence))
		if err != nil {
			return nil, err
		}
		if sequence == 2 {
			public, err := os.ReadFile(filepath.Join(dist, release.VerifierFilename))
			if err != nil {
				return nil, err
			}
			if err := store.Init(public); err != nil {
				return nil, err
			}
		}
		row, err := runServiceRelease(ctx, exe, store, manifest, dist, ca, key)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func runServiceRelease(
	ctx context.Context, exe string, store device.Store, manifest release.Manifest, dist, ca, key string,
) (row slotTransition, resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, exe, "serve", "-dir", dist, "-listen", "127.0.0.1:0", "-tls-cert", ca, "-tls-key", key)
	output, err := server.StdoutPipe()
	if err != nil {
		return row, err
	}
	if err := server.Start(); err != nil {
		return row, err
	}
	defer func() {
		killErr := server.Process.Kill()
		waitErr := server.Wait()
		if killErr != nil || !killedBySIGKILL(server.ProcessState) {
			resultErr = errors.Join(resultErr, fmt.Errorf("terminate fixture service: %v, %v", killErr, waitErr))
		}
	}()
	var endpoint struct {
		Origin string `json:"origin"`
	}
	if err := json.NewDecoder(output).Decode(&endpoint); err != nil {
		return row, err
	}
	args := []string{"update", "-device", store.Root, "-origin", endpoint.Origin, "-quiet"}
	if manifest.Sequence == 2 {
		untrusted, err := exec.CommandContext(ctx, exe, args...).CombinedOutput()
		before, readErr := store.Status()
		if err == nil || readErr != nil || !strings.Contains(string(untrusted), "certificate signed by unknown authority") ||
			before.Confirmed.Version != "factory" || before.Generation != 1 {
			return row, fmt.Errorf("expected trust failure to preserve factory state: %v, %v", err, readErr)
		}
	}
	data, err := exec.CommandContext(ctx, exe, append(args, "-tls-ca", ca)...).Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return row, fmt.Errorf("service update %s: %w (%s)", manifest.Version, err, exit.Stderr)
		}
		return row, err
	}
	var result device.Result
	if err := json.Unmarshal(data, &result); err != nil {
		return row, err
	}
	slot := device.Slot("B")
	if manifest.Sequence%2 == 1 {
		slot = "A"
	}
	state := result.State
	if state.Phase != device.Confirmed || state.ActiveSlot != slot ||
		state.Confirmed.Version != manifest.Version || result.DownloadedBytes != manifest.Size {
		return row, fmt.Errorf("service update %s produced unexpected state: %+v", manifest.Version, result)
	}
	return slotTransition{manifest.Version, slot, result.DownloadedBytes}, nil
}
