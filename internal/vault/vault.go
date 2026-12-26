package vault

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	magic      = "FPCENC01"
	headerSize = 72
	chunkSize  = 65536
	tagSize    = 16
	maxInt64   = int64(1<<63 - 1)

	ownerInfo = "family-photo-cloud owner v1"
	nameInfo  = "family-photo-cloud name v1"
	keyIDInfo = "family-photo-cloud key id v1"
	fileInfo  = "family-photo-cloud file v1"
	saltInfo  = "family-photo-cloud salt v1"
)

var (
	ErrNotEncrypted = errors.New("vault: not an encrypted file")
	ErrWrongKey     = errors.New("vault: wrong key")
	ErrWrongOwner   = errors.New("vault: wrong or invalid owner")
	ErrDamaged      = errors.New("vault: damaged encrypted file")
	ErrSize         = errors.New("vault: invalid plaintext size")

	errKey    = errors.New("vault: master key must contain 32 bytes")
	errOffset = errors.New("vault: invalid offset")
	errWhence = errors.New("vault: invalid seek whence")
)

// Key holds a master encryption key.
type Key struct {
	secret *keyMaterial
}

type keyMaterial struct {
	master [32]byte
	id     [8]byte
}

// NewKey creates a key from a 32-byte master secret.
func NewKey(master []byte) (*Key, error) {
	if len(master) != 32 {
		return nil, errKey
	}

	k := &Key{secret: new(keyMaterial)}
	copy(k.secret.master[:], master)

	id, err := hkdf.Key(sha256.New, k.secret.master[:], nil, keyIDInfo, 32)
	if err != nil {
		return nil, err
	}
	copy(k.secret.id[:], id)
	clear(id)

	return k, nil
}

// LoadKey reads a standard-base64 master key from a file.
func LoadKey(path string) (*Key, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	defer clear(data)

	encoded := bytes.TrimSpace(data)
	if len(encoded) != base64.StdEncoding.EncodedLen(32) {
		return nil, errKey
	}

	var master [33]byte
	defer clear(master[:])

	n, err := base64.StdEncoding.Strict().Decode(master[:], encoded)
	if err != nil || n != 32 {
		return nil, errKey
	}

	return NewKey(master[:n])
}

// String returns a redacted representation.
func (Key) String() string {
	return "Key(<redacted>)"
}

// GoString returns a redacted Go representation.
func (Key) GoString() string {
	return "Key(<redacted>)"
}

// Format formats the key without exposing its contents.
func (Key) Format(s fmt.State, _ rune) {
	_, _ = io.WriteString(s, "Key(<redacted>)")
}

// ID returns the hexadecimal key identifier.
func (k *Key) ID() string {
	if k == nil || k.secret == nil {
		return ""
	}
	return hex.EncodeToString(k.secret.id[:])
}

func parseOwner(owner string) ([16]byte, error) {
	var raw [16]byte

	if len(owner) != 36 ||
		owner[8] != '-' ||
		owner[13] != '-' ||
		owner[18] != '-' ||
		owner[23] != '-' {
		return raw, ErrWrongOwner
	}

	s := strings.ReplaceAll(owner, "-", "")
	if len(s) != 32 || s != strings.ToLower(s) {
		return raw, ErrWrongOwner
	}

	if _, err := hex.Decode(raw[:], []byte(s)); err != nil {
		return raw, ErrWrongOwner
	}

	return raw, nil
}

// Name returns an owner-specific hexadecimal content identifier.
func (k *Key) Name(owner string, hash [32]byte) (string, error) {
	if k == nil || k.secret == nil {
		return "", errKey
	}

	raw, err := parseOwner(owner)
	if err != nil {
		return "", err
	}

	key, err := hkdf.Key(
		sha256.New, k.secret.master[:], nil, nameInfo+string(raw[:]), 32,
	)
	if err != nil {
		return "", err
	}
	defer clear(key)

	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(hash[:])

	return hex.EncodeToString(mac.Sum(nil)), nil
}

func chunkCount(size int64) int64 {
	n := size / chunkSize
	if size%chunkSize != 0 || n == 0 {
		n++
	}
	return n
}

func chunkLength(size, index int64) int {
	return int(min(int64(chunkSize), size-index*chunkSize))
}

func chunkNonce(index int64, last bool) [12]byte {
	var nonce [12]byte
	binary.BigEndian.PutUint64(nonce[3:11], uint64(index))
	if last {
		nonce[11] = 1
	}
	return nonce
}

// EncryptedSize returns the encoded size, or -1 for an invalid size.
func EncryptedSize(size int64) int64 {
	if size < 0 || size > maxInt64-headerSize {
		return -1
	}

	n := chunkCount(size)
	if n > (maxInt64-headerSize-size)/tagSize {
		return -1
	}

	return headerSize + size + n*tagSize
}

func (k *Key) fileAEAD(header *[headerSize]byte) (cipher.AEAD, error) {
	ownerKey, err := hkdf.Key(
		sha256.New,
		k.secret.master[:],
		nil,
		ownerInfo+string(header[16:32]),
		32,
	)
	if err != nil {
		return nil, err
	}
	defer clear(ownerKey)

	fileKey, err := hkdf.Key(
		sha256.New,
		ownerKey,
		header[40:72],
		fileInfo+string(header[:40]),
		32,
	)
	if err != nil {
		return nil, err
	}
	defer clear(fileKey)

	block, err := aes.NewCipher(fileKey)
	if err != nil {
		return nil, err
	}

	return cipher.NewGCM(block)
}

func writeFull(dst io.Writer, p []byte) error {
	n, err := dst.Write(p)
	if err != nil {
		return err
	}
	if n != len(p) {
		return io.ErrShortWrite
	}
	return nil
}

func readPlaintext(src io.Reader, p []byte) error {
	_, err := io.ReadFull(src, p)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return ErrSize
	}
	return err
}

func checkEnd(src io.Reader) error {
	var extra [1]byte
	n, err := io.ReadFull(src, extra[:])
	if n != 0 {
		return ErrSize
	}
	if err == io.EOF {
		return nil
	}
	return err
}

// Encrypt writes an authenticated, chunked encryption of exactly size bytes with a random salt.
func (k *Key) Encrypt(
	ctx context.Context,
	dst io.Writer,
	src io.Reader,
	owner string,
	size int64,
) error {
	header, err := k.encryptionHeader(ctx, owner, size)
	if err != nil {
		return err
	}
	if _, err := rand.Read(header[40:]); err != nil {
		return err
	}
	return k.encrypt(ctx, dst, src, &header, size, nil)
}

// EncryptContent writes a deterministic encryption of exactly size bytes for owner.
// Callers must pass a source they have just hashed with SHA-256 and discard all
// output on error. The source is read from the beginning and rewound for
// encryption only after its hash is verified.
func (k *Key) EncryptContent(
	ctx context.Context,
	dst io.Writer,
	src io.ReadSeeker,
	owner string,
	size int64,
	hash [32]byte,
) error {
	header, err := k.encryptionHeader(ctx, owner, size)
	if err != nil {
		return err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	chunkHashes, err := verifyContent(ctx, src, size, hash)
	if err != nil {
		return err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := k.setContentSalt(&header, hash); err != nil {
		return err
	}
	return k.encrypt(ctx, dst, src, &header, size, chunkHashes)
}

func (k *Key) encryptionHeader(ctx context.Context, owner string, size int64) ([headerSize]byte, error) {
	var header [headerSize]byte
	if k == nil || k.secret == nil {
		return header, errKey
	}

	if EncryptedSize(size) < 0 {
		return header, ErrSize
	}

	raw, err := parseOwner(owner)
	if err != nil {
		return header, err
	}
	if err := ctx.Err(); err != nil {
		return header, err
	}

	copy(header[:8], magic)
	copy(header[8:16], k.secret.id[:])
	copy(header[16:32], raw[:])
	binary.BigEndian.PutUint64(header[32:40], uint64(size))
	return header, nil
}

func (k *Key) setContentSalt(header *[headerSize]byte, hash [32]byte) error {
	key, err := hkdf.Key(sha256.New, k.secret.master[:], nil, saltInfo, 32)
	if err != nil {
		return err
	}
	defer clear(key)

	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(header[16:40])
	_, _ = mac.Write(hash[:])
	copy(header[40:], mac.Sum(nil))
	return nil
}

func verifyContent(ctx context.Context, src io.Reader, size int64, want [32]byte) ([][32]byte, error) {
	digest := sha256.New()
	buf := make([]byte, chunkSize)
	defer clear(buf)

	var chunkHashes [][32]byte
	count := chunkCount(size)
	for index := int64(0); index < count; index++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p := buf[:chunkLength(size, index)]
		if err := readPlaintext(src, p); err != nil {
			return nil, err
		}
		_, _ = digest.Write(p)
		chunkHashes = append(chunkHashes, sha256.Sum256(p))
	}
	if err := checkEnd(src); err != nil {
		return nil, err
	}
	if [32]byte(digest.Sum(nil)) != want {
		return nil, ErrDamaged
	}
	return chunkHashes, nil
}

func (k *Key) encrypt(ctx context.Context, dst io.Writer, src io.Reader, header *[headerSize]byte, size int64, chunkHashes [][32]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	aead, err := k.fileAEAD(header)
	if err != nil {
		return err
	}

	if err := writeFull(dst, header[:]); err != nil {
		return err
	}

	buf := make([]byte, chunkSize+tagSize)
	defer clear(buf)

	count := chunkCount(size)
	for index := int64(0); index < count; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		p := buf[:chunkLength(size, index)]
		if err := readPlaintext(src, p); err != nil {
			return err
		}
		// A staged file can change between reads. Seal only bytes verified
		// against the content hash to rule out nonce reuse for different bytes.
		if chunkHashes != nil && sha256.Sum256(p) != chunkHashes[index] {
			return ErrDamaged
		}

		last := index == count-1
		if last {
			if err := checkEnd(src); err != nil {
				return err
			}
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		nonce := chunkNonce(index, last)
		sealed := aead.Seal(buf[:0], nonce[:], p, nil)

		if err := writeFull(dst, sealed); err != nil {
			return err
		}
	}

	return nil
}

// File is an encrypted file supporting positional reads and metadata.
type File interface {
	io.ReaderAt
	io.Closer
	Stat() (fs.FileInfo, error)
}

// Reader provides authenticated random access to encrypted plaintext.
type Reader struct {
	file    File
	aead    cipher.AEAD
	size    int64
	count   int64
	modTime time.Time

	mu         sync.Mutex
	pos        int64
	closed     bool
	cacheIndex int64
	cache      []byte
}

var (
	_ io.ReadSeekCloser = (*Reader)(nil)
	_ io.ReaderAt       = (*Reader)(nil)
)

func readAtFull(src io.ReaderAt, p []byte, off int64) error {
	n, err := src.ReadAt(p, off)
	if err != nil && !(err == io.EOF && n == len(p)) {
		return err
	}
	if n != len(p) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// Owner reads the unauthenticated owner field. Authenticate it with Open.
func Owner(r io.ReaderAt) (string, error) {
	var header [headerSize]byte
	if err := readAtFull(r, header[:], 0); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return "", ErrNotEncrypted
		}
		return "", err
	}
	if string(header[:8]) != magic {
		return "", ErrNotEncrypted
	}
	owner := hex.EncodeToString(header[16:32])
	return owner[:8] + "-" + owner[8:12] + "-" + owner[12:16] + "-" + owner[16:20] + "-" + owner[20:], nil
}

// Open validates the header, file length, and first chunk.
// On failure, ownership of file remains with the caller.
func (k *Key) Open(file File, owner string) (*Reader, error) {
	if k == nil || k.secret == nil {
		return nil, errKey
	}

	raw, err := parseOwner(owner)
	if err != nil {
		return nil, err
	}

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() < headerSize {
		return nil, ErrNotEncrypted
	}

	var header [headerSize]byte
	if err := readAtFull(file, header[:], 0); err != nil {
		return nil, err
	}

	if string(header[:8]) != magic {
		return nil, ErrNotEncrypted
	}
	if !bytes.Equal(header[8:16], k.secret.id[:]) {
		return nil, ErrWrongKey
	}
	if !bytes.Equal(header[16:32], raw[:]) {
		return nil, ErrWrongOwner
	}

	rawSize := binary.BigEndian.Uint64(header[32:40])
	if rawSize > uint64(maxInt64) {
		return nil, ErrDamaged
	}

	size := int64(rawSize)
	expected := EncryptedSize(size)
	if expected < 0 || expected != info.Size() {
		return nil, ErrDamaged
	}

	aead, err := k.fileAEAD(&header)
	if err != nil {
		return nil, err
	}

	r := &Reader{
		file:       file,
		aead:       aead,
		size:       size,
		count:      chunkCount(size),
		modTime:    info.ModTime(),
		cacheIndex: -1,
	}

	if _, err := r.loadChunk(0); err != nil {
		return nil, err
	}

	return r, nil
}

func (r *Reader) loadChunk(index int64) ([]byte, error) {
	if index == r.cacheIndex {
		return r.cache, nil
	}

	clear(r.cache)
	r.cache = nil
	r.cacheIndex = -1

	buf := make([]byte, chunkLength(r.size, index)+tagSize)
	offset := int64(headerSize) + index*(chunkSize+tagSize)

	if err := readAtFull(r.file, buf, offset); err != nil {
		return nil, err
	}

	nonce := chunkNonce(index, index == r.count-1)
	plain, err := r.aead.Open(buf[:0], nonce[:], buf, nil)
	if err != nil {
		clear(buf)
		return nil, ErrDamaged
	}

	r.cache = plain
	r.cacheIndex = index

	return plain, nil
}

func (r *Reader) readAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errOffset
	}
	if r.closed {
		return 0, fs.ErrClosed
	}
	if len(p) == 0 {
		return 0, nil
	}

	n := 0
	for n < len(p) && off < r.size {
		chunk, err := r.loadChunk(off / chunkSize)
		if err != nil {
			return n, err
		}

		copied := copy(p[n:], chunk[off%chunkSize:])
		n += copied
		off += int64(copied)
	}

	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// ReadAt reads authenticated plaintext without changing the seek position.
func (r *Reader) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.readAt(p, off)
}

// Read reads authenticated plaintext at the current position.
func (r *Reader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.pos < r.size && int64(len(p)) > r.size-r.pos {
		p = p[:r.size-r.pos]
	}

	n, err := r.readAt(p, r.pos)
	r.pos += int64(n)

	return n, err
}

// Seek changes the plaintext read position.
func (r *Reader) Seek(offset int64, whence int) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return 0, fs.ErrClosed
	}

	var base int64
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		base = r.pos
	case io.SeekEnd:
		base = r.size
	default:
		return 0, errWhence
	}

	if offset < -base || (offset > 0 && base > maxInt64-offset) {
		return 0, errOffset
	}

	r.pos = base + offset
	return r.pos, nil
}

// Close clears cached plaintext and closes the underlying file.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return fs.ErrClosed
	}

	r.closed = true
	clear(r.cache)
	r.cache = nil
	r.cacheIndex = -1
	r.aead = nil

	return r.file.Close()
}

// Size returns the plaintext size.
func (r *Reader) Size() int64 {
	return r.size
}

// ModTime returns the underlying file's modification time.
func (r *Reader) ModTime() time.Time {
	return r.modTime
}
