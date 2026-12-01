package storage

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Backups contain credential hashes, so the database copy is encrypted
// (SECURITY-CONTRACT). Format: magic, then chunks of
// [4-byte big-endian ciphertext length][AES-256-GCM ciphertext]. The nonce is
// the chunk counter under a per-backup HKDF-derived key; the additional data
// binds the backup id, the counter and a final-chunk flag, so truncation,
// reordering, duplication or splicing between backups fails authentication.
// Plaintext only ever exists in memory: encryption reads a byte slice and
// decryption returns one, bounded by the caller's limit.
const (
	encMagic     = "MV2BENC1"
	encChunk     = 64 << 10
	encPurpose   = "monitor-v2 backup encryption"
	maxCipherLen = encChunk + 16
)

func aead(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func chunkAAD(id string, counter uint64, final bool) []byte {
	aad := make([]byte, 0, len(id)+9)
	aad = append(aad, id...)
	aad = binary.BigEndian.AppendUint64(aad, counter)
	if final {
		return append(aad, 1)
	}
	return append(aad, 0)
}

func chunkNonce(counter uint64, size int) []byte {
	nonce := make([]byte, size)
	binary.BigEndian.PutUint64(nonce[size-8:], counter)
	return nonce
}

// encryptBytes writes the encrypted form of plain to w.
func encryptBytes(w io.Writer, plain []byte, id string, key []byte) error {
	gcm, err := aead(key)
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(encMagic)); err != nil {
		return err
	}
	for counter := uint64(0); ; counter++ {
		start := min(int(counter)*encChunk, len(plain))
		end := min(start+encChunk, len(plain))
		final := end == len(plain)
		sealed := gcm.Seal(nil, chunkNonce(counter, gcm.NonceSize()), plain[start:end], chunkAAD(id, counter, final))
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(sealed)))
		if _, err := w.Write(length[:]); err != nil {
			return err
		}
		if _, err := w.Write(sealed); err != nil {
			return err
		}
		if final {
			return nil
		}
	}
}

// decryptBytes authenticates and decrypts r. It never returns partial
// plaintext and refuses output larger than maxPlain.
func decryptBytes(r io.Reader, id string, key []byte, maxPlain int64) ([]byte, error) {
	gcm, err := aead(key)
	if err != nil {
		return nil, err
	}
	magic := make([]byte, len(encMagic))
	if _, err := io.ReadFull(r, magic); err != nil || string(magic) != encMagic {
		return nil, errors.New("backup is not an encrypted Monitor V2 backup")
	}
	var out bytes.Buffer
	sealed := make([]byte, maxCipherLen)
	var length [4]byte
	_, nextErr := io.ReadFull(r, length[:])
	for counter := uint64(0); ; counter++ {
		if nextErr != nil {
			clear(out.Bytes())
			return nil, errors.New("encrypted backup is truncated")
		}
		size := binary.BigEndian.Uint32(length[:])
		if size < uint32(gcm.Overhead()) || size > maxCipherLen {
			clear(out.Bytes())
			return nil, errors.New("encrypted backup chunk has an invalid size")
		}
		if _, err := io.ReadFull(r, sealed[:size]); err != nil {
			clear(out.Bytes())
			return nil, errors.New("encrypted backup is truncated")
		}
		// The final chunk is the one followed by end of stream.
		_, nextErr = io.ReadFull(r, length[:])
		final := errors.Is(nextErr, io.EOF)
		plain, err := gcm.Open(nil, chunkNonce(counter, gcm.NonceSize()), sealed[:size], chunkAAD(id, counter, final))
		if err != nil {
			clear(out.Bytes())
			return nil, fmt.Errorf("encrypted backup failed authentication at chunk %d", counter)
		}
		if int64(out.Len()+len(plain)) > maxPlain {
			clear(out.Bytes())
			return nil, fmt.Errorf("decrypted backup exceeds the %d byte limit", maxPlain)
		}
		out.Write(plain)
		clear(plain)
		if final {
			return out.Bytes(), nil
		}
	}
}
