package main

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/webdav"
)

const (
	// maxLockDuration caps every WebDAV lock, including Infinite requests, so
	// a lock left behind by a client cannot block writes until a restart.
	maxLockDuration = 10 * time.Minute
	// maxLocks bounds the locks held in memory at once.
	maxLocks = 64
)

// capLockTimeout rewrites a LOCK Timeout header that is missing, Infinite, or
// longer than maxLockDuration so the granted timeout reported to the client
// matches the one the server enforces.
func capLockTimeout(header http.Header) {
	value, _, _ := strings.Cut(header.Get("Timeout"), ",")
	value = strings.TrimSpace(value)
	if seconds, ok := strings.CutPrefix(value, "Second-"); ok {
		n, err := strconv.ParseInt(seconds, 10, 64)
		if err == nil && n >= 0 && n <= int64(maxLockDuration/time.Second) {
			return
		}
		if err != nil && strings.Trim(seconds, "0123456789") != "" {
			return // Let the WebDAV handler reject the malformed value.
		}
	} else if value != "" && value != "Infinite" {
		return
	}
	header.Set("Timeout", "Second-"+strconv.Itoa(int(maxLockDuration/time.Second)))
}

func capLockDuration(duration time.Duration) time.Duration {
	if duration < 0 || duration > maxLockDuration {
		return maxLockDuration
	}
	return duration
}

// limitedLocks bounds the duration and number of WebDAV locks.
type limitedLocks struct {
	webdav.LockSystem
	mu      sync.Mutex
	expires map[string]time.Time
}

func newLockSystem() *limitedLocks {
	return &limitedLocks{LockSystem: webdav.NewMemLS(), expires: map[string]time.Time{}}
}

func (locks *limitedLocks) Create(now time.Time, details webdav.LockDetails) (string, error) {
	details.Duration = capLockDuration(details.Duration)
	locks.mu.Lock()
	defer locks.mu.Unlock()
	for token, expires := range locks.expires {
		if !now.Before(expires) {
			delete(locks.expires, token)
		}
	}
	if len(locks.expires) >= maxLocks {
		return "", webdav.ErrLocked
	}
	token, err := locks.LockSystem.Create(now, details)
	if err == nil {
		locks.expires[token] = now.Add(details.Duration)
	}
	return token, err
}

func (locks *limitedLocks) Refresh(now time.Time, token string, duration time.Duration) (webdav.LockDetails, error) {
	duration = capLockDuration(duration)
	details, err := locks.LockSystem.Refresh(now, token, duration)
	if err == nil {
		locks.mu.Lock()
		locks.expires[token] = now.Add(duration)
		locks.mu.Unlock()
	}
	return details, err
}

func (locks *limitedLocks) Unlock(now time.Time, token string) error {
	err := locks.LockSystem.Unlock(now, token)
	if err == nil {
		locks.mu.Lock()
		delete(locks.expires, token)
		locks.mu.Unlock()
	}
	return err
}
