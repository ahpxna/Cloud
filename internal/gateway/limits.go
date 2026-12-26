package gateway

import (
	"net/http"
	"sync"
	"time"
)

// Limits are the limits the owner can change while the server runs.
type Limits struct {
	// MinimumFreeBytes stays free on the main drive.
	MinimumFreeBytes         int64
	ConcurrentUploads        int
	ConcurrentUploadsPerUser int
	// UploadsPaused refuses new uploads; those under way finish.
	UploadsPaused  bool
	TrashRetention time.Duration
}

func writeUploadsPaused(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "300")
	writeDirectProblem(w, http.StatusServiceUnavailable, "uploads_paused", "the owner has paused new uploads")
}

// refuseWhilePaused stops new upload sessions while uploads are paused.
func refuseWhilePaused(limits func() Limits, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && limits().UploadsPaused {
			writeUploadsPaused(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// patchLimiter bounds how many requests write upload bytes at once.
type patchLimiter struct {
	limits func() Limits
	mu     sync.Mutex
	total  int
	users  map[string]int
}

func newPatchLimiter(limits func() Limits) *patchLimiter {
	return &patchLimiter{limits: limits, users: make(map[string]int)}
}

func (limiter *patchLimiter) Acquire(userID string) bool {
	limits := limiter.limits()
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	if limiter.total >= limits.ConcurrentUploads || limiter.users[userID] >= limits.ConcurrentUploadsPerUser {
		return false
	}
	limiter.total++
	limiter.users[userID]++
	return true
}

func (limiter *patchLimiter) Release(userID string) {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	limiter.total--
	limiter.users[userID]--
	if limiter.users[userID] == 0 {
		delete(limiter.users, userID)
	}
}
