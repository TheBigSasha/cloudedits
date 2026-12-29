package formats

import (
	"bufio"
	"bytes"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	ArtifactFamilyDepth         = "depth"
	ArtifactFamilyDenoised      = "denoised"
	ArtifactFamilyEditThumbnail = "edit_thumbnail"
	ArtifactFamilyMask          = "mask"

	CubeContentType = "text/plain; charset=utf-8"
)

var (
	maskIDPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// PhotoArtifactSpec describes a validated per-photo derived artifact key.
type PhotoArtifactSpec struct {
	// Key is the canonical URL/API artifact key (e.g. "depth", "depth.png",
	// "denoised.exr", "edit_thumbnail.jpg", "mask.subject.png").
	Key string
	// Family is one of "depth", "denoised", "edit_thumbnail", or "mask".
	Family string
	// MaskID is the optional named mask identifier for "mask.<id>" keys.
	MaskID string
	// ExplicitFormat is non-empty when the key pins a single format ("jpg",
	// "png", "dng", "exr"); empty means the family selects format by payload
	// magic bytes on write and newest sibling on read.
	ExplicitFormat string
	// Suffixes lists the allowed on-disk filename suffixes in preference order.
	Suffixes []string
	// AllFamilySuffixes lists every sibling suffix in the same artifact slot
	// so switching formats (e.g. .depth.png -> .depth.jpg) cleans up stale siblings.
	AllFamilySuffixes []string
}

// IsValidSHA256Hex reports whether s is a 64-character lowercase hex SHA-256 digest.
func IsValidSHA256Hex(s string) bool {
	return sha256HexPattern.MatchString(s)
}

// IsTIFFMagic reports whether data starts with a valid TIFF/DNG header
// (little-endian II* / BigTIFF II+ or big-endian MM* / BigTIFF MM+).
func IsTIFFMagic(data []byte) bool {
	if len(data) < 4 {
		return false
	}
	if data[0] == 'I' && data[1] == 'I' && ((data[2] == 0x2A && data[3] == 0x00) || (data[2] == 0x2B && data[3] == 0x00)) {
		return true
	}
	if data[0] == 'M' && data[1] == 'M' && ((data[2] == 0x00 && data[3] == 0x2A) || (data[2] == 0x00 && data[3] == 0x2B)) {
		return true
	}
	return false
}

// IsEXRMagic reports whether data starts with the 4-byte OpenEXR magic
// (0x76, 0x2f, 0x31, 0x01).
func IsEXRMagic(data []byte) bool {
	return len(data) >= 4 && data[0] == 0x76 && data[1] == 0x2F && data[2] == 0x31 && data[3] == 0x01
}

// IsCubeLUT reports whether data is a syntactically valid Adobe/Iridas .cube
// 1D or 3D LUT text file (valid UTF-8, no NUL bytes, valid LUT_3D_SIZE or
// LUT_1D_SIZE header directive, and at least one numeric RGB triplet line).
func IsCubeLUT(data []byte) bool {
	if len(data) == 0 || bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return false
	}
	// Strip optional UTF-8 BOM.
	body := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	scanner := bufio.NewScanner(bytes.NewReader(body))
	scanner.Buffer(make([]byte, 4096), 256*1024)
	hasSize := false
	hasTriplet := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "LUT_3D_SIZE":
			if len(fields) != 2 {
				return false
			}
			n, err := strconv.Atoi(fields[1])
			if err != nil || n < 2 || n > 256 {
				return false
			}
			hasSize = true
		case "LUT_1D_SIZE":
			if len(fields) != 2 {
				return false
			}
			n, err := strconv.Atoi(fields[1])
			if err != nil || n < 2 || n > 65536 {
				return false
			}
			hasSize = true
		default:
			if len(fields) == 3 {
				if _, err0 := strconv.ParseFloat(fields[0], 64); err0 == nil {
					if _, err1 := strconv.ParseFloat(fields[1], 64); err1 == nil {
						if _, err2 := strconv.ParseFloat(fields[2], 64); err2 == nil {
							hasTriplet = true
						}
					}
				}
			}
		}
		if hasSize && hasTriplet {
			return true
		}
	}
	return hasSize && hasTriplet
}

// ParsePhotoArtifactKey validates key against the strict typed per-photo
// artifact registry. It rejects path separators, traversal segments, unknown
// extensions, and arbitrary filenames.
func ParsePhotoArtifactKey(key string) (PhotoArtifactSpec, bool) {
	if key == "" || strings.ContainsAny(key, "/\\\x00") {
		return PhotoArtifactSpec{}, false
	}
	switch key {
	case "depth":
		return PhotoArtifactSpec{
			Key:               "depth",
			Family:            ArtifactFamilyDepth,
			Suffixes:          []string{".depth.jpg", ".depth.png"},
			AllFamilySuffixes: []string{".depth.jpg", ".depth.png"},
		}, true
	case "depth.jpg":
		return PhotoArtifactSpec{
			Key:               "depth.jpg",
			Family:            ArtifactFamilyDepth,
			ExplicitFormat:    "jpg",
			Suffixes:          []string{".depth.jpg"},
			AllFamilySuffixes: []string{".depth.jpg", ".depth.png"},
		}, true
	case "depth.png":
		return PhotoArtifactSpec{
			Key:               "depth.png",
			Family:            ArtifactFamilyDepth,
			ExplicitFormat:    "png",
			Suffixes:          []string{".depth.png"},
			AllFamilySuffixes: []string{".depth.jpg", ".depth.png"},
		}, true
	case "denoised":
		return PhotoArtifactSpec{
			Key:               "denoised",
			Family:            ArtifactFamilyDenoised,
			Suffixes:          []string{".denoised.exr", ".denoised.dng"},
			AllFamilySuffixes: []string{".denoised.exr", ".denoised.dng"},
		}, true
	case "denoised.dng":
		return PhotoArtifactSpec{
			Key:               "denoised.dng",
			Family:            ArtifactFamilyDenoised,
			ExplicitFormat:    "dng",
			Suffixes:          []string{".denoised.dng"},
			AllFamilySuffixes: []string{".denoised.exr", ".denoised.dng"},
		}, true
	case "denoised.exr":
		return PhotoArtifactSpec{
			Key:               "denoised.exr",
			Family:            ArtifactFamilyDenoised,
			ExplicitFormat:    "exr",
			Suffixes:          []string{".denoised.exr"},
			AllFamilySuffixes: []string{".denoised.exr", ".denoised.dng"},
		}, true
	case "edit_thumbnail", "edit_thumbnail.jpg":
		return PhotoArtifactSpec{
			Key:               "edit_thumbnail.jpg",
			Family:            ArtifactFamilyEditThumbnail,
			ExplicitFormat:    "jpg",
			Suffixes:          []string{EditThumbnailSuffix},
			AllFamilySuffixes: []string{EditThumbnailSuffix},
		}, true
	case "mask":
		return PhotoArtifactSpec{
			Key:               "mask",
			Family:            ArtifactFamilyMask,
			Suffixes:          []string{".mask.png", ".mask.jpg"},
			AllFamilySuffixes: []string{".mask.png", ".mask.jpg"},
		}, true
	case "mask.png":
		return PhotoArtifactSpec{
			Key:               "mask.png",
			Family:            ArtifactFamilyMask,
			ExplicitFormat:    "png",
			Suffixes:          []string{".mask.png"},
			AllFamilySuffixes: []string{".mask.png", ".mask.jpg"},
		}, true
	case "mask.jpg":
		return PhotoArtifactSpec{
			Key:               "mask.jpg",
			Family:            ArtifactFamilyMask,
			ExplicitFormat:    "jpg",
			Suffixes:          []string{".mask.jpg"},
			AllFamilySuffixes: []string{".mask.png", ".mask.jpg"},
		}, true
	}

	if strings.HasPrefix(key, "mask.") {
		rest := strings.TrimPrefix(key, "mask.")
		parts := strings.Split(rest, ".")
		switch len(parts) {
		case 1:
			id := parts[0]
			if !maskIDPattern.MatchString(id) || id == "png" || id == "jpg" {
				return PhotoArtifactSpec{}, false
			}
			all := []string{".mask." + id + ".png", ".mask." + id + ".jpg"}
			return PhotoArtifactSpec{
				Key:               "mask." + id,
				Family:            ArtifactFamilyMask,
				MaskID:            id,
				Suffixes:          all,
				AllFamilySuffixes: all,
			}, true
		case 2:
			id, ext := parts[0], parts[1]
			if !maskIDPattern.MatchString(id) || (ext != "png" && ext != "jpg") {
				return PhotoArtifactSpec{}, false
			}
			all := []string{".mask." + id + ".png", ".mask." + id + ".jpg"}
			return PhotoArtifactSpec{
				Key:               "mask." + id + "." + ext,
				Family:            ArtifactFamilyMask,
				MaskID:            id,
				ExplicitFormat:    ext,
				Suffixes:          []string{".mask." + id + "." + ext},
				AllFamilySuffixes: all,
			}, true
		}
	}
	return PhotoArtifactSpec{}, false
}

// PhotoArtifactContentType returns the canonical MIME type for an artifact suffix.
func PhotoArtifactContentType(suffix string) string {
	switch strings.ToLower(filepath.Ext(suffix)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".dng":
		return "image/x-adobe-dng"
	case ".exr":
		return "image/x-exr"
	case ".cube":
		return CubeContentType
	default:
		return "application/octet-stream"
	}
}

// PhotoArtifactMagicMatchesSuffix verifies that data starts with the expected
// binary signature for suffix (.jpg, .png, .dng, or .exr).
func PhotoArtifactMagicMatchesSuffix(suffix string, data []byte) bool {
	switch strings.ToLower(filepath.Ext(suffix)) {
	case ".jpg", ".jpeg":
		return IsJPEGMagic(data)
	case ".png":
		return IsPNGMagic(data)
	case ".dng":
		return IsTIFFMagic(data)
	case ".exr":
		return IsEXRMagic(data)
	default:
		return false
	}
}

// PhotoArtifactMatchData validates data's magic bytes against spec and returns
// the target suffix and Content-Type, or ok=false if the payload does not match
// any format permitted by spec.
func PhotoArtifactMatchData(spec PhotoArtifactSpec, data []byte) (suffix, contentType string, ok bool) {
	for _, cand := range spec.Suffixes {
		if PhotoArtifactMagicMatchesSuffix(cand, data) {
			return cand, PhotoArtifactContentType(cand), true
		}
	}
	return "", "", false
}

// ParsePhotoArtifactSuffix parses a compound artifact suffix following a photo
// filename (e.g. ".depth.png", ".denoised.exr", ".mask.sky.png") into its
// canonical PhotoArtifactSpec.
func ParsePhotoArtifactSuffix(suffix string) (PhotoArtifactSpec, bool) {
	if !strings.HasPrefix(suffix, ".") || len(suffix) < 2 {
		return PhotoArtifactSpec{}, false
	}
	spec, ok := ParsePhotoArtifactKey(suffix[1:])
	if !ok || spec.ExplicitFormat == "" {
		return PhotoArtifactSpec{}, false
	}
	return spec, true
}

var fixedPhotoArtifactSuffixes = []string{
	EditThumbnailSuffix,
	".depth.jpg",
	".depth.png",
	".denoised.dng",
	".denoised.exr",
	".mask.png",
	".mask.jpg",
}

// PhotoArtifactSourceName reports whether name has the exact compound shape of
// a per-photo derived artifact ("<source-photo-filename><artifact-suffix>",
// such as "IMG_0001.ARW.denoised.dng", "IMG_0001.JPG.mask.sky.png", or
// "IMG_0001.JPG.depth.png") where the prefix before the suffix is itself a
// supported media filename (and not a dotfile or another artifact).
//
// Standalone user photos such as "Holiday.denoised.dng", "Costume.mask.jpg",
// or "IMG_0002.mask.party.jpg" lack a media filename prefix and return ok=false
// so they are never mistaken for derived artifacts.
func PhotoArtifactSourceName(name string) (sourceName string, spec PhotoArtifactSpec, ok bool) {
	base := filepath.Base(name)
	if base == "" || ShouldSkipName(base) {
		return "", PhotoArtifactSpec{}, false
	}
	lower := strings.ToLower(base)
	for _, suffix := range fixedPhotoArtifactSuffixes {
		if len(lower) > len(suffix) && strings.HasSuffix(lower, suffix) {
			prefix := base[:len(base)-len(suffix)]
			if !isArtifactOwnerFilename(prefix) {
				return "", PhotoArtifactSpec{}, false
			}
			sp, valid := ParsePhotoArtifactSuffix(suffix)
			if !valid {
				return "", PhotoArtifactSpec{}, false
			}
			return prefix, sp, true
		}
	}
	// Check named mask suffixes: "<source>.mask.<id>.png" or "<source>.mask.<id>.jpg".
	var ext string
	switch {
	case strings.HasSuffix(lower, ".png"):
		ext = ".png"
	case strings.HasSuffix(lower, ".jpg"):
		ext = ".jpg"
	default:
		return "", PhotoArtifactSpec{}, false
	}
	trimmed := lower[:len(lower)-len(ext)]
	idx := strings.LastIndex(trimmed, ".mask.")
	if idx <= 0 {
		return "", PhotoArtifactSpec{}, false
	}
	id := trimmed[idx+len(".mask."):]
	if !maskIDPattern.MatchString(id) {
		return "", PhotoArtifactSpec{}, false
	}
	prefix := base[:idx]
	if !isArtifactOwnerFilename(prefix) {
		return "", PhotoArtifactSpec{}, false
	}
	sp, valid := ParsePhotoArtifactSuffix(".mask." + id + ext)
	if !valid {
		return "", PhotoArtifactSpec{}, false
	}
	return prefix, sp, true
}

func hasFixedArtifactSuffix(lowerBase string) bool {
	for _, suffix := range fixedPhotoArtifactSuffixes {
		if len(lowerBase) > len(suffix) && strings.HasSuffix(lowerBase, suffix) {
			return true
		}
	}
	return false
}

func isArtifactOwnerFilename(name string) bool {
	if name == "" || ShouldSkipName(name) {
		return false
	}
	if hasFixedArtifactSuffix(strings.ToLower(filepath.Base(name))) {
		return false
	}
	return IsMediaExtension(name)
}

// IsPhotoArtifactName reports whether name has the compound shape of a
// per-photo derived artifact owned by a photo filename (for example
// "IMG_0001.ARW.denoised.dng" or "IMG_0001.JPG.mask.sky.png"). Standalone user
// photos like "Holiday.denoised.dng" or "Costume.mask.jpg" return false.
func IsPhotoArtifactName(name string) bool {
	_, _, ok := PhotoArtifactSourceName(name)
	return ok
}
