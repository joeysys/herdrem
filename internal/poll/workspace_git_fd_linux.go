//go:build linux

package poll

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

type namedFileFD struct {
	name string
	file *os.File
	real string
}

func isErrNotDir(err error) bool {
	return errors.Is(err, syscall.ENOTDIR)
}

func isErrNotDirOrSymlink(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

func isOwnedByCurrentUserFD(f *os.File) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == uint32(os.Geteuid())
}

func fileDevIno(f *os.File) (uint64, uint64, bool) {
	if f == nil {
		return 0, 0, false
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

// openDirNoBlock opens a directory without following symlinks and without
// blocking on FIFOs.
func openDirNoBlock(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	fi, err := f.Stat()
	if err != nil || !fi.IsDir() {
		_ = f.Close()
		return nil, errors.New("not a directory")
	}
	return f, nil
}

// openDirAtNoBlock opens a child directory directly relative to dirFile via
// openat(O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK). Returns (nil, false, nil) on ENOENT.
func openDirAtNoBlock(dirFile *os.File, name string) (*os.File, bool, error) {
	if dirFile == nil || name == "" || strings.ContainsAny(name, "/\x00") {
		return nil, false, errors.New("invalid openat dir target")
	}
	fd, err := syscall.Openat(int(dirFile.Fd()), name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, false, nil
		}
		return nil, true, err
	}
	f := os.NewFile(uintptr(fd), name)
	fi, err := f.Stat()
	if err != nil || !fi.IsDir() {
		_ = f.Close()
		return nil, true, errors.New("not a directory")
	}
	return f, true, nil
}

// openSubpathDirAtNoBlock traverses a clean relative path component-by-component
// from rootFD via openat(O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK), rejecting symlinks,
// FIFOs, absolute paths, and ".." segments. Returns (nil, false, nil) on ENOENT.
func openSubpathDirAtNoBlock(rootFD *os.File, relPath string) (*os.File, bool, error) {
	if rootFD == nil || relPath == "" || strings.HasPrefix(relPath, "/") || strings.ContainsAny(relPath, "\x00\r\n") {
		return nil, false, errors.New("invalid relative subpath")
	}
	parts := strings.Split(relPath, "/")
	cur := rootFD
	ownedCur := false
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			if ownedCur {
				_ = cur.Close()
			}
			return nil, false, errors.New("unsafe subpath segment")
		}
		next, exists, err := openDirAtNoBlock(cur, part)
		if ownedCur {
			_ = cur.Close()
		}
		if err != nil || !exists {
			return nil, exists, err
		}
		cur = next
		ownedCur = true
	}
	if !ownedCur {
		return nil, false, errors.New("empty subpath")
	}
	return cur, true, nil
}

// openRegularAtNoBlock opens a non-symlink regular file directly relative to
// dirFile via openat(O_NOFOLLOW|O_NONBLOCK) so FIFOs never block the probe.
// Returns (nil, false, nil) on ENOENT. If maxBytes > 0, enforces size bound.
func openRegularAtNoBlock(dirFile *os.File, name string, maxBytes int64) (*os.File, bool, error) {
	if dirFile == nil || name == "" || strings.ContainsAny(name, "/\x00") {
		return nil, false, errors.New("invalid openat target")
	}
	fd, err := syscall.Openat(int(dirFile.Fd()), name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, false, nil
		}
		return nil, true, err
	}
	f := os.NewFile(uintptr(fd), name)
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, true, err
	}
	if !fi.Mode().IsRegular() || (maxBytes > 0 && fi.Size() > maxBytes) {
		_ = f.Close()
		return nil, true, errors.New("not a bounded regular file")
	}
	return f, true, nil
}

// readRegularFileAt reads a single non-symlink regular file directly relative
// to an already-opened directory FD via openat(O_NOFOLLOW|O_NONBLOCK).
// Returns (nil, false, nil) when absent.
func readRegularFileAt(dirFile *os.File, name string, maxBytes int64) ([]byte, bool, error) {
	f, exists, err := openRegularAtNoBlock(dirFile, name, maxBytes)
	if err != nil || !exists {
		return nil, exists, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, true, err
	}
	if int64(len(data)) > maxBytes {
		return nil, true, errors.New("file exceeded size bound")
	}
	return data, true, nil
}

// readGitHeadAt snapshots HEAD directly from the pinned gitdir FD. Regular
// files are read with O_NOFOLLOW|O_NONBLOCK; legacy symref symlinks pointing
// to refs/... are normalized into "ref: <target>\n". Any other symlink fails closed.
func readGitHeadAt(dirFile *os.File, maxBytes int64) ([]byte, error) {
	data, exists, err := readRegularFileAt(dirFile, "HEAD", maxBytes)
	if err == nil && exists {
		return data, nil
	}
	if !errors.Is(err, syscall.ELOOP) {
		if err != nil {
			return nil, err
		}
		return nil, os.ErrNotExist
	}
	target, rerr := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(dirFile.Fd())) + "/HEAD")
	if rerr != nil {
		return nil, rerr
	}
	if !strings.HasPrefix(target, "refs/") || strings.Contains(target, "..") || strings.ContainsAny(target, "\x00\r\n") {
		return nil, errors.New("unsafe HEAD symlink target")
	}
	return []byte("ref: " + target + "\n"), nil
}

// readFileAtRelPathNoBlock traverses a clean relative path component-by-component
// from rootFD via openat(O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK) and reads the final
// non-symlink regular file with O_NOFOLLOW|O_NONBLOCK. Returns (nil, false, nil)
// when any path component does not exist; any symlink, FIFO, non-regular file,
// size overflow, or unexpected error returns a non-nil error (fail closed).
func readFileAtRelPathNoBlock(rootFD *os.File, relPath string, maxBytes int64) ([]byte, bool, error) {
	if rootFD == nil || relPath == "" || strings.HasPrefix(relPath, "/") || strings.ContainsAny(relPath, "\x00\r\n") {
		return nil, false, errors.New("invalid relative file path")
	}
	parts := strings.Split(relPath, "/")
	cur := rootFD
	ownedCur := false
	defer func() {
		if ownedCur && cur != nil {
			_ = cur.Close()
		}
	}()
	for _, part := range parts[:len(parts)-1] {
		if part == "" || part == "." || part == ".." {
			return nil, false, errors.New("unsafe relative path segment")
		}
		next, exists, err := openDirAtNoBlock(cur, part)
		if ownedCur {
			_ = cur.Close()
			cur = nil
			ownedCur = false
		}
		if err != nil {
			return nil, true, err
		}
		if !exists {
			return nil, false, nil
		}
		cur = next
		ownedCur = true
	}
	leaf := parts[len(parts)-1]
	if leaf == "" || leaf == "." || leaf == ".." {
		return nil, false, errors.New("unsafe leaf path segment")
	}
	return readRegularFileAt(cur, leaf, maxBytes)
}

func isSafeReftableEntryName(name string) bool {
	if len(name) == 0 || len(name) > 255 || name == "." || name == ".." {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// copyReftableFilesFromDirFD validates reftable/tables.list inside srcDirFD via
// O_NOFOLLOW|O_NONBLOCK, requires every entry to be a single-component filename,
// copies ONLY the listed regular table files into dstBaseDir/reftable, and writes
// the validated tables.list. Any missing/traversal/symlink/FIFO entry fails closed.
func copyReftableFilesFromDirFD(srcDirFD *os.File, dstBaseDir string, maxFiles int, maxTotalBytes int64) error {
	rtFD, exists, err := openDirAtNoBlock(srcDirFD, "reftable")
	if err != nil {
		return err
	}
	if !exists {
		return errors.New("reftable directory missing")
	}
	defer rtFD.Close()

	rawList, listExists, err := readRegularFileAt(rtFD, "tables.list", 64<<10)
	if err != nil || !listExists {
		return errors.New("reftable tables.list unreadable or missing")
	}
	listText := strings.TrimSuffix(string(rawList), "\n")
	var entries []string
	if listText != "" {
		lines := strings.Split(listText, "\n")
		if len(lines) > maxFiles {
			return errors.New("reftable entry count exceeded limit")
		}
		for _, line := range lines {
			if !isSafeReftableEntryName(line) {
				return errors.New("unsafe reftable tables.list entry")
			}
			entries = append(entries, line)
		}
	}

	dstDir := filepath.Join(dstBaseDir, "reftable")
	if err := os.Mkdir(dstDir, 0o700); err != nil {
		return err
	}
	seen := make(map[string]bool, len(entries))
	var total int64
	for _, name := range entries {
		if seen[name] {
			continue
		}
		seen[name] = true
		rem := maxTotalBytes - total
		if rem <= 0 {
			return errors.New("reftable total size exceeded limit")
		}
		data, fExists, ferr := readRegularFileAt(rtFD, name, rem)
		if ferr != nil || !fExists {
			return errors.New("reftable table file missing or unsafe")
		}
		total += int64(len(data))
		if err := os.WriteFile(filepath.Join(dstDir, name), data, 0o600); err != nil {
			return err
		}
	}
	var outList []byte
	if len(entries) > 0 {
		outList = []byte(strings.Join(entries, "\n") + "\n")
	}
	return os.WriteFile(filepath.Join(dstDir, "tables.list"), outList, 0o600)
}

type dirEntryMeta struct {
	name        string
	isDir       bool
	isTrackable bool // regular file or symlink (matches Git dir.c untracked rules)
}

// readDirEntriesMetaAt enumerates dirFile via openat(".", O_DIRECTORY|O_NONBLOCK)
// and classifies each entry via lstat on /proc/self/fd/<fd>/<name> (never
// following symlinks on the child entry and never opening/blocking on FIFOs).
func readDirEntriesMetaAt(dirFile *os.File, maxEntries int) ([]dirEntryMeta, error) {
	if dirFile == nil {
		return nil, errors.New("nil dir fd")
	}
	fd, err := syscall.Openat(int(dirFile.Fd()), ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	dup := os.NewFile(uintptr(fd), ".")
	defer dup.Close()
	names, err := dup.Readdirnames(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > maxEntries {
		return nil, errors.New("directory entry count exceeded limit")
	}
	base := "/proc/self/fd/" + strconv.Itoa(int(dirFile.Fd())) + "/"
	out := make([]dirEntryMeta, 0, len(names))
	for _, n := range names {
		if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\x00") {
			return nil, errors.New("unsafe directory entry name")
		}
		fi, lerr := os.Lstat(base + n)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				continue
			}
			return nil, lerr
		}
		mode := fi.Mode()
		out = append(out, dirEntryMeta{
			name:        n,
			isDir:       mode.IsDir(),
			isTrackable: mode.IsRegular() || (mode&os.ModeSymlink != 0),
		})
	}
	return out, nil
}

func isAllowedPackFileName(name string) bool {
	if !strings.HasPrefix(name, "pack-") {
		return false
	}
	rest := name[len("pack-"):]
	dot := strings.IndexByte(rest, '.')
	if dot != 40 && dot != 64 {
		return false
	}
	ext := rest[dot+1:]
	if ext != "pack" && ext != "idx" && ext != "rev" {
		return false
	}
	for i := 0; i < dot; i++ {
		c := rest[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// openPackFilesAt enumerates objects/pack and pins ONLY standard pack-set files
// (pack-<40|64-hex>.{pack,idx,rev}) directly via openat(O_RDONLY|O_NOFOLLOW|O_NONBLOCK).
// multi-pack-index and auxiliary files are excluded (paired with core.multiPackIndex=false)
// so MIDX records can never redirect Git outside the pinned file set. Any symlink,
// FIFO, non-regular pack-set entry, or excessive file count fails closed.
func openPackFilesAt(packDirFile *os.File, packReal string, maxFiles int) ([]namedFileFD, error) {
	if packDirFile == nil {
		return nil, errors.New("nil pack dir fd")
	}
	fd, err := syscall.Openat(int(packDirFile.Fd()), ".", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	dup := os.NewFile(uintptr(fd), ".")
	defer dup.Close()
	names, err := dup.Readdirnames(maxFiles + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > maxFiles {
		return nil, errors.New("pack directory entry count exceeded limit")
	}
	sort.Strings(names)
	out := make([]namedFileFD, 0, len(names))
	closeAll := func() {
		for _, item := range out {
			if item.file != nil {
				_ = item.file.Close()
			}
		}
	}
	for _, n := range names {
		if !isAllowedPackFileName(n) {
			continue
		}
		f, exists, ferr := openRegularAtNoBlock(packDirFile, n, 0)
		if ferr != nil {
			closeAll()
			return nil, ferr
		}
		if !exists {
			continue
		}
		fReal := filepath.Join(packReal, n)
		if !verifyOpenRegFD(f, fReal) {
			_ = f.Close()
			closeAll()
			return nil, errors.New("pinned pack file path mismatch")
		}
		out = append(out, namedFileFD{name: n, file: f, real: fReal})
	}
	return out, nil
}
