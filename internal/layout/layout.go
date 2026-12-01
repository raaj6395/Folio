package layout

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/raaj6395/folio"
	"github.com/raaj6395/folio/internal/model"
	"github.com/raaj6395/folio/internal/store"
)

const (
	pageHeightMM    = 297.0
	marginTopMM     = 20.0
	contentHeightMM = pageHeightMM - 2*marginTopMM
	Timeout         = 20 * time.Second
)

type Pos struct {
	ID      string  `json:"id"`
	Type    string  `json:"type"`
	Page    int     `json:"page"`
	YMM     float64 `json:"y_mm"`
	EndPage int     `json:"end_page"`
	EndYMM  float64 `json:"end_y_mm"`
	Level   int     `json:"level,omitempty"`
	XMM     float64 `json:"-"`
}

type Result struct {
	Key          string         `json:"key"`
	DocHash      string         `json:"doc_hash"`
	PageCount    int            `json:"page_count"`
	Blocks       []Pos          `json:"blocks"`
	LastPageFill float64        `json:"last_page_fill_pct"`
	PageFill     []float64      `json:"page_fill_pct"`
	Nested       []Pos          `json:"nested,omitempty"`
	Warnings     []string       `json:"warnings"`
	Issues       []Issue        `json:"issues"`
	CanvasWMM    float64        `json:"canvas_w_mm,omitempty"`
	CanvasHMM    float64        `json:"canvas_h_mm,omitempty"`
	CodeChars    map[string]int `json:"code_chars,omitempty"` // code block ID → monospace characters per line
	Elapsed      time.Duration  `json:"-"`
	// For inspect_render and check_layout only; writes and get_layout_info don't show them.
	Boxes    []BlockBox `json:"boxes,omitempty"`
	Diagrams []Placed   `json:"diagrams,omitempty"`
	Findings []Finding  `json:"findings,omitempty"`
}

func (r *Result) LastPageFreeMM() float64 {
	if r.PageCount == 0 {
		return contentHeightMM
	}
	return round1(contentHeightMM * (100 - r.LastPageFill) / 100)
}

func (r *Result) Height(id string) float64 {
	for _, p := range r.Blocks {
		if p.ID == id {
			if p.EndPage > p.Page {
				return round1(contentBottomMM - p.YMM + float64(p.EndPage-p.Page-1)*contentHeightMM + p.EndYMM - marginTopMM)
			}
			return round1(p.EndYMM - p.YMM)
		}
	}
	return 0
}

func (r *Result) Page(id string) int {
	for _, p := range append(r.Blocks, r.Nested...) {
		if p.ID == id {
			return p.Page
		}
	}
	return 0
}

type Builder struct {
	Home       string
	Root       string
	fonts      string
	mu         sync.Mutex
	runs       atomic.Int64
	rasterised atomic.Int64
}

func (b *Builder) Stats() (typstRuns, pagesRasterised int64) {
	return b.runs.Load(), b.rasterised.Load()
}

func New(home string) (*Builder, error) {
	fonts := filepath.Join(home, "fonts")
	if err := extract(folio.Fonts, "fonts", fonts); err != nil {
		return nil, fmt.Errorf("installing fonts: %w", err)
	}
	return &Builder{Home: home, Root: "build", fonts: fonts}, nil
}

func (b *Builder) FontDir() string { return b.fonts }

func extract(src fs.FS, root, dst string) error {
	return fs.WalkDir(src, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dst, strings.TrimPrefix(strings.TrimPrefix(p, root), "/"))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		if old, err := os.ReadFile(target); err == nil && bytes.Equal(old, data) {
			return nil
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func (b *Builder) Dir(notebookID string) string {
	return filepath.Join(b.Home, b.Root, notebookID)
}

func (b *Builder) typst(ctx context.Context, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	b.runs.Add(1)
	args = append(args, "--root", dir, "--font-path", b.fonts, "--ignore-system-fonts", "-j", "1")
	cmd := exec.CommandContext(ctx, "typst", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		slog.Warn("typst timed out", "dir", dir, "cmd", args[0], "timeout_ms", Timeout.Milliseconds())
		return nil, fmt.Errorf("typst timed out after %s", Timeout)
	}
	if err != nil {
		var ee *exec.Error
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("typst is not installed or not on PATH; run `folio doctor`")
		}
		msg := strings.TrimSpace(stderr.String())
		slog.Error("FOLIO BUG: typst failed on the fixed template", "dir", dir, "args", args, "stderr", msg)
		if len(msg) > 1500 {
			msg = msg[:1500] + "…"
		}
		return nil, fmt.Errorf("internal render error (a Folio bug, not your content; details logged): %s", msg)
	}
	return stdout.Bytes(), nil
}

var templateHash = func() string {
	h := sha256.New()
	fs.WalkDir(folio.Templates, "templates", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := fs.ReadFile(folio.Templates, p)
			h.Write(data)
		}
		return nil
	})
	h.Write([]byte(renderVersion))
	return hex.EncodeToString(h.Sum(nil))[:8]
}()

const renderVersion = "r5"

func key(nb store.Notebook) string {
	return fmt.Sprintf("v%d-%s-%s-%s-%s-%s-t%s", nb.Version, nb.Theme, nb.Paper, nb.Mode, nb.Density, nb.Format, templateHash)
}

// lock takes the builder lock, logging waits long enough to matter for a client timeout.
func (b *Builder) lock(op, id string) {
	start := time.Now()
	b.mu.Lock()
	if w := time.Since(start); w > time.Second {
		slog.Info("waited for layout lock", "op", op, "id", id, "wait_ms", w.Milliseconds())
	}
}

func (b *Builder) Build(ctx context.Context, nb store.Notebook, blocks []model.Block) (*Result, error) {
	b.lock("build", nb.ID)
	defer b.mu.Unlock()
	return b.build(ctx, nb, blocks)
}

// Cached returns the stored layout for nb's current version, or nil. It never runs typst or takes the lock.
func (b *Builder) Cached(nb store.Notebook) *Result {
	data, err := os.ReadFile(filepath.Join(b.Dir(nb.ID), "layout.json"))
	if err != nil {
		return nil
	}
	var r Result
	if json.Unmarshal(data, &r) != nil || r.Key != key(nb) {
		return nil
	}
	return &r
}

func (b *Builder) build(ctx context.Context, nb store.Notebook, blocks []model.Block) (*Result, error) {
	if r := b.Cached(nb); r != nil {
		return r, nil
	}
	dir := b.Dir(nb.ID)
	cachePath := filepath.Join(dir, "layout.json")
	start := time.Now()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := extract(folio.Templates, "templates", dir); err != nil {
		return nil, err
	}
	th, err := ThemeByName(nb.Theme)
	if err != nil {
		return nil, err
	}
	canvas := nb.Format == "canvas"
	docs, dwarns, geoms, err := b.docBlocks(ctx, dir, th.D2For(nb.Mode), blocks, canvas)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{"title": nb.Title, "theme": nb.Theme, "paper": nb.Paper, "mode": nb.Mode, "density": nb.Density, "format": nb.Format, "blocks": docs}
	canvasW := textWidthMM
	for _, d := range docs {
		if d["canvas"] == true {
			canvasW = max(canvasW, d["width_mm"].(float64))
		}
	}
	canvasW += 2 * CanvasMarginMM
	if canvas {
		doc["canvas_w_mm"] = canvasW
	}
	js, _ := json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(dir, "doc.json"), js, 0o644); err != nil {
		return nil, err
	}
	raw, err := b.typst(ctx, dir, "eval", `query(<blockpos>).map(it => (id: it.value.id, k: it.value.k, page: it.location().page(), y: it.location().position().y / 1pt, x: it.location().position().x / 1pt, need: it.value.at("need", default: 0), have: it.value.at("have", default: 0), pt: it.value.at("pt", default: 0), w: it.value.at("w", default: 0), lines: it.value.at("lines", default: 0), widest: it.value.at("widest", default: 0), wrap: it.value.at("wrap", default: 0), wraps: it.value.at("wraps", default: 0), chars: it.value.at("chars", default: 0)))`, "--in", "main.typ")
	if err != nil {
		return nil, err
	}
	var marks []mark
	if err := json.Unmarshal(raw, &marks); err != nil {
		return nil, fmt.Errorf("parsing typst layout output: %w", err)
	}
	var r *Result
	if canvas {
		r = analyzeCanvas(marks, blocks, nb.Density, canvasW)
	} else {
		r = analyze(marks, blocks, nb.Density)
	}
	inspectLayout(r, marks, blocks, geoms, canvas)
	for _, is := range dwarns {
		is.Page = r.Page(is.Blocks[0])
		r.Issues = append(r.Issues, is)
		r.Warnings = append(r.Warnings, is.String())
	}
	r.Key, r.DocHash = key(nb), docHash(js)
	r.Elapsed = time.Since(start)
	js, _ = json.Marshal(r)
	os.WriteFile(cachePath, js, 0o644)
	slog.Info("built notebook", "id", nb.ID, "version", nb.Version, "mode", nb.Mode, "pages", r.PageCount, "ms", r.Elapsed.Milliseconds())
	return r, nil
}

func docHash(js []byte) string {
	sum := sha256.Sum256(js)
	return hex.EncodeToString(sum[:8])
}

func (b *Builder) current(ctx context.Context, nb store.Notebook, blocks []model.Block) (*Result, error) {
	r, err := b.build(ctx, nb, blocks)
	if err != nil {
		return nil, err
	}
	dir := b.Dir(nb.ID)
	if js, err := os.ReadFile(filepath.Join(dir, "doc.json")); err == nil && docHash(js) == r.DocHash {
		return r, nil
	}
	os.Remove(filepath.Join(dir, "layout.json"))
	return b.build(ctx, nb, blocks)
}

func (b *Builder) PDF(ctx context.Context, nb store.Notebook, blocks []model.Block) (string, error) {
	return b.export(ctx, nb, blocks, "pdf")
}

// SVG exports a canvas as one SVG (a canvas is always a single page).
// clear leaves out the page fill and paper, for the viewer to show on its own backdrop.
func (b *Builder) SVG(ctx context.Context, nb store.Notebook, blocks []model.Block, clear bool) (string, error) {
	if nb.Format != "canvas" {
		return "", errors.New("SVG export is only available for canvases")
	}
	if clear {
		return b.export(ctx, nb, blocks, "clear.svg")
	}
	return b.export(ctx, nb, blocks, "svg")
}

func (b *Builder) export(ctx context.Context, nb store.Notebook, blocks []model.Block, ext string) (string, error) {
	b.lock(ext, nb.ID)
	defer b.mu.Unlock()
	r, err := b.current(ctx, nb, blocks)
	if err != nil {
		return "", err
	}
	return b.exportLocked(ctx, nb, r, ext)
}

// exportLocked writes out-<key>.<ext> for the current layout r; the caller holds the lock.
func (b *Builder) exportLocked(ctx context.Context, nb store.Notebook, r *Result, ext string) (string, error) {
	dir := b.Dir(nb.ID)
	name := "out-" + r.Key + "." + ext
	if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
		return filepath.Join(dir, name), nil
	}
	args := []string{"compile", "main.typ", name}
	if ext == "clear.svg" {
		args = append(args, "--input", "clear=1")
	}
	if _, err := b.typst(ctx, dir, args...); err != nil {
		return "", err
	}
	// Drop older layouts' exports; this layout's other variant (out-<key>.svg and out-<key>.clear.svg) stays.
	olds, _ := filepath.Glob(filepath.Join(dir, "out*."+ext))
	for _, o := range olds {
		if !strings.HasPrefix(filepath.Base(o), "out-"+r.Key+".") {
			os.Remove(o)
		}
	}
	return filepath.Join(dir, name), nil
}

var pruneAfter = 10 * time.Minute

// A canvas is split into tiles, numbered row by row from the top left, so Claude can zoom in
// on a canvas too big to read in one image. A tile is 1536×1024 px at TilePPI.
const (
	TileWMM = 390.0
	TileHMM = 260.0
	TilePPI = 100
)

func (r *Result) TileGrid() (cols, rows int) {
	return int(math.Ceil(r.CanvasWMM / TileWMM)), int(math.Ceil(r.CanvasHMM / TileHMM))
}

// RenderTiles renders tiles of a canvas by placing its SVG export, shifted, on a tile-sized page:
// only the tiles are rasterised, never the whole canvas at full resolution.
func (b *Builder) RenderTiles(ctx context.Context, nb store.Notebook, blocks []model.Block, tiles []int) ([][]byte, error) {
	if nb.Format != "canvas" {
		return nil, errors.New("tiles are only for canvases")
	}
	b.lock("tiles", nb.ID)
	defer b.mu.Unlock()
	r, err := b.current(ctx, nb, blocks)
	if err != nil {
		return nil, err
	}
	cols, rows := r.TileGrid()
	for _, t := range tiles {
		if t < 1 || t > cols*rows {
			return nil, fmt.Errorf("tile %d does not exist; this canvas has %d tiles (%d columns × %d rows, numbered row by row from the top left)", t, cols*rows, cols, rows)
		}
	}
	svg, err := b.exportLocked(ctx, nb, r, "svg")
	if err != nil {
		return nil, err
	}
	var typ strings.Builder
	for _, t := range tiles {
		x, y := float64((t-1)%cols)*TileWMM, float64((t-1)/cols)*TileHMM
		// The block must be taller than the image: Typst centres an image that overflows its region.
		fmt.Fprintf(&typ, "#page(width: %.1fmm, height: %.1fmm, margin: 0pt)[#place(top + left, dx: %.1fmm, dy: %.1fmm, block(width: %.2fmm, height: %.2fmm, image(%q, width: %.2fmm)))]\n",
			min(TileWMM, r.CanvasWMM-x), min(TileHMM, r.CanvasHMM-y), -x, -y, r.CanvasWMM, 2*r.CanvasHMM, filepath.Base(svg), r.CanvasWMM)
	}
	dir := b.Dir(nb.ID)
	tdir := filepath.Join(dir, "tiles")
	os.RemoveAll(tdir)
	if err := os.MkdirAll(tdir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tiles.typ"), []byte(typ.String()), 0o644); err != nil {
		return nil, err
	}
	if _, err := b.typst(ctx, dir, "compile", "tiles.typ", filepath.Join("tiles", "{p}.png"), "--ppi", strconv.Itoa(TilePPI)); err != nil {
		return nil, err
	}
	out := make([][]byte, len(tiles))
	for i := range tiles {
		if out[i], err = os.ReadFile(filepath.Join(tdir, fmt.Sprintf("%d.png", i+1))); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CanvasPPI lowers ppi so a canvas's long edge stays within maxPx; pages keep want.
func (r *Result) CanvasPPI(want, maxPx int) int {
	side := max(r.CanvasWMM, r.CanvasHMM)
	if side == 0 {
		return want
	}
	return max(1, min(want, int(float64(maxPx)/(side/25.4))))
}

func (b *Builder) RenderPNG(ctx context.Context, nb store.Notebook, blocks []model.Block, pages []int, ppi int) ([][]byte, error) {
	b.lock("png", nb.ID)
	defer b.mu.Unlock()
	r, err := b.current(ctx, nb, blocks)
	if err != nil {
		return nil, err
	}
	for _, p := range pages {
		if p < 1 || p > r.PageCount {
			return nil, fmt.Errorf("page %d does not exist; the notebook has %d page(s) (pages are 1-indexed)", p, r.PageCount)
		}
	}
	dir := b.Dir(nb.ID)
	pdir := filepath.Join(dir, "pages")
	fps := r.Fingerprints(nb, blocks)
	file := func(p int) string { return filepath.Join(pdir, fmt.Sprintf("%s-%d.png", fps[p-1], ppi)) }
	var missing []string
	for _, p := range pages {
		if _, err := os.Stat(file(p)); err != nil && !slices.Contains(missing, strconv.Itoa(p)) {
			missing = append(missing, strconv.Itoa(p))
		}
	}
	if len(missing) > 0 {
		tmp := filepath.Join("pages", "tmp")
		os.RemoveAll(filepath.Join(dir, tmp))
		if err := os.MkdirAll(filepath.Join(dir, tmp), 0o755); err != nil {
			return nil, err
		}
		start := time.Now()
		if _, err := b.typst(ctx, dir, "compile", "main.typ", filepath.Join(tmp, "{p}.png"), "--pages", strings.Join(missing, ","), "--ppi", strconv.Itoa(ppi)); err != nil {
			return nil, err
		}
		for _, p := range missing {
			n, _ := strconv.Atoi(p)
			if err := os.Rename(filepath.Join(dir, tmp, p+".png"), file(n)); err != nil {
				return nil, err
			}
		}
		b.rasterised.Add(int64(len(missing)))
		slog.Info("rasterised pages", "id", nb.ID, "version", nb.Version, "mode", nb.Mode, "pages", strings.Join(missing, ","), "ppi", ppi, "ms", time.Since(start).Milliseconds())
		prune(pdir, fps)
	}
	out := make([][]byte, len(pages))
	for i, p := range pages {
		if out[i], err = os.ReadFile(file(p)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func prune(pdir string, current []string) {
	entries, _ := os.ReadDir(pdir)
	for _, e := range entries {
		fp, _, _ := strings.Cut(e.Name(), "-")
		if slices.Contains(current, fp) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) >= pruneAfter {
			os.RemoveAll(filepath.Join(pdir, e.Name()))
		}
	}
}
