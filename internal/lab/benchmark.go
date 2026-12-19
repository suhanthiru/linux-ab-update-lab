// Package lab runs reproducible local experiments against real updater APIs.
package lab

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/atomicfile"
	"github.com/suhanthiru/linux-ab-update-lab/internal/device"
	"github.com/suhanthiru/linux-ab-update-lab/internal/release"
)

const fixtureSeed = 2027

type machine struct {
	Go             string `json:"go"`
	OS             string `json:"os"`
	Architecture   string `json:"architecture"`
	CPU            string `json:"cpu"`
	GOMAXPROCS     int    `json:"gomaxprocs"`
	LogicalCPU     int    `json:"logical_cpu"`
	Filesystem     string `json:"filesystem_magic"`
	MountSource    string `json:"mount_source,omitempty"`
	FilesystemType string `json:"filesystem_type,omitempty"`
	KernelRelease  string `json:"kernel_release"`
}

func environment(path string) machine {
	env := machine{
		Go: runtime.Version(), OS: runtime.GOOS, Architecture: runtime.GOARCH,
		GOMAXPROCS: runtime.GOMAXPROCS(0), LogicalCPU: runtime.NumCPU(),
	}
	if data, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for _, row := range strings.Split(string(data), "\n") {
			if key, value, found := strings.Cut(row, ":"); found && strings.TrimSpace(key) == "model name" {
				env.CPU = strings.TrimSpace(value)
				break
			}
		}
	}
	if data, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		env.KernelRelease = strings.TrimSpace(string(data))
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err == nil {
		env.Filesystem = fmt.Sprintf("0x%x", uint64(fs.Type))
	}
	if data, err := exec.Command("findmnt", "--noheadings", "--target", path, "--output", "SOURCE,FSTYPE").Output(); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) == 2 {
			env.MountSource, env.FilesystemType = fields[0], fields[1]
		}
	}
	return env
}

type BenchmarkConfig struct {
	Trials      int
	Size        int64
	InterruptAt int64
	Delay       time.Duration
	WorkDir     string
	TLS         bool
}

type benchmarkRow struct {
	Trial       int     `json:"trial"`
	Mode        string  `json:"mode"`
	FirstBytes  int64   `json:"first_bytes"`
	RetryBytes  int64   `json:"retry_bytes"`
	TotalBytes  int64   `json:"total_bytes"`
	Offset      int64   `json:"resume_offset"`
	FirstMS     float64 `json:"first_ms"`
	RetryMS     float64 `json:"retry_ms"`
	TotalMS     float64 `json:"total_ms"`
	FinalSlot   string  `json:"final_slot"`
	FinalStatus string  `json:"final_status"`
}

type benchmarkReport struct {
	Machine      machine        `json:"machine"`
	Trials       int            `json:"paired_trials"`
	Size         int64          `json:"payload_bytes"`
	InterruptAt  int64          `json:"interrupt_after_bytes"`
	PacerChunk   int            `json:"max_read_chunk_bytes"`
	PacerDelayUS int64          `json:"delay_per_read_us"`
	Transport    string         `json:"transport"`
	Rows         []benchmarkRow `json:"rows"`
}

func Benchmark(ctx context.Context, out string, config BenchmarkConfig) error {
	if config.Trials < 1 || config.Trials > 100 || config.InterruptAt < 1 ||
		config.Size <= config.InterruptAt || config.Delay < 0 {
		return errors.New("invalid benchmark configuration")
	}
	root, err := tempWorkTree(config.WorkDir, "ab-lab-benchmark-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	dist, verifier, err := fixture(root, config.Size)
	if err != nil {
		return err
	}
	profile := release.TransferProfile{
		InterruptFirstAfter: config.InterruptAt, ChunkSize: 32 << 10, ChunkDelay: config.Delay,
	}
	report := benchmarkReport{
		Machine: environment(root), Trials: config.Trials, Size: config.Size,
		InterruptAt: config.InterruptAt, PacerChunk: profile.ChunkSize,
		PacerDelayUS: config.Delay.Microseconds(), Transport: "loopback HTTP",
	}
	var localTLS *fixtureTLS
	if config.TLS {
		localTLS, err = newFixtureTLS()
		if err != nil {
			return err
		}
		report.Transport = "loopback HTTPS with a locally trusted certificate"
	}
	for trial := 1; trial <= config.Trials; trial++ {
		for _, restart := range []bool{trial%2 == 0, trial%2 != 0} {
			row, err := runTrial(ctx, root, dist, verifier, trial, restart, profile, config, localTLS)
			if err != nil {
				return err
			}
			report.Rows = append(report.Rows, row)
		}
	}
	if err := writeJSON(out, "transfer-benchmark.json", report); err != nil {
		return err
	}
	return writeCSV(out, report.Rows)
}

func runTrial(
	ctx context.Context, root, dist string, verifier []byte, trial int, restart bool,
	profile release.TransferProfile, config BenchmarkConfig, localTLS *fixtureTLS,
) (benchmarkRow, error) {
	mode := "resume"
	if restart {
		mode = "restart"
	}
	store := device.Store{Root: filepath.Join(root, fmt.Sprintf("%02d-%s", trial, mode))}
	if err := store.Init(verifier); err != nil {
		return benchmarkRow{}, err
	}
	server := fixtureServer(release.Handler(dist, profile), localTLS)
	defer server.Close()
	var trusted []byte
	if localTLS != nil {
		trusted = localTLS.certPEM
	}
	client, err := release.NewClientWithCA(server.URL, 30*time.Second, trusted)
	if err != nil {
		return benchmarkRow{}, err
	}
	defer client.Close()
	start := time.Now()
	first, firstErr := store.Update(ctx, client, device.Options{})
	firstDuration := time.Since(start)
	if !errors.Is(firstErr, release.ErrIncompleteTransfer) || first.DownloadedBytes != config.InterruptAt ||
		first.State.Phase != device.Downloading || first.State.ActiveSlot != first.State.Confirmed.Slot {
		return benchmarkRow{}, fmt.Errorf("trial %d %s did not preserve the interrupted fixture: bytes=%d, phase=%s, err=%v",
			trial, mode, first.DownloadedBytes, first.State.Phase, firstErr)
	}
	retryStart := time.Now()
	retry, err := store.Update(ctx, client, device.Options{Restart: restart})
	retryDuration := time.Since(retryStart)
	if err != nil {
		return benchmarkRow{}, fmt.Errorf("trial %d %s retry: %w", trial, mode, err)
	}
	wantOffset := config.InterruptAt
	if restart {
		wantOffset = 0
	}
	if retry.ResumeOffset != wantOffset || retry.DownloadedBytes != config.Size-wantOffset ||
		retry.State.Phase != device.Confirmed || retry.State.Confirmed.Version != "v2" {
		return benchmarkRow{}, fmt.Errorf("unexpected trial %d %s result: %+v", trial, mode, retry)
	}
	return benchmarkRow{
		Trial: trial, Mode: mode, FirstBytes: first.DownloadedBytes, RetryBytes: retry.DownloadedBytes,
		TotalBytes: first.DownloadedBytes + retry.DownloadedBytes, Offset: retry.ResumeOffset,
		FirstMS: millis(firstDuration), RetryMS: millis(retryDuration), TotalMS: millis(firstDuration + retryDuration),
		FinalSlot: string(retry.State.ActiveSlot), FinalStatus: string(retry.State.Phase),
	}, nil
}

func fixture(root string, size int64) (string, []byte, error) {
	publisher, err := release.NewPublisher()
	if err != nil {
		return "", nil, err
	}
	dist := filepath.Join(root, "release")
	if _, err := publisher.Publish(dist, "v2", 2, size, fixtureSeed); err != nil {
		return "", nil, err
	}
	verifier, err := os.ReadFile(filepath.Join(dist, release.VerifierFilename))
	return dist, verifier, err
}

func millis(duration time.Duration) float64 { return float64(duration) / float64(time.Millisecond) }

func tempWorkTree(parent, pattern string) (string, error) {
	if parent != "" {
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", err
		}
	}
	return os.MkdirTemp(parent, pattern)
}

func writeJSON(out, filename string, value any) error {
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(out, filename), append(body, '\n'), 0o644)
}

func writeCSV(out string, rows []benchmarkRow) error {
	return atomicfile.Replace(filepath.Join(out, "transfer-benchmark.csv"), 0o644, func(dest io.Writer) error {
		writer := csv.NewWriter(dest)
		if err := writer.Write([]string{"trial", "mode", "initial_bytes", "retry_bytes", "total_bytes",
			"resume_offset", "initial_ms", "retry_ms", "total_ms", "active_slot", "final_phase"}); err != nil {
			return err
		}
		for _, row := range rows {
			if err := writer.Write([]string{
				strconv.Itoa(row.Trial), row.Mode, strconv.FormatInt(row.FirstBytes, 10),
				strconv.FormatInt(row.RetryBytes, 10), strconv.FormatInt(row.TotalBytes, 10),
				strconv.FormatInt(row.Offset, 10), fmt.Sprintf("%.3f", row.FirstMS),
				fmt.Sprintf("%.3f", row.RetryMS), fmt.Sprintf("%.3f", row.TotalMS),
				row.FinalSlot, row.FinalStatus,
			}); err != nil {
				return err
			}
		}
		writer.Flush()
		return writer.Error()
	})
}
