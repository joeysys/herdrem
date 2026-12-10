package poll

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	wsGitStateDirty   = "dirty"
	wsGitStateClean   = "clean"
	wsGitStateNonGit  = "non_git"
	wsGitStateUnknown = "unknown"

	wsGitLocalTimeout      = 5 * time.Second
	wsGitRemoteTimeout     = 8 * time.Second
	wsGitMaxOutBytes       = 1 << 20 // 1 MiB
	wsGitMaxErrBytes       = 16 << 10
	wsGitMaxSubmoduleDepth = 4
	wsGitMaxRecordBytes    = 64 << 10 // 64 KiB per NUL-delimited ls-files record
)

type wsGitDiscoveryKind string

const (
	wsGitDiscUnknown wsGitDiscoveryKind = "unknown"
	wsGitDiscNonGit  wsGitDiscoveryKind = "non_git"
	wsGitDiscRepo    wsGitDiscoveryKind = "repo"
)

type wsGitDiscoveryResult struct {
	kind          wsGitDiscoveryKind
	topReal       string
	gitDirReal    string
	commonDirReal string
}

type wsGitProbeOutcome struct {
	state   string // dirty | clean | non_git | unknown
	topReal string // resolved checkout root when state is dirty/clean
}

// wsGitProbeFunc abstracts executing the two-step discovery+status probe for
// one (host, startPath, bound) candidate against that host's fresh cwd roots.
type wsGitProbeFunc func(ctx context.Context, host, startPath string, bound bool, freshRoots []string) wsGitProbeOutcome

var wsGitScrubbedEnv = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_COMMON_DIR":                   true,
	"GIT_INDEX_FILE":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_CEILING_DIRECTORIES":          true,
	"GIT_DISCOVERY_ACROSS_FILESYSTEM":  true,
	"GIT_EXTERNAL_DIFF":                true,
	"GIT_DIFF_OPTS":                    true,
	"GIT_PAGER":                        true,
	"PAGER":                            true,
	"GIT_CONFIG":                       true,
	"GIT_CONFIG_GLOBAL":                true,
	"GIT_CONFIG_SYSTEM":                true,
	"GIT_CONFIG_NOSYSTEM":              true,
	"GIT_CONFIG_COUNT":                 true,
	"GIT_CONFIG_PARAMETERS":            true,
	"GIT_SSH":                          true,
	"GIT_SSH_COMMAND":                  true,
	"GIT_ASKPASS":                      true,
	"SSH_ASKPASS":                      true,
	"GIT_EDITOR":                       true,
	"GIT_SEQUENCE_EDITOR":              true,
	"GIT_TEMPLATE_DIR":                 true,
	"GIT_EXEC_PATH":                    true,
	"GIT_PREFIX":                       true,
	"GIT_NO_LAZY_FETCH":                true,
	"GIT_ATTR_SOURCE":                  true,
}

var wsGitPinnedFlags = []string{
	"--no-optional-locks",
	"-c", "core.fsmonitor=false",
	"-c", "core.untrackedCache=false",
	"-c", "core.multiPackIndex=false",
	"-c", "core.commitGraph=false",
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.sshCommand=/bin/false",
	"-c", "credential.helper=",
	"-c", "diff.external=",
	"-c", "core.pager=cat",
	"-c", "gc.auto=0",
	"-c", "maintenance.auto=false",
	"-c", "status.submoduleSummary=false",
}

func wsGitSafeEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if wsGitScrubbedEnv[name] ||
			strings.HasPrefix(name, "GIT_CONFIG_KEY_") ||
			strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1")
}

func withEnvOverride(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

func withoutEnvKey(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func gitQuoteAltObjDir(dir string) string {
	if !strings.ContainsAny(dir, `:"\`) {
		return dir
	}
	var b strings.Builder
	b.Grow(len(dir) + 2)
	b.WriteByte('"')
	for i := 0; i < len(dir); i++ {
		if dir[i] == '\\' || dir[i] == '"' {
			b.WriteByte('\\')
		}
		b.WriteByte(dir[i])
	}
	b.WriteByte('"')
	return b.String()
}

type wsGitBoundedBuf struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

func (w *wsGitBoundedBuf) Write(p []byte) (int, error) {
	rem := w.limit - w.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			w.buf.Write(p)
		} else {
			w.buf.Write(p[:rem])
			w.overflow = true
			if w.cancel != nil {
				w.cancel()
			}
		}
	} else {
		w.overflow = true
		if w.cancel != nil {
			w.cancel()
		}
	}
	return len(p), nil
}

func wsProcFDAvailable() bool {
	_, err := os.Stat("/proc/self/fd/0")
	return err == nil
}

func buildSnapshotGitEnv(snap *localGitSnapshot) []string {
	env := append(wsGitSafeEnv(), "GIT_COMMON_DIR="+snap.commonDir)
	if snap.objectDir != "" {
		env = append(env, "GIT_OBJECT_DIRECTORY="+snap.objectDir)
	}
	if snap.indexFile != "" {
		env = append(env, "GIT_INDEX_FILE="+snap.indexFile)
	}
	return env
}

// runRestrictedLocalGitSnapshot runs git against a private immutable snapshot
// git-dir/common-dir (whose config/config.worktree/HEAD/packed-refs/info/index
// were copied from pinned FDs via O_NOFOLLOW|O_NONBLOCK) while pinning the
// worktree and repository data directories directly to ExtraFiles FDs via
// /proc/self/fd. Fails closed if /proc/self/fd is unavailable (never falls back
// to mutable paths).
func runRestrictedLocalGitSnapshot(
	ctx context.Context,
	timeout time.Duration,
	snap *localGitSnapshot,
	withWorkTree bool,
	args ...string,
) ([]byte, string, int, error) {
	if !wsProcFDAvailable() || snap == nil || snap.gitDir == "" || snap.commonDir == "" || len(snap.extraFiles) < 3 {
		return nil, "", -1, errors.New("fd-pinned git execution unavailable")
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := make([]string, 0, len(wsGitPinnedFlags)+4+len(args))
	fullArgs = append(fullArgs, wsGitPinnedFlags...)
	if withWorkTree {
		fullArgs = append(fullArgs, "-c", "core.bare=false")
	}
	fullArgs = append(fullArgs, "--git-dir="+snap.gitDir)
	if withWorkTree {
		fullArgs = append(fullArgs, "--work-tree=/proc/self/fd/3")
	}
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(rctx, "git", fullArgs...)
	cmd.Dir = string(os.PathSeparator)
	cmdEnv := buildSnapshotGitEnv(snap)
	if snap.attrObjectDir != "" {
		// Put the private immutable attrobj store FIRST (GIT_OBJECT_DIRECTORY)
		// and snap.objectDir as GIT_ALTERNATE_OBJECT_DIRECTORIES so attribute
		// blobs/trees (salted with a per-snapshot random nonce) are resolved
		// exclusively from private attrobj on every Git version.
		cmdEnv = withEnvOverride(cmdEnv, "GIT_OBJECT_DIRECTORY", snap.attrObjectDir)
		cmdEnv = withEnvOverride(cmdEnv, "GIT_ALTERNATE_OBJECT_DIRECTORIES", gitQuoteAltObjDir(snap.objectDir))
	}
	cmd.Env = cmdEnv
	cmd.ExtraFiles = snap.extraFiles
	stdout := &wsGitBoundedBuf{limit: wsGitMaxOutBytes, cancel: cancel}
	stderr := &wsGitBoundedBuf{limit: wsGitMaxErrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if stdout.overflow {
		return nil, stderr.buf.String(), -1, errors.New("git output exceeded limit")
	}
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return stdout.buf.Bytes(), stderr.buf.String(), exitCode, err
}

// runRestrictedLocalGitStatusSnapshot streams git status stdout in O(1) memory,
// recording only whether at least one byte was emitted while draining cleanly
// so huge dirty working trees never cause unbounded allocations or SIGPIPE.
func runRestrictedLocalGitStatusSnapshot(
	ctx context.Context,
	timeout time.Duration,
	snap *localGitSnapshot,
	args ...string,
) (bool, int, error) {
	if !wsProcFDAvailable() || snap == nil || snap.gitDir == "" || snap.commonDir == "" || len(snap.extraFiles) < 3 {
		return false, -1, errors.New("fd-pinned git execution unavailable")
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := make([]string, 0, len(wsGitPinnedFlags)+4+len(args))
	fullArgs = append(fullArgs, wsGitPinnedFlags...)
	fullArgs = append(fullArgs, "-c", "core.bare=false")
	fullArgs = append(fullArgs, "--git-dir="+snap.gitDir)
	fullArgs = append(fullArgs, "--work-tree=/proc/self/fd/3")
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(rctx, "git", fullArgs...)
	cmd.Dir = string(os.PathSeparator)
	cmdEnv := buildSnapshotGitEnv(snap)
	if snap.attrObjectDir != "" {
		// Put the private immutable attrobj store FIRST (GIT_OBJECT_DIRECTORY)
		// and snap.objectDir as GIT_ALTERNATE_OBJECT_DIRECTORIES so attribute
		// blobs/trees (salted with a per-snapshot random nonce) are resolved
		// exclusively from private attrobj on every Git version.
		cmdEnv = withEnvOverride(cmdEnv, "GIT_OBJECT_DIRECTORY", snap.attrObjectDir)
		cmdEnv = withEnvOverride(cmdEnv, "GIT_ALTERNATE_OBJECT_DIRECTORIES", gitQuoteAltObjDir(snap.objectDir))
	}
	cmd.Env = cmdEnv
	cmd.ExtraFiles = snap.extraFiles
	stderr := &wsGitBoundedBuf{limit: wsGitMaxErrBytes}
	cmd.Stderr = stderr
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return false, -1, err
	}
	if err := cmd.Start(); err != nil {
		return false, -1, err
	}
	var buf [64 << 10]byte
	hasOutput := false
	for {
		n, rerr := stdoutPipe.Read(buf[:])
		if n > 0 {
			hasOutput = true
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			_ = cmd.Wait()
			return false, -1, rerr
		}
	}
	err = cmd.Wait()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return hasOutput, exitCode, err
}

// runRestrictedLocalGitLsGitlinksSnapshot streams `git ls-files --stage -z`
// record-by-record in O(1) memory, enforcing wsGitMaxRecordBytes per NUL
// record and discarding every non-gitlink entry immediately so large clean
// monorepos (>1 MiB index output) never fail as UNKNOWN. If onEntryOID is
// non-nil, it is invoked for each non-gitlink entry's OID (for copying loose
// index blobs into the snapshot).
func runRestrictedLocalGitLsGitlinksSnapshot(
	ctx context.Context,
	timeout time.Duration,
	snap *localGitSnapshot,
	onEntryOID func(oid string) error,
) (links []wsGitlinkEntry, hasAnyEntry bool, hasConflict bool, ok bool) {
	if !wsProcFDAvailable() || snap == nil || snap.gitDir == "" || snap.commonDir == "" || len(snap.extraFiles) < 3 {
		return nil, false, false, false
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fullArgs := make([]string, 0, len(wsGitPinnedFlags)+5)
	fullArgs = append(fullArgs, wsGitPinnedFlags...)
	fullArgs = append(fullArgs, "--git-dir="+snap.gitDir, "ls-files", "--stage", "-z")

	cmd := exec.CommandContext(rctx, "git", fullArgs...)
	cmd.Dir = string(os.PathSeparator)
	cmdEnv := buildSnapshotGitEnv(snap)
	if snap.attrObjectDir != "" {
		// Put the private immutable attrobj store FIRST (GIT_OBJECT_DIRECTORY)
		// and snap.objectDir as GIT_ALTERNATE_OBJECT_DIRECTORIES so attribute
		// blobs/trees (salted with a per-snapshot random nonce) are resolved
		// exclusively from private attrobj on every Git version.
		cmdEnv = withEnvOverride(cmdEnv, "GIT_OBJECT_DIRECTORY", snap.attrObjectDir)
		cmdEnv = withEnvOverride(cmdEnv, "GIT_ALTERNATE_OBJECT_DIRECTORIES", gitQuoteAltObjDir(snap.objectDir))
	}
	cmd.Env = cmdEnv
	cmd.ExtraFiles = snap.extraFiles
	stderr := &wsGitBoundedBuf{limit: wsGitMaxErrBytes}
	cmd.Stderr = stderr
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, false, false
	}
	if err := cmd.Start(); err != nil {
		return nil, false, false, false
	}

	retainedBytes := 0
	parseOne := func(rec []byte) bool {
		if len(rec) == 0 {
			return true
		}
		hasAnyEntry = true
		if !bytes.HasPrefix(rec, []byte("160000 ")) {
			if onEntryOID != nil {
				sp1 := bytes.IndexByte(rec, ' ')
				if sp1 <= 0 || sp1+1 >= len(rec) {
					return false
				}
				rest := rec[sp1+1:]
				sp2 := bytes.IndexByte(rest, ' ')
				if sp2 <= 0 {
					return false
				}
				oid := string(rest[:sp2])
				if err := onEntryOID(oid); err != nil {
					return false
				}
			}
			return true
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab <= 0 {
			return false
		}
		meta := strings.Fields(string(rec[:tab]))
		if len(meta) != 3 || meta[0] != "160000" {
			return false
		}
		if meta[2] != "0" {
			hasConflict = true
			return true
		}
		oid := meta[1]
		if len(oid) != 40 && len(oid) != 64 {
			return false
		}
		p := string(rec[tab+1:])
		if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\r\n") {
			return false
		}
		retainedBytes += len(oid) + len(p) + 1
		if retainedBytes > wsGitMaxOutBytes {
			return false
		}
		links = append(links, wsGitlinkEntry{oid: oid, path: p})
		return true
	}

	var buf [64 << 10]byte
	var pending []byte
	parseErr := false
	for {
		n, rerr := stdoutPipe.Read(buf[:])
		if n > 0 && !parseErr {
			chunk := buf[:n]
			for len(chunk) > 0 {
				nul := bytes.IndexByte(chunk, 0)
				if nul < 0 {
					if len(pending)+len(chunk) > wsGitMaxRecordBytes {
						parseErr = true
						cancel()
						break
					}
					pending = append(pending, chunk...)
					break
				}
				var rec []byte
				if len(pending) > 0 {
					if len(pending)+nul > wsGitMaxRecordBytes {
						parseErr = true
						cancel()
						break
					}
					pending = append(pending, chunk[:nul]...)
					rec = pending
					pending = pending[:0]
				} else {
					if nul > wsGitMaxRecordBytes {
						parseErr = true
						cancel()
						break
					}
					rec = chunk[:nul]
				}
				if !parseOne(rec) {
					parseErr = true
					cancel()
					break
				}
				chunk = chunk[nul+1:]
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			parseErr = true
			break
		}
	}
	werr := cmd.Wait()
	if parseErr || werr != nil || len(pending) > 0 {
		return nil, false, false, false
	}
	return links, hasAnyEntry, hasConflict, true
}

func runRestrictedLocalGitConfigFile(ctx context.Context, timeout time.Duration, configFile string, args ...string) ([]byte, string, int, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fullArgs := make([]string, 0, len(wsGitPinnedFlags)+3+len(args))
	fullArgs = append(fullArgs, wsGitPinnedFlags...)
	fullArgs = append(fullArgs, "config", "--file", configFile)
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(rctx, "git", fullArgs...)
	cmd.Dir = string(os.PathSeparator)
	cmd.Env = wsGitSafeEnv()
	stdout := &wsGitBoundedBuf{limit: wsGitMaxOutBytes, cancel: cancel}
	stderr := &wsGitBoundedBuf{limit: wsGitMaxErrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if stdout.overflow {
		return nil, stderr.buf.String(), -1, errors.New("git config output exceeded limit")
	}
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	return stdout.buf.Bytes(), stderr.buf.String(), exitCode, err
}

func wsPathContained(target, root string) bool {
	target = filepath.Clean(target)
	root = filepath.Clean(root)
	if target == root {
		return true
	}
	if root == string(os.PathSeparator) {
		return strings.HasPrefix(target, string(os.PathSeparator))
	}
	return strings.HasPrefix(target, root+string(os.PathSeparator))
}

func resolveLocalRoots(roots []string) []string {
	seen := make(map[string]bool, len(roots))
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" || !filepath.IsAbs(r) || strings.ContainsAny(r, "\x00\r\n") {
			continue
		}
		real, err := filepath.EvalSymlinks(filepath.Clean(r))
		if err != nil {
			continue
		}
		real = filepath.Clean(real)
		if !seen[real] {
			seen[real] = true
			out = append(out, real)
		}
	}
	return out
}

func wsPathInResolvedRoots(real string, resolvedRoots []string) bool {
	real = filepath.Clean(real)
	for _, r := range resolvedRoots {
		if wsPathContained(real, r) {
			return true
		}
	}
	return false
}

func wsFdPath(f *os.File) (string, error) {
	if f == nil {
		return "", errors.New("nil fd")
	}
	proc := "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))
	target, err := os.Readlink(proc)
	if err != nil || target == "" {
		return "", errors.New("cannot resolve open fd via /proc/self/fd")
	}
	return filepath.Clean(target), nil
}

// isValidGitDirPairFD validates via non-blocking FD opens that gitDirFile has
// a readable HEAD and commonDirFile has objects/ plus refs/ or reftable/.
func isValidGitDirPairFD(gitDirFile, commonDirFile *os.File) bool {
	if _, err := readGitHeadAt(gitDirFile, 8192); err != nil {
		return false
	}
	objFD, objExists, err := openDirAtNoBlock(commonDirFile, "objects")
	if err != nil || !objExists {
		return false
	}
	_ = objFD.Close()
	refsFD, refsExists, err := openDirAtNoBlock(commonDirFile, "refs")
	if err == nil && refsExists {
		_ = refsFD.Close()
		return true
	}
	if err != nil && !isErrNotDir(err) {
		return false
	}
	rtFD, rtExists, err := openDirAtNoBlock(commonDirFile, "reftable")
	if err == nil && rtExists {
		_ = rtFD.Close()
		return true
	}
	return false
}

// probeBareOrGitDirFD checks via non-blocking opens whether dirFile itself is
// a Git directory or bare repository (HEAD + objects/ + refs/|reftable/).
// Returns wsGitDiscRepo if yes, wsGitDiscNonGit if clearly not, or
// wsGitDiscUnknown if any marker cannot be inspected safely (e.g. FIFO/error).
func probeBareOrGitDirFD(dirFile *os.File) wsGitDiscoveryKind {
	if _, err := readGitHeadAt(dirFile, 8192); err != nil {
		if os.IsNotExist(err) {
			return wsGitDiscNonGit
		}
		return wsGitDiscUnknown
	}
	objFD, objExists, err := openDirAtNoBlock(dirFile, "objects")
	if err != nil {
		if isErrNotDir(err) {
			return wsGitDiscNonGit
		}
		return wsGitDiscUnknown
	}
	if !objExists {
		return wsGitDiscNonGit
	}
	_ = objFD.Close()
	refsFD, refsExists, err := openDirAtNoBlock(dirFile, "refs")
	if err == nil && refsExists {
		_ = refsFD.Close()
		return wsGitDiscRepo
	}
	if err != nil && !isErrNotDir(err) {
		return wsGitDiscUnknown
	}
	rtFD, rtExists, err := openDirAtNoBlock(dirFile, "reftable")
	if err == nil && rtExists {
		_ = rtFD.Close()
		return wsGitDiscRepo
	}
	if err != nil && !isErrNotDir(err) {
		return wsGitDiscUnknown
	}
	return wsGitDiscNonGit
}

func resolveCommonDirFromGitDirFD(gitDirFile *os.File, gitDirReal string, resolvedRoots []string) (string, *os.File, error) {
	cdRaw, cdExists, err := readRegularFileAt(gitDirFile, "commondir", 8192)
	if err != nil {
		return "", nil, err
	}
	commonDirReal := gitDirReal
	if cdExists {
		rel := strings.TrimSpace(string(cdRaw))
		if rel == "" || strings.ContainsAny(rel, "\x00\r\n") {
			return "", nil, errors.New("invalid commondir file")
		}
		if !filepath.IsAbs(rel) {
			rel = filepath.Join(gitDirReal, rel)
		}
		resolved, rerr := filepath.EvalSymlinks(filepath.Clean(rel))
		if rerr != nil {
			return "", nil, rerr
		}
		commonDirReal = filepath.Clean(resolved)
	}
	if !wsPathInResolvedRoots(commonDirReal, resolvedRoots) {
		return "", nil, errors.New("commondir outside authorized roots")
	}
	commonDirFile, err := openDirNoBlock(commonDirReal)
	if err != nil {
		return "", nil, err
	}
	if !verifyOpenDirFD(commonDirFile, commonDirReal) {
		_ = commonDirFile.Close()
		return "", nil, errors.New("commondir fd verification failed")
	}
	return commonDirReal, commonDirFile, nil
}

// probeDotGitAtFD inspects ".git" inside dirFile strictly via O_NOFOLLOW|O_NONBLOCK
// (never invoking git on the live repository, so FIFOs in .git or .git/config
// never block discovery). Any gitdir/commondir target is checked against
// resolvedRoots BEFORE opening it. Returns wsGitDiscNonGit when .git does not
// exist, wsGitDiscRepo with open verified gitDirFile/commonDirFile when a valid
// repo marker is found, or wsGitDiscUnknown fail-closed on any corrupt/FIFO/
// symlink, unauthorized, or unreadable entry.
func probeDotGitAtFD(dirFile *os.File, dirReal string, resolvedRoots []string) (wsGitDiscoveryKind, string, string, *os.File, *os.File) {
	dotGitDir, exists, err := openDirAtNoBlock(dirFile, ".git")
	if err == nil && exists {
		gitDirReal := filepath.Join(dirReal, ".git")
		if !wsPathInResolvedRoots(gitDirReal, resolvedRoots) || !verifyOpenDirFD(dotGitDir, gitDirReal) {
			_ = dotGitDir.Close()
			return wsGitDiscUnknown, "", "", nil, nil
		}
		commonDirReal, commonDirFile, cerr := resolveCommonDirFromGitDirFD(dotGitDir, gitDirReal, resolvedRoots)
		if cerr != nil {
			_ = dotGitDir.Close()
			return wsGitDiscUnknown, "", "", nil, nil
		}
		if !isValidGitDirPairFD(dotGitDir, commonDirFile) {
			_ = commonDirFile.Close()
			_ = dotGitDir.Close()
			return wsGitDiscUnknown, "", "", nil, nil
		}
		return wsGitDiscRepo, gitDirReal, commonDirReal, dotGitDir, commonDirFile
	}
	if err == nil && !exists {
		return wsGitDiscNonGit, "", "", nil, nil
	}
	if !isErrNotDir(err) {
		return wsGitDiscUnknown, "", "", nil, nil
	}

	// .git exists and is not a directory -> must be a non-symlink regular gitfile.
	raw, fExists, ferr := readRegularFileAt(dirFile, ".git", 8192)
	if ferr != nil || !fExists {
		return wsGitDiscUnknown, "", "", nil, nil
	}
	line := strings.TrimRight(string(raw), "\r\n")
	if strings.ContainsAny(line, "\x00\r\n") || !strings.HasPrefix(line, "gitdir:") {
		return wsGitDiscUnknown, "", "", nil, nil
	}
	target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if target == "" {
		return wsGitDiscUnknown, "", "", nil, nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dirReal, target)
	}
	gitDirReal, rerr := filepath.EvalSymlinks(filepath.Clean(target))
	if rerr != nil {
		return wsGitDiscUnknown, "", "", nil, nil
	}
	gitDirReal = filepath.Clean(gitDirReal)
	if !wsPathInResolvedRoots(gitDirReal, resolvedRoots) {
		return wsGitDiscUnknown, "", "", nil, nil
	}
	gitDirFile, oerr := openDirNoBlock(gitDirReal)
	if oerr != nil {
		return wsGitDiscUnknown, "", "", nil, nil
	}
	if !verifyOpenDirFD(gitDirFile, gitDirReal) {
		_ = gitDirFile.Close()
		return wsGitDiscUnknown, "", "", nil, nil
	}
	commonDirReal, commonDirFile, cerr := resolveCommonDirFromGitDirFD(gitDirFile, gitDirReal, resolvedRoots)
	if cerr != nil {
		_ = gitDirFile.Close()
		return wsGitDiscUnknown, "", "", nil, nil
	}
	if !isValidGitDirPairFD(gitDirFile, commonDirFile) {
		_ = commonDirFile.Close()
		_ = gitDirFile.Close()
		return wsGitDiscUnknown, "", "", nil, nil
	}
	return wsGitDiscRepo, gitDirReal, commonDirReal, gitDirFile, commonDirFile
}

// discoverLocalGitRepoFD performs Step 1 repository discovery purely through
// non-blocking, no-follow directory FDs — never spawning git against live
// repository files (preventing FIFO hangs in .git/config or config.worktree
// during discovery).
func discoverLocalGitRepoFD(realStart string, bound bool, resolvedRoots []string) (wsGitDiscoveryResult, *os.File, *os.File, *os.File) {
	dir := filepath.Clean(realStart)
	startFD, err := openDirNoBlock(dir)
	if err != nil || !verifyOpenDirFD(startFD, dir) {
		if startFD != nil {
			_ = startFD.Close()
		}
		return wsGitDiscoveryResult{kind: wsGitDiscUnknown}, nil, nil, nil
	}
	startInfo, err := startFD.Stat()
	if err != nil {
		_ = startFD.Close()
		return wsGitDiscoveryResult{kind: wsGitDiscUnknown}, nil, nil, nil
	}
	startDev, hasStartDev := fileDeviceID(startInfo)

	curFD := startFD
	for {
		if hasStartDev {
			curInfo, serr := curFD.Stat()
			if serr != nil {
				_ = curFD.Close()
				return wsGitDiscoveryResult{kind: wsGitDiscUnknown}, nil, nil, nil
			}
			if curDev, ok := fileDeviceID(curInfo); ok && curDev != startDev {
				// Stopped at mount boundary, matching Git's default no-cross-fs discovery.
				_ = curFD.Close()
				return wsGitDiscoveryResult{kind: wsGitDiscNonGit}, nil, nil, nil
			}
		}

		kind, gitDirReal, commonDirReal, gitDirFile, commonDirFile := probeDotGitAtFD(curFD, dir, resolvedRoots)
		switch kind {
		case wsGitDiscRepo:
			topReal := dir
			if (bound && topReal != realStart) ||
				!wsPathInResolvedRoots(topReal, resolvedRoots) ||
				!wsPathInResolvedRoots(gitDirReal, resolvedRoots) ||
				!wsPathInResolvedRoots(commonDirReal, resolvedRoots) ||
				!wsPathContained(gitDirReal, commonDirReal) ||
				!isOwnedByCurrentUserFD(curFD) ||
				!isOwnedByCurrentUserFD(gitDirFile) ||
				!isOwnedByCurrentUserFD(commonDirFile) {
				_ = commonDirFile.Close()
				_ = gitDirFile.Close()
				_ = curFD.Close()
				return wsGitDiscoveryResult{kind: wsGitDiscUnknown}, nil, nil, nil
			}
			return wsGitDiscoveryResult{
				kind:          wsGitDiscRepo,
				topReal:       topReal,
				gitDirReal:    gitDirReal,
				commonDirReal: commonDirReal,
			}, curFD, gitDirFile, commonDirFile
		case wsGitDiscUnknown:
			_ = curFD.Close()
			return wsGitDiscoveryResult{kind: wsGitDiscUnknown}, nil, nil, nil
		}

		// No .git marker here -> check whether curFD itself is a gitdir / bare repo.
		switch probeBareOrGitDirFD(curFD) {
		case wsGitDiscRepo:
			_ = curFD.Close()
			return wsGitDiscoveryResult{kind: wsGitDiscNonGit}, nil, nil, nil
		case wsGitDiscUnknown:
			_ = curFD.Close()
			return wsGitDiscoveryResult{kind: wsGitDiscUnknown}, nil, nil, nil
		}

		_ = curFD.Close()
		parent := filepath.Dir(dir)
		if parent == dir {
			return wsGitDiscoveryResult{kind: wsGitDiscNonGit}, nil, nil, nil
		}
		dir = parent
		nextFD, nerr := openDirNoBlock(dir)
		if nerr != nil || !verifyOpenDirFD(nextFD, dir) {
			if nextFD != nil {
				_ = nextFD.Close()
			}
			return wsGitDiscoveryResult{kind: wsGitDiscUnknown}, nil, nil, nil
		}
		curFD = nextFD
	}
}

// verifyRepoOwnershipFD verifies .git and (for linked worktrees) <gitdir>/gitdir
// strictly through the already-opened non-blocking directory FDs via
// openat(O_NOFOLLOW|O_NONBLOCK), eliminating Lstat->Open races and FIFO hangs.
// When submoduleOfCommonDir is non-empty, modern submodules whose .git file
// points into the superproject's commonDir (e.g. .git/modules/...) are also accepted.
func verifyRepoOwnershipFD(topFile, gitDirFile *os.File, disc wsGitDiscoveryResult, submoduleOfCommonDir string) bool {
	if !wsPathContained(disc.gitDirReal, disc.commonDirReal) {
		return false
	}
	if disc.gitDirReal == disc.commonDirReal {
		if disc.gitDirReal == filepath.Join(disc.topReal, ".git") {
			dotGitDir, exists, err := openDirAtNoBlock(topFile, ".git")
			if err != nil || !exists {
				return false
			}
			defer dotGitDir.Close()
			di, derr := dotGitDir.Stat()
			gi, gerr := gitDirFile.Stat()
			return derr == nil && gerr == nil && os.SameFile(di, gi)
		}
		if submoduleOfCommonDir != "" && wsPathContained(disc.gitDirReal, submoduleOfCommonDir) {
			dotGitFile, dotExists, dotErr := openRegularAtNoBlock(topFile, ".git", 8192)
			if dotErr != nil || !dotExists {
				return false
			}
			_ = dotGitFile.Close()
			return true
		}
		return false
	}
	// Linked worktree: verify <topReal>/.git is a non-symlink regular file via
	// non-blocking openat, and read <gitDirReal>/gitdir via non-blocking openat.
	dotGitFile, dotExists, dotErr := openRegularAtNoBlock(topFile, ".git", 8192)
	if dotErr != nil || !dotExists {
		return false
	}
	_ = dotGitFile.Close()

	raw, exists, err := readRegularFileAt(gitDirFile, "gitdir", 8192)
	if err != nil || !exists {
		return false
	}
	backRef := strings.TrimSpace(string(raw))
	if backRef == "" || strings.ContainsAny(backRef, "\x00\r\n") {
		return false
	}
	if !filepath.IsAbs(backRef) {
		backRef = filepath.Join(disc.gitDirReal, backRef)
	}
	backRef = filepath.Clean(backRef)
	backParent, err := filepath.EvalSymlinks(filepath.Dir(backRef))
	if err != nil {
		return false
	}
	return filepath.Join(filepath.Clean(backParent), filepath.Base(backRef)) == filepath.Join(disc.topReal, ".git")
}

// parseGitSharedIndexName parses a Git binary DIRC v2/v3/v4 index file and
// extracts the single base sharedindex.<hex> filename referenced by its "link"
// split-index extension (if any). Returns "" for normal (non-split) indexes.
func parseGitSharedIndexName(data []byte, hashLen int) string {
	if hashLen != 20 && hashLen != 32 {
		return ""
	}
	if len(data) < 12+hashLen || string(data[:4]) != "DIRC" {
		return ""
	}
	ver := binary.BigEndian.Uint32(data[4:8])
	count := binary.BigEndian.Uint32(data[8:12])
	if ver < 2 || ver > 4 {
		return ""
	}
	pos := 12
	fixed := 40 + hashLen
	for i := uint32(0); i < count; i++ {
		start := pos
		if pos+fixed+2 > len(data) {
			return ""
		}
		flags := binary.BigEndian.Uint16(data[pos+fixed : pos+fixed+2])
		pos += fixed + 2
		if ver >= 3 && (flags&0x4000) != 0 {
			if pos+2 > len(data) {
				return ""
			}
			pos += 2
		}
		if ver == 4 {
			for pos < len(data) && (data[pos]&0x80) != 0 {
				pos++
			}
			if pos >= len(data) {
				return ""
			}
			pos++
		}
		nul := bytes.IndexByte(data[pos:], 0)
		if nul < 0 {
			return ""
		}
		pos += nul + 1
		if ver < 4 {
			if rem := (pos - start) % 8; rem != 0 {
				pos += 8 - rem
			}
		}
	}
	end := len(data) - hashLen
	for pos+8 <= end {
		sig := string(data[pos : pos+4])
		extLen := int(binary.BigEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if extLen < 0 || pos+extLen > end {
			break
		}
		if sig == "link" && extLen >= hashLen {
			oid := data[pos : pos+hashLen]
			allZero := true
			for _, b := range oid {
				if b != 0 {
					allZero = false
					break
				}
			}
			if allZero {
				return ""
			}
			return "sharedindex." + hex.EncodeToString(oid)
		}
		pos += extLen
	}
	return ""
}

func detectActiveSharedIndexName(idxData []byte, cfgData []byte) string {
	hashLen := 20
	if bytes.Contains(bytes.ToLower(cfgData), []byte("objectformat")) &&
		bytes.Contains(bytes.ToLower(cfgData), []byte("sha256")) {
		hashLen = 32
	}
	if name := parseGitSharedIndexName(idxData, hashLen); name != "" {
		return name
	}
	if hashLen == 20 {
		return parseGitSharedIndexName(idxData, 32)
	}
	return parseGitSharedIndexName(idxData, 20)
}

type pinnedFDCheck struct {
	file         *os.File
	expectedReal string
	isDir        bool
}

type localGitSnapshot struct {
	rootDir            string
	gitDir             string
	commonDir          string
	objectDir          string
	attrObjectDir      string
	indexFile          string
	configFiles        []string
	extraFiles         []*os.File
	ownedFiles         []*os.File
	pinnedChecks       []pinnedFDCheck
	hasHead            bool
	headOID            string
	gitlinks           []wsGitlinkEntry
	hasAnyIndexEntry   bool
	hasGitlinkConflict bool
}

func (s *localGitSnapshot) cleanup() {
	if s == nil {
		return
	}
	for _, f := range s.ownedFiles {
		if f != nil {
			_ = f.Close()
		}
	}
	s.ownedFiles = nil
	if s.rootDir != "" {
		_ = os.RemoveAll(s.rootDir)
	}
}

func (s *localGitSnapshot) addPinnedFD(f *os.File, expectedReal string, isDir bool) string {
	fdNum := 3 + len(s.extraFiles)
	s.extraFiles = append(s.extraFiles, f)
	s.ownedFiles = append(s.ownedFiles, f)
	s.pinnedChecks = append(s.pinnedChecks, pinnedFDCheck{file: f, expectedReal: expectedReal, isDir: isDir})
	return "/proc/self/fd/" + strconv.Itoa(fdNum)
}

func (s *localGitSnapshot) verifyPinnedFDs() bool {
	if s == nil {
		return false
	}
	for _, chk := range s.pinnedChecks {
		if chk.isDir {
			if !verifyOpenDirFD(chk.file, chk.expectedReal) {
				return false
			}
		} else if !verifyOpenRegFD(chk.file, chk.expectedReal) {
			return false
		}
	}
	return true
}

func copyInfoFilesFromDirFD(srcDirFD *os.File, dstBaseDir string, maxBytes int64) error {
	infoFD, exists, err := openDirAtNoBlock(srcDirFD, "info")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	defer infoFD.Close()
	infoDst := filepath.Join(dstBaseDir, "info")
	madeDir := false
	for _, name := range []string{"exclude", "attributes", "sparse-checkout"} {
		data, fExists, ferr := readRegularFileAt(infoFD, name, maxBytes)
		if ferr != nil {
			return ferr
		}
		if !fExists {
			continue
		}
		if !madeDir {
			if err := os.Mkdir(infoDst, 0o700); err != nil {
				return err
			}
			madeDir = true
		}
		if err := os.WriteFile(filepath.Join(infoDst, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// hasAlternatesInObjectsFD reports whether objects/info/alternates or
// objects/info/http-alternates exists (or cannot be safely inspected).
// Existing alternates fail closed so the probe never misreports a shared-clone
// repo, while the isolated snapCommon/objects/info directory remains empty so
// alternates created mid-probe can never be read by git.
func hasAlternatesInObjectsFD(objectsFD *os.File) bool {
	infoFD, exists, err := openDirAtNoBlock(objectsFD, "info")
	if err != nil {
		return true
	}
	if !exists {
		return false
	}
	defer infoFD.Close()
	for _, name := range []string{"alternates", "http-alternates"} {
		f, fExists, ferr := openRegularAtNoBlock(infoFD, name, 64<<10)
		if ferr != nil || fExists {
			if f != nil {
				_ = f.Close()
			}
			return true
		}
	}
	return false
}

// copyHeadRefChainFromFDs resolves and copies ONLY the verified loose ref chain
// referenced by HEAD (up to 8 symref hops) using non-blocking O_NOFOLLOW|O_NONBLOCK
// FD traversal, rejecting symlinks or FIFOs along the chain fail-closed.
// Live refs/ directories are never symlinked into the snapshot.
func copyHeadRefChainFromFDs(gitDirFile, commonDirFile *os.File, linked bool, snapGitDir, snapCommonDir string, headData []byte) error {
	const (
		maxRefHops  = 8
		maxRefBytes = 1024
	)
	if err := os.Mkdir(filepath.Join(snapCommonDir, "refs"), 0o700); err != nil {
		return err
	}
	seen := make(map[string]bool, 4)
	curData := headData
	for hop := 0; hop < maxRefHops; hop++ {
		line := strings.TrimSpace(string(curData))
		if !strings.HasPrefix(line, "ref:") {
			return nil
		}
		refName := strings.TrimSpace(strings.TrimPrefix(line, "ref:"))
		if !strings.HasPrefix(refName, "refs/") || len(refName) > 512 || strings.ContainsAny(refName, "\x00\r\n") {
			return errors.New("unsafe symref target")
		}
		if seen[refName] {
			return errors.New("symref cycle")
		}
		seen[refName] = true

		var data []byte
		var dstBase string
		found := false
		if linked {
			d, exists, err := readFileAtRelPathNoBlock(gitDirFile, refName, maxRefBytes)
			if err != nil {
				return err
			}
			if exists {
				data = d
				dstBase = snapGitDir
				found = true
			}
		}
		if !found {
			d, exists, err := readFileAtRelPathNoBlock(commonDirFile, refName, maxRefBytes)
			if err != nil {
				return err
			}
			if !exists {
				// Absent loose ref is normal when stored in copied packed-refs or unborn HEAD.
				return nil
			}
			data = d
			dstBase = snapCommonDir
		}
		dstPath := filepath.Join(dstBase, filepath.FromSlash(refName))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(dstPath, data, 0o600); err != nil {
			return err
		}
		curData = data
	}
	return errors.New("symref depth exceeded")
}

func detectSnapshotRefStorage(ctx context.Context, commonCfgPath string) (string, error) {
	// Refuse any include/includeIf before querying refstorage from the snapshot.
	if _, _, incCode, incErr := runRestrictedLocalGitConfigFile(
		ctx, wsGitLocalTimeout, commonCfgPath,
		"--no-includes", "--name-only", "--get-regexp", `^(include|includeif)\.`); incErr == nil || incCode != 1 {
		return "", errors.New("unsafe include directive in repo config")
	}
	out, _, code, err := runRestrictedLocalGitConfigFile(
		ctx, wsGitLocalTimeout, commonCfgPath,
		"--no-includes", "--get", "extensions.refstorage")
	if err != nil {
		if code == 1 {
			return "files", nil
		}
		return "", errors.New("cannot inspect extensions.refstorage")
	}
	val := strings.ToLower(strings.TrimSpace(string(out)))
	if val == "" || val == "files" {
		return "files", nil
	}
	if val == "reftable" {
		return "reftable", nil
	}
	return "", errors.New("unsupported extensions.refstorage")
}

func isValidHexOID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

type looseObjectCopier struct {
	objFD               *os.File
	objReal             string
	snap                *localGitSnapshot
	hexFDs              map[string]*os.File // nil entry caches ENOENT
	madeSnapHex         map[string]bool
	copiedOIDs          map[string]bool
	totalBytes          int64
	pinnedLooseCount    int
	maxCopyBlobBytes    int64
	maxCopyMetaBytes    int64
	preferPinAfterBytes int64
	maxTotalCopyBytes   int64
	maxPinnedLoose      int
}

func newLooseObjectCopier(objFD *os.File, objReal string, snap *localGitSnapshot) *looseObjectCopier {
	return &looseObjectCopier{
		objFD:               objFD,
		objReal:             objReal,
		snap:                snap,
		hexFDs:              make(map[string]*os.File, 32),
		madeSnapHex:         make(map[string]bool, 32),
		copiedOIDs:          make(map[string]bool, 64),
		maxCopyBlobBytes:    1 << 20,  // copy small blobs <= 1 MiB while under preferPinAfterBytes
		maxCopyMetaBytes:    16 << 20, // commits/trees copied up to 16 MiB for cat-file --batch
		preferPinAfterBytes: 32 << 20, // prefer zero-copy FD-pinning for blobs after 32 MiB copied
		maxTotalCopyBytes:   64 << 20, // total bounded copy budget (including FD-exhaustion fallback)
		maxPinnedLoose:      64,
	}
}

func (c *looseObjectCopier) close() {
	for _, f := range c.hexFDs {
		if f != nil {
			_ = f.Close()
		}
	}
	c.hexFDs = nil
}

// exposeIfLoose makes a loose object available inside snap.objectDir strictly
// via O_NOFOLLOW|O_NONBLOCK. Small blobs (<= 1 MiB, up to 32 MiB copied) are
// copied into private files; larger blobs or blobs past 32 MiB are zero-copy
// FD-pinned (up to 64 FDs), falling back to bounded copy up to 64 MiB total
// if the FD budget is exhausted.
func (c *looseObjectCopier) exposeIfLoose(oid string, allowFDPin bool) error {
	if c.copiedOIDs[oid] {
		return nil
	}
	if !isValidHexOID(oid) {
		return errors.New("invalid object oid")
	}
	prefix := oid[:2]
	rest := oid[2:]
	subFD, cached := c.hexFDs[prefix]
	if !cached {
		f, exists, err := openDirAtNoBlock(c.objFD, prefix)
		if err != nil {
			return err
		}
		if !exists {
			c.hexFDs[prefix] = nil
			c.copiedOIDs[oid] = true
			return nil
		}
		subReal := filepath.Join(c.objReal, prefix)
		if !verifyOpenDirFD(f, subReal) {
			_ = f.Close()
			return errors.New("loose object subdir path mismatch")
		}
		c.hexFDs[prefix] = f
		subFD = f
	}
	if subFD == nil {
		c.copiedOIDs[oid] = true
		return nil
	}

	f, exists, err := openRegularAtNoBlock(subFD, rest, 0)
	if err != nil {
		return err
	}
	c.copiedOIDs[oid] = true
	if !exists {
		return nil
	}
	fReal := filepath.Join(c.objReal, prefix, rest)
	fi, serr := f.Stat()
	if serr != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return errors.New("loose object is not regular")
	}
	dstHex := filepath.Join(c.snap.objectDir, prefix)
	if !c.madeSnapHex[prefix] {
		if err := os.Mkdir(dstHex, 0o700); err != nil {
			_ = f.Close()
			return err
		}
		c.madeSnapHex[prefix] = true
	}

	wantPin := allowFDPin && (fi.Size() > c.maxCopyBlobBytes || c.totalBytes+fi.Size() > c.preferPinAfterBytes)
	if wantPin && c.pinnedLooseCount < c.maxPinnedLoose {
		if !verifyOpenRegFD(f, fReal) {
			_ = f.Close()
			return errors.New("loose blob fd-pin path mismatch")
		}
		link := c.snap.addPinnedFD(f, fReal, false)
		c.pinnedLooseCount++
		return os.Symlink(link, filepath.Join(dstHex, rest))
	}

	defer f.Close()
	rem := c.maxTotalCopyBytes - c.totalBytes
	if rem <= 0 {
		return errors.New("loose object copy budget exceeded")
	}
	copyLimit := c.maxCopyMetaBytes
	if copyLimit > rem {
		copyLimit = rem
	}
	if fi.Size() > copyLimit {
		return errors.New("loose object exceeded copy size bound")
	}
	data, rerr := io.ReadAll(io.LimitReader(f, copyLimit+1))
	if rerr != nil || int64(len(data)) > copyLimit {
		return errors.New("loose object read exceeded size bound")
	}
	if err := os.WriteFile(filepath.Join(dstHex, rest), data, 0o600); err != nil {
		return err
	}
	c.totalBytes += int64(len(data))
	return nil
}

func (c *looseObjectCopier) exposeBlobIfLoose(oid string) error {
	return c.exposeIfLoose(oid, true)
}

// populateReachableLooseObjects exposes ONLY the verified loose objects actually
// referenced by the snapshotted index and HEAD commit/tree closure strictly via
// O_NOFOLLOW|O_NONBLOCK so Git never opens any live objects/<xx> directory.
func populateReachableLooseObjects(ctx context.Context, objFD *os.File, objReal string, snap *localGitSnapshot) error {
	copier := newLooseObjectCopier(objFD, objReal, snap)
	defer copier.close()

	// Phase A: Stream copied index once to collect gitlinks AND expose any loose index blobs.
	if snap.indexFile != "" {
		links, hasAny, hasConflict, parsed := runRestrictedLocalGitLsGitlinksSnapshot(ctx, wsGitLocalTimeout, snap, copier.exposeBlobIfLoose)
		if !parsed {
			return errors.New("failed to stream snapshot index entries")
		}
		snap.gitlinks = links
		snap.hasAnyIndexEntry = hasAny
		snap.hasGitlinkConflict = hasConflict
	}

	// Phase B: Resolve HEAD from copied refs/reftable and walk its commit -> trees
	// via one cat-file --batch process against the snapshot (which already has
	// FD-pinned pack files), copying each loose commit/tree BEFORE querying it
	// and copying/FD-pinning referenced loose blobs.
	headOut, _, headCode, headErr := runRestrictedLocalGitSnapshot(ctx, wsGitLocalTimeout, snap, false, "rev-parse", "--verify", "HEAD")
	if headErr != nil || headCode != 0 {
		if headCode == 128 {
			snap.hasHead = false
			snap.headOID = ""
			return nil
		}
		return errors.New("failed to resolve HEAD from snapshot")
	}
	headOID := strings.TrimSpace(string(headOut))
	if !isValidHexOID(headOID) {
		return errors.New("invalid HEAD oid")
	}
	snap.hasHead = true
	snap.headOID = headOID
	if err := copier.exposeIfLoose(headOID, false); err != nil {
		return err
	}

	rctx, cancel := context.WithTimeout(ctx, wsGitLocalTimeout)
	defer cancel()
	fullArgs := make([]string, 0, len(wsGitPinnedFlags)+9)
	fullArgs = append(fullArgs, wsGitPinnedFlags...)
	fullArgs = append(fullArgs,
		"-c", "core.deltaBaseCacheLimit=4m",
		"-c", "core.packedGitWindowSize=1m",
		"-c", "core.packedGitLimit=8m",
		"--git-dir="+snap.gitDir, "cat-file", "--batch")
	cmd := exec.CommandContext(rctx, "git", fullArgs...)
	cmd.Dir = string(os.PathSeparator)
	cmd.Env = withEnvOverride(buildSnapshotGitEnv(snap), "GIT_ALLOC_LIMIT", "16m")
	cmd.ExtraFiles = snap.extraFiles
	stderr := &wsGitBoundedBuf{limit: wsGitMaxErrBytes}
	cmd.Stderr = stderr
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	br := bufio.NewReaderSize(stdoutPipe, 64<<10)

	readBatchObject := func(oid string, maxSize int64) (string, []byte, error) {
		if _, werr := io.WriteString(stdinPipe, oid+"\n"); werr != nil {
			return "", nil, werr
		}
		hdr, rerr := br.ReadString('\n')
		if rerr != nil {
			return "", nil, rerr
		}
		fields := strings.Fields(strings.TrimSpace(hdr))
		if len(fields) != 3 || fields[1] == "missing" {
			return "", nil, errors.New("object missing in snapshot")
		}
		sz, perr := strconv.ParseInt(fields[2], 10, 64)
		if perr != nil || sz < 0 || sz > maxSize {
			return "", nil, errors.New("object size out of bounds")
		}
		body := make([]byte, sz)
		if _, rerr := io.ReadFull(br, body); rerr != nil {
			return "", nil, rerr
		}
		nl, rerr := br.ReadByte()
		if rerr != nil || nl != '\n' {
			return "", nil, errors.New("malformed cat-file batch framing")
		}
		return fields[1], body, nil
	}

	cleanupBatch := func() {
		_ = stdinPipe.Close()
		cancel()
		_ = cmd.Wait()
	}

	objType, commitBody, err := readBatchObject(headOID, 1<<20)
	if err != nil || objType != "commit" {
		cleanupBatch()
		return errors.New("HEAD is not a readable commit")
	}
	var rootTreeOID string
	for _, line := range strings.Split(string(commitBody), "\n") {
		if line == "" {
			break
		}
		if strings.HasPrefix(line, "tree ") {
			rootTreeOID = strings.TrimSpace(strings.TrimPrefix(line, "tree "))
			break
		}
	}
	if !isValidHexOID(rootTreeOID) {
		cleanupBatch()
		return errors.New("commit missing valid tree oid")
	}

	hashLen := len(headOID) / 2
	const maxTrees = 16384
	queue := []string{rootTreeOID}
	seenTrees := map[string]bool{rootTreeOID: true}
	for len(queue) > 0 {
		treeOID := queue[0]
		queue = queue[1:]
		if err := copier.exposeIfLoose(treeOID, false); err != nil {
			cleanupBatch()
			return err
		}
		tType, treeBody, terr := readBatchObject(treeOID, 16<<20)
		if terr != nil || tType != "tree" {
			cleanupBatch()
			return errors.New("unreadable tree object")
		}
		pos := 0
		for pos < len(treeBody) {
			sp := bytes.IndexByte(treeBody[pos:], ' ')
			if sp <= 0 {
				cleanupBatch()
				return errors.New("malformed tree mode")
			}
			mode := string(treeBody[pos : pos+sp])
			pos += sp + 1
			nul := bytes.IndexByte(treeBody[pos:], 0)
			if nul <= 0 || pos+nul+1+hashLen > len(treeBody) {
				cleanupBatch()
				return errors.New("malformed tree entry")
			}
			pos += nul + 1
			childOID := hex.EncodeToString(treeBody[pos : pos+hashLen])
			pos += hashLen
			if mode == "40000" {
				if !seenTrees[childOID] {
					if len(seenTrees) >= maxTrees {
						cleanupBatch()
						return errors.New("tree walk limit exceeded")
					}
					seenTrees[childOID] = true
					queue = append(queue, childOID)
				}
			} else if mode != "160000" {
				if err := copier.exposeBlobIfLoose(childOID); err != nil {
					cleanupBatch()
					return err
				}
			}
		}
	}
	_ = stdinPipe.Close()
	if err := cmd.Wait(); err != nil {
		return err
	}
	return nil
}

// createLocalGitSnapshot builds a private 0700 temporary git-dir/common-dir
// containing immutable snapshots of config, optional config.worktree (for both
// primary and linked worktrees), HEAD, packed-refs, shallow, info/*, index,
// and (when split-index is active) ONLY the single referenced sharedindex.<hex>,
// all read directly from pinned FDs via openat(O_NOFOLLOW|O_NONBLOCK).
// Objects are exposed via a private 0700 objects/ directory with an EMPTY info/
// directory (disabling alternates completely even against mid-probe races),
// a private 0700 objects/pack/ directory pinning every pack file individually on
// its own O_NOFOLLOW|O_NONBLOCK FD (zero bytes copied), and private copied
// reachable loose objects (zero live objects/<xx> or objects/pack dir symlinks).
// Ref data is copied by verified backend: files backend copies ONLY the HEAD
// symref chain; reftable backend validates tables.list single-component names
// and copies ONLY those verified table files.
func createLocalGitSnapshot(
	ctx context.Context,
	topFile, gitDirFile, commonDirFile *os.File,
	linked bool,
	disc wsGitDiscoveryResult,
) (*localGitSnapshot, error) {
	const (
		maxConfigBytes     = 1 << 20  // 1 MiB
		maxHeadBytes       = 8 << 10  // 8 KiB
		maxPackedRefsBytes = 16 << 20 // 16 MiB
		maxIndexBytes      = 64 << 20 // 64 MiB
	)
	cfgData, cfgExists, err := readRegularFileAt(commonDirFile, "config", maxConfigBytes)
	if err != nil || !cfgExists {
		return nil, errors.New("cannot snapshot repo config")
	}
	headData, err := readGitHeadAt(gitDirFile, maxHeadBytes)
	if err != nil {
		return nil, errors.New("cannot snapshot HEAD")
	}
	// Worktree-specific config can exist on BOTH primary and linked worktrees
	// whenever extensions.worktreeConfig=true is enabled.
	wtCfgData, wtCfgExists, err := readRegularFileAt(gitDirFile, "config.worktree", maxConfigBytes)
	if err != nil {
		return nil, errors.New("cannot snapshot config.worktree")
	}

	rootDir, err := os.MkdirTemp("", "herdrem-wsg-*")
	if err != nil {
		return nil, err
	}
	snap := &localGitSnapshot{
		rootDir:    rootDir,
		extraFiles: []*os.File{topFile, gitDirFile, commonDirFile},
		pinnedChecks: []pinnedFDCheck{
			{file: topFile, expectedReal: disc.topReal, isDir: true},
			{file: gitDirFile, expectedReal: disc.gitDirReal, isDir: true},
			{file: commonDirFile, expectedReal: disc.commonDirReal, isDir: true},
		},
	}
	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			snap.cleanup()
		}
	}()
	if err := os.Chmod(rootDir, 0o700); err != nil {
		return nil, err
	}

	commonDir := filepath.Join(rootDir, "common")
	if err := os.Mkdir(commonDir, 0o700); err != nil {
		return nil, err
	}
	commonCfg := filepath.Join(commonDir, "config")
	if err := os.WriteFile(commonCfg, cfgData, 0o600); err != nil {
		return nil, err
	}
	snap.commonDir = commonDir
	snap.configFiles = append(snap.configFiles, commonCfg)

	// Open objects dir solely to verify absence of alternates, individually pin
	// every regular file inside objects/pack on its own O_NOFOLLOW|O_NONBLOCK FD,
	// and copy ONLY reachable loose objects; close objFD and packFD so child git
	// never receives any live object directory FD.
	objFD, objExists, err := openDirAtNoBlock(commonDirFile, "objects")
	if err != nil || !objExists {
		return nil, errors.New("cannot pin objects dir")
	}
	defer objFD.Close()
	objReal := filepath.Join(disc.commonDirReal, "objects")
	if !verifyOpenDirFD(objFD, objReal) || hasAlternatesInObjectsFD(objFD) {
		return nil, errors.New("unauthorized objects dir or alternates present")
	}
	snapObjectsDir := filepath.Join(commonDir, "objects")
	if err := os.Mkdir(snapObjectsDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(filepath.Join(snapObjectsDir, "info"), 0o700); err != nil {
		return nil, err
	}
	packFD, packExists, err := openDirAtNoBlock(objFD, "pack")
	if err != nil {
		return nil, err
	}
	if packExists {
		defer packFD.Close()
		packReal := filepath.Join(objReal, "pack")
		if !verifyOpenDirFD(packFD, packReal) {
			return nil, errors.New("pinned objects/pack path mismatch")
		}
		snapPackDir := filepath.Join(snapObjectsDir, "pack")
		if err := os.Mkdir(snapPackDir, 0o700); err != nil {
			return nil, err
		}
		packFiles, perr := openPackFilesAt(packFD, packReal, 128)
		if perr != nil {
			return nil, perr
		}
		for i, pf := range packFiles {
			link := snap.addPinnedFD(pf.file, pf.real, false)
			if err := os.Symlink(link, filepath.Join(snapPackDir, pf.name)); err != nil {
				for j := i + 1; j < len(packFiles); j++ {
					_ = packFiles[j].file.Close()
				}
				return nil, err
			}
		}
	}
	snap.objectDir = snapObjectsDir

	// Determine ref backend authoritatively from snapshotted common/config
	// (never touching live refs/ or reftable/ symlinks):
	// - files backend: copy ONLY the verified HEAD symref chain;
	// - reftable backend: validate tables.list single-component names and copy
	//   ONLY those verified regular table files (reftable HEAD uses a stub
	//   ref: refs/heads/.invalid resolved via the copied tables).
	refStorage, err := detectSnapshotRefStorage(ctx, commonCfg)
	if err != nil {
		return nil, err
	}

	// Copy bounded metadata files from commonDir directly via O_NOFOLLOW|O_NONBLOCK.
	if prData, prExists, perr := readRegularFileAt(commonDirFile, "packed-refs", maxPackedRefsBytes); perr != nil {
		return nil, perr
	} else if prExists {
		if err := os.WriteFile(filepath.Join(commonDir, "packed-refs"), prData, 0o600); err != nil {
			return nil, err
		}
	}
	if shData, shExists, serr := readRegularFileAt(commonDirFile, "shallow", maxConfigBytes); serr != nil {
		return nil, serr
	} else if shExists {
		if err := os.WriteFile(filepath.Join(commonDir, "shallow"), shData, 0o600); err != nil {
			return nil, err
		}
	}
	if err := copyInfoFilesFromDirFD(commonDirFile, commonDir, maxConfigBytes); err != nil {
		return nil, err
	}

	if !linked {
		snap.gitDir = commonDir
		if err := os.WriteFile(filepath.Join(commonDir, "HEAD"), headData, 0o600); err != nil {
			return nil, err
		}
		if wtCfgExists {
			wtCfg := filepath.Join(commonDir, "config.worktree")
			if err := os.WriteFile(wtCfg, wtCfgData, 0o600); err != nil {
				return nil, err
			}
			snap.configFiles = append(snap.configFiles, wtCfg)
		}
	} else {
		gdDir := filepath.Join(rootDir, "gd")
		if err := os.Mkdir(gdDir, 0o700); err != nil {
			return nil, err
		}
		snap.gitDir = gdDir
		if err := os.WriteFile(filepath.Join(gdDir, "commondir"), []byte("../common\n"), 0o600); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(gdDir, "HEAD"), headData, 0o600); err != nil {
			return nil, err
		}
		if wtCfgExists {
			wtCfg := filepath.Join(gdDir, "config.worktree")
			if err := os.WriteFile(wtCfg, wtCfgData, 0o600); err != nil {
				return nil, err
			}
			snap.configFiles = append(snap.configFiles, wtCfg)
		}
		if shData, shExists, serr := readRegularFileAt(gitDirFile, "shallow", maxConfigBytes); serr != nil {
			return nil, serr
		} else if shExists {
			if err := os.WriteFile(filepath.Join(gdDir, "shallow"), shData, 0o600); err != nil {
				return nil, err
			}
		}
		if err := copyInfoFilesFromDirFD(gitDirFile, gdDir, maxConfigBytes); err != nil {
			return nil, err
		}
	}
	if refStorage == "reftable" {
		if err := os.Mkdir(filepath.Join(commonDir, "refs"), 0o700); err != nil {
			return nil, err
		}
		if err := copyReftableFilesFromDirFD(commonDirFile, commonDir, 256, 32<<20); err != nil {
			return nil, err
		}
		if linked {
			if err := copyReftableFilesFromDirFD(gitDirFile, snap.gitDir, 256, 32<<20); err != nil {
				return nil, err
			}
		}
	} else {
		if err := copyHeadRefChainFromFDs(gitDirFile, commonDirFile, linked, snap.gitDir, snap.commonDir, headData); err != nil {
			return nil, err
		}
	}

	// Copy index into the private snapshot via O_NOFOLLOW|O_NONBLOCK so git
	// status never touches or mutates the live index or sharedindex mtimes.
	// If split-index is active, copy ONLY the single referenced sharedindex.<hex>.
	idxData, idxExists, err := readRegularFileAt(gitDirFile, "index", maxIndexBytes)
	if err != nil {
		return nil, err
	}
	if idxExists {
		snapIdx := filepath.Join(snap.gitDir, "index")
		if err := os.WriteFile(snapIdx, idxData, 0o600); err != nil {
			return nil, err
		}
		snap.indexFile = snapIdx
		if sharedName := detectActiveSharedIndexName(idxData, cfgData); sharedName != "" {
			siData, siExists, siErr := readRegularFileAt(gitDirFile, sharedName, maxIndexBytes)
			if siErr != nil {
				return nil, siErr
			}
			if !siExists && linked {
				siData, siExists, siErr = readRegularFileAt(commonDirFile, sharedName, maxIndexBytes)
				if siErr != nil {
					return nil, siErr
				}
			}
			if !siExists {
				return nil, errors.New("missing referenced split-index base")
			}
			if err := os.WriteFile(filepath.Join(snap.gitDir, sharedName), siData, 0o600); err != nil {
				return nil, err
			}
		}
	}

	// Reject include/includeIf directives and repo-level core.excludesFile /
	// core.attributesFile in BOTH common/config and config.worktree BEFORE
	// running any git subprocess that reads repo config.
	for _, cfgFile := range snap.configFiles {
		if _, _, incCode, incErr := runRestrictedLocalGitConfigFile(
			ctx, wsGitLocalTimeout, cfgFile,
			"--no-includes", "--name-only", "--get-regexp", `^(include|includeif)\.`); incErr == nil || incCode != 1 {
			return nil, errors.New("unsafe include directive in snapshot config")
		}
		if _, _, exCode, exErr := runRestrictedLocalGitConfigFile(
			ctx, wsGitLocalTimeout, cfgFile,
			"--no-includes", "--name-only", "--get-regexp", `^core\.(excludesfile|attributesfile)$`); exErr == nil || exCode != 1 {
			return nil, errors.New("unsafe repo-level excludesFile/attributesFile in snapshot config")
		}
	}

	if err := populateReachableLooseObjects(ctx, objFD, objReal, snap); err != nil {
		return nil, err
	}

	cleanupOnErr = false
	return snap, nil
}

// inspectSnapshotConfigAndFilters verifies that the immutable repo config
// snapshot contains no include/includeIf directives (and, for top-level repos,
// no core.worktree redirection), detects core.bare=true on primary repos, then
// scans that exact immutable snapshot (plus trusted user/system config) for
// filter/diff commands to pin empty on the git status CLI.
func inspectSnapshotConfigAndFilters(
	ctx context.Context,
	snap *localGitSnapshot,
	linked bool,
	isSubmodule bool,
) ([]string, bool, bool) {
	isBare := false
	for _, cfgFile := range snap.configFiles {
		_, _, exitCode, err := runRestrictedLocalGitConfigFile(
			ctx, wsGitLocalTimeout, cfgFile,
			"--no-includes", "--name-only", "--get-regexp", `^(include|includeif)\.`)
		if err == nil || exitCode != 1 {
			return nil, false, false
		}
		_, _, exCode, exErr := runRestrictedLocalGitConfigFile(
			ctx, wsGitLocalTimeout, cfgFile,
			"--no-includes", "--name-only", "--get-regexp", `^core\.(excludesfile|attributesfile)$`)
		if exErr == nil || exCode != 1 {
			return nil, false, false
		}
		if !isSubmodule {
			_, _, wtCode, wtErr := runRestrictedLocalGitConfigFile(
				ctx, wsGitLocalTimeout, cfgFile,
				"--no-includes", "--get-all", "core.worktree")
			if wtErr == nil || wtCode != 1 {
				return nil, false, false
			}
			if !linked {
				bOut, _, bCode, bErr := runRestrictedLocalGitConfigFile(
					ctx, wsGitLocalTimeout, cfgFile,
					"--no-includes", "--bool", "--get", "core.bare")
				if bErr == nil && bCode == 0 {
					if strings.TrimSpace(string(bOut)) == "true" {
						isBare = true
					}
				} else if bCode != 1 {
					return nil, false, false
				}
			}
		}
	}
	if isBare {
		return nil, true, true
	}

	out, _, exitCode, err := runRestrictedLocalGitSnapshot(
		ctx, wsGitLocalTimeout, snap, false,
		"config", "--includes", "--name-only", "--get-regexp",
		`^(filter\..*\.(clean|smudge|process)|diff\..*\.(textconv|command))$`)
	if err != nil {
		if exitCode == 1 {
			return nil, false, true
		}
		return nil, false, false
	}
	seen := make(map[string]bool)
	var extra []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k := strings.TrimSpace(line)
		if k == "" || seen[k] || strings.ContainsAny(k, "=\x00\r\n") {
			continue
		}
		seen[k] = true
		extra = append(extra, "-c", k+"=")
	}
	return extra, false, true
}

func collectLocalFilterOverridesSnapshot(ctx context.Context, snap *localGitSnapshot) ([]string, bool) {
	overrides, isBare, ok := inspectSnapshotConfigAndFilters(ctx, snap, false, false)
	if !ok || isBare {
		return nil, false
	}
	return overrides, true
}

func verifyOpenDirFD(f *os.File, expectedReal string) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil || !fi.IsDir() {
		return false
	}
	fdReal, err := wsFdPath(f)
	if err != nil {
		return false
	}
	return filepath.Clean(fdReal) == filepath.Clean(expectedReal)
}

func verifyOpenRegFD(f *os.File, expectedReal string) bool {
	if f == nil {
		return false
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	fdReal, err := wsFdPath(f)
	if err != nil {
		return false
	}
	return filepath.Clean(fdReal) == filepath.Clean(expectedReal)
}

type wsGitlinkEntry struct {
	oid  string
	path string
}

type wsDevInoKey struct {
	dev uint64
	ino uint64
}

// hasUntrackedWorktreeEntries scans topFile strictly via non-blocking
// O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK directory FDs in Git index byte order,
// streaming `git ls-files -z` in O(1) memory and querying `git check-ignore
// --no-index -z -v -n --stdin` against a PRIVATE 0700 ignore-mirror worktree
// (`snap.rootDir/ignwt`) populated solely from verified O_NOFOLLOW|O_NONBLOCK
// `.gitignore` copies. Thus `git check-ignore` NEVER opens any file in the
// live worktree, `./` prefixing prevents pathspec-magic parsing on `:(...)`
// filenames, non-regular/non-symlink special files (FIFOs, sockets) are
// skipped per Git dir.c, and nested `.git` directories are reported dirty
// without ever opening `.git`.
func hasUntrackedWorktreeEntries(ctx context.Context, topFile *os.File, snap *localGitSnapshot) (bool, error) {
	if !wsProcFDAvailable() || topFile == nil || snap == nil || snap.rootDir == "" {
		return false, errors.New("untracked scan unavailable")
	}
	ignWT := filepath.Join(snap.rootDir, "ignwt")
	if err := os.Mkdir(ignWT, 0o700); err != nil {
		return false, err
	}
	const (
		maxSingleIgnoreBytes = 1 << 20
		maxTotalIgnoreBytes  = 16 << 20
	)
	var totalIgnoreBytes int64
	copyDotGitIgnore := func(dirFD *os.File, relDir string) error {
		rem := maxTotalIgnoreBytes - totalIgnoreBytes
		if rem < 0 {
			rem = 0
		}
		lim := int64(maxSingleIgnoreBytes)
		if rem < lim {
			lim = rem
		}
		data, exists, err := readRegularFileAt(dirFD, ".gitignore", lim)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
		dstDir := ignWT
		if relDir != "" {
			dstDir = filepath.Join(ignWT, filepath.FromSlash(relDir))
		}
		if err := os.WriteFile(filepath.Join(dstDir, ".gitignore"), data, 0o600); err != nil {
			return err
		}
		totalIgnoreBytes += int64(len(data))
		return nil
	}
	if err := copyDotGitIgnore(topFile, ""); err != nil {
		return false, err
	}

	gitlinkSet := make(map[string]bool, len(snap.gitlinks))
	for _, gl := range snap.gitlinks {
		gitlinkSet[gl.path] = true
	}

	rctx, cancel := context.WithTimeout(ctx, wsGitLocalTimeout)
	defer cancel()
	env := buildSnapshotGitEnv(snap)

	// 1. Streaming `git ls-files -z` cursor (O(1) memory, sorted in Git index byte order).
	var lsCmd *exec.Cmd
	var lsReader *bufio.Reader
	curTracked := ""
	hasCur := false
	lsEOF := true
	if snap.indexFile != "" {
		lsArgs := append(append([]string{}, wsGitPinnedFlags...), "--git-dir="+snap.gitDir, "ls-files", "-z")
		lsCmd = exec.CommandContext(rctx, "git", lsArgs...)
		lsCmd.Dir = string(os.PathSeparator)
		lsCmd.Env = env
		lsCmd.ExtraFiles = snap.extraFiles
		lsCmd.Stderr = io.Discard
		lsPipe, err := lsCmd.StdoutPipe()
		if err != nil {
			return false, err
		}
		if err := lsCmd.Start(); err != nil {
			return false, err
		}
		lsReader = bufio.NewReaderSize(lsPipe, 64<<10)
		lsEOF = false
	}
	readNULBounded := func(br *bufio.Reader, limit int) (string, bool, error) {
		var buf []byte
		for {
			b, err := br.ReadByte()
			if err != nil {
				if errors.Is(err, io.EOF) {
					if len(buf) > 0 {
						return "", false, errors.New("unterminated NUL record")
					}
					return "", false, nil
				}
				return "", false, err
			}
			if b == 0 {
				return string(buf), true, nil
			}
			if len(buf) >= limit {
				return "", false, errors.New("NUL record exceeded limit")
			}
			buf = append(buf, b)
		}
	}
	advanceTracked := func() error {
		if lsEOF || lsReader == nil {
			hasCur = false
			curTracked = ""
			return nil
		}
		rec, ok, err := readNULBounded(lsReader, wsGitMaxRecordBytes)
		if err != nil {
			return err
		}
		if !ok {
			lsEOF = true
			hasCur = false
			curTracked = ""
			return nil
		}
		curTracked = rec
		hasCur = true
		return nil
	}
	if !lsEOF {
		if err := advanceTracked(); err != nil {
			cancel()
			_ = lsCmd.Wait()
			return false, err
		}
	}
	isTrackedExact := func(rel string) (bool, error) {
		for hasCur && curTracked < rel {
			if err := advanceTracked(); err != nil {
				return false, err
			}
		}
		if hasCur && curTracked == rel {
			return true, nil
		}
		return false, nil
	}
	skipTrackedUnderDir := func(relDir string) error {
		prefix := relDir + "/"
		for hasCur && (curTracked < prefix || strings.HasPrefix(curTracked, prefix)) {
			if curTracked == relDir || strings.HasPrefix(curTracked, prefix) || curTracked < relDir {
				if err := advanceTracked(); err != nil {
					return err
				}
				continue
			}
			break
		}
		return nil
	}

	// 2. Interactive `git check-ignore --no-index -z -v -n --stdin` running
	// strictly against the private 0700 ignWT copy (never the live worktree!).
	ciArgs := append(append([]string{}, wsGitPinnedFlags...),
		"-c", "core.bare=false",
		"--git-dir="+snap.gitDir,
		"--work-tree="+ignWT,
		"check-ignore", "--no-index", "-z", "-v", "-n", "--stdin")
	ciCmd := exec.CommandContext(rctx, "git", ciArgs...)
	ciCmd.Dir = ignWT
	// Explicitly force GIT_FLUSH=1 on the interactive check-ignore subprocess
	// only, so an inherited GIT_FLUSH=0 cannot buffer request/response lines
	// and stall the probe.
	ciCmd.Env = withEnvOverride(env, "GIT_FLUSH", "1")
	ciCmd.ExtraFiles = snap.extraFiles
	ciCmd.Stderr = io.Discard
	ciIn, err := ciCmd.StdinPipe()
	if err != nil {
		cancel()
		if lsCmd != nil {
			_ = lsCmd.Wait()
		}
		return false, err
	}
	ciOut, err := ciCmd.StdoutPipe()
	if err != nil {
		_ = ciIn.Close()
		cancel()
		if lsCmd != nil {
			_ = lsCmd.Wait()
		}
		return false, err
	}
	if err := ciCmd.Start(); err != nil {
		cancel()
		if lsCmd != nil {
			_ = lsCmd.Wait()
		}
		return false, err
	}
	ciReader := bufio.NewReaderSize(ciOut, 16<<10)
	isIgnored := func(rel string) (bool, error) {
		// Prefix with "./" (with cwd=ignWT) so literal root filenames starting
		// with ":" (e.g. ":(glob)foo") are never parsed as pathspec magic.
		if _, werr := io.WriteString(ciIn, "./"+rel+"\x00"); werr != nil {
			return false, werr
		}
		var pattern string
		for i := 0; i < 4; i++ {
			f, ok, rerr := readNULBounded(ciReader, wsGitMaxRecordBytes)
			if rerr != nil || !ok {
				return false, errors.New("malformed check-ignore response")
			}
			if i == 2 {
				pattern = f
			}
		}
		return pattern != "" && !strings.HasPrefix(pattern, "!"), nil
	}

	cleanupProcs := func(earlyDirty bool) error {
		_ = ciIn.Close()
		if earlyDirty {
			cancel()
			_ = ciCmd.Wait()
			if lsCmd != nil {
				_ = lsCmd.Wait()
			}
			return nil
		}
		ciErr := ciCmd.Wait()
		if ciErr != nil {
			var ee *exec.ExitError
			// git check-ignore exits 1 when no queried path was ignored (normal).
			if !errors.As(ciErr, &ee) || ee.ExitCode() != 1 {
				cancel()
				if lsCmd != nil {
					_ = lsCmd.Wait()
				}
				return ciErr
			}
		}
		if lsCmd != nil {
			for !lsEOF {
				if err := advanceTracked(); err != nil {
					cancel()
					_ = lsCmd.Wait()
					return err
				}
			}
			if err := lsCmd.Wait(); err != nil {
				return err
			}
		}
		return nil
	}

	const (
		maxWalkDepth   = 128
		maxWalkEntries = 200000
	)
	totalVisited := 0
	var walk func(dirFD *os.File, relDir string, depth int) (bool, error)
	walk = func(dirFD *os.File, relDir string, depth int) (bool, error) {
		if depth > maxWalkDepth {
			return false, errors.New("worktree depth limit exceeded")
		}
		if relDir != "" {
			if err := copyDotGitIgnore(dirFD, relDir); err != nil {
				return false, err
			}
		}
		entries, derr := readDirEntriesMetaAt(dirFD, 65536)
		if derr != nil {
			return false, derr
		}
		totalVisited += len(entries)
		if totalVisited > maxWalkEntries {
			return false, errors.New("worktree entry limit exceeded")
		}
		type walkItem struct {
			name        string
			rel         string
			key         string
			isDir       bool
			isTrackable bool
		}
		items := make([]walkItem, 0, len(entries))
		for _, ent := range entries {
			if ent.name == ".git" {
				if relDir == "" {
					continue
				}
				// Non-ignored, non-submodule subdirectory containing .git is an
				// untracked nested repository -> dirty without opening .git!
				return true, nil
			}
			rel := ent.name
			if relDir != "" {
				rel = relDir + "/" + ent.name
			}
			key := rel
			if ent.isDir {
				key = rel + "/"
			}
			items = append(items, walkItem{
				name:        ent.name,
				rel:         rel,
				key:         key,
				isDir:       ent.isDir,
				isTrackable: ent.isTrackable,
			})
		}
		sort.Slice(items, func(i, j int) bool { return items[i].key < items[j].key })

		for _, it := range items {
			if !it.isDir {
				if !it.isTrackable {
					// Git dir.c only treats regular files and symlinks as untracked
					// files; ignore untracked FIFOs, Unix sockets, and device nodes.
					continue
				}
				tracked, terr := isTrackedExact(it.rel)
				if terr != nil {
					return false, terr
				}
				if tracked {
					continue
				}
				ignored, ierr := isIgnored(it.rel)
				if ierr != nil {
					return false, ierr
				}
				if !ignored {
					return true, nil
				}
				continue
			}
			if gitlinkSet[it.rel] {
				if err := skipTrackedUnderDir(it.rel); err != nil {
					return false, err
				}
				continue
			}
			// Mirror the directory node in private ignWT so check-ignore knows it is
			// a directory (matching dir/ rules without triggering dir/* on dir itself).
			ignDirPath := filepath.Join(ignWT, filepath.FromSlash(it.rel))
			if err := os.Mkdir(ignDirPath, 0o700); err != nil {
				return false, err
			}
			ignored, ierr := isIgnored(it.rel)
			if ierr != nil {
				return false, ierr
			}
			if ignored {
				_ = os.Remove(ignDirPath)
				if err := skipTrackedUnderDir(it.rel); err != nil {
					return false, err
				}
				continue
			}
			subFD, exists, oerr := openDirAtNoBlock(dirFD, it.name)
			if oerr != nil {
				return false, oerr
			}
			if !exists {
				continue
			}
			dirty, werr := walk(subFD, it.rel, depth+1)
			_ = subFD.Close()
			if werr != nil || dirty {
				return dirty, werr
			}
		}
		return false, nil
	}

	dirty, werr := walk(topFile, "", 0)
	if werr != nil {
		_ = cleanupProcs(true)
		return false, werr
	}
	if dirty {
		_ = cleanupProcs(true)
		return true, nil
	}
	if cerr := cleanupProcs(false); cerr != nil {
		return false, cerr
	}
	return false, nil
}

// buildSnapshotAttrTree collects all `.gitattributes` files from the root and
// every unique ancestor directory of tracked index entries strictly via
// O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK and O_NOFOLLOW|O_NONBLOCK FDs, falling back
// to bounded, digest-verified copies of stage-0 index `.gitattributes` blobs
// when absent in the worktree (matching Git attr.c for e.g. skip-worktree
// `.gitattributes`). Every attribute blob is salted with a per-snapshot random
// comment nonce and written into a COMPLETELY SEPARATE private 0700 object
// store (`snap.rootDir/attrobj`) with zero pinned pack/loose FDs — guaranteeing
// both that `hash-object -w` / `mktree` can never freshen live repo pack mtimes
// AND that `git status` (with `GIT_OBJECT_DIRECTORY=attrobj` and
// `GIT_ALTERNATE_OBJECT_DIRECTORIES=snap.objectDir`) reads every attribute blob
// strictly from the bounded private copy on all Git versions (>= 2.41),
// eliminating post-check in-place mutation races.
func verifyGitBlobOID(data []byte, expectedOID string) bool {
	var h hash.Hash
	switch len(expectedOID) {
	case 40:
		h = sha1.New()
	case 64:
		h = sha256.New()
	default:
		return false
	}
	_, _ = io.WriteString(h, "blob ")
	_, _ = io.WriteString(h, strconv.Itoa(len(data)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil)) == expectedOID
}

func buildSnapshotAttrTree(ctx context.Context, topFile *os.File, snap *localGitSnapshot) (string, error) {
	if !wsProcFDAvailable() || topFile == nil || snap == nil || snap.gitDir == "" || snap.rootDir == "" {
		return "", errors.New("attr tree builder unavailable")
	}
	rctx, cancel := context.WithTimeout(ctx, wsGitLocalTimeout)
	defer cancel()
	env := buildSnapshotGitEnv(snap)

	attrObjDir := filepath.Join(snap.rootDir, "attrobj")
	if err := os.Mkdir(attrObjDir, 0o700); err != nil {
		return "", err
	}
	attrWriteEnv := withEnvOverride(withoutEnvKey(env, "GIT_ALTERNATE_OBJECT_DIRECTORIES"), "GIT_OBJECT_DIRECTORY", attrObjDir)

	var nonceRaw [16]byte
	if _, err := rand.Read(nonceRaw[:]); err != nil {
		return "", err
	}
	attrNonce := []byte("\n# herdrem-attr-snap:" + hex.EncodeToString(nonceRaw[:]) + "\n")

	const (
		maxAttrDepth       = 128
		maxAttrDirs        = 65536
		maxSingleAttrBytes = 1 << 20
		maxTotalAttrBytes  = 16 << 20
	)
	type attrTreeNode struct {
		blobOID  string
		children map[string]*attrTreeNode
	}
	rootNode := &attrTreeNode{}
	insertBlobOID := func(parts []string, oid string) {
		cur := rootNode
		for _, comp := range parts {
			if cur.children == nil {
				cur.children = make(map[string]*attrTreeNode, 2)
			}
			nxt := cur.children[comp]
			if nxt == nil {
				nxt = &attrTreeNode{}
				cur.children[comp] = nxt
			}
			cur = nxt
		}
		cur.blobOID = oid
	}

	writeAttrBlob := func(data []byte) (string, error) {
		salted := make([]byte, len(data)+len(attrNonce))
		copy(salted, data)
		copy(salted[len(data):], attrNonce)
		args := append(append([]string{}, wsGitPinnedFlags...), "--git-dir="+snap.gitDir, "hash-object", "-w", "--no-filters", "--stdin")
		cmd := exec.CommandContext(rctx, "git", args...)
		cmd.Dir = string(os.PathSeparator)
		cmd.Env = attrWriteEnv
		// Intentionally omit snap.extraFiles so hash-object holds zero FDs to live packs/objects.
		cmd.Stdin = bytes.NewReader(salted)
		stdout := &wsGitBoundedBuf{limit: 256, cancel: cancel}
		cmd.Stdout = stdout
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil || stdout.overflow {
			return "", errors.New("hash-object failed for snapshot attr blob")
		}
		oid := strings.TrimSpace(stdout.buf.String())
		if !isValidHexOID(oid) {
			return "", errors.New("invalid snapshot attr blob oid")
		}
		return oid, nil
	}

	readBoundedIndexAttrBlob := func(oid string, expectedSize int64) ([]byte, error) {
		bctx, bcancel := context.WithTimeout(rctx, 2*time.Second)
		defer bcancel()
		// Bound heap allocation, delta-base cache, and pack mmap windows strictly
		// on this fallback cat-file child process so delta-compressed blobs can
		// never force multi-megabyte base-object unpacking in memory.
		args := append(append([]string{}, wsGitPinnedFlags...),
			"-c", "core.bigFileThreshold=1m",
			"-c", "core.deltaBaseCacheLimit=2m",
			"-c", "core.packedGitWindowSize=1m",
			"-c", "core.packedGitLimit=4m",
			"--git-dir="+snap.gitDir, "cat-file", "blob", oid)
		cmd := exec.CommandContext(bctx, "git", args...)
		cmd.Dir = string(os.PathSeparator)
		cmd.Env = withEnvOverride(env, "GIT_ALLOC_LIMIT", "4m")
		cmd.ExtraFiles = snap.extraFiles
		stdout := &wsGitBoundedBuf{limit: int(expectedSize), cancel: bcancel}
		cmd.Stdout = stdout
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil || stdout.overflow {
			return nil, errors.New("bounded cat-file blob failed for index attr fallback")
		}
		data := stdout.buf.Bytes()
		if int64(len(data)) != expectedSize || !verifyGitBlobOID(data, oid) {
			return nil, errors.New("index attr fallback blob size or digest mismatch")
		}
		return data, nil
	}

	wtAttrSeen := make(map[string]bool)
	var totalAttrBytes int64
	readAndRecordAttr := func(dirFD *os.File, dirRel string, parts []string) error {
		rem := maxTotalAttrBytes - totalAttrBytes
		if rem < 0 {
			rem = 0
		}
		lim := int64(maxSingleAttrBytes)
		if rem < lim {
			lim = rem
		}
		data, exists, err := readRegularFileAt(dirFD, ".gitattributes", lim)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
		wtAttrSeen[dirRel] = true
		totalAttrBytes += int64(len(data))
		if len(data) == 0 {
			return nil
		}
		oid, werr := writeAttrBlob(data)
		if werr != nil {
			return werr
		}
		insertBlobOID(parts, oid)
		return nil
	}

	if err := readAndRecordAttr(topFile, "", nil); err != nil {
		return "", err
	}

	indexAttrOID := make(map[string]string)
	if snap.indexFile != "" {
		lsArgs := append(append([]string{}, wsGitPinnedFlags...), "--git-dir="+snap.gitDir, "ls-files", "--stage", "-z")
		lsCmd := exec.CommandContext(rctx, "git", lsArgs...)
		lsCmd.Dir = string(os.PathSeparator)
		lsCmd.Env = env
		lsCmd.ExtraFiles = snap.extraFiles
		lsCmd.Stderr = io.Discard
		lsPipe, err := lsCmd.StdoutPipe()
		if err != nil {
			return "", err
		}
		if err := lsCmd.Start(); err != nil {
			return "", err
		}
		lsBr := bufio.NewReaderSize(lsPipe, 64<<10)

		type dirStackFrame struct {
			name string
			fd   *os.File // nil when this dir or an ancestor is absent/non-dir/symlink
		}
		var stack []dirStackFrame
		closeStackFrom := func(idx int) {
			for i := len(stack) - 1; i >= idx; i-- {
				if stack[i].fd != nil {
					_ = stack[i].fd.Close()
				}
			}
			stack = stack[:idx]
		}
		defer closeStackFrom(0)

		readRec := func() (string, bool, error) {
			var buf []byte
			for {
				b, rerr := lsBr.ReadByte()
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						if len(buf) > 0 {
							return "", false, errors.New("unterminated ls-files record")
						}
						return "", false, nil
					}
					return "", false, rerr
				}
				if b == 0 {
					return string(buf), true, nil
				}
				if len(buf) >= wsGitMaxRecordBytes {
					return "", false, errors.New("ls-files record exceeded limit")
				}
				buf = append(buf, b)
			}
		}

		visitedDirs := 0
		hasLastDir := false
		lastDir := ""
		var scanErr error
		for {
			rec, ok, rerr := readRec()
			if rerr != nil {
				scanErr = rerr
				break
			}
			if !ok {
				break
			}
			tab := strings.IndexByte(rec, '\t')
			if tab <= 0 || tab+1 >= len(rec) {
				scanErr = errors.New("malformed ls-files --stage record")
				break
			}
			meta := strings.Fields(rec[:tab])
			if len(meta) != 3 {
				scanErr = errors.New("malformed ls-files --stage metadata")
				break
			}
			mode, oid, stage := meta[0], meta[1], meta[2]
			path := rec[tab+1:]
			if strings.HasPrefix(path, "/") {
				scanErr = errors.New("unsafe absolute index path")
				break
			}
			slash := strings.LastIndexByte(path, '/')
			dirRel := ""
			base := path
			if slash >= 0 {
				dirRel = path[:slash]
				base = path[slash+1:]
			}
			if base == ".gitattributes" && stage == "0" && (mode == "100644" || mode == "100755") {
				if !isValidHexOID(oid) {
					scanErr = errors.New("invalid index gitattributes oid")
					break
				}
				if len(indexAttrOID) >= maxAttrDirs {
					scanErr = errors.New("index gitattributes count exceeded limit")
					break
				}
				indexAttrOID[dirRel] = oid
			}
			if slash <= 0 {
				continue
			}
			if hasLastDir && dirRel == lastDir {
				continue
			}
			hasLastDir = true
			lastDir = dirRel

			parts := strings.Split(dirRel, "/")
			if len(parts) > maxAttrDepth {
				scanErr = errors.New("tracked dir depth exceeded limit")
				break
			}
			common := 0
			for common < len(stack) && common < len(parts) && stack[common].name == parts[common] {
				common++
			}
			closeStackFrom(common)
			for i := common; i < len(parts); i++ {
				comp := parts[i]
				if comp == "" || comp == "." || comp == ".." {
					scanErr = errors.New("unsafe tracked directory component")
					break
				}
				visitedDirs++
				if visitedDirs > maxAttrDirs {
					scanErr = errors.New("tracked dir count exceeded limit")
					break
				}
				var parentFD *os.File
				if len(stack) == 0 {
					parentFD = topFile
				} else {
					parentFD = stack[len(stack)-1].fd
				}
				if parentFD == nil {
					stack = append(stack, dirStackFrame{name: comp, fd: nil})
					continue
				}
				subFD, exists, oerr := openDirAtNoBlock(parentFD, comp)
				if oerr != nil {
					if isErrNotDirOrSymlink(oerr) {
						stack = append(stack, dirStackFrame{name: comp, fd: nil})
						continue
					}
					scanErr = oerr
					break
				}
				if !exists {
					stack = append(stack, dirStackFrame{name: comp, fd: nil})
					continue
				}
				stack = append(stack, dirStackFrame{name: comp, fd: subFD})
				subRel := strings.Join(parts[:i+1], "/")
				if aerr := readAndRecordAttr(subFD, subRel, parts[:i+1]); aerr != nil {
					scanErr = aerr
					break
				}
			}
			if scanErr != nil {
				break
			}
		}
		if scanErr != nil {
			cancel()
			_ = lsCmd.Wait()
			return "", scanErr
		}
		if err := lsCmd.Wait(); err != nil {
			return "", err
		}
	}

	// Index fallback (matching Git attr.c:796-818): when a directory has no
	// worktree `.gitattributes` (e.g. marked skip-worktree), verify each
	// fallback blob's type and uncompressed size via read-only `cat-file
	// --batch-check` and enforce the exact same 1 MiB single / 16 MiB shared
	// total budget before adding it to the attribute tree.
	type indexAttrFallback struct {
		dirRel string
		oid    string
		parts  []string
	}
	var fallbacks []indexAttrFallback
	if len(indexAttrOID) > 0 {
		dirRels := make([]string, 0, len(indexAttrOID))
		for dirRel := range indexAttrOID {
			if !wtAttrSeen[dirRel] {
				dirRels = append(dirRels, dirRel)
			}
		}
		sort.Strings(dirRels)
		for _, dirRel := range dirRels {
			var parts []string
			if dirRel != "" {
				parts = strings.Split(dirRel, "/")
				if len(parts) > maxAttrDepth {
					return "", errors.New("index attr depth exceeded limit")
				}
				for _, comp := range parts {
					if comp == "" || comp == "." || comp == ".." {
						return "", errors.New("unsafe index attr component")
					}
				}
			}
			fallbacks = append(fallbacks, indexAttrFallback{
				dirRel: dirRel,
				oid:    indexAttrOID[dirRel],
				parts:  parts,
			})
		}
	}
	const attrBatchChunk = 256
	for start := 0; start < len(fallbacks); start += attrBatchChunk {
		end := start + attrBatchChunk
		if end > len(fallbacks) {
			end = len(fallbacks)
		}
		chunk := fallbacks[start:end]
		var inBuf bytes.Buffer
		for _, fb := range chunk {
			inBuf.WriteString(fb.oid)
			inBuf.WriteByte('\n')
		}
		qctx, qcancel := context.WithTimeout(rctx, 2*time.Second)
		// Query ONLY %(objecttype) %(objectsize) (omitting both disk-size and
		// deltabase queries) so Git NEVER builds an in-memory reverse index on
		// large .rev-less packs when inspecting OFS_DELTA blobs; runtime delta
		// base memory is enforced directly by GIT_ALLOC_LIMIT=4m + pack/delta
		// caps on both this batch-check and cat-file blob.
		args := append(append([]string{}, wsGitPinnedFlags...),
			"-c", "core.bigFileThreshold=1m",
			"-c", "core.deltaBaseCacheLimit=2m",
			"-c", "core.packedGitWindowSize=1m",
			"-c", "core.packedGitLimit=4m",
			"--git-dir="+snap.gitDir, "cat-file", "--batch-check=%(objecttype) %(objectsize)")
		cmd := exec.CommandContext(qctx, "git", args...)
		cmd.Dir = string(os.PathSeparator)
		cmd.Env = withEnvOverride(env, "GIT_ALLOC_LIMIT", "4m")
		cmd.ExtraFiles = snap.extraFiles
		cmd.Stdin = &inBuf
		stdout := &wsGitBoundedBuf{limit: 64 << 10, cancel: qcancel}
		cmd.Stdout = stdout
		cmd.Stderr = io.Discard
		err := cmd.Run()
		qcancel()
		if err != nil || stdout.overflow {
			return "", errors.New("cat-file --batch-check failed for index attr fallback")
		}
		rawLines := strings.TrimSuffix(stdout.buf.String(), "\n")
		lines := strings.Split(rawLines, "\n")
		if rawLines == "" || len(lines) != len(chunk) {
			return "", errors.New("unexpected cat-file --batch-check output count")
		}
		for i, line := range lines {
			fields := strings.Fields(line)
			if len(fields) != 2 || fields[0] != "blob" {
				return "", errors.New("index attr fallback object is not a valid blob")
			}
			sz, perr := strconv.ParseInt(fields[1], 10, 64)
			if perr != nil || sz < 0 || sz > maxSingleAttrBytes {
				return "", errors.New("index attr fallback blob exceeded single-file budget")
			}
			if totalAttrBytes+sz > maxTotalAttrBytes {
				return "", errors.New("index attr fallback blob exceeded total attr budget")
			}
			totalAttrBytes += sz
			if sz > 0 {
				blobData, berr := readBoundedIndexAttrBlob(chunk[i].oid, sz)
				if berr != nil {
					return "", berr
				}
				privateOID, werr := writeAttrBlob(blobData)
				if werr != nil {
					return "", werr
				}
				insertBlobOID(chunk[i].parts, privateOID)
			}
		}
	}

	var writeTree func(node *attrTreeNode) (string, error)
	writeTree = func(node *attrTreeNode) (string, error) {
		var buf bytes.Buffer
		if node.blobOID != "" {
			buf.WriteString("100644 blob ")
			buf.WriteString(node.blobOID)
			buf.WriteString("\t.gitattributes\x00")
		}
		if len(node.children) > 0 {
			names := make([]string, 0, len(node.children))
			for nm := range node.children {
				names = append(names, nm)
			}
			sort.Strings(names)
			for _, nm := range names {
				childOID, cerr := writeTree(node.children[nm])
				if cerr != nil {
					return "", cerr
				}
				buf.WriteString("040000 tree ")
				buf.WriteString(childOID)
				buf.WriteByte('\t')
				buf.WriteString(nm)
				buf.WriteByte(0)
			}
		}
		// Every attribute blob (worktree and index-fallback alike) has been
		// copied with a private nonce into attrObjDir, so mktree without
		// --missing structurally verifies zero external blob references.
		args := append(append([]string{}, wsGitPinnedFlags...), "--git-dir="+snap.gitDir, "mktree", "-z")
		cmd := exec.CommandContext(rctx, "git", args...)
		cmd.Dir = string(os.PathSeparator)
		cmd.Env = attrWriteEnv
		cmd.Stdin = &buf
		stdout := &wsGitBoundedBuf{limit: 256, cancel: cancel}
		cmd.Stdout = stdout
		cmd.Stderr = io.Discard
		if err := cmd.Run(); err != nil || stdout.overflow {
			return "", errors.New("mktree failed for snapshot attr tree")
		}
		oid := strings.TrimSpace(stdout.buf.String())
		if !isValidHexOID(oid) {
			return "", errors.New("invalid snapshot attr tree oid")
		}
		return oid, nil
	}
	treeOID, err := writeTree(rootNode)
	if err != nil {
		return "", err
	}
	snap.attrObjectDir = attrObjDir
	return treeOID, nil
}

func probeLocalRepoSnapshot(
	ctx context.Context,
	topFile, gitDirFile, commonDirFile *os.File,
	disc wsGitDiscoveryResult,
	resolvedRoots []string,
	depth int,
	visited map[wsDevInoKey]bool,
	submoduleOfCommonDir string,
) (string, string) {
	if dev, ino, ok := fileDevIno(topFile); ok {
		key := wsDevInoKey{dev: dev, ino: ino}
		if visited[key] {
			return wsGitStateUnknown, ""
		}
		visited[key] = true
		defer delete(visited, key)
	}

	if !verifyOpenDirFD(topFile, disc.topReal) ||
		!verifyOpenDirFD(gitDirFile, disc.gitDirReal) ||
		!verifyOpenDirFD(commonDirFile, disc.commonDirReal) ||
		!verifyRepoOwnershipFD(topFile, gitDirFile, disc, submoduleOfCommonDir) {
		return wsGitStateUnknown, ""
	}

	linked := disc.gitDirReal != disc.commonDirReal
	snap, err := createLocalGitSnapshot(ctx, topFile, gitDirFile, commonDirFile, linked, disc)
	if err != nil {
		return wsGitStateUnknown, ""
	}
	defer snap.cleanup()
	if !snap.verifyPinnedFDs() {
		return wsGitStateUnknown, ""
	}

	filterOverrides, isBare, ok := inspectSnapshotConfigAndFilters(ctx, snap, linked, depth > 0)
	if !ok {
		return wsGitStateUnknown, ""
	}
	if isBare {
		return wsGitStateNonGit, ""
	}

	// Build a controlled private attribute tree from O_NOFOLLOW|O_NONBLOCK
	// `.gitattributes` copies inside snap.objectDir so `git status` NEVER opens
	// live worktree `.gitattributes` files during tracked content re-hashing.
	attrTreeOID, aerr := buildSnapshotAttrTree(ctx, topFile, snap)
	if aerr != nil {
		return wsGitStateUnknown, ""
	}

	// Run git status with --attr-source=<attrTreeOID> --untracked-files=no
	// --ignore-submodules=all so git NEVER opens live .gitattributes files,
	// NEVER spawns un-isolated submodule processes, AND NEVER calls
	// resolve_gitfile() or reads HEAD inside untracked nested repositories;
	// untracked entries and submodules are checked explicitly below via
	// non-blocking O_NOFOLLOW|O_NONBLOCK FDs.
	statusArgs := make([]string, 0, len(filterOverrides)+7)
	statusArgs = append(statusArgs, "--attr-source="+attrTreeOID)
	statusArgs = append(statusArgs, filterOverrides...)
	statusArgs = append(statusArgs, "status", "--porcelain=v1", "-z", "--untracked-files=no", "--ignore-submodules=all")

	hasOutput, exitCode, err := runRestrictedLocalGitStatusSnapshot(ctx, wsGitLocalTimeout, snap, statusArgs...)
	if err != nil || exitCode != 0 {
		return wsGitStateUnknown, ""
	}
	if !snap.verifyPinnedFDs() {
		return wsGitStateUnknown, ""
	}
	if afterReal, err := filepath.EvalSymlinks(disc.topReal); err != nil || filepath.Clean(afterReal) != disc.topReal {
		return wsGitStateUnknown, ""
	}
	if hasOutput {
		return wsGitStateDirty, ""
	}

	hasUntracked, uerr := hasUntrackedWorktreeEntries(ctx, topFile, snap)
	if uerr != nil {
		return wsGitStateUnknown, ""
	}
	if hasUntracked {
		return wsGitStateDirty, ""
	}

	hasHead := snap.hasHead
	headOID := snap.headOID

	// Check cached index vs HEAD (catches staged gitlink changes suppressed by
	// --ignore-submodules=all) and recursively probe initialized submodules
	// with the exact same FD-pinned, non-blocking snapshot isolation.
	if snap.indexFile != "" {
		if hasHead {
			_, _, diCode, _ := runRestrictedLocalGitSnapshot(
				ctx, wsGitLocalTimeout, snap, false,
				"diff-index", "--cached", "--quiet", "--ignore-submodules=none", "HEAD")
			if diCode == 1 {
				return wsGitStateDirty, headOID
			}
			if diCode != 0 {
				return wsGitStateUnknown, ""
			}
		}
		if !hasHead && snap.hasAnyIndexEntry {
			return wsGitStateDirty, ""
		}
		if snap.hasGitlinkConflict {
			return wsGitStateDirty, headOID
		}
		for _, gl := range snap.gitlinks {
			if depth >= wsGitMaxSubmoduleDepth {
				return wsGitStateUnknown, ""
			}
			subTopFile, exists, oerr := openSubpathDirAtNoBlock(topFile, gl.path)
			if oerr != nil {
				return wsGitStateUnknown, ""
			}
			if !exists {
				// Tracked submodule checkout directory deleted from worktree.
				return wsGitStateDirty, headOID
			}
			subTopReal := filepath.Join(disc.topReal, filepath.FromSlash(gl.path))
			if !verifyOpenDirFD(subTopFile, subTopReal) ||
				!wsPathInResolvedRoots(subTopReal, resolvedRoots) ||
				!isOwnedByCurrentUserFD(subTopFile) {
				_ = subTopFile.Close()
				return wsGitStateUnknown, ""
			}
			subKind, subGDReal, subCDReal, subGDFile, subCDFile := probeDotGitAtFD(subTopFile, subTopReal, resolvedRoots)
			switch subKind {
			case wsGitDiscNonGit:
				// Uninitialized submodule directory (no .git yet) -> clean.
				_ = subTopFile.Close()
				continue
			case wsGitDiscUnknown:
				_ = subTopFile.Close()
				return wsGitStateUnknown, ""
			}
			if !wsPathInResolvedRoots(subGDReal, resolvedRoots) ||
				!wsPathInResolvedRoots(subCDReal, resolvedRoots) ||
				!wsPathContained(subGDReal, subCDReal) ||
				!isOwnedByCurrentUserFD(subGDFile) ||
				!isOwnedByCurrentUserFD(subCDFile) {
				_ = subCDFile.Close()
				_ = subGDFile.Close()
				_ = subTopFile.Close()
				return wsGitStateUnknown, ""
			}
			subDisc := wsGitDiscoveryResult{
				kind:          wsGitDiscRepo,
				topReal:       subTopReal,
				gitDirReal:    subGDReal,
				commonDirReal: subCDReal,
			}
			subState, subHeadOID := probeLocalRepoSnapshot(
				ctx, subTopFile, subGDFile, subCDFile, subDisc, resolvedRoots, depth+1, visited, disc.commonDirReal)
			_ = subCDFile.Close()
			_ = subGDFile.Close()
			_ = subTopFile.Close()
			if subState == wsGitStateUnknown {
				return wsGitStateUnknown, ""
			}
			if subState == wsGitStateDirty || subHeadOID == "" || subHeadOID != gl.oid {
				return wsGitStateDirty, headOID
			}
		}
	}

	if !snap.verifyPinnedFDs() {
		return wsGitStateUnknown, ""
	}
	return wsGitStateClean, headOID
}

func probeLocalWorkspaceGit(ctx context.Context, startPath string, bound bool, freshRoots []string) wsGitProbeOutcome {
	startPath = strings.TrimSpace(startPath)
	if startPath == "" || !filepath.IsAbs(startPath) || strings.ContainsAny(startPath, "\x00\r\n") {
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}
	if !wsProcFDAvailable() {
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}
	resolvedRoots := resolveLocalRoots(freshRoots)
	if len(resolvedRoots) == 0 {
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}
	realStart, err := filepath.EvalSymlinks(filepath.Clean(startPath))
	if err != nil {
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}
	realStart = filepath.Clean(realStart)
	if !wsPathInResolvedRoots(realStart, resolvedRoots) {
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}

	// Step 1: Pure FD-based non-blocking discovery (zero live-repo git calls).
	disc, topFile, gitDirFile, commonDirFile := discoverLocalGitRepoFD(realStart, bound, resolvedRoots)
	switch disc.kind {
	case wsGitDiscNonGit:
		return wsGitProbeOutcome{state: wsGitStateNonGit}
	case wsGitDiscRepo:
		defer commonDirFile.Close()
		defer gitDirFile.Close()
		defer topFile.Close()
	default:
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}

	visited := make(map[wsDevInoKey]bool, 4)
	state, _ := probeLocalRepoSnapshot(ctx, topFile, gitDirFile, commonDirFile, disc, resolvedRoots, 0, visited, "")
	if state == wsGitStateClean || state == wsGitStateDirty {
		return wsGitProbeOutcome{state: state, topReal: disc.topReal}
	}
	return wsGitProbeOutcome{state: state}
}

func wsShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// buildRemoteWorkspaceGitScript generates a single self-contained remote probe
// script (requiring Linux /proc/$$/fd and python3 on the remote host; degrades
// fail-closed to UNKNOWN when unavailable). Both Step 1 discovery and Step 2
// snapshot/status execution run strictly via non-blocking O_NOFOLLOW|O_NONBLOCK
// FDs with individually pinned loose-object subdirs, isolated empty objects/info,
// O(1)-memory status streaming, and recursive isolated submodule probing.
// Output is strictly one marker line (NON_GIT | CLEAN <top> | DIRTY <top> | UNKNOWN).
func buildRemoteWorkspaceGitScript(startPath string, bound bool, freshRoots []string) string {
	var b strings.Builder
	b.WriteString("set -u\n")
	// Scrub git redirect/config/exec environment variables.
	b.WriteString("unset")
	for k := range wsGitScrubbedEnv {
		b.WriteString(" ")
		b.WriteString(k)
	}
	b.WriteString("\n")
	b.WriteString("_keys=$(env | sed -n 's/^\\(GIT_CONFIG_KEY_[^=]*\\)=.*/\\1/p; s/^\\(GIT_CONFIG_VALUE_[^=]*\\)=.*/\\1/p')\n")
	b.WriteString("if [ -n \"$_keys\" ]; then unset $_keys; fi\n")
	b.WriteString("export GIT_TERMINAL_PROMPT=0 GIT_NO_LAZY_FETCH=1\n")
	b.WriteString(`[ -d "/proc/$$/fd" ] && command -v python3 >/dev/null 2>&1 || { echo UNKNOWN; exit 0; }` + "\n")
	b.WriteString("exec python3 - ")
	b.WriteString(wsShellQuote(startPath))
	if bound {
		b.WriteString(" 1")
	} else {
		b.WriteString(" 0")
	}
	for _, r := range freshRoots {
		r = strings.TrimSpace(r)
		if r == "" || !strings.HasPrefix(r, "/") || strings.ContainsAny(r, "\x00\r\n") {
			continue
		}
		b.WriteString(" ")
		b.WriteString(wsShellQuote(r))
	}
	b.WriteString(` <<'HERDREM_WSGIT_PY'
import ctypes, errno, hashlib, os, re, select, shutil, signal, stat, struct, subprocess, sys, tempfile, time

# Enforce a hard wall-clock budget (7.0s work + <=0.4s bounded reap, strictly
# under the caller's 8s SSH timeout) from an independent parent supervisor
# process via PR_SET_CHILD_SUBREAPER + os.fork() + process-group SIGKILL
# (os.killpg) + bounded non-blocking waitpid(-1, WNOHANG) so even a worker
# blocked in chdir/exec or uninterruptible I/O cannot hang UNKNOWN output or
# orphan Git descendants.
SCRIPT_START = time.monotonic()
SCRIPT_DEADLINE = SCRIPT_START + 7.0
SUPERVISOR_HARD_DEADLINE = SCRIPT_START + 7.5
class ProbeTimeout(Exception):
    pass

ACTIVE_PROCS = set()

def rem_timeout(cap=None):
    rem = SCRIPT_DEADLINE - time.monotonic()
    if rem <= 0:
        raise ProbeTimeout("remote probe deadline exceeded")
    return min(rem, cap) if cap is not None else rem

def spawn_proc(cmd, **kwargs):
    rem_timeout()
    proc = subprocess.Popen(cmd, **kwargs)
    ACTIVE_PROCS.add(proc)
    return proc

def reap_proc(proc, kill=False):
    if proc is None:
        return -1
    for stream in (getattr(proc, "stdin", None), getattr(proc, "stdout", None), getattr(proc, "stderr", None)):
        if stream is not None:
            try:
                stream.close()
            except Exception:
                pass
    if kill:
        try:
            proc.kill()
        except Exception:
            pass
    try:
        rc = proc.wait(timeout=1.0)
    except Exception:
        try:
            proc.kill()
        except Exception:
            pass
        try:
            rc = proc.wait(timeout=1.0)
        except Exception:
            rc = -1
    ACTIVE_PROCS.discard(proc)
    return rc

def reap_all_procs():
    for proc in list(ACTIVE_PROCS):
        reap_proc(proc, kill=True)

def run_proc(cmd, input_data=None, capture_stdout=False, timeout_cap=2.0, **kwargs):
    proc = spawn_proc(
        cmd,
        stdin=(subprocess.PIPE if input_data is not None else subprocess.DEVNULL),
        stdout=(subprocess.PIPE if capture_stdout else subprocess.DEVNULL),
        stderr=subprocess.DEVNULL,
        **kwargs
    )
    try:
        out, _ = proc.communicate(input=input_data, timeout=rem_timeout(timeout_cap))
        rc = proc.returncode
        ACTIVE_PROCS.discard(proc)
        return (out if capture_stdout else b""), rc
    except BaseException:
        reap_proc(proc, kill=True)
        raise

class TimedPipeReader:
    def __init__(self, stream, deadline):
        self.stream = stream
        self.fd = stream.fileno()
        self.deadline = deadline
        self.buf = bytearray()
        self.eof = False

    def _fill(self):
        rem = self.deadline - time.monotonic()
        if rem <= 0:
            raise ProbeTimeout("pipe read timed out")
        rlist, _, _ = select.select([self.fd], [], [], rem)
        if not rlist:
            raise ProbeTimeout("pipe read timed out")
        chunk = os.read(self.fd, 65536)
        if not chunk:
            self.eof = True
            return False
        self.buf.extend(chunk)
        return True

    def read_chunk(self):
        if self.buf:
            out = bytes(self.buf)
            self.buf.clear()
            return out
        if self.eof or not self._fill():
            return b""
        out = bytes(self.buf)
        self.buf.clear()
        return out

    def read_line(self, limit=4096):
        while True:
            nl = self.buf.find(b"\n")
            if nl >= 0:
                if nl + 1 > limit:
                    raise OSError(errno.EFBIG, "line exceeded limit")
                out = bytes(self.buf[:nl + 1])
                del self.buf[:nl + 1]
                return out
            if len(self.buf) >= limit:
                raise OSError(errno.EFBIG, "line exceeded limit")
            if self.eof or not self._fill():
                if self.buf:
                    out = bytes(self.buf)
                    self.buf.clear()
                    return out
                return b""

    def read_exact(self, n):
        while len(self.buf) < n:
            if self.eof or not self._fill():
                raise OSError(errno.EIO, "unexpected EOF")
        out = bytes(self.buf[:n])
        del self.buf[:n]
        return out

    def read_nul(self, limit):
        while True:
            nul = self.buf.find(b"\x00")
            if nul >= 0:
                if nul > limit:
                    raise OSError(errno.EFBIG, "NUL record exceeded limit")
                out = bytes(self.buf[:nul])
                del self.buf[:nul + 1]
                return out
            if len(self.buf) >= limit:
                raise OSError(errno.EFBIG, "NUL record exceeded limit")
            if self.eof or not self._fill():
                if self.buf:
                    raise OSError(errno.EIO, "unterminated NUL record")
                return None

O_DIR = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_NONBLOCK
O_REG = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
MAX_OUT_BYTES = 1 << 20
MAX_RECORD_BYTES = 64 << 10
MAX_SUBMODULE_DEPTH = 4
SAFE_REFTABLE_RE = re.compile(r"\A[A-Za-z0-9._-]{1,255}\Z")
SAFE_PACK_RE = re.compile(r"\Apack-[0-9a-f]{40}(?:[0-9a-f]{24})?\.(?:pack|idx|rev)\Z")
PINNED_FLAGS = [
    "--no-optional-locks",
    "-c", "core.fsmonitor=false",
    "-c", "core.untrackedCache=false",
    "-c", "core.multiPackIndex=false",
    "-c", "core.commitGraph=false",
    "-c", "core.hooksPath=/dev/null",
    "-c", "core.sshCommand=/bin/false",
    "-c", "credential.helper=",
    "-c", "diff.external=",
    "-c", "core.pager=cat",
    "-c", "gc.auto=0",
    "-c", "maintenance.auto=false",
    "-c", "status.submoduleSummary=false",
]
HEXCHARS = set("0123456789abcdef")
EUID = os.geteuid()

def path_contained(target, root):
    target = os.path.normpath(target)
    root = os.path.normpath(root)
    if target == root:
        return True
    if root == "/":
        return target.startswith("/")
    return target.startswith(root + "/")

def in_roots(target, roots):
    return any(path_contained(target, r) for r in roots)

def fd_real(fd):
    return os.path.normpath(os.readlink(f"/proc/self/fd/{fd}"))

def open_dir_verified(path, dir_fd=None, expected=None):
    fd = os.open(path, O_DIR, dir_fd=dir_fd)
    try:
        st = os.fstat(fd)
        if not stat.S_ISDIR(st.st_mode):
            raise OSError(errno.ENOTDIR, "not dir")
        real = fd_real(fd)
        if expected is not None and real != os.path.normpath(expected):
            raise OSError(errno.EPERM, "path mismatch")
        return fd, st, real
    except Exception:
        os.close(fd)
        raise

def open_subpath_dir_at(root_fd, rel_path):
    if not rel_path or rel_path.startswith("/") or any(c in rel_path for c in "\x00\r\n"):
        raise OSError(errno.EINVAL, "invalid subpath")
    parts = rel_path.split("/")
    cur = root_fd
    owned = False
    try:
        for part in parts:
            if not part or part in (".", ".."):
                raise OSError(errno.EINVAL, "unsafe segment")
            try:
                nxt = os.open(part, O_DIR, dir_fd=cur)
            except FileNotFoundError:
                if owned:
                    os.close(cur)
                return -1
            if owned:
                os.close(cur)
            cur = nxt
            owned = True
        return cur
    except Exception:
        if owned:
            os.close(cur)
        raise

def read_reg_at(parent_fd, name, max_bytes):
    try:
        fd = os.open(name, O_REG, dir_fd=parent_fd)
    except FileNotFoundError:
        return None
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_size > max_bytes:
            raise OSError(errno.EINVAL, "not bounded reg")
        chunks = []
        total = 0
        while True:
            b = os.read(fd, 65536)
            if not b:
                break
            total += len(b)
            if total > max_bytes:
                raise OSError(errno.EFBIG, "too big")
            chunks.append(b)
        return b"".join(chunks)
    finally:
        os.close(fd)

def read_file_at_rel_path(root_fd, rel_path, max_bytes):
    if not rel_path or rel_path.startswith("/") or any(c in rel_path for c in "\x00\r\n"):
        raise OSError(errno.EINVAL, "invalid rel path")
    parts = rel_path.split("/")
    cur = root_fd
    owned = False
    try:
        for part in parts[:-1]:
            if not part or part in (".", ".."):
                raise OSError(errno.EINVAL, "unsafe rel segment")
            try:
                nxt = os.open(part, O_DIR, dir_fd=cur)
            except FileNotFoundError:
                return None
            if owned:
                os.close(cur)
            cur = nxt
            owned = True
        leaf = parts[-1]
        if not leaf or leaf in (".", ".."):
            raise OSError(errno.EINVAL, "unsafe rel leaf")
        return read_reg_at(cur, leaf, max_bytes)
    finally:
        if owned:
            os.close(cur)

def copy_reftable_files(src_fd, dst_base, max_files=256, max_total=32 << 20):
    rt_fd = os.open("reftable", O_DIR, dir_fd=src_fd)
    try:
        raw_list = read_reg_at(rt_fd, "tables.list", 64 << 10)
        if raw_list is None:
            raise OSError(errno.ENOENT, "missing tables.list")
        text = raw_list.decode("utf-8", "strict")
        if text.endswith("\n"):
            text = text[:-1]
        entries = []
        if text:
            lines = text.split("\n")
            if len(lines) > max_files:
                raise OSError(errno.EFBIG, "too many reftable entries")
            for ln in lines:
                if ln in (".", "..") or not SAFE_REFTABLE_RE.fullmatch(ln):
                    raise OSError(errno.EPERM, "unsafe reftable tables.list entry")
                entries.append(ln)
        dst_dir = os.path.join(dst_base, "reftable")
        os.mkdir(dst_dir, 0o700)
        seen = set()
        total = 0
        for nm in entries:
            if nm in seen:
                continue
            seen.add(nm)
            rem = max_total - total
            if rem <= 0:
                raise OSError(errno.EFBIG, "reftable size exceeded")
            d = read_reg_at(rt_fd, nm, rem)
            if d is None:
                raise OSError(errno.ENOENT, "missing reftable file")
            total += len(d)
            with open(os.path.join(dst_dir, nm), "wb") as wf:
                wf.write(d)
        out_list = ("\n".join(entries) + "\n").encode("utf-8") if entries else b""
        with open(os.path.join(dst_dir, "tables.list"), "wb") as wf:
            wf.write(out_list)
    finally:
        os.close(rt_fd)

def detect_snapshot_refstorage(common_cfg):
    _, inc_rc = run_proc(
        ["git"] + PINNED_FLAGS + ["config", "--file", common_cfg, "--no-includes", "--name-only", "--get-regexp", r"^(include|includeif)\."],
        cwd="/", timeout_cap=2.0
    )
    if inc_rc != 1:
        raise OSError(errno.EPERM, "unsafe include in config")
    res_out, res_rc = run_proc(
        ["git"] + PINNED_FLAGS + ["config", "--file", common_cfg, "--no-includes", "--get", "extensions.refstorage"],
        cwd="/", capture_stdout=True, timeout_cap=2.0
    )
    if res_rc == 1:
        return "files"
    if res_rc != 0:
        raise OSError(errno.EINVAL, "cannot inspect refstorage")
    val = res_out.decode("utf-8", "replace").strip().lower()
    if val in ("", "files"):
        return "files"
    if val == "reftable":
        return "reftable"
    raise OSError(errno.EINVAL, "unsupported refstorage")

def copy_head_ref_chain(gd_fd, cd_fd, linked, snap_gd, snap_cd, head_data):
    os.mkdir(os.path.join(snap_cd, "refs"), 0o700)
    seen = set()
    cur = head_data
    for _ in range(8):
        line = cur.decode("utf-8", "surrogateescape").strip()
        if not line.startswith("ref:"):
            return
        ref_name = line[len("ref:"):].strip()
        if not ref_name.startswith("refs/") or len(ref_name) > 512 or any(c in ref_name for c in "\x00\r\n"):
            raise OSError(errno.EPERM, "unsafe symref target")
        if ref_name in seen:
            raise OSError(errno.ELOOP, "symref cycle")
        seen.add(ref_name)
        data = None
        dst_base = snap_cd
        if linked:
            data = read_file_at_rel_path(gd_fd, ref_name, 1024)
            if data is not None:
                dst_base = snap_gd
        if data is None:
            data = read_file_at_rel_path(cd_fd, ref_name, 1024)
            if data is None:
                return
            dst_base = snap_cd
        dst_path = os.path.join(dst_base, ref_name)
        os.makedirs(os.path.dirname(dst_path), mode=0o700, exist_ok=True)
        with open(dst_path, "wb") as wf:
            wf.write(data)
        cur = data
    raise OSError(errno.ELOOP, "symref depth exceeded")

def is_valid_hex_oid(oid):
    return len(oid) in (40, 64) and all(c in HEXCHARS for c in oid)

def pin_pack_files(obj_fd, obj_real, snap_obj, owned_fds, pinned_checks, max_files=128):
    try:
        pack_real = os.path.join(obj_real, "pack")
        pack_fd, _, _ = open_dir_verified("pack", dir_fd=obj_fd, expected=pack_real)
    except FileNotFoundError:
        return
    try:
        names = sorted(os.listdir(f"/proc/self/fd/{pack_fd}"))
        if len(names) > max_files:
            raise OSError(errno.EFBIG, "too many pack files")
        snap_pack = os.path.join(snap_obj, "pack")
        os.mkdir(snap_pack, 0o700)
        for nm in names:
            if not SAFE_PACK_RE.fullmatch(nm):
                continue
            pfd = os.open(nm, O_REG, dir_fd=pack_fd)
            try:
                pst = os.fstat(pfd)
                f_real = os.path.join(pack_real, nm)
                if not stat.S_ISREG(pst.st_mode) or fd_real(pfd) != f_real:
                    raise OSError(errno.EPERM, "invalid pack file")
            except Exception:
                os.close(pfd)
                raise
            owned_fds.append(pfd)
            pinned_checks.append((pfd, f_real, False))
            os.symlink(f"/proc/self/fd/{pfd}", os.path.join(snap_pack, nm))
    finally:
        os.close(pack_fd)

def populate_reachable_loose_objects(obj_fd, obj_real, snap_gd, snap_obj, base_env, pass_fds, has_idx, owned_fds, pinned_checks):
    hex_fds = {}
    made_hex = set()
    copied = set()
    total_bytes = 0
    pinned_loose = 0
    max_copy_blob = 1 << 20
    max_copy_meta = 16 << 20
    prefer_pin_after = 32 << 20
    max_total_copy = 64 << 20
    max_pinned_loose = 64

    def expose_if_loose(oid, allow_fd_pin):
        nonlocal total_bytes, pinned_loose
        if oid in copied:
            return
        if not is_valid_hex_oid(oid):
            raise OSError(errno.EINVAL, "invalid oid")
        prefix, rest = oid[:2], oid[2:]
        if prefix not in hex_fds:
            try:
                sub_real = os.path.join(obj_real, prefix)
                sfd, _, _ = open_dir_verified(prefix, dir_fd=obj_fd, expected=sub_real)
                hex_fds[prefix] = sfd
            except FileNotFoundError:
                hex_fds[prefix] = None
        sfd = hex_fds[prefix]
        if sfd is None:
            copied.add(oid)
            return
        try:
            lfd = os.open(rest, O_REG, dir_fd=sfd)
        except FileNotFoundError:
            copied.add(oid)
            return
        copied.add(oid)
        try:
            st = os.fstat(lfd)
            if not stat.S_ISREG(st.st_mode):
                raise OSError(errno.EINVAL, "loose object not regular")
            dst_hex = os.path.join(snap_obj, prefix)
            if prefix not in made_hex:
                os.mkdir(dst_hex, 0o700)
                made_hex.add(prefix)
            want_pin = allow_fd_pin and (st.st_size > max_copy_blob or total_bytes + st.st_size > prefer_pin_after)
            if want_pin and pinned_loose < max_pinned_loose:
                f_real = os.path.join(obj_real, prefix, rest)
                if fd_real(lfd) != f_real:
                    raise OSError(errno.EPERM, "loose blob fd-pin path mismatch")
                owned_fds.append(lfd)
                pinned_checks.append((lfd, f_real, False))
                pinned_loose += 1
                os.symlink(f"/proc/self/fd/{lfd}", os.path.join(dst_hex, rest))
                lfd = -1
                return
            rem = max_total_copy - total_bytes
            if rem <= 0:
                raise OSError(errno.EFBIG, "loose object budget exceeded")
            lim = min(max_copy_meta, rem)
            if st.st_size > lim:
                raise OSError(errno.EFBIG, "loose object exceeded copy bound")
            chunks = []
            read_total = 0
            while True:
                b = os.read(lfd, 65536)
                if not b:
                    break
                read_total += len(b)
                if read_total > lim:
                    raise OSError(errno.EFBIG, "loose object read exceeded bound")
                chunks.append(b)
            with open(os.path.join(dst_hex, rest), "wb") as wf:
                wf.write(b"".join(chunks))
            total_bytes += read_total
        finally:
            if lfd >= 0:
                os.close(lfd)

    def expose_blob(oid):
        expose_if_loose(oid, True)

    try:
        links = []
        has_any = False
        has_conflict = False
        if has_idx:
            links, has_any, has_conflict, parsed = run_streaming_git_gitlinks(
                ["--git-dir=" + snap_gd, "ls-files", "--stage", "-z"],
                base_env, pass_fds, on_entry_oid=expose_blob
            )
            if not parsed:
                raise OSError(errno.EINVAL, "failed streaming index")

        hout, hrc = run_bounded_git(["--git-dir=" + snap_gd, "rev-parse", "--verify", "HEAD"], base_env, pass_fds)
        if hout is None or hrc not in (0, 128):
            raise OSError(errno.EINVAL, "failed resolving HEAD")
        if hrc == 128:
            return False, "", links, has_any, has_conflict
        head_oid = hout.decode("utf-8", "replace").strip()
        if not is_valid_hex_oid(head_oid):
            raise OSError(errno.EINVAL, "invalid HEAD oid")
        expose_if_loose(head_oid, False)

        batch_obj_env = dict(base_env, GIT_ALLOC_LIMIT="16m")
        walk_deadline = min(SCRIPT_DEADLINE, time.monotonic() + 5.0)
        proc = None
        try:
            proc = spawn_proc(
                ["git"] + PINNED_FLAGS + [
                    "-c", "core.deltaBaseCacheLimit=4m",
                    "-c", "core.packedGitWindowSize=1m",
                    "-c", "core.packedGitLimit=8m",
                    "--git-dir=" + snap_gd, "cat-file", "--batch"
                ],
                cwd="/", env=batch_obj_env, pass_fds=tuple(pass_fds),
                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                bufsize=0
            )
            batch_rdr = TimedPipeReader(proc.stdout, walk_deadline)
            def read_batch_obj(oid, max_sz):
                if time.monotonic() >= walk_deadline:
                    raise ProbeTimeout("commit/tree walk timed out")
                proc.stdin.write((oid + "\n").encode("ascii"))
                proc.stdin.flush()
                hdr = batch_rdr.read_line(4096)
                fields = hdr.decode("utf-8", "replace").strip().split()
                if len(fields) != 3 or fields[1] == "missing":
                    raise OSError(errno.ENOENT, "object missing")
                sz = int(fields[2])
                if sz < 0 or sz > max_sz:
                    raise OSError(errno.EFBIG, "object size exceeded")
                body = batch_rdr.read_exact(sz)
                if batch_rdr.read_exact(1) != b"\n":
                    raise OSError(errno.EIO, "malformed batch framing")
                return fields[1], body
            otype, cbody = read_batch_obj(head_oid, 1 << 20)
            if otype != "commit":
                raise OSError(errno.EINVAL, "HEAD not commit")
            root_tree = ""
            for ln in cbody.decode("utf-8", "surrogateescape").split("\n"):
                if not ln:
                    break
                if ln.startswith("tree "):
                    root_tree = ln[5:].strip()
                    break
            if not is_valid_hex_oid(root_tree):
                raise OSError(errno.EINVAL, "commit missing tree")
            hlen = len(head_oid) // 2
            queue = [root_tree]
            seen_trees = {root_tree}
            qi = 0
            while qi < len(queue):
                toid = queue[qi]
                qi += 1
                expose_if_loose(toid, False)
                ttype, tbody = read_batch_obj(toid, 16 << 20)
                if ttype != "tree":
                    raise OSError(errno.EINVAL, "expected tree")
                pos = 0
                tlen = len(tbody)
                while pos < tlen:
                    sp = tbody.find(b" ", pos)
                    if sp <= pos:
                        raise OSError(errno.EINVAL, "bad tree mode")
                    mode = tbody[pos:sp]
                    pos = sp + 1
                    nul = tbody.find(b"\x00", pos)
                    if nul <= pos or nul + 1 + hlen > tlen:
                        raise OSError(errno.EINVAL, "bad tree entry")
                    pos = nul + 1
                    coid = tbody[pos:pos+hlen].hex()
                    pos += hlen
                    if mode == b"40000":
                        if coid not in seen_trees:
                            if len(seen_trees) >= 16384:
                                raise OSError(errno.EFBIG, "tree walk limit")
                            seen_trees.add(coid)
                            queue.append(coid)
                    elif mode != b"160000":
                        expose_blob(coid)
            if reap_proc(proc) != 0:
                raise OSError(errno.EIO, "cat-file failed")
            proc = None
        except BaseException:
            reap_proc(proc, kill=True)
            raise
        return True, head_oid, links, has_any, has_conflict
    finally:
        for fd in hex_fds.values():
            if fd is not None:
                try:
                    os.close(fd)
                except OSError:
                    pass

def run_streaming_git_gitlinks(args, env, pass_fds, on_entry_oid=None):
    proc = spawn_proc(
        ["git"] + PINNED_FLAGS + args,
        cwd="/", env=env, pass_fds=tuple(pass_fds),
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0
    )
    links = []
    retained_bytes = 0
    has_any = False
    has_conflict = False
    pending = bytearray()
    parse_err = False
    def handle_rec(rec):
        nonlocal has_any, has_conflict, retained_bytes
        if not rec:
            return True
        has_any = True
        if not rec.startswith(b"160000 "):
            if on_entry_oid is not None:
                sp1 = rec.find(b" ")
                if sp1 <= 0:
                    return False
                sp2 = rec.find(b" ", sp1 + 1)
                if sp2 <= sp1 + 1:
                    return False
                try:
                    on_entry_oid(rec[sp1+1:sp2].decode("ascii"))
                except Exception:
                    return False
            return True
        tab = rec.find(b"\t")
        if tab <= 0:
            return False
        meta = rec[:tab].decode("utf-8", "surrogateescape").split()
        if len(meta) != 3 or meta[0] != "160000":
            return False
        if meta[2] != "0":
            has_conflict = True
            return True
        oid = meta[1]
        if len(oid) not in (40, 64):
            return False
        p_raw = rec[tab+1:]
        p = p_raw.decode("utf-8", "surrogateescape")
        if not p or p.startswith("/") or any(c in p for c in "\x00\r\n"):
            return False
        retained_bytes += len(oid) + len(p_raw) + 1
        if retained_bytes > MAX_OUT_BYTES:
            return False
        links.append((oid, p))
        return True
    rdr = TimedPipeReader(proc.stdout, SCRIPT_DEADLINE)
    try:
        while True:
            b = rdr.read_chunk()
            if not b:
                break
            if parse_err:
                continue
            start = 0
            while start < len(b):
                nul = b.find(b"\x00", start)
                if nul < 0:
                    if len(pending) + (len(b) - start) > MAX_RECORD_BYTES:
                        parse_err = True
                        proc.kill()
                        break
                    pending.extend(b[start:])
                    break
                if pending:
                    if len(pending) + (nul - start) > MAX_RECORD_BYTES:
                        parse_err = True
                        proc.kill()
                        break
                    pending.extend(b[start:nul])
                    rec = bytes(pending)
                    pending.clear()
                else:
                    if (nul - start) > MAX_RECORD_BYTES:
                        parse_err = True
                        proc.kill()
                        break
                    rec = b[start:nul]
                if not handle_rec(rec):
                    parse_err = True
                    proc.kill()
                    break
                start = nul + 1
    except Exception:
        try:
            proc.stdout.close()
        except Exception:
            pass
        reap_proc(proc, kill=True)
        raise
    else:
        proc.stdout.close()
        rc = reap_proc(proc, kill=parse_err)
    if parse_err or rc != 0 or pending:
        return None, False, False, False
    return links, has_any, has_conflict, True

def read_head_at(gd_fd):
    try:
        data = read_reg_at(gd_fd, "HEAD", 8192)
        if data is None:
            raise FileNotFoundError("HEAD")
        return data
    except OSError as e:
        if e.errno != errno.ELOOP:
            raise
        target = os.readlink("HEAD", dir_fd=gd_fd)
        if not target.startswith("refs/") or ".." in target or any(c in target for c in "\x00\r\n"):
            raise OSError(errno.EPERM, "unsafe HEAD symlink")
        return ("ref: " + target + "\n").encode("utf-8")

def is_valid_gitdir_pair(gd_fd, cd_fd):
    try:
        read_head_at(gd_fd)
        ofd = os.open("objects", O_DIR, dir_fd=cd_fd)
        os.close(ofd)
    except Exception:
        return False
    for nm in ("refs", "reftable"):
        try:
            rfd = os.open(nm, O_DIR, dir_fd=cd_fd)
            os.close(rfd)
            return True
        except FileNotFoundError:
            continue
        except OSError as e:
            if e.errno == errno.ENOTDIR:
                continue
            return False
    return False

def probe_bare_or_gitdir(dir_fd):
    try:
        read_head_at(dir_fd)
    except FileNotFoundError:
        return "NON_GIT"
    except Exception:
        return "UNKNOWN"
    try:
        ofd = os.open("objects", O_DIR, dir_fd=dir_fd)
        os.close(ofd)
    except FileNotFoundError:
        return "NON_GIT"
    except OSError as e:
        return "NON_GIT" if e.errno == errno.ENOTDIR else "UNKNOWN"
    for nm in ("refs", "reftable"):
        try:
            rfd = os.open(nm, O_DIR, dir_fd=dir_fd)
            os.close(rfd)
            return "REPO"
        except FileNotFoundError:
            continue
        except OSError as e:
            if e.errno == errno.ENOTDIR:
                continue
            return "UNKNOWN"
    return "NON_GIT"

def resolve_commondir(gd_fd, gd_real, roots):
    cd_raw = read_reg_at(gd_fd, "commondir", 8192)
    cd_real = gd_real
    if cd_raw is not None:
        rel = cd_raw.decode("utf-8", "surrogateescape").strip()
        if not rel or any(c in rel for c in "\x00\r\n"):
            raise OSError(errno.EINVAL, "invalid commondir")
        if not os.path.isabs(rel):
            rel = os.path.join(gd_real, rel)
        cd_real = os.path.normpath(os.path.realpath(rel))
    if not in_roots(cd_real, roots):
        raise OSError(errno.EPERM, "commondir outside authorized roots")
    cd_fd, cd_st, _ = open_dir_verified(cd_real, expected=cd_real)
    return cd_real, cd_fd, cd_st

def probe_dot_git_at(dir_fd, dir_real, roots):
    try:
        gd_real = os.path.join(dir_real, ".git")
        gd_fd, gd_st, _ = open_dir_verified(".git", dir_fd=dir_fd, expected=gd_real)
        if not in_roots(gd_real, roots):
            os.close(gd_fd)
            return "UNKNOWN", None
        try:
            cd_real, cd_fd, cd_st = resolve_commondir(gd_fd, gd_real, roots)
        except Exception:
            os.close(gd_fd)
            return "UNKNOWN", None
        if not is_valid_gitdir_pair(gd_fd, cd_fd):
            os.close(cd_fd); os.close(gd_fd)
            return "UNKNOWN", None
        return "REPO", (gd_real, cd_real, gd_fd, gd_st, cd_fd, cd_st)
    except FileNotFoundError:
        return "NON_GIT", None
    except OSError as e:
        if e.errno != errno.ENOTDIR:
            return "UNKNOWN", None

    try:
        raw = read_reg_at(dir_fd, ".git", 8192)
    except Exception:
        return "UNKNOWN", None
    if raw is None:
        return "UNKNOWN", None
    line = raw.decode("utf-8", "surrogateescape").rstrip("\r\n")
    if any(c in line for c in "\x00\r\n") or not line.startswith("gitdir:"):
        return "UNKNOWN", None
    target = line[len("gitdir:"):].strip()
    if not target:
        return "UNKNOWN", None
    if not os.path.isabs(target):
        target = os.path.join(dir_real, target)
    try:
        gd_real = os.path.normpath(os.path.realpath(target))
        if not in_roots(gd_real, roots):
            return "UNKNOWN", None
        gd_fd, gd_st, _ = open_dir_verified(gd_real, expected=gd_real)
    except Exception:
        return "UNKNOWN", None
    try:
        cd_real, cd_fd, cd_st = resolve_commondir(gd_fd, gd_real, roots)
    except Exception:
        os.close(gd_fd)
        return "UNKNOWN", None
    if not is_valid_gitdir_pair(gd_fd, cd_fd):
        os.close(cd_fd); os.close(gd_fd)
        return "UNKNOWN", None
    return "REPO", (gd_real, cd_real, gd_fd, gd_st, cd_fd, cd_st)

def discover_repo_fd(real_start, bound, roots):
    cur_dir = os.path.normpath(real_start)
    try:
        cur_fd, start_st, _ = open_dir_verified(cur_dir, expected=cur_dir)
    except Exception:
        return "UNKNOWN", None
    start_dev = start_st.st_dev
    while True:
        cur_st = os.fstat(cur_fd)
        if cur_st.st_dev != start_dev:
            os.close(cur_fd)
            return "NON_GIT", None
        kind, info = probe_dot_git_at(cur_fd, cur_dir, roots)
        if kind == "REPO":
            gd_real, cd_real, gd_fd, gd_st, cd_fd, cd_st = info
            if ((bound and cur_dir != real_start) or
                not in_roots(cur_dir, roots) or
                not in_roots(gd_real, roots) or
                not in_roots(cd_real, roots) or
                not path_contained(gd_real, cd_real) or
                cur_st.st_uid != EUID or gd_st.st_uid != EUID or cd_st.st_uid != EUID):
                os.close(cd_fd); os.close(gd_fd); os.close(cur_fd)
                return "UNKNOWN", None
            return "REPO", (cur_dir, gd_real, cd_real, cur_fd, gd_fd, cd_fd)
        if kind == "UNKNOWN":
            os.close(cur_fd)
            return "UNKNOWN", None
        bare_kind = probe_bare_or_gitdir(cur_fd)
        if bare_kind == "REPO":
            os.close(cur_fd)
            return "NON_GIT", None
        if bare_kind == "UNKNOWN":
            os.close(cur_fd)
            return "UNKNOWN", None
        os.close(cur_fd)
        parent = os.path.dirname(cur_dir)
        if parent == cur_dir:
            return "NON_GIT", None
        cur_dir = parent
        try:
            cur_fd, _, _ = open_dir_verified(cur_dir, expected=cur_dir)
        except Exception:
            return "UNKNOWN", None

def parse_shared_index(data, hlen):
    if len(data) < 12 + hlen or data[:4] != b"DIRC":
        return ""
    ver, count = struct.unpack(">II", data[4:12])
    if ver not in (2, 3, 4):
        return ""
    pos = 12
    fixed = 40 + hlen
    for _ in range(count):
        start = pos
        if pos + fixed + 2 > len(data):
            return ""
        flags = struct.unpack(">H", data[pos+fixed:pos+fixed+2])[0]
        pos += fixed + 2
        if ver >= 3 and (flags & 0x4000):
            if pos + 2 > len(data):
                return ""
            pos += 2
        if ver == 4:
            while pos < len(data) and (data[pos] & 0x80):
                pos += 1
            if pos >= len(data):
                return ""
            pos += 1
        nul = data.find(b"\x00", pos)
        if nul < 0:
            return ""
        pos = nul + 1
        if ver < 4:
            rem = (pos - start) % 8
            if rem:
                pos += 8 - rem
    end = len(data) - hlen
    while pos + 8 <= end:
        sig = data[pos:pos+4]
        elen = struct.unpack(">I", data[pos+4:pos+8])[0]
        pos += 8
        if pos + elen > end:
            break
        if sig == b"link" and elen >= hlen:
            oid = data[pos:pos+hlen]
            return ("sharedindex." + oid.hex()) if any(oid) else ""
        pos += elen
    return ""

def run_bounded_git(args, env, pass_fds):
    proc = spawn_proc(
        ["git"] + PINNED_FLAGS + args,
        cwd="/", env=env, pass_fds=tuple(pass_fds),
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0
    )
    rdr = TimedPipeReader(proc.stdout, SCRIPT_DEADLINE)
    chunks = []
    total = 0
    overflow = False
    try:
        while True:
            b = rdr.read_chunk()
            if not b:
                break
            total += len(b)
            if total > MAX_OUT_BYTES:
                overflow = True
                proc.kill()
                break
            chunks.append(b)
    except BaseException:
        reap_proc(proc, kill=True)
        raise
    else:
        rc = reap_proc(proc, kill=overflow)
    if overflow:
        return None, -1
    return b"".join(chunks), rc

def run_streaming_git_status(args, env, pass_fds):
    proc = spawn_proc(
        ["git"] + PINNED_FLAGS + args,
        cwd="/", env=env, pass_fds=tuple(pass_fds),
        stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0
    )
    rdr = TimedPipeReader(proc.stdout, SCRIPT_DEADLINE)
    has_output = False
    try:
        while True:
            b = rdr.read_chunk()
            if not b:
                break
            has_output = True
    except BaseException:
        reap_proc(proc, kill=True)
        raise
    else:
        rc = reap_proc(proc)
    return has_output, rc

def copy_info(src_fd, dst_base):
    try:
        ifd = os.open("info", O_DIR, dir_fd=src_fd)
    except FileNotFoundError:
        return
    try:
        made = False
        for nm in ("exclude", "attributes", "sparse-checkout"):
            d = read_reg_at(ifd, nm, 1 << 20)
            if d is None:
                continue
            if not made:
                os.mkdir(os.path.join(dst_base, "info"), 0o700)
                made = True
            with open(os.path.join(dst_base, "info", nm), "wb") as wf:
                wf.write(d)
    finally:
        os.close(ifd)

def verify_repo_ownership(top_fd, gd_fd, top_real, gd_real, cd_real, sub_parent_cd):
    if not path_contained(gd_real, cd_real):
        return False
    if gd_real == cd_real:
        if gd_real == os.path.join(top_real, ".git"):
            dg_fd = os.open(".git", O_DIR, dir_fd=top_fd)
            try:
                return os.path.samestat(os.fstat(dg_fd), os.fstat(gd_fd))
            finally:
                os.close(dg_fd)
        if sub_parent_cd and path_contained(gd_real, sub_parent_cd):
            return read_reg_at(top_fd, ".git", 8192) is not None
        return False
    if read_reg_at(top_fd, ".git", 8192) is None:
        return False
    back_raw = read_reg_at(gd_fd, "gitdir", 8192)
    if back_raw is None:
        return False
    back = back_raw.decode("utf-8", "surrogateescape").strip()
    if not back or any(c in back for c in "\x00\r\n"):
        return False
    if not os.path.isabs(back):
        back = os.path.join(gd_real, back)
    back = os.path.normpath(back)
    return os.path.join(os.path.realpath(os.path.dirname(back)), os.path.basename(back)) == os.path.join(top_real, ".git")

def has_untracked_worktree_entries(top_fd, snapdir, snap_gd, base_env, pass_fds, has_idx, gitlinks):
    ignwt = os.path.join(snapdir, "ignwt")
    os.mkdir(ignwt, 0o700)
    total_ign_bytes = 0
    max_total_ign = 16 << 20

    def copy_dot_gitignore(dir_fd, rel_dir_bytes):
        nonlocal total_ign_bytes
        rem = max(0, max_total_ign - total_ign_bytes)
        data = read_reg_at(dir_fd, ".gitignore", min(1 << 20, rem))
        if data is None:
            return
        dst_dir = ignwt if not rel_dir_bytes else os.path.join(ignwt, os.fsdecode(rel_dir_bytes))
        with open(os.path.join(dst_dir, ".gitignore"), "wb") as wf:
            wf.write(data)
        total_ign_bytes += len(data)

    copy_dot_gitignore(top_fd, b"")
    gitlink_set = {p.encode("utf-8", "surrogateescape") for _, p in gitlinks}

    ls_proc = None
    ls_rdr = None
    ci_proc = None
    ci_rdr = None
    ls_eof = True
    cur_tracked = None

    def advance_tracked():
        nonlocal ls_eof, cur_tracked
        if ls_eof or ls_rdr is None:
            cur_tracked = None
            return
        rec = ls_rdr.read_nul(MAX_RECORD_BYTES)
        if rec is None:
            ls_eof = True
            cur_tracked = None
        else:
            cur_tracked = rec

    def is_ignored(rel_bytes):
        # Prefix with b"./" (with cwd=ignwt) so literal filenames starting with
        # ":" (e.g. ":(glob)foo") are never interpreted as pathspec magic.
        ci_proc.stdin.write(b"./" + rel_bytes + b"\x00")
        ci_proc.stdin.flush()
        pattern = b""
        for i in range(4):
            f = ci_rdr.read_nul(MAX_RECORD_BYTES)
            if f is None:
                raise OSError(errno.EIO, "short check-ignore response")
            if i == 2:
                pattern = f
        return bool(pattern) and not pattern.startswith(b"!")

    def is_tracked_exact(rel_bytes):
        while cur_tracked is not None and cur_tracked < rel_bytes:
            advance_tracked()
        return cur_tracked is not None and cur_tracked == rel_bytes

    def skip_tracked_under_dir(rel_bytes):
        prefix = rel_bytes + b"/"
        while cur_tracked is not None and (cur_tracked < prefix or cur_tracked.startswith(prefix)):
            if cur_tracked == rel_bytes or cur_tracked.startswith(prefix) or cur_tracked < rel_bytes:
                advance_tracked()
            else:
                break

    total_visited = 0
    def walk(dir_fd, rel_dir_bytes, depth):
        nonlocal total_visited
        if depth > 128:
            raise OSError(errno.ELOOP, "worktree depth limit")
        if rel_dir_bytes:
            copy_dot_gitignore(dir_fd, rel_dir_bytes)
        names = os.listdir(f"/proc/self/fd/{dir_fd}")
        if len(names) > 65536:
            raise OSError(errno.EFBIG, "dir entries limit")
        total_visited += len(names)
        if total_visited > 200000:
            raise OSError(errno.EFBIG, "worktree entry limit")
        items = []
        for nm in names:
            if nm == ".git":
                if not rel_dir_bytes:
                    continue
                return True
            try:
                st = os.lstat(nm, dir_fd=dir_fd)
            except FileNotFoundError:
                continue
            is_dir = stat.S_ISDIR(st.st_mode)
            is_trackable = stat.S_ISREG(st.st_mode) or stat.S_ISLNK(st.st_mode)
            nm_b = os.fsencode(nm)
            rel_b = (rel_dir_bytes + b"/" + nm_b) if rel_dir_bytes else nm_b
            key = (rel_b + b"/") if is_dir else rel_b
            items.append((key, nm, rel_b, is_dir, is_trackable))
        items.sort(key=lambda t: t[0])
        for _, nm, rel_b, is_dir, is_trackable in items:
            if not is_dir:
                if not is_trackable:
                    continue
                if is_tracked_exact(rel_b):
                    continue
                if not is_ignored(rel_b):
                    return True
                continue
            if rel_b in gitlink_set:
                skip_tracked_under_dir(rel_b)
                continue
            ign_dir_path = os.path.join(ignwt, os.fsdecode(rel_b))
            os.mkdir(ign_dir_path, 0o700)
            if is_ignored(rel_b):
                try:
                    os.rmdir(ign_dir_path)
                except OSError:
                    pass
                skip_tracked_under_dir(rel_b)
                continue
            try:
                sub_fd = os.open(nm, O_DIR, dir_fd=dir_fd)
            except FileNotFoundError:
                continue
            try:
                if walk(sub_fd, rel_b, depth + 1):
                    return True
            finally:
                os.close(sub_fd)
        return False

    try:
        if has_idx:
            ls_proc = spawn_proc(
                ["git"] + PINNED_FLAGS + ["--git-dir=" + snap_gd, "ls-files", "-z"],
                cwd="/", env=base_env, pass_fds=tuple(pass_fds),
                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0
            )
            ls_rdr = TimedPipeReader(ls_proc.stdout, SCRIPT_DEADLINE)
            ls_eof = False

        # Explicitly force GIT_FLUSH=1 on the interactive check-ignore subprocess
        # only, so an inherited GIT_FLUSH=0 cannot stall request/response I/O.
        ci_env = dict(base_env, GIT_FLUSH="1")
        ci_proc = spawn_proc(
            ["git"] + PINNED_FLAGS + [
                "-c", "core.bare=false", "--git-dir=" + snap_gd,
                "--work-tree=" + ignwt,
                "check-ignore", "--no-index", "-z", "-v", "-n", "--stdin"
            ],
            cwd=ignwt, env=ci_env, pass_fds=tuple(pass_fds),
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
            bufsize=0
        )
        ci_rdr = TimedPipeReader(ci_proc.stdout, SCRIPT_DEADLINE)

        if not ls_eof:
            advance_tracked()
        dirty = walk(top_fd, b"", 0)
        if dirty:
            reap_proc(ci_proc, kill=True); ci_proc = None
            reap_proc(ls_proc, kill=True); ls_proc = None
            return True
        crc = reap_proc(ci_proc); ci_proc = None
        if crc not in (0, 1):
            raise OSError(errno.EIO, "check-ignore failed")
        if ls_proc is not None:
            while not ls_eof:
                advance_tracked()
            lrc = reap_proc(ls_proc); ls_proc = None
            if lrc != 0:
                raise OSError(errno.EIO, "ls-files failed")
        return False
    except BaseException:
        reap_proc(ci_proc, kill=True)
        reap_proc(ls_proc, kill=True)
        raise

def git_quote_alt_obj_dir(p):
    if not any(c in p for c in ':"\\'):
        return p
    return '"' + p.replace('\\', '\\\\').replace('"', '\\"') + '"'

def build_snapshot_attr_tree(top_fd, snapdir, snap_gd, base_env, pass_fds, has_idx):
    attr_obj_dir = os.path.join(snapdir, "attrobj")
    os.mkdir(attr_obj_dir, 0o700)
    # Write attr blobs/trees into a completely separate private object store
    # with zero inherited pack/loose FDs so hash-object -w / mktree can never
    # freshen live repo pack mtimes.
    attr_write_env = dict(base_env, GIT_OBJECT_DIRECTORY=attr_obj_dir)
    attr_write_env.pop("GIT_ALTERNATE_OBJECT_DIRECTORIES", None)
    attr_nonce = b"\n# herdrem-attr-snap:" + os.urandom(16).hex().encode("ascii") + b"\n"

    max_attr_depth = 128
    max_attr_dirs = 65536
    max_single_attr = 1 << 20
    max_total_attr = 16 << 20
    total_attr_bytes = 0
    # Node layout: [blob_oid_bytes_or_None, children_dict_bytes_to_node]
    root_node = [None, {}]

    def insert_blob_oid(parts, oid_b):
        cur = root_node
        for comp in parts:
            nxt = cur[1].get(comp)
            if nxt is None:
                nxt = [None, {}]
                cur[1][comp] = nxt
            cur = nxt
        cur[0] = oid_b

    def write_attr_blob(data):
        out, rc = run_proc(
            ["git"] + PINNED_FLAGS + ["--git-dir=" + snap_gd, "hash-object", "-w", "--no-filters", "--stdin"],
            input_data=data + attr_nonce, capture_stdout=True, timeout_cap=2.0,
            cwd="/", env=attr_write_env, pass_fds=()
        )
        if rc != 0:
            raise OSError(errno.EIO, "hash-object failed")
        oid = out.strip().decode("ascii")
        if not is_valid_hex_oid(oid):
            raise OSError(errno.EIO, "invalid attr blob oid")
        return oid.encode("ascii")

    def read_bounded_index_attr_blob(oid_s, expected_size):
        # Bound heap allocation, delta-base cache, and pack mmap windows strictly
        # on this fallback cat-file child process so delta-compressed blobs can
        # never force multi-megabyte base-object unpacking in memory.
        blob_env = dict(base_env, GIT_ALLOC_LIMIT="4m")
        proc = spawn_proc(
            ["git"] + PINNED_FLAGS + [
                "-c", "core.bigFileThreshold=1m",
                "-c", "core.deltaBaseCacheLimit=2m",
                "-c", "core.packedGitWindowSize=1m",
                "-c", "core.packedGitLimit=4m",
                "--git-dir=" + snap_gd, "cat-file", "blob", oid_s
            ],
            cwd="/", env=blob_env, pass_fds=tuple(pass_fds),
            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0
        )
        chunks = []
        total = 0
        overflow = False
        timed_out = False
        deadline = min(SCRIPT_DEADLINE, time.monotonic() + 2.0)
        out_fd = proc.stdout.fileno()
        try:
            while True:
                rem = deadline - time.monotonic()
                if rem <= 0:
                    timed_out = True
                    proc.kill()
                    break
                rlist, _, _ = select.select([out_fd], [], [], rem)
                if not rlist:
                    timed_out = True
                    proc.kill()
                    break
                b = os.read(out_fd, 65536)
                if not b:
                    break
                total += len(b)
                if total > expected_size:
                    overflow = True
                    proc.kill()
                    break
                chunks.append(b)
        except BaseException:
            reap_proc(proc, kill=True)
            raise
        else:
            rc = reap_proc(proc, kill=(timed_out or overflow))
        if timed_out or overflow or rc != 0 or total != expected_size:
            raise OSError(errno.EIO, "bounded cat-file blob failed")
        data = b"".join(chunks)
        h = hashlib.sha1() if len(oid_s) == 40 else hashlib.sha256()
        h.update(f"blob {len(data)}\x00".encode("ascii"))
        h.update(data)
        if h.hexdigest() != oid_s:
            raise OSError(errno.EINVAL, "index attr blob digest mismatch")
        return data

    wt_attr_seen = set()
    def read_and_record_attr(dir_fd, dir_rel_bytes, parts):
        nonlocal total_attr_bytes
        rem = max(0, max_total_attr - total_attr_bytes)
        data = read_reg_at(dir_fd, ".gitattributes", min(max_single_attr, rem))
        if data is None:
            return
        wt_attr_seen.add(dir_rel_bytes)
        total_attr_bytes += len(data)
        if not data:
            return
        oid_b = write_attr_blob(data)
        insert_blob_oid(parts, oid_b)

    read_and_record_attr(top_fd, b"", ())

    index_attr_oid = {}
    if has_idx:
        ls_proc = None
        stack = []  # list of (name_bytes, fd_or_minus_one)
        def close_stack_from(idx):
            while len(stack) > idx:
                _, fd = stack.pop()
                if fd >= 0:
                    try:
                        os.close(fd)
                    except OSError:
                        pass

        visited_dirs = 0
        last_dir = None
        try:
            ls_proc = spawn_proc(
                ["git"] + PINNED_FLAGS + ["--git-dir=" + snap_gd, "ls-files", "--stage", "-z"],
                cwd="/", env=base_env, pass_fds=tuple(pass_fds),
                stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, bufsize=0
            )
            ls_rdr = TimedPipeReader(ls_proc.stdout, SCRIPT_DEADLINE)
            def iter_nul_records():
                while True:
                    rec = ls_rdr.read_nul(MAX_RECORD_BYTES)
                    if rec is None:
                        break
                    yield rec
            for rec in iter_nul_records():
                tab = rec.find(b"\t")
                if tab <= 0 or tab + 1 >= len(rec):
                    raise OSError(errno.EINVAL, "malformed ls-files --stage record")
                meta = rec[:tab].split()
                if len(meta) != 3:
                    raise OSError(errno.EINVAL, "malformed ls-files --stage meta")
                mode_b, oid_b, stage_b = meta
                path_b = rec[tab + 1:]
                if path_b.startswith(b"/"):
                    raise OSError(errno.EINVAL, "unsafe absolute index path")
                slash = path_b.rfind(b"/")
                dir_rel = b"" if slash < 0 else path_b[:slash]
                base_b = path_b if slash < 0 else path_b[slash + 1:]
                if base_b == b".gitattributes" and stage_b == b"0" and mode_b in (b"100644", b"100755"):
                    oid_s = oid_b.decode("ascii")
                    if not is_valid_hex_oid(oid_s):
                        raise OSError(errno.EINVAL, "invalid index attr oid")
                    if len(index_attr_oid) >= max_attr_dirs:
                        raise OSError(errno.EFBIG, "index attr count exceeded")
                    index_attr_oid[dir_rel] = oid_b
                if slash <= 0:
                    continue
                if dir_rel == last_dir:
                    continue
                last_dir = dir_rel
                parts = dir_rel.split(b"/")
                if len(parts) > max_attr_depth:
                    raise OSError(errno.ELOOP, "tracked dir depth exceeded")
                common = 0
                while common < len(stack) and common < len(parts) and stack[common][0] == parts[common]:
                    common += 1
                close_stack_from(common)
                for i in range(common, len(parts)):
                    comp = parts[i]
                    if not comp or comp in (b".", b".."):
                        raise OSError(errno.EINVAL, "unsafe tracked dir component")
                    visited_dirs += 1
                    if visited_dirs > max_attr_dirs:
                        raise OSError(errno.EFBIG, "tracked dir count exceeded")
                    parent_fd = top_fd if not stack else stack[-1][1]
                    if parent_fd < 0:
                        stack.append((comp, -1))
                        continue
                    try:
                        sub_fd = os.open(comp, O_DIR, dir_fd=parent_fd)
                    except OSError as e:
                        if e.errno in (errno.ENOENT, errno.ENOTDIR, errno.ELOOP):
                            stack.append((comp, -1))
                            continue
                        raise
                    stack.append((comp, sub_fd))
                    sub_rel = b"/".join(parts[:i + 1])
                    read_and_record_attr(sub_fd, sub_rel, parts[:i + 1])
            if reap_proc(ls_proc) != 0:
                raise OSError(errno.EIO, "ls-files failed")
            ls_proc = None
        except BaseException:
            reap_proc(ls_proc, kill=True)
            raise
        finally:
            close_stack_from(0)

    # Index fallback (matching Git attr.c:796-818) when worktree .gitattributes is absent.
    # Query ONLY %(objecttype) %(objectsize) (omitting both disk-size and deltabase
    # queries) so Git NEVER builds an in-memory reverse index on large .rev-less packs;
    # runtime delta-base memory is enforced by GIT_ALLOC_LIMIT=4m + pack/delta caps on
    # both this batch-check and cat-file blob.
    fallbacks = []
    for dir_rel_b in sorted(index_attr_oid.keys()):
        if dir_rel_b in wt_attr_seen:
            continue
        if dir_rel_b:
            parts = dir_rel_b.split(b"/")
            if len(parts) > max_attr_depth or any((not c or c in (b".", b"..")) for c in parts):
                raise OSError(errno.EINVAL, "unsafe index attr path")
        else:
            parts = ()
        fallbacks.append((parts, index_attr_oid[dir_rel_b]))

    check_env = dict(base_env, GIT_ALLOC_LIMIT="4m")
    for start in range(0, len(fallbacks), 256):
        chunk = fallbacks[start:start + 256]
        in_data = b"".join(oid_b + b"\n" for _, oid_b in chunk)
        out, rc = run_proc(
            ["git"] + PINNED_FLAGS + [
                "-c", "core.bigFileThreshold=1m",
                "-c", "core.deltaBaseCacheLimit=2m",
                "-c", "core.packedGitWindowSize=1m",
                "-c", "core.packedGitLimit=4m",
                "--git-dir=" + snap_gd, "cat-file", "--batch-check=%(objecttype) %(objectsize)"
            ],
            input_data=in_data, capture_stdout=True, timeout_cap=2.0,
            cwd="/", env=check_env, pass_fds=tuple(pass_fds)
        )
        if rc != 0 or len(out) > (64 << 10):
            raise OSError(errno.EIO, "cat-file --batch-check failed for index attr")
        lines = out.splitlines()
        if len(lines) != len(chunk):
            raise OSError(errno.EIO, "unexpected cat-file --batch-check line count")
        for (parts, idx_oid_b), ln in zip(chunk, lines):
            fields = ln.split()
            if len(fields) != 2 or fields[0] != b"blob":
                raise OSError(errno.EINVAL, "index attr fallback is not a valid blob")
            sz = int(fields[1])
            if sz < 0 or sz > max_single_attr:
                raise OSError(errno.EFBIG, "index attr fallback exceeded single budget")
            if total_attr_bytes + sz > max_total_attr:
                raise OSError(errno.EFBIG, "index attr fallback exceeded total budget")
            total_attr_bytes += sz
            if sz > 0:
                blob_data = read_bounded_index_attr_blob(idx_oid_b.decode("ascii"), sz)
                private_oid_b = write_attr_blob(blob_data)
                insert_blob_oid(parts, private_oid_b)

    def write_tree(node):
        entries = []
        if node[0] is not None:
            entries.append(b"100644 blob " + node[0] + b"\t.gitattributes\x00")
        for nm in sorted(node[1].keys()):
            child_oid_b = write_tree(node[1][nm])
            entries.append(b"040000 tree " + child_oid_b + b"\t" + nm + b"\x00")
        out, rc = run_proc(
            ["git"] + PINNED_FLAGS + ["--git-dir=" + snap_gd, "mktree", "-z"],
            input_data=b"".join(entries), capture_stdout=True, timeout_cap=2.0,
            cwd="/", env=attr_write_env, pass_fds=()
        )
        if rc != 0:
            raise OSError(errno.EIO, "mktree failed")
        oid = out.strip().decode("ascii")
        if not is_valid_hex_oid(oid):
            raise OSError(errno.EIO, "invalid attr tree oid")
        return oid.encode("ascii")

    return write_tree(root_node).decode("ascii"), attr_obj_dir

def probe_repo_snapshot(top_fd, gd_fd, cd_fd, top_real, gd_real, cd_real, roots, depth, visited, sub_parent_cd):
    st_top = os.fstat(top_fd)
    key = (st_top.st_dev, st_top.st_ino)
    if key in visited:
        return "UNKNOWN", ""
    visited.add(key)

    owned_fds = []
    pinned_checks = [(top_fd, top_real, True), (gd_fd, gd_real, True), (cd_fd, cd_real, True)]
    snapdir = ""
    def verify_all():
        for fd, exp, is_dir in pinned_checks:
            st = os.fstat(fd)
            if is_dir and not stat.S_ISDIR(st.st_mode):
                return False
            if not is_dir and not stat.S_ISREG(st.st_mode):
                return False
            if fd_real(fd) != exp:
                return False
        return True

    obj_fd = -1
    try:
        if not verify_all() or not verify_repo_ownership(top_fd, gd_fd, top_real, gd_real, cd_real, sub_parent_cd):
            return "UNKNOWN", ""

        linked = (gd_real != cd_real)
        cfg_data = read_reg_at(cd_fd, "config", 1 << 20)
        if cfg_data is None:
            return "UNKNOWN", ""
        head_data = read_head_at(gd_fd)
        wt_cfg_data = read_reg_at(gd_fd, "config.worktree", 1 << 20)

        snapdir = tempfile.mkdtemp(prefix="herdrem-wsg-")
        os.chmod(snapdir, 0o700)
        snap_cd = os.path.join(snapdir, "common")
        os.mkdir(snap_cd, 0o700)
        with open(os.path.join(snap_cd, "config"), "wb") as wf:
            wf.write(cfg_data)
        cfg_files = [os.path.join(snap_cd, "config")]

        # Open objects dir solely to reject alternates, individually pin every
        # regular file inside objects/pack on its own O_NOFOLLOW|O_NONBLOCK FD,
        # and copy ONLY reachable loose objects; close obj_fd before git status.
        obj_real = os.path.join(cd_real, "objects")
        obj_fd, _, _ = open_dir_verified("objects", dir_fd=cd_fd, expected=obj_real)
        try:
            oinfo_fd = os.open("info", O_DIR, dir_fd=obj_fd)
        except FileNotFoundError:
            oinfo_fd = -1
        if oinfo_fd >= 0:
            try:
                for alt_name in ("alternates", "http-alternates"):
                    try:
                        afd = os.open(alt_name, O_REG, dir_fd=oinfo_fd)
                        os.close(afd)
                        return "UNKNOWN", ""
                    except FileNotFoundError:
                        pass
                    except OSError:
                        return "UNKNOWN", ""
            finally:
                os.close(oinfo_fd)

        snap_obj = os.path.join(snap_cd, "objects")
        os.mkdir(snap_obj, 0o700)
        os.mkdir(os.path.join(snap_obj, "info"), 0o700)
        pin_pack_files(obj_fd, obj_real, snap_obj, owned_fds, pinned_checks)

        ref_storage = detect_snapshot_refstorage(os.path.join(snap_cd, "config"))

        for nm, lim in (("packed-refs", 16 << 20), ("shallow", 1 << 20)):
            d = read_reg_at(cd_fd, nm, lim)
            if d is not None:
                with open(os.path.join(snap_cd, nm), "wb") as wf:
                    wf.write(d)
        copy_info(cd_fd, snap_cd)

        if not linked:
            snap_gd = snap_cd
            with open(os.path.join(snap_cd, "HEAD"), "wb") as wf:
                wf.write(head_data)
            if wt_cfg_data is not None:
                wt_p = os.path.join(snap_cd, "config.worktree")
                with open(wt_p, "wb") as wf:
                    wf.write(wt_cfg_data)
                cfg_files.append(wt_p)
        else:
            snap_gd = os.path.join(snapdir, "gd")
            os.mkdir(snap_gd, 0o700)
            with open(os.path.join(snap_gd, "commondir"), "w") as wf:
                wf.write("../common\n")
            with open(os.path.join(snap_gd, "HEAD"), "wb") as wf:
                wf.write(head_data)
            if wt_cfg_data is not None:
                wt_p = os.path.join(snap_gd, "config.worktree")
                with open(wt_p, "wb") as wf:
                    wf.write(wt_cfg_data)
                cfg_files.append(wt_p)
            sh = read_reg_at(gd_fd, "shallow", 1 << 20)
            if sh is not None:
                with open(os.path.join(snap_gd, "shallow"), "wb") as wf:
                    wf.write(sh)
            copy_info(gd_fd, snap_gd)
        if ref_storage == "reftable":
            os.mkdir(os.path.join(snap_cd, "refs"), 0o700)
            copy_reftable_files(cd_fd, snap_cd)
            if linked:
                copy_reftable_files(gd_fd, snap_gd)
        else:
            copy_head_ref_chain(gd_fd, cd_fd, linked, snap_gd, snap_cd, head_data)

        idx_data = read_reg_at(gd_fd, "index", 64 << 20)
        snap_idx = ""
        if idx_data is not None:
            snap_idx = os.path.join(snap_gd, "index")
            with open(snap_idx, "wb") as wf:
                wf.write(idx_data)
            hl = 32 if (b"objectformat" in cfg_data.lower() and b"sha256" in cfg_data.lower()) else 20
            si_name = parse_shared_index(idx_data, hl) or parse_shared_index(idx_data, 32 if hl == 20 else 20)
            if si_name:
                si_data = read_reg_at(gd_fd, si_name, 64 << 20)
                if si_data is None and linked:
                    si_data = read_reg_at(cd_fd, si_name, 64 << 20)
                if si_data is None:
                    return "UNKNOWN", ""
                with open(os.path.join(snap_gd, si_name), "wb") as wf:
                    wf.write(si_data)

        # Validate ALL snapshot configs (common/config AND config.worktree) for
        # include/includeIf, core.worktree, and core.bare BEFORE launching any
        # repo-config-reading git subprocess (including ls-files/rev-parse/cat-file).
        is_bare = False
        for cf in cfg_files:
            _, inc_rc = run_proc(
                ["git"] + PINNED_FLAGS + ["config", "--file", cf, "--no-includes", "--name-only", "--get-regexp", r"^(include|includeif)\."],
                cwd="/", timeout_cap=2.0
            )
            if inc_rc != 1:
                return "UNKNOWN", ""
            _, exf_rc = run_proc(
                ["git"] + PINNED_FLAGS + ["config", "--file", cf, "--no-includes", "--name-only", "--get-regexp", r"^core\.(excludesfile|attributesfile)$"],
                cwd="/", timeout_cap=2.0
            )
            if exf_rc != 1:
                return "UNKNOWN", ""
            if depth == 0:
                _, wtk_rc = run_proc(
                    ["git"] + PINNED_FLAGS + ["config", "--file", cf, "--no-includes", "--get-all", "core.worktree"],
                    cwd="/", timeout_cap=2.0
                )
                if wtk_rc != 1:
                    return "UNKNOWN", ""
                if not linked:
                    bk_out, bk_rc = run_proc(
                        ["git"] + PINNED_FLAGS + ["config", "--file", cf, "--no-includes", "--bool", "--get", "core.bare"],
                        cwd="/", capture_stdout=True, timeout_cap=2.0
                    )
                    if bk_rc == 0:
                        if bk_out.strip() == b"true":
                            is_bare = True
                    elif bk_rc != 1:
                        return "UNKNOWN", ""
        if is_bare:
            return "NON_GIT", ""

        pass_fds = [top_fd, gd_fd, cd_fd] + owned_fds
        base_env = dict(os.environ, GIT_COMMON_DIR=snap_cd, GIT_OBJECT_DIRECTORY=snap_obj, GIT_NO_LAZY_FETCH="1")
        if snap_idx:
            base_env["GIT_INDEX_FILE"] = snap_idx

        has_head, head_oid, links, has_any, has_conflict = populate_reachable_loose_objects(
            obj_fd, obj_real, snap_gd, snap_obj, base_env, pass_fds, bool(snap_idx), owned_fds, pinned_checks
        )
        os.close(obj_fd)
        obj_fd = -1
        # Rebuild pass_fds so any large loose blobs zero-copy FD-pinned above are passed to git.
        pass_fds = [top_fd, gd_fd, cd_fd] + owned_fds

        if not verify_all():
            return "UNKNOWN", ""

        fout, frc = run_bounded_git(
            ["--git-dir=" + snap_gd, "config", "--includes", "--name-only", "--get-regexp", r"^(filter\..*\.(clean|smudge|process)|diff\..*\.(textconv|command))$"],
            base_env, pass_fds
        )
        if fout is None or frc not in (0, 1):
            return "UNKNOWN", ""
        overrides = []
        seen = set()
        if frc == 0:
            for line in fout.decode("utf-8", "replace").splitlines():
                k = line.strip()
                if k and k not in seen and "=" not in k and "\x00" not in k:
                    seen.add(k)
                    overrides.extend(["-c", k + "="])

        attr_tree_oid, attr_obj_dir = build_snapshot_attr_tree(top_fd, snapdir, snap_gd, base_env, pass_fds, bool(snap_idx))
        status_env = dict(
            base_env,
            GIT_OBJECT_DIRECTORY=attr_obj_dir,
            GIT_ALTERNATE_OBJECT_DIRECTORIES=git_quote_alt_obj_dir(snap_obj),
        )
        has_output, src = run_streaming_git_status(
            ["-c", "core.bare=false", "--attr-source=" + attr_tree_oid] + overrides + [
                "--git-dir=" + snap_gd, f"--work-tree=/proc/self/fd/{top_fd}",
                "status", "--porcelain=v1", "-z", "--untracked-files=no", "--ignore-submodules=all"
            ],
            status_env, pass_fds
        )
        if not verify_all() or os.path.realpath(top_real) != top_real or src != 0:
            return "UNKNOWN", ""
        if has_output:
            return "DIRTY", ""
        if has_untracked_worktree_entries(top_fd, snapdir, snap_gd, base_env, pass_fds, bool(snap_idx), links):
            return "DIRTY", ""

        if snap_idx:
            if has_head:
                _, drc = run_bounded_git(
                    ["--git-dir=" + snap_gd, "diff-index", "--cached", "--quiet", "--ignore-submodules=none", "HEAD"],
                    base_env, pass_fds
                )
                if drc == 1:
                    return "DIRTY", head_oid
                if drc != 0:
                    return "UNKNOWN", ""
            if not has_head and has_any:
                return "DIRTY", ""
            if has_conflict:
                return "DIRTY", head_oid
            for expected_oid, sub_rel in links:
                if depth >= MAX_SUBMODULE_DEPTH:
                    return "UNKNOWN", ""
                sub_top_fd = open_subpath_dir_at(top_fd, sub_rel)
                if sub_top_fd < 0:
                    return "DIRTY", head_oid
                sub_top_real = os.path.normpath(os.path.join(top_real, sub_rel))
                try:
                    sub_st = os.fstat(sub_top_fd)
                    if (fd_real(sub_top_fd) != sub_top_real or
                        not in_roots(sub_top_real, roots) or
                        sub_st.st_uid != EUID):
                        return "UNKNOWN", ""
                    sub_kind, sub_info = probe_dot_git_at(sub_top_fd, sub_top_real, roots)
                    if sub_kind == "NON_GIT":
                        continue
                    if sub_kind != "REPO":
                        return "UNKNOWN", ""
                    sub_gd_real, sub_cd_real, sub_gd_fd, sub_gd_st, sub_cd_fd, sub_cd_st = sub_info
                    try:
                        if (not in_roots(sub_gd_real, roots) or
                            not in_roots(sub_cd_real, roots) or
                            not path_contained(sub_gd_real, sub_cd_real) or
                            sub_gd_st.st_uid != EUID or sub_cd_st.st_uid != EUID):
                            return "UNKNOWN", ""
                        sub_state, sub_head_oid = probe_repo_snapshot(
                            sub_top_fd, sub_gd_fd, sub_cd_fd,
                            sub_top_real, sub_gd_real, sub_cd_real,
                            roots, depth + 1, visited, cd_real
                        )
                    finally:
                        os.close(sub_cd_fd)
                        os.close(sub_gd_fd)
                    if sub_state == "UNKNOWN":
                        return "UNKNOWN", ""
                    if sub_state == "DIRTY" or not sub_head_oid or sub_head_oid != expected_oid:
                        return "DIRTY", head_oid
                finally:
                    os.close(sub_top_fd)

        if not verify_all():
            return "UNKNOWN", ""
        return "CLEAN", head_oid
    except Exception:
        return "UNKNOWN", ""
    finally:
        reap_all_procs()
        visited.discard(key)
        if obj_fd >= 0:
            try:
                os.close(obj_fd)
            except OSError:
                pass
        for fd in owned_fds:
            try:
                os.close(fd)
            except OSError:
                pass
        if snapdir:
            shutil.rmtree(snapdir, ignore_errors=True)

def run_probe_worker():
    try:
        start_arg = sys.argv[1]
        bound_arg = (sys.argv[2] == "1")
        roots = []
        seen_roots = set()
        for r in sys.argv[3:]:
            try:
                rr = os.path.normpath(os.path.realpath(r))
                if os.path.isdir(rr) and rr not in seen_roots:
                    seen_roots.add(rr)
                    roots.append(rr)
            except Exception:
                pass
        if not roots:
            return "UNKNOWN"
        real_start = os.path.normpath(os.path.realpath(start_arg))
        if not os.path.isdir(real_start) or not in_roots(real_start, roots):
            return "UNKNOWN"
        os.chdir("/")
        kind, found = discover_repo_fd(real_start, bound_arg, roots)
        if kind == "NON_GIT":
            return "NON_GIT"
        if kind != "REPO":
            return "UNKNOWN"
        top_real, gd_real, cd_real, top_fd, gd_fd, cd_fd = found
        try:
            state, _ = probe_repo_snapshot(top_fd, gd_fd, cd_fd, top_real, gd_real, cd_real, roots, 0, set(), "")
        finally:
            os.close(cd_fd); os.close(gd_fd); os.close(top_fd)
        if state == "DIRTY":
            return "DIRTY " + top_real
        if state == "CLEAN":
            return "CLEAN " + top_real
        if state == "NON_GIT":
            return "NON_GIT"
        return "UNKNOWN"
    except Exception:
        return "UNKNOWN"
    finally:
        reap_all_procs()

def enable_child_subreaper():
    # PR_SET_CHILD_SUBREAPER (36) ensures orphaned Git descendants of the
    # worker are reparented directly to this supervisor so waitpid(-1, WNOHANG)
    # explicitly reaps both the worker and all Git grandchildren.
    # (Per prctl(2), PR_SET_CHILD_SUBREAPER is not inherited across fork().)
    # Fail closed (return False -> UNKNOWN) if the kernel/sandbox refuses it.
    try:
        libc = ctypes.CDLL(None)
        libc.prctl.argtypes = [ctypes.c_int, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_ulong, ctypes.c_ulong]
        libc.prctl.restype = ctypes.c_int
        return libc.prctl(36, 1, 0, 0, 0) == 0
    except Exception:
        return False

def write_all_fd(fd, payload):
    view = memoryview(payload)
    while view:
        try:
            n = os.write(fd, view)
            if n <= 0:
                break
            view = view[n:]
        except OSError:
            break

def kill_and_reap_worker_pg(worker_pid, reap_deadline):
    try:
        os.killpg(worker_pid, signal.SIGKILL)
    except OSError:
        pass
    try:
        os.kill(worker_pid, signal.SIGKILL)
    except OSError:
        pass
    # Strictly bounded non-blocking reap loop (never unbounded waitpid(..., 0)):
    # reaps both worker_pid and any subreaper-reparented Git descendants without
    # ever blocking past reap_deadline if a child is stuck in uninterruptible I/O.
    while True:
        all_reaped = False
        try:
            while True:
                pid, _ = os.waitpid(-1, os.WNOHANG)
                if pid <= 0:
                    break
        except ChildProcessError:
            all_reaped = True
        if all_reaped:
            try:
                os.killpg(worker_pid, 0)
            except OSError:
                break
        if time.monotonic() >= reap_deadline:
            break
        time.sleep(0.01)

def safe_rmtree_at(base_dir, tmp_name):
    # Identity-verified, symlink-safe removal strictly anchored by dir_fd:
    # opens tmp_name relative to base_dir with O_DIRECTORY|O_NOFOLLOW|O_NONBLOCK,
    # requires EUID ownership and 0700 mode, recursively unlinks/rmdirs contents
    # via dir_fd (never following symlinks), and removes tmp_name via rmdir(dir_fd).
    if not base_dir or not tmp_name or "/" in tmp_name or "\x00" in tmp_name or tmp_name in (".", ".."):
        return
    try:
        base_fd = os.open(base_dir, os.O_RDONLY | os.O_DIRECTORY | os.O_NONBLOCK)
    except OSError:
        return
    try:
        try:
            root_fd = os.open(tmp_name, O_DIR, dir_fd=base_fd)
        except OSError:
            return
        try:
            st = os.fstat(root_fd)
            if not stat.S_ISDIR(st.st_mode) or st.st_uid != EUID or (st.st_mode & 0o777) != 0o700:
                return
            def rm_contents(dfd, depth):
                if depth > 160:
                    return
                for nm in os.listdir(f"/proc/self/fd/{dfd}"):
                    try:
                        cst = os.lstat(nm, dir_fd=dfd)
                    except OSError:
                        continue
                    if stat.S_ISDIR(cst.st_mode):
                        try:
                            cfd = os.open(nm, O_DIR, dir_fd=dfd)
                        except OSError:
                            continue
                        try:
                            try:
                                os.fchmod(cfd, 0o700)
                            except OSError:
                                pass
                            rm_contents(cfd, depth + 1)
                        finally:
                            os.close(cfd)
                        try:
                            os.rmdir(nm, dir_fd=dfd)
                        except OSError:
                            pass
                    else:
                        try:
                            os.unlink(nm, dir_fd=dfd)
                        except OSError:
                            pass
            rm_contents(root_fd, 0)
        finally:
            os.close(root_fd)
        try:
            os.rmdir(tmp_name, dir_fd=base_fd)
        except OSError:
            pass
    finally:
        os.close(base_fd)

def run_bounded_rmtree(base_dir, tmp_name, deadline):
    # Execute identity-verified dir_fd removal in a short-lived child process so
    # even an unresponsive hard-mounted NFS TMPDIR can never block the supervisor.
    if not base_dir or not tmp_name or time.monotonic() >= deadline:
        return
    try:
        cpid = os.fork()
        if cpid == 0:
            try:
                try:
                    os.setpgid(0, 0)
                except OSError:
                    pass
                safe_rmtree_at(base_dir, tmp_name)
            finally:
                os._exit(0)
        try:
            os.setpgid(cpid, cpid)
        except OSError:
            pass
        while True:
            try:
                pid, _ = os.waitpid(cpid, os.WNOHANG)
                if pid == cpid:
                    return
            except ChildProcessError:
                return
            if time.monotonic() >= deadline:
                break
            time.sleep(0.01)
        try:
            os.killpg(cpid, signal.SIGKILL)
        except OSError:
            pass
        try:
            os.kill(cpid, signal.SIGKILL)
        except OSError:
            pass
        try:
            os.waitpid(cpid, os.WNOHANG)
        except ChildProcessError:
            pass
    except Exception:
        pass

STOP_REQUESTED = False

def _on_supervisor_term(_signum, _frame):
    # Flag-only signal handler (never raises an exception), eliminating any
    # fork()/STORE_FAST worker_pid race while signal.set_wakeup_fd wakes select().
    global STOP_REQUESTED
    STOP_REQUESTED = True

def resolve_safe_tmp_base():
    # Pure in-memory TMPDIR validation (zero filesystem calls in supervisor):
    # reject control characters (including newlines) or relative paths fail-closed.
    raw = os.environ.get("TMPDIR", "")
    if not raw:
        return "/tmp"
    if not raw.startswith("/") or any(c in raw for c in "\x00\r\n"):
        return ""
    return raw

def main():
    tmp_base = ""
    tmp_name = ""
    got_res = False
    sig_r_fd = -1
    sig_w_fd = -1
    r_fd = -1
    w_fd = -1
    worker_pid = -1
    result_line = "UNKNOWN"
    try:
        # Require PR_SET_CHILD_SUBREAPER before launching any worker so the
        # supervisor always owns reaping of orphaned Git descendants.
        if not enable_child_subreaper():
            return
        tmp_base = resolve_safe_tmp_base()
        if not tmp_base:
            return
        # Pre-allocate the exact 128-bit random directory name in pure memory
        # BEFORE forking (zero filesystem calls in supervisor, zero pipe parsing,
        # zero creation-vs-report race).
        tmp_name = "herdrem-wsg-" + os.urandom(16).hex()
        probe_tmp_root = os.path.join(tmp_base, tmp_name)
        sig_r_fd, sig_w_fd = os.pipe()
        os.set_blocking(sig_r_fd, False)
        os.set_blocking(sig_w_fd, False)
        signal.set_wakeup_fd(sig_w_fd, warn_on_full_buffer=False)
        signal.signal(signal.SIGTERM, _on_supervisor_term)
        signal.signal(signal.SIGHUP, _on_supervisor_term)
        if STOP_REQUESTED:
            return
        r_fd, w_fd = os.pipe()
        if STOP_REQUESTED:
            return
        worker_pid = os.fork()
        if worker_pid == 0:
            line = "UNKNOWN"
            try:
                try:
                    os.setpgid(0, 0)
                except OSError:
                    pass
                signal.set_wakeup_fd(-1)
                signal.signal(signal.SIGTERM, signal.SIG_DFL)
                signal.signal(signal.SIGHUP, signal.SIG_DFL)
                os.close(sig_r_fd)
                os.close(sig_w_fd)
                os.close(r_fd)
                created = False
                try:
                    base_fd = os.open(tmp_base, os.O_RDONLY | os.O_DIRECTORY | os.O_NONBLOCK)
                    try:
                        os.mkdir(tmp_name, 0o700, dir_fd=base_fd)
                        created = True
                        rdir_fd = os.open(tmp_name, O_DIR, dir_fd=base_fd)
                        try:
                            os.fchmod(rdir_fd, 0o700)
                        finally:
                            os.close(rdir_fd)
                    finally:
                        os.close(base_fd)
                    os.environ["TMPDIR"] = probe_tmp_root
                    tempfile.tempdir = probe_tmp_root
                    line = run_probe_worker()
                except Exception:
                    line = "UNKNOWN"
                finally:
                    if created:
                        safe_rmtree_at(tmp_base, tmp_name)
                write_all_fd(w_fd, (line + "\n").encode("utf-8", "surrogateescape"))
                try:
                    os.close(w_fd)
                except OSError:
                    pass
            finally:
                os._exit(0)

        try:
            os.setpgid(worker_pid, worker_pid)
        except OSError:
            pass
        os.close(w_fd)
        w_fd = -1
        buf = bytearray()
        timed_out = STOP_REQUESTED
        while not timed_out:
            rem = SCRIPT_DEADLINE - time.monotonic()
            if rem <= 0 or STOP_REQUESTED:
                timed_out = True
                break
            rlist, _, _ = select.select([r_fd, sig_r_fd], [], [], rem)
            if not rlist or STOP_REQUESTED or sig_r_fd in rlist:
                timed_out = True
                break
            chunk = os.read(r_fd, 4096)
            if not chunk:
                break
            buf.extend(chunk)
            if len(buf) > 4096:
                timed_out = True
                break
        if not timed_out and not STOP_REQUESTED and buf:
            cand = buf.decode("utf-8", "surrogateescape").strip()
            if cand == "NON_GIT" or cand == "UNKNOWN" or cand.startswith("CLEAN ") or cand.startswith("DIRTY "):
                result_line = cand
                got_res = True
    except Exception:
        result_line = "UNKNOWN"
    finally:
        signal.signal(signal.SIGTERM, signal.SIG_IGN)
        signal.signal(signal.SIGHUP, signal.SIG_IGN)
        try:
            signal.set_wakeup_fd(-1)
        except Exception:
            pass
        for fd in (r_fd, w_fd, sig_r_fd, sig_w_fd):
            if fd >= 0:
                try:
                    os.close(fd)
                except OSError:
                    pass
        if worker_pid > 0:
            reap_deadline = min(SUPERVISOR_HARD_DEADLINE, time.monotonic() + 0.35)
            kill_and_reap_worker_pg(worker_pid, reap_deadline)
            if not got_res:
                run_bounded_rmtree(tmp_base, tmp_name, SUPERVISOR_HARD_DEADLINE)
        try:
            print(result_line, flush=True)
        except Exception:
            pass

main()
HERDREM_WSGIT_PY
`)
	return b.String()
}

func probeRemoteWorkspaceGit(ctx context.Context, host, startPath string, bound bool, freshRoots []string) wsGitProbeOutcome {
	host = strings.TrimSpace(host)
	startPath = strings.TrimSpace(startPath)
	if host == "" || strings.HasPrefix(host, "-") || startPath == "" || !strings.HasPrefix(startPath, "/") || strings.ContainsAny(startPath, "\x00\r\n") || len(freshRoots) == 0 {
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}
	script := buildRemoteWorkspaceGitScript(startPath, bound, freshRoots)
	rctx, cancel := context.WithTimeout(ctx, wsGitRemoteTimeout)
	defer cancel()
	cmd := exec.CommandContext(rctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "--", host, script)
	stdout := &wsGitBoundedBuf{limit: 4096, cancel: cancel}
	stderr := &wsGitBoundedBuf{limit: wsGitMaxErrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil || stdout.overflow {
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	}
	line := strings.TrimSpace(stdout.buf.String())
	if line == "NON_GIT" {
		return wsGitProbeOutcome{state: wsGitStateNonGit}
	}
	if strings.HasPrefix(line, "DIRTY ") {
		top := strings.TrimSpace(strings.TrimPrefix(line, "DIRTY "))
		if strings.HasPrefix(top, "/") && !strings.ContainsAny(top, "\x00\r\n") {
			return wsGitProbeOutcome{state: wsGitStateDirty, topReal: top}
		}
	}
	if strings.HasPrefix(line, "CLEAN ") {
		top := strings.TrimSpace(strings.TrimPrefix(line, "CLEAN "))
		if strings.HasPrefix(top, "/") && !strings.ContainsAny(top, "\x00\r\n") {
			return wsGitProbeOutcome{state: wsGitStateClean, topReal: top}
		}
	}
	return wsGitProbeOutcome{state: wsGitStateUnknown}
}

func defaultWorkspaceGitProbe(allowedHosts map[string]bool) wsGitProbeFunc {
	return func(ctx context.Context, host, startPath string, bound bool, freshRoots []string) wsGitProbeOutcome {
		if localHost(host) {
			return probeLocalWorkspaceGit(ctx, startPath, bound, freshRoots)
		}
		if strings.HasPrefix(host, "-") || !allowedHosts[host] {
			return wsGitProbeOutcome{state: wsGitStateUnknown}
		}
		return probeRemoteWorkspaceGit(ctx, host, startPath, bound, freshRoots)
	}
}
