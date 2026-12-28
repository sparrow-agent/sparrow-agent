package semantic

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// SemanticEditResult summarizes one applied symbol replacement.
type SemanticEditResult struct {
	Path      string
	OldDigest string
	NewDigest string
}

// SemanticEditRequest replaces one Go top-level declaration identified by
// SymbolPath with Replacement source, optionally requiring ExpectedDigest.
type SemanticEditRequest struct {
	File           string
	SymbolPath     string
	Replacement    string
	ExpectedDigest string
}

// ApplySemanticEdit validates root containment, current file version (and
// optional ExpectedDigest), parses original and updated Go syntax before
// writing, and writes via A3 FileSnapshotRecorder.WriteChecked so snapshot,
// version-conflict and change-listener behavior matches write/edit.
func ApplySemanticEdit(ctx context.Context, root string, snap *agenttool.FileSnapshotRecorder, req SemanticEditRequest) (SemanticEditResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.File) == "" || strings.TrimSpace(req.SymbolPath) == "" {
		return SemanticEditResult{}, errors.New("semantic_edit: file and symbol_path are required")
	}
	if !strings.HasSuffix(strings.ToLower(req.File), ".go") {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: only .go files are supported (got %q)", req.File)
	}
	full, err := agenttool.ResolveWithinRoot(root, req.File)
	if err != nil {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: path outside workspace root: %w", err)
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: read %s: %w", req.File, err)
	}
	oldDigest := digestHexOf(data)
	if want := strings.TrimSpace(req.ExpectedDigest); want != "" {
		want = strings.TrimPrefix(want, "sha256:")
		if !strings.EqualFold(want, oldDigest) {
			return SemanticEditResult{}, fmt.Errorf("semantic_edit: expected_digest mismatch for %s (file changed; re-inspect before editing)", req.File)
		}
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, full, data, parser.ParseComments)
	if err != nil {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: parse %s: %w", req.File, err)
	}
	node, _, doc := findDeclByPath(f, req.SymbolPath)
	if node == nil {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: symbol %q not found in %s", req.SymbolPath, req.File)
	}
	// findDeclByPath returns the enclosing GenDecl for type/var/const symbols;
	// replacing a whole group or multi-name spec would silently delete sibling
	// declarations. Refuse grouped/multi-name declarations explicitly.
	if gd, ok := node.(*ast.GenDecl); ok {
		if len(gd.Specs) != 1 {
			return SemanticEditResult{}, fmt.Errorf("semantic_edit: %q is inside a grouped %s (...) block with %d specs; refusing to overwrite sibling declarations (use edit for group edits)", req.SymbolPath, gd.Tok, len(gd.Specs))
		}
		if vs, ok := gd.Specs[0].(*ast.ValueSpec); ok && len(vs.Names) != 1 {
			return SemanticEditResult{}, fmt.Errorf("semantic_edit: declaration %s declares multiple names; refusing to overwrite sibling names (use edit)", req.SymbolPath)
		}
	}
	// Replacement must itself be exactly one top-level declaration.
	replFile, rerr := parser.ParseFile(token.NewFileSet(), "replacement.go", []byte("package replacement\n"+req.Replacement), parser.ParseComments)
	if rerr != nil {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: replacement is not valid declaration source: %w", rerr)
	}
	if len(replFile.Decls) != 1 {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: replacement must contain exactly one declaration (got %d)", len(replFile.Decls))
	}

	startOff := fset.Position(node.Pos()).Offset
	endOff := fset.Position(node.End()).Offset
	if doc != nil && strings.HasPrefix(strings.TrimSpace(req.Replacement), "//") {
		startOff = fset.Position(doc.Pos()).Offset
	}
	updated := string(data[:startOff]) + req.Replacement + string(data[endOff:])

	if _, perr := parser.ParseFile(token.NewFileSet(), full, []byte(updated), parser.ParseComments); perr != nil {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: replacement produces invalid Go syntax: %w", perr)
	}

	if err := snap.WriteChecked(ctx, full, data, []byte(updated)); err != nil {
		return SemanticEditResult{}, fmt.Errorf("semantic_edit: version-checked write failed: %w", err)
	}
	return SemanticEditResult{Path: full, OldDigest: oldDigest, NewDigest: digestHexOf([]byte(updated))}, nil
}

func digestHexOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}
