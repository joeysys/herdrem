// Package scopedpath holds the path-containment primitives shared by the
// relay's local filesystem checks (internal/service, internal/coreclient) so
// both sides enforce identical boundary semantics.
package scopedpath

import (
	"path/filepath"
	"strings"
)

// Contains reports whether the absolute path lies inside the absolute root.
// Both arguments must already be canonical (cleaned, symlink-resolved where
// applicable); relative inputs never match.
func Contains(root, path string) bool {
	return filepath.IsAbs(root) && filepath.IsAbs(path) &&
		(path == root || strings.HasPrefix(path, strings.TrimRight(root, string(filepath.Separator))+string(filepath.Separator)))
}

// ResolveShell is a POSIX shell fragment appended immediately after a
// `p=<quoted-path>` assignment. It resolves p through symlinks on the remote
// host into r (fail closed: non-absolute p, unresolvable parent dir, a leaf
// of "." / "..", or more than 40 symlink hops all exit 1) and defines two
// helpers:
//   - within_root DIR — succeeds when r equals DIR or lies beneath it.
//   - resolve_dir DIR — prints DIR's physical path via cd -P/pwd -P with a
//     trailing "." sentinel; strip it with ${var%??} after a successful call.
const ResolveShell = `; unset CDPATH; hops=0; while :; do
 case "$p" in /*) ;; *) exit 1;; esac;
 if [ -d "$p" ]; then r=$(cd -P "$p" 2>/dev/null && pwd -P && printf .) || exit 1; r=${r%??}; break; fi;
 d=$(dirname "$p" && printf .) || exit 1; d=${d%??};
 b=$(basename "$p" && printf .) || exit 1; b=${b%??};
 rd=$(cd -P "$d" 2>/dev/null && pwd -P && printf .) || exit 1; rd=${rd%??};
 r="${rd%/}/$b";
 if [ ! -L "$r" ]; then case "$b" in .|..) exit 1;; esac; break; fi;
 [ "$hops" -lt 40 ] || exit 1; hops=$((hops + 1));
 p=$(readlink "$r" && printf .) || exit 1; p=${p%??};
 case "$p" in /*) ;; *) p="${rd%/}/$p";; esac;
 done; within_root() { case "x$r" in "x$1"|"x${1%/}"/*) return 0;; *) return 1;; esac; }; resolve_dir() { (cd -P "$1" 2>/dev/null && pwd -P && printf .); };`
