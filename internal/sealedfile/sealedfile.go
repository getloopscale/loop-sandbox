// Package sealedfile encrypts large files at rest with envelope encryption. Each
// file gets a fresh random data key that encrypts its content with AES-256-GCM in
// chunks; a KeyWrapper seals that data key, so the long lived key never touches the
// content and can live in a key service. The output is bound to a caller given
// value: opening it with another binding fails, so a file moved to another
// sandbox's place is refused. Cutting chunks off the end, reordering or altering
// them is detected.
package sealedfile

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// KeyWrapper seals and opens the small data key of each file. *secretbox.Box
// implements it with a key from configuration; a KMS client can implement it too.
type KeyWrapper interface {
	Seal(plaintext, associated []byte) ([]byte, error)
	Open(sealed, associated []byte) ([]byte, error)
	KeyID() string
}

// ErrOpen is returned when a sealed stream cannot be opened: another key or
// binding, a cut short or altered stream, or bytes that were never sealed.
var ErrOpen = errors.New("sealedfile: cannot open the sealed data")

const (
	magic     = "LSBSEAL1"
	chunkSize = 1 << 20
	dataKey   = 32
	// maxWrapped bounds the wrapped data key read from a file, so a corrupt length
	// does not allocate gigabytes.
	maxWrapped = 4096
	maxKeyID   = 256
)

// Seal reads src to the end and writes its sealed form to dst.
func Seal(dst io.Writer, src io.Reader, kw KeyWrapper, binding []byte) error {
	key := make([]byte, dataKey)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("sealedfile: read a data key: %w", err)
	}
	wrapped, err := kw.Seal(key, wrapBinding(binding))
	if err != nil {
		return fmt.Errorf("sealedfile: wrap the data key: %w", err)
	}
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	keyID := kw.KeyID()
	if len(keyID) > maxKeyID {
		return fmt.Errorf("sealedfile: key id is %d bytes, over %d", len(keyID), maxKeyID)
	}
	w := bufio.NewWriterSize(dst, chunkSize+64)
	header := make([]byte, 0, len(magic)+2+len(keyID)+4+len(wrapped))
	header = append(header, magic...)
	header = binary.BigEndian.AppendUint16(header, uint16(len(keyID)))
	header = append(header, keyID...)
	header = binary.BigEndian.AppendUint32(header, uint32(len(wrapped)))
	header = append(header, wrapped...)
	if _, err := w.Write(header); err != nil {
		return err
	}
	plain := make([]byte, chunkSize)
	sealed := make([]byte, 0, chunkSize+aead.Overhead())
	for index := uint64(0); ; index++ {
		n, readErr := io.ReadFull(src, plain)
		final := readErr == io.EOF || readErr == io.ErrUnexpectedEOF
		if readErr != nil && !final {
			return fmt.Errorf("sealedfile: read the plaintext: %w", readErr)
		}
		sealed = aead.Seal(sealed[:0], nonce(index), plain[:n], chunkBinding(binding, index, final))
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(sealed)))
		if _, err := w.Write(length[:]); err != nil {
			return err
		}
		if _, err := w.Write(sealed); err != nil {
			return err
		}
		if final {
			return w.Flush()
		}
	}
}

// Open reads a stream Seal wrote with the same binding and writes the plaintext
// to dst. On ErrOpen, dst may already hold part of the plaintext: discard it.
func Open(dst io.Writer, src io.Reader, kw KeyWrapper, binding []byte) error {
	r := bufio.NewReaderSize(src, chunkSize+64)
	head := make([]byte, len(magic)+2)
	if _, err := io.ReadFull(r, head); err != nil || string(head[:len(magic)]) != magic {
		return ErrOpen
	}
	keyID := make([]byte, binary.BigEndian.Uint16(head[len(magic):]))
	if len(keyID) > maxKeyID {
		return ErrOpen
	}
	if _, err := io.ReadFull(r, keyID); err != nil {
		return ErrOpen
	}
	var length [4]byte
	if _, err := io.ReadFull(r, length[:]); err != nil {
		return ErrOpen
	}
	wrappedLen := binary.BigEndian.Uint32(length[:])
	if wrappedLen > maxWrapped {
		return ErrOpen
	}
	wrapped := make([]byte, wrappedLen)
	if _, err := io.ReadFull(r, wrapped); err != nil {
		return ErrOpen
	}
	if string(keyID) != kw.KeyID() {
		return fmt.Errorf("%w: sealed with key %q, this process has key %q", ErrOpen, keyID, kw.KeyID())
	}
	key, err := kw.Open(wrapped, wrapBinding(binding))
	if err != nil || len(key) != dataKey {
		return ErrOpen
	}
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	sealed := make([]byte, chunkSize+aead.Overhead())
	plain := make([]byte, 0, chunkSize)
	for index := uint64(0); ; index++ {
		if _, err := io.ReadFull(r, length[:]); err != nil {
			return ErrOpen // the stream ends before its final chunk
		}
		n := binary.BigEndian.Uint32(length[:])
		if int(n) > len(sealed) || int(n) < aead.Overhead() {
			return ErrOpen
		}
		if _, err := io.ReadFull(r, sealed[:n]); err != nil {
			return ErrOpen
		}
		final := false
		plain, err = aead.Open(plain[:0], nonce(index), sealed[:n], chunkBinding(binding, index, false))
		if err != nil {
			final = true
			plain, err = aead.Open(plain[:0], nonce(index), sealed[:n], chunkBinding(binding, index, true))
			if err != nil {
				return ErrOpen
			}
		}
		if _, err := dst.Write(plain); err != nil {
			return err
		}
		if final {
			if _, err := r.ReadByte(); err != io.EOF {
				return ErrOpen // bytes after the final chunk
			}
			return nil
		}
	}
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("sealedfile: %w", err)
	}
	return aead, nil
}

// nonce is the chunk index. Each file has its own data key, so a counter never
// repeats under one key.
func nonce(index uint64) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[4:], index)
	return n
}

func wrapBinding(binding []byte) []byte {
	return append([]byte("loopsandbox sealedfile data key\x00"), binding...)
}

// chunkBinding ties a chunk to its file, its place and whether it is the last
// one, so chunks cannot be dropped from the end, reordered or swapped between files.
func chunkBinding(binding []byte, index uint64, final bool) []byte {
	out := append([]byte("loopsandbox sealedfile chunk\x00"), binding...)
	out = binary.BigEndian.AppendUint64(out, index)
	if final {
		return append(out, 1)
	}
	return append(out, 0)
}
