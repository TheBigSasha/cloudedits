package index

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thebigsasha/cloudedits/internal/config"
	"github.com/thebigsasha/cloudedits/internal/sidecar"
)

type syntheticEXIFSpec struct {
	makeStr      string
	modelStr     string
	lensStr      string
	focalNum     uint32
	focalDen     uint32
	focal35      uint16
	fNum         uint32
	fDen         uint32
	iso          uint16
	expNum       uint32
	expDen       uint32
	biasNum      int32
	biasDen      int32
	dateTimeOrig string
	offsetOrig   string
}

func buildRichEXIFJPEG(t *testing.T, spec syntheticEXIFSpec) []byte {
	t.Helper()
	var base bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 16, 12))
	img.Set(0, 0, color.RGBA{R: 90, G: 110, B: 130, A: 255})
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
	makeSRat := func(tag uint16, num, den int32) ifdEntry {
		extra := make([]byte, 8)
		bo.PutUint32(extra[0:4], uint32(num))
		bo.PutUint32(extra[4:8], uint32(den))
		return ifdEntry{tag: tag, typ: 10, count: 1, extra: extra}
	}

	var ifd0 []ifdEntry
	if spec.makeStr != "" {
		ifd0 = append(ifd0, makeASCII(0x010F, spec.makeStr))
	}
	if spec.modelStr != "" {
		ifd0 = append(ifd0, makeASCII(0x0110, spec.modelStr))
	}
	ifd0 = append(ifd0, makeShort(0x0112, 1))
	exifPtrIdx := len(ifd0)
	ifd0 = append(ifd0, ifdEntry{tag: 0x8769, typ: 4, count: 1})

	var exifEntries []ifdEntry
	if spec.expDen > 0 {
		exifEntries = append(exifEntries, makeURat(0x829A, spec.expNum, spec.expDen))
	}
	if spec.fDen > 0 {
		exifEntries = append(exifEntries, makeURat(0x829D, spec.fNum, spec.fDen))
	}
	if spec.iso > 0 {
		exifEntries = append(exifEntries, makeShort(0x8827, spec.iso))
	}
	if spec.dateTimeOrig != "" {
		exifEntries = append(exifEntries, makeASCII(0x9003, spec.dateTimeOrig))
	}
	if spec.offsetOrig != "" {
		exifEntries = append(exifEntries, makeASCII(0x9011, spec.offsetOrig))
	}
	if spec.biasDen != 0 {
		exifEntries = append(exifEntries, makeSRat(0x9204, spec.biasNum, spec.biasDen))
	}
	if spec.focalDen > 0 {
		exifEntries = append(exifEntries, makeURat(0x920A, spec.focalNum, spec.focalDen))
	}
	if spec.focal35 > 0 {
		exifEntries = append(exifEntries, makeShort(0xA405, spec.focal35))
	}
	if spec.lensStr != "" {
		exifEntries = append(exifEntries, makeASCII(0xA434, spec.lensStr))
	}

	var tiff bytes.Buffer
	tiff.Write([]byte{'I', 'I', 0x2A, 0x00, 0x08, 0x00, 0x00, 0x00})
	ifd0Start := 8
	ifd0Size := 2 + len(ifd0)*12 + 4
	ifd0ExtraOff := ifd0Start + ifd0Size
	var ifd0Extras bytes.Buffer
	for i := range ifd0 {
		if len(ifd0[i].extra) > 0 {
			bo.PutUint32(ifd0[i].val[:], uint32(ifd0ExtraOff+ifd0Extras.Len()))
			ifd0Extras.Write(ifd0[i].extra)
		}
	}
	exifStart := ifd0ExtraOff + ifd0Extras.Len()
	bo.PutUint32(ifd0[exifPtrIdx].val[:], uint32(exifStart))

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

	exifSize := 2 + len(exifEntries)*12 + 4
	exifExtraOff := exifStart + exifSize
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

func f64p(v float64) *float64 { return &v }
func intp(v int) *int         { return &v }

func TestEXIFIndexFiltersSortsMissingLastAndFacets(t *testing.T) {
	ctx := context.Background()
	photoDir := t.TempDir()

	// 1: Sony A7RV, 35mm, f/1.4, ISO 100, 1/1000s
	if err := os.WriteFile(filepath.Join(photoDir, "sony35.jpg"), buildRichEXIFJPEG(t, syntheticEXIFSpec{
		makeStr: "Sony", modelStr: "ILCE-7RM5", lensStr: "FE 35mm F1.4 GM",
		focalNum: 35, focalDen: 1, focal35: 35,
		fNum: 14, fDen: 10, iso: 100,
		expNum: 1, expDen: 1000, biasNum: -1, biasDen: 3,
		dateTimeOrig: "2025:01:10 08:00:00", offsetOrig: "+00:00",
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2: Canon EOS R5 (model already starts with make), 85mm, f/2.8, ISO 800, 1/250s
	if err := os.WriteFile(filepath.Join(photoDir, "canon85.jpg"), buildRichEXIFJPEG(t, syntheticEXIFSpec{
		makeStr: "Canon", modelStr: "Canon EOS R5", lensStr: "RF85mm F1.2 L USM",
		focalNum: 85, focalDen: 1, focal35: 85,
		fNum: 28, fDen: 10, iso: 800,
		expNum: 1, expDen: 250, biasNum: 0, biasDen: 1,
		dateTimeOrig: "2025:02:15 12:00:00", offsetOrig: "+00:00",
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	// 3: Fujifilm X-T5, 23mm, f/5.6, ISO 3200, 2s
	if err := os.WriteFile(filepath.Join(photoDir, "fuji23.jpg"), buildRichEXIFJPEG(t, syntheticEXIFSpec{
		makeStr: "FUJIFILM", modelStr: "X-T5", lensStr: "XF23mmF1.4 R LM WR",
		focalNum: 23, focalDen: 1, focal35: 35,
		fNum: 56, fDen: 10, iso: 3200,
		expNum: 2, expDen: 1, biasNum: 2, biasDen: 3,
		dateTimeOrig: "2025:03:20 18:00:00", offsetOrig: "+00:00",
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	// 4: Plain JPEG with zero EXIF (must ALWAYS sort last in both ASC and DESC EXIF sorts).
	writeTestJPEG(t, filepath.Join(photoDir, "noexif.jpg"))

	folders := []config.FolderConfig{{ID: "lib", Path: photoDir, Label: "Lib"}}
	idx, err := Open(filepath.Join(t.TempDir(), "index.db"), "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = idx.Close() }()
	if err := idx.ScanAll(ctx); err != nil {
		t.Fatal(err)
	}

	// Verify GridAsset carries compact EXIF for rich photos and omits it for noexif.
	sony, err := idx.GetAsset(ctx, MakeAssetID("lib", "sony35.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	grid := sony.ToGrid()
	if grid.EXIF == nil || grid.EXIF.Camera != "Sony ILCE-7RM5" || grid.EXIF.LensModel != "FE 35mm F1.4 GM" ||
		grid.EXIF.FocalLength == nil || *grid.EXIF.FocalLength != 35 ||
		grid.EXIF.FNumber == nil || *grid.EXIF.FNumber != 1.4 ||
		grid.EXIF.ISO == nil || *grid.EXIF.ISO != 100 ||
		grid.EXIF.ShutterSpeed != "1/1000" {
		t.Fatalf("unexpected Sony GridAsset.EXIF: %+v", grid.EXIF)
	}
	plain, err := idx.GetAsset(ctx, MakeAssetID("lib", "noexif.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if plain.ToGrid().EXIF != nil {
		t.Fatalf("expected nil GridAsset.EXIF for noexif.jpg, got %+v", plain.ToGrid().EXIF)
	}

	// Verify Lightroom EXIF filters.
	filterCases := []struct {
		name string
		f    Filter
		want []string
	}{
		{"camera label exact", Filter{Camera: "Canon EOS R5"}, []string{"canon85.jpg"}},
		{"camera model match", Filter{Camera: "ILCE-7RM5"}, []string{"sony35.jpg"}},
		{"lens exact", Filter{Lens: "XF23mmF1.4 R LM WR"}, []string{"fuji23.jpg"}},
		{"focal exact", Filter{FocalLength: f64p(35)}, []string{"sony35.jpg"}},
		{"focal range", Filter{FocalMin: f64p(25), FocalMax: f64p(90), Sort: "focalLength", Dir: "asc"}, []string{"sony35.jpg", "canon85.jpg"}},
		{"aperture exact", Filter{FNumber: f64p(2.8)}, []string{"canon85.jpg"}},
		{"aperture range", Filter{FNumberMin: f64p(1.4), FNumberMax: f64p(3.0), Sort: "aperture", Dir: "asc"}, []string{"sony35.jpg", "canon85.jpg"}},
		{"iso exact", Filter{ISO: intp(800)}, []string{"canon85.jpg"}},
		{"iso range", Filter{ISOMin: intp(500), ISOMax: intp(4000), Sort: "iso", Dir: "asc"}, []string{"canon85.jpg", "fuji23.jpg"}},
		{"shutter exact with s suffix", Filter{ShutterSpeed: "1/1000s"}, []string{"sony35.jpg"}},
		{"shutter exact without s", Filter{ShutterSpeed: "1/250"}, []string{"canon85.jpg"}},
		{"shutter range", Filter{ShutterMin: f64p(0.002), ShutterMax: f64p(3.0), Sort: "shutterSpeed", Dir: "asc"}, []string{"canon85.jpg", "fuji23.jpg"}},
		{"captured window", Filter{CapturedAfter: "2025-02-01T00:00:00Z", CapturedBefore: "2025-03-01T00:00:00Z"}, []string{"canon85.jpg"}},
	}
	for _, tc := range filterCases {
		list, total, err := idx.Range(ctx, tc.f, 0, 50)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := names(list); !equalStrings(got, tc.want) || total != len(tc.want) {
			t.Errorf("%s: got %v (total=%d), want %v", tc.name, got, total, tc.want)
		}
	}

	// Verify all 6 EXIF sort orders in both ASC and DESC put missing values LAST.
	sortCases := []struct {
		sort string
		dir  string
		want []string
	}{
		{"camera", "asc", []string{"canon85.jpg", "fuji23.jpg", "sony35.jpg", "noexif.jpg"}},
		{"camera", "desc", []string{"sony35.jpg", "fuji23.jpg", "canon85.jpg", "noexif.jpg"}},
		{"lens", "asc", []string{"sony35.jpg", "canon85.jpg", "fuji23.jpg", "noexif.jpg"}},
		{"lens", "desc", []string{"fuji23.jpg", "canon85.jpg", "sony35.jpg", "noexif.jpg"}},
		{"focalLength", "asc", []string{"fuji23.jpg", "sony35.jpg", "canon85.jpg", "noexif.jpg"}},
		{"focalLength", "desc", []string{"canon85.jpg", "sony35.jpg", "fuji23.jpg", "noexif.jpg"}},
		{"aperture", "asc", []string{"sony35.jpg", "canon85.jpg", "fuji23.jpg", "noexif.jpg"}},
		{"aperture", "desc", []string{"fuji23.jpg", "canon85.jpg", "sony35.jpg", "noexif.jpg"}},
		{"iso", "asc", []string{"sony35.jpg", "canon85.jpg", "fuji23.jpg", "noexif.jpg"}},
		{"iso", "desc", []string{"fuji23.jpg", "canon85.jpg", "sony35.jpg", "noexif.jpg"}},
		{"shutterSpeed", "asc", []string{"sony35.jpg", "canon85.jpg", "fuji23.jpg", "noexif.jpg"}},
		{"shutterSpeed", "desc", []string{"fuji23.jpg", "canon85.jpg", "sony35.jpg", "noexif.jpg"}},
	}
	for _, tc := range sortCases {
		list, _, err := idx.Range(ctx, Filter{Sort: tc.sort, Dir: tc.dir}, 0, 50)
		if err != nil {
			t.Fatalf("sort=%s dir=%s: %v", tc.sort, tc.dir, err)
		}
		if got := names(list); !equalStrings(got, tc.want) {
			t.Errorf("sort=%s dir=%s: got %v, want %v", tc.sort, tc.dir, got, tc.want)
		}
	}

	// Verify whole-library Facets and filtered Facets.
	facets, err := idx.Facets(ctx, Filter{})
	if err != nil {
		t.Fatalf("Facets: %v", err)
	}
	if facets.Total != 4 {
		t.Errorf("facets.Total = %d, want 4", facets.Total)
	}
	wantCams := []string{"Canon EOS R5", "FUJIFILM X-T5", "Sony ILCE-7RM5"}
	if !equalStrings(facets.Cameras, wantCams) {
		t.Errorf("facets.Cameras = %v, want %v", facets.Cameras, wantCams)
	}
	wantShutters := []string{"1/1000", "1/250", "2s"}
	if !equalStrings(facets.ShutterSpeeds, wantShutters) {
		t.Errorf("facets.ShutterSpeeds = %v, want %v", facets.ShutterSpeeds, wantShutters)
	}
	if len(facets.FocalLengths) != 3 || facets.FocalLengths[0] != 23 || facets.FocalLengths[2] != 85 {
		t.Errorf("facets.FocalLengths = %v", facets.FocalLengths)
	}
	if len(facets.FNumbers) != 3 || facets.FNumbers[0] != 1.4 || facets.FNumbers[2] != 5.6 {
		t.Errorf("facets.FNumbers = %v", facets.FNumbers)
	}
	if len(facets.ISOs) != 3 || facets.ISOs[0] != 100 || facets.ISOs[2] != 3200 {
		t.Errorf("facets.ISOs = %v", facets.ISOs)
	}

	// Verify unfiltered facet queries use covering indexes.
	for _, q := range []string{
		`SELECT DISTINCT a.camera_label FROM assets a WHERE a.camera_label != '' ORDER BY a.camera_label ASC`,
		`SELECT DISTINCT a.lens_model FROM assets a WHERE a.lens_model != '' ORDER BY a.lens_model ASC`,
		`SELECT DISTINCT a.focal_length_mm FROM assets a WHERE a.focal_length_mm IS NOT NULL ORDER BY a.focal_length_mm ASC`,
		`SELECT DISTINCT a.f_number FROM assets a WHERE a.f_number IS NOT NULL ORDER BY a.f_number ASC`,
		`SELECT DISTINCT a.iso FROM assets a WHERE a.iso IS NOT NULL ORDER BY a.iso ASC`,
	} {
		rows, err := idx.db.Query(`EXPLAIN QUERY PLAN ` + q)
		if err != nil {
			t.Fatal(err)
		}
		var parts []string
		for rows.Next() {
			var id, parent, nu int
			var detail string
			_ = rows.Scan(&id, &parent, &nu, &detail)
			parts = append(parts, detail)
		}
		_ = rows.Close()
		plan := strings.Join(parts, " | ")
		if !strings.Contains(plan, "COVERING INDEX") {
			t.Errorf("facet query %q did not use covering index: %s", q, plan)
		}
	}
}

// TestUpgradeFromV0112MigratesAndBackfillsEXIFAutomatically builds a genuine
// v0.1.12 index.db (without any EXIF columns) and verifies that opening it
// performs an online schema migration, hydrates rows with existing exif_json,
// and automatically backfills rows lacking EXIF via header-only reads.
func TestUpgradeFromV0112MigratesAndBackfillsEXIFAutomatically(t *testing.T) {
	ctx := context.Background()
	photoDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "index.db")

	p1 := filepath.Join(photoDir, "hydrated.jpg")
	p2 := filepath.Join(photoDir, "backfilled.jpg")
	b1 := buildRichEXIFJPEG(t, syntheticEXIFSpec{
		makeStr: "Sony", modelStr: "ILCE-1", lensStr: "FE 50mm F1.2 GM",
		focalNum: 50, focalDen: 1, fNum: 12, fDen: 10, iso: 200,
		expNum: 1, expDen: 500, dateTimeOrig: "2025:04:01 10:00:00", offsetOrig: "+00:00",
	})
	b2 := buildRichEXIFJPEG(t, syntheticEXIFSpec{
		makeStr: "Nikon", modelStr: "Z 8", lensStr: "NIKKOR Z 24-70mm f/2.8 S",
		focalNum: 24, focalDen: 1, fNum: 28, fDen: 10, iso: 64,
		expNum: 1, expDen: 125, dateTimeOrig: "2025:04:02 11:00:00", offsetOrig: "+00:00",
	})
	if err := os.WriteFile(p1, b1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, b2, 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a legacy v0.1.12 SQLite DB with NO indexed EXIF columns.
	dsn, err := sqliteDSN(dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	legacyDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	const v0112DDL = `
CREATE TABLE folders (folder_id TEXT PRIMARY KEY, root_path TEXT NOT NULL, label TEXT NOT NULL, sidecar_dir TEXT NOT NULL);
CREATE TABLE assets (
	id TEXT PRIMARY KEY, folder_id TEXT NOT NULL, rel_path TEXT NOT NULL, name TEXT NOT NULL,
	kind TEXT NOT NULL, mime_type TEXT NOT NULL, size_bytes INTEGER NOT NULL, mtime_ns INTEGER NOT NULL,
	content_hash TEXT NOT NULL DEFAULT '', source_revision TEXT NOT NULL, width INTEGER NOT NULL DEFAULT 0,
	height INTEGER NOT NULL DEFAULT 0, orientation INTEGER NOT NULL DEFAULT 1, has_gain_map INTEGER NOT NULL DEFAULT 0,
	captured_at TEXT NOT NULL, imported_at TEXT NOT NULL, edited_at TEXT NOT NULL DEFAULT '',
	rating INTEGER NOT NULL DEFAULT 0, flag TEXT NOT NULL DEFAULT '', color_label TEXT NOT NULL DEFAULT '',
	edited_by_hdrtoys INTEGER NOT NULL DEFAULT 0, exif_json TEXT NOT NULL DEFAULT '{}', sidecar_mtime_ns INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE asset_keywords (asset_id TEXT NOT NULL, keyword TEXT NOT NULL, PRIMARY KEY(asset_id, keyword));
CREATE TABLE ops_log (seq INTEGER PRIMARY KEY AUTOINCREMENT, device TEXT NOT NULL, hlc TEXT NOT NULL, asset_id TEXT NOT NULL, field TEXT NOT NULL, payload_hash TEXT NOT NULL, outcome TEXT NOT NULL, op_json TEXT NOT NULL, UNIQUE(device, hlc));
CREATE TABLE journal_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE asset_feed_state (asset_id TEXT PRIMARY KEY, sidecar_digest TEXT NOT NULL DEFAULT '', thumb_stamp INTEGER NOT NULL DEFAULT 0);
`
	if _, err := legacyDB.Exec(v0112DDL); err != nil {
		_ = legacyDB.Close()
		t.Fatal(err)
	}
	id1 := MakeAssetID("f1", "hydrated.jpg")
	id2 := MakeAssetID("f1", "backfilled.jpg")
	st1, _ := os.Stat(p1)
	st2, _ := os.Stat(p2)
	if _, err := legacyDB.Exec(`INSERT INTO folders VALUES('f1', ?, 'F1', '')`, photoDir); err != nil {
		t.Fatal(err)
	}
	// Row 1 already has exif_json (from v0.1.12); Row 2 has '{}' and needs header-only disk backfill.
	if _, err := legacyDB.Exec(`
		INSERT INTO assets(id, folder_id, rel_path, name, kind, mime_type, size_bytes, mtime_ns, source_revision, captured_at, imported_at, exif_json)
		VALUES(?, 'f1', 'hydrated.jpg', 'hydrated.jpg', 'jpeg', 'image/jpeg', ?, ?, 'rev1', '2025-04-01T10:00:00Z', '2025-04-01T10:00:00Z', '{"make":"Sony","model":"ILCE-1","lens":"FE 50mm F1.2 GM","focalLength":50,"aperture":1.2,"iso":200,"exposureTime":0.002,"shutter":"1/500"}')`,
		id1, st1.Size(), st1.ModTime().UTC().UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyDB.Exec(`
		INSERT INTO assets(id, folder_id, rel_path, name, kind, mime_type, size_bytes, mtime_ns, source_revision, captured_at, imported_at, exif_json)
		VALUES(?, 'f1', 'backfilled.jpg', 'backfilled.jpg', 'jpeg', 'image/jpeg', ?, ?, 'rev2', '2025-04-02T11:00:00Z', '2025-04-02T11:00:00Z', '{}')`,
		id2, st2.Size(), st2.ModTime().UTC().UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatal(err)
	}

	// Open with upgraded Index: must migrate online, hydrate row 1 immediately,
	// and automatically backfill row 2 in the background (without ScanAll).
	folders := []config.FolderConfig{{ID: "f1", Path: photoDir, Label: "F1"}}
	idx, err := Open(dbPath, "", folders, sidecar.NewStore())
	if err != nil {
		t.Fatalf("Open upgraded v0.1.12 index.db: %v", err)
	}
	defer func() { _ = idx.Close() }()

	// Row 1 must already be queryable immediately upon Open.
	r1, _, err := idx.Range(ctx, Filter{Camera: "Sony ILCE-1"}, 0, 10)
	if err != nil || len(r1) != 1 || r1[0].Name != "hydrated.jpg" {
		t.Fatalf("immediate hydrated query failed: list=%v err=%v", names(r1), err)
	}

	// Wait for automatic background backfill to populate Row 2 from disk headers.
	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := idx.WaitEXIFBackfill(waitCtx); err != nil {
		t.Fatalf("WaitEXIFBackfill: %v", err)
	}

	r2, _, err := idx.Range(ctx, Filter{Camera: "Nikon Z 8", ISO: intp(64)}, 0, 10)
	if err != nil || len(r2) != 1 || r2[0].Name != "backfilled.jpg" {
		t.Fatalf("backfilled query failed: list=%v err=%v", names(r2), err)
	}
	facets, err := idx.Facets(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	wantCams := []string{"Nikon Z 8", "Sony ILCE-1"}
	if !equalStrings(facets.Cameras, wantCams) {
		t.Fatalf("post-upgrade facets.Cameras = %v, want %v", facets.Cameras, wantCams)
	}
}
