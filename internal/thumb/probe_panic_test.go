package thumb

import (
	"bytes"
	"encoding/binary"
	"image"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// A decoder panic while probing one file must not crash the library scan,
// which probes every file on the caller's goroutine.
func TestProbeImageHeaderSurvivesDecoderPanic(t *testing.T) {
	image.RegisterFormat("panicking-test-format", "PANICZZ!",
		func(io.Reader) (image.Image, error) { panic("decoder bug") },
		func(io.Reader) (image.Config, error) { panic("decoder bug") })

	path := filepath.Join(t.TempDir(), "hostile.jpg")
	if err := os.WriteFile(path, []byte("PANICZZ! hdrgm:Version"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, h, gain := ProbeImageHeader(path)
	if w != 0 || h != 0 || !gain {
		t.Fatalf("ProbeImageHeader = %d,%d,%v; want 0,0,true", w, h, gain)
	}
	probe := ProbeAsset(path)
	if probe.Width != 0 || probe.Height != 0 || !probe.HasGainMap || len(probe.SourcePrefix) == 0 {
		t.Fatalf("ProbeAsset = %+v; want 0,0,true and non-empty prefix", probe)
	}
}

type countingSparseTIFFReader struct {
	size      int64
	ifdOffset int64
	ifdBytes  []byte
	bytesRead int64
}

func (c *countingSparseTIFFReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= c.size {
		return 0, io.EOF
	}
	n := len(p)
	if off+int64(n) > c.size {
		n = int(c.size - off)
	}
	clear(p[:n])
	// Copy IFD0 window if overlapping.
	if off < c.ifdOffset+int64(len(c.ifdBytes)) && off+int64(n) > c.ifdOffset {
		start := max(off, c.ifdOffset)
		end := min(off+int64(n), c.ifdOffset+int64(len(c.ifdBytes)))
		copy(p[start-off:end-off], c.ifdBytes[start-c.ifdOffset:end-c.ifdOffset])
	}
	c.bytesRead += int64(n)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// TestDecodeConfigWithPrefixUsesReaderAtOnFarTIFFIFD proves that probing a
// large TIFF/RAW file whose IFD0 sits tens of MiB into the file does NOT
// sequentially read the intermediate tens of MiB (avoiding tiff.buffer OOM/SMB stalls).
func TestDecodeConfigWithPrefixUsesReaderAtOnFarTIFFIFD(t *testing.T) {
	const ifdOff = 32 << 20 // 32 MiB
	var ifd bytes.Buffer
	writeU16 := func(v uint16) { _ = binary.Write(&ifd, binary.LittleEndian, v) }
	writeU32 := func(v uint32) { _ = binary.Write(&ifd, binary.LittleEndian, v) }
	// 5 sorted tags: ImageWidth(256)=4000, ImageLength(257)=3000, BitsPerSample(258)=8,
	// Compression(259)=1, PhotometricInterpretation(262)=1 (BlackIsZero).
	writeU16(5)
	for _, e := range []struct {
		tag, typ uint16
		cnt, val uint32
	}{
		{256, 4, 1, 4000},
		{257, 4, 1, 3000},
		{258, 3, 1, 8},
		{259, 3, 1, 1},
		{262, 3, 1, 1},
	} {
		writeU16(e.tag)
		writeU16(e.typ)
		writeU32(e.cnt)
		writeU32(e.val)
	}
	writeU32(0)

	prefix := make([]byte, 64*1024)
	copy(prefix[:4], []byte{'I', 'I', 0x2A, 0x00})
	binary.LittleEndian.PutUint32(prefix[4:8], uint32(ifdOff))

	sparse := &countingSparseTIFFReader{
		size:      ifdOff + int64(ifd.Len()),
		ifdOffset: ifdOff,
		ifdBytes:  ifd.Bytes(),
	}
	w, h := decodeConfigWithPrefix(prefix, bytes.NewReader(nil), sparse)
	if w != 4000 || h != 3000 {
		t.Fatalf("decodeConfigWithPrefix = (%d,%d), want (4000,3000)", w, h)
	}
	if sparse.bytesRead > 64*1024 {
		t.Fatalf("read %d bytes beyond prefix for far TIFF IFD0, expected <= 64 KiB", sparse.bytesRead)
	}
}
