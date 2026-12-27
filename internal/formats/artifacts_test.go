package formats

import "testing"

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
	artifacts := []string{
		"IMG_0001.ARW.denoised.dng",
		"IMG_0001.ARW.DENOISED.DNG",
		"IMG_0001.ARW.denoised.exr",
		"DCIM/DSC0100.ARW.denoised.exr",
		"IMG_0001.JPG.depth.png",
		"IMG_0001.JPG.depth.jpg",
		"IMG_0001.JPG.edit_thumbnail.jpg",
		"IMG_0001.JPG.mask.png",
		"IMG_0001.JPG.mask.jpg",
		"IMG_0001.JPG.mask.subject.png",
		"IMG_0001.JPG.mask.sky-1_a.jpg",
	}
	for _, name := range artifacts {
		if !IsPhotoArtifactName(name) {
			t.Errorf("IsPhotoArtifactName(%q) = false, want true", name)
		}
		if IsSupportedFile(name) {
			t.Errorf("IsSupportedFile(%q) = true, want false (derived artifact)", name)
		}
	}

	photos := []string{
		"IMG_0001.ARW",
		"IMG_0001.DNG",
		"denoised.dng",
		"denoised.exr",
		"mask.png",
		"mask.jpg",
		"scene.exr",
		"portrait.jpg",
	}
	for _, name := range photos {
		if IsPhotoArtifactName(name) {
			t.Errorf("IsPhotoArtifactName(%q) = true, want false for normal photo", name)
		}
		if !IsSupportedFile(name) {
			t.Errorf("IsSupportedFile(%q) = false, want true for normal photo", name)
		}
	}
}
