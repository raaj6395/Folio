package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/raaj6395/folio/internal/model"
	"github.com/raaj6395/folio/internal/store"
)

type insertIn struct {
	NotebookID      string            `json:"notebook_id" jsonschema:"ID of the notebook"`
	AfterBlockID    string            `json:"after_block_id" jsonschema:"Insert after this block ID, or \"start\" to insert at the beginning. A block inside a two_column inserts into that column"`
	Blocks          []json.RawMessage `json:"blocks" jsonschema:"Blocks to insert, in order (max 50)"`
	ExpectedVersion *int              `json:"expected_version,omitempty" jsonschema:"Reject the write unless the notebook is at this version"`
}

type updateIn struct {
	NotebookID      string          `json:"notebook_id" jsonschema:"ID of the notebook"`
	BlockID         string          `json:"block_id" jsonschema:"ID of the block to change (nested IDs inside a two_column work too)"`
	Block           json.RawMessage `json:"block,omitempty" jsonschema:"The full new block (type and all fields). Replaces the old content; the type may change. The ID stays the same. Use exactly one of block or patch"`
	Patch           map[string]any  `json:"patch,omitempty" jsonschema:"Only the fields to change, merged into the current block, e.g. {\"code\": \"...\", \"language\": \"cpp\"}. A field set to null is removed. Use exactly one of block or patch"`
	ExpectedVersion *int            `json:"expected_version,omitempty" jsonschema:"Reject the write unless the notebook is at this version"`
}

type deleteIn struct {
	NotebookID      string   `json:"notebook_id" jsonschema:"ID of the notebook"`
	BlockIDs        []string `json:"block_ids" jsonschema:"IDs of the blocks to delete"`
	ExpectedVersion *int     `json:"expected_version,omitempty" jsonschema:"Reject the write unless the notebook is at this version"`
}

type moveIn struct {
	NotebookID      string   `json:"notebook_id" jsonschema:"ID of the notebook"`
	BlockIDs        []string `json:"block_ids" jsonschema:"IDs of the blocks to move (nested IDs too); they keep their current relative order"`
	AfterBlockID    string   `json:"after_block_id" jsonschema:"Move them to just after this block ID, or \"start\". A block inside a two_column moves them into that column"`
	Section         bool     `json:"section,omitempty" jsonschema:"Each heading in block_ids brings its whole section: every block up to the next heading of the same or a higher level (or a page_break)"`
	ExpectedVersion *int     `json:"expected_version,omitempty" jsonschema:"Reject the write unless the notebook is at this version"`
}

type batchOp struct {
	Op           string           `json:"op" jsonschema:"patch, update, insert, delete or move"`
	BlockID      string           `json:"block_id,omitempty"`
	Patch        map[string]any   `json:"patch,omitempty" jsonschema:"Only the fields to change"`
	Block        map[string]any   `json:"block,omitempty" jsonschema:"The full new block"`
	Blocks       []map[string]any `json:"blocks,omitempty"`
	BlockIDs     []string         `json:"block_ids,omitempty"`
	AfterBlockID string           `json:"after_block_id,omitempty" jsonschema:"A block ID or \"start\""`
	Section      bool             `json:"section,omitempty" jsonschema:"Headings bring their section"`
}

type batchIn struct {
	NotebookID      string    `json:"notebook_id" jsonschema:"ID of the notebook"`
	Ops             []batchOp `json:"ops" jsonschema:"Edits applied in order, all or nothing (max 50)"`
	ExpectedVersion *int      `json:"expected_version,omitempty" jsonschema:"Reject the write unless the notebook is at this version"`
}

type readIn struct {
	NotebookID  string   `json:"notebook_id" jsonschema:"ID of the notebook"`
	BlockIDs    []string `json:"block_ids,omitempty" jsonschema:"Read these blocks. Use exactly one of block_ids, from_block_id (+count) or page"`
	FromBlockID string   `json:"from_block_id,omitempty" jsonschema:"Read starting at this block"`
	Count       int      `json:"count,omitempty" jsonschema:"With from_block_id: how many blocks to read (default 10)"`
	Page        int      `json:"page,omitempty" jsonschema:"Read every block that starts on this 1-indexed page"`
	Types       []string `json:"types,omitempty" jsonschema:"Only blocks of these types, e.g. [\"callout\"]; also looks inside two_columns"`
}

type ReadBlock struct {
	Page  int         `json:"page"`
	Block model.Block `json:"block"`
}

type versionsIn struct {
	NotebookID string `json:"notebook_id" jsonschema:"ID of the notebook"`
	Limit      int    `json:"limit,omitempty" jsonschema:"How many versions to list, newest first (default 20)"`
}

type undoIn struct {
	NotebookID      string `json:"notebook_id" jsonschema:"ID of the notebook"`
	ExpectedVersion *int   `json:"expected_version,omitempty" jsonschema:"Reject unless the notebook is at this version"`
}

type restoreIn struct {
	NotebookID      string `json:"notebook_id" jsonschema:"ID of the notebook"`
	Version         int    `json:"version" jsonschema:"Version to restore, from list_versions"`
	ExpectedVersion *int   `json:"expected_version,omitempty" jsonschema:"Reject unless the notebook is at this version"`
}

func indexOf(bs []model.Block, id string) int {
	return slices.IndexFunc(bs, func(b model.Block) bool { return b.ID == id })
}

// insertAfter puts add right after block after ("start" = the top of the notebook). When after
// is inside a two_column, add goes into that column, which checks the types it allows.
func insertAfter(bs []model.Block, after string, add []model.Block) ([]model.Block, error) {
	if after == "start" {
		return model.InsertAt(bs, 0, add), nil
	}
	if i := indexOf(bs, after); i >= 0 {
		return model.InsertAt(bs, i+1, add), nil
	}
	p := parentOf(bs, after)
	if p < 0 {
		return nil, fmt.Errorf("after_block_id %q not found in this notebook; use a block ID from get_outline, or \"start\"", after)
	}
	edited := bs[p].WithChildren(func(_ string, kids []model.Block) []model.Block {
		if i := indexOf(kids, after); i >= 0 {
			return slices.Insert(kids, i+1, add...)
		}
		return kids
	})
	var err error
	bs = slices.Clone(bs)
	bs[p], err = revalidate(edited)
	return bs, err
}

// extract removes the blocks with these IDs, top-level or nested, and returns them in document order.
func extract(bs []model.Block, ids []string) (rest, out []model.Block, err error) {
	if err := missing(bs, ids); err != nil {
		return nil, nil, err
	}
	for _, b := range bs {
		if slices.Contains(ids, b.ID) {
			out = append(out, b)
			continue
		}
		if b.Type == "two_column" {
			var emptied string
			b = b.WithChildren(func(side string, kids []model.Block) []model.Block {
				kids = slices.DeleteFunc(kids, func(k model.Block) bool {
					if slices.Contains(ids, k.ID) {
						out = append(out, k)
						return true
					}
					return false
				})
				if len(kids) == 0 {
					emptied = side
				}
				return kids
			})
			if emptied != "" {
				return nil, nil, fmt.Errorf("that would leave the %s column of two_column %s empty; delete or move the two_column itself, or update it", emptied, b.ID)
			}
		}
		rest = append(rest, b)
	}
	return rest, out, nil
}

// sectionOf expands each top-level heading in ids to the blocks up to the next heading of the
// same or a higher level, or a page_break.
func sectionOf(bs []model.Block, ids []string) []string {
	var out []string
	for i := 0; i < len(bs); i++ {
		if !slices.Contains(ids, bs[i].ID) {
			continue
		}
		out = append(out, bs[i].ID)
		lv := headingLevel(bs[i])
		if lv == 0 {
			continue
		}
		for i+1 < len(bs) && bs[i+1].Type != "page_break" && (headingLevel(bs[i+1]) == 0 || headingLevel(bs[i+1]) > lv) {
			i++
			out = append(out, bs[i].ID)
		}
	}
	for _, id := range ids { // nested IDs aren't sections; keep them
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func headingLevel(b model.Block) int {
	if b.Type != "heading" {
		return 0
	}
	var h model.Heading
	json.Unmarshal(b.Data, &h)
	return h.Level
}

func replaceBlock(bs []model.Block, id string, upd model.Block) ([]model.Block, error) {
	bs = slices.Clone(bs)
	if i := indexOf(bs, id); i >= 0 {
		old := map[string]bool{}
		for _, k := range bs[i].Children() {
			old[k.ID] = true
		}
		bs[i].Type, bs[i].Data = upd.Type, upd.Data
		bs[i] = bs[i].RenewIDs(func(id string) bool { return old[id] })
		return bs, nil
	}
	p := parentOf(bs, id)
	if p < 0 {
		return nil, missing(bs, []string{id})
	}
	edited := bs[p].WithChildren(func(_ string, kids []model.Block) []model.Block {
		for i := range kids {
			if kids[i].ID == id {
				kids[i].Type, kids[i].Data = upd.Type, upd.Data
			}
		}
		return kids
	})
	var err error
	bs[p], err = revalidate(edited)
	return bs, err
}

// patched merges fields into the current block with that ID and validates the result.
func patched(ctx context.Context, bs []model.Block, id string, fields map[string]any) (model.Block, error) {
	cur, ok := findAny(bs, id)
	if !ok {
		return model.Block{}, missing(bs, []string{id})
	}
	if _, ok := fields["id"]; ok {
		return model.Block{}, fmt.Errorf("patch can't change a block's id")
	}
	var m map[string]any
	js, _ := json.Marshal(cur)
	json.Unmarshal(js, &m)
	for k, v := range fields {
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
	}
	js, _ = json.Marshal(m)
	return parseOne(ctx, js)
}

func parseOne(ctx context.Context, raw json.RawMessage) (model.Block, error) {
	b, err := model.Parse(raw)
	if err != nil {
		if b.Type == "" {
			return b, fmt.Errorf("block: %v", err)
		}
		return b, fmt.Errorf("block (%s): %v", b.Type, err)
	}
	if err := checkDiagram(ctx, b); err != nil {
		return b, fmt.Errorf("block (%s): %v", b.Type, err)
	}
	return b, nil
}

func moveBlocks(bs []model.Block, ids []string, after string, section bool) ([]model.Block, []string, error) {
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("block_ids must not be empty")
	}
	if section {
		ids = sectionOf(bs, ids)
	}
	if slices.Contains(ids, after) {
		return nil, nil, fmt.Errorf("after_block_id %s is one of the blocks being moved", after)
	}
	rest, moved, err := extract(bs, ids)
	if err != nil {
		return nil, nil, err
	}
	out, err := insertAfter(rest, after, moved)
	movedIDs := make([]string, len(moved))
	for i, b := range moved {
		movedIDs[i] = b.ID
	}
	return out, movedIDs, err
}

func missing(bs []model.Block, ids []string) error {
	var miss []string
	for _, id := range ids {
		if _, ok := findAny(bs, id); !ok {
			miss = append(miss, id)
		}
	}
	if len(miss) > 0 {
		return fmt.Errorf("block(s) not found: %s; use IDs from get_outline", strings.Join(miss, ", "))
	}
	return nil
}

func (s *Server) registerEdit(m *mcp.Server) {
	addTool(s, m, "insert_blocks", "Insert blocks after a given block (or at the start). After a block inside a two_column, they go into that column. Validated as a whole; nothing is written if any block is invalid.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in insertIn) (*mcp.CallToolResult, MutationResult, error) {
			add, err := parseBlocks(ctx, in.Blocks)
			if err != nil {
				return nil, MutationResult{}, err
			}
			res, err := s.mutate(ctx, in.NotebookID, in.ExpectedVersion, "insert_blocks", fmt.Sprintf("inserted %d block(s) after %s", len(add), in.AfterBlockID),
				func(nb *store.Notebook, bs []model.Block) ([]model.Block, []string, error) {
					ids := newIDs(add)
					bs, err := insertAfter(bs, in.AfterBlockID, add)
					return bs, ids, err
				})
			return nil, res, err
		})

	addTool(s, m, "update_block", "Change one block (top-level or inside a two_column): send patch with only the fields to change, or block with the complete new block. The ID and position stay the same.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in updateIn) (*mcp.CallToolResult, MutationResult, error) {
			if (len(in.Block) == 0) == (in.Patch == nil) {
				return nil, MutationResult{}, fmt.Errorf("use exactly one of block (the full new block) or patch (only the fields to change)")
			}
			var upd model.Block
			if in.Patch == nil {
				var err error
				if upd, err = parseOne(ctx, in.Block); err != nil {
					return nil, MutationResult{}, err
				}
			}
			res, err := s.mutate(ctx, in.NotebookID, in.ExpectedVersion, "update_block", "updated "+in.BlockID,
				func(_ *store.Notebook, bs []model.Block) ([]model.Block, []string, error) {
					if in.Patch != nil {
						var err error
						if upd, err = patched(ctx, bs, in.BlockID, in.Patch); err != nil {
							return nil, nil, err
						}
					}
					bs, err := replaceBlock(bs, in.BlockID, upd)
					return bs, []string{in.BlockID}, err
				})
			return nil, res, err
		})

	addTool(s, m, "delete_blocks", "Delete blocks by ID (top-level or inside a two_column). Returns deleted_block_ids.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in deleteIn) (*mcp.CallToolResult, MutationResult, error) {
			if len(in.BlockIDs) == 0 {
				return nil, MutationResult{}, fmt.Errorf("block_ids must not be empty")
			}
			var deleted []string
			res, err := s.mutate(ctx, in.NotebookID, in.ExpectedVersion, "delete_blocks", fmt.Sprintf("deleted %d block(s)", len(in.BlockIDs)),
				func(_ *store.Notebook, bs []model.Block) ([]model.Block, []string, error) {
					rest, gone, err := extract(bs, in.BlockIDs)
					for _, b := range gone {
						deleted = append(deleted, b.ID)
					}
					return rest, nil, err
				})
			res.DeletedBlockIDs = deleted
			return nil, res, err
		})

	addTool(s, m, "move_blocks", "Move blocks (nested ones too) to just after another block (inside a two_column: into that column) or to the start, keeping their order. section: true brings each heading's whole section.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in moveIn) (*mcp.CallToolResult, MutationResult, error) {
			res, err := s.mutate(ctx, in.NotebookID, in.ExpectedVersion, "move_blocks", fmt.Sprintf("moved %d block(s) after %s", len(in.BlockIDs), in.AfterBlockID),
				func(_ *store.Notebook, bs []model.Block) ([]model.Block, []string, error) {
					return moveBlocks(bs, in.BlockIDs, in.AfterBlockID, in.Section)
				})
			return nil, res, err
		})

	addTool(s, m, "batch_update", "Several edits in one write (one version, one layout pass, all or nothing), run in order: patch (block_id, patch), update (block_id, block), insert (after_block_id, blocks), delete (block_ids), move (block_ids, after_block_id, section?). Prefer it to many single edits.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in batchIn) (*mcp.CallToolResult, MutationResult, error) {
			if len(in.Ops) == 0 || len(in.Ops) > 50 {
				return nil, MutationResult{}, fmt.Errorf("ops must hold 1 to 50 edits, got %d", len(in.Ops))
			}
			// Parse full blocks before the write starts; patches need the current block, so they wait.
			parsed := make([][]model.Block, len(in.Ops))
			for i, op := range in.Ops {
				var err error
				switch op.Op {
				case "update":
					js, _ := json.Marshal(op.Block)
					var b model.Block
					b, err = parseOne(ctx, js)
					parsed[i] = []model.Block{b}
				case "insert":
					raws := make([]json.RawMessage, len(op.Blocks))
					for j, b := range op.Blocks {
						raws[j], _ = json.Marshal(b)
					}
					parsed[i], err = parseBlocks(ctx, raws)
				case "patch", "delete", "move":
				default:
					err = fmt.Errorf("unknown op %q; use patch, update, insert, delete or move", op.Op)
				}
				if err != nil {
					return nil, MutationResult{}, fmt.Errorf("ops[%d] (%s): %v", i, op.Op, err)
				}
			}
			var deleted []string
			res, err := s.mutate(ctx, in.NotebookID, in.ExpectedVersion, "batch_update", fmt.Sprintf("applied %d edit(s)", len(in.Ops)),
				func(_ *store.Notebook, bs []model.Block) ([]model.Block, []string, error) {
					var changed []string
					for i, op := range in.Ops {
						var ids []string
						var err error
						switch op.Op {
						case "patch":
							var upd model.Block
							if upd, err = patched(ctx, bs, op.BlockID, op.Patch); err == nil {
								bs, err = replaceBlock(bs, op.BlockID, upd)
							}
							ids = []string{op.BlockID}
						case "update":
							bs, err = replaceBlock(bs, op.BlockID, parsed[i][0])
							ids = []string{op.BlockID}
						case "insert":
							ids = newIDs(parsed[i])
							bs, err = insertAfter(bs, op.AfterBlockID, parsed[i])
						case "delete":
							var gone []model.Block
							if bs, gone, err = extract(bs, op.BlockIDs); err == nil {
								for _, b := range gone {
									deleted = append(deleted, b.ID)
								}
							}
						case "move":
							bs, ids, err = moveBlocks(bs, op.BlockIDs, op.AfterBlockID, op.Section)
						}
						if err != nil {
							return nil, nil, fmt.Errorf("ops[%d] (%s): %v; nothing was written", i, op.Op, err)
						}
						for _, id := range ids {
							if !slices.Contains(changed, id) {
								changed = append(changed, id)
							}
						}
					}
					changed = slices.DeleteFunc(changed, func(id string) bool { return slices.Contains(deleted, id) })
					return bs, changed, nil
				})
			res.DeletedBlockIDs = deleted
			return nil, res, err
		})

	addTool(s, m, "read_blocks", "Read full block content (to edit it). Select by block_ids, by from_block_id + count, or by page.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in readIn) (*mcp.CallToolResult, map[string][]ReadBlock, error) {
			n := 0
			for _, set := range []bool{len(in.BlockIDs) > 0, in.FromBlockID != "", in.Page > 0} {
				if set {
					n++
				}
			}
			if n != 1 {
				return nil, nil, fmt.Errorf("use exactly one of block_ids, from_block_id or page")
			}
			nb, bs, err := s.load(ctx, in.NotebookID)
			if err != nil {
				return nil, nil, err
			}
			r, err := s.build(ctx, nb, bs)
			if err != nil {
				return nil, nil, err
			}
			var sel []model.Block
			switch {
			case len(in.BlockIDs) > 0:
				if err := missing(bs, in.BlockIDs); err != nil {
					return nil, nil, err
				}
				for _, id := range in.BlockIDs {
					b, _ := findAny(bs, id)
					sel = append(sel, b)
				}
			case in.FromBlockID != "":
				if p := parentOf(bs, in.FromBlockID); p >= 0 {
					return nil, nil, fmt.Errorf("block %s is inside two_column %s; use the two_column's ID as from_block_id", in.FromBlockID, bs[p].ID)
				}
				i := indexOf(bs, in.FromBlockID)
				if i < 0 {
					return nil, nil, missing(bs, []string{in.FromBlockID})
				}
				if in.Count <= 0 {
					in.Count = 10
				}
				sel = bs[i:min(len(bs), i+in.Count)]
			default:
				if in.Page > r.PageCount {
					return nil, nil, fmt.Errorf("page %d does not exist; the notebook has %d page(s)", in.Page, r.PageCount)
				}
				for _, b := range bs {
					if r.Page(b.ID) == in.Page {
						sel = append(sel, b)
					}
				}
			}
			if len(in.Types) > 0 {
				var typed []model.Block
				for _, b := range sel {
					for _, x := range append([]model.Block{b}, b.Children()...) {
						if slices.Contains(in.Types, x.Type) {
							typed = append(typed, x)
						}
					}
				}
				sel = typed
			}
			out := []ReadBlock{}
			for _, b := range sel {
				out = append(out, ReadBlock{Page: r.Page(b.ID), Block: b})
			}
			return nil, map[string][]ReadBlock{"blocks": out}, nil
		})

	addTool(s, m, "list_versions", "List recent versions (snapshots) of a notebook, newest first.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in versionsIn) (*mcp.CallToolResult, map[string][]store.Snapshot, error) {
			if _, err := s.st.Notebook(userOf(ctx), in.NotebookID); err != nil {
				return nil, nil, err
			}
			if in.Limit <= 0 {
				in.Limit = 20
			}
			vs, err := s.st.Versions(userOf(ctx), in.NotebookID, in.Limit)
			return nil, map[string][]store.Snapshot{"versions": vs}, err
		})

	addTool(s, m, "undo", "Undo the most recent change. Call again to step further back.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in undoIn) (*mcp.CallToolResult, MutationResult, error) {
			nb, bs, err := s.st.Undo(userOf(ctx), in.NotebookID, in.ExpectedVersion)
			if err != nil {
				return nil, MutationResult{}, err
			}
			return nil, s.result(ctx, nb, bs, nil), nil
		})

	addTool(s, m, "restore_version", "Restore the notebook to an earlier version from list_versions. This is itself a new version, so it can be undone.",
		func(ctx context.Context, _ *mcp.CallToolRequest, in restoreIn) (*mcp.CallToolResult, MutationResult, error) {
			nb, bs, err := s.st.Restore(userOf(ctx), in.NotebookID, in.Version, in.ExpectedVersion)
			if err != nil {
				return nil, MutationResult{}, err
			}
			return nil, s.result(ctx, nb, bs, nil), nil
		})
}
