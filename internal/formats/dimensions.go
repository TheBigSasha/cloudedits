package formats

import (
	"bytes"
	"encoding/binary"
	"io"
	"path/filepath"
	"strings"
)

const (
	maxEXRHeaderScanBytes = 256 * 1024
	maxTIFFIFDs           = 32
	maxTIFFIFDEntries     = 256
	maxImageDimension     = 200000
)

// ParseEXRDimensions reads the OpenEXR header dataWindow (box2i) attribute from
// ra without decoding pixel data. Safe against malformed or truncated inputs.
func ParseEXRDimensions(ra io.ReaderAt, size int64) (width, height int, ok bool) {
	if ra == nil || size < 12 {
		return 0, 0, false
	}
	readLen := min(size, int64(maxEXRHeaderScanBytes))
	hdr := make([]byte, readLen)
	n, _ := ra.ReadAt(hdr, 0)
	hdr = hdr[:n]
	if !IsEXRMagic(hdr) || len(hdr) < 9 {
		return 0, 0, false
	}

	off := 8
	var dispW, dispH int
	for off < len(hdr) {
		if hdr[off] == 0 {
			// End of header attribute list.
			break
		}
		nameEnd := bytes.IndexByte(hdr[off:], 0)
		if nameEnd <= 0 || nameEnd > 256 {
			return 0, 0, false
		}
		attrName := string(hdr[off : off+nameEnd])
		off += nameEnd + 1
		if off >= len(hdr) {
			return 0, 0, false
		}

		typeEnd := bytes.IndexByte(hdr[off:], 0)
		if typeEnd <= 0 || typeEnd > 256 {
			return 0, 0, false
		}
		attrType := string(hdr[off : off+typeEnd])
		off += typeEnd + 1
		if off+4 > len(hdr) {
			return 0, 0, false
		}

		attrLen := int(binary.LittleEndian.Uint32(hdr[off : off+4]))
		off += 4
		if attrLen < 0 || attrLen > len(hdr)-off {
			return 0, 0, false
		}

		if attrType == "box2i" && attrLen == 16 && (attrName == "dataWindow" || attrName == "displayWindow") {
			xMin := int64(int32(binary.LittleEndian.Uint32(hdr[off : off+4])))
			yMin := int64(int32(binary.LittleEndian.Uint32(hdr[off+4 : off+8])))
			xMax := int64(int32(binary.LittleEndian.Uint32(hdr[off+8 : off+12])))
			yMax := int64(int32(binary.LittleEndian.Uint32(hdr[off+12 : off+16])))
			w := xMax - xMin + 1
			h := yMax - yMin + 1
			if w > 0 && h > 0 && w <= maxImageDimension && h <= maxImageDimension {
				if attrName == "dataWindow" {
					return int(w), int(h), true
				}
				dispW, dispH = int(w), int(h)
			}
		}
		off += attrLen
	}
	if dispW > 0 && dispH > 0 {
		return dispW, dispH, true
	}
	return 0, 0, false
}

// ParseTIFFDimensions walks classic TIFF (42) and BigTIFF (43) IFDs (including
// NextIFD chains and SubIFDs tag 0x014A) via ReadAt without decoding pixels.
// It prefers the largest full-resolution IFD (NewSubfileType bit 0 clear) so
// multi-IFD DNG/RAW files report full sensor resolution rather than an IFD0
// preview thumbnail.
func ParseTIFFDimensions(ra io.ReaderAt, size int64) (width, height int, ok bool) {
	if ra == nil || size < 8 {
		return 0, 0, false
	}
	var hdr [16]byte
	n, _ := ra.ReadAt(hdr[:], 0)
	if n < 8 || !IsTIFFMagic(hdr[:n]) {
		return 0, 0, false
	}

	var bo binary.ByteOrder
	switch {
	case hdr[0] == 'I' && hdr[1] == 'I':
		bo = binary.LittleEndian
	case hdr[0] == 'M' && hdr[1] == 'M':
		bo = binary.BigEndian
	default:
		return 0, 0, false
	}

	version := bo.Uint16(hdr[2:4])
	var (
		bigTIFF  bool
		firstIFD uint64
	)
	switch version {
	case 42:
		firstIFD = uint64(bo.Uint32(hdr[4:8]))
	case 43:
		if n < 16 {
			return 0, 0, false
		}
		offSize := bo.Uint16(hdr[4:6])
		pad := bo.Uint16(hdr[6:8])
		if offSize != 8 || pad != 0 {
			return 0, 0, false
		}
		bigTIFF = true
		firstIFD = bo.Uint64(hdr[8:16])
	default:
		return 0, 0, false
	}

	queue := []uint64{firstIFD}
	visited := make(map[uint64]bool, 8)
	var (
		bestFullW, bestFullH int
		bestAnyW, bestAnyH   int
	)

	readAt := func(off uint64, length int) ([]byte, bool) {
		if length <= 0 || off > uint64(size) || uint64(length) > uint64(size)-off {
			return nil, false
		}
		buf := make([]byte, length)
		got, err := ra.ReadAt(buf, int64(off))
		if got < length || (err != nil && err != io.EOF) {
			return nil, false
		}
		return buf, true
	}

	for len(queue) > 0 && len(visited) < maxTIFFIFDs {
		ifdOff := queue[0]
		queue = queue[1:]
		if ifdOff < 8 || visited[ifdOff] || ifdOff >= uint64(size) {
			continue
		}
		visited[ifdOff] = true

		var (
			entryCount uint64
			entrySize  int
			entriesOff uint64
		)
		if bigTIFF {
			cntBuf, good := readAt(ifdOff, 8)
			if !good {
				continue
			}
			entryCount = bo.Uint64(cntBuf)
			entrySize = 20
			entriesOff = ifdOff + 8
		} else {
			cntBuf, good := readAt(ifdOff, 2)
			if !good {
				continue
			}
			entryCount = uint64(bo.Uint16(cntBuf))
			entrySize = 12
			entriesOff = ifdOff + 2
		}
		if entryCount == 0 {
			continue
		}
		scanEntries := min(entryCount, uint64(maxTIFFIFDEntries))
		tableLen := int(scanEntries) * entrySize
		nextOffSize := 4
		if bigTIFF {
			nextOffSize = 8
		}
		tableBuf, good := readAt(entriesOff, tableLen)
		if !good {
			continue
		}

		var (
			w, h           uint64
			subfileType    uint64
			hasSubfileType bool
			subIFDOffsets  []uint64
		)
		for i := 0; i < int(scanEntries); i++ {
			ent := tableBuf[i*entrySize : (i+1)*entrySize]
			tag := bo.Uint16(ent[0:2])
			typ := bo.Uint16(ent[2:4])
			var (
				count  uint64
				valBuf []byte
			)
			if bigTIFF {
				count = bo.Uint64(ent[4:12])
				valBuf = ent[12:20]
			} else {
				count = uint64(bo.Uint32(ent[4:8]))
				valBuf = ent[8:12]
			}

			switch tag {
			case 254: // NewSubfileType
				if v, ok := tiffInlineUint(bo, typ, count, valBuf); ok {
					subfileType = v
					hasSubfileType = true
				}
			case 256: // ImageWidth
				if v, ok := tiffInlineUint(bo, typ, count, valBuf); ok {
					w = v
				}
			case 257: // ImageLength
				if v, ok := tiffInlineUint(bo, typ, count, valBuf); ok {
					h = v
				}
			case 330: // SubIFDs (0x014A)
				subIFDOffsets = append(subIFDOffsets, tiffReadOffsetList(ra, size, bo, typ, count, valBuf, bigTIFF)...)
			}
		}

		if w > 0 && h > 0 && w <= maxImageDimension && h <= maxImageDimension {
			iw, ih := int(w), int(h)
			area := int64(iw) * int64(ih)
			if area > int64(bestAnyW)*int64(bestAnyH) {
				bestAnyW, bestAnyH = iw, ih
			}
			isReduced := hasSubfileType && (subfileType&1 != 0)
			if !isReduced && area > int64(bestFullW)*int64(bestFullH) {
				bestFullW, bestFullH = iw, ih
			}
		}

		for _, sub := range subIFDOffsets {
			if sub >= 8 && !visited[sub] && len(queue) < maxTIFFIFDs {
				queue = append(queue, sub)
			}
		}

		// Follow NextIFD pointer when all entries were scanned.
		if entryCount <= uint64(maxTIFFIFDEntries) {
			nextPtrOff := entriesOff + entryCount*uint64(entrySize)
			if nextBuf, ok := readAt(nextPtrOff, nextOffSize); ok {
				var nextIFD uint64
				if bigTIFF {
					nextIFD = bo.Uint64(nextBuf)
				} else {
					nextIFD = uint64(bo.Uint32(nextBuf))
				}
				if nextIFD >= 8 && !visited[nextIFD] && len(queue) < maxTIFFIFDs {
					queue = append(queue, nextIFD)
				}
			}
		}
	}

	if bestFullW > 0 && bestFullH > 0 {
		return bestFullW, bestFullH, true
	}
	if bestAnyW > 0 && bestAnyH > 0 {
		return bestAnyW, bestAnyH, true
	}
	return 0, 0, false
}

func tiffInlineUint(bo binary.ByteOrder, typ uint16, count uint64, valBuf []byte) (uint64, bool) {
	if count != 1 {
		return 0, false
	}
	switch typ {
	case 3: // SHORT (2 bytes)
		if len(valBuf) >= 2 {
			return uint64(bo.Uint16(valBuf[:2])), true
		}
	case 4, 13: // LONG / IFD (4 bytes)
		if len(valBuf) >= 4 {
			return uint64(bo.Uint32(valBuf[:4])), true
		}
	case 16, 18: // LONG8 / IFD8 (8 bytes, BigTIFF)
		if len(valBuf) >= 8 {
			return bo.Uint64(valBuf[:8]), true
		}
	}
	return 0, false
}

func tiffReadOffsetList(ra io.ReaderAt, size int64, bo binary.ByteOrder, typ uint16, count uint64, valBuf []byte, bigTIFF bool) []uint64 {
	if count == 0 || count > 16 {
		return nil
	}
	var elemSize int
	switch typ {
	case 4, 13: // LONG / IFD
		elemSize = 4
	case 16, 18: // LONG8 / IFD8
		elemSize = 8
	default:
		return nil
	}
	totalBytes := int(count) * elemSize
	var raw []byte
	if totalBytes <= len(valBuf) {
		raw = valBuf[:totalBytes]
	} else {
		var off uint64
		if bigTIFF {
			if len(valBuf) < 8 {
				return nil
			}
			off = bo.Uint64(valBuf[:8])
		} else {
			if len(valBuf) < 4 {
				return nil
			}
			off = uint64(bo.Uint32(valBuf[:4]))
		}
		if off < 8 || off > uint64(size) || uint64(totalBytes) > uint64(size)-off {
			return nil
		}
		raw = make([]byte, totalBytes)
		if got, err := ra.ReadAt(raw, int64(off)); got < totalBytes || (err != nil && err != io.EOF) {
			return nil
		}
	}
	out := make([]uint64, 0, count)
	for i := 0; i < int(count); i++ {
		if elemSize == 4 {
			out = append(out, uint64(bo.Uint32(raw[i*4:(i+1)*4])))
		} else {
			out = append(out, bo.Uint64(raw[i*8:(i+1)*8]))
		}
	}
	return out
}

// ParsePhotoArtifactDimensions extracts pixel dimensions from a denoised
// artifact header (.exr or .dng) without decoding full pixel buffers.
func ParsePhotoArtifactDimensions(suffix string, ra io.ReaderAt, size int64) (width, height int, ok bool) {
	switch strings.ToLower(filepath.Ext(suffix)) {
	case ".exr":
		return ParseEXRDimensions(ra, size)
	case ".dng":
		return ParseTIFFDimensions(ra, size)
	default:
		return 0, 0, false
	}
}

// DimensionsMatchFullSize reports whether denoised output dimensions (outW, outH)
// match full-size source dimensions (srcW, srcH), allowing exact 90-degree
// orientation transposition while rejecting any reduced-resolution output.
// When source dimensions are unknown (<= 0), any positive output dimensions pass.
func DimensionsMatchFullSize(outW, outH, srcW, srcH int) bool {
	if outW <= 0 || outH <= 0 {
		return false
	}
	if srcW <= 0 || srcH <= 0 {
		return true
	}
	return (outW == srcW && outH == srcH) || (outW == srcH && outH == srcW)
}
