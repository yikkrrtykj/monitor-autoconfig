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
// Encryption and decryption stream in 64 KiB chunks, so memory use does not
// depend on the database size (F-04).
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
	e, err := newEncryptWriter(w, id, key, int64(len(plain)))
	if err != nil {
		return err
	}
	if _, err := e.Write(plain); err != nil {
		return err
	}
	return e.Close()
}

// encryptWriter streams plaintext of a known total length into the
// encrypted format; the chunk that reaches total is sealed as final.
type encryptWriter struct {
	w       io.Writer
	gcm     cipher.AEAD
	id      string
	counter uint64
	buf     []byte
	total   int64
	sealed  int64
}

func newEncryptWriter(w io.Writer, id string, key []byte, total int64) (*encryptWriter, error) {
	if total <= 0 {
		return nil, errors.New("encrypted stream needs a positive length")
	}
	gcm, err := aead(key)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write([]byte(encMagic)); err != nil {
		return nil, err
	}
	return &encryptWriter{w: w, gcm: gcm, id: id, buf: make([]byte, 0, encChunk), total: total}, nil
}

func (e *encryptWriter) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		take := min(len(p), encChunk-len(e.buf))
		e.buf = append(e.buf, p[:take]...)
		p, n = p[take:], n+take
		if len(e.buf) == encChunk {
			if err := e.seal(); err != nil {
				return n, err
			}
		}
	}
	return n, nil
}

func (e *encryptWriter) seal() error {
	if e.sealed+int64(len(e.buf)) > e.total {
		return errors.New("encrypted stream longer than declared")
	}
	final := e.sealed+int64(len(e.buf)) == e.total
	out := e.gcm.Seal(nil, chunkNonce(e.counter, e.gcm.NonceSize()), e.buf, chunkAAD(e.id, e.counter, final))
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(out)))
	if _, err := e.w.Write(length[:]); err != nil {
		return err
	}
	if _, err := e.w.Write(out); err != nil {
		return err
	}
	e.sealed += int64(len(e.buf))
	clear(e.buf)
	e.buf = e.buf[:0]
	e.counter++
	return nil
}

// Close seals the remainder; the stream must have exactly total bytes.
func (e *encryptWriter) Close() error {
	if len(e.buf) > 0 {
		if err := e.seal(); err != nil {
			return err
		}
	}
	if e.sealed != e.total {
		return fmt.Errorf("encrypted stream has %d of %d declared bytes", e.sealed, e.total)
	}
	return nil
}

// decryptStream authenticates and decrypts r chunk by chunk, passing each
// authenticated plaintext chunk to sink (which must not keep it). A sink
// may receive chunks before a later chunk fails authentication; callers
// treat everything as invalid unless decryptStream returns nil.
func decryptStream(r io.Reader, id string, key []byte, maxPlain int64, sink func([]byte) error) (int64, error) {
	gcm, err := aead(key)
	if err != nil {
		return 0, err
	}
	magic := make([]byte, len(encMagic))
	if _, err := io.ReadFull(r, magic); err != nil || string(magic) != encMagic {
		return 0, errors.New("backup is not an encrypted Monitor V2 backup")
	}
	sealed := make([]byte, maxCipherLen)
	var length [4]byte
	var total int64
	_, nextErr := io.ReadFull(r, length[:])
	for counter := uint64(0); ; counter++ {
		if nextErr != nil {
			return total, errors.New("encrypted backup is truncated")
		}
		size := binary.BigEndian.Uint32(length[:])
		if size < uint32(gcm.Overhead()) || size > maxCipherLen {
			return total, errors.New("encrypted backup chunk has an invalid size")
		}
		if _, err := io.ReadFull(r, sealed[:size]); err != nil {
			return total, errors.New("encrypted backup is truncated")
		}
		// The final chunk is the one followed by end of stream.
		_, nextErr = io.ReadFull(r, length[:])
		final := errors.Is(nextErr, io.EOF)
		plain, err := gcm.Open(sealed[:0], chunkNonce(counter, gcm.NonceSize()), sealed[:size], chunkAAD(id, counter, final))
		if err != nil {
			return total, fmt.Errorf("encrypted backup failed authentication at chunk %d", counter)
		}
		if total+int64(len(plain)) > maxPlain {
			clear(plain)
			return total, fmt.Errorf("decrypted backup exceeds the %d byte limit", maxPlain)
		}
		total += int64(len(plain))
		err = sink(plain)
		clear(plain)
		if err != nil {
			return total, err
		}
		if final {
			return total, nil
		}
	}
}

// decryptBytes authenticates and decrypts r into memory. It never returns
// partial plaintext and refuses output larger than maxPlain.
func decryptBytes(r io.Reader, id string, key []byte, maxPlain int64) ([]byte, error) {
	var out bytes.Buffer
	_, err := decryptStream(r, id, key, maxPlain, func(p []byte) error { out.Write(p); return nil })
	if err != nil {
		clear(out.Bytes())
		return nil, err
	}
	return out.Bytes(), nil
}
