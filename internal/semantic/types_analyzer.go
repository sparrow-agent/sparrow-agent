package semantic

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/sparrow-agent/sparrow-agent/internal/agenttool"
)

// AnalyzeBlastRadius performs L1 (go/types) package-local reference analysis
// for the requested symbols. Unresolved lists observed dynamic calls.
// Incomplete also covers unscanned cross-package callers and function values.
func AnalyzeBlastRadius(root string, symbols []SymbolRef) (*BlastReport, error) {
	report := &BlastReport{
		ChangedSymbols: symbols,
		Confidence:     ConfidenceMedium,
		Incomplete:     true, // cross-package and runtime dispatch are outside L1 scope
		BuildContext: BuildContext{
			GOOS:   runtime.GOOS,
			GOARCH: runtime.GOARCH,
		},
		Note: "blast_radius prioritizes tests only; it must not be used alone to permanently skip tests",
	}
	if len(symbols) == 0 {
		report.Confidence = ConfidenceLow
		return report, nil
	}

	realRoot := root
	if rr, err := agenttool.ResolveWithinRoot(root, ""); err == nil {
		realRoot = rr
	}
	targetDirs := map[string][]SymbolRef{}
	for _, s := range symbols {
		full, err := agenttool.ResolveWithinRoot(root, s.File)
		if err != nil {
			report.Confidence = ConfidenceLow
			report.Unresolved = append(report.Unresolved, Reference{
				File: s.File, Symbol: s.Path, Reason: "outside workspace root (excluded from analysis)",
			})
			continue
		}
		s.File = full
		dir := filepath.Dir(full)
		targetDirs[dir] = append(targetDirs[dir], s)
	}

	callerSet := map[string]SymbolRef{}
	testSet := map[string]TestRef{}
	for dir, targets := range targetDirs {
		fset := token.NewFileSet()
		files, err := parseDirGoFiles(fset, dir)
		if err != nil {
			report.Confidence = ConfidenceLow
			report.Unresolved = append(report.Unresolved, Reference{
				File:   dir,
				Reason: "package parse error: " + err.Error(),
			})
			continue
		}
		var astFiles []*ast.File
		var filePaths []string
		for _, pf := range files {
			astFiles = append(astFiles, pf.file)
			filePaths = append(filePaths, pf.path)
		}

		// Best-effort L1 go/types check (tolerates missing external imports).
		info := &types.Info{
			Selections: make(map[*ast.SelectorExpr]*types.Selection),
			Uses:       make(map[*ast.Ident]types.Object),
			Defs:       make(map[*ast.Ident]types.Object),
		}
		conf := types.Config{
			Importer: importer.Default(),
			Error:    func(error) {},
		}
		pkg, _ := conf.Check(filepath.Base(dir), fset, astFiles, info)
		if pkg == nil {
			report.Confidence = ConfidenceLow
		}

		wanted := map[types.Object]bool{}
		names := map[string]bool{}
		fallback := map[string]bool{}
		for _, target := range targets {
			name := shortSymbolName(target.Path)
			names[name] = true
			var obj types.Object
			for _, pf := range files {
				if pf.path == target.File {
					obj = declaredObject(pf.file, target.Path, info)
					break
				}
			}
			if obj == nil {
				fallback[name] = true
				report.Confidence = ConfidenceLow
				rel, _ := filepath.Rel(realRoot, target.File)
				report.Unresolved = append(report.Unresolved, Reference{
					File: filepath.ToSlash(rel), Symbol: target.Path,
					Reason: "declaration not found or type information unavailable; using name matching",
				})
			} else {
				wanted[obj] = true
			}
		}
		for sel, selection := range info.Selections {
			info.Uses[sel.Sel] = selection.Obj()
		}
		warned := map[string]bool{}
		for i, af := range astFiles {
			relPath := filePaths[i]
			if root != "" {
				if r, rerr := filepath.Rel(realRoot, relPath); rerr == nil {
					relPath = filepath.ToSlash(r)
				}
			}
			isTest := strings.HasSuffix(relPath, "_test.go")
			for _, decl := range af.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				symPath, kind := funcSymbolPath(fd)
				hits := false
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.CallExpr:
						if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
							if selection := info.Selections[sel]; selection != nil && selection.Kind() != types.FieldVal {
								if _, isIface := selection.Recv().Underlying().(*types.Interface); isIface {
									report.Unresolved = append(report.Unresolved, Reference{
										File:   relPath,
										Line:   fset.Position(sel.Pos()).Line,
										Symbol: sel.Sel.Name,
										Reason: "interface dispatch may have additional targets",
									})
								}
							}
							if sel.Sel.Name == "ValueOf" || sel.Sel.Name == "MethodByName" {
								report.Unresolved = append(report.Unresolved, Reference{
									File:   relPath,
									Line:   fset.Position(sel.Pos()).Line,
									Symbol: sel.Sel.Name,
									Reason: "reflection hides static call edges",
								})
							}
						}

					case *ast.Ident:
						if !names[node.Name] {
							return true
						}
						if _, definition := info.Defs[node]; definition {
							return true
						}
						obj := info.Uses[node]
						// Instantiated generic methods have a distinct object per receiver.
						if fn, ok := obj.(*types.Func); ok {
							obj = fn.Origin()
						}
						if obj != nil && !fallback[node.Name] {
							hits = hits || wanted[obj]
						} else {
							hits = true
							if !fallback[node.Name] && !warned[node.Name] {
								warned[node.Name] = true
								report.Confidence = ConfidenceLow
								report.Unresolved = append(report.Unresolved, Reference{File: relPath, Line: fset.Position(node.Pos()).Line, Symbol: node.Name, Reason: "type information unavailable; matched by name only"})
							}
						}
					}
					return true
				})
				if !hits {
					continue
				}
				if isTest && strings.HasPrefix(fd.Name.Name, "Test") {
					key := relPath + ":" + fd.Name.Name
					testSet[key] = TestRef{
						File:     relPath,
						Package:  af.Name.Name,
						Function: fd.Name.Name,
						Reason:   "references changed symbol in same package",
					}
				} else {
					key := relPath + ":" + symPath
					callerSet[key] = SymbolRef{File: relPath, Path: symPath, Kind: kind}
				}
			}
		}
	}

	for _, c := range callerSet {
		report.Callers = append(report.Callers, c)
	}
	sort.Slice(report.Callers, func(i, j int) bool {
		if report.Callers[i].File != report.Callers[j].File {
			return report.Callers[i].File < report.Callers[j].File
		}
		return report.Callers[i].Path < report.Callers[j].Path
	})
	for _, tr := range testSet {
		report.AffectedTests = append(report.AffectedTests, tr)
	}
	sort.Slice(report.AffectedTests, func(i, j int) bool {
		if report.AffectedTests[i].File != report.AffectedTests[j].File {
			return report.AffectedTests[i].File < report.AffectedTests[j].File
		}
		return report.AffectedTests[i].Function < report.AffectedTests[j].Function
	})
	return report, nil
}

type parsedGoFile struct {
	path string
	file *ast.File
}

func parseDirGoFiles(fset *token.FileSet, dir string) ([]parsedGoFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []parsedGoFile
	for _, de := range entries {
		// Only parse regular files: never follow symlinked .go files outside root.
		if !de.Type().IsRegular() || !strings.HasSuffix(de.Name(), ".go") {
			continue
		}
		full := filepath.Join(dir, de.Name())
		f, err := parser.ParseFile(fset, full, nil, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, parsedGoFile{path: full, file: f})
	}
	return out, nil
}

// declaredObject resolves only the requested declaration, even inside
// grouped declarations with multiple names.
func declaredObject(file *ast.File, path string, info *types.Info) types.Object {
	node, _, _, err := findDeclByPath(file, path)
	if err != nil {
		return nil
	}
	switch d := node.(type) {
	case *ast.FuncDecl:
		return info.Defs[d.Name]
	case *ast.GenDecl:
		name := shortSymbolName(path)
		for _, spec := range d.Specs {
			switch v := spec.(type) {
			case *ast.TypeSpec:
				if v.Name.Name == name {
					return info.Defs[v.Name]
				}
			case *ast.ValueSpec:
				for _, id := range v.Names {
					if id.Name == name {
						return info.Defs[id]
					}
				}
			}
		}
	}
	return nil
}
