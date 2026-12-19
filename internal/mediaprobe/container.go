package mediaprobe

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
)

// This file answers one question ffprobe cannot: does the container itself
// declare more bytes than the file contains?
//
// A Matroska header can still probe cleanly after the tail was truncated: the
// stream list and duration live near the front, so ffprobe reports a perfectly
// valid 45-minute episode from a file that ends after two minutes. First-frame
// decoding has the same blind spot. Comparing the declared Segment extent with
// the real file size catches that case before any tool runs.
//
// The check is intentionally conservative: formats it does not recognize, and
// containers that use an unknown/streaming extent, are left to ffprobe/ffmpeg
// failure signatures instead of being guessed at.

const (
	// ebmlMagic is the EBML header ID that starts Matroska and WebM files.
	ebmlMagic = 0x1A45DFA3
	// ebmlSegmentID is the top-level Segment element whose size covers the
	// rest of a Matroska file.
	ebmlSegmentID = 0x18538067
	// containerWindow bounds how much of the header is parsed. EBML headers are
	// tiny; a file that needs more than this cannot be judged safely.
	containerWindow = 64 << 10
)

// checkContainerExtent inspects the container's declared extent and reports
// ClassTruncated when it exceeds the actual file size. Unknown formats return
// nil.
func checkContainerExtent(path string, size int64) error {
	if size <= 0 {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return newError(ClassInvalidInput, stageContainer, path, "cannot open candidate for the container extent check", err)
	}
	defer file.Close()

	header := make([]byte, 12)
	read, readErr := io.ReadFull(file, header)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
		return newError(ClassInvalidInput, stageContainer, path, "cannot read the container header", readErr)
	}
	header = header[:read]

	switch {
	case len(header) >= 4 &&
		binary.BigEndian.Uint32(header[:4]) == ebmlMagic:
		return checkMatroskaExtent(file, path, size)
	case len(header) >= 8 && string(header[4:8]) == "ftyp":
		return checkISOBMExtent(file, path, size)
	default:
		return nil
	}
}

// checkMatroskaExtent walks the top-level EBML elements until it finds the
// Segment and compares its declared size with the file size.
func checkMatroskaExtent(file *os.File, path string, size int64) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return newError(ClassInvalidInput, stageContainer, path, "cannot rewind for the Matroska check", err)
	}
	buffer := make([]byte, containerWindow)
	read, err := io.ReadFull(file, buffer)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return newError(ClassInvalidInput, stageContainer, path, "cannot read the Matroska header", err)
	}
	buffer = buffer[:read]

	offset := 0
	for offset < len(buffer) {
		id, idLength, idErr := readEBMLID(buffer[offset:])
		if idErr != nil {
			return nil
		}
		offset += idLength
		if offset >= len(buffer) {
			return nil
		}
		elementSize, sizeLength, unknown, sizeErr := readEBMLVint(buffer[offset:], false)
		if sizeErr != nil {
			return nil
		}
		offset += sizeLength

		if id == ebmlSegmentID {
			if unknown {
				// A live/streamed Matroska has no declared end. Its extent
				// cannot be checked; ffprobe/ffmpeg still must succeed.
				return nil
			}
			if uint64(offset) > uint64(size) {
				return errorf(ClassTruncated, stageContainer, path,
					"Matroska segment header ends at byte %d but the file is %d bytes", offset, size)
			}
			remaining := uint64(size) - uint64(offset)
			if elementSize > remaining {
				return errorf(ClassTruncated, stageContainer, path,
					"Matroska segment declares %d bytes but only %d remain", elementSize, remaining)
			}
			return nil
		}

		if unknown {
			return nil
		}
		if elementSize > uint64(len(buffer)-offset) {
			// The element is larger than the header window. Without its full
			// body the next element cannot be located; stop rather than guess.
			return nil
		}
		offset += int(elementSize)
	}
	return nil
}

// checkISOBMExtent walks top-level ISO-BMFF boxes (MP4/MOV/M4A) and reports a
// box that extends past EOF.
func checkISOBMExtent(file *os.File, path string, size int64) error {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return newError(ClassInvalidInput, stageContainer, path, "cannot rewind for the ISO-BMFF check", err)
	}
	header := make([]byte, 16)
	var offset int64
	for offset < size {
		remaining := size - offset
		if remaining < 8 {
			return errorf(ClassTruncated, stageContainer, path,
				"%d trailing bytes cannot form an ISO-BMFF box header", remaining)
		}
		if _, err := io.ReadFull(file, header[:8]); err != nil {
			return newError(ClassTruncated, stageContainer, path, "cannot read an ISO-BMFF box header", err)
		}
		boxSize := int64(binary.BigEndian.Uint32(header[:4]))
		boxType := string(header[4:8])
		headerSize := int64(8)

		switch boxSize {
		case 0:
			// A zero size means "extends to end of file" and is valid.
			return nil
		case 1:
			if remaining < 16 {
				return errorf(ClassTruncated, stageContainer, path,
					"ISO-BMFF box %q declares a 64-bit size but the header is incomplete", boxType)
			}
			if _, err := io.ReadFull(file, header[8:16]); err != nil {
				return newError(ClassTruncated, stageContainer, path, "cannot read a 64-bit ISO-BMFF box size", err)
			}
			large := binary.BigEndian.Uint64(header[8:16])
			if large > math.MaxInt64 {
				return errorf(ClassTruncated, stageContainer, path,
					"ISO-BMFF box %q declares an out-of-range size %d", boxType, large)
			}
			boxSize = int64(large)
			headerSize = 16
		}

		if boxSize < headerSize {
			// Malformed box size, not necessarily truncation. ffprobe already
			// accepted the container; do not invent a verdict here.
			return nil
		}
		if boxSize > remaining {
			return errorf(ClassTruncated, stageContainer, path,
				"ISO-BMFF box %q declares %d bytes at offset %d but only %d remain",
				boxType, boxSize, offset, remaining)
		}
		offset += boxSize
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return newError(ClassInvalidInput, stageContainer, path, "cannot seek to the next ISO-BMFF box", err)
		}
	}
	return nil
}

// readEBMLID reads one EBML element ID. IDs keep their length marker and are
// at most four bytes.
func readEBMLID(data []byte) (uint64, int, error) {
	value, length, _, err := readEBMLVint(data, true)
	if err != nil {
		return 0, 0, err
	}
	if length > 4 {
		return 0, 0, fmt.Errorf("mediaprobe: EBML id is longer than 4 bytes")
	}
	return value, length, nil
}

// readEBMLVint reads one EBML variable-length integer.
//
// keepMarker selects ID semantics (the length marker stays in the value) versus
// size semantics (the marker is stripped). unknown reports the all-ones value
// that Matroska uses for "size not declared".
func readEBMLVint(data []byte, keepMarker bool) (value uint64, length int, unknown bool, err error) {
	if len(data) == 0 {
		return 0, 0, false, io.ErrUnexpectedEOF
	}
	first := data[0]
	if first == 0 {
		return 0, 0, false, fmt.Errorf("mediaprobe: invalid EBML vint")
	}
	length = 1
	mask := byte(0x80)
	for first&mask == 0 {
		mask >>= 1
		length++
		if length > 8 {
			return 0, 0, false, fmt.Errorf("mediaprobe: invalid EBML vint")
		}
	}
	if len(data) < length {
		return 0, 0, false, io.ErrUnexpectedEOF
	}

	if keepMarker {
		value = uint64(first)
	} else {
		value = uint64(first & (mask - 1))
	}
	unknown = !keepMarker && first&(mask-1) == mask-1
	for index := 1; index < length; index++ {
		value = value<<8 | uint64(data[index])
		if data[index] != 0xff {
			unknown = false
		}
	}
	return value, length, unknown, nil
}
