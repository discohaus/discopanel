package files

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/discohaus/discopanel/pkg/minecraft"
	"github.com/discohaus/discopanel/pkg/runtimespec"
	"github.com/mholt/archives"
)

// IsStatePath checks components before cleaning, including paths from foreign archives.
func IsStatePath(name string) bool {
	for part := range strings.SplitSeq(strings.ReplaceAll(name, "\\", "/"), "/") {
		if strings.EqualFold(strings.TrimRight(part, " ."), runtimespec.StateDir) {
			return true
		}
	}
	return false
}

// ResolveUserPath is for user-selected server files. Runtime code can still
// access private state with the lower-level jailed operations.
func ResolveUserPath(base, name string) (string, error) {
	rel, err := jailRel(name)
	if err != nil || IsStatePath(name) || linkEscapes(base, rel, true) {
		return "", fs.ErrPermission
	}
	full := filepath.Join(base, rel)
	if info, err := os.Stat(full); err == nil && isAgentFile(base, info) {
		return "", fs.ErrPermission
	}
	return full, nil
}

// ResolveUserEntryPath resolves a user-visible directory entry for listing or
// unlinking. Parent components still follow ResolveUserPath rules; only the
// final entry may be a symlink with an absolute target staying within base and
// outside runtime state.
func ResolveUserEntryPath(base, name string) (string, error) {
	rel, err := jailRel(name)
	if err != nil || IsStatePath(name) {
		return "", fs.ErrPermission
	}
	if parent := filepath.Dir(rel); parent != "." {
		if _, err := ResolveUserPath(base, parent); err != nil {
			return "", fs.ErrPermission
		}
	}
	if linkEscapesOpts(base, rel, true, true) {
		return "", fs.ErrPermission
	}
	full := filepath.Join(base, rel)
	if info, err := os.Stat(full); err == nil && isAgentFile(base, info) {
		return "", fs.ErrPermission
	}
	return full, nil
}

// Also guard hard links and check the opened file, not just its name.
func isAgentFile(base string, info fs.FileInfo) bool {
	if !info.Mode().IsRegular() {
		return false
	}
	agent, err := os.Stat(runtimespec.AgentPath(base))
	return err == nil && os.SameFile(agent, info)
}

func OpenUserFileUnder(base, rel string) (*os.File, os.FileInfo, error) {
	if _, err := ResolveUserPath(base, rel); err != nil {
		return nil, nil, err
	}
	f, info, err := OpenFileUnder(base, rel)
	if err == nil && isAgentFile(base, info) {
		f.Close()
		return nil, nil, fs.ErrPermission
	}
	return f, info, err
}

// Joins rel under base and rejects escaping paths
func ResolveUnder(base, rel string) (string, error) {
	full := filepath.Join(base, rel)
	r, err := filepath.Rel(base, full)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes base directory: %s", rel)
	}
	// Verify resolved symlinks stay inside base
	baseReal, err := resolveExisting(base)
	if err != nil {
		return "", fmt.Errorf("path escapes base directory: %s", rel)
	}
	fullReal, err := resolveExisting(full)
	if err != nil {
		return "", fmt.Errorf("path escapes base directory: %s", rel)
	}
	if !Within(baseReal, fullReal) {
		return "", fmt.Errorf("path escapes base directory: %s", rel)
	}
	return full, nil
}

// Resolves symlinks through the deepest existing ancestor
func resolveExisting(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	// Treat non-directory ancestors like missing paths during creation
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return "", err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return "", err
	}
	parentReal, perr := resolveExisting(parent)
	if perr != nil {
		return "", perr
	}
	// Follow dangling symlinks since creates target their destination
	if target, lerr := os.Readlink(filepath.Join(parentReal, filepath.Base(path))); lerr == nil {
		if !filepath.IsAbs(target) {
			target = filepath.Join(parentReal, target)
		}
		return resolveExisting(target)
	}
	return filepath.Join(parentReal, filepath.Base(path)), nil
}

// Normalizes a path relative to the root directory
func jailRel(name string) (string, error) {
	rel := filepath.Join(".", filepath.FromSlash(name))
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes base directory: %s", name)
	}
	return rel, nil
}

// Sets jailed path owner to match its parent directory
func adoptOwnerIn(jail *os.Root, rel string) {
	// Only root can change file ownership
	if os.Geteuid() != 0 {
		return
	}
	parent, err := jail.Stat(filepath.Dir(rel))
	if err != nil {
		return
	}
	if uid, gid, ok := infoOwner(parent); ok {
		_ = jail.Lchown(rel, uid, gid)
	}
}

// Creates missing jailed directories matching parent ownership
func mkdirAllIn(jail *os.Root, dir string, perm os.FileMode) error {
	if dir == "." || dir == "" {
		return nil
	}
	if info, err := jail.Stat(dir); err == nil {
		if info.IsDir() {
			return nil
		}
		return &os.PathError{Op: "mkdir", Path: dir, Err: syscall.ENOTDIR}
	}
	if err := mkdirAllIn(jail, filepath.Dir(dir), perm); err != nil {
		return err
	}
	if err := jail.Mkdir(dir, perm); err != nil {
		// Ignore error only when another caller created a directory
		if errors.Is(err, fs.ErrExist) {
			if info, serr := jail.Stat(dir); serr == nil && info.IsDir() {
				return nil
			}
		}
		return err
	}
	adoptOwnerIn(jail, dir)
	return nil
}

// Walks a jailed directory tree passing nil for root
func walkJail(jail *os.Root, dir string, visit func(name string, d fs.DirEntry) error) error {
	if err := visit(dir, nil); err != nil {
		return err
	}
	return walkJailDir(jail, dir, visit)
}

// Visits one directory level allowing non-UTF8 filenames
func walkJailDir(jail *os.Root, dir string, visit func(name string, d fs.DirEntry) error) error {
	f, err := jail.Open(dir)
	if err != nil {
		return err
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if IsStatePath(entry.Name()) {
			continue
		}
		name := filepath.Join(dir, entry.Name())
		if err := visit(name, entry); err != nil {
			return err
		}
		if entry.IsDir() {
			if err := walkJailDir(jail, name, visit); err != nil {
				return err
			}
		}
	}
	return nil
}

// Opens base as an os.Root, creating it if missing
func openJail(base string) (*os.Root, error) {
	if err := os.MkdirAll(base, 0755); err != nil {
		return nil, err
	}
	return os.OpenRoot(base)
}

// Creates rel and its parents under base
func MkdirAllUnder(base, rel string) error {
	rel, err := jailRel(rel)
	if err != nil {
		return err
	}
	jail, err := openJail(base)
	if err != nil {
		return err
	}
	defer jail.Close()
	return mkdirAllIn(jail, rel, 0755)
}

// Removes rel under base without following symlinks
func RemoveUnder(base, rel string) error {
	rel, err := jailRel(rel)
	if err != nil || rel == "." {
		return fmt.Errorf("refusing to remove %q", rel)
	}
	jail, err := openJail(base)
	if err != nil {
		return err
	}
	defer jail.Close()
	return jail.RemoveAll(rel)
}

// Unlinks a single entry under base without following symlinks or recursing
func UnlinkUnder(base, rel string) error {
	rel, err := jailRel(rel)
	if err != nil || rel == "." {
		return fmt.Errorf("refusing to remove %q", rel)
	}
	jail, err := openJail(base)
	if err != nil {
		return err
	}
	defer jail.Close()
	if err := jail.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Renames a path inside base, creating parent directories
func RenameUnder(base, oldRel, newRel string) error {
	oldRel, err := jailRel(oldRel)
	if err != nil {
		return err
	}
	newRel, err = jailRel(newRel)
	if err != nil {
		return err
	}
	jail, err := openJail(base)
	if err != nil {
		return err
	}
	defer jail.Close()
	if err := mkdirAllIn(jail, filepath.Dir(newRel), 0755); err != nil {
		return err
	}
	return jail.Rename(oldRel, newRel)
}

// Copies a file or folder tree inside base
func CopyUnder(base, srcRel, dstRel string) error {
	if _, err := ResolveUserPath(base, srcRel); err != nil {
		return err
	}
	if _, err := ResolveUserPath(base, dstRel); err != nil {
		return err
	}
	srcRel, err := jailRel(srcRel)
	if err != nil {
		return err
	}
	dstRel, err = jailRel(dstRel)
	if err != nil {
		return err
	}
	jail, err := openJail(base)
	if err != nil {
		return err
	}
	defer jail.Close()
	if err := mkdirAllIn(jail, filepath.Dir(dstRel), 0755); err != nil {
		return err
	}
	info, err := jail.Stat(srcRel)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return copyFileIn(jail, srcRel, dstRel)
	}
	return walkJail(jail, srcRel, func(name string, d fs.DirEntry) error {
		inner, err := filepath.Rel(srcRel, name)
		if err != nil {
			return err
		}
		target := filepath.Join(dstRel, inner)
		if _, err := ResolveUserPath(base, target); err != nil {
			return err
		}
		if d == nil || d.IsDir() {
			return mkdirAllIn(jail, target, 0755)
		}
		// Skip symlinks and special files
		if !d.Type().IsRegular() {
			return nil
		}
		return copyFileIn(jail, name, target)
	})
}

// Copies a regular file inside the jail via staging
func copyFileIn(jail *os.Root, srcRel, dstRel string) error {
	in, err := jail.OpenFile(srcRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", srcRel)
	}
	if isAgentFile(jail.Name(), info) {
		return fs.ErrPermission
	}
	return stageIn(jail, in, info.Mode().Perm(), dstRel)
}

// Writes reader to a temp file and renames atomically
func stageIn(jail *os.Root, in io.Reader, perm os.FileMode, rel string) error {
	staged := stagedName(rel)
	out, err := jail.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		jail.Remove(staged)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		jail.Remove(staged)
		return err
	}
	if err := out.Close(); err != nil {
		jail.Remove(staged)
		return err
	}
	return settleStaged(jail, staged, rel, perm)
}

// Sequence counter ensuring unique sibling staging names
var stagedSeq atomic.Uint64

// Generates a temporary hidden sibling path for atomic staging
func stagedName(rel string) string {
	return filepath.Join(filepath.Dir(rel), fmt.Sprintf(".move-%d-%d-%d", os.Getpid(), time.Now().UnixNano(), stagedSeq.Add(1)))
}

// Opens rel read-only inside base without following escaping links
func OpenFileUnder(base, rel string) (*os.File, os.FileInfo, error) {
	rel, err := jailRel(rel)
	if err != nil {
		return nil, nil, err
	}
	jail, err := os.OpenRoot(base)
	if err != nil {
		return nil, nil, err
	}
	defer jail.Close()
	f, err := jail.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// Applies permissions and ownership before renaming staged file
func settleStaged(jail *os.Root, staged, rel string, perm os.FileMode) error {
	if err := jail.Chmod(staged, perm); err != nil {
		jail.Remove(staged)
		return err
	}
	// Preserve existing file owner or inherit parent directory owner
	if prev, err := jail.Lstat(rel); err == nil {
		if uid, gid, ok := infoOwner(prev); ok && os.Geteuid() == 0 {
			_ = jail.Lchown(staged, uid, gid)
		}
	} else {
		adoptOwnerIn(jail, staged)
	}
	if err := jail.Rename(staged, rel); err != nil {
		jail.Remove(staged)
		return err
	}
	return nil
}

// Writes data under base without following escaping symlinks
func WriteFileUnder(base, rel string, data []byte, perm os.FileMode) error {
	rel, err := jailRel(rel)
	if err != nil {
		return err
	}
	jail, err := openJail(base)
	if err != nil {
		return err
	}
	defer jail.Close()
	if err := mkdirAllIn(jail, filepath.Dir(rel), 0755); err != nil {
		return err
	}
	_, statErr := jail.Lstat(rel)
	f, err := jail.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// Inherit parent owner only for newly created files
	if errors.Is(statErr, fs.ErrNotExist) {
		adoptOwnerIn(jail, rel)
	}
	return nil
}

// Moves src under base without following escaping symlinks
func MoveFileUnder(base, rel, src string) error {
	rel, err := jailRel(rel)
	if err != nil {
		return err
	}
	jail, err := openJail(base)
	if err != nil {
		return err
	}
	defer jail.Close()
	if err := mkdirAllIn(jail, filepath.Dir(rel), 0755); err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	// Use atomic rename when moving on the same filesystem
	if dir, err := jail.Open(filepath.Dir(rel)); err == nil {
		staged := stagedName(rel)
		moved := renameInto(dir, src, filepath.Base(staged)) == nil
		dir.Close()
		if moved {
			return settleStaged(jail, staged, rel, info.Mode().Perm())
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := stageIn(jail, in, info.Mode().Perm(), rel); err != nil {
		return err
	}
	return os.Remove(src)
}

// Sets path ownership to match its parent directory
func AdoptOwner(path string) {
	// Only root can change file ownership
	if os.Geteuid() != 0 {
		return
	}
	if uid, gid, ok := Owner(filepath.Dir(path)); ok {
		_ = os.Lchown(path, uid, gid)
	}
}

// Stages a copy beside dst and renames atomically
func stageOnto(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".move-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Chmod(tmpPath, info.Mode().Perm()); err != nil {
		os.Remove(tmpPath)
		return err
	}
	// Preserve existing file owner or inherit parent directory owner
	if uid, gid, ok := lownerOf(dst); ok {
		if os.Geteuid() == 0 {
			_ = os.Lchown(tmpPath, uid, gid)
		}
	} else {
		AdoptOwner(tmpPath)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

// Reports whether rel escapes base through any symlink
func LinkEscapes(base, rel string) bool {
	return linkEscapes(base, rel, false)
}

func linkEscapes(base, rel string, excludeState bool) bool {
	return linkEscapesOpts(base, rel, excludeState, false)
}

func linkEscapesOpts(base, rel string, excludeState, allowAbsInBase bool) bool {
	baseClean := filepath.Clean(base)
	var (
		baseReal     string
		baseRealDone bool
	)
	pending := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	cur := baseClean
	hops := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if cur == baseClean {
				return true
			}
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, part)
		info, err := os.Lstat(next)
		if err != nil {
			// Missing path components cannot be symlinks
			return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			cur = next
			continue
		}
		target, err := os.Readlink(next)
		hops++
		if err != nil || hops > 32 {
			return true
		}
		if filepath.IsAbs(target) {
			if !allowAbsInBase {
				return true
			}
			if !baseRealDone {
				baseReal, _ = resolveExisting(baseClean)
				baseRealDone = true
			}
			suffix, ok := stripBaseTarget(baseClean, baseReal, target)
			if !ok || (excludeState && IsStatePath(suffix)) {
				return true
			}
			cur = baseClean
			pending = append(strings.Split(suffix, string(filepath.Separator)), pending...)
			continue
		}
		if excludeState && IsStatePath(target) {
			return true
		}
		pending = append(strings.Split(target, string(filepath.Separator)), pending...)
	}
	return false
}

// Converts an absolute symlink target within baseClean or baseReal into its
// uncleaned relative suffix so state-path and parent-traversal checks still run.
func stripBaseTarget(baseClean, baseReal, target string) (string, bool) {
	norm := collapseSeparators(filepath.FromSlash(target))
	if suffix, ok := stripBasePrefix(baseClean, norm); ok {
		return suffix, true
	}
	if baseReal != "" && baseReal != baseClean {
		if suffix, ok := stripBasePrefix(baseReal, norm); ok {
			return suffix, true
		}
	}
	return "", false
}

func collapseSeparators(p string) string {
	sep := string(filepath.Separator)
	double := sep + sep
	for strings.Contains(p, double) {
		p = strings.ReplaceAll(p, double, sep)
	}
	return p
}

func stripBasePrefix(base, target string) (string, bool) {
	if base == "" || !strings.HasPrefix(target, base) {
		return "", false
	}
	rest := target[len(base):]
	if rest == "" {
		return ".", true
	}
	if rest[0] == filepath.Separator {
		rest = strings.TrimLeft(rest, string(filepath.Separator))
		if rest == "" {
			return ".", true
		}
		return rest, true
	}
	if base[len(base)-1] == filepath.Separator {
		return rest, true
	}
	return "", false
}

// Reports whether child is at or inside parent
func Within(parent, child string) bool {
	r, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return r == "." || (r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)))
}

// Reads level-name from server.properties or defaults to world
func worldName(dataDir string) string {
	props, err := minecraft.LoadPropertiesFile(dataDir)
	if err != nil {
		return "world"
	}
	if name := props["level-name"]; name != "" {
		return name
	}
	return "world"
}

func FindWorldDir(dataDir string) (string, error) {
	worldDir, err := ResolveUnder(dataDir, worldName(dataDir))
	if err != nil {
		return "", fmt.Errorf("invalid level-name in %s: %w", dataDir, err)
	}
	// Never treat the server root directory as a world directory
	if filepath.Clean(worldDir) == filepath.Clean(dataDir) {
		return "", fmt.Errorf("invalid level-name in %s: resolves to server root", dataDir)
	}
	if dataReal, err := resolveExisting(dataDir); err == nil {
		if worldReal, err := resolveExisting(worldDir); err == nil && filepath.Clean(worldReal) == filepath.Clean(dataReal) {
			return "", fmt.Errorf("invalid level-name in %s: resolves to server root", dataDir)
		}
	}
	if _, err := os.Stat(filepath.Join(worldDir, "level.dat")); err != nil {
		return "", fmt.Errorf("no valid world directory found in %s", dataDir)
	}
	return worldDir, nil
}

// Returns the world directory and any dimension siblings
func FindWorldDirs(dataDir string) ([]string, error) {
	worldDir, err := FindWorldDir(dataDir)
	if err != nil {
		return nil, err
	}

	dirs := []string{worldDir}
	for _, suffix := range []string{"_nether", "_the_end"} {
		dimDir := worldDir + suffix
		dimRel, err := filepath.Rel(dataDir, dimDir)
		if err != nil {
			continue
		}
		resolved, err := ResolveUnder(dataDir, dimRel)
		if err != nil || filepath.Clean(resolved) == filepath.Clean(dataDir) {
			continue
		}
		if info, err := os.Stat(resolved); err == nil && info.IsDir() {
			dirs = append(dirs, resolved)
		}
	}
	return dirs, nil
}

// Returns total size of regular files under dirPath
func CalculateDirSize(dirPath string) (int64, error) {
	var totalSize int64

	err := filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Skip unreadable entries
			return nil
		}

		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			log.Printf("Error getting info for %s: %v", path, err)
			return nil
		}

		totalSize += info.Size()
		return nil
	})

	if err != nil {
		return 0, fmt.Errorf("failed to walk directory %s: %w", dirPath, err)
	}

	return totalSize, nil
}

// Matches characters disallowed in sanitized path names
var unsafePathChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func SanitizePathName(name string) string {
	safe := unsafePathChars.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "_")

	if safe == "" {
		safe = "DISCO_GENERIC"
	}
	return safe
}

const (
	// Maximum total bytes extracted from a single archive
	MaxExtractBytes int64 = 16 << 30
	// Maximum entries extracted from a single archive
	MaxExtractFiles = 100_000
)

type extractLimits struct {
	maxBytes int64
	maxFiles int
}

var defaultExtractLimits = extractLimits{
	maxBytes: MaxExtractBytes,
	maxFiles: MaxExtractFiles,
}

// Extracts supported archive formats safely into destPath
func ExtractArchive(ctx context.Context, archivePath string, destPath string, counter *atomic.Int32) (int, error) {
	return extractArchiveWithLimits(ctx, archivePath, destPath, counter, defaultExtractLimits)
}

func extractArchiveWithLimits(ctx context.Context, archivePath string, destPath string, counter *atomic.Int32, limits extractLimits) (int, error) {
	archiveFile, err := os.OpenFile(archivePath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, fmt.Errorf("failed to open archive file: %w", err)
	}
	defer archiveFile.Close()

	info, err := archiveFile.Stat()
	if err != nil {
		return 0, fmt.Errorf("failed to stat archive file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("archive path is not a regular file")
	}

	if err := os.MkdirAll(destPath, 0755); err != nil {
		return 0, fmt.Errorf("failed to create destination directory: %w", err)
	}
	// Extract through os.Root to block symlink escapes
	jail, err := os.OpenRoot(destPath)
	if err != nil {
		return 0, fmt.Errorf("failed to open destination directory: %w", err)
	}
	defer jail.Close()

	return extractArchiveInto(ctx, archivePath, archiveFile, jail, counter, limits)
}

// Extracts an archive inside rootDir into destRel safely
func ExtractArchiveUnder(ctx context.Context, rootDir, archiveRel, destRel string, counter *atomic.Int32) (int, error) {
	return extractArchiveUnder(ctx, rootDir, archiveRel, destRel, counter, defaultExtractLimits)
}

func extractArchiveUnder(ctx context.Context, rootDir, archiveRel, destRel string, counter *atomic.Int32, limits extractLimits) (int, error) {
	if _, err := ResolveUserPath(rootDir, archiveRel); err != nil {
		return 0, err
	}
	if _, err := ResolveUserPath(rootDir, destRel); err != nil {
		return 0, err
	}
	archiveRel, err := jailRel(archiveRel)
	if err != nil {
		return 0, err
	}
	destRel, err = jailRel(destRel)
	if err != nil {
		return 0, err
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return 0, fmt.Errorf("failed to open root directory: %w", err)
	}
	defer root.Close()

	archiveFile, err := root.OpenFile(archiveRel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, fmt.Errorf("failed to open archive file: %w", err)
	}
	defer archiveFile.Close()

	info, err := archiveFile.Stat()
	if err != nil {
		return 0, fmt.Errorf("failed to stat archive file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("archive path is not a regular file")
	}

	destJail := root
	if destRel != "." {
		// Reject symlink destinations before opening subroot
		if linfo, lerr := root.Lstat(destRel); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return 0, fmt.Errorf("destination %s cannot be a symlink", destRel)
		}
		if err := mkdirAllIn(root, destRel, 0755); err != nil {
			return 0, fmt.Errorf("failed to create destination directory: %w", err)
		}
		subJail, err := root.OpenRoot(destRel)
		if err != nil {
			return 0, fmt.Errorf("failed to open destination directory: %w", err)
		}
		defer subJail.Close()
		destJail = subJail
	}

	return extractArchiveInto(ctx, filepath.Base(archiveRel), archiveFile, destJail, counter, limits)
}

func extractArchiveInto(ctx context.Context, archiveName string, archiveFile *os.File, jail *os.Root, counter *atomic.Int32, limits extractLimits) (int, error) {
	format, stream, err := archives.Identify(ctx, archiveName, archiveFile)
	if err != nil {
		return 0, fmt.Errorf("failed to identify archive format: %w", err)
	}

	extractor, ok := format.(archives.Extractor)
	if !ok {
		return 0, fmt.Errorf("format does not support extraction")
	}

	filesExtracted := 0
	entriesExtracted := 0
	var totalBytes int64

	err = extractor.Extract(ctx, stream, func(ctx context.Context, f archives.FileInfo) error {
		// Reject path traversal entries
		rel, err := jailRel(f.NameInArchive)
		if err != nil || IsStatePath(f.NameInArchive) || linkEscapes(jail.Name(), rel, true) {
			return fmt.Errorf("illegal file path in archive: %s", f.NameInArchive)
		}

		if f.IsDir() {
			entriesExtracted++
			if entriesExtracted > limits.maxFiles {
				return fmt.Errorf("archive exceeds maximum entry count (%d)", limits.maxFiles)
			}
			return mkdirAllIn(jail, rel, 0755)
		}

		// Skip symlinks and non-regular archive entries
		if !f.Mode().IsRegular() {
			return nil
		}

		entriesExtracted++
		if entriesExtracted > limits.maxFiles {
			return fmt.Errorf("archive exceeds maximum entry count (%d)", limits.maxFiles)
		}

		if err := mkdirAllIn(jail, filepath.Dir(rel), 0755); err != nil {
			return fmt.Errorf("failed to create parent directory: %w", err)
		}

		if existing, err := jail.Stat(rel); err == nil && isAgentFile(jail.Name(), existing) {
			return fs.ErrPermission
		}
		_, existedErr := jail.Lstat(rel)
		outFile, err := jail.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
		if err != nil {
			return fmt.Errorf("failed to create file %s: %w", rel, err)
		}

		rc, err := f.Open()
		if err != nil {
			outFile.Close()
			return fmt.Errorf("failed to open file in archive: %w", err)
		}

		remaining := limits.maxBytes - totalBytes
		written, copyErr := io.Copy(outFile, io.LimitReader(rc, remaining+1))
		rc.Close()
		closeErr := outFile.Close()
		totalBytes += written
		if copyErr != nil {
			jail.Remove(rel)
			return fmt.Errorf("failed to extract file %s: %w", rel, copyErr)
		}
		if totalBytes > limits.maxBytes {
			jail.Remove(rel)
			return fmt.Errorf("archive exceeds maximum extracted size (%d bytes)", limits.maxBytes)
		}
		if closeErr != nil {
			jail.Remove(rel)
			return fmt.Errorf("failed to close file %s: %w", rel, closeErr)
		}

		// Apply permission bits only to strip setuid and setgid
		if perm := f.Mode().Perm(); perm != 0 {
			jail.Chmod(rel, perm)
		}
		// Inherit parent owner only for newly extracted files
		if errors.Is(existedErr, fs.ErrNotExist) {
			adoptOwnerIn(jail, rel)
		}

		filesExtracted++
		if counter != nil {
			counter.Add(1)
		}
		return nil
	})

	if err != nil {
		return filesExtracted, fmt.Errorf("failed to extract archive: %w", err)
	}

	return filesExtracted, nil
}

func IsTextFile(path string) bool {
	// Skip non-regular files before opening to avoid blocking
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	return isTextFileHandle(file)
}

// Reports whether rel inside jail is an editable text file
func IsTextFileIn(jail *os.Root, rel string) bool {
	if jail == nil {
		return false
	}
	rel, err := jailRel(rel)
	if err != nil {
		return false
	}
	info, err := jail.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := jail.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer file.Close()
	return isTextFileHandle(file)
}

func isTextFileHandle(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}

	buffer := make([]byte, 512)
	n, err := file.Read(buffer)
	if err != nil && err != io.EOF {
		return false
	}

	if n == 0 {
		// Treat empty files as text
		return true
	}

	// Reject files containing null bytes
	if bytes.Contains(buffer[:n], []byte{0}) {
		return false
	}

	for i := range n {
		b := buffer[i]
		// Reject control bytes other than tab, LF, and CR
		if b < 32 && b != 9 && b != 10 && b != 13 {
			return false
		}
		if b == 127 {
			return false
		}
	}

	return true
}

// Extensions stored uncompressed to avoid wasting CPU
var compressedExts = map[string]bool{
	// Archives
	".zip": true, ".gz": true, ".bz2": true, ".xz": true, ".7z": true,
	".rar": true, ".lz": true, ".zst": true, ".lz4": true, ".br": true,
	".tgz": true, ".tbz2": true, ".txz": true,
	// Images
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".avif": true,
	// Audio
	".mp3": true, ".aac": true, ".ogg": true, ".opus": true, ".flac": true, ".m4a": true,
	// Video
	".mp4": true, ".mkv": true, ".avi": true, ".webm": true, ".mov": true, ".flv": true, ".m4v": true,
	// Packages
	".jar": true, ".war": true, ".ear": true, ".deb": true, ".rpm": true, ".whl": true,
	// Minecraft
	".mcworld": true, ".mcpack": true,
	// Documents
	".docx": true, ".xlsx": true, ".pptx": true,
}

// Returns zip.Store for already compressed file extensions
func zipMethod(name string) uint16 {
	ext := strings.ToLower(filepath.Ext(name))
	if compressedExts[ext] {
		return zip.Store
	}
	return zip.Deflate
}

// Writes a zip archive of paths under basePath
func CreateZipToWriter(paths []string, basePath string, w io.Writer, compress bool) (int, error) {
	return createZipToWriter(paths, basePath, w, compress, "")
}

func createZipToWriter(paths []string, basePath string, w io.Writer, compress bool, skipRel string) (int, error) {
	zw := zip.NewWriter(w)
	defer zw.Close()

	method := func(name string) uint16 {
		if !compress {
			return zip.Store
		}
		return zipMethod(name)
	}

	// Read through os.Root to block symlink escapes
	jail, err := os.OpenRoot(basePath)
	if err != nil {
		return 0, fmt.Errorf("failed to open %s: %w", basePath, err)
	}
	defer jail.Close()

	count := 0
	addFile := func(rel, name string, link bool) error {
		if link && linkEscapes(basePath, rel, true) {
			return nil
		}
		if skipRel != "" && filepath.Clean(rel) == filepath.Clean(skipRel) {
			return nil
		}
		f, err := jail.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			// Skip broken symlinks and links pointing outside base
			if link {
				return nil
			}
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		// Fail when archiving a symlinked directory
		if link && info.IsDir() {
			return fmt.Errorf("%s links to a folder, archive its target instead", name)
		}
		// Skip non-regular files like pipes and devices
		if !info.Mode().IsRegular() || isAgentFile(basePath, info) {
			return nil
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = name
		header.Method = method(name)
		writer, err := zw.CreateHeader(header)
		if err != nil {
			return err
		}
		_, err = io.Copy(writer, f)
		count++
		return err
	}

	for _, p := range paths {
		if _, err := ResolveUserPath(basePath, p); err != nil {
			return count, err
		}
		rel, err := jailRel(p)
		if err != nil {
			return count, fmt.Errorf("failed to stat %s: %w", p, err)
		}
		info, err := jail.Stat(rel)
		if err != nil {
			return count, fmt.Errorf("failed to stat %s: %w", p, err)
		}

		if !info.IsDir() {
			if err := addFile(rel, rel, false); err != nil {
				return count, fmt.Errorf("failed to write %s to zip: %w", p, err)
			}
			continue
		}
		err = walkJail(jail, rel, func(name string, d fs.DirEntry) error {
			if skipRel != "" && filepath.Clean(name) == filepath.Clean(skipRel) {
				return nil
			}
			if d == nil || d.IsDir() {
				_, err := zw.Create(name + "/")
				return err
			}
			return addFile(name, name, d.Type()&fs.ModeSymlink != 0)
		})
		if err != nil {
			return count, fmt.Errorf("failed to add directory %s to zip: %w", p, err)
		}
	}
	return count, nil
}

// Creates a zip archive file on disk from paths
func CreateZipArchive(paths []string, basePath string, destPath string, compress bool) (int, error) {
	f, err := os.Create(destPath)
	if err != nil {
		return 0, fmt.Errorf("failed to create archive file: %w", err)
	}
	defer f.Close()

	count, err := CreateZipToWriter(paths, basePath, f, compress)
	if err != nil {
		os.Remove(destPath)
		return 0, err
	}
	return count, nil
}

// Creates a zip archive atomically inside basePath
func CreateZipArchiveUnder(paths []string, basePath string, destRel string, compress bool) (int, error) {
	if _, err := ResolveUserPath(basePath, destRel); err != nil {
		return 0, err
	}
	destRel, err := jailRel(destRel)
	if err != nil || destRel == "." {
		return 0, fmt.Errorf("invalid archive destination: %s", destRel)
	}
	jail, err := openJail(basePath)
	if err != nil {
		return 0, err
	}
	defer jail.Close()
	if err := mkdirAllIn(jail, filepath.Dir(destRel), 0755); err != nil {
		return 0, err
	}
	staged := stagedName(destRel)
	out, err := jail.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return 0, fmt.Errorf("failed to create archive file: %w", err)
	}
	count, err := createZipToWriter(paths, basePath, out, compress, staged)
	if err != nil {
		out.Close()
		jail.Remove(staged)
		return 0, err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		jail.Remove(staged)
		return 0, err
	}
	if err := out.Close(); err != nil {
		jail.Remove(staged)
		return 0, err
	}
	if err := settleStaged(jail, staged, destRel, 0644); err != nil {
		return 0, err
	}
	return count, nil
}

// Recursively copies a directory tree from src to dst
func CopyDir(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("failed to stat source: %w", err)
	}
	if err := os.MkdirAll(dst, srcInfo.Mode()); err != nil {
		return fmt.Errorf("failed to create destination: %w", err)
	}

	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)

		if d.IsDir() {
			mode := fs.FileMode(0755)
			if info, ierr := d.Info(); ierr == nil {
				mode = info.Mode().Perm()
			}
			return os.MkdirAll(target, mode)
		}
		// Recreate symlinks instead of copying targets
		if d.Type()&fs.ModeSymlink != 0 {
			link, lerr := os.Readlink(path)
			if lerr != nil {
				return lerr
			}
			return os.Symlink(link, target)
		}
		return CopyFile(path, target)
	})
}

func CopyFile(src, dst string) error {
	// Reject copying a file onto itself
	if filepath.Clean(src) == filepath.Clean(dst) {
		return fmt.Errorf("source and destination are the same file: %s", src)
	}
	// Stage copy atomically to avoid following symlinks at dst
	return stageOnto(src, dst)
}
