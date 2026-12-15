package sealedfile_test

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/getloopscale/loop-sandbox/internal/sealedfile"
	"github.com/getloopscale/loop-sandbox/internal/secretbox"
)

func newBox(t *testing.T) *secretbox.Box {
	t.Helper()
	key := make([]byte, secretbox.KeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	box, err := secretbox.New(key)
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func seal(t *testing.T, box *secretbox.Box, plain, binding []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := sealedfile.Seal(&out, bytes.NewReader(plain), box, binding); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return out.Bytes()
}

func open(box *secretbox.Box, sealed, binding []byte) ([]byte, error) {
	var out bytes.Buffer
	err := sealedfile.Open(&out, bytes.NewReader(sealed), box, binding)
	return out.Bytes(), err
}

// Sizes around the chunk size: empty, smaller, exactly one chunk, one byte over, several.
func TestSealThenOpenGivesBackThePlaintext(t *testing.T) {
	box := newBox(t)
	for _, size := range []int{0, 1, 1<<20 - 1, 1 << 20, 1<<20 + 1, 3<<20 + 17} {
		plain := make([]byte, size)
		_, _ = rand.Read(plain)
		got, err := open(box, seal(t, box, plain, []byte("pause sbx_1")), []byte("pause sbx_1"))
		if err != nil {
			t.Fatalf("size %d: Open: %v", size, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: plaintext differs after a round trip", size)
		}
	}
}

func TestSealedBytesDoNotHoldThePlaintext(t *testing.T) {
	box := newBox(t)
	marker := []byte("LSB_TEST_SECRET=marker-7f3a9c")
	plain := bytes.Repeat(append(bytes.Repeat([]byte{0}, 4093), marker...), 600)
	if bytes.Contains(seal(t, box, plain, []byte("b")), marker) {
		t.Fatal("the sealed bytes hold the marker in clear text")
	}
}

func TestOpenRefusesAnotherBindingOrKey(t *testing.T) {
	box := newBox(t)
	sealed := seal(t, box, []byte("memory of sandbox one"), []byte("pause sbx_1"))
	if _, err := open(box, sealed, []byte("pause sbx_2")); !errors.Is(err, sealedfile.ErrOpen) {
		t.Errorf("another binding: err = %v, want ErrOpen", err)
	}
	if _, err := open(newBox(t), sealed, []byte("pause sbx_1")); !errors.Is(err, sealedfile.ErrOpen) {
		t.Errorf("another key: err = %v, want ErrOpen", err)
	}
}

func TestOpenRefusesAlteredOrCutStreams(t *testing.T) {
	box := newBox(t)
	plain := make([]byte, 2<<20+5)
	_, _ = rand.Read(plain)
	sealed := seal(t, box, plain, []byte("b"))
	chunk := 4 + 1<<20 + 16
	cases := map[string][]byte{
		"empty": {},
		"one byte flipped": func() []byte {
			c := bytes.Clone(sealed)
			c[len(c)/2] ^= 1
			return c
		}(),
		"last chunk dropped": sealed[:len(sealed)-(4+5+16)],
		"cut mid chunk":      sealed[:len(sealed)-3],
		"trailing bytes":     append(bytes.Clone(sealed), 0),
	}
	// Swapping the first two full chunks keeps every chunk intact but out of place.
	header := len(sealed) - 2*chunk - (4 + 5 + 16)
	swapped := bytes.Clone(sealed)
	copy(swapped[header:], sealed[header+chunk:header+2*chunk])
	copy(swapped[header+chunk:], sealed[header:header+chunk])
	cases["chunks reordered"] = swapped
	for name, c := range cases {
		if _, err := open(box, c, []byte("b")); !errors.Is(err, sealedfile.ErrOpen) {
			t.Errorf("%s: err = %v, want ErrOpen", name, err)
		}
	}
}
