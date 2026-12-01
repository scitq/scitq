package fetch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"

	//"net/url"

	"sort"
	"strings"
	"time"

	"log"

	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/walk"

	//"github.com/rclone/rclone/fs/config/registry"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/fs/operations"
	rclonesync "github.com/rclone/rclone/fs/sync"

	"github.com/google/uuid"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/filter"
	"github.com/rclone/rclone/fs/rc"
	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"

	_ "github.com/rclone/rclone/backend/all" // Ensure all backends are loaded
	pb "github.com/scitq/scitq/gen/taskqueuepb"
)

//func CopyFiles(srcFs fs.Fs, srcPath string, dstFs fs.Fs, dstPath string) error {
//	// Create a context for the operation
//	ctx := context.Background()
//	// Copy the file
//	err := operations.CopyFile(ctx, dstFs, srcFs, dstPath, srcPath)
//	if err != nil {
//		return fmt.Errorf("failed to copy file: %v", err)
//	}
//
//	return nil
//}

//func ListFiles(fsys fs.Fs, path string) error {
//	// Create a context for the operation
//	ctx := context.Background()
//
//	// List the files in the directory
//	dir, err := fsys.List(ctx, path)
//	if err != nil {
//		return fmt.Errorf("failed to list files: %v", err)
//	}
//
//	// Print the file names
//	for _, entry := range dir {
//		fmt.Println(entry.Remote())
//	}
//
//	return nil
//}

const DefaultRcloneConfig = "/etc/rclone.conf"

var configMu sync.Mutex

// Defaults for RetryAfter-aware copy. Sized for swift cold storage where
// `Retrieval-Delay` is typically 5–15 minutes per object. maxWait caps the
// per-attempt sleep so a wedged backend can't pin us indefinitely;
// maxAttempts is the total number of CopyFile invocations (1 = no retry).
const (
	copyMaxAttempts = 5
	copyMaxWait     = 30 * time.Minute
)

// copyFileWithRetryAfter wraps operations.CopyFile so that rclone backends
// returning an ErrorRetryAfter (e.g. swift cold-storage unsealing) trigger a
// sleep-until-retryAt and re-attempt, instead of bubbling the error up
// immediately. The rclone CLI does this via its outer retry loop; the
// library function does not, so callers using operations.CopyFile directly
// (us) must opt in.
func copyFileWithRetryAfter(ctx context.Context, dstFs fs.Fs, srcFs fs.Fs, dstPath, srcPath string) error {
	var lastErr error
	for attempt := 1; attempt <= copyMaxAttempts; attempt++ {
		err := operations.CopyFile(ctx, dstFs, srcFs, dstPath, srcPath)
		if err == nil {
			return nil
		}
		retryAt := fserrors.RetryAfterErrorTime(err)
		if retryAt.IsZero() {
			return err
		}
		wait := time.Until(retryAt)
		if wait <= 0 {
			lastErr = err
			continue
		}
		if wait > copyMaxWait {
			return fmt.Errorf("retry-after wait %s exceeds cap %s for %s: %w", wait, copyMaxWait, srcPath, err)
		}
		log.Printf("copy %s: backend requested retry after %s (attempt %d/%d), sleeping", srcPath, wait.Round(time.Second), attempt, copyMaxAttempts)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		lastErr = err
	}
	return fmt.Errorf("copy %s exhausted %d attempts: %w", srcPath, copyMaxAttempts, lastErr)
}

func CopyFilesWithProgress(srcFs fs.Fs, srcPath string, dstFs fs.Fs, dstPath string) error {
	// Create a context for the operation
	ctx := context.Background()

	// Open the source file
	srcFile, err := srcFs.NewObject(ctx, srcPath)
	if err != nil {
		return fmt.Errorf("failed to open source file: %v", err)
	}

	// Get the size of the source file
	size := srcFile.Size()

	// Create a new progress bar
	p := mpb.New()
	bar := p.New(int64(size),
		mpb.BarStyle().Lbound("|"),
		mpb.PrependDecorators(
			decor.CountersNoUnit("%d / %d"),
		),
		mpb.AppendDecorators(
			decor.Percentage(),
		),
	)

	// Create a proxy reader to track progress
	srcReader, err := srcFile.Open(ctx)
	if err != nil {
		return fmt.Errorf("failed to open source file for reading: %v", err)
	}
	defer srcReader.Close()

	reader := bar.ProxyReader(srcReader)

	// Get the modTime from the source file (if not available, use time.Now())
	modTime := srcFile.ModTime(ctx)

	// Attempt to get the MD5 hash from the source file.
	md5sum, err := srcFile.Hash(ctx, hash.MD5)
	if err != nil {
		// Not all remotes support hashes so it's ok to leave it empty.
		md5sum = ""
	}

	// Build the hashes map if we got a valid MD5 sum.
	var hashes map[hash.Type]string
	if md5sum != "" {
		hashes = map[hash.Type]string{
			hash.MD5: md5sum,
		}
	}

	// Create an ObjectInfo for the destination file with the dstPath as its remote name
	dstInfo := object.NewStaticObjectInfo(dstPath, modTime, size, false, hashes, dstFs)

	// Copy the file to the destination with progress tracking
	_, err = dstFs.Put(ctx, reader, dstInfo)
	if err != nil {
		return fmt.Errorf("failed to copy file: %v", err)
	}

	// Wait for the progress bar to complete
	p.Wait()

	return nil
}

//func RecursiveCopy(srcFs fs.Fs, srcPath string, dstFs fs.Fs, dstPath string) error {
//	ctx := context.Background()
//
//	// List the contents of the source directory
//	entries, err := srcFs.List(ctx, srcPath)
//	if err != nil {
//		return fmt.Errorf("failed to list source directory: %v", err)
//	}
//
//	// Iterate over each entry in the source directory
//	for _, entry := range entries {
//		srcEntryPath := entry.Remote()
//		dstEntryPath := dstPath + "/" + entry.Remote()
//
//		// Check if the entry is a directory
//		if _, ok := entry.(fs.Directory); ok {
//			// Create the directory in the destination
//			err := dstFs.Mkdir(ctx, dstEntryPath)
//			if err != nil {
//				return fmt.Errorf("failed to create directory: %v", err)
//			}
//
//			// Recursively copy the contents of the directory
//			err = RecursiveCopy(srcFs, srcEntryPath, dstFs, dstEntryPath)
//			if err != nil {
//				return fmt.Errorf("failed to recursively copy directory: %v", err)
//			}
//		} else {
//			// Copy the file
//			err := CopyFilesWithProgress(srcFs, srcEntryPath, dstFs, dstEntryPath)
//			if err != nil {
//				return fmt.Errorf("failed to copy file: %v", err)
//			}
//		}
//	}
//
//	return nil
//}

// uriToRcloneString converts a parsed URI into the path string that
// `fs.NewFs` accepts. Used when we need a sub-rooted Fs (e.g. for
// `sync.CopyDir`) — the existing per-backend Fs is rooted at the bucket
// or local working dir, so we must hand fs.NewFs a fully-qualified
// directory string.
//
//   - remote backend (Proto != ""): "<proto>:<component>/<path>/<file>",
//     e.g. "azswed:rnd/resource/foo/bowtie2/" — rclone's standard remote
//     syntax with the path embedded after the bucket.
//   - local (Proto == ""): "<component><path>/<file>" — Component is the
//     parsed path-prefix ("/" for absolute, "./" for relative), so the
//     concatenation gives a usable filesystem path like
//     "/scratch/resources/<uuid>/bowtie2/".
//
// Trailing slash on directories (File == "") is preserved so rclone
// treats the result as a directory.
func uriToRcloneString(uri URI) string {
	// `file` proto is the local-filesystem case (ParseURI sets it for both
	// "/abs/path" and "file://..." inputs); rclone wants a bare path then.
	// Anything else (azswed, s3, ftp, ...) is a configured rclone remote.
	if uri.Proto != "" && uri.Proto != "file" {
		s := uri.Proto + ":" + uri.Component
		if uri.Path != "" {
			s += "/" + strings.TrimSuffix(uri.Path, "/")
		}
		if uri.File != "" {
			s += "/" + uri.File
		} else {
			s += "/"
		}
		return s
	}
	s := uri.Component + uri.Path
	if uri.File != "" {
		if s != "" && !strings.HasSuffix(s, "/") {
			s += "/"
		}
		s += uri.File
	} else if !strings.HasSuffix(s, "/") {
		s += "/"
	}
	return s
}

// appendDirWildcard turns a directory source like `azswed://bucket/dir/`
// into `azswed://bucket/dir/*` so the existing glob path enumerates the
// contents. The action-suffix split matters: a source can carry a
// trailing `|action` group (e.g. `…/dir/|mv:foo/`), and a naive
// HasSuffix("/") check would match the action's own trailing slash —
// blindly appending `*` would then corrupt the action into `mv:foo/*`,
// which the action layer would interpret as a literal `*` filename.
// We split on the first `|`, append `*` to the path part only when it
// ends in `/`, and re-attach the action group untouched.
func appendDirWildcard(srcStr string) string {
	pathPart, actionsPart := srcStr, ""
	if pipeIdx := strings.Index(srcStr, "|"); pipeIdx != -1 {
		pathPart = srcStr[:pipeIdx]
		actionsPart = srcStr[pipeIdx:]
	}
	if strings.HasSuffix(pathPart, "/") {
		return pathPart + "*" + actionsPart
	}
	return srcStr
}

// FetchContext holds global configuration settings for the fetch package.
var LoadedRemotes []string

// stringInSlice checks if a string is present in a slice of strings.
func stringInSlice(target string, slice []string) bool {
	for _, element := range slice {
		if element == target {
			return true
		}
	}
	return false
}

// FileSystemInterface defines the methods for file operations.
type FileSystemInterface interface {
	Copy(otherFs FileSystemInterface, src, dst URI, isSelfSource bool) error
	List(path string) (fs.DirEntries, error)
	Mkdir(path string) error
	Info(path string) (fs.DirEntry, error)
}

// MetaFileSystem provides common functionality for file operations using any FileSystemInterface.
type MetaFileSystem struct {
	fs FileSystemInterface
}

// NewMetaFileSystem creates a new MetaFileSystem with the given FileSystemInterface.
func NewMetaFileSystem(fs FileSystemInterface, err error) (*MetaFileSystem, error) {
	if err != nil {
		return nil, err
	} else {
		return &MetaFileSystem{fs: fs}, nil
	}
}

// RecursiveCopy performs a recursive copy using the embedded FileSystemInterface.
func (mfs *MetaFileSystem) RecursiveCopy(otherFs MetaFileSystem, src, dst URI, isSelfSource bool) error {
	entries, err := mfs.fs.List(src.Path)
	if err != nil {
		return fmt.Errorf("failed to list source directory: %v", err)
	}
	for _, entry := range entries {
		srcEntry := src.Subpath(entry.Remote())
		dstEntry := dst.Subpath(dst.Path + "/" + entry.Remote())
		if _, ok := entry.(fs.Directory); ok {
			err := mfs.fs.Mkdir(dstEntry.Path)
			if err != nil {
				return fmt.Errorf("failed to create directory: %v", err)
			}
			err = mfs.RecursiveCopy(otherFs, srcEntry, dstEntry, isSelfSource)
			if err != nil {
				return fmt.Errorf("failed to recursively copy directory: %v", err)
			}
		} else {
			err := mfs.fs.Copy(otherFs.fs, srcEntry, dstEntry, isSelfSource)
			if err != nil {
				return fmt.Errorf("failed to copy file: %v", err)
			}
		}
	}
	return nil
}

// RcloneBackend implements the FileSystemInterface using rclone.
type RcloneBackend struct {
	rcloneFs fs.Fs
}

// NewRcloneBackend creates a new RcloneBackend.
func NewRcloneBackend(ctx context.Context, remote string) (*RcloneBackend, error) {
	rcloneFs, err := fs.NewFs(ctx, remote)
	if err != nil {
		return nil, fmt.Errorf("failed to create rclone filesystem: %v", err)
	}
	return &RcloneBackend{rcloneFs: rcloneFs}, nil
}

// Copy implements the Copy method for RcloneBackend.
func (rb *RcloneBackend) Copy(otherFsInterface FileSystemInterface, src, dst URI, selfIsSource bool) error {
	var otherFs *RcloneBackend

	switch v := otherFsInterface.(type) {
	case *RcloneBackend:
		otherFs = v
	case *LocalBackend:
		localFs := v
		otherFs = &localFs.RcloneBackend
	default:
		return fmt.Errorf("Copy of RcloneBackend only supports RcloneBackend or LocalBackend, not %T", v)
	}

	ctx := context.Background()
	basePath, pattern, hasGlob := detectGlob(src.CompletePath())

	if hasGlob {
		if !selfIsSource {
			return fmt.Errorf("globbing not supported when source is external (selfIsSource=false)")
		}

		filt, err := filter.NewFilter(&filter.Options{
			MinAge: 0,
			MaxAge: 1<<63 - 1,
		})
		if err != nil {
			return fmt.Errorf("failed to create filter: %w", err)
		}
		// expandGlobPattern translates any bash extglob !(...) negations
		// in the pattern into ordered include/exclude rules; a plain
		// pattern returns just "+ <pattern>".
		for _, rule := range expandGlobPattern(pattern) {
			if err := filt.AddRule(rule); err != nil {
				return fmt.Errorf("invalid glob pattern %q (rule %q): %w", pattern, rule, err)
			}
		}

		// Catch-all: anything not matched by the rules above is excluded.
		_ = filt.AddRule("- *")

		//baseFs, err := fs.NewFs(ctx, basePath)
		//if err != nil {
		//	return fmt.Errorf("failed to resolve base path %q: %v", basePath, err)
		//}

		entries, err := rb.List(basePath)
		if err != nil {
			return fmt.Errorf("failed to list entries under %q: %v", basePath, err)
		}

		for _, entry := range entries {
			obj, ok := entry.(fs.Object)
			if !ok {
				continue
			}
			relPath := obj.Remote()
			if !filt.Include(relPath, 0, time.Time{}, nil) {
				continue
			}

			target := dst.CompletePath()
			if strings.HasSuffix(target, "/") {
				target = path.Join(target, path.Base(relPath))
			}

			err = copyFileWithRetryAfter(ctx, otherFs.rcloneFs, rb.rcloneFs, target, relPath)
			if err != nil {
				return fmt.Errorf("copy failed for %q: %v", relPath, err)
			}
		}
		return nil
	}

	// Non-glob case
	if src.File == "" {
		// Directory source: delegate to rclone's purpose-built recursive
		// copy (`sync.CopyDir`), which handles every supported backend
		// uniformly — Azure blob, S3, GCS, FTP, HTTP, local, etc. We just
		// need new Fs handles rooted at the source and destination
		// sub-directories; sync.CopyDir then walks the source tree and
		// reproduces it under dst.
		if !selfIsSource {
			return fmt.Errorf("recursive directory copy not supported when source is external (selfIsSource=false): %s", src)
		}
		srcStr := uriToRcloneString(src)
		dstStr := uriToRcloneString(dst)
		srcSubFs, err := fs.NewFs(ctx, srcStr)
		if err != nil {
			return fmt.Errorf("failed to open source sub-Fs %q: %w", srcStr, err)
		}
		dstSubFs, err := fs.NewFs(ctx, dstStr)
		if err != nil {
			return fmt.Errorf("failed to open destination sub-Fs %q: %w", dstStr, err)
		}
		if err := rclonesync.CopyDir(ctx, dstSubFs, srcSubFs, false); err != nil {
			return fmt.Errorf("recursive directory copy %s -> %s failed: %w", srcStr, dstStr, err)
		}
		return nil
	}

	var err error
	if selfIsSource {
		err = copyFileWithRetryAfter(ctx, otherFs.rcloneFs, rb.rcloneFs, dst.CompletePath(), src.CompletePath())
	} else {
		err = copyFileWithRetryAfter(ctx, rb.rcloneFs, otherFs.rcloneFs, dst.CompletePath(), src.CompletePath())
	}
	if err != nil {
		return fmt.Errorf("failed to copy file: %v", err)
	}
	return nil
}

func (rb *RcloneBackend) List(path string) (fs.DirEntries, error) {
	ctx := context.Background()

	// Detect and split glob
	basePath, pattern, hasGlob := detectGlob(path)

	var err error
	if !hasGlob {
		basePath = path
	}

	var filt *filter.Filter
	if hasGlob {
		filt, err = filter.NewFilter(&filter.Options{
			MinAge: 0,
			MaxAge: 1<<63 - 1,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create filter: %w", err)
		}
		// See expandGlobPattern: emits one "+ <pattern>" by default, or
		// one or more "- <neg>" exclude rules followed by a positive
		// include when the pattern contains bash extglob !(...).
		for _, rule := range expandGlobPattern(pattern) {
			if err := filt.AddRule(rule); err != nil {
				return nil, fmt.Errorf("invalid glob pattern %q (rule %q): %w", pattern, rule, err)
			}
		}
		_ = filt.AddRule("- *")
	}

	var entries fs.DirEntries
	err = walk.ListR(ctx, rb.rcloneFs, basePath, true, 0, walk.ListAll, func(newEntries fs.DirEntries) error {
		for _, entry := range newEntries {
			if filt != nil && !filt.Include(entry.Remote(), 0, time.Time{}, nil) {
				continue
			}
			entries = append(entries, entry)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list directory: %w", err)
	}

	return entries, nil
}

// Mkdir implements the Mkdir method for RcloneBackend.
func (rb *RcloneBackend) Mkdir(path string) error {
	ctx := context.Background()
	return rb.rcloneFs.Mkdir(ctx, path)
}

func (rb *RcloneBackend) Info(path string) (fs.DirEntry, error) {
	ctx := context.Background()
	obj, err := rb.rcloneFs.NewObject(ctx, path)
	if err == nil {
		return obj, nil
	}

	// Check if the error is because `path` is a directory
	if err == fs.ErrorIsDir {
		// Return a manually created directory entry
		dir := fs.NewDir(path, time.Now()) // Use current time as placeholder
		return dir, nil
	}

	return nil, err // Return the original error if it's not a directory issue
}

// LocalBackend implements a local FileSystemInterface using rclone but is also capable of working with other backends
type LocalBackend struct {
	RcloneBackend
	localPath string
	isLocal   bool
}

// NewLocalBackend creates a new LocalBackend.
func NewLocalBackend(ctx context.Context, component string) (*LocalBackend, error) {
	rcloneFs, err := fs.NewFs(ctx, component)
	if err != nil {
		return nil, fmt.Errorf("failed to create rclone filesystem: %v", err)
	}
	rb := RcloneBackend{rcloneFs: rcloneFs}
	return &LocalBackend{RcloneBackend: rb, localPath: component, isLocal: component == "./" || component == "../" || component == ".\\" || component == "..\\"}, nil
}

func (lb LocalBackend) AbsolutePath(path string) (string, error) {
	if lb.isLocal {
		absolutePath, err := filepath.Abs(lb.localPath)
		if err != nil {
			return "", fmt.Errorf("could not get absolute path of %s: %w", lb.localPath, err)
		}
		return filepath.Join(absolutePath, path), nil
	} else {
		return lb.rcloneFs.Root() + path, nil
	}
}

type Operation struct {
	src    *MetaFileSystem
	dst    *MetaFileSystem
	srcUri URI
	dstUri URI
}

// The rclone config this process uses: one file, written by
// loadConfigFromMemory and kept for the life of the process. rclone holds
// its config path in a process-wide variable and reloads the file from it
// at any time; with one file per operation, concurrent operations raced on
// that variable and deleted each other's files, and rclone exits the
// process when its config fails to load ("CRITICAL: Failed to load config
// file"). Guarded by configMu.
var (
	configFile    string
	configContent string
)

// renderConfig writes remotes in rclone's INI format, sorted so the same
// remotes always give the same text.
func renderConfig(remotes *pb.RcloneRemotes) string {
	var b strings.Builder
	names := make([]string, 0, len(remotes.Remotes))
	for name := range remotes.Remotes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Fprintf(&b, "[%s]\n", name)
		opts := remotes.Remotes[name].GetOptions()
		keys := make([]string, 0, len(opts))
		for k := range opts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "%s = %s\n", k, opts[k])
		}
	}
	return b.String()
}

// loadConfigFromMemory makes remotes rclone's active config. The file is
// rewritten, and rclone pointed at it, only when the remotes change — for
// a worker, once.
func loadConfigFromMemory(remotes *pb.RcloneRemotes) error {
	if remotes == nil {
		return fmt.Errorf("nil remotes struct provided")
	}
	content := renderConfig(remotes)

	configMu.Lock()
	defer configMu.Unlock()
	if configFile != "" && content == configContent {
		return nil
	}

	tmpFile, err := os.CreateTemp("", "rclone-config-*.conf")
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	if _, err := tmpFile.WriteString(content); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return fmt.Errorf("failed to write temp config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpFile.Name())
		return fmt.Errorf("failed to close temp config: %w", err)
	}

	previous := configFile
	configFile, configContent = tmpFile.Name(), content
	config.SetConfigPath(configFile)
	configfile.Install()
	LoadedRemotes = config.GetRemoteNames()
	if previous != "" {
		os.Remove(previous)
	}
	return nil
}

// Cleanup removes the rclone config file this process wrote. Call it when
// no transfer is left, e.g. at the end of a CLI command.
func Cleanup() {
	configMu.Lock()
	defer configMu.Unlock()
	if configFile != "" {
		os.Remove(configFile)
		configFile, configContent = "", ""
	}
}

func addRemoteInMemory(protocol string, options map[string]string) (string, error) {
	configMu.Lock()
	defer configMu.Unlock()

	uniqueName := protocol + "-" + uuid.New().String()

	if options == nil {
		options = map[string]string{}
	}

	cfg := configmap.Simple{}
	for k, v := range options {
		cfg[k] = v
	}

	ctx := context.Background()
	params := rc.Params{}
	for k, v := range cfg {
		params[k] = v
	}

	_, err := config.CreateRemote(ctx, uniqueName, protocol, params, config.UpdateRemoteOpt{})
	if err != nil {
		return "", fmt.Errorf("failed to register remote: %v", err)
	}

	return uniqueName, nil
}

func NewOperation(remotes *pb.RcloneRemotes, srcStr, dstStr string) (*Operation, error) {
	if err := loadConfigFromMemory(remotes); err != nil {
		return nil, err
	}

	// Normalize: when performing a COPY (dstStr != ""), interpret a
	// trailing slash on the source path as "copy contents" by appending
	// a wildcard. See `appendDirWildcard` for the action-aware split.
	if dstStr != "" {
		srcStr = appendDirWildcard(srcStr)
	}

	src, err := ParseURI(srcStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse source URI: %v", err)
	}
	srcFs, err := src.fs()
	if err != nil {
		return nil, fmt.Errorf("failed to get source FS: %v", err)
	}

	if dstStr == "" {
		return &Operation{src: srcFs, srcUri: *src}, nil
	}

	dst, err := ParseURI(dstStr)
	if err != nil {
		return nil, fmt.Errorf("failed to parse destination URI: %v", err)
	}
	dstFs, err := dst.fs()
	if err != nil {
		return nil, fmt.Errorf("failed to get destination FS: %v", err)
	}

	return &Operation{
		src:    srcFs,
		dst:    dstFs,
		srcUri: *src,
		dstUri: *dst,
	}, nil
}

func (op *Operation) Copy() error {
	var err error
	if op.dst == nil {
		return fmt.Errorf("cannot copy with no destination (source %s)", op.srcUri)
	}
	// Actions can sit on either URI. Source-side actions are the legacy
	// shape (`s3://…/dir/|mv:foo` on a `resource:`). Destination-side
	// actions cover the new publish path — e.g. `publish: "azure://results/
	// |rename:s/quality_report/final_report/"`. Both are applied to the
	// destination URI in src-then-dst order, so when both sides set actions
	// the publish-side rewrites land on top of any source-side rewrites.
	//
	// Local-only actions (`untar`, `gunzip`) need a local target. We let
	// performAction itself reject the impossible combinations at runtime
	// rather than re-checking here.
	if op.dstUri.File == "" {
		if _, _, ok := detectGlob(op.srcUri.CompletePath()); !ok {
			op.dstUri.File = op.srcUri.File
		}
	}

	earlyActions := append([]string{}, op.srcUri.Actions...)
	earlyActions = append(earlyActions, op.dstUri.Actions...)
	for _, action := range earlyActions {
		err := performAction(action, &op.dstUri, op.dst, true)
		if err != nil {
			return fmt.Errorf("early action %s failed in URI %s with error: %s", action, op.srcUri, err)
		}
	}

	switch v := op.src.fs.(type) {
	case *RcloneBackend:
		switch w := op.dst.fs.(type) {
		case *RcloneBackend, *LocalBackend:
			err = v.Copy(w, op.srcUri, op.dstUri, true)
		default:
			return fmt.Errorf("RcloneBackend only support operations with RcloneBackend or LocalBackend, not %T", v)
		}
	case *AsperaBackend:
		switch w := op.dst.fs.(type) {
		case *LocalBackend:
			err = v.Copy(w, op.srcUri, op.dstUri, true)
		default:
			return fmt.Errorf("AsperaBackend only support copy to LocalBackend, not %T", w)
		}
	case *FastqBackend:
		err = v.Copy(op.dst.fs, op.srcUri, op.dstUri, true)
	case *LocalBackend:
		switch w := op.dst.fs.(type) {
		case *RcloneBackend:
			err = w.Copy(&v.RcloneBackend, op.srcUri, op.dstUri, false)
		case *LocalBackend:
			err = v.Copy(&w.RcloneBackend, op.srcUri, op.dstUri, true)
		default:
			err = w.Copy(v, op.srcUri, op.dstUri, false)
		}

	default:
		return fmt.Errorf("unsupported source type: %T", v)
	}

	if err != nil {
		return fmt.Errorf("failed to copy %s -> %s: %v", op.srcUri, op.dstUri, err)
	}

	// Late-phase actions (gunzip / untar) also see both URIs' lists.
	// performAction's local-backend guards return an unsupported-fs error
	// when the destination isn't local, which is exactly the right
	// behaviour for a publish URI carrying `|untar` etc.
	lateActions := append([]string{}, op.srcUri.Actions...)
	lateActions = append(lateActions, op.dstUri.Actions...)
	for _, action := range lateActions {
		err := performAction(action, &op.dstUri, op.dst, false)
		if err != nil {
			return fmt.Errorf("late action %s failed in URI %s with error: %s", action, op.dstUri, err)
		}
	}

	return nil
}

func (op *Operation) List() (fs.DirEntries, error) {
	path := op.srcUri.Path
	if op.srcUri.File != "" {
		if path == "" {
			path = op.srcUri.File
		} else {
			path = path + op.srcUri.Separator + op.srcUri.File
		}
	}
	//log.Printf("Path <%s> | File <%s> -> <%s>\n", op.srcUri.Path, op.srcUri.File, path)

	return op.src.fs.List(path)
}

func (op *Operation) SrcBase() string {
	var component string
	switch op.srcUri.Component {
	case "/":
		component = "/"
	case "./":
		component = ""
	default:
		component = op.srcUri.Component + op.srcUri.Separator
	}
	return op.srcUri.Proto + ":" + op.srcUri.Separator + op.srcUri.Separator + component
}

func (op *Operation) Info() (fs.DirEntry, error) {
	path := op.srcUri.Path
	if op.srcUri.File != "" {
		if path == "" {
			path = op.srcUri.File
		} else {
			path = path + op.srcUri.Separator + op.srcUri.File
		}
	}
	//log.Printf("Path <%s> | File <%s> -> <%s>\n", op.srcUri.Path, op.srcUri.File, path)

	return op.src.fs.Info(path)
}

func Copy(remotes *pb.RcloneRemotes, srcStr, dstStr string) error {
	op, err := NewOperation(remotes, srcStr, dstStr)
	if err != nil {
		return fmt.Errorf("could not initiate copy operation %v", err)
	}
	err = op.Copy()
	return err
}

func RawList(remotes *pb.RcloneRemotes, srcStr string) (fs.DirEntries, error) {
	op, err := NewOperation(remotes, srcStr, "")
	if err != nil {
		return nil, fmt.Errorf("could not initiate list operation %v", err)
	}
	return op.List()
}

func List(remotes *pb.RcloneRemotes, srcStr string) ([]string, error) {
	op, err := NewOperation(remotes, srcStr, "")
	if err != nil {
		return nil, fmt.Errorf("could not initiate list operation %v", err)
	}
	prefix := op.SrcBase()
	entries, err := op.List()
	if err != nil {
		return nil, err
	}
	var result []string
	for _, f := range entries {
		if IsDir(f) {
			result = append(result, prefix+f.String()+"/")
		} else {
			result = append(result, prefix+f.String()) // Fallback for other types
		}
	}
	return result, nil
}

// HasFiles reports whether the folder at srcStr directly holds at least one
// file; files in sub-folders do not count. A folder that does not exist
// holds none. List walks the whole tree, so entries are kept only when their
// parent is the folder itself.
func HasFiles(remotes *pb.RcloneRemotes, srcStr string) (bool, error) {
	op, err := NewOperation(remotes, srcStr, "")
	if err != nil {
		return false, fmt.Errorf("could not initiate list operation %v", err)
	}
	entries, err := op.List()
	if errors.Is(err, fs.ErrorDirNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	dir := strings.Trim(op.srcUri.Path+op.srcUri.Separator+op.srcUri.File, "/")
	for _, f := range entries {
		if IsFile(f) && strings.Trim(path.Dir(f.Remote()), "/") == dir {
			return true, nil
		}
	}
	return false, nil
}

func Info(remotes *pb.RcloneRemotes, srcStr string) (fs.DirEntry, error) {
	op, err := NewOperation(remotes, srcStr, "")
	if err != nil {
		return nil, fmt.Errorf("could not initiate info operation %v", err)
	}
	return op.Info()
}

// test if a DirEntry is a dir
func IsDir(f fs.DirEntry) bool {
	_, ok := f.(fs.Directory)
	return ok
}

// test if a DirEntry is a file
func IsFile(f fs.DirEntry) bool {
	_, ok := f.(fs.Object)
	return ok
}

// provide MD5
func GetMD5(f fs.DirEntry) string {
	ctx := context.Background()

	var md5sum string
	var err error
	if obj, ok := f.(fs.Object); ok {
		md5sum, err = obj.Hash(ctx, hash.MD5)
		if err != nil {
			// Not all remotes support hashes so it's ok to leave it empty.
			md5sum = ""
		}
	}

	return md5sum

}

func Join(path, file string) string {
	switch {
	case path == "":
		return file
	case strings.HasSuffix(path, "/"):
		if strings.HasPrefix(file, "/") {
			return path + file[1:]
		}
		return path + file
	default:
		if strings.HasPrefix(file, "/") {
			return path + file
		}
		return path + "/" + file
	}
}
