package media

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
)

const tsPacketSize = 188

var (
	ErrEmptyMedia        = errors.New("empty media response")
	ErrIncompleteTS      = errors.New("incomplete transport stream")
	ErrIncompleteBoxHdr  = errors.New("incomplete MP4 box header")
	ErrIncompleteBoxExt  = errors.New("incomplete MP4 extended size")
	ErrIncompleteBox     = errors.New("incomplete MP4 box")
	ErrUnexpectedFormat  = errors.New("unexpected media container")
	ErrUnsupportedCipher = errors.New("unsupported encryption")
	ErrInvalidPadding    = errors.New("invalid PKCS#7 padding")
	ErrInvalidCiphertext = errors.New("invalid encrypted media size")
)

// Validate checks that data is a complete MPEG-TS stream or ISO-BMFF (fMP4)
// initialization/media fragment before exposing any bytes to FFmpeg.
func Validate(data []byte, isMap bool) error {
	if len(data) == 0 {
		return ErrEmptyMedia
	}
	if data[0] == 0x47 && !isMap {
		if len(data)%tsPacketSize != 0 {
			return ErrIncompleteTS
		}
		for i := 0; i < len(data); i += tsPacketSize {
			if data[i] != 0x47 {
				return ErrIncompleteTS
			}
		}
		return nil
	}

	var (
		offset int
		hasMoov,
		hasMoof,
		hasMdat bool
	)
	for offset < len(data) {
		rem := len(data) - offset
		if rem < 8 {
			return ErrIncompleteBoxHdr
		}
		size := uint64(binary.BigEndian.Uint32(data[offset : offset+4]))
		hdr := uint64(8)
		switch size {
		case 1:
			if rem < 16 {
				return ErrIncompleteBoxExt
			}
			size = binary.BigEndian.Uint64(data[offset+8 : offset+16])
			hdr = 16
		case 0:
			size = uint64(rem)
		}
		if size < hdr || size > uint64(rem) {
			return ErrIncompleteBox
		}
		switch string(data[offset+4 : offset+8]) {
		case "moov":
			hasMoov = true
		case "moof":
			hasMoof = true
		case "mdat":
			hasMdat = true
		}
		offset += int(size)
	}
	if isMap {
		if !hasMoov {
			return ErrUnexpectedFormat
		}
		return nil
	}
	if !hasMoof || !hasMdat {
		return ErrUnexpectedFormat
	}
	return nil
}

// DecryptAES128 decrypts HLS AES-128-CBC encrypted media with PKCS#7 unpadding.
// If explicitIV is nil or empty, mediaSequence is encoded as a 128-bit big-endian IV.
func DecryptAES128(data, key, explicitIV []byte, mediaSequence uint64) ([]byte, error) {
	if len(key) != aes.BlockSize {
		return nil, fmt.Errorf("%w: invalid key length %d", ErrUnsupportedCipher, len(key))
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, ErrInvalidCiphertext
	}

	iv := make([]byte, aes.BlockSize)
	if len(explicitIV) > 0 {
		if len(explicitIV) > aes.BlockSize {
			return nil, fmt.Errorf("%w: invalid IV length %d", ErrUnsupportedCipher, len(explicitIV))
		}
		copy(iv[aes.BlockSize-len(explicitIV):], explicitIV)
	} else {
		binary.BigEndian.PutUint64(iv[8:], mediaSequence)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data)
	return unpadPKCS7(out, aes.BlockSize)
}

func unpadPKCS7(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, ErrInvalidPadding
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize || pad > len(data) {
		return nil, ErrInvalidPadding
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, ErrInvalidPadding
		}
	}
	return data[:len(data)-pad], nil
}

// ParseHexIV parses an HLS hexadecimal IV attribute (with optional 0x/0X prefix).
func ParseHexIV(raw string) ([]byte, error) {
	if len(raw) >= 2 && raw[0] == '0' && (raw[1] == 'x' || raw[1] == 'X') {
		raw = raw[2:]
	}
	if raw == "" {
		return nil, nil
	}
	n, ok := new(big.Int).SetString(raw, 16)
	if !ok {
		return nil, fmt.Errorf("invalid IV %q", raw)
	}
	b := n.Bytes()
	if len(b) > aes.BlockSize {
		return nil, fmt.Errorf("IV exceeds 16 bytes")
	}
	out := make([]byte, aes.BlockSize)
	copy(out[aes.BlockSize-len(b):], b)
	return out, nil
}
