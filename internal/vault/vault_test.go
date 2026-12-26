package vault

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
)

const (
	testOwner  = "00112233-4455-6677-8899-aabbccddeeff"
	otherOwner = "ffeeddcc-bbaa-9988-7766-554433221100"
)

func testMaster() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	return key
}

func testKey(t *testing.T) *Key {
	t.Helper()

	k, err := NewKey(testMaster())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func testData(size int) []byte {
	p := make([]byte, size)
	_, _ = rand.New(rand.NewSource(12345)).Read(p)
	return p
}

func encryptBytes(t *testing.T, k *Key, p []byte) []byte {
	t.Helper()

	var dst bytes.Buffer
	err := k.Encrypt(
		context.Background(),
		&dst,
		bytes.NewReader(p),
		testOwner,
		int64(len(p)),
	)
	if err != nil {
		t.Fatal(err)
	}
	return dst.Bytes()
}

func openBytes(t *testing.T, k *Key, owner string, data []byte) (*Reader, error) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "encrypted")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	r, err := k.Open(f, owner)
	if err != nil {
		if _, statErr := f.Stat(); statErr != nil {
			t.Fatalf("Open closed file on error: %v", statErr)
		}
		_ = f.Close()
	}
	return r, err
}

func verifyBytes(t *testing.T, k *Key, owner string, data []byte) error {
	t.Helper()

	r, err := openBytes(t, k, owner, data)
	if err != nil {
		return err
	}
	defer r.Close()

	_, err = io.Copy(io.Discard, r)
	return err
}

func TestRoundTrip(t *testing.T) {
	k := testKey(t)

	for _, tc := range []struct {
		size      int
		encrypted int64
	}{
		{0, 88},
		{1, 89},
		{65535, 65623},
		{65536, 65624},
		{65537, 65641},
		{200000, 200136},
	} {
		t.Run(fmt.Sprint(tc.size), func(t *testing.T) {
			plain := testData(tc.size)
			encrypted := encryptBytes(t, k, plain)

			if got := EncryptedSize(int64(tc.size)); got != tc.encrypted {
				t.Fatalf("EncryptedSize = %d, want %d", got, tc.encrypted)
			}
			if int64(len(encrypted)) != tc.encrypted {
				t.Fatalf("encoded length = %d", len(encrypted))
			}

			r, err := openBytes(t, k, testOwner, encrypted)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			if r.Size() != int64(tc.size) {
				t.Fatalf("Size = %d, want %d", r.Size(), tc.size)
			}
			if r.ModTime().IsZero() {
				t.Fatal("zero modification time")
			}

			if err := iotest.TestReader(r, plain); err != nil {
				t.Fatal(err)
			}

			if _, err := r.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}

			ref := bytes.NewReader(plain)
			rng := rand.New(rand.NewSource(77))

			for i := 0; i < 100; i++ {
				off := int64(rng.Intn(tc.size + 20))
				length := 1 + rng.Intn(8192)

				a := make([]byte, length)
				b := make([]byte, length)

				n, err := r.ReadAt(a, off)
				wantN, wantErr := ref.ReadAt(b, off)
				compareRead(t, a, b, n, wantN, err, wantErr)

				whence := rng.Intn(3)
				shift := int64(
					rng.Intn(2*(tc.size+10)+1) - (tc.size + 10),
				)

				pos, err := r.Seek(shift, whence)
				wantPos, wantErr := ref.Seek(shift, whence)

				if (err != nil) != (wantErr != nil) || pos != wantPos {
					t.Fatalf(
						"Seek(%d, %d) = (%d, %v), want (%d, %v)",
						shift, whence, pos, err, wantPos, wantErr,
					)
				}

				n, err = r.Read(a)
				wantN, wantErr = ref.Read(b)
				compareRead(t, a, b, n, wantN, err, wantErr)
			}

			if n, err := r.ReadAt(make([]byte, 1), -1); n != 0 || err == nil {
				t.Fatalf("negative ReadAt = (%d, %v)", n, err)
			}
			if n, err := r.ReadAt(nil, 0); n != 0 || err != nil {
				t.Fatalf("empty ReadAt = (%d, %v)", n, err)
			}

			if _, err := r.Seek(maxInt64, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Seek(1, io.SeekCurrent); err == nil {
				t.Fatal("overflowing seek succeeded")
			}
			if _, err := r.Seek(-1, io.SeekStart); err == nil {
				t.Fatal("negative seek succeeded")
			}
			if _, err := r.Seek(0, 99); err == nil {
				t.Fatal("invalid whence succeeded")
			}
		})
	}
}

func independentHKDF(secret, salt, info []byte) []byte {
	if salt == nil {
		salt = make([]byte, sha256.Size)
	}

	extract := hmac.New(sha256.New, salt)
	_, _ = extract.Write(secret)

	expand := hmac.New(sha256.New, extract.Sum(nil))
	_, _ = expand.Write(info)
	_, _ = expand.Write([]byte{1})

	return expand.Sum(nil)
}

func independentDecrypt(master, owner, data []byte) ([]byte, error) {
	if len(data) < 72 || string(data[:8]) != "FPCENC01" {
		return nil, errors.New("invalid header")
	}

	id := independentHKDF(master, nil, []byte("family-photo-cloud key id v1"))
	if !bytes.Equal(data[8:16], id[:8]) {
		return nil, errors.New("incorrect key ID")
	}
	if !bytes.Equal(data[16:32], owner) {
		return nil, errors.New("incorrect owner")
	}

	rawSize := binary.BigEndian.Uint64(data[32:40])
	if rawSize > uint64(len(data)-72) {
		return nil, errors.New("invalid plaintext size")
	}

	size := int(rawSize)
	count := size / 65536
	if size%65536 != 0 || count == 0 {
		count++
	}
	if len(data)-72-size != count*16 {
		return nil, errors.New("invalid ciphertext size")
	}

	ownerKey := independentHKDF(
		master, nil, append([]byte("family-photo-cloud owner v1"), owner...),
	)
	fileKey := independentHKDF(
		ownerKey, data[40:72], append([]byte("family-photo-cloud file v1"), data[:40]...),
	)

	block, err := aes.NewCipher(fileKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	plain := make([]byte, 0, size)
	data = data[72:]

	for index := 0; index < count; index++ {
		length := min(65536, size-len(plain))

		var nonce [12]byte
		binary.BigEndian.PutUint64(nonce[3:11], uint64(index))
		if index == count-1 {
			nonce[11] = 1
		}

		plain, err = gcm.Open(plain, nonce[:], data[:length+16], nil)
		if err != nil {
			return nil, err
		}
		data = data[length+16:]
	}

	return plain, nil
}

func TestIndependentDecrypt(t *testing.T) {
	k := testKey(t)
	master := testMaster()
	owner, err := hex.DecodeString("00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}

	for _, size := range []int{0, 11, 65536, 200000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			plain := testData(size)
			encrypted := encryptBytes(t, k, plain)

			got, err := independentDecrypt(master, owner, encrypted)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, plain) {
				t.Fatal("independent decryption differs from plaintext")
			}
		})
	}
}

func compareRead(
	t *testing.T,
	a, b []byte,
	n, wantN int,
	err, wantErr error,
) {
	t.Helper()

	if n != wantN || err != wantErr || !bytes.Equal(a[:n], b[:wantN]) {
		t.Fatalf(
			"read = (%d, %v), want (%d, %v); bytes equal: %v",
			n, err, wantN, wantErr, bytes.Equal(a[:n], b[:wantN]),
		)
	}
}

func TestConcurrentReadAt(t *testing.T) {
	k := testKey(t)
	plain := testData(200000)

	r, err := openBytes(t, k, testOwner, encryptBytes(t, k, plain))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()

			rng := rand.New(rand.NewSource(int64(worker)))
			buf := make([]byte, 4096)

			for i := 0; i < 50; i++ {
				off := rng.Intn(len(plain) - len(buf) + 1)
				n, err := r.ReadAt(buf, int64(off))

				if err != nil || n != len(buf) ||
					!bytes.Equal(buf, plain[off:off+len(buf)]) {
					t.Errorf("concurrent ReadAt(%d) = (%d, %v)", off, n, err)
					return
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestHeaderTampering(t *testing.T) {
	k := testKey(t)
	encrypted := encryptBytes(t, k, testData(200000))

	for i := 0; i < headerSize; i++ {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			data := bytes.Clone(encrypted)
			data[i] ^= 1

			want := ErrDamaged
			switch {
			case i < 8:
				want = ErrNotEncrypted
			case i < 16:
				want = ErrWrongKey
			case i < 32:
				want = ErrWrongOwner
			}

			r, err := openBytes(t, k, testOwner, data)
			if r != nil {
				_ = r.Close()
				t.Fatal("tampered header authenticated")
			}
			if !errors.Is(err, want) {
				t.Fatalf("error = %v, want %v", err, want)
			}
		})
	}
}

func TestChunkTampering(t *testing.T) {
	k := testKey(t)

	for _, size := range []int{0, 1, 65536, 200000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			encrypted := encryptBytes(t, k, testData(size))
			count := max(1, (size+65535)/65536)

			for index := 0; index < count; index++ {
				start := headerSize + index*(chunkSize+tagSize)
				end := min(start+chunkSize+tagSize, len(encrypted))

				for _, offset := range []int{start, end - 1} {
					data := bytes.Clone(encrypted)
					data[offset] ^= 1

					r, err := openBytes(t, k, testOwner, data)
					if index == 0 {
						if r != nil {
							_ = r.Close()
							t.Fatal("damaged first chunk authenticated")
						}
						if !errors.Is(err, ErrDamaged) {
							t.Fatalf("first chunk error = %v", err)
						}
						continue
					}

					if err != nil {
						t.Fatal(err)
					}

					buf := bytes.Repeat([]byte{0xa5}, 32)
					before := bytes.Clone(buf)

					n, err := r.ReadAt(buf, int64(index*chunkSize))
					_ = r.Close()

					if n != 0 || !errors.Is(err, ErrDamaged) {
						t.Fatalf("damaged chunk %d: (%d, %v)", index, n, err)
					}
					if !bytes.Equal(buf, before) {
						t.Fatal("unauthenticated plaintext returned")
					}
				}
			}
		})
	}
}

func TestDamagedChunkPrefix(t *testing.T) {
	k := testKey(t)
	plain := testData(200000)
	encrypted := encryptBytes(t, k, plain)
	encrypted[headerSize+chunkSize+tagSize] ^= 1

	for _, method := range []string{"Read", "ReadAt"} {
		t.Run(method, func(t *testing.T) {
			r, err := openBytes(t, k, testOwner, encrypted)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			const prefix = 11
			const offset = chunkSize - prefix

			buf := bytes.Repeat([]byte{0xa5}, 32)
			before := bytes.Clone(buf)

			var n int
			if method == "Read" {
				if _, err := r.Seek(offset, io.SeekStart); err != nil {
					t.Fatal(err)
				}
				n, err = r.Read(buf)
			} else {
				n, err = r.ReadAt(buf, offset)
			}

			if n != prefix || err != ErrDamaged {
				t.Fatalf("%s = (%d, %v), want (%d, %v)", method, n, err, prefix, ErrDamaged)
			}
			if !bytes.Equal(buf[:n], plain[offset:chunkSize]) {
				t.Fatal("incorrect authenticated prefix")
			}
			if !bytes.Equal(buf[n:], before[n:]) {
				t.Fatal("unauthenticated plaintext returned")
			}

			wantPos := int64(0)
			if method == "Read" {
				wantPos = chunkSize
			}
			if pos, err := r.Seek(0, io.SeekCurrent); err != nil || pos != wantPos {
				t.Fatalf("position = (%d, %v), want %d", pos, err, wantPos)
			}
		})
	}
}

func TestDamagedLayout(t *testing.T) {
	k := testKey(t)
	encrypted := encryptBytes(t, k, testData(200000))

	swapped := bytes.Clone(encrypted)
	width := chunkSize + tagSize
	a := headerSize + width
	b := a + width
	tmp := bytes.Clone(swapped[a:b])

	copy(swapped[a:b], swapped[b:b+width])
	copy(swapped[b:b+width], tmp)

	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"empty", nil, ErrNotEncrypted},
		{"short header", encrypted[:headerSize-1], ErrNotEncrypted},
		{"header only", encrypted[:headerSize], ErrDamaged},
		{"truncated", encrypted[:len(encrypted)-1], ErrDamaged},
		{"extended", append(bytes.Clone(encrypted), 0), ErrDamaged},
		{"swapped", swapped, ErrDamaged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyBytes(t, k, testOwner, tc.data)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

type errorFile struct {
	*os.File
	statErr error
	readErr error
	offset  int64
}

func (f *errorFile) Stat() (fs.FileInfo, error) {
	if f.statErr != nil {
		return nil, f.statErr
	}
	return f.File.Stat()
}

func (f *errorFile) ReadAt(p []byte, off int64) (int, error) {
	if f.readErr != nil && off == f.offset {
		return 0, f.readErr
	}
	return f.File.ReadAt(p, off)
}

func TestFileErrors(t *testing.T) {
	k := testKey(t)
	sentinel := errors.New("file I/O failure")
	path := filepath.Join(t.TempDir(), "encrypted")
	if err := os.WriteFile(path, encryptBytes(t, k, testData(200000)), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		statErr error
		readErr error
		offset  int64
		later   bool
	}{
		{"stat", sentinel, nil, 0, false},
		{"header", nil, sentinel, 0, false},
		{"first chunk", nil, sentinel, headerSize, false},
		{"later chunk", nil, sentinel, headerSize + chunkSize + tagSize, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()

			file := &errorFile{
				File:    f,
				statErr: tc.statErr,
				readErr: tc.readErr,
				offset:  tc.offset,
			}

			r, err := k.Open(file, testOwner)
			if !tc.later {
				if r != nil {
					t.Fatal("Open unexpectedly returned a reader")
				}
				if err != sentinel {
					t.Fatalf("Open error = %v, want original sentinel", err)
				}
				if _, err := f.Stat(); err != nil {
					t.Fatalf("Open closed file on error: %v", err)
				}
				return
			}

			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()

			buf := make([]byte, 1)
			if n, err := r.ReadAt(buf, chunkSize); n != 0 || err != sentinel {
				t.Fatalf("ReadAt = (%d, %v), want original sentinel", n, err)
			}
			if _, err := r.Seek(chunkSize, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			if n, err := r.Read(buf); n != 0 || err != sentinel {
				t.Fatalf("Read = (%d, %v), want original sentinel", n, err)
			}
		})
	}
}

func TestWrongKeyAndOwner(t *testing.T) {
	k := testKey(t)
	encrypted := encryptBytes(t, k, testData(256))

	master := testMaster()
	master[0] ^= 1

	otherKey, err := NewKey(master)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		key   *Key
		owner string
		want  error
	}{
		{"wrong key", otherKey, testOwner, ErrWrongKey},
		{"wrong owner", k, otherOwner, ErrWrongOwner},
		{"uppercase", k, strings.ToUpper(testOwner), ErrWrongOwner},
		{"missing hyphens", k, strings.ReplaceAll(testOwner, "-", ""), ErrWrongOwner},
		{"invalid hex", k, "00112233-4455-6677-8899-aabbccddeefg", ErrWrongOwner},
		{"empty owner", k, "", ErrWrongOwner},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := openBytes(t, tc.key, tc.owner, encrypted)
			if r != nil {
				_ = r.Close()
				t.Fatal("unexpected successful Open")
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}

	var dst bytes.Buffer
	for _, owner := range []string{"", strings.ToUpper(testOwner)} {
		if _, err := k.Name(owner, [32]byte{}); !errors.Is(err, ErrWrongOwner) {
			t.Fatalf("Name accepted invalid owner: %v", err)
		}
		err := k.Encrypt(
			context.Background(), &dst, strings.NewReader(""), owner, 0,
		)
		if !errors.Is(err, ErrWrongOwner) {
			t.Fatalf("Encrypt accepted invalid owner: %v", err)
		}
	}
}

func TestInvalidKey(t *testing.T) {
	encrypted := encryptBytes(t, testKey(t), nil)

	for _, tc := range []struct {
		name string
		key  *Key
	}{
		{"zero", &Key{}},
		{"nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := tc.key

			if id := k.ID(); id != "" {
				t.Fatal("invalid key returned a nonempty ID")
			}
			if name, err := k.Name(testOwner, [32]byte{}); name != "" || err != errKey {
				t.Fatalf("Name = (%q, %v), want errKey", name, err)
			}

			var dst bytes.Buffer
			err := k.Encrypt(context.Background(), &dst, bytes.NewReader(nil), testOwner, 0)
			if err != errKey || dst.Len() != 0 {
				t.Fatalf("Encrypt error = %v, bytes = %d", err, dst.Len())
			}
			err = k.EncryptContent(t.Context(), &dst, bytes.NewReader(nil), testOwner, 0, sha256.Sum256(nil))
			if err != errKey || dst.Len() != 0 {
				t.Fatalf("EncryptContent error = %v, bytes = %d", err, dst.Len())
			}

			r, err := openBytes(t, k, testOwner, encrypted)
			if r != nil {
				_ = r.Close()
				t.Fatal("invalid key returned a reader")
			}
			if err != errKey {
				t.Fatalf("Open error = %v, want errKey", err)
			}
		})
	}
}

func TestSourceSize(t *testing.T) {
	k := testKey(t)

	for _, tc := range []struct {
		name string
		size int64
		data []byte
	}{
		{"negative", -1, nil},
		{"overflow", maxInt64, nil},
		{"empty short", 1, nil},
		{"empty long", 0, []byte{1}},
		{"short", 4, []byte{1, 2, 3}},
		{"long", 2, []byte{1, 2, 3}},
		{"chunk short", 65536, testData(65535)},
		{"chunk long", 65536, testData(65537)},
		{"second chunk short", 65537, testData(65536)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := k.Encrypt(
				context.Background(),
				io.Discard,
				bytes.NewReader(tc.data),
				testOwner,
				tc.size,
			)
			if !errors.Is(err, ErrSize) {
				t.Fatalf("error = %v, want ErrSize", err)
			}
		})
	}

	for _, size := range []int64{-1, maxInt64, maxInt64 - headerSize} {
		if got := EncryptedSize(size); got != -1 {
			t.Fatalf("EncryptedSize(%d) = %d, want -1", size, got)
		}
	}

	lo, hi := int64(0), maxInt64
	for lo < hi {
		mid := lo + (hi-lo)/2 + 1
		if EncryptedSize(mid) >= 0 {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	if EncryptedSize(lo) < lo || EncryptedSize(lo+1) != -1 {
		t.Fatal("invalid EncryptedSize overflow boundary")
	}
}

func TestCancellation(t *testing.T) {
	k := testKey(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var dst bytes.Buffer
	err := k.Encrypt(ctx, &dst, bytes.NewReader(nil), testOwner, 0)
	if !errors.Is(err, context.Canceled) || dst.Len() != 0 {
		t.Fatalf("canceled encryption: %v, bytes = %d", err, dst.Len())
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) {
	return f(p)
}

func TestCancellationDuringRead(t *testing.T) {
	k := testKey(t)

	for _, size := range []int{65537, 200000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			plain := testData(size)
			src := bytes.NewReader(plain)
			var dst bytes.Buffer

			reader := readerFunc(func(p []byte) (int, error) {
				if size-src.Len() == chunkSize {
					if dst.Len() != headerSize+chunkSize+tagSize {
						t.Fatal("first chunk not written before cancellation")
					}
					cancel()
				}
				return src.Read(p)
			})

			err := k.Encrypt(ctx, &dst, reader, testOwner, int64(size))
			if err != context.Canceled {
				t.Fatalf("Encrypt error = %v, want context.Canceled", err)
			}
			if want := headerSize + chunkSize + tagSize; dst.Len() != want {
				t.Fatalf("encoded length = %d, want %d", dst.Len(), want)
			}
		})
	}
}

func TestRandomSalt(t *testing.T) {
	k := testKey(t)

	for _, size := range []int{0, 1, 65536, 200000} {
		plain := testData(size)
		a := encryptBytes(t, k, plain)
		b := encryptBytes(t, k, plain)

		if bytes.Equal(a[40:72], b[40:72]) {
			t.Fatalf("size %d: repeated salt", size)
		}
		if bytes.Equal(a[72:], b[72:]) {
			t.Fatalf("size %d: repeated ciphertext", size)
		}
	}
}

func TestEncryptContent(t *testing.T) {
	k := testKey(t)
	plain := testData(chunkSize + 1)
	size := int64(len(plain))
	hash := sha256.Sum256(plain)
	encrypt := func() []byte {
		var dst bytes.Buffer
		if err := k.EncryptContent(t.Context(), &dst, bytes.NewReader(plain), testOwner, size, hash); err != nil {
			t.Fatal(err)
		}
		return dst.Bytes()
	}
	a, b := encrypt(), encrypt()
	if !bytes.Equal(a, b) {
		t.Fatal("encrypting the same bytes produced different ciphertext")
	}

	owner, err := hex.DecodeString("00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}
	saltKey := independentHKDF(testMaster(), nil, []byte("family-photo-cloud salt v1"))
	mac := hmac.New(sha256.New, saltKey)
	_, _ = mac.Write(owner)
	_, _ = mac.Write(binary.BigEndian.AppendUint64(nil, uint64(size)))
	_, _ = mac.Write(hash[:])
	if !bytes.Equal(a[40:72], mac.Sum(nil)) {
		t.Fatal("stored salt does not match the specified derivation")
	}
	decoded, err := independentDecrypt(testMaster(), owner, a)
	if err != nil || !bytes.Equal(decoded, plain) {
		t.Fatalf("independent decrypt failed: %v", err)
	}

	otherHash := sha256.Sum256(testData(chunkSize))
	for _, tc := range []struct {
		name, owner string
		size        int64
		hash        [32]byte
	}{
		{"owner", otherOwner, size, hash},
		{"size", testOwner, size + 1, hash},
		{"hash", testOwner, size, otherHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header, err := k.encryptionHeader(t.Context(), tc.owner, tc.size)
			if err != nil {
				t.Fatal(err)
			}
			if err := k.setContentSalt(&header, tc.hash); err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(a[40:72], header[40:72]) {
				t.Fatalf("changing %s did not change the salt", tc.name)
			}
		})
	}

	var dst bytes.Buffer
	err = k.EncryptContent(t.Context(), &dst, bytes.NewReader(plain), testOwner, size, otherHash)
	if !errors.Is(err, ErrDamaged) || dst.Len() != 0 {
		t.Fatalf("wrong hash returned %v and wrote %d bytes", err, dst.Len())
	}
	dstWithMutation := &mutatingWriter{mutate: func() { plain[chunkSize] ^= 1 }}
	err = k.EncryptContent(t.Context(), dstWithMutation, bytes.NewReader(plain), testOwner, size, hash)
	if !errors.Is(err, ErrDamaged) || !bytes.Equal(dstWithMutation.Bytes(), a[:headerSize+chunkSize+tagSize]) {
		t.Fatalf("changed source returned %v and wrote %d bytes", err, dstWithMutation.Len())
	}
}

type mutatingWriter struct {
	bytes.Buffer
	mutate func()
}

func (w *mutatingWriter) Write(p []byte) (int, error) {
	if w.Len() == 0 {
		w.mutate()
	}
	return w.Buffer.Write(p)
}

func TestHTTPRange(t *testing.T) {
	k := testKey(t)
	plain := testData(200000)

	r, err := openBytes(t, k, testOwner, encryptBytes(t, k, plain))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	for _, tc := range []struct {
		rangeHeader string
		start, end  int
	}{
		{"bytes=0-31", 0, 32},
		{"bytes=65520-65580", 65520, 65581},
		{"bytes=131070-131080", 131070, 131081},
		{"bytes=-128", 199872, 200000},
		{"bytes=199900-", 199900, 200000},
	} {
		t.Run(tc.rangeHeader, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/photo.jpg", nil)
			req.Header.Set("Range", tc.rangeHeader)

			rec := httptest.NewRecorder()
			http.ServeContent(rec, req, "photo.jpg", r.ModTime(), r)

			wantRange := fmt.Sprintf(
				"bytes %d-%d/%d", tc.start, tc.end-1, len(plain),
			)

			if rec.Code != http.StatusPartialContent ||
				rec.Header().Get("Content-Range") != wantRange ||
				!bytes.Equal(rec.Body.Bytes(), plain[tc.start:tc.end]) {
				t.Fatalf(
					"status = %d, Content-Range = %q, body length = %d",
					rec.Code,
					rec.Header().Get("Content-Range"),
					rec.Body.Len(),
				)
			}
		})
	}
}

func TestKeyFormatting(t *testing.T) {
	k := testKey(t)

	for _, value := range []any{k, *k} {
		for _, format := range []string{
			"%v", "%+v", "%#v", "%s", "%q", "%x", "%X",
		} {
			got := fmt.Sprintf(format, value)
			if got != "Key(<redacted>)" {
				t.Fatalf("%s did not redact key", format)
			}
		}
	}

	if k.String() != "Key(<redacted>)" ||
		k.GoString() != "Key(<redacted>)" {
		t.Fatal("key representation is not redacted")
	}
}

func TestNestedKeyFormatting(t *testing.T) {
	master := bytes.Repeat([]byte{0xe7}, 32)
	k, err := NewKey(master)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		value any
	}{
		{"exported", struct{ Key Key }{*k}},
		{"unexported", struct{ key Key }{*k}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, format := range []string{"%v", "%+v", "%#v"} {
				got := fmt.Sprintf(format, tc.value)

				for _, secret := range []string{
					"231 231",
					"0xe7, 0xe7",
					hex.EncodeToString(master),
					base64.StdEncoding.EncodeToString(master),
					string(master),
				} {
					if strings.Contains(got, secret) {
						t.Fatalf("%s exposed nested key bytes", format)
					}
				}
			}
		})
	}
}

func TestLoadKey(t *testing.T) {
	master := testMaster()
	encoded := base64.StdEncoding.EncodeToString(master)
	path := filepath.Join(t.TempDir(), "master.key")
	want := testKey(t)

	for _, tc := range []struct {
		name  string
		data  string
		valid bool
	}{
		{"standard", encoded, true},
		{"whitespace", "\t \n" + encoded + "\r\n ", true},
		{"invalid", "private-invalid-key-content", false},
		{"short", base64.StdEncoding.EncodeToString(master[:31]), false},
		{"long", base64.StdEncoding.EncodeToString(append(master, 1)), false},
		{"empty", "", false},
		{"unpadded", strings.TrimRight(encoded, "="), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}

			k, err := LoadKey(path)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				if k.ID() != want.ID() {
					t.Fatal("loaded key ID differs")
				}
				return
			}

			if k != nil || err == nil {
				t.Fatal("invalid key accepted")
			}
			if tc.data != "" && strings.Contains(err.Error(), tc.data) {
				t.Fatal("error exposed key contents")
			}
		})
	}

	for _, length := range []int{0, 31, 33} {
		if k, err := NewKey(make([]byte, length)); k != nil || err == nil {
			t.Fatalf("accepted master length %d", length)
		}
	}
}

func TestKeyCopiesMaster(t *testing.T) {
	master := testMaster()
	k, err := NewKey(master)
	if err != nil {
		t.Fatal(err)
	}

	hash := sha256.Sum256([]byte("photo"))
	before, err := k.Name(testOwner, hash)
	if err != nil {
		t.Fatal(err)
	}

	id := k.ID()
	clear(master)

	after, err := k.Name(testOwner, hash)
	if err != nil {
		t.Fatal(err)
	}
	if before != after || id != k.ID() {
		t.Fatal("key aliases caller's master buffer")
	}
}

func TestKnownAnswer(t *testing.T) {
	master := testMaster()
	k := testKey(t)

	owner := []byte{
		0x00, 0x11, 0x22, 0x33,
		0x44, 0x55, 0x66, 0x77,
		0x88, 0x99, 0xaa, 0xbb,
		0xcc, 0xdd, 0xee, 0xff,
	}
	hash := sha256.Sum256([]byte("family-photo-cloud known answer"))

	extract := hmac.New(sha256.New, make([]byte, sha256.Size))
	_, _ = extract.Write(master)
	prk := extract.Sum(nil)

	expand := func(info []byte) []byte {
		mac := hmac.New(sha256.New, prk)
		_, _ = mac.Write(info)
		_, _ = mac.Write([]byte{1})
		return mac.Sum(nil)
	}

	id := expand([]byte("family-photo-cloud key id v1"))
	wantID := hex.EncodeToString(id[:8])

	info := append([]byte("family-photo-cloud name v1"), owner...)
	nameKey := expand(info)

	mac := hmac.New(sha256.New, nameKey)
	_, _ = mac.Write(hash[:])
	wantName := hex.EncodeToString(mac.Sum(nil))

	gotName, err := k.Name(testOwner, hash)
	if err != nil {
		t.Fatal(err)
	}
	if gotName != wantName {
		t.Fatalf("Name = %q, want %q", gotName, wantName)
	}
	if k.ID() != wantID {
		t.Fatalf("ID = %q, want %q", k.ID(), wantID)
	}

	otherName, err := k.Name(otherOwner, hash)
	if err != nil {
		t.Fatal(err)
	}
	if otherName == gotName {
		t.Fatal("names are not owner-specific")
	}
}
