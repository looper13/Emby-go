package bif

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/deepteams/webp"
)

// TestGenerateWritesBIFHeaderIndexAndJPEGPayload verifies the wire layout that
// Roku and Emby use for frame lookup.
func TestGenerateWritesBIFHeaderIndexAndJPEGPayload(t *testing.T) {
	dir := t.TempDir()
	stills := []string{writeWebP(t, dir, "one.webp", 8, 4), writeWebP(t, dir, "two.webp", 6, 3)}
	destination := filepath.Join(dir, "movie.bif")
	if err := Generate(context.Background(), stills, destination); err != nil {
		t.Fatal(err)
	}
	metadata, err := ReadMetadata(destination)
	if err != nil || len(metadata.Timestamps) != 2 || metadata.AspectRatio <= 0 {
		t.Fatalf("metadata = %+v, err=%v", metadata, err)
	}
	data, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 64+3*8 || string(data[:8]) != string(bifMagic[:]) {
		t.Fatalf("invalid BIF header or size: %d", len(data))
	}
	if got := binary.LittleEndian.Uint32(data[8:12]); got != 0 {
		t.Fatalf("version = %d, want 0", got)
	}
	if got := binary.LittleEndian.Uint32(data[12:16]); got != 2 {
		t.Fatalf("frame count = %d, want 2", got)
	}
	if got := binary.LittleEndian.Uint32(data[16:20]); got != 1 {
		t.Fatalf("timestamp multiplier = %d, want 1", got)
	}
	firstTimestamp := binary.LittleEndian.Uint32(data[64:68])
	secondTimestamp := binary.LittleEndian.Uint32(data[72:76])
	if firstTimestamp != 0 || secondTimestamp != uint32(defaultInterval/time.Millisecond) {
		t.Fatalf("timestamps = %d, %d", firstTimestamp, secondTimestamp)
	}
	firstOffset := binary.LittleEndian.Uint32(data[68:72])
	secondOffset := binary.LittleEndian.Uint32(data[76:80])
	terminalOffset := binary.LittleEndian.Uint32(data[84:88])
	if firstOffset != 88 || secondOffset <= firstOffset || terminalOffset != uint32(len(data)) {
		t.Fatalf("offsets = %d, %d, %d, size=%d", firstOffset, secondOffset, terminalOffset, len(data))
	}
	if binary.LittleEndian.Uint32(data[80:84]) != mathMaxUint32 {
		t.Fatalf("terminal timestamp is not 0xffffffff")
	}
	for _, payload := range [][]byte{data[firstOffset:secondOffset], data[secondOffset:terminalOffset]} {
		config, err := jpeg.DecodeConfig(bytesReader(payload))
		if err != nil || config.Width <= 0 || config.Height <= 0 {
			t.Fatalf("invalid JPEG payload: %v, %dx%d", err, config.Width, config.Height)
		}
	}
}

// TestGenerateDoesNotReplaceDestinationOnFailure verifies temporary cleanup
// and preservation of an already published sidecar.
func TestGenerateDoesNotReplaceDestinationOnFailure(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "movie.bif")
	if err := os.WriteFile(destination, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	err := Generate(context.Background(), []string{filepath.Join(dir, "missing.webp")}, destination)
	if err == nil {
		t.Fatal("missing still unexpectedly generated a BIF")
	}
	data, readErr := os.ReadFile(destination)
	if readErr != nil || string(data) != "original" {
		t.Fatalf("destination changed after failure: %q, %v", data, readErr)
	}
	entries, readDirErr := os.ReadDir(dir)
	if readDirErr != nil || len(entries) != 1 {
		t.Fatalf("temporary file left behind: %v", readDirErr)
	}
}

// TestGenerateRejectsEmptyStills verifies that no empty BIF sidecar is created.
func TestGenerateRejectsEmptyStills(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "movie.bif")
	err := Generate(context.Background(), nil, destination)
	if err == nil {
		t.Fatal("empty still list unexpectedly succeeded")
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("empty generation created destination: %v", statErr)
	}
}

// TestReadMetadataRejectsOversizedSidecar verifies that manually placed BIF
// files cannot bypass the same total-size bound used during generation.
func TestReadMetadataRejectsOversizedSidecar(t *testing.T) {
	destination := filepath.Join(t.TempDir(), "oversized.bif")
	file, err := os.Create(destination)
	if err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 64)
	copy(header, bifMagic[:])
	binary.LittleEndian.PutUint32(header[12:16], 1)
	binary.LittleEndian.PutUint32(header[16:20], 1)
	if _, err := file.Write(header); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Truncate(int64(maxBIFBytes) + 1); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMetadata(destination); err == nil {
		t.Fatal("oversized BIF was accepted")
	}
}

// TestReadMetadataRejectsCorruptLaterFrame verifies that every indexed JPEG
// payload is checked before a sidecar is served.
func TestReadMetadataRejectsCorruptLaterFrame(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "corrupt.bif")
	stills := []string{writeWebP(t, dir, "one.webp", 8, 4), writeWebP(t, dir, "two.webp", 6, 3)}
	if err := Generate(context.Background(), stills, destination); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	secondOffset := binary.LittleEndian.Uint32(data[76:80])
	data[secondOffset] = 0
	if err := os.WriteFile(destination, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadMetadata(destination); err == nil {
		t.Fatal("corrupt later BIF frame was accepted")
	}
}

// writeWebP creates a small deterministic source still for format-level tests.
func writeWebP(t *testing.T, dir, name string, width, height int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := webp.Encode(file, image.NewRGBA(image.Rect(0, 0, width, height)), nil); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// bytesReader keeps the payload decode call concise in the table-layout test.
func bytesReader(data []byte) io.Reader { return bytes.NewReader(data) }

const mathMaxUint32 = ^uint32(0)
