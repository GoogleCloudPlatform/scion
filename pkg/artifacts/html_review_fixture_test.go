// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package artifacts

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	xhtml "golang.org/x/net/html"
)

const (
	htmlReviewStarterDir = "../../resources/platform_skills/scion-artifacts/html-review"
	htmlReviewFixtureDir = "testdata/html-review"
)

// TestHTMLReviewLocalLinksExist verifies that every local href and src
// attribute in HTML files under both the shipped html-review starter and its
// pkg/artifacts test fixture resolves to an existing file within that root.
func TestHTMLReviewLocalLinksExist(t *testing.T) {
	roots := []struct {
		name string
		dir  string
	}{
		{name: "shipped-starter", dir: filepath.FromSlash(htmlReviewStarterDir)},
		{name: "test-fixture", dir: filepath.FromSlash(htmlReviewFixtureDir)},
	}

	for _, tc := range roots {
		t.Run(tc.name, func(t *testing.T) {
			checkedHTML, checkedLinks, errs := checkLocalHTMLLinks(tc.dir)
			if checkedHTML == 0 {
				t.Fatalf("no HTML files found under %s", tc.dir)
			}
			if checkedLinks == 0 {
				t.Fatalf("no local href/src links found in %d HTML files under %s", checkedHTML, tc.dir)
			}
			for _, err := range errs {
				t.Error(err)
			}
		})
	}
}

// TestHTMLReviewFixtureMatchesStarter catches unintended drift between files
// copied into pkg/artifacts/testdata/html-review and their canonical counterparts
// in resources/platform_skills/scion-artifacts/html-review.
func TestHTMLReviewFixtureMatchesStarter(t *testing.T) {
	starterRoot := filepath.FromSlash(htmlReviewStarterDir)
	fixtureRoot := filepath.FromSlash(htmlReviewFixtureDir)

	checked := 0
	err := filepath.WalkDir(fixtureRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(fixtureRoot, path)
		if err != nil {
			return err
		}
		checked++

		got, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read fixture %s: %v", path, err)
			return nil
		}
		starterPath := filepath.Join(starterRoot, rel)
		want, err := os.ReadFile(starterPath)
		if err != nil {
			t.Errorf("fixture file %s has no matching starter file at %s: %v", rel, starterPath, err)
			return nil
		}
		if !bytes.Equal(got, want) {
			t.Errorf("fixture file %s drifted from starter %s; keep them identical", path, starterPath)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", fixtureRoot, err)
	}
	if checked == 0 {
		t.Fatalf("no files found under %s", fixtureRoot)
	}
}

func TestCheckLocalHTMLLinks(t *testing.T) {
	t.Run("valid-and-external-links-pass", func(t *testing.T) {
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, "kits"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "kits", "report.css"), []byte("body{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "app.js"), []byte("console.log(1)"), 0o644); err != nil {
			t.Fatal(err)
		}
		doc := `<!doctype html><html><head>
			<link rel="stylesheet" href="./kits/report.css?v=1#top">
			<link rel="canonical" href="https://example.com/report">
		</head><body>
			<a href="#section">Anchor</a>
			<a href="mailto:test@example.com">Mail</a>
			<img src="data:image/gif;base64,R0lGODlhAQABAAAAACw=">
			<script src="./app.js"></script>
		</body></html>`
		if err := os.WriteFile(filepath.Join(root, "index.html"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}

		htmlCount, linkCount, errs := checkLocalHTMLLinks(root)
		if htmlCount != 1 || linkCount != 2 || len(errs) != 0 {
			t.Fatalf("got htmlCount=%d linkCount=%d errs=%v; want 1, 2, none", htmlCount, linkCount, errs)
		}
	})

	t.Run("missing-and-escaping-links-fail", func(t *testing.T) {
		root := t.TempDir()
		doc := `<!doctype html><html><head>
			<link rel="stylesheet" href="./kits/missing.css">
			<link rel="stylesheet" href="../outside.css">
		</head><body>
			<script src="./missing.js"></script>
		</body></html>`
		if err := os.WriteFile(filepath.Join(root, "index.html"), []byte(doc), 0o644); err != nil {
			t.Fatal(err)
		}

		htmlCount, linkCount, errs := checkLocalHTMLLinks(root)
		if htmlCount != 1 || linkCount != 3 || len(errs) != 3 {
			t.Fatalf("got htmlCount=%d linkCount=%d errs=%v; want 1, 3, 3 errors", htmlCount, linkCount, errs)
		}
	})
}

func checkLocalHTMLLinks(rootDir string) (htmlFiles int, localLinks int, errs []error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return 0, 0, []error{fmt.Errorf("resolve root %s: %w", rootDir, err)}
	}

	walkErr := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".html" && ext != ".htm" {
			return nil
		}
		htmlFiles++

		raw, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, fmt.Errorf("read %s: %w", path, err))
			return nil
		}
		doc, err := xhtml.Parse(bytes.NewReader(raw))
		if err != nil {
			errs = append(errs, fmt.Errorf("parse %s: %w", path, err))
			return nil
		}

		relHTML, _ := filepath.Rel(absRoot, path)
		var visit func(*xhtml.Node)
		visit = func(n *xhtml.Node) {
			if n.Type == xhtml.ElementNode {
				for _, attr := range n.Attr {
					key := strings.ToLower(attr.Key)
					if key != "href" && key != "src" {
						continue
					}
					target, isLocal, parseErr := resolveLocalLink(absRoot, path, attr.Val)
					if parseErr != nil {
						errs = append(errs, fmt.Errorf("%s <%s %s=%q>: %w", relHTML, n.Data, attr.Key, attr.Val, parseErr))
						continue
					}
					if !isLocal {
						continue
					}
					localLinks++

					relTarget, relErr := filepath.Rel(absRoot, target)
					if relErr != nil || relTarget == ".." || strings.HasPrefix(relTarget, ".."+string(filepath.Separator)) {
						errs = append(errs, fmt.Errorf("%s <%s %s=%q>: escapes root %s", relHTML, n.Data, attr.Key, attr.Val, rootDir))
						continue
					}
					info, statErr := os.Stat(target)
					if statErr != nil {
						errs = append(errs, fmt.Errorf("%s <%s %s=%q>: target %s missing: %w", relHTML, n.Data, attr.Key, attr.Val, relTarget, statErr))
						continue
					}
					if info.IsDir() {
						errs = append(errs, fmt.Errorf("%s <%s %s=%q>: target %s is a directory, want file", relHTML, n.Data, attr.Key, attr.Val, relTarget))
					}
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				visit(c)
			}
		}
		visit(doc)
		return nil
	})
	if walkErr != nil {
		errs = append(errs, fmt.Errorf("walk %s: %w", rootDir, walkErr))
	}
	return htmlFiles, localLinks, errs
}

func resolveLocalLink(absRoot, htmlPath, rawVal string) (target string, isLocal bool, err error) {
	val := strings.TrimSpace(rawVal)
	if val == "" || strings.HasPrefix(val, "#") || strings.HasPrefix(val, "//") {
		return "", false, nil
	}
	u, err := url.Parse(val)
	if err != nil {
		return "", false, fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "" || u.Host != "" {
		return "", false, nil
	}
	if u.Path == "" {
		return "", false, nil
	}
	if strings.HasPrefix(u.Path, "/") {
		return filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(strings.TrimPrefix(u.Path, "/")))), true, nil
	}
	return filepath.Clean(filepath.Join(filepath.Dir(htmlPath), filepath.FromSlash(u.Path))), true, nil
}
