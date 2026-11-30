package storage

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// Backups contain credential hashes, so the database copy is encrypted
// (SECURITY-CONTRACT). Format: magic, then chunks of
// [4-byte big-endian ciphertext length][AES-256-GCM ciphertext]. The nonce is
// the chunk counter; the additional data binds the backup id, the counter and
// a final-chunk flag, so truncation, reordering or splicing between backups
// fails authentication.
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

// encryptFile encrypts src into a new file dst.
func encryptFile(src, dst, id string, key []byte) error {
	gcm, err := aead(key)
	if err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := out.Write([]byte(encMagic)); err != nil {
		return err
	}
	buf := make([]byte, encChunk)
	next := make([]byte, encChunk)
	n, err := io.ReadFull(in, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return err
	}
	for counter := uint64(0); ; counter++ {
		m, nextErr := io.ReadFull(in, next)
		if nextErr != nil && !errors.Is(nextErr, io.ErrUnexpectedEOF) && !errors.Is(nextErr, io.EOF) {
			return nextErr
		}
		final := m == 0
		sealed := gcm.Seal(nil, chunkNonce(counter, gcm.NonceSize()), buf[:n], chunkAAD(id, counter, final))
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(sealed)))
		if _, err := out.Write(length[:]); err != nil {
			return err
		}
		if _, err := out.Write(sealed); err != nil {
			return err
		}
		if final {
			break
		}
		buf, next, n = next, buf, m
	}
	return out.Sync()
}

// decryptFile authenticates and decrypts src into a new file dst. Any
// tampering, truncation or wrong key fails; dst is removed on failure.
func decryptFile(src, dst, id string, key []byte) (err error) {
	gcm, err := aead(key)
	if err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		out.Close()
		if err != nil {
			os.Remove(dst)
		}
	}()
	magic := make([]byte, len(encMagic))
	if _, err := io.ReadFull(in, magic); err != nil || string(magic) != encMagic {
		return errors.New("backup is not an encrypted Monitor V2 backup")
	}
	sealed := make([]byte, maxCipherLen)
	for counter := uint64(0); ; counter++ {
		var length [4]byte
		if _, err := io.ReadFull(in, length[:]); err != nil {
			return errors.New("encrypted backup is truncated")
		}
		size := binary.BigEndian.Uint32(length[:])
		if size < uint32(gcm.Overhead()) || size > maxCipherLen {
			return errors.New("encrypted backup chunk has an invalid size")
		}
		if _, err := io.ReadFull(in, sealed[:size]); err != nil {
			return errors.New("encrypted backup is truncated")
		}
		// The final chunk is the one followed by end of file.
		var probe [1]byte
		_, peekErr := in.Read(probe[:])
		final := errors.Is(peekErr, io.EOF)
		if !final {
			if _, err := in.Seek(-1, io.SeekCurrent); err != nil {
				return err
			}
		}
		plain, err := gcm.Open(sealed[:0:0], chunkNonce(counter, gcm.NonceSize()), sealed[:size], chunkAAD(id, counter, final))
		if err != nil {
			return fmt.Errorf("encrypted backup failed authentication at chunk %d", counter)
		}
		if _, err := out.Write(plain); err != nil {
			return err
		}
		if final {
			break
		}
	}
	return out.Sync()
}
