package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/index"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

func makeTestEXIFJPEG(t *testing.T, makeStr, modelStr, lensStr string, focal, fNum10 uint32, iso uint16, expNum, expDen uint32, dt string) []byte {
	t.Helper()
	var base bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	img.Set(0, 0, color.RGBA{R: 50, G: 100, B: 150, A: 255})
	if err := jpeg.Encode(&base, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	raw := base.Bytes()

	type ifdEntry struct {
		tag   uint16
		typ   uint16
		count uint32
		val   [4]byte
		extra []byte
	}
	bo := binary.LittleEndian
	makeASCII := func(tag uint16, s string) ifdEntry {
		b := append([]byte(s), 0)
		e := ifdEntry{tag: tag, typ: 2, count: uint32(len(b))}
		if len(b) <= 4 {
			copy(e.val[:], b)
		} else {
			e.extra = b
		}
		return e
	}
	makeShort := func(tag, v uint16) ifdEntry {
		e := ifdEntry{tag: tag, typ: 3, count: 1}
		bo.PutUint16(e.val[0:2], v)
		return e
	}
	makeURat := func(tag uint16, num, den uint32) ifdEntry {
		extra := make([]byte, 8)
		bo.PutUint32(extra[0:4], num)
		bo.PutUint32(extra[4:8], den)
		return ifdEntry{tag: tag, typ: 5, count: 1, extra: extra}
	}

	ifd0 := []ifdEntry{
		makeASCII(0x010F, makeStr),
		makeASCII(0x0110, modelStr),
		makeShort(0x0112, 1),
		{tag: 0x8769, typ: 4, count: 1},
	}
	exifEntries := []ifdEntry{
		makeURat(0x829A, expNum, expDen),
		makeURat(0x829D, fNum10, 10),
		makeShort(0x8827, iso),
		makeASCII(0x9003, dt),
		makeASCII(0x9011, "+00:00"),
		makeURat(0x920A, focal, 1),
		makeASCII(0xA434, lensStr),
	}

	var tiff bytes.Buffer
	tiff.Write([]byte{'I', 'I', 0x2A, 0x00, 0x08, 0x00, 0x00, 0x00})
	ifd0ExtraOff := 8 + 2 + len(ifd0)*12 + 4
	var ifd0Extras bytes.Buffer
	for i := range ifd0 {
		if len(ifd0[i].extra) > 0 {
			bo.PutUint32(ifd0[i].val[:], uint32(ifd0ExtraOff+ifd0Extras.Len()))
			ifd0Extras.Write(ifd0[i].extra)
		}
	}
	exifStart := ifd0ExtraOff + ifd0Extras.Len()
	bo.PutUint32(ifd0[3].val[:], uint32(exifStart))

	writeIFD := func(entries []ifdEntry, extras []byte) {
		var u16 [2]byte
		var u32 [4]byte
		bo.PutUint16(u16[:], uint16(len(entries)))
		tiff.Write(u16[:])
		for _, e := range entries {
			bo.PutUint16(u16[:], e.tag)
			tiff.Write(u16[:])
			bo.PutUint16(u16[:], e.typ)
			tiff.Write(u16[:])
			bo.PutUint32(u32[:], e.count)
			tiff.Write(u32[:])
			tiff.Write(e.val[:])
		}
		tiff.Write([]byte{0, 0, 0, 0})
		tiff.Write(extras)
	}
	writeIFD(ifd0, ifd0Extras.Bytes())

	exifExtraOff := exifStart + 2 + len(exifEntries)*12 + 4
	var exifExtras bytes.Buffer
	for i := range exifEntries {
		if len(exifEntries[i].extra) > 0 {
			bo.PutUint32(exifEntries[i].val[:], uint32(exifExtraOff+exifExtras.Len()))
			exifExtras.Write(exifEntries[i].extra)
		}
	}
	writeIFD(exifEntries, exifExtras.Bytes())

	var out bytes.Buffer
	out.Write(raw[:2])
	app1 := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(app1)+2))
	out.Write(app1)
	out.Write(raw[2:])
	return out.Bytes()
}

func TestEXIFFacetsFilterAndSortEndpoints(t *testing.T) {
	photoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(photoDir, "a_sony.jpg"),
		makeTestEXIFJPEG(t, "Sony", "ILCE-7RM5", "FE 35mm F1.4 GM", 35, 14, 100, 1, 1000, "2025:05:01 09:00:00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(photoDir, "b_canon.jpg"),
		makeTestEXIFJPEG(t, "Canon", "Canon EOS R5", "RF85mm F1.2 L USM", 85, 28, 1600, 1, 125, "2025:05:02 10:00:00"), 0o644); err != nil {
		t.Fatal(err)
	}

	idx, err := index.Open(filepath.Join(t.TempDir(), "index.db"), "", []config.FolderConfig{
		{ID: "p", Path: photoDir, Label: "P"},
	}, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	if err := idx.ScanAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Index: idx})
	if err != nil {
		t.Fatal(err)
	}

	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
		req.RemoteAddr = "127.0.0.1:41000"
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	// GET /assets/facets
	rec := get("/assets/facets")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /assets/facets -> %d %s", rec.Code, rec.Body.String())
	}
	var facets index.EXIFFacets
	if err := json.Unmarshal(rec.Body.Bytes(), &facets); err != nil {
		t.Fatal(err)
	}
	if facets.Total != 2 || len(facets.Cameras) != 2 || len(facets.Lenses) != 2 || len(facets.ISOs) != 2 {
		t.Fatalf("unexpected facets: %+v", facets)
	}

	// GET /assets/range?fields=grid with alias params (apertureMin, focalMax, shutterSpeed) & EXIF sort
	rec = get("/assets/range?fields=grid&sort=focalLength_desc&dir=desc&apertureMin=1.0&focalMax=90")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /assets/range -> %d %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Total  int               `json:"total"`
		Assets []index.GridAsset `json:"assets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Assets) != 2 || page.Assets[0].Name != "b_canon.jpg" || page.Assets[1].Name != "a_sony.jpg" {
		t.Fatalf("unexpected sorted grid page: %+v", page)
	}
	if page.Assets[0].EXIF == nil || page.Assets[0].EXIF.Camera != "Canon EOS R5" || page.Assets[0].EXIF.ShutterSpeed != "1/125" {
		t.Fatalf("GridAsset missing compact EXIF: %+v", page.Assets[0].EXIF)
	}

	// GET /assets/count with EXIF filters (frontend canonical param names)
	rec = get("/assets/count?camera=Sony+ILCE-7RM5&fNumberMax=2.0&isoMax=400&shutterSpeed=1/1000s")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /assets/count -> %d %s", rec.Code, rec.Body.String())
	}
	var cnt struct {
		Total int `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cnt); err != nil {
		t.Fatal(err)
	}
	if cnt.Total != 1 {
		t.Fatalf("EXIF count = %d, want 1", cnt.Total)
	}
}
