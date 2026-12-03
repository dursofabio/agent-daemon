package layout

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// ErrBusy means the folder's lock is held: its owner is alive.
var ErrBusy = errors.New("layout: run folder is locked by a live owner")

// ErrMoved means the folder was discarded while being acquired: Resolve again.
var ErrMoved = errors.New("layout: run folder was discarded while acquiring it")

// Owner is the content of .task_owner.
type Owner struct {
	DaemonID   string     `json:"daemon_id"`
	PID        int        `json:"pid"`
	Host       string     `json:"host,omitempty"`
	RunID      string     `json:"run_id,omitempty"`
	AcquiredAt time.Time  `json:"acquired_at"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
}

// LastUsed is when the folder was last in use.
func (o Owner) LastUsed() time.Time {
	if o.ReleasedAt != nil && o.ReleasedAt.After(o.AcquiredAt) {
		return *o.ReleasedAt
	}
	return o.AcquiredAt
}

// Liveness answers "is the owner alive?".
type Liveness int

const (
	// NoLock: there is no .task_lock, the folder was never owned by a daemon.
	NoLock Liveness = iota
	// Dead: the lock file exists and nobody holds it.
	Dead
	// Alive: a process (possibly this one, through another descriptor) holds it.
	Alive
)

func (v Liveness) String() string {
	switch v {
	case Dead:
		return "dead"
	case Alive:
		return "alive"
	default:
		return "no-lock"
	}
}

// Lease is an owned run folder. Release it when the run is over.
type Lease struct {
	lock  *Lock
	owner Owner
	now   func() time.Time
}

// Acquire takes the folder's lock without waiting and records owner in
// .task_owner. ErrBusy if another owner is alive.
//
// The lock lives on a descriptor of the calling process. Go opens files with
// O_CLOEXEC, so agent processes started later never inherit it: the lock
// answers for the daemon, not for its children.
func (l *Layout) Acquire(d RunDir, owner Owner) (*Lease, error) {
	lk, err := TryLock(d)
	if err != nil {
		return nil, err
	}
	// GC may have moved the folder to the trash between our open and flock:
	// the lock we hold must be the one at the folder's path.
	if !lk.isCurrent() {
		lk.Unlock()
		return nil, ErrMoved
	}
	if owner.PID == 0 {
		owner.PID = os.Getpid()
	}
	if owner.Host == "" {
		owner.Host, _ = os.Hostname()
	}
	owner.AcquiredAt = l.now().UTC()
	owner.ReleasedAt = nil
	if err := writeOwner(d, owner); err != nil {
		lk.Unlock()
		return nil, err
	}
	return &Lease{lock: lk, owner: owner, now: l.now}, nil
}

// Dir returns the leased folder.
func (s *Lease) Dir() RunDir { return s.lock.dir }

// Release records the end of use in .task_owner and drops the lock.
func (s *Lease) Release() error {
	t := s.now().UTC()
	s.owner.ReleasedAt = &t
	err := writeOwner(s.lock.dir, s.owner)
	s.lock.Unlock()
	return err
}

// ReadOwner returns the folder's owner, or nil if there is no .task_owner.
func ReadOwner(d RunDir) (*Owner, error) {
	data, err := os.ReadFile(d.OwnerFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("layout: %w", err)
	}
	var o Owner
	if err := json.Unmarshal(data, &o); err != nil {
		return nil, fmt.Errorf("layout: %s: %w", d.OwnerFile(), err)
	}
	return &o, nil
}

func writeOwner(d RunDir, o Owner) error {
	data, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	if err := WriteFileAtomic(d.OwnerFile(), data, 0o644); err != nil {
		return fmt.Errorf("layout: write owner: %w", err)
	}
	return nil
}
