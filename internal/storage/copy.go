package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ErrDamaged means a file's bytes no longer match their recorded hash.
var ErrDamaged = errors.New("file does not match its recorded hash")

// CopyIn writes a verified copy of source to a drive other than the main one.
// The file appears under its key only when every byte is on the disk and
// matches the hash. An identical file already there is kept. Only one gateway
// writes, and the caller holds the content's lock.
func (s *Set) CopyIn(ctx context.Context, source *os.File, name, key, temporary string, hash [32]byte, size int64, pace func(int)) error {
	volume, err := s.verify(name)
	if err != nil {
		return err
	}
	destination, err := join(volume.root, key)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(destination); err == nil {
		return checkFile(ctx, destination, hash, size)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	folder := filepath.Join(volume.root, incoming)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	partial := filepath.Join(folder, temporary)
	file, err := os.OpenFile(partial, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(partial)
	written, digest, err := hashCopy(ctx, file, io.NewSectionReader(source, 0, size+1), pace)
	if err == nil && (written != size || !bytes.Equal(digest, hash[:])) {
		err = ErrDamaged
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	if err := os.Rename(partial, destination); err != nil {
		return err
	}
	for path := filepath.Dir(destination); path != volume.root && path != "." && path != "/"; path = filepath.Dir(path) {
		if err := syncFolder(path); err != nil {
			return err
		}
	}
	// The drive may have been pulled while its folder was being written to.
	_, err = s.verify(name)
	return err
}

func hashCopy(ctx context.Context, destination io.Writer, source io.Reader, pace func(int)) (int64, []byte, error) {
	hasher := sha256.New()
	buffer := make([]byte, 1<<20)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, nil, err
		}
		count, err := source.Read(buffer)
		if count > 0 {
			hasher.Write(buffer[:count])
			if _, writeErr := destination.Write(buffer[:count]); writeErr != nil {
				return written, nil, writeErr
			}
			written += int64(count)
			if pace != nil {
				pace(count)
			}
		}
		if errors.Is(err, io.EOF) {
			return written, hasher.Sum(nil), nil
		}
		if err != nil {
			return written, nil, err
		}
	}
}

func checkFile(ctx context.Context, path string, hash [32]byte, size int64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	count, digest, err := hashCopy(ctx, io.Discard, file, nil)
	if err != nil {
		return err
	}
	if count != size || !bytes.Equal(digest, hash[:]) {
		return ErrDamaged
	}
	return nil
}

func syncFolder(path string) error {
	folder, err := os.Open(path)
	if err != nil {
		return err
	}
	defer folder.Close()
	return folder.Sync()
}

// ClearIncoming deletes copies a crash cut short. Nothing else may be writing.
func (s *Set) ClearIncoming() error {
	for _, volume := range s.Volumes() {
		if !volume.Online || volume.Name == Main {
			continue
		}
		folder := filepath.Join(volume.root, incoming)
		entries, err := os.ReadDir(folder)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := os.RemoveAll(filepath.Join(folder, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Speed is what a drive test measured.
type Speed struct {
	WriteMBps float64 `json:"write_mbps"`
	ReadMBps  float64 `json:"read_mbps"`
	Bytes     int64   `json:"bytes"`
}

// Test writes, reads back and deletes a file on a drive.
func (s *Set) Test(ctx context.Context, name string) (Speed, error) {
	const size = 64 << 20
	volume, err := s.verify(name)
	if err != nil {
		return Speed{}, err
	}
	file, err := os.CreateTemp(volume.root, ".family-photo-probe-")
	if err != nil {
		return Speed{}, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	block := bytes.Repeat([]byte("family-photo-cloud drive test\n\x00\xff"), 1<<15)
	started := time.Now()
	expected := sha256.New()
	for written := 0; written < size; written += len(block) {
		if err := ctx.Err(); err != nil {
			return Speed{}, err
		}
		if _, err := file.Write(block); err != nil {
			return Speed{}, fmt.Errorf("write: %w", err)
		}
		expected.Write(block)
	}
	if err := file.Sync(); err != nil {
		return Speed{}, fmt.Errorf("write: %w", err)
	}
	writing := time.Since(started)
	dropCache(file)
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return Speed{}, err
	}
	started = time.Now()
	count, digest, err := hashCopy(ctx, io.Discard, file, nil)
	if err != nil {
		return Speed{}, fmt.Errorf("read: %w", err)
	}
	reading := time.Since(started)
	if !bytes.Equal(digest, expected.Sum(nil)) {
		return Speed{}, ErrDamaged
	}
	rate := func(elapsed time.Duration) float64 {
		return float64(count) / 1e6 / max(elapsed.Seconds(), 0.001)
	}
	return Speed{WriteMBps: rate(writing), ReadMBps: rate(reading), Bytes: count}, nil
}
