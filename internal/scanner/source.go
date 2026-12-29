package scanner

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"

	"emby-go/internal/regularfile"
)

// MaxSourceSize bounds the amount of STRM content accepted by the scanner.
// A STRM normally contains one URL line, so larger files are treated as invalid
// instead of being read without a memory bound.
const MaxSourceSize = 1 << 20

// ErrSourceTooLarge reports that a STRM file exceeds MaxSourceSize bytes.
var ErrSourceTooLarge = errors.New("STRM exceeds 1 MiB limit")

// readSourceFile reads one regular STRM file within the shared size limit.
// path identifies the local STRM file. The returned bytes are also used for
// the source fingerprint so URL parsing and hashing observe the same content.
func readSourceFile(path string) ([]byte, error) {
	file, err := regularfile.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, MaxSourceSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxSourceSize {
		return nil, ErrSourceTooLarge
	}
	return data, nil
}

// ReadSourceWithHash reads the first URL line and SHA-256 fingerprint of the
// same bounded STRM bytes. hash changes whenever the STRM content changes,
// including changes that leave the first URL line untouched.
func ReadSourceWithHash(path string) (url, hash string, err error) {
	data, err := readSourceFile(path)
	if err != nil {
		return "", "", err
	}
	url, err = sourceLine(data)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(data)
	return url, hex.EncodeToString(sum[:]), nil
}

// sourceLine extracts and trims the first STRM line while preserving the
// historical behavior for a one-line file without a trailing newline.
func sourceLine(data []byte) (string, error) {
	text := string(data)
	line := text
	if index := strings.IndexByte(text, '\n'); index >= 0 {
		line = text[:index]
	}
	line = strings.TrimSpace(line)
	if line == "" && !strings.Contains(text, "\n") {
		return "", io.EOF
	}
	return line, nil
}
