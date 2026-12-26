package storage

import "time"

// BalancerSettings are the owner's choices, read again before every file.
type BalancerSettings struct {
	Enabled bool
	// Threshold is the difference in percent that starts an automatic run.
	Threshold float64
	// MaxBytesPerSecond keeps copying from slowing the photos down; 0 is unlimited.
	MaxBytesPerSecond int64
	// NightOnly limits automatic runs to 01:00-06:00.
	NightOnly bool
}

// BalancerStatus is what the admin panel shows.
type BalancerStatus struct {
	State      string     `json:"state"` // idle, balancing, draining
	Spread     float64    `json:"spread_percent"`
	From       string     `json:"from,omitempty"`
	To         string     `json:"to,omitempty"`
	FileBytes  int64      `json:"file_bytes,omitempty"`
	DoneBytes  int64      `json:"done_bytes,omitempty"`
	MovedFiles int64      `json:"moved_files"`
	MovedBytes int64      `json:"moved_bytes"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
	// Damaged lists photos whose bytes no longer match their hash. They stay
	// where they are.
	Damaged []string `json:"damaged,omitempty"`
}
