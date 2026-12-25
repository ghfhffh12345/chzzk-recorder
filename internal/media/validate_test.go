package media

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"testing"
)

func makeBox(kind string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], kind)
	copy(out[8:], payload)
	return out
}

func TestValidateTS(t *testing.T) {
	ts := make([]byte, 188*3)
	ts[0], ts[188], ts[376] = 0x47, 0x47, 0x47
	if err := Validate(ts, false); err != nil {
		t.Fatalf("valid TS rejected: %v", err)
	}
	if err := Validate(ts[:188+10], false); err == nil {
		t.Fatalf("truncated TS accepted")
	}
	ts[188] = 0x00
	if err := Validate(ts, false); err == nil {
		t.Fatalf("bad sync byte TS accepted")
	}
	if err := Validate(nil, false); err == nil {
		t.Fatalf("empty data accepted")
	}
}

func TestValidateFMP4(t *testing.T) {
	initSeg := append(makeBox("ftyp", []byte("isom")), makeBox("moov", []byte("meta"))...)
	if err := Validate(initSeg, true); err != nil {
		t.Fatalf("valid init rejected: %v", err)
	}
	if err := Validate(initSeg, false); err == nil {
		t.Fatalf("init accepted as media")
	}
	mediaSeg := append(makeBox("moof", []byte("hdr")), makeBox("mdat", []byte("payload"))...)
	if err := Validate(mediaSeg, false); err != nil {
		t.Fatalf("valid media rejected: %v", err)
	}
	if err := Validate(mediaSeg[:len(mediaSeg)-1], false); err == nil {
		t.Fatalf("truncated fMP4 accepted")
	}
}

func TestDecryptAES128(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := []byte("hello world media chunk!")
	pad := aes.BlockSize - (len(plain) % aes.BlockSize)
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)

	var iv [16]byte
	binary.BigEndian.PutUint64(iv[8:], 77)
	block, _ := aes.NewCipher(key)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(ct, padded)

	got, err := DecryptAES128(ct, key, nil, 77)
	if err != nil {
		t.Fatalf("DecryptAES128 failed: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("got %q want %q", got, plain)
	}

	ivParsed, err := ParseHexIV("0x0000000000000000000000000000004d")
	if err != nil {
		t.Fatalf("ParseHexIV failed: %v", err)
	}
	got2, err := DecryptAES128(ct, key, ivParsed, 0)
	if err != nil || !bytes.Equal(got2, plain) {
		t.Fatalf("explicit IV decrypt failed: err=%v got=%q", err, got2)
	}
}
