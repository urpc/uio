/*
 * Copyright 2024 the urpc project
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *      https://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package blockio

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestArchitectureImportBoundaries enforces blockio's strict one-way dependency
// boundary:
//  1. blockio non-test code may import only the standard library, uio,
//     internal/readcontrol, and internal/writecontrol.
//  2. No non-test Go file anywhere else in the module may import blockio.
func TestArchitectureImportBoundaries(t *testing.T) {
	const (
		modulePath  = "github.com/urpc/uio"
		blockioPath = modulePath + "/blockio"
	)
	allowedModuleImports := map[string]bool{
		modulePath:                             true,
		modulePath + "/internal/readcontrol":   true,
		modulePath + "/internal/writecontrol":  true,
	}

	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("abs root: %v", err)
	}
	fset := token.NewFileSet()

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "docs" || name == "examples" || name == "scripts" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		inBlockio := strings.HasPrefix(rel, "blockio/")

		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if inBlockio {
				// Standard library imports have no dot in the first path element.
				first := imp
				if idx := strings.IndexByte(first, '/'); idx >= 0 {
					first = first[:idx]
				}
				if strings.Contains(first, ".") && !allowedModuleImports[imp] {
					t.Errorf("%s imports disallowed package %q", rel, imp)
				}
			} else if imp == blockioPath {
				t.Errorf("non-blockio package file %s must not import %q", rel, imp)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk repo: %v", err)
	}
}
