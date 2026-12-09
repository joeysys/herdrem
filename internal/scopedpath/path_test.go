package scopedpath

import (
	"path/filepath"
	"testing"
)

func TestContains(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "sub", "file.txt")
	siblingPrefix := root + "-sibling"
	volumeRoot := filepath.VolumeName(root) + string(filepath.Separator)

	cases := []struct {
		name string
		root string
		path string
		want bool
	}{
		{"root itself", root, root, true},
		{"descendant", root, inside, true},
		{"prefix sibling denied", root, filepath.Join(siblingPrefix, "x"), false},
		{"sibling dir denied", root, filepath.Join(filepath.Dir(root), "other"), false},
		{"relative path denied", root, "rel/path", false},
		{"relative root denied", "rel", inside, false},
		{"trailing slash root", root + string(filepath.Separator), inside, true},
		{"volume root contains all", volumeRoot, inside, true},
	}
	for _, tc := range cases {
		if got := Contains(tc.root, tc.path); got != tc.want {
			t.Errorf("%s: Contains(%q, %q) = %v, want %v", tc.name, tc.root, tc.path, got, tc.want)
		}
	}
}
