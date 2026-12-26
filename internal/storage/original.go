package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"

	"family-photo-cloud/internal/vault"
)

// StoredOriginal describes the bytes on disk.
type StoredOriginal struct {
	SHA256 [32]byte
	Size   int64
}

// OpenOriginal finds an original and opens it for its owner.
func (s *Set) OpenOriginal(key, owner string, mediaKey *vault.Key) (*vault.Reader, error) {
	file, err := s.open(key)
	if err != nil {
		return nil, err
	}
	reader, err := mediaKey.Open(file, owner)
	if err != nil {
		file.Close()
	}
	return reader, err
}

// VerifyOriginal authenticates a published original and measures its ciphertext.
func (s *Set) VerifyOriginal(ctx context.Context, name, key, owner string, mediaKey *vault.Key, hash [32]byte, size int64) (StoredOriginal, error) {
	volume, err := s.verify(name)
	if err != nil {
		return StoredOriginal{}, err
	}
	destination, err := join(volume.root, key)
	if err != nil {
		return StoredOriginal{}, err
	}
	return verifyOriginal(ctx, volume.root, destination, owner, mediaKey, hash, size)
}

func verifyOriginal(ctx context.Context, root, destination, owner string, mediaKey *vault.Key, hash [32]byte, size int64) (StoredOriginal, error) {
	file, err := os.Open(destination)
	if err != nil {
		return StoredOriginal{}, err
	}
	reader, err := mediaKey.Open(file, owner)
	if err != nil {
		file.Close()
		if errors.Is(err, vault.ErrNotEncrypted) || errors.Is(err, vault.ErrDamaged) {
			err = errors.Join(ErrDamaged, err)
		}
		return StoredOriginal{}, err
	}
	defer reader.Close()
	count, digest, err := hashCopy(ctx, io.Discard, reader, nil)
	if err != nil {
		if errors.Is(err, vault.ErrDamaged) {
			err = errors.Join(ErrDamaged, err)
		}
		return StoredOriginal{}, err
	}
	if count != size || !bytes.Equal(digest, hash[:]) {
		return StoredOriginal{}, ErrDamaged
	}
	count, digest, err = hashCopy(ctx, io.Discard, io.NewSectionReader(file, 0, vault.EncryptedSize(size)), nil)
	if err != nil {
		return StoredOriginal{}, err
	}
	if count != vault.EncryptedSize(size) {
		return StoredOriginal{}, ErrDamaged
	}
	if err := file.Sync(); err != nil {
		return StoredOriginal{}, err
	}
	if err := syncPublished(root, destination); err != nil {
		return StoredOriginal{}, err
	}
	return StoredOriginal{SHA256: [32]byte(digest), Size: count}, nil
}

// CommitOriginal encrypts staged bytes on the target drive. An empty target
// uses normal placement. The caller holds the key's lock through database commit.
func (s *Set) CommitOriginal(ctx context.Context, name, path, key, owner string, mediaKey *vault.Key, hash [32]byte, size int64) (string, StoredOriginal, error) {
	encryptedSize := vault.EncryptedSize(size)
	if encryptedSize <= 0 {
		return "", StoredOriginal{}, vault.ErrSize
	}
	if name == "" {
		name = s.Place(encryptedSize)
	}
	stored, reachedDestination, err := s.writeOriginal(ctx, name, path, key, owner, mediaKey, hash, size, encryptedSize)
	if err != nil && name != Main && ctx.Err() == nil && fallbackOriginal(reachedDestination, err) {
		slog.Warn("photo drive failed; keeping the photo on the main drive", "drive", name, "error", err)
		name = Main
		stored, _, err = s.writeOriginal(ctx, name, path, key, owner, mediaKey, hash, size, encryptedSize)
	}
	return name, stored, err
}

func fallbackOriginal(reachedDestination bool, err error) bool {
	if reachedDestination {
		return errors.Is(err, ErrDamaged)
	}
	return !errors.Is(err, ErrDamaged) && !errors.Is(err, vault.ErrDamaged) && !errors.Is(err, vault.ErrSize)
}

func (s *Set) writeOriginal(ctx context.Context, name, path, key, owner string, mediaKey *vault.Key, hash [32]byte, size, encryptedSize int64) (StoredOriginal, bool, error) {
	volume, err := s.verify(name)
	if err != nil {
		return StoredOriginal{}, false, err
	}
	destination, err := join(volume.root, key)
	if err != nil {
		return StoredOriginal{}, false, err
	}
	_, err = os.Lstat(destination)
	if !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return StoredOriginal{}, true, err
		}
		stored, err := verifyOriginal(ctx, volume.root, destination, owner, mediaKey, hash, size)
		return stored, true, err
	}
	source, err := os.Open(path)
	if err != nil {
		return StoredOriginal{}, false, err
	}
	defer source.Close()
	encrypted := sha256.New()
	reachedDestination, err := publishIncoming(volume.root, destination, func(file *os.File) error {
		if err := mediaKey.EncryptContent(ctx, io.MultiWriter(file, encrypted), source, owner, size, hash); err != nil {
			return err
		}
		info, err := file.Stat()
		if err != nil {
			return err
		}
		if info.Size() != encryptedSize {
			return fmt.Errorf("encrypted length: %w", ErrDamaged)
		}
		return nil
	})
	if reachedDestination && errors.Is(err, fs.ErrExist) {
		stored, err := verifyOriginal(ctx, volume.root, destination, owner, mediaKey, hash, size)
		return stored, true, err
	}
	if err != nil {
		return StoredOriginal{}, reachedDestination, err
	}
	if _, err := s.verify(name); err != nil {
		return StoredOriginal{}, true, err
	}
	return StoredOriginal{SHA256: [32]byte(encrypted.Sum(nil)), Size: encryptedSize}, true, nil
}
