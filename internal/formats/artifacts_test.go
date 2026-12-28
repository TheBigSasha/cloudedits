package formats

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestArtifactMagicValidators(t *testing.T) {
	if !IsTIFFMagic([]byte{'I', 'I', 0x2A, 0x00, 0x08, 0x00}) {
		t.Fatal("expected little-endian TIFF/DNG magic to match")
	}
	if !IsTIFFMagic([]byte{'M', 'M', 0x00, 0x2A, 0x00, 0x08}) {
		t.Fatal("expected big-endian TIFF/DNG magic to match")
	}
	if !IsTIFFMagic([]byte{'I', 'I', 0x2B, 0x00}) {
		t.Fatal("expected BigTIFF magic to match")
	}
	if IsTIFFMagic([]byte{0xFF, 0xD8, 0xFF, 0xE0}) || IsTIFFMagic([]byte{'I', 'I', 0x2A}) {
		t.Fatal("non-TIFF/truncated bytes must not match TIFF magic")
	}

	if !IsEXRMagic([]byte{0x76, 0x2F, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00}) {
		t.Fatal("expected OpenEXR magic to match")
	}
	if IsEXRMagic([]byte{0x76, 0x2F, 0x31}) || IsEXRMagic([]byte("not an exr")) {
		t.Fatal("non-EXR bytes must not match EXR magic")
	}

	valid3D := []byte("# Sample 3D LUT\nTITLE \"Warm\"\nLUT_3D_SIZE 2\n0.0 0.0 0.0\n1.0 0.0 0.0\n")
	if !IsCubeLUT(valid3D) {
		t.Fatal("expected valid 3D .cube LUT to pass")
	}
	valid1D := []byte("LUT_1D_SIZE 2\n0.0 0.0 0.0\n1.0 1.0 1.0\n")
	if !IsCubeLUT(valid1D) {
		t.Fatal("expected valid 1D .cube LUT to pass")
	}
	for _, bad := range [][]byte{
		nil,
		[]byte("just some text\n0.0 0.0 0.0\n"),
		[]byte("LUT_3D_SIZE 2\n"),
		[]byte("LUT_3D_SIZE 1\n0 0 0\n"),
		[]byte("LUT_3D_SIZE 999\n0 0 0\n"),
		append([]byte("LUT_3D_SIZE 2\n0 0 0\n"), 0x00),
		{0xFF, 0xD8, 0xFF, 0xE0},
	} {
		if IsCubeLUT(bad) {
			t.Errorf("IsCubeLUT(%q) = true, want false", bad)
		}
	}
}

func TestParsePhotoArtifactKey(t *testing.T) {
	valid := []struct {
		key      string
		family   string
		explicit string
		maskID   string
	}{
		{"depth", ArtifactFamilyDepth, "", ""},
		{"depth.jpg", ArtifactFamilyDepth, "jpg", ""},
		{"depth.png", ArtifactFamilyDepth, "png", ""},
		{"denoised", ArtifactFamilyDenoised, "", ""},
		{"denoised.dng", ArtifactFamilyDenoised, "dng", ""},
		{"denoised.exr", ArtifactFamilyDenoised, "exr", ""},
		{"edit_thumbnail", ArtifactFamilyEditThumbnail, "jpg", ""},
		{"edit_thumbnail.jpg", ArtifactFamilyEditThumbnail, "jpg", ""},
		{"mask", ArtifactFamilyMask, "", ""},
		{"mask.png", ArtifactFamilyMask, "png", ""},
		{"mask.jpg", ArtifactFamilyMask, "jpg", ""},
		{"mask.subject", ArtifactFamilyMask, "", "subject"},
		{"mask.sky_01.png", ArtifactFamilyMask, "png", "sky_01"},
		{"mask.brush-2.jpg", ArtifactFamilyMask, "jpg", "brush-2"},
	}
	for _, tc := range valid {
		spec, ok := ParsePhotoArtifactKey(tc.key)
		if !ok {
			t.Fatalf("ParsePhotoArtifactKey(%q) failed", tc.key)
		}
		if spec.Family != tc.family || spec.ExplicitFormat != tc.explicit || spec.MaskID != tc.maskID {
			t.Errorf("ParsePhotoArtifactKey(%q) = %+v, want family=%q explicit=%q maskID=%q", tc.key, spec, tc.family, tc.explicit, tc.maskID)
		}
	}

	invalid := []string{
		"", ".", "..", "../depth.png", "depth/png", "depth\\png",
		"edits", "depth.webp", "denoised.jpg", "denoised.png",
		"edit_thumbnail.png", "mask..png", "mask.UPPER.png",
		"mask.a.b.png", "mask.foo.webp", "original", "photo.arw",
		"mask.-bad.png",
	}
	for _, key := range invalid {
		if spec, ok := ParsePhotoArtifactKey(key); ok {
			t.Errorf("ParsePhotoArtifactKey(%q) unexpectedly succeeded: %+v", key, spec)
		}
	}
}

func TestPhotoArtifactScannerExclusion(t *testing.T) {
	artifacts := []struct {
		name       string
		wantSource string
	}{
		{"IMG_0001.ARW.denoised.dng", "IMG_0001.ARW"},
		{"IMG_0001.ARW.DENOISED.DNG", "IMG_0001.ARW"},
		{"IMG_0001.ARW.denoised.exr", "IMG_0001.ARW"},
		{"DCIM/DSC0100.ARW.denoised.exr", "DSC0100.ARW"},
		{"IMG_0001.JPG.depth.png", "IMG_0001.JPG"},
		{"IMG_0001.JPG.depth.jpg", "IMG_0001.JPG"},
		{"IMG_0001.JPG.edit_thumbnail.jpg", "IMG_0001.JPG"},
		{"IMG_0001.JPG.mask.png", "IMG_0001.JPG"},
		{"IMG_0001.JPG.mask.jpg", "IMG_0001.JPG"},
		{"IMG_0001.JPG.mask.subject.png", "IMG_0001.JPG"},
		{"IMG_0001.JPG.mask.sky-1_a.jpg", "IMG_0001.JPG"},
	}
	for _, tc := range artifacts {
		src, _, ok := PhotoArtifactSourceName(tc.name)
		if !ok || src != tc.wantSource {
			t.Errorf("PhotoArtifactSourceName(%q) = (%q, %v), want (%q, true)", tc.name, src, ok, tc.wantSource)
		}
		if !IsPhotoArtifactName(tc.name) {
			t.Errorf("IsPhotoArtifactName(%q) = false, want true", tc.name)
		}
	}

	// Standalone user photos whose names happen to end in .denoised.dng or
	// .mask.jpg MUST remain supported photos and never be classified as
	// derived artifacts of another photo.
	photos := []string{
		"IMG_0001.ARW",
		"IMG_0001.DNG",
		"denoised.dng",
		"denoised.exr",
		"mask.png",
		"mask.jpg",
		"scene.exr",
		"portrait.jpg",
		"Holiday.denoised.dng",
		"Holiday.depth.jpg",
		"Holiday.depth.png",
		"Holiday.edit_thumbnail.jpg",
		"Costume.mask.jpg",
		"IMG_0002.mask.party.jpg",
		"Portrait.denoised.exr",
		"Layer.mask.png",
	}
	for _, name := range photos {
		if IsPhotoArtifactName(name) {
			t.Errorf("IsPhotoArtifactName(%q) = true, want false for standalone user photo", name)
		}
		if !IsSupportedFile(name) {
			t.Errorf("IsSupportedFile(%q) = false, want true for standalone user photo", name)
		}
	}
}

func buildTestEXR(w, h, xMin, yMin int32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x76, 0x2F, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00})
	buf.WriteString("dataWindow\x00box2i\x00")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, xMin)
	_ = binary.Write(&buf, binary.LittleEndian, yMin)
	_ = binary.Write(&buf, binary.LittleEndian, xMin+w-1)
	_ = binary.Write(&buf, binary.LittleEndian, yMin+h-1)
	buf.WriteByte(0)
	return buf.Bytes()
}

func buildTestTIFF(bo binary.ByteOrder, w, h uint32) []byte {
	var buf bytes.Buffer
	if bo == binary.LittleEndian {
		buf.Write([]byte{'I', 'I'})
	} else {
		buf.Write([]byte{'M', 'M'})
	}
	_ = binary.Write(&buf, bo, uint16(42))
	_ = binary.Write(&buf, bo, uint32(8))
	_ = binary.Write(&buf, bo, uint16(2))
	// ImageWidth (256)
	_ = binary.Write(&buf, bo, uint16(256))
	_ = binary.Write(&buf, bo, uint16(4))
	_ = binary.Write(&buf, bo, uint32(1))
	_ = binary.Write(&buf, bo, w)
	// ImageLength (257)
	_ = binary.Write(&buf, bo, uint16(257))
	_ = binary.Write(&buf, bo, uint16(4))
	_ = binary.Write(&buf, bo, uint32(1))
	_ = binary.Write(&buf, bo, h)
	// NextIFD = 0
	_ = binary.Write(&buf, bo, uint32(0))
	return buf.Bytes()
}

func TestParseEXRAndTIFFDimensions(t *testing.T) {
	exr1 := buildTestEXR(800, 600, 0, 0)
	if w, h, ok := ParseEXRDimensions(bytes.NewReader(exr1), int64(len(exr1))); !ok || w != 800 || h != 600 {
		t.Fatalf("ParseEXRDimensions(800x600) = (%d,%d,%v)", w, h, ok)
	}
	exrOffset := buildTestEXR(1200, 800, 10, 20)
	if w, h, ok := ParseEXRDimensions(bytes.NewReader(exrOffset), int64(len(exrOffset))); !ok || w != 1200 || h != 800 {
		t.Fatalf("ParseEXRDimensions(offset) = (%d,%d,%v)", w, h, ok)
	}
	badEXR := []byte{0x76, 0x2F, 0x31, 0x01, 0x02, 0x00, 0x00, 0x00, 0x00}
	if w, h, ok := ParseEXRDimensions(bytes.NewReader(badEXR), int64(len(badEXR))); ok {
		t.Fatalf("ParseEXRDimensions(no dataWindow) unexpectedly succeeded: %dx%d", w, h)
	}

	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		tif := buildTestTIFF(bo, 4000, 3000)
		if w, h, ok := ParseTIFFDimensions(bytes.NewReader(tif), int64(len(tif))); !ok || w != 4000 || h != 3000 {
			t.Fatalf("ParseTIFFDimensions(%v) = (%d,%d,%v)", bo, w, h, ok)
		}
	}

	// Multi-IFD DNG: IFD0 is 160x120 thumbnail (NewSubfileType=1), SubIFD0 is 6000x4000 full-res (NewSubfileType=0).
	var dng bytes.Buffer
	dng.Write([]byte{'I', 'I'})
	_ = binary.Write(&dng, binary.LittleEndian, uint16(42))
	_ = binary.Write(&dng, binary.LittleEndian, uint32(8))
	// IFD0 at offset 8: 4 entries (2 + 4*12 + 4 = 54 bytes -> SubIFD starts at 62).
	subIFDOff := uint32(8 + 2 + 4*12 + 4)
	_ = binary.Write(&dng, binary.LittleEndian, uint16(4))
	writeEntry := func(tag, typ uint16, cnt, val uint32) {
		_ = binary.Write(&dng, binary.LittleEndian, tag)
		_ = binary.Write(&dng, binary.LittleEndian, typ)
		_ = binary.Write(&dng, binary.LittleEndian, cnt)
		_ = binary.Write(&dng, binary.LittleEndian, val)
	}
	writeEntry(254, 4, 1, 1)         // NewSubfileType = reduced preview
	writeEntry(256, 4, 1, 160)       // ImageWidth = 160
	writeEntry(257, 4, 1, 120)       // ImageLength = 120
	writeEntry(330, 4, 1, subIFDOff) // SubIFDs
	_ = binary.Write(&dng, binary.LittleEndian, uint32(0))
	// SubIFD0 at offset 62: 3 entries
	_ = binary.Write(&dng, binary.LittleEndian, uint16(3))
	writeEntry(254, 4, 1, 0)    // NewSubfileType = full resolution
	writeEntry(256, 4, 1, 6000) // ImageWidth = 6000
	writeEntry(257, 4, 1, 4000) // ImageLength = 4000
	_ = binary.Write(&dng, binary.LittleEndian, uint32(0))

	dngBytes := dng.Bytes()
	// A truncated DNG can have a readable thumbnail but no usable full-resolution IFD.
	preview := dngBytes[:subIFDOff]
	if w, h, ok := ParseTIFFDimensions(bytes.NewReader(preview), int64(len(preview))); ok {
		t.Fatalf("accepted reduced-only IFD as full size: %dx%d", w, h)
	}
	if w, h, ok := ParseTIFFDimensions(bytes.NewReader(dngBytes), int64(len(dngBytes))); !ok || w != 6000 || h != 4000 {
		t.Fatalf("ParseTIFFDimensions(multi-IFD DNG) = (%d,%d,%v), want (6000,4000,true)", w, h, ok)
	}

	// DimensionsMatchFullSize checks: exact/transposed match, reduced/zero/unknown rejected.
	if !DimensionsMatchFullSize(800, 600, 800, 600) || !DimensionsMatchFullSize(600, 800, 800, 600) {
		t.Fatal("exact and transposed full-size dimensions must match")
	}
	if DimensionsMatchFullSize(400, 300, 800, 600) || DimensionsMatchFullSize(799, 600, 800, 600) || DimensionsMatchFullSize(0, 0, 800, 600) {
		t.Fatal("reduced or zero dimensions must be rejected")
	}
	if DimensionsMatchFullSize(16, 9, 0, 0) || DimensionsMatchFullSize(800, 600, 0, 600) || DimensionsMatchFullSize(800, 600, 800, 0) {
		t.Fatal("unknown source dimensions must be rejected")
	}
}
