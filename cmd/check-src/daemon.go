package main

import (
	"fmt"
	"go/ast"
	"io"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	dockerImport  = "github.com/alexghr/pact/internal/docker"
	imagesImport  = "github.com/alexghr/pact/internal/images"
	sessionImport = "github.com/alexghr/pact/internal/session"
)

// Ensure Docker, image, and session lifecycle calls only happen inside the
// daemon's container-management code.
type dockerDaemonOnly struct{}

func (dockerDaemonOnly) Check(src *srcFiles, out io.Writer) (bool, error) {
	failed := false

	// scripts/checks/layout.sh enforces all go code lives in cmd/ or internal/
	for _, root := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}

			if entry.IsDir() {
				switch path {
				case "internal/docker", "internal/images", "internal/session":
					return filepath.SkipDir
				}
				return nil
			}

			if path == "internal/daemon/server.go" || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}

			file, err := src.ParseFile(path)
			if err != nil {
				return err
			}

			var dockerName, sessionName string
			for _, spec := range file.Imports {
				importPath, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}

				switch importPath {
				case imagesImport:
					fmt.Fprintf(out, "%s: internal/images must only be used by internal/session\n", src.Position(spec.Pos()))
					failed = true
				case dockerImport:
					dockerName = importName(spec, "docker")
					if dockerName == "." {
						fmt.Fprintf(out, "%s: dot import of internal/docker is not allowed\n", src.Position(spec.Pos()))
						failed = true
					}
				case sessionImport:
					sessionName = importName(spec, "session")
					if sessionName == "." {
						fmt.Fprintf(out, "%s: dot import of internal/session is not allowed\n", src.Position(spec.Pos()))
						failed = true
					}
				}
			}

			if dockerName == "" && sessionName == "" {
				return nil
			}

			for node := range ast.Preorder(file) {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					continue
				}

				pkg, fn, ok := selectorCall(call)
				if !ok {
					continue
				}

				switch pkg {
				case dockerName:
					fmt.Fprintf(out, "%s: Docker calls must happen in the daemon (%s.%s)\n", src.Position(call.Pos()), pkg, fn)
					failed = true
				case sessionName:
					if !allowedSessionCall(fn) {
						fmt.Fprintf(out, "%s: session lifecycle calls must happen in the daemon (%s.%s)\n", src.Position(call.Pos()), pkg, fn)
						failed = true
					}
				}
			}

			return nil
		})

		if err != nil {
			return failed, err
		}
	}

	return failed, nil
}

func importName(spec *ast.ImportSpec, defaultName string) string {
	if spec.Name == nil {
		return defaultName
	}
	if spec.Name.Name == "_" {
		return ""
	}
	return spec.Name.Name
}

func selectorCall(call *ast.CallExpr) (string, string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", "", false
	}
	ident, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", "", false
	}
	return ident.Name, sel.Sel.Name, true
}

func allowedSessionCall(name string) bool {
	return name == "OpenStore" || strings.HasPrefix(name, "Validate")
}
