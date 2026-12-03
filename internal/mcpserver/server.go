package mcpserver

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/raaj6395/folio/internal/account"
	"github.com/raaj6395/folio/internal/layout"
	"github.com/raaj6395/folio/internal/model"
	"github.com/raaj6395/folio/internal/notetemplates"
	"github.com/raaj6395/folio/internal/store"
)

var instructions = instructionsHead + "\n" + templateRules + notetemplates.Index() + "\n\n" + instructionsTail

const instructionsHead = `Folio typesets study notes onto A4 pages, or onto one unbounded canvas. You write structured blocks; Folio measures text, flows it across pages and handles breaks. Never think in coordinates.

Canvas (format "canvas" on create_notebook or set_theme): one unbounded sheet for flowcharts, architecture maps, mind maps or anything too big for a page. page_break and the page rules don't apply. See "Canvas" in get_authoring_guide.

Notebooks are dark by default; pass mode "light" only when the user asks for light/printing. Density (compact, comfortable default, airy) adds gaps automatically.
Every block has a stable ID (b_xxxxxxxx). Edit by ID instead of rewriting: update_block with patch (only the changed fields), batch_update for several edits in one write.
Folders: only when the user names a folder, course or subject, pass folder to create_notebook (e.g. "Semester 1/Networks", at most 3 levels) or use move_notebook; reuse an existing one (list_folders).`

const templateRules = `Diagram only: "draw X" for a given input (a tree for an array), "just the diagram" or "no text" = one diagram block: preview_diagram, append it, give the viewer link. No template, other blocks or checks.
Templates: each kind of note has a blueprint. For note requests, pick it without asking, call get_authoring_guide with template=<id>, pass template to create_notebook and write every required section; when adding to a notebook, keep its template (get_outline).
`

const instructionsTail = `Layout rules (full version in get_authoring_guide):
- Each H1 section fits on one page; put a page_break before every H1 except the first.
- Aim for 60-95% page fill. Under 50% before a page_break/new H1, or a few % spilling onto the next page, are problems to fix.
- Don't stack everything top to bottom: put related things side by side with two_column (half diagram left, steps/bullets/callout right; a column may start with a level-3 heading). Pair short callouts.
- Spacing comes from density; don't add spacers before every H2.
- Diagrams: at most ~6 nodes, 1-3 word labels, at most ~40% of the page tall. Prefer size half inside two_column; chains of 4+ nodes go full width with direction: right.
- Short paragraphs (2-4 sentences); tables for comparisons, lists for enumerations; end each section with 1-2 qa or fill_in.

Workflow:
1. get_authoring_guide (with template when the note fits one) if you haven't, then create_notebook (or list_notebooks).
2. Write a whole section per append_blocks call; group follow-up edits into one batch_update.
3. Read each write's layout, warnings and layout_hints; fix issues before moving on.
4. Check in proportion: skip checks for a single block; for one page, render only if check_layout scores under 90. Otherwise check_layout, fix what it reports, then render_pages once on the changed pages (max 2); no images? use inspect_render instead (at most 3 rounds). In your reply, name the template you used in one line.
5. The user's notebook_guidelines override these rules; save lasting preferences with set_notebook_guidelines.`

//go:embed guide.md
var guideBody string

//go:embed layout_rules.md
var layoutRules string

var guide = guideBody + "\n\n# Layout rules\n\n" + layoutRules + "\n\n# Templates\n\nFor these kinds of note, call get_authoring_guide with template=<id> for the blueprint:\n" + notetemplates.Index()

var papers = []string{"plain", "ruled", "dotted", "grid"}

type Server struct {
	st        *store.Store
	lb        *layout.Builder
	home      string
	publicURL string
	localUser string
	renders   *account.Limiter
	seenMu    sync.Mutex
	seen      map[string]time.Time
}

const sessionWindow = 30 * time.Minute

func (s *Server) firstWrite(user, notebook string) bool {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	now := time.Now()
	for k, t := range s.seen {
		if now.Sub(t) > sessionWindow {
			delete(s.seen, k)
		}
	}
	k := user + "|" + notebook
	_, ok := s.seen[k]
	s.seen[k] = now
	return !ok
}

func (s *Server) allowRender(ctx context.Context) error {
	if !s.renders.Allow(userOf(ctx)) {
		return errors.New("rendering limit reached (30 renders/exports per minute); wait a minute and try again")
	}
	return nil
}

const blockDescription = `One block. Set "type" plus that type's fields:
- heading: level (1-3), text. Level 1 = section title.
- paragraph: text (max 2000 chars).
- bullets / numbered: items: [{text, children?: [items]}]; nesting depth max 3, max 40 items total.
- callout: variant (note|tip|warning|definition|key_point), title? (string), body: [string, ...] one string per paragraph, style? (filled|outlined: border, no fill), color? (blue|green|orange|purple|red).
- code: language (e.g. "go", "python", "" for plain), code (max 80 lines), caption?. Lines over ~100 chars (~45 in a two_column) wrap; writes report max_chars_per_line.
- table: columns: [header strings; as many as fit the width, else a wide_table warning], rows: [[cell, ...], ...] (long tables continue on the next page; each row exactly len(columns) cells), caption?, align? ([left|center|right per column]; default left, numeric columns right).
- qa: question, answer, hide_answer? (bool; true prints the answer upside down at the page bottom for self-testing).
- fill_in: prompt, lines (1-15). Blank ruled lines for the reader to write on.
- spacer: size (small|medium|large). Vertical space.
- two_column: left: [blocks], right: [blocks]. Side-by-side columns. Nested blocks may be heading (level 3 only), paragraph, bullets, numbered, callout, code, diagram (size half or small) or qa; they get their own IDs, which update_block, delete_blocks and read_blocks accept.
- diagram: source (D2 language, e.g. "client -> server: request"), size? (full|half|small, default full; natural on a canvas), caption?. Compile errors are returned with line numbers; use preview_diagram to check one first.
- divider: no fields. Horizontal rule.
- page_break: no fields. Starts a new page.
Text fields accept only this inline markdown: **bold**, *italic*, ` + "`code`" + `, [text](url), ==highlight==.
Unknown fields are rejected.`

var blockSchema = &jsonschema.Schema{
	Type:        "object",
	Description: blockDescription,
	Required:    []string{"type"},
	Properties: map[string]*jsonschema.Schema{
		"type": {Type: "string", Enum: anySlice(model.Types())},
	},
}

func anySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func schemaFor[T any]() *jsonschema.Schema {
	s, err := jsonschema.For[T](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[json.RawMessage](): blockSchema,
		reflect.TypeFor[model.Block]():     {Type: "object", Description: "A block: id, type and its type-specific fields"},
		reflect.TypeFor[templateID]():      {Type: "string", Enum: anySlice(notetemplates.IDs())},
	}})
	if err != nil {
		panic(err)
	}
	return s
}

type userKey struct{}

func userOf(ctx context.Context) string {
	uid, _ := ctx.Value(userKey{}).(string)
	return uid
}

func (s *Server) userID(req *mcp.CallToolRequest) (string, error) {
	if req != nil && req.Extra != nil && req.Extra.TokenInfo != nil && req.Extra.TokenInfo.UserID != "" {
		return req.Extra.TokenInfo.UserID, nil
	}
	if s.localUser != "" {
		return s.localUser, nil
	}
	return "", errors.New("authentication required: connect with a Folio token (create one on the Connect page)")
}

func addTool[In, Out any](srv *Server, s *mcp.Server, name, desc string, h mcp.ToolHandlerFor[In, Out]) {
	tool := &mcp.Tool{Name: name, Description: desc, InputSchema: schemaFor[In]()}
	if reflect.TypeFor[Out]() != reflect.TypeFor[any]() {
		tool.OutputSchema = schemaFor[Out]()
	}
	mcp.AddTool(s, tool, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		uid, err := srv.userID(req)
		if err != nil {
			var zero Out
			return nil, zero, err
		}
		ctx = context.WithValue(ctx, userKey{}, uid)
		res, out, err := h(ctx, req, in)
		if err != nil {
			slog.Warn("tool error", "tool", name, "err", err)
			err = friendly(err)
		}
		return res, out, err
	})
}

func friendly(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound) && strings.HasPrefix(err.Error(), store.ErrNotFound.Error()+":"):
		return err
	case errors.Is(err, store.ErrNotFound):
		return errors.New("notebook not found; call list_notebooks to see valid notebook IDs")
	}
	return err
}

func New(st *store.Store, lb *layout.Builder, home, publicURL, localUser string) *mcp.Server {
	srv := &Server{st: st, lb: lb, home: home, publicURL: strings.TrimSuffix(publicURL, "/"), localUser: localUser, renders: account.NewLimiter(30, time.Minute), seen: map[string]time.Time{}}
	s := mcp.NewServer(&mcp.Implementation{Name: "folio", Version: "0.1.0"}, &mcp.ServerOptions{Instructions: instructions})
	srv.register(s)
	srv.registerEdit(s)
	s.AddResource(&mcp.Resource{URI: "folio://guide", Name: "authoring-guide", Title: "Folio authoring guide", MIMEType: "text/markdown"},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "folio://guide", MIMEType: "text/markdown", Text: guide}}}, nil
		})
	return s
}

type BlockPage struct {
	ID       string  `json:"id"`
	Page     int     `json:"page"`
	HeightMM float64 `json:"height_mm,omitempty"`
	MaxChars int     `json:"max_chars_per_line,omitempty"` // code blocks: longer lines wrap
}

type LayoutSummary struct {
	PageCount      int         `json:"page_count"`
	Blocks         []BlockPage `json:"blocks"`
	PageFill       []float64   `json:"page_fill_pct"`
	LastPageFill   float64     `json:"last_page_fill_pct"`
	LastPageFreeMM float64     `json:"last_page_free_mm"`
	CanvasMM       []float64   `json:"canvas_mm,omitempty"`
}

type MutationResult struct {
	Version            int           `json:"version"`
	ChangedBlockIDs    []string      `json:"changed_block_ids"`
	DeletedBlockIDs    []string      `json:"deleted_block_ids,omitempty"`
	Layout             LayoutSummary `json:"layout"`
	Warnings           []string      `json:"warnings"`
	LayoutHints        []string      `json:"layout_hints,omitempty"`
	NotebookGuidelines string        `json:"notebook_guidelines,omitempty"`
	TemplateChecklist  string        `json:"template_checklist,omitempty"`
}

func (s *Server) mutate(ctx context.Context, id string, expected *int, tool, summary string, fn func(nb *store.Notebook, bs []model.Block) ([]model.Block, []string, error)) (MutationResult, error) {
	var changed []string
	nb, bs, err := s.st.Mutate(userOf(ctx), id, expected, tool, summary, func(nb *store.Notebook, bs []model.Block) ([]model.Block, error) {
		next, ch, err := fn(nb, bs)
		changed = ch
		return next, err
	})
	if err != nil {
		return MutationResult{}, err
	}
	return s.result(ctx, nb, bs, changed), nil
}

func (s *Server) result(ctx context.Context, nb store.Notebook, bs []model.Block, changed []string) MutationResult {
	res := MutationResult{Version: nb.Version, ChangedBlockIDs: changed, Warnings: []string{}}
	if res.ChangedBlockIDs == nil {
		res.ChangedBlockIDs = []string{}
	}
	if s.firstWrite(userOf(ctx), nb.ID) {
		res.NotebookGuidelines = nb.Guidelines
		if t, ok := notetemplates.ByID(nb.Template); ok {
			res.TemplateChecklist = t.Checklist()
		}
	}
	r, err := s.build(ctx, nb, bs)
	if errors.Is(err, errLayoutPending) {
		res.Warnings = append(res.Warnings, fmt.Sprintf("saved as version %d, but the server is busy and layout is still being computed; do not repeat this write. Call get_layout_info in a few seconds for page fill and warnings before continuing", nb.Version))
		return res
	}
	if err != nil {
		res.Warnings = append(res.Warnings, "the change was saved but rendering failed: "+err.Error())
		return res
	}
	r = checked(nb, bs, r)
	res.Layout = LayoutSummary{PageCount: r.PageCount, PageFill: r.PageFill, LastPageFill: r.LastPageFill, LastPageFreeMM: r.LastPageFreeMM(), Blocks: []BlockPage{}}
	if nb.Format == "canvas" {
		res.Layout.CanvasMM = []float64{r.CanvasWMM, r.CanvasHMM}
	}
	res.Warnings = append(res.Warnings, r.Warnings...)
	res.LayoutHints = r.Hints()
	if cols, rows := r.TileGrid(); nb.Format == "canvas" && r.CanvasPPI(150, canvasRenderPx) < 90 && cols*rows > 1 {
		// Sessions never zoomed in on big canvases unprompted, so say when the overview is unreadable.
		res.LayoutHints = append(res.LayoutHints, fmt.Sprintf("canvas %.0f×%.0f mm is too big to read in one image: before finishing, check its labels and arrows with render_pages tiles (1-%d, %d across)", r.CanvasWMM, r.CanvasHMM, cols*rows, cols))
	}
	for _, id := range changed {
		res.Layout.Blocks = append(res.Layout.Blocks, BlockPage{id, r.Page(id), r.Height(id), r.CodeChars[id]})
		if b, ok := findAny(bs, id); ok {
			for _, k := range b.Children() {
				if r.CodeChars[k.ID] > 0 {
					res.Layout.Blocks = append(res.Layout.Blocks, BlockPage{ID: k.ID, Page: r.Page(k.ID), MaxChars: r.CodeChars[k.ID]})
				}
			}
		}
	}
	return res
}

// layoutBudget is how long a call waits for layout before answering without it, kept under
// the MCP client's own timeout (~30s observed). The build carries on and warms the cache.
var layoutBudget = 20 * time.Second

var errLayoutPending = errors.New("the server is busy and layout is still being computed; nothing was lost, retry in a few seconds")

func (s *Server) build(ctx context.Context, nb store.Notebook, bs []model.Block) (*layout.Result, error) {
	type built struct {
		r   *layout.Result
		err error
	}
	done := make(chan built, 1)
	go func() {
		r, err := s.lb.Build(context.WithoutCancel(ctx), nb, bs)
		done <- built{r, err}
	}()
	select {
	case b := <-done:
		return b.r, b.err
	case <-time.After(layoutBudget):
		return nil, errLayoutPending
	}
}

func validTheme(theme string) error {
	_, err := layout.ThemeByName(theme)
	return err
}

func validDensity(density string) error {
	if !slices.Contains(store.Densities, density) {
		return fmt.Errorf("unknown density %q; valid: %s", density, strings.Join(store.Densities, ", "))
	}
	return nil
}

func validMode(mode string) error {
	if !slices.Contains(layout.Modes, mode) {
		return fmt.Errorf("unknown mode %q; valid: dark, light", mode)
	}
	return nil
}

func validFormat(format string) error {
	if !slices.Contains(store.Formats, format) {
		return fmt.Errorf("unknown format %q; valid: %s", format, strings.Join(store.Formats, ", "))
	}
	return nil
}

func validPaper(paper string) error {
	if !slices.Contains(papers, paper) {
		return fmt.Errorf("unknown paper %q; valid: %s", paper, strings.Join(papers, ", "))
	}
	return nil
}

func newIDs(bs []model.Block) []string {
	ids := make([]string, len(bs))
	for i := range bs {
		bs[i].ID = model.NewID("b_")
		bs[i] = bs[i].RenewIDs(func(string) bool { return false })
		ids[i] = bs[i].ID
	}
	return ids
}

func parentOf(bs []model.Block, id string) int {
	for i, b := range bs {
		for _, k := range b.Children() {
			if k.ID == id {
				return i
			}
		}
	}
	return -1
}

func findAny(bs []model.Block, id string) (model.Block, bool) {
	if i := indexOf(bs, id); i >= 0 {
		return bs[i], true
	}
	if p := parentOf(bs, id); p >= 0 {
		for _, k := range bs[p].Children() {
			if k.ID == id {
				return k, true
			}
		}
	}
	return model.Block{}, false
}

func revalidate(b model.Block) (model.Block, error) {
	js, _ := json.Marshal(b)
	nb, err := model.Parse(js)
	if err != nil {
		return b, fmt.Errorf("two_column %s: %v", b.ID, err)
	}
	nb.ID, nb.Position, nb.CreatedAt = b.ID, b.Position, b.CreatedAt
	return nb, nil
}
