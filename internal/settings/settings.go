// Package settings holds the settings the owner changes in the admin panel. A
// setting that was never changed follows the server's configuration.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"family-photo-cloud/internal/gateway"
	"family-photo-cloud/internal/storage"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Values are all settings in effect.
type Values struct {
	Strategy           storage.Strategy `json:"strategy"`
	Balance            bool             `json:"balance"`
	BalanceThreshold   float64          `json:"balance_threshold_percent"`
	BalanceSpeed       int64            `json:"balance_mb_per_second"` // 0 = as fast as the drives go
	BalanceNightOnly   bool             `json:"balance_night_only"`
	MinimumFreeGB      float64          `json:"minimum_free_gb"`
	Uploads            int              `json:"concurrent_uploads"`
	UploadsPerUser     int              `json:"concurrent_uploads_per_user"`
	UploadsPaused      bool             `json:"uploads_paused"`
	TrashRetentionDays int              `json:"trash_retention_days"`
	DebugLog           bool             `json:"debug_log"`
}

const gigabyte = 1e9

// Range is what a number setting accepts.
type Range struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// Ranges lists the number settings.
var Ranges = map[string]Range{
	"balance_threshold_percent":   {1, 50},
	"balance_mb_per_second":       {0, 2000},
	"minimum_free_gb":             {1, 10000},
	"concurrent_uploads":          {1, 32},
	"concurrent_uploads_per_user": {1, 32},
	"trash_retention_days":        {7, 365},
}

// InvalidError names the setting that was refused.
type InvalidError struct{ Key string }

func (e *InvalidError) Error() string { return "invalid setting: " + e.Key }

// Defaults fills in the settings that have no server configuration.
func Defaults(minimumFreeBytes int64, uploads, uploadsPerUser int) Values {
	return Values{
		Strategy: storage.ByPercent, Balance: true, BalanceThreshold: 5, BalanceSpeed: 40,
		MinimumFreeGB: float64(minimumFreeBytes) / gigabyte, Uploads: uploads, UploadsPerUser: uploadsPerUser,
		TrashRetentionDays: 30,
	}
}

// Policy is how new originals are spread.
func (v Values) Policy() storage.Policy {
	return storage.Policy{Strategy: v.Strategy, FloorBytes: v.minimumFreeBytes()}
}

func (v Values) Balancer() storage.BalancerSettings {
	return storage.BalancerSettings{
		Enabled: v.Balance, Threshold: v.BalanceThreshold,
		MaxBytesPerSecond: v.BalanceSpeed * 1_000_000, NightOnly: v.BalanceNightOnly,
	}
}

func (v Values) Limits() gateway.Limits {
	return gateway.Limits{
		MinimumFreeBytes: v.minimumFreeBytes(), ConcurrentUploads: v.Uploads,
		ConcurrentUploadsPerUser: min(v.UploadsPerUser, v.Uploads), UploadsPaused: v.UploadsPaused,
		TrashRetention: time.Duration(v.TrashRetentionDays) * 24 * time.Hour,
	}
}

func (v Values) minimumFreeBytes() int64 { return int64(math.Round(v.MinimumFreeGB * gigabyte)) }

// Live is the settings in effect right now, safe for concurrent use.
type Live struct {
	pool     *pgxpool.Pool
	defaults Values
	onChange func(Values)

	saving  sync.Mutex
	current atomic.Pointer[state]
}

type state struct {
	values  Values
	changed map[string]json.RawMessage
}

// Load reads the saved settings. onChange runs now and after every change.
func Load(ctx context.Context, pool *pgxpool.Pool, defaults Values, onChange func(Values)) (*Live, error) {
	live := &Live{pool: pool, defaults: defaults, onChange: onChange}
	var saved []byte
	if err := pool.QueryRow(ctx, `SELECT settings FROM server_settings`).Scan(&saved); err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	next, err := live.merge(saved, nil)
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	live.use(next)
	return live, nil
}

func (l *Live) use(next *state) {
	l.current.Store(next)
	if l.onChange != nil {
		l.onChange(next.values)
	}
}

func (l *Live) Values() Values   { return l.current.Load().values }
func (l *Live) Defaults() Values { return l.defaults }

// Changed names the settings that differ from the configuration.
func (l *Live) Changed() []string {
	names := []string{}
	for name := range l.current.Load().changed {
		names = append(names, name)
	}
	return names
}

// merge applies a change (null returns a setting to its default) to the saved
// settings.
func (l *Live) merge(saved []byte, change map[string]json.RawMessage) (*state, error) {
	next := &state{values: l.defaults, changed: map[string]json.RawMessage{}}
	if err := json.Unmarshal(saved, &next.changed); err != nil {
		return nil, err
	}
	for name, value := range change {
		if string(value) == "null" {
			delete(next.changed, name)
		} else {
			next.changed[name] = value
		}
	}
	for name, value := range next.changed {
		if err := next.values.set(name, value); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func (v *Values) set(name string, value json.RawMessage) error {
	known, _ := json.Marshal(*v)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(known, &fields)
	if _, ok := fields[name]; !ok {
		return &InvalidError{Key: name}
	}
	single, err := json.Marshal(map[string]json.RawMessage{name: value})
	if err != nil {
		return &InvalidError{Key: name}
	}
	if err := json.Unmarshal(single, v); err != nil {
		return &InvalidError{Key: name}
	}
	if limits, ok := Ranges[name]; ok {
		var number float64
		if err := json.Unmarshal(value, &number); err != nil || number < limits.Min || number > limits.Max {
			return &InvalidError{Key: name}
		}
	}
	if v.Strategy != storage.ByPercent && v.Strategy != storage.ByBytes {
		return &InvalidError{Key: "strategy"}
	}
	return nil
}

// Save applies a change and records it with record in the same transaction.
func (l *Live) Save(ctx context.Context, actorID string, change map[string]json.RawMessage, record func(pgx.Tx) error) error {
	if len(change) == 0 {
		return errors.New("no settings to change")
	}
	l.saving.Lock()
	defer l.saving.Unlock()
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var saved []byte
	if err := tx.QueryRow(ctx, `SELECT settings FROM server_settings FOR UPDATE`).Scan(&saved); err != nil {
		return err
	}
	next, err := l.merge(saved, change)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(next.changed)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
        UPDATE server_settings SET settings = $1::jsonb, updated_at = now(), updated_by = $2::uuid`,
		string(encoded), actorID); err != nil {
		return err
	}
	if err := record(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	l.use(next)
	return nil
}
