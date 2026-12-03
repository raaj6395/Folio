package layout

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/raaj6395/folio/internal/model"
)

const contentBottomMM = pageHeightMM - marginTopMM

type mark struct {
	ID     string  `json:"id"`
	K      string  `json:"k"`
	Page   int     `json:"page"`
	Y      float64 `json:"y"`
	X      float64 `json:"x"`
	Need   float64 `json:"need"` // k "w" (table), "code": the narrowest width and the width it has, in pt
	Have   float64 `json:"have"`
	Pt     float64 `json:"pt"`     // k "s": font size at the block's start
	W      float64 `json:"w"`      // k "img": a diagram image's width in pt
	Lines  int     `json:"lines"`  // k "code"
	Widest float64 `json:"widest"` // k "code": the widest line, unwrapped, in pt
	Wrap   int     `json:"wrap"`   // k "code": first line (1-based) that wraps, 0 if none
	Wraps  int     `json:"wraps"`  // k "code": how many lines wrap
	Chars  int     `json:"chars"`  // k "code": monospace characters that fit on one line
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

func fillPct(mm float64) float64 {
	return round1(min(100, max(0, (mm-marginTopMM)/contentHeightMM*100)))
}

var unbreakable = []string{"callout", "code", "table", "diagram", "qa", "fill_in", "two_column", "bullets", "numbered"}

func analyze(marks []mark, blocks []model.Block, density string) *Result {
	r := &Result{Blocks: []Pos{}, Warnings: []string{}}
	idx := map[string]int{}
	for _, b := range blocks {
		idx[b.ID] = len(r.Blocks)
		p := Pos{ID: b.ID, Type: b.Type}
		if b.Type == "heading" {
			var h model.Heading
			json.Unmarshal(b.Data, &h)
			p.Level = h.Level
		}
		r.Blocks = append(r.Blocks, p)
	}
	var endPage int
	var endY float64
	for _, m := range marks {
		mm := m.Y * 25.4 / 72
		if m.ID == "_end" {
			endPage, endY = m.Page, mm
			continue
		}
		if m.K != "s" && m.K != "e" {
			continue
		}
		i, ok := idx[m.ID]
		if !ok {
			if m.K == "s" {
				r.Nested = append(r.Nested, Pos{ID: m.ID, Page: m.Page, YMM: round1(mm), XMM: round1(m.X * 25.4 / 72)})
			}
			continue
		}
		p := &r.Blocks[i]
		if m.K == "s" {
			p.Page, p.YMM, p.XMM = m.Page, round1(mm), round1(m.X*25.4/72)
		} else {
			p.EndPage, p.EndYMM = m.Page, round1(mm)
		}
	}
	r.PageCount = endPage
	r.PageFill = make([]float64, endPage)
	for _, p := range r.Blocks {
		if p.Page == 0 || p.Type == "page_break" {
			continue
		}
		for pg := p.Page; pg < p.EndPage && pg <= endPage; pg++ {
			r.PageFill[pg-1] = 100
		}
		if p.EndPage >= 1 && p.EndPage <= endPage {
			r.PageFill[p.EndPage-1] = max(r.PageFill[p.EndPage-1], fillPct(p.EndYMM))
		}
	}
	if endPage > 0 {
		r.LastPageFill = r.PageFill[endPage-1]
		if r.LastPageFill == 0 {
			r.LastPageFill = fillPct(endY)
		}
	}
	r.Issues = append(checks(r, density), wideIssues(marks, r)...)
	r.Warnings = warningsOf(r.Issues)
	return r
}

// wideIssues reports tables whose columns can't fit the width they have, even fully wrapped,
// code with a token too long to wrap or a line that wraps, and hidden answers that floated
// to another page than their question. It also records each code block's line width.
func wideIssues(marks []mark, r *Result) []Issue {
	var is []Issue
	for _, m := range marks {
		if m.K == "code" {
			if r.CodeChars == nil {
				r.CodeChars = map[string]int{}
			}
			r.CodeChars[m.ID] = m.Chars
		}
		switch {
		case m.K == "code" && m.Wrap > 0 && m.Need <= m.Have+1:
			more := ""
			if m.Wraps > 1 {
				more = fmt.Sprintf(" (and %d more)", m.Wraps-1)
			}
			is = append(is, Issue{"code_line_wrap", r.Page(m.ID), []string{m.ID},
				fmt.Sprintf("code %s line %d%s is longer than the %d characters that fit, so it wraps mid-statement", m.ID, m.Wrap, more, m.Chars),
				fmt.Sprintf("break or shorten lines to at most %d characters (max_chars=%d)", m.Chars, m.Chars)})
		case m.K == "ans" && r.Page(m.ID) != 0 && m.Page != r.Page(m.ID):
			is = append(is, Issue{"hidden_answer_moved", r.Page(m.ID), []string{m.ID},
				fmt.Sprintf("qa %s is on page %d but its hidden answer had no room and floated to page %d", m.ID, r.Page(m.ID), m.Page),
				"free some space on that page (shorten a block above), or set hide_answer to false"})
		case m.K == "w":
			is = append(is, Issue{"wide_table", r.Page(m.ID), []string{m.ID},
				fmt.Sprintf("table %s needs at least %.0fmm but only %.0fmm fits, so its columns overlap", m.ID, m.Need*25.4/72, m.Have*25.4/72),
				"drop or merge columns, or shorten long words and headers"})
		case m.K == "code" && m.Need > m.Have+1:
			is = append(is, Issue{"wide_code", r.Page(m.ID), []string{m.ID},
				fmt.Sprintf("code %s has a token %.0fmm wide in a %.0fmm box: it runs past the edge and is cut off", m.ID, m.Need*25.4/72, m.Have*25.4/72),
				"break the long line with spaces or a line break, or shorten the identifier/string"})
		}
	}
	return is
}

// analyzeCanvas lays out positions like analyze, but a canvas has one page and no page checks.
func analyzeCanvas(marks []mark, blocks []model.Block, density string, widthMM float64) *Result {
	r := analyze(marks, blocks, density)
	endY := marginTopMM
	for _, m := range marks {
		if m.ID == "_end" {
			endY = m.Y * 25.4 / 72
		}
	}
	r.PageCount, r.PageFill, r.LastPageFill = 1, []float64{100}, 100
	r.CanvasWMM, r.CanvasHMM = round1(widthMM), round1(endY+CanvasMarginMM)
	is := crampedIssues(r.Blocks, density)
	for _, p := range r.Blocks {
		if p.Type == "page_break" {
			is = append(is, Issue{"page_break_ignored", 1, []string{p.ID}, fmt.Sprintf("page_break %s has no effect on a canvas", p.ID), "delete it; use a divider or spacer to separate parts"})
		}
	}
	if r.CanvasWMM > MaxCanvasMM || r.CanvasHMM > MaxCanvasMM {
		is = append(is, Issue{"canvas_too_large", 1, nil, fmt.Sprintf("the canvas is %.0f×%.0f mm, over %.0f mm on a side: hard to read and slow to render", r.CanvasWMM, r.CanvasHMM, MaxCanvasMM),
			"split it into several canvases, or group nodes into D2 containers and simplify"})
	}
	is = append(is, wideIssues(marks, r)...)
	r.Issues, r.Warnings = is, warningsOf(is)
	return r
}

type Issue struct {
	Check   string   `json:"check"`
	Page    int      `json:"page"`
	Blocks  []string `json:"blocks,omitempty"`
	Problem string   `json:"problem"`
	Fix     string   `json:"fix"`
}

func (i Issue) String() string { return i.Problem + "; " + i.Fix }

func warningsOf(issues []Issue) []string {
	ws := []string{}
	for _, i := range issues {
		ws = append(ws, i.String())
	}
	return ws
}

func visibleGap(p, n Pos) float64 {
	g := n.YMM - p.EndYMM
	if insetTypes[p.Type] {
		g -= BoxInsetMM
	}
	if insetTypes[n.Type] {
		g -= BoxInsetMM
	}
	return g
}

func checks(r *Result, density string) []Issue {
	var is []Issue
	add := func(check string, page int, blocks []string, problem, fix string) {
		is = append(is, Issue{check, page, blocks, problem, fix})
	}
	bs := r.Blocks
	for i, p := range bs {
		if p.Type == "heading" && i+1 < len(bs) && bs[i+1].Page > p.Page && bs[i+1].Type != "page_break" {
			add("orphan_heading", p.Page, []string{p.ID}, fmt.Sprintf("heading %s is the last thing on page %d; its content starts on page %d", p.ID, p.Page, bs[i+1].Page),
				"keep it with its content: shorten something above it, or insert a page_break before it")
		}
		if p.EndYMM > contentBottomMM+1 {
			add("overflow", p.EndPage, []string{p.ID}, fmt.Sprintf("block %s (%s) runs past the bottom of page %d", p.ID, p.Type, p.EndPage),
				"it is taller than a page, so split it into smaller blocks")
		}
	}
	is = append(is, crampedIssues(bs, density)...)
	is = append(is, spillIssues(r)...)
	for pg := 1; pg < r.PageCount; pg++ {
		fill := r.PageFill[pg-1]
		lastOnPage := -1
		for i, p := range bs {
			if p.Page == pg || p.EndPage == pg {
				lastOnPage = i
			}
		}
		if lastOnPage >= 0 && bs[lastOnPage].Type == "page_break" {
			if fill < UnderFilledPct {
				add("under_filled", pg, []string{bs[lastOnPage].ID}, fmt.Sprintf("page %d is only %.0f%% full because page_break %s ends it", pg, fill, bs[lastOnPage].ID),
					"add content, move a block from the next section here, convert part of it to two_column, or delete that page_break")
			}
			continue
		}
		if fill < AlmostEmptyPct {
			add("almost_empty", pg, nil, fmt.Sprintf("page %d is almost empty (%.0f%% used) in the middle of the notebook", pg, fill),
				"likely a bad break: check for a page_break or an oversized block right after it")
			continue
		}
		if lastOnPage+1 >= len(bs) {
			continue
		}
		next := bs[lastOnPage+1]
		if fill < UnderFilledPct && next.Type == "heading" && next.Level == 1 && next.Page == pg+1 {
			add("under_filled", pg, []string{next.ID}, fmt.Sprintf("page %d is only %.0f%% full and the next page starts H1 %s", pg, fill, next.ID),
				"add content, convert part of the section to two_column, or merge it with the next section")
			continue
		}
		if fill >= PushedBlockFillPct {
			continue
		}
		h := next.EndYMM - next.YMM
		if next.EndPage > next.Page {
			h = contentBottomMM - next.YMM
		}
		if slices.Contains(unbreakable, next.Type) && next.Page == pg+1 {
			add("pushed_block", pg, []string{next.ID}, fmt.Sprintf("block %s (%s, %.0fmm tall) did not fit at the bottom of page %d and moved to page %d, leaving page %d %.0f%% empty", next.ID, next.Type, h, pg, pg+1, pg, 100-fill),
				"shorten it, split it, or move a smaller block before it")
		}
	}
	content := 0 // blocks other than headings and spacing: a lone diagram has nothing to crowd out
	for _, p := range bs {
		if !stackSkip[p.Type] && p.Type != "heading" {
			content++
		}
	}
	for _, p := range bs {
		if p.Type == "diagram" && content > 1 && p.Page == p.EndPage && p.EndYMM-p.YMM > OversizedDiagramFrac*contentHeightMM {
			add("oversized_diagram", p.Page, []string{p.ID}, fmt.Sprintf("diagram %s is %.0fmm tall, %.0f%% of the page", p.ID, p.EndYMM-p.YMM, (p.EndYMM-p.YMM)/contentHeightMM*100),
				`use size "half" inside a two_column next to its explanation, or add "direction: right" to the source`)
		}
	}
	is = append(is, monotoneIssues(r)...)
	is = append(is, structureIssues(bs)...)
	return is
}

// structureIssues: each page holds one H1 section, so two H1s on a page usually means a
// section was moved onto it.
func structureIssues(bs []Pos) []Issue {
	var is []Issue
	h1s := map[int][]string{}
	var pages []int
	for _, p := range bs {
		if p.Type == "heading" && p.Level == 1 {
			if h1s[p.Page] == nil {
				pages = append(pages, p.Page)
			}
			h1s[p.Page] = append(h1s[p.Page], p.ID)
		}
	}
	for _, pg := range pages {
		if ids := h1s[pg]; len(ids) > 1 {
			is = append(is, Issue{"multiple_h1_on_page", pg, ids[1:], fmt.Sprintf("page %d has %d H1 headings (%s); each H1 section gets its own page", pg, len(ids), strings.Join(ids, ", ")),
				"demote the later one(s) to level 2, or insert a page_break before each; if a section was moved here, check that the page it left still starts with an H1"})
		}
	}
	return is
}

func crampedIssues(bs []Pos, density string) []Issue {
	if density == "compact" {
		return nil
	}
	var is []Issue
	byPage := map[int][]string{}
	var pages []int
	for i := 1; i < len(bs); i++ {
		p, n := bs[i-1], bs[i]
		if n.Page == 0 || p.EndPage != n.Page || crampedSkipPrev[p.Type] {
			continue
		}
		min := MinBoxGapMM
		switch {
		case n.Type == "heading" && n.Level == 2:
			min = MinHeadingGapMM
		case !crampedNext[n.Type]:
			continue
		}
		if visibleGap(p, n) < min {
			if byPage[n.Page] == nil {
				pages = append(pages, n.Page)
			}
			byPage[n.Page] = append(byPage[n.Page], n.ID)
		}
	}
	fix := `insert {"type":"spacer","size":"medium"} before them`
	if density == "" || density == "legacy" {
		fix = `switch this notebook to density "comfortable" with set_theme (it adds the gaps automatically), or ` + fix
	}
	for _, pg := range pages {
		ids := byPage[pg]
		is = append(is, Issue{"cramped", pg, ids, fmt.Sprintf("page %d: %d element(s) start with almost no space above them (%s)", pg, len(ids), strings.Join(ids, ", ")), fix})
	}
	return is
}

func spillIssues(r *Result) []Issue {
	var is []Issue
	bs := r.Blocks
	start := 0
	for i := 0; i <= len(bs); i++ {
		if i < len(bs) && !(bs[i].Type == "heading" && bs[i].Level == 1 && i > start) {
			continue
		}
		sec := bs[start:i]
		start = i
		first, last := -1, -1
		for j, p := range sec {
			if p.Page == 0 || p.Type == "page_break" {
				continue
			}
			if first < 0 {
				first = j
			}
			last = j
		}
		if first < 0 || sec[last].EndPage <= sec[first].Page {
			continue
		}
		lp := sec[last].EndPage
		part := fillPct(sec[last].EndYMM)
		if part >= SpillOverPct || startsAfterBreak(bs, lp) {
			continue
		}
		if i == len(bs) && lp == r.PageCount {
			is = append(is, Issue{"spill_over", lp, []string{sec[last].ID}, fmt.Sprintf("the last page (%d) is only %.0f%% full: a little content spilled over", lp, part),
				"trim or tighten something earlier to save a page, shrink a diagram, or keep writing"})
			continue
		}
		head := sec[first].ID
		is = append(is, Issue{"spill_over", lp, []string{head}, fmt.Sprintf("section %s spills only %.0f%% onto page %d", head, part, lp),
			"tighten spacing or shrink a diagram in that section so it fits on its own page"})
	}
	return is
}

func monotoneIssues(r *Result) []Issue {
	var is []Issue
	for pg := 1; pg <= r.PageCount; pg++ {
		run, best, paired := 0, 0, false
		var diagrams []string
		for _, p := range r.Blocks {
			if p.Page != pg || stackSkip[p.Type] {
				continue
			}
			if p.Type == "two_column" {
				paired = true
				run = 0
				continue
			}
			if p.Type == "diagram" {
				diagrams = append(diagrams, p.ID)
			}
			run++
			best = max(best, run)
		}
		if !paired && len(diagrams) > 0 && best >= MonotoneRun {
			is = append(is, Issue{"monotone_stack", pg, diagrams, fmt.Sprintf("page %d is one long top-to-bottom stack of %d full-width blocks", pg, best),
				`pair the diagram with its explanation in a two_column (diagram size "half" on one side, steps, bullets or a callout on the other)`})
		}
	}
	return is
}

type PageReport struct {
	Page    int     `json:"page"`
	FillPct float64 `json:"fill_pct"`
	Score   int     `json:"score"`
	Issues  []Issue `json:"issues"`
}

func (r *Result) Report() (int, []PageReport) {
	pages := make([]PageReport, r.PageCount)
	for i := range pages {
		pages[i] = PageReport{Page: i + 1, FillPct: r.PageFill[i], Issues: []Issue{}}
	}
	for _, is := range r.Issues {
		if is.Page >= 1 && is.Page <= r.PageCount {
			pages[is.Page-1].Issues = append(pages[is.Page-1].Issues, is)
		}
	}
	total := 0
	for i := range pages {
		s := 100.0
		for _, is := range pages[i].Issues {
			s -= penalty[is.Check]
		}
		if i+1 < r.PageCount && pages[i].FillPct < TargetFillPct {
			s -= (TargetFillPct - pages[i].FillPct) / 3
		}
		pages[i].Score = int(max(0, min(100, s)) + 0.5)
		total += pages[i].Score
	}
	if len(pages) == 0 {
		return 100, pages
	}
	return (total + len(pages)/2) / len(pages), pages
}

// With returns a copy of r with extra issues listed first, so they win the hint slots;
// r itself may be cached and stays untouched. Checks without a penalty don't lower the score.
func (r *Result) With(extra []Issue) *Result {
	if len(extra) == 0 {
		return r
	}
	c := *r
	c.Issues = slices.Concat(extra, r.Issues)
	c.Warnings = slices.Concat(warningsOf(extra), r.Warnings)
	return &c
}

func (r *Result) Hints() []string {
	var hs []string
	for _, is := range r.Issues {
		if len(hs) == MaxHints {
			break
		}
		h := fmt.Sprintf("p%d %s: %s", is.Page, is.Check, is.Fix)
		if len(is.Blocks) > 0 {
			h = fmt.Sprintf("p%d %s (%s): %s", is.Page, is.Check, strings.Join(is.Blocks, ", "), is.Fix)
		}
		hs = append(hs, h)
	}
	return hs
}

func startsAfterBreak(bs []Pos, page int) bool {
	for i, p := range bs {
		if p.Page == page && p.Type != "page_break" {
			return i > 0 && bs[i-1].Type == "page_break"
		}
	}
	return false
}
