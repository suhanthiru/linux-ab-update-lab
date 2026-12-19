package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/suhanthiru/linux-ab-update-lab/internal/atomicfile"
	"github.com/suhanthiru/linux-ab-update-lab/internal/release"
)

var (
	ErrUnhealthy  = errors.New("trial health check failed")
	ErrSpaceLimit = errors.New("artifact exceeds the simulated device space limit")
)

// BenchmarkPoints returns the process termination checkpoints exercised by
// the CLI matrix. The closure runs only after each named operation succeeds.
func BenchmarkPoints() []string {
	return []string{
		"download-recorded", "partial-persisted", "verified-recorded", "slot-renamed", "staged-recorded",
		"pending-recorded", "trial-recorded", "health-passed", "confirmed-recorded",
	}
}

type Event struct {
	At      time.Time `json:"at_utc"`
	Device  string    `json:"device"`
	Attempt string    `json:"attempt"`
	Point   string    `json:"point"`
	Phase   Phase     `json:"phase"`
	Bytes   int64     `json:"bytes,omitempty"`
	Detail  string    `json:"detail,omitempty"`
}

type Options struct {
	Restart     bool
	SpaceLimit  int64
	Attempt     string
	HealthCheck func(context.Context, Installation) error
	OnEvent     func(Event)
	Failpoint   func(string)
}

type Result struct {
	State           State `json:"state"`
	DownloadedBytes int64 `json:"downloaded_bytes"`
	ResumeOffset    int64 `json:"resume_offset"`
	AlreadyCurrent  bool  `json:"already_current"`
}

// Recover resolves a previous interrupted activation. Downloads are left
// resumable. The verified phase can also preserve a completed slot rename.
func (s Store) Recover() (State, error) {
	lock, err := s.lock()
	if err != nil {
		return State{}, err
	}
	defer lock.Close()
	return s.recoverLocked()
}

func (s Store) recoverLocked() (State, error) {
	state, err := s.Status()
	if err != nil {
		return state, err
	}
	if err := s.validatePayload(state.Confirmed); err != nil {
		return state, fmt.Errorf("last confirmed payload failed validation: %w", err)
	}
	switch state.Phase {
	case Staged, PendingActivation, Trial:
		err = s.rollback(&state, "interrupted before health confirmation")
	case RolledBack:
		err = s.cleanRolledBack(state)
	}
	return state, err
}

func (s Store) rollback(state *State, reason string) error {
	state.Candidate = nil
	state.ActiveSlot = state.Confirmed.Slot
	state.Phase = RolledBack
	state.LastOutcome = reason
	if err := s.save(state); err != nil {
		return err
	}
	return s.cleanRolledBack(*state)
}

func (s Store) cleanRolledBack(state State) error {
	return errors.Join(
		atomicfile.Remove(s.payloadPath(state.Confirmed.Slot.other())),
		atomicfile.Remove(s.partialPath()),
	)
}

// Update makes one attempt. A caller can retry a network interruption without
// advancing the confirmed slot. The lock covers the checkpoint and staging.
func (s Store) Update(ctx context.Context, client *release.Client, options Options) (result Result, err error) {
	lock, err := s.lock()
	if err != nil {
		return result, err
	}
	defer lock.Close()
	state, err := s.recoverLocked()
	defer func() {
		if snapshot, readErr := s.Status(); readErr == nil {
			result.State = snapshot
		}
	}()
	if err != nil {
		return result, err
	}
	key, err := os.ReadFile(s.verifierPath())
	if err != nil {
		return result, err
	}
	manifest, err := client.Fetch(ctx, string(key))
	if err != nil {
		return result, err
	}
	if state.Confirmed.matches(manifest) {
		result.AlreadyCurrent = true
		return result, nil
	}
	if manifest.Sequence <= state.Confirmed.Sequence {
		return result, errors.New("release sequence does not advance the last confirmed installation")
	}
	if options.SpaceLimit > 0 && manifest.Size > options.SpaceLimit {
		return result, ErrSpaceLimit
	}
	runner := updateRun{store: s, state: &state, options: options}
	if err := runner.prepare(manifest); err != nil {
		return result, err
	}
	if err := runner.receive(ctx, client, manifest, &result); err != nil {
		return result, err
	}
	return result, runner.activate(ctx)
}

type updateRun struct {
	store   Store
	state   *State
	options Options
}

func (r updateRun) prepare(manifest release.Manifest) error {
	if r.state.Candidate != nil && r.state.Candidate.matches(manifest) && !r.options.Restart {
		return nil
	}
	if err := atomicfile.Remove(r.store.partialPath()); err != nil {
		return err
	}
	r.state.Candidate = &Installation{
		Slot: r.state.Confirmed.Slot.other(), Version: manifest.Version,
		Sequence: manifest.Sequence, Size: manifest.Size, SHA256: manifest.SHA256,
	}
	r.state.LastOutcome = "in-progress"
	return r.transition(Downloading, "download-recorded")
}

func (r updateRun) receive(
	ctx context.Context, client *release.Client, manifest release.Manifest, result *Result,
) error {
	candidate := *r.state.Candidate
	if r.state.Phase == Verified && r.store.validatePayload(candidate) == nil {
		if err := atomicfile.Remove(r.store.partialPath()); err != nil {
			return err
		}
		r.event("reused-renamed-slot", 0, "")
		return r.transition(Staged, "staged-recorded")
	}
	part := r.store.partialPath()
	offset, err := partialSize(part, manifest.Size)
	if err != nil {
		return err
	}
	if offset < manifest.Size {
		result.ResumeOffset = offset
		read, err := client.Download(ctx, manifest, part, offset)
		result.DownloadedBytes = read
		detail := ""
		if err != nil {
			detail = err.Error()
		}
		r.event("artifact-received", read, detail)
		if err != nil {
			if read > 0 && errors.Is(err, release.ErrIncompleteTransfer) {
				r.point("partial-persisted")
			}
			return err
		}
	}
	if err := release.VerifyArtifact(part, manifest.SHA256, manifest.Size); err != nil {
		return errors.Join(err, atomicfile.Remove(part))
	}
	if err := r.transition(Verified, "verified-recorded"); err != nil {
		return err
	}
	if err := atomicfile.Rename(part, r.store.payloadPath(candidate.Slot)); err != nil {
		return err
	}
	r.point("slot-renamed")
	return r.transition(Staged, "staged-recorded")
}

func (r updateRun) activate(ctx context.Context) error {
	if err := r.transition(PendingActivation, "pending-recorded"); err != nil {
		return err
	}
	r.state.ActiveSlot = r.state.Candidate.Slot
	if err := r.transition(Trial, "trial-recorded"); err != nil {
		return err
	}
	err := ctx.Err()
	if err == nil && r.options.HealthCheck != nil {
		err = r.options.HealthCheck(ctx, *r.state.Candidate)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		rollbackErr := r.store.rollback(r.state, "mock health check did not pass")
		r.event("health-failed", 0, err.Error())
		return errors.Join(fmt.Errorf("%w: %w", ErrUnhealthy, err), rollbackErr)
	}
	r.point("health-passed")
	r.state.Confirmed = *r.state.Candidate
	r.state.Candidate = nil
	r.state.LastOutcome = "health-confirmed"
	return r.transition(Confirmed, "confirmed-recorded")
}

func (r updateRun) transition(phase Phase, point string) error {
	r.state.Phase = phase
	if err := r.store.save(r.state); err != nil {
		return err
	}
	r.point(point)
	return nil
}

func (r updateRun) point(point string) {
	r.event(point, 0, "")
	if r.options.Failpoint != nil {
		r.options.Failpoint(point)
	}
}

func (r updateRun) event(point string, bytes int64, detail string) {
	if r.options.OnEvent != nil {
		r.options.OnEvent(Event{
			At: time.Now().UTC(), Device: r.store.Root, Attempt: r.options.Attempt,
			Point: point, Phase: r.state.Phase, Bytes: bytes, Detail: detail,
		})
	}
}

func partialSize(path string, limit int64) (int64, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("partial artifact is not a regular file")
	}
	if info.Size() > limit {
		return 0, atomicfile.Remove(path)
	}
	return info.Size(), nil
}
