package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/raaj6395/folio/internal/layout"
	"github.com/raaj6395/folio/internal/notetemplates"
	"github.com/raaj6395/folio/internal/store"
)

type client struct {
	t  *testing.T
	cs *mcp.ClientSession
}

func newClient(t *testing.T) *client {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "folio.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	lb, err := layout.New(home)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	stp, ctp := mcp.NewInMemoryTransports()
	if _, err := New(st, lb, home, "", store.LocalUser).Connect(ctx, stp, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, ctp, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return &client{t, cs}
}

func (c *client) raw(name string, args any) *mcp.CallToolResult {
	c.t.Helper()
	res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		c.t.Fatalf("%s: %v", name, err)
	}
	return res
}

func (c *client) call(name string, args any, out any) {
	c.t.Helper()
	res := c.raw(name, args)
	if res.IsError {
		c.t.Fatalf("%s returned error: %s", name, res.Content[0].(*mcp.TextContent).Text)
	}
	if out != nil {
		js, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(js, out); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *client) callErr(name string, args any) string {
	c.t.Helper()
	res := c.raw(name, args)
	if !res.IsError {
		c.t.Fatalf("%s: expected an error", name)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

func blocksArg(js string) []json.RawMessage {
	var bs []json.RawMessage
	if err := json.Unmarshal([]byte(js), &bs); err != nil {
		panic(err)
	}
	return bs
}

func TestM1Flow(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "REST APIs"}, &nb)
	if nb.Theme != "clean" || nb.Version != 1 {
		t.Fatalf("create: %+v", nb)
	}

	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[
		{"type":"heading","level":1,"text":"REST"},
		{"type":"paragraph","text":"Resources and **verbs**."},
		{"type":"page_break"},
		{"type":"callout","variant":"tip","body":["Use nouns."]}
	]`)}, &res)
	if res.Version != 2 || len(res.ChangedBlockIDs) != 4 || res.Layout.PageCount != 2 || res.Layout.Blocks[3].Page != 2 {
		t.Fatalf("append: %+v", res)
	}

	msg := c.callErr("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"paragraph","text":"ok"},{"type":"heading","level":7,"text":"x"}]`)})
	if !strings.Contains(msg, "block[1] (heading): level must be 1, 2 or 3") {
		t.Fatalf("validation message: %s", msg)
	}

	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if len(out.Blocks) != 4 || out.Version != 2 || out.Blocks[1].Summary != "Resources and verbs." || out.Blocks[3].Page != 2 {
		t.Fatalf("outline: %+v", out)
	}

	r := c.raw("render_pages", map[string]any{"notebook_id": nb.ID, "pages": []int{1, 2}})
	if r.IsError || len(r.Content) != 4 {
		t.Fatalf("render: %+v", r)
	}
	if img, ok := r.Content[1].(*mcp.ImageContent); !ok || !bytes.HasPrefix(img.Data, []byte("\x89PNG")) {
		t.Fatalf("render content: %T", r.Content[1])
	}
	if msg := c.callErr("render_pages", map[string]any{"notebook_id": nb.ID, "pages": []int{3}}); !strings.Contains(msg, "has 2 page(s)") {
		t.Fatal(msg)
	}

	var exp ExportOut
	c.call("export_pdf", map[string]any{"notebook_id": nb.ID}, &exp)
	if data, err := os.ReadFile(exp.Path); err != nil || !bytes.HasPrefix(data, []byte("%PDF")) || !strings.Contains(exp.Path, "rest-apis-") {
		t.Fatalf("export: %s %v", exp.Path, err)
	}

	var list ListOut
	c.call("list_notebooks", map[string]any{}, &list)
	if len(list.Notebooks) != 1 || list.Notebooks[0].PageCount != 2 || list.Notebooks[0].BlockCount != 4 {
		t.Fatalf("list: %+v", list)
	}

	if msg := c.callErr("get_outline", map[string]any{"notebook_id": "n_nope"}); !strings.Contains(msg, "list_notebooks") {
		t.Fatal(msg)
	}
	g := c.raw("get_authoring_guide", map[string]any{})
	if !strings.Contains(g.Content[0].(*mcp.TextContent).Text, "Block types") {
		t.Fatal("guide missing")
	}
}

func (c *client) summaries(id string) string {
	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": id}, &out)
	var s []string
	for _, b := range out.Blocks {
		s = append(s, b.Summary)
	}
	return strings.Join(s, "|")
}

func TestM2Editing(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "Edit"}, &nb)
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[
		{"type":"paragraph","text":"a"},{"type":"paragraph","text":"b"},{"type":"paragraph","text":"c"}]`)}, &res)
	a, b, cc := res.ChangedBlockIDs[0], res.ChangedBlockIDs[1], res.ChangedBlockIDs[2]

	c.call("insert_blocks", map[string]any{"notebook_id": nb.ID, "after_block_id": a, "blocks": blocksArg(`[{"type":"paragraph","text":"a2"}]`)}, &res)
	c.call("insert_blocks", map[string]any{"notebook_id": nb.ID, "after_block_id": "start", "blocks": blocksArg(`[{"type":"paragraph","text":"s"}]`)}, &res)
	if got := c.summaries(nb.ID); got != "s|a|a2|b|c" {
		t.Fatalf("after inserts: %s", got)
	}

	c.call("update_block", map[string]any{"notebook_id": nb.ID, "block_id": b, "block": json.RawMessage(`{"type":"heading","level":2,"text":"B"}`)}, &res)
	if got := c.summaries(nb.ID); got != "s|a|a2|H2 B|c" {
		t.Fatalf("after update: %s", got)
	}

	c.call("move_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{cc, a}, "after_block_id": "start"}, &res)
	if got := c.summaries(nb.ID); got != "a|c|s|a2|H2 B" {
		t.Fatalf("after move: %s", got)
	}
	if res.ChangedBlockIDs[0] != a {
		t.Fatalf("move should report document order: %v", res.ChangedBlockIDs)
	}

	c.call("delete_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{b}}, &res)
	if got := c.summaries(nb.ID); got != "a|c|s|a2" {
		t.Fatalf("after delete: %s", got)
	}
	if msg := c.callErr("delete_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{b}}); !strings.Contains(msg, "not found: "+b) {
		t.Fatal(msg)
	}

	var rb map[string][]ReadBlock
	c.call("read_blocks", map[string]any{"notebook_id": nb.ID, "from_block_id": cc, "count": 2}, &rb)
	if len(rb["blocks"]) != 2 || rb["blocks"][0].Block.ID != cc || rb["blocks"][0].Page != 1 {
		t.Fatalf("read: %+v", rb)
	}

	c.call("undo", map[string]any{"notebook_id": nb.ID}, &res)
	if got := c.summaries(nb.ID); got != "a|c|s|a2|H2 B" {
		t.Fatalf("undo delete: %s", got)
	}
	c.call("undo", map[string]any{"notebook_id": nb.ID}, &res)
	if got := c.summaries(nb.ID); got != "s|a|a2|H2 B|c" {
		t.Fatalf("undo move: %s", got)
	}

	var vs map[string][]map[string]any
	c.call("list_versions", map[string]any{"notebook_id": nb.ID, "limit": 3}, &vs)
	if len(vs["versions"]) != 3 || vs["versions"][0]["tool_name"] != "undo" {
		t.Fatalf("versions: %+v", vs)
	}
	c.call("restore_version", map[string]any{"notebook_id": nb.ID, "version": 2}, &res)
	if got := c.summaries(nb.ID); got != "a|b|c" {
		t.Fatalf("restore: %s", got)
	}

	stale := 1
	if msg := c.callErr("append_blocks", map[string]any{"notebook_id": nb.ID, "expected_version": stale, "blocks": blocksArg(`[{"type":"divider"}]`)}); !strings.Contains(msg, fmt.Sprintf("notebook is at version %d", res.Version)) {
		t.Fatal(msg)
	}
}

func TestDiagrams(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "D"}, &nb)
	msg := c.callErr("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"paragraph","text":"x"},{"type":"diagram","source":"a -> b\nc ->"}]`)})
	if !strings.Contains(msg, "block[1] (diagram): D2 error: 2:") {
		t.Fatal(msg)
	}
	var res MutationResult
	// A diagram-only notebook gets no size hint: there is nothing for the diagram to crowd out.
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"diagram","source":"client -> api: request\napi -> db","size":"half","caption":"Flow"}]`)}, &res)
	if len(res.Warnings) != 0 || len(res.LayoutHints) != 0 {
		t.Fatalf("lone diagram: %+v", res)
	}
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"paragraph","text":"Then it grows."}]`)}, &res)
	if res.Layout.PageCount != 1 || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "% of the page") || len(res.LayoutHints) != 1 || !strings.HasPrefix(res.LayoutHints[0], "p1 oversized_diagram (") {
		t.Fatalf("%+v", res)
	}
	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Blocks[0].Summary != "diagram: ~3 nodes, Flow" {
		t.Fatal(out.Blocks[0].Summary)
	}
	r := c.raw("preview_diagram", map[string]any{"source": "direction: right\na -> b"})
	if r.IsError || len(r.Content) != 3 || !strings.Contains(r.Content[0].(*mcp.TextContent).Text, "labels ~") {
		t.Fatalf("%+v", r.Content)
	}
	if geo := r.Content[2].(*mcp.TextContent).Text; !strings.Contains(geo, `"findings":[]`) || !strings.Contains(geo, `"src":"a","dst":"b"`) || !strings.Contains(geo, "+--") {
		t.Fatalf("preview geometry: %s", geo)
	}
	if msg := c.callErr("preview_diagram", map[string]any{"source": "a -> "}); !strings.Contains(msg, "D2 error") {
		t.Fatal(msg)
	}
}

func TestThemes(t *testing.T) {
	c := newClient(t)
	var th ThemesOut
	c.call("list_themes", map[string]any{}, &th)
	if len(th.Themes) != 3 || len(th.Papers) != 4 {
		t.Fatalf("%+v", th)
	}
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "T", "theme": "dotgrid"}, &nb)
	if nb.Paper != "dotted" {
		t.Fatal(nb.Paper)
	}
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"paragraph","text":"x"}]`)}, &res)
	c.call("set_theme", map[string]any{"notebook_id": nb.ID, "theme": "notebook"}, &res)
	var list ListOut
	c.call("list_notebooks", map[string]any{}, &list)
	if got := list.Notebooks[0]; got.Theme != "notebook" || got.Paper != "ruled" || got.PageCount != 1 {
		t.Fatalf("%+v", got)
	}
	c.call("undo", map[string]any{"notebook_id": nb.ID}, &res)
	c.call("list_notebooks", map[string]any{}, &list)
	if got := list.Notebooks[0]; got.Theme != "dotgrid" || got.Paper != "dotted" {
		t.Fatalf("undo theme: %+v", got)
	}
	if msg := c.callErr("set_theme", map[string]any{"notebook_id": nb.ID, "theme": "fancy"}); !strings.Contains(msg, "valid themes: clean, notebook, dotgrid") {
		t.Fatal(msg)
	}
}

func TestTwoColumn(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "TC"}, &nb)
	if msg := c.callErr("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"two_column","left":[{"type":"heading","level":2,"text":"x"}],"right":[{"type":"paragraph","text":"y"}]}]`)}); !strings.Contains(msg, "left[0] (heading): only level 3 headings are allowed inside two_column") {
		t.Fatal(msg)
	}
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[
		{"type":"two_column","left":[{"type":"paragraph","text":"left text"},{"type":"diagram","source":"a -> b","size":"half"}],
		 "right":[{"type":"callout","variant":"tip","body":["right tip"]},{"type":"qa","question":"q?","answer":"a"}]},
		{"type":"paragraph","text":"after"}]`)}, &res)
	tc := res.ChangedBlockIDs[0]
	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if len(out.Blocks) != 6 || out.Blocks[1].Parent != tc || out.Blocks[1].Page != 1 || out.Blocks[3].Type != "callout" {
		t.Fatalf("outline: %+v", out.Blocks)
	}
	left := out.Blocks[1].ID
	c.call("update_block", map[string]any{"notebook_id": nb.ID, "block_id": left, "block": json.RawMessage(`{"type":"paragraph","text":"edited left"}`)}, &res)
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Blocks[1].ID != left || out.Blocks[1].Summary != "edited left" {
		t.Fatalf("nested update: %+v", out.Blocks[1])
	}
	if msg := c.callErr("update_block", map[string]any{"notebook_id": nb.ID, "block_id": left, "block": json.RawMessage(`{"type":"divider"}`)}); !strings.Contains(msg, "type divider is not allowed inside two_column") {
		t.Fatal(msg)
	}
	var rb map[string][]ReadBlock
	c.call("read_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{out.Blocks[3].ID}}, &rb)
	if rb["blocks"][0].Block.Type != "callout" {
		t.Fatalf("%+v", rb)
	}
	c.call("delete_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{out.Blocks[4].ID}}, &res)
	if msg := c.callErr("delete_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{out.Blocks[3].ID}}); !strings.Contains(msg, "right column") {
		t.Fatal(msg)
	}
	if msg := c.callErr("move_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{left, out.Blocks[2].ID}, "after_block_id": "start"}); !strings.Contains(msg, "left column of two_column "+tc) {
		t.Fatal(msg)
	}
	var full map[string][]map[string]json.RawMessage
	c.call("read_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{tc}}, &full)
	js := full["blocks"][0]["block"]
	c.call("update_block", map[string]any{"notebook_id": nb.ID, "block_id": tc, "block": json.RawMessage(js)}, &res)
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Blocks[1].ID != left {
		t.Fatal("nested IDs must survive a round-trip update of the parent")
	}
}

func TestModes(t *testing.T) {
	c := newClient(t)
	var dark, light NotebookInfo
	c.call("create_notebook", map[string]any{"title": "D"}, &dark)
	c.call("create_notebook", map[string]any{"title": "L", "mode": "light"}, &light)
	if dark.Mode != "dark" || light.Mode != "light" {
		t.Fatalf("modes: %s %s", dark.Mode, light.Mode)
	}
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": dark.ID, "blocks": blocksArg(`[{"type":"paragraph","text":"x"},{"type":"diagram","source":"a -> b"}]`)}, &res)
	c.call("set_theme", map[string]any{"notebook_id": dark.ID, "theme": "clean", "mode": "light"}, &res)
	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": dark.ID}, &out)
	if out.Mode != "light" || out.Theme != "clean" {
		t.Fatalf("after switch: %+v", out)
	}
	c.call("set_theme", map[string]any{"notebook_id": dark.ID, "theme": "notebook"}, &res)
	c.call("get_outline", map[string]any{"notebook_id": dark.ID}, &out)
	if out.Mode != "light" {
		t.Fatal("set_theme without mode must keep the mode")
	}
	c.call("undo", map[string]any{"notebook_id": dark.ID}, &res)
	c.call("undo", map[string]any{"notebook_id": dark.ID}, &res)
	c.call("get_outline", map[string]any{"notebook_id": dark.ID}, &out)
	if out.Mode != "dark" {
		t.Fatalf("undo should restore dark, got %s", out.Mode)
	}
	if msg := c.callErr("create_notebook", map[string]any{"title": "X", "mode": "sepia"}); !strings.Contains(msg, "valid: dark, light") {
		t.Fatal(msg)
	}
	if r := c.raw("preview_diagram", map[string]any{"source": "a -> b", "mode": "light"}); r.IsError {
		t.Fatal("light preview failed")
	}
}

func TestRenameAndDeleteNotebook(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "Old"}, &nb)
	var renamed NotebookInfo
	c.call("rename_notebook", map[string]any{"notebook_id": nb.ID, "title": "New name"}, &renamed)
	if renamed.Title != "New name" || renamed.Version != 2 {
		t.Fatalf("rename: %+v", renamed)
	}
	if msg := c.callErr("delete_notebook", map[string]any{"notebook_id": nb.ID}); !strings.Contains(msg, "confirm: true") {
		t.Fatal(msg)
	}
	c.call("delete_notebook", map[string]any{"notebook_id": nb.ID, "confirm": true}, nil)
	var list ListOut
	c.call("list_notebooks", map[string]any{}, &list)
	if len(list.Notebooks) != 0 {
		t.Fatalf("deleted notebook still listed: %+v", list)
	}
}

func TestRenderRateLimit(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "R"}, &nb)
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"paragraph","text":"x"}]`)}, nil)
	for i := range 30 {
		if r := c.raw("render_pages", map[string]any{"notebook_id": nb.ID, "pages": []int{1}, "ppi": 30}); r.IsError {
			t.Fatalf("render %d failed early", i+1)
		}
	}
	if msg := c.callErr("render_pages", map[string]any{"notebook_id": nb.ID, "pages": []int{1}, "ppi": 30}); !strings.Contains(msg, "rendering limit reached") {
		t.Fatal(msg)
	}
}

func TestGuidelinesDensityAndCheckLayout(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "G"}, &nb)
	if nb.Density != "comfortable" {
		t.Fatalf("default density: %q", nb.Density)
	}
	if msg := c.callErr("create_notebook", map[string]any{"title": "x", "density": "legacy"}); !strings.Contains(msg, `unknown density "legacy"; valid: compact, comfortable, airy`) {
		t.Fatal(msg)
	}
	var g GuidelinesOut
	c.call("set_notebook_guidelines", map[string]any{"notebook_id": nb.ID, "text": "  British spelling. One idea per callout.  "}, &g)
	if g.Guidelines != "British spelling. One idea per callout." || g.Version != 2 {
		t.Fatalf("set guidelines: %+v", g)
	}
	if msg := c.callErr("set_notebook_guidelines", map[string]any{"notebook_id": nb.ID, "text": strings.Repeat("x", 2001)}); !strings.Contains(msg, "max 2000") {
		t.Fatal(msg)
	}
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"heading","level":1,"text":"Intro"},{"type":"paragraph","text":"Hello."}]`)}, &res)
	if res.NotebookGuidelines != g.Guidelines || len(res.LayoutHints) != 0 {
		t.Fatalf("first write must carry the guidelines and no hints: %+v", res)
	}
	res = MutationResult{}
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"paragraph","text":"Again."}]`)}, &res)
	if res.NotebookGuidelines != "" {
		t.Fatal("guidelines must only come with the first write of a session")
	}
	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Guidelines != g.Guidelines || out.Density != "comfortable" {
		t.Fatalf("outline: %+v", out)
	}
	c.call("get_notebook_guidelines", map[string]any{"notebook_id": nb.ID}, &g)
	if g.Guidelines != "British spelling. One idea per callout." {
		t.Fatalf("get guidelines: %+v", g)
	}

	var check CheckOut
	c.call("check_layout", map[string]any{"notebook_id": nb.ID}, &check)
	if check.Score != 100 || len(check.Pages) != 1 || len(check.Pages[0].Issues) != 0 {
		t.Fatalf("clean notebook: %+v", check)
	}
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"diagram","source":"client -> api: request\napi -> db","size":"half"}]`)}, &res)
	c.call("check_layout", map[string]any{"notebook_id": nb.ID, "pages": []int{1}}, &check)
	if check.Score >= 100 || check.Pages[0].Issues[0].Check != "oversized_diagram" || check.Pages[0].Issues[0].Fix == "" {
		t.Fatalf("diagram issue: %+v", check)
	}
	if msg := c.callErr("check_layout", map[string]any{"notebook_id": nb.ID, "pages": []int{9}}); !strings.Contains(msg, "page 9 does not exist") {
		t.Fatal(msg)
	}

	c.call("set_theme", map[string]any{"notebook_id": nb.ID, "theme": "clean", "density": "airy"}, &res)
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Density != "airy" || out.Guidelines != g.Guidelines {
		t.Fatalf("density change: %+v", out)
	}
}

// Every tool's schema rides along in every chat with Folio connected, so growth must be deliberate.
// Templates took it from 31,875 to 32,837 bytes; canvas (format, tiles, canvas_mm in every
// write result) to 34,066; inspect_render (output as text, no output schema) to 35,241.
// Raise the budget only on purpose.
func TestToolListBudget(t *testing.T) {
	c := newClient(t)
	tools, err := c.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(tools.Tools)
	// 41,000 since batch_update and patch: one-time ~5.5 KB that saves resending whole blocks per edit.
	if n := len(js); n > 41_000 {
		t.Fatalf("tools/list is %d bytes, budget 41,000", n)
	}
}

func TestLayoutRulesDelivered(t *testing.T) {
	c := newClient(t)
	ins := c.cs.InitializeResult().Instructions
	if n := strings.Count(ins, "\n") + 1; n > 40 {
		t.Fatalf("instructions are %d lines, want at most 40", n)
	}
	for _, rule := range []string{"page_break before every H1", "two_column", "60-95% page fill", "~6 nodes", "check_layout", "notebook_guidelines"} {
		if !strings.Contains(ins, rule) {
			t.Errorf("instructions miss %q", rule)
		}
	}
	g := c.raw("get_authoring_guide", map[string]any{})
	text := g.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "# Layout rules") || !strings.Contains(text, "Never let a diagram push the rest of its section onto the next page") || strings.Contains(text, "~8 nodes") {
		t.Fatal("authoring guide must end with the full layout rules and not contradict them")
	}
}

func TestSlowLayoutRepliesAfterSave(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "Busy"}, &nb)

	old := layoutBudget
	layoutBudget = time.Nanosecond
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"heading","level":1,"text":"Busy"}]`)}, &res)
	layoutBudget = old
	if res.Version != 2 || len(res.ChangedBlockIDs) != 1 || !strings.Contains(strings.Join(res.Warnings, " "), "do not repeat this write") {
		t.Fatalf("slow write should reply with version, IDs and a pending warning: %+v", res)
	}

	var info LayoutInfo
	c.call("get_layout_info", map[string]any{"notebook_id": nb.ID}, &info)
	if info.Version != 2 || info.PageCount != 1 {
		t.Fatalf("layout after background build: %+v", info)
	}
}

func TestTemplates(t *testing.T) {
	c := newClient(t)
	if msg := c.callErr("create_notebook", map[string]any{"title": "x", "template": "leetcode"}); !strings.Contains(msg, "dsa_problem") {
		t.Fatalf("unknown template should list the valid ones: %s", msg)
	}
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "Sliding window", "template": "dsa_problem"}, &nb)
	if nb.Template != "dsa_problem" || nb.Density != "compact" {
		t.Fatalf("template and its default density: %+v", nb)
	}
	var list ListOut
	c.call("list_notebooks", map[string]any{}, &list)
	if list.Notebooks[0].Template != "dsa_problem" {
		t.Fatalf("list_notebooks: %+v", list)
	}

	text := func(args map[string]any) string {
		return c.raw("get_authoring_guide", args).Content[0].(*mcp.TextContent).Text
	}
	if g := text(map[string]any{"template": "dsa_problem"}); !strings.HasPrefix(g, "# Template: DSA problem") || !strings.Contains(g, "Required H2 headings: Problem, Approach, Code, Complexity") || strings.Contains(g, "# Layout rules") {
		t.Fatalf("blueprint only: %.300s", g)
	}
	if g := text(map[string]any{}); !strings.Contains(g, "# Templates") || !strings.Contains(g, "- cheat_sheet: ") {
		t.Fatal("the full guide ends with the template index")
	}
	if ins := c.cs.InitializeResult().Instructions; !strings.Contains(ins, "- dsa_problem: ") || !strings.Contains(ins, "template=<id>") {
		t.Fatal("instructions must list the templates")
	}

	// A problem missing Code and Complexity: flagged as a hint, not scored.
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[
		{"type":"heading","level":1,"text":"1. Two Sum"},
		{"type":"heading","level":2,"text":"Problem"},
		{"type":"paragraph","text":"Return the indices of two numbers that add up to the target."},
		{"type":"heading","level":2,"text":"Approach"},
		{"type":"paragraph","text":"Store each number's index in a hash map and look up target minus the current number."}
	]`)}, &res)
	if !strings.Contains(res.TemplateChecklist, "dry run") || len(res.LayoutHints) == 0 || !strings.Contains(res.LayoutHints[0], "missing_section ("+res.ChangedBlockIDs[0]+")") {
		t.Fatalf("first write: checklist and a missing_section hint first: %+v", res)
	}
	var check CheckOut
	c.call("check_layout", map[string]any{"notebook_id": nb.ID}, &check)
	if check.Score != 100 || len(check.Pages[0].Issues) != 1 || !strings.Contains(check.Pages[0].Issues[0].Problem, `no "Code", "Complexity" heading`) {
		t.Fatalf("check_layout: %+v", check)
	}
	var res2 MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[{"type":"heading","level":2,"text":"Code"},{"type":"heading","level":2,"text":"Complexity"}]`)}, &res2)
	if res2.TemplateChecklist != "" || strings.Contains(strings.Join(res2.LayoutHints, " "), "missing_section") {
		t.Fatalf("checklist only on the first write, hint gone once fixed: %+v", res2)
	}
	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Template != "dsa_problem" {
		t.Fatalf("outline: %+v", out)
	}
}

// Each template's example, as Claude would write it, lays out cleanly.
func TestTemplateSkeletonsLayOutWell(t *testing.T) {
	c := newClient(t)
	for _, tpl := range notetemplates.All {
		t.Run(tpl.ID, func(t *testing.T) {
			var nb NotebookInfo
			c.call("create_notebook", map[string]any{"title": tpl.Name, "template": tpl.ID}, &nb)
			c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": tpl.Skeleton()}, nil)
			var check CheckOut
			c.call("check_layout", map[string]any{"notebook_id": nb.ID}, &check)
			for _, p := range check.Pages {
				for _, is := range p.Issues {
					t.Errorf("page %d: %s: %s", p.Page, is.Check, is.Problem)
				}
			}
			if check.Score < 90 || len(check.Pages) != 1 {
				t.Errorf("score %d on %d page(s), want at least 90 on one page: an example is one unit, and a unit fits a page", check.Score, len(check.Pages))
			}
		})
	}
}

func TestCanvas(t *testing.T) {
	c := newClient(t)
	if e := c.callErr("create_notebook", map[string]any{"title": "x", "format": "poster"}); !strings.Contains(e, `unknown format "poster"; valid: a4, canvas`) {
		t.Fatal(e)
	}
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "Checkout flow", "format": "canvas"}, &nb)
	if nb.Format != "canvas" || nb.Paper != "dotted" {
		t.Fatalf("a new canvas defaults to dotted paper: %+v", nb)
	}
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[
		{"type":"heading","level":1,"text":"Checkout"},
		{"type":"diagram","source":"direction: right\ncart -> address -> shipping -> payment -> fraud -> capture -> receipt -> email -> done"}]`)}, &res)
	if len(res.Layout.CanvasMM) != 2 || res.Layout.CanvasMM[0] <= 222 || res.Layout.PageCount != 1 || len(res.Warnings) != 0 {
		t.Fatalf("canvas write result: %+v", res)
	}
	if len(res.LayoutHints) != 1 || !strings.Contains(res.LayoutHints[0], "render_pages tiles") {
		t.Fatalf("a canvas too big to read in one image must suggest tiles: %v", res.LayoutHints)
	}
	if e := c.callErr("render_pages", map[string]any{"notebook_id": nb.ID, "pages": []int{2}}); !strings.Contains(e, "pass pages [1]") {
		t.Fatal(e)
	}
	img := c.raw("render_pages", map[string]any{"notebook_id": nb.ID, "pages": []int{1}})
	if img.IsError || !strings.Contains(img.Content[0].(*mcp.TextContent).Text, "canvas ") {
		t.Fatalf("render canvas: %+v", img.Content[0])
	}
	if !strings.Contains(img.Content[0].(*mcp.TextContent).Text, "zoom in with tiles 1-") {
		t.Fatalf("the overview must offer tiles: %s", img.Content[0].(*mcp.TextContent).Text)
	}
	tile := c.raw("render_pages", map[string]any{"notebook_id": nb.ID, "tiles": []int{1}})
	if tile.IsError || len(tile.Content) != 2 || !strings.HasPrefix(tile.Content[0].(*mcp.TextContent).Text, "Tile 1") {
		t.Fatalf("render tile: %+v", tile.Content[0])
	}
	if pre := c.raw("preview_diagram", map[string]any{"source": "a -> b", "size": "canvas"}); pre.IsError {
		t.Fatal("preview_diagram size canvas")
	}

	var themes ThemesOut
	c.call("list_themes", map[string]any{}, &themes)
	if strings.Join(themes.Formats, ",") != "a4,canvas" {
		t.Fatalf("formats: %v", themes.Formats)
	}
	var onA4 MutationResult
	c.call("set_theme", map[string]any{"notebook_id": nb.ID, "theme": "clean", "format": "a4"}, &onA4)
	if len(onA4.Layout.CanvasMM) != 0 || !strings.Contains(strings.Join(onA4.Warnings, " "), "unreadable") {
		t.Fatalf("on A4 the wide diagram is shrunk and flagged: %+v", onA4)
	}
	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Format != "a4" {
		t.Fatalf("outline format: %q", out.Format)
	}
	c.call("undo", map[string]any{"notebook_id": nb.ID}, nil)
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if out.Format != "canvas" {
		t.Fatalf("undo must switch back to the canvas: %q", out.Format)
	}
}

// Clients cut server instructions at ~4096 characters; past that the workflow steps are lost.
func TestInstructionsFit(t *testing.T) {
	if n := len(instructions); n > 4000 {
		t.Fatalf("instructions are %d characters, keep them under 4000 (move detail to the guide)", n)
	}
}

func TestPatchBatchAndNestedEdits(t *testing.T) {
	c := newClient(t)
	var nb NotebookInfo
	c.call("create_notebook", map[string]any{"title": "Java notes"}, &nb)
	if !strings.HasSuffix(nb.ViewerURL, "/n/"+nb.ID) {
		t.Fatalf("create must return viewer_url: %+v", nb)
	}
	var res MutationResult
	c.call("append_blocks", map[string]any{"notebook_id": nb.ID, "blocks": blocksArg(`[
		{"type":"heading","level":1,"text":"Encapsulation"},
		{"type":"code","language":"java","code":"class A {}","caption":"Java class"},
		{"type":"two_column","left":[{"type":"paragraph","text":"left"}],"right":[{"type":"qa","question":"q1?","answer":"a"}]},
		{"type":"heading","level":2,"text":"Access"},
		{"type":"paragraph","text":"access body"},
		{"type":"qa","question":"q2?","answer":"a"},
		{"type":"heading","level":2,"text":"Tail"}]`)}, &res)
	ids := res.ChangedBlockIDs
	code, tc, access, body, qa2, tail := ids[1], ids[2], ids[3], ids[4], ids[5], ids[6]
	if res.Layout.Blocks[1].MaxChars < 90 {
		t.Fatalf("code block should report max_chars_per_line: %+v", res.Layout.Blocks[1])
	}

	// patch keeps the other fields
	c.call("update_block", map[string]any{"notebook_id": nb.ID, "block_id": code, "patch": map[string]any{"language": "cpp", "caption": nil}}, &res)
	var rb struct {
		Blocks []struct{ Block map[string]any }
	}
	c.call("read_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{code}}, &rb)
	if b := rb.Blocks[0].Block; b["language"] != "cpp" || b["code"] != "class A {}" || b["caption"] != nil {
		t.Fatalf("patch: %+v", b)
	}
	if msg := c.callErr("update_block", map[string]any{"notebook_id": nb.ID, "block_id": code, "patch": map[string]any{"lang": "go"}}); !strings.Contains(msg, `unknown field "lang"`) {
		t.Fatal(msg)
	}
	if msg := c.callErr("update_block", map[string]any{"notebook_id": nb.ID, "block_id": code}); !strings.Contains(msg, "exactly one of block") {
		t.Fatal(msg)
	}

	var out Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	left := out.Blocks[3].ID
	if out.Blocks[4].Summary != "Q1: q1?" || out.Blocks[7].Summary != "Q2: q2?" {
		t.Fatalf("outline must show qa numbers: %+v", out.Blocks)
	}

	// one batch: patch a nested block, insert into a column, move a section, delete; one version
	before := res.Version
	c.call("batch_update", map[string]any{"notebook_id": nb.ID, "ops": []map[string]any{
		{"op": "patch", "block_id": left, "patch": map[string]any{"text": "patched left"}},
		{"op": "insert", "after_block_id": left, "blocks": blocksArg(`[{"type":"paragraph","text":"inserted in column"}]`)},
		{"op": "move", "block_ids": []string{access}, "after_block_id": "start", "section": true},
		{"op": "delete", "block_ids": []string{body}},
	}}, &res)
	if res.Version != before+1 || len(res.DeletedBlockIDs) != 1 || res.DeletedBlockIDs[0] != body {
		t.Fatalf("batch: %+v", res)
	}
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	var got []string
	for _, e := range out.Blocks {
		got = append(got, e.Summary)
	}
	if out.Blocks[0].ID != access || out.Blocks[1].ID != qa2 || out.Blocks[2].Type != "heading" || out.Blocks[len(out.Blocks)-1].ID != tail {
		t.Fatalf("section move: %s", strings.Join(got, " | "))
	}
	if !strings.Contains(strings.Join(got, "|"), "patched left|inserted in column") {
		t.Fatalf("nested patch/insert: %s", strings.Join(got, " | "))
	}

	// all or nothing: a bad op leaves the notebook untouched
	if msg := c.callErr("batch_update", map[string]any{"notebook_id": nb.ID, "ops": []map[string]any{
		{"op": "patch", "block_id": tail, "patch": map[string]any{"text": "changed"}},
		{"op": "delete", "block_ids": []string{"b_aaaaaaaa"}},
	}}); !strings.Contains(msg, "ops[1] (delete)") {
		t.Fatal(msg)
	}
	var after Outline
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &after)
	if after.Version != res.Version || after.Blocks[len(after.Blocks)-1].Summary != "H2 Tail" {
		t.Fatal("a failed batch must not write anything")
	}

	// a nested block can move out to the top level; a type the column refuses can't move in
	c.call("move_blocks", map[string]any{"notebook_id": nb.ID, "block_ids": []string{left}, "after_block_id": tail}, &res)
	c.call("get_outline", map[string]any{"notebook_id": nb.ID}, &out)
	if last := out.Blocks[len(out.Blocks)-1]; last.ID != left || last.Parent != "" {
		t.Fatalf("nested → top: %+v", last)
	}
	tableIns := c.callErr("insert_blocks", map[string]any{"notebook_id": nb.ID, "after_block_id": out.Blocks[len(out.Blocks)-3].ID, "blocks": blocksArg(`[{"type":"table","columns":["a","b"],"rows":[["1","2"]]}]`)})
	if !strings.Contains(tableIns, "not allowed inside two_column") {
		t.Fatal(tableIns)
	}

	// read_blocks types filter looks inside two_columns
	var typed map[string][]ReadBlock
	c.call("read_blocks", map[string]any{"notebook_id": nb.ID, "page": 1, "types": []string{"qa"}}, &typed)
	if len(typed["blocks"]) != 2 {
		t.Fatalf("types filter: %+v", typed)
	}

	// list_notebooks query and limit
	c.call("create_notebook", map[string]any{"title": "Other"}, &nb)
	var lo ListOut
	c.call("list_notebooks", map[string]any{"query": "java"}, &lo)
	if lo.Total != 1 || lo.Notebooks[0].Title != "Java notes" {
		t.Fatalf("query: %+v", lo)
	}
	c.call("list_notebooks", map[string]any{"limit": 1}, &lo)
	if lo.Total != 2 || len(lo.Notebooks) != 1 {
		t.Fatalf("limit: %+v", lo)
	}
	_ = tc
}
