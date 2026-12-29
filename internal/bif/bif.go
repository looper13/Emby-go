// Package bif writes Roku BIF v0 trick-play indexes from still images.
package bif

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "image/gif"
	_ "image/png"

	_ "github.com/deepteams/webp"
)

const (
	// defaultInterval is used because MetaTube stills do not include frame timestamps.
	defaultInterval = 10 * time.Second
	// maxFrames bounds the amount of source work and the size of the timestamp table.
	maxFrames = 600
	// maxFrameBytes prevents one unusually large image from exhausting the BIF budget.
	maxFrameBytes = 1 << 20
	// maxFrameWidth and maxFrameHeight keep trick-play images small enough for
	// clients while preserving the source aspect ratio.
	maxFrameWidth  = 320
	maxFrameHeight = 180
	// maxBIFBytes bounds one sidecar, including its header, index, and JPEG payloads.
	maxBIFBytes = 64 << 20
	// maxDecodePixels rejects compressed image bombs before allocating the decoded image.
	maxDecodePixels = 50_000_000
)

// bifMagic identifies the Roku BIF v0 file format.
var bifMagic = [8]byte{0x89, 0x42, 0x49, 0x46, 0x0d, 0x0a, 0x1a, 0x0a}

// Metadata describes the timeline index stored in a BIF sidecar. Timestamps
// are expressed in milliseconds, matching the Roku BIF v0 index format.
type Metadata struct {
	// Timestamps contains one millisecond position for each preview frame.
	Timestamps []uint32
	// Width is the first JPEG frame width in pixels.
	Width int
	// Height is the first JPEG frame height in pixels.
	Height int
	// AspectRatio is Width divided by Height.
	AspectRatio float64
}

// SidecarPath returns the BIF path that belongs beside an NFO file. nfoPath is
// expected to be the movie NFO path, and an empty path returns an empty result.
func SidecarPath(nfoPath string) string {
	nfoPath = strings.TrimSpace(nfoPath)
	if nfoPath == "" {
		return ""
	}
	return strings.TrimSuffix(nfoPath, filepath.Ext(nfoPath)) + ".bif"
}

// ReadMetadata validates a BIF sidecar and returns its frame timestamps. It
// bounds the index table and validates every indexed JPEG frame before exposing
// the data to an HTTP handler, so malformed or truncated sidecars are unavailable.
func ReadMetadata(path string) (Metadata, error) {
	file, err := os.Open(path)
	if err != nil {
		return Metadata{}, err
	}
	defer file.Close()
	var header [64]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return Metadata{}, err
	}
	if !bytes.Equal(header[:8], bifMagic[:]) || binary.LittleEndian.Uint32(header[8:12]) != 0 || binary.LittleEndian.Uint32(header[16:20]) != 1 {
		return Metadata{}, errors.New("invalid BIF header")
	}
	count := binary.LittleEndian.Uint32(header[12:16])
	if count == 0 || count > maxFrames {
		return Metadata{}, errors.New("invalid BIF frame count")
	}
	stat, err := file.Stat()
	if err != nil {
		return Metadata{}, err
	}
	if stat.Size() > maxBIFBytes || stat.Size() > math.MaxUint32 {
		return Metadata{}, errors.New("BIF exceeds byte limit")
	}
	indexBytes := int64(count+1) * 8
	if stat.Size() < 64+indexBytes {
		return Metadata{}, errors.New("truncated BIF index")
	}
	entries := make([]byte, int(indexBytes))
	if _, err := io.ReadFull(file, entries); err != nil {
		return Metadata{}, err
	}
	result := Metadata{Timestamps: make([]uint32, count)}
	offsets := make([]uint32, count+1)
	firstPayload := uint32(64 + indexBytes)
	previousOffset := firstPayload
	previousTimestamp := uint32(0)
	for index := uint32(0); index <= count; index++ {
		entry := entries[index*8 : index*8+8]
		timestamp := binary.LittleEndian.Uint32(entry[:4])
		offset := binary.LittleEndian.Uint32(entry[4:])
		offsets[index] = offset
		if int64(offset) > stat.Size() || offset < previousOffset {
			return Metadata{}, errors.New("invalid BIF frame offset")
		}
		if index < count {
			if (index == 0 && offset != firstPayload) || (index > 0 && offset <= previousOffset) || (index > 0 && timestamp < previousTimestamp) {
				return Metadata{}, errors.New("invalid BIF frame index")
			}
			result.Timestamps[index] = timestamp
			previousTimestamp = timestamp
		} else if timestamp != math.MaxUint32 || offset != uint32(stat.Size()) {
			return Metadata{}, errors.New("invalid BIF terminal entry")
		}
		previousOffset = offset
	}
	for index := uint32(0); index < count; index++ {
		length := int64(offsets[index+1]) - int64(offsets[index])
		if length <= 0 {
			return Metadata{}, errors.New("invalid BIF frame payload")
		}
		config, format, err := image.DecodeConfig(io.NewSectionReader(file, int64(offsets[index]), length))
		if err != nil || format != "jpeg" || config.Width <= 0 || config.Height <= 0 {
			return Metadata{}, errors.New("invalid BIF JPEG payload")
		}
		if index == 0 {
			result.Width, result.Height = config.Width, config.Height
		}
	}
	result.AspectRatio = float64(result.Width) / float64(result.Height)
	return result, nil
}

// Generate converts still images to JPEG frames and atomically publishes a Roku
// BIF v0 sidecar at destination. The stills slice is ordered by playback time,
// and each frame receives a fixed ten-second timestamp because the source API
// does not provide per-frame timestamps. Existing destination files are
// replaced only after the complete temporary file has been synced.
//
// The function returns an error without replacing destination when no stills can
// be read, an image exceeds the decode or byte limits, the context is canceled,
// or the output cannot be written.
func Generate(ctx context.Context, stills []string, destination string) error {
	if ctx == nil {
		return errors.New("BIF generation requires a context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(stills) == 0 {
		return errors.New("BIF generation requires at least one still")
	}
	if len(stills) > maxFrames {
		return fmt.Errorf("BIF frame count %d exceeds limit %d", len(stills), maxFrames)
	}
	if destination == "" {
		return errors.New("BIF destination is required")
	}

	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(parent, "."+filepath.Base(destination)+"-*.tmp")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer func() {
		_ = file.Close()
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()

	headerLength := 64 + (len(stills)+1)*8
	header := make([]byte, headerLength)
	copy(header, bifMagic[:])
	binary.LittleEndian.PutUint32(header[12:16], uint32(len(stills)))
	binary.LittleEndian.PutUint32(header[16:20], 1)
	if err := writeAll(file, header); err != nil {
		return err
	}

	currentOffset := int64(headerLength)
	for index, still := range stills {
		if err := ctx.Err(); err != nil {
			return err
		}
		frame, err := encodeJPEG(still)
		if err != nil {
			return fmt.Errorf("frame %d (%s): %w", index+1, still, err)
		}
		if len(frame) == 0 || len(frame) > maxFrameBytes {
			return fmt.Errorf("frame %d exceeds BIF frame limit", index+1)
		}
		if currentOffset+int64(len(frame)) > maxBIFBytes || currentOffset+int64(len(frame)) >= math.MaxUint32 {
			return errors.New("BIF exceeds byte limit")
		}
		timestamp := uint64(index) * uint64(defaultInterval.Milliseconds())
		if timestamp >= math.MaxUint32 {
			return errors.New("BIF timestamp exceeds uint32 range")
		}
		var entry [8]byte
		binary.LittleEndian.PutUint32(entry[:4], uint32(timestamp))
		binary.LittleEndian.PutUint32(entry[4:], uint32(currentOffset))
		if _, err := file.WriteAt(entry[:], int64(64+index*8)); err != nil {
			return err
		}
		if err := writeAll(file, frame); err != nil {
			return err
		}
		currentOffset += int64(len(frame))
	}

	var terminal [8]byte
	binary.LittleEndian.PutUint32(terminal[:4], math.MaxUint32)
	binary.LittleEndian.PutUint32(terminal[4:], uint32(currentOffset))
	if _, err := file.WriteAt(terminal[:], int64(64+len(stills)*8)); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := replaceFile(tmp, destination); err != nil {
		return err
	}
	tmp = ""
	return nil
}

// encodeJPEG decodes one supported still image and encodes it as a BIF JPEG
// payload. DecodeConfig is performed first to reject oversized pixel counts.
func encodeJPEG(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	config, _, err := image.DecodeConfig(file)
	if err != nil {
		return nil, err
	}
	if config.Width <= 0 || config.Height <= 0 {
		return nil, errors.New("image dimensions are invalid")
	}
	if int64(config.Width)*int64(config.Height) > maxDecodePixels {
		return nil, fmt.Errorf("image dimensions %dx%d exceed limit", config.Width, config.Height)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	decoded, _, err := image.Decode(file)
	if err != nil {
		return nil, err
	}
	decoded = resizeFrame(decoded)
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, decoded, &jpeg.Options{Quality: 82}); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

// resizeFrame fits a decoded still inside the BIF trick-play dimensions while
// retaining its aspect ratio. Small images remain at their source resolution.
func resizeFrame(source image.Image) image.Image {
	width, height := source.Bounds().Dx(), source.Bounds().Dy()
	if width <= maxFrameWidth && height <= maxFrameHeight {
		return source
	}
	scale := min(float64(maxFrameWidth)/float64(width), float64(maxFrameHeight)/float64(height))
	targetWidth := max(1, int(float64(width)*scale))
	targetHeight := max(1, int(float64(height)*scale))
	target := image.NewRGBA(image.Rect(0, 0, targetWidth, targetHeight))
	minX, minY := source.Bounds().Min.X, source.Bounds().Min.Y
	for y := 0; y < targetHeight; y++ {
		for x := 0; x < targetWidth; x++ {
			sourceX := minX + x*width/targetWidth
			sourceY := minY + y*height/targetHeight
			target.Set(x, y, source.At(sourceX, sourceY))
		}
	}
	return target
}

// writeAll writes all bytes to file and reports a short write as an error.
func writeAll(file *os.File, data []byte) error {
	written, err := file.Write(data)
	if err != nil {
		return err
	}
	if written != len(data) {
		return io.ErrShortWrite
	}
	return nil
}
