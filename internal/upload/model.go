package upload

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

type State string

const (
	StateCreated      State = "created"
	StateUploading    State = "uploading"
	StateReceived     State = "received"
	StateVerifying    State = "verifying"
	StateVerified     State = "verified"
	StateCommitting   State = "committing"
	StateAvailable    State = "available"
	StateFailed       State = "failed"
	StateExpired      State = "expired"
	StateQuarantining State = "quarantining"
	StateQuarantined  State = "quarantined"
)

var (
	ErrNotFound                   = errors.New("upload session not found")
	ErrConflict                   = errors.New("upload session conflict")
	ErrInvalidState               = errors.New("invalid upload state transition")
	ErrOwnerMismatch              = errors.New("upload owner mismatch")
	ErrChecksumMismatch           = errors.New("uploaded content checksum mismatch")
	ErrInsufficientStorage        = errors.New("insufficient storage capacity")
	ErrSessionLimit               = errors.New("too many active upload sessions")
	ErrCreateRateLimit            = errors.New("upload session creation rate limited")
	ErrUploadResourceInconsistent = errors.New("upload resource metadata is inconsistent")
	ErrUploadBusy                 = errors.New("upload resource is busy")
	// ErrAlreadyReceived means every byte arrived before a cancel request.
	ErrAlreadyReceived = errors.New("upload already received")
)

type Session struct {
	ID                string
	OwnerID           string
	ClientAssetID     string
	OriginalFilename  string
	MediaType         string
	ExpectedSize      int64
	ReceivedSize      int64
	ClientSHA256      [32]byte
	ServerSHA256      *[32]byte
	State             State
	TransportResource string
	FinalStorageKey   string
	ExpiresAt         time.Time
	AssetID           string
	VerificationClaim string
}

type verificationFenceKey struct{}

// WithVerificationFence carries the claim token from the worker that acquired
// a lease. Repository transitions reject a stale token after a lease reclaim.
func WithVerificationFence(ctx context.Context, claim string) context.Context {
	return context.WithValue(ctx, verificationFenceKey{}, claim)
}

func VerificationFence(ctx context.Context) string {
	claim, _ := ctx.Value(verificationFenceKey{}).(string)
	return claim
}

type CreateSessionInput struct {
	OwnerID             string
	ClientAssetID       string
	OriginalFilename    string
	MediaType           string
	ExpectedSize        int64
	ClientSHA256        [32]byte
	ExpiresAt           time.Time
	Now                 time.Time
	AvailableBytes      int64
	MinimumFreeBytes    int64
	MaxActiveSessions   int
	CreateWindow        time.Duration
	MaxCreatesPerWindow int
}

type Repository interface {
	CreateSession(context.Context, CreateSessionInput) (Session, bool, error)
	SessionByID(context.Context, string) (Session, error)
	ClaimTusCreation(context.Context, string, string, int64) error
	RecordProgress(context.Context, string, int64) error
	MarkReceived(context.Context, string, int64) error
	// ClaimVerification durably leases pending work before it enters an
	// in-memory worker queue. A process crash therefore delays work only until
	// the lease expires; it cannot create unbounded duplicate hash jobs.
	ClaimVerification(context.Context, string, time.Duration, int) ([]Session, error)
	RenewVerificationLease(context.Context, string, string, string, time.Duration) error
	BeginVerification(context.Context, string) (Session, error)
	MarkVerified(context.Context, string, [32]byte) error
	MarkCommitting(context.Context, string, string) error
	// MarkAvailable records the verified original and its stored representation.
	MarkAvailable(ctx context.Context, id, storageKey, volume string, hash, storedHash [32]byte, storedSize int64) error
	MarkQuarantineIntent(context.Context, string, [32]byte, string) error
	MarkQuarantined(context.Context, string, [32]byte, string) error
	MarkFailed(context.Context, string, string) error
	PendingVerification(context.Context, int) ([]Session, error)
	ExpiredSessions(context.Context, time.Time, int) ([]Session, error)
	MarkExpired(context.Context, string) error
	// MarkCancelled ends an unfinished upload at its owner's request.
	MarkCancelled(context.Context, string, string) error
	ResetForRetry(context.Context, string, string) (Session, error)
}

// SessionSummary is the owner's progress view of one upload.
type SessionSummary struct {
	ID               string    `json:"id"`
	OriginalFilename string    `json:"original_filename"`
	MediaType        string    `json:"media_type"`
	State            State     `json:"state"`
	ExpectedSize     int64     `json:"expected_size"`
	ReceivedSize     int64     `json:"received_size"`
	ErrorCode        string    `json:"error_code,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
	AssetID          string    `json:"asset_id,omitempty"`
}

// SessionLister lists an owner's most recently updated uploads.
type SessionLister interface {
	ListSessions(ctx context.Context, ownerID string, limit int) ([]SessionSummary, error)
}

// AssetRepository is deliberately read-only. Asset visibility is granted only
// after Repository.MarkAvailable completes the verified commit state machine.
type AssetRepository interface {
	ListAssets(context.Context, string, *AssetCursor, int) ([]Asset, error)
	AssetByID(context.Context, string, string) (Asset, error)
}

type AssetCursor struct {
	CreatedAt time.Time
	ID        string
}

type Asset struct {
	ID               string
	OwnerID          string
	StorageKey       string
	Volume           string
	OriginalFilename string
	MediaType        string
	ByteSize         int64
	ContentSHA256    [32]byte
	CreatedAt        time.Time
	storedSHA256     [32]byte
	storedSize       int64
}

func NewID() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate ID: %w", err)
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32], nil
}
