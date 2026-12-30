package sound

import (
	"sync"
	"time"
)

const (
	maxJobs       = 1024
	maxCallerJobs = 64
	jobLifetime   = time.Hour
)

type job struct {
	owner, model      string
	authID, accountID string
	expires           time.Time
	result
}

// Reserve before calling Sound. If the store is full, never start a job
// whose result the caller could not retrieve. In-flight reservations have
// no expiry and are released on every failure path.
type jobStore struct {
	mu      sync.Mutex
	entries map[string]job
	now     func() time.Time
}

func (s *jobStore) reserve(id, owner string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	owned := 0
	for key, j := range s.entries {
		if !j.expires.IsZero() && !j.expires.After(now) {
			delete(s.entries, key)
		} else if j.owner == owner {
			owned++
		}
	}
	if len(s.entries) >= maxJobs || owned >= maxCallerJobs {
		return false
	}
	s.entries[id] = job{owner: owner}
	return true
}

func (s *jobStore) save(id string, j job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.entries[id]
	if !ok || current.owner != j.owner {
		return
	}
	if current.expires.IsZero() {
		j.expires = s.now().Add(jobLifetime)
	} else if !current.expires.After(s.now()) || (current.wavURL != "" && j.wavURL == "") {
		return
	}
	s.entries[id] = j
}

func (s *jobStore) releaseReservation(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries[id].expires.IsZero() {
		delete(s.entries, id)
	}
}

func (s *jobStore) lookup(id, owner string) (job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.entries[id]
	if !ok || j.expires.IsZero() || j.owner != owner {
		return job{}, false
	}
	if !j.expires.After(s.now()) {
		delete(s.entries, id)
		return job{}, false
	}
	return j, true
}
