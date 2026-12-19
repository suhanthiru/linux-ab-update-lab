// Package device implements a directory-backed Linux A/B device.
package device

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/suhanthiru/linux-ab-update-lab/internal/atomicfile"
	"github.com/suhanthiru/linux-ab-update-lab/internal/release"
)

var ErrBusy = errors.New("another process holds the device lock")

type Phase string

const (
	Confirmed         Phase = "confirmed"
	Downloading       Phase = "downloading"
	Verified          Phase = "verified"
	Staged            Phase = "staged"
	PendingActivation Phase = "pending_activation"
	Trial             Phase = "trial"
	RolledBack        Phase = "rolled_back"
)

type Slot string

const (
	slotA Slot = "A"
	slotB Slot = "B"
)

func (s Slot) other() Slot {
	if s == slotA {
		return slotB
	}
	return slotA
}

type Installation struct {
	Slot     Slot   `json:"slot"`
	Version  string `json:"version"`
	Sequence int    `json:"sequence"`
	Size     int64  `json:"size_bytes"`
	SHA256   string `json:"sha256"`
}

func (i Installation) matches(m release.Manifest) bool {
	return i.Version == m.Version && i.Sequence == m.Sequence && i.Size == m.Size && i.SHA256 == m.SHA256
}

func (i Installation) validate() bool {
	return (i.Slot == slotA || i.Slot == slotB) && i.Version != "" && i.Sequence >= 0 &&
		i.Size > 0 && i.Size <= release.MaxArtifactBytes && release.ValidDigest(i.SHA256)
}

// State is a single durable checkpoint. ActiveSlot is the simulated boot
// selector. Confirmed is the last-known-good installation.
type State struct {
	Schema      int           `json:"schema"`
	Generation  int           `json:"generation"`
	Phase       Phase         `json:"phase"`
	ActiveSlot  Slot          `json:"active_slot"`
	Confirmed   Installation  `json:"confirmed"`
	Candidate   *Installation `json:"candidate,omitempty"`
	LastOutcome string        `json:"last_outcome"`
}

func (s State) validate() error {
	if s.Schema != 1 || s.Generation < 1 || !s.Confirmed.validate() {
		return errors.New("invalid device checkpoint")
	}
	expected := s.Confirmed.Slot
	switch s.Phase {
	case Confirmed, RolledBack:
		if s.Candidate != nil {
			return errors.New("terminal checkpoint contains a candidate")
		}
	case Downloading, Verified, Staged, PendingActivation, Trial:
		if s.Candidate == nil || !s.Candidate.validate() || s.Candidate.Slot == s.Confirmed.Slot ||
			s.Candidate.Sequence <= s.Confirmed.Sequence {
			return errors.New("invalid candidate in checkpoint")
		}
		if s.Phase == Trial {
			expected = s.Candidate.Slot
		}
	default:
		return errors.New("unknown device phase")
	}
	if s.ActiveSlot != expected {
		return errors.New("active slot disagrees with checkpoint phase")
	}
	return nil
}

type Store struct {
	Root string
}

func (s Store) checkpointPath() string { return filepath.Join(s.Root, "state.json") }
func (s Store) partialPath() string    { return filepath.Join(s.Root, "scratch", "download.part") }
func (s Store) verifierPath() string   { return filepath.Join(s.Root, release.VerifierFilename) }

func (s Store) payloadPath(slot Slot) string {
	return filepath.Join(s.Root, "slots", string(slot), "payload.bin")
}

func (s Store) Init(verifier []byte) error {
	if err := release.CheckVerifier(string(verifier)); err != nil {
		return err
	}
	if err := os.Mkdir(s.Root, 0o700); err != nil {
		return fmt.Errorf("make fresh device directory: %w", err)
	}
	for _, dirname := range []string{"slots", "slots/A", "slots/B", "scratch"} {
		if err := os.Mkdir(filepath.Join(s.Root, dirname), 0o700); err != nil {
			return err
		}
	}
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	base := []byte("Factory version of the toy A/B data fixture. Never executed.\n")
	if err := atomicfile.Write(s.payloadPath(slotA), base, 0o600); err != nil {
		return err
	}
	if err := atomicfile.Write(s.verifierPath(), verifier, 0o600); err != nil {
		return err
	}
	if err := errors.Join(
		atomicfile.SyncDir(filepath.Join(s.Root, "slots")),
		atomicfile.SyncDir(filepath.Dir(s.Root)),
	); err != nil {
		return err
	}
	state := State{
		Schema: 1, Phase: Confirmed, ActiveSlot: slotA, LastOutcome: "factory-initialized",
		Confirmed: Installation{
			Slot: slotA, Version: "factory", Sequence: 0,
			Size: int64(len(base)), SHA256: fmt.Sprintf("%x", sha256.Sum256(base)),
		},
	}
	return s.save(&state)
}

// Status reads a complete before or after snapshot without locking.
func (s Store) Status() (State, error) {
	data, err := os.ReadFile(s.checkpointPath())
	if err != nil {
		return State{}, err
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return State{}, fmt.Errorf("read device checkpoint: %w", err)
	}
	return state, state.validate()
}

func (s Store) save(state *State) error {
	next := *state
	next.Generation++
	if err := next.validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicfile.Write(s.checkpointPath(), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write device checkpoint: %w", err)
	}
	*state = next
	return nil
}

func (s Store) lock() (*os.File, error) {
	file, err := os.OpenFile(filepath.Join(s.Root, "update.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrBusy
		}
		return nil, err
	}
	return file, nil
}

func (s Store) validatePayload(installation Installation) error {
	return release.VerifyArtifact(s.payloadPath(installation.Slot), installation.SHA256, installation.Size)
}
