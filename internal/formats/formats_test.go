package formats

import "testing"

func TestSupportedFormatsAndExclusions(t *testing.T) {
	supported := []string{
		"photo.jpg", "PHOTO.JPEG", "a.png", "b.webp", "c.avif", "d.jxl",
		"e.heic", "f.heif", "g.hif", "h.tif", "i.tiff", "j.exr",
		// All 20 camera RAW extensions
		"r1.cr2", "r2.cr3", "r3.nef", "r4.nrw", "r5.arw", "r6.dng", "r7.orf",
		"r8.rw2", "r9.pef", "r10.raf", "r11.crw", "r12.rwl", "r13.srw", "r14.kdc",
		"r15.dcr", "r16.mrw", "r17.3fr", "r18.fff", "r19.iiq", "r20.x3f",
	}
	for _, f := range supported {
		if !IsSupportedFile(f) {
			t.Errorf("expected %q to be supported", f)
		}
		if MIME(f) == "application/octet-stream" {
			t.Errorf("expected known MIME for %q", f)
		}
	}

	rawCount := 0
	wantNonRAW := map[string]string{
		"photo.jpg":  "jpeg",
		"PHOTO.JPEG": "jpeg",
		"a.png":      "png",
		"b.webp":     "image",
		"c.avif":     "image",
		"d.jxl":      "image",
		"e.heic":     "image",
		"f.heif":     "image",
		"g.hif":      "image",
		"h.tif":      "image",
		"i.tiff":     "image",
		"j.exr":      "exr",
	}
	for _, f := range supported {
		if IsRAW(f) {
			rawCount++
			if Kind(f) != "raw" {
				t.Errorf("expected Kind(%q)=raw, got %q", f, Kind(f))
			}
			if AssetKind(f, true) != "raw" {
				t.Errorf("expected AssetKind(%q, true)=raw, got %q", f, AssetKind(f, true))
			}
		} else {
			want := wantNonRAW[f]
			if Kind(f) != want {
				t.Errorf("expected Kind(%q)=%q, got %q", f, want, Kind(f))
			}
			if AssetKind(f, false) != want {
				t.Errorf("expected AssetKind(%q, false)=%q, got %q", f, want, AssetKind(f, false))
			}
			if AssetKind(f, true) != "ultrahdr" {
				t.Errorf("expected AssetKind(%q, true)=ultrahdr, got %q", f, AssetKind(f, true))
			}
		}
	}
	if rawCount != 20 {
		t.Fatalf("expected 20 RAW formats, got %d", rawCount)
	}

	excluded := []string{
		"._IMG_0001.JPG",
		"._DSC0001.ARW",
		".DS_Store",
		".hdrtoys",
		".hidden.jpg",
		"notes.txt",
		"IMG_0001.ARW.edits",
		"movie.mp4",
		"Thumbs.db",
		"thumbs.db",
	}
	for _, f := range excluded {
		if IsSupportedFile(f) {
			t.Errorf("expected %q to be excluded", f)
		}
	}
}

func TestUppercaseAndMixedCaseExtensionsAndWindowsExclusions(t *testing.T) {
	cases := []struct {
		name string
		raw  bool
		kind string
	}{
		{"DSC0001.ARW", true, "raw"},
		{"IMG_0001.CR3", true, "raw"},
		{"IMG_0001.CR2", true, "raw"},
		{"L1000001.DNG", true, "raw"},
		{"DSC_0001.NEF", true, "raw"},
		{"DSCF0001.RAF", true, "raw"},
		{"P1000001.ORF", true, "raw"},
		{"P1000001.RW2", true, "raw"},
		{"IMG_0001.HIF", false, "image"},
		{"IMG_0001.HEIC", false, "image"},
		{"IMG_0001.JPG", false, "jpeg"},
		{"IMG_0001.Jpg", false, "jpeg"},
		{"IMG_0001.AvIf", false, "image"},
		{"IMG_0001.ExR", false, "exr"},
	}
	for _, tc := range cases {
		if !IsSupportedFile(tc.name) {
			t.Errorf("IsSupportedFile(%q) = false, want true", tc.name)
		}
		if IsRAW(tc.name) != tc.raw {
			t.Errorf("IsRAW(%q) = %v, want %v", tc.name, !tc.raw, tc.raw)
		}
		if Kind(tc.name) != tc.kind {
			t.Errorf("Kind(%q) = %q, want %q", tc.name, Kind(tc.name), tc.kind)
		}
		if MIME(tc.name) == "application/octet-stream" {
			t.Errorf("MIME(%q) returned octet-stream", tc.name)
		}
	}

	for _, skip := range []string{
		"$RECYCLE.BIN",
		"$recycle.bin",
		"System Volume Information",
		"system volume information",
		"Recovery",
		"Config.Msi",
		"Thumbs.db",
		"THUMBS.DB",
		".hdrtoys",
		"._DSC0001.ARW",
	} {
		if !ShouldSkipName(skip) {
			t.Errorf("ShouldSkipName(%q) = false, want true", skip)
		}
	}
	if ShouldSkipName("DCIM") || ShouldSkipName("vancouver, mtv, thanksgiving 2026") {
		t.Errorf("ShouldSkipName skipped normal photo folder")
	}
}

func TestJPEGMagic(t *testing.T) {
	if !IsJPEGMagic([]byte{0xFF, 0xD8, 0xFF, 0xE0}) {
		t.Fatal("expected valid JPEG magic")
	}
	if IsJPEGMagic([]byte{0x89, 0x50, 0x4E, 0x47}) {
		t.Fatal("PNG must not match JPEG magic")
	}
	if IsJPEGMagic([]byte{0xFF, 0xD8}) {
		t.Fatal("truncated bytes must not match JPEG magic")
	}
}

func TestPNGMagic(t *testing.T) {
	if !IsPNGMagic([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n', 0x00}) {
		t.Fatal("expected valid PNG magic")
	}
	if IsPNGMagic([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F'}) {
		t.Fatal("JPEG must not match PNG magic")
	}
	if IsPNGMagic([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A}) {
		t.Fatal("truncated PNG signature must not match")
	}
	if IsPNGMagic(nil) {
		t.Fatal("empty slice must not match PNG magic")
	}
}

// An editor that keeps its artifacts beside the photos writes the edited
// preview as "<photo>.edit_thumbnail.jpg". It is a derived preview of another
// asset, never a photo of its own.
func TestEditThumbnailBesidePhotoIsNotAnAsset(t *testing.T) {
	for _, name := range []string{"IMG_0001.JPG.edit_thumbnail.jpg", "IMG_0001.ARW.EDIT_THUMBNAIL.JPG", "DCIM/a.jpg.edit_thumbnail.jpg"} {
		if IsSupportedFile(name) {
			t.Errorf("%q is an edited-preview artifact but was accepted as a photo", name)
		}
	}
	// With nothing before the suffix there is no source photo, so it is an
	// ordinary file.
	for _, name := range []string{".edit_thumbnail.jpg.png", "edit_thumbnail.jpg", "IMG_0001.JPG"} {
		if got, want := IsSupportedFile(name), name != ".edit_thumbnail.jpg.png"; got != want {
			t.Errorf("IsSupportedFile(%q) = %v, want %v", name, got, want)
		}
	}
}

// Auxiliary channel sidecars (such as "<photo>.depth.jpg" or "<photo>.depth.png")
// may sit beside photos in read-only colocated layouts; they carry an image
// extension but are derived channels of another asset, never standalone photos.
func TestAuxChannelBesidePhotoIsNotAnAsset(t *testing.T) {
	if suffix, ok := AuxChannelSuffix("depth"); !ok || suffix != ".depth.png" {
		t.Fatalf("AuxChannelSuffix(depth) = (%q, %v), want (.depth.png, true)", suffix, ok)
	}
	if suffix, ok := AuxChannelSuffix("unknown"); ok || suffix != "" {
		t.Fatalf("AuxChannelSuffix(unknown) = (%q, %v), want (\"\", false)", suffix, ok)
	}

	suffixes, ok := AuxChannelSuffixes("depth")
	if !ok || len(suffixes) != 2 || suffixes[0] != ".depth.jpg" || suffixes[1] != ".depth.png" {
		t.Fatalf("AuxChannelSuffixes(depth) = (%v, %v), want ([.depth.jpg .depth.png], true)", suffixes, ok)
	}
	suffixes[0] = "mutated"
	if again, _ := AuxChannelSuffixes("depth"); again[0] != ".depth.jpg" {
		t.Fatalf("AuxChannelSuffixes returned aliased slice: %v", again)
	}

	for _, tc := range []struct {
		channel, format, want string
		ok                    bool
	}{
		{"depth", "jpg", ".depth.jpg", true},
		{"depth", "jpeg", ".depth.jpg", true},
		{"depth", "image/jpeg", ".depth.jpg", true},
		{"depth", "png", ".depth.png", true},
		{"depth", "image/png", ".depth.png", true},
		{"depth", "webp", "", false},
		{"unknown", "jpg", "", false},
	} {
		got, gotOK := AuxChannelSuffixForFormat(tc.channel, tc.format)
		if got != tc.want || gotOK != tc.ok {
			t.Errorf("AuxChannelSuffixForFormat(%q, %q) = (%q, %v), want (%q, %v)", tc.channel, tc.format, got, gotOK, tc.want, tc.ok)
		}
	}

	if s, ct, ok := AuxChannelSuffixForData("depth", []byte{0xFF, 0xD8, 0xFF, 0xE0}); !ok || s != ".depth.jpg" || ct != "image/jpeg" {
		t.Fatalf("AuxChannelSuffixForData(JPEG) = (%q, %q, %v)", s, ct, ok)
	}
	if s, ct, ok := AuxChannelSuffixForData("depth", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}); !ok || s != ".depth.png" || ct != "image/png" {
		t.Fatalf("AuxChannelSuffixForData(PNG) = (%q, %q, %v)", s, ct, ok)
	}
	if _, _, ok := AuxChannelSuffixForData("depth", []byte("RIFF\x00\x00\x00\x00WEBP")); ok {
		t.Fatalf("AuxChannelSuffixForData accepted WebP")
	}

	for _, name := range []string{
		"IMG_0001.JPG.depth.jpg",
		"IMG_0001.ARW.DEPTH.JPG",
		"DCIM/a.jpg.depth.jpg",
		"IMG_0001.JPG.depth.png",
		"IMG_0001.ARW.DEPTH.PNG",
		"DCIM/a.jpg.depth.png",
	} {
		if !IsAuxChannelName(name) {
			t.Errorf("IsAuxChannelName(%q) = false, want true", name)
		}
		if IsSupportedFile(name) {
			t.Errorf("%q is an auxiliary channel sidecar but was accepted as a photo", name)
		}
	}

	for _, name := range []string{
		"depth.jpg",
		"depth.png",
		"Holiday.depth.jpg",
		"Holiday.depth.png",
		"scene.depth.jpg",
		"scene.depth.png",
		"photo.png",
		"my.photo.jpg",
		"my.photo.png",
		"IMG_0001.JPG",
	} {
		if IsAuxChannelName(name) {
			t.Errorf("IsAuxChannelName(%q) = true, want false", name)
		}
		if !IsSupportedFile(name) {
			t.Errorf("IsSupportedFile(%q) = false, want true", name)
		}
	}
	for _, hidden := range []string{".depth.jpg", ".depth.png"} {
		if IsSupportedFile(hidden) {
			t.Errorf("IsSupportedFile(%q) = true, want false", hidden)
		}
	}
}
